// Package integration provides the spike_integration resource and the
// spike_integration and spike_integration_types data sources.
//
// An integration is an inbound alert source: monitoring tools send events to
// its webhook URL (or email address), and Spike turns them into incidents on
// the linked service, paged through the linked escalation policy.
package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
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

// NewResource is the spike_integration constructor.
func NewResource() resource.Resource { return &integrationResource{} }

type integrationResource struct {
	provider *providerdata.Data
	api      integrationAPI
}

var (
	_ resource.ResourceWithConfigure   = &integrationResource{}
	_ resource.ResourceWithImportState = &integrationResource{}
	_ resource.ResourceWithModifyPlan  = &integrationResource{}
)

// tokenPattern matches an integration token: 10 random bytes in lowercase hex.
// The dashboard shows it in its URLs.
var tokenPattern = regexp.MustCompile(`^[0-9a-f]{20}$`)

func (r *integrationResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_integration"
}

func (r *integrationResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = resourceSchema()
}

func (r *integrationResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.provider = providerdata.From(req.ProviderData, &resp.Diagnostics)
	if r.provider != nil {
		r.api = integrationAPI{client: r.provider.Client}
	}
}

// ModifyPlan fills in team_id, checks a new slug against the type catalog,
// marks the values derived from the slug as unknown when it changes, and warns
// when name or description is removed from the configuration (Spike cannot
// clear either).
func (r *integrationResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if r.provider == nil || req.Plan.Raw.IsNull() {
		return // provider not configured yet (validation), or the integration is being destroyed
	}

	r.provider.PlanTeamID(ctx, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}

	var plan, config integrationModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	creating := req.State.Raw.IsNull()
	var state integrationModel
	if !creating {
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	slugChanged := !creating && !plan.Slug.Equal(state.Slug)
	if !plan.Slug.IsUnknown() && (creating || slugChanged) {
		r.checkSlugIsInCatalog(ctx, plan.Slug.ValueString(), &resp.Diagnostics)
	}

	// A slug change re-derives the type name and whether the integration
	// receives email; the token and so the webhook URL stay the same.
	if slugChanged {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("type_name"), types.StringUnknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("email_address"), types.StringUnknown())...)
	}

	if !creating {
		lastApplied, diagnostics := readConfiguredText(ctx, req.Private)
		resp.Diagnostics.Append(diagnostics...)
		resp.Diagnostics.Append(unclearableTextWarnings(config, state, lastApplied)...)
	}
}

// checkSlugIsInCatalog fails the plan when create or update would reject the
// slug, with a hint when the value is a catalog entry's display slug.
func (r *integrationResource) checkSlugIsInCatalog(ctx context.Context, slug string, diagnostics *diag.Diagnostics) {
	catalog, err := r.api.availableTypes(ctx)
	if err != nil {
		providerdata.ReportError(diagnostics, "Could not read Spike's integration types", err)
		return
	}
	if problem := slugProblem(slug, catalog); problem != "" {
		diagnostics.AddAttributeError(path.Root("slug"), "Unknown integration type", problem)
	}
}

func (r *integrationResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan, config integrationModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// team_id may have been unknown at plan time (taken from another
	// resource), so check it again now that it is known: the provider confirms
	// the team belongs to this organisation before sending it.
	if err := r.provider.Directory.RequireTeam(plan.TeamID.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("team_id"), "Unknown team", err.Error())
		return
	}

	created, err := r.api.create(ctx, newCreateRequest(plan))
	if err != nil {
		reportCreateFailure(&resp.Diagnostics, plan, err)
		return
	}

	// The integration exists from here on. Record it at once, so that if a
	// follow-up call fails Terraform still tracks it (as tainted) rather than
	// leaving an orphan with a live webhook.
	r.setState(ctx, created, approximateInexactSettings, &resp.State, &resp.Diagnostics)
	resp.Diagnostics.Append(writeConfiguredText(ctx, resp.Private, configuredTextOf(config))...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Create ignores disableIncidentSuppression, so it takes a follow-up update.
	if plan.DisableIncidentSuppression.ValueBool() {
		suppression := updateRequest{DisableIncidentSuppression: plan.DisableIncidentSuppression.ValueBoolPointer()}
		if !r.update(ctx, created.ID, suppression, &resp.Diagnostics) {
			addFollowUpFailureHint(&resp.Diagnostics, created.ID)
			return
		}
	}

	record, err := r.ensureEnabled(ctx, created.ID, plan.Enabled.ValueBool())
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not set whether the new integration is enabled", err)
		addFollowUpFailureHint(&resp.Diagnostics, created.ID)
		return
	}

	r.setState(ctx, record, approximateInexactSettings, &resp.State, &resp.Diagnostics)
}

