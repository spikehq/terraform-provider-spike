// Package outboundwebhook provides the spike_outbound_webhook resource and data
// source: an HTTP endpoint Spike calls with incident details when an alert
// rule, playbook, responder or on-call schedule triggers it.
//
// A webhook lives in one team. Spike creates it in the team named in the body,
// but only finds it again through the x-team-id header, so every request for a
// webhook carries its team_id.
package outboundwebhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/spikehq/terraform-provider-spike/internal/directory"
	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
)

// NewResource is the spike_outbound_webhook constructor.
func NewResource() resource.Resource { return &webhookResource{} }

type webhookResource struct {
	provider *providerdata.Data
}

var (
	_ resource.ResourceWithConfigure   = &webhookResource{}
	_ resource.ResourceWithModifyPlan  = &webhookResource{}
	_ resource.ResourceWithImportState = &webhookResource{}
)

func (r *webhookResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_outbound_webhook"
}

func (r *webhookResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = resourceSchema()
}

func (r *webhookResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.provider = providerdata.From(req.ProviderData, &resp.Diagnostics)
}

// ModifyPlan fills team_id from the provider default and refuses a team
// outside the organisation before anything is sent.
func (r *webhookResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	r.provider.PlanTeamID(ctx, req, resp)
}

func (r *webhookResource) api() webhooksAPI {
	return webhooksAPI{client: r.provider.Client}
}

func (r *webhookResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan webhookModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Confirm the team belongs to this organisation before creating: an unknown
	// team is rejected here so the create is never attempted against a team
	// Spike cannot resolve.
	teamID := plan.TeamID.ValueString()
	if err := r.provider.Directory.RequireTeam(teamID); err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("team_id"), "Unknown team", err.Error())
		return
	}

	webhookID, err := r.api().create(ctx, teamID, buildCreateRequest(plan))
	if err != nil {
		r.reportCreateError(ctx, &resp.Diagnostics, plan, err)
		return
	}
	resp.Diagnostics.Append(r.recordOrganisation(ctx, resp.Private)...)

	document, err := r.api().get(ctx, teamID, webhookID)
	if err != nil {
		resp.Diagnostics.Append(resp.State.Set(ctx, stateForUnreadableWebhook(plan, webhookID))...)
		providerdata.ReportError(&resp.Diagnostics, "Created the outbound webhook but could not read it back",
			fmt.Errorf("webhook %s was created in team %s, then reading it failed: %w. Terraform has marked it "+
				"tainted and will replace it on the next apply", webhookID, teamID, err))
		return
	}

	state, diagnostics := flattenWebhook(document, teamID)
	resp.Diagnostics.Append(diagnostics...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

// reportCreateError explains a failed create. A create can persist the webhook
// even when the request then returns an error, so a failed create may still
// have left a live webhook behind; the provider never retries (a retry would
// duplicate it) and instead tells the user what to import.
func (r *webhookResource) reportCreateError(ctx context.Context, diagnostics *diag.Diagnostics, plan webhookModel, err error) {
	var unavailable *featureUnavailableError
	if errors.As(err, &unavailable) {
		diagnostics.AddError("Outbound webhooks are not available",
			fmt.Sprintf("Spike refused to create the webhook: %s.\n\nOutbound webhooks need an active "+
				"organisation on the Business plan or higher. Webhooks that already exist can still be read, "+
				"changed and archived.", strings.TrimSuffix(unavailable.Reason, ".")))
		return
	}

	if !writeMayHaveHappened(err) {
		providerdata.ReportError(diagnostics, "Could not create the outbound webhook", err)
		return
	}

	teamID := plan.TeamID.ValueString()
	advice := "Spike saves a webhook before the last steps of creating it, so it may exist even though this " +
		"request failed. Check the team's outbound webhooks in the dashboard before applying again, which " +
		"would create a duplicate. If it is there, import it:\n\n" +
		fmt.Sprintf("  terraform import <resource address> %s/<webhook id>", teamID)

	webhooks, listErr := r.api().list(ctx, teamID)
	if listErr == nil {
		if orphanIDs := likelyOrphanIDs(webhooks, plan.Name.ValueString(), plan.URL.ValueString()); len(orphanIDs) > 0 {
			advice = fmt.Sprintf("Spike saved the webhook before this request failed: webhook %s in team %s "+
				"matches this configuration. Import it instead of applying again, which would create a duplicate:\n\n",
				strings.Join(orphanIDs, ", "), teamID)
			for _, orphanID := range orphanIDs {
				advice += fmt.Sprintf("  terraform import <resource address> %s/%s\n", teamID, orphanID)
			}
		}
	}
	diagnostics.AddError("Could not create the outbound webhook", err.Error()+"\n\n"+advice)
}

func (r *webhookResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state webhookModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	teamID := state.TeamID.ValueString()
	webhookID := state.ID.ValueString()

	if !r.isRecordedInThisOrganisation(ctx, req.Private, webhookID, &resp.Diagnostics) {
		return
	}
	if !r.provider.Directory.HasTeam(teamID) {
		r.readWithoutItsTeam(ctx, state, resp)
		return
	}

	document, err := r.api().get(ctx, teamID, webhookID)
	if errors.Is(err, errWebhookNotFound) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not read the outbound webhook", err)
		return
	}
	r.storeReadWebhook(ctx, document, teamID, resp)
}

