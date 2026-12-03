package alertroutingrule_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	frameworkresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/alertroutingrule"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// reassignRule is a rule whose one action adds a responder, described by the
// attributes in responder.
func reassignRule(responder string) string {
	return fmt.Sprintf(`
resource "spike_alert_routing_rule" "test" {
  name             = "Checkout responders"
  condition_groups = [{ conditions = [{ type = "allIncidents" }] }]
  actions          = [{ type = "reassignIncident", %s }]
}
`, responder)
}

// Regression: a reassignIncident action saved as { oncall } (the dashboard's
// "add another team's on-call") was read back as user_id = null and nothing
// else. The state hid the schedule, so the next plan showed a user being set
// rather than a schedule being replaced, and the apply overwrote it silently.
func TestAlertRoutingRuleReadsAResponderAddedAsASchedule(t *testing.T) {
	fake := newFakeSpike(t)
	scheduleID := fake.addTeamSchedule(spiketest.PaymentsTeamID)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config: fake.config(references{}, reassignRule(`user_id = "<ada>"`)),
			},
			{
				// Someone picks the Payments on-call instead in the dashboard.
				PreConfig: func() {
					stored, err := fake.onlyRule()
					if err != nil {
						t.Fatal(err)
					}
					fake.changeRule(stored.ID, func(rule *fakeRule) {
						rule.Actions = json.RawMessage(`[{"actionType":"reassignIncident","oncall":"` + scheduleID +
							`","name":"Payments primary"}]`)
					})
				},
				RefreshState: true,
				// The plan now says the schedule would be replaced by Ada.
				ExpectNonEmptyPlan: true,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(ruleAddress, "actions.0.oncall_schedule_id", scheduleID),
					resource.TestCheckNoResourceAttr(ruleAddress, "actions.0.user_id"),
				),
			},
			{
				// A configuration that says what the dashboard saved has nothing
				// to change.
				Config: fake.config(references{}, reassignRule(`oncall_schedule_id = "`+scheduleID+`"`)),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})

	if updates := fake.requestsEndingWith("PUT", "/update"); len(updates) != 0 {
		t.Errorf("a rule read back faithfully must not be rewritten; saw %d updates", len(updates))
	}
}

func TestAlertRoutingRuleAddsResponders(t *testing.T) {
	fake := newFakeSpike(t)
	scheduleID := fake.addTeamSchedule(spiketest.PaymentsTeamID)

	storedAction := func() (map[string]any, error) {
		stored, err := fake.onlyRule()
		if err != nil {
			return nil, err
		}
		var actions []map[string]any
		if err := json.Unmarshal(stored.Actions, &actions); err != nil {
			return nil, err
		}
		return actions[0], nil
	}
	expectStored := func(expected map[string]any) resource.TestCheckFunc {
		return checkFake(func() error {
			action, err := storedAction()
			if err != nil {
				return err
			}
			delete(action, "name") // the display name the read injects
			for key, value := range expected {
				if action[key] != value {
					return fmt.Errorf("stored %s = %v, want %v (action %v)", key, action[key], value, action)
				}
			}
			if len(action) != len(expected) {
				return fmt.Errorf("stored action %v, want exactly %v", action, expected)
			}
			return nil
		})
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				// Ben is added through Payments, which the incident is shared with.
				Config: fake.config(references{}, reassignRule(`user_id = "`+spiketest.BenUserID+`", team_id = "<payments>"`)),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(ruleAddress, "actions.0.team_id", spiketest.PaymentsTeamID),
					expectStored(map[string]any{
						"actionType": "reassignIncident", "user": spiketest.BenUserID, "team": spiketest.PaymentsTeamID,
					}),
				),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				ResourceName:      ruleAddress,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				Config: fake.config(references{}, reassignRule(`oncall_schedule_id = "`+scheduleID+`"`)),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(ruleAddress, "actions.0.user_id"),
					resource.TestCheckNoResourceAttr(ruleAddress, "actions.0.team_id"),
					expectStored(map[string]any{"actionType": "reassignIncident", "oncall": scheduleID}),
				),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// The shape every earlier configuration uses is sent unchanged.
				Config: fake.config(references{}, reassignRule(`user_id = "<ada>"`)),
				Check:  expectStored(map[string]any{"actionType": "reassignIncident", "user": spiketest.AdaUserID}),
			},
		},
	})
}

