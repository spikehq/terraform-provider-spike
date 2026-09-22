package escalationpolicy

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/datasourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// NewDataSource is the spike_escalation_policy data source constructor.
func NewDataSource() datasource.DataSource { return &policyDataSource{} }

type policyDataSource struct {
	provider *providerdata.Data
	api      policyAPI
}

type policyDataSourceModel struct {
	ID           types.String `tfsdk:"id"`
	Name         types.String `tfsdk:"name"`
	TeamID       types.String `tfsdk:"team_id"`
	Description  types.String `tfsdk:"description"`
	DelayMinutes types.Int64  `tfsdk:"delay_minutes"`
}

var (
	_ datasource.DataSourceWithConfigure        = &policyDataSource{}
	_ datasource.DataSourceWithConfigValidators = &policyDataSource{}
)

func (d *policyDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_escalation_policy"
}

func (d *policyDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Looks up an active escalation policy by exactly one of `id` or `name` (within a " +
			"team). Use it to point integrations and alert routing rules at a policy managed outside this " +
			"configuration. Archived policies are never returned.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Policy id (24 hexadecimal characters).",
				Optional:            true,
				Computed:            true,
				Validators:          []validator.String{validators.ObjectID()},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Policy name, matched exactly (case-sensitive). Spike allows duplicate " +
					"names; the lookup fails if more than one policy in the team has this name.",
				Optional: true,
				Computed: true,
			},
			"team_id": schema.StringAttribute{
				MarkdownDescription: "Team to search when looking up by `name`. Defaults to the provider's " +
					"`team_id`. Cannot be combined with `id`; after a lookup by `id` it holds the first of the " +
					"policy's teams.",
				Optional:   true,
				Computed:   true,
				Validators: []validator.String{validators.ObjectID()},
			},
			"description": schema.StringAttribute{
				MarkdownDescription: "What the policy is for, or null when it has no description.",
				Computed:            true,
			},
			"delay_minutes": schema.Int64Attribute{
				MarkdownDescription: "Minutes Spike waits after an incident opens before the first step fires.",
				Computed:            true,
			},
		},
	}
}

func (d *policyDataSource) ConfigValidators(_ context.Context) []datasource.ConfigValidator {
	return []datasource.ConfigValidator{
		datasourcevalidator.ExactlyOneOf(path.MatchRoot("id"), path.MatchRoot("name")),
		datasourcevalidator.Conflicting(path.MatchRoot("id"), path.MatchRoot("team_id")),
	}
}

func (d *policyDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.provider = providerdata.From(req.ProviderData, &resp.Diagnostics)
	if d.provider != nil {
		d.api = policyAPI{client: d.provider.Client}
	}
}

func (d *policyDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var config policyDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	policyID := config.ID.ValueString()
	teamID := types.StringNull()
	if config.ID.IsNull() {
		searchTeamID := d.provider.ResolveTeamID(config.TeamID, path.Root("team_id"), &resp.Diagnostics)
		if resp.Diagnostics.HasError() || searchTeamID == "" {
			return
		}
		policyID = d.findByName(ctx, searchTeamID, config.Name.ValueString(), &resp.Diagnostics)
		if resp.Diagnostics.HasError() {
			return
		}
		teamID = types.StringValue(searchTeamID)
	}

	stored, found, err := d.api.get(ctx, policyID)
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not read the escalation policy", err)
		return
	}
	if !found {
		resp.Diagnostics.AddError("Escalation policy not found",
			fmt.Sprintf("No active escalation policy has id %s in this organisation. Archived policies cannot be "+
				"looked up.", policyID))
		return
	}

	// A lookup by id reports the policy's first team; Spike can list several.
	if teamID.IsNull() && len(stored.TeamIDs) > 0 {
		teamID = types.StringValue(stored.TeamIDs[0])
	}

	state := policyDataSourceModel{
		ID:           types.StringValue(stored.ID),
		Name:         types.StringValue(stored.Name),
		TeamID:       teamID,
		Description:  descriptionFrom(stored.Description),
		DelayMinutes: types.Int64Value(delayFrom(stored.Delay)),
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

// findByName returns the id of the one policy of teamID named exactly name.
// Spike's search matches substrings and ignores case, and names are not
// unique, so the exact match is made here.
func (d *policyDataSource) findByName(ctx context.Context, teamID, name string, diagnostics *diag.Diagnostics) string {
	candidates, err := d.api.searchByName(ctx, teamID, name)
	if err != nil {
		providerdata.ReportError(diagnostics, "Could not search escalation policies", err)
		return ""
	}

	var matchingIDs []string
	for _, candidate := range candidates {
		if candidate.Name == name {
			matchingIDs = append(matchingIDs, candidate.ID)
		}
	}

	teamLabel := teamID
	if team, found := d.provider.Directory.Team(teamID); found {
		teamLabel = fmt.Sprintf("%q (%s)", team.Name, team.ID)
	}
	switch len(matchingIDs) {
	case 1:
		return matchingIDs[0]
	case 0:
		diagnostics.AddAttributeError(path.Root("name"), "Escalation policy not found",
			fmt.Sprintf("Team %s has no active escalation policy named exactly %q.", teamLabel, name))
	default:
		diagnostics.AddAttributeError(path.Root("name"), "Several escalation policies match",
			fmt.Sprintf("Team %s has %d active escalation policies named %q (ids %s). Look the policy up by id.",
				teamLabel, len(matchingIDs), name, strings.Join(matchingIDs, ", ")))
	}
	return ""
}
