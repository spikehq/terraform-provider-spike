package oncallschedule

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/client"
	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// NewResource is the spike_oncall_schedule constructor.
func NewResource() resource.Resource { return &scheduleResource{} }

type scheduleResource struct {
	provider *providerdata.Data
	api      scheduleAPI
}

var (
	_ resource.ResourceWithConfigure      = &scheduleResource{}
	_ resource.ResourceWithImportState    = &scheduleResource{}
	_ resource.ResourceWithModifyPlan     = &scheduleResource{}
	_ resource.ResourceWithValidateConfig = &scheduleResource{}
)

func (r *scheduleResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_oncall_schedule"
}

func (r *scheduleResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = resourceSchema()
}

func (r *scheduleResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.provider = providerdata.From(req.ProviderData, &resp.Diagnostics)
	if r.provider != nil {
		r.api = scheduleAPI{client: r.provider.Client}
	}
}

// ValidateConfig checks the cross-field rules Spike does not enforce: a
// handoff_day only makes sense for a weekly rotation, and a restriction uses
// either from/to (daily) or windows (weekly), never both.
func (r *scheduleResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config resourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() || config.Layers.IsNull() || config.Layers.IsUnknown() {
		return
	}
	for index, element := range config.Layers.Elements() {
		layer, isObject := element.(types.Object)
		if !isObject || layer.IsNull() || layer.IsUnknown() {
			continue
		}
		layerPath := path.Root("layers").AtListIndex(index)
		validateRotationConfig(layerPath, layer.Attributes()["rotation"], &resp.Diagnostics)
		validateRestrictionConfig(layerPath, layer.Attributes()["restriction"], &resp.Diagnostics)
	}
}

// validateRotationConfig refuses a handoff_day on a non-weekly rotation.
func validateRotationConfig(layerPath path.Path, value attr.Value, diagnostics *diag.Diagnostics) {
	rotation, isObject := value.(types.Object)
	if !isObject || rotation.IsNull() || rotation.IsUnknown() {
		return
	}
	unit, unitKnown := knownStringValue(rotation.Attributes()["unit"])
	_, handoffDaySet := knownStringValue(rotation.Attributes()["handoff_day"])
	if handoffDaySet && unitKnown && unit != rotationUnitWeeks {
		diagnostics.AddAttributeError(layerPath.AtName("rotation").AtName("handoff_day"),
			"handoff_day applies only to weekly rotations",
			"handoff_day can be set only when unit is \"weeks\"; Spike silently drops it for every other unit. "+
				"Remove handoff_day, or set unit = \"weeks\".")
	}
}

// validateRestrictionConfig refuses mixing daily (from/to) and weekly (windows)
// restriction fields.
func validateRestrictionConfig(layerPath path.Path, value attr.Value, diagnostics *diag.Diagnostics) {
	restriction, isObject := value.(types.Object)
	if !isObject || restriction.IsNull() || restriction.IsUnknown() {
		return
	}
	attributes := restriction.Attributes()
	restrictionType, typeKnown := knownStringValue(attributes["type"])
	if !typeKnown {
		return
	}
	restrictionPath := layerPath.AtName("restriction")
	windows, _ := attributes["windows"].(types.List)
	hasWindows := !windows.IsNull() && !windows.IsUnknown()

	switch restrictionType {
	case restrictionDaily:
		if isNullValue(attributes["from"]) {
			diagnostics.AddAttributeError(restrictionPath.AtName("from"), "Missing required attribute",
				"A daily restriction requires from.")
		}
		if isNullValue(attributes["to"]) {
			diagnostics.AddAttributeError(restrictionPath.AtName("to"), "Missing required attribute",
				"A daily restriction requires to.")
		}
		if hasWindows {
			diagnostics.AddAttributeError(restrictionPath.AtName("windows"), "Attribute does not apply",
				"windows applies only to a weekly restriction. A daily restriction uses from and to.")
		}
	case restrictionWeekly:
		if !hasWindows && !windows.IsUnknown() {
			diagnostics.AddAttributeError(restrictionPath.AtName("windows"), "Missing required attribute",
				"A weekly restriction requires at least one window.")
		}
		if !isNullValue(attributes["from"]) {
			diagnostics.AddAttributeError(restrictionPath.AtName("from"), "Attribute does not apply",
				"from applies only to a daily restriction. A weekly restriction uses windows.")
		}
		if !isNullValue(attributes["to"]) {
			diagnostics.AddAttributeError(restrictionPath.AtName("to"), "Attribute does not apply",
				"to applies only to a daily restriction. A weekly restriction uses windows.")
		}
	}
}

