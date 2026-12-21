package alertroutingrule

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/client"
)

// twoBranchRule is a rule of two branches whose second holds two regex
// conditions, the second of which RE2 cannot run.
func twoBranchRule() rule {
	return rule{WrittenAsBranches: true, Branches: []ruleBranch{
		{ConditionGroups: [][]ruleCondition{{{Type: conditionPriority, Priority: text("p1")}}},
			Actions: []ruleAction{{Type: actionSuppressIncident}}},
		{ConditionGroups: [][]ruleCondition{
			{{Type: conditionIncidentMessage, Comparator: text("regexMatch"), Text: text("^prod")}},
			{{Type: conditionIncidentMessage, Comparator: text("regexMatch"), Text: text("prod(?=-eu)")}},
		}, Actions: []ruleAction{{Type: actionSuppressIncident}}},
	}}
}

func refusal(status int, code string, fields map[string]any) *client.APIError {
	fields["message"] = "Refused"
	body, _ := json.Marshal(fields)
	return &client.APIError{StatusCode: status, Code: code, Message: "Refused", Body: body}
}

func TestExplainRuleRefusalPointsAtTheBranchSpikeNamed(t *testing.T) {
	conditionText := func(branch, group int) path.Path {
		return path.Root("branches").AtListIndex(branch).AtName("condition_groups").AtListIndex(group).
			AtName("conditions").AtListIndex(0).AtName("text")
	}
	oneBranch := rule{Branches: []ruleBranch{{ConditionGroups: [][]ruleCondition{
		{{Type: conditionIncidentDetails, Comparator: text("regexMatch"), Keypair: text("env"), Text: text("x")}},
	}}}}

	cases := []struct {
		name     string
		planned  rule
		refusal  *client.APIError
		expected []path.Path
	}{
		{
			name:    "a refused pattern, in the branch named, the one the provider can tell is refused",
			planned: twoBranchRule(),
			refusal: refusal(http.StatusBadRequest, regexRefusedCode,
				map[string]any{"branch": 2, "conditionType": conditionIncidentMessage, "field": "text"}),
			expected: []path.Path{conditionText(1, 1)},
		},
		{
			name:    "a refused pattern in a rule of one branch",
			planned: oneBranch,
			refusal: refusal(http.StatusBadRequest, regexRefusedCode,
				map[string]any{"conditionType": conditionIncidentDetails, "field": "text"}),
			expected: []path.Path{path.Root("condition_groups").AtListIndex(0).AtName("conditions").AtListIndex(0).AtName("text")},
		},
		{
			name:    "a refused pattern naming no configured condition",
			planned: twoBranchRule(),
			refusal: refusal(http.StatusBadRequest, regexRefusedCode,
				map[string]any{"branch": 1, "conditionType": conditionIncidentMessage}),
			expected: []path.Path{path.Root("branches").AtListIndex(0).AtName("condition_groups")},
		},
		{
			name:     "a new else",
			planned:  twoBranchRule(),
			refusal:  refusal(http.StatusBadRequest, elseNotAllowedCode, map[string]any{"branch": 2}),
			expected: []path.Path{path.Root("branches").AtListIndex(1).AtName("condition_groups")},
		},
		{
			name:     "any other refusal of a branch",
			planned:  twoBranchRule(),
			refusal:  refusal(http.StatusBadRequest, "", map[string]any{"branch": 1}),
			expected: []path.Path{path.Root("branches").AtListIndex(0)},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var diagnostics diag.Diagnostics
			if !explainRuleRefusal(&diagnostics, testCase.planned, testCase.refusal) {
				t.Fatal("want the refusal explained")
			}
			var reported []path.Path
			for _, diagnostic := range diagnostics.Errors() {
				withPath, hasPath := diagnostic.(diag.DiagnosticWithPath)
				if !hasPath {
					t.Fatalf("error %v has no attribute", diagnostic)
				}
				reported = append(reported, withPath.Path())
			}
			if !reflect.DeepEqual(reported, testCase.expected) {
				t.Errorf("reported on %v, want %v", reported, testCase.expected)
			}
		})
	}
}

