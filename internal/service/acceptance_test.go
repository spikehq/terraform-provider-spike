package service_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/compare"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/service"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// TestAccServiceResource runs create → import (both id forms) → update →
// destroy against a real Spike API. It creates and archives one service in
// SPIKE_TEAM_ID; Spike emails the team's members about both.
func TestAccServiceResource(t *testing.T) {
	name := acctest.RandomName("service")
	renamed := name + "-renamed"
	const address = "spike_service.test"

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { acctest.PreCheckLive(t) },
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		CheckDestroy:             checkLiveServicesArchived(t),
		Steps: []resource.TestStep{
			{
				Config: acctest.LiveProviderBlock + fmt.Sprintf(`
resource "spike_service" "test" {
  name        = %q
  description = "Created by the Terraform provider acceptance tests"
}
`, name),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(address, tfjsonpath.New("id"), knownvalue.StringRegexp(objectIDPattern)),
					statecheck.ExpectKnownValue(address, tfjsonpath.New("team_id"), knownvalue.StringExact(acctest.LiveTeamID())),
					statecheck.ExpectKnownValue(address, tfjsonpath.New("counter_id"), knownvalue.NotNull()),
					statecheck.ExpectKnownValue(address, tfjsonpath.New("created_at"), knownvalue.NotNull()),
				},
			},
			{
				ResourceName:      address,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				ResourceName:      address,
				ImportState:       true,
				ImportStateVerify: true,
				ImportStateIdFunc: teamAndCounterImportID(address),
			},
			{
				// Rename, clear the description, and look it up by name.
				Config: acctest.LiveProviderBlock + fmt.Sprintf(`
resource "spike_service" "test" {
  name = %q
}

data "spike_service" "by_name" {
  name = spike_service.test.name
}
`, renamed),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(address, plancheck.ResourceActionUpdate)},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(address, tfjsonpath.New("name"), knownvalue.StringExact(renamed)),
					statecheck.ExpectKnownValue(address, tfjsonpath.New("description"), knownvalue.Null()),
					statecheck.CompareValuePairs(address, tfjsonpath.New("id"),
						"data.spike_service.by_name", tfjsonpath.New("id"), compare.ValuesSame()),
				},
			},
		},
	})
}

// checkLiveServicesArchived confirms every service the final state managed is
// archived (or unknown to Spike) after destroy. Data sources in the state
// only read services, so they are skipped.
func checkLiveServicesArchived(t *testing.T) resource.TestCheckFunc {
	return func(state *terraform.State) error {
		api := acctest.LiveClient(t)
		for address, resourceState := range state.RootModule().Resources {
			isManaged := !strings.HasPrefix(address, "data.")
			if !isManaged || resourceState.Type != "spike_service" {
				continue
			}
			serviceID := resourceState.Primary.ID

			gone, err := service.IsArchivedOrGone(acctest.LiveContext(), api, acctest.LiveTeamID(), serviceID)
			if err != nil {
				return fmt.Errorf("checking service %s after destroy: %w", serviceID, err)
			}
			if !gone {
				return fmt.Errorf("service %s is still live after destroy", serviceID)
			}
		}
		return nil
	}
}

// The live CheckDestroy only runs against a real Spike stack, so this test
// runs it against the fake: archived and unknown services count as destroyed,
// a live one does not, and data sources are not checked at all.
func TestLiveCheckDestroyReadsServicesLikeTheResource(t *testing.T) {
	server, fake := newFakeServices(t)
	t.Setenv("SPIKE_API_URL", server.URL)
	t.Setenv("SPIKE_API_KEY", spiketest.APIKey)
	t.Setenv("SPIKE_TEAM_ID", spiketest.PlatformTeamID)

	archivedID := fake.insert(fakeService{Name: "Archived", Teams: []string{spiketest.PlatformTeamID}, Archived: true})
	liveID := fake.insert(fakeService{Name: "Live", Teams: []string{spiketest.PaymentsTeamID}})
	const unknownID = "65ffffffffffffffffffffff"
	checkDestroyed := checkLiveServicesArchived(t)

	destroyed := stateOfServices(map[string]string{
		"spike_service.archived": archivedID,
		"spike_service.unknown":  unknownID,
		// A data source still reading a live service is not a leftover.
		"data.spike_service.live": liveID,
	})
	if err := checkDestroyed(destroyed); err != nil {
		t.Fatalf("archived and unknown services are destroyed, and data sources are not checked; got %v", err)
	}

	leftOver := stateOfServices(map[string]string{"spike_service.live": liveID})
	if err := checkDestroyed(leftOver); err == nil || !strings.Contains(err.Error(), "still live after destroy") {
		t.Fatalf("a live managed service must fail the check, got %v", err)
	}
}

// stateOfServices builds a state holding spike_service entries, keyed by
// address ("data." for data sources), with the given ids.
func stateOfServices(idsByAddress map[string]string) *terraform.State {
	state := terraform.NewState()
	for address, serviceID := range idsByAddress {
		state.RootModule().Resources[address] = &terraform.ResourceState{
			Type:    "spike_service",
			Primary: &terraform.InstanceState{ID: serviceID},
		}
	}
	return state
}
