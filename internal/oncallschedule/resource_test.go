package oncallschedule

import (
	"context"
	"errors"
	"fmt"
	"regexp"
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
	"github.com/spikehq/terraform-provider-spike/internal/client"
	"github.com/spikehq/terraform-provider-spike/internal/provider"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// resourceCatalog serves the resource under test.
var resourceCatalog = provider.Catalog{
	Resources:   []func() frameworkresource.Resource{NewResource},
	DataSources: []func() datasource.DataSource{NewDataSource},
}

const scheduleAddress = "spike_oncall_schedule.test"

// config joins the fake provider block with HCL.
func (api *fakeOncallAPI) config(hcl string) string {
	return acctest.FakeProviderBlock(api.server) + hcl
}

// scheduleArchives returns the DELETE /on-calls/:id (not layer) requests.
func (api *fakeOncallAPI) scheduleArchives() []spiketest.RecordedRequest {
	var archives []spiketest.RecordedRequest
	for _, request := range api.server.RequestsTo("DELETE", "/on-calls") {
		if !strings.Contains(request.Path, "/layers/") {
			archives = append(archives, request)
		}
	}
	return archives
}

// settingsWrites returns the PUT /on-calls/:id (not layer) requests.
func (api *fakeOncallAPI) settingsWrites() []spiketest.RecordedRequest {
	var writes []spiketest.RecordedRequest
	for _, request := range api.server.RequestsTo("PUT", "/on-calls") {
		if !strings.Contains(request.Path, "/layers/") {
			writes = append(writes, request)
		}
	}
	return writes
}

// layerWrites returns the layer requests of a method (POST/PUT/DELETE) whose
// path is under /layers/.
func (api *fakeOncallAPI) layerWrites(method string) []spiketest.RecordedRequest {
	var writes []spiketest.RecordedRequest
	for _, request := range api.server.RequestsTo(method, "/on-calls") {
		if strings.Contains(request.Path, "/layers") {
			writes = append(writes, request)
		}
	}
	return writes
}

func checkFake(assertion func() error) resource.TestCheckFunc {
	return func(*terraform.State) error { return assertion() }
}

const lifecycleCreateConfig = `
resource "spike_oncall_schedule" "test" {
  name     = "Platform primary"
  timezone = "Europe/London"

  layers = [
    {
      users    = ["` + spiketest.AdaUserID + `", "` + spiketest.BenUserID + `"]
      rotation = { length = 1, unit = "weeks", handoff = "09:00", handoff_day = "monday" }
      restriction = {
        type    = "weekly"
        windows = [{ from_day = "monday", from_time = "09:00", to_day = "friday", to_time = "18:00" }]
      }
    },
    {
      users    = ["` + spiketest.BenUserID + `"]
      rotation = { length = 12, unit = "hours" }
    },
  ]
}
`

// lifecycleUpdateConfig renames the schedule, reorders layer 0's users, adds a
// daily restriction to layer 1 and appends a third layer.
const lifecycleUpdateConfig = `
resource "spike_oncall_schedule" "test" {
  name     = "Platform primary (tuned)"
  timezone = "Europe/London"

  layers = [
    {
      users    = ["` + spiketest.BenUserID + `", "` + spiketest.AdaUserID + `"]
      rotation = { length = 2, unit = "weeks", handoff = "10:00", handoff_day = "tuesday" }
      restriction = {
        type    = "weekly"
        windows = [{ from_day = "monday", from_time = "09:00", to_day = "friday", to_time = "18:00" }]
      }
    },
    {
      users       = ["` + spiketest.BenUserID + `"]
      rotation    = { length = 12, unit = "hours" }
      restriction = { type = "daily", from = "08:00", to = "20:00" }
    },
    {
      users    = ["` + spiketest.AdaUserID + `"]
      rotation = { length = 1, unit = "days" }
    },
  ]
}
`

// lifecycleClearedConfig drops back to a single layer with every optional layer
// attribute unset.
const lifecycleClearedConfig = `
resource "spike_oncall_schedule" "test" {
  name     = "Platform primary (tuned)"
  timezone = "Europe/London"

  layers = [
    {
      users    = ["` + spiketest.AdaUserID + `"]
      rotation = { length = 1, unit = "days" }
    },
  ]
}
`

func TestOncallScheduleResourceLifecycle(t *testing.T) {
	api := newFakeOncallAPI(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(resourceCatalog),
		CheckDestroy: checkFake(func() error {
			if count := api.liveScheduleCount(); count != 0 {
				return fmt.Errorf("%d schedules were left un-archived", count)
			}
			if archives := api.scheduleArchives(); len(archives) != 1 {
				return fmt.Errorf("expected exactly one schedule archive, got %d", len(archives))
			}
			// A destroy must not send x-team-id, so it works after the team is gone.
			if archive := api.scheduleArchives()[0]; archive.TeamID != "" {
				return fmt.Errorf("the archive carried x-team-id %q; it must send none", archive.TeamID)
			}
			return nil
		}),
		Steps: []resource.TestStep{
			{
				Config: api.config(lifecycleCreateConfig),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(scheduleAddress, tfjsonpath.New("id"),
						knownvalue.StringRegexp(regexp.MustCompile(`^[0-9a-f]{24}$`))),
					expectString(scheduleAddress, "team_id", spiketest.PlatformTeamID),
					expectStrings(scheduleAddress, "team_ids", spiketest.PlatformTeamID),
					expectString(scheduleAddress, "timezone", "Europe/London"),
					statecheck.ExpectKnownValue(scheduleAddress, tfjsonpath.New("layers").AtSliceIndex(0).AtMapKey("index"),
						knownvalue.Int64Exact(0)),
					statecheck.ExpectKnownValue(scheduleAddress, tfjsonpath.New("layers").AtSliceIndex(0).AtMapKey("rotation").AtMapKey("handoff"),
						knownvalue.StringExact("09:00")),
					statecheck.ExpectKnownValue(scheduleAddress, tfjsonpath.New("layers").AtSliceIndex(0).AtMapKey("rotation").AtMapKey("handoff_day"),
						knownvalue.StringExact("monday")),
					statecheck.ExpectKnownValue(scheduleAddress, tfjsonpath.New("layers").AtSliceIndex(0).AtMapKey("restriction").AtMapKey("windows").AtSliceIndex(0).AtMapKey("to_day"),
						knownvalue.StringExact("friday")),
					// A layer with an hours rotation defaults handoff to 00:00 and
					// has no restriction.
					statecheck.ExpectKnownValue(scheduleAddress, tfjsonpath.New("layers").AtSliceIndex(1).AtMapKey("rotation").AtMapKey("handoff"),
						knownvalue.StringExact("00:00")),
					statecheck.ExpectKnownValue(scheduleAddress, tfjsonpath.New("layers").AtSliceIndex(1).AtMapKey("restriction"),
						knownvalue.Null()),
				},
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: checkFake(func() error {
					creates := api.server.RequestsTo("POST", "/on-calls")
					if len(creates) != 1 || creates[0].TeamID != spiketest.PlatformTeamID {
						return fmt.Errorf("expected one create with x-team-id Platform, got %+v", creates)
					}
					stored := api.liveSchedule(t)
					if len(stored.Layers) != 2 {
						return fmt.Errorf("expected 2 stored layers, got %d", len(stored.Layers))
					}
					if !equalStrings(stored.Layers[0].Users, []string{spiketest.AdaUserID, spiketest.BenUserID}) {
						return fmt.Errorf("layer 0 users = %v, want Ada then Ben", stored.Layers[0].Users)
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
				Config: api.config(lifecycleUpdateConfig),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(scheduleAddress, plancheck.ResourceActionUpdate),
					},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					expectString(scheduleAddress, "name", "Platform primary (tuned)"),
					statecheck.ExpectKnownValue(scheduleAddress, tfjsonpath.New("layers"),
						knownvalue.ListSizeExact(3)),
					statecheck.ExpectKnownValue(scheduleAddress, tfjsonpath.New("layers").AtSliceIndex(1).AtMapKey("restriction").AtMapKey("type"),
						knownvalue.StringExact("daily")),
					statecheck.ExpectKnownValue(scheduleAddress, tfjsonpath.New("layers").AtSliceIndex(1).AtMapKey("restriction").AtMapKey("from"),
						knownvalue.StringExact("08:00")),
				},
				Check: checkFake(func() error {
					stored := api.liveSchedule(t)
					if len(stored.Layers) != 3 {
						return fmt.Errorf("expected 3 stored layers, got %d", len(stored.Layers))
					}
					if !equalStrings(stored.Layers[0].Users, []string{spiketest.BenUserID, spiketest.AdaUserID}) {
						return fmt.Errorf("layer 0 users = %v, want Ben then Ada after the reorder", stored.Layers[0].Users)
					}
					if stored.Name != "Platform primary (tuned)" {
						return fmt.Errorf("name was not updated: %q", stored.Name)
					}
					return nil
				}),
			},
			{
				Config: api.config(lifecycleClearedConfig),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(scheduleAddress, tfjsonpath.New("layers"),
						knownvalue.ListSizeExact(1)),
					statecheck.ExpectKnownValue(scheduleAddress, tfjsonpath.New("layers").AtSliceIndex(0).AtMapKey("restriction"),
						knownvalue.Null()),
					statecheck.ExpectKnownValue(scheduleAddress, tfjsonpath.New("layers").AtSliceIndex(0).AtMapKey("rotation").AtMapKey("handoff_day"),
						knownvalue.Null()),
				},
				Check: checkFake(func() error {
					stored := api.liveSchedule(t)
					if len(stored.Layers) != 1 {
						return fmt.Errorf("expected 1 stored layer after clearing, got %d", len(stored.Layers))
					}
					if deletes := api.layerWrites("DELETE"); len(deletes) == 0 {
						return fmt.Errorf("removing layers should have sent layer DELETEs")
					}
					return nil
				}),
			},
		},
	})
}

