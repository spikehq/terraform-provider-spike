package user_test

import (
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/provider"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
	"github.com/spikehq/terraform-provider-spike/internal/user"
)

var catalog = provider.Catalog{DataSources: []func() datasource.DataSource{user.NewDataSource}}

func TestUserDataSourceMatchesEmailCaseInsensitively(t *testing.T) {
	server := spiketest.New(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(server) + `
data "spike_user" "ada" { email = "ADA@acme.test" }
data "spike_user" "ben" { id = "` + spiketest.BenUserID + `" }
`,
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue("data.spike_user.ada", tfjsonpath.New("id"),
					knownvalue.StringExact(spiketest.AdaUserID)),
				statecheck.ExpectKnownValue("data.spike_user.ada", tfjsonpath.New("full_name"),
					knownvalue.StringExact("Ada Lovelace")),
				statecheck.ExpectKnownValue("data.spike_user.ben", tfjsonpath.New("team_ids"),
					knownvalue.ListSizeExact(2)),
			},
		}},
	})
}

func TestUserDataSourceNeverReturnsRemovedUsers(t *testing.T) {
	server := spiketest.New(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		Steps: []resource.TestStep{{
			Config:      acctest.FakeProviderBlock(server) + `data "spike_user" "cy" { email = "` + spiketest.RemovedEmail + `" }`,
			ExpectError: regexp.MustCompile(`User not found`),
		}},
	})
}
