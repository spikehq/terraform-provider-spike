// Package escalationpolicy provides the spike_escalation_policy resource and
// data source.
//
// Spike stores a policy's steps in a schemaless field, so this package
// validates targets itself, maps what is stored the way the escalation engine
// reads it, and handles the archive route's team requirement. See api.go for
// the request and response shapes.
package escalationpolicy

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// NewResource is the spike_escalation_policy constructor.
func NewResource() resource.Resource { return &policyResource{} }

type policyResource struct {
	provider *providerdata.Data
	api      policyAPI
}

var (
	_ resource.ResourceWithConfigure      = &policyResource{}
	_ resource.ResourceWithImportState    = &policyResource{}
	_ resource.ResourceWithModifyPlan     = &policyResource{}
	_ resource.ResourceWithValidateConfig = &policyResource{}
)

func (r *policyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_escalation_policy"
}

func (r *policyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = policySchema()
}

func (r *policyResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.provider = providerdata.From(req.ProviderData, &resp.Diagnostics)
	if r.provider != nil {
		r.api = policyAPI{client: r.provider.Client}
	}
}

// ValidateConfig checks every target against the rules of its via.
func (r *policyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var steps types.List
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("steps"), &steps)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(forEachKnownTarget(ctx, steps, func(targetPath path.Path, target targetModel) {
		validateTarget(target, targetPath, &resp.Diagnostics)
	})...)
}

// ModifyPlan settles team_id and checks the ids that only the organisation
// directory can vouch for, and the targets Spike would refuse for the policy's
// team (see policy_team_rules.go).
func (r *policyResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if r.provider == nil || req.Plan.Raw.IsNull() {
		return // not configured yet (validation), or being destroyed
	}

	r.provider.PlanTeamID(ctx, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}

	// resp.Plan carries the team_id PlanTeamID settled; req.Plan may still
	// hold it as unknown.
	var plan escalationPolicyModel
	resp.Diagnostics.Append(resp.Plan.Get(ctx, &plan)...)
	creating := req.State.Raw.IsNull()
	prior := escalationPolicyModel{TeamID: types.StringNull(), Steps: types.ListNull(stepObjectType)}
	if !creating {
		resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	}
	if resp.Diagnostics.HasError() {
		return
	}

	r.requireActiveMembers(ctx, plan.Steps, &resp.Diagnostics)
	r.checkTargetsAgainstPolicyTeam(ctx, plan, prior, creating, &resp.Diagnostics)

	if sameKnownValue(plan.ArchiveReplacementPolicyID, plan.ID) {
		resp.Diagnostics.AddAttributeError(path.Root("archive_replacement_policy_id"), "Invalid replacement policy",
			"A policy cannot be its own replacement. Name another active policy of the same team.")
	}
}

// requireActiveMembers refuses user ids that are not active members of the
// organisation. A well-formed id that is not an active member is stored but
// pages nobody for that target, so it is caught here. For telegram it is
// worse: the missing user makes the engine drop every alert of the step.
func (r *policyResource) requireActiveMembers(ctx context.Context, steps types.List, diagnostics *diag.Diagnostics) {
	type userTarget struct {
		userIDPath path.Path
		userID     string
		via        string
	}
	var userTargets []userTarget
	diagnostics.Append(forEachKnownTarget(ctx, steps, func(targetPath path.Path, target targetModel) {
		if isKnown(target.UserID) {
			userTargets = append(userTargets, userTarget{
				userIDPath: targetPath.AtName("user_id"),
				userID:     target.UserID.ValueString(),
				via:        target.Via.ValueString(),
			})
		}
	})...)
	if len(userTargets) == 0 {
		return
	}

	organisation := r.provider.Directory
	if _, err := organisation.Users(ctx); err != nil {
		providerdata.ReportError(diagnostics, "Could not check the policy's users", err)
		return
	}

	for _, target := range userTargets {
		err := organisation.RequireUser(ctx, target.userID)
		if err == nil {
			continue
		}
		detail := err.Error()
		if target.via == viaTelegram {
			detail += ".\n\nOn a telegram target this would stop Spike paging anyone else in the same step."
		}
		diagnostics.AddAttributeError(target.userIDPath, "Unknown user", detail)
	}
}