func TestAlertRoutingRuleRefusesResponderShapesSpikeRefuses(t *testing.T) {
	cases := []struct {
		name        string
		responder   string
		expectError []string
	}{
		{"nobody", `priority = null`, []string{"exactly one of user_id or oncall_schedule_id"}},
		{"a user and a schedule", `user_id = "<ada>", oncall_schedule_id = "66a1f0c2e4b0a1b2c3d4e5f6"`,
			[]string{"exactly one of user_id or oncall_schedule_id"}},
		{"a team without a user", `oncall_schedule_id = "66a1f0c2e4b0a1b2c3d4e5f6", team_id = "<payments>"`,
			[]string{"team_id needs user_id"}},
		{"an uppercase schedule id", `oncall_schedule_id = "66A1F0C2E4B0A1B2C3D4E5F6"`,
			[]string{"24 lowercase hexadecimal characters"}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			fake := newFakeSpike(t)
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories(testCatalog),
				Steps: []resource.TestStep{{
					Config:      fake.config(references{}, reassignRule(testCase.responder)),
					PlanOnly:    true,
					ExpectError: acctest.ErrorText(testCase.expectError...),
				}},
			})
		})
	}
}

func TestAlertRoutingRuleChecksAResponderAgainstItsTeamBeforeWriting(t *testing.T) {
	cases := []struct {
		name        string
		responder   string
		expectError string
	}{
		// Ada is in Platform only.
		{"a user added through a team they are not in", `user_id = "<ada>", team_id = "<payments>"`,
			"User is not in this team"},
		{"a team of another organisation", `user_id = "<ada>", team_id = "` + spiketest.ForeignTeamID + `"`,
			"Unknown team"},
		{"a removed user", `user_id = "` + spiketest.RemovedUserID + `"`, "Unknown user"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			fake := newFakeSpike(t)
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories(testCatalog),
				Steps: []resource.TestStep{{
					Config:      fake.config(references{}, reassignRule(testCase.responder)),
					ExpectError: acctest.ErrorText(testCase.expectError),
				}},
			})
			if creates := fake.requestsEndingWith("POST", "/create"); len(creates) != 0 {
				t.Errorf("a responder the directory refuses must not be sent; saw %d creates", len(creates))
			}
		})
	}
}

// Regression: Spike answers a schedule it cannot find with a 404, which an
// update used to report as the rule itself having been archived.
func TestAlertRoutingRuleReportsARefusedScheduleOnTheAttribute(t *testing.T) {
	fake := newFakeSpike(t)
	unknownScheduleID := "66a1f0c2e4b0a1b2c3d4e5f6"

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config:      fake.config(references{}, reassignRule(`oncall_schedule_id = "`+unknownScheduleID+`"`)),
				ExpectError: acctest.ErrorText("Target not found", "private team"),
			},
			{
				Config: fake.config(references{}, reassignRule(`user_id = "<ada>"`)),
			},
			{
				Config:      fake.config(references{}, reassignRule(`oncall_schedule_id = "`+unknownScheduleID+`"`)),
				ExpectError: acctest.ErrorText("Target not found", "No on-call schedule "+unknownScheduleID),
			},
		},
	})
}

func TestAlertRoutingRuleRefusesToReadResponderShapesItCannotRepresent(t *testing.T) {
	cases := []struct {
		name        string
		action      string
		expectError string
	}{
		{"a user and a schedule", `{"actionType":"reassignIncident","user":"<ada>","oncall":"66a1f0c2e4b0a1b2c3d4e5f6"}`,
			"adds both a user and an on-call schedule"},
		{"a team without a user", `{"actionType":"reassignIncident","team":"<payments>"}`,
			"names the team a responder is added through, but no user"},
		{"a user stored as a document", `{"actionType":"reassignIncident","user":{"_id":"<ada>"}}`,
			"names its user as"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			fake := newFakeSpike(t)
			name := "Dashboard rule"
			ruleID := fake.storeRule(fakeRule{
				Name: &name, Enabled: true, AllIntegrations: true, Org: spiketest.OrgID,
				Teams:      []string{spiketest.PlatformTeamID},
				Conditions: json.RawMessage(`[[{"conditionType":"allIncidents"}]]`),
				Actions:    json.RawMessage(references{}.fill("[" + testCase.action + "]")),
			})
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories(testCatalog),
				Steps: []resource.TestStep{{
					Config:        fake.config(references{}, reassignRule(`user_id = "<ada>"`)),
					ResourceName:  ruleAddress,
					ImportState:   true,
					ImportStateId: ruleID,
					ExpectError:   acctest.ErrorText("cannot be managed by Terraform", testCase.expectError),
				}},
			})
		})
	}
}

// pageRule is a rule whose one action pages, described by the attributes in
// page.
func pageRule(page string) string {
	return fmt.Sprintf(`
resource "spike_alert_routing_rule" "test" {
  name             = "Page checkout"
  condition_groups = [{ conditions = [{ type = "allIncidents" }] }]
  actions          = [{ type = "pageTargets", %s }]
}
`, page)
}

// storedPageAction decodes the one stored action of the only rule.
func (fake *fakeSpike) storedPageAction() (map[string]any, error) {
	stored, err := fake.onlyRule()
	if err != nil {
		return nil, err
	}
	var actions []map[string]any
	if err := json.Unmarshal(stored.Actions, &actions); err != nil {
		return nil, err
	}
	return actions[0], nil
}

