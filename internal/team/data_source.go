// Package team provides the spike_team data source.
//
// Teams are read-only in this provider: Spike refuses to create a team with an
// API key, and deleting one hard-deletes it along with records it owns alone.
package team

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/datasourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/directory"
	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// NewDataSource is the spike_team constructor.
func NewDataSource() datasource.DataSource { return &dataSource{} }

type dataSource struct {
	provider *providerdata.Data
}

type dataSourceModel struct {
	ID          types.String `tfsdk:"id"`
	Name        types.String `tfsdk:"name"`
	UID         types.String `tfsdk:"uid"`
	Description types.String `tfsdk:"description"`
	Private     types.Bool   `tfsdk:"private"`
	IsDefault   types.Bool   `tfsdk:"is_default"`
	MemberIDs   types.List   `tfsdk:"member_ids"`
}

var (
	_ datasource.DataSourceWithConfigure        = &dataSource{}
	_ datasource.DataSourceWithConfigValidators = &dataSource{}
)

func (d *dataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_team"
}

func (d *dataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Looks up one of the organisation's teams by exactly one of `id`, `name` or `uid`. " +
			"Use its `id` wherever a resource or the provider takes a `team_id`.\n\n" +
			"Teams are read-only in this provider: create and delete them in the Spike dashboard.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Team id (24 hexadecimal characters). This is what every `team_id` takes.",
				Optional:            true,
				Computed:            true,
				Validators:          []validator.String{validators.ObjectID()},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Team name, matched in full but ignoring case.",
				Optional:            true,
				Computed:            true,
			},
			"uid": schema.StringAttribute{
				MarkdownDescription: "Short team slug shown in dashboard URLs, e.g. `plat`, matched ignoring " +
					"case. It is not an id: `team_id` arguments do not accept it. It can be renamed, so prefer `id` " +
					"for lasting references.",
				Optional: true,
				Computed: true,
			},
			"description": schema.StringAttribute{
				MarkdownDescription: "Team description, or null when it has none.",
				Computed:            true,
			},
			"private": schema.BoolAttribute{
				MarkdownDescription: "Whether the team is private.",
				Computed:            true,
			},
			"is_default": schema.BoolAttribute{
				MarkdownDescription: "Whether this is the organisation's default team.",
				Computed:            true,
			},
			"member_ids": schema.ListAttribute{
				MarkdownDescription: "User ids of the team's members.",
				ElementType:         types.StringType,
				Computed:            true,
			},
		},
	}
}

func (d *dataSource) ConfigValidators(_ context.Context) []datasource.ConfigValidator {
	return []datasource.ConfigValidator{
		datasourcevalidator.ExactlyOneOf(path.MatchRoot("id"), path.MatchRoot("name"), path.MatchRoot("uid")),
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

	team, err := d.find(config)
	if err != nil {
		resp.Diagnostics.AddError("Team not found", err.Error())
		return
	}

	memberIDs, diagnostics := types.ListValueFrom(ctx, types.StringType, nonNil(team.MemberIDs))
	resp.Diagnostics.Append(diagnostics...)

	state := dataSourceModel{
		ID:          types.StringValue(team.ID),
		Name:        types.StringValue(team.Name),
		UID:         types.StringValue(team.UID),
		Description: descriptionValue(team.Description),
		Private:     types.BoolValue(team.Private),
		IsDefault:   types.BoolValue(team.IsDefault),
		MemberIDs:   memberIDs,
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (d *dataSource) find(config dataSourceModel) (directory.Team, error) {
	organisation := d.provider.Directory

	var matches []directory.Team
	for _, team := range organisation.Teams() {
		switch {
		case !config.ID.IsNull() && team.ID == config.ID.ValueString(),
			!config.Name.IsNull() && strings.EqualFold(team.Name, config.Name.ValueString()),
			!config.UID.IsNull() && strings.EqualFold(team.UID, config.UID.ValueString()):
			matches = append(matches, team)
		}
	}

	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return directory.Team{}, fmt.Errorf("no team matches. Teams in %q: %s",
			organisation.Organization().Name, organisation.DescribeTeams())
	default:
		return directory.Team{}, fmt.Errorf("%d teams match; look the team up by id instead. Teams: %s",
			len(matches), organisation.DescribeTeams())
	}
}

// descriptionValue follows the provider-wide convention: an empty description
// is null, never "".
func descriptionValue(description string) types.String {
	if description == "" {
		return types.StringNull()
	}
	return types.StringValue(description)
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}
