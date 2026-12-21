package alertroutingrule_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	frameworkresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/alertroutingrule"
	"github.com/spikehq/terraform-provider-spike/internal/provider"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
	"github.com/spikehq/terraform-provider-spike/internal/user"
)

var testCatalog = provider.Catalog{
	Resources:   []func() frameworkresource.Resource{alertroutingrule.NewResource, alertroutingrule.NewOrderResource},
	DataSources: []func() datasource.DataSource{user.NewDataSource},
}

const ruleAddress = "spike_alert_routing_rule.test"

// references are records a rule can point at, seeded into the fake.
type references struct {
	integrationA        string
	integrationB        string
	paymentsIntegration string
	service             string
	escalationPolicy    string
	webhook             string
}

func seedReferences(fake *fakeSpike) references {
	return references{
		integrationA:        fake.addIntegration(spiketest.OrgID, spiketest.PlatformTeamID),
		integrationB:        fake.addIntegration(spiketest.OrgID, spiketest.PlatformTeamID),
		paymentsIntegration: fake.addIntegration(spiketest.OrgID, spiketest.PaymentsTeamID),
		service:             fake.addService(spiketest.PlatformTeamID, false),
		escalationPolicy:    fake.addEscalationPolicy(),
		webhook:             fake.addOutboundWebhook(spiketest.OrgID, spiketest.PlatformTeamID),
	}
}

// fill replaces <placeholders> in HCL or JSON with seeded ids.
func (seeded references) fill(text string) string {
	return strings.NewReplacer(
		"<integration_a>", seeded.integrationA,
		"<integration_b>", seeded.integrationB,
		"<payments_integration>", seeded.paymentsIntegration,
		"<service>", seeded.service,
		"<escalation_policy>", seeded.escalationPolicy,
		"<webhook>", seeded.webhook,
		"<platform>", spiketest.PlatformTeamID,
		"<payments>", spiketest.PaymentsTeamID,
		"<ada>", spiketest.AdaUserID,
	).Replace(text)
}

// config is the fake provider block plus HCL with placeholders filled in.
func (fake *fakeSpike) config(seeded references, hcl string) string {
	return acctest.FakeProviderBlock(fake.Server) + seeded.fill(hcl)
}

// checkFake turns an assertion about the fake's records into a step check.
func checkFake(assertion func() error) resource.TestCheckFunc {
	return func(*terraform.State) error { return assertion() }
}

// requestsEndingWith returns the rule requests whose path ends with suffix.
func (fake *fakeSpike) requestsEndingWith(method, suffix string) []spiketest.RecordedRequest {
	var matching []spiketest.RecordedRequest
	for _, request := range fake.RequestsTo(method, "/automation/rules") {
		if strings.HasSuffix(request.Path, suffix) {
			matching = append(matching, request)
		}
	}
	return matching
}

// everyRuleCallCarriesTeam checks x-team-id on every rule request so far.
func (fake *fakeSpike) everyRuleCallCarriesTeam(teamID string) func() error {
	return func() error {
		for _, request := range fake.Requests() {
			if strings.HasPrefix(request.Path, "/automation/rules") && request.TeamID != teamID {
				return fmt.Errorf("%s %s was sent with x-team-id %q, want %q", request.Method, request.Path,
					request.TeamID, teamID)
			}
		}
		return nil
	}
}

// sameJSON compares two JSON documents structurally.
func sameJSON(label string, got []byte, want string) error {
	var gotValue, wantValue any
	if err := json.Unmarshal(got, &gotValue); err != nil {
		return fmt.Errorf("%s: %v in %s", label, err, got)
	}
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		return fmt.Errorf("%s: bad expectation: %v", label, err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		return fmt.Errorf("%s:\n got  %s\n want %s", label, got, want)
	}
	return nil
}

const lifecycleCreateConfig = `
resource "spike_alert_routing_rule" "test" {
  name            = "Checkout errors"
  description     = "Escalate checkout failures"
  enabled         = false
  integration_ids = ["<integration_b>", "<integration_a>"]
  service_ids     = ["<service>"]

  condition_groups = [
    { conditions = [
      { type = "incidentMessage", comparator = "contains", text = "checkout" },
      { type = "priority", priority = "p1" },
    ] },
    { conditions = [
      { type = "incidentDays", days = [5, 1, 3], timezone = "Europe/London" },
      { type = "incidentTiming", start = "22:00", end = "06:00" },
    ] },
    { conditions = [
      { type = "incidentDetails", comparator = "greaterThan", keypair = "metrics.latency", text = "250.5" },
    ] },
    { conditions = [
      { type = "suppressedInTimeframe", occurrences = 3, timeframe_minutes = 15 },
    ] },
  ]

  actions = [
    { type = "severity", severity = "sev2" },
    { type = "acknowledgeIncident", send_alert = true },
    { type = "changeEscalation", escalation_policy_id = "<escalation_policy>" },
    { type = "reassignIncident", user_id = data.spike_user.ada.id },
    { type = "outboundWebhook", outbound_webhook_id = "<webhook>" },
    { type = "timerResolve", after = 2, unit = "hours" },
  ]
}

data "spike_user" "ada" {
  email = "ada@acme.test"
}
`

const lifecycleCreateConditionsJSON = `[
  [{"conditionType": "incidentMessage", "comparator": "contains", "text": "checkout"},
   {"conditionType": "priority", "priority": "p1"}],
  [{"conditionType": "incidentDays", "days": [1, 3, 5], "timezone": "Europe/London"},
   {"conditionType": "incidentTiming", "start": "22:00", "end": "06:00"}],
  [{"conditionType": "incidentDetails", "comparator": "greaterThan", "keypair": "metrics.latency", "text": "250.5"}],
  [{"conditionType": "suppressedInTimeframe", "occurrences": 3, "timeframe": 15}]
]`

const lifecycleCreateActionsJSON = `[
  {"actionType": "severity", "severity": "sev2"},
  {"actionType": "acknowledgeIncident", "sendAlert": "true"},
  {"actionType": "changeEscalation", "escalation": "<escalation_policy>"},
  {"actionType": "reassignIncident", "user": "<ada>"},
  {"actionType": "outboundWebhook", "outboundWebhook": "<webhook>"},
  {"actionType": "timerResolve", "time": 2, "unit": "hours"}
]`

const lifecycleUpdateConfig = `
resource "spike_alert_routing_rule" "test" {
  name            = "Checkout errors (tuned)"
  description     = "Escalate checkout failures"
  enabled         = false
  integration_ids = ["<integration_a>"]
  service_ids     = ["<service>"]

  condition_groups = [
    { conditions = [
      { type = "incidentMessage", comparator = "regexMatch", text = "checkout (failed|timeout)" },
    ] },
    { conditions = [
      { type = "incidentDays", days = [6, 0], timezone = "America/New_York" },
    ] },
  ]

  actions = [
    { type = "acknowledgeIncident", send_alert = false },
    { type = "severity", severity = "sev1" },
  ]
}
`

const lifecycleEnableConfig = `
resource "spike_alert_routing_rule" "test" {
  name            = "Checkout errors (tuned)"
  description     = "Escalate checkout failures"
  enabled         = true
  integration_ids = ["<integration_a>"]
  service_ids     = ["<service>"]

  condition_groups = [
    { conditions = [
      { type = "incidentMessage", comparator = "regexMatch", text = "checkout (failed|timeout)" },
    ] },
    { conditions = [
      { type = "incidentDays", days = [6, 0], timezone = "America/New_York" },
    ] },
  ]

  actions = [
    { type = "acknowledgeIncident", send_alert = false },
    { type = "severity", severity = "sev1" },
  ]
}
`