// TestOncallScheduleResourceUpdateOnlyWritesChangedLayers proves the provider
// writes a layer only when it changed, so unchanged layers' on-call people are
// not re-notified.
func TestOncallScheduleResourceUpdateOnlyWritesChangedLayers(t *testing.T) {
	api := newFakeOncallAPI(t)
	const threeLayers = `
resource "spike_oncall_schedule" "test" {
  name = "Rota"
  layers = [
    { users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks" } },
    { users = ["` + spiketest.BenUserID + `"], rotation = { length = 1, unit = "weeks" } },
    { users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks" } },
  ]
}
`
	// Only layer 1's users change; name and layers 0 and 2 are untouched.
	const oneLayerChanged = `
resource "spike_oncall_schedule" "test" {
  name = "Rota"
  layers = [
    { users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks" } },
    { users = ["` + spiketest.AdaUserID + `", "` + spiketest.BenUserID + `"], rotation = { length = 1, unit = "weeks" } },
    { users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks" } },
  ]
}
`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(resourceCatalog),
		Steps: []resource.TestStep{
			{Config: api.config(threeLayers)},
			{
				Config: api.config(oneLayerChanged),
				Check: checkFake(func() error {
					if writes := api.settingsWrites(); len(writes) != 0 {
						return fmt.Errorf("no top-level field changed, so no PUT /on-calls/:id was expected, got %d", len(writes))
					}
					layerPUTs := api.layerWrites("PUT")
					if len(layerPUTs) != 1 {
						return fmt.Errorf("only layer 1 changed, so exactly one layer PUT was expected, got %d", len(layerPUTs))
					}
					stored := api.liveSchedule(t)
					wantPath := "/on-calls/" + stored.ID + "/layers/" + stored.Layers[1].ID
					if layerPUTs[0].Path != wantPath {
						return fmt.Errorf("the layer PUT went to %s, want layer 1 at %s", layerPUTs[0].Path, wantPath)
					}
					if len(api.layerWrites("POST")) != 0 || len(api.layerWrites("DELETE")) != 0 {
						return fmt.Errorf("no layers were added or removed, so no layer POST/DELETE was expected")
					}
					return nil
				}),
			},
		},
	})
}

