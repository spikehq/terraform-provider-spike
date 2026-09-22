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
}

// dataSourceSchema describes spike_oncall_schedule.
func dataSourceSchema() schema.Schema {
	return schema.Schema{
		MarkdownDescription: "Looks up a Spike on-call schedule by exactly one of `id` or `name` (within a team). " +
			"Use its `id` wherever an escalation policy pages an on-call schedule. Archived schedules are never " +
			"returned.\n\n" +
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
		},
	}
}