// reportCreateFailure explains a failed create. Create saves the integration
// before an awaited organisation update, and nothing makes create idempotent,
// so a server error or a lost response can leave an integration Terraform does
// not know about. Applying again would create a second one.
func reportCreateFailure(diagnostics *diag.Diagnostics, plan integrationModel, err error) {
	providerdata.ReportError(diagnostics, "Could not create the integration", err)
	if !mayHaveBeenApplied(err) {
		return
	}

	description := fmt.Sprintf("a %q integration", plan.Slug.ValueString())
	if !plan.Name.IsUnknown() && !plan.Name.IsNull() {
		description = fmt.Sprintf("a %q integration named %q", plan.Slug.ValueString(), plan.Name.ValueString())
	}
	diagnostics.AddError("The integration may have been created anyway",
		fmt.Sprintf("Spike can fail after saving a new integration. Before applying again, look for %s in "+
			"the Spike dashboard. If it is there, import it instead of creating another one:\n\n"+
			"  terraform import <resource address> <integration id>\n\n"+
			"The spike_integration data source finds the id by name. The token in the integration's "+
			"dashboard URL is accepted too, but Terraform prints the import id in its output, and the "+
			"token is a secret.", description))
}

func addFollowUpFailureHint(diagnostics *diag.Diagnostics, integrationID string) {
	diagnostics.AddError("The integration was created but is not fully configured",
		fmt.Sprintf("Spike created integration %s, and Terraform has saved it as tainted. Run terraform "+
			"apply again to replace it, or run terraform untaint on it and apply to finish configuring it "+
			"in place (which keeps its webhook URL).", integrationID))
}

func (r *integrationResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state integrationModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	record, found, err := r.api.get(ctx, state.ID.ValueString())
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not read the integration", err)
		return
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}
	if record.Slug == uptimeSlug {
		resp.Diagnostics.AddError("Uptime monitors are not integrations",
			fmt.Sprintf("Integration %s is one of Spike's own uptime monitors, which Spike creates and "+
				"archives itself. spike_integration cannot manage it.", record.ID))
		return
	}

	r.setState(ctx, record, rewriteInexactSettings, &resp.State, &resp.Diagnostics)
}

func (r *integrationResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state, config integrationModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// resp.State starts out as the prior state, so a failure part-way through
	// leaves Terraform tracking the integration; refreshAfterFailure then
	// replaces it with what Spike holds.
	integrationID := state.ID.ValueString()

	request := newUpdateRequest(plan, state)
	if !request.isEmpty() && !r.update(ctx, integrationID, request, &resp.Diagnostics) {
		r.refreshAfterFailure(ctx, integrationID, &resp.State)
		return
	}

	record, err := r.ensureEnabled(ctx, integrationID, plan.Enabled.ValueBool())
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not set whether the integration is enabled", err)
		r.refreshAfterFailure(ctx, integrationID, &resp.State)
		return
	}

	r.setState(ctx, record, approximateInexactSettings, &resp.State, &resp.Diagnostics)
	resp.Diagnostics.Append(writeConfiguredText(ctx, resp.Private, configuredTextOf(config))...)
}

