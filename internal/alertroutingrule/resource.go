// Package alertroutingrule provides the spike_alert_routing_rule resource: a
// team's rule that matches incidents (condition groups) and changes what
// happens to them (actions). Spike's API calls it an AlertConfig.
package alertroutingrule

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/client"
	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// NewResource is the spike_alert_routing_rule constructor.
func NewResource() resource.Resource { return &alertRoutingRuleResource{} }

type alertRoutingRuleResource struct {
	provider *providerdata.Data
	api      rulesAPI
}

var (
	_ resource.ResourceWithConfigure      = &alertRoutingRuleResource{}
	_ resource.ResourceWithImportState    = &alertRoutingRuleResource{}
	_ resource.ResourceWithModifyPlan     = &alertRoutingRuleResource{}
	_ resource.ResourceWithValidateConfig = &alertRoutingRuleResource{}
)

func (r *alertRoutingRuleResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_alert_routing_rule"
}

func (r *alertRoutingRuleResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = ruleSchema()
}

func (r *alertRoutingRuleResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.provider = providerdata.From(req.ProviderData, &resp.Diagnostics)
	if r.provider != nil {
		r.api = rulesAPI{client: r.provider.Client}
	}
}

// ModifyPlan fills in team_id, refuses routing a rule to its own team once
// the team is known, refuses the one-branch form for a rule with several
// branches, and plans which stored branch each configured branch is.
func (r *alertRoutingRuleResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	r.provider.PlanTeamID(ctx, req, resp)
	if r.provider == nil || req.Plan.Raw.IsNull() || resp.Diagnostics.HasError() {
		return
	}

	var plan ruleModel
	resp.Diagnostics.Append(resp.Plan.Get(ctx, &plan)...)
	var state *ruleModel
	if !req.State.Raw.IsNull() {
		state = &ruleModel{}
		resp.Diagnostics.Append(req.State.Get(ctx, state)...)
	}
	if resp.Diagnostics.HasError() {
		return
	}

	refuseRoutingToOwnTeam(plan, &resp.Diagnostics)
	if state != nil && plan.Branches.IsNull() && !state.Branches.IsNull() && len(state.Branches.Elements()) > 1 {
		addSeveralBranchesError(&resp.Diagnostics, state.ID.ValueString(), len(state.Branches.Elements()))
		return
	}
	planBranchIdentities(ctx, plan, state, saveOutlookOf(ctx, req.Config, plan, state), resp)
}

// refuseRoutingToOwnTeam refuses a routeToOtherTeam action, in any branch,
// aimed at the rule's own team.
func refuseRoutingToOwnTeam(plan ruleModel, diagnostics *diag.Diagnostics) {
	if plan.TeamID.IsNull() || plan.TeamID.IsUnknown() {
		return
	}
	for _, actions := range actionListsOf(plan) {
		for _, action := range knownObjects(actions.list) {
			actionType, _ := knownString(action.object.Attributes()["type"])
			destinationTeamID, known := knownString(action.object.Attributes()["destination_team_id"])
			if actionType == actionRouteToOtherTeam && known && destinationTeamID == plan.TeamID.ValueString() {
				addRoutingToOwnTeamError(diagnostics, actions.path.AtListIndex(action.index).AtName("destination_team_id"))
			}
		}
	}
}

// listAtPath is a list attribute with its path.
type listAtPath struct {
	path path.Path
	list types.List
}

// actionListsOf lists the actions of the one-branch form, or of each branch.
func actionListsOf(model ruleModel) []listAtPath {
	if model.Branches.IsNull() || model.Branches.IsUnknown() {
		return []listAtPath{{path: path.Root("actions"), list: model.Actions}}
	}
	var lists []listAtPath
	for _, branch := range knownObjects(model.Branches) {
		actions, _ := branch.object.Attributes()["actions"].(types.List)
		lists = append(lists, listAtPath{path: path.Root("branches").AtListIndex(branch.index).AtName("actions"), list: actions})
	}
	return lists
}