// ModifyPlan fills in team_id and, on an update, warns which layers a plan will
// regenerate. Every layer write makes Spike rebuild that layer's shifts, which
// pages whoever the layer currently has on call.
//
// It also checks each layer's positions against its users, including the
// positions a layer keeps from Spike when the configuration leaves them unset,
// which only the plan knows.
func (r *scheduleResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	r.provider.PlanTeamID(ctx, req, resp)
	if r.provider == nil || req.Plan.Raw.IsNull() || resp.Diagnostics.HasError() {
		return // not configured, or a destroy
	}

	var plan, config resourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// The diagnostics are ignored: these are checks of known values only, and a
	// plan with an unknown user id (from a data source not yet read) must not
	// fail here.
	planned, _ := scheduleFromModel(ctx, plan)
	configured, _ := scheduleFromModel(ctx, config)
	checkLayerPositions(planned, configured, &resp.Diagnostics)

	if req.State.Raw.IsNull() {
		return // a create: no regeneration to warn about
	}
	var state resourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	current, _ := scheduleFromModel(ctx, state)
	warnRegeneratedLayers(current, planned, &resp.Diagnostics)
	warnKeptPositions(current, planned, configured, &resp.Diagnostics)
}

// checkLayerPositions refuses, before anything is written, the positions Spike
// would refuse: more people on call at once than the layer has users, and more
// position names than people on call at once. Names are checked only where the
// configuration sets them, as Spike checks only the names a write sends: a
// layer that lowers its concurrency keeps its stored names for when the
// positions come back.
func checkLayerPositions(planned, configured schedule, diagnostics *diag.Diagnostics) {
	for index, layer := range planned.Layers {
		layerPath := path.Root("layers").AtListIndex(index)
		concurrency := layer.Positions.Concurrency
		if concurrency == nil {
			continue
		}
		users := len(layer.Users)
		if *concurrency > defaultConcurrency && users > 0 && *concurrency > int64(users) {
			diagnostics.AddAttributeError(layerPath.AtName("concurrency"), "Too few users for the concurrency",
				fmt.Sprintf("Layer %d puts %d people on call at once but has %d users, and Spike needs at least "+
					"as many users as people on call. Add users or lower concurrency. A layer that leaves "+
					"concurrency unset keeps the value Spike stores for it.", index, *concurrency, users))
		}
		configuredNames := index < len(configured.Layers) && configured.Layers[index].Positions.Labels != nil
		if configuredNames && int64(len(layer.Positions.Labels)) > *concurrency {
			diagnostics.AddAttributeError(layerPath.AtName("position_labels"), "Too many position names",
				fmt.Sprintf("Layer %d names %d positions but puts %d people on call at once. Name at most "+
					"concurrency positions.", index, len(layer.Positions.Labels), *concurrency))
		}
	}
}