func TestExplainRuleRefusalLeavesOtherFailuresToTheCaller(t *testing.T) {
	for name, err := range map[string]error{
		"a refusal naming no branch": refusal(http.StatusBadRequest, "", map[string]any{}),
		"a conflict":                 refusal(http.StatusConflict, alertRuleChangedCode, map[string]any{"__v": 3}),
		"a server error":             refusal(http.StatusInternalServerError, "", map[string]any{"branch": 1}),
	} {
		t.Run(name, func(t *testing.T) {
			var diagnostics diag.Diagnostics
			if explainRuleRefusal(&diagnostics, twoBranchRule(), err) || diagnostics.HasError() {
				t.Fatalf("want it left to the caller, got %v", diagnostics)
			}
		})
	}
	if !isRuleChangedRefusal(refusal(http.StatusConflict, alertRuleChangedCode, map[string]any{})) {
		t.Fatal("want a 409 ALERT_RULE_CHANGED recognised")
	}
	if isRuleChangedRefusal(refusal(http.StatusConflict, "", map[string]any{})) {
		t.Fatal("a 409 without the code is some other conflict")
	}
}

// branchObject is a planned or stored branch: content is what tells branches
// apart in these tests, as the action's priority.
func branchObject(t *testing.T, id, name, priority string, matchesEverything bool) types.Object {
	t.Helper()
	ctx := context.Background()
	groups := [][]ruleCondition{{{Type: conditionPriority, Priority: text("p1")}}}
	if matchesEverything {
		groups = [][]ruleCondition{{{Type: conditionAllIncidents}}}
	}
	var diagnostics diag.Diagnostics
	groupList := conditionGroupListFrom(ctx, groups, &diagnostics)
	actionList := actionListFrom(ctx, []ruleAction{{Type: actionPriority, Priority: text(priority)}}, &diagnostics)
	if diagnostics.HasError() {
		t.Fatal(diagnostics)
	}
	stringOrNull := func(value string) attr.Value {
		if value == "" {
			return types.StringNull()
		}
		return types.StringValue(value)
	}
	object, objectDiagnostics := types.ObjectValue(branchAttributeTypes, map[string]attr.Value{
		"id": stringOrNull(id), "name": stringOrNull(name), "condition_groups": groupList, "actions": actionList,
	})
	if objectDiagnostics.HasError() {
		t.Fatal(objectDiagnostics)
	}
	return object
}

func TestPairBranchesKeepsEachStoredBranchWithItsContent(t *testing.T) {
	stored := []types.Object{
		branchObject(t, "a", "", "p1", false),
		branchObject(t, "b", "", "p2", false),
		branchObject(t, "else", "", "p4", true),
	}
	cases := []struct {
		name    string
		planned []types.Object
		want    []int
	}{
		{"unchanged", []types.Object{
			branchObject(t, "", "", "p1", false), branchObject(t, "", "", "p2", false), branchObject(t, "", "", "p4", true),
		}, []int{0, 1, 2}},
		{"moved branches keep their ids", []types.Object{
			branchObject(t, "", "", "p2", false), branchObject(t, "", "", "p1", false), branchObject(t, "", "", "p4", true),
		}, []int{1, 0, 2}},
		{"an edited branch keeps the id at its place, and an edited else stays the else", []types.Object{
			branchObject(t, "", "", "p1", false), branchObject(t, "", "", "p3", false), branchObject(t, "", "", "p5", true),
		}, []int{0, 1, 2}},
		{"a new branch in front is new", []types.Object{
			branchObject(t, "", "", "p9", false), branchObject(t, "", "", "p1", false), branchObject(t, "", "", "p2", false),
			branchObject(t, "", "", "p4", true),
		}, []int{-1, 0, 1, 2}},
		{"a branch never takes the else's id", []types.Object{
			branchObject(t, "", "", "p1", false), branchObject(t, "", "", "p2", false), branchObject(t, "", "", "p3", false),
		}, []int{0, 1, -1}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := pairBranches(testCase.planned, stored); !reflect.DeepEqual(got, testCase.want) {
				t.Errorf("got %v, want %v", got, testCase.want)
			}
		})
	}

	onlyCatchAll := []types.Object{branchObject(t, "rule", "", "p4", true)}
	branchAbove := []types.Object{branchObject(t, "", "", "p1", false), branchObject(t, "", "", "p5", true)}
	if got := pairBranches(branchAbove, onlyCatchAll); !reflect.DeepEqual(got, []int{-1, 0}) {
		t.Errorf("a rule of one catch-all branch keeps it as the else of a branch added above, got %v", got)
	}

	withoutElse := stored[:2]
	newElse := []types.Object{branchObject(t, "", "", "p1", false), branchObject(t, "", "", "p4", true)}
	if got := pairBranches(newElse, withoutElse); got[1] != -1 {
		t.Errorf("a new else must never take another branch's id, got %v", got)
	}
}

