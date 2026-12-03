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

// namedSchedule is twoLayerSchedule with two people on call at once on the
// first layer and the given schedule-level attributes added.
func namedSchedule(scheduleAttributes string) string {
	return strings.Replace(twoLayerSchedule(adaAndBen, `concurrency = 2`),
		`timezone = "Europe/London"`, `timezone = "Europe/London"
  `+scheduleAttributes, 1)
}

func scheduleNamesAre(names ...string) statecheck.StateCheck {
	checks := make([]knownvalue.Check, 0, len(names))
	for _, name := range names {
		checks = append(checks, knownvalue.StringExact(name))
	}
	return statecheck.ExpectKnownValue(scheduleAddress, tfjsonpath.New("position_labels"), knownvalue.ListExact(checks))
}

// lastSettingsBody decodes the most recent PUT /on-calls/:id body.
func (api *fakeOncallAPI) lastSettingsBody(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	writes := api.settingsWrites()
	if len(writes) == 0 {
		t.Fatal("no PUT /on-calls/:id was sent")
	}
	return layerBodies(t, writes[len(writes)-1:])[0]
}

func expectStoredNames(t *testing.T, api *fakeOncallAPI, want ...string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		stored := api.storedScheduleNames(api.liveSchedule(t).ID)
		if !slices.Equal(stored, want) || (len(want) == 0 && stored == nil) {
			return fmt.Errorf("the schedule stores names %#v; want %#v", stored, want)
		}
		return nil
	}
}

func TestOncallScheduleNamesRoundTrip(t *testing.T) {
	api := newFakeOncallAPI(t)
	emptyPlanAfterApply := resource.ConfigPlanChecks{
		PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(resourceCatalog),
		CheckDestroy:             func(*terraform.State) error { return expectNoLiveSchedule(api) },
		Steps: []resource.TestStep{
			{
				Config:            api.config(namedSchedule(`position_labels = ["Primary", "Secondary"]`)),
				ConfigStateChecks: []statecheck.StateCheck{scheduleNamesAre("Primary", "Secondary")},
				ConfigPlanChecks:  emptyPlanAfterApply,
				Check: resource.ComposeTestCheckFunc(
					expectStoredNames(t, api, "Primary", "Secondary"),
					checkFake(func() error {
						created := layerBodies(t, api.server.RequestsTo(http.MethodPost, "/on-calls"))[0]
						if string(created["positionLabels"]) != `["Primary","Secondary"]` {
							return fmt.Errorf("the create sent positionLabels %s", created["positionLabels"])
						}
						return nil
					}),
				),
			},
			{
				ResourceName:      scheduleAddress,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				// An empty name leaves the first position to the layer's name.
				Config:            api.config(namedSchedule(`position_labels = ["", "Backup"]`)),
				ConfigStateChecks: []statecheck.StateCheck{scheduleNamesAre("", "Backup")},
				ConfigPlanChecks:  emptyPlanAfterApply,
				Check:             expectStoredNames(t, api, "", "Backup"),
			},
			{
				// [] clears them, and is sent: an omitted key would keep them.
				Config:            api.config(namedSchedule(`position_labels = []`)),
				ConfigStateChecks: []statecheck.StateCheck{scheduleNamesAre()},
				ConfigPlanChecks:  emptyPlanAfterApply,
				Check: resource.ComposeTestCheckFunc(
					expectStoredNames(t, api),
					checkFake(func() error {
						if sent := string(api.lastSettingsBody(t)["positionLabels"]); sent != "[]" {
							return fmt.Errorf("clearing the names sent positionLabels %q; want []", sent)
						}
						return nil
					}),
				),
			},
		},
	})
}