// warnKeptPositions warns when a layer whose users change keeps several people
// on call only because Spike stores that for the layer at its place in the
// list, which is what happens when a layer before it is removed or the layers
// are reordered.
func warnKeptPositions(current, planned, configured schedule, diagnostics *diag.Diagnostics) {
	common := min(len(current.Layers), len(planned.Layers), len(configured.Layers))
	for index := 0; index < common; index++ {
		stored, plannedLayer := current.Layers[index], planned.Layers[index]
		concurrencyUnset := configured.Layers[index].Positions.Concurrency == nil
		storedConcurrency := stored.Positions.Concurrency
		keepsSeveral := storedConcurrency != nil && *storedConcurrency > defaultConcurrency
		if concurrencyUnset && keepsSeveral && !slices.Equal(stored.Users, plannedLayer.Users) {
			diagnostics.AddAttributeWarning(path.Root("layers").AtListIndex(index).AtName("concurrency"),
				fmt.Sprintf("Layer %d keeps %d people on call at once", index, *storedConcurrency),
				fmt.Sprintf("This layer's users change, and concurrency is not set, so it keeps the %d people "+
					"on call at once that Spike stores for the layer at this place. Layers are matched by "+
					"their place in the list: if a layer before it was removed or the layers were reordered, "+
					"set concurrency (and position_labels and position_handoff) on this layer.", *storedConcurrency))
		}
	}
}

// warnRegeneratedLayers warns about each layer a plan edits, adds or removes.
func warnRegeneratedLayers(current, planned schedule, diagnostics *diag.Diagnostics) {
	const regenerationDetail = "Spike rebuilds a layer's shifts whenever the layer changes, which sends a fresh " +
		"on-call notification to the person the layer currently has on call. The provider cannot avoid this."

	common := min(len(current.Layers), len(planned.Layers))
	for index := 0; index < common; index++ {
		if layersDiffer(current.Layers[index], planned.Layers[index]) {
			diagnostics.AddAttributeWarning(path.Root("layers").AtListIndex(index),
				fmt.Sprintf("Editing layer %d will re-notify its on-call person", index), regenerationDetail)
		}
	}
	for index := len(current.Layers); index < len(planned.Layers); index++ {
		diagnostics.AddAttributeWarning(path.Root("layers").AtListIndex(index),
			fmt.Sprintf("Adding layer %d will notify its on-call person", index),
			"A new layer starts a shift immediately, notifying whoever it puts on call.")
	}
	for index := len(planned.Layers); index < len(current.Layers); index++ {
		diagnostics.AddAttributeWarning(path.Root("layers"),
			fmt.Sprintf("Removing layer %d will re-notify the on-call person", index),
			"Deleting a layer hard-deletes its shifts and, when it held the live shift, starts the next one, "+
				"which notifies the newly on-call person.")
	}
}

func (r *scheduleResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan resourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	planned, diagnostics := scheduleFromModel(ctx, plan)
	resp.Diagnostics.Append(diagnostics...)
	if resp.Diagnostics.HasError() {
		return
	}
	if planned.TeamID == "" {
		providerdata.UnknownAttributeError(&resp.Diagnostics, path.Root("team_id"), "team_id")
		return
	}
	resp.Diagnostics.Append(r.verifyUsers(ctx, planned, allIndices(len(planned.Layers)))...)
	if resp.Diagnostics.HasError() {
		return
	}

	created, err := r.api.create(ctx, planned.TeamID, createBodyFromSchedule(planned))
	if err != nil {
		if reportPositionsRefused(&resp.Diagnostics, planned, err) {
			return
		}
		reportCreateFailure(&resp.Diagnostics, planned, err)
		return
	}

	// The schedule now exists. Re-read through /config, and fall back to the
	// create response, which has the same serialized shape, so a read hiccup never
	// orphans the schedule.
	refreshed, readErr := r.api.getConfig(ctx, created.ID)
	if readErr != nil {
		resp.Diagnostics.AddWarning("On-call schedule created but could not be re-read",
			fmt.Sprintf("Schedule %s was created, but reading it back failed (%v). Terraform stored the create "+
				"response instead; the next plan will refresh it.", created.ID, readErr))
		refreshed = created
	}
	r.storeSchedule(ctx, refreshed, planned.TeamID, &resp.State, &resp.Diagnostics)
	reportPositionsUnsupported(&resp.Diagnostics, refreshed, planned)
	reportScheduleNamesUnsupported(&resp.Diagnostics, refreshed, planned)
}

