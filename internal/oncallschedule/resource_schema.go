package oncallschedule

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// rotationUnits are the rotation lengths' units, spelled as Spike canonicalises
// them: lowercase plural. Spike also accepts any case and the singular, but
// always reads them back plural.
var rotationUnits = []string{"minutes", "hours", "days", "weeks", "months"}

// rotationUnitWeeks is the only unit that carries a handoff_day; Spike silently
// drops handoff_day for every other unit.
const rotationUnitWeeks = "weeks"

// weekdays are the lowercase day names Spike stores for handoff_day and for a
// weekly restriction's window boundaries.
var weekdays = []string{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"}

// Restriction kinds. A restriction maps to Spike's customTimings: daily to
// {customiseFor:"day"}, weekly to {customiseFor:"week"}.
const (
	restrictionDaily  = "daily"
	restrictionWeekly = "weekly"
)

// defaultHandoff is the handoff time Spike defaults to.
const defaultHandoff = "00:00"

// How a layer that puts several people on call at once hands off: the whole
// group at once, or one person per handoff.
const (
	positionHandoffTogether  = "together"
	positionHandoffStaggered = "staggered"
)

// defaultConcurrency is how many people a layer puts on call at once unless it
// says otherwise.
const defaultConcurrency = 1

// resourceModel is the spike_oncall_schedule resource's plan and state.
type resourceModel struct {
	ID       types.String `tfsdk:"id"`
	Name     types.String `tfsdk:"name"`
	TeamID   types.String `tfsdk:"team_id"`
	TeamIDs  types.List   `tfsdk:"team_ids"`
	Timezone types.String `tfsdk:"timezone"`
	Layers   types.List   `tfsdk:"layers"`
	// PositionLabels are the names the schedule gives its positions, which
	// win over a layer's own.
	PositionLabels types.List `tfsdk:"position_labels"`
}

// layerModel is one rotation layer. List order is priority: a later element
// (higher index) overrides an earlier one.
type layerModel struct {
	ID          types.String `tfsdk:"id"`
	Index       types.Int64  `tfsdk:"index"`
	Users       types.List   `tfsdk:"users"`
	Rotation    types.Object `tfsdk:"rotation"`
	Restriction types.Object `tfsdk:"restriction"`
	// Concurrency, PositionLabels and PositionHandoff are the layer's
	// positions: how many people it puts on call at once, their names and how
	// they hand off.
	Concurrency     types.Int64  `tfsdk:"concurrency"`
	PositionLabels  types.List   `tfsdk:"position_labels"`
	PositionHandoff types.String `tfsdk:"position_handoff"`
}

// rotationModel is a layer's rotation cadence.
type rotationModel struct {
	Length     types.Int64  `tfsdk:"length"`
	Unit       types.String `tfsdk:"unit"`
	Handoff    types.String `tfsdk:"handoff"`
	HandoffDay types.String `tfsdk:"handoff_day"`
}

// restrictionModel restricts a layer to certain hours: either the same window
// every day, or a set of weekly windows.
type restrictionModel struct {
	Type    types.String `tfsdk:"type"`
	From    types.String `tfsdk:"from"`
	To      types.String `tfsdk:"to"`
	Windows types.List   `tfsdk:"windows"`
}

// windowModel is one weekly restriction window.
type windowModel struct {
	FromDay  types.String `tfsdk:"from_day"`
	FromTime types.String `tfsdk:"from_time"`
	ToDay    types.String `tfsdk:"to_day"`
	ToTime   types.String `tfsdk:"to_time"`
}

// The Terraform types of the nested attributes, derived from the schema itself
// so the mapping code can never drift from it.
var (
	layersListType     = resourceSchema().Attributes["layers"].GetType().(types.ListType)
	layerObjectType    = layersListType.ElemType.(types.ObjectType)
	rotationObjectType = layerObjectType.AttrTypes["rotation"].(types.ObjectType)
	restrictionObjType = layerObjectType.AttrTypes["restriction"].(types.ObjectType)
	windowsListType    = restrictionObjType.AttrTypes["windows"].(types.ListType)
	windowObjectType   = windowsListType.ElemType.(types.ObjectType)
)

func resourceSchema() schema.Schema {
	return schema.Schema{
		MarkdownDescription: "An on-call schedule: one or more ordered rotation `layers` that decide who is on " +
			"call at any moment. A later layer (higher index) overrides an earlier one. Escalation policies page a " +
			"schedule's current on-call person by referencing its `id`.\n\n" +
			"**This resource needs two Spike API routes that are not in every deployment yet** " +
			"(`GET /on-calls/:id/config` and `DELETE /on-calls/:id`). Against an older Spike API, reads and " +
			"destroys fail with a clear \"unknown route\" error; use the `spike_oncall_schedule` data source until " +
			"the routes are deployed.\n\n" +
			"Editing a layer, or adding or removing one, makes Spike regenerate that layer's shifts, which pages " +
			"the person the layer currently has on call. The provider only writes the layers that changed, and " +
			"warns which ones a plan will regenerate, but it cannot avoid the re-notification.\n\n" +
			"Destroying a schedule **archives** it; the Spike API cannot undo an archive, and the archive " +
			"hard-deletes its rotation layers, so a destroy is final. Escalation policies that page the schedule " +
			"keep a dangling reference, so destroy them first.\n\n" +
			"Terraform cannot express a few dashboard-only rotation features — rotation gaps (unassigned slots) " +
			"and a layer with a fixed start or end date. The Spike API's schedule read does not report them, so " +
			"the provider cannot detect them either: importing such a schedule and then changing a layer would " +
			"silently flatten those features. Manage schedules that rely on them in the Spike dashboard.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Schedule id (24 hexadecimal characters).",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Schedule name, shown in the Spike dashboard. It must not start or end with " +
					"whitespace. Spike does not require names to be unique.",
				Required: true,
				// Spike stores the name verbatim (no trim), so surrounding
				// whitespace would come back and could not be blanked on update.
				Validators: []validator.String{validators.Trimmed()},
			},
			"team_id": schema.StringAttribute{
				MarkdownDescription: "Id of the team that owns the schedule (24 hexadecimal characters, not the " +
					"team's short uid). Defaults to the provider's `team_id`. Changing it moves the schedule in " +
					"place, after which Spike lists it in this team only: a schedule the dashboard shares between " +
					"several teams collapses to this one team on any change.",
				Optional:      true,
				Computed:      true,
				Validators:    []validator.String{validators.ObjectID()},
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"team_ids": schema.ListAttribute{
				MarkdownDescription: "Every team the schedule belongs to, in the order Spike stores them. The " +
					"public API always writes a single team; a schedule made in the dashboard can have several " +
					"until the first change collapses them. `team_id` is always the first of these.",
				ElementType: types.StringType,
				Computed:    true,
			},
			"timezone": schema.StringAttribute{
				MarkdownDescription: "IANA time zone the layers' handoff times and restriction windows are " +
					"wall-clock times in, e.g. `Europe/London`. Omit it to use the time zone of the member who " +
					"owns the API key. It must be a canonical IANA name: `\"\"` and `\"Local\"` are rejected, " +
					"because Spike ignores `\"\"` and its rotation engine cannot place `\"Local\"` in a real zone.",
				Optional:      true,
				Computed:      true,
				Validators:    []validator.String{validators.TimeZone()},
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"position_labels": schema.ListAttribute{
				MarkdownDescription: "Names of the schedule's positions, in position order: the first names " +
					"position 0 (\"Position 1\" in the Spike dashboard). Positions belong to the schedule, as " +
					"many as its busiest layer puts on call at once (`concurrency`), so one list names them " +
					"whichever layer is on call. A name here wins over a layer's own `position_labels` wherever " +
					"Spike shows a position's name; an empty string leaves the position to the layer's name. " +
					"Names must not start or end with whitespace, and the list must not end with an empty " +
					"string: Spike trims names and drops trailing empty ones.\n\n" +
					"Left unset, Terraform does not manage the names: a new schedule has none, and an existing " +
					"one keeps whatever Spike stores, names set in the Spike dashboard included, which the " +
					"attribute then reports without planning a change. Once set, Terraform manages them and a " +
					"change made in the dashboard shows as drift. Removing the attribute keeps the last names; " +
					"set `[]` to clear them.",
				ElementType: types.StringType,
				Optional:    true,
				Computed:    true,
				Validators: []validator.List{
					listvalidator.ValueStringsAre(validators.TrimmedOrEmpty()),
					noTrailingEmptyName(),
				},
				PlanModifiers: []planmodifier.List{keepStoredScheduleNames()},
			},
			"layers": schema.ListNestedAttribute{
				MarkdownDescription: "The rotation layers, in priority order: the first element is the lowest " +
					"priority and a later element overrides it. At least one; Spike refuses to delete the last " +
					"layer.",
				Required:     true,
				Validators:   []validator.List{listvalidator.SizeAtLeast(1)},
				NestedObject: layerSchema(),
			},
		},
	}
}

func layerSchema() schema.NestedAttributeObject {
	return schema.NestedAttributeObject{
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Layer id (24 hexadecimal characters), assigned by Spike. Stable while the " +
					"layer keeps its position; a layer removed and re-added gets a new id.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{computedLayerID()},
			},
			"index": schema.Int64Attribute{
				MarkdownDescription: "Layer priority index, assigned by Spike. A higher index overrides a lower " +
					"one. Indices can develop gaps as layers are added and removed.",
				Computed:      true,
				PlanModifiers: []planmodifier.Int64{computedLayerIndex()},
			},
			"users": schema.ListAttribute{
				MarkdownDescription: "Ids of the users in the rotation, in rotation order. Take them from the " +
					"`spike_user` data source. Each must be an active member of the organisation. Order matters " +
					"and duplicates are allowed. At least one.",
				ElementType: types.StringType,
				Required:    true,
				Validators: []validator.List{
					listvalidator.SizeAtLeast(1),
					listvalidator.ValueStringsAre(validators.ObjectID()),
				},
			},
			"rotation": schema.SingleNestedAttribute{
				MarkdownDescription: "How often the rotation hands off from one user to the next.",
				Required:            true,
				Attributes:          rotationAttributes(),
			},
			"restriction": schema.SingleNestedAttribute{
				MarkdownDescription: "Restricts this layer to certain hours; omit it for round-the-clock cover. " +
					"Use `daily` with `from`/`to` for the same window every day, or `weekly` with `windows`.",
				Optional:   true,
				Attributes: restrictionAttributes(),
			},
			"concurrency": schema.Int64Attribute{
				MarkdownDescription: "How many people this layer puts on call at once: from `1` (the default) to " +
					"the number of `users`. Each person on call holds a position, numbered from 0, which an " +
					"escalation policy can page on its own (`mode` and `position` of a schedule target). More " +
					"than one needs a Spike plan that includes concurrent on-call: on another plan Spike refuses the " +
					"apply, and a layer kept through a downgrade cannot change its positions or drop below that " +
					"many users until the plan is upgraded.\n\n" + keptWhenUnsetNote,
				Optional:      true,
				Computed:      true,
				Validators:    []validator.Int64{int64validator.AtLeast(1)},
				PlanModifiers: []planmodifier.Int64{keepStoredLayerInt64(defaultConcurrency)},
			},
			"position_labels": schema.ListAttribute{
				MarkdownDescription: "Names of this layer's positions, in position order: the first names " +
					"position 0 (\"Position 1\" in the Spike dashboard). At most `concurrency` names; an empty " +
					"string, or a missing name at the end, leaves that position unnamed. Names must not start " +
					"or end with whitespace, which Spike trims. Defaults to `[]`, no names. The schedule's own " +
					"`position_labels` take precedence over a layer's wherever Spike shows a position's name, so " +
					"a layer's name shows only for a position the schedule leaves unnamed.\n\n" + keptWhenUnsetNote,
				ElementType: types.StringType,
				Optional:    true,
				Computed:    true,
				Validators: []validator.List{
					listvalidator.ValueStringsAre(validators.TrimmedOrEmpty()),
				},
				PlanModifiers: []planmodifier.List{keepStoredLayerList(types.ListValueMust(types.StringType, nil))},
			},
			"position_handoff": schema.StringAttribute{
				MarkdownDescription: "How a layer with several people on call hands off: `together` (the " +
					"default) changes the whole group at each handoff, `staggered` changes one person at each " +
					"handoff.\n\n" + keptWhenUnsetNote,
				Optional: true,
				Computed: true,
				Validators: []validator.String{
					stringvalidator.OneOf(positionHandoffTogether, positionHandoffStaggered),
				},
				PlanModifiers: []planmodifier.String{
					keepStoredLayerString(types.StringValue(positionHandoffTogether)),
				},
			},
		},
	}
}