// Every optional attribute removed; enabled falls back to its default.
const lifecycleClearedConfig = `
resource "spike_alert_routing_rule" "test" {
  name = "Checkout errors (tuned)"

  condition_groups = [
    { conditions = [{ type = "incidentDays", days = [6, 0] }] },
  ]

  actions = [
    { type = "acknowledgeIncident" },
  ]
}
`

func TestAlertRoutingRuleLifecycle(t *testing.T) {
	fake := newFakeSpike(t)
	seeded := seedReferences(fake)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy: checkFake(func() error {
			if live := fake.liveRules(); len(live) != 0 {
				return fmt.Errorf("%d rules were not archived", len(live))
			}
			if archives := fake.requestsEndingWith("DELETE", "/archive"); len(archives) != 1 {
				return fmt.Errorf("expected one archive, got %d", len(archives))
			}
			// Update and archive fail after saving without it; the import's
			// read has no team yet and uses the provider's.
			return fake.everyRuleCallCarriesTeam(spiketest.PlatformTeamID)()
		}),
		Steps: []resource.TestStep{
			{
				Config: fake.config(seeded, lifecycleCreateConfig),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("id"),
						knownvalue.StringRegexp(regexp.MustCompile(`^[0-9a-f]{24}$`))),
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("team_id"),
						knownvalue.StringExact(spiketest.PlatformTeamID)),
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("enabled"), knownvalue.Bool(false)),
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("integration_ids"),
						knownvalue.SetExact([]knownvalue.Check{
							knownvalue.StringExact(seeded.integrationA), knownvalue.StringExact(seeded.integrationB),
						})),
					statecheck.ExpectKnownValue(ruleAddress,
						tfjsonpath.New("condition_groups").AtSliceIndex(1).AtMapKey("conditions").AtSliceIndex(0).AtMapKey("days"),
						knownvalue.SetExact([]knownvalue.Check{
							knownvalue.Int64Exact(1), knownvalue.Int64Exact(3), knownvalue.Int64Exact(5),
						})),
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("actions").AtSliceIndex(1).AtMapKey("send_alert"),
						knownvalue.Bool(true)),
				},
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: checkFake(func() error {
					stored, err := fake.onlyRule()
					if err != nil {
						return err
					}
					if stored.Enabled {
						return fmt.Errorf("the rule should have been created disabled")
					}
					if err := sameJSON("stored conditions", stored.Conditions, seeded.fill(lifecycleCreateConditionsJSON)); err != nil {
						return err
					}
					if err := sameJSON("stored actions", stored.Actions, seeded.fill(lifecycleCreateActionsJSON)); err != nil {
						return err
					}
					// create honours `enabled`, so no /enable call is needed.
					if enables := fake.requestsEndingWith("PUT", "/enable"); len(enables) != 0 {
						return fmt.Errorf("unexpected /enable calls: %d", len(enables))
					}
					creates := fake.RequestsTo("POST", "/automation/rules/create")
					if len(creates) != 1 || creates[0].TeamID != spiketest.PlatformTeamID {
						return fmt.Errorf("expected one create with x-team-id Platform, got %+v", creates)
					}
					return sameJSONKeys(creates[0].Body, "name", "desc", "enabled", "teams", "appliesToAll",
						"integrations", "services", "conditions", "actions")
				}),
			},
			{
				ResourceName:      ruleAddress,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				Config: fake.config(seeded, lifecycleUpdateConfig),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(ruleAddress, plancheck.ResourceActionUpdate),
					},
				},
				Check: checkFake(func() error {
					updates := fake.requestsEndingWith("PUT", "/update")
					if len(updates) != 1 || updates[0].TeamID != spiketest.PlatformTeamID {
						return fmt.Errorf("expected one update with x-team-id Platform, got %d", len(updates))
					}
					// /update is a full replace, so every key is sent again,
					// with the version the plan was made from.
					if err := sameJSONKeys(updates[0].Body, "name", "desc", "teams", "appliesToAll",
						"integrations", "services", "conditions", "actions", "__v"); err != nil {
						return err
					}
					if err := sameJSON("version sent", jsonField(updates[0].Body, "__v"), `0`); err != nil {
						return err
					}
					stored, err := fake.onlyRule()
					if err != nil {
						return err
					}
					if stored.Enabled || *stored.Name != "Checkout errors (tuned)" {
						return fmt.Errorf("unexpected stored rule after update: %+v", stored)
					}
					return sameJSON("stored actions", stored.Actions,
						`[{"actionType": "acknowledgeIncident", "sendAlert": "false"}, {"actionType": "severity", "severity": "sev1"}]`)
				}),
			},
			{
				// Only `enabled` changes: /enable (no email), never /update.
				Config: fake.config(seeded, lifecycleEnableConfig),
				Check: checkFake(func() error {
					if updates := fake.requestsEndingWith("PUT", "/update"); len(updates) != 1 {
						return fmt.Errorf("turning the rule on must not call /update, got %d updates", len(updates))
					}
					enables := fake.requestsEndingWith("PUT", "/enable")
					if len(enables) != 1 {
						return fmt.Errorf("expected one /enable call, got %d", len(enables))
					}
					if err := sameJSON("enable body", enables[0].Body, `{"enabled": "true"}`); err != nil {
						return err
					}
					if emails := fake.emailsSent(); emails != 2 {
						return fmt.Errorf("expected 2 admin emails (create, update), got %d", emails)
					}
					stored, err := fake.onlyRule()
					if err == nil && !stored.Enabled {
						return fmt.Errorf("the rule should be enabled")
					}
					return err
				}),
			},
			{
				Config: fake.config(seeded, lifecycleClearedConfig),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("description"), knownvalue.Null()),
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("integration_ids"), knownvalue.Null()),
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("service_ids"), knownvalue.Null()),
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("enabled"), knownvalue.Bool(true)),
					statecheck.ExpectKnownValue(ruleAddress,
						tfjsonpath.New("condition_groups").AtSliceIndex(0).AtMapKey("conditions").AtSliceIndex(0).AtMapKey("timezone"),
						knownvalue.Null()),
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("actions").AtSliceIndex(0).AtMapKey("send_alert"),
						knownvalue.Null()),
				},
				Check: checkFake(func() error {
					updates := fake.requestsEndingWith("PUT", "/update")
					last := updates[len(updates)-1]
					var body map[string]any
					_ = json.Unmarshal(last.Body, &body)
					if body["desc"] != "" || body["appliesToAll"] != true {
						return fmt.Errorf("clearing must send desc \"\" and appliesToAll true, sent %s", last.Body)
					}
					stored, err := fake.onlyRule()
					if err != nil {
						return err
					}
					// Spike keeps the old arrays when a rule goes back to all
					// integrations; the provider must not read them back.
					if !stored.AllIntegrations || len(stored.Integrations) == 0 {
						return fmt.Errorf("expected all integrations with stale arrays kept, got %+v", stored)
					}
					return sameJSON("stored actions", stored.Actions, `[{"actionType": "acknowledgeIncident"}]`)
				}),
			},
		},
	})
}

// sameJSONKeys checks a request body has exactly these top-level keys:
// create persists whatever it is sent.
func sameJSONKeys(body []byte, keys ...string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return err
	}
	if len(fields) != len(keys) {
		return fmt.Errorf("body has keys %v, want exactly %v", mapKeys(fields), keys)
	}
	for _, key := range keys {
		if _, present := fields[key]; !present {
			return fmt.Errorf("body lacks %q: %s", key, body)
		}
	}
	return nil
}

// jsonField is one top-level field of a JSON body.
func jsonField(body []byte, key string) []byte {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(body, &fields)
	return fields[key]
}

func mapKeys(fields map[string]json.RawMessage) []string {
	var keys []string
	for key := range fields {
		keys = append(keys, key)
	}
	return keys
}

