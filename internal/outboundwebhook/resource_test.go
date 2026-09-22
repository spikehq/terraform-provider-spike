package outboundwebhook

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-testing/compare"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/directory"
	"github.com/spikehq/terraform-provider-spike/internal/provider"
	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

var testCatalog = provider.Catalog{
	Resources:   []func() fwresource.Resource{NewResource},
	DataSources: []func() datasource.DataSource{NewDataSource},
}

const webhookAddress = "spike_outbound_webhook.test"

// webhookConfig is the fake's provider block (default team Platform) plus
// spike_outbound_webhook.test with the given body.
func webhookConfig(fake *fakeWebhookAPI, body string) string {
	return acctest.FakeProviderBlock(fake.server) + `
resource "spike_outbound_webhook" "test" {
` + body + `
}
`
}

// errorText matches a phrase in Terraform's output, which wraps long
// diagnostics at spaces.
func errorText(phrase string) *regexp.Regexp {
	words := strings.Fields(phrase)
	for index, word := range words {
		words[index] = regexp.QuoteMeta(word)
	}
	return regexp.MustCompile(`(?s)` + strings.Join(words, `\s+`))
}

func expectState(attribute string, value knownvalue.Check) statecheck.StateCheck {
	return statecheck.ExpectKnownValue(webhookAddress, tfjsonpath.New(attribute), value)
}

func expectAction(action plancheck.ResourceActionType) resource.ConfigPlanChecks {
	return resource.ConfigPlanChecks{
		PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(webhookAddress, action)},
	}
}

// expectLastBody checks the JSON body of the most recent request with this
// method whose path starts with pathPrefix.
func expectLastBody(fake *fakeWebhookAPI, method, pathPrefix, want string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		requests := fake.server.RequestsTo(method, pathPrefix)
		if len(requests) == 0 {
			return fmt.Errorf("no %s %s request was sent", method, pathPrefix)
		}
		got := string(bytes.TrimSpace(requests[len(requests)-1].Body))
		if got != want {
			return fmt.Errorf("%s %s body\n got: %s\nwant: %s", method, pathPrefix, got, want)
		}
		return nil
	}
}

// expectStored checks one field of the webhook in state as Spike stores it.
func expectStored(t *testing.T, fake *fakeWebhookAPI, field string, want string) resource.TestCheckFunc {
	return func(state *terraform.State) error {
		webhookID := state.RootModule().Resources[webhookAddress].Primary.ID
		stored, present := fake.stored(t, webhookID)[field]
		got := "<absent>"
		if present {
			got = encode(t, stored)
		}
		if got != want {
			return fmt.Errorf("stored %s = %s, want %s", field, got, want)
		}
		return nil
	}
}

// expectEveryRequestInTeam checks that every call for a webhook carried the
// team it belongs to: Spike only finds a webhook through one of its teams.
func expectEveryRequestInTeam(t *testing.T, fake *fakeWebhookAPI, teamID string) {
	t.Helper()
	for _, method := range []string{"POST", "GET", "PUT", "DELETE"} {
		for _, request := range fake.server.RequestsTo(method, webhooksPath) {
			if request.TeamID != teamID {
				t.Errorf("%s %s was sent with x-team-id %q, want %q", request.Method, request.Path, request.TeamID, teamID)
			}
		}
	}
}

