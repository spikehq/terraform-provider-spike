package oncallschedule

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
)

// schedule is the provider's own picture of an on-call schedule, free of both
// Terraform types and Spike's wire format. Plans, state, the config read and
// request bodies all map through it, so each translation is written once.
type schedule struct {
	ID       string
	Name     string
	Timezone string
	// TeamID is the single team the resource manages. TeamIDs is every team the
	// schedule belongs to, which the public API collapses to one on any change
	// but the dashboard can leave with several.
	TeamID  string
	TeamIDs []string
	Layers  []scheduleLayer
}

// scheduleLayer is one rotation layer. It carries only the fields Spike
// round-trips: the API accepts a layer `desc` and has dashboard-only
// gap/fixed-start/end features, but never serialises any of them, so the provider
// neither reads nor writes them.
type scheduleLayer struct {
	ID          string
	Index       int64
	Users       []string
	Rotation    layerRotation
	Restriction *layerRestriction
}

// layerRotation is a layer's rotation cadence. Length is a pointer because a
// legacy layer read back can have none; a planned layer always has one.
type layerRotation struct {
	Length     *int64
	Unit       string
	Handoff    string
	HandoffDay *string
}

// layerRestriction is a layer's restriction. A daily restriction uses From and
// To; a weekly one uses Windows.
type layerRestriction struct {
	Type    string
	From    string
	To      string
	Windows []restrictionWindow
}

// restrictionWindow is one weekly window.
type restrictionWindow struct {
	FromDay  string
	FromTime string
	ToDay    string
	ToTime   string
}

// ---------------------------------------------------------------------------
// Terraform plan or state → schedule

// scheduleFromModel reads a plan or state. On a plan its computed values (id,
// per-layer id and index) may be unset; the caller uses only the parts it needs.
func scheduleFromModel(ctx context.Context, model resourceModel) (schedule, diag.Diagnostics) {
	var diagnostics diag.Diagnostics
	current := schedule{
		ID:       model.ID.ValueString(),
		Name:     model.Name.ValueString(),
		Timezone: model.Timezone.ValueString(),
		TeamID:   model.TeamID.ValueString(),
		TeamIDs:  stringsFromList(ctx, model.TeamIDs, &diagnostics),
	}

	var layers []layerModel
	diagnostics.Append(model.Layers.ElementsAs(ctx, &layers, false)...)
	for _, layer := range layers {
		converted, layerDiagnostics := layerFromModel(ctx, layer)
		diagnostics.Append(layerDiagnostics...)
		current.Layers = append(current.Layers, converted)
	}
	return current, diagnostics
}

func layerFromModel(ctx context.Context, model layerModel) (scheduleLayer, diag.Diagnostics) {
	var diagnostics diag.Diagnostics
	layer := scheduleLayer{
		ID:    model.ID.ValueString(),
		Index: model.Index.ValueInt64(),
	}
	diagnostics.Append(model.Users.ElementsAs(ctx, &layer.Users, false)...)

	var rotation rotationModel
	diagnostics.Append(model.Rotation.As(ctx, &rotation, basetypes.ObjectAsOptions{})...)
	layer.Rotation = layerRotation{
		Length:     rotation.Length.ValueInt64Pointer(),
		Unit:       rotation.Unit.ValueString(),
		Handoff:    rotation.Handoff.ValueString(),
		HandoffDay: rotation.HandoffDay.ValueStringPointer(),
	}

	if !model.Restriction.IsNull() && !model.Restriction.IsUnknown() {
		var restriction restrictionModel
		diagnostics.Append(model.Restriction.As(ctx, &restriction, basetypes.ObjectAsOptions{})...)
		layer.Restriction = restrictionFromModel(ctx, restriction, &diagnostics)
	}
	return layer, diagnostics
}

