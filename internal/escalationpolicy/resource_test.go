package escalationpolicy

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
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
	"github.com/spikehq/terraform-provider-spike/internal/provider"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

var testCatalog = provider.Catalog{
	Resources:   []func() frameworkresource.Resource{NewResource},
	DataSources: []func() datasource.DataSource{NewDataSource},
}

const policyAddress = "spike_escalation_policy.primary"

// policyConfig wraps a resource body in the fake provider block.
func policyConfig(server *spiketest.Server, body string) string {
	return acctest.FakeProviderBlock(server) + `
resource "spike_escalation_policy" "primary" {
` + body + `
}
`
}

// singleStepBody is the smallest valid policy: one SMS to Ben.
const singleStepBody = `
  name  = "Checkout primary"
  steps = [{ targets = [{ via = "sms", user_id = "` + spiketest.BenUserID + `" }] }]
`

// everyTargetBody uses every via and attribute. slackTarget is the second
// target of the first step.
func everyTargetBody(scheduleID, slackTarget string) string {
	return fmt.Sprintf(`
  name          = "Checkout primary"
  description   = "Pages the checkout on-call"
  delay_minutes = 2

  steps = [
    {
      escalate_after_minutes = 5
      targets = [
        { via = "push-notification", user_id = %[1]q },
        %[6]s,
      ]
    },
    {
      escalate_after_minutes = 0
      targets = [
        { via = "phone", oncall_schedule_id = %[2]q },
        { via = "msteams", webhook_url = %[3]q, channel_name = "Checkout Teams" },
      ]
    },
    {
      targets = [
        { via = "discord", webhook_url = %[4]q, channel_name = "#incidents" },
        { via = "msteams", channel_id = "19:abc@thread.tacv2" },
        { via = "telegram", user_id = %[5]q },
      ]
    },
  ]
`, spiketest.AdaUserID, scheduleID, teamsWebhook, discordWebhook, spiketest.BenUserID, slackTarget)
}

// Slack targets for everyTargetBody: one with every optional attribute, and
// the same channel with all of them cleared.
const (
	labelledSlackTarget = `{ via = "slack", channel_id = "C0123ABCD", channel_name = "#checkout-alerts", mention = "here", mention_name = "@here" }`
	bareSlackTarget     = `{ via = "slack", channel_id = "C0123ABCD" }`
)

func stepPath(stepIndex int) tfjsonpath.Path {
	return tfjsonpath.New("steps").AtSliceIndex(stepIndex)
}

func targetPath(stepIndex, targetIndex int) tfjsonpath.Path {
	return stepPath(stepIndex).AtMapKey("targets").AtSliceIndex(targetIndex)
}

// policyIDIn returns the policy id Terraform recorded.
func policyIDIn(state *terraform.State, address string) (string, error) {
	resourceState, found := state.RootModule().Resources[address]
	if !found {
		return "", fmt.Errorf("%s is not in state", address)
	}
	return resourceState.Primary.ID, nil
}

// decodedBodies decodes the JSON bodies of recorded requests.
func decodedBodies(t *testing.T, requests []spiketest.RecordedRequest) []map[string]any {
	t.Helper()
	var bodies []map[string]any
	for _, request := range requests {
		var body map[string]any
		if err := json.Unmarshal(request.Body, &body); err != nil {
			t.Fatalf("decoding %s %s body: %v", request.Method, request.Path, err)
		}
		bodies = append(bodies, body)
	}
	return bodies
}

// lastUpdateBody decodes the body of the most recent update request.
func lastUpdateBody(t *testing.T, server *spiketest.Server) (map[string]any, error) {
	t.Helper()
	updates := decodedBodies(t, server.RequestsTo("PUT", "/escalations/"))
	if len(updates) == 0 {
		return nil, fmt.Errorf("no update was sent")
	}
	return updates[len(updates)-1], nil
}

// archiveRequests returns the archive requests the fake received.
func archiveRequests(server *spiketest.Server) []spiketest.RecordedRequest {
	var archives []spiketest.RecordedRequest
	for _, request := range server.RequestsTo("POST", "/escalations/") {
		if strings.HasSuffix(request.Path, "/archive") {
			archives = append(archives, request)
		}
	}
	return archives
}

// words turns a phrase into a pattern that tolerates Terraform wrapping the
// diagnostic across lines.
func words(phrase string) string {
	return strings.Join(strings.Fields(regexp.QuoteMeta(phrase)), `\s+`)
}

// everyPolicyArchived is the CheckDestroy of the fake tests.
func everyPolicyArchived(fake *fakeEscalationAPI) resource.TestCheckFunc {
	return func(*terraform.State) error {
		if active := fake.activePolicyIDs(); len(active) > 0 {
			return fmt.Errorf("escalation policies still active after destroy: %v", active)
		}
		return nil
	}
}