// update sends an update and reconciles an ambiguous failure: when the API
// answers 5xx or not at all, the change may be saved anyway, so a fresh read
// decides. It reports whether the change is in place.
func (r *integrationResource) update(ctx context.Context, integrationID string, request updateRequest, diagnostics *diag.Diagnostics) bool {
	err := r.api.update(ctx, integrationID, request)
	if err == nil {
		return true
	}
	if client.IsNotFound(err) {
		diagnostics.AddError("Integration no longer exists",
			fmt.Sprintf("Integration %s was archived outside Terraform after the last refresh. Run terraform "+
				"apply again: the refresh will notice, and the plan will create it anew.", integrationID))
		return false
	}

	if mayHaveBeenApplied(err) {
		record, found, readErr := r.api.get(ctx, integrationID)
		if readErr == nil && found && updateWasApplied(request, record) {
			diagnostics.AddWarning("Spike reported an error after saving the change",
				fmt.Sprintf("%s\n\nA fresh read shows the change was saved, so Terraform treats it as applied.", err))
			return true
		}
	}

	providerdata.ReportError(diagnostics, "Could not update the integration", err)
	return false
}

// ensureEnabled makes the integration enabled or disabled and returns it as it
// stands afterwards.
//
// The only way to change it is a toggle (see integrationAPI.toggleEnabled), so
// this reads the current value, toggles only when it differs, and reads again
// to confirm. It never toggles twice: if the confirmation still disagrees,
// someone else is flipping it too, and a second toggle could undo their change
// as easily as fix ours. A toggle whose answer was lost is judged the same way,
// by the confirming read.
func (r *integrationResource) ensureEnabled(ctx context.Context, integrationID string, wantEnabled bool) (integrationRecord, error) {
	unlock := r.provider.Lock("integration:" + integrationID)
	defer unlock()

	current, err := r.readExisting(ctx, integrationID)
	if err != nil {
		return integrationRecord{}, err
	}
	if isEnabled(current) == wantEnabled {
		return current, nil
	}

	toggleErr := r.api.toggleEnabled(ctx, integrationID)
	if toggleErr != nil && !mayHaveBeenApplied(toggleErr) {
		return integrationRecord{}, toggleErr
	}

	confirmed, err := r.readExisting(ctx, integrationID)
	if err != nil {
		return integrationRecord{}, err
	}
	if isEnabled(confirmed) != wantEnabled {
		if toggleErr != nil {
			return integrationRecord{}, toggleErr
		}
		return integrationRecord{}, fmt.Errorf("Spike accepted the change, but the integration is still %s. "+
			"Something else may be changing it at the same time; check the dashboard and apply again",
			enabledWord(!wantEnabled))
	}
	return confirmed, nil
}

func enabledWord(enabled bool) string {
	if enabled {
		return "enabled"
	}
	return "disabled"
}

// readExisting reads an integration that must exist, turning "not found" into
// an error that says what happened.
func (r *integrationResource) readExisting(ctx context.Context, integrationID string) (integrationRecord, error) {
	record, found, err := r.api.get(ctx, integrationID)
	if err != nil {
		return integrationRecord{}, err
	}
	if !found {
		return integrationRecord{}, fmt.Errorf("integration %s was archived outside Terraform while it was being "+
			"changed. Run terraform apply again to re-create it", integrationID)
	}
	return record, nil
}

// refreshAfterFailure replaces the prior state with what Spike holds now, when
// it can, so that the next plan starts from the truth. It never adds errors:
// the caller has already reported the failure that matters.
func (r *integrationResource) refreshAfterFailure(ctx context.Context, integrationID string, state *tfsdk.State) {
	record, found, err := r.api.get(ctx, integrationID)
	if err != nil || !found {
		return
	}
	var ignored diag.Diagnostics
	r.setState(ctx, record, rewriteInexactSettings, state, &ignored)
}