// readWithoutItsTeam reads a webhook whose team is no longer one of the
// organisation's teams. Read has already confirmed the webhook was recorded in
// this organisation, so its team was deleted. Reading through a deleted team
// returns a server error rather than a not-found, which would otherwise fail
// every plan until someone ran `terraform state rm`, and the team's id is no
// longer ours, so the provider asks through the organisation's remaining teams
// instead:
//
//   - deleting a team archives only the webhooks it owned alone and detaches it
//     from shared ones, so a webhook still found through another team is live,
//     and is tracked through that team from now on;
//   - a webhook found through no team was archived along with its team, and is
//     removed from state like any other archived webhook.
func (r *webhookResource) readWithoutItsTeam(ctx context.Context, state webhookModel, resp *resource.ReadResponse) {
	formerTeamID := state.TeamID.ValueString()
	webhookID := state.ID.ValueString()
	organisationName := r.provider.Directory.Organization().Name

	for _, team := range r.teamsToSearch() {
		document, err := r.api().get(ctx, team.ID, webhookID)
		if errors.Is(err, errWebhookNotFound) {
			continue
		}
		if err != nil {
			providerdata.ReportError(&resp.Diagnostics, "Could not read the outbound webhook", err)
			return
		}
		resp.Diagnostics.AddWarning("Outbound webhook is now tracked through another team",
			fmt.Sprintf("Team %s is no longer a team of organisation %q; it was probably deleted. Webhook %s is "+
				"still shared with team %s (%s), so Terraform now tracks it through that team. If the configuration "+
				"sets team_id to the old team, change it to %q or remove it.",
				formerTeamID, organisationName, webhookID, team.Name, team.ID, team.ID))
		r.storeReadWebhook(ctx, document, team.ID, resp)
		return
	}

	resp.Diagnostics.AddWarning("Outbound webhook's team was deleted",
		fmt.Sprintf("Team %s is no longer a team of organisation %q, and webhook %s cannot be found through any of "+
			"the organisation's teams. Deleting a team archives the webhooks that belonged only to it, so Terraform "+
			"no longer manages this webhook. To keep a webhook, give this resource an existing team_id (or none, to "+
			"use the provider's team) and Terraform will create it there.", formerTeamID, organisationName, webhookID))
	resp.State.RemoveResource(ctx)
}

// teamsToSearch lists the organisation's teams, the provider's default team
// first, so a webhook shared with several teams is tracked through the team a
// configuration without team_id would use.
func (r *webhookResource) teamsToSearch() []directory.Team {
	var defaultTeams, otherTeams []directory.Team
	for _, team := range r.provider.Directory.Teams() {
		if team.ID == r.provider.DefaultTeamID {
			defaultTeams = append(defaultTeams, team)
		} else {
			otherTeams = append(otherTeams, team)
		}
	}
	return append(defaultTeams, otherTeams...)
}

// storeReadWebhook sets the state of a webhook read through teamID, and records
// the organisation it was read in.
func (r *webhookResource) storeReadWebhook(ctx context.Context, document webhookDocument, teamID string, resp *resource.ReadResponse) {
	refreshed, diagnostics := flattenWebhook(document, teamID)
	resp.Diagnostics.Append(diagnostics...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, refreshed)...)
	resp.Diagnostics.Append(r.recordOrganisation(ctx, resp.Private)...)
}

func (r *webhookResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state webhookModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	teamID := state.TeamID.ValueString()
	webhookID := state.ID.ValueString()

	// Confirm the webhook belongs to this organisation before updating, so an
	// update is never sent for a webhook that is not ours.
	if !r.isRecordedInThisOrganisation(ctx, req.Private, webhookID, &resp.Diagnostics) {
		return
	}

	err := r.api().update(ctx, teamID, webhookID, buildUpdateRequest(plan))
	if errors.Is(err, errWebhookNotFound) {
		reportVanishedWebhook(&resp.Diagnostics, webhookID)
		return
	}
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not update the outbound webhook", err)
		return
	}

	// The update response does not return the record, and an update can even
	// succeed against an already-archived webhook, so only a fresh read tells
	// us what Spike now holds.
	document, err := r.api().get(ctx, teamID, webhookID)
	if errors.Is(err, errWebhookNotFound) {
		reportVanishedWebhook(&resp.Diagnostics, webhookID)
		return
	}
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Updated the outbound webhook but could not read it back", err)
		return
	}

	updated, diagnostics := flattenWebhook(document, teamID)
	resp.Diagnostics.Append(diagnostics...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, updated)...)
}

func reportVanishedWebhook(diagnostics *diag.Diagnostics, webhookID string) {
	diagnostics.AddError("Outbound webhook no longer exists",
		fmt.Sprintf("Webhook %s was archived or deleted outside Terraform while this change was being applied. "+
			"Run terraform plan again: the refresh will notice it is gone and plan to create it.", webhookID))
}