func TestOutboundWebhookLifecycle(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	sameWebhook := statecheck.CompareValue(compare.ValuesSame())

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             fake.checkEveryWebhookArchived,
		Steps: []resource.TestStep{
			{
				Config: webhookConfig(fake, `
  name        = "Pager bridge"
  description = "Forwards incidents to the legacy pager"
  url         = "https://hooks.example.com/spike"
  method      = "POST"
  headers = {
    Authorization = "Bearer s3cret"
    X-Source      = "spike"
  }
`),
				ConfigStateChecks: []statecheck.StateCheck{
					sameWebhook.AddStateValue(webhookAddress, tfjsonpath.New("id")),
					expectState("id", knownvalue.StringRegexp(regexp.MustCompile(`^[0-9a-f]{24}$`))),
					expectState("team_id", knownvalue.StringExact(spiketest.PlatformTeamID)),
					expectState("method", knownvalue.StringExact("POST")),
					expectState("content_type", knownvalue.StringExact("json")),
					expectState("created_at", knownvalue.NotNull()),
					expectState("headers", knownvalue.MapExact(map[string]knownvalue.Check{
						"Authorization": knownvalue.StringExact("Bearer s3cret"),
						"X-Source":      knownvalue.StringExact("spike"),
					})),
					statecheck.ExpectSensitiveValue(webhookAddress, tfjsonpath.New("headers")),
					// Webhook URLs often carry a token in the path.
					statecheck.ExpectSensitiveValue(webhookAddress, tfjsonpath.New("url")),
				},
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				// The create body carries only the allow-listed keys.
				Check: expectLastBody(fake, "POST", webhooksPath+"/create",
					`{"name":"Pager bridge","desc":"Forwards incidents to the legacy pager",`+
						`"url":"https://hooks.example.com/spike","method":"POST","type":"json",`+
						`"metadata":{"headers":{"Authorization":"Bearer s3cret","X-Source":"spike"}},`+
						`"teams":["`+spiketest.PlatformTeamID+`"]}`),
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
					return spiketest.PlatformTeamID + "/" + state.RootModule().Resources[webhookAddress].Primary.ID, nil
				},
			},
			{
				Config: webhookConfig(fake, `
  name        = "Pager bridge v2"
  description = "Forwards incidents to the new pager"
  url         = "https://hooks.example.com/spike/v2"
  method      = "POST"
  headers = {
    Authorization = "Bearer rotated"
  }
`),
				ConfigPlanChecks: expectAction(plancheck.ResourceActionUpdate),
				ConfigStateChecks: []statecheck.StateCheck{
					sameWebhook.AddStateValue(webhookAddress, tfjsonpath.New("id")),
					expectState("name", knownvalue.StringExact("Pager bridge v2")),
					expectState("headers", knownvalue.MapExact(map[string]knownvalue.Check{
						"Authorization": knownvalue.StringExact("Bearer rotated"),
					})),
				},
				Check: expectStored(t, fake, "metadata", `{"headers":{"Authorization":"Bearer rotated"}}`),
			},
			{
				// Removing every optional attribute clears it in Spike. Update is a
				// partial merge that ignores null desc, so the provider must send
				// desc "" and an empty header map; the next read then returns ""
				// and no metadata at all, which must not show as a change.
				Config: webhookConfig(fake, `
  name = "Pager bridge v2"
  url  = "https://hooks.example.com/spike/v2"
`),
				ConfigPlanChecks: expectAction(plancheck.ResourceActionUpdate),
				ConfigStateChecks: []statecheck.StateCheck{
					sameWebhook.AddStateValue(webhookAddress, tfjsonpath.New("id")),
					expectState("description", knownvalue.Null()),
					expectState("headers", knownvalue.Null()),
					expectState("method", knownvalue.StringExact("GET")),
					expectState("content_type", knownvalue.StringExact("json")),
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					expectLastBody(fake, "PUT", webhooksPath+"/",
						`{"name":"Pager bridge v2","desc":"","url":"https://hooks.example.com/spike/v2",`+
							`"method":"GET","metadata":{"headers":{}}}`),
					expectStored(t, fake, "desc", `""`),
					expectStored(t, fake, "metadata", `{"headers":{}}`),
				),
			},
		},
	})

	expectEveryRequestInTeam(t, fake, spiketest.PlatformTeamID)
}