func (r *integrationResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state integrationModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	integrationID := state.ID.ValueString()

	token := state.Token.ValueString()
	if token == "" {
		record, found, err := r.api.get(ctx, integrationID)
		if err != nil {
			providerdata.ReportError(&resp.Diagnostics, "Could not read the integration to archive it", err)
			return
		}
		if !found {
			return // already archived
		}
		token = record.Token
	}

	err := r.api.archive(ctx, token)
	if err == nil {
		return
	}

	// Archive saves the archive flag before looking up the escalation policy
	// and the team for its emails, and can fail after saving when either is
	// gone. A fresh read tells whether the archive went through.
	if mayHaveBeenApplied(err) {
		_, found, readErr := r.api.get(ctx, integrationID)
		if readErr == nil && !found {
			resp.Diagnostics.AddWarning("Spike reported an error after archiving the integration",
				fmt.Sprintf("%s\n\nA fresh read shows the integration is archived, so the destroy succeeded. "+
					"Spike may not have sent its usual archive emails.", err))
			return
		}
	}
	providerdata.ReportError(&resp.Diagnostics, "Could not archive the integration", err)
}

// ImportState accepts the integration's id or its token. The token is what
// the dashboard shows in integration URLs; it is resolved to the id at once,
// so that the secret never becomes the Terraform id. Terraform itself still
// prints the import id ("Importing from ID ...", "Preparing import... [id=...]"),
// which is why the documentation steers users to the id.
func (r *integrationResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	identifier := strings.TrimSpace(req.ID)

	switch {
	case validators.IsObjectID(identifier):
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), identifier)...)

	case tokenPattern.MatchString(identifier):
		record, found, err := r.api.getByToken(ctx, identifier)
		if err != nil {
			providerdata.ReportError(&resp.Diagnostics, "Could not look up the integration by its token", err)
			return
		}
		if !found {
			resp.Diagnostics.AddError("Integration not found",
				"No active integration of this organisation has that token. Archived integrations cannot "+
					"be imported; restore them in the Spike dashboard first.")
			return
		}
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), record.ID)...)

	default:
		resp.Diagnostics.AddError("Invalid import id",
			"Import an integration by its id (24 hexadecimal characters) or by its token (the 20 hexadecimal characters "+
				"after /integrations/ in the integration's dashboard URL).")
	}
}

// setState maps a record through integrationFromRecord and stores it. Reads
// of what Spike holds (Read, and the refresh after a failed update) pass
// rewriteInexactSettings so that the next plan corrects a value Terraform
// cannot hold; Create and Update pass approximateInexactSettings, because
// they must store the planned value.
func (r *integrationResource) setState(ctx context.Context, record integrationRecord, inexact inexactSettingHandling, state *tfsdk.State, diagnostics *diag.Diagnostics) {
	model, warnings := integrationFromRecord(record, r.provider.HooksURL, inexact)
	diagnostics.Append(warnings...)
	diagnostics.Append(state.Set(ctx, model)...)
}

// privateState is the part of the framework's private-state API this resource
// uses; the request and response types of every CRUD method provide it.
type privateState interface {
	GetKey(ctx context.Context, key string) ([]byte, diag.Diagnostics)
	SetKey(ctx context.Context, key string, value []byte) diag.Diagnostics
}

func readConfiguredText(ctx context.Context, private privateState) (configuredText, diag.Diagnostics) {
	var lastApplied configuredText
	encoded, diagnostics := private.GetKey(ctx, configuredTextPrivateKey)
	if diagnostics.HasError() || len(encoded) == 0 {
		return lastApplied, diagnostics
	}
	// An unreadable record only means the removal warning is not shown; it
	// must never fail a plan.
	if err := json.Unmarshal(encoded, &lastApplied); err != nil {
		return configuredText{}, diagnostics
	}
	return lastApplied, diagnostics
}

func writeConfiguredText(ctx context.Context, private privateState, configured configuredText) diag.Diagnostics {
	encoded, err := json.Marshal(configured)
	if err != nil {
		var diagnostics diag.Diagnostics
		diagnostics.AddError("Could not record the configuration", err.Error())
		return diagnostics
	}
	return private.SetKey(ctx, configuredTextPrivateKey, encoded)
}