func restrictionFromModel(ctx context.Context, model restrictionModel, diagnostics *diag.Diagnostics) *layerRestriction {
	restriction := &layerRestriction{
		Type: model.Type.ValueString(),
		From: model.From.ValueString(),
		To:   model.To.ValueString(),
	}
	if !model.Windows.IsNull() && !model.Windows.IsUnknown() {
		var windows []windowModel
		diagnostics.Append(model.Windows.ElementsAs(ctx, &windows, false)...)
		for _, window := range windows {
			restriction.Windows = append(restriction.Windows, restrictionWindow{
				FromDay:  window.FromDay.ValueString(),
				FromTime: window.FromTime.ValueString(),
				ToDay:    window.ToDay.ValueString(),
				ToTime:   window.ToTime.ValueString(),
			})
		}
	}
	return restriction
}

// ---------------------------------------------------------------------------
// config read → schedule

// scheduleFromConfig reads a schedule returned by GET /:id/config or any public
// write.
func scheduleFromConfig(config scheduleConfig) schedule {
	current := schedule{
		ID:       config.ID,
		Name:     config.Name,
		Timezone: config.Timezone,
		TeamIDs:  config.Teams,
	}
	for _, layer := range config.Layers {
		current.Layers = append(current.Layers, layerFromConfig(layer))
	}
	return current
}

func layerFromConfig(config layerConfig) scheduleLayer {
	return scheduleLayer{
		ID:    config.ID,
		Index: config.Index,
		Users: config.Users,
		Rotation: layerRotation{
			Length:     config.Rotation.Length,
			Unit:       config.Rotation.Unit,
			Handoff:    config.Rotation.Handoff,
			HandoffDay: config.Rotation.HandoffDay,
		},
		Restriction: restrictionFromConfig(config.CustomTimings),
	}
}

// restrictionFromConfig maps a serialized customTimings back to a restriction.
// A missing customiseFor (a null customTimings, or the dashboard's `{}`) means
// no restriction.
func restrictionFromConfig(config customTimingsConfig) *layerRestriction {
	switch config.CustomiseFor {
	case "day":
		return &layerRestriction{Type: restrictionDaily, From: config.FromTime, To: config.ToTime}
	case "week":
		windows := make([]restrictionWindow, 0, len(config.Conditions))
		for _, condition := range config.Conditions {
			windows = append(windows, restrictionWindow{
				FromDay:  condition.FromDayOfWeek,
				FromTime: condition.FromTime,
				ToDay:    condition.ToDayOfWeek,
				ToTime:   condition.ToTime,
			})
		}
		return &layerRestriction{Type: restrictionWeekly, Windows: windows}
	default:
		return nil
	}
}

// ---------------------------------------------------------------------------
// schedule → Terraform state

// modelFromSchedule builds the resource state for a schedule read back from
// Spike. priorTeamID is the team in state (empty on import): it is kept as
// team_id when the schedule still lists it, so a schedule shared with a second
// team in the dashboard is not silently switched.
func modelFromSchedule(ctx context.Context, current schedule, priorTeamID string) (resourceModel, diag.Diagnostics) {
	var diagnostics diag.Diagnostics
	model := resourceModel{
		ID:       types.StringValue(current.ID),
		Name:     types.StringValue(current.Name),
		Timezone: types.StringValue(current.Timezone),
		TeamID:   resourceTeamID(current.TeamIDs, priorTeamID),
		TeamIDs:  stringList(current.TeamIDs),
	}

	layerValues := make([]layerModel, 0, len(current.Layers))
	for _, layer := range current.Layers {
		converted, layerDiagnostics := modelFromLayer(ctx, layer)
		diagnostics.Append(layerDiagnostics...)
		layerValues = append(layerValues, converted)
	}
	layers, listDiagnostics := types.ListValueFrom(ctx, layerObjectType, layerValues)
	diagnostics.Append(listDiagnostics...)
	model.Layers = layers
	return model, diagnostics
}

