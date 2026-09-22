package integration

import (
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	frameworkresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-testing/compare"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/provider"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// testCatalog serves only this package.
var testCatalog = provider.Catalog{
	Resources:   []func() frameworkresource.Resource{NewResource},
	DataSources: []func() datasource.DataSource{NewDataSource, NewTypesDataSource},
}

const alertsAddress = "spike_integration.alerts"

// placeholders keeps the HCL in these tests readable.
var placeholders = strings.NewReplacer(
	"{checkout}", checkoutServiceID,
	"{billing}", billingServiceID,
	"{foreign_service}", foreignServiceID,
	"{primary}", primaryPolicyID,
	"{secondary}", secondaryPolicyID,
	"{platform_team}", spiketest.PlatformTeamID,
	"{payments_team}", spiketest.PaymentsTeamID,
	"{foreign_team}", spiketest.ForeignTeamID,
)

// testConfig is the fake provider block plus body, with placeholders filled.
func testConfig(fake *fakeSpike, body string) string {
	return acctest.FakeProviderBlock(fake.Server) + placeholders.Replace(body)
}

// alertsBlock renders spike_integration.alerts: the three required arguments
// plus arguments, each given as raw HCL (an argument set to "" is left out).
func alertsBlock(arguments map[string]string) string {
	merged := map[string]string{
		"slug":                 `"webhook"`,
		"service_id":           `"{checkout}"`,
		"escalation_policy_id": `"{primary}"`,
	}
	maps.Copy(merged, arguments)

	var block strings.Builder
	block.WriteString("resource \"spike_integration\" \"alerts\" {\n")
	for _, name := range slices.Sorted(maps.Keys(merged)) {
		if merged[name] != "" {
			fmt.Fprintf(&block, "  %s = %s\n", name, merged[name])
		}
	}
	block.WriteString("}\n")
	return block.String()
}

// fullyConfigured sets every optional argument.
var fullyConfigured = map[string]string{
	"slug":                         `"datadog"`,
	"name":                         `"Checkout alerts"`,
	"description":                  `"Datadog monitors for checkout"`,
	"ack_timeout_minutes":          `30`,
	"repeat_escalation":            `true`,
	"disable_incident_suppression": `true`,
	"auto_resolve":                 `{ after = 6, unit = "hours" }`,
	"enabled":                      `false`,
}

func with(base map[string]string, overrides map[string]string) map[string]string {
	merged := maps.Clone(base)
	maps.Copy(merged, overrides)
	return merged
}

// checkAllArchived is the CheckDestroy of every test: destroy archives, so
// nothing the fake holds may still be active.
func checkAllArchived(fake *fakeSpike) resource.TestCheckFunc {
	return func(*terraform.State) error {
		for _, integration := range fake.all() {
			if !integration.Archived {
				return fmt.Errorf("integration %s is still active after destroy", integration.ID)
			}
		}
		return nil
	}
}

// capture copies a state attribute into target, for later steps to use.
func capture(address, attribute string, target *string) resource.TestCheckFunc {
	return func(state *terraform.State) error {
		resourceState, found := state.RootModule().Resources[address]
		if !found {
			return fmt.Errorf("%s is not in state", address)
		}
		*target = resourceState.Primary.Attributes[attribute]
		return nil
	}
}

// checkFake runs an assertion against the fake as a step check.
func checkFake(assertion func() error) resource.TestCheckFunc {
	return func(*terraform.State) error { return assertion() }
}

func expectBodies(got []map[string]any, want ...map[string]any) error {
	if len(got) != len(want) {
		return fmt.Errorf("got %d request bodies %v, want %d %v", len(got), got, len(want), want)
	}
	for index := range want {
		if !reflect.DeepEqual(got[index], want[index]) {
			return fmt.Errorf("request body %d = %v, want %v", index, got[index], want[index])
		}
	}
	return nil
}

func TestIntegrationLifecycle(t *testing.T) {
	fake := newFakeSpike(t)
	var integrationID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{
			{
				Config: testConfig(fake, alertsBlock(fullyConfigured)),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("id"),
						knownvalue.StringRegexp(regexp.MustCompile(`^[0-9a-f]{24}$`))),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("team_id"),
						knownvalue.StringExact(spiketest.PlatformTeamID)),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("type_name"),
						knownvalue.StringExact("Datadog")),
					// The API says https://hooks.spike.sh/...; the provider builds the URL
					// from its own hooks_url.
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("webhook_url"),
						knownvalue.StringRegexp(regexp.MustCompile(`^https://hooks\.spike\.test/[0-9a-f]{20}/push-events$`))),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("email_address"), knownvalue.Null()),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("ack_timeout_minutes"), knownvalue.Int64Exact(30)),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("auto_resolve"),
						knownvalue.ObjectExact(map[string]knownvalue.Check{
							"after": knownvalue.Int64Exact(6),
							"unit":  knownvalue.StringExact("hours"),
						})),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("disable_incident_suppression"), knownvalue.Bool(true)),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("enabled"), knownvalue.Bool(false)),
					statecheck.ExpectSensitiveValue(alertsAddress, tfjsonpath.New("token")),
					statecheck.ExpectSensitiveValue(alertsAddress, tfjsonpath.New("webhook_url")),
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					capture(alertsAddress, "id", &integrationID),
					checkFake(func() error {
						// The team travels in the body; create ignores suppression and
						// enabled, so they come as follow-up calls.
						creates := fake.bodiesSentTo(t, "POST", "/integrations/create")
						if len(creates) != 1 || !reflect.DeepEqual(creates[0]["teams"], []any{spiketest.PlatformTeamID}) {
							return fmt.Errorf("create bodies = %v, want one with teams [%s]", creates, spiketest.PlatformTeamID)
						}
						if _, sent := creates[0]["disableIncidentSuppression"]; sent {
							return fmt.Errorf("create must not carry disableIncidentSuppression: %v", creates[0])
						}
						if err := expectBodies(fake.bodiesSentTo(t, "PUT", "/update"),
							map[string]any{"disableIncidentSuppression": true}); err != nil {
							return err
						}
						return expectBodies(fake.bodiesSentTo(t, "PUT", "/integrations/disable"),
							map[string]any{"integrationId": integrationID})
					}),
				),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				ResourceName:      alertsAddress,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				// The dashboard shows the token, not the id, so import accepts it
				// and resolves it to the id.
				ResourceName: alertsAddress,
				ImportState:  true,
				ImportStateIdFunc: func(state *terraform.State) (string, error) {
					return state.RootModule().Resources[alertsAddress].Primary.Attributes["token"], nil
				},
				ImportStateVerify: true,
			},
			{
				Config: testConfig(fake, alertsBlock(with(fullyConfigured, map[string]string{
					"name":                `"Checkout pages"`,
					"ack_timeout_minutes": `45`,
					"auto_resolve":        `{ after = 2, unit = "days" }`,
					"repeat_escalation":   `false`,
					"enabled":             `true`,
				}))),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(alertsAddress, plancheck.ResourceActionUpdate)},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("name"), knownvalue.StringExact("Checkout pages")),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("enabled"), knownvalue.Bool(true)),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("ack_timeout_minutes"), knownvalue.Int64Exact(45)),
				},
				Check: checkFake(func() error {
					updates := fake.bodiesSentTo(t, "PUT", "/update")
					// Only what changed: the unchanged service and policy are not resent.
					if err := expectBodies(updates[1:], map[string]any{
						"customName":       "Checkout pages",
						"ackTimeout":       float64(45),
						"repeatEscalation": false,
						"timerResolve":     map[string]any{"enabled": true, "time": float64(2), "unit": "days"},
					}); err != nil {
						return err
					}
					if toggles := len(fake.RequestsTo("PUT", "/integrations/disable")); toggles != 2 {
						return fmt.Errorf("the enabled toggle was called %d times, want 2", toggles)
					}
					return nil
				}),
			},
		},
	})
}

