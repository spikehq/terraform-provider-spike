package escalationpolicy

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// scheduleTargetBody is a one-step policy paging a schedule by phone, plus a
// person by SMS, with the schedule target's extra attributes spliced in.
func scheduleTargetBody(scheduleID, scheduleChoice string) string {
	return fmt.Sprintf(`
  name  = "Checkout primary"
  steps = [{
    targets = [
      { via = "phone", oncall_schedule_id = %q %s },
      { via = "sms", user_id = %q },
    ]
  }]
`, scheduleID, scheduleChoice, spiketest.BenUserID)
}

// storedScheduleAlarm is the first alarm of the policy's first step, the
// schedule target of scheduleTargetBody.
func storedScheduleAlarm(t *testing.T, fake *fakeEscalationAPI, state *terraform.State) (map[string]any, error) {
	policyID, err := policyIDIn(state, policyAddress)
	if err != nil {
		return nil, err
	}
	schedule, _ := fake.storedAlarm(t, policyID, 0, 0)["oncall"].(map[string]any)
	return schedule, nil
}

// changeStoredScheduleChoice rewrites the schedule alarm's mode and position
// as the dashboard would, outside Terraform.
func changeStoredScheduleChoice(fake *fakeEscalationAPI, policyID string, mode string, position any) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	schedule := fake.policies[policyID].Steps[0].([]any)[0].(map[string]any)["oncall"].(map[string]any)
	schedule["mode"] = mode
	if position == nil {
		delete(schedule, "position")
	} else {
		schedule["position"] = position
	}
}

func scheduleChoiceIs(mode string, position knownvalue.Check) []statecheck.StateCheck {
	return []statecheck.StateCheck{
		statecheck.ExpectKnownValue(policyAddress, targetPath(0, 0).AtMapKey("mode"), knownvalue.StringExact(mode)),
		statecheck.ExpectKnownValue(policyAddress, targetPath(0, 0).AtMapKey("position"), position),
		// A person target never carries a choice.
		statecheck.ExpectKnownValue(policyAddress, targetPath(0, 1).AtMapKey("mode"), knownvalue.Null()),
		statecheck.ExpectKnownValue(policyAddress, targetPath(0, 1).AtMapKey("position"), knownvalue.Null()),
	}
}