func TestOutboundWebhookContentTypeChangeReplacesTheWebhook(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	eachStepNewWebhook := statecheck.CompareValue(compare.ValuesDiffer())
	body := `
  name = "Form relay"
  url  = "https://hooks.example.com/form"
`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             fake.checkEveryWebhookArchived,
		Steps: []resource.TestStep{
			{
				Config: webhookConfig(fake, body),
				ConfigStateChecks: []statecheck.StateCheck{
					eachStepNewWebhook.AddStateValue(webhookAddress, tfjsonpath.New("id")),
				},
			},
			{
				// Update ignores type, so a change must replace the webhook.
				Config:           webhookConfig(fake, body+`  content_type = "url-encoded"`),
				ConfigPlanChecks: expectAction(plancheck.ResourceActionDestroyBeforeCreate),
				ConfigStateChecks: []statecheck.StateCheck{
					eachStepNewWebhook.AddStateValue(webhookAddress, tfjsonpath.New("id")),
					expectState("content_type", knownvalue.StringExact("url-encoded")),
				},
				Check: expectStored(t, fake, "type", `"url-encoded"`),
			},
			{
				// Clearing it returns to the default, which is also a replacement.
				Config:           webhookConfig(fake, body),
				ConfigPlanChecks: expectAction(plancheck.ResourceActionDestroyBeforeCreate),
				ConfigStateChecks: []statecheck.StateCheck{
					eachStepNewWebhook.AddStateValue(webhookAddress, tfjsonpath.New("id")),
					expectState("content_type", knownvalue.StringExact("json")),
				},
			},
		},
	})

	if count := len(fake.webhookIDs()); count != 3 {
		t.Errorf("Spike holds %d webhooks, want 3 (two replaced and archived, one destroyed and archived)", count)
	}
}

func TestOutboundWebhookTeamChangeReplacesTheWebhook(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	body := `
  name = "Payments relay"
  url  = "https://hooks.example.com/payments"
`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             fake.checkEveryWebhookArchived,
		Steps: []resource.TestStep{
			{
				Config:            webhookConfig(fake, body),
				ConfigStateChecks: []statecheck.StateCheck{expectState("team_id", knownvalue.StringExact(spiketest.PlatformTeamID))},
			},
			{
				Config:            webhookConfig(fake, body+`  team_id = "`+spiketest.PaymentsTeamID+`"`),
				ConfigPlanChecks:  expectAction(plancheck.ResourceActionDestroyBeforeCreate),
				ConfigStateChecks: []statecheck.StateCheck{expectState("team_id", knownvalue.StringExact(spiketest.PaymentsTeamID))},
				Check: expectLastBody(fake, "POST", webhooksPath+"/create",
					`{"name":"Payments relay","url":"https://hooks.example.com/payments","method":"GET",`+
						`"type":"json","teams":["`+spiketest.PaymentsTeamID+`"]}`),
			},
			{
				// Removing team_id keeps the webhook where it is.
				Config:           webhookConfig(fake, body),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
			},
		},
	})
}

func TestOutboundWebhookKeepsItsTeamWhenTheProviderDefaultChanges(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	resourceBlock := `
resource "spike_outbound_webhook" "test" {
  name = "Relay"
  url  = "https://hooks.example.com/relay"
}
`
	paymentsProvider := acctest.FakeProviderBlockWithTeam(fake.server, spiketest.PaymentsTeamID)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             fake.checkEveryWebhookArchived,
		Steps: []resource.TestStep{
			{Config: acctest.FakeProviderBlock(fake.server) + resourceBlock},
			{
				Config:            paymentsProvider + resourceBlock,
				ConfigPlanChecks:  resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
				ConfigStateChecks: []statecheck.StateCheck{expectState("team_id", knownvalue.StringExact(spiketest.PlatformTeamID))},
			},
		},
	})
}

func TestOutboundWebhookRefusesATeamOfAnotherOrganisation(t *testing.T) {
	fake := newFakeWebhookAPI(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: webhookConfig(fake, `
  team_id = "`+spiketest.ForeignTeamID+`"
  name    = "Relay"
  url     = "https://hooks.example.com/relay"
`),
			ExpectError: errorText("Unknown team"),
		}},
	})

	if creates := fake.server.RequestsTo("POST", webhooksPath); len(creates) != 0 {
		t.Errorf("a webhook was created in a foreign team: %d create requests", len(creates))
	}
}