func TestIntegrationSlugChangeKeepsTheToken(t *testing.T) {
	fake := newFakeSpike(t)
	sameToken := statecheck.CompareValue(compare.ValuesSame())

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{
			{
				Config: testConfig(fake, alertsBlock(nil)),
				ConfigStateChecks: []statecheck.StateCheck{
					sameToken.AddStateValue(alertsAddress, tfjsonpath.New("token")),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("type_name"), knownvalue.StringExact("Webhook")),
				},
			},
			{
				Config: testConfig(fake, alertsBlock(map[string]string{"slug": `"email"`})),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(alertsAddress, plancheck.ResourceActionUpdate),
						plancheck.ExpectUnknownValue(alertsAddress, tfjsonpath.New("type_name")),
						plancheck.ExpectUnknownValue(alertsAddress, tfjsonpath.New("email_address")),
					},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					sameToken.AddStateValue(alertsAddress, tfjsonpath.New("token")),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("type_name"), knownvalue.StringExact("Email")),
					// hooks.spike.test is not a spike.sh host, so this is a development stack.
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("email_address"),
						knownvalue.StringRegexp(regexp.MustCompile(`^[0-9a-f]{20}@email-hooks-dev\.spike\.sh$`))),
				},
				Check: checkFake(func() error {
					return expectBodies(fake.bodiesSentTo(t, "PUT", "/update"), map[string]any{"slug": "email"})
				}),
			},
		},
	})
}

