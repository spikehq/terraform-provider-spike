package outboundwebhook

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/datasourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"

	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
)

// NewDataSource is the spike_outbound_webhook data source constructor.
func NewDataSource() datasource.DataSource { return &webhookDataSource{} }

type webhookDataSource struct {
	provider *providerdata.Data
}

var (
	_ datasource.DataSourceWithConfigure        = &webhookDataSource{}
	_ datasource.DataSourceWithConfigValidators = &webhookDataSource{}
)

func (d *webhookDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_outbound_webhook"
}

func (d *webhookDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = dataSourceSchema()
}

func (d *webhookDataSource) ConfigValidators(_ context.Context) []datasource.ConfigValidator {
	return []datasource.ConfigValidator{
		datasourcevalidator.ExactlyOneOf(path.MatchRoot("id"), path.MatchRoot("name")),
	}
}

func (d *webhookDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.provider = providerdata.From(req.ProviderData, &resp.Diagnostics)
}

func (d *webhookDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var config webhookModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	teamID := d.provider.ResolveTeamID(config.TeamID, path.Root("team_id"), &resp.Diagnostics)
	if teamID == "" || resp.Diagnostics.HasError() {
		return
	}
	api := webhooksAPI{client: d.provider.Client}

	webhookID := config.ID.ValueString()
	if !config.Name.IsNull() {
		webhooks, err := api.list(ctx, teamID)
		if err != nil {
			providerdata.ReportError(&resp.Diagnostics, "Could not list the team's outbound webhooks", err)
			return
		}
		webhookID, err = webhookIDNamed(webhooks, config.Name.ValueString())
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("name"), "Outbound webhook not found", err.Error())
			return
		}
	}

	// Read the webhook by id even after finding it by name: the list omits the
	// schema defaults, and going through get keeps the data source identical to
	// the resource.
	document, err := api.get(ctx, teamID, webhookID)
	if errors.Is(err, errWebhookNotFound) {
		resp.Diagnostics.AddError("Outbound webhook not found", fmt.Sprintf(
			"Team %s has no active outbound webhook with id %s. Spike only finds a webhook through a team it "+
				"belongs to, and never returns archived webhooks.", teamID, webhookID))
		return
	}
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not read the outbound webhook", err)
		return
	}

	state, diagnostics := flattenWebhook(document, teamID)
	resp.Diagnostics.Append(diagnostics...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}