const minimalRule = `
resource "spike_alert_routing_rule" "test" {
  %s
  name             = "Everything to p2"
  condition_groups = [{ conditions = [{ type = "allIncidents" }] }]
  actions          = [{ type = "priority", priority = "p2" }]
}
`

func TestAlertRoutingRuleTeamChangeReplacesTheRule(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy: checkFake(func() error {
			if live := fake.liveRules(); len(live) != 0 {
				return fmt.Errorf("%d rules were not archived", len(live))
			}
			return nil
		}),
		Steps: []resource.TestStep{
			{
				Config: fake.config(seeded, fmt.Sprintf(minimalRule, `team_id = "<platform>"`)),
			},
			{
				Config: fake.config(seeded, fmt.Sprintf(minimalRule, `team_id = "<payments>"`)),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(ruleAddress, plancheck.ResourceActionDestroyBeforeCreate),
					},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("team_id"),
						knownvalue.StringExact(spiketest.PaymentsTeamID)),
				},
				Check: checkFake(func() error {
					stored, err := fake.onlyRule()
					if err != nil {
						return err
					}
					if !reflect.DeepEqual(stored.Teams, []string{spiketest.PaymentsTeamID}) {
						return fmt.Errorf("new rule should belong to Payments, got %v", stored.Teams)
					}
					creates := fake.RequestsTo("POST", "/automation/rules/create")
					if creates[len(creates)-1].TeamID != spiketest.PaymentsTeamID {
						return fmt.Errorf("the replacement must be created with x-team-id Payments")
					}
					return nil
				}),
			},
		},
	})
}

func TestAlertRoutingRuleTeamDefaultsToTheProviderAndRefusesForeignTeams(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config: fake.config(seeded, fmt.Sprintf(minimalRule, "")),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("team_id"),
						knownvalue.StringExact(spiketest.PlatformTeamID)),
				},
				Check: checkFake(fake.everyRuleCallCarriesTeam(spiketest.PlatformTeamID)),
			},
			{
				Config:      fake.config(seeded, fmt.Sprintf(minimalRule, `team_id = "`+spiketest.ForeignTeamID+`"`)),
				ExpectError: acctest.ErrorText("Unknown team"),
			},
		},
	})
}

func TestAlertRoutingRuleIsRecreatedAfterAnOutOfBandArchive(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{Config: fake.config(seeded, fmt.Sprintf(minimalRule, ""))},
			{
				PreConfig: fake.archiveAllRules,
				Config:    fake.config(seeded, fmt.Sprintf(minimalRule, "")),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(ruleAddress, plancheck.ResourceActionCreate),
					},
				},
				Check: checkFake(func() error {
					_, err := fake.onlyRule()
					return err
				}),
			},
		},
	})
}

func TestAlertRoutingRuleStopsManagingARuleAnotherOrganisationTookOver(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references
	var takenRuleID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config: fake.config(seeded, fmt.Sprintf(minimalRule, "")),
				Check: checkFake(func() error {
					stored, err := fake.onlyRule()
					takenRuleID = stored.ID
					return err
				}),
			},
			{
				// A rule can change hands to another organisation; the read
				// returns it regardless, so the provider stops managing it.
				PreConfig: func() {
					fake.changeRule(takenRuleID, func(stored *fakeRule) { stored.Org = foreignOrgID })
				},
				Config: fake.config(seeded, fmt.Sprintf(minimalRule, "")),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(ruleAddress, plancheck.ResourceActionCreate),
					},
				},
				Check: checkFake(func() error {
					taken, _ := fake.rule(takenRuleID)
					if taken.Archived {
						return fmt.Errorf("the provider archived another organisation's rule")
					}
					return nil
				}),
			},
		},
	})
}

func TestAlertRoutingRuleTurnsTheRuleOffThroughEnableWhenCreateIgnoresEnabled(t *testing.T) {
	fake := newFakeSpike(t)
	fake.createIgnoresEnabled = true
	var seeded references

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: fake.config(seeded, fmt.Sprintf(minimalRule, "enabled = false")),
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue(ruleAddress, tfjsonpath.New("enabled"), knownvalue.Bool(false)),
			},
			Check: checkFake(func() error {
				enables := fake.requestsEndingWith("PUT", "/enable")
				if len(enables) != 1 {
					return fmt.Errorf("expected one /enable call, got %d", len(enables))
				}
				// A JSON boolean would be read as "not the string 'true'".
				if err := sameJSON("enable body", enables[0].Body, `{"enabled": "false"}`); err != nil {
					return err
				}
				stored, err := fake.onlyRule()
				if err == nil && stored.Enabled {
					return fmt.Errorf("the rule should be disabled")
				}
				return err
			}),
		}},
	})
}

func TestAlertRoutingRuleDestroySucceedsWhenArchiveFailsAfterSaving(t *testing.T) {
	fake := newFakeSpike(t)
	fake.archiveFailsAfterSaving = true
	var seeded references

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy: checkFake(func() error {
			if live := fake.liveRules(); len(live) != 0 {
				return fmt.Errorf("the rule was not archived")
			}
			if archives := fake.requestsEndingWith("DELETE", "/archive"); len(archives) != 1 {
				return fmt.Errorf("the archive must not be retried, got %d calls", len(archives))
			}
			return nil
		}),
		Steps: []resource.TestStep{{Config: fake.config(seeded, fmt.Sprintf(minimalRule, ""))}},
	})
}

func TestAlertRoutingRuleCreateIsNeverRetriedAndExplainsPossibleOrphans(t *testing.T) {
	fake := newFakeSpike(t)
	fake.createFailsAfterSaving = true
	var seeded references

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config:      fake.config(seeded, fmt.Sprintf(minimalRule, "")),
			ExpectError: acctest.ErrorText("Spike may have created the rule", "terraform import"),
		}},
	})
	if creates := fake.RequestsTo("POST", "/automation/rules/create"); len(creates) != 1 {
		t.Fatalf("create must never be retried, got %d attempts", len(creates))
	}
}

func TestAlertRoutingRuleExplainsAPlanLimitRefusal(t *testing.T) {
	fake := newFakeSpike(t)
	fake.createRefusal = map[string]any{
		"enabled":          false,
		"orgFeatureFlag":   map[string]any{"enabled": true, "limits": true, "threshold": 5},
		"getAccessMessage": "Upgrade to Business for more alert rules",
	}
	var seeded references

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config:      fake.config(seeded, fmt.Sprintf(minimalRule, "")),
			ExpectError: acctest.ErrorText("Archived rules count toward that limit", "Spike says: Upgrade to Business for more alert rules"),
		}},
	})
}

const routingConfig = `
resource "spike_alert_routing_rule" "route" {
  name = "Payments incidents belong to Payments"
  condition_groups = [{ conditions = [{ type = "incidentMessage", comparator = "startsWith", text = "[payments]" }] }]
  actions = [
    { type = "routeToOtherTeam", destination_team_id = "<payments>", destination_integration_id = "<payments_integration>" },
    { type = "priority", priority = "p1" },
  ]
}

resource "spike_alert_routing_rule" "move" {
  name = "Database alerts to the database integration"
  condition_groups = [{ conditions = [{ type = "incidentDetails", comparator = "equals", keypair = "labels.component", text = "postgres" }] }]
  actions = [
    { type = "changeIntegration", destination_integration_id = "<integration_b>" },
  ]
}
`

func TestAlertRoutingRuleRoutesToAnotherTeamAndChangesIntegration(t *testing.T) {
	fake := newFakeSpike(t)
	seeded := seedReferences(fake)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				// Spike validates changeIntegration against body.teams: this
				// only succeeds because the provider sends teams = [team_id].
				Config: fake.config(seeded, routingConfig),
				Check: checkFake(func() error {
					for _, stored := range fake.liveRules() {
						if strings.HasPrefix(*stored.Name, "Payments") &&
							!reflect.DeepEqual(stored.RoutesToTeams, []string{spiketest.PaymentsTeamID}) {
							return fmt.Errorf("routing rule should route to Payments, got %v", stored.RoutesToTeams)
						}
					}
					return nil
				}),
			},
			{ResourceName: "spike_alert_routing_rule.route", ImportState: true, ImportStateVerify: true},
			{ResourceName: "spike_alert_routing_rule.move", ImportState: true, ImportStateVerify: true},
		},
	})
}