func TestOutboundWebhookArchivedOutsideTerraformIsCreatedAgain(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	eachStepNewWebhook := statecheck.CompareValue(compare.ValuesDiffer())
	config := webhookConfig(fake, `
  name = "Relay"
  url  = "https://hooks.example.com/relay"
`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             fake.checkEveryWebhookArchived,
		Steps: []resource.TestStep{
			{
				Config:            config,
				ConfigStateChecks: []statecheck.StateCheck{eachStepNewWebhook.AddStateValue(webhookAddress, tfjsonpath.New("id"))},
			},
			{
				PreConfig: func() {
					for _, webhookID := range fake.webhookIDs() {
						fake.archiveInDashboard(webhookID)
					}
				},
				Config:            config,
				ConfigPlanChecks:  expectAction(plancheck.ResourceActionCreate),
				ConfigStateChecks: []statecheck.StateCheck{eachStepNewWebhook.AddStateValue(webhookAddress, tfjsonpath.New("id"))},
			},
		},
	})
}

func TestOutboundWebhookValidation(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	valid := `
  name = "Relay"
  url  = "https://hooks.example.com/relay"
`
	invalid := []struct {
		body      string
		wantError string
	}{
		{body: `name = " Relay"` + "\n" + `url = "https://hooks.example.com"`, wantError: "must not be empty or start or end with whitespace"},
		{body: valid + `description = ""`, wantError: "string length must be at least 1"},
		{body: `name = "Relay"` + "\n" + `url = "ftp://files.example.com/drop"`, wantError: "does not start with http:// or https://"},
		{body: `name = "Relay"` + "\n" + `url = "hooks.example.com/relay"`, wantError: "does not start with http:// or https://"},
		{body: `name = "Relay"` + "\n" + `url = "https:///relay"`, wantError: "it has no host"},
		{body: `name = "Relay"` + "\n" + `url = "https://hooks.example.com/a b"`, wantError: "it contains whitespace"},
		{body: valid + `method = "get"`, wantError: `value must be one of`},
		{body: valid + `method = "PUT"`, wantError: `value must be one of`},
		{body: valid + `content_type = "xml"`, wantError: `value must be one of`},
		{body: valid + `headers = {}`, wantError: "map must contain at least 1 elements"},
		{body: valid + `headers = { "content-type" = "text/plain" }`, wantError: "Content-Type cannot be set as a header"},
		{body: valid + `headers = { "X Bad" = "value" }`, wantError: "must be a valid HTTP header name"},
		{body: valid + `headers = { "X-Line" = "first\nsecond" }`, wantError: "must be a valid HTTP header value"},
		// A null value, typically from a variable that defaults to null, would be
		// sent as "" and read back as "": an inconsistent result after apply.
		{body: valid + `headers = { X-Token = null }`, wantError: `Header "X-Token" is null`},
		{body: valid + `headers = { X-Token = "a", x-token = "b" }`, wantError: `Headers "X-Token" and "x-token" differ only in letter case`},
		{body: valid + `team_id = "plat"`, wantError: "must be a Spike id"},
	}

	var steps []resource.TestStep
	for _, test := range invalid {
		steps = append(steps, resource.TestStep{
			Config:      webhookConfig(fake, test.body),
			PlanOnly:    true,
			ExpectError: errorText(test.wantError),
		})
	}
	resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: acctest.Factories(testCatalog), Steps: steps})

	if len(fake.server.RequestsTo("POST", webhooksPath)) != 0 {
		t.Errorf("an invalid configuration reached Spike")
	}
}

// A header value that is unknown while planning and turns out null is caught
// when Terraform validates the final configuration during apply, before the
// webhook is created. Otherwise it would be stored as "" and read back as "":
// an inconsistent result that taints the webhook and replaces it on every apply.
func TestOutboundWebhookRefusesAHeaderThatTurnsOutNullAtApply(t *testing.T) {
	fake := newFakeWebhookAPI(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(fake.server) + `
resource "terraform_data" "token" {
  input = null
}

resource "spike_outbound_webhook" "test" {
  name    = "Relay"
  url     = "https://hooks.example.com/relay"
  headers = { X-Token = terraform_data.token.output }
}
`,
			ExpectError: errorText(`Header "X-Token" is null`),
		}},
	})

	if count := len(fake.webhookIDs()); count != 0 {
		t.Errorf("Spike holds %d webhooks, want none", count)
	}
}