func TestIntegrationChangingTeamReplacesIt(t *testing.T) {
	fake := newFakeSpike(t)
	newToken := statecheck.CompareValue(compare.ValuesDiffer())

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{
			{
				Config: testConfig(fake, alertsBlock(nil)),
				ConfigStateChecks: []statecheck.StateCheck{
					newToken.AddStateValue(alertsAddress, tfjsonpath.New("token")),
				},
			},
			{
				Config: testConfig(fake, alertsBlock(map[string]string{"team_id": `"{payments_team}"`})),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(alertsAddress, plancheck.ResourceActionDestroyBeforeCreate),
					},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					newToken.AddStateValue(alertsAddress, tfjsonpath.New("token")),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("team_id"),
						knownvalue.StringExact(spiketest.PaymentsTeamID)),
				},
				Check: checkFake(func() error {
					integrations := fake.all()
					if len(integrations) != 2 || !integrations[0].Archived || integrations[1].Archived {
						return fmt.Errorf("want the Platform integration archived and a new active one, got %+v", integrations)
					}
					if !reflect.DeepEqual(integrations[1].Teams, []string{spiketest.PaymentsTeamID}) {
						return fmt.Errorf("the replacement is in teams %v", integrations[1].Teams)
					}
					return nil
				}),
			},
		},
	})
}

func TestIntegrationClearingEveryOptionalAttribute(t *testing.T) {
	fake := newFakeSpike(t)
	var integrationID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{
			{
				Config: testConfig(fake, alertsBlock(fullyConfigured)),
				Check:  capture(alertsAddress, "id", &integrationID),
			},
			{
				Config: testConfig(fake, alertsBlock(map[string]string{"slug": `"datadog"`})),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(alertsAddress, plancheck.ResourceActionUpdate)},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("ack_timeout_minutes"), knownvalue.Null()),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("auto_resolve"), knownvalue.Null()),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("repeat_escalation"), knownvalue.Bool(false)),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("disable_incident_suppression"), knownvalue.Bool(false)),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("enabled"), knownvalue.Bool(true)),
					// Spike cannot clear these, so the plan keeps them instead of
					// promising a change the API would ignore.
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("name"), knownvalue.StringExact("Checkout alerts")),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("description"),
						knownvalue.StringExact("Datadog monitors for checkout")),
				},
				Check: checkFake(func() error {
					updates := fake.bodiesSentTo(t, "PUT", "/update")
					if err := expectBodies(updates[1:], map[string]any{
						"ackTimeout":                 nil,
						"timerResolve":               map[string]any{"enabled": false},
						"repeatEscalation":           false,
						"disableIncidentSuppression": false,
					}); err != nil {
						return err
					}
					stored := fake.stored(t, integrationID)
					if stored.AckTimeout != nil || !reflect.DeepEqual(stored.TimerResolve, map[string]any{"enabled": false}) {
						return fmt.Errorf("stored ack timeout %v and timer %v, want both cleared", stored.AckTimeout, stored.TimerResolve)
					}
					return nil
				}),
			},
		},
	})
}