func (r *alertRoutingRuleResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan ruleModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	planned, diagnostics := ruleFromModel(ctx, plan)
	resp.Diagnostics.Append(diagnostics...)
	if resp.Diagnostics.HasError() {
		return
	}
	if planned.TeamID == "" {
		providerdata.UnknownAttributeError(&resp.Diagnostics, path.Root("team_id"), "team_id")
		return
	}

	resp.Diagnostics.Append(verifyReferences(ctx, r.provider, r.api, planned)...)
	if resp.Diagnostics.HasError() {
		return
	}

	created, err := r.api.createRule(ctx, planned.TeamID, requestBodyFromRule(planned), planned.Enabled)
	if err != nil {
		reportCreateFailure(&resp.Diagnostics, planned, err)
		return
	}

	// The rule now exists in Spike. If a later step fails, keep its id in
	// state so Terraform taints it (and replaces it next time) rather than
	// forgetting it.
	if created.Enabled == nil || *created.Enabled != planned.Enabled {
		if !r.applyEnabled(ctx, created.ID, planned, &resp.Diagnostics) {
			trackPartiallyCreatedRule(ctx, plan, created.ID, &resp.State, &resp.Diagnostics)
			return
		}
	}
	r.saveRuleAsStored(ctx, created.ID, planned, &resp.State, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		trackPartiallyCreatedRule(ctx, plan, created.ID, &resp.State, &resp.Diagnostics)
	}
}

func (r *alertRoutingRuleResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state ruleModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ruleID := state.ID.ValueString()
	// ImportState sets only the id; every other refresh has the required name.
	importing := state.Name.IsNull()

	fetched, err := r.fetchRule(ctx, ruleID, state.TeamID.ValueString())
	if err != nil {
		reportReadFailure(&resp.Diagnostics, ruleID, err)
		return
	}
	if !fetched.exists {
		resp.State.RemoveResource(ctx)
		return
	}
	if fetched.notOursBecause != "" {
		if importing {
			resp.Diagnostics.AddError("Cannot import alert routing rule", fetched.notOursBecause)
			return
		}
		resp.Diagnostics.AddWarning("Alert routing rule is no longer managed",
			fetched.notOursBecause+" Terraform has stopped managing it and will plan a new rule in its place.")
		resp.State.RemoveResource(ctx)
		return
	}

	addStoredDataWarnings(&resp.Diagnostics, ruleID, fetched.warnings)
	// The state keeps the form the configuration uses. An import takes the
	// form the rule needs. A rule that gained branches outside Terraform is
	// recorded as branches, so no plan shows its first branch alone; the plan
	// then asks for the configuration to be written as branches.
	writtenAsBranches := !state.Branches.IsNull() || (importing && len(fetched.rule.Branches) > 1)
	if !writtenAsBranches && len(fetched.rule.Branches) > 1 {
		resp.Diagnostics.AddWarning("Alert routing rule now has several branches", fmt.Sprintf(
			"Rule %s has %d branches in Spike, so Terraform now records it as branches. Write its configuration "+
				"as branches before the next apply.", ruleID, len(fetched.rule.Branches)))
		writtenAsBranches = true
	}
	fetched.rule.WrittenAsBranches = writtenAsBranches
	model, diagnostics := modelFromRule(ctx, ruleID, fetched.rule)
	resp.Diagnostics.Append(diagnostics...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, model)...)
}

