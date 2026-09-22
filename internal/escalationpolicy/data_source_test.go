package escalationpolicy

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

const oneEmailStep = `[[{"via":"email","user":{"id":"` + spiketest.BenUserID + `"}}]]`

func seedNamed(t *testing.T, fake *fakeEscalationAPI, name, teamID string) string {
	t.Helper()
	return fake.seedPolicy(t, fakePolicy{Name: name, TeamIDs: []string{teamID}}, oneEmailStep)
}

func TestEscalationPolicyDataSourceMatchesNamesExactlyWithinATeam(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)

	description := "Pages checkout"
	checkoutID := fake.seedPolicy(t, fakePolicy{
		Name: "Checkout", Description: &description, Delay: 3, TeamIDs: []string{spiketest.PlatformTeamID},
	}, oneEmailStep)
	// Spike's search is a case-insensitive substring match, so these all come
	// back for "Checkout" and must be filtered out.
	seedNamed(t, fake, "Checkout v2", spiketest.PlatformTeamID)
	seedNamed(t, fake, "checkout", spiketest.PlatformTeamID)
	paymentsCheckoutID := seedNamed(t, fake, "Checkout", spiketest.PaymentsTeamID)
	archivedID := seedNamed(t, fake, "Checkout", spiketest.PlatformTeamID)
	fake.archiveOutOfBand(archivedID)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(server) + `
data "spike_escalation_policy" "default_team" {
  name = "Checkout"
}

data "spike_escalation_policy" "payments" {
  name    = "Checkout"
  team_id = "` + spiketest.PaymentsTeamID + `"
}

data "spike_escalation_policy" "by_id" {
  id = "` + checkoutID + `"
}
`,
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue("data.spike_escalation_policy.default_team", tfjsonpath.New("id"),
					knownvalue.StringExact(checkoutID)),
				statecheck.ExpectKnownValue("data.spike_escalation_policy.default_team", tfjsonpath.New("team_id"),
					knownvalue.StringExact(spiketest.PlatformTeamID)),
				statecheck.ExpectKnownValue("data.spike_escalation_policy.default_team", tfjsonpath.New("description"),
					knownvalue.StringExact(description)),
				statecheck.ExpectKnownValue("data.spike_escalation_policy.default_team", tfjsonpath.New("delay_minutes"),
					knownvalue.Int64Exact(3)),
				statecheck.ExpectKnownValue("data.spike_escalation_policy.payments", tfjsonpath.New("id"),
					knownvalue.StringExact(paymentsCheckoutID)),
				statecheck.ExpectKnownValue("data.spike_escalation_policy.by_id", tfjsonpath.New("name"),
					knownvalue.StringExact("Checkout")),
				statecheck.ExpectKnownValue("data.spike_escalation_policy.by_id", tfjsonpath.New("team_id"),
					knownvalue.StringExact(spiketest.PlatformTeamID)),
			},
		}},
	})
}

func TestEscalationPolicyDataSourcePagesThroughSearchResults(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)

	// The oldest policy sorts last, so it is on the second page.
	databaseID := seedNamed(t, fake, "db", spiketest.PlatformTeamID)
	for index := range searchPageSize + 20 {
		seedNamed(t, fake, fmt.Sprintf("db-replica-%03d", index), spiketest.PlatformTeamID)
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(server) + `data "spike_escalation_policy" "database" { name = "db" }`,
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue("data.spike_escalation_policy.database", tfjsonpath.New("id"),
					knownvalue.StringExact(databaseID)),
			},
		}},
	})

	searches := server.RequestsTo("GET", "/escalations/dropdown")
	if len(searches) < 2 || searches[0].RawQuery == "" {
		t.Fatalf("expected the search to page, saw %d requests", len(searches))
	}
	for _, search := range searches {
		if !regexp.MustCompile(`(^|&)page=[1-9]`).MatchString(search.RawQuery) {
			t.Errorf("pages start at 1 (page=0 returns the second page): %s", search.RawQuery)
		}
	}
}

func TestEscalationPolicyDataSourceErrors(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	seedNamed(t, fake, "Duplicate", spiketest.PlatformTeamID)
	seedNamed(t, fake, "Duplicate", spiketest.PlatformTeamID)
	archivedID := seedNamed(t, fake, "Retired", spiketest.PlatformTeamID)
	fake.archiveOutOfBand(archivedID)

	dataSource := func(body string) string {
		return acctest.FakeProviderBlock(server) + "data \"spike_escalation_policy\" \"lookup\" {\n" + body + "\n}\n"
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config:      dataSource(`name = "Missing"`),
				ExpectError: regexp.MustCompile(words(`no active escalation policy named exactly "Missing"`)),
			},
			{
				Config:      dataSource(`name = "Duplicate"`),
				ExpectError: regexp.MustCompile(words("has 2 active escalation policies named")),
			},
			{
				Config:      dataSource(`id = "` + archivedID + `"`),
				ExpectError: regexp.MustCompile(words("Archived policies cannot be looked up")),
			},
			{
				Config:      dataSource(`name = "Duplicate"` + "\n" + `team_id = "` + spiketest.ForeignTeamID + `"`),
				ExpectError: regexp.MustCompile(`Unknown team`),
			},
			{
				Config:      dataSource(`id = "` + archivedID + `"` + "\n" + `team_id = "` + spiketest.PlatformTeamID + `"`),
				ExpectError: regexp.MustCompile(`Invalid Attribute Combination`),
			},
			{
				Config:      dataSource(`id = "` + archivedID + `"` + "\n" + `name = "Retired"`),
				ExpectError: regexp.MustCompile(`Invalid Attribute Combination`),
			},
		},
	})

	for _, search := range server.RequestsTo("GET", "/escalations/dropdown") {
		if regexp.MustCompile(spiketest.ForeignTeamID).MatchString(search.RawQuery) {
			t.Errorf("a foreign team must never be sent: %s", search.RawQuery)
		}
	}
}