// legacyConditionsJSON is a rule as the dashboard and older clients store
// it: alias comparators, numbers as strings, null entries, a group of only
// nulls, the old incidentDayOfWeek name, an allIncidents that overrides the
// condition before it, and bookkeeping keys. Text stored as a number is
// covered by TestAlertRoutingRuleRewritesTextStoredAsANumber.
const legacyConditionsJSON = `[
  [{"conditionType": "incidentMessage", "comparator": "contain", "text": "db down", "_uid": "c1"}, null],
  [null],
  [{"conditionType": "incidentDayOfWeek", "days": ["1", 2, "2"]}, {"conditionType": "incidentOccurrence", "occurrences": "12"}],
  [{"conditionType": "priority", "priority": "p1"}, {"conditionType": "allIncidents"}, {"conditionType": "severity", "severity": "sev1"}],
  [{"conditionType": "incidentDetails", "comparator": "greater than", "keypair": "latency", "text": "250"}]
]`

const legacyActionsJSON = `[
  {"actionType": "acknowledgeIncident", "sendAlert": true, "_uid": "a1"},
  {"actionType": "reassignIncident", "user": "<ada>", "reassignTo": "<ada>", "name": "Ada Lovelace"},
  {"actionType": "timerResolve", "time": "30", "unit": "minutes"}
]`

// legacyRuleConfig is the canonical form of the legacy rule; %s is
// acknowledgeIncident's send_alert.
const legacyRuleConfig = `
import {
  to = spike_alert_routing_rule.legacy
  id = "<legacy>"
}

resource "spike_alert_routing_rule" "legacy" {
  name = "Legacy dashboard rule"

  condition_groups = [
    { conditions = [{ type = "incidentMessage", comparator = "contains", text = "db down" }] },
    { conditions = [{ type = "allIncidents" }] },
    { conditions = [
      { type = "incidentDays", days = [1, 2] },
      { type = "incidentOccurrence", occurrences = 12 },
    ] },
    { conditions = [{ type = "severity", severity = "sev1" }] },
    { conditions = [{ type = "incidentDetails", comparator = "greaterThan", keypair = "latency", text = "250" }] },
  ]

  actions = [
    { type = "acknowledgeIncident", send_alert = %s },
    { type = "reassignIncident", user_id = "<ada>" },
    { type = "timerResolve", after = 30, unit = "minutes" },
  ]
}
`

func TestAlertRoutingRuleImportsADashboardRuleAsTheEngineReadsIt(t *testing.T) {
	fake := newFakeSpike(t)
	seeded := seedReferences(fake)
	staleIntegration := fake.addIntegration(spiketest.OrgID, spiketest.PlatformTeamID)
	emptyDescription := ""
	name := "Legacy dashboard rule"
	legacyRuleID := fake.storeRule(fakeRule{
		Name:            &name,
		Description:     &emptyDescription,
		Enabled:         true,
		AllIntegrations: true,
		Integrations:    []string{staleIntegration},
		Org:             spiketest.OrgID,
		Teams:           []string{spiketest.PlatformTeamID},
		Conditions:      json.RawMessage(legacyConditionsJSON),
		Actions:         json.RawMessage(seeded.fill(legacyActionsJSON)),
	})
	configWith := func(sendAlert string) string {
		return fake.config(seeded, strings.ReplaceAll(fmt.Sprintf(legacyRuleConfig, sendAlert), "<legacy>", legacyRuleID))
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				// The dashboard stored sendAlert as a boolean, which the engine
				// reads as false; the canonical config therefore says false and
				// imports with nothing to change.
				Config: configWith("false"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("spike_alert_routing_rule.legacy", plancheck.ResourceActionNoop),
					},
				},
				Check: checkFake(func() error {
					if updates := fake.requestsEndingWith("PUT", "/update"); len(updates) != 0 {
						return fmt.Errorf("importing must not write, got %d updates", len(updates))
					}
					return nil
				}),
			},
			{
				// Asking for alerts rewrites the action with the string "true".
				Config: configWith("true"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("spike_alert_routing_rule.legacy", plancheck.ResourceActionUpdate),
					},
				},
				Check: checkFake(func() error {
					stored, _ := fake.rule(legacyRuleID)
					var actions []map[string]any
					_ = json.Unmarshal(stored.Actions, &actions)
					if actions[0]["sendAlert"] != "true" {
						return fmt.Errorf("sendAlert should now be the string \"true\", got %#v", actions[0]["sendAlert"])
					}
					return nil
				}),
			},
		},
	})
}

func TestAlertRoutingRuleRefusesToImportRulesItCannotRepresent(t *testing.T) {
	name := "Somebody else's rule"
	validConditions := json.RawMessage(`[[{"conditionType": "allIncidents"}]]`)
	validActions := json.RawMessage(`[{"actionType": "suppressIncident"}]`)

	cases := []struct {
		name        string
		stored      fakeRule
		importID    string
		expectError string
	}{
		{
			name: "playbook action",
			stored: fakeRule{Conditions: validConditions,
				Actions: json.RawMessage(`[{"actionType": "executePlaybook", "playbook": "64c000000000000000000001"}]`)},
			expectError: `runs a playbook`,
		},
		{
			name:        "unknown condition type",
			stored:      fakeRule{Conditions: json.RawMessage(`[[{"conditionType": "incidentColour"}]]`), Actions: validActions},
			expectError: `condition type "incidentColour"`,
		},
		{
			name:        "null condition group",
			stored:      fakeRule{Conditions: json.RawMessage(`[null]`), Actions: validActions},
			expectError: `condition group 1 is not a list`,
		},
		{
			name:        "rule of another organisation",
			stored:      fakeRule{Org: foreignOrgID, Conditions: validConditions, Actions: validActions},
			expectError: `is not a rule of the "Acme" organisation`,
		},
		{
			name: "rule of a team outside the organisation",
			stored: fakeRule{Teams: []string{spiketest.ForeignTeamID}, Conditions: validConditions,
				Actions: validActions},
			expectError: `not a team of "Acme"`,
		},
		{
			name:        "archived rule",
			stored:      fakeRule{Archived: true, Conditions: validConditions, Actions: validActions},
			expectError: `Cannot import non-existent remote object`,
		},
		{
			name:        "malformed id",
			importID:    "66A1F0C2E4B0A1B2C3D4E5F6",
			expectError: `Invalid import id`,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			fake := newFakeSpike(t)
			importID := testCase.importID
			if importID == "" {
				stored := testCase.stored
				stored.Name = &name
				stored.Enabled = true
				stored.AllIntegrations = true
				if stored.Org == "" {
					stored.Org = spiketest.OrgID
				}
				if stored.Teams == nil {
					stored.Teams = []string{spiketest.PlatformTeamID}
				}
				importID = fake.storeRule(stored)
			}

			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories(testCatalog),
				Steps: []resource.TestStep{{
					Config:        fake.config(references{}, fmt.Sprintf(minimalRule, "")),
					ResourceName:  ruleAddress,
					ImportState:   true,
					ImportStateId: importID,
					ExpectError:   acctest.ErrorText(testCase.expectError),
				}},
			})
			if testCase.importID != "" && len(fake.RequestsTo("GET", "/automation/rules")) != 0 {
				t.Fatalf("a malformed id must be refused before calling Spike")
			}
		})
	}
}