func (r *scheduleResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state resourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	scheduleID := state.ID.ValueString()
	// ImportState sets only the id; every other refresh already has the name.
	importing := state.Name.IsNull()

	config, err := r.api.getConfig(ctx, scheduleID)
	if err != nil {
		if errors.Is(err, errScheduleNotFound) {
			// The route's own 404: the schedule is missing, archived or another
			// organisation's. A catch-all 404 (unknown route) stays an error.
			resp.State.RemoveResource(ctx)
			return
		}
		providerdata.ReportError(&resp.Diagnostics, "Could not read the on-call schedule", err)
		return
	}
	current := scheduleFromConfig(config)

	if importing && len(current.TeamIDs) > 1 {
		resp.Diagnostics.AddWarning("On-call schedule belongs to several teams",
			fmt.Sprintf("On-call schedule %s belongs to %d teams; Terraform manages team_id = %s (the first). "+
				"Any change collapses the schedule to that one team.", scheduleID, len(current.TeamIDs), current.TeamIDs[0]))
	}

	model, diagnostics := modelFromSchedule(ctx, current, state.TeamID.ValueString())
	resp.Diagnostics.Append(diagnostics...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, model)...)
}

// Update reconciles the schedule under a per-schedule lock. It sends the
// smallest set of writes: a settings PUT only if name, timezone or team_id
// changed, then a layer PUT only for each position that differs, then appends
// and deletes, because every layer write re-notifies its on-call person.
func (r *scheduleResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state resourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	planned, planDiagnostics := scheduleFromModel(ctx, plan)
	current, stateDiagnostics := scheduleFromModel(ctx, state)
	resp.Diagnostics.Append(planDiagnostics...)
	resp.Diagnostics.Append(stateDiagnostics...)
	if resp.Diagnostics.HasError() {
		return
	}
	scheduleID := state.ID.ValueString()

	unlock := r.provider.Lock("oncall_schedule/" + scheduleID)
	defer unlock()

	// Keep the prior state until a successful re-read replaces it, so a failure
	// part-way leaves the schedule tracked and the next plan shows the remainder.
	resp.State.Raw = req.State.Raw.Copy()

	resp.Diagnostics.Append(r.verifyUsers(ctx, planned, layersToWrite(current, planned))...)
	if resp.Diagnostics.HasError() {
		return
	}

	if updateErr := r.applyUpdate(ctx, scheduleID, current, planned); updateErr != nil {
		// Re-read what exists so the next plan shows only the remaining changes.
		if refreshed, readErr := r.api.getConfig(ctx, scheduleID); readErr == nil {
			r.storeSchedule(ctx, refreshed, planned.TeamID, &resp.State, &resp.Diagnostics)
		}
		if !reportPositionsRefused(&resp.Diagnostics, planned, updateErr) {
			providerdata.ReportError(&resp.Diagnostics, "Could not update the on-call schedule", updateErr)
		}
		return
	}

	refreshed, err := r.api.getConfig(ctx, scheduleID)
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Updated the on-call schedule but could not read it back", err)
		return
	}
	r.storeSchedule(ctx, refreshed, planned.TeamID, &resp.State, &resp.Diagnostics)
	reportPositionsUnsupported(&resp.Diagnostics, refreshed, planned)
	reportScheduleNamesUnsupported(&resp.Diagnostics, refreshed, planned)
}

// reportPositionsRefused explains Spike's 403 for a write that puts more than
// one person on call at once without the plan for it, and reports whether err
// was that refusal. Spike answers it with the plan's upgrade message, which is
// kept: it names the plan the organisation needs.
func reportPositionsRefused(diagnostics *diag.Diagnostics, planned schedule, err error) bool {
	apiError, isAPIError := client.AsAPIError(err)
	if !isAPIError || apiError.StatusCode != http.StatusForbidden || !plannedPositionsUsed(planned) {
		return false
	}
	diagnostics.AddError("Concurrent on-call is not in your Spike plan",
		fmt.Sprintf("Spike refused to put more than one person on call at once on a layer: %s\n\n"+
			"A layer's concurrency above 1, and any change to the positions of a layer that already has "+
			"several (its concurrency, position_labels or position_handoff), need a Spike plan that includes "+
			"concurrent on-call. A layer kept through a downgrade also cannot drop below that many users. "+
			"Upgrade the plan, or set concurrency = 1 on new layers and leave the positions of existing ones "+
			"as Spike stores them.\n\n(%s)", apiError.Message, err))
	return true
}