func TestOutboundWebhookImportRejectsBadIDs(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	config := webhookConfig(fake, `
  name = "Relay"
  url  = "https://hooks.example.com/relay"
`)
	importing := func(importID, wantError string) resource.TestStep {
		return resource.TestStep{
			Config:        config,
			ResourceName:  webhookAddress,
			ImportState:   true,
			ImportStateId: importID,
			ExpectError:   errorText(wantError),
		}
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			importing("not-an-id", `"not-an-id" is not a webhook id`),
			importing("plat/650000000000000000000001", `"plat" is not a team id`),
			importing(spiketest.ForeignTeamID+"/650000000000000000000001", "Unknown team"),
			importing(spiketest.PlatformTeamID+"/650000000000000000000999", "Cannot import non-existent remote object"),
		},
	})
}

func TestOutboundWebhookImportsALegacyWebhookWithoutChanges(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	// An older dashboard stored the method in lowercase and no type, and
	// another API client stored header values that are not strings.
	legacyID := fake.seed(map[string]any{
		"name":     "Legacy relay",
		"url":      "https://legacy.example.com/hook",
		"method":   "post",
		"metadata": map[string]any{"headers": map[string]any{"X-Retry": 3, "X-Verbose": true}},
		"teams":    []any{spiketest.PlatformTeamID},
		"archive":  false,
	})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             fake.checkEveryWebhookArchived,
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(fake.server) + fmt.Sprintf(`
import {
  to = spike_outbound_webhook.test
  id = %q
}

resource "spike_outbound_webhook" "test" {
  name   = "Legacy relay"
  url    = "https://legacy.example.com/hook"
  method = "POST"
  headers = {
    X-Retry   = "3"
    X-Verbose = "true"
  }
}
`, legacyID),
			ConfigPlanChecks: expectAction(plancheck.ResourceActionNoop),
			ConfigStateChecks: []statecheck.StateCheck{
				expectState("id", knownvalue.StringExact(legacyID)),
				expectState("method", knownvalue.StringExact("POST")),
				expectState("content_type", knownvalue.StringExact("json")),
				expectState("description", knownvalue.Null()),
			},
		}},
	})
}

func TestOutboundWebhookCreateOnAPlanWithoutWebhooks(t *testing.T) {
	tests := []struct {
		name      string
		arrange   func(fake *fakeWebhookAPI)
		wantError string
	}{
		{
			name:      "starter plan",
			arrange:   (*fakeWebhookAPI).moveToStarterPlan,
			wantError: "Spike refused to create the webhook: " + upgradeMessage,
		},
		{
			// The top-level message tells a blocked Business org to upgrade; the
			// nested reason is the true one.
			name:      "blocked organisation",
			arrange:   (*fakeWebhookAPI).blockOrganisation,
			wantError: "Spike refused to create the webhook: Org is blocked or inactive",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := newFakeWebhookAPI(t)
			test.arrange(fake)

			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories(testCatalog),
				Steps: []resource.TestStep{{
					Config: webhookConfig(fake, `
  name = "Relay"
  url  = "https://hooks.example.com/relay"
`),
					ExpectError: errorText(test.wantError),
				}},
			})
		})
	}
}

func TestOutboundWebhookCreateFailingAfterSaveNamesTheWebhookToImport(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	fake.failNext(createFailsAfterSave)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: webhookConfig(fake, `
  name = "Relay"
  url  = "https://hooks.example.com/relay"
`),
			ExpectError: regexp.MustCompile(`(?s)Spike\s+saved\s+the\s+webhook\s+before\s+this\s+request\s+failed.*` +
				`terraform\s+import\s+<resource\s+address>\s+` + spiketest.PlatformTeamID + `/65[0-9a-f]{22}`),
		}},
	})

	if creates := fake.server.RequestsTo("POST", webhooksPath+"/create"); len(creates) != 1 {
		t.Errorf("sent %d create requests, want exactly 1: a create is never retried", len(creates))
	}
}

