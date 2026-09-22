package integration

import (
	"fmt"
	"net/url"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/compare"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// seedNamed stores an active webhook integration with this name in a team.
func seedNamed(fake *fakeSpike, name, teamID string) string {
	integrationID, _ := fake.seed(fakeIntegration{
		Slug:       "webhook",
		TypeName:   "Webhook",
		CustomName: pointerTo(name),
		Teams:      []string{teamID},
		Service:    pointerTo(checkoutServiceID),
		Escalation: pointerTo(primaryPolicyID),
	})
	return integrationID
}

func TestIntegrationDataSourceLooksUpByIDAndByName(t *testing.T) {
	fake := newFakeSpike(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{{
			Config: testConfig(fake, alertsBlock(map[string]string{"name": `"Checkout alerts"`})+`
data "spike_integration" "by_id" {
  id = spike_integration.alerts.id
}

data "spike_integration" "by_name" {
  name       = "Checkout alerts"
  depends_on = [spike_integration.alerts]
}
`),
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.CompareValuePairs(alertsAddress, tfjsonpath.New("webhook_url"),
					"data.spike_integration.by_id", tfjsonpath.New("webhook_url"), compare.ValuesSame()),
				statecheck.CompareValuePairs(alertsAddress, tfjsonpath.New("id"),
					"data.spike_integration.by_name", tfjsonpath.New("id"), compare.ValuesSame()),
				statecheck.ExpectKnownValue("data.spike_integration.by_name", tfjsonpath.New("team_id"),
					knownvalue.StringExact(spiketest.PlatformTeamID)),
				statecheck.ExpectKnownValue("data.spike_integration.by_id", tfjsonpath.New("service_id"),
					knownvalue.StringExact(checkoutServiceID)),
				statecheck.ExpectSensitiveValue("data.spike_integration.by_id", tfjsonpath.New("token")),
			},
		}},
	})
}

func TestIntegrationDataSourcePagesThroughNameMatches(t *testing.T) {
	fake := newFakeSpike(t)
	// q is a substring match, so every one of these comes back from the list;
	// only one is named exactly "Alerts" in Platform.
	for _, name := range []string{"Alerts 1", "Alerts 2"} {
		seedNamed(fake, name, spiketest.PlatformTeamID)
	}
	wantID := seedNamed(fake, "Alerts", spiketest.PlatformTeamID)
	for _, name := range []string{"Alerts 3", "Alerts 4"} {
		seedNamed(fake, name, spiketest.PlatformTeamID)
	}
	seedNamed(fake, "Alerts", spiketest.PaymentsTeamID)
	fake.withLock(func() { fake.listPageCap = 2 })

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: testConfig(fake, `data "spike_integration" "alerts" { name = "Alerts" }`),
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue("data.spike_integration.alerts", tfjsonpath.New("id"),
					knownvalue.StringExact(wantID)),
			},
			Check: checkFake(func() error {
				listRequests := fake.RequestsTo("GET", "/integrations")
				var pages int
				for _, request := range listRequests {
					if request.Path != "/integrations" {
						continue
					}
					pages++
					query, _ := url.ParseQuery(request.RawQuery)
					if query.Get("teams") != spiketest.PlatformTeamID || request.TeamID != "" {
						return fmt.Errorf("list must be scoped by the teams parameter, got %q with x-team-id %q",
							request.RawQuery, request.TeamID)
					}
				}
				if pages != 3 {
					return fmt.Errorf("the data source read %d pages, want 3", pages)
				}
				return nil
			}),
		}},
	})
}

func TestIntegrationDataSourceRefusesMissingAndAmbiguousNames(t *testing.T) {
	fake := newFakeSpike(t)
	seedNamed(fake, "Twin", spiketest.PlatformTeamID)
	seedNamed(fake, "Twin", spiketest.PlatformTeamID)
	archivedID := seedNamed(fake, "Gone", spiketest.PlatformTeamID)
	fake.archiveOutOfBand(archivedID)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config:      testConfig(fake, `data "spike_integration" "missing" { name = "twin" }`),
				ExpectError: regexp.MustCompile(`Team "Platform" has no active integration named "twin"`),
			},
			{
				Config:      testConfig(fake, `data "spike_integration" "twins" { name = "Twin" }`),
				ExpectError: regexp.MustCompile(`Several integrations have this name`),
			},
			{
				Config:      testConfig(fake, `data "spike_integration" "gone" { id = "`+archivedID+`" }`),
				ExpectError: regexp.MustCompile(`Integration not found`),
			},
			{
				Config: testConfig(fake, `
data "spike_integration" "both" {
  id      = "`+archivedID+`"
  team_id = "{platform_team}"
}
`),
				ExpectError: regexp.MustCompile(`Invalid Attribute Combination`),
			},
			{
				Config: testConfig(fake, `
data "spike_integration" "foreign" {
  name    = "Twin"
  team_id = "{foreign_team}"
}
`),
				ExpectError: regexp.MustCompile(`Unknown team`),
			},
		},
	})
}

