package escalationpolicy

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const (
	testTeamID     = "64a000000000000000000011"
	otherTeamID    = "64a000000000000000000012"
	testUserID     = "64a000000000000000000021"
	testScheduleID = "64a000000000000000000031"
	teamsWebhook   = "https://acme.webhook.office.com/webhookb2/abc"
	discordWebhook = "https://discord.com/api/webhooks/1/secret"
)

// newTarget builds a target with via set and every other attribute null,
// then sets the named attributes. A schedule target's mode defaults to
// "everyone", as Read maps a stored alarm without one.
func newTarget(via string, attributes map[string]string) targetModel {
	target := targetModel{
		Via:              types.StringValue(via),
		UserID:           types.StringNull(),
		OncallScheduleID: types.StringNull(),
		TeamID:           types.StringNull(),
		ChannelID:        types.StringNull(),
		ChannelName:      types.StringNull(),
		WebhookURL:       types.StringNull(),
		Mention:          types.StringNull(),
		MentionName:      types.StringNull(),
		Mode:             types.StringNull(),
		Position:         types.Int64Null(),
	}
	if _, pagesSchedule := attributes["oncall_schedule_id"]; pagesSchedule {
		target.Mode = types.StringValue(oncallModeEveryone)
	}
	for name, value := range attributes {
		attribute := types.StringValue(value)
		switch name {
		case "user_id":
			target.UserID = attribute
		case "oncall_schedule_id":
			target.OncallScheduleID = attribute
		case "team_id":
			target.TeamID = attribute
		case "channel_id":
			target.ChannelID = attribute
		case "channel_name":
			target.ChannelName = attribute
		case "webhook_url":
			target.WebhookURL = attribute
		case "mention":
			target.Mention = attribute
		case "mention_name":
			target.MentionName = attribute
		case "mode":
			target.Mode = attribute
		case "position":
			position, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				panic("position must be a whole number: " + value)
			}
			target.Position = types.Int64Value(position)
		default:
			panic("unknown target attribute " + name)
		}
	}
	return target
}

func newStep(t *testing.T, escalateAfterMinutes types.Int64, targets ...targetModel) stepModel {
	t.Helper()
	targetList, diagnostics := types.ListValueFrom(context.Background(), targetObjectType, targets)
	requireNoErrors(t, diagnostics)
	return stepModel{EscalateAfterMinutes: escalateAfterMinutes, Targets: targetList}
}

func newSteps(t *testing.T, steps ...stepModel) types.List {
	t.Helper()
	stepList, diagnostics := types.ListValueFrom(context.Background(), stepObjectType, steps)
	requireNoErrors(t, diagnostics)
	return stepList
}

func requireNoErrors(t *testing.T, diagnostics diag.Diagnostics) {
	t.Helper()
	if diagnostics.HasError() {
		t.Fatalf("unexpected errors: %v", diagnostics)
	}
}

// everyKindOfTarget is a policy that uses every via and target shape.
func everyKindOfTarget(t *testing.T) escalationPolicyModel {
	return escalationPolicyModel{
		ID:           types.StringValue("65a000000000000000000001"),
		TeamID:       types.StringValue(testTeamID),
		Name:         types.StringValue("Checkout primary"),
		Description:  types.StringNull(),
		DelayMinutes: types.Int64Value(3),
		Steps: newSteps(t,
			newStep(t, types.Int64Value(5),
				newTarget(viaPushNotification, map[string]string{"user_id": testUserID}),
				newTarget(viaSlack, map[string]string{"channel_id": "C0123ABCD", "mention": "here"}),
			),
			newStep(t, types.Int64Value(0),
				newTarget(viaPhone, map[string]string{"oncall_schedule_id": testScheduleID}),
				newTarget(viaMSTeams, map[string]string{"webhook_url": teamsWebhook, "channel_name": "Checkout Teams"}),
				newTarget(viaEmail, map[string]string{"team_id": testTeamID}),
			),
			newStep(t, types.Int64Null(),
				newTarget(viaDiscord, map[string]string{"webhook_url": discordWebhook, "channel_name": "#incidents"}),
				newTarget(viaMSTeams, map[string]string{"channel_id": "19:abc@thread.tacv2", "channel_name": "Checkout"}),
				newTarget(viaSlack, map[string]string{
					"channel_id": "C0PRIVATE", "channel_name": "secret-ops", "mention": "S0GROUP", "mention_name": "@sre",
				}),
			),
		),
		ArchiveReplacementPolicyID: types.StringNull(),
	}
}

