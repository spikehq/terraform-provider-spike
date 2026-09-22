// Package user provides the spike_user data source.
//
// Users are read-only in this provider: inviting people cannot be done with an
// API key, and membership belongs to people, not configuration.
package user

import (
	"context"
	"fmt"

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

// NewDataSource is the spike_user constructor.
func NewDataSource() datasource.DataSource { return &dataSource{} }

type dataSource struct {
	provider *providerdata.Data
}

type dataSourceModel struct {
	ID        types.String `tfsdk:"id"`
	Email     types.String `tfsdk:"email"`
	FirstName types.String `tfsdk:"first_name"`
	LastName  types.String `tfsdk:"last_name"`
	FullName  types.String `tfsdk:"full_name"`
	Role      types.String `tfsdk:"role"`
	Timezone  types.String `tfsdk:"timezone"`
	TeamIDs   types.List   `tfsdk:"team_ids"`
}

var (
	_ datasource.DataSourceWithConfigure        = &dataSource{}
	_ datasource.DataSourceWithConfigValidators = &dataSource{}
)

func (d *dataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_user"
}

func (d *dataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Looks up an active member of the organisation by exactly one of `email` or `id`. " +
			"Use its `id` in escalation policy targets and alert routing rule actions. Removed users are never " +
			"returned.\n\n" +
			"Users are read-only in this provider: invite and remove people in the Spike dashboard.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "User id (24 hexadecimal characters).",
				Optional:            true,
				Computed:            true,
				Validators:          []validator.String{validators.ObjectID()},
			},
			"email": schema.StringAttribute{
				MarkdownDescription: "Email address, matched in full but ignoring case.",
				Optional:            true,
				Computed:            true,
			},
			"first_name": schema.StringAttribute{MarkdownDescription: "First name.", Computed: true},
			"last_name":  schema.StringAttribute{MarkdownDescription: "Last name.", Computed: true},
			"full_name":  schema.StringAttribute{MarkdownDescription: "First and last name.", Computed: true},
			"role": schema.StringAttribute{
				MarkdownDescription: "Organisation role, e.g. `admin` or `responder`.",
				Computed:            true,
			},
			"timezone": schema.StringAttribute{
				MarkdownDescription: "The user's IANA time zone from their Spike profile, e.g. `Europe/London`.",
				Computed:            true,
			},
			"team_ids": schema.ListAttribute{
				MarkdownDescription: "Ids of the teams the user belongs to.",
				ElementType:         types.StringType,
				Computed:            true,
			},
		},
	}
}

func (d *dataSource) ConfigValidators(_ context.Context) []datasource.ConfigValidator {
	return []datasource.ConfigValidator{
		datasourcevalidator.ExactlyOneOf(path.MatchRoot("id"), path.MatchRoot("email")),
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

	organisation := d.provider.Directory
	var (
		member directory.User
		found  bool
		err    error
	)
	if !config.Email.IsNull() {
		member, found, err = organisation.UserByEmail(ctx, config.Email.ValueString())
	} else {
		member, found, err = organisation.User(ctx, config.ID.ValueString())
	}
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not look up the user", err)
		return
	}
	if !found {
		resp.Diagnostics.AddError("User not found", fmt.Sprintf(
			"No active member of %q matches. Removed users cannot be referenced.",
			organisation.Organization().Name))
		return
	}

	teamIDs := member.TeamIDs
	if teamIDs == nil {
		teamIDs = []string{}
	}
	teamIDList, diagnostics := types.ListValueFrom(ctx, types.StringType, teamIDs)
	resp.Diagnostics.Append(diagnostics...)

	state := dataSourceModel{
		ID:        types.StringValue(member.ID),
		Email:     types.StringValue(member.Email),
		FirstName: types.StringValue(member.FirstName),
		LastName:  types.StringValue(member.LastName),
		FullName:  types.StringValue(member.FullName()),
		Role:      types.StringValue(member.Role),
		Timezone:  types.StringValue(member.Timezone),
		TeamIDs:   teamIDList,
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}