func TestEscalationPolicyLifecycle(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	scheduleID := fake.addSchedule(primaryScheduleName)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             everyPolicyArchived(fake),
		Steps: []resource.TestStep{
			{
				// Create, in the provider's team because team_id is omitted.
				Config: policyConfig(server, everyTargetBody(scheduleID, labelledSlackTarget)),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(policyAddress, tfjsonpath.New("id"), knownvalue.NotNull()),
					statecheck.ExpectKnownValue(policyAddress, tfjsonpath.New("team_id"),
						knownvalue.StringExact(spiketest.PlatformTeamID)),
					statecheck.ExpectKnownValue(policyAddress, tfjsonpath.New("delay_minutes"), knownvalue.Int64Exact(2)),
					statecheck.ExpectKnownValue(policyAddress, stepPath(0).AtMapKey("escalate_after_minutes"),
						knownvalue.Int64Exact(5)),
					statecheck.ExpectKnownValue(policyAddress, stepPath(1).AtMapKey("escalate_after_minutes"),
						knownvalue.Int64Exact(0)),
					statecheck.ExpectKnownValue(policyAddress, stepPath(2).AtMapKey("escalate_after_minutes"),
						knownvalue.Null()),
					statecheck.ExpectKnownValue(policyAddress, targetPath(2, 1).AtMapKey("channel_name"), knownvalue.Null()),
					statecheck.ExpectSensitiveValue(policyAddress, targetPath(1, 1).AtMapKey("webhook_url")),
				},
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: func(state *terraform.State) error {
					policyID, err := policyIDIn(state, policyAddress)
					if err != nil {
						return err
					}
					return checkCreateRequest(t, server, fake, policyID)
				},
			},
			{
				ResourceName:      policyAddress,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				// Clear the optional attributes of a target that stays.
				Config: policyConfig(server, everyTargetBody(scheduleID, bareSlackTarget)),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply:             []plancheck.PlanCheck{plancheck.ExpectResourceAction(policyAddress, plancheck.ResourceActionUpdate)},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(policyAddress, targetPath(0, 1).AtMapKey("channel_name"), knownvalue.Null()),
					statecheck.ExpectKnownValue(policyAddress, targetPath(0, 1).AtMapKey("mention"), knownvalue.Null()),
					statecheck.ExpectKnownValue(policyAddress, targetPath(0, 1).AtMapKey("mention_name"), knownvalue.Null()),
				},
				Check: func(state *terraform.State) error {
					policyID, err := policyIDIn(state, policyAddress)
					if err != nil {
						return err
					}
					alarm := fake.storedAlarm(t, policyID, 0, 1)
					if _, hasMention := alarm["mention"]; hasMention {
						return fmt.Errorf("a cleared mention must not be sent, stored %v", alarm["mention"])
					}
					if label := alarm["channel"].(map[string]any)["value"]; label != "C0123ABCD" {
						return fmt.Errorf("a cleared channel_name must fall back to the id as the dashboard does, stored %v", label)
					}
					update, err := lastUpdateBody(t, server)
					if err != nil {
						return err
					}
					if _, sentTeams := update["teams"]; sentTeams {
						return fmt.Errorf("an update that does not move the policy must not send teams, sent %v", update["teams"])
					}
					return nil
				},
			},
			{
				// Update in place, moving the policy to another team.
				Config: policyConfig(server, `
  name          = "Checkout primary v2"
  description   = "Pages payments first"
  team_id       = "`+spiketest.PaymentsTeamID+`"
  delay_minutes = 1
  steps = [
    { escalate_after_minutes = 15, targets = [{ via = "sms", user_id = "`+spiketest.BenUserID+`" }] },
    { targets = [{ via = "email", oncall_schedule_id = "`+scheduleID+`" }] },
  ]
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(policyAddress, plancheck.ResourceActionUpdate)},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(policyAddress, tfjsonpath.New("team_id"),
						knownvalue.StringExact(spiketest.PaymentsTeamID)),
					statecheck.ExpectKnownValue(policyAddress, tfjsonpath.New("steps"), knownvalue.ListSizeExact(2)),
				},
				Check: func(*terraform.State) error {
					update, err := lastUpdateBody(t, server)
					if err != nil {
						return err
					}
					if teams := fmt.Sprint(update["teams"]); teams != "["+spiketest.PaymentsTeamID+"]" {
						return fmt.Errorf("update must move the policy with teams:[team_id], sent %s", teams)
					}
					if creates := len(server.RequestsTo("POST", "/escalations/create")); creates != 1 {
						return fmt.Errorf("moving team must not re-create the policy, saw %d creates", creates)
					}
					return nil
				},
			},
			{
				// Clear every optional attribute. Without team_id the policy
				// stays in the team it is in.
				Config: policyConfig(server, singleStepBody),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(policyAddress, tfjsonpath.New("description"), knownvalue.Null()),
					statecheck.ExpectKnownValue(policyAddress, tfjsonpath.New("delay_minutes"), knownvalue.Int64Exact(0)),
					statecheck.ExpectKnownValue(policyAddress, stepPath(0).AtMapKey("escalate_after_minutes"),
						knownvalue.Null()),
					statecheck.ExpectKnownValue(policyAddress, tfjsonpath.New("team_id"),
						knownvalue.StringExact(spiketest.PaymentsTeamID)),
				},
				Check: func(state *terraform.State) error {
					policyID, err := policyIDIn(state, policyAddress)
					if err != nil {
						return err
					}
					stored := fake.stored(t, policyID)
					if stored.Description == nil || *stored.Description != "" {
						return fmt.Errorf("clearing description must send desc \"\" (update skips an absent desc), stored %v",
							stored.Description)
					}
					if _, hasInterval := fake.storedAlarm(t, policyID, 0, 0)["interval"]; hasInterval {
						return fmt.Errorf("a step without escalate_after_minutes must not send an interval")
					}
					return nil
				},
			},
		},
	})

	archives := archiveRequests(server)
	if len(archives) != 1 || archives[0].TeamID != spiketest.PaymentsTeamID {
		t.Errorf("destroy must archive once through the policy's team, got %+v", archives)
	}
}

// checkCreateRequest verifies what the first create sent and what Spike stored.
func checkCreateRequest(t *testing.T, server *spiketest.Server, fake *fakeEscalationAPI, policyID string) error {
	creates := server.RequestsTo("POST", "/escalations/create")
	if len(creates) != 1 {
		return fmt.Errorf("expected one create, got %d", len(creates))
	}
	if creates[0].TeamID != spiketest.PlatformTeamID {
		return fmt.Errorf("create must send the team in x-team-id, sent %q", creates[0].TeamID)
	}
	if _, sentTeams := decodedBodies(t, creates)[0]["teams"]; sentTeams {
		return fmt.Errorf("create must not send teams in the body; the team is set from the x-team-id header")
	}

	for stepIndex, expectedInterval := range []any{"5", "0", nil} {
		for alarmIndex := range 2 {
			alarm := fake.storedAlarm(t, policyID, stepIndex, alarmIndex)
			if alarm["interval"] != expectedInterval {
				return fmt.Errorf("step %d alarm %d stored interval %v, want %v",
					stepIndex, alarmIndex, alarm["interval"], expectedInterval)
			}
		}
	}

	labels := map[string]string{}
	for _, position := range [][2]int{{1, 1}, {2, 0}, {2, 1}} {
		alarm := fake.storedAlarm(t, policyID, position[0], position[1])
		channel := alarm["channel"].(map[string]any)
		labels[fmt.Sprint(alarm["via"], position)] = fmt.Sprint(channel["value"])
	}
	expectedLabels := map[string]string{
		"msteams[1 1]": "Checkout Teams",      // webhook: the configured label, never the URL
		"discord[2 0]": "#incidents",          // webhook: the configured label, never the URL
		"msteams[2 1]": "19:abc@thread.tacv2", // channel without a label: the id, as the dashboard does
	}
	for key, expected := range expectedLabels {
		if labels[key] != expected {
			return fmt.Errorf("%s stored label %q, want %q", key, labels[key], expected)
		}
	}
	return nil
}

func TestEscalationPolicyTeamIsValidatedAgainstTheOrganisation(t *testing.T) {
	server := spiketest.New(t)
	newFakeEscalationAPI(t, server)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config:      policyConfig(server, singleStepBody+`  team_id = "`+spiketest.ForeignTeamID+`"`),
			ExpectError: regexp.MustCompile(`Unknown team`),
		}},
	})

	if creates := server.RequestsTo("POST", "/escalations/create"); len(creates) != 0 {
		t.Errorf("a foreign team must never reach Spike, which would accept it; saw %d creates", len(creates))
	}
}

func TestEscalationPolicyUsersMustBeActiveMembers(t *testing.T) {
	server := spiketest.New(t)
	newFakeEscalationAPI(t, server)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config: policyConfig(server, `
  name  = "Checkout primary"
  steps = [{ targets = [{ via = "sms", user_id = "`+spiketest.RemovedUserID+`" }] }]
`),
				ExpectError: regexp.MustCompile(`Unknown user`),
			},
			{
				Config: policyConfig(server, `
  name  = "Checkout primary"
  steps = [{ targets = [
    { via = "sms", user_id = "`+spiketest.AdaUserID+`" },
    { via = "telegram", user_id = "64c000000000000000000099" },
  ] }]
`),
				ExpectError: regexp.MustCompile(`(?s)Unknown user.*` + words("stop Spike paging anyone else")),
			},
		},
	})

	if creates := server.RequestsTo("POST", "/escalations/create"); len(creates) != 0 {
		t.Errorf("Spike stores unknown user ids silently; none may be sent. Saw %d creates", len(creates))
	}
}

func TestEscalationPolicyRejectsInvalidConfiguration(t *testing.T) {
	server := spiketest.New(t)
	newFakeEscalationAPI(t, server)

	withTargets := func(targets string) string {
		return policyConfig(server, `
  name  = "Checkout primary"
  steps = [{ targets = [`+targets+`] }]
`)
	}
	ben := `user_id = "` + spiketest.BenUserID + `"`

	// Each expected error is a phrase from the diagnostic.
	invalid := []struct {
		config        string
		expectedError string
	}{
		{withTargets(`{ via = "pager", ` + ben + ` }`), `value must be one of`},
		{withTargets(`{ via = "sms", user_id = "BEN" }`), `must be a Spike id`},
		{withTargets(`{ via = "sms", oncall_schedule_id = "primary" }`), `must be a Spike id`},
		{withTargets(`{ via = "sms" }`), `exactly one of user_id, oncall_schedule_id or team_id`},
		{withTargets(`{ via = "sms", ` + ben + `, channel_id = "C0123" }`), `channel_id cannot be set`},
		{withTargets(`{ via = "slack", mention = "here" }`), `needs channel_id`},
		{withTargets(`{ via = "slack", channel_id = "C0123", mention = "none" }`), `value must be none of`},
		{withTargets(`{ via = "slack", channel_id = "C0123", channel_name = "C0123" }`), `cannot repeat the channel`},
		{withTargets(`{ via = "slack", channel_id = " C0123" }`), `must not be empty or start or end with`},
		{withTargets(`{ via = "slack", channel_id = "C0123", channel_name = " #ops" }`), `must not be empty or start or end with`},
		{withTargets(`{ via = "slack", channel_id = "C0123", mention = "here", mention_name = "@x " }`), `must not be empty or start or end with`},
		{withTargets(`{ via = "discord", webhook_url = "` + discordWebhook + `" }`), `needs channel_name`},
		{withTargets(`{ via = "discord", webhook_url = "discord.com/x", channel_name = "x" }`), `must be an http(s) URL`},
		{withTargets(`{ via = "msteams", channel_id = "` + teamsWebhook + `" }`), `Webhook URL in channel_id`},
		{withTargets(`{ via = "msteams", webhook_url = "` + teamsWebhook + `" }`), `needs channel_name`},
		{withTargets(`{ via = "msteams", channel_id = "19:a", mention = "here" }`), `mention cannot be set`},
		{withTargets(``), `at least 1`},
		{policyConfig(server, `
  name  = "Checkout primary"
  steps = []
`), `at least 1`},
		{policyConfig(server, `
  name  = " Checkout"
  steps = [{ targets = [{ via = "sms", `+ben+` }] }]
`), `must not be empty or start or end with`},
		{policyConfig(server, singleStepBody+`  description = ""`), `length must be at least 1`},
		{policyConfig(server, singleStepBody+`  delay_minutes = -1`), `between 0 and 9007199254740991`},
		// Spike's JavaScript numbers would round this to 9007199254740992.
		{policyConfig(server, singleStepBody+`  delay_minutes = 9007199254740993`), `between 0 and 9007199254740991`},
		{policyConfig(server, singleStepBody+`  team_id = "PLATFORM"`), `must be a Spike id`},
		{policyConfig(server, singleStepBody+`  archive_replacement_policy_id = "policy-b"`), `must be a Spike id`},
		{policyConfig(server, `
  name  = "Checkout primary"
  steps = [{ escalate_after_minutes = 10001, targets = [{ via = "sms", `+ben+` }] }]
`), `between 0 and 10000`},
	}

	var steps []resource.TestStep
	for _, testCase := range invalid {
		steps = append(steps, resource.TestStep{
			Config:      testCase.config,
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(words(testCase.expectedError)),
		})
	}
	resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: acctest.Factories(testCatalog), Steps: steps})

	if writes := len(server.RequestsTo("POST", "/escalations/")); writes != 0 {
		t.Errorf("invalid configuration reached Spike %d times", writes)
	}
}

func TestEscalationPolicyIsRecreatedAfterAnOutOfBandArchive(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	var firstPolicyID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             everyPolicyArchived(fake),
		Steps: []resource.TestStep{
			{
				Config: policyConfig(server, singleStepBody),
				Check: func(state *terraform.State) (err error) {
					firstPolicyID, err = policyIDIn(state, policyAddress)
					return err
				},
			},
			{
				PreConfig: func() { fake.archiveOutOfBand(firstPolicyID) },
				Config:    policyConfig(server, singleStepBody),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(policyAddress, plancheck.ResourceActionCreate)},
				},
				Check: func(state *terraform.State) error {
					policyID, err := policyIDIn(state, policyAddress)
					if err == nil && policyID == firstPolicyID {
						return fmt.Errorf("expected a new policy, still have %s", policyID)
					}
					return err
				},
			},
		},
	})
}

func TestEscalationPolicyArchivesThroughTheTeamItMovedTo(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             everyPolicyArchived(fake),
		Steps: []resource.TestStep{{
			Config: policyConfig(server, singleStepBody),
			// Someone moves the policy to Payments in the dashboard. The final
			// destroy runs without a refresh, so state still says Platform and
			// only Delete's own read can find the right team.
			Check: func(state *terraform.State) error {
				policyID, err := policyIDIn(state, policyAddress)
				if err == nil {
					fake.moveToTeam(policyID, spiketest.PaymentsTeamID)
				}
				return err
			},
		}},
	})

	archives := archiveRequests(server)
	if len(archives) != 1 || archives[0].TeamID != spiketest.PaymentsTeamID {
		t.Errorf("archive must be sent through the policy's current team, got %+v", archives)
	}
}

func TestEscalationPolicyDestroyTreatsAConcurrentArchiveAsDone(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             everyPolicyArchived(fake),
		Steps: []resource.TestStep{{
			Config: policyConfig(server, singleStepBody),
			// Someone archives the policy between Delete's read and its archive
			// request: Spike answers 409 without a code.
			Check: func(*terraform.State) error {
				fake.archiveJustBeforeNextArchiveRequest()
				return nil
			},
		}},
	})

	if archives := archiveRequests(server); len(archives) != 1 {
		t.Errorf("expected exactly one archive request, got %d", len(archives))
	}
}

func TestEscalationPolicyInUseCannotBeDestroyedUntilReplaced(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	replacementID := fake.seedPolicy(t, fakePolicy{Name: "Fallback", TeamIDs: []string{spiketest.PlatformTeamID}},
		`[[{"via":"email","user":{"id":"`+spiketest.AdaUserID+`"}}]]`)
	var policyID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy: func(*terraform.State) error {
			if !slices.Equal(fake.activePolicyIDs(), []string{replacementID}) {
				return fmt.Errorf("only the replacement should remain active, got %v", fake.activePolicyIDs())
			}
			for _, routedTo := range fake.policyIDsRoutedBy() {
				if routedTo != replacementID {
					return fmt.Errorf("an integration or rule still routes to %s", routedTo)
				}
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: policyConfig(server, singleStepBody),
				Check: func(state *terraform.State) (err error) {
					policyID, err = policyIDIn(state, policyAddress)
					fake.addIntegration(policyID, "Datadog production")
					fake.addAlertRule(policyID, "Night shift reroute")
					return err
				},
			},
			{
				Config:  policyConfig(server, singleStepBody),
				Destroy: true,
				ExpectError: regexp.MustCompile(`(?s)still in use.*` + words(`integration "Datadog production"`) + `.*` +
					words(`alert rule "Night shift reroute"`) + `.*archive_replacement_policy_id`),
			},
			{
				// Setting the replacement changes nothing in Spike, so nothing is sent.
				Config: policyConfig(server, singleStepBody+`  archive_replacement_policy_id = "`+replacementID+`"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(policyAddress, plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					if updates := server.RequestsTo("PUT", "/escalations/"); len(updates) != 0 {
						return fmt.Errorf("changing only archive_replacement_policy_id sent %d updates", len(updates))
					}
					return nil
				},
			},
		},
	})
}

