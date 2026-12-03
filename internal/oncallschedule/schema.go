package oncallschedule

import (
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// dataSourceModel is the spike_oncall_schedule configuration and state.
type dataSourceModel struct {
	ID       types.String `tfsdk:"id"`
	Name     types.String `tfsdk:"name"`
	TeamID   types.String `tfsdk:"team_id"`
	TeamIDs  types.List   `tfsdk:"team_ids"`
	Timezone types.String `tfsdk:"timezone"`
	// ActiveShifts and NextShifts are everyone on call now and everyone going
	// on call next, in position order.
	ActiveShifts types.List `tfsdk:"active_shifts"`
	NextShifts   types.List `tfsdk:"next_shifts"`
	// PositionLabels are the names the schedule gives its positions.
	PositionLabels types.List `tfsdk:"position_labels"`
}

// shiftModel is one person on call now or next.
type shiftModel struct {
	UserID        types.String `tfsdk:"user_id"`
	Position      types.Int64  `tfsdk:"position"`
	PositionLabel types.String `tfsdk:"position_label"`
	Start         types.String `tfsdk:"start"`
	End           types.String `tfsdk:"end"`
}

// shiftObjectType is the Terraform type of one element of active_shifts and
// next_shifts, derived from the schema.
var shiftObjectType = dataSourceSchema().Attributes["active_shifts"].GetType().(types.ListType).ElemType.(types.ObjectType)

// shiftAttributes describes one person on call, for active_shifts and
// next_shifts.
func shiftAttributes(when string) map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"user_id": schema.StringAttribute{
			MarkdownDescription: "Id of the user " + when + ". Null when the user's record no longer exists.",
			Computed:            true,
		},
		"position": schema.Int64Attribute{
			MarkdownDescription: "The position this person holds, counted from 0 as the Spike API counts it: " +
				"`0` is \"Position 1\" in the Spike dashboard. The `position` of an escalation policy's " +
				"schedule target pages this person.",
			Computed: true,
		},
		"position_label": schema.StringAttribute{
			MarkdownDescription: "The position's name, such as `Primary`, or null when it has none.",
			Computed:            true,
		},
		"start": schema.StringAttribute{
			MarkdownDescription: "When the shift starts, an RFC 3339 timestamp in UTC.",
			Computed:            true,
		},
		"end": schema.StringAttribute{
			MarkdownDescription: "When the shift ends, an RFC 3339 timestamp in UTC.",
			Computed:            true,
		},
	}
}

// dataSourceSchema describes spike_oncall_schedule.
func dataSourceSchema() schema.Schema {
	return schema.Schema{
		MarkdownDescription: "Looks up a Spike on-call schedule by exactly one of `id` or `name` (within a team). " +
			"Use its `id` wherever an escalation policy pages an on-call schedule. Archived schedules are never " +
			"returned. It also reports who is on call now and next, which changes as the rotation turns, so " +
			"every refresh reads it anew.\n\n" +
			"Schedules are read-only in this provider for now; create and edit them in the Spike dashboard. The " +
			"Spike API cannot yet return a schedule's rotation layers or archive a schedule with an API key, so " +
			"Terraform could neither detect drift in nor destroy a schedule it created.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Schedule id (24 hexadecimal characters), as shown in the schedule's URL in " +
					"the Spike dashboard. Set exactly one of `id` and `name`.",
				Optional:   true,
				Computed:   true,
				Validators: []validator.String{validators.ObjectID()},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Schedule name, matched exactly (case and spacing included) against the " +
					"schedules of `team_id`. Spike does not require names to be unique, so the lookup fails " +
					"when several schedules in the team share the name; look the schedule up by `id` then.",
				Optional:   true,
				Computed:   true,
				Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"team_id": schema.StringAttribute{
				MarkdownDescription: "With `name`: the team to search, defaulting to the provider's `team_id`. " +
					"With `id` it cannot be set, and reports the schedule's first team. In both cases it is " +
					"always one of `team_ids`.",
				Optional:   true,
				Computed:   true,
				Validators: []validator.String{validators.ObjectID()},
			},
			"team_ids": schema.ListAttribute{
				MarkdownDescription: "Every team the schedule belongs to, in the order Spike stores them. " +
					"Schedules created through the API belong to one team; the dashboard can add more.",
				ElementType: types.StringType,
				Computed:    true,
			},
			"timezone": schema.StringAttribute{
				MarkdownDescription: "IANA time zone that the schedule's handoff times and restriction windows " +
					"are wall-clock times in, e.g. `Europe/London`, reported exactly as Spike stores it. Spike " +
					"does not check the name when a schedule is saved; its rotation engine places a schedule " +
					"whose zone it does not recognise (a typo such as `Asia/Kolkatta`, or `Local`) in UTC.\n\n" +
					"Schedules created before Spike stored a time zone on the schedule have none of their own. " +
					"Spike's rotation engine then uses the profile time zone of the member who created the " +
					"schedule, and `Etc/UTC` when that member has none. For such schedules this attribute " +
					"reports the creator's zone, like the engine, rather than the `Etc/UTC` that Spike's own " +
					"API responses show. When the creator has since left the organisation the provider cannot " +
					"see their profile: it reports `Etc/UTC` and adds a warning, because the engine may be " +
					"using the former member's zone.",
				Computed: true,
			},
			"position_labels": schema.ListAttribute{
				MarkdownDescription: "Names the schedule gives its positions, in position order: the first " +
					"names position 0 (\"Position 1\" in the Spike dashboard). Empty when the schedule names " +
					"none, and on a Spike API that does not support naming a schedule's positions. A name here " +
					"wins over a layer's own; an empty string leaves that position to the layer's name. " +
					"`position_label` in `active_shifts` and `next_shifts` is the name Spike shows.",
				ElementType: types.StringType,
				Computed:    true,
			},
			"active_shifts": schema.ListNestedAttribute{
				MarkdownDescription: "Everyone on call on the schedule now, in position order, with the " +
					"personal modes Spike applies (such as a member's cover) already applied. Empty when nobody " +
					"is on call. A layer can put several people on call at once (its `concurrency`), so read " +
					"this list rather than assuming one person.",
				Computed:     true,
				NestedObject: schema.NestedAttributeObject{Attributes: shiftAttributes("on call")},
			},
			"next_shifts": schema.ListNestedAttribute{
				MarkdownDescription: "Everyone who goes on call next, in position order: every shift starting at " +
					"the earliest upcoming start within the next seven days. Empty when nobody does.",
				Computed:     true,
				NestedObject: schema.NestedAttributeObject{Attributes: shiftAttributes("going on call")},
			},
		},
	}
}