func TestAlertRoutingRulePagesPeopleTeamsOnCallAndEveryone(t *testing.T) {
	fake := newFakeSpike(t)
	scheduleID := fake.addTeamSchedule(spiketest.PaymentsTeamID)
	everyKind := `
    targets = [
      { kind = "user", id = "<ada>" },
      { kind = "user", id = "` + spiketest.BenUserID + `", team_id = "<payments>" },
      { kind = "oncall", id = "` + scheduleID + `" },
      { kind = "team_members", id = "<platform>" },
      { kind = "team_oncall", id = "<payments>" },
      { kind = "everyone" },
    ]`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config: fake.config(references{}, pageRule(everyKind)),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: checkFake(func() error {
					action, err := fake.storedPageAction()
					if err != nil {
						return err
					}
					encoded, _ := json.Marshal(action)
					return sameJSON("stored pageTargets action", encoded, `{
						"actionType": "pageTargets",
						"targets": [
							{"kind": "everyone"},
							{"kind": "oncall", "id": "`+scheduleID+`"},
							{"kind": "team_members", "id": "`+spiketest.PlatformTeamID+`"},
							{"kind": "team_oncall", "id": "`+spiketest.PaymentsTeamID+`"},
							{"kind": "user", "id": "`+spiketest.AdaUserID+`"},
							{"kind": "user", "id": "`+spiketest.BenUserID+`", "team": "`+spiketest.PaymentsTeamID+`"}
						]
					}`)
				}),
			},
			{
				ResourceName:      ruleAddress,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				// The dashboard saves its own order, repeats a target and keeps a
				// via Spike ignores; Spike pages the same people the same way.
				PreConfig: func() {
					stored, err := fake.onlyRule()
					if err != nil {
						t.Fatal(err)
					}
					fake.changeRule(stored.ID, func(rule *fakeRule) {
						rule.Actions = json.RawMessage(`[{"actionType":"pageTargets","via":["push"],"name":"Page",
							"targets":[{"kind":"everyone","id":null},{"kind":"team_members","id":"` + spiketest.PlatformTeamID + `"},
							{"kind":"team_members","id":"` + spiketest.PlatformTeamID + `","team":"` + spiketest.PaymentsTeamID + `"}]}]`)
					})
				},
				Config: fake.config(references{}, pageRule(`
    targets = [{ kind = "team_members", id = "<platform>" }, { kind = "everyone" }]`)),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// A page has no channel choice, so a pageTargets action has no
// `via`. It was added and then deprecated before the provider's first release,
// so no released configuration or state can hold it, and it is removed rather
// than shipped deprecated. A configuration that still
// names it applies without sending it, and a rule another client saved with a
// via, which Spike keeps as sent and ignores, is still read.
func TestAlertRoutingRulePageHasNoVia(t *testing.T) {
	var response frameworkresource.SchemaResponse
	alertroutingrule.NewResource().Schema(context.Background(), frameworkresource.SchemaRequest{}, &response)
	actions, isList := response.Schema.Attributes["actions"].(schema.ListNestedAttribute)
	if !isList {
		t.Fatal("actions is not a list of nested attributes")
	}
	if _, present := actions.NestedObject.Attributes["via"]; present {
		t.Fatal("a pageTargets action must have no via: a page has no channel choice")
	}

	fake := newFakeSpike(t)
	targets := `targets = [{ kind = "team_members", id = "<platform>" }]`
	viaNeverSent := func() error {
		for _, request := range append(fake.requestsEndingWith("POST", "/create"),
			fake.requestsEndingWith("PUT", "/update")...) {
			if strings.Contains(string(request.Body), `"via"`) {
				return fmt.Errorf("via must never be sent, saw %s %s with %s", request.Method, request.Path, request.Body)
			}
		}
		return nil
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				// Terraform drops a key the action object does not have, so a
				// configuration written while via existed still applies, and
				// nothing of it reaches Spike.
				Config: fake.config(references{}, pageRule(targets+`, via = ["email"]`)),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: checkFake(viaNeverSent),
			},
			{
				// Dropping it from the configuration changes nothing.
				Config: fake.config(references{}, pageRule(targets)),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: checkFake(viaNeverSent),
			},
			{
				// A via another client saved, of any shape, changes nothing.
				PreConfig: func() {
					stored, err := fake.onlyRule()
					if err != nil {
						t.Fatal(err)
					}
					fake.changeRule(stored.ID, func(rule *fakeRule) {
						rule.Actions = json.RawMessage(`[{"actionType":"pageTargets","via":"slack",
							"targets":[{"kind":"team_members","id":"` + spiketest.PlatformTeamID + `"}]}]`)
					})
				},
				Config: fake.config(references{}, pageRule(targets)),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

func TestAlertRoutingRuleRefusesPageShapesSpikeRefuses(t *testing.T) {
	cases := []struct {
		name        string
		page        string
		expectError string
	}{
		{"no targets", ``, "pageTargets actions require targets"},
		{"an empty target set", `targets = []`, "at least 1"},
		{"everyone with an id", `targets = [{ kind = "everyone", id = "<ada>" }]`, "names no id"},
		{"a schedule without an id", `targets = [{ kind = "oncall" }]`, `A target of kind "oncall" needs id`},
		{"a team with a team_id", `targets = [{ kind = "team_members", id = "<platform>", team_id = "<payments>" }]`,
			"applies to user targets only"},
		{"an unknown kind", `targets = [{ kind = "channel", id = "<platform>" }]`, "value must be one of"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			fake := newFakeSpike(t)
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories(testCatalog),
				Steps: []resource.TestStep{{
					Config:      fake.config(references{}, pageRule(testCase.page)),
					PlanOnly:    true,
					ExpectError: acctest.ErrorText(testCase.expectError),
				}},
			})
		})
	}
}