func TestEscalationPolicyCreateThatFailsAfterSavingIsNotRetried(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             everyPolicyArchived(fake),
		Steps: []resource.TestStep{
			{
				PreConfig:   fake.failCreateAfterSaving,
				Config:      policyConfig(server, singleStepBody),
				ExpectError: regexp.MustCompile(`(?s)may have been created.*` + words("terraform import")),
			},
			{
				// The error's advice: import the orphan instead of applying again.
				Config:       policyConfig(server, singleStepBody),
				ResourceName: policyAddress,
				ImportState:  true,
				ImportStateIdFunc: func(*terraform.State) (string, error) {
					orphans := fake.activePolicyIDs()
					if len(orphans) != 1 {
						return "", fmt.Errorf("expected one orphaned policy, found %v", orphans)
					}
					return orphans[0], nil
				},
				ImportStatePersist: true,
			},
			{
				Config:   policyConfig(server, singleStepBody),
				PlanOnly: true,
			},
		},
	})

	if creates := len(server.RequestsTo("POST", "/escalations/create")); creates != 1 {
		t.Errorf("a failed create must never be retried: saw %d creates", creates)
	}
	if fake.policyCount() != 1 {
		t.Errorf("expected exactly the one imported policy, found %d", fake.policyCount())
	}
}

