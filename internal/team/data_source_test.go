package team_test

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
	"github.com/spikehq/terraform-provider-spike/internal/team"
)

var catalog = provider.Catalog{DataSources: []func() datasource.DataSource{team.NewDataSource}}

func TestTeamDataSourceLooksUpByNameUIDAndID(t *testing.T) {
	server := spiketest.New(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(server) + `
data "spike_team" "by_name" { name = "payments" }
data "spike_team" "by_uid"  { uid = "plat" }
data "spike_team" "by_id"   { id = "` + spiketest.PaymentsTeamID + `" }
`,
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue("data.spike_team.by_name", tfjsonpath.New("id"),
					knownvalue.StringExact(spiketest.PaymentsTeamID)),
				statecheck.ExpectKnownValue("data.spike_team.by_uid", tfjsonpath.New("name"),
					knownvalue.StringExact("Platform")),
				statecheck.ExpectKnownValue("data.spike_team.by_uid", tfjsonpath.New("is_default"),
					knownvalue.Bool(true)),
				statecheck.ExpectKnownValue("data.spike_team.by_uid", tfjsonpath.New("member_ids"),
					knownvalue.ListExact([]knownvalue.Check{
						knownvalue.StringExact(spiketest.AdaUserID), knownvalue.StringExact(spiketest.BenUserID),
					})),
				statecheck.ExpectKnownValue("data.spike_team.by_id", tfjsonpath.New("uid"),
					knownvalue.StringExact(spiketest.PaymentsTeamUID)),
			},
		}},
	})
}

func TestTeamDataSourceListsTeamsWhenNothingMatches(t *testing.T) {
	server := spiketest.New(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		Steps: []resource.TestStep{{
			Config:      acctest.FakeProviderBlock(server) + `data "spike_team" "missing" { name = "Growth" }`,
			ExpectError: regexp.MustCompile(`(?s)no team matches.*Payments \(` + spiketest.PaymentsTeamID + `\)`),
		}},
	})
}

func TestTeamDataSourceRequiresExactlyOneLookup(t *testing.T) {
	server := spiketest.New(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(server) + `
data "spike_team" "both" {
  name = "Platform"
  uid  = "plat"
}
`,
			ExpectError: regexp.MustCompile(`Invalid Attribute Combination`),
		}},
	})
}