func TestPolicyBodyFromSendsEveryTargetInSpikesShape(t *testing.T) {
	privateChannels := privateSlackChannels{
		"C0PRIVATE": {AlertCreatedBy: json.RawMessage(`{"firstName":"Ada"}`)},
	}

	body, diagnostics := policyBodyFrom(context.Background(), everyKindOfTarget(t), privateChannels)
	requireNoErrors(t, diagnostics)

	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	expected := `{
		"name": "Checkout primary",
		"desc": "",
		"delay": 3,
		"escalation": [
			[
				{"via": "push-notification", "interval": "5", "user": {"id": "` + testUserID + `"}},
				{"via": "slack", "interval": "5", "channel": {"id": "C0123ABCD", "value": "C0123ABCD"},
				 "mention": {"id": "here", "value": "here"}}
			],
			[
				{"via": "phone", "interval": "0", "oncall": {"id": "` + testScheduleID + `"}},
				{"via": "msteams", "interval": "0", "channel": {"id": "` + teamsWebhook + `", "value": "Checkout Teams"}},
				{"via": "email", "interval": "0", "team": {"id": "` + testTeamID + `"}}
			],
			[
				{"via": "discord", "channel": {"id": "` + discordWebhook + `", "value": "#incidents"}},
				{"via": "msteams", "channel": {"id": "19:abc@thread.tacv2", "value": "Checkout"}},
				{"via": "slack", "channel": {"id": "C0PRIVATE", "value": "secret-ops", "isPrivate": true},
				 "mention": {"id": "S0GROUP", "value": "@sre"}, "alertCreatedBy": {"firstName": "Ada"}}
			]
		]
	}`
	requireSameJSON(t, expected, string(encoded))
}

func TestPolicyBodyFromNeverUsesAWebhookURLAsALabel(t *testing.T) {
	policy := everyKindOfTarget(t)
	body, diagnostics := policyBodyFrom(context.Background(), policy, privateSlackChannels{})
	requireNoErrors(t, diagnostics)

	for _, alarms := range body.Steps {
		for _, alarm := range alarms {
			if alarm.Channel != nil && strings.Contains(alarm.Channel.Value, "://") {
				t.Errorf("%s alarm uses its webhook URL as a label: %q", alarm.Via, alarm.Channel.Value)
			}
		}
	}
}

func TestPolicyStateFromIsTheInverseOfPolicyBodyFrom(t *testing.T) {
	planned := everyKindOfTarget(t)
	privateChannels := privateSlackChannels{"C0PRIVATE": {}}

	body, diagnostics := policyBodyFrom(context.Background(), planned, privateChannels)
	requireNoErrors(t, diagnostics)
	stored := storeLikeSpike(t, planned.ID.ValueString(), body, []string{testTeamID})

	state, diagnostics := policyStateFrom(context.Background(), stored, planned)
	requireNoErrors(t, diagnostics)
	if len(diagnostics) > 0 {
		t.Errorf("unexpected warnings: %v", diagnostics)
	}
	if !cmp.Equal(planned, state) {
		t.Errorf("state differs from plan:\n%s", cmp.Diff(planned, state))
	}
}