func TestOncallScheduleResourceTeamDefaultsAndRefusesForeignTeam(t *testing.T) {
	api := newFakeOncallAPI(t)
	minimal := func(teamAttribute string) string {
		return api.config(`
resource "spike_oncall_schedule" "test" {
  ` + teamAttribute + `
  name   = "Rota"
  layers = [{ users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks" } }]
}
`)
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(resourceCatalog),
		Steps: []resource.TestStep{
			{
				Config: minimal(""),
				ConfigStateChecks: []statecheck.StateCheck{
					expectString(scheduleAddress, "team_id", spiketest.PlatformTeamID),
				},
				Check: checkFake(func() error {
					creates := api.server.RequestsTo("POST", "/on-calls")
					if len(creates) != 1 || creates[0].TeamID != spiketest.PlatformTeamID {
						return fmt.Errorf("create must carry x-team-id Platform, got %+v", creates)
					}
					return nil
				}),
			},
			{
				Config:      minimal(`team_id = "` + spiketest.ForeignTeamID + `"`),
				ExpectError: acctest.ErrorText("Unknown team"),
			},
		},
	})
}

func TestOncallScheduleResourceChangesTeamInPlace(t *testing.T) {
	api := newFakeOncallAPI(t)
	withTeam := func(teamID string) string {
		return api.config(`
resource "spike_oncall_schedule" "test" {
  team_id = "` + teamID + `"
  name    = "Rota"
  layers  = [{ users = ["` + spiketest.BenUserID + `"], rotation = { length = 1, unit = "weeks" } }]
}
`)
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(resourceCatalog),
		Steps: []resource.TestStep{
			{Config: withTeam(spiketest.PlatformTeamID)},
			{
				Config: withTeam(spiketest.PaymentsTeamID),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						// A team change is in place, never a replacement.
						plancheck.ExpectResourceAction(scheduleAddress, plancheck.ResourceActionUpdate),
					},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					expectString(scheduleAddress, "team_id", spiketest.PaymentsTeamID),
					expectStrings(scheduleAddress, "team_ids", spiketest.PaymentsTeamID),
				},
				Check: checkFake(func() error {
					writes := api.settingsWrites()
					if len(writes) != 1 {
						return fmt.Errorf("a team change sends one PUT /on-calls/:id, got %d", len(writes))
					}
					if !strings.Contains(string(writes[0].Body), spiketest.PaymentsTeamID) {
						return fmt.Errorf("the team change body did not carry teamId: %s", writes[0].Body)
					}
					stored := api.liveSchedule(t)
					if !equalStrings(stored.TeamIDs, []string{spiketest.PaymentsTeamID}) {
						return fmt.Errorf("stored teams = %v, want Payments only", stored.TeamIDs)
					}
					return nil
				}),
			},
		},
	})
}

