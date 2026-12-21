// Package catalog lists every resource and data source the provider serves.
package catalog

import (
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/spikehq/terraform-provider-spike/internal/alertroutingrule"
	"github.com/spikehq/terraform-provider-spike/internal/escalationpolicy"
	"github.com/spikehq/terraform-provider-spike/internal/integration"
	"github.com/spikehq/terraform-provider-spike/internal/oncallschedule"
	"github.com/spikehq/terraform-provider-spike/internal/outboundwebhook"
	"github.com/spikehq/terraform-provider-spike/internal/provider"
	"github.com/spikehq/terraform-provider-spike/internal/service"
	"github.com/spikehq/terraform-provider-spike/internal/team"
	"github.com/spikehq/terraform-provider-spike/internal/user"
)

// All is the complete provider catalog.
func All() provider.Catalog {
	return provider.Catalog{
		Resources: []func() resource.Resource{
			alertroutingrule.NewResource,
			alertroutingrule.NewOrderResource,
			escalationpolicy.NewResource,
			integration.NewResource,
			oncallschedule.NewResource,
			outboundwebhook.NewResource,
			service.NewResource,
		},
		DataSources: []func() datasource.DataSource{
			escalationpolicy.NewDataSource,
			integration.NewDataSource,
			integration.NewTypesDataSource,
			oncallschedule.NewDataSource,
			outboundwebhook.NewDataSource,
			service.NewDataSource,
			team.NewDataSource,
			user.NewDataSource,
		},
	}
}
