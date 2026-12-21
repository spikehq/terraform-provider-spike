package alertroutingrule_test

import (
	"encoding/json"
	"fmt"
	"regexp"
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

// branchedRule is a rule written as branches; %s is the branches.
const branchedRule = `
resource "spike_alert_routing_rule" "test" {
  name     = "Checkout"
  branches = [%s]
}
`

const (
	criticalBranch = `{
    condition_groups = [{ conditions = [{ type = "priority", priority = "p1" }] }]
    actions          = [{ type = "severity", severity = "sev1" }]
  }`
	checkoutBranch = `{
    condition_groups = [{ conditions = [{ type = "incidentMessage", comparator = "contains", text = "checkout" }] }]
    actions          = [{ type = "priority", priority = "p2" }]
  }`
	checkoutBranchEdited = `{
    condition_groups = [{ conditions = [{ type = "incidentMessage", comparator = "contains", text = "checkout" }] }]
    actions          = [{ type = "priority", priority = "p3" }]
  }`
	databaseBranch = `{
    condition_groups = [{ conditions = [{ type = "incidentMessage", comparator = "contains", text = "database" }] }]
    actions          = [{ type = "priority", priority = "p1" }]
  }`
	elseBranch = `{
    condition_groups = [{ conditions = [{ type = "allIncidents" }] }]
    actions          = [{ type = "priority", priority = "p4" }]
  }`
)

func branches(entries ...string) string {
	return fmt.Sprintf(branchedRule, strings.Join(entries, ", "))
}

// sentBranches decodes the branches of the last write to a rule's path.
func (fake *fakeSpike) sentBranches(method, suffix string) ([]map[string]any, map[string]json.RawMessage, error) {
	requests := fake.requestsEndingWith(method, suffix)
	if len(requests) == 0 {
		return nil, nil, fmt.Errorf("no %s ...%s was sent", method, suffix)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(requests[len(requests)-1].Body, &body); err != nil {
		return nil, nil, err
	}
	var sent []map[string]any
	_ = json.Unmarshal(body["branches"], &sent)
	return sent, body, nil
}

// storedBranchIDs are the ids the only rule's branches have in the fake.
func (fake *fakeSpike) storedBranchIDs() ([]string, error) {
	stored, err := fake.onlyRule()
	if err != nil {
		return nil, err
	}
	return stored.branchIDs(), nil
}

func TestAlertRoutingRuleWritesBranchesAndKeepsTheirIdentity(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references
	var firstIDs []string

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config: fake.config(seeded, branches(criticalBranch, checkoutBranch)),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("branches").AtSliceIndex(1).AtMapKey("id"),
						knownvalue.StringRegexp(regexp.MustCompile(`^[0-9a-f]{24}$`))),
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("branches").AtSliceIndex(1).AtMapKey("name"),
						knownvalue.Null()),
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("condition_groups"), knownvalue.Null()),
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("version"), knownvalue.Int64Exact(0)),
				},
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: checkFake(func() error {
					sent, body, err := fake.sentBranches("POST", "/create")
					if err != nil {
						return err
					}
					// One format only, and no stop: it never shipped.
					for _, key := range []string{"conditions", "actions", "stopAfterMatch", "__v"} {
						if _, present := body[key]; present {
							return fmt.Errorf("create sent %q beside branches: %s", key, body)
						}
					}
					if len(sent) != 2 || sent[0]["_id"] != nil || sent[1]["_id"] != nil {
						return fmt.Errorf("a new rule's branches carry no id, got %v", sent)
					}
					firstIDs, err = fake.storedBranchIDs()
					return err
				}),
			},
			{
				// The dashboard names the second branch; Terraform keeps the name.
				PreConfig: func() {
					stored, _ := fake.onlyRule()
					fake.changeRule(stored.ID, func(rule *fakeRule) { rule.Branches[1].Name = "Checkout incidents" })
				},
				Config: fake.config(seeded, branches(criticalBranch, checkoutBranch)),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("branches").AtSliceIndex(1).AtMapKey("name"),
						knownvalue.StringExact("Checkout incidents")),
				},
			},
			{
				// Editing a branch keeps its id and name, and names the version.
				Config: fake.config(seeded, branches(criticalBranch, checkoutBranchEdited)),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(ruleAddress, plancheck.ResourceActionUpdate),
						plancheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("branches").AtSliceIndex(1).AtMapKey("name"),
							knownvalue.StringExact("Checkout incidents")),
					},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: checkFake(func() error {
					sent, body, err := fake.sentBranches("PUT", "/update")
					if err != nil {
						return err
					}
					if err := sameJSON("version sent", body["__v"], `0`); err != nil {
						return err
					}
					if sent[0]["_id"] != firstIDs[0] || sent[1]["_id"] != firstIDs[1] ||
						sent[1]["name"] != "Checkout incidents" {
						return fmt.Errorf("the update must name each stored branch and keep its name, got %v", sent)
					}
					ids, err := fake.storedBranchIDs()
					if err != nil || strings.Join(ids, ",") != strings.Join(firstIDs, ",") {
						return fmt.Errorf("branch ids changed from %v to %v (%v)", firstIDs, ids, err)
					}
					return nil
				}),
			},
			{
				// A branch added in front is new; the others keep their ids.
				Config: fake.config(seeded, branches(databaseBranch, criticalBranch, checkoutBranchEdited)),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectUnknownValue(ruleAddress, tfjsonpath.New("branches").AtSliceIndex(0).AtMapKey("id")),
						plancheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("branches").AtSliceIndex(2).AtMapKey("id"),
							recordedString(func() string { return firstIDs[1] })),
					},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: checkFake(func() error {
					ids, err := fake.storedBranchIDs()
					if err != nil || len(ids) != 3 || ids[1] != firstIDs[0] || ids[2] != firstIDs[1] {
						return fmt.Errorf("want a new first branch before %v, got %v (%v)", firstIDs, ids, err)
					}
					return nil
				}),
			},
			{ResourceName: ruleAddress, ImportState: true, ImportStateVerify: true},
		},
	})
}