func TestIntegrationArchivedOutsideTerraformIsRecreated(t *testing.T) {
	fake := newFakeSpike(t)
	var integrationID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{
			{
				Config: testConfig(fake, alertsBlock(nil)),
				Check:  capture(alertsAddress, "id", &integrationID),
			},
			{
				PreConfig: func() { fake.archiveOutOfBand(integrationID) },
				Config:    testConfig(fake, alertsBlock(nil)),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(alertsAddress, plancheck.ResourceActionCreate)},
				},
			},
		},
	})
}

func TestIntegrationDisabledOutsideTerraformIsEnabledAgain(t *testing.T) {
	fake := newFakeSpike(t)
	var integrationID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{
			{
				Config: testConfig(fake, alertsBlock(nil)),
				Check: resource.ComposeAggregateTestCheckFunc(
					capture(alertsAddress, "id", &integrationID),
					checkFake(func() error {
						// A new integration is already enabled: no toggle.
						if toggles := len(fake.RequestsTo("PUT", "/integrations/disable")); toggles != 0 {
							return fmt.Errorf("the enabled toggle was called %d times, want 0", toggles)
						}
						return nil
					}),
				),
			},
			{
				PreConfig: func() { fake.setDisabledOutOfBand(integrationID, true) },
				Config:    testConfig(fake, alertsBlock(nil)),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(alertsAddress, plancheck.ResourceActionUpdate)},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("enabled"), knownvalue.Bool(true)),
				},
				Check: checkFake(func() error {
					if toggles := len(fake.RequestsTo("PUT", "/integrations/disable")); toggles != 1 {
						return fmt.Errorf("the enabled toggle was called %d times, want 1", toggles)
					}
					if len(fake.bodiesSentTo(t, "PUT", "/update")) != 0 {
						return fmt.Errorf("only enabled changed, so no update should have been sent")
					}
					return nil
				}),
			},
		},
	})
}

func TestIntegrationRejectsInvalidConfiguration(t *testing.T) {
	fake := newFakeSpike(t)

	rejected := []struct {
		arguments map[string]string
		error     string
	}{
		{map[string]string{"service_id": `"checkout"`}, `must be a Spike id`},
		{map[string]string{"escalation_policy_id": `"66E000000000000000000001"`}, `must be a Spike id`},
		{map[string]string{"team_id": `"plat"`}, `must be a Spike id`},
		{map[string]string{"slug": `"all"`}, `value must be none of`},
		{map[string]string{"slug": `"spike-uptime"`}, `value must be none of`},
		{map[string]string{"slug": `"Webhook"`}, `must be an integration type slug`},
		{map[string]string{"ack_timeout_minutes": `0`}, `must be between 1 and 10000`},
		{map[string]string{"ack_timeout_minutes": `10001`}, `must be between 1 and 10000`},
		{map[string]string{"auto_resolve": `{ after = 2, unit = "weeks" }`}, `value must be one of`},
		{map[string]string{"auto_resolve": `{ after = 0, unit = "hours" }`}, `must be at least 1`},
		{map[string]string{"auto_resolve": `{ after = 366, unit = "days" }`}, `auto_resolve of 366 days is longer than\s+a\s+year`},
		{map[string]string{"auto_resolve": `{ after = 525601, unit = "minutes" }`}, `Use at most 525600\s+minutes`},
		{map[string]string{"name": `" Checkout"`}, `must not be empty or start or end with whitespace`},
		{map[string]string{"description": `""`}, `string length must be at least 1`},
	}

	var steps []resource.TestStep
	for _, rejection := range rejected {
		steps = append(steps, resource.TestStep{
			Config:      testConfig(fake, alertsBlock(rejection.arguments)),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(rejection.error),
		})
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps:                    steps,
	})
	if created := fake.RequestsTo("POST", "/integrations/create"); len(created) != 0 {
		t.Errorf("nothing should reach the API, but %d creates did", len(created))
	}
}

