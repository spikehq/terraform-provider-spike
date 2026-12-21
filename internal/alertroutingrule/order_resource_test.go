package alertroutingrule_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

const orderAddress = "spike_alert_routing_rule_order.platform"

// orderedRules is three rules and the order they run in; %s is rule_ids.
const orderedRules = `
resource "spike_alert_routing_rule" "first" {
  name             = "First"
  condition_groups = [{ conditions = [{ type = "priority", priority = "p1" }] }]
  actions          = [{ type = "severity", severity = "sev1" }]
}

resource "spike_alert_routing_rule" "second" {
  name             = "Second"
  condition_groups = [{ conditions = [{ type = "priority", priority = "p2" }] }]
  actions          = [{ type = "severity", severity = "sev2" }]
}
%s
resource "spike_alert_routing_rule_order" "platform" {
  rule_ids = [%s]
}
`

const thirdRule = `
resource "spike_alert_routing_rule" "third" {
  name             = "Third"
  condition_groups = [{ conditions = [{ type = "priority", priority = "p3" }] }]
  actions          = [{ type = "severity", severity = "sev3" }]
}
`

func orderConfig(third bool, ruleIDs ...string) string {
	extra := ""
	if third {
		extra = thirdRule
	}
	references := make([]string, 0, len(ruleIDs))
	for _, name := range ruleIDs {
		references = append(references, "spike_alert_routing_rule."+name+".id")
	}
	return fmt.Sprintf(orderedRules, extra, strings.Join(references, ", "))
}

// sentOrders are the ruleIds of every PUT /order, in order.
func (fake *fakeSpike) sentOrders() [][]string {
	var orders [][]string
	for _, request := range fake.RequestsTo("PUT", "/automation/rules/order") {
		var body struct {
			RuleIDs []string `json:"ruleIds"`
		}
		_ = json.Unmarshal(request.Body, &body)
		orders = append(orders, body.RuleIDs)
	}
	return orders
}

// namesInRunOrder are the names of the team's rules, in run order.
func (fake *fakeSpike) namesInRunOrder(teamID string) []string {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	var names []string
	for _, stored := range fake.rulesInRunOrder(teamID) {
		names = append(names, *stored.Name)
	}
	return names
}

func expectRunOrder(fake *fakeSpike, names ...string) resource.TestCheckFunc {
	return checkFake(func() error {
		if got := fake.namesInRunOrder(spiketest.PlatformTeamID); strings.Join(got, ",") != strings.Join(names, ",") {
			return fmt.Errorf("rules run in the order %v, want %v", got, names)
		}
		return nil
	})
}

func TestAlertRoutingRuleOrderLifecycle(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy: checkFake(func() error {
			// Destroying the order sends nothing: it only stops managing it.
			if orders := fake.sentOrders(); len(orders) != 3 {
				return fmt.Errorf("want 3 orders written, got %d", len(orders))
			}
			return nil
		}),
		Steps: []resource.TestStep{
			{
				Config: fake.config(seeded, orderConfig(false, "second", "first")),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(orderAddress, tfjsonpath.New("id"), knownvalue.StringExact(spiketest.PlatformTeamID)),
					statecheck.ExpectKnownValue(orderAddress, tfjsonpath.New("team_id"), knownvalue.StringExact(spiketest.PlatformTeamID)),
				},
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: expectRunOrder(fake, "Second", "First"),
			},
			{
				Config: fake.config(seeded, orderConfig(true, "third", "first", "second")),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: expectRunOrder(fake, "Third", "First", "Second"),
			},
			{
				// A rule removed with its place in the order: Terraform
				// archives it, then writes the order without it.
				Config: fake.config(seeded, orderConfig(false, "second", "first")),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: expectRunOrder(fake, "Second", "First"),
			},
			{ResourceName: orderAddress, ImportState: true, ImportStateId: spiketest.PlatformTeamID, ImportStateVerify: true},
		},
	})
}

func TestAlertRoutingRuleOrderShowsARuleAddedOutsideTerraform(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references
	addDashboardRule := func() {
		name := "Dashboard rule"
		fake.storeRule(fakeRule{
			Name: &name, Enabled: true, AllIntegrations: true, Org: spiketest.OrgID,
			Teams:      []string{spiketest.PlatformTeamID},
			Conditions: json.RawMessage(`[[{"conditionType": "allIncidents"}]]`),
			Actions:    json.RawMessage(`[{"actionType": "suppressIncident"}]`),
		})
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{Config: fake.config(seeded, orderConfig(false, "first", "second"))},
			{
				PreConfig: addDashboardRule,
				Config:    fake.config(seeded, orderConfig(false, "first", "second")),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(orderAddress, plancheck.ResourceActionUpdate),
					},
				},
				ExpectError: acctest.ErrorText("The order leaves out rules of the team", "created outside Terraform"),
			},
		},
	})
	if orders := fake.sentOrders(); len(orders) != 1 {
		t.Fatalf("an order that leaves a rule out is never sent, got %d orders", len(orders))
	}
}

func TestAlertRoutingRuleOrderRefusesRulesOfAnotherTeam(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references
	name := "Payments rule"
	paymentsRule := fake.storeRule(fakeRule{
		Name: &name, Enabled: true, AllIntegrations: true, Org: spiketest.OrgID,
		Teams: []string{spiketest.PaymentsTeamID}, RoutesToTeams: []string{spiketest.PlatformTeamID},
		Conditions: json.RawMessage(`[[{"conditionType": "allIncidents"}]]`),
		Actions:    json.RawMessage(`[{"actionType": "suppressIncident"}]`),
	})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config: fake.config(seeded, strings.Replace(orderConfig(false, "first", "second"),
					"rule_ids = [", `rule_ids = ["`+paymentsRule+`", `, 1)),
				ExpectError: acctest.ErrorText("Not a rule of this team", "routes incidents into team"),
			},
		},
	})
	if orders := fake.sentOrders(); len(orders) != 0 {
		t.Fatalf("an order naming another team's rule is never sent, got %d orders", len(orders))
	}
}

func TestAlertRoutingRuleOrderRejectsInvalidConfiguration(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references
	const ruleID = `"66a1f0c2e4b0a1b2c3d4e5f6"`
	cases := map[string]struct {
		ruleIDs string
		error   string
	}{
		"no rules":       {``, "at least 1"},
		"a repeat":       {ruleID + `, ` + ruleID, "duplicate values"},
		"a malformed id": {`"Rule"`, "24 lowercase hexadecimal characters"},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories(testCatalog),
				Steps: []resource.TestStep{{
					Config: fake.config(seeded, `
resource "spike_alert_routing_rule_order" "platform" {
  rule_ids = [`+testCase.ruleIDs+`]
}`),
					PlanOnly:    true,
					ExpectError: acctest.ErrorText(testCase.error),
				}},
			})
		})
	}
}
