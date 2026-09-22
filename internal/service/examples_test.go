package service_test

import (
	"os"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	frameworkresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/provider"
	"github.com/spikehq/terraform-provider-spike/internal/service"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
	"github.com/spikehq/terraform-provider-spike/internal/team"
)

// The documentation examples look teams up with spike_team, so these tests
// serve it alongside this package.
var catalogWithTeams = provider.Catalog{
	Resources:   []func() frameworkresource.Resource{service.NewResource},
	DataSources: []func() datasource.DataSource{service.NewDataSource, team.NewDataSource},
}

// TestServiceResourceExampleApplies applies the resource example that the
// docs are generated from, so it cannot drift from the schema.
func TestServiceResourceExampleApplies(t *testing.T) {
	server, fake := newFakeServices(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalogWithTeams),
		CheckDestroy:             fake.checkDestroyed,
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(server) + readExample(t, "../../examples/resources/spike_service/resource.tf"),
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownOutputValue("checkout_service_id", knownvalue.StringRegexp(objectIDPattern)),
			},
		}},
	})
}

// TestServiceDataSourceExampleReads reads the data source example against
// services that match it.
func TestServiceDataSourceExampleReads(t *testing.T) {
	server, fake := newFakeServices(t)
	fake.insert(fakeService{Name: "Search API", Teams: []string{spiketest.PlatformTeamID}})
	checkoutID := fake.insert(fakeService{Name: "Checkout API", Teams: []string{spiketest.PaymentsTeamID}})
	fake.insert(fakeService{Name: "Billing", CounterID: 7, Teams: []string{spiketest.PaymentsTeamID}})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalogWithTeams),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(server) + readExample(t, "../../examples/data-sources/spike_service/data-source.tf"),
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownOutputValue("checkout_service_id", knownvalue.StringExact(checkoutID)),
			},
		}},
	})
}

func readExample(t *testing.T, path string) string {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading example %s: %v", path, err)
	}
	return string(contents)
}
