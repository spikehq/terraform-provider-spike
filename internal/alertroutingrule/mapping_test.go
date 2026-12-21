package alertroutingrule

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

const (
	platformTeam = "64a000000000000000000011"
	paymentsTeam = "64a000000000000000000012"
	integrationA = "65000000000000000000000a"
	integrationB = "65000000000000000000000b"
	serviceA     = "65000000000000000000005a"
	userAda      = "64a000000000000000000021"
	scheduleA    = "66000000000000000000000a"
)

func text(value string) *string { return &value }

// oneBranch is the branches of a rule in the one-branch form.
func oneBranch(groups [][]ruleCondition, actions []ruleAction) []ruleBranch {
	return []ruleBranch{{ConditionGroups: groups, Actions: actions}}
}
func number(value int64) *int64 { return &value }
func flag(value bool) *bool     { return &value }

func assertJSON(t *testing.T, got any, want string) {
	t.Helper()
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var gotValue, wantValue any
	if err := json.Unmarshal(encoded, &gotValue); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatalf("bad expectation: %v", err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("\n got  %s\n want %s", encoded, want)
	}
}

func TestRequestBodyFromRule(t *testing.T) {
	everyIncident := [][]ruleCondition{{{Type: conditionAllIncidents}}}
	suppress := []ruleAction{{Type: actionSuppressIncident}}

	cases := []struct {
		name string
		rule rule
		want string
	}{
		{
			name: "a rule for every integration sends empty arrays and no services",
			rule: rule{TeamID: platformTeam, Name: "All", ServiceIDs: []string{serviceA},
				Branches: oneBranch(everyIncident, suppress)},
			want: `{"name": "All", "desc": "", "teams": ["64a000000000000000000011"], "appliesToAll": true,
				"integrations": [], "services": [],
				"conditions": [[{"conditionType": "allIncidents"}]], "actions": [{"actionType": "suppressIncident"}]}`,
		},
		{
			name: "a custom scope is sorted and deduplicated",
			rule: rule{TeamID: platformTeam, Name: "Some", Description: text("Why"),
				IntegrationIDs: []string{integrationB, integrationA, integrationB}, ServiceIDs: []string{serviceA},
				Branches: oneBranch(everyIncident, suppress)},
			want: `{"name": "Some", "desc": "Why", "teams": ["64a000000000000000000011"], "appliesToAll": false,
				"integrations": ["65000000000000000000000a", "65000000000000000000000b"],
				"services": ["65000000000000000000005a"],
				"conditions": [[{"conditionType": "allIncidents"}]], "actions": [{"actionType": "suppressIncident"}]}`,
		},
		{
			name: "each condition sends only its own keys, text as a string and days sorted",
			rule: rule{TeamID: platformTeam, Name: "Conditions", Branches: oneBranch([][]ruleCondition{
				{
					{Type: conditionIncidentDetails, Comparator: text("greaterThan"), Keypair: text("cpu"), Text: text("90")},
					{Type: conditionIncidentDays, Days: []int64{5, 1, 1}},
				},
				{
					{Type: conditionSuppressedInTimeframe, Occurrences: number(3), TimeframeMinutes: number(10)},
					{Type: conditionIncidentTiming, Start: text("22:00"), End: text("06:00"), Timezone: text("Asia/Kolkata")},
				},
			}, suppress)},
			want: `{"name": "Conditions", "desc": "", "teams": ["64a000000000000000000011"], "appliesToAll": true,
				"integrations": [], "services": [],
				"conditions": [
					[{"conditionType": "incidentDetails", "comparator": "greaterThan", "keypair": "cpu", "text": "90"},
					 {"conditionType": "incidentDays", "days": [1, 5]}],
					[{"conditionType": "suppressedInTimeframe", "occurrences": 3, "timeframe": 10},
					 {"conditionType": "incidentTiming", "start": "22:00", "end": "06:00", "timezone": "Asia/Kolkata"}]
				],
				"actions": [{"actionType": "suppressIncident"}]}`,
		},
		{
			// The conditions that read the rota, with the keys Spike's
			// condition engine reads.
			// A count of 0 is sent: it is how "nobody is on call" is written.
			name: "on-call conditions send the engine's keys, a person's scope from whether a schedule is named",
			rule: rule{TeamID: platformTeam, Name: "Rota", Branches: oneBranch([][]ruleCondition{
				{{Type: conditionOncallCount, TeamID: text(platformTeam), Comparator: text("equals"), Count: number(0)}},
				{{Type: conditionOncallCount, TeamID: text(platformTeam), OncallScheduleID: text(scheduleA),
					Comparator: text("greaterThanOrEqual"), Count: number(2)}},
				{{Type: conditionOncallPerson, UserID: text(userAda), State: text("notOnCall")}},
				{{Type: conditionOncallPerson, UserID: text(userAda), State: text("onCall"), TeamID: text(platformTeam),
					OncallScheduleID: text(scheduleA)}},
				{{Type: conditionOncallOverride, TeamID: text(platformTeam), OncallScheduleID: text(scheduleA)}},
				{{Type: conditionOncallPaused, TeamID: text(platformTeam), OncallScheduleID: text(scheduleA)}},
			}, suppress)},
			want: `{"name": "Rota", "desc": "", "teams": ["64a000000000000000000011"], "appliesToAll": true,
				"integrations": [], "services": [],
				"conditions": [
					[{"conditionType": "oncallCount", "team": "64a000000000000000000011", "comparator": "equals", "count": 0}],
					[{"conditionType": "oncallCount", "team": "64a000000000000000000011", "oncall": "` + scheduleA + `",
					  "comparator": "greaterThanOrEqual", "count": 2}],
					[{"conditionType": "oncallPerson", "user": "64a000000000000000000021", "state": "notOnCall", "scopeKind": "org"}],
					[{"conditionType": "oncallPerson", "user": "64a000000000000000000021", "state": "onCall", "scopeKind": "oncall",
					  "team": "64a000000000000000000011", "oncall": "` + scheduleA + `"}],
					[{"conditionType": "oncallOverride", "team": "64a000000000000000000011", "oncall": "` + scheduleA + `"}],
					[{"conditionType": "oncallPaused", "team": "64a000000000000000000011", "oncall": "` + scheduleA + `"}]
				],
				"actions": [{"actionType": "suppressIncident"}]}`,
		},
		{
			name: "actions use the engine's keys and send_alert travels as a string only when set",
			rule: rule{TeamID: platformTeam, Name: "Actions", Branches: oneBranch(everyIncident, []ruleAction{
				{Type: actionAcknowledgeIncident, SendAlert: flag(true)},
				{Type: actionResolveIncident, SendAlert: flag(false)},
				{Type: actionAcknowledgeIncident},
				{Type: actionReassignIncident, UserID: text(userAda)},
				{Type: actionRouteToOtherTeam, DestinationTeamID: text(paymentsTeam), DestinationIntegrationID: text(integrationB)},
				{Type: actionTimerResolve, After: number(90), Unit: text("minutes")},
			})},
			want: `{"name": "Actions", "desc": "", "teams": ["64a000000000000000000011"], "appliesToAll": true,
				"integrations": [], "services": [],
				"conditions": [[{"conditionType": "allIncidents"}]],
				"actions": [
					{"actionType": "acknowledgeIncident", "sendAlert": "true"},
					{"actionType": "resolveIncident", "sendAlert": "false"},
					{"actionType": "acknowledgeIncident"},
					{"actionType": "reassignIncident", "user": "64a000000000000000000021"},
					{"actionType": "routeToOtherTeam", "destinationTeam": "64a000000000000000000012",
					 "destinationIntegration": "65000000000000000000000b"},
					{"actionType": "timerResolve", "time": 90, "unit": "minutes"}
				]}`,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			assertJSON(t, requestBodyFromRule(testCase.rule), testCase.want)
		})
	}
}

