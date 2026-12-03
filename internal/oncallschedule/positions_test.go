package oncallschedule

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// twoLayerSchedule is a schedule whose first layer has both members and the
// given extra attributes, and whose second layer has Ben alone.
func twoLayerSchedule(firstLayerUsers, firstLayerPositions string) string {
	return fmt.Sprintf(`
resource "spike_oncall_schedule" "test" {
  name     = "Platform primary"
  timezone = "Europe/London"

  layers = [
    {
      users    = [%s]
      rotation = { length = 1, unit = "weeks" }
      %s
    },
    {
      users    = ["%s"]
      rotation = { length = 12, unit = "hours" }
    },
  ]
}
`, firstLayerUsers, firstLayerPositions, spiketest.BenUserID)
}

var adaAndBen = fmt.Sprintf("%q, %q", spiketest.AdaUserID, spiketest.BenUserID)

func layerAttribute(layerPlace int, name string) tfjsonpath.Path {
	return tfjsonpath.New("layers").AtSliceIndex(layerPlace).AtMapKey(name)
}

// positionsAre checks a layer's three position attributes in state.
func positionsAre(layerPlace int, concurrency int64, handoff string, labels ...string) []statecheck.StateCheck {
	labelChecks := make([]knownvalue.Check, 0, len(labels))
	for _, label := range labels {
		labelChecks = append(labelChecks, knownvalue.StringExact(label))
	}
	return []statecheck.StateCheck{
		statecheck.ExpectKnownValue(scheduleAddress, layerAttribute(layerPlace, "concurrency"), knownvalue.Int64Exact(concurrency)),
		statecheck.ExpectKnownValue(scheduleAddress, layerAttribute(layerPlace, "position_handoff"), knownvalue.StringExact(handoff)),
		statecheck.ExpectKnownValue(scheduleAddress, layerAttribute(layerPlace, "position_labels"), knownvalue.ListExact(labelChecks)),
	}
}

// layerBodies decodes the bodies of the layer writes and the create.
func layerBodies(t *testing.T, requests []spiketest.RecordedRequest) []map[string]json.RawMessage {
	t.Helper()
	var bodies []map[string]json.RawMessage
	for _, request := range requests {
		var body map[string]json.RawMessage
		if err := json.Unmarshal(request.Body, &body); err != nil {
			t.Fatalf("decoding %s %s: %v", request.Method, request.Path, err)
		}
		bodies = append(bodies, body)
	}
	return bodies
}

// sendsNoPositionKeys fails when any body, or any layer of a create body,
// carries a position key.
func sendsNoPositionKeys(t *testing.T, bodies []map[string]json.RawMessage) error {
	t.Helper()
	var layers []map[string]json.RawMessage
	for _, body := range bodies {
		layers = append(layers, body)
		var created []map[string]json.RawMessage
		if json.Unmarshal(body["layers"], &created) == nil {
			layers = append(layers, created...)
		}
	}
	for _, layer := range layers {
		for _, key := range []string{"concurrency", "positionLabels", "positionHandoff"} {
			if _, sent := layer[key]; sent {
				return fmt.Errorf("a layer write sent %s although the configuration never set it: %s", key, layer[key])
			}
		}
	}
	return nil
}

func TestOncallScheduleLayerPositionsRoundTrip(t *testing.T) {
	api := newFakeOncallAPI(t)
	emptyPlanAfterApply := resource.ConfigPlanChecks{
		PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
	}
	scheduleID := func() string { return api.liveSchedule(t).ID }

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(resourceCatalog),
		CheckDestroy:             func(*terraform.State) error { return expectNoLiveSchedule(api) },
		Steps: []resource.TestStep{
			{
				Config: api.config(twoLayerSchedule(adaAndBen, `
      concurrency      = 2
      position_labels  = ["Primary", "Secondary"]
      position_handoff = "staggered"`)),
				ConfigStateChecks: append(positionsAre(0, 2, "staggered", "Primary", "Secondary"),
					positionsAre(1, 1, "together")...),
				ConfigPlanChecks: emptyPlanAfterApply,
				Check: checkFake(func() error {
					stored := api.storedPositions(scheduleID(), 0)
					if stored.Concurrency != 2 || stored.Handoff != "staggered" ||
						!slices.Equal(stored.Labels, []string{"Primary", "Secondary"}) {
						return fmt.Errorf("layer 0 stores %+v", stored)
					}
					return nil
				}),
			},
			{
				ResourceName:      scheduleAddress,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				// Name only the first position: an unnamed second one.
				Config: api.config(twoLayerSchedule(adaAndBen, `
      concurrency      = 2
      position_labels  = ["Primary", ""]
      position_handoff = "staggered"`)),
				ConfigStateChecks: positionsAre(0, 2, "staggered", "Primary", ""),
				ConfigPlanChecks:  emptyPlanAfterApply,
			},
			{
				// Back to the defaults, set explicitly: each is sent, since an
				// omitted key would keep the stored value.
				Config: api.config(twoLayerSchedule(adaAndBen, `
      concurrency      = 1
      position_labels  = []
      position_handoff = "together"`)),
				ConfigStateChecks: positionsAre(0, 1, "together"),
				ConfigPlanChecks:  emptyPlanAfterApply,
				Check: checkFake(func() error {
					updates := layerBodies(t, api.layerWrites(http.MethodPut))
					last := updates[len(updates)-1]
					if string(last["concurrency"]) != "1" || string(last["positionLabels"]) != "[]" ||
						string(last["positionHandoff"]) != `"together"` {
						return fmt.Errorf("the update sent %s", mustJSON(last))
					}
					return nil
				}),
			},
		},
	})
}

