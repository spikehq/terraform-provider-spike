package alertroutingrule

import (
	"fmt"
	"os"
	"strings"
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

// TestAccAlertRoutingRuleBranchesAndOrder writes a rule as branches, edits a
// branch, and orders the team's rules with spike_alert_routing_rule_order.
//
// The order must list every rule of the team, so the rules the team already
// has are listed after the test's, in the order they run. That gives each of
// them a position for good: the team's rules run in that order from then on,
// and the test's rules are archived but keep theirs. So the test runs only
// when SPIKE_ACC_REORDER_TEAM=1 says SPIKE_TEAM_ID is a scratch team.
func TestAccAlertRoutingRuleBranchesAndOrder(t *testing.T) {
	// The team's rules are listed before the test's exist, which needs the
	// live settings before the steps are built.
	if os.Getenv("TF_ACC") == "" {
		t.Skip("set TF_ACC=1 to run acceptance tests against a live Spike API")
	}
	if os.Getenv("SPIKE_ACC_REORDER_TEAM") != "1" {
		t.Skip("set SPIKE_ACC_REORDER_TEAM=1 to run this test: it sets the run order of every alert routing " +
			"rule of SPIKE_TEAM_ID for good, so point it at a scratch team")
	}
	acctest.PreCheckLive(t)
	var existing []string
	for _, ruleID := range liveTeamRuleIDs(t) {
		existing = append(existing, fmt.Sprintf("%q", ruleID))
	}
	name := acctest.RandomName("branches")
	address := "spike_alert_routing_rule.branches"

	config := func(secondPriority string) string {
		return acctest.LiveProviderBlock + fmt.Sprintf(`
resource "spike_alert_routing_rule" "branches" {
  name = %[1]q

  branches = [
    {
      condition_groups = [{ conditions = [{ type = "incidentMessage", comparator = "regexMatch", text = "^tf-acc (canary|probe)" }] }]
      actions          = [{ type = "priority", priority = "p4" }]
    },
    {
      condition_groups = [{ conditions = [{ type = "incidentMessage", comparator = "contains", text = "tf-acc" }] }]
      actions          = [{ type = "priority", priority = %[2]q }]
    },
  ]
}

resource "spike_alert_routing_rule" "single" {
  name             = "%[1]s-single"
  condition_groups = [{ conditions = [{ type = "incidentMessage", comparator = "contains", text = "tf-acc single" }] }]
  actions          = [{ type = "severity", severity = "sev3" }]
}

resource "spike_alert_routing_rule_order" "acceptance" {
  rule_ids = concat([spike_alert_routing_rule.single.id, spike_alert_routing_rule.branches.id], [%[3]s])
}
`, name, secondPriority, strings.Join(existing, ", "))
	}

	resource.Test(t, resource.TestCase{
		PreCheck: func() { acctest.PreCheckLive(t) },
		ProtoV6ProviderFactories: acctest.Factories(provider.Catalog{
			Resources: []func() frameworkresource.Resource{NewResource, NewOrderResource},
		}),
		CheckDestroy: checkLiveRulesArchived(t),
		Steps: []resource.TestStep{
			{
				Config: config("p3"),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(address, tfjsonpath.New("branches").AtSliceIndex(1).AtMapKey("id"),
						knownvalue.NotNull()),
					statecheck.ExpectKnownValue(address, tfjsonpath.New("version"), knownvalue.NotNull()),
				},
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{ResourceName: address, ImportState: true, ImportStateVerify: true},
			{
				Config: config("p2"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(address, plancheck.ResourceActionUpdate),
					},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// liveTeamRuleIDs are the live team's own rules, in the order they run.
func liveTeamRuleIDs(t *testing.T) []string {
	api := rulesAPI{client: acctest.LiveClient(t)}
	listed, err := api.listRulesInRunOrder(acctest.LiveContext(), acctest.LiveTeamID())
	if err != nil {
		t.Fatalf("listing the team's rules: %v", err)
	}
	return ownRuleIDsOf(listed, acctest.LiveTeamID())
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