func TestSameSettingsIgnoresOnlyEnabled(t *testing.T) {
	base := rule{TeamID: platformTeam, Name: "Rule", IntegrationIDs: []string{integrationA, integrationB},
		Branches: oneBranch([][]ruleCondition{{{Type: conditionIncidentDays, Days: []int64{1, 2}}}},
			[]ruleAction{{Type: actionSuppressIncident}})}

	toggled := base
	toggled.Enabled = !base.Enabled
	if !sameSettings(base, toggled) {
		t.Fatal("rules differing only in enabled should have the same settings")
	}

	reordered := base
	reordered.IntegrationIDs = []string{integrationB, integrationA}
	if !sameSettings(base, reordered) {
		t.Fatal("integration order is not a setting")
	}

	renamed := base
	renamed.Name = "Renamed"
	if sameSettings(base, renamed) {
		t.Fatal("a new name is a settings change")
	}

	// A custom scope whose integrations were all deleted matches nothing;
	// going back to every integration must still be sent.
	emptiedScope := base
	emptiedScope.IntegrationIDs = []string{}
	everyIntegration := base
	everyIntegration.IntegrationIDs = nil
	if sameSettings(everyIntegration, emptiedScope) {
		t.Fatal("an emptied custom scope is not the same as every integration")
	}
}