func TestIntegrationSlugMustBeInTheCatalog(t *testing.T) {
	fake := newFakeSpike(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				// "influxdata" is the catalog entry's own slug, but create only
				// accepts its key, "influx".
				Config:      testConfig(fake, alertsBlock(map[string]string{"slug": `"influxdata"`})),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`use slug = "influx"`),
			},
			{
				Config:      testConfig(fake, alertsBlock(map[string]string{"slug": `"nagios"`})),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`"nagios" is not an integration type`),
			},
		},
	})
}

func TestIntegrationRefusesAForeignTeam(t *testing.T) {
	fake := newFakeSpike(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			// The provider must refuse a team that is not this organisation's.
			Config:      testConfig(fake, alertsBlock(map[string]string{"team_id": `"{foreign_team}"`})),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`(?s)Unknown team.*is not a team of the "Acme" organisation`),
		}},
	})
}

func TestIntegrationSurfacesAPIValidationErrors(t *testing.T) {
	fake := newFakeSpike(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config:      testConfig(fake, alertsBlock(map[string]string{"service_id": `"{foreign_service}"`})),
			ExpectError: regexp.MustCompile(`HTTP 400 Bad Request: Service not found or not\s+accessible`),
		}},
	})
}

func TestIntegrationRenameDoesNotResendAnArchivedService(t *testing.T) {
	fake := newFakeSpike(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{
			{
				Config: testConfig(fake, alertsBlock(map[string]string{"name": `"Before"`})),
			},
			{
				// /update re-validates any service it is sent; resending this one
				// would fail with "Service not found or not accessible".
				PreConfig: func() { fake.archiveService(checkoutServiceID) },
				Config:    testConfig(fake, alertsBlock(map[string]string{"name": `"After"`})),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("name"), knownvalue.StringExact("After")),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("service_id"), knownvalue.StringExact(checkoutServiceID)),
				},
				Check: checkFake(func() error {
					return expectBodies(fake.bodiesSentTo(t, "PUT", "/update"), map[string]any{"customName": "After"})
				}),
			},
		},
	})
}

func TestIntegrationRenameDoesNotResendAnArchivedEscalationPolicy(t *testing.T) {
	fake := newFakeSpike(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{
			{
				Config: testConfig(fake, alertsBlock(map[string]string{"name": `"Before"`})),
			},
			{
				// /update re-validates any escalation policy it is sent; resending
				// this one would fail with "Escalation policy not found or not
				// accessible".
				PreConfig: func() { fake.archiveEscalationPolicy(primaryPolicyID) },
				Config:    testConfig(fake, alertsBlock(map[string]string{"name": `"After"`})),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("name"), knownvalue.StringExact("After")),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("escalation_policy_id"),
						knownvalue.StringExact(primaryPolicyID)),
				},
				Check: checkFake(func() error {
					return expectBodies(fake.bodiesSentTo(t, "PUT", "/update"), map[string]any{"customName": "After"})
				}),
			},
		},
	})
}

func TestIntegrationUpdateSavedBeforeAServerErrorCountsAsApplied(t *testing.T) {
	fake := newFakeSpike(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{
			{
				Config: testConfig(fake, alertsBlock(map[string]string{"name": `"Before"`})),
			},
			{
				PreConfig: func() { fake.withLock(func() { fake.failNextUpdateAfterSaving = true }) },
				Config:    testConfig(fake, alertsBlock(map[string]string{"name": `"After"`})),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("name"), knownvalue.StringExact("After")),
				},
			},
		},
	})
}