func TestOncallScheduleResourceIsRecreatedAfterAnOutOfBandArchive(t *testing.T) {
	api := newFakeOncallAPI(t)
	const config = `
resource "spike_oncall_schedule" "test" {
  name   = "Rota"
  layers = [{ users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks" } }]
}
`
	var firstID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(resourceCatalog),
		Steps: []resource.TestStep{
			{
				Config: api.config(config),
				Check: checkFake(func() error {
					firstID = api.liveSchedule(t).ID
					return nil
				}),
			},
			{
				// Someone archives the schedule in the dashboard. The config
				// read's own 404 makes Read drop it from state, so the next plan
				// re-creates it.
				PreConfig: func() { api.archive(firstID) },
				Config:    api.config(config),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(scheduleAddress, plancheck.ResourceActionCreate),
					},
				},
				Check: checkFake(func() error {
					if replacement := api.liveSchedule(t); replacement.ID == firstID {
						return fmt.Errorf("the archived schedule should have been replaced by a new one")
					}
					return nil
				}),
			},
		},
	})
}

// TestOncallScheduleResourceImportsAMultiTeamScheduleAsItsFirstTeam imports a
// schedule the dashboard shares between two teams. Read takes team_id from the
// first team and warns that any change collapses the schedule to it (resource.go
// Read's importing && len(TeamIDs) > 1 branch).
func TestOncallScheduleResourceImportsAMultiTeamScheduleAsItsFirstTeam(t *testing.T) {
	api := newFakeOncallAPI(t)
	scheduleID := api.addSchedule(fakeSchedule{
		Name:    "Shared rota",
		TeamIDs: []string{spiketest.PlatformTeamID, spiketest.PaymentsTeamID},
		Layers: []*fakeLayer{
			{ID: api.server.NewID(), Users: []string{spiketest.AdaUserID}, Unit: "weeks", Handoff: "00:00", Length: intPointer(1)},
		},
	})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(resourceCatalog),
		Steps: []resource.TestStep{{
			Config: api.config(`
resource "spike_oncall_schedule" "test" {
  name   = "Shared rota"
  layers = [{ users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks" } }]
}
`),
			ResourceName:  scheduleAddress,
			ImportState:   true,
			ImportStateId: scheduleID,
			ImportStateCheck: func(states []*terraform.InstanceState) error {
				if len(states) != 1 {
					return fmt.Errorf("expected one imported instance, got %d", len(states))
				}
				attributes := states[0].Attributes
				if attributes["team_id"] != spiketest.PlatformTeamID {
					return fmt.Errorf("team_id = %q, want the first team %q", attributes["team_id"], spiketest.PlatformTeamID)
				}
				if attributes["team_ids.#"] != "2" ||
					attributes["team_ids.0"] != spiketest.PlatformTeamID ||
					attributes["team_ids.1"] != spiketest.PaymentsTeamID {
					return fmt.Errorf("team_ids = %v, want both teams in order", attributes)
				}
				return nil
			},
		}},
	})
}