func mustJSON(value any) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func expectNoLiveSchedule(api *fakeOncallAPI) error {
	if count := api.liveScheduleCount(); count != 0 {
		return fmt.Errorf("%d schedules still live after destroy", count)
	}
	return nil
}

// Regression: a configuration written before concurrent on-call must neither
// send the new keys nor reset positions set in the dashboard, since the layer
// write that omits them keeps what Spike stores.
func TestOncallScheduleLegacyConfigurationKeepsDashboardPositions(t *testing.T) {
	api := newFakeOncallAPI(t)
	scheduleID := func() string { return api.liveSchedule(t).ID }
	legacy := api.config(twoLayerSchedule(adaAndBen, ""))

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(resourceCatalog),
		Steps: []resource.TestStep{
			{
				Config:            legacy,
				ConfigStateChecks: append(positionsAre(0, 1, "together"), positionsAre(1, 1, "together")...),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						// A new layer plans Spike's defaults, never "known after apply".
						plancheck.ExpectKnownValue(scheduleAddress, layerAttribute(0, "concurrency"), knownvalue.Int64Exact(1)),
					},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: checkFake(func() error {
					return sendsNoPositionKeys(t, layerBodies(t, api.server.RequestsTo(http.MethodPost, "/on-calls")))
				}),
			},
			{
				// The dashboard puts both members of layer 0 on call at once.
				PreConfig: func() {
					api.setStoredPositions(scheduleID(), 0, fakePositions{
						Concurrency: 2, Labels: []string{"Primary"}, Handoff: "staggered",
					})
				},
				Config: legacy,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				ConfigStateChecks: positionsAre(0, 2, "staggered", "Primary"),
			},
			{
				// Editing the layer's rotation keeps them: nothing about
				// positions is sent.
				Config: api.config(strings.Replace(twoLayerSchedule(adaAndBen, ""),
					`length = 1, unit = "weeks"`, `length = 2, unit = "weeks"`, 1)),
				ConfigStateChecks: positionsAre(0, 2, "staggered", "Primary"),
				Check: checkFake(func() error {
					if err := sendsNoPositionKeys(t, layerBodies(t, api.layerWrites(http.MethodPut))); err != nil {
						return err
					}
					if stored := api.storedPositions(scheduleID(), 0); stored.Concurrency != 2 {
						return fmt.Errorf("layer 0 was reset to %+v", stored)
					}
					return nil
				}),
			},
			{
				// Removing a user would leave the layer fewer users than the two
				// it keeps on call: refused at plan time, before any write.
				Config:      api.config(twoLayerSchedule(fmt.Sprintf("%q", spiketest.AdaUserID), "")),
				ExpectError: regexp.MustCompile(`Layer 0 puts 2 people on call at once but has 1 users`),
			},
		},
	})
}