func modelFromLayer(ctx context.Context, layer scheduleLayer) (layerModel, diag.Diagnostics) {
	var diagnostics diag.Diagnostics

	users, userDiagnostics := types.ListValueFrom(ctx, types.StringType, layer.Users)
	diagnostics.Append(userDiagnostics...)

	rotation, rotationDiagnostics := types.ObjectValueFrom(ctx, rotationObjectType.AttrTypes, rotationModel{
		Length:     types.Int64PointerValue(layer.Rotation.Length),
		Unit:       types.StringValue(layer.Rotation.Unit),
		Handoff:    types.StringValue(layer.Rotation.Handoff),
		HandoffDay: types.StringPointerValue(layer.Rotation.HandoffDay),
	})
	diagnostics.Append(rotationDiagnostics...)

	restriction, restrictionDiagnostics := restrictionObject(ctx, layer.Restriction)
	diagnostics.Append(restrictionDiagnostics...)

	return layerModel{
		ID:          types.StringValue(layer.ID),
		Index:       types.Int64Value(layer.Index),
		Users:       users,
		Rotation:    rotation,
		Restriction: restriction,
	}, diagnostics
}

// restrictionObject builds the nested restriction object, null when the layer
// has none. It leaves from/to null for a weekly restriction and windows null
// for a daily one, matching how the configuration is written.
func restrictionObject(ctx context.Context, restriction *layerRestriction) (types.Object, diag.Diagnostics) {
	if restriction == nil {
		return types.ObjectNull(restrictionObjType.AttrTypes), nil
	}
	var diagnostics diag.Diagnostics

	from, to := types.StringNull(), types.StringNull()
	windows := types.ListNull(windowObjectType)
	if restriction.Type == restrictionDaily {
		from = types.StringValue(restriction.From)
		to = types.StringValue(restriction.To)
	} else {
		windowValues := make([]windowModel, 0, len(restriction.Windows))
		for _, window := range restriction.Windows {
			windowValues = append(windowValues, windowModel{
				FromDay:  types.StringValue(window.FromDay),
				FromTime: types.StringValue(window.FromTime),
				ToDay:    types.StringValue(window.ToDay),
				ToTime:   types.StringValue(window.ToTime),
			})
		}
		list, windowDiagnostics := types.ListValueFrom(ctx, windowObjectType, windowValues)
		diagnostics.Append(windowDiagnostics...)
		windows = list
	}

	object, objectDiagnostics := types.ObjectValueFrom(ctx, restrictionObjType.AttrTypes, restrictionModel{
		Type:    types.StringValue(restriction.Type),
		From:    from,
		To:      to,
		Windows: windows,
	})
	diagnostics.Append(objectDiagnostics...)
	return object, diagnostics
}

// resourceTeamID chooses the single team_id to store: the prior team if the
// schedule still lists it, else its first team.
func resourceTeamID(teamIDs []string, priorTeamID string) types.String {
	if priorTeamID != "" && slices.Contains(teamIDs, priorTeamID) {
		return types.StringValue(priorTeamID)
	}
	if len(teamIDs) > 0 {
		return types.StringValue(teamIDs[0])
	}
	return types.StringNull()
}

// ---------------------------------------------------------------------------
// schedule → request bodies

// createBodyFromSchedule builds the POST /on-calls body with every layer in
// list order. An empty timezone is omitted, so Spike defaults it to the API
// key owner's zone.
func createBodyFromSchedule(current schedule) createScheduleBody {
	body := createScheduleBody{Name: current.Name}
	if current.Timezone != "" {
		body.Timezone = current.Timezone
	}
	body.Layers = make([]layerBody, 0, len(current.Layers))
	for _, layer := range current.Layers {
		body.Layers = append(body.Layers, wholeLayerBody(layer))
	}
	return body
}

