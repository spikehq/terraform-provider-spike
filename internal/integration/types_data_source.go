package integration

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"

	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
)

// NewTypesDataSource is the spike_integration_types data source constructor.
func NewTypesDataSource() datasource.DataSource { return &typesDataSource{} }

type typesDataSource struct {
	api integrationAPI
}

var _ datasource.DataSourceWithConfigure = &typesDataSource{}

func (d *typesDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_integration_types"
}

func (d *typesDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = typesDataSourceSchema()
}

func (d *typesDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if provider := providerdata.From(req.ProviderData, &resp.Diagnostics); provider != nil {
		d.api = integrationAPI{client: provider.Client}
	}
}

func (d *typesDataSource) Read(ctx context.Context, _ datasource.ReadRequest, resp *datasource.ReadResponse) {
	catalog, err := d.api.availableTypes(ctx)
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not read Spike's integration types", err)
		return
	}
	state := integrationTypesModel{Types: integrationTypesFromCatalog(catalog)}
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}