func TestBranchesFromStoredReadsEveryBranch(t *testing.T) {
	document := `{"_id": "65000000000000000000abcd", "teams": ["64a000000000000000000011"],
		"conditions": [[{"conditionType": "priority", "priority": "p1"}]], "actions": [{"actionType": "suppressIncident"}],
		"branches": [
			{"_id": "65000000000000000000b001", "name": "", "conditions": [[{"conditionType": "priority", "priority": "p1"}]],
			 "actions": [{"actionType": "suppressIncident"}]},
			{"_id": "65000000000000000000b002", "name": "Everything else", "stopAfterMatch": true,
			 "conditions": [[{"conditionType": "allIncidents"}]], "actions": [{"actionType": "priority", "priority": "p4"}]}
		], "__v": 7}`
	var stored storedRule
	if err := json.Unmarshal([]byte(document), &stored); err != nil {
		t.Fatal(err)
	}
	current, warnings, err := ruleFromStored(stored, "")
	if err != nil || len(warnings) > 0 {
		t.Fatalf("unexpected error %v or warnings %v", err, warnings)
	}
	want := []ruleBranch{
		{ID: text("65000000000000000000b001"),
			ConditionGroups: [][]ruleCondition{{{Type: conditionPriority, Priority: text("p1")}}},
			Actions:         []ruleAction{{Type: actionSuppressIncident}}},
		{ID: text("65000000000000000000b002"), Name: text("Everything else"),
			ConditionGroups: [][]ruleCondition{{{Type: conditionAllIncidents}}},
			Actions:         []ruleAction{{Type: actionPriority, Priority: text("p4")}}},
	}
	if !reflect.DeepEqual(current.Branches, want) {
		t.Fatalf("\n got  %+v\n want %+v", current.Branches, want)
	}
	if current.Version == nil || *current.Version != 7 {
		t.Fatalf("want version 7, got %v", current.Version)
	}

	// What was read is written back with each branch's id and name, and no stop.
	current.WrittenAsBranches = true
	encoded, _ := json.Marshal(requestBodyFromRule(current))
	for _, fragment := range []string{`"_id":"65000000000000000000b002"`, `"name":"Everything else"`} {
		if !strings.Contains(string(encoded), fragment) {
			t.Errorf("body %s lacks %s", encoded, fragment)
		}
	}
	if strings.Contains(string(encoded), "stopAfterMatch") {
		t.Errorf("body %s must never carry stopAfterMatch", encoded)
	}
	var keys map[string]json.RawMessage
	_ = json.Unmarshal(encoded, &keys)
	if _, present := keys["conditions"]; present {
		t.Errorf("body %s must carry branches alone, not conditions beside them", encoded)
	}
}

func TestBranchesFromStoredNamesTheBranchItCannotRead(t *testing.T) {
	document := `{"_id": "65000000000000000000abcd", "teams": ["64a000000000000000000011"],
		"branches": [
			{"_id": "65000000000000000000b001", "conditions": [[{"conditionType": "allIncidents"}]], "actions": [{"actionType": "suppressIncident"}]},
			{"_id": "65000000000000000000b002", "conditions": [[{"conditionType": "incidentColour"}]], "actions": []}
		]}`
	var stored storedRule
	if err := json.Unmarshal([]byte(document), &stored); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ruleFromStored(stored, ""); err == nil || !strings.HasPrefix(err.Error(), "branch 2: ") {
		t.Fatalf("want an error naming branch 2, got %v", err)
	}
}