func TestModelRoundTripKeepsNullAndEmptyApart(t *testing.T) {
	ctx := context.Background()
	original := rule{
		TeamID:         platformTeam,
		Name:           "Round trip",
		Description:    text("Kept"),
		Enabled:        true,
		IntegrationIDs: []string{},
		Branches: oneBranch([][]ruleCondition{
			{{Type: conditionIncidentDays, Days: []int64{0, 6}, Timezone: text("Europe/Berlin")}},
			{{Type: conditionIncidentMessage, Comparator: text("contains"), Text: text("disk")}},
		}, []ruleAction{
			{Type: actionAcknowledgeIncident, SendAlert: flag(false)},
			{Type: actionResolveIncident},
			{Type: actionTimerResolve, After: number(2), Unit: text("days")},
		}),
		Version: number(3),
	}

	model, diagnostics := modelFromRule(ctx, "65000000000000000000abcd", original)
	if diagnostics.HasError() {
		t.Fatal(diagnostics)
	}
	if model.IntegrationIDs.IsNull() || !model.ServiceIDs.IsNull() {
		t.Fatalf("an empty scope must stay an empty set and absent services null, got %s and %s",
			model.IntegrationIDs, model.ServiceIDs)
	}

	roundTripped, diagnostics := ruleFromModel(ctx, model)
	if diagnostics.HasError() {
		t.Fatal(diagnostics)
	}
	if !reflect.DeepEqual(roundTripped, original) {
		t.Fatalf("round trip changed the rule:\n got  %+v\n want %+v", roundTripped, original)
	}
}

// storedDocument builds the GET response body around conditions and actions.
func storedDocument(conditions, actions string) string {
	return `{"_id": "65000000000000000000abcd", "name": "Stored", "enabled": true, "allIntegrations": true,
		"org": "64a000000000000000000001", "teams": [{"_id": "64a000000000000000000011", "name": "Platform"}],
		"integrations": [], "services": [], "conditions": ` + conditions + `, "actions": ` + actions + `}`
}

func decodeStored(t *testing.T, document string) storedRule {
	t.Helper()
	var stored storedRule
	if err := json.Unmarshal([]byte(document), &stored); err != nil {
		t.Fatal(err)
	}
	return stored
}

