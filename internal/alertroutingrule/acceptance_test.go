package alertroutingrule

import (
	"fmt"
	"testing"

	frameworkresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/provider"
)

// TestAccAlertRoutingRule runs create, import, update and destroy against a
// real Spike API (TF_ACC=1 plus SPIKE_API_KEY, SPIKE_TEAM_ID, SPIKE_API_URL).
// The rule applies to every integration of the team and references nothing
// else, so it needs no other fixtures. Each run emails the organisation's
// admins three times (create, update, archive).
func TestAccAlertRoutingRule(t *testing.T) {
	name := acctest.RandomName("rule")
	address := "spike_alert_routing_rule.acceptance"

	createConfig := acctest.LiveProviderBlock + fmt.Sprintf(`
resource "spike_alert_routing_rule" "acceptance" {
  name        = %q
  description = "Created by the Terraform provider's acceptance tests"

  condition_groups = [
    { conditions = [
      { type = "incidentMessage", comparator = "contains", text = "tf-acc canary" },
      { type = "incidentDays", days = [1, 2, 3, 4, 5], timezone = "Europe/London" },
    ] },
    { conditions = [{ type = "incidentSuppressed", occurrences = 25 }] },
  ]

  actions = [
    { type = "priority", priority = "p4" },
    { type = "acknowledgeIncident", send_alert = true },
  ]
}
`, name)

	// Renamed, rescoped conditions, reordered actions and turned off: both
	// /update and /enable run.
	updateConfig := acctest.LiveProviderBlock + fmt.Sprintf(`
resource "spike_alert_routing_rule" "acceptance" {
  name    = "%s-updated"
  enabled = false

  condition_groups = [
    { conditions = [{ type = "incidentTiming", start = "22:00", end = "06:00", timezone = "Asia/Kolkata" }] },
  ]

  actions = [
    { type = "severity", severity = "sev3" },
    { type = "resolveIncident" },
    { type = "timerResolve", after = 2, unit = "hours" },
  ]
}
`, name)

	resource.Test(t, resource.TestCase{
		PreCheck: func() { acctest.PreCheckLive(t) },
		ProtoV6ProviderFactories: acctest.Factories(provider.Catalog{
			Resources: []func() frameworkresource.Resource{NewResource},
		}),
		CheckDestroy: checkLiveRulesArchived(t),
		Steps: []resource.TestStep{
			{
				Config: createConfig,
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(address, tfjsonpath.New("team_id"),
						knownvalue.StringExact(acctest.LiveTeamID())),
					statecheck.ExpectKnownValue(address, tfjsonpath.New("enabled"), knownvalue.Bool(true)),
					statecheck.ExpectKnownValue(address, tfjsonpath.New("integration_ids"), knownvalue.Null()),
				},
			},
			{
				ResourceName:      address,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				Config: updateConfig,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(address, plancheck.ResourceActionUpdate),
					},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(address, tfjsonpath.New("enabled"), knownvalue.Bool(false)),
					statecheck.ExpectKnownValue(address, tfjsonpath.New("description"), knownvalue.Null()),
				},
			},
			{
				ResourceName:      address,
				ImportState:       true,
				ImportStateVerify: true,
			},
		},
	})
}

// checkLiveRulesArchived confirms every rule the test created now reads as
// gone, which is how Spike reports an archived rule.
func checkLiveRulesArchived(t *testing.T) resource.TestCheckFunc {
	return func(state *terraform.State) error {
		api := rulesAPI{client: acctest.LiveClient(t)}
		for _, resourceState := range state.RootModule().Resources {
			if resourceState.Type != "spike_alert_routing_rule" {
				continue
			}
			ruleID := resourceState.Primary.ID
			_, found, err := api.readRule(acctest.LiveContext(), ruleID, acctest.LiveTeamID())
			if err != nil {
				return fmt.Errorf("checking rule %s: %w", ruleID, err)
			}
			if found {
				return fmt.Errorf("rule %s was not archived", ruleID)
			}
		}
		return nil
	}
}