// wholeLayerBody builds the body for creating or appending a layer: every key
// it can set.
func wholeLayerBody(layer scheduleLayer) layerBody {
	body := layerBody{
		Users:    layer.Users,
		Rotation: rotationBodyFromRotation(layer.Rotation),
	}
	if layer.Restriction != nil {
		body.CustomTimings = customTimingsPayload(*layer.Restriction)
	}
	return body
}

// layerUpdateBody builds a PUT /:id/layers/:layerId body with only the top-level
// keys that changed between the stored and the planned layer.
func layerUpdateBody(current, planned scheduleLayer) layerBody {
	var body layerBody
	if !slices.Equal(current.Users, planned.Users) {
		body.Users = planned.Users
	}
	if !reflect.DeepEqual(current.Rotation, planned.Rotation) {
		body.Rotation = rotationBodyFromRotation(planned.Rotation)
	}
	if !reflect.DeepEqual(current.Restriction, planned.Restriction) {
		if planned.Restriction == nil {
			// A literal null clears the restriction; an omitted key would keep it.
			body.CustomTimings = json.RawMessage("null")
		} else {
			body.CustomTimings = customTimingsPayload(*planned.Restriction)
		}
	}
	return body
}

// rotationBodyFromRotation sends the rotation whole, with handoffDay explicit
// (null when unset).
func rotationBodyFromRotation(rotation layerRotation) *rotationBody {
	var length int64
	if rotation.Length != nil {
		length = *rotation.Length
	}
	return &rotationBody{
		Length:     length,
		Unit:       rotation.Unit,
		Handoff:    rotation.Handoff,
		HandoffDay: rotation.HandoffDay,
	}
}

// customTimingsPayload marshals a restriction to Spike's customTimings shape.
func customTimingsPayload(restriction layerRestriction) json.RawMessage {
	var payload map[string]any
	if restriction.Type == restrictionDaily {
		payload = map[string]any{
			"customiseFor": "day",
			"fromTime":     restriction.From,
			"toTime":       restriction.To,
		}
	} else {
		conditions := make([]map[string]any, 0, len(restriction.Windows))
		for _, window := range restriction.Windows {
			conditions = append(conditions, map[string]any{
				"fromDayOfWeek": window.FromDay,
				"fromTime":      window.FromTime,
				"toDayOfWeek":   window.ToDay,
				"toTime":        window.ToTime,
			})
		}
		payload = map[string]any{"customiseFor": "week", "conditions": conditions}
	}
	encoded, _ := json.Marshal(payload)
	return encoded
}

// ---------------------------------------------------------------------------
// diffs

// settingsDiff returns the PUT /on-calls/:id body for the top-level fields that
// changed, and whether any did. A no-op PUT is never sent, because even a
// name-only PUT backs up every layer and re-runs the scheduler.
func settingsDiff(current, planned schedule) (updateScheduleBody, bool) {
	var body updateScheduleBody
	changed := false
	if planned.Name != current.Name {
		name := planned.Name
		body.Name = &name
		changed = true
	}
	if planned.Timezone != current.Timezone {
		timezone := planned.Timezone
		body.Timezone = &timezone
		changed = true
	}
	if planned.TeamID != current.TeamID {
		teamID := planned.TeamID
		body.TeamID = &teamID
		changed = true
	}
	return body, changed
}

// layersDiffer reports whether a layer's manageable content changed. Its
// server-assigned id and index are ignored: they are never written.
func layersDiffer(current, planned scheduleLayer) bool {
	return !slices.Equal(current.Users, planned.Users) ||
		!reflect.DeepEqual(current.Rotation, planned.Rotation) ||
		!reflect.DeepEqual(current.Restriction, planned.Restriction)
}

// stringsFromList returns a list's strings, or nil for a null or unknown list.
func stringsFromList(ctx context.Context, list types.List, diagnostics *diag.Diagnostics) []string {
	if list.IsNull() || list.IsUnknown() {
		return nil
	}
	var values []string
	diagnostics.Append(list.ElementsAs(ctx, &values, false)...)
	return values
}