// Delete archives the webhook; Spike has no hard delete. Archived webhooks keep
// firing from alert rules and playbooks that still reference them, which the
// schema description tells users.
func (r *webhookResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state webhookModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	teamID := state.TeamID.ValueString()
	webhookID := state.ID.ValueString()

	// Confirm the webhook belongs to this organisation before archiving, so an
	// archive is never sent for a webhook that is not ours.
	if !r.isRecordedInThisOrganisation(ctx, req.Private, webhookID, &resp.Diagnostics) {
		return
	}

	err := r.api().archive(ctx, teamID, webhookID)
	if err == nil {
		return
	}
	if !writeMayHaveHappened(err) {
		providerdata.ReportError(&resp.Diagnostics, "Could not archive the outbound webhook", err)
		return
	}

	// The archive may have persisted even though the request failed: look again.
	if !r.provider.Directory.HasTeam(teamID) {
		providerdata.ReportError(&resp.Diagnostics, "Could not archive the outbound webhook", fmt.Errorf(
			"%w\n\nThe webhook's team %s no longer exists, so the provider cannot check whether the archive "+
				"was saved. If the webhook is gone from the dashboard, run terraform state rm on this resource",
			err, teamID))
		return
	}
	_, confirmErr := r.api().get(ctx, teamID, webhookID)
	if errors.Is(confirmErr, errWebhookNotFound) {
		return
	}
	providerdata.ReportError(&resp.Diagnostics, "Could not archive the outbound webhook", err)
}

// ImportState accepts "<webhook_id>" (provider team) or "<team_id>/<webhook_id>".
func (r *webhookResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	teamID, webhookID, err := parseImportID(req.ID, r.provider.DefaultTeamID)
	if err != nil {
		resp.Diagnostics.AddError("Invalid import id", err.Error())
		return
	}
	if err := r.provider.Directory.RequireTeam(teamID); err != nil {
		resp.Diagnostics.AddError("Unknown team", err.Error())
		return
	}

	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), webhookID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("team_id"), teamID)...)
}

// The organisation a webhook belongs to is recorded in the resource's private
// state, because a team missing from the directory does not by itself say what
// happened. A deleted team and a team of another organisation look the same
// there: the directory only lists the API key's own teams. The second case is
// what an API key swapped for another organisation's looks like. Without this
// record the provider could read or change a webhook that is not ours, or
// forget one and create a duplicate. Comparing the recorded organisation with
// the key's own tells the two cases apart without ever sending an id that is
// not ours.
const organisationKey = "organisation"

// recordedOrganisation is the private state entry under organisationKey.
type recordedOrganisation struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// privateState is the part of the framework's per-resource private state this
// resource uses. The framework's own type lives in an internal package, so it
// cannot be named here.
type privateState interface {
	GetKey(ctx context.Context, key string) ([]byte, diag.Diagnostics)
	SetKey(ctx context.Context, key string, value []byte) diag.Diagnostics
}

// recordOrganisation records the API key's organisation as the webhook's.
// Create calls it once Spike has saved the webhook, and Read after every
// successful read.
func (r *webhookResource) recordOrganisation(ctx context.Context, private privateState) diag.Diagnostics {
	organisation := r.provider.Directory.Organization()
	encoded, err := json.Marshal(recordedOrganisation{ID: organisation.ID, Name: organisation.Name})
	if err != nil {
		var diagnostics diag.Diagnostics
		diagnostics.AddError("Could not record the webhook's organisation", err.Error())
		return diagnostics
	}
	return private.SetKey(ctx, organisationKey, encoded)
}

// isRecordedInThisOrganisation reports whether the webhook may be read or
// changed with the provider's API key. When the webhook was recorded in
// another organisation, it adds an error and returns false, and the caller
// must not contact Spike about the webhook. A webhook with no record, from a
// state written before the provider kept one, is allowed.
func (r *webhookResource) isRecordedInThisOrganisation(ctx context.Context, private privateState, webhookID string, diagnostics *diag.Diagnostics) bool {
	encoded, readDiagnostics := private.GetKey(ctx, organisationKey)
	diagnostics.Append(readDiagnostics...)
	if readDiagnostics.HasError() {
		return false
	}
	if len(encoded) == 0 {
		return true
	}
	var recorded recordedOrganisation
	if err := json.Unmarshal(encoded, &recorded); err != nil || recorded.ID == "" {
		return true // an unreadable record proves nothing either way
	}

	current := r.provider.Directory.Organization()
	if recorded.ID == current.ID {
		return true
	}
	diagnostics.AddError("Outbound webhook belongs to another organisation",
		fmt.Sprintf("Terraform manages webhook %s in organisation %q (%s), but the provider's API key belongs to "+
			"organisation %q (%s). The provider did not contact Spike about this webhook, so that it cannot "+
			"read or change a webhook of another organisation by mistake.\n\nCheck the provider's api_key (or "+
			"SPIKE_API_KEY). To stop managing this webhook from this configuration instead, run terraform state rm "+
			"on it.",
			webhookID, recorded.Name, recorded.ID, current.Name, current.ID))
	return false
}