// storeLikeSpike turns a request body into the stored document GET returns:
// "escalation" is stored as "escalate", and a private Slack channel comes
// back masked with its real id and name moved aside.
func storeLikeSpike(t *testing.T, policyID string, body policyBody, teamIDs []string) storedPolicy {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(encoded, &document); err != nil {
		t.Fatal(err)
	}
	for _, step := range document["escalation"].([]any) {
		for _, alarmValue := range step.([]any) {
			alarm := alarmValue.(map[string]any)
			if channel, isObject := alarm["channel"].(map[string]any); isObject && channel["isPrivate"] == true {
				alarm["channel"] = map[string]any{
					"id": channel["id"], "value": "Ada's private channel", "isPrivate": true,
					"isUserPartOfChannel": false, "originalId": channel["id"], "originalName": channel["value"],
				}
			}
		}
	}
	document["escalate"] = document["escalation"]
	delete(document, "escalation")
	document["_id"] = policyID
	document["teams"] = teamIDs

	stored := decodeStoredPolicy(t, document)
	return stored
}

func decodeStoredPolicy(t *testing.T, document any) storedPolicy {
	t.Helper()
	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	var stored storedPolicy
	if err := json.Unmarshal(encoded, &stored); err != nil {
		t.Fatalf("decoding stored policy: %v", err)
	}
	return stored
}