func TestEscalationPolicyImportReadsStoredShapesLikeTheEngine(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	scheduleID := fake.addSchedule(primaryScheduleName)

	// Written by older clients: a string "0" interval (a real zero wait), a
	// number 0 interval (the 10-minute default), a label equal to its id, a
	// legacy "false" mention, an MS Teams webhook recognised by its URL and a
	// Teams channel with a legacy webhook flag.
	policyID := fake.seedPolicy(t, fakePolicy{Name: "Legacy", TeamIDs: []string{spiketest.PaymentsTeamID}}, `[
	  [
	    {"via":"sms","interval":"0","user":{"id":"`+spiketest.BenUserID+`","value":"Ben Okafor"}},
	    {"via":"slack","interval":"0","channel":{"id":"C0SAME","value":"C0SAME"},"mention":{"id":"false","value":"false"}}
	  ],
	  [
	    {"via":"email","interval":0,"oncall":{"id":"`+scheduleID+`","value":"Primary rotation"}},
	    {"via":"msteams","interval":0,"channel":{"id":"`+teamsWebhook+`","value":"Checkout Teams"}}
	  ],
	  [
	    {"via":"msteams","channel":{"id":"19:legacy@thread.tacv2","value":"Legacy","webhook":"false"}},
	    {"via":"discord","channel":{"id":"`+discordWebhook+`","value":"#incidents"}}
	  ]
	]`)

	matchingConfig := policyConfig(server, `
  name    = "Legacy"
  team_id = "`+spiketest.PaymentsTeamID+`"
  steps = [
    {
      escalate_after_minutes = 0
      targets = [
        { via = "sms", user_id = "`+spiketest.BenUserID+`" },
        { via = "slack", channel_id = "C0SAME" },
      ]
    },
    {
      targets = [
        { via = "email", oncall_schedule_id = "`+scheduleID+`" },
        { via = "msteams", webhook_url = "`+teamsWebhook+`", channel_name = "Checkout Teams" },
      ]
    },
    {
      targets = [
        { via = "msteams", channel_id = "19:legacy@thread.tacv2", channel_name = "Legacy" },
        { via = "discord", webhook_url = "`+discordWebhook+`", channel_name = "#incidents" },
      ]
    },
  ]
`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             everyPolicyArchived(fake),
		Steps: []resource.TestStep{
			{
				Config:             matchingConfig,
				ResourceName:       policyAddress,
				ImportState:        true,
				ImportStateId:      policyID,
				ImportStatePersist: true,
			},
			{
				// The imported state matches a config written from scratch.
				Config:   matchingConfig,
				PlanOnly: true,
			},
		},
	})
}