// plannedPositionsUsed reports whether any planned layer has several people on
// call, names or a staggered handoff.
func plannedPositionsUsed(planned schedule) bool {
	for _, layer := range planned.Layers {
		if layer.Positions.usesPositions() {
			return true
		}
	}
	return false
}

// reportScheduleNamesUnsupported fails an apply that named the schedule's
// positions against a Spike API that does not take schedule-level names: it
// drops them, so Terraform would otherwise report an inconsistent result
// without saying why.
func reportScheduleNamesUnsupported(diagnostics *diag.Diagnostics, written scheduleConfig, planned schedule) {
	if written.PositionLabels != nil || len(planned.PositionLabels) == 0 {
		return
	}
	diagnostics.AddAttributeError(path.Root("position_labels"), "This Spike API does not support schedule position names",
		"The schedule was saved, but the Spike API did not return its position_labels, so it ignored them. "+
			"Remove position_labels from the schedule (a layer's own position_labels still work), or apply "+
			"again once the Spike deployment supports naming a schedule's positions.")
}

// reportPositionsUnsupported fails an apply that set positions against a Spike
// API that predates concurrent on-call: it ignores the positions, so Terraform
// would otherwise report an inconsistent result without saying why.
func reportPositionsUnsupported(diagnostics *diag.Diagnostics, written scheduleConfig, planned schedule) {
	if positionsReported(written) || !plannedPositionsUsed(planned) {
		return
	}
	diagnostics.AddError("This Spike API does not support concurrent on-call",
		"The schedule was saved, but the Spike API did not return the layers' concurrency, position_labels "+
			"or position_handoff, so it ignored them. Remove those attributes, or apply again once the Spike "+
			"deployment supports putting several people on call at once.")
}

// applyUpdate performs the ordered writes an update needs. It stops at the first
// failure and returns it; the caller re-reads to record what did apply.
func (r *scheduleResource) applyUpdate(ctx context.Context, scheduleID string, current, planned schedule) error {
	if body, changed := settingsDiff(current, planned); changed {
		if err := r.api.updateSettings(ctx, scheduleID, body); err != nil {
			return fmt.Errorf("updating the schedule's settings: %w", err)
		}
	}

	common := min(len(current.Layers), len(planned.Layers))
	for index := 0; index < common; index++ {
		if !layersDiffer(current.Layers[index], planned.Layers[index]) {
			continue
		}
		body := layerUpdateBody(current.Layers[index], planned.Layers[index])
		err := r.api.updateLayer(ctx, scheduleID, current.Layers[index].ID, body)
		if client.IsNotFound(err) {
			// The layer was deleted out of band; recreate it.
			err = r.api.addLayer(ctx, scheduleID, wholeLayerBody(planned.Layers[index]))
		}
		if err != nil {
			return fmt.Errorf("updating layer %d: %w", index, err)
		}
	}

	for index := len(current.Layers); index < len(planned.Layers); index++ {
		if err := r.api.addLayer(ctx, scheduleID, wholeLayerBody(planned.Layers[index])); err != nil {
			return fmt.Errorf("adding layer %d: %w", index, err)
		}
	}

	// Delete surplus layers from last to first, so the ">= 1 layer" guard is
	// never hit while layers remain.
	for index := len(current.Layers) - 1; index >= len(planned.Layers); index-- {
		if err := r.api.deleteLayer(ctx, scheduleID, current.Layers[index].ID); err != nil {
			return fmt.Errorf("deleting layer %d: %w", index, err)
		}
	}
	return nil
}