func TestTargetFromReadsStoredAlarmsLikeTheEngine(t *testing.T) {
	cases := []struct {
		name           string
		alarm          string
		expected       targetModel
		expectsWarning bool
	}{
		{
			name:     "user alarm ignores the label Spike stamped",
			alarm:    `{"via":"sms","user":{"id":"` + testUserID + `","value":"Ada Lovelace"}}`,
			expected: newTarget(viaSMS, map[string]string{"user_id": testUserID}),
		},
		{
			name:     "schedule alarm",
			alarm:    `{"via":"phone","oncall":{"id":"` + testScheduleID + `","value":"Primary"}}`,
			expected: newTarget(viaPhone, map[string]string{"oncall_schedule_id": testScheduleID}),
		},
		{
			// Regression: a team alarm read back as a target with no
			// recipient, so the next apply rewrote it.
			name:     "team alarm ignores the team name Spike stamped",
			alarm:    `{"via":"email","team":{"id":"` + testTeamID + `","value":"Platform"}}`,
			expected: newTarget(viaEmail, map[string]string{"team_id": testTeamID}),
		},
		{
			name:     "a team named by a bare string pages nobody and reads as unset",
			alarm:    `{"via":"email","team":"` + testTeamID + `"}`,
			expected: newTarget(viaEmail, nil),
		},
		{
			name:     "schedule wins over team, as in the engine",
			alarm:    `{"via":"sms","oncall":{"id":"` + testScheduleID + `"},"team":{"id":"` + testTeamID + `"}}`,
			expected: newTarget(viaSMS, map[string]string{"oncall_schedule_id": testScheduleID}),
		},
		{
			name:     "user wins over schedule, as in the engine",
			alarm:    `{"via":"sms","user":{"id":"` + testUserID + `"},"oncall":{"id":"` + testScheduleID + `"}}`,
			expected: newTarget(viaSMS, map[string]string{"user_id": testUserID}),
		},
		{
			name:     "slack label equal to the id reads as unset",
			alarm:    `{"via":"slack","channel":{"id":"C0123","value":"C0123"},"mention":{"id":"channel","value":"channel"}}`,
			expected: newTarget(viaSlack, map[string]string{"channel_id": "C0123", "mention": "channel"}),
		},
		{
			name:     "legacy mention false means no mention",
			alarm:    `{"via":"slack","channel":{"id":"C0123","value":"#ops"},"mention":{"id":"false","value":"false"}}`,
			expected: newTarget(viaSlack, map[string]string{"channel_id": "C0123", "channel_name": "#ops"}),
		},
		{
			name:     "legacy boolean mention false means no mention",
			alarm:    `{"via":"slack","channel":{"id":"C0123","value":"#ops"},"mention":{"id":false}}`,
			expected: newTarget(viaSlack, map[string]string{"channel_id": "C0123", "channel_name": "#ops"}),
		},
		{
			name: "masked private slack channel reads its real id and name",
			alarm: `{"via":"slack","channel":{"id":"G0PRIV","value":"Ada's private channel","isPrivate":true,` +
				`"originalId":"G0PRIV","originalName":"secret-ops"}}`,
			expected: newTarget(viaSlack, map[string]string{"channel_id": "G0PRIV", "channel_name": "secret-ops"}),
		},
		{
			name:     "slack channel stored as a bare string pages nobody and reads as unset",
			alarm:    `{"via":"slack","channel":"C0123"}`,
			expected: newTarget(viaSlack, nil),
		},
		{
			name:     "msteams URL id is a webhook",
			alarm:    `{"via":"msteams","channel":{"id":"` + teamsWebhook + `","value":"Checkout Teams"}}`,
			expected: newTarget(viaMSTeams, map[string]string{"webhook_url": teamsWebhook, "channel_name": "Checkout Teams"}),
		},
		{
			name:     "msteams webhook labelled with its own URL never copies the URL into channel_name",
			alarm:    `{"via":"msteams","channel":{"id":"` + teamsWebhook + `","value":"` + teamsWebhook + `"}}`,
			expected: newTarget(viaMSTeams, map[string]string{"webhook_url": teamsWebhook}),
		},
		{
			name:     "msteams channel id with a matching legacy flag",
			alarm:    `{"via":"msteams","channel":{"id":"19:a@thread.tacv2","value":"Ops","webhook":"false"}}`,
			expected: newTarget(viaMSTeams, map[string]string{"channel_id": "19:a@thread.tacv2", "channel_name": "Ops"}),
		},
		{
			name:           "msteams legacy flag true on a channel id delivers by webhook",
			alarm:          `{"via":"msteams","channel":{"id":"19:a@thread.tacv2","value":"Ops","webhook":true}}`,
			expected:       newTarget(viaMSTeams, map[string]string{"webhook_url": "19:a@thread.tacv2", "channel_name": "Ops"}),
			expectsWarning: true,
		},
		{
			name:           "msteams legacy flag false on a URL delivers to a channel, and the URL stays hidden",
			alarm:          `{"via":"msteams","channel":{"id":"` + teamsWebhook + `","value":"Ops","webhook":"false"}}`,
			expected:       newTarget(viaMSTeams, map[string]string{"channel_id": hiddenWebhookURL, "channel_name": "Ops"}),
			expectsWarning: true,
		},
		{
			name:     "discord webhook with the dashboard's id fallback label",
			alarm:    `{"via":"discord","channel":{"id":"` + discordWebhook + `","value":"` + discordWebhook + `"}}`,
			expected: newTarget(viaDiscord, map[string]string{"webhook_url": discordWebhook}),
		},
		{
			name:     "stale mention on a Teams alarm is ignored, as the engine ignores it",
			alarm:    `{"via":"msteams","channel":{"id":"19:a@thread.tacv2"},"mention":{"id":"here"}}`,
			expected: newTarget(viaMSTeams, map[string]string{"channel_id": "19:a@thread.tacv2"}),
		},
		{
			name:     "upper-case legacy via is kept as stored so the next apply rewrites it",
			alarm:    `{"via":"SMS","user":{"id":"` + testUserID + `"}}`,
			expected: newTarget("SMS", map[string]string{"user_id": testUserID}),
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var alarm storedAlarm
			if err := json.Unmarshal([]byte(testCase.alarm), &alarm); err != nil {
				t.Fatalf("decoding alarm: %v", err)
			}
			var diagnostics diag.Diagnostics
			target := targetFrom(alarm, path.Root("steps").AtListIndex(0).AtName("targets").AtListIndex(0), &diagnostics)

			if !cmp.Equal(testCase.expected, target) {
				t.Errorf("target differs:\n%s", cmp.Diff(testCase.expected, target))
			}
			if gotWarning := diagnostics.WarningsCount() > 0; gotWarning != testCase.expectsWarning {
				t.Errorf("warning = %v, want %v (%v)", gotWarning, testCase.expectsWarning, diagnostics)
			}
			nonSensitive := target.ChannelID.ValueString() + " " + target.ChannelName.ValueString()
			for _, webhookURL := range []string{teamsWebhook, discordWebhook} {
				if strings.Contains(nonSensitive, webhookURL) {
					t.Errorf("a webhook URL, which is a secret, reached a non-sensitive attribute: %q", nonSensitive)
				}
			}
		})
	}
}