func TestAlertRoutingRuleRewritesTextStoredAsANumber(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references
	name := "Slow checkout"
	ruleID := fake.storeRule(fakeRule{
		Name:            &name,
		Enabled:         true,
		AllIntegrations: true,
		Org:             spiketest.OrgID,
		Teams:           []string{spiketest.PlatformTeamID},
		// The dashboard stores numeric text as a JSON number. The engine's
		// text.trim() throws on it, so this rule never matches at all.
		Conditions: json.RawMessage(`[[{"conditionType": "incidentDetails", "comparator": "greaterThan", "keypair": "latency", "text": 250}]]`),
		Actions:    json.RawMessage(`[{"actionType": "priority", "priority": "p1"}]`),
	})
	config := fake.config(seeded, `
import {
  to = spike_alert_routing_rule.test
  id = "`+ruleID+`"
}

resource "spike_alert_routing_rule" "test" {
  name             = "Slow checkout"
  condition_groups = [{ conditions = [{ type = "incidentDetails", comparator = "greaterThan", keypair = "latency", text = "250" }] }]
  actions          = [{ type = "priority", priority = "p1" }]
}
`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			// The number reads as unset text, so the import plans an update
			// instead of hiding the broken rule behind an empty plan.
			Config: config,
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(ruleAddress, plancheck.ResourceActionUpdate),
				},
				PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
			},
			Check: checkFake(func() error {
				if updates := fake.requestsEndingWith("PUT", "/update"); len(updates) != 1 {
					return fmt.Errorf("expected one /update to rewrite the text, got %d", len(updates))
				}
				stored, _ := fake.rule(ruleID)
				return sameJSON("stored conditions", stored.Conditions,
					`[[{"conditionType": "incidentDetails", "comparator": "greaterThan", "keypair": "latency", "text": "250"}]]`)
			}),
		}},
	})
}

func TestAlertRoutingRuleRefusesARuleScopedToServicesOnly(t *testing.T) {
	fake := newFakeSpike(t)
	seeded := seedReferences(fake)
	name := "Checkout service incidents"
	ruleID := fake.storeRule(fakeRule{
		Name:    &name,
		Enabled: true,
		// The dashboard can scope a rule to services alone. The API-key path
		// turns that scope into every integration, so no configuration could
		// keep what this rule matches.
		AllIntegrations: false,
		Integrations:    []string{},
		Services:        []string{seeded.service},
		Org:             spiketest.OrgID,
		Teams:           []string{spiketest.PlatformTeamID},
		Conditions:      json.RawMessage(`[[{"conditionType": "allIncidents"}]]`),
		Actions:         json.RawMessage(`[{"actionType": "priority", "priority": "p1"}]`),
	})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config:        fake.config(seeded, fmt.Sprintf(minimalRule, "")),
			ResourceName:  ruleAddress,
			ImportState:   true,
			ImportStateId: ruleID,
			ExpectError:   acctest.ErrorText("applies to services only", "Manage this rule in the Spike dashboard"),
		}},
	})
}

func TestAlertRoutingRuleReportsARuleArchivedDuringAnUpdate(t *testing.T) {
	fake := newFakeSpike(t)
	var seeded references
	var archivedRuleID string
	const renamedRule = `
resource "spike_alert_routing_rule" "test" {
  name             = "Everything to p3"
  condition_groups = [{ conditions = [{ type = "allIncidents" }] }]
  actions          = [{ type = "priority", priority = "p3" }]
}
`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config: fake.config(seeded, fmt.Sprintf(minimalRule, "")),
				Check: checkFake(func() error {
					stored, err := fake.onlyRule()
					archivedRuleID = stored.ID
					return err
				}),
			},
			{
				// Someone archives the rule after Terraform's refresh. /update
				// updates archived rules too, so Spike saves the change and
				// answers 200; only the read-back shows the rule is gone.
				PreConfig:   func() { fake.archiveRulesBeforeUpdate(true) },
				Config:      fake.config(seeded, renamedRule),
				ExpectError: acctest.ErrorText("Alert routing rule disappeared", "may have been archived"),
			},
			{
				// The failed update kept the prior state, so the next refresh
				// finds the rule gone and Terraform creates it again.
				PreConfig: func() { fake.archiveRulesBeforeUpdate(false) },
				Config:    fake.config(seeded, renamedRule),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(ruleAddress, plancheck.ResourceActionCreate),
					},
				},
				Check: checkFake(func() error {
					archived, _ := fake.rule(archivedRuleID)
					if !archived.Archived || archived.Name == nil || *archived.Name != "Everything to p3" {
						return fmt.Errorf("Spike should have saved the update on the archived rule, got %+v", archived)
					}
					replacement, err := fake.onlyRule()
					if err != nil {
						return err
					}
					if replacement.ID == archivedRuleID {
						return fmt.Errorf("the archived rule must be replaced by a new one")
					}
					return nil
				}),
			},
		},
	})
}

func TestAlertRoutingRuleRefusesReferencesSpikeWouldAccept(t *testing.T) {
	cases := []struct {
		name        string
		hcl         func(fake *fakeSpike, seeded references) string
		expectError string
	}{
		{
			name: "integration that does not exist",
			hcl: func(fake *fakeSpike, seeded references) string {
				return `integration_ids = ["` + fake.NewID() + `"]`
			},
			expectError: `Integration not found`,
		},
		{
			name: "archived integration",
			hcl: func(fake *fakeSpike, seeded references) string {
				fake.archiveIntegration(seeded.integrationB)
				return `integration_ids = ["<integration_a>", "<integration_b>"]`
			},
			expectError: `Integration not found`,
		},
		{
			name: "integration of another organisation",
			hcl: func(fake *fakeSpike, seeded references) string {
				return `integration_ids = ["` + fake.addIntegration(foreignOrgID, spiketest.ForeignTeamID) + `"]`
			},
			expectError: `Integration not found`,
		},
		{
			name: "archived service",
			hcl: func(fake *fakeSpike, seeded references) string {
				return `integration_ids = ["<integration_a>"]
  service_ids = ["` + fake.addService(spiketest.PlatformTeamID, true) + `"]`
			},
			expectError: `Service not found`,
		},
		{
			name: "escalation policy that does not exist",
			hcl: func(fake *fakeSpike, seeded references) string {
				return `actions = [{ type = "changeEscalation", escalation_policy_id = "` + fake.NewID() + `" }]`
			},
			expectError: `Escalation policy not found`,
		},
		{
			name: "outbound webhook of another team",
			hcl: func(fake *fakeSpike, seeded references) string {
				webhook := fake.addOutboundWebhook(spiketest.OrgID, spiketest.PaymentsTeamID)
				return `actions = [{ type = "outboundWebhook", outbound_webhook_id = "` + webhook + `" }]`
			},
			expectError: `Outbound webhook not found`,
		},
		{
			name: "outbound webhook of another organisation",
			hcl: func(fake *fakeSpike, seeded references) string {
				// The webhook matches the team but belongs to another
				// organisation.
				webhook := fake.addOutboundWebhook(foreignOrgID, spiketest.PlatformTeamID)
				return `actions = [{ type = "outboundWebhook", outbound_webhook_id = "` + webhook + `" }]`
			},
			expectError: `Outbound webhook not found`,
		},
		{
			name: "removed user",
			hcl: func(fake *fakeSpike, seeded references) string {
				return `actions = [{ type = "reassignIncident", user_id = "` + spiketest.RemovedUserID + `" }]`
			},
			expectError: `Unknown user`,
		},
		{
			name: "routing to a team outside the organisation",
			hcl: func(fake *fakeSpike, seeded references) string {
				return `actions = [{ type = "routeToOtherTeam", destination_team_id = "` + spiketest.ForeignTeamID +
					`", destination_integration_id = "<payments_integration>" }]`
			},
			expectError: `Unknown team`,
		},
		{
			name: "routing to an integration of the wrong team",
			hcl: func(fake *fakeSpike, seeded references) string {
				return `actions = [{ type = "routeToOtherTeam", destination_team_id = "<payments>", destination_integration_id = "<integration_a>" }]`
			},
			expectError: `Integration belongs to another team`,
		},
		{
			name: "changing to an integration of another team",
			hcl: func(fake *fakeSpike, seeded references) string {
				return `actions = [{ type = "changeIntegration", destination_integration_id = "<payments_integration>" }]`
			},
			expectError: `Integration belongs to another team`,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			fake := newFakeSpike(t)
			seeded := seedReferences(fake)
			attributes := testCase.hcl(fake, seeded)
			if !strings.Contains(attributes, "actions") {
				attributes += "\n  actions = [{ type = \"priority\", priority = \"p2\" }]"
			}
			hcl := `
resource "spike_alert_routing_rule" "test" {
  name             = "Rule"
  condition_groups = [{ conditions = [{ type = "allIncidents" }] }]
  ` + attributes + `
}
`
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories(testCatalog),
				Steps: []resource.TestStep{{
					Config:      fake.config(seeded, hcl),
					ExpectError: acctest.ErrorText(testCase.expectError),
				}},
			})
			if creates := fake.RequestsTo("POST", "/automation/rules/create"); len(creates) != 0 {
				t.Fatalf("nothing may be written when a reference is bad, got %d creates", len(creates))
			}
		})
	}
}

