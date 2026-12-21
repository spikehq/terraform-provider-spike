package alertroutingrule

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"

	"github.com/spikehq/terraform-provider-spike/internal/client"
)

// Spike checks a rule as it saves it and refuses with a 4xx whose body names
// what it refused: a `code`, and for a rule written as branches the `branch`
// (counted from 1). explainRuleRefusal turns those refusals into an error on
// the attribute that caused them. Refused targets are explained in
// target_refusals.go.

// The codes of Spike's refusals of a rule.
const (
	regexRefusedCode     = "REGEX_REFUSED"
	elseNotAllowedCode   = "ELSE_NOT_ALLOWED"
	alertRuleChangedCode = "ALERT_RULE_CHANGED"
)

// refusalDetails are the fields Spike puts beside the message of a refusal.
type refusalDetails struct {
	Branch        int    `json:"branch"`
	ConditionType string `json:"conditionType"`
	Field         string `json:"field"`
}

func refusalDetailsOf(apiError *client.APIError) refusalDetails {
	var details refusalDetails
	_ = json.Unmarshal(apiError.Body, &details)
	return details
}

// refusedBranchIndex is the 0-based index of the branch a refusal names, when
// the rule is written as branches and the branch is one of them.
func refusedBranchIndex(planned rule, apiError *client.APIError) (int, bool) {
	branchNumber := refusalDetailsOf(apiError).Branch
	if !planned.WrittenAsBranches || branchNumber < 1 || branchNumber > len(planned.Branches) {
		return 0, false
	}
	return branchNumber - 1, true
}

// explainRuleRefusal reports a refusal of the rule's settings on the
// attribute that caused it, and reports whether err was one. Every write of
// the rule goes through it: create and update.
func explainRuleRefusal(diagnostics *diag.Diagnostics, planned rule, err error) bool {
	if explainRefusedTargets(diagnostics, planned, err) {
		return true
	}
	apiError, isAPIError := client.AsAPIError(err)
	if !isAPIError || apiError.StatusCode != http.StatusBadRequest {
		return false
	}
	branchIndex, branchNamed := refusedBranchIndex(planned, apiError)
	switch {
	case apiError.Code == regexRefusedCode:
		explainRefusedPattern(diagnostics, planned, apiError, branchIndex, branchNamed)
	case apiError.Code == elseNotAllowedCode && branchNamed:
		diagnostics.AddAttributeError(planned.branchAttribute(branchIndex, "condition_groups"),
			"An else branch cannot be added", fmt.Sprintf("Spike refused the alert routing rule: %s.\n\n%s",
				apiError.Message, elseAdvice))
	case branchNamed:
		diagnostics.AddAttributeError(path.Root("branches").AtListIndex(branchIndex),
			fmt.Sprintf("Spike refused branch %d", branchIndex+1),
			fmt.Sprintf("Spike refused the alert routing rule: %s.", apiError.Message))
	default:
		return false
	}
	return true
}

// elseAdvice explains Spike's refusal of a new else branch.
const elseAdvice = "An else is the last branch of a rule with several, when it matches every incident (a " +
	"condition group of allIncidents alone). Spike no longer lets a rule gain a new one. It keeps the branch the " +
	"rule already ends with in Spike when that branch matches every incident: an else, or the only branch of a " +
	"rule that matches every incident, to which branches may be added above. Give the last branch conditions of " +
	"its own, or write the else as a rule of its own after this one."

// explainRefusedPattern reports a refused regexMatch pattern on the
// conditions that may hold it: those of the condition type Spike named, in
// the branch it named. When several do, the ones the provider can tell are
// refused are reported, or all of them when it cannot tell.
func explainRefusedPattern(diagnostics *diag.Diagnostics, planned rule, apiError *client.APIError, branchIndex int, branchNamed bool) {
	details := refusalDetailsOf(apiError)
	summary := "Spike refused a pattern"
	detail := fmt.Sprintf("Spike refused the alert routing rule: %s\n\n%s", apiError.Message, patternAdvice)

	var candidates, refusedLocally []path.Path
	for index, branch := range planned.Branches {
		if branchNamed && index != branchIndex {
			continue
		}
		groupsPath := planned.branchAttribute(index, "condition_groups")
		for groupIndex, group := range branch.ConditionGroups {
			for conditionIndex, condition := range group {
				isRegex := valueOrEmpty(condition.Comparator) == "regexMatch"
				if !isRegex || (details.ConditionType != "" && condition.Type != details.ConditionType) {
					continue
				}
				textPath := groupsPath.AtListIndex(groupIndex).AtName("conditions").AtListIndex(conditionIndex).
					AtName("text")
				candidates = append(candidates, textPath)
				if patternProblem(valueOrEmpty(condition.Text)) != "" {
					refusedLocally = append(refusedLocally, textPath)
				}
			}
		}
	}
	reported := candidates
	if len(candidates) > 1 && len(refusedLocally) > 0 {
		reported = refusedLocally
	}
	if len(reported) == 0 {
		reported = []path.Path{refusedConditionsPath(planned, branchIndex, branchNamed)}
	}
	for _, attribute := range reported {
		diagnostics.AddAttributeError(attribute, summary, detail)
	}
}

// refusedConditionsPath is where a refusal of conditions that names none of
// the configured ones is reported.
func refusedConditionsPath(planned rule, branchIndex int, branchNamed bool) path.Path {
	switch {
	case branchNamed:
		return planned.branchAttribute(branchIndex, "condition_groups")
	case planned.WrittenAsBranches:
		return path.Root("branches")
	default:
		return path.Root("condition_groups")
	}
}

// isRuleChangedRefusal reports Spike's 409: the rule was saved after the
// version the update named.
func isRuleChangedRefusal(err error) bool {
	apiError, isAPIError := client.AsAPIError(err)
	return isAPIError && apiError.StatusCode == http.StatusConflict && apiError.Code == alertRuleChangedCode
}

// addRuleChangedOutsideTerraformError reports an update refused because the
// rule changed in Spike after Terraform last read it. The update is never
// retried: it would overwrite that change unseen.
func addRuleChangedOutsideTerraformError(diagnostics *diag.Diagnostics, ruleID string) {
	diagnostics.AddError("Alert routing rule changed outside Terraform",
		fmt.Sprintf("Rule %s was changed outside Terraform (for example in the Spike dashboard) after Terraform "+
			"last read it, so the update was refused and nothing was written. Refresh the state and apply again: "+
			"run terraform apply without -refresh=false, so the refresh reads the change and the plan shows what "+
			"applying the configuration would undo.", ruleID))
}

// addSeveralBranchesError reports a rule with several branches in Spike
// configured in the one-branch form, which would show only its first
// branch, and update only that one.
func addSeveralBranchesError(diagnostics *diag.Diagnostics, ruleID string, branchCount int) {
	diagnostics.AddAttributeError(path.Root("condition_groups"), "Alert routing rule has several branches",
		fmt.Sprintf("Rule %s has %d branches in Spike (an if/else), but the configuration sets condition_groups "+
			"and actions, which are one branch. Write the rule as branches instead, one entry per branch in the "+
			"order Spike checks them; terraform state show lists them as Spike stores them.", ruleID, branchCount))
}