// keptWhenUnsetNote is how every position attribute behaves when left out.
const keptWhenUnsetNote = "Left unset, a new layer takes the default and an existing layer keeps whatever " +
	"Spike stores, so a configuration written before concurrent on-call never changes a layer edited in the " +
	"dashboard, and removing the attribute keeps its last value rather than resetting it: set the default " +
	"explicitly to go back. Layers are matched by their place in `layers`, so removing or reordering a layer " +
	"moves the layers after it into other layers' places, and those keep the positions stored there; set the " +
	"position attributes on every layer when any layer uses them."

func rotationAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"length": schema.Int64Attribute{
			MarkdownDescription: "How many `unit`s each person is on call before the handoff, at least 1.",
			Required:            true,
			Validators:          []validator.Int64{int64validator.AtLeast(1)},
		},
		"unit": schema.StringAttribute{
			MarkdownDescription: "Unit of `length`: one of " + quotedOneOf(rotationUnits) + ".",
			Required:            true,
			Validators:          []validator.String{stringvalidator.OneOf(rotationUnits...)},
		},
		"handoff": schema.StringAttribute{
			MarkdownDescription: "Wall-clock time of day the rotation hands off, `HH:MM` (24-hour) in the " +
				"schedule's `timezone`. Defaults to `00:00`. Spike ignores it for `minutes` and `hours` units.",
			Optional:   true,
			Computed:   true,
			Default:    stringdefault.StaticString(defaultHandoff),
			Validators: []validator.String{validators.ClockTime()},
		},
		"handoff_day": schema.StringAttribute{
			MarkdownDescription: "Day of the week the handoff falls on, one of " + quotedOneOf(weekdays) + ". " +
				"Allowed only when `unit` is `weeks`; Spike silently drops it for any other unit.",
			Optional:   true,
			Validators: []validator.String{stringvalidator.OneOf(weekdays...)},
		},
	}
}

func restrictionAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"type": schema.StringAttribute{
			MarkdownDescription: "`daily` (the same window every day, set `from` and `to`) or `weekly` " +
				"(a set of `windows`).",
			Required:   true,
			Validators: []validator.String{stringvalidator.OneOf(restrictionDaily, restrictionWeekly)},
		},
		"from": schema.StringAttribute{
			MarkdownDescription: "Start of the daily window, `HH:MM` (24-hour). Required for `daily`, and not " +
				"used for `weekly`. A window whose `to` is before its `from` runs overnight.",
			Optional:   true,
			Validators: []validator.String{validators.ClockTime()},
		},
		"to": schema.StringAttribute{
			MarkdownDescription: "End of the daily window, `HH:MM` (24-hour). Required for `daily`, and not used " +
				"for `weekly`.",
			Optional:   true,
			Validators: []validator.String{validators.ClockTime()},
		},
		"windows": schema.ListNestedAttribute{
			MarkdownDescription: "Weekly windows the layer is on call for. Required for `weekly`, and not used " +
				"for `daily`. At least one.",
			Optional:     true,
			Validators:   []validator.List{listvalidator.SizeAtLeast(1)},
			NestedObject: windowSchema(),
		},
	}
}

func windowSchema() schema.NestedAttributeObject {
	return schema.NestedAttributeObject{
		Attributes: map[string]schema.Attribute{
			"from_day": schema.StringAttribute{
				MarkdownDescription: "Day the window opens, one of " + quotedOneOf(weekdays) + ".",
				Required:            true,
				Validators:          []validator.String{stringvalidator.OneOf(weekdays...)},
			},
			"from_time": schema.StringAttribute{
				MarkdownDescription: "Time the window opens, `HH:MM` (24-hour).",
				Required:            true,
				Validators:          []validator.String{validators.ClockTime()},
			},
			"to_day": schema.StringAttribute{
				MarkdownDescription: "Day the window closes, one of " + quotedOneOf(weekdays) + ".",
				Required:            true,
				Validators:          []validator.String{stringvalidator.OneOf(weekdays...)},
			},
			"to_time": schema.StringAttribute{
				MarkdownDescription: "Time the window closes, `HH:MM` (24-hour).",
				Required:            true,
				Validators:          []validator.String{validators.ClockTime()},
			},
		},
	}
}