// Delete archives the schedule. A 200, and the route's own 404 (already gone),
// both count as success; a catch-all 404 from a deployment without the archive
// route is an error, because the schedule would keep paging people.
func (r *scheduleResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state resourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.api.archive(ctx, state.ID.ValueString())
	if err == nil || errors.Is(err, errScheduleNotFound) {
		return
	}
	providerdata.ReportError(&resp.Diagnostics, "Could not archive the on-call schedule", err)
}

// ImportState takes the schedule's id; Read fills in everything else and warns
// when the schedule belongs to more than one team.
func (r *scheduleResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !validators.IsObjectID(req.ID) {
		resp.Diagnostics.AddError("Invalid import id",
			fmt.Sprintf("%q is not an on-call schedule id. Import a schedule by its id: 24 lowercase hexadecimal "+
				"characters.", req.ID))
		return
	}
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// storeSchedule maps a schedule read from Spike into state, through the same
// functions Read uses.
func (r *scheduleResource) storeSchedule(ctx context.Context, config scheduleConfig, priorTeamID string, state *tfsdk.State, diagnostics *diag.Diagnostics) {
	model, modelDiagnostics := modelFromSchedule(ctx, scheduleFromConfig(config), priorTeamID)
	diagnostics.Append(modelDiagnostics...)
	if diagnostics.HasError() {
		return
	}
	diagnostics.Append(state.Set(ctx, model)...)
}

// verifyUsers checks that every user in the named layers is an active member of
// the organisation, before any id is sent, so a typo is caught here rather than
// silently putting nobody on call.
func (r *scheduleResource) verifyUsers(ctx context.Context, planned schedule, layerIndices []int) diag.Diagnostics {
	var diagnostics diag.Diagnostics
	for _, index := range layerIndices {
		for userIndex, userID := range planned.Layers[index].Users {
			if err := r.provider.Directory.RequireUser(ctx, userID); err != nil {
				diagnostics.AddAttributeError(
					path.Root("layers").AtListIndex(index).AtName("users").AtListIndex(userIndex),
					"Unknown user", err.Error())
			}
		}
	}
	return diagnostics
}

// layersToWrite returns the indices of the planned layers an update will create
// or change, so only their users are re-validated.
func layersToWrite(current, planned schedule) []int {
	var indices []int
	common := min(len(current.Layers), len(planned.Layers))
	for index := 0; index < common; index++ {
		if layersDiffer(current.Layers[index], planned.Layers[index]) {
			indices = append(indices, index)
		}
	}
	for index := len(current.Layers); index < len(planned.Layers); index++ {
		indices = append(indices, index)
	}
	return indices
}

func allIndices(count int) []int {
	indices := make([]int, count)
	for index := range indices {
		indices[index] = index
	}
	return indices
}

// reportCreateFailure explains a failed create. Creating is never retried: the
// schedule is saved before its shifts and activity are, so a failure after that
// point leaves a schedule Terraform does not know about.
func reportCreateFailure(diagnostics *diag.Diagnostics, planned schedule, err error) {
	apiError, isAPIError := client.AsAPIError(err)
	if !isAPIError || apiError.StatusCode >= 500 {
		providerdata.ReportError(diagnostics, "Could not create the on-call schedule", fmt.Errorf(
			"%w\n\nSpike may have created the schedule before failing. Look for a schedule named %q in team %s in "+
				"the dashboard; if it exists, import it with `terraform import <resource address> <schedule id>` "+
				"(or archive it) before applying again, or a duplicate will be created.", err, planned.Name, planned.TeamID))
		return
	}
	providerdata.ReportError(diagnostics, "Could not create the on-call schedule", err)
}

// knownStringValue returns a string attribute's value when it is set and known.
func knownStringValue(value attr.Value) (string, bool) {
	text, isString := value.(types.String)
	if !isString || text.IsNull() || text.IsUnknown() {
		return "", false
	}
	return text.ValueString(), true
}

// isNullValue reports whether a configured attribute was left unset.
func isNullValue(value attr.Value) bool {
	return value == nil || value.IsNull()
}