func TestIntegrationUpdateThatWasNotSavedIsReported(t *testing.T) {
	fake := newFakeSpike(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{
			{
				Config: testConfig(fake, alertsBlock(map[string]string{"name": `"Before"`})),
			},
			{
				PreConfig:   func() { fake.withLock(func() { fake.failNextUpdateBeforeSaving = true }) },
				Config:      testConfig(fake, alertsBlock(map[string]string{"name": `"After"`})),
				ExpectError: regexp.MustCompile(`Could not update the integration`),
			},
			{
				// The failed apply left the old name in state, so the next apply
				// retries the rename.
				Config: testConfig(fake, alertsBlock(map[string]string{"name": `"After"`})),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(alertsAddress, plancheck.ResourceActionUpdate)},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("name"), knownvalue.StringExact("After")),
				},
			},
		},
	})
}

func TestIntegrationCreateThatFailsAfterSavingExplainsImport(t *testing.T) {
	fake := newFakeSpike(t)
	fake.withLock(func() { fake.failNextCreateAfterSaving = true })

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config:      testConfig(fake, alertsBlock(nil)),
			ExpectError: regexp.MustCompile(`(?s)may have been created anyway.*terraform import`),
		}},
	})

	// Never retried: one orphan, not two.
	if integrations := fake.all(); len(integrations) != 1 {
		t.Errorf("the fake holds %d integrations, want exactly the one orphan", len(integrations))
	}
}

func TestIntegrationCreateWhoseFollowUpFailsIsTrackedAndReplaced(t *testing.T) {
	fake := newFakeSpike(t)
	suppressing := alertsBlock(map[string]string{"disable_incident_suppression": `true`})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{
			{
				// Create ignores disableIncidentSuppression, and the follow-up
				// update that applies it fails without saving.
				PreConfig:   func() { fake.withLock(func() { fake.failNextUpdateBeforeSaving = true }) },
				Config:      testConfig(fake, suppressing),
				ExpectError: regexp.MustCompile(`(?s)Could not update the integration.*created but is not fully\s+configured`),
			},
			{
				// Terraform tracked the half-configured integration as tainted, so
				// the next apply replaces it rather than orphaning it.
				Config: testConfig(fake, suppressing),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(alertsAddress, plancheck.ResourceActionDestroyBeforeCreate),
					},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("disable_incident_suppression"), knownvalue.Bool(true)),
				},
				Check: checkFake(func() error {
					integrations := fake.all()
					if len(integrations) != 2 || !integrations[0].Archived || integrations[1].Archived {
						return fmt.Errorf("want the half-configured integration archived and one active replacement, got %+v",
							integrations)
					}
					if !isTrue(integrations[1].DisableIncidentSuppression) {
						return fmt.Errorf("the replacement does not have incident suppression disabled")
					}
					return nil
				}),
			},
		},
	})
}

func TestIntegrationArchiveThatCrashesAfterSavingCountsAsDestroyed(t *testing.T) {
	fake := newFakeSpike(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{
			{
				Config: testConfig(fake, alertsBlock(nil)),
			},
			{
				// With its escalation policy gone, archive saves and then fails.
				PreConfig: func() { fake.deleteEscalationPolicy(primaryPolicyID) },
				Config:    testConfig(fake, alertsBlock(nil)),
				Destroy:   true,
			},
		},
	})
}

func TestIntegrationArchiveFailureNeverShowsTheToken(t *testing.T) {
	fake := newFakeSpike(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{
			{
				Config: testConfig(fake, alertsBlock(nil)),
			},
			{
				PreConfig:   func() { fake.withLock(func() { fake.failNextArchiveBeforeSaving = true }) },
				Config:      testConfig(fake, alertsBlock(nil)),
				Destroy:     true,
				ExpectError: regexp.MustCompile(`DELETE /integrations/\{token\}/archive: HTTP 500`),
			},
		},
	})
}