func TestOutboundWebhookWhoseTeamWasDeletedIsForgottenRatherThanFailingEveryPlan(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	webhook := `
  name = "Payments relay"
  url  = "https://hooks.example.com/payments"
`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             fake.checkEveryWebhookArchived,
		Steps: []resource.TestStep{
			{Config: webhookConfig(fake, webhook+`  team_id = "`+spiketest.PaymentsTeamID+`"`)},
			{
				// Reading through the deleted team fails, so the refresh forgets
				// the webhook instead; the only error is the configuration still
				// naming a team that no longer exists.
				PreConfig:   func() { fake.deleteTeamInDashboard(spiketest.PaymentsTeamID) },
				Config:      webhookConfig(fake, webhook+`  team_id = "`+spiketest.PaymentsTeamID+`"`),
				ExpectError: errorText("Unknown team"),
			},
			{
				Config:            webhookConfig(fake, webhook),
				ConfigPlanChecks:  expectAction(plancheck.ResourceActionCreate),
				ConfigStateChecks: []statecheck.StateCheck{expectState("team_id", knownvalue.StringExact(spiketest.PlatformTeamID))},
			},
		},
	})
}

func TestOutboundWebhookSharedWithAnotherTeamOutlivesTheDeletionOfItsTeam(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	// A webhook can belong to more than one team, so another client can make a
	// webhook that two teams share.
	sharedID := fake.seed(map[string]any{
		"name": "Shared relay", "url": "https://hooks.example.com/shared", "method": "GET", "type": "json",
		"teams": []any{spiketest.PaymentsTeamID, spiketest.PlatformTeamID},
	})
	sameWebhook := statecheck.CompareValue(compare.ValuesSame())
	var requestsThroughPaymentsBeforeItsDeletion int
	webhook := `
resource "spike_outbound_webhook" "test" {
  name = "Shared relay"
  url  = "https://hooks.example.com/shared"
`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             fake.checkEveryWebhookArchived,
		Steps: []resource.TestStep{
			{
				Config: acctest.FakeProviderBlock(fake.server) + fmt.Sprintf(`
import {
  to = spike_outbound_webhook.test
  id = "%s/%s"
}
`, spiketest.PaymentsTeamID, sharedID) + webhook + `  team_id = "` + spiketest.PaymentsTeamID + `"
}
`,
				ConfigPlanChecks: expectAction(plancheck.ResourceActionNoop),
				ConfigStateChecks: []statecheck.StateCheck{
					sameWebhook.AddStateValue(webhookAddress, tfjsonpath.New("id")),
					expectState("team_id", knownvalue.StringExact(spiketest.PaymentsTeamID)),
				},
			},
			{
				// Deleting Payments only detaches it from the shared webhook, which
				// stays live in Platform. Forgetting it would leave it firing with
				// nothing managing it, and create a duplicate.
				PreConfig: func() {
					requestsThroughPaymentsBeforeItsDeletion = requestsThroughTeam(fake, spiketest.PaymentsTeamID)
					fake.deleteTeamInDashboard(spiketest.PaymentsTeamID)
				},
				Config:           acctest.FakeProviderBlock(fake.server) + webhook + "}\n",
				ConfigPlanChecks: expectAction(plancheck.ResourceActionNoop),
				ConfigStateChecks: []statecheck.StateCheck{
					sameWebhook.AddStateValue(webhookAddress, tfjsonpath.New("id")),
					expectState("team_id", knownvalue.StringExact(spiketest.PlatformTeamID)),
				},
			},
		},
	})

	if count := len(fake.webhookIDs()); count != 1 {
		t.Errorf("Spike holds %d webhooks, want only the shared one", count)
	}
	if sent := requestsThroughTeam(fake, spiketest.PaymentsTeamID) - requestsThroughPaymentsBeforeItsDeletion; sent != 0 {
		t.Errorf("%d requests were sent through the deleted team, want none", sent)
	}
}

// requestsThroughTeam counts the webhook requests sent with this x-team-id.
func requestsThroughTeam(fake *fakeWebhookAPI, teamID string) int {
	count := 0
	for _, request := range fake.server.Requests() {
		if strings.HasPrefix(request.Path, webhooksPath) && request.TeamID == teamID {
			count++
		}
	}
	return count
}