func TestAlertRoutingRuleRefusesANewElseAtPlanTime(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config:      fake.config(seeded, branches(checkoutBranch, elseBranch)),
				ExpectError: acctest.ErrorText("An else branch cannot be added", "Spike no longer lets a rule gain a new one"),
			},
			{
				Config: fake.config(seeded, branches(checkoutBranch)),
			},
			{
				Config:      fake.config(seeded, branches(checkoutBranch, elseBranch)),
				ExpectError: acctest.ErrorText("An else branch cannot be added"),
			},
		},
	})
	if creates := fake.requestsEndingWith("POST", "/create"); len(creates) != 1 {
		t.Fatalf("a refused else must never reach Spike, got %d creates", len(creates))
	}
	if updates := fake.requestsEndingWith("PUT", "/update"); len(updates) != 0 {
		t.Fatalf("a refused else must never reach Spike, got %d updates", len(updates))
	}
}

func TestAlertRoutingRuleKeepsAnElseItHasInSpike(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references
	name := "Dashboard if/else"
	checkout := fakeBranch{
		ID:         fake.NewID(),
		Conditions: json.RawMessage(`[[{"conditionType": "incidentMessage", "comparator": "contains", "text": "checkout"}]]`),
		Actions:    json.RawMessage(`[{"actionType": "priority", "priority": "p2"}]`),
	}
	otherwise := fakeBranch{
		ID:         fake.NewID(),
		Name:       "Everything else",
		Conditions: json.RawMessage(`[[{"conditionType": "allIncidents"}]]`),
		Actions:    json.RawMessage(`[{"actionType": "priority", "priority": "p4"}]`),
	}
	ruleID := fake.storeRule(fakeRule{
		Name: &name, Enabled: true, AllIntegrations: true, Org: spiketest.OrgID,
		Teams: []string{spiketest.PlatformTeamID}, Version: 4,
		Conditions: checkout.Conditions, Actions: checkout.Actions, Branches: []fakeBranch{checkout, otherwise},
	})
	configWith := func(entries ...string) string {
		return fake.config(seeded, `
import {
  to = spike_alert_routing_rule.test
  id = "`+ruleID+`"
}
`+strings.Replace(branches(entries...), `"Checkout"`, `"Dashboard if/else"`, 1))
	}
	editedElse := strings.Replace(elseBranch, "p4", "p5", 1)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config: configWith(checkoutBranch, elseBranch),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(ruleAddress, plancheck.ResourceActionNoop)},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("branches").AtSliceIndex(1).AtMapKey("id"),
						knownvalue.StringExact(otherwise.ID)),
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("version"), knownvalue.Int64Exact(4)),
				},
			},
			{
				// A new first branch and an edited else: the else keeps its id.
				Config: configWith(databaseBranch, checkoutBranch, editedElse),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("branches").AtSliceIndex(2).AtMapKey("id"),
							knownvalue.StringExact(otherwise.ID)),
						plancheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("branches").AtSliceIndex(2).AtMapKey("name"),
							knownvalue.StringExact("Everything else")),
					},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: checkFake(func() error {
					sent, body, err := fake.sentBranches("PUT", "/update")
					if err != nil {
						return err
					}
					if err := sameJSON("version sent", body["__v"], `4`); err != nil {
						return err
					}
					if sent[0]["_id"] != nil || sent[1]["_id"] != checkout.ID || sent[2]["_id"] != otherwise.ID {
						return fmt.Errorf("want a new branch, then the stored ones by id, got %v", sent)
					}
					return nil
				}),
			},
			{
				// An else removed, then added again, is a new else.
				Config: configWith(databaseBranch, checkoutBranch),
			},
			{
				Config:      configWith(databaseBranch, checkoutBranch, elseBranch),
				ExpectError: acctest.ErrorText("An else branch cannot be added"),
			},
		},
	})
}

