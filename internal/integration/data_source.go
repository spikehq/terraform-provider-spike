package integration

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/datasourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"

	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
)

// NewDataSource is the spike_integration data source constructor.
func NewDataSource() datasource.DataSource { return &integrationDataSource{} }

type integrationDataSource struct {
	provider *providerdata.Data
	api      integrationAPI
}

var (
	_ datasource.DataSourceWithConfigure        = &integrationDataSource{}
	_ datasource.DataSourceWithConfigValidators = &integrationDataSource{}
)

func (d *integrationDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_integration"
}

func (d *integrationDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = dataSourceSchema()
}

func (d *integrationDataSource) ConfigValidators(_ context.Context) []datasource.ConfigValidator {
	return []datasource.ConfigValidator{
		datasourcevalidator.ExactlyOneOf(path.MatchRoot("id"), path.MatchRoot("name")),
		datasourcevalidator.Conflicting(path.MatchRoot("id"), path.MatchRoot("team_id")),
	}
}

func (d *integrationDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.provider = providerdata.From(req.ProviderData, &resp.Diagnostics)
	if d.provider != nil {
		d.api = integrationAPI{client: d.provider.Client}
	}
}

func (d *integrationDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var config integrationModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	integrationID := config.ID.ValueString()
	lookupTeamID := "" // the team a name lookup searched; empty for a lookup by id
	if config.ID.IsNull() {
		lookupTeamID = d.provider.ResolveTeamID(config.TeamID, path.Root("team_id"), &resp.Diagnostics)
		if lookupTeamID == "" {
			return // ResolveTeamID has explained why
		}
		integrationID = d.findIDByName(ctx, lookupTeamID, config.Name.ValueString(), &resp.Diagnostics)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	// List rows are unpopulated and carry no webhook URL, so the match is
	// always read in full, through the same mapping the resource uses.
	record, found, err := d.api.get(ctx, integrationID)
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not read the integration", err)
		return
	}
	if !found {
		resp.Diagnostics.AddError("Integration not found",
			fmt.Sprintf("No active integration of this organisation has id %s. It may have been archived.",
				integrationID))
		return
	}

	var model integrationModel
	var warnings diag.Diagnostics
	if lookupTeamID != "" {
		model, warnings = integrationFoundInTeam(record, lookupTeamID, d.provider.HooksURL)
	} else {
		model, warnings = integrationFromRecord(record, d.provider.HooksURL, approximateInexactSettings)
	}
	resp.Diagnostics.Append(warnings...)
	resp.Diagnostics.Append(resp.State.Set(ctx, model)...)
}

// findIDByName returns the id of the one integration in the team with exactly
// this name. Spike does not keep names unique, so several matches are an error
// rather than a guess.
func (d *integrationDataSource) findIDByName(ctx context.Context, teamID, name string, diagnostics *diag.Diagnostics) string {
	matches, err := d.api.findByName(ctx, teamID, name)
	if err != nil {
		providerdata.ReportError(diagnostics, "Could not list the team's integrations", err)
		return ""
	}

	teamName := teamID
	if team, found := d.provider.Directory.Team(teamID); found {
		teamName = team.Name
	}

	switch len(matches) {
	case 1:
		return matches[0].ID
	case 0:
		diagnostics.AddAttributeError(path.Root("name"), "Integration not found",
			fmt.Sprintf("Team %q has no active integration named %q. Names are matched exactly, including case.",
				teamName, name))
	default:
		ids := make([]string, 0, len(matches))
		for _, match := range matches {
			ids = append(ids, match.ID)
		}
		diagnostics.AddAttributeError(path.Root("name"), "Several integrations have this name",
			fmt.Sprintf("Team %q has %d integrations named %q (ids %s). Look the one you want up by id.",
				teamName, len(matches), name, strings.Join(ids, ", ")))
	}
	return ""
}