func TestRuleFromStoredReadsTheRuleAsTheEngineDoes(t *testing.T) {
	const suppressAction = `[{"actionType": "suppressIncident"}]`
	const everyIncident = `[[{"conditionType": "allIncidents"}]]`

	cases := []struct {
		name         string
		document     string
		priorTeamID  string
		wantRule     func(*rule)
		wantWarnings int
	}{
		{
			name: "rules for every integration ignore the stale arrays Spike keeps",
			document: `{"_id": "65000000000000000000abcd", "name": "Stale", "desc": "", "allIntegrations": true,
				"teams": ["64a000000000000000000011"],
				"integrations": [{"_id": "65000000000000000000000a", "token": "secret"}],
				"services": [{"_id": "65000000000000000000005a"}],
				"conditions": ` + everyIncident + `, "actions": ` + suppressAction + `}`,
			wantRule: func(expected *rule) { expected.Name = "Stale" },
		},
		{
			name: "a custom scope reads populated references as sorted ids",
			document: `{"_id": "65000000000000000000abcd", "name": "Custom", "desc": "Why", "enabled": false,
				"allIntegrations": false, "teams": [{"_id": "64a000000000000000000011"}],
				"integrations": [{"_id": "65000000000000000000000b"}, {"_id": "65000000000000000000000a"}],
				"services": [],
				"conditions": ` + everyIncident + `, "actions": ` + suppressAction + `}`,
			wantRule: func(expected *rule) {
				expected.Name = "Custom"
				expected.Description = text("Why")
				expected.Enabled = false
				expected.IntegrationIDs = []string{integrationA, integrationB}
			},
		},
		{
			name: "a custom scope whose integrations were deleted matches nothing",
			document: `{"_id": "65000000000000000000abcd", "name": "Orphaned", "allIntegrations": false,
				"teams": [{"_id": "64a000000000000000000011"}], "integrations": [], "services": [],
				"conditions": ` + everyIncident + `, "actions": ` + suppressAction + `}`,
			wantRule: func(expected *rule) {
				expected.Name = "Orphaned"
				expected.IntegrationIDs = []string{}
			},
		},
		{
			name: "the team in state is kept while the rule still lists it",
			document: `{"_id": "65000000000000000000abcd", "name": "Shared", "teams": [{"_id": "64a000000000000000000011"},
				{"_id": "64a000000000000000000012"}], "conditions": ` + everyIncident + `, "actions": ` + suppressAction + `}`,
			priorTeamID: paymentsTeam,
			wantRule: func(expected *rule) {
				expected.Name = "Shared"
				expected.TeamID = paymentsTeam
			},
		},
		{
			name: "dashboard spellings become the canonical ones",
			document: storedDocument(`[
				[{"conditionType": "incidentMessage", "comparator": "does not contain", "text": "test", "_uid": "c1"}],
				[{"conditionType": "incidentDetails", "comparator": "regex-match", "keypair": "env", "text": "prod.*"}],
				[{"conditionType": "incidentDayOfWeek", "days": ["1", 5, "5", "7x", "x"], "timezone": ""}],
				[{"conditionType": "incidentOccurrenceTimeframe", "occurrences": "10", "timeframe": 60.0}],
				[{"conditionType": "priority", "priority": "p1", "text": "left over by the dashboard"}]
			]`, suppressAction),
			wantRule: func(expected *rule) {
				expected.Branches[0].ConditionGroups = [][]ruleCondition{
					{{Type: conditionIncidentMessage, Comparator: text("doesNotContain"), Text: text("test")}},
					{{Type: conditionIncidentDetails, Comparator: text("regexMatch"), Keypair: text("env"), Text: text("prod.*")}},
					{{Type: conditionIncidentDays, Days: []int64{1, 5, 7}}},
					{{Type: conditionIncidentOccurrenceTimeframe, Occurrences: number(10), TimeframeMinutes: number(60)}},
					{{Type: conditionPriority, Priority: text("p1")}},
				}
			},
		},
		{
			name: "comparators the engine rejects are kept so Terraform can correct them",
			document: storedDocument(`[[{"conditionType": "incidentMessage", "comparator": "startWith", "text": "db"}]]`,
				suppressAction),
			wantRule: func(expected *rule) {
				expected.Branches[0].ConditionGroups = [][]ruleCondition{
					{{Type: conditionIncidentMessage, Comparator: text("startWith"), Text: text("db")}},
				}
			},
		},
		{
			name: "null entries are skipped and a group of nothing matches every incident",
			document: storedDocument(`[
				[{"conditionType": "severity", "severity": "sev1"}, null, {"conditionType": ""}],
				[null],
				[]
			]`, suppressAction),
			wantRule: func(expected *rule) {
				expected.Branches[0].ConditionGroups = [][]ruleCondition{
					{{Type: conditionSeverity, Severity: text("sev1")}},
					{{Type: conditionAllIncidents}},
					{{Type: conditionAllIncidents}},
				}
			},
		},
		{
			name: "allIncidents overrides the conditions before it",
			document: storedDocument(`[
				[{"conditionType": "priority", "priority": "p1"}, {"conditionType": "allIncidents"}],
				[{"conditionType": "priority", "priority": "p2"}, {"conditionType": "allIncidents"}, {"conditionType": "severity", "severity": "sev3"}]
			]`, suppressAction),
			wantRule: func(expected *rule) {
				expected.Branches[0].ConditionGroups = [][]ruleCondition{
					{{Type: conditionAllIncidents}},
					{{Type: conditionSeverity, Severity: text("sev3")}},
				}
			},
		},
		{
			// The engine's text.trim() throws on a number, so the whole rule
			// never matches. Unset differs from every valid configuration, so
			// the next plan rewrites the text as a string.
			name: "text stored as a number reads as unset, with a warning, so Terraform rewrites it",
			document: storedDocument(`[
				[{"conditionType": "incidentDetails", "comparator": "greater than", "keypair": "cpu", "text": 90.5}],
				[{"conditionType": "incidentMessage", "comparator": "equals", "text": 404}]
			]`, suppressAction),
			wantRule: func(expected *rule) {
				expected.Branches[0].ConditionGroups = [][]ruleCondition{
					{{Type: conditionIncidentDetails, Comparator: text("greaterThan"), Keypair: text("cpu")}},
					{{Type: conditionIncidentMessage, Comparator: text("equals")}},
				}
			},
			wantWarnings: 2,
		},
		{
			name: "numeric-looking text stored as a string is kept",
			document: storedDocument(`[[{"conditionType": "incidentDetails", "comparator": "lessThan", "keypair": "cpu", "text": "90.5"}]]`,
				suppressAction),
			wantRule: func(expected *rule) {
				expected.Branches[0].ConditionGroups = [][]ruleCondition{
					{{Type: conditionIncidentDetails, Comparator: text("lessThan"), Keypair: text("cpu"), Text: text("90.5")}},
				}
			},
		},
		{
			// The dashboard stores a name beside each id, an empty
			// string for an id it does not need, the team it was in even at
			// organisation scope, and the count as whatever the input held.
			name: "on-call conditions read the dashboard's rows the way the engine evaluates them",
			document: storedDocument(`[
				[{"conditionType": "oncallCount", "team": "64a000000000000000000011", "teamName": "Platform",
				  "oncall": "", "oncallName": "", "comparator": "equals", "count": "0"}],
				[{"conditionType": "oncallPerson", "user": "64a000000000000000000021", "userName": "Ada",
				  "state": "notOnCall", "scopeKind": "org", "team": "64a000000000000000000011", "oncall": ""}],
				[{"conditionType": "oncallPerson", "user": "64a000000000000000000021", "state": "onCall",
				  "scopeKind": "oncall", "team": "64a000000000000000000011", "oncall": "`+scheduleA+`"}],
				[{"conditionType": "oncallOverride", "team": "64a000000000000000000011", "oncall": "`+scheduleA+`"}],
				[{"conditionType": "oncallPaused", "team": "64a000000000000000000011", "teamName": "Platform",
				  "oncall": "`+scheduleA+`", "oncallName": "Primary"}]
			]`, suppressAction),
			wantRule: func(expected *rule) {
				expected.Branches[0].ConditionGroups = [][]ruleCondition{
					{{Type: conditionOncallCount, TeamID: text(platformTeam), Comparator: text("equals"), Count: number(0)}},
					{{Type: conditionOncallPerson, UserID: text(userAda), State: text("notOnCall")}},
					{{Type: conditionOncallPerson, UserID: text(userAda), State: text("onCall"), TeamID: text(platformTeam),
						OncallScheduleID: text(scheduleA)}},
					{{Type: conditionOncallOverride, TeamID: text(platformTeam), OncallScheduleID: text(scheduleA)}},
					{{Type: conditionOncallPaused, TeamID: text(platformTeam), OncallScheduleID: text(scheduleA)}},
				}
			},
		},
		{
			// The engine answers false for a count it cannot read as a whole
			// number, and for a person whose scope it does not know or whose
			// schedule scope names no schedule, and reads an id that is not
			// one as naming nobody. Unset differs from every valid
			// configuration, so the next plan rewrites them.
			name: "on-call conditions the engine never matches read as unset, with a warning",
			document: storedDocument(`[
				[{"conditionType": "oncallCount", "team": "64a000000000000000000011", "comparator": "equals", "count": ""}],
				[{"conditionType": "oncallCount", "team": "64a000000000000000000011", "comparator": "equals", "count": 1.5}],
				[{"conditionType": "oncallPerson", "user": "64a000000000000000000021", "state": "onCall", "scopeKind": "team"}],
				[{"conditionType": "oncallPerson", "user": "64a000000000000000000021", "state": "onCall", "scopeKind": "oncall",
				  "team": "64a000000000000000000011", "oncall": ""}],
				[{"conditionType": "oncallPaused", "team": {"_id": "64a000000000000000000011"}, "oncall": "`+scheduleA+`"}]
			]`, suppressAction),
			wantRule: func(expected *rule) {
				expected.Branches[0].ConditionGroups = [][]ruleCondition{
					{{Type: conditionOncallCount, TeamID: text(platformTeam), Comparator: text("equals")}},
					{{Type: conditionOncallCount, TeamID: text(platformTeam), Comparator: text("equals")}},
					{{Type: conditionOncallPerson, UserID: text(userAda)}},
					{{Type: conditionOncallPerson, UserID: text(userAda), TeamID: text(platformTeam)}},
					{{Type: conditionOncallPaused, OncallScheduleID: text(scheduleA)}},
				}
			},
			wantWarnings: 5,
		},
		{
			// JavaScript property names are case-sensitive; encoding/json's
			// default matching is not.
			name: "stored keys are matched exactly, as the engine reads them",
			document: storedDocument(`[[{"conditionType": "priority", "Priority": "p1"}, {"ConditionType": "severity"}]]`,
				`[{"actionType": "priority", "PRIORITY": "p2"}]`),
			wantRule: func(expected *rule) {
				expected.Branches[0].ConditionGroups = [][]ruleCondition{{{Type: conditionPriority}}}
				expected.Branches[0].Actions = []ruleAction{{Type: actionPriority}}
			},
		},
		{
			name:     "a count that is not a whole number reads as unset, with a warning",
			document: storedDocument(`[[{"conditionType": "incidentSuppressed", "occurrences": "lots"}]]`, suppressAction),
			wantRule: func(expected *rule) {
				expected.Branches[0].ConditionGroups = [][]ruleCondition{{{Type: conditionIncidentSuppressed}}}
			},
			wantWarnings: 1,
		},
		{
			name: "sendAlert alerts only as the string true, and absent stays unset",
			document: storedDocument(everyIncident, `[
				{"actionType": "acknowledgeIncident", "sendAlert": "true"},
				{"actionType": "acknowledgeIncident", "sendAlert": true},
				{"actionType": "resolveIncident", "sendAlert": "false"},
				{"actionType": "resolveIncident"},
				{"actionType": "resolveIncident", "sendAlert": null}
			]`),
			wantRule: func(expected *rule) {
				expected.Branches[0].Actions = []ruleAction{
					{Type: actionAcknowledgeIncident, SendAlert: flag(true)},
					{Type: actionAcknowledgeIncident, SendAlert: flag(false)},
					{Type: actionResolveIncident, SendAlert: flag(false)},
					{Type: actionResolveIncident},
					{Type: actionResolveIncident},
				}
			},
		},
		{
			name: "actions keep only the keys the engine reads",
			document: storedDocument(everyIncident, `[
				{"actionType": "reassignIncident", "user": "64a000000000000000000021", "reassignTo": "x", "name": "Ada Lovelace"},
				{"actionType": "routeToOtherTeam", "destinationTeam": "64a000000000000000000012",
				 "destinationIntegration": "65000000000000000000000b", "destinationTeamName": "Payments"},
				{"actionType": "timerResolve", "time": "45", "unit": "minutes", "_uid": "a1"},
				{"actionType": "priority", "priority": "p3", "severity": "sev1"}
			]`),
			wantRule: func(expected *rule) {
				expected.Branches[0].Actions = []ruleAction{
					{Type: actionReassignIncident, UserID: text(userAda)},
					{Type: actionRouteToOtherTeam, DestinationTeamID: text(paymentsTeam), DestinationIntegrationID: text(integrationB)},
					{Type: actionTimerResolve, After: number(45), Unit: text("minutes")},
					{Type: actionPriority, Priority: text("p3")},
				}
			},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			expected := rule{
				TeamID:  platformTeam,
				Name:    "Stored",
				Enabled: true,
				Branches: oneBranch([][]ruleCondition{{{Type: conditionAllIncidents}}},
					[]ruleAction{{Type: actionSuppressIncident}}),
			}
			testCase.wantRule(&expected)

			got, warnings, err := ruleFromStored(decodeStored(t, testCase.document), testCase.priorTeamID)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, expected) {
				t.Fatalf("\n got  %+v\n want %+v", got, expected)
			}
			if len(warnings) != testCase.wantWarnings {
				t.Fatalf("expected %d warnings, got %q", testCase.wantWarnings, warnings)
			}
		})
	}
}