func TestOncallScheduleResourceRefusesUnknownUsers(t *testing.T) {
	api := newFakeOncallAPI(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(resourceCatalog),
		Steps: []resource.TestStep{{
			// Cy is a removed member; the provider refuses the id before any
			// write, because Spike would silently put nobody on call.
			Config: api.config(`
resource "spike_oncall_schedule" "test" {
  name   = "Rota"
  layers = [{ users = ["` + spiketest.RemovedUserID + `"], rotation = { length = 1, unit = "weeks" } }]
}
`),
			ExpectError: acctest.ErrorText("Unknown user"),
		}},
	})
	if creates := api.server.RequestsTo("POST", "/on-calls"); len(creates) != 0 {
		t.Fatalf("an unknown user must stop the create, got %d creates", len(creates))
	}
}

func TestOncallScheduleResourceCreateIsNeverRetriedAndExplainsPossibleOrphans(t *testing.T) {
	api := newFakeOncallAPI(t)
	api.failCreateAfterSaving = true

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(resourceCatalog),
		Steps: []resource.TestStep{{
			Config: api.config(`
resource "spike_oncall_schedule" "test" {
  name   = "Rota"
  layers = [{ users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks" } }]
}
`),
			ExpectError: acctest.ErrorText("Spike may have created the schedule", "terraform import"),
		}},
	})
	if creates := api.server.RequestsTo("POST", "/on-calls"); len(creates) != 1 {
		t.Fatalf("create must never be retried, got %d attempts", len(creates))
	}
}

// TestScheduleConfigAndArchiveDistinguishTheTwo404Shapes checks the api layer
// directly: the route's own 404 reads as errScheduleNotFound (missing/archived,
// and success for a destroy), while a catch-all 404 from a Spike API without
// the routes stays an error.
func TestScheduleConfigAndArchiveDistinguishTheTwo404Shapes(t *testing.T) {
	api := newFakeOncallAPI(t)
	archivedID := api.addSchedule(fakeSchedule{
		Name: "Old rota", TeamIDs: []string{spiketest.PlatformTeamID},
		Layers: []*fakeLayer{{ID: api.server.NewID(), Users: []string{spiketest.AdaUserID}, Unit: "weeks", Handoff: "00:00", Length: intPointer(1)}},
	})
	api.archive(archivedID)
	schedules := scheduleAPI{client: fakeClient(t, api.server.URL)}

	if _, err := schedules.getConfig(context.Background(), archivedID); !errors.Is(err, errScheduleNotFound) {
		t.Errorf("getConfig on an archived schedule = %v, want errScheduleNotFound", err)
	}
	if err := schedules.archive(context.Background(), archivedID); !errors.Is(err, errScheduleNotFound) {
		t.Errorf("archive on an archived schedule = %v, want errScheduleNotFound (idempotent success)", err)
	}

	// A Spike API without the routes answers the catch-all "route not found" 404.
	bareServer := spiketest.New(t)
	bareSchedules := scheduleAPI{client: fakeClient(t, bareServer.URL)}
	missingID := bareServer.NewID()

	_, configErr := bareSchedules.getConfig(context.Background(), missingID)
	if errors.Is(configErr, errScheduleNotFound) {
		t.Errorf("a missing config route must not read as not-found: %v", configErr)
	}
	if apiError, ok := client.AsAPIError(configErr); !ok || !apiError.RouteMissing {
		t.Errorf("getConfig against a routeless API should report the route missing, got %v", configErr)
	}
	if err := bareSchedules.archive(context.Background(), missingID); errors.Is(err, errScheduleNotFound) {
		t.Errorf("a missing archive route must not read as success: %v", err)
	}
}

