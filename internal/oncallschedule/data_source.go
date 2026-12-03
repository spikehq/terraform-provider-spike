// Package oncallschedule provides the spike_oncall_schedule data source and
// resource.
//
// The data source reads a schedule by id or name and works against every Spike
// deployment. The resource manages a schedule's layers end to end, but needs two
// API routes that older deployments lack: GET /on-calls/:id/config, which reads a
// schedule's rotation layers back (a plain read by id returns them only as bare
// ids), and DELETE /on-calls/:id, the API-key archive. Against a deployment
// without them, the resource's reads and destroys fail with a clear "unknown
// route" error, and the data source is the read-only fallback.
package oncallschedule

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/datasourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"

	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
)

// NewDataSource is the spike_oncall_schedule constructor.
func NewDataSource() datasource.DataSource { return &dataSource{} }

type dataSource struct {
	provider *providerdata.Data
}

var (
	_ datasource.DataSourceWithConfigure        = &dataSource{}
	_ datasource.DataSourceWithConfigValidators = &dataSource{}
)

func (d *dataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_oncall_schedule"
}

func (d *dataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = dataSourceSchema()
}

func (d *dataSource) ConfigValidators(_ context.Context) []datasource.ConfigValidator {
	return []datasource.ConfigValidator{
		datasourcevalidator.ExactlyOneOf(path.MatchRoot("id"), path.MatchRoot("name")),
		// An id already names one schedule of the organisation, and the read by
		// id ignores teams, so a team to search in would be silently meaningless.
		datasourcevalidator.Conflicting(path.MatchRoot("id"), path.MatchRoot("team_id")),
	}
}

func (d *dataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.provider = providerdata.From(req.ProviderData, &resp.Diagnostics)
}

func (d *dataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var config dataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	var (
		schedule       scheduleDocument
		searchedTeamID string
		found          bool
	)
	if !config.ID.IsNull() {
		schedule, found = d.findByID(ctx, config.ID.ValueString(), path.Root("id"), &resp.Diagnostics)
	} else {
		schedule, searchedTeamID, found = d.findByName(ctx, config, &resp.Diagnostics)
	}
	if !found {
		return
	}

	creatorTimezone, ok := d.creatorTimezone(ctx, schedule, &resp.Diagnostics)
	if !ok {
		return
	}

	// Who goes on call next has a route of its own.
	onCallNext, err := scheduleAPI{client: d.provider.Client}.whoIsOnCallNext(ctx, schedule.ID)
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not read who is on call next", err)
		return
	}

	state := flattenSchedule(schedule, onCallNext, searchedTeamID, creatorTimezone)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

// findByID reads the schedule an id names. attribute is the configuration
// attribute the id came from, which is where any error is reported.
func (d *dataSource) findByID(ctx context.Context, scheduleID string, attribute path.Path, diagnostics *diag.Diagnostics) (scheduleDocument, bool) {
	schedules := scheduleAPI{client: d.provider.Client}

	schedule, err := schedules.get(ctx, scheduleID)
	if err != nil {
		d.reportLookupError(diagnostics, attribute, scheduleID, schedule, err)
		return scheduleDocument{}, false
	}
	return schedule, true
}

// findByName finds the schedule with this exact name among a team's live
// schedules, then reads it by id so that both lookups map the same response.
// The list is used only to turn the name into an id: its entries have a
// different shape from the read by id.
func (d *dataSource) findByName(ctx context.Context, config dataSourceModel, diagnostics *diag.Diagnostics) (scheduleDocument, string, bool) {
	teamID := d.provider.ResolveTeamID(config.TeamID, path.Root("team_id"), diagnostics)
	if teamID == "" {
		return scheduleDocument{}, "", false
	}
	team, _ := d.provider.Directory.Team(teamID)

	schedules := scheduleAPI{client: d.provider.Client}
	teamSchedules, err := schedules.listInTeam(ctx, teamID)
	if err != nil {
		providerdata.ReportError(diagnostics, "Could not list on-call schedules", err)
		return scheduleDocument{}, "", false
	}

	match, failure := scheduleNamed(teamSchedules, config.Name.ValueString(), team.Name)
	if failure != nil {
		diagnostics.AddAttributeError(path.Root("name"), failure.summary, failure.detail)
		return scheduleDocument{}, "", false
	}

	// The schedule can still be deleted between the two calls.
	schedule, found := d.findByID(ctx, match.ID, path.Root("name"), diagnostics)
	return schedule, teamID, found
}

// reportLookupError explains why an id names no usable schedule.
func (d *dataSource) reportLookupError(diagnostics *diag.Diagnostics, attribute path.Path, scheduleID string, schedule scheduleDocument, err error) {
	organisationName := d.provider.Directory.Organization().Name

	switch {
	case errors.Is(err, errScheduleNotFound):
		diagnostics.AddAttributeError(attribute, "On-call schedule not found",
			fmt.Sprintf("The %q organisation has no on-call schedule with id %q.", organisationName, scheduleID))
	case errors.Is(err, errScheduleArchived):
		diagnostics.AddAttributeError(attribute, "On-call schedule deleted",
			fmt.Sprintf("On-call schedule %q (%s) has been deleted in Spike, which keeps it only as an "+
				"archived record with no way to restore it. Point the configuration at a live schedule.",
				schedule.Name, scheduleID))
	default:
		providerdata.ReportError(diagnostics, "Could not read the on-call schedule", err)
	}
}

// creatorTimezone returns the profile time zone of the schedule's creator when
// effectiveTimezone needs it, i.e. only for schedules without a zone of their
// own; the member list is not fetched otherwise.
//
// The directory holds active members only. For a schedule without its own zone,
// Spike's engine uses the creator's profile zone even when that creator has since
// left the organisation, whose profile the provider cannot see. The data source
// then reports Etc/UTC and says so in a warning rather than silently.
func (d *dataSource) creatorTimezone(ctx context.Context, schedule scheduleDocument, diagnostics *diag.Diagnostics) (string, bool) {
	if schedule.Timezone != "" || schedule.CreatorID == "" {
		return "", true
	}

	creator, found, err := d.provider.Directory.User(ctx, schedule.CreatorID)
	if err != nil {
		providerdata.ReportError(diagnostics, "Could not resolve the on-call schedule's time zone", err)
		return "", false
	}
	if !found {
		diagnostics.AddAttributeWarning(path.Root("timezone"), "On-call schedule time zone is uncertain",
			fmt.Sprintf("On-call schedule %q (%s) has no time zone of its own, so Spike's rotation engine places "+
				"its handoffs in the profile time zone of the member who created it (%s). That member is no "+
				"longer an active member of the %q organisation and the provider cannot read their profile, "+
				"so timezone reports %s, which may not be the zone Spike uses. Giving the schedule a time "+
				"zone of its own removes the doubt.",
				schedule.Name, schedule.ID, schedule.CreatorID, d.provider.Directory.Organization().Name,
				defaultScheduleTimezone))
		return "", true
	}
	return creator.Timezone, true
}