func TestRuleFromStoredRefusesWhatItCannotRepresent(t *testing.T) {
	const suppressAction = `[{"actionType": "suppressIncident"}]`
	const everyIncident = `[[{"conditionType": "allIncidents"}]]`

	cases := []struct {
		name        string
		document    string
		priorTeamID string
		wantError   string
	}{
		{"unknown condition type", storedDocument(`[[{"conditionType": "incidentColour"}]]`, suppressAction),
			"", `condition type "incidentColour"`},
		{"condition type that is not a name", storedDocument(`[[{"conditionType": 7}]]`, suppressAction),
			"", `type is 7 rather than a name`},
		{"null group", storedDocument(`[[{"conditionType": "allIncidents"}], null]`, suppressAction),
			"", `condition group 2 is not a list`},
		{"conditions that are not a list", storedDocument(`{"conditionType": "allIncidents"}`, suppressAction),
			"", `not a list of condition groups`},
		{"no condition groups", storedDocument(`[]`, suppressAction), "", `no condition groups`},
		{"playbook action", storedDocument(everyIncident, `[{"actionType": "executePlaybook", "playbook": "x"}]`),
			"", `runs a playbook`},
		{"unknown action type", storedDocument(everyIncident, `[{"actionType": "pageTheCEO"}]`),
			"", `type "pageTheCEO"`},
		{"action without a type", storedDocument(everyIncident, `[{"priority": "p1"}]`), "", `has no type`},
		{"responder that is a user and a schedule", storedDocument(everyIncident,
			`[{"actionType": "reassignIncident", "user": "`+userAda+`", "oncall": "`+scheduleA+`"}]`),
			"", `adds both a user and an on-call schedule`},
		{"responder team without a user", storedDocument(everyIncident,
			`[{"actionType": "reassignIncident", "team": "`+paymentsTeam+`"}]`), "", `but no user`},
		{"responder schedule stored as a document", storedDocument(everyIncident,
			`[{"actionType": "reassignIncident", "oncall": {"_id": "`+scheduleA+`"}}]`), "", `names its on-call schedule as`},
		{"null action", storedDocument(everyIncident, `[null]`), "", `action 1 is empty`},
		{"no team on import", `{"_id": "65000000000000000000abcd", "teams": [], "conditions": ` + everyIncident +
			`, "actions": ` + suppressAction + `}`, "", `belongs to no team`},
		// The dashboard can scope a rule to services alone; the API-key path
		// turns that scope into every integration.
		{"scope of services only", `{"_id": "65000000000000000000abcd", "allIntegrations": false,
			"teams": ["64a000000000000000000011"], "integrations": [], "services": [{"_id": "65000000000000000000005a"}],
			"conditions": ` + everyIncident + `, "actions": ` + suppressAction + `}`, "", `applies to services only`},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, _, err := ruleFromStored(decodeStored(t, testCase.document), testCase.priorTeamID)
			if err == nil || !strings.Contains(err.Error(), testCase.wantError) {
				t.Fatalf("expected an error containing %q, got %v", testCase.wantError, err)
			}
			var unsupportedRule unsupportedRuleError
			if !errors.As(err, &unsupportedRule) {
				t.Fatalf("expected an unsupportedRuleError, got %T", err)
			}
		})
	}
}

