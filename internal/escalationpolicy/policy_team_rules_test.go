package escalationpolicy

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/client"
	"github.com/spikehq/terraform-provider-spike/internal/directory"
	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
)

// resourceWithDirectory is a policy resource whose organisation has the
// Platform team, with Ada in it.
func resourceWithDirectory() *policyResource {
	organisation := directory.NewForTesting(
		directory.Organization{ID: "64a000000000000000000001", Name: "Acme"},
		[]directory.Team{{ID: testTeamID, Name: "Platform", MemberIDs: []string{testUserID}}},
		[]directory.User{{ID: testUserID, FirstName: "Ada", LastName: "Lovelace", TeamIDs: []string{testTeamID}}},
	)
	return &policyResource{provider: &providerdata.Data{Directory: organisation}}
}

func refusal(status int, code, message string) error {
	return &client.APIError{StatusCode: status, Code: code, Message: message}
}

func TestExplainRefusedTargetsPointsAtTheTargetSpikeNamed(t *testing.T) {
	policy := everyKindOfTarget(t)
	policy.Steps = newSteps(t,
		newStep(t, types.Int64Null(),
			newTarget(viaPushNotification, map[string]string{"team_id": testTeamID}),
			newTarget(viaSMS, map[string]string{"team_id": testTeamID}),
			newTarget(viaEmail, map[string]string{"user_id": testUserID}),
		),
		newStep(t, types.Int64Null(),
			newTarget(viaPhone, map[string]string{"oncall_schedule_id": testScheduleID}),
		),
	)
	targetAttribute := func(stepIndex, targetIndex int, name string) path.Path {
		return path.Root("steps").AtListIndex(stepIndex).AtName("targets").AtListIndex(targetIndex).AtName(name)
	}

	cases := []struct {
		name     string
		err      error
		expected []path.Path
	}{
		{
			name: "a team too large for SMS, but not the same team on push",
			err: refusal(http.StatusBadRequest, teamTargetTooLargeCode,
				`Team "Platform" has 60 active members; a sms alarm can page a team of at most 50`),
			expected: []path.Path{targetAttribute(0, 1, "team_id")},
		},
		{
			name: "a team outside the policy, named by its name",
			err: refusal(http.StatusBadRequest, teamTargetNotPolicyTeamCode,
				`Team "Platform" is not a team this escalation policy belongs to`),
			expected: []path.Path{targetAttribute(0, 0, "team_id"), targetAttribute(0, 1, "team_id")},
		},
		{
			name: "a person outside the policy's teams, named by their name",
			err: refusal(http.StatusBadRequest, userNotInPolicyTeamCode,
				`"Ada Lovelace" is not a member of this escalation policy's team`),
			expected: []path.Path{targetAttribute(0, 2, "user_id")},
		},
		{
			name: "a schedule the key cannot open, named by its id",
			err: refusal(http.StatusNotFound, oncallTargetNotFoundCode,
				"No on-call schedule "+testScheduleID+" exists in this organisation"),
			expected: []path.Path{targetAttribute(1, 0, "oncall_schedule_id")},
		},
		{
			name: "a refusal naming no configured target has no path",
			err: refusal(http.StatusBadRequest, teamTargetNotFoundCode,
				"No team 64a0000000000000000000ff exists in this organisation"),
			expected: []path.Path{path.Empty()},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var diagnostics diag.Diagnostics
			if !resourceWithDirectory().explainRefusedTargets(context.Background(), policy, testCase.err, &diagnostics) {
				t.Fatal("want the refusal explained")
			}
			errorDiagnostics := diagnostics.Errors()
			if len(errorDiagnostics) != len(testCase.expected) {
				t.Fatalf("got %d errors, want %d: %v", len(errorDiagnostics), len(testCase.expected), errorDiagnostics)
			}
			for index, expectedPath := range testCase.expected {
				actualPath := path.Empty()
				if withPath, hasPath := errorDiagnostics[index].(diag.DiagnosticWithPath); hasPath {
					actualPath = withPath.Path()
				}
				if !actualPath.Equal(expectedPath) {
					t.Errorf("error %d is on %q, want it on %q", index, actualPath, expectedPath)
				}
			}
		})
	}
}

func TestExplainRefusedTargetsLeavesOtherFailuresAlone(t *testing.T) {
	for name, err := range map[string]error{
		"a server error":           refusal(http.StatusInternalServerError, userNotInPolicyTeamCode, "boom"),
		"a 400 with another code":  refusal(http.StatusBadRequest, "ESCALATION_IN_USE", "in use"),
		"a 404 with no code":       refusal(http.StatusNotFound, "", "No such escalation found"),
		"no response from the API": errors.New("connection reset"),
	} {
		t.Run(name, func(t *testing.T) {
			var diagnostics diag.Diagnostics
			if resourceWithDirectory().explainRefusedTargets(context.Background(), everyKindOfTarget(t), err, &diagnostics) {
				t.Errorf("want %v left to the caller, got %v", err, diagnostics)
			}
		})
	}
}