func TestIntegrationTypesDataSourceListsCatalogKeys(t *testing.T) {
	fake := newFakeSpike(t)

	slugs := func(want ...string) knownvalue.Check {
		elements := make([]knownvalue.Check, 0, len(want))
		for _, slug := range want {
			elements = append(elements, knownvalue.ObjectPartial(map[string]knownvalue.Check{
				"slug": knownvalue.StringExact(slug),
			}))
		}
		return knownvalue.ListExact(elements)
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: testConfig(fake, `data "spike_integration_types" "all" {}`),
			ConfigStateChecks: []statecheck.StateCheck{
				// Sorted, keyed by the value create accepts: "influx", never "influxdata".
				statecheck.ExpectKnownValue("data.spike_integration_types.all", tfjsonpath.New("types"),
					slugs("datadog", "email", "gcp", "influx", "uptime-robot", "webhook")),
				statecheck.ExpectKnownValue("data.spike_integration_types.all",
					tfjsonpath.New("types").AtSliceIndex(3),
					knownvalue.ObjectExact(map[string]knownvalue.Check{
						"slug":        knownvalue.StringExact("influx"),
						"name":        knownvalue.StringExact("InfluxData"),
						"description": knownvalue.Null(),
						"docs_url": knownvalue.StringExact(
							"https://docs.spike.sh/integrations-guideline/integrate-spike-with-influxdata"),
					})),
			},
		}},
	})
}

func TestIntegrationDataSourceReportsTheTeamItSearched(t *testing.T) {
	fake := newFakeSpike(t)
	// Tagged with Payments first. Found through Platform, it must say Platform,
	// the team the configuration asked about.
	sharedID, _ := fake.seed(fakeIntegration{
		Slug:       "webhook",
		TypeName:   "Webhook",
		CustomName: pointerTo("Shared"),
		Teams:      []string{spiketest.PaymentsTeamID, spiketest.PlatformTeamID},
		Service:    pointerTo(checkoutServiceID),
		Escalation: pointerTo(primaryPolicyID),
	})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: testConfig(fake, `
data "spike_integration" "by_name" {
  name    = "Shared"
  team_id = "{platform_team}"
}

data "spike_integration" "by_id" {
  id = "`+sharedID+`"
}
`),
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue("data.spike_integration.by_name", tfjsonpath.New("id"),
					knownvalue.StringExact(sharedID)),
				statecheck.ExpectKnownValue("data.spike_integration.by_name", tfjsonpath.New("team_id"),
					knownvalue.StringExact(spiketest.PlatformTeamID)),
				// Looked up by id there is no team to prefer: the first one Spike lists.
				statecheck.ExpectKnownValue("data.spike_integration.by_id", tfjsonpath.New("team_id"),
					knownvalue.StringExact(spiketest.PaymentsTeamID)),
			},
		}},
	})
}

func TestIntegrationDataSourceRejectsMalformedIDs(t *testing.T) {
	fake := newFakeSpike(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				// A malformed id is rejected before the call, to avoid a confusing
				// server error instead of a clean not-found.
				Config:      testConfig(fake, `data "spike_integration" "bad_id" { id = "ABC" }`),
				ExpectError: regexp.MustCompile(`must be a Spike id`),
			},
			{
				Config: testConfig(fake, `
data "spike_integration" "bad_team" {
  name    = "Alerts"
  team_id = "plat"
}
`),
				ExpectError: regexp.MustCompile(`must be a Spike id`),
			},
		},
	})

	if requests := fake.RequestsTo("GET", "/integrations"); len(requests) != 0 {
		t.Errorf("malformed ids must be refused before any integration request, but %d were sent", len(requests))
	}
}