// Regression: reassignIncident was read through its user alone, so a
// responder saved as { oncall } read back as "no user" and the next apply
// overwrote it without the plan showing the schedule.
func TestRuleFromStoredReadsEveryResponderShape(t *testing.T) {
	const everyIncident = `[[{"conditionType": "allIncidents"}]]`
	cases := []struct {
		name   string
		action string
		want   ruleAction
	}{
		{"a user, as every client has always saved it", `{"actionType": "reassignIncident", "user": "` + userAda + `"}`,
			ruleAction{Type: actionReassignIncident, UserID: text(userAda)}},
		{"a user added through a team", `{"actionType": "reassignIncident", "user": "` + userAda + `", "team": "` +
			platformTeam + `", "name": "Ada Lovelace"}`,
			ruleAction{Type: actionReassignIncident, UserID: text(userAda), TeamID: text(platformTeam)}},
		{"another team's on-call", `{"actionType": "reassignIncident", "oncall": "` + scheduleA + `", "name": "Primary"}`,
			ruleAction{Type: actionReassignIncident, OncallScheduleID: text(scheduleA)}},
		{"empty values name nobody, as in Spike", `{"actionType": "reassignIncident", "user": "` + userAda +
			`", "oncall": "", "team": null}`,
			ruleAction{Type: actionReassignIncident, UserID: text(userAda)}},
		{"nobody at all reads as unset, so the plan shows the responder being written",
			`{"actionType": "reassignIncident"}`, ruleAction{Type: actionReassignIncident}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			stored := decodeStored(t, storedDocument(everyIncident, "["+testCase.action+"]"))
			current, warnings, err := ruleFromStored(stored, "")
			if err != nil || len(warnings) > 0 {
				t.Fatalf("unexpected error %v or warnings %v", err, warnings)
			}
			if !reflect.DeepEqual(current.Branches[0].Actions, []ruleAction{testCase.want}) {
				t.Fatalf("got %+v, want %+v", current.Branches[0].Actions, testCase.want)
			}

			// What was read is what is written back.
			encoded, err := json.Marshal(requestBodyFromRule(current).Actions)
			if err != nil {
				t.Fatal(err)
			}
			reread := decodeStored(t, storedDocument(everyIncident, string(encoded)))
			roundTripped, _, err := ruleFromStored(reread, "")
			if err != nil || !reflect.DeepEqual(roundTripped.Branches[0].Actions, current.Branches[0].Actions) {
				t.Fatalf("round trip through %s gave %+v, %v", encoded, roundTripped.Branches[0].Actions, err)
			}
		})
	}
}