// Update calls /update only when something other than `enabled` changed,
// because every /update emails all admins, and /enable only when `enabled`
// changed, because /update ignores it.
func (r *alertRoutingRuleResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state ruleModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	planned, planDiagnostics := ruleFromModel(ctx, plan)
	current, stateDiagnostics := ruleFromModel(ctx, state)
	resp.Diagnostics.Append(planDiagnostics...)
	resp.Diagnostics.Append(stateDiagnostics...)
	if resp.Diagnostics.HasError() {
		return
	}
	ruleID := state.ID.ValueString()

	// Until the rule has been read back, the prior state stands, so a failure
	// part-way leaves the rule tracked and the next refresh shows what changed.
	resp.State.Raw = req.State.Raw.Copy()

	stored, exists := r.confirmOwnershipBeforeWrite(ctx, ruleID, current.TeamID, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if !exists {
		resp.Diagnostics.AddError("Alert routing rule no longer exists", fmt.Sprintf(
			"Rule %s was archived after Terraform last read it, so there is nothing to update. "+
				"Run terraform apply again: the refresh will notice and plan to create it.", ruleID))
		return
	}
	// An apply without a refresh can meet a rule that gained branches since:
	// the one-branch form would replace its first branch and keep the others.
	if !planned.WrittenAsBranches && len(stored.Branches) > 1 {
		addSeveralBranchesError(&resp.Diagnostics, ruleID, len(stored.Branches))
		return
	}

	if !current.WrittenAsBranches {
		catchAllIDFor(&planned, stored)
	}

	if !sameSettings(planned, current) {
		// The version in state is the one this plan was made from. Spike
		// refuses a stale one too, but checks the branch ids first; checking
		// here gives every change made since one answer, and writes nothing.
		if current.Version != nil && stored.Version != nil && *current.Version != *stored.Version {
			addRuleChangedOutsideTerraformError(&resp.Diagnostics, ruleID)
			return
		}
		resp.Diagnostics.Append(verifyReferences(ctx, r.provider, r.api, planned)...)
		if resp.Diagnostics.HasError() {
			return
		}
		body := requestBodyFromRule(planned)
		body.Version = current.Version
		if err := r.api.updateRule(ctx, ruleID, planned.TeamID, body); err != nil {
			reportUpdateFailure(&resp.Diagnostics, ruleID, planned, err)
			return
		}
	}
	if planned.Enabled != current.Enabled {
		if !r.applyEnabled(ctx, ruleID, planned, &resp.Diagnostics) {
			return
		}
	}
	r.saveRuleAsStored(ctx, ruleID, planned, &resp.State, &resp.Diagnostics)
}

// Delete archives the rule; Spike has no hard delete for rules and no way back
// from an archive.
func (r *alertRoutingRuleResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state ruleModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ruleID := state.ID.ValueString()
	teamID := state.TeamID.ValueString()

	_, exists := r.confirmOwnershipBeforeWrite(ctx, ruleID, teamID, &resp.Diagnostics)
	if resp.Diagnostics.HasError() || !exists {
		return // refused, or already archived: nothing left to do
	}

	err := r.api.archiveRule(ctx, ruleID, teamID)
	if err == nil || client.IsNotFound(err) {
		return
	}
	if client.StatusCode(err) >= http.StatusInternalServerError {
		// The archive is saved before the admin emails are built, so a
		// failure there has still archived the rule. If it no longer reads
		// back, it is gone.
		_, found, readErr := r.api.readRule(ctx, ruleID, teamID)
		if readErr == nil && !found {
			return
		}
	}
	providerdata.ReportError(&resp.Diagnostics, "Could not archive the alert routing rule", err)
}

// ImportState takes the rule's id. Everything else, team_id included, is
// read from Spike, and a rule of another organisation is refused.
func (r *alertRoutingRuleResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	// A malformed id would reach Spike as a confusing server error, so it is
	// rejected before the call.
	if !validators.IsObjectID(req.ID) {
		resp.Diagnostics.AddError("Invalid import id",
			fmt.Sprintf("%q is not an alert routing rule id. Import a rule by its id: 24 lowercase hexadecimal "+
				"characters.", req.ID))
		return
	}
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// fetchedRule is what reading a rule back from Spike found.
type fetchedRule struct {
	rule   rule
	exists bool
	// notOursBecause explains why an existing rule is not this
	// organisation's to manage; it is empty when the rule is ours.
	notOursBecause string
	warnings       []string
	// storesBranches is whether Spike answered the rule's branches, which
	// every Spike API that serves them does.
	storesBranches bool
}

// fetchRule reads a rule and confirms it belongs to this organisation, so that
// an id from another organisation cannot be imported and a rule that has since
// moved to another organisation is no longer managed.
func (r *alertRoutingRuleResource) fetchRule(ctx context.Context, ruleID, priorTeamID string) (fetchedRule, error) {
	// x-team-id is sent like on every call, and on import (no team known yet)
	// the provider's own team stands in.
	headerTeamID := priorTeamID
	if headerTeamID == "" {
		headerTeamID = r.provider.DefaultTeamID
	}
	stored, found, err := r.api.readRule(ctx, ruleID, headerTeamID)
	if err != nil || !found {
		return fetchedRule{}, err
	}

	organisation := r.provider.Directory.Organization()
	if stored.Org.ID != organisation.ID {
		return fetchedRule{exists: true, notOursBecause: fmt.Sprintf(
			"Alert routing rule %s is not a rule of the %q organisation.", ruleID, organisation.Name)}, nil
	}

	current, warnings, err := ruleFromStored(stored, priorTeamID)
	if err != nil {
		return fetchedRule{}, err
	}
	if !r.provider.Directory.HasTeam(current.TeamID) {
		return fetchedRule{exists: true, notOursBecause: fmt.Sprintf(
			"Alert routing rule %s belongs to team %s, which is not a team of %q.",
			ruleID, current.TeamID, organisation.Name)}, nil
	}
	return fetchedRule{rule: current, exists: true, warnings: warnings, storesBranches: !isJSONNull(stored.Branches)}, nil
}

// confirmOwnershipBeforeWrite re-reads the rule immediately before a write
// and refuses the write unless the rule still belongs to this organisation.
// It returns the rule as stored, and whether it still exists.
//
// The write routes address the rule by id alone, so confirming ownership in
// Read is not enough on its own: an apply without a refresh (-refresh=false, or
// a provider switched to another organisation's API key), or a rule that
// changes hands between the refresh and the apply, could otherwise alter,
// disable or archive a rule this organisation no longer owns.
func (r *alertRoutingRuleResource) confirmOwnershipBeforeWrite(ctx context.Context, ruleID, teamID string, diagnostics *diag.Diagnostics) (rule, bool) {
	fetched, err := r.fetchRule(ctx, ruleID, teamID)
	switch {
	case err != nil:
		reportReadFailure(diagnostics, ruleID, err)
		return rule{}, false
	case !fetched.exists:
		return rule{}, false
	case fetched.notOursBecause != "":
		diagnostics.AddError("Refusing to change an alert routing rule this organisation does not own",
			fetched.notOursBecause+" Nothing was sent to it. Check that the provider uses the right API key; "+
				"if the rule really belongs elsewhere now, stop managing it with `terraform state rm`.")
		return rule{}, false
	}
	return fetched.rule, true
}

// saveRuleAsStored reads the rule back after a write and stores it, through
// the same mapping Read uses, in the form the plan is written in.
func (r *alertRoutingRuleResource) saveRuleAsStored(ctx context.Context, ruleID string, planned rule, state *tfsdk.State, diagnostics *diag.Diagnostics) {
	fetched, err := r.fetchRule(ctx, ruleID, planned.TeamID)
	switch {
	case err != nil:
		reportReadFailure(diagnostics, ruleID, err)
		return
	case !fetched.exists:
		diagnostics.AddError("Alert routing rule disappeared",
			fmt.Sprintf("Spike saved rule %s but it could not be read back; it may have been archived meanwhile.", ruleID))
		return
	case fetched.notOursBecause != "":
		diagnostics.AddError("Alert routing rule is no longer managed", fetched.notOursBecause)
		return
	}

	addStoredDataWarnings(diagnostics, ruleID, fetched.warnings)
	if planned.WrittenAsBranches && !fetched.storesBranches {
		diagnostics.AddError("This Spike API does not serve alert rule branches",
			fmt.Sprintf("Rule %s was written as branches, but Spike answered it without any. Write the rule with "+
				"condition_groups and actions, or use a Spike API that serves branches.", ruleID))
		return
	}
	fetched.rule.WrittenAsBranches = planned.WrittenAsBranches
	model, modelDiagnostics := modelFromRule(ctx, ruleID, fetched.rule)
	diagnostics.Append(modelDiagnostics...)
	if diagnostics.HasError() {
		return
	}
	diagnostics.Append(state.Set(ctx, model)...)
}

// applyEnabled turns the rule on or off and confirms Spike did so.
func (r *alertRoutingRuleResource) applyEnabled(ctx context.Context, ruleID string, planned rule, diagnostics *diag.Diagnostics) bool {
	enabled, err := r.api.setRuleEnabled(ctx, ruleID, planned.TeamID, planned.Enabled)
	if err != nil {
		providerdata.ReportError(diagnostics, "Could not enable or disable the alert routing rule", err)
		return false
	}
	if enabled != planned.Enabled {
		diagnostics.AddError("Spike did not change whether the rule is enabled",
			fmt.Sprintf("Asked Spike to set enabled = %t on rule %s, but it reports enabled = %t.",
				planned.Enabled, ruleID, enabled))
		return false
	}
	return true
}

// trackPartiallyCreatedRule stores the plan with the new rule's id after a
// failure that followed a successful create.
func trackPartiallyCreatedRule(ctx context.Context, plan ruleModel, ruleID string, state *tfsdk.State, diagnostics *diag.Diagnostics) {
	plan.ID = types.StringValue(ruleID)
	diagnostics.Append(state.Set(ctx, plan)...)
}

// reportCreateFailure explains a failed create. Creating is never retried:
// Spike saves the rule before it records activity and emails admins, so a
// failure after that point leaves a rule Terraform does not know about.
func reportCreateFailure(diagnostics *diag.Diagnostics, planned rule, err error) {
	if explainRuleRefusal(diagnostics, planned, err) || explainBranchesNotServed(diagnostics, planned, err) {
		return
	}
	apiError, isAPIError := client.AsAPIError(err)
	switch {
	case isAPIError && apiError.StatusCode == http.StatusForbidden:
		detail := "Spike refused to create the rule: alert rules may not be included in this organisation's " +
			"Spike subscription, or its alert rule limit is reached. Archived rules count toward that limit, so " +
			"replacing rules uses it up."
		if message := describeCreateRefusal(apiError); message != "" {
			detail += "\n\nSpike says: " + message
		}
		diagnostics.AddError("Could not create the alert routing rule", detail)
	case !isAPIError || apiError.StatusCode >= http.StatusInternalServerError:
		providerdata.ReportError(diagnostics, "Could not create the alert routing rule", fmt.Errorf(
			"%w\n\nSpike may have created the rule before failing. Look for a rule named %q in team %s in the "+
				"dashboard; if it exists, import it with `terraform import <resource address> <rule id>` (or archive it) "+
				"before applying again, or a duplicate will be created.", err, planned.Name, planned.TeamID))
	default:
		providerdata.ReportError(diagnostics, "Could not create the alert routing rule", err)
	}
}

// reportUpdateFailure explains a failed update. A refused target is checked
// first: Spike answers a target it cannot find with a 404 too, which must not
// read as the rule being gone.
func reportUpdateFailure(diagnostics *diag.Diagnostics, ruleID string, planned rule, err error) {
	if explainRuleRefusal(diagnostics, planned, err) || explainBranchesNotServed(diagnostics, planned, err) {
		return
	}
	if isRuleChangedRefusal(err) {
		addRuleChangedOutsideTerraformError(diagnostics, ruleID)
		return
	}
	if client.IsNotFound(err) {
		diagnostics.AddError("Alert routing rule no longer exists",
			fmt.Sprintf("Alert routing rule %s was archived or deleted outside Terraform after the last refresh. "+
				"Run terraform apply again: the refresh will notice, and the plan will create it anew.", ruleID))
		return
	}
	providerdata.ReportError(diagnostics, "Could not update the alert routing rule", err)
}

// explainBranchesNotServed explains a rule written as branches that Spike
// refused for having no conditions or actions: a Spike API from before
// branches reads only the one-branch form, and finds neither. Spike names
// the branch in any such refusal of a body that it reads as branches.
func explainBranchesNotServed(diagnostics *diag.Diagnostics, planned rule, err error) bool {
	apiError, isAPIError := client.AsAPIError(err)
	if !planned.WrittenAsBranches || !isAPIError || apiError.StatusCode != http.StatusBadRequest ||
		refusalDetailsOf(apiError).Branch != 0 || !strings.HasPrefix(apiError.Message, "Need atleast one") {
		return false
	}
	diagnostics.AddAttributeError(path.Root("branches"), "This Spike API does not serve alert rule branches",
		fmt.Sprintf("Spike refused the rule (%s), because it read only the one-branch form. Write the rule with "+
			"condition_groups and actions, or use a Spike API that serves branches.", apiError.Message))
	return true
}

func reportReadFailure(diagnostics *diag.Diagnostics, ruleID string, err error) {
	var unsupportedRule unsupportedRuleError
	if errors.As(err, &unsupportedRule) {
		diagnostics.AddError("Alert routing rule cannot be managed by Terraform",
			fmt.Sprintf("Rule %s cannot be represented faithfully: %s.\n\nManage this rule in the Spike dashboard. "+
				"If Terraform already tracks it, fix the rule in the dashboard or stop tracking it with "+
				"`terraform state rm`.", ruleID, err))
		return
	}
	providerdata.ReportError(diagnostics, "Could not read the alert routing rule", err)
}

func addStoredDataWarnings(diagnostics *diag.Diagnostics, ruleID string, warnings []string) {
	for _, warning := range warnings {
		diagnostics.AddWarning("Alert routing rule has stored data Spike cannot use",
			fmt.Sprintf("Rule %s: %s.", ruleID, warning))
	}
}