func TestAlertRoutingRuleRefusesWhatARuleOfSeveralBranchesCannotDo(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references
	suppressedBranch := `{
    condition_groups = [{ conditions = [{ type = "incidentSuppressed", occurrences = 3 }] }]
    actions          = [{ type = "priority", priority = "p2" }]
  }`

	cases := map[string]struct {
		config string
		error  *regexp.Regexp
	}{
		"a condition that needs the incident": {branches(suppressedBranch, checkoutBranch),
			acctest.ErrorText("Condition not allowed in a rule with several branches")},
		"a branch matching every incident before the last": {branches(elseBranch, checkoutBranch),
			acctest.ErrorText("Only the last branch may match every incident")},
		"more than ten branches": {branches(strings.Split(strings.Repeat(checkoutBranch+"|", 11), "|")[:11]...),
			acctest.ErrorText("at most 10")},
		"both formats": {`
resource "spike_alert_routing_rule" "test" {
  name             = "Both"
  condition_groups = [{ conditions = [{ type = "allIncidents" }] }]
  actions          = [{ type = "priority", priority = "p2" }]
  branches         = [` + checkoutBranch + `]
}`, acctest.ErrorText("Invalid Attribute Combination")},
		"neither format": {`
resource "spike_alert_routing_rule" "test" {
  name = "Neither"
}`, acctest.ErrorText("Invalid Attribute Combination")},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories(testCatalog),
				Steps: []resource.TestStep{
					{Config: fake.config(seeded, testCase.config), ExpectError: testCase.error, PlanOnly: true},
				},
			})
		})
	}
}

// Regression: a configuration of one branch must never show, or rewrite, only
// the first branch of a rule that has several in Spike.
func TestAlertRoutingRuleRefusesTheOneBranchFormForARuleOfSeveral(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{Config: fake.config(seeded, fmt.Sprintf(minimalRule, ""))},
			{
				// The dashboard adds an else-if.
				PreConfig: func() {
					stored, _ := fake.onlyRule()
					fake.changeRule(stored.ID, func(rule *fakeRule) {
						rule.Branches = []fakeBranch{
							{ID: stored.ID, Conditions: rule.Conditions, Actions: rule.Actions},
							{ID: fake.NewID(), Conditions: json.RawMessage(`[[{"conditionType": "priority", "priority": "p1"}]]`),
								Actions: json.RawMessage(`[{"actionType": "suppressIncident"}]`)},
						}
						rule.Version++
					})
				},
				Config:      fake.config(seeded, fmt.Sprintf(minimalRule, "")),
				ExpectError: acctest.ErrorText("has 2 branches in Spike", "Write the rule as branches"),
			},
		},
	})
	if updates := fake.requestsEndingWith("PUT", "/update"); len(updates) != 0 {
		t.Fatalf("the one-branch form must not overwrite a rule of several branches, got %d updates", len(updates))
	}
}