func TestEscalationPolicyKeepsLegacyPrivateSlackChannelsPrivate(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	policyID := fake.seedPolicy(t,
		fakePolicy{Name: "Ops", TeamIDs: []string{spiketest.PlatformTeamID}, CreatedUser: spiketest.AdaUserID}, `[[
	    {"via":"slack","channel":{"id":"G0PRIVATE","value":"secret-ops","isPrivate":true},
	     "alertCreatedBy":{"firstName":"Ada","_id":"`+spiketest.AdaUserID+`"}},
	    {"via":"email","user":{"id":"`+spiketest.BenUserID+`"}}
	  ]]`)

	configNamed := func(name string) string {
		return policyConfig(server, `
  name  = "`+name+`"
  steps = [{ targets = [
    { via = "slack", channel_id = "G0PRIVATE", channel_name = "secret-ops" },
    { via = "email", user_id = "`+spiketest.BenUserID+`" },
  ] }]
`)
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             everyPolicyArchived(fake),
		Steps: []resource.TestStep{
			{
				// GET masks the channel; Read sees through the mask.
				Config:             configNamed("Ops"),
				ResourceName:       policyAddress,
				ImportState:        true,
				ImportStateId:      policyID,
				ImportStatePersist: true,
			},
			{
				Config:   configNamed("Ops"),
				PlanOnly: true,
			},
			{
				Config: configNamed("Ops renamed"),
				Check: func(*terraform.State) error {
					alarm := fake.storedAlarm(t, policyID, 0, 0)
					channel := alarm["channel"].(map[string]any)
					if channel["isPrivate"] != true {
						return fmt.Errorf("the update revealed the private channel: stored %v", channel)
					}
					if creator := fmt.Sprint(alarm["alertCreatedBy"]); creator != "map[_id:"+spiketest.AdaUserID+" firstName:Ada]" {
						return fmt.Errorf("the update dropped the channel's creator: stored %s", creator)
					}
					return nil
				},
			},
		},
	})
}

