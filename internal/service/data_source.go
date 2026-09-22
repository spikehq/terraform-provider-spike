package service

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/datasourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"

	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
)

// NewDataSource is the spike_service data source constructor.
func NewDataSource() datasource.DataSource { return &serviceDataSource{} }

type serviceDataSource struct {
	provider *providerdata.Data
	api      servicesAPI
}

var (
	_ datasource.DataSourceWithConfigure        = &serviceDataSource{}
	_ datasource.DataSourceWithConfigValidators = &serviceDataSource{}
)

func (d *serviceDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_service"
}

func (d *serviceDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = dataSourceSchema()
}

func (d *serviceDataSource) ConfigValidators(_ context.Context) []datasource.ConfigValidator {
	return []datasource.ConfigValidator{
		datasourcevalidator.ExactlyOneOf(path.MatchRoot("id"), path.MatchRoot("name"), path.MatchRoot("counter_id")),
		// An id already names one service in the whole organisation.
		datasourcevalidator.Conflicting(path.MatchRoot("id"), path.MatchRoot("team_id")),
	}
}

func (d *serviceDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.provider = providerdata.From(req.ProviderData, &resp.Diagnostics)
	if d.provider != nil {
		d.api = servicesAPI{client: d.provider.Client}
	}
}

func (d *serviceDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var config serviceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	var (
		service serviceRecord
		teamID  string
	)
	switch {
	case !config.ID.IsNull():
		service, teamID = d.lookUpByID(ctx, config.ID.ValueString(), &resp.Diagnostics)
	case !config.CounterID.IsNull():
		service, teamID = d.lookUpByCounterID(ctx, config, &resp.Diagnostics)
	default:
		service, teamID = d.lookUpByName(ctx, config, &resp.Diagnostics)
	}
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, serviceState(d.provider, service, teamID))...)
}

// lookUpByID finds a service anywhere in the organisation. It returns no team
// to prefer: serviceState reports the service in the provider's default team
// if it is in it, else in the first of the organisation's teams it is in, and
// in none (a null team_id) when it is in none of them.
func (d *serviceDataSource) lookUpByID(ctx context.Context, serviceID string, diagnostics *diag.Diagnostics) (serviceRecord, string) {
	lookupTeamID, err := teamForReadByID(d.provider)
	if err != nil {
		diagnostics.AddError("Could not look up the service", err.Error())
		return serviceRecord{}, ""
	}

	service, err := d.api.read(ctx, serviceID, lookupTeamID)
	if isServiceNotFound(err) {
		diagnostics.AddAttributeError(path.Root("id"), "Service not found",
			fmt.Sprintf("No service with id %s exists in the %q organisation.",
				serviceID, d.provider.Directory.Organization().Name))
		return serviceRecord{}, ""
	}
	if err != nil {
		providerdata.ReportError(diagnostics, "Could not look up the service", err)
		return serviceRecord{}, ""
	}
	if service.Archived {
		diagnostics.AddAttributeError(path.Root("id"), "Service archived",
			fmt.Sprintf("Service %s (%q) has been archived. Archived services cannot be used.", serviceID, service.Name))
		return serviceRecord{}, ""
	}
	return service, ""
}

// lookUpByCounterID finds the one live service a team numbers counter_id.
//
// It reads the team's list of live services rather than the counterId read,
// which returns whichever matching service Spike resolves the counterId to,
// archived or not. Spike does not keep counterIds unique, so a counter_id two
// live services share is an error, as a name two services share is.
func (d *serviceDataSource) lookUpByCounterID(ctx context.Context, config serviceModel, diagnostics *diag.Diagnostics) (serviceRecord, string) {
	teamID := d.provider.ResolveTeamID(config.TeamID, path.Root("team_id"), diagnostics)
	if teamID == "" {
		return serviceRecord{}, ""
	}
	counterID := config.CounterID.ValueInt64()

	teamServices, err := d.api.listTeam(ctx, teamID)
	if err != nil {
		providerdata.ReportError(diagnostics, "Could not look up the service", err)
		return serviceRecord{}, ""
	}

	matches := servicesNumbered(teamServices, counterID)
	switch len(matches) {
	case 1:
		return matches[0], teamID
	case 0:
		diagnostics.AddAttributeError(path.Root("counter_id"), "Service not found",
			fmt.Sprintf("Team %s has no service with counter_id %d that is not archived.",
				describeTeam(d.provider, teamID), counterID))
	default:
		diagnostics.AddAttributeError(path.Root("counter_id"), "Several services match",
			fmt.Sprintf("%d services in team %s have counter_id %d: %s. Spike does not keep counter_ids unique, "+
				"so look the service up by id instead.",
				len(matches), describeTeam(d.provider, teamID), counterID, describeServices(matches)))
	}
	return serviceRecord{}, ""
}

// lookUpByName finds the one live service in a team with exactly this name.
func (d *serviceDataSource) lookUpByName(ctx context.Context, config serviceModel, diagnostics *diag.Diagnostics) (serviceRecord, string) {
	teamID := d.provider.ResolveTeamID(config.TeamID, path.Root("team_id"), diagnostics)
	if teamID == "" {
		return serviceRecord{}, ""
	}
	name := config.Name.ValueString()

	candidates, err := d.api.search(ctx, teamID, name)
	if err != nil {
		providerdata.ReportError(diagnostics, "Could not look up the service", err)
		return serviceRecord{}, ""
	}

	matches := servicesNamed(candidates, name)
	switch len(matches) {
	case 1:
		return matches[0], teamID
	case 0:
		detail := fmt.Sprintf("Team %s has no service named %q that is not archived.", describeTeam(d.provider, teamID), name)
		if similar := servicesNamedIgnoringCase(candidates, name); len(similar) > 0 {
			detail += " Names are matched exactly, including letter case. Similar: " + describeServices(similar) + "."
		}
		diagnostics.AddAttributeError(path.Root("name"), "Service not found", detail)
	default:
		diagnostics.AddAttributeError(path.Root("name"), "Several services match",
			fmt.Sprintf("%d services in team %s are named %q: %s. Look the service up by id or counter_id instead.",
				len(matches), describeTeam(d.provider, teamID), name, describeServices(matches)))
	}
	return serviceRecord{}, ""
}