func TestRuleFromStoredReadsAPageAsSpikePagesIt(t *testing.T) {
	const everyIncident = `[[{"conditionType": "allIncidents"}]]`
	cases := []struct {
		name   string
		action string
		want   ruleAction
	}{
		{
			name: "every kind, with the dashboard's display keys ignored",
			action: `{"actionType": "pageTargets", "name": "Page", "targets": [
				{"kind": "user", "id": "` + userAda + `", "team": "` + platformTeam + `", "value": "Ada"},
				{"kind": "oncall", "id": "` + scheduleA + `"},
				{"kind": "team_members", "id": "` + paymentsTeam + `"},
				{"kind": "team_oncall", "id": "` + platformTeam + `"},
				{"kind": "everyone"}]}`,
			want: ruleAction{Type: actionPageTargets, Targets: []ruleTarget{
				{Kind: targetKindEveryone},
				{Kind: targetKindOncall, ID: text(scheduleA)},
				{Kind: targetKindTeamMembers, ID: text(paymentsTeam)},
				{Kind: targetKindTeamOncall, ID: text(platformTeam)},
				{Kind: targetKindUser, ID: text(userAda), TeamID: text(platformTeam)},
			}},
		},
		{
			name: "values Spike ignores are ignored, and duplicates are paged once",
			action: `{"actionType": "pageTargets", "targets": [
				{"kind": "everyone", "id": "` + userAda + `"},
				{"kind": "team_members", "id": "` + paymentsTeam + `", "team": "` + platformTeam + `"},
				{"kind": "team_members", "id": "` + paymentsTeam + `"}]}`,
			want: ruleAction{Type: actionPageTargets, Targets: []ruleTarget{
				{Kind: targetKindEveryone},
				{Kind: targetKindTeamMembers, ID: text(paymentsTeam)},
			}},
		},
		{
			name:   "no via",
			action: `{"actionType": "pageTargets", "targets": [{"kind": "everyone"}]}`,
			want:   ruleAction{Type: actionPageTargets, Targets: []ruleTarget{{Kind: targetKindEveryone}}},
		},
		// Regression: Spike keeps a pageTargets via as sent and no longer
		// checks it, so a rule another client saved can
		// carry any via. The provider read via strictly and refused such a
		// rule as one it cannot manage; it now ignores via, as Spike does.
		{
			name:   "a via Spike ignores, of any shape",
			action: `{"actionType": "pageTargets", "via": ["slack", "push"], "targets": [{"kind": "everyone"}]}`,
			want:   ruleAction{Type: actionPageTargets, Targets: []ruleTarget{{Kind: targetKindEveryone}}},
		},
		{
			name:   "a via that is not a list",
			action: `{"actionType": "pageTargets", "via": "phone", "targets": [{"kind": "everyone"}]}`,
			want:   ruleAction{Type: actionPageTargets, Targets: []ruleTarget{{Kind: targetKindEveryone}}},
		},
		{
			name:   "an empty via",
			action: `{"actionType": "pageTargets", "via": [], "targets": [{"kind": "everyone"}]}`,
			want:   ruleAction{Type: actionPageTargets, Targets: []ruleTarget{{Kind: targetKindEveryone}}},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			current, warnings, err := ruleFromStored(decodeStored(t, storedDocument(everyIncident, "["+testCase.action+"]")), "")
			if err != nil || len(warnings) > 0 {
				t.Fatalf("unexpected error %v or warnings %v", err, warnings)
			}
			if !reflect.DeepEqual(current.Branches[0].Actions, []ruleAction{testCase.want}) {
				t.Fatalf("got %+v, want %+v", current.Branches[0].Actions, testCase.want)
			}

			// What was read is what is written back, without the via Spike ignores.
			encoded, err := json.Marshal(requestBodyFromRule(current).Actions)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), `"via"`) {
				t.Fatalf("via must never be sent, got %s", encoded)
			}
			roundTripped, _, err := ruleFromStored(decodeStored(t, storedDocument(everyIncident, string(encoded))), "")
			if err != nil || !reflect.DeepEqual(roundTripped.Branches[0].Actions, current.Branches[0].Actions) {
				t.Fatalf("round trip through %s gave %+v, %v", encoded, roundTripped.Branches[0].Actions, err)
			}
		})
	}
}