func TestOutboundWebhookIsKeptWhenTheAPIKeyBelongsToAnotherOrganisation(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	sameWebhook := statecheck.CompareValue(compare.ValuesSame())
	resourceBlock := `
resource "spike_outbound_webhook" "test" {
  name = "Relay"
  url  = "https://hooks.example.com/relay"
}
`
	globexProvider := fmt.Sprintf(`
provider "spike" {
  api_key  = %q
  base_url = %q
  team_id  = %q
}
`, spiketest.APIKey, fake.anotherOrganisationURL(t), otherOrganisationTeamID)
	var webhookRequestsBeforeTheSwap int

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             fake.checkEveryWebhookArchived,
		Steps: []resource.TestStep{
			{
				Config:            acctest.FakeProviderBlock(fake.server) + resourceBlock,
				ConfigStateChecks: []statecheck.StateCheck{sameWebhook.AddStateValue(webhookAddress, tfjsonpath.New("id"))},
			},
			{
				// The API key now belongs to Globex, whose directory has never
				// heard of Acme's Platform team, just as if Platform had been
				// deleted. Forgetting the webhook would leave it firing in Acme
				// with nothing managing it and create a duplicate in Globex, so
				// the provider must refuse to act on a webhook recorded in
				// another organisation.
				PreConfig:   func() { webhookRequestsBeforeTheSwap = fake.webhookRequestCount() },
				Config:      globexProvider + resourceBlock,
				ExpectError: errorText("Outbound webhook belongs to another organisation"),
			},
			{
				PreConfig: func() {
					if sent := fake.webhookRequestCount() - webhookRequestsBeforeTheSwap; sent != 0 {
						t.Errorf("%d webhook requests were sent with another organisation's API key, want none", sent)
					}
				},
				// Back on Acme's key, the webhook is still in state, unchanged.
				Config:            acctest.FakeProviderBlock(fake.server) + resourceBlock,
				ConfigPlanChecks:  resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
				ConfigStateChecks: []statecheck.StateCheck{sameWebhook.AddStateValue(webhookAddress, tfjsonpath.New("id"))},
			},
		},
	})
}

func TestOutboundWebhookImportsAWebhookWhoseHeadersAreNotAMap(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	// Spike's metadata is schema-less, so another client stored the headers as
	// [[name, value]] pairs rather than an object.
	pairsID := fake.seed(map[string]any{
		"name": "Pairs relay", "url": "https://pairs.example.com/hook", "method": "POST", "type": "json",
		"metadata": map[string]any{"headers": []any{[]any{"Authorization", "Bearer s3cret"}}},
		"teams":    []any{spiketest.PlatformTeamID},
	})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             fake.checkEveryWebhookArchived,
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(fake.server) + fmt.Sprintf(`
import {
  to = spike_outbound_webhook.test
  id = %q
}

resource "spike_outbound_webhook" "test" {
  name    = "Pairs relay"
  url     = "https://pairs.example.com/hook"
  method  = "POST"
  headers = { Authorization = "Bearer s3cret" }
}
`, pairsID),
			// The unrecognised headers read as null, so the import plans an
			// update that rewrites them as a map.
			ConfigPlanChecks: expectAction(plancheck.ResourceActionUpdate),
			ConfigStateChecks: []statecheck.StateCheck{
				expectState("id", knownvalue.StringExact(pairsID)),
				expectState("headers", knownvalue.MapExact(map[string]knownvalue.Check{
					"Authorization": knownvalue.StringExact("Bearer s3cret"),
				})),
			},
			Check: expectStored(t, fake, "metadata", `{"headers":{"Authorization":"Bearer s3cret"}}`),
		}},
	})
}

func TestOutboundWebhookUpdateOfAWebhookThatVanished(t *testing.T) {
	fake := newFakeWebhookAPI(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             fake.checkEveryWebhookArchived,
		Steps: []resource.TestStep{
			{Config: webhookConfig(fake, `
  name = "Relay"
  url  = "https://hooks.example.com/relay"
`)},
			{
				// The webhook vanished between refresh and update; the provider
				// reports it no longer exists.
				PreConfig: func() { fake.failNext(updateFindsNothing) },
				Config: webhookConfig(fake, `
  name = "Relay renamed"
  url  = "https://hooks.example.com/relay"
`),
				ExpectError: errorText("Outbound webhook no longer exists"),
			},
		},
	})
}

