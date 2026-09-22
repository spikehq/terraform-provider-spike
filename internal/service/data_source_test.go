package service_test

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

func TestServiceDataSourceLooksUpByIDNameAndCounterID(t *testing.T) {
	server, fake := newFakeServices(t)
	description := "Card authorisation"
	platformCheckoutID := fake.insert(fakeService{Name: "Checkout", Description: &description, Teams: []string{spiketest.PlatformTeamID}})
	paymentsCheckoutID := fake.insert(fakeService{Name: "Checkout", Teams: []string{spiketest.PaymentsTeamID}})
	searchID := fake.insert(fakeService{Name: "Search", Teams: []string{spiketest.PlatformTeamID}})
	// More than the list's default page of 20 services contain "api"; the
	// exact match comes last, so a lookup that relied on the default page
	// size would miss it.
	for index := range 25 {
		fake.insert(fakeService{Name: fmt.Sprintf("api worker %d", index), Teams: []string{spiketest.PlatformTeamID}})
	}
	apiID := fake.insert(fakeService{Name: "api", Teams: []string{spiketest.PlatformTeamID}})
	// An archived service can share a counterId with a live one (racing
	// creates). The counterId read would return whichever Spike resolves it to;
	// the lookup wants the live one.
	fake.insert(fakeService{Name: "Ledger (old)", CounterID: 90, Teams: []string{spiketest.PlatformTeamID}, Archived: true})
	ledgerID := fake.insert(fakeService{Name: "Ledger", CounterID: 90, Teams: []string{spiketest.PlatformTeamID}})
	// Quick setup's service has no team; Refunds lists another organisation's
	// team first, which a service's team list can include.
	quickSetupID := fake.insert(fakeService{Name: "Notification service", CounterID: 1, Teams: []string{}})
	refundsID := fake.insert(fakeService{Name: "Refunds", CounterID: 4,
		Teams: []string{spiketest.ForeignTeamID, spiketest.PaymentsTeamID}})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(server) + `
data "spike_service" "by_name" {
  name = "Checkout"
}

data "spike_service" "by_name_in_team" {
  name    = "Checkout"
  team_id = "` + spiketest.PaymentsTeamID + `"
}

data "spike_service" "by_counter_id" {
  counter_id = 2
}

data "spike_service" "by_id" {
  id = "` + paymentsCheckoutID + `"
}

data "spike_service" "past_the_first_page" {
  name = "api"
}

data "spike_service" "shadowed_by_an_archived_service" {
  counter_id = 90
}

data "spike_service" "in_no_team" {
  id = "` + quickSetupID + `"
}

data "spike_service" "listed_after_a_foreign_team" {
  id = "` + refundsID + `"
}
`,
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue("data.spike_service.by_name", tfjsonpath.New("id"), knownvalue.StringExact(platformCheckoutID)),
				statecheck.ExpectKnownValue("data.spike_service.by_name", tfjsonpath.New("team_id"), knownvalue.StringExact(spiketest.PlatformTeamID)),
				statecheck.ExpectKnownValue("data.spike_service.by_name", tfjsonpath.New("counter_id"), knownvalue.Int64Exact(1)),
				statecheck.ExpectKnownValue("data.spike_service.by_name", tfjsonpath.New("description"), knownvalue.StringExact(description)),
				statecheck.ExpectKnownValue("data.spike_service.by_name_in_team", tfjsonpath.New("id"), knownvalue.StringExact(paymentsCheckoutID)),
				statecheck.ExpectKnownValue("data.spike_service.by_name_in_team", tfjsonpath.New("description"), knownvalue.Null()),
				statecheck.ExpectKnownValue("data.spike_service.by_counter_id", tfjsonpath.New("id"), knownvalue.StringExact(searchID)),
				statecheck.ExpectKnownValue("data.spike_service.by_counter_id", tfjsonpath.New("name"), knownvalue.StringExact("Search")),
				// Found by id from any team, and reported in the team it is in.
				statecheck.ExpectKnownValue("data.spike_service.by_id", tfjsonpath.New("team_id"), knownvalue.StringExact(spiketest.PaymentsTeamID)),
				statecheck.ExpectKnownValue("data.spike_service.by_id", tfjsonpath.New("name"), knownvalue.StringExact("Checkout")),
				statecheck.ExpectKnownValue("data.spike_service.by_id", tfjsonpath.New("created_at"), knownvalue.NotNull()),
				statecheck.ExpectKnownValue("data.spike_service.past_the_first_page", tfjsonpath.New("id"), knownvalue.StringExact(apiID)),
				statecheck.ExpectKnownValue("data.spike_service.shadowed_by_an_archived_service", tfjsonpath.New("id"), knownvalue.StringExact(ledgerID)),
				// Reported in a team of the organisation, or in none: never in
				// another organisation's team, nor in the provider's default
				// team when the service is not in it.
				statecheck.ExpectKnownValue("data.spike_service.in_no_team", tfjsonpath.New("team_id"), knownvalue.Null()),
				statecheck.ExpectKnownValue("data.spike_service.listed_after_a_foreign_team", tfjsonpath.New("team_id"), knownvalue.StringExact(spiketest.PaymentsTeamID)),
			},
		}},
	})

	for _, search := range server.RequestsTo(http.MethodGet, "/services") {
		if search.Path != "/services" {
			continue
		}
		query, _ := url.ParseQuery(search.RawQuery)
		if query.Get("perPage") != "1000" || search.TeamID == "" {
			t.Fatalf("name lookups must ask for a large page within a team, got ?%s with x-team-id %q", search.RawQuery, search.TeamID)
		}
	}
	if err := fake.checkRequestsRespectQuirks(); err != nil {
		t.Fatal(err)
	}
}