func TestEscalationPolicyInADeletedTeamIsNotRecreatedThere(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	config := policyConfig(server, singleStepBody+`  team_id = "`+spiketest.PaymentsTeamID+`"`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{Config: config},
			{
				// Deleting the team archives the policies it owned alone.
				PreConfig:   func() { fake.deleteTeam(spiketest.PaymentsTeamID) },
				Config:      config,
				ExpectError: regexp.MustCompile(`Unknown team`),
			},
		},
	})

	if creates := len(server.RequestsTo("POST", "/escalations/create")); creates != 1 {
		t.Errorf("the deleted team must never be sent again, saw %d creates", creates)
	}
}

func TestEscalationPolicyRejectsItselfAsReplacement(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	policyID := fake.seedPolicy(t, fakePolicy{Name: "Checkout primary", TeamIDs: []string{spiketest.PlatformTeamID}},
		`[[{"via":"sms","user":{"id":"`+spiketest.BenUserID+`"}}]]`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             everyPolicyArchived(fake),
		Steps: []resource.TestStep{
			{
				Config:             policyConfig(server, singleStepBody),
				ResourceName:       policyAddress,
				ImportState:        true,
				ImportStateId:      policyID,
				ImportStatePersist: true,
			},
			{
				Config:      policyConfig(server, singleStepBody+`  archive_replacement_policy_id = "`+policyID+`"`),
				ExpectError: regexp.MustCompile(words("cannot be its own replacement")),
			},
		},
	})
}