func TestOncallScheduleRejectsInvalidPositions(t *testing.T) {
	api := newFakeOncallAPI(t)
	invalid := map[string]string{
		`concurrency = 0`:                         `must be at least 1`,
		`concurrency = 3`:                         `Layer 0 puts 3 people on call at once but has 2 users`,
		`position_labels = ["Primary", "Second"]`: `Layer 0 names 2 positions but puts 1 people`,
		`concurrency = 2
      position_labels = ["A", "B", "C"]`: `Layer 0 names 3 positions but puts 2 people`,
		`position_labels = [" Primary"]`: `must not start or end with whitespace`,
		`position_handoff = "rolling"`:   `value must be one of`,
	}
	var steps []resource.TestStep
	for positions, expectedError := range invalid {
		steps = append(steps, resource.TestStep{
			Config:      api.config(twoLayerSchedule(adaAndBen, positions)),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(strings.Join(strings.Fields(regexp.QuoteMeta(expectedError)), `\s+`)),
		})
	}
	resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: acctest.Factories(resourceCatalog), Steps: steps})

	if writes := len(api.server.RequestsTo(http.MethodPost, "/on-calls")); writes != 0 {
		t.Errorf("invalid positions reached Spike %d times", writes)
	}
}

func TestOncallSchedulePlanWithoutConcurrentOnCallIsExplained(t *testing.T) {
	api := newFakeOncallAPI(t)
	api.withoutConcurrentOnCallPlan()

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(resourceCatalog),
		Steps: []resource.TestStep{
			{
				Config:      api.config(twoLayerSchedule(adaAndBen, `concurrency = 2`)),
				ExpectError: regexp.MustCompile(`(?s)Concurrent on-call is not in your Spike plan.*Upgrade to Business or higher`),
			},
			{
				// Without positions the same plan creates the schedule.
				Config: api.config(twoLayerSchedule(adaAndBen, "")),
			},
			{
				Config:      api.config(twoLayerSchedule(adaAndBen, `concurrency = 2`)),
				ExpectError: regexp.MustCompile(`Concurrent on-call is not in your Spike plan`),
			},
		},
	})
}

func TestOncallSchedulePositionsAgainstAnAPIWithoutConcurrentOnCall(t *testing.T) {
	api := newFakeOncallAPI(t)
	api.actAsAPIBeforeConcurrentOnCall()

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(resourceCatalog),
		Steps: []resource.TestStep{
			{
				// A configuration without positions works unchanged.
				Config:            api.config(twoLayerSchedule(adaAndBen, "")),
				ConfigStateChecks: positionsAre(0, 1, "together"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config:      api.config(twoLayerSchedule(adaAndBen, `concurrency = 2`)),
				ExpectError: regexp.MustCompile(`This Spike API does not support concurrent on-call`),
			},
		},
	})
}

// ---------------------------------------------------------------------------
// data source

const dataSourceAddress = "data.spike_oncall_schedule.primary"

func shiftChecks(attribute string, shifts ...map[string]knownvalue.Check) statecheck.StateCheck {
	elements := make([]knownvalue.Check, 0, len(shifts))
	for _, shift := range shifts {
		elements = append(elements, knownvalue.ObjectExact(shift))
	}
	return statecheck.ExpectKnownValue(dataSourceAddress, tfjsonpath.New(attribute), knownvalue.ListExact(elements))
}

func shiftIs(userID string, position int64, label knownvalue.Check, start, end string) map[string]knownvalue.Check {
	return map[string]knownvalue.Check{
		"user_id":        knownvalue.StringExact(userID),
		"position":       knownvalue.Int64Exact(position),
		"position_label": label,
		"start":          knownvalue.StringExact(start),
		"end":            knownvalue.StringExact(end),
	}
}

const (
	thisWeek     = "2026-12-01T09:00:00.000Z"
	nextWeek     = "2026-12-08T09:00:00.000Z"
	weekAfter    = "2026-12-15T09:00:00.000Z"
	dataSourceID = `
data "spike_oncall_schedule" "primary" { id = "%s" }
`
)

// twoPeopleOnCall is a schedule with Ada and Ben on call together now and
// next, Ada named Primary and Ben's position unnamed.
func twoPeopleOnCall(api *fakeOncallAPI) string {
	return api.addSchedule(fakeSchedule{
		Name: "Platform primary", Timezone: "Europe/London", TeamIDs: []string{spiketest.PlatformTeamID},
		OnCallNow: []fakeShift{
			{UserID: spiketest.AdaUserID, Position: 0, Label: labelled("Primary"), Start: thisWeek, End: nextWeek},
			{UserID: spiketest.BenUserID, Position: 1, Start: thisWeek, End: nextWeek},
		},
		OnCallNext: []fakeShift{
			{UserID: spiketest.BenUserID, Position: 0, Label: labelled("Primary"), Start: nextWeek, End: weekAfter},
			{UserID: spiketest.AdaUserID, Position: 1, Start: nextWeek, End: weekAfter},
		},
	})
}