func TestModelRoundTripKeepsAPagesTargets(t *testing.T) {
	ctx := context.Background()
	page := rule{TeamID: platformTeam, Name: "Page", Enabled: true,
		Branches: oneBranch([][]ruleCondition{{{Type: conditionAllIncidents}}}, []ruleAction{
			{Type: actionPageTargets, Targets: []ruleTarget{{Kind: targetKindEveryone}}},
			{Type: actionPageTargets, Targets: []ruleTarget{
				{Kind: targetKindOncall, ID: text(scheduleA)}, {Kind: targetKindUser, ID: text(userAda)},
			}},
			{Type: actionPriority, Priority: text("p1")},
		})}
	model, diagnostics := modelFromRule(ctx, "65000000000000000000abcd", page)
	if diagnostics.HasError() {
		t.Fatal(diagnostics)
	}
	back, diagnostics := ruleFromModel(ctx, model)
	if diagnostics.HasError() {
		t.Fatal(diagnostics)
	}
	if !reflect.DeepEqual(back, page) {
		t.Fatalf("got %+v, want %+v", back, page)
	}
}

func TestRuleFromStoredKeepsThePriorTeamWhenTeamsWereEmptied(t *testing.T) {
	document := `{"_id": "65000000000000000000abcd", "name": "Stored", "teams": [],
		"conditions": [[{"conditionType": "allIncidents"}]], "actions": [{"actionType": "suppressIncident"}]}`
	got, _, err := ruleFromStored(decodeStored(t, document), paymentsTeam)
	if err != nil {
		t.Fatal(err)
	}
	if got.TeamID != paymentsTeam {
		t.Fatalf("expected the prior team, got %q", got.TeamID)
	}
}

func TestDocumentRefAcceptsIDsAndDocuments(t *testing.T) {
	var references []documentRef
	if err := json.Unmarshal([]byte(`["65000000000000000000000a", {"_id": "65000000000000000000000b", "token": "secret"}, null]`),
		&references); err != nil {
		t.Fatal(err)
	}
	if got := referenceIDs(references); !reflect.DeepEqual(got, []string{integrationA, integrationB}) {
		t.Fatalf("got %v", got)
	}
}

func TestJavaScriptParseInt(t *testing.T) {
	cases := []struct {
		raw    string
		want   int64
		parsed bool
	}{
		{`3`, 3, true},
		{`"4"`, 4, true},
		{`" 5 "`, 5, true},
		{`"6th"`, 6, true},
		{`"-1"`, -1, true},
		{`2.7`, 2, true},
		{`"x"`, 0, false},
		{`true`, 0, false},
		{`null`, 0, false},
	}
	for _, testCase := range cases {
		got, parsed := javaScriptParseInt(json.RawMessage(testCase.raw))
		if got != testCase.want || parsed != testCase.parsed {
			t.Errorf("parseInt(%s) = %d, %t; want %d, %t", testCase.raw, got, parsed, testCase.want, testCase.parsed)
		}
	}
}

func TestIsTruthyFollowsJavaScript(t *testing.T) {
	for raw, want := range map[string]bool{
		`null`: false, `false`: false, `""`: false, `0`: false, ``: false,
		`"incidentMessage"`: true, `1`: true, `true`: true, `{}`: true, `[]`: true,
	} {
		if got := isTruthy(json.RawMessage(raw)); got != want {
			t.Errorf("isTruthy(%q) = %t, want %t", raw, got, want)
		}
	}
}