// Regression: an update was a full replace with no version, so a change made
// in the dashboard after Terraform's last read was overwritten unseen.
func TestAlertRoutingRuleNeverOverwritesAChangeMadeSinceItsRead(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{Config: fake.config(seeded, branches(checkoutBranch))},
			{
				PreConfig: func() {
					fake.mutex.Lock()
					fake.changedBeforeUpdate = true
					fake.mutex.Unlock()
				},
				Config:      fake.config(seeded, branches(checkoutBranchEdited)),
				ExpectError: acctest.ErrorText("changed outside Terraform", "without -refresh=false"),
			},
		},
	})
	if updates := fake.requestsEndingWith("PUT", "/update"); len(updates) != 1 {
		t.Fatalf("a refused update is never retried, got %d updates", len(updates))
	}
}

func TestAlertRoutingRuleExplainsARefusedPattern(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references
	regexBranch := `{
    condition_groups = [{ conditions = [{ type = "incidentMessage", comparator = "regexMatch", text = "%s" }] }]
    actions          = [{ type = "priority", priority = "p2" }]
  }`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				// Refused at plan time, before anything is sent.
				Config:      fake.config(seeded, branches(checkoutBranch, fmt.Sprintf(regexBranch, `prod(?!-eu)`))),
				ExpectError: acctest.ErrorText("Spike would refuse this pattern", "lookahead", "RE2"),
			},
			{
				// One the provider accepts and Spike refuses.
				PreConfig: func() {
					fake.mutex.Lock()
					fake.refusedPattern = `^checkout-[0-9]+$`
					fake.mutex.Unlock()
				},
				Config:      fake.config(seeded, branches(checkoutBranch, fmt.Sprintf(regexBranch, `^checkout-[0-9]+$`))),
				ExpectError: acctest.ErrorText("Spike refused a pattern", "Branch 2", "syntax Spike can't run safely"),
			},
		},
	})
	if creates := fake.requestsEndingWith("POST", "/create"); len(creates) != 1 {
		t.Fatalf("only the pattern Spike alone refuses is sent, got %d creates", len(creates))
	}
}

// A rule the dashboard saved without actions is read, so refresh and import
// never fail on it, and the next apply writes the configured actions.
func TestAlertRoutingRuleReadsARuleWithNoActions(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references
	name := "Everything to p2"
	ruleID := fake.storeRule(fakeRule{
		Name: &name, Enabled: true, AllIntegrations: true, Org: spiketest.OrgID,
		Teams:      []string{spiketest.PlatformTeamID},
		Conditions: json.RawMessage(`[[{"conditionType": "allIncidents"}]]`), Actions: json.RawMessage(`[]`),
	})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config: fake.config(seeded, `
import {
  to = spike_alert_routing_rule.test
  id = "`+ruleID+`"
}
`+fmt.Sprintf(minimalRule, "")),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply:             []plancheck.PlanCheck{plancheck.ExpectResourceAction(ruleAddress, plancheck.ResourceActionUpdate)},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: checkFake(func() error {
					stored, _ := fake.rule(ruleID)
					return sameJSON("stored actions", stored.Actions, `[{"actionType": "priority", "priority": "p2"}]`)
				}),
			},
		},
	})
}

// A Spike API from before rules had branches still serves the one-branch
// form, and refuses the branches form with a clear error.
func TestAlertRoutingRuleWorksWithASpikeAPIWithoutBranches(t *testing.T) {
	fake := newFakeSpike(t)
	fake.answersNoBranches = true
	var seeded references

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config: fake.config(seeded, fmt.Sprintf(minimalRule, "")),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: fake.config(seeded, strings.Replace(fmt.Sprintf(minimalRule, ""), "p2", "p3", 1)),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config:      fake.config(seeded, strings.Replace(branches(checkoutBranch), `"Checkout"`, `"Everything to p2"`, 1)),
				ExpectError: acctest.ErrorText("This Spike API does not serve alert rule branches"),
			},
		},
	})
}

// recordedString checks a string against one an earlier step recorded.
// Steps are built before any of them runs, so the value is read only when
// the check runs.
func recordedString(recorded func() string) knownvalue.Check { return recordedStringCheck{recorded} }

type recordedStringCheck struct{ recorded func() string }

func (check recordedStringCheck) CheckValue(other any) error {
	return knownvalue.StringExact(check.recorded()).CheckValue(other)
}