func TestHiddenWebhookURLCanNeverBeConfigured(t *testing.T) {
	// The placeholder must fail validation when copied into configuration,
	// so the plan always shows the apply that drops the legacy flag.
	var diagnostics diag.Diagnostics
	validateTarget(newTarget(viaMSTeams, map[string]string{"channel_id": hiddenWebhookURL}),
		path.Root("steps").AtListIndex(0).AtName("targets").AtListIndex(0), &diagnostics)
	if !diagnostics.HasError() {
		t.Errorf("configuration can reproduce the hidden-URL placeholder %q", hiddenWebhookURL)
	}
}

func TestEscalateAfterMinutesFromMatchesTheEngineDefault(t *testing.T) {
	cases := []struct {
		stored     string
		expected   types.Int64
		understood bool
	}{
		{stored: ``, expected: types.Int64Null(), understood: true},
		{stored: `null`, expected: types.Int64Null(), understood: true},
		{stored: `""`, expected: types.Int64Null(), understood: true},
		{stored: `0`, expected: types.Int64Null(), understood: true},     // falsy: the 10-minute default
		{stored: `"0"`, expected: types.Int64Value(0), understood: true}, // truthy: a real zero-minute wait
		{stored: `"5"`, expected: types.Int64Value(5), understood: true},
		{stored: `"10000"`, expected: types.Int64Value(10000), understood: true},
		{stored: `7`, expected: types.Int64Value(7), understood: true},
		{stored: `false`, expected: types.Int64Null(), understood: true},
		{stored: `"NaN"`, expected: types.Int64Null(), understood: false},
		{stored: `2.5`, expected: types.Int64Null(), understood: false},
		{stored: `true`, expected: types.Int64Null(), understood: false},
	}

	for _, testCase := range cases {
		minutes, understood := escalateAfterMinutesFrom(json.RawMessage(testCase.stored))
		if !minutes.Equal(testCase.expected) || understood != testCase.understood {
			t.Errorf("interval %s: got (%v, %v), want (%v, %v)",
				testCase.stored, minutes, understood, testCase.expected, testCase.understood)
		}
	}
}

func TestIntervalTextSendsZeroAsAString(t *testing.T) {
	cases := map[string]types.Int64{"": types.Int64Null(), "0": types.Int64Value(0), "15": types.Int64Value(15)}
	for expected, minutes := range cases {
		if got := intervalText(minutes); got != expected {
			t.Errorf("intervalText(%v) = %q, want %q", minutes, got, expected)
		}
	}
}

func TestTeamIDFromKeepsThePriorTeamWhileThePolicyIsInIt(t *testing.T) {
	cases := []struct {
		name            string
		storedTeamIDs   []string
		prior           types.String
		expected        types.String
		expectsWarnings bool
	}{
		{"prior team still listed", []string{otherTeamID, testTeamID}, types.StringValue(testTeamID), types.StringValue(testTeamID), false},
		{"moved out of band", []string{otherTeamID}, types.StringValue(testTeamID), types.StringValue(otherTeamID), false},
		{"imported", []string{otherTeamID, testTeamID}, types.StringNull(), types.StringValue(otherTeamID), false},
		{"in no team", []string{}, types.StringValue(testTeamID), types.StringNull(), true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var diagnostics diag.Diagnostics
			got := teamIDFrom(storedPolicy{Name: "p", TeamIDs: testCase.storedTeamIDs}, testCase.prior, &diagnostics)
			if !got.Equal(testCase.expected) {
				t.Errorf("got %v, want %v", got, testCase.expected)
			}
			if (diagnostics.WarningsCount() > 0) != testCase.expectsWarnings {
				t.Errorf("warnings: %v", diagnostics)
			}
		})
	}
}

