package alertroutingrule

import (
	"errors"
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"

	"github.com/spikehq/terraform-provider-spike/internal/client"
)

func TestExplainRefusedTargetsPointsAtTheAttributeSpikeNamed(t *testing.T) {
	planned := rule{Branches: oneBranch(nil, []ruleAction{
		{Type: actionPriority, Priority: text("p1")},
		{Type: actionReassignIncident, UserID: text(userAda), TeamID: text(paymentsTeam)},
		{Type: actionReassignIncident, OncallScheduleID: text(scheduleA)},
		{Type: actionPageTargets, Targets: []ruleTarget{
			{Kind: targetKindEveryone}, {Kind: targetKindTeamMembers, ID: text(platformTeam)},
		}},
	})}
	cases := []struct {
		name     string
		refusal  *client.APIError
		expected path.Path
	}{
		{
			name: "a schedule Spike cannot find, which is a 404",
			refusal: &client.APIError{StatusCode: http.StatusNotFound, Code: targetNotFoundCode,
				Message: "No on-call schedule " + scheduleA + " exists in this organisation"},
			expected: path.Root("actions").AtListIndex(2).AtName("oncall_schedule_id"),
		},
		{
			name: "a user who is not on the team they are added through",
			refusal: &client.APIError{StatusCode: http.StatusBadRequest, Code: teamNotUsersTeamCode,
				Message: "User " + userAda + " is not an active member of team " + paymentsTeam},
			expected: path.Root("actions").AtListIndex(1).AtName("team_id"),
		},
		{
			name: "a user Spike cannot find",
			refusal: &client.APIError{StatusCode: http.StatusNotFound, Code: targetNotFoundCode,
				Message: "No user " + userAda + " exists in this organisation"},
			expected: path.Root("actions").AtListIndex(1).AtName("user_id"),
		},
		{
			name: "a page target Spike cannot find",
			refusal: &client.APIError{StatusCode: http.StatusNotFound, Code: targetNotFoundCode,
				Message: "No team " + platformTeam + " exists in this organisation"},
			expected: pageTargetPath(path.Root("actions").AtListIndex(3),
				ruleTarget{Kind: targetKindTeamMembers, ID: text(platformTeam)}).AtName("id"),
		},
		{
			name: "a refusal naming nothing configured is reported on actions",
			refusal: &client.APIError{StatusCode: http.StatusBadRequest, Code: targetKindNotAllowedCode,
				Message: `"everyone" cannot be alerted from here`},
			expected: path.Root("actions"),
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var diagnostics diag.Diagnostics
			if !explainRefusedTargets(&diagnostics, planned, testCase.refusal) {
				t.Fatal("want the refusal explained")
			}
			errorDiagnostics := diagnostics.Errors()
			if len(errorDiagnostics) != 1 {
				t.Fatalf("want one error, got %v", errorDiagnostics)
			}
			withPath, hasPath := errorDiagnostics[0].(diag.DiagnosticWithPath)
			if !hasPath || !withPath.Path().Equal(testCase.expected) {
				t.Errorf("error %v, want it on %s", errorDiagnostics[0], testCase.expected)
			}
		})
	}
}

func TestExplainRefusedTargetsLeavesOtherFailuresToTheCaller(t *testing.T) {
	for name, err := range map[string]error{
		"a rule that is gone":      &client.APIError{StatusCode: http.StatusNotFound, Message: "No such alert config found"},
		"a server error":           &client.APIError{StatusCode: http.StatusInternalServerError, Code: targetNotFoundCode},
		"a plan limit":             &client.APIError{StatusCode: http.StatusForbidden},
		"no response from the API": errors.New("connection reset"),
	} {
		t.Run(name, func(t *testing.T) {
			var diagnostics diag.Diagnostics
			if explainRefusedTargets(&diagnostics, rule{}, err) || diagnostics.HasError() {
				t.Errorf("want %v left to the caller, got %v", err, diagnostics)
			}
		})
	}
}