func TestOncallScheduleDataSourceListsEveryoneOnCallNowAndNext(t *testing.T) {
	api := newFakeOncallAPI(t)
	scheduleID := twoPeopleOnCall(api)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(api.server) + fmt.Sprintf(dataSourceID, scheduleID),
			ConfigStateChecks: []statecheck.StateCheck{
				shiftChecks("active_shifts",
					shiftIs(spiketest.AdaUserID, 0, knownvalue.StringExact("Primary"), thisWeek, nextWeek),
					shiftIs(spiketest.BenUserID, 1, knownvalue.Null(), thisWeek, nextWeek)),
				shiftChecks("next_shifts",
					shiftIs(spiketest.BenUserID, 0, knownvalue.StringExact("Primary"), nextWeek, weekAfter),
					shiftIs(spiketest.AdaUserID, 1, knownvalue.Null(), nextWeek, weekAfter)),
			},
		}},
	})
}

// The single-person keys are deprecated and will be removed; the data source
// reads them only where the lists are absent, from a Spike API that predates
// them.
func TestOncallScheduleDataSourceFallsBackToTheSinglePersonKeys(t *testing.T) {
	api := newFakeOncallAPI(t)
	api.actAsAPIBeforeConcurrentOnCall()
	scheduleID := twoPeopleOnCall(api)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(api.server) + fmt.Sprintf(dataSourceID, scheduleID),
			ConfigStateChecks: []statecheck.StateCheck{
				// Without positions, the one person on call holds position 0.
				shiftChecks("active_shifts", shiftIs(spiketest.AdaUserID, 0, knownvalue.Null(), thisWeek, nextWeek)),
				shiftChecks("next_shifts", shiftIs(spiketest.BenUserID, 0, knownvalue.Null(), nextWeek, weekAfter)),
			},
		}},
	})
}

func TestOncallScheduleDataSourceReportsNobodyOnCallAsEmptyLists(t *testing.T) {
	for _, olderAPI := range []bool{false, true} {
		t.Run(fmt.Sprintf("api before concurrent on-call %t", olderAPI), func(t *testing.T) {
			api := newFakeOncallAPI(t)
			if olderAPI {
				api.actAsAPIBeforeConcurrentOnCall()
			}
			scheduleID := api.addSchedule(fakeSchedule{
				Name: "Quiet", Timezone: "Europe/London", TeamIDs: []string{spiketest.PlatformTeamID},
			})
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories(testCatalog),
				Steps: []resource.TestStep{{
					Config: acctest.FakeProviderBlock(api.server) + fmt.Sprintf(dataSourceID, scheduleID),
					ConfigStateChecks: []statecheck.StateCheck{
						shiftChecks("active_shifts"),
						shiftChecks("next_shifts"),
					},
				}},
			})
		})
	}
}

// The lists win over the single-person keys whenever both are present, so the
// provider keeps working once Spike removes the single-person keys.
func TestOnCallNowPrefersTheListOverTheSinglePersonKey(t *testing.T) {
	var schedule scheduleDocument
	body := `{"activeShift":{"user":{"_id":"` + spiketest.AdaUserID + `"},"position":0},
	          "activeShifts":[{"user":{"_id":"` + spiketest.AdaUserID + `"},"position":0},
	                          {"user":{"_id":"` + spiketest.BenUserID + `"},"position":1}]}`
	if err := json.Unmarshal([]byte(body), &schedule); err != nil {
		t.Fatal(err)
	}
	if onCall := schedule.onCallNow(); len(onCall) != 2 || onCall[1].User.ID != spiketest.BenUserID {
		t.Errorf("onCallNow = %+v; want both people from activeShifts", onCall)
	}

	var withoutSingleKey scheduleDocument
	if err := json.Unmarshal([]byte(`{"activeShifts":[{"user":null,"position":0}]}`), &withoutSingleKey); err != nil {
		t.Fatal(err)
	}
	if onCall := withoutSingleKey.onCallNow(); len(onCall) != 1 || onCall[0].User.ID != "" {
		t.Errorf("onCallNow without activeShift = %+v; want the one shift, with a deleted user", onCall)
	}

	var next whoIsOnCallNextResponse
	if err := json.Unmarshal([]byte(`{"nextShifts":[]}`), &next); err != nil {
		t.Fatal(err)
	}
	if onCallNext := next.onCallNext(); onCallNext == nil || len(onCallNext) != 0 {
		t.Errorf("onCallNext of an empty list = %#v; want an empty list", onCallNext)
	}
}