func TestEscalationPolicyImportRejectsMalformedIDs(t *testing.T) {
	server := spiketest.New(t)
	newFakeEscalationAPI(t, server)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config:        policyConfig(server, singleStepBody),
			ResourceName:  policyAddress,
			ImportState:   true,
			ImportStateId: "checkout-primary",
			ExpectError:   regexp.MustCompile(`Invalid import id`),
		}},
	})

	if reads := server.RequestsTo("GET", "/escalations/"); len(reads) != 0 {
		t.Errorf("a malformed id is a 500 upstream and must never be sent, saw %d reads", len(reads))
	}
}

func TestEscalationPolicyUpdateKeepsEveryTeamSpikeSharesItWith(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	policyID := fake.seedPolicy(t,
		fakePolicy{Name: "Checkout primary", TeamIDs: []string{spiketest.PlatformTeamID, spiketest.PaymentsTeamID}},
		`[[{"via":"sms","user":{"id":"`+spiketest.BenUserID+`"}}]]`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             everyPolicyArchived(fake),
		Steps: []resource.TestStep{
			{
				Config:             policyConfig(server, singleStepBody),
				ResourceName:       policyAddress,
				ImportState:        true,
				ImportStateId:      policyID,
				ImportStatePersist: true,
			},
			{
				// A rename says nothing about teams, and neither may the update.
				Config: policyConfig(server, strings.Replace(singleStepBody, "Checkout primary", "Checkout paging", 1)),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(policyAddress, plancheck.ResourceActionUpdate)},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(policyAddress, tfjsonpath.New("team_id"),
						knownvalue.StringExact(spiketest.PlatformTeamID)),
				},
				Check: func(*terraform.State) error {
					stored := fake.stored(t, policyID)
					if stored.Name != "Checkout paging" {
						return fmt.Errorf("the rename was not applied, stored %q", stored.Name)
					}
					expectedTeams := []string{spiketest.PlatformTeamID, spiketest.PaymentsTeamID}
					if !slices.Equal(stored.TeamIDs, expectedTeams) {
						return fmt.Errorf("a rename took the policy out of its other teams: stored %v, want %v",
							stored.TeamIDs, expectedTeams)
					}
					return nil
				},
			},
		},
	})
}

