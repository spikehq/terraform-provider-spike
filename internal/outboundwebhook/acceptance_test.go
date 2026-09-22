package outboundwebhook

import (
	"errors"
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/compare"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
)

// TestAccOutboundWebhook runs create → import → update → clear → destroy
// against a real Spike API. It needs an organisation whose plan includes
// outbound webhooks (Business or higher). Every create and archive emails the
// organisation's admins.
func TestAccOutboundWebhook(t *testing.T) {
	name := acctest.RandomName("webhook")
	url := "https://example.com/terraform-acceptance/" + name
	sameWebhook := statecheck.CompareValue(compare.ValuesSame())

	liveConfig := func(body string) string {
		return acctest.LiveProviderBlock + `
resource "spike_outbound_webhook" "test" {
` + body + `
}
`
	}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { acctest.PreCheckLive(t) },
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkLiveWebhooksArchived(t),
		Steps: []resource.TestStep{
			{
				Config: liveConfig(fmt.Sprintf(`
  name        = %q
  description = "Created by the Terraform provider acceptance tests"
  url         = %q
  method      = "POST"
  headers = {
    Authorization = "Bearer terraform-acceptance"
    X-Source      = "terraform"
  }
`, name, url)),
				ConfigStateChecks: []statecheck.StateCheck{
					sameWebhook.AddStateValue(webhookAddress, tfjsonpath.New("id")),
					expectState("id", knownvalue.StringRegexp(regexp.MustCompile(`^[0-9a-f]{24}$`))),
					expectState("team_id", knownvalue.StringExact(acctest.LiveTeamID())),
					expectState("content_type", knownvalue.StringExact("json")),
					expectState("created_at", knownvalue.NotNull()),
					statecheck.ExpectSensitiveValue(webhookAddress, tfjsonpath.New("url")),
					statecheck.ExpectSensitiveValue(webhookAddress, tfjsonpath.New("headers")),
				},
			},
			{
				ResourceName:      webhookAddress,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				ResourceName:      webhookAddress,
				ImportState:       true,
				ImportStateVerify: true,
				ImportStateIdFunc: func(state *terraform.State) (string, error) {
					webhook := state.RootModule().Resources[webhookAddress].Primary
					return webhook.Attributes["team_id"] + "/" + webhook.ID, nil
				},
			},
			{
				Config: liveConfig(fmt.Sprintf(`
  name   = "%s renamed"
  url    = "%s/v2"
  method = "GET"
  headers = {
    Authorization = "Bearer rotated"
  }
`, name, url)),
				ConfigPlanChecks: expectAction(plancheck.ResourceActionUpdate),
				ConfigStateChecks: []statecheck.StateCheck{
					sameWebhook.AddStateValue(webhookAddress, tfjsonpath.New("id")),
					expectState("description", knownvalue.Null()),
					expectState("method", knownvalue.StringExact("GET")),
				},
			},
			{
				Config: liveConfig(fmt.Sprintf(`
  name = "%s renamed"
  url  = "%s/v2"
`, name, url)),
				ConfigPlanChecks: expectAction(plancheck.ResourceActionUpdate),
				ConfigStateChecks: []statecheck.StateCheck{
					sameWebhook.AddStateValue(webhookAddress, tfjsonpath.New("id")),
					expectState("headers", knownvalue.Null()),
				},
			},
		},
	})
}

// checkLiveWebhooksArchived confirms Spike no longer returns any webhook the
// test created. Spike archives rather than deletes, and an archived webhook
// reads as not found through its team.
func checkLiveWebhooksArchived(t *testing.T) resource.TestCheckFunc {
	return func(state *terraform.State) error {
		api := webhooksAPI{client: acctest.LiveClient(t)}
		for _, resourceState := range state.RootModule().Resources {
			if resourceState.Type != "spike_outbound_webhook" {
				continue
			}
			webhookID := resourceState.Primary.ID
			teamID := resourceState.Primary.Attributes["team_id"]

			_, err := api.get(acctest.LiveContext(), teamID, webhookID)
			if errors.Is(err, errWebhookNotFound) {
				continue
			}
			if err != nil {
				return fmt.Errorf("checking webhook %s was archived: %w", webhookID, err)
			}
			return fmt.Errorf("webhook %s is still active in team %s after destroy", webhookID, teamID)
		}
		return nil
	}
}