func TestTeamIDsToSendMovesThePolicyOnlyWhenItHasToMove(t *testing.T) {
	cases := []struct {
		name          string
		planned       types.String
		prior         types.String
		storedTeamIDs []string
		expected      []string
	}{
		{
			name:    "unrelated change to a policy Spike shares between teams",
			planned: types.StringValue(testTeamID), prior: types.StringValue(testTeamID),
			storedTeamIDs: []string{testTeamID, otherTeamID},
			expected:      nil,
		},
		{
			name:    "team_id changed",
			planned: types.StringValue(otherTeamID), prior: types.StringValue(testTeamID),
			storedTeamIDs: []string{testTeamID},
			expected:      []string{otherTeamID},
		},
		{
			name:    "team_id changed to another team Spike already lists",
			planned: types.StringValue(otherTeamID), prior: types.StringValue(testTeamID),
			storedTeamIDs: []string{testTeamID, otherTeamID},
			expected:      []string{otherTeamID},
		},
		{
			name:    "moved in the dashboard since the last refresh",
			planned: types.StringValue(testTeamID), prior: types.StringValue(testTeamID),
			storedTeamIDs: []string{otherTeamID},
			expected:      []string{testTeamID},
		},
		{
			name:    "re-attaching a policy that is in no team",
			planned: types.StringValue(testTeamID), prior: types.StringNull(),
			storedTeamIDs: []string{},
			expected:      []string{testTeamID},
		},
		{
			name:    "no team to send",
			planned: types.StringNull(), prior: types.StringNull(),
			storedTeamIDs: []string{},
			expected:      nil,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := teamIDsToSend(testCase.planned, testCase.prior, testCase.storedTeamIDs)
			if !cmp.Equal(testCase.expected, got) {
				t.Errorf("got %v, want %v", got, testCase.expected)
			}
		})
	}
}

func TestPolicyStateFromNormalisesTopLevelFields(t *testing.T) {
	stored := decodeStoredPolicy(t, map[string]any{
		"_id": "65a000000000000000000001", "name": "Legacy", "desc": "", "delay": 4,
		"teams": []string{testTeamID}, "escalate": []any{},
	})
	prior := escalationPolicyModel{ArchiveReplacementPolicyID: types.StringValue("65a000000000000000000002")}

	state, diagnostics := policyStateFrom(context.Background(), stored, prior)
	requireNoErrors(t, diagnostics)

	if !state.Description.IsNull() {
		t.Errorf(`description "" should read as null, got %v`, state.Description)
	}
	if state.DelayMinutes.ValueInt64() != 4 {
		t.Errorf("delay_minutes = %v", state.DelayMinutes)
	}
	if !state.ArchiveReplacementPolicyID.Equal(prior.ArchiveReplacementPolicyID) {
		t.Errorf("archive_replacement_policy_id is state-only and must be carried over, got %v",
			state.ArchiveReplacementPolicyID)
	}
	if state.Steps.IsNull() || len(state.Steps.Elements()) != 0 {
		t.Errorf("an empty stored escalation must read as an empty list, got %v", state.Steps)
	}

	stored.Description = nil
	stored.Delay = nil
	state, _ = policyStateFrom(context.Background(), stored, prior)
	if !state.Description.IsNull() || state.DelayMinutes.ValueInt64() != 0 {
		t.Errorf("null desc and delay should read as null and 0, got %v and %v", state.Description, state.DelayMinutes)
	}
}