func TestEscalationPolicyInNoTeamCanBeReattachedAndDestroyed(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	// Spike can save policies like this one, with no teams at all.
	policyID := fake.seedPolicy(t, fakePolicy{Name: "Checkout primary", TeamIDs: []string{}},
		`[[{"via":"sms","user":{"id":"`+spiketest.BenUserID+`"}}]]`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             everyPolicyArchived(fake),
		Steps: []resource.TestStep{
			{
				Config:             policyConfig(server, singleStepBody),
				ResourceName:       policyAddress,
				ImportState:        true,
				ImportStateId:      policyID,
				ImportStatePersist: true,
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					if teamID := states[0].Attributes["team_id"]; teamID != "" {
						return fmt.Errorf("a policy in no team must import with a null team_id, got %q", teamID)
					}
					return nil
				},
			},
			{
				// Without team_id in the configuration there is nothing to change.
				Config:   policyConfig(server, singleStepBody),
				PlanOnly: true,
			},
			{
				Config:      policyConfig(server, singleStepBody),
				Destroy:     true,
				ExpectError: regexp.MustCompile(words("belongs to none of this organisation's teams. Set team_id")),
			},
			{
				// The advice: set team_id and apply, which re-attaches the policy.
				Config: policyConfig(server, singleStepBody+`  team_id = "`+spiketest.PlatformTeamID+`"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(policyAddress, plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					if teams := fake.stored(t, policyID).TeamIDs; !slices.Equal(teams, []string{spiketest.PlatformTeamID}) {
						return fmt.Errorf("setting team_id must attach the policy to that team, stored %v", teams)
					}
					return nil
				},
			},
		},
	})

	if archives := archiveRequests(server); len(archives) != 1 || archives[0].TeamID != spiketest.PlatformTeamID {
		t.Errorf("once re-attached, the policy must be archived through its team, got %+v", archives)
	}
}

func TestEscalationPolicyDestroyExplainsARejectedReplacement(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	paymentsPolicyID := seedNamed(t, fake, "Payments fallback", spiketest.PaymentsTeamID)
	var policyID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy: func(*terraform.State) error {
			if !fake.stored(t, policyID).Archived {
				return fmt.Errorf("escalation policy %s is still active after destroy", policyID)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: policyConfig(server, singleStepBody+`  archive_replacement_policy_id = "`+paymentsPolicyID+`"`),
				Check: func(state *terraform.State) (err error) {
					policyID, err = policyIDIn(state, policyAddress)
					return err
				},
			},
			{
				// Spike accepts a replacement only from the team it archives through.
				Config:  policyConfig(server, singleStepBody+`  archive_replacement_policy_id = "`+paymentsPolicyID+`"`),
				Destroy: true,
				ExpectError: regexp.MustCompile(`(?s)Invalid replacement policy.*` +
					words("Replacement escalation not found") + `.*` +
					words("another active escalation policy of team Platform ("+spiketest.PlatformTeamID+")")),
			},
			{
				Config: policyConfig(server, singleStepBody),
			},
		},
	})
}

func TestEscalationPolicyMovedWhileBeingDestroyedIsNotForgotten(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             everyPolicyArchived(fake),
		Steps: []resource.TestStep{
			{Config: policyConfig(server, singleStepBody)},
			{
				// Someone moves the policy to Payments between Delete's read and
				// its archive request: Spike's 404 then means "not in Platform",
				// not "gone".
				PreConfig:   func() { fake.moveJustBeforeNextArchiveRequest(spiketest.PaymentsTeamID) },
				Config:      policyConfig(server, singleStepBody),
				Destroy:     true,
				ExpectError: regexp.MustCompile(words("changed while being destroyed")),
			},
		},
	})

	archives := archiveRequests(server)
	if len(archives) != 2 || archives[1].TeamID != spiketest.PaymentsTeamID {
		t.Errorf("destroying again must archive through the team the policy moved to, got %+v", archives)
	}
}

func TestEscalationPolicyIsKeptWhenAProxyAnswers404(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             everyPolicyArchived(fake),
		Steps: []resource.TestStep{
			{Config: policyConfig(server, singleStepBody)},
			{
				// A proxy's 404 page says nothing about the policy. Taking it for
				// "gone" would plan a second policy and forget the first.
				PreConfig:   fake.answerNextRequestWithProxy404,
				Config:      policyConfig(server, singleStepBody),
				ExpectError: regexp.MustCompile(`(?s)Could not read the escalation policy.*HTML page`),
			},
			{
				Config:   policyConfig(server, singleStepBody),
				PlanOnly: true,
			},
		},
	})

	if creates := len(server.RequestsTo("POST", "/escalations/create")); creates != 1 {
		t.Errorf("a proxy's 404 must never lead to a second policy, saw %d creates", creates)
	}
}