// A configuration that never sets the schedule's names leaves them to the
// dashboard: they are read into state without planning a change, and a write
// that does not change them never sends them. Once set, they are managed.
func TestOncallScheduleNamesAreKeptWhenUnsetAndManagedOnceSet(t *testing.T) {
	api := newFakeOncallAPI(t)
	scheduleID := func() string { return api.liveSchedule(t).ID }
	unmanaged := api.config(namedSchedule(""))
	managed := api.config(namedSchedule(`position_labels = ["Primary"]`))

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(resourceCatalog),
		Steps: []resource.TestStep{
			{
				Config:            unmanaged,
				ConfigStateChecks: []statecheck.StateCheck{scheduleNamesAre()},
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectKnownValue(scheduleAddress, tfjsonpath.New("position_labels"), knownvalue.ListExact(nil)),
					},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: checkFake(func() error {
					created := layerBodies(t, api.server.RequestsTo(http.MethodPost, "/on-calls"))[0]
					if _, sent := created["positionLabels"]; sent {
						return fmt.Errorf("a configuration without names sent positionLabels %s", created["positionLabels"])
					}
					return nil
				}),
			},
			{
				// Named in the dashboard: reported, and no change planned.
				PreConfig:         func() { api.setScheduleNames(scheduleID(), []string{"Lead"}) },
				Config:            unmanaged,
				ConfigPlanChecks:  resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
				ConfigStateChecks: []statecheck.StateCheck{scheduleNamesAre("Lead")},
			},
			{
				// Renaming the schedule leaves the names alone.
				Config:            api.config(strings.Replace(namedSchedule(""), `"Platform primary"`, `"Platform primary (renamed)"`, 1)),
				ConfigStateChecks: []statecheck.StateCheck{scheduleNamesAre("Lead")},
				Check: resource.ComposeTestCheckFunc(
					expectStoredNames(t, api, "Lead"),
					checkFake(func() error {
						if sent, present := api.lastSettingsBody(t)["positionLabels"]; present {
							return fmt.Errorf("a rename sent positionLabels %s", sent)
						}
						return nil
					}),
				),
			},
			{
				Config:            managed,
				ConfigStateChecks: []statecheck.StateCheck{scheduleNamesAre("Primary")},
				Check:             expectStoredNames(t, api, "Primary"),
			},
			{
				// Managed names changed in the dashboard are drift.
				PreConfig: func() { api.setScheduleNames(scheduleID(), []string{"Someone else"}) },
				Config:    managed,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(scheduleAddress, plancheck.ResourceActionUpdate)},
				},
				Check: expectStoredNames(t, api, "Primary"),
			},
			{
				// Removing the attribute keeps the last names.
				Config:            api.config(namedSchedule("")),
				ConfigPlanChecks:  resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
				ConfigStateChecks: []statecheck.StateCheck{scheduleNamesAre("Primary")},
			},
		},
	})
}

func TestOncallScheduleRejectsInvalidScheduleNames(t *testing.T) {
	api := newFakeOncallAPI(t)
	invalid := map[string]string{
		`position_labels = ["Primary", ""]`: `must not end with an empty name`,
		`position_labels = [" Primary"]`:    `must not start or end with whitespace`,
	}
	var steps []resource.TestStep
	for attributes, expectedError := range invalid {
		steps = append(steps, resource.TestStep{
			Config:      api.config(namedSchedule(attributes)),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(expectedError),
		})
	}
	resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: acctest.Factories(resourceCatalog), Steps: steps})
}

func TestOncallScheduleNamesAgainstAnAPIWithoutThem(t *testing.T) {
	api := newFakeOncallAPI(t)
	api.actAsAPIBeforeConcurrentOnCall()
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(resourceCatalog),
		Steps: []resource.TestStep{{
			Config: api.config(strings.Replace(twoLayerSchedule(adaAndBen, ""), `timezone = "Europe/London"`,
				`timezone = "Europe/London"
  position_labels = ["Primary"]`, 1)),
			ExpectError: regexp.MustCompile(`This Spike API does not support schedule position names`),
		}},
	})
}

func TestOncallScheduleDataSourceReportsTheSchedulesNames(t *testing.T) {
	api := newFakeOncallAPI(t)
	namedID := api.addSchedule(fakeSchedule{
		Name: "Named", Timezone: "Europe/London", TeamIDs: []string{spiketest.PlatformTeamID},
		PositionLabels: []string{"", "Backup"},
	})
	unnamedID := api.addSchedule(fakeSchedule{
		Name: "Unnamed", Timezone: "Europe/London", TeamIDs: []string{spiketest.PlatformTeamID},
	})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(api.server) + fmt.Sprintf(`
data "spike_oncall_schedule" "named" { id = %q }
data "spike_oncall_schedule" "unnamed" { id = %q }
`, namedID, unnamedID),
			ConfigStateChecks: []statecheck.StateCheck{
				expectStrings("data.spike_oncall_schedule.named", "position_labels", "", "Backup"),
				expectStrings("data.spike_oncall_schedule.unnamed", "position_labels"),
			},
		}},
	})
}
