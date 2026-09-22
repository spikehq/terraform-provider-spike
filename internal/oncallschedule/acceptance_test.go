package oncallschedule

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	frameworkresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-testing/compare"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/provider"
	"github.com/spikehq/terraform-provider-spike/internal/user"
)

// liveScheduleIDVariable names the environment variable that points the live
// test at an existing on-call schedule.
const liveScheduleIDVariable = "SPIKE_ONCALL_SCHEDULE_ID"

// TestAccOncallScheduleDataSource reads a live schedule by id and by name, and
// asks for an id Spike does not know.
//
// It needs an existing schedule, named by SPIKE_ONCALL_SCHEDULE_ID, whose name
// is unique within its first team. The test deliberately does not create its
// own: an API key can create a schedule but cannot delete one, so every run would
// leave behind a schedule that keeps putting a real member on call. Instead it
// only reads, and CheckDestroy confirms the schedule is still live and unchanged
// afterwards.
func TestAccOncallScheduleDataSource(t *testing.T) {
	scheduleID := os.Getenv(liveScheduleIDVariable)
	var nameBeforeTest string

	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			acctest.PreCheckLive(t)
			if scheduleID == "" {
				t.Skipf("set %s to the id of an existing on-call schedule: this test cannot create one, "+
					"because Spike has no API-key route to delete it again", liveScheduleIDVariable)
			}
			nameBeforeTest = liveScheduleName(t, scheduleID)
		},
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy: func(*terraform.State) error {
			// A data source must never change what it reads.
			nameAfterTest, err := readLiveSchedule(t, scheduleID)
			if err != nil {
				return fmt.Errorf("on-call schedule %s is no longer readable after the test: %w", scheduleID, err)
			}
			if nameAfterTest != nameBeforeTest {
				return fmt.Errorf("on-call schedule %s was renamed from %q to %q during the test",
					scheduleID, nameBeforeTest, nameAfterTest)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: acctest.LiveProviderBlock + fmt.Sprintf(`
data "spike_oncall_schedule" "by_id" {
  id = %q
}

data "spike_oncall_schedule" "by_name" {
  name    = data.spike_oncall_schedule.by_id.name
  team_id = data.spike_oncall_schedule.by_id.team_id
}
`, scheduleID),
				ConfigStateChecks: []statecheck.StateCheck{
					expectString("data.spike_oncall_schedule.by_id", "id", scheduleID),
					statecheck.CompareValuePairs(
						"data.spike_oncall_schedule.by_id", tfjsonpath.New("id"),
						"data.spike_oncall_schedule.by_name", tfjsonpath.New("id"),
						compare.ValuesSame(),
					),
					statecheck.ExpectKnownValue("data.spike_oncall_schedule.by_id", tfjsonpath.New("timezone"),
						knownvalue.StringRegexp(regexp.MustCompile(`^\S+$`))),
					statecheck.ExpectKnownValue("data.spike_oncall_schedule.by_id", tfjsonpath.New("team_id"),
						knownvalue.NotNull()),
				},
				Check: resource.TestCheckResourceAttrWith("data.spike_oncall_schedule.by_id", "name",
					func(name string) error {
						if name != nameBeforeTest {
							return fmt.Errorf("name = %q, but Spike reports %q", name, nameBeforeTest)
						}
						return nil
					}),
			},
			{
				// Spike may answer an unknown id with an empty record or with the
				// route's own 404; both must read as "not found".
				Config:      acctest.LiveProviderBlock + `data "spike_oncall_schedule" "missing" { id = "ffffffffffffffffffffffff" }`,
				ExpectError: regexp.MustCompile(`On-call schedule not found`),
			},
		},
	})
}

// readLiveSchedule reads a schedule's name straight from the live API.
func readLiveSchedule(t *testing.T, scheduleID string) (string, error) {
	t.Helper()
	schedules := scheduleAPI{client: acctest.LiveClient(t)}
	schedule, err := schedules.get(acctest.LiveContext(), scheduleID)
	return schedule.Name, err
}

// liveScheduleName is readLiveSchedule for preconditions: it fails the test
// when the schedule cannot be read.
func liveScheduleName(t *testing.T, scheduleID string) string {
	t.Helper()
	name, err := readLiveSchedule(t, scheduleID)
	if err != nil {
		t.Fatalf("%s=%s does not name a live on-call schedule: %v", liveScheduleIDVariable, scheduleID, err)
	}
	return name
}

