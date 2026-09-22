package oncallschedule

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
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