func TestPolicyStateFromWarnsAboutAnUnreadableInterval(t *testing.T) {
	stored := decodeStoredPolicy(t, map[string]any{
		"_id": "65a000000000000000000001", "name": "Legacy", "teams": []string{testTeamID},
		"escalate": []any{[]any{map[string]any{"via": "sms", "interval": "NaN", "user": map[string]any{"id": testUserID}}}},
	})
	_, diagnostics := policyStateFrom(context.Background(), stored, escalationPolicyModel{})
	requireNoErrors(t, diagnostics)
	if diagnostics.WarningsCount() != 1 || !strings.Contains(diagnostics[0].Detail(), "NaN") {
		t.Errorf("expected one warning quoting the stored interval, got %v", diagnostics)
	}
}

func TestNeedsAttentionWarningListsEveryIssue(t *testing.T) {
	if warnings := needsAttentionWarning(storedPolicy{Name: "Healthy"}); len(warnings) != 0 {
		t.Errorf("a healthy policy must not warn: %v", warnings)
	}

	warnings := needsAttentionWarning(storedPolicy{
		ID: "65a000000000000000000001", Name: "Checkout",
		Issues: []storedIssue{
			{Code: "USER_REMOVED", Message: "Step 1 → Ada Lovelace was removed from the team"},
			{Code: "ONCALL_DELETED"},
		},
	})
	if warnings.WarningsCount() != 1 || warnings.HasError() {
		t.Fatalf("expected a single warning, got %v", warnings)
	}
	detail := warnings[0].Detail()
	for _, expected := range []string{`"Checkout"`, "Ada Lovelace was removed", "ONCALL_DELETED"} {
		if !strings.Contains(detail, expected) {
			t.Errorf("warning %q does not mention %q", detail, expected)
		}
	}
}

func TestPrivateSlackChannelsInSeesThroughTheMask(t *testing.T) {
	stored := decodeStoredPolicy(t, map[string]any{
		"_id": "65a000000000000000000001", "teams": []string{testTeamID},
		"escalate": []any{[]any{
			map[string]any{"via": "slack", "alertCreatedBy": map[string]any{"firstName": "Ada"},
				"channel": map[string]any{"id": "G0PRIV", "value": "Ada's private channel", "isPrivate": true,
					"originalId": "G0PRIV", "originalName": "secret-ops"}},
			map[string]any{"via": "slack", "channel": map[string]any{"id": "C0PUBLIC", "value": "#ops"}},
			map[string]any{"via": "msteams", "channel": map[string]any{"id": "19:x", "isPrivate": true}},
		}},
	})

	channels := privateSlackChannelsIn(stored)
	expected := privateSlackChannels{"G0PRIV": {AlertCreatedBy: json.RawMessage(`{"firstName":"Ada"}`)}}
	if !cmp.Equal(expected, channels) {
		t.Fatalf("private channels differ:\n%s", cmp.Diff(expected, channels))
	}
}

func TestStoredTextAcceptsAnyScalar(t *testing.T) {
	cases := map[string]storedText{`"C0123"`: "C0123", `42`: "42", `false`: "false", `null`: "", `{"a":1}`: "", `[1]`: ""}
	for input, expected := range cases {
		var text storedText
		if err := json.Unmarshal([]byte(input), &text); err != nil || text != expected {
			t.Errorf("%s decoded to %q (%v), want %q", input, text, err, expected)
		}
	}
}

func requireSameJSON(t *testing.T, expected, actual string) {
	t.Helper()
	var expectedValue, actualValue any
	if err := json.Unmarshal([]byte(expected), &expectedValue); err != nil {
		t.Fatalf("expected JSON is invalid: %v", err)
	}
	if err := json.Unmarshal([]byte(actual), &actualValue); err != nil {
		t.Fatalf("actual JSON is invalid: %v", err)
	}
	if !cmp.Equal(expectedValue, actualValue) {
		t.Errorf("JSON differs (-expected +actual):\n%s", cmp.Diff(expectedValue, actualValue))
	}
}
