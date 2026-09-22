package outboundwebhook

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/compare"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

func TestOutboundWebhookDataSourceFindsWebhooksByIDAndByName(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	// Found by name through the list, which applies neither the method case fix
	// nor the type default: the data source must still agree with the resource.
	legacyID := fake.seed(map[string]any{
		"name":     "Legacy relay",
		"url":      "https://legacy.example.com/hook",
		"method":   "post",
		"metadata": map[string]any{"headers": map[string]any{"X-Retry": 3}},
		"teams":    []any{spiketest.PaymentsTeamID},
		"archive":  false,
	})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             fake.checkEveryWebhookArchivedExcept(legacyID),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(fake.server) + `
resource "spike_outbound_webhook" "relay" {
  name        = "Relay"
  description = "Forwards incidents"
  url         = "https://hooks.example.com/relay"
  headers     = { Authorization = "Bearer s3cret" }
}

data "spike_outbound_webhook" "by_id" {
  id = spike_outbound_webhook.relay.id
}

data "spike_outbound_webhook" "by_name" {
  name       = "Relay"
  depends_on = [spike_outbound_webhook.relay]
}

data "spike_outbound_webhook" "legacy" {
  name    = "Legacy relay"
  team_id = "` + spiketest.PaymentsTeamID + `"
}
`,
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.CompareValuePairs("data.spike_outbound_webhook.by_id", tfjsonpath.New("name"),
					"spike_outbound_webhook.relay", tfjsonpath.New("name"), compare.ValuesSame()),
				statecheck.CompareValuePairs("data.spike_outbound_webhook.by_name", tfjsonpath.New("id"),
					"spike_outbound_webhook.relay", tfjsonpath.New("id"), compare.ValuesSame()),
				statecheck.ExpectKnownValue("data.spike_outbound_webhook.by_name", tfjsonpath.New("team_id"),
					knownvalue.StringExact(spiketest.PlatformTeamID)),
				statecheck.ExpectKnownValue("data.spike_outbound_webhook.by_id", tfjsonpath.New("description"),
					knownvalue.StringExact("Forwards incidents")),
				statecheck.ExpectKnownValue("data.spike_outbound_webhook.by_id", tfjsonpath.New("headers"),
					knownvalue.MapExact(map[string]knownvalue.Check{"Authorization": knownvalue.StringExact("Bearer s3cret")})),
				statecheck.ExpectSensitiveValue("data.spike_outbound_webhook.by_id", tfjsonpath.New("headers")),
				statecheck.ExpectSensitiveValue("data.spike_outbound_webhook.by_id", tfjsonpath.New("url")),

				statecheck.ExpectKnownValue("data.spike_outbound_webhook.legacy", tfjsonpath.New("id"),
					knownvalue.StringExact(legacyID)),
				statecheck.ExpectKnownValue("data.spike_outbound_webhook.legacy", tfjsonpath.New("method"),
					knownvalue.StringExact("POST")),
				statecheck.ExpectKnownValue("data.spike_outbound_webhook.legacy", tfjsonpath.New("content_type"),
					knownvalue.StringExact("json")),
				statecheck.ExpectKnownValue("data.spike_outbound_webhook.legacy", tfjsonpath.New("description"),
					knownvalue.Null()),
				statecheck.ExpectKnownValue("data.spike_outbound_webhook.legacy", tfjsonpath.New("headers"),
					knownvalue.MapExact(map[string]knownvalue.Check{"X-Retry": knownvalue.StringExact("3")})),
			},
		}},
	})
}

func TestOutboundWebhookDataSourceRefusesToGuess(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	platform := []any{spiketest.PlatformTeamID}
	fake.seed(map[string]any{"name": "Twin", "url": "https://a.example.com", "method": "GET", "type": "json", "teams": platform})
	fake.seed(map[string]any{"name": "Twin", "url": "https://b.example.com", "method": "GET", "type": "json", "teams": platform})
	retiredID := fake.seed(map[string]any{
		"name": "Retired", "url": "https://c.example.com", "method": "GET", "type": "json", "teams": platform, "archive": true,
	})
	paymentsOnlyID := fake.seed(map[string]any{
		"name": "Payments only", "url": "https://d.example.com", "method": "GET", "type": "json",
		"teams": []any{spiketest.PaymentsTeamID},
	})

	lookup := func(arguments, wantError string) resource.TestStep {
		return resource.TestStep{
			Config:      acctest.FakeProviderBlock(fake.server) + `data "spike_outbound_webhook" "lookup" {` + arguments + `}`,
			ExpectError: errorText(wantError),
		}
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			lookup(`name = "Twin"`, `2 outbound webhooks in this team are named "Twin"`),
			lookup(`name = "twin"`, `no active outbound webhook in this team is named "twin". Webhooks in the team: "Twin", "Twin"`),
			lookup(`name = "Retired"`, `no active outbound webhook in this team is named "Retired"`),
			lookup(`id = "`+retiredID+`"`, "has no active outbound webhook with id "+retiredID),
			lookup(`id = "`+paymentsOnlyID+`"`, "has no active outbound webhook with id "+paymentsOnlyID),
			lookup(`
  id   = "`+paymentsOnlyID+`"
  name = "Payments only"
`, "Invalid Attribute Combination"),
			lookup(`
  name    = "Twin"
  team_id = "`+spiketest.ForeignTeamID+`"
`, "Unknown team"),
			lookup(`id = "not-an-id"`, "must be a Spike id"),
		},
	})
}