func TestOutboundWebhookDestroyConfirmsAnArchiveThatFailedAfterSaving(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	config := webhookConfig(fake, `
  name = "Relay"
  url  = "https://hooks.example.com/relay"
`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             fake.checkEveryWebhookArchived,
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() { fake.failNext(archiveFailsAfterSave) },
				Config:    config,
				Destroy:   true,
			},
		},
	})
}

func TestOutboundWebhookDestroyReportsAnArchiveThatDidNotHappen(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	config := webhookConfig(fake, `
  name = "Relay"
  url  = "https://hooks.example.com/relay"
`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             fake.checkEveryWebhookArchived,
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig:   func() { fake.failNext(archiveFailsBeforeSave) },
				Config:      config,
				Destroy:     true,
				ExpectError: errorText("Could not archive the outbound webhook"),
			},
		},
	})
}

// memoryPrivateState is an in-memory stand-in for the framework's private
// state, whose own type is internal to the framework.
type memoryPrivateState map[string][]byte

func (state memoryPrivateState) GetKey(_ context.Context, key string) ([]byte, diag.Diagnostics) {
	return state[key], nil
}

func (state memoryPrivateState) SetKey(_ context.Context, key string, value []byte) diag.Diagnostics {
	state[key] = value
	return nil
}

// Update and Delete use the same check as Read before they contact Spike. They
// only meet another organisation's key when Terraform skips the refresh
// (-refresh=false), which the test harness cannot do, so the check is tested
// here directly.
func TestOrganisationRecord(t *testing.T) {
	acme := directory.Organization{ID: spiketest.OrgID, Name: spiketest.OrgName}
	globex := directory.Organization{ID: otherOrganisationID, Name: otherOrganisationName}
	resourceFor := func(organisation directory.Organization) *webhookResource {
		return &webhookResource{provider: &providerdata.Data{Directory: directory.NewForTesting(organisation, nil, nil)}}
	}
	ctx := context.Background()

	recorded := memoryPrivateState{}
	if diagnostics := resourceFor(acme).recordOrganisation(ctx, recorded); diagnostics.HasError() {
		t.Fatalf("recordOrganisation: %v", diagnostics)
	}
	if got, want := string(recorded[organisationKey]), `{"id":"`+spiketest.OrgID+`","name":"Acme"}`; got != want {
		t.Errorf("recorded %s, want %s", got, want)
	}

	tests := []struct {
		name        string
		private     memoryPrivateState
		keyOf       directory.Organization
		wantAllowed bool
		wantError   string
	}{
		{name: "the same organisation", private: recorded, keyOf: acme, wantAllowed: true},
		{
			name: "another organisation's key", private: recorded, keyOf: globex,
			wantError: `Terraform manages webhook ` + testWebhookID + ` in organisation "Acme"`,
		},
		{name: "nothing recorded yet", private: memoryPrivateState{}, keyOf: globex, wantAllowed: true},
		{name: "an unreadable record", private: memoryPrivateState{organisationKey: []byte(`"acme"`)}, keyOf: globex, wantAllowed: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var diagnostics diag.Diagnostics

			allowed := resourceFor(test.keyOf).isRecordedInThisOrganisation(ctx, test.private, testWebhookID, &diagnostics)

			if allowed != test.wantAllowed {
				t.Errorf("allowed = %v, want %v", allowed, test.wantAllowed)
			}
			if test.wantError == "" {
				if diagnostics.HasError() {
					t.Errorf("unexpected diagnostics: %v", diagnostics)
				}
				return
			}
			if diagnostics.ErrorsCount() != 1 || !strings.Contains(diagnostics.Errors()[0].Detail(), test.wantError) {
				t.Errorf("diagnostics = %v, want one error containing %q", diagnostics, test.wantError)
			}
		})
	}
}