func TestServiceDataSourceRefusesAmbiguousMissingAndArchivedServices(t *testing.T) {
	server, fake := newFakeServices(t)
	fake.insert(fakeService{Name: "Checkout", Teams: []string{spiketest.PlatformTeamID}})
	fake.insert(fakeService{Name: "Billing", Teams: []string{spiketest.PlatformTeamID}})
	fake.insert(fakeService{Name: "Billing", Teams: []string{spiketest.PlatformTeamID}})
	archivedID := fake.insert(fakeService{Name: "Old", Teams: []string{spiketest.PlatformTeamID}, Archived: true})
	// Two live services sharing a counterId: counter_id 6 does not say which
	// one is meant.
	fake.insert(fakeService{Name: "Ledger (old)", CounterID: 6, Teams: []string{spiketest.PlatformTeamID}})
	fake.insert(fakeService{Name: "Ledger", CounterID: 6, Teams: []string{spiketest.PlatformTeamID}})

	lookup := func(body, expectedError string) resource.TestStep {
		return resource.TestStep{
			Config:      acctest.FakeProviderBlock(server) + "data \"spike_service\" \"lookup\" {\n" + body + "\n}\n",
			ExpectError: wordsPattern(expectedError),
		}
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		Steps: []resource.TestStep{
			lookup(`name = "checkout"`, `Similar: "Checkout"`),
			lookup(`name = "Checkout"
team_id = "`+spiketest.PaymentsTeamID+`"`, `has no service named "Checkout"`),
			lookup(`name = "Billing"`, "2 services in team Platform"),
			lookup(`name = "Old"`, `has no service named "Old"`),
			lookup(`counter_id = 4`, "has no service with counter_id 4"),
			lookup(`counter_id = 99`, "has no service with counter_id 99"),
			lookup(`counter_id = 6`, "2 services in team Platform ("+spiketest.PlatformTeamID+") have counter_id 6"),
			lookup(`id = "`+archivedID+`"`, "has been archived"),
			lookup(`id = "65ffffffffffffffffffffff"`, "No service with id 65ffffffffffffffffffffff"),
			// A team that is not the organisation's is refused by the provider
			// before any lookup.
			lookup(`name = "Checkout"
team_id = "`+spiketest.ForeignTeamID+`"`, "Unknown team"),
		},
	})

	for _, request := range server.Requests() {
		if request.TeamID == spiketest.ForeignTeamID {
			t.Fatalf("%s %s was sent with another organisation's team", request.Method, request.Path)
		}
	}
}

// Every validator rejects its input while Terraform validates the
// configuration, before the provider looks anything up.
func TestServiceDataSourceValidatorsRejectBeforeAnyLookup(t *testing.T) {
	server, _ := newFakeServices(t)

	lookup := func(body, expectedError string) resource.TestStep {
		return resource.TestStep{
			Config:      acctest.FakeProviderBlock(server) + "data \"spike_service\" \"lookup\" {\n" + body + "\n}\n",
			ExpectError: wordsPattern(expectedError),
		}
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		Steps: []resource.TestStep{
			lookup(`id = "65FFFFFFFFFFFFFFFFFFFFFF"`, "must be a Spike id"),
			lookup(`name = ""`, "string length must be at least 1"),
			lookup(`name = "Checkout"
team_id = "plat"`, "must be a Spike id"),
			lookup(`counter_id = 0`, "must be at least 1"),
			lookup(``, "Exactly one of these attributes must be configured"),
			lookup(`name = "Checkout"
counter_id = 1`, "Invalid Attribute Combination"),
			lookup(`id = "65ffffffffffffffffffffff"
team_id = "`+spiketest.PlatformTeamID+`"`, "Invalid Attribute Combination"),
		},
	})

	for _, request := range server.Requests() {
		if strings.HasPrefix(request.Path, "/services") {
			t.Fatalf("an invalid configuration must not reach Spike, but %s %s was sent", request.Method, request.Path)
		}
	}
}