func TestOncallScheduleResourceRejectsInvalidConfiguration(t *testing.T) {
	const oneLayer = `layers = [{ users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks" } }]`

	cases := []struct {
		name        string
		attributes  string
		expectError string
	}{
		{"name with surrounding whitespace", `name = "Rota "` + "\n" + oneLayer, "must not be empty or start or end with whitespace"},
		{"empty name", `name = ""` + "\n" + oneLayer, "must not be empty or start or end with whitespace"},
		{"no layers", `name = "Rota"` + "\n" + `layers = []`, "at least 1"},
		{"empty users", `name = "Rota"` + "\n" + `layers = [{ users = [], rotation = { length = 1, unit = "weeks" } }]`, "at least 1"},
		{"uppercase user id", `name = "Rota"` + "\n" + `layers = [{ users = ["64A000000000000000000021"], rotation = { length = 1, unit = "weeks" } }]`, "24 lowercase hexadecimal characters"},
		{"zero rotation length", `name = "Rota"` + "\n" + `layers = [{ users = ["` + spiketest.AdaUserID + `"], rotation = { length = 0, unit = "weeks" } }]`, "at least 1"},
		{"unknown rotation unit", `name = "Rota"` + "\n" + `layers = [{ users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "fortnights" } }]`, "value must be one of"},
		{"handoff without leading zero", `name = "Rota"` + "\n" + `layers = [{ users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks", handoff = "9:00" } }]`, "HH:MM"},
		{"handoff_day on non-weekly rotation", `name = "Rota"` + "\n" + `layers = [{ users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "days", handoff_day = "monday" } }]`, "handoff_day applies only to weekly rotations"},
		{"unknown handoff_day", `name = "Rota"` + "\n" + `layers = [{ users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks", handoff_day = "someday" } }]`, "value must be one of"},
		{"unknown restriction type", `name = "Rota"` + "\n" + `layers = [{ users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks" }, restriction = { type = "monthly" } }]`, "value must be one of"},
		{"daily restriction missing from", `name = "Rota"` + "\n" + `layers = [{ users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks" }, restriction = { type = "daily", to = "18:00" } }]`, "A daily restriction requires from"},
		{"daily restriction missing to", `name = "Rota"` + "\n" + `layers = [{ users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks" }, restriction = { type = "daily", from = "09:00" } }]`, "A daily restriction requires to"},
		{"daily restriction with windows", `name = "Rota"` + "\n" + `layers = [{ users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks" }, restriction = { type = "daily", from = "09:00", to = "18:00", windows = [{ from_day = "monday", from_time = "09:00", to_day = "friday", to_time = "18:00" }] } }]`, "windows applies only to a weekly restriction"},
		{"weekly restriction missing windows", `name = "Rota"` + "\n" + `layers = [{ users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks" }, restriction = { type = "weekly" } }]`, "A weekly restriction requires at least one window"},
		{"weekly restriction with from", `name = "Rota"` + "\n" + `layers = [{ users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks" }, restriction = { type = "weekly", from = "09:00", windows = [{ from_day = "monday", from_time = "09:00", to_day = "friday", to_time = "18:00" }] } }]`, "from applies only to a daily restriction"},
		{"weekly restriction with to", `name = "Rota"` + "\n" + `layers = [{ users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks" }, restriction = { type = "weekly", to = "18:00", windows = [{ from_day = "monday", from_time = "09:00", to_day = "friday", to_time = "18:00" }] } }]`, "to applies only to a daily restriction"},
		{"window day out of range", `name = "Rota"` + "\n" + `layers = [{ users = ["` + spiketest.AdaUserID + `"], rotation = { length = 1, unit = "weeks" }, restriction = { type = "weekly", windows = [{ from_day = "funday", from_time = "09:00", to_day = "friday", to_time = "18:00" }] } }]`, "value must be one of"},
		{"empty timezone", `name = "Rota"` + "\n" + `timezone = ""` + "\n" + oneLayer, "Invalid time zone"},
		{"Local timezone", `name = "Rota"` + "\n" + `timezone = "Local"` + "\n" + oneLayer, "Invalid time zone"},
		{"uppercase team id", `team_id = "64A000000000000000000011"` + "\n" + `name = "Rota"` + "\n" + oneLayer, "24 lowercase hexadecimal characters"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			api := newFakeOncallAPI(t)
			hcl := "resource \"spike_oncall_schedule\" \"test\" {\n" + testCase.attributes + "\n}\n"
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories(resourceCatalog),
				Steps: []resource.TestStep{{
					Config:      api.config(hcl),
					PlanOnly:    true,
					ExpectError: acctest.ErrorText(testCase.expectError),
				}},
			})
			if creates := api.server.RequestsTo("POST", "/on-calls"); len(creates) != 0 {
				t.Fatalf("an invalid configuration must never reach Spike")
			}
		})
	}
}

// ---------------------------------------------------------------------------
// small test helpers

func fakeClient(t *testing.T, baseURL string) *client.Client {
	t.Helper()
	api, err := client.New(client.Config{BaseURL: baseURL, APIKey: spiketest.APIKey})
	if err != nil {
		t.Fatalf("building a client for the fake API: %v", err)
	}
	return api
}

func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for index := range got {
		if got[index] != want[index] {
			return false
		}
	}
	return true
}