func TestEscalationPolicyScheduleTargetModeAndPositionRoundTrip(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	scheduleID := fake.addSchedule(primaryScheduleName)
	fake.setSchedulePositions(scheduleID, 2)

	emptyPlanAfterApply := resource.ConfigPlanChecks{
		PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             everyPolicyArchived(fake),
		Steps: []resource.TestStep{
			{
				// A legacy configuration: no mode. It plans and stores "everyone"
				// on the schedule target and sends no mode at all.
				Config:            policyConfig(server, scheduleTargetBody(scheduleID, "")),
				ConfigStateChecks: scheduleChoiceIs("everyone", knownvalue.Null()),
				ConfigPlanChecks:  emptyPlanAfterApply,
				Check: func(state *terraform.State) error {
					schedule, err := storedScheduleAlarm(t, fake, state)
					if err != nil {
						return err
					}
					if _, hasMode := schedule["mode"]; hasMode {
						return fmt.Errorf("a target without mode sent mode %v; want none", schedule["mode"])
					}
					return nil
				},
			},
			{
				Config:            policyConfig(server, scheduleTargetBody(scheduleID, `, mode = "round-robin"`)),
				ConfigStateChecks: scheduleChoiceIs("round-robin", knownvalue.Null()),
				ConfigPlanChecks:  emptyPlanAfterApply,
				Check:             expectStoredChoice(t, fake, "round-robin", nil),
			},
			{
				Config:            policyConfig(server, scheduleTargetBody(scheduleID, `, mode = "position", position = 1`)),
				ConfigStateChecks: scheduleChoiceIs("position", knownvalue.Int64Exact(1)),
				ConfigPlanChecks:  emptyPlanAfterApply,
				Check:             expectStoredChoice(t, fake, "position", float64(1)),
			},
			{
				ResourceName:      policyAddress,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				// An explicit "everyone" is the default: no mode is sent.
				Config:            policyConfig(server, scheduleTargetBody(scheduleID, `, mode = "everyone"`)),
				ConfigStateChecks: scheduleChoiceIs("everyone", knownvalue.Null()),
				ConfigPlanChecks:  emptyPlanAfterApply,
				Check:             expectStoredChoice(t, fake, "", nil),
			},
			{
				// Removing mode again is the same policy: nothing to change.
				Config: policyConfig(server, scheduleTargetBody(scheduleID, "")),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// expectStoredChoice checks the mode and position Spike stores for the
// schedule target; an empty mode means none was sent.
func expectStoredChoice(t *testing.T, fake *fakeEscalationAPI, mode string, position any) resource.TestCheckFunc {
	return func(state *terraform.State) error {
		schedule, err := storedScheduleAlarm(t, fake, state)
		if err != nil {
			return err
		}
		storedMode, hasMode := schedule["mode"]
		switch {
		case mode == "" && hasMode:
			return fmt.Errorf("stored mode %v; want none", storedMode)
		case mode != "" && storedMode != mode:
			return fmt.Errorf("stored mode %v; want %q", storedMode, mode)
		case schedule["position"] != position:
			return fmt.Errorf("stored position %v; want %v", schedule["position"], position)
		}
		return nil
	}
}

// Regression: an update replaces every step, and the provider used to send a
// schedule target as {id} alone, so applying any change to a policy whose
// schedule step pages round robin or one position silently made it page
// everyone again, and no plan ever showed the difference.
func TestEscalationPolicyShowsAndRepairsDriftInWhomAScheduleTargetPages(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	scheduleID := fake.addSchedule(primaryScheduleName)
	fake.setSchedulePositions(scheduleID, 2)
	var policyID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             everyPolicyArchived(fake),
		Steps: []resource.TestStep{
			{
				Config: policyConfig(server, scheduleTargetBody(scheduleID, "")),
				Check: func(state *terraform.State) (err error) {
					policyID, err = policyIDIn(state, policyAddress)
					return err
				},
			},
			{
				// Someone switches the step to round robin in the dashboard. A
				// configuration without mode means everyone, so the plan shows
				// the change back, and the apply sends no mode.
				PreConfig: func() { changeStoredScheduleChoice(fake, policyID, "round-robin", nil) },
				Config:    policyConfig(server, scheduleTargetBody(scheduleID, "")),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(policyAddress, plancheck.ResourceActionUpdate),
						plancheck.ExpectKnownValue(policyAddress, targetPath(0, 0).AtMapKey("mode"),
							knownvalue.StringExact("everyone")),
					},
				},
				ConfigStateChecks: scheduleChoiceIs("everyone", knownvalue.Null()),
				Check:             expectStoredChoice(t, fake, "", nil),
			},
			{
				// A configuration that pages one position keeps it through an
				// unrelated change to the policy.
				Config: policyConfig(server, scheduleTargetBody(scheduleID, `, mode = "position", position = 1`)),
			},
			{
				Config: policyConfig(server, scheduleTargetBody(scheduleID, `, mode = "position", position = 1`)+
					`  description = "Pages the second on-call"`),
				ConfigStateChecks: scheduleChoiceIs("position", knownvalue.Int64Exact(1)),
				Check:             expectStoredChoice(t, fake, "position", float64(1)),
			},
			{
				// The dashboard moves the step to another position: drift.
				PreConfig: func() { changeStoredScheduleChoice(fake, policyID, "position", float64(0)) },
				Config: policyConfig(server, scheduleTargetBody(scheduleID, `, mode = "position", position = 1`)+
					`  description = "Pages the second on-call"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(policyAddress, plancheck.ResourceActionUpdate),
					},
				},
				Check: expectStoredChoice(t, fake, "position", float64(1)),
			},
		},
	})
}

func TestEscalationPolicyWarnsWhenAPositionDoesNotExist(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	scheduleID := fake.addSchedule(primaryScheduleName) // one position only

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             everyPolicyArchived(fake),
		Steps: []resource.TestStep{
			{
				Config: policyConfig(server, scheduleTargetBody(scheduleID, `, mode = "position", position = 1`)),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(policyAddress, targetPath(0, 0).AtMapKey("position"),
						knownvalue.Int64Exact(1)),
				},
			},
		},
	})

	warning := describePositionWarning(t, fake, scheduleID)
	for _, phrase := range []string{"position 1", `"Position 2"`, "pages nobody"} {
		if !regexp.MustCompile(regexp.QuoteMeta(phrase)).MatchString(warning) {
			t.Errorf("warning %q does not mention %q", warning, phrase)
		}
	}
}

// describePositionWarning maps a stored position alarm the fake reports as
// missing, and returns the warning's detail.
func describePositionWarning(t *testing.T, fake *fakeEscalationAPI, scheduleID string) string {
	t.Helper()
	described := fake.describePositionAlarms([]any{[]any{map[string]any{
		"via": "phone", "oncall": map[string]any{"id": scheduleID, "mode": "position", "position": float64(1)},
	}}})
	schedule := described[0].([]any)[0].(map[string]any)["oncall"].(map[string]any)
	if schedule["positionExists"] != false {
		t.Fatalf("the fake reports position 1 of a one-position schedule as existing: %v", schedule)
	}

	stored := storedReference{ID: storedText(scheduleID), Mode: oncallModePosition,
		Position: []byte("1"), PositionExists: []byte("false")}
	var diagnostics diag.Diagnostics
	_, position := scheduleChoiceFrom(stored, path.Root("steps").AtListIndex(0), &diagnostics)
	if position.ValueInt64() != 1 || diagnostics.WarningsCount() != 1 {
		t.Fatalf("want position 1 and one warning, got %v and %v", position, diagnostics)
	}
	return diagnostics.Warnings()[0].Detail()
}

func TestEscalationPolicyRejectsInvalidScheduleChoices(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	scheduleID := fake.addSchedule(primaryScheduleName)
	ben := `user_id = "` + spiketest.BenUserID + `"`

	withTarget := func(target string) string {
		return policyConfig(server, `
  name  = "Checkout primary"
  steps = [{ targets = [`+target+`] }]
`)
	}
	schedule := `oncall_schedule_id = "` + scheduleID + `"`

	invalid := []struct {
		config        string
		expectedError string
	}{
		{withTarget(`{ via = "phone", ` + schedule + `, mode = "hunt" }`), `value must be one of`},
		{withTarget(`{ via = "phone", ` + schedule + `, mode = "position" }`), `needs position`},
		{withTarget(`{ via = "phone", ` + schedule + `, position = 0 }`), `position applies only when mode = "position"`},
		{withTarget(`{ via = "phone", ` + schedule + `, mode = "round-robin", position = 0 }`), `position applies only when mode = "position"`},
		{withTarget(`{ via = "phone", ` + schedule + `, mode = "position", position = -1 }`), `must be at least 0`},
		{withTarget(`{ via = "sms", ` + ben + `, mode = "everyone" }`), `can be set only on a target with oncall_schedule_id`},
		{withTarget(`{ via = "sms", ` + ben + `, position = 0 }`), `can be set only on a target with oncall_schedule_id`},
		{withTarget(`{ via = "slack", channel_id = "C0123", mode = "round-robin" }`), `can be set only on a target with oncall_schedule_id`},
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

// Regression guard for the fake itself: it refuses what Spike refuses, so the
// tests above prove the provider never sends such a body.
func TestFakeRefusesScheduleChoicesSpikeRefuses(t *testing.T) {
	scheduleID := "64b7e2a1c3d4e5f60718293a"
	refusals := map[string]map[string]any{
		invalidModeMessage:       {"via": "phone", "oncall": map[string]any{"id": scheduleID, "mode": "hunt"}},
		invalidPositionMessage:   {"via": "phone", "oncall": map[string]any{"id": scheduleID, "mode": "position"}},
		positionNeedsModeMessage: {"via": "phone", "oncall": map[string]any{"id": scheduleID, "position": float64(0)}},
		modeNotAllowedMessage:    {"via": "phone", "user": map[string]any{"id": scheduleID, "mode": "everyone"}},
	}
	for want, alarm := range refusals {
		if got := refuseOncallChoice(alarm); got != want {
			t.Errorf("refuseOncallChoice(%v) = %q; want %q", alarm, got, want)
		}
	}
	accepted := map[string]any{"via": "phone",
		"oncall": map[string]any{"id": scheduleID, "mode": "position", "position": float64(2)}}
	if got := refuseOncallChoice(accepted); got != "" {
		t.Errorf("refuseOncallChoice refused a valid position alarm: %q", got)
	}
}

func TestScheduleChoicesAreSentInSpikesShapeAndReadBack(t *testing.T) {
	planned := escalationPolicyModel{
		ID:           types.StringValue("65a000000000000000000001"),
		TeamID:       types.StringValue(testTeamID),
		Name:         types.StringValue("Checkout primary"),
		Description:  types.StringNull(),
		DelayMinutes: types.Int64Value(0),
		Steps: newSteps(t,
			newStep(t, types.Int64Value(5),
				newTarget(viaPhone, map[string]string{"oncall_schedule_id": testScheduleID}),
				newTarget(viaSMS, map[string]string{"oncall_schedule_id": testScheduleID, "mode": "round-robin"}),
				newTarget(viaEmail, map[string]string{
					"oncall_schedule_id": testScheduleID, "mode": "position", "position": "2",
				}),
			),
		),
		ArchiveReplacementPolicyID: types.StringNull(),
	}

	body, diagnostics := policyBodyFrom(context.Background(), planned, privateSlackChannels{})
	requireNoErrors(t, diagnostics)
	encoded, err := json.Marshal(body.Steps[0])
	if err != nil {
		t.Fatal(err)
	}
	// "everyone" is never sent: Spike reads an alarm without a mode as everyone.
	want := `[` +
		`{"via":"phone","interval":"5","oncall":{"id":"` + testScheduleID + `"}},` +
		`{"via":"sms","interval":"5","oncall":{"id":"` + testScheduleID + `","mode":"round-robin"}},` +
		`{"via":"email","interval":"5","oncall":{"id":"` + testScheduleID + `","mode":"position","position":2}}` +
		`]`
	if string(encoded) != want {
		t.Errorf("steps sent:\n%s\nwant:\n%s", encoded, want)
	}

	stored := storeLikeSpike(t, planned.ID.ValueString(), body, []string{testTeamID})
	state, diagnostics := policyStateFrom(context.Background(), stored, planned)
	requireNoErrors(t, diagnostics)
	if !cmp.Equal(planned, state) {
		t.Errorf("state differs from plan:\n%s", cmp.Diff(planned, state))
	}
}
