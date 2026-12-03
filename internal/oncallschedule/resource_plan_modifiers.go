package oncallschedule

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// A layer's id and index are assigned by Spike. They must stay stable while a
// layer keeps its position, and read as "known after apply" for a newly added
// layer.
//
// The stock UseStateForUnknown plan modifier is not enough on its own: for a
// list element that has no counterpart in the prior state (a layer appended in
// an update), Terraform proposes the computed value as null rather than
// unknown, and UseStateForUnknown only acts on an unknown value. Leaving it null
// makes the apply fail with "inconsistent result after apply" once Spike returns
// the real id. These modifiers turn that null into unknown, and otherwise behave
// exactly like UseStateForUnknown: an existing layer keeps its stored value.

// computedLayerID keeps a layer's id stable, unknown for a new layer.
func computedLayerID() planmodifier.String { return layerIDModifier{} }

type layerIDModifier struct{}

func (layerIDModifier) Description(context.Context) string {
	return "keeps the layer's id from prior state, and is unknown for a newly added layer"
}

func (modifier layerIDModifier) MarkdownDescription(ctx context.Context) string {
	return modifier.Description(ctx)
}

func (layerIDModifier) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	switch {
	case req.PlanValue.IsNull():
		resp.PlanValue = types.StringUnknown()
	case req.PlanValue.IsUnknown() && !req.StateValue.IsNull():
		resp.PlanValue = req.StateValue
	}
}

// computedLayerIndex keeps a layer's index stable, unknown for a new layer.
func computedLayerIndex() planmodifier.Int64 { return layerIndexModifier{} }

type layerIndexModifier struct{}

func (layerIndexModifier) Description(context.Context) string {
	return "keeps the layer's index from prior state, and is unknown for a newly added layer"
}

func (modifier layerIndexModifier) MarkdownDescription(ctx context.Context) string {
	return modifier.Description(ctx)
}

func (layerIndexModifier) PlanModifyInt64(_ context.Context, req planmodifier.Int64Request, resp *planmodifier.Int64Response) {
	switch {
	case req.PlanValue.IsNull():
		resp.PlanValue = types.Int64Unknown()
	case req.PlanValue.IsUnknown() && !req.StateValue.IsNull():
		resp.PlanValue = req.StateValue
	}
}

// A layer's position attributes (concurrency, position_labels,
// position_handoff) are Optional and Computed. Left unset, they plan what Spike
// will hold after the apply, since a layer write leaves out the keys the
// configuration does not set:
//
//   - the value stored for the layer at the same place in `layers`, which a
//     write that omits the key keeps;
//   - for a layer the apply adds, Spike's default;
//   - unknown for a stored layer the state has no value for (state written
//     before these attributes existed and not yet refreshed), so nothing is
//     sent and nothing is guessed.

const positionKeptDescription = "keeps the value stored for the layer at this place, " +
	"and plans Spike's default for a new layer"

// layerPositionPlan decides an unset position attribute's plan. It returns the
// value to plan, or nil to leave the plan as it is (the attribute is set).
func layerPositionPlan(ctx context.Context, config, state attr.Value, priorState tfsdk.State, attributePath path.Path, defaultValue, unknown attr.Value) attr.Value {
	switch {
	case !config.IsNull():
		return nil
	case !state.IsNull() && !state.IsUnknown():
		return state
	case storedLayerExists(ctx, priorState, attributePath):
		return unknown
	default:
		return defaultValue
	}
}

// storedLayerExists reports whether the prior state has a layer at the place
// of this layer attribute.
func storedLayerExists(ctx context.Context, priorState tfsdk.State, attributePath path.Path) bool {
	if priorState.Raw.IsNull() {
		return false
	}
	var layerID types.String
	diagnostics := priorState.GetAttribute(ctx, attributePath.ParentPath().AtName("id"), &layerID)
	return !diagnostics.HasError() && !layerID.IsNull() && !layerID.IsUnknown()
}