func (check recordedStringCheck) String() string { return "a string recorded by an earlier step" }

// storeCatchAllRule stores a rule of one branch that matches every incident,
// saved before rules had branches: Spike answers its branch with the rule's
// id.
func storeCatchAllRule(fake *fakeSpike, firstBranchName string) string {
	name := "Checkout"
	stored := fakeRule{
		Name: &name, Enabled: true, AllIntegrations: true, Org: spiketest.OrgID,
		Teams:      []string{spiketest.PlatformTeamID},
		Conditions: json.RawMessage(`[[{"conditionType": "allIncidents"}]]`),
		Actions:    json.RawMessage(`[{"actionType": "priority", "priority": "p4"}]`),
	}
	ruleID := fake.storeRule(stored)
	if firstBranchName != "" {
		fake.changeRule(ruleID, func(rule *fakeRule) {
			rule.Branches = []fakeBranch{{ID: ruleID, Name: firstBranchName, Conditions: rule.Conditions, Actions: rule.Actions}}
		})
	}
	return ruleID
}

func importing(ruleID string) string {
	return `
import {
  to = spike_alert_routing_rule.test
  id = "` + ruleID + `"
}
`
}

// A rule of one branch that matches every incident gains a branch above it:
// Spike keeps that branch as the else when it is sent back with its id,
// whichever form the state is in.
func TestAlertRoutingRuleAddsBranchesAboveACatchAllRule(t *testing.T) {
	const topLevelCatchAll = `
resource "spike_alert_routing_rule" "test" {
  name             = "Checkout"
  condition_groups = [{ conditions = [{ type = "allIncidents" }] }]
  actions          = [{ type = "priority", priority = "p4" }]
}
`
	for stateForm, firstConfig := range map[string]string{
		"branches":   branches(elseBranch),
		"one branch": topLevelCatchAll,
	} {
		t.Run("state in the "+stateForm+" form", func(t *testing.T) {
			fake := newFakeSpike(t)
			var seeded references
			ruleID := storeCatchAllRule(fake, "")

			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories(testCatalog),
				Steps: []resource.TestStep{
					{
						// A rule of one branch imports in the one-branch form;
						// writing it as branches changes only the state.
						Config: fake.config(seeded, importing(ruleID)+firstConfig),
						ConfigPlanChecks: resource.ConfigPlanChecks{
							PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
						},
						Check: checkFake(func() error {
							if updates := fake.requestsEndingWith("PUT", "/update"); len(updates) != 0 {
								return fmt.Errorf("importing must not write, got %d updates", len(updates))
							}
							return nil
						}),
					},
					{
						Config: fake.config(seeded, branches(checkoutBranch, elseBranch)),
						ConfigPlanChecks: resource.ConfigPlanChecks{
							PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
						},
						ConfigStateChecks: []statecheck.StateCheck{
							statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("branches").AtSliceIndex(1).AtMapKey("id"),
								knownvalue.StringExact(ruleID)),
						},
						Check: checkFake(func() error {
							sent, _, err := fake.sentBranches("PUT", "/update")
							if err != nil {
								return err
							}
							if len(sent) != 2 || sent[0]["_id"] != nil || sent[1]["_id"] != ruleID {
								return fmt.Errorf("want a new branch, then the catch-all with its id, got %v", sent)
							}
							return nil
						}),
					},
				},
			})
		})
	}
}

// Regression: a name on the first branch planned as unknown on every plan,
// so a rule whose first branch Spike stores with a name never planned empty.
func TestAlertRoutingRulePlansTheFirstBranchNameSpikeKeeps(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references
	ruleID := storeCatchAllRule(fake, "Named before")
	renamedRule := strings.Replace(branches(elseBranch), `"Checkout"`, `"Checkout renamed"`, 1)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config: fake.config(seeded, importing(ruleID)+branches(elseBranch)),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("branches").AtSliceIndex(0).AtMapKey("name"),
						knownvalue.StringExact("Named before")),
				},
			},
			{
				Config: fake.config(seeded, branches(elseBranch)),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// Saving the rule's settings drops the first branch's name.
				Config: fake.config(seeded, renamedRule),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("branches").AtSliceIndex(0).AtMapKey("name"),
							knownvalue.Null()),
					},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}