func TestAlertRoutingRuleChecksReferencesBeforeUpdating(t *testing.T) {
	fake := newFakeSpike(t)
	seeded := seedReferences(fake)
	withEscalation := func(escalationID string) string {
		return fake.config(seeded, `
resource "spike_alert_routing_rule" "test" {
  name             = "Switch escalation"
  condition_groups = [{ conditions = [{ type = "severity", severity = "sev1" }] }]
  actions          = [{ type = "changeEscalation", escalation_policy_id = "`+escalationID+`" }]
}
`)
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{Config: withEscalation(seeded.escalationPolicy)},
			{
				// A typo'd escalation id is accepted by Spike and then makes
				// every matching event fail.
				Config:      withEscalation("64a0000000000000000000ff"),
				ExpectError: acctest.ErrorText("Escalation policy not found"),
			},
		},
	})
	if updates := fake.requestsEndingWith("PUT", "/update"); len(updates) != 0 {
		t.Fatalf("a bad reference must stop the update, got %d updates", len(updates))
	}
}

func TestAlertRoutingRuleRejectsInvalidConfiguration(t *testing.T) {
	const allIncidents = `condition_groups = [{ conditions = [{ type = "allIncidents" }] }]`
	const setPriority = `actions = [{ type = "priority", priority = "p2" }]`

	cases := []struct {
		name        string
		attributes  string
		expectError string
	}{
		{"name with surrounding whitespace", `name = "Rule " ` + "\n" + allIncidents + "\n" + setPriority,
			`must not be empty or start or end with whitespace`},
		{"empty description", `name = "Rule"` + "\n" + `description = ""` + "\n" + allIncidents + "\n" + setPriority,
			`at least 1`},
		{"uppercase integration id", `name = "Rule"` + "\n" + `integration_ids = ["66A1F0C2E4B0A1B2C3D4E5F6"]` + "\n" + allIncidents + "\n" + setPriority,
			`24 lowercase hexadecimal characters`},
		{"empty integration set", `name = "Rule"` + "\n" + `integration_ids = []` + "\n" + allIncidents + "\n" + setPriority,
			`at least 1`},
		{"services without integrations", `name = "Rule"` + "\n" + `service_ids = ["66a1f0c2e4b0a1b2c3d4e5f6"]` + "\n" + allIncidents + "\n" + setPriority,
			`Attribute "integration_ids" must be specified when "service_ids" is specified`},
		{"no condition groups", `name = "Rule"` + "\n" + `condition_groups = []` + "\n" + setPriority,
			`at least 1`},
		{"empty condition group", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [] }]` + "\n" + setPriority,
			`at least 1`},
		{"no actions", `name = "Rule"` + "\n" + allIncidents + "\n" + `actions = []`,
			`at least 1`},
		{"unknown condition type", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "incidentColour" }] }]` + "\n" + setPriority,
			`value must be one of`},
		{"playbook action", `name = "Rule"` + "\n" + allIncidents + "\n" + `actions = [{ type = "executePlaybook" }]`,
			`value must be one of`},
		{"missing text", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "incidentMessage", comparator = "contains" }] }]` + "\n" + setPriority,
			`incidentMessage conditions require text`},
		{"attribute of another type", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "priority", priority = "p1", text = "x" }] }]` + "\n" + setPriority,
			`text does not apply to priority conditions`},
		{"allIncidents not alone", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "priority", priority = "p1" }, { type = "allIncidents" }] }]` + "\n" + setPriority,
			`allIncidents must stand alone`},
		{"numeric comparator on incidentMessage", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "incidentMessage", comparator = "greaterThan", text = "5" }] }]` + "\n" + setPriority,
			`Comparator not supported here`},
		{"numeric comparator with words", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "incidentDetails", comparator = "lessThan", keypair = "cpu", text = "high" }] }]` + "\n" + setPriority,
			`Text must be a number`},
		{"zero occurrences", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "incidentOccurrence", occurrences = 0 }] }]` + "\n" + setPriority,
			`at least 1`},
		{"day out of range", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "incidentDays", days = [7] }] }]` + "\n" + setPriority,
			`between 0 and 6`},
		{"unknown time zone", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "incidentDays", days = [1], timezone = "Mars/Olympus" }] }]` + "\n" + setPriority,
			`Invalid time zone`},
		{"clock time without leading zero", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "incidentTiming", start = "9:00", end = "17:00" }] }]` + "\n" + setPriority,
			`HH:MM`},
		{"send_alert on a severity action", `name = "Rule"` + "\n" + allIncidents + "\n" + `actions = [{ type = "severity", severity = "sev1", send_alert = true }]`,
			`send_alert does not apply to severity actions`},
		{"uppercase user id", `name = "Rule"` + "\n" + allIncidents + "\n" + `actions = [{ type = "reassignIncident", user_id = "64A000000000000000000021" }]`,
			`24 lowercase hexadecimal characters`},
		{"timer longer than a year", `name = "Rule"` + "\n" + allIncidents + "\n" + `actions = [{ type = "timerResolve", after = 366, unit = "days" }]`,
			`Timer too long`},
		{"two routing actions", `name = "Rule"` + "\n" + allIncidents + "\n" + `actions = [
  { type = "routeToOtherTeam", destination_team_id = "<payments>", destination_integration_id = "66a1f0c2e4b0a1b2c3d4e5f6" },
  { type = "routeToOtherTeam", destination_team_id = "<payments>", destination_integration_id = "66a1f0c2e4b0a1b2c3d4e5f6" },
]`, `Only one routeToOtherTeam action allowed`},
		{"routing with other actions", `name = "Rule"` + "\n" + allIncidents + "\n" + `actions = [
  { type = "routeToOtherTeam", destination_team_id = "<payments>", destination_integration_id = "66a1f0c2e4b0a1b2c3d4e5f6" },
  { type = "suppressIncident" },
]`, `Action not allowed alongside routing`},
		{"routing with changeIntegration", `name = "Rule"` + "\n" + allIncidents + "\n" + `actions = [
  { type = "routeToOtherTeam", destination_team_id = "<payments>", destination_integration_id = "66a1f0c2e4b0a1b2c3d4e5f6" },
  { type = "changeIntegration", destination_integration_id = "66a1f0c2e4b0a1b2c3d4e5f6" },
]`, `changeIntegration cannot be combined with routing`},
		{"routing to the rule's own team", `name = "Rule"` + "\n" + allIncidents + "\n" + `actions = [
  { type = "routeToOtherTeam", destination_team_id = "<platform>", destination_integration_id = "66a1f0c2e4b0a1b2c3d4e5f6" },
]`, `Cannot route to the rule's own team`},

		// Spike trims names with JavaScript's trim, which strips more than ASCII
		// whitespace; each would come back trimmed.
		{"name ending in a no-break space", `name = "Rule\u00a0"` + "\n" + allIncidents + "\n" + setPriority,
			`must not be empty or start or end with whitespace`},
		{"name starting with a byte order mark", `name = "\ufeffRule"` + "\n" + allIncidents + "\n" + setPriority,
			`must not be empty or start or end with whitespace`},
		{"empty name", `name = ""` + "\n" + allIncidents + "\n" + setPriority,
			`must not be empty or start or end with whitespace`},
		{"uppercase team id", `team_id = "64A000000000000000000011"` + "\n" + `name = "Rule"` + "\n" + allIncidents + "\n" + setPriority,
			`24 lowercase hexadecimal characters`},
		{"empty service set", `name = "Rule"` + "\n" + `integration_ids = ["66a1f0c2e4b0a1b2c3d4e5f6"]` + "\n" + `service_ids = []` + "\n" + allIncidents + "\n" + setPriority,
			`at least 1`},
		{"uppercase service id", `name = "Rule"` + "\n" + `integration_ids = ["66a1f0c2e4b0a1b2c3d4e5f6"]` + "\n" + `service_ids = ["66A1F0C2E4B0A1B2C3D4E5F6"]` + "\n" + allIncidents + "\n" + setPriority,
			`24 lowercase hexadecimal characters`},
		{"comparator the engine does not know", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "incidentMessage", comparator = "startWith", text = "db" }] }]` + "\n" + setPriority,
			`value must be one of`},
		{"text with surrounding whitespace", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "incidentMessage", comparator = "contains", text = " checkout" }] }]` + "\n" + setPriority,
			`must not be empty or start or end with whitespace`},
		{"keypair with surrounding whitespace", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "incidentDetails", comparator = "equals", keypair = "labels.env ", text = "prod" }] }]` + "\n" + setPriority,
			`must not be empty or start or end with whitespace`},
		{"zero-minute timeframe", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "suppressedInTimeframe", occurrences = 3, timeframe_minutes = 0 }] }]` + "\n" + setPriority,
			`at least 1`},
		{"unknown condition priority", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "priority", priority = "p0" }] }]` + "\n" + setPriority,
			`value must be one of`},
		{"unknown condition severity", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "severity", severity = "critical" }] }]` + "\n" + setPriority,
			`value must be one of`},
		{"no days", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "incidentDays", days = [] }] }]` + "\n" + setPriority,
			`at least 1`},
		{"unknown action priority", `name = "Rule"` + "\n" + allIncidents + "\n" + `actions = [{ type = "priority", priority = "P1" }]`,
			`value must be one of`},
		{"unknown action severity", `name = "Rule"` + "\n" + allIncidents + "\n" + `actions = [{ type = "severity", severity = "sev4" }]`,
			`value must be one of`},
		{"zero timer", `name = "Rule"` + "\n" + allIncidents + "\n" + `actions = [{ type = "timerResolve", after = 0, unit = "hours" }]`,
			`at least 1`},
		{"unknown timer unit", `name = "Rule"` + "\n" + allIncidents + "\n" + `actions = [{ type = "timerResolve", after = 1, unit = "weeks" }]`,
			`value must be one of`},
		{"uppercase escalation id", `name = "Rule"` + "\n" + allIncidents + "\n" + `actions = [{ type = "changeEscalation", escalation_policy_id = "66A1F0C2E4B0A1B2C3D4E5F6" }]`,
			`24 lowercase hexadecimal characters`},
		{"uppercase outbound webhook id", `name = "Rule"` + "\n" + allIncidents + "\n" + `actions = [{ type = "outboundWebhook", outbound_webhook_id = "66A1F0C2E4B0A1B2C3D4E5F6" }]`,
			`24 lowercase hexadecimal characters`},
		{"uppercase destination team id", `name = "Rule"` + "\n" + allIncidents + "\n" + `actions = [
  { type = "routeToOtherTeam", destination_team_id = "64A000000000000000000012", destination_integration_id = "66a1f0c2e4b0a1b2c3d4e5f6" },
]`, `24 lowercase hexadecimal characters`},
		{"uppercase destination integration id", `name = "Rule"` + "\n" + allIncidents + "\n" + `actions = [{ type = "changeIntegration", destination_integration_id = "66A1F0C2E4B0A1B2C3D4E5F6" }]`,
			`24 lowercase hexadecimal characters`},

		// Each on-call condition needs what Spike's condition validation
		// requires, and nothing it would store and ignore.
		{"on-call count without a team", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "oncallCount", comparator = "equals", count = 0 }] }]` + "\n" + setPriority,
			`oncallCount conditions require team_id`},
		{"on-call count without a count", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "oncallCount", team_id = "<platform>", comparator = "equals" }] }]` + "\n" + setPriority,
			`oncallCount conditions require count`},
		{"negative on-call count", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "oncallCount", team_id = "<platform>", comparator = "equals", count = -1 }] }]` + "\n" + setPriority,
			`at least 0`},
		{"text comparator on an on-call count", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "oncallCount", team_id = "<platform>", comparator = "contains", count = 1 }] }]` + "\n" + setPriority,
			`Comparator not supported here`},
		{"on-call person without a state", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "oncallPerson", user_id = "<ada>" }] }]` + "\n" + setPriority,
			`oncallPerson conditions require state`},
		{"unknown on-call state", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "oncallPerson", user_id = "<ada>", state = "away" }] }]` + "\n" + setPriority,
			`value must be one of`},
		{"on-call person on a schedule without its team", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "oncallPerson", user_id = "<ada>", state = "onCall", oncall_schedule_id = "66a1f0c2e4b0a1b2c3d4e5f6" }] }]` + "\n" + setPriority,
			`Schedule and team go together`},
		{"on-call person with a team but no schedule", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "oncallPerson", user_id = "<ada>", state = "onCall", team_id = "<platform>" }] }]` + "\n" + setPriority,
			`Schedule and team go together`},
		{"break condition without a schedule", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "oncallPaused", team_id = "<platform>" }] }]` + "\n" + setPriority,
			`oncallPaused conditions require oncall_schedule_id`},
		{"override condition without a team", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "oncallOverride", oncall_schedule_id = "66a1f0c2e4b0a1b2c3d4e5f6" }] }]` + "\n" + setPriority,
			`oncallOverride conditions require team_id`},
		{"person on a break condition", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "oncallPaused", team_id = "<platform>", oncall_schedule_id = "66a1f0c2e4b0a1b2c3d4e5f6", user_id = "<ada>" }] }]` + "\n" + setPriority,
			`user_id does not apply to oncallPaused conditions`},
		{"count on an incident condition", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "priority", priority = "p1", count = 1 }] }]` + "\n" + setPriority,
			`count does not apply to priority conditions`},
		{"uppercase condition schedule id", `name = "Rule"` + "\n" + `condition_groups = [{ conditions = [{ type = "oncallPaused", team_id = "<platform>", oncall_schedule_id = "66A1F0C2E4B0A1B2C3D4E5F6" }] }]` + "\n" + setPriority,
			`24 lowercase hexadecimal characters`},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			fake := newFakeSpike(t)
			hcl := "resource \"spike_alert_routing_rule\" \"test\" {\n" + testCase.attributes + "\n}\n"
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories(testCatalog),
				Steps: []resource.TestStep{{
					Config:      fake.config(references{}, hcl),
					PlanOnly:    true,
					ExpectError: acctest.ErrorText(testCase.expectError),
				}},
			})
			if len(fake.RequestsTo("POST", "/automation/rules")) != 0 {
				t.Fatalf("an invalid configuration must never reach Spike")
			}
		})
	}
}

// The conditions that read the rota rather than the incident. A
// rule built with them in the dashboard must import, and one written here
// must store the keys Spike's engine reads.
const oncallConditionsConfig = `
resource "spike_alert_routing_rule" "test" {
  name             = "Holiday cover"
  integration_ids  = ["<integration_a>"]
  condition_groups = [
    { conditions = [{ type = "oncallPaused", team_id = "<platform>", oncall_schedule_id = "<schedule>" }] },
    { conditions = [{ type = "oncallCount", team_id = "<platform>", comparator = "equals", count = 0 }] },
    { conditions = [
      { type = "oncallPerson", user_id = "<ada>", state = "notOnCall" },
      { type = "oncallOverride", team_id = "<platform>", oncall_schedule_id = "<schedule>" },
    ] },
    { conditions = [{ type = "oncallPerson", user_id = "<ada>", state = "onCall", team_id = "<platform>", oncall_schedule_id = "<schedule>" }] },
  ]
  actions = [{ type = "changeEscalation", escalation_policy_id = "<escalation_policy>" }]
}
`

func TestAlertRoutingRuleManagesOnCallConditions(t *testing.T) {
	fake := newFakeSpike(t)
	seeded := seedReferences(fake)
	schedule := fake.addTeamSchedule(spiketest.PlatformTeamID)
	config := fake.config(seeded, strings.ReplaceAll(oncallConditionsConfig, "<schedule>", schedule))

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: checkFake(func() error {
					stored, err := fake.onlyRule()
					if err != nil {
						return err
					}
					return sameJSON("stored conditions", stored.Conditions, seeded.fill(strings.ReplaceAll(`[
						[{"conditionType": "oncallPaused", "team": "<platform>", "oncall": "<schedule>"}],
						[{"conditionType": "oncallCount", "team": "<platform>", "comparator": "equals", "count": 0}],
						[{"conditionType": "oncallPerson", "user": "<ada>", "state": "notOnCall", "scopeKind": "org"},
						 {"conditionType": "oncallOverride", "team": "<platform>", "oncall": "<schedule>"}],
						[{"conditionType": "oncallPerson", "user": "<ada>", "state": "onCall", "scopeKind": "oncall",
						  "team": "<platform>", "oncall": "<schedule>"}]
					]`, "<schedule>", schedule)))
				}),
			},
			{
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				ResourceName:      ruleAddress,
				ImportState:       true,
				ImportStateVerify: true,
			},
		},
	})
}

func TestAlertRoutingRuleImportsTheDashboardsOnCallConditions(t *testing.T) {
	fake := newFakeSpike(t)
	seeded := seedReferences(fake)
	schedule := fake.addTeamSchedule(spiketest.PlatformTeamID)
	name := "Holiday cover"
	description := ""
	// As the dashboard saves them: names beside ids, empty strings for ids a
	// row does not need, the active team carried at organisation scope, and
	// the count as the input's string.
	dashboardRuleID := fake.storeRule(fakeRule{
		Name:         &name,
		Description:  &description,
		Enabled:      true,
		Integrations: []string{seeded.integrationA},
		Org:          spiketest.OrgID,
		Teams:        []string{spiketest.PlatformTeamID},
		Conditions: json.RawMessage(seeded.fill(strings.ReplaceAll(`[
			[{"conditionType": "oncallPaused", "team": "<platform>", "teamName": "Platform",
			  "oncall": "<schedule>", "oncallName": "Primary rota"}],
			[{"conditionType": "oncallCount", "team": "<platform>", "teamName": "Platform", "oncall": "",
			  "oncallName": "", "comparator": "equals", "count": "0"}],
			[{"conditionType": "oncallPerson", "user": "<ada>", "userName": "Ada", "state": "notOnCall",
			  "scopeKind": "org", "team": "<platform>", "teamName": "Platform", "oncall": "", "oncallName": ""},
			 {"conditionType": "oncallOverride", "team": "<platform>", "oncall": "<schedule>"}],
			[{"conditionType": "oncallPerson", "user": "<ada>", "state": "onCall", "scopeKind": "oncall",
			  "team": "<platform>", "oncall": "<schedule>"}]
		]`, "<schedule>", schedule))),
		Actions: json.RawMessage(seeded.fill(`[{"actionType": "changeEscalation", "escalation": "<escalation_policy>"}]`)),
	})
	config := fake.config(seeded, strings.ReplaceAll(oncallConditionsConfig, "<schedule>", schedule)+`