// quotedOneOf renders values as "`a`, `b` or `c`" for attribute descriptions.
func quotedOneOf(values []string) string {
	quoted := make([]string, len(values))
	for index, value := range values {
		quoted[index] = "`" + value + "`"
	}
	switch len(quoted) {
	case 0:
		return ""
	case 1:
		return quoted[0]
	default:
		return joinWithOr(quoted)
	}
}

func joinWithOr(quoted []string) string {
	result := ""
	for index, value := range quoted {
		switch {
		case index == 0:
			result = value
		case index == len(quoted)-1:
			result += " or " + value
		default:
			result += ", " + value
		}
	}
	return result
}

// noTrailingEmptyName refuses a list of schedule position names that ends with
// an empty one. Spike drops trailing empty names when it stores a schedule's
// names, so such a list would read back shorter than planned.
func noTrailingEmptyName() validator.List { return noTrailingEmptyNameValidator{} }

type noTrailingEmptyNameValidator struct{}

func (noTrailingEmptyNameValidator) Description(context.Context) string {
	return "must not end with an empty name"
}

func (validator noTrailingEmptyNameValidator) MarkdownDescription(ctx context.Context) string {
	return validator.Description(ctx)
}

func (validator noTrailingEmptyNameValidator) ValidateList(ctx context.Context, request validator.ListRequest, response *validator.ListResponse) {
	if request.ConfigValue.IsNull() || request.ConfigValue.IsUnknown() {
		return
	}
	elements := request.ConfigValue.Elements()
	if len(elements) == 0 {
		return
	}
	last, isString := elements[len(elements)-1].(types.String)
	if isString && !last.IsUnknown() && !last.IsNull() && last.ValueString() == "" {
		response.Diagnostics.AddAttributeError(request.Path, "Invalid Attribute Value",
			"The schedule's position names must not end with an empty name: Spike drops trailing empty names, "+
				"so the list would read back shorter. Remove the trailing \"\" entries; a position past the end "+
				"of the list is unnamed already.")
	}
}
