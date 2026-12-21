package alertroutingrule

import (
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/client"
)

// When a rule's actions name people, schedules or teams, Spike checks each
// one as it saves the rule and refuses with a coded 4xx. The provider checks
// what the organisation directory can vouch for before writing (see
// references.go); the rest only Spike knows, such as a schedule in a private
// team the API key cannot open. explainRefusedTargets turns those refusals
// into an error on the attribute that caused them.

// The codes of Spike's refusals of a rule's targets.
const (
	targetsInvalidCode       = "TARGETS_INVALID"
	targetKindNotAllowedCode = "TARGET_KIND_NOT_ALLOWED"
	targetNotFoundCode       = "TARGET_NOT_FOUND"
	teamNotUsersTeamCode     = "TEAM_NOT_USERS_TEAM"
	teamRequiredCode         = "TEAM_REQUIRED"
)

// targetRefusalAdvice is the summary and the way out for each refusal code.
var targetRefusalAdvice = map[string]struct {
	summary string
	advice  string
}{
	targetNotFoundCode: {
		summary: "Target not found",
		advice: "The user, schedule or team does not exist in this organisation, or belongs to a private team " +
			"this API key cannot open. Take ids from the spike_user, spike_oncall_schedule and spike_team data " +
			"sources.",
	},
	teamNotUsersTeamCode: {
		summary: "User is not in this team",
		advice:  "team_id must be a team the user is a member of. Name one of the user's teams, or omit team_id.",
	},
	teamRequiredCode: {
		summary: "Team required",
		advice:  "The user belongs to several teams. Set team_id to the team they are paged through.",
	},
	targetsInvalidCode: {
		summary: "Invalid targets",
		advice:  "Check the action's targets against the attribute documentation.",
	},
	targetKindNotAllowedCode: {
		summary: "Target kind not allowed",
		advice:  "reassignIncident adds a user or an on-call schedule; pageTargets accepts every kind.",
	},
}

// objectIDInText finds the ids Spike quotes in a refusal message.
var objectIDInText = regexp.MustCompile(`\b[0-9a-fA-F]{24}\b`)

// refusalCandidate is an attribute a refusal may be about, with the ids that
// attribute's target is made of. A refusal names a candidate when the ids in
// its message are exactly the candidate's ids.
type refusalCandidate struct {
	branchIndex int
	attribute   path.Path
	ids         []string
}

// explainRefusedTargets reports Spike's refusal of a rule's target as an
// error on the attribute that names it, and reports whether err was such a
// refusal. A refusal naming no configured target is reported without a path.
func explainRefusedTargets(diagnostics *diag.Diagnostics, planned rule, err error) bool {
	apiError, isAPIError := client.AsAPIError(err)
	if !isAPIError || (apiError.StatusCode != http.StatusBadRequest && apiError.StatusCode != http.StatusNotFound) {
		return false
	}
	explanation, isTargetRefusal := targetRefusalAdvice[apiError.Code]
	if !isTargetRefusal {
		return false
	}
	detail := fmt.Sprintf("Spike refused the alert routing rule: %s.\n\n%s", apiError.Message, explanation.advice)

	// In a rule written as branches, Spike names the branch it refused.
	branchIndex, branchNamed := refusedBranchIndex(planned, apiError)
	namedIDs := idsQuotedIn(apiError.Message)
	matched := false
	for _, candidate := range refusalCandidates(planned) {
		if branchNamed && candidate.branchIndex != branchIndex {
			continue
		}
		if len(namedIDs) > 0 && slices.Equal(namedIDs, sortedUnique(candidate.ids)) {
			diagnostics.AddAttributeError(candidate.attribute, explanation.summary, detail)
			matched = true
		}
	}
	if !matched {
		diagnostics.AddAttributeError(refusedActionsPath(planned, branchIndex, branchNamed), explanation.summary, detail)
	}
	return true
}

// refusedActionsPath is where a refusal of a branch's actions that names no
// configured target is reported.
func refusedActionsPath(planned rule, branchIndex int, branchNamed bool) path.Path {
	switch {
	case branchNamed:
		return planned.branchAttribute(branchIndex, "actions")
	case planned.WrittenAsBranches:
		return path.Root("branches")
	default:
		return path.Root("actions")
	}
}

// idsQuotedIn returns the ids in a message, lowercased, sorted and unique.
func idsQuotedIn(message string) []string {
	var ids []string
	for _, id := range objectIDInText.FindAllString(message, -1) {
		ids = append(ids, strings.ToLower(id))
	}
	return sortedUnique(ids)
}

// refusalCandidates lists every attribute of the planned actions that names
// a target.
func refusalCandidates(planned rule) []refusalCandidate {
	var candidates []refusalCandidate
	for branchIndex, branch := range planned.Branches {
		actionsPath := planned.branchAttribute(branchIndex, "actions")
		for index, action := range branch.Actions {
			actionPath := actionsPath.AtListIndex(index)
			var actionCandidates []refusalCandidate
			switch action.Type {
			case actionReassignIncident:
				actionCandidates = responderCandidates(actionPath, action)
			case actionPageTargets:
				actionCandidates = pageTargetCandidates(actionPath, action)
			}
			for _, candidate := range actionCandidates {
				candidate.branchIndex = branchIndex
				candidates = append(candidates, candidate)
			}
		}
	}
	return candidates
}

// pageTargetCandidates are each page target's id, and a user target's team
// (which Spike names together with the user).
func pageTargetCandidates(actionPath path.Path, action ruleAction) []refusalCandidate {
	var candidates []refusalCandidate
	for _, target := range action.Targets {
		if target.ID == nil {
			continue
		}
		targetPath := pageTargetPath(actionPath, target)
		candidates = append(candidates, refusalCandidate{attribute: targetPath.AtName("id"), ids: []string{*target.ID}})
		if target.TeamID != nil {
			candidates = append(candidates, refusalCandidate{
				attribute: targetPath.AtName("team_id"), ids: []string{*target.ID, *target.TeamID},
			})
		}
	}
	return candidates
}

// pageTargetPath is the path of one target in an action's targets set, which
// Terraform addresses by the target's value.
func pageTargetPath(actionPath path.Path, target ruleTarget) path.Path {
	value := types.ObjectValueMust(pageTargetAttributeTypes, map[string]attr.Value{
		"kind":    types.StringValue(target.Kind),
		"id":      types.StringPointerValue(target.ID),
		"team_id": types.StringPointerValue(target.TeamID),
	})
	return actionPath.AtName("targets").AtSetValue(value)
}

// responderCandidates are a reassignIncident action's user, schedule, and the
// team its user is added through (which Spike names together with the user).
func responderCandidates(actionPath path.Path, action ruleAction) []refusalCandidate {
	var candidates []refusalCandidate
	if action.UserID != nil {
		candidates = append(candidates, refusalCandidate{attribute: actionPath.AtName("user_id"), ids: []string{*action.UserID}})
		if action.TeamID != nil {
			candidates = append(candidates, refusalCandidate{
				attribute: actionPath.AtName("team_id"), ids: []string{*action.UserID, *action.TeamID},
			})
		}
	}
	if action.OncallScheduleID != nil {
		candidates = append(candidates, refusalCandidate{
			attribute: actionPath.AtName("oncall_schedule_id"), ids: []string{*action.OncallScheduleID},
		})
	}
	return candidates
}