func TestIntegrationArchiveThatGetsNoAnswerNeverShowsTheToken(t *testing.T) {
	fake := newFakeSpike(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{
			{
				Config: testConfig(fake, alertsBlock(nil)),
			},
			{
				// net/http describes a request that got no answer by its full URL,
				// token included. The message must go straight from "could not
				// reach the Spike API:" to the cause.
				PreConfig: func() { fake.withLock(func() { fake.hangUpOnNextArchive = true }) },
				Config:    testConfig(fake, alertsBlock(nil)),
				Destroy:   true,
				ExpectError: regexp.MustCompile(`(?s)Could not archive the integration.*` +
					`DELETE /integrations/\{token\}/archive: could\s+not\s+reach\s+the\s+Spike\s+API:\s+(EOF|read\s+tcp)`),
			},
		},
	})
}

func TestIntegrationImportsALegacyIntegration(t *testing.T) {
	fake := newFakeSpike(t)
	// Created before teams, suppression, repeat escalation, the disabled flag
	// and auto-resolve existed, and never saved since: GET returns none of them.
	legacyID, _ := fake.seed(fakeIntegration{
		Slug:       "webhook",
		TypeName:   "Webhook",
		CustomName: pointerTo("Legacy"),
		Service:    pointerTo(checkoutServiceID),
		Escalation: pointerTo(primaryPolicyID),
	})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{{
			Config: testConfig(fake, `
import {
  to = spike_integration.alerts
  id = "`+legacyID+`"
}
`+alertsBlock(map[string]string{"name": `"Legacy"`})),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(alertsAddress, plancheck.ResourceActionNoop)},
			},
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("id"), knownvalue.StringExact(legacyID)),
				statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("team_id"), knownvalue.Null()),
				statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("enabled"), knownvalue.Bool(true)),
				statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("repeat_escalation"), knownvalue.Bool(false)),
				statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("disable_incident_suppression"), knownvalue.Bool(false)),
				statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("auto_resolve"), knownvalue.Null()),
			},
		}},
	})
}

func TestIntegrationClearsAutoResolveThatIsSwitchedOffButStillActive(t *testing.T) {
	fake := newFakeSpike(t)
	// The dashboard can leave a time behind with enabled:false; the incident
	// engine still auto-resolves with it.
	integrationID, _ := fake.seed(fakeIntegration{
		Slug:         "webhook",
		TypeName:     "Webhook",
		Teams:        []string{spiketest.PlatformTeamID},
		Service:      pointerTo(checkoutServiceID),
		Escalation:   pointerTo(primaryPolicyID),
		TimerResolve: map[string]any{"enabled": false, "time": float64(3), "unit": "hours"},
	})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{{
			Config: testConfig(fake, `
import {
  to = spike_integration.alerts
  id = "`+integrationID+`"
}
`+alertsBlock(nil)),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(alertsAddress, plancheck.ResourceActionUpdate)},
			},
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("auto_resolve"), knownvalue.Null()),
			},
			Check: checkFake(func() error {
				stored := fake.stored(t, integrationID)
				if !reflect.DeepEqual(stored.TimerResolve, map[string]any{"enabled": false}) {
					return fmt.Errorf("stored timerResolve = %v, want exactly {enabled: false}", stored.TimerResolve)
				}
				return nil
			}),
		}},
	})
}

func TestIntegrationSwitchesOnAnAutoResolveTheDashboardShowsAsOff(t *testing.T) {
	fake := newFakeSpike(t)
	// The incident engine resolves after 3 hours; the dashboard says off.
	integrationID, _ := fake.seed(fakeIntegration{
		Slug:         "webhook",
		TypeName:     "Webhook",
		Teams:        []string{spiketest.PlatformTeamID},
		Service:      pointerTo(checkoutServiceID),
		Escalation:   pointerTo(primaryPolicyID),
		TimerResolve: map[string]any{"enabled": false, "time": float64(3), "unit": "hours"},
	})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{{
			// The configuration wants what the engine already does, so only the
			// read that shows 0 makes Terraform save it in a form the dashboard
			// agrees with.
			Config: testConfig(fake, `
import {
  to = spike_integration.alerts
  id = "`+integrationID+`"
}
`+alertsBlock(map[string]string{"auto_resolve": `{ after = 3, unit = "hours" }`})),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply:             []plancheck.PlanCheck{plancheck.ExpectResourceAction(alertsAddress, plancheck.ResourceActionUpdate)},
				PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
			},
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("auto_resolve"),
					knownvalue.ObjectExact(map[string]knownvalue.Check{
						"after": knownvalue.Int64Exact(3),
						"unit":  knownvalue.StringExact("hours"),
					})),
			},
			Check: checkFake(func() error {
				stored := fake.stored(t, integrationID)
				want := map[string]any{"enabled": true, "time": float64(3), "unit": "hours"}
				if !reflect.DeepEqual(stored.TimerResolve, want) {
					return fmt.Errorf("stored timerResolve = %v, want %v", stored.TimerResolve, want)
				}
				return nil
			}),
		}},
	})
}