// oncallRoutesEnv gates the resource's live acceptance test. The resource needs
// two API routes (GET /on-calls/:id/config and DELETE /on-calls/:id) that are
// not deployed everywhere yet, so the test skips unless this is set.
const oncallRoutesEnv = "SPIKE_ACC_ONCALL_ROUTES"

// liveResourceCatalog serves the resource and the spike_user data source the
// live test looks a member up with.
var liveResourceCatalog = provider.Catalog{
	Resources:   []func() frameworkresource.Resource{NewResource},
	DataSources: []func() datasource.DataSource{NewDataSource, user.NewDataSource},
}

// TestAccOncallScheduleResource creates, imports, updates and destroys a real
// schedule. It pages a real member, so it skips unless SPIKE_ACC_ONCALL_ROUTES
// confirms the deployment has the two routes the resource needs; without them
// every run would fail, and a create that half-succeeded could leave a schedule
// that keeps paging someone.
func TestAccOncallScheduleResource(t *testing.T) {
	if os.Getenv(resource.EnvTfAcc) == "" {
		t.Skipf("live acceptance test: set %s=1 and the SPIKE_* variables to run it", resource.EnvTfAcc)
	}
	if os.Getenv(oncallRoutesEnv) == "" {
		t.Skipf("the spike_oncall_schedule resource needs the GET /on-calls/:id/config and "+
			"DELETE /on-calls/:id routes, which are not deployed yet; set %s=1 once they are", oncallRoutesEnv)
	}
	acctest.PreCheckLive(t)
	responderEmail := acctest.LiveMemberEmail(t)
	name := acctest.RandomName("oncall")

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { acctest.PreCheckLive(t) },
		ProtoV6ProviderFactories: acctest.Factories(liveResourceCatalog),
		CheckDestroy:             liveSchedulesArchived(t),
		Steps: []resource.TestStep{
			{
				Config: liveScheduleConfig(responderEmail, `
  name     = "`+name+`"
  timezone = "Europe/London"
  layers = [
    {
      users    = [data.spike_user.responder.id]
      rotation = { length = 1, unit = "weeks", handoff = "09:00", handoff_day = "monday" }
    },
  ]
`),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(scheduleAddress, tfjsonpath.New("team_id"),
						knownvalue.StringExact(acctest.LiveTeamID())),
					statecheck.ExpectKnownValue(scheduleAddress, tfjsonpath.New("layers").AtSliceIndex(0).AtMapKey("index"),
						knownvalue.Int64Exact(0)),
				},
			},
			{
				ResourceName:      scheduleAddress,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				// Rename, add a restriction and a second layer: an in-place update
				// that exercises the layer PUT, POST and settings PUT together.
				Config: liveScheduleConfig(responderEmail, `
  name     = "`+name+`-renamed"
  timezone = "Europe/London"
  layers = [
    {
      users       = [data.spike_user.responder.id]
      rotation    = { length = 2, unit = "weeks", handoff = "10:00", handoff_day = "tuesday" }
      restriction = { type = "daily", from = "08:00", to = "20:00" }
    },
    {
      users    = [data.spike_user.responder.id]
      rotation = { length = 1, unit = "days" }
    },
  ]
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(scheduleAddress, plancheck.ResourceActionUpdate)},
				},
			},
		},
	})
}

func liveScheduleConfig(responderEmail, body string) string {
	return acctest.LiveProviderBlock + fmt.Sprintf(`
data "spike_user" "responder" {
  email = %q
}

resource "spike_oncall_schedule" "test" {
%s
}
`, responderEmail, body)
}

// liveSchedulesArchived checks that Spike no longer returns any schedule the
// test created: the config route answers its own 404 once a schedule is archived.
func liveSchedulesArchived(t *testing.T) resource.TestCheckFunc {
	return func(state *terraform.State) error {
		schedules := scheduleAPI{client: acctest.LiveClient(t)}
		for _, resourceState := range state.RootModule().Resources {
			if resourceState.Type != "spike_oncall_schedule" {
				continue
			}
			_, err := schedules.getConfig(acctest.LiveContext(), resourceState.Primary.ID)
			if errors.Is(err, errScheduleNotFound) {
				continue
			}
			if err != nil {
				return fmt.Errorf("checking on-call schedule %s: %w", resourceState.Primary.ID, err)
			}
			return fmt.Errorf("on-call schedule %s is still live after destroy", resourceState.Primary.ID)
		}
		return nil
	}
}