import {
  to = spike_alert_routing_rule.test
  id = "`+dashboardRuleID+`"
}
`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: config,
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(ruleAddress, plancheck.ResourceActionNoop),
				},
			},
			Check: checkFake(func() error {
				if updates := fake.requestsEndingWith("PUT", "/update"); len(updates) != 0 {
					return fmt.Errorf("importing must not write, got %d updates", len(updates))
				}
				return nil
			}),
		}},
	})
}

// Spike stores any id in an on-call condition and reads an unknown schedule
// as nobody on call, so "exactly 0 on call" on a mistyped schedule would
// match every incident. The provider refuses such ids before writing.
func TestAlertRoutingRuleRefusesOnCallReferencesSpikeWouldAccept(t *testing.T) {
	cases := []struct {
		name        string
		condition   func(fake *fakeSpike) string
		expectError string
	}{
		{
			name: "team outside the organisation",
			condition: func(fake *fakeSpike) string {
				return `{ type = "oncallCount", team_id = "` + spiketest.ForeignTeamID + `", comparator = "equals", count = 0 }`
			},
			expectError: `Unknown team`,
		},
		{
			name: "removed user",
			condition: func(fake *fakeSpike) string {
				return `{ type = "oncallPerson", user_id = "` + spiketest.RemovedUserID + `", state = "onCall" }`
			},
			expectError: `Unknown user`,
		},
		{
			name: "schedule that does not exist",
			condition: func(fake *fakeSpike) string {
				return `{ type = "oncallPaused", team_id = "<platform>", oncall_schedule_id = "` + fake.NewID() + `" }`
			},
			expectError: `On-call schedule not found`,
		},
		{
			name: "archived schedule",
			condition: func(fake *fakeSpike) string {
				schedule := fake.addTeamSchedule(spiketest.PlatformTeamID)
				fake.archiveSchedule(schedule)
				return `{ type = "oncallOverride", team_id = "<platform>", oncall_schedule_id = "` + schedule + `" }`
			},
			expectError: `On-call schedule not found`,
		},
		{
			name: "schedule of another team",
			condition: func(fake *fakeSpike) string {
				schedule := fake.addTeamSchedule(spiketest.PaymentsTeamID)
				return `{ type = "oncallCount", team_id = "<platform>", oncall_schedule_id = "` + schedule +
					`", comparator = "greaterThanOrEqual", count = 1 }`
			},
			expectError: `Schedule belongs to another team`,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			fake := newFakeSpike(t)
			seeded := seedReferences(fake)
			hcl := `
resource "spike_alert_routing_rule" "test" {
  name             = "Rule"
  condition_groups = [{ conditions = [` + testCase.condition(fake) + `] }]
  actions          = [{ type = "priority", priority = "p2" }]
}
`
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories(testCatalog),
				Steps: []resource.TestStep{{
					Config:      fake.config(seeded, hcl),
					ExpectError: acctest.ErrorText(testCase.expectError),
				}},
			})
			if creates := fake.RequestsTo("POST", "/automation/rules/create"); len(creates) != 0 {
				t.Fatalf("nothing may be written when a reference is bad, got %d creates", len(creates))
			}
		})
	}
}