func TestIntegrationRewritesFractionalValuesThatRoundToTheConfiguration(t *testing.T) {
	fake := newFakeSpike(t)
	// 2.5 minutes and 1.5 days round to the configured 3 minutes and 2 days.
	integrationID, _ := fake.seed(fakeIntegration{
		Slug:         "webhook",
		TypeName:     "Webhook",
		Teams:        []string{spiketest.PlatformTeamID},
		Service:      pointerTo(checkoutServiceID),
		Escalation:   pointerTo(primaryPolicyID),
		AckTimeout:   pointerTo(2.5),
		TimerResolve: map[string]any{"enabled": true, "time": 1.5, "unit": "days"},
	})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{{
			Config: testConfig(fake, `
import {
  to = spike_integration.alerts
  id = "`+integrationID+`"
}
`+alertsBlock(map[string]string{
				"ack_timeout_minutes": `3`,
				"auto_resolve":        `{ after = 2, unit = "days" }`,
			})),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply:             []plancheck.PlanCheck{plancheck.ExpectResourceAction(alertsAddress, plancheck.ResourceActionUpdate)},
				PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
			},
			Check: checkFake(func() error {
				stored := fake.stored(t, integrationID)
				if stored.AckTimeout == nil || *stored.AckTimeout != 3 {
					return fmt.Errorf("stored ackTimeout = %v, want 3", stored.AckTimeout)
				}
				want := map[string]any{"enabled": true, "time": float64(2), "unit": "days"}
				if !reflect.DeepEqual(stored.TimerResolve, want) {
					return fmt.Errorf("stored timerResolve = %v, want %v", stored.TimerResolve, want)
				}
				return nil
			}),
		}},
	})
}

func TestIntegrationArchivedDuringAnUpdateIsReportedAndRecreated(t *testing.T) {
	fake := newFakeSpike(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{
			{
				Config: testConfig(fake, alertsBlock(map[string]string{"name": `"Before"`})),
			},
			{
				PreConfig:   func() { fake.withLock(func() { fake.archiveBeforeNextUpdate = true }) },
				Config:      testConfig(fake, alertsBlock(map[string]string{"name": `"After"`})),
				ExpectError: regexp.MustCompile(`Integration no longer exists`),
			},
			{
				Config: testConfig(fake, alertsBlock(map[string]string{"name": `"After"`})),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(alertsAddress, plancheck.ResourceActionCreate)},
				},
			},
		},
	})
}

func TestIntegrationToggleIsConfirmedAndNeverRepeated(t *testing.T) {
	fake := newFakeSpike(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             checkAllArchived(fake),
		Steps: []resource.TestStep{
			{
				// Someone else flips the switch at the same moment, so the toggle
				// changes nothing. A second toggle could as easily undo their change,
				// so the provider reports it instead of guessing.
				PreConfig:   func() { fake.withLock(func() { fake.concurrentToggleOnNext = true }) },
				Config:      testConfig(fake, alertsBlock(map[string]string{"enabled": `false`})),
				ExpectError: regexp.MustCompile(`(?s)the integration is still\s+enabled`),
			},
		},
	})

	if toggles := len(fake.RequestsTo("PUT", "/integrations/disable")); toggles != 1 {
		t.Errorf("the enabled toggle was called %d times, want exactly 1", toggles)
	}
}