func (r *policyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan escalationPolicyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	teamID := plan.TeamID.ValueString()
	if teamID == "" {
		resp.Diagnostics.AddAttributeError(path.Root("team_id"), "Team required",
			"The policy's team is not known. Set team_id, or team_id in the provider block.")
		return
	}

	body, diagnostics := policyBodyFrom(ctx, plan, privateSlackChannels{})
	resp.Diagnostics.Append(diagnostics...)
	if resp.Diagnostics.HasError() {
		return
	}

	policyID, err := r.api.create(ctx, teamID, body)
	if err != nil {
		if !r.explainRefusedTargets(ctx, plan, err, &resp.Diagnostics) {
			r.reportCreateError(&resp.Diagnostics, plan, err)
		}
		return
	}

	// Record the id before reading the policy back. If the read fails,
	// Terraform keeps the policy in state (tainted) instead of losing track of
	// a policy that exists.
	plan.ID = types.StringValue(policyID)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	state, found, readDiagnostics := r.readPolicy(ctx, policyID, plan)
	resp.Diagnostics.Append(readDiagnostics...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !found {
		resp.Diagnostics.AddError("Escalation policy disappeared",
			fmt.Sprintf("Spike created escalation policy %s but does not return it. It may have been archived "+
				"straight away in the dashboard.", policyID))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

// reportCreateError explains a failed create. When the failure leaves open
// whether Spike saved the policy, applying again could create a second one,
// so the provider neither retries nor guesses which policy is the orphan
// (names are not unique): it says how to check and import.
func (r *policyResource) reportCreateError(diagnostics *diag.Diagnostics, plan escalationPolicyModel, err error) {
	var mayHaveSaved *createMayHaveSavedError
	if !errors.As(err, &mayHaveSaved) {
		providerdata.ReportError(diagnostics, "Could not create the escalation policy", err)
		return
	}

	diagnostics.AddError("Escalation policy may have been created", fmt.Sprintf(
		"%s\n\nSpike can fail after it has already saved a new policy. Before applying again, look in the Spike "+
			"dashboard for an escalation policy named %q in team %s. If it is there, import it instead of "+
			"creating another:\n\n  terraform import <resource address> <policy id>\n\n"+
			"Applying again without importing would create a duplicate policy.",
		err, plan.Name.ValueString(), r.describeTeam(plan.TeamID.ValueString())))
}

func (r *policyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var prior escalationPolicyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() {
		return
	}

	state, found, diagnostics := r.readPolicy(ctx, prior.ID.ValueString(), prior)
	resp.Diagnostics.Append(diagnostics...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

// readPolicy fetches the policy and maps it the way every path shares. found
// is false when Spike says the policy is gone (see policyAPI.get).
func (r *policyResource) readPolicy(ctx context.Context, policyID string, prior escalationPolicyModel) (state escalationPolicyModel, found bool, diagnostics diag.Diagnostics) {
	stored, found, err := r.api.get(ctx, policyID)
	if err != nil {
		providerdata.ReportError(&diagnostics, "Could not read the escalation policy", err)
		return prior, false, diagnostics
	}
	if !found {
		return prior, false, diagnostics
	}

	state, mappingDiagnostics := policyStateFrom(ctx, stored, prior)
	diagnostics.Append(mappingDiagnostics...)
	diagnostics.Append(needsAttentionWarning(stored)...)
	return state, true, diagnostics
}

// Update reads the policy before changing it, for two things only Spike
// knows: which teams it lists the policy in, so a policy it shares between
// teams is moved only when it has to be, and which of its Slack channels are
// legacy private ones, so they stay private (see privateSlackChannel).
func (r *policyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state escalationPolicyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	policyID := state.ID.ValueString()

	stored, found, err := r.api.get(ctx, policyID)
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not read the escalation policy before updating it", err)
		return
	}
	if !found {
		reportArchivedOutsideTerraform(&resp.Diagnostics, policyID)
		return
	}

	privateChannels := privateSlackChannelsIn(stored)
	desiredBody, diagnostics := policyBodyFrom(ctx, plan, privateChannels)
	resp.Diagnostics.Append(diagnostics...)
	currentBody, diagnostics := policyBodyFrom(ctx, state, privateChannels)
	resp.Diagnostics.Append(diagnostics...)
	if resp.Diagnostics.HasError() {
		return
	}

	// archive_replacement_policy_id exists only in Terraform. When it is the
	// only change, Spike already holds everything else and nothing is sent.
	bodyChanged := !reflect.DeepEqual(desiredBody, currentBody)
	desiredBody.TeamIDs = teamIDsToSend(plan.TeamID, state.TeamID, stored.TeamIDs)
	if bodyChanged || desiredBody.TeamIDs != nil {
		err = r.api.update(ctx, policyID, desiredBody)
		switch {
		case errors.Is(err, errPolicyArchived):
			reportArchivedOutsideTerraform(&resp.Diagnostics, policyID)
			return
		case r.explainRefusedTargets(ctx, plan, err, &resp.Diagnostics):
			return
		case err != nil:
			providerdata.ReportError(&resp.Diagnostics, "Could not update the escalation policy", err)
			return
		}
	}

	newState, found, diagnostics := r.readPolicy(ctx, policyID, plan)
	resp.Diagnostics.Append(diagnostics...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !found {
		resp.Diagnostics.AddError("Escalation policy disappeared",
			fmt.Sprintf("Escalation policy %s was archived while it was being updated.", policyID))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newState)...)
}

// reportArchivedOutsideTerraform explains an update that found the policy gone.
func reportArchivedOutsideTerraform(diagnostics *diag.Diagnostics, policyID string) {
	diagnostics.AddError("Escalation policy no longer exists",
		fmt.Sprintf("Escalation policy %s was archived or deleted outside Terraform after the last refresh. Run "+
			"terraform apply again: the refresh will notice, and the plan will create it anew.", policyID))
}

// Delete archives the policy. Spike archives only through one of the policy's
// teams, sent as x-team-id, and the policy may have moved team since the last
// refresh, so it is read first.
func (r *policyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state escalationPolicyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	policyID := state.ID.ValueString()

	stored, found, err := r.api.get(ctx, policyID)
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not read the escalation policy before archiving it", err)
		return
	}
	if !found {
		return // already archived, or gone
	}

	teamID, found := r.archivingTeam(stored, state.TeamID)
	if !found {
		resp.Diagnostics.AddError("Escalation policy cannot be archived",
			fmt.Sprintf("Spike archives a policy through one of its teams, and escalation policy %q belongs to "+
				"none of this organisation's teams. Set team_id to one of: %s, apply, then destroy again.",
				stored.Name, r.provider.Directory.DescribeTeams()))
		return
	}

	replacementPolicyID := state.ArchiveReplacementPolicyID.ValueString()
	err = r.api.archive(ctx, policyID, teamID, replacementPolicyID)

	var inUse *policyInUseError
	var replacementRejected *replacementRejectedError
	switch {
	case err == nil:
		return
	case errors.As(err, &inUse):
		resp.Diagnostics.AddError("Escalation policy is still in use", describePolicyInUse(stored.Name, inUse))
	case errors.As(err, &replacementRejected):
		resp.Diagnostics.AddAttributeError(path.Root("archive_replacement_policy_id"), "Invalid replacement policy",
			fmt.Sprintf("%s.\n\narchive_replacement_policy_id must name another active escalation policy of "+
				"team %s, the team escalation policy %q is archived through.",
				replacementRejected.Error(), r.describeTeam(teamID), stored.Name))
	case errors.Is(err, errPolicyNotInTeam):
		// The read above found the policy in this team a moment ago, so it was
		// moved or archived in between. Nothing proves it is gone.
		resp.Diagnostics.AddError("Escalation policy changed while being destroyed",
			fmt.Sprintf("Escalation policy %q was in team %s a moment ago, but Spike no longer finds it there: "+
				"it was moved or archived in the meantime. Run terraform destroy again.",
				stored.Name, r.describeTeam(teamID)))
	default:
		providerdata.ReportError(&resp.Diagnostics, "Could not archive the escalation policy", err)
	}
}

// describeTeam names a team for a diagnostic: "Platform (64a…)", or the bare id
// for a team the directory does not know.
func (r *policyResource) describeTeam(teamID string) string {
	if team, found := r.provider.Directory.Team(teamID); found {
		return fmt.Sprintf("%s (%s)", team.Name, team.ID)
	}
	return teamID
}

// archivingTeam picks the team to archive through: the state's team while the
// policy is still in it, otherwise the first of the policy's teams that
// belongs to this organisation. Only teams from the organisation directory are
// ever sent as x-team-id.
func (r *policyResource) archivingTeam(stored storedPolicy, stateTeamID types.String) (string, bool) {
	candidates := stored.TeamIDs
	if isKnown(stateTeamID) && slices.Contains(stored.TeamIDs, stateTeamID.ValueString()) {
		candidates = append([]string{stateTeamID.ValueString()}, stored.TeamIDs...)
	}
	for _, teamID := range candidates {
		if r.provider.Directory.HasTeam(teamID) {
			return teamID, true
		}
	}
	return "", false
}

// describePolicyInUse names what blocks archiving and the ways out. Archiving
// with blockers is refused because it would silently stop their alerts.
func describePolicyInUse(policyName string, inUse *policyInUseError) string {
	var blockers []string
	for _, name := range inUse.IntegrationNames {
		blockers = append(blockers, fmt.Sprintf("  - integration %q", name))
	}
	for _, name := range inUse.AlertRuleNames {
		blockers = append(blockers, fmt.Sprintf("  - alert rule %q", name))
	}
	return fmt.Sprintf("Spike refuses to archive escalation policy %q while these still send incidents to it:\n%s\n\n"+
		"Point them at another policy first; when they are managed in Terraform, referencing this policy's id "+
		"makes Terraform change them before destroying it. Alternatively set archive_replacement_policy_id to "+
		"another active policy of the same team, apply, and destroy again: Spike then moves them to that policy "+
		"before archiving this one.", policyName, strings.Join(blockers, "\n"))
}

// ImportState accepts the policy id; Read fills in everything else, team_id
// included.
func (r *policyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !validators.IsObjectID(req.ID) {
		resp.Diagnostics.AddError("Invalid import id",
			fmt.Sprintf("Expected an escalation policy id (24 lowercase hexadecimal characters), got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}