func TestAlertRoutingRulePageAttributesApplyToPagesOnly(t *testing.T) {
	fake := newFakeSpike(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: fake.config(references{}, reassignRule(
				`user_id = "<ada>", targets = [{ kind = "everyone" }]`)),
			PlanOnly:    true,
			ExpectError: acctest.ErrorText("targets does not apply to reassignIncident actions"),
		}},
	})
}

func TestAlertRoutingRuleChecksPageTargetsBeforeWriting(t *testing.T) {
	cases := []struct {
		name        string
		page        string
		expectError []string
	}{
		// Ben is in Platform and Payments; Ada in Platform only.
		{"a person on several teams without team_id", `targets = [{ kind = "user", id = "` + spiketest.BenUserID + `" }]`,
			[]string{"Team required", "Payments", "Platform"}},
		{"a person paged through a team they are not in", `targets = [{ kind = "user", id = "<ada>", team_id = "<payments>" }]`,
			[]string{"User is not in this team"}},
		{"a team of another organisation", `targets = [{ kind = "team_oncall", id = "` + spiketest.ForeignTeamID + `" }]`,
			[]string{"Unknown team"}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			fake := newFakeSpike(t)
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories(testCatalog),
				Steps: []resource.TestStep{{
					Config:      fake.config(references{}, pageRule(testCase.page)),
					ExpectError: acctest.ErrorText(testCase.expectError...),
				}},
			})
			if creates := fake.requestsEndingWith("POST", "/create"); len(creates) != 0 {
				t.Errorf("a target the directory refuses must not be sent; saw %d creates", len(creates))
			}
		})
	}
}

func TestAlertRoutingRuleReportsARefusedPageTargetOnTheTarget(t *testing.T) {
	fake := newFakeSpike(t)
	unknownScheduleID := "66a1f0c2e4b0a1b2c3d4e5f6"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: fake.config(references{}, pageRule(`targets = [{ kind = "everyone" }, { kind = "oncall", id = "`+
				unknownScheduleID+`" }]`)),
			ExpectError: acctest.ErrorText("Target not found", "No on-call schedule "+unknownScheduleID),
		}},
	})
}

func TestAlertRoutingRuleRefusesToReadPagesItCannotRepresent(t *testing.T) {
	cases := []struct {
		name        string
		action      string
		expectError string
	}{
		{"a target kind it does not know", `{"actionType":"pageTargets","targets":[{"kind":"channel","id":"<platform>"}]}`,
			`target of kind "channel"`},
		{"targets that are not a list", `{"actionType":"pageTargets","targets":{"kind":"everyone"}}`,
			"targets that are not a list"},
		{"a team target without an id", `{"actionType":"pageTargets","targets":[{"kind":"team_members"}]}`,
			"names no id"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			fake := newFakeSpike(t)
			name := "Dashboard page rule"
			ruleID := fake.storeRule(fakeRule{
				Name: &name, Enabled: true, AllIntegrations: true, Org: spiketest.OrgID,
				Teams:      []string{spiketest.PlatformTeamID},
				Conditions: json.RawMessage(`[[{"conditionType":"allIncidents"}]]`),
				Actions:    json.RawMessage(references{}.fill("[" + testCase.action + "]")),
			})
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories(testCatalog),
				Steps: []resource.TestStep{{
					Config:        fake.config(references{}, pageRule(`targets = [{ kind = "everyone" }]`)),
					ResourceName:  ruleAddress,
					ImportState:   true,
					ImportStateId: ruleID,
					ExpectError:   acctest.ErrorText("cannot be managed by Terraform", testCase.expectError),
				}},
			})
		})
	}
}