// keepStoredLayerInt64 is the layer position plan for an Int64 attribute.
func keepStoredLayerInt64(defaultValue int64) planmodifier.Int64 {
	return layerPositionInt64Modifier{defaultValue: types.Int64Value(defaultValue)}
}

type layerPositionInt64Modifier struct{ defaultValue types.Int64 }

func (layerPositionInt64Modifier) Description(context.Context) string { return positionKeptDescription }

func (modifier layerPositionInt64Modifier) MarkdownDescription(ctx context.Context) string {
	return modifier.Description(ctx)
}

func (modifier layerPositionInt64Modifier) PlanModifyInt64(ctx context.Context, req planmodifier.Int64Request, resp *planmodifier.Int64Response) {
	planned := layerPositionPlan(ctx, req.ConfigValue, req.StateValue, req.State, req.Path, modifier.defaultValue, types.Int64Unknown())
	if planned != nil {
		resp.PlanValue = planned.(types.Int64)
	}
}

// keepStoredLayerList is the layer position plan for a list of strings.
func keepStoredLayerList(defaultValue types.List) planmodifier.List {
	return layerPositionListModifier{defaultValue: defaultValue}
}

type layerPositionListModifier struct{ defaultValue types.List }

func (layerPositionListModifier) Description(context.Context) string { return positionKeptDescription }

func (modifier layerPositionListModifier) MarkdownDescription(ctx context.Context) string {
	return modifier.Description(ctx)
}

func (modifier layerPositionListModifier) PlanModifyList(ctx context.Context, req planmodifier.ListRequest, resp *planmodifier.ListResponse) {
	planned := layerPositionPlan(ctx, req.ConfigValue, req.StateValue, req.State, req.Path, modifier.defaultValue, types.ListUnknown(types.StringType))
	if planned != nil {
		resp.PlanValue = planned.(types.List)
	}
}

// keepStoredLayerString is the layer position plan for a string attribute.
func keepStoredLayerString(defaultValue types.String) planmodifier.String {
	return layerPositionStringModifier{defaultValue: defaultValue}
}

type layerPositionStringModifier struct{ defaultValue types.String }

func (layerPositionStringModifier) Description(context.Context) string {
	return positionKeptDescription
}

func (modifier layerPositionStringModifier) MarkdownDescription(ctx context.Context) string {
	return modifier.Description(ctx)
}

func (modifier layerPositionStringModifier) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	planned := layerPositionPlan(ctx, req.ConfigValue, req.StateValue, req.State, req.Path, modifier.defaultValue, types.StringUnknown())
	if planned != nil {
		resp.PlanValue = planned.(types.String)
	}
}

// keepStoredScheduleNames plans the schedule's position_labels when the
// configuration leaves them unset, which means Terraform does not manage them:
// the names stored in state (read from Spike, dashboard edits included) on an
// existing schedule, none ([]) on a new one, and unknown for an existing
// schedule whose state predates the attribute, so nothing is sent or guessed.
func keepStoredScheduleNames() planmodifier.List { return scheduleNamesModifier{} }

type scheduleNamesModifier struct{}

func (scheduleNamesModifier) Description(context.Context) string {
	return "keeps the schedule's stored names when unset, and plans none for a new schedule"
}

func (modifier scheduleNamesModifier) MarkdownDescription(ctx context.Context) string {
	return modifier.Description(ctx)
}

func (scheduleNamesModifier) PlanModifyList(_ context.Context, req planmodifier.ListRequest, resp *planmodifier.ListResponse) {
	switch {
	case !req.ConfigValue.IsNull():
		return
	case req.State.Raw.IsNull():
		resp.PlanValue = types.ListValueMust(types.StringType, nil)
	case !req.StateValue.IsNull() && !req.StateValue.IsUnknown():
		resp.PlanValue = req.StateValue
	default:
		resp.PlanValue = types.ListUnknown(types.StringType)
	}
}
