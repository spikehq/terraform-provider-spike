package service_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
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
	"github.com/spikehq/terraform-provider-spike/internal/provider"
	"github.com/spikehq/terraform-provider-spike/internal/service"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

var catalog = provider.Catalog{
	Resources:   []func() frameworkresource.Resource{service.NewResource},
	DataSources: []func() datasource.DataSource{service.NewDataSource},
}

const checkoutAddress = "spike_service.checkout"

var objectIDPattern = regexp.MustCompile(`^[0-9a-f]{24}$`)

func TestServiceLifecycle(t *testing.T) {
	server, fake := newFakeServices(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		CheckDestroy:             fake.checkDestroyed,
		Steps: []resource.TestStep{
			{
				// Create in the provider's default team.
				Config: acctest.FakeProviderBlock(server) + `
resource "spike_service" "checkout" {
  name        = "Checkout API"
  description = "Card authorisation and capture"
}
`,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply:             []plancheck.PlanCheck{plancheck.ExpectResourceAction(checkoutAddress, plancheck.ResourceActionCreate)},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(checkoutAddress, tfjsonpath.New("id"), knownvalue.StringRegexp(objectIDPattern)),
					statecheck.ExpectKnownValue(checkoutAddress, tfjsonpath.New("counter_id"), knownvalue.Int64Exact(1)),
					statecheck.ExpectKnownValue(checkoutAddress, tfjsonpath.New("team_id"), knownvalue.StringExact(spiketest.PlatformTeamID)),
					statecheck.ExpectKnownValue(checkoutAddress, tfjsonpath.New("name"), knownvalue.StringExact("Checkout API")),
					statecheck.ExpectKnownValue(checkoutAddress, tfjsonpath.New("description"), knownvalue.StringExact("Card authorisation and capture")),
					statecheck.ExpectKnownValue(checkoutAddress, tfjsonpath.New("created_at"), knownvalue.StringRegexp(regexp.MustCompile(`^\d{4}-\d\d-\d\dT`))),
				},
				Check: expectLastWrite(server, http.MethodPost, "/services/create", spiketest.PlatformTeamID,
					map[string]any{"name": "Checkout API", "desc": "Card authorisation and capture"}),
			},
			{
				ResourceName:      checkoutAddress,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				ResourceName:      checkoutAddress,
				ImportState:       true,
				ImportStateVerify: true,
				ImportStateIdFunc: teamAndCounterImportID(checkoutAddress),
			},
			{
				// Rename and re-describe in place, addressed by counterId.
				Config: acctest.FakeProviderBlock(server) + `
resource "spike_service" "checkout" {
  name        = "Checkout"
  description = "Web and mobile checkout"
}
`,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(checkoutAddress, plancheck.ResourceActionUpdate)},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(checkoutAddress, tfjsonpath.New("name"), knownvalue.StringExact("Checkout")),
					statecheck.ExpectKnownValue(checkoutAddress, tfjsonpath.New("counter_id"), knownvalue.Int64Exact(1)),
				},
				Check: expectLastWrite(server, http.MethodPut, "/services/1/update", spiketest.PlatformTeamID,
					map[string]any{"name": "Checkout", "desc": "Web and mobile checkout"}),
			},
			{
				// Clearing the description still sends desc: leaving it out
				// would also erase it, but "" is explicit and reads back as null.
				Config: acctest.FakeProviderBlock(server) + `
resource "spike_service" "checkout" {
  name = "Checkout"
}
`,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(checkoutAddress, plancheck.ResourceActionUpdate)},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(checkoutAddress, tfjsonpath.New("description"), knownvalue.Null()),
				},
				Check: expectLastWrite(server, http.MethodPut, "/services/1/update", spiketest.PlatformTeamID,
					map[string]any{"name": "Checkout", "desc": ""}),
			},
		},
	})

	archives := server.RequestsTo(http.MethodDelete, "/services/")
	if len(archives) != 1 || archives[0].Path != "/services/1/archive" || archives[0].TeamID != spiketest.PlatformTeamID {
		t.Fatalf("destroy should archive /services/1/archive once in the Platform team, got %+v", archives)
	}
}

func TestServiceTeamIDKeepsItsTeamAndReplacesOnChange(t *testing.T) {
	server, fake := newFakeServices(t)
	var paymentsServiceID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		CheckDestroy:             fake.checkDestroyed,
		Steps: []resource.TestStep{
			{
				Config: acctest.FakeProviderBlock(server) + checkoutInTeam(spiketest.PaymentsTeamID),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(checkoutAddress, tfjsonpath.New("team_id"), knownvalue.StringExact(spiketest.PaymentsTeamID)),
				},
				Check: resource.ComposeTestCheckFunc(
					captureID(checkoutAddress, &paymentsServiceID),
					expectLastWrite(server, http.MethodPost, "/services/create", spiketest.PaymentsTeamID,
						map[string]any{"name": "Checkout", "desc": ""}),
				),
			},
			{
				// Removing team_id keeps the team the service was created in;
				// it does not move it to the provider's default team.
				Config: acctest.FakeProviderBlock(server) + `
resource "spike_service" "checkout" {
  name = "Checkout"
}
`,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(checkoutAddress, tfjsonpath.New("team_id"), knownvalue.StringExact(spiketest.PaymentsTeamID)),
				},
			},
			{
				// Changing it replaces the service: archive in Payments,
				// create in Platform.
				Config: acctest.FakeProviderBlock(server) + checkoutInTeam(spiketest.PlatformTeamID),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(checkoutAddress, plancheck.ResourceActionReplace)},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(checkoutAddress, tfjsonpath.New("team_id"), knownvalue.StringExact(spiketest.PlatformTeamID)),
				},
				Check: resource.ComposeTestCheckFunc(
					expectLastWrite(server, http.MethodDelete, "/services/1/archive", spiketest.PaymentsTeamID, nil),
					expectArchived(fake, &paymentsServiceID),
				),
			},
		},
	})
}

func TestServiceArchivedOrDeletedOutsideTerraformIsCreatedAgain(t *testing.T) {
	server, fake := newFakeServices(t)
	var firstID, secondID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		CheckDestroy:             fake.checkDestroyed,
		Steps: []resource.TestStep{
			{
				Config: acctest.FakeProviderBlock(server) + checkoutInDefaultTeam,
				Check:  captureID(checkoutAddress, &firstID),
			},
			{
				// Spike still returns an archived service (200, archive:true).
				PreConfig: func() { fake.archiveOutOfBand(firstID) },
				Config:    acctest.FakeProviderBlock(server) + checkoutInDefaultTeam,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(checkoutAddress, plancheck.ResourceActionCreate)},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					// Archived services still count when Spike numbers a new one.
					statecheck.ExpectKnownValue(checkoutAddress, tfjsonpath.New("counter_id"), knownvalue.Int64Exact(2)),
				},
				Check: resource.ComposeTestCheckFunc(
					captureID(checkoutAddress, &secondID),
					expectIDChanged(&firstID, &secondID),
				),
			},
			{
				// A service Spike no longer has at all: "No such service found".
				PreConfig: func() { fake.forget(secondID) },
				Config:    acctest.FakeProviderBlock(server) + checkoutInDefaultTeam,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(checkoutAddress, plancheck.ResourceActionCreate)},
				},
			},
		},
	})
}

func TestServiceFollowsAServiceMovedToAnotherTeam(t *testing.T) {
	server, fake := newFakeServices(t)
	var serviceID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		CheckDestroy:             fake.checkDestroyed,
		Steps: []resource.TestStep{
			{
				Config: acctest.FakeProviderBlock(server) + checkoutInDefaultTeam,
				Check:  captureID(checkoutAddress, &serviceID),
			},
			{
				// Migrate-to-team moves the service and keeps its counterId.
				// With team_id unset, Terraform follows it.
				PreConfig: func() { fake.moveToTeam(serviceID, spiketest.PaymentsTeamID) },
				Config:    acctest.FakeProviderBlock(server) + checkoutInDefaultTeam,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(checkoutAddress, tfjsonpath.New("team_id"), knownvalue.StringExact(spiketest.PaymentsTeamID)),
				},
			},
			{
				// Updates now go to the new team.
				Config: acctest.FakeProviderBlock(server) + `
resource "spike_service" "checkout" {
  name = "Checkout v2"
}
`,
				Check: expectLastWrite(server, http.MethodPut, "/services/1/update", spiketest.PaymentsTeamID,
					map[string]any{"name": "Checkout v2", "desc": ""}),
			},
			{
				// A configured team that differs from where the service now
				// lives plans a replacement, archiving through the new team.
				Config: acctest.FakeProviderBlock(server) + `
resource "spike_service" "checkout" {
  name    = "Checkout v2"
  team_id = "` + spiketest.PlatformTeamID + `"
}
`,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(checkoutAddress, plancheck.ResourceActionReplace)},
				},
				Check: resource.ComposeTestCheckFunc(
					expectLastWrite(server, http.MethodDelete, "/services/1/archive", spiketest.PaymentsTeamID, nil),
					expectArchived(fake, &serviceID),
				),
			},
		},
	})
}

func TestServiceWhoseTeamWasDeletedIsRemovedNotStuck(t *testing.T) {
	server, fake := newFakeServices(t)
	var serviceID string
	requestsBeforeDeletion := 0

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		CheckDestroy:             fake.checkDestroyed,
		Steps: []resource.TestStep{
			{
				Config: acctest.FakeProviderBlock(server) + checkoutInTeam(spiketest.PaymentsTeamID),
				Check:  captureID(checkoutAddress, &serviceID),
			},
			{
				// Deleting Payments archives the service it owned alone and
				// removes the team. Reading with the dead team would fail; the
				// refresh must use a live team, see the archive, and plan a new
				// service in the default team.
				PreConfig: func() {
					fake.deleteTeamWithDependents(spiketest.PaymentsTeamID)
					requestsBeforeDeletion = len(server.Requests())
				},
				Config: acctest.FakeProviderBlock(server) + checkoutInDefaultTeam,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(checkoutAddress, plancheck.ResourceActionCreate)},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(checkoutAddress, tfjsonpath.New("team_id"), knownvalue.StringExact(spiketest.PlatformTeamID)),
				},
			},
		},
	})

	for _, request := range server.Requests()[requestsBeforeDeletion:] {
		if request.TeamID == spiketest.PaymentsTeamID {
			t.Fatalf("%s %s named the deleted team in x-team-id", request.Method, request.Path)
		}
	}
	if service, _ := fake.get(serviceID); !service.Archived {
		t.Fatal("deleting the team should have archived the service it owned alone")
	}
}

func TestServiceSharedWithADeletedTeamStaysManaged(t *testing.T) {
	server, fake := newFakeServices(t)
	var serviceID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		CheckDestroy:             fake.checkDestroyed,
		Steps: []resource.TestStep{
			{
				Config: acctest.FakeProviderBlock(server) + checkoutInTeam(spiketest.PaymentsTeamID),
				Check:  captureID(checkoutAddress, &serviceID),
			},
			{
				// The service was also added to Platform, so deleting Payments
				// only detaches it. It is still live and must not be dropped
				// from state or orphaned: Terraform re-homes it in Platform.
				PreConfig: func() {
					fake.addTeam(serviceID, spiketest.PlatformTeamID)
					fake.deleteTeamWithDependents(spiketest.PaymentsTeamID)
				},
				Config: acctest.FakeProviderBlock(server) + checkoutInDefaultTeam,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(checkoutAddress, tfjsonpath.New("team_id"), knownvalue.StringExact(spiketest.PlatformTeamID)),
				},
			},
		},
	})

	expectOneArchive(t, server, "/services/1/archive", spiketest.PlatformTeamID)
}

// A service's team list can include teams from another organisation. Terraform
// must follow a service only into its own organisation's teams, and never send
// a foreign team.
func TestServiceTracksOnlyTeamsOfTheOrganisation(t *testing.T) {
	server, fake := newFakeServices(t)
	var serviceID string

	renamed := func(name string) string {
		return acctest.FakeProviderBlock(server) + `
resource "spike_service" "checkout" {
  name = "` + name + `"
}
`
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		// Also fails if any request carried the foreign team.
		CheckDestroy: fake.checkDestroyed,
		Steps: []resource.TestStep{
			{
				Config: acctest.FakeProviderBlock(server) + checkoutInTeam(spiketest.PaymentsTeamID),
				Check:  captureID(checkoutAddress, &serviceID),
			},
			{
				// Moved out of Payments into a foreign team and Platform, in
				// that order. Terraform follows it to Platform, not to the
				// first team Spike lists.
				PreConfig: func() { fake.setTeams(serviceID, spiketest.ForeignTeamID, spiketest.PlatformTeamID) },
				Config:    renamed("Checkout v2"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(checkoutAddress, plancheck.ResourceActionUpdate)},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(checkoutAddress, tfjsonpath.New("team_id"), knownvalue.StringExact(spiketest.PlatformTeamID)),
				},
				Check: expectLastWrite(server, http.MethodPut, "/services/1/update", spiketest.PlatformTeamID,
					map[string]any{"name": "Checkout v2", "desc": ""}),
			},
			{
				// Now only in the foreign team: no team of the organisation can
				// address it, so the update is refused before anything is sent.
				PreConfig:   func() { fake.setTeams(serviceID, spiketest.ForeignTeamID) },
				Config:      renamed("Checkout v3"),
				ExpectError: wordsPattern(`is in no team of the "Acme" organisation`),
			},
			{
				// Back in Platform, the update and the final archive go through.
				PreConfig: func() { fake.setTeams(serviceID, spiketest.PlatformTeamID) },
				Config:    renamed("Checkout v3"),
				Check: expectLastWrite(server, http.MethodPut, "/services/1/update", spiketest.PlatformTeamID,
					map[string]any{"name": "Checkout v3", "desc": ""}),
			},
		},
	})

	expectOneArchive(t, server, "/services/1/archive", spiketest.PlatformTeamID)
}

// Importing by id takes the team from the service itself. It must be a team
// of the organisation, and never the provider's default team when the
// service is not in it.
func TestServiceImportByIDTracksOnlyTeamsOfTheOrganisation(t *testing.T) {
	server, fake := newFakeServices(t)
	quickSetupDescription := "All the phone and email notifications service. (you can edit this later)"
	// Quick setup creates its service with no team at all.
	quickSetupID := fake.insert(fakeService{Name: "Notification service", Description: &quickSetupDescription,
		CounterID: 1, Teams: []string{}})
	refundsID := fake.insert(fakeService{Name: "Refunds", CounterID: 4,
		Teams: []string{spiketest.ForeignTeamID, spiketest.PaymentsTeamID}})

	refunds := `
resource "spike_service" "refunds" {
  name    = "Refunds"
  team_id = "` + spiketest.PaymentsTeamID + `"
}
`
	notifications := `
resource "spike_service" "notifications" {
  name        = "Notification service"
  description = "` + quickSetupDescription + `"
}
`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		CheckDestroy:             fake.checkDestroyed,
		Steps: []resource.TestStep{
			{
				// Not persisted: a service in no team cannot be archived by
				// counter_id, so destroying it at the end would fail.
				Config:           acctest.FakeProviderBlock(server) + refunds + notifications,
				ResourceName:     "spike_service.notifications",
				ImportState:      true,
				ImportStateId:    quickSetupID,
				ImportStateCheck: expectImportedWithoutTeam(quickSetupID),
			},
			{
				Config:             acctest.FakeProviderBlock(server) + refunds,
				ResourceName:       "spike_service.refunds",
				ImportState:        true,
				ImportStateId:      refundsID,
				ImportStatePersist: true,
				ImportStateCheck:   expectImported(refundsID, spiketest.PaymentsTeamID, "4"),
			},
			{
				Config: acctest.FakeProviderBlock(server) + refunds,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})

	expectOneArchive(t, server, "/services/4/archive", spiketest.PaymentsTeamID)
}

// Spike answers "the create failed" in ways that say nothing about whether it
// saved the service. The error must point at what may have been left behind,
// and must not promise that applying again is safe unless it is.
func TestServiceCreateFailuresExplainWhatWasLeftBehind(t *testing.T) {
	server, fake := newFakeServices(t)
	var orphanID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		CheckDestroy:             fake.checkDestroyed,
		Steps: []resource.TestStep{
			{
				// No answer at all: Spike may still be saving, so a search that
				// finds nothing proves nothing.
				PreConfig:   func() { fake.failNextCreate(createLosesConnectionBeforeSaving) },
				Config:      acctest.FakeProviderBlock(server) + checkoutInDefaultTeam,
				ExpectError: wordsPattern(`found no service named "Checkout" in team Platform (` + spiketest.PlatformTeamID + `), but it may still appear`),
			},
			{
				// A 500 can come after the save: the search finds the saved
				// service and says to import it.
				PreConfig:   func() { fake.failNextCreate(createFailsAfterSaving) },
				Config:      acctest.FakeProviderBlock(server) + checkoutInDefaultTeam,
				ExpectError: wordsPattern("If one of them is the service Terraform tried to create, import it"),
			},
			{
				// A 200 means Spike saved it, even when the answer is unreadable.
				PreConfig: func() {
					fake.forget(onlyServiceNamed(t, fake, "Checkout"))
					fake.failNextCreate(createAnswersWithoutTheService)
				},
				Config:      acctest.FakeProviderBlock(server) + checkoutInDefaultTeam,
				ExpectError: wordsPattern("Spike saved the service, but its answer did not say which service it saved"),
			},
			{
				// Following the advice: import the service Spike saved.
				PreConfig:          func() { orphanID = onlyServiceNamed(t, fake, "Checkout") },
				Config:             acctest.FakeProviderBlock(server) + checkoutInDefaultTeam,
				ResourceName:       checkoutAddress,
				ImportState:        true,
				ImportStateIdFunc:  func(*terraform.State) (string, error) { return orphanID, nil },
				ImportStatePersist: true,
			},
			{
				Config: acctest.FakeProviderBlock(server) + checkoutInDefaultTeam,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})

	if creates := server.RequestsTo(http.MethodPost, "/services/create"); len(creates) != 3 {
		t.Fatalf("each failed create must be sent once and never retried, got %d creates", len(creates))
	}
}

func TestServiceParallelCreatesGetDistinctCounterIDs(t *testing.T) {
	server, fake := newFakeServices(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		CheckDestroy:             fake.checkDestroyed,
		Steps: []resource.TestStep{{
			// Without the per-team create lock, the fake's gap between
			// numbering and saving makes these collide.
			Config: acctest.FakeProviderBlock(server) + `
resource "spike_service" "worker" {
  count = 6
  name  = "worker-${count.index}"
}
`,
			Check: expectDistinctCounterIDs("spike_service.worker", 6),
		}},
	})
}

func TestServiceSharedCounterIDIsCaughtAndNeverArchivesTheWrongService(t *testing.T) {
	server, fake := newFakeServices(t)
	legacyID := fake.insert(fakeService{Name: "Legacy checkout", CounterID: 1, Teams: []string{spiketest.PlatformTeamID}})
	// Simulate a create racing someone else's (e.g. the dashboard): Spike
	// hands out a counterId that is already taken.
	fake.forceNextCounterID(1)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		CheckDestroy:             fake.checkDestroyed,
		Steps: []resource.TestStep{
			{
				Config:      acctest.FakeProviderBlock(server) + checkoutInDefaultTeam,
				ExpectError: wordsPattern("shares its counter_id with another service"),
			},
			{
				// The new service is in state (tainted), not lost. Destroying
				// it is refused: /services/1/archive would archive Legacy.
				Config:      acctest.FakeProviderBlock(server),
				ExpectError: wordsPattern("counter_id 1 leads to another service"),
			},
			{
				// Once the duplicate is gone from the team, the archive is safe.
				PreConfig: func() {
					if archives := server.RequestsTo(http.MethodDelete, "/services/"); len(archives) != 0 {
						t.Fatalf("no archive may be sent while the counter_id is shared, got %+v", archives)
					}
					fake.moveToTeam(legacyID, spiketest.PaymentsTeamID)
				},
				Config: acctest.FakeProviderBlock(server),
			},
		},
	})

	legacy, _ := fake.get(legacyID)
	if legacy.Archived {
		t.Fatal("the legacy service sharing counter_id 1 must never be archived")
	}
	expectOneArchive(t, server, "/services/1/archive", spiketest.PlatformTeamID)
}

func TestServiceImportsDashboardServicesByEitherID(t *testing.T) {
	server, fake := newFakeServices(t)
	emptyDescription := ""
	// Created in the dashboard: one never had a description (desc absent),
	// the other has an empty one. Both read back as null.
	paymentsID := fake.insert(fakeService{Name: "Refunds", CounterID: 3, Teams: []string{spiketest.PaymentsTeamID}})
	fake.insert(fakeService{Name: "Search", Description: &emptyDescription, Teams: []string{spiketest.PlatformTeamID}})

	config := acctest.FakeProviderBlock(server) + `
resource "spike_service" "refunds" {
  name    = "Refunds"
  team_id = "` + spiketest.PaymentsTeamID + `"
}

resource "spike_service" "search" {
  name = "Search"
}
`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		CheckDestroy:             fake.checkDestroyed,
		Steps: []resource.TestStep{
			{
				Config:             config,
				ResourceName:       "spike_service.refunds",
				ImportState:        true,
				ImportStateId:      paymentsID,
				ImportStatePersist: true,
				ImportStateCheck:   expectImported(paymentsID, spiketest.PaymentsTeamID, "3"),
			},
			{
				Config:             config,
				ResourceName:       "spike_service.search",
				ImportState:        true,
				ImportStateId:      spiketest.PlatformTeamID + "/1",
				ImportStatePersist: true,
				ImportStateCheck:   expectImported("", spiketest.PlatformTeamID, "1"),
			},
			{
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("spike_service.refunds", tfjsonpath.New("description"), knownvalue.Null()),
					statecheck.ExpectKnownValue("spike_service.search", tfjsonpath.New("description"), knownvalue.Null()),
				},
			},
		},
	})
}

func TestServiceImportRejectsIDsThatNameNoService(t *testing.T) {
	server, fake := newFakeServices(t)
	archivedID := fake.insert(fakeService{Name: "Old", Teams: []string{spiketest.PlatformTeamID}, Archived: true})
	// Two live services sharing a counterId, as racing creates leave them.
	// "<team>/5" does not say which one is meant.
	fake.insert(fakeService{Name: "Legacy billing", CounterID: 5, Teams: []string{spiketest.PlatformTeamID}})
	fake.insert(fakeService{Name: "Billing", CounterID: 5, Teams: []string{spiketest.PlatformTeamID}})

	importStep := func(importID, expectedError string) resource.TestStep {
		return resource.TestStep{
			ResourceName:  checkoutAddress,
			ImportState:   true,
			ImportStateId: importID,
			ExpectError:   wordsPattern(expectedError),
		}
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		CheckDestroy:             fake.checkDestroyed,
		Steps: []resource.TestStep{
			{Config: acctest.FakeProviderBlock(server) + checkoutInDefaultTeam},
			importStep("checkout", "is not a service id"),
			importStep("64A000000000000000000011/1", "is not a team id"),
			importStep(spiketest.PlatformTeamID+"/0", "is not a counter_id"),
			importStep(spiketest.PlatformTeamID+"/07", "is not a counter_id"),
			importStep(spiketest.PlatformTeamID+"/1e1", "is not a counter_id"),
			importStep(spiketest.ForeignTeamID+"/1", "Unknown team"),
			importStep(spiketest.PlatformTeamID+"/99", "has no service with counter_id 99"),
			importStep(spiketest.PlatformTeamID+"/1", "has no service with counter_id 1"), // archived Old
			importStep(spiketest.PlatformTeamID+"/5", "2 services in team Platform ("+spiketest.PlatformTeamID+") have counter_id 5"),
			importStep(archivedID, "Cannot import non-existent remote object"),
			importStep("65ffffffffffffffffffffff", "Cannot import non-existent remote object"),
		},
	})
}

func TestServiceValidationAndTeamChecksHappenBeforeAnyWrite(t *testing.T) {
	server, _ := newFakeServices(t)

	planOnly := func(body, expectedError string) resource.TestStep {
		return resource.TestStep{
			Config:      acctest.FakeProviderBlock(server) + body,
			PlanOnly:    true,
			ExpectError: wordsPattern(expectedError),
		}
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(catalog),
		Steps: []resource.TestStep{
			planOnly(`resource "spike_service" "checkout" { name = " Checkout" }`, "must not be empty or start or end with whitespace"),
			planOnly(`resource "spike_service" "checkout" { name = "Checkout " }`, "must not be empty or start or end with whitespace"),
			planOnly(`resource "spike_service" "checkout" { name = "" }`, "must not be empty or start or end with whitespace"),
			planOnly(`resource "spike_service" "checkout" {
  name        = "Checkout"
  description = ""
}`, "string length must be at least 1"),
			planOnly(`resource "spike_service" "checkout" {
  name    = "Checkout"
  team_id = "plat"
}`, "must be a Spike id"),
			// A team that is not the organisation's is refused by the provider
			// before anything is sent.
			planOnly(`resource "spike_service" "checkout" {
  name    = "Checkout"
  team_id = "`+spiketest.ForeignTeamID+`"
}`, "Unknown team"),
		},
	})

	if creates := server.RequestsTo(http.MethodPost, "/services/create"); len(creates) != 0 {
		t.Fatalf("no create may be sent for an invalid configuration, got %d", len(creates))
	}
}

// ---------------------------------------------------------------------------
// Configurations and checks shared by the tests

const checkoutInDefaultTeam = `
resource "spike_service" "checkout" {
  name = "Checkout"
}
`

func checkoutInTeam(teamID string) string {
	return `
resource "spike_service" "checkout" {
  name    = "Checkout"
  team_id = "` + teamID + `"
}
`
}

// wordsPattern matches a phrase in Terraform's output, which wraps long
// diagnostics at arbitrary spaces.
func wordsPattern(phrase string) *regexp.Regexp {
	words := strings.Fields(phrase)
	for index, word := range words {
		words[index] = regexp.QuoteMeta(word)
	}
	return regexp.MustCompile(strings.Join(words, `\s+`))
}

// teamAndCounterImportID builds the "<team_id>/<counter_id>" import id from
// the resource's state.
func teamAndCounterImportID(address string) resource.ImportStateIdFunc {
	return func(state *terraform.State) (string, error) {
		resourceState, found := state.RootModule().Resources[address]
		if !found {
			return "", fmt.Errorf("%s is not in state", address)
		}
		attributes := resourceState.Primary.Attributes
		return attributes["team_id"] + "/" + attributes["counter_id"], nil
	}
}

func captureID(address string, target *string) resource.TestCheckFunc {
	return func(state *terraform.State) error {
		resourceState, found := state.RootModule().Resources[address]
		if !found {
			return fmt.Errorf("%s is not in state", address)
		}
		*target = resourceState.Primary.ID
		return nil
	}
}

func expectIDChanged(before, after *string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		if *before == *after {
			return fmt.Errorf("expected a new service, but the id is still %s", *after)
		}
		return nil
	}
}

func expectArchived(fake *fakeServices, serviceID *string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		service, found := fake.get(*serviceID)
		if !found || !service.Archived {
			return fmt.Errorf("service %s should be archived", *serviceID)
		}
		return nil
	}
}

// expectLastWrite checks the most recent request with this method under
// /services: its path, its x-team-id and (unless nil) its exact JSON body.
func expectLastWrite(server *spiketest.Server, method, path, teamID string, body map[string]any) resource.TestCheckFunc {
	return func(*terraform.State) error {
		requests := server.RequestsTo(method, "/services")
		if len(requests) == 0 {
			return fmt.Errorf("no %s request was sent", method)
		}
		last := requests[len(requests)-1]
		if last.Path != path || last.TeamID != teamID {
			return fmt.Errorf("last %s went to %s with x-team-id %q; want %s with %q", method, last.Path, last.TeamID, path, teamID)
		}
		if body == nil {
			return nil
		}
		var sent map[string]any
		if err := json.Unmarshal(last.Body, &sent); err != nil {
			return fmt.Errorf("%s %s body is not JSON: %w", method, path, err)
		}
		if !reflect.DeepEqual(sent, body) {
			return fmt.Errorf("%s %s sent %s; want exactly %v", method, path, last.Body, body)
		}
		return nil
	}
}

func expectOneArchive(t *testing.T, server *spiketest.Server, path, teamID string) {
	t.Helper()
	archives := server.RequestsTo(http.MethodDelete, "/services/")
	if len(archives) != 1 || archives[0].Path != path || archives[0].TeamID != teamID {
		t.Fatalf("want exactly one archive %s with x-team-id %s, got %+v", path, teamID, archives)
	}
}

func expectDistinctCounterIDs(addressPrefix string, count int) resource.TestCheckFunc {
	return func(state *terraform.State) error {
		seen := map[string]string{}
		for address, resourceState := range state.RootModule().Resources {
			if !strings.HasPrefix(address, addressPrefix) {
				continue
			}
			counterID := resourceState.Primary.Attributes["counter_id"]
			if other, taken := seen[counterID]; taken {
				return fmt.Errorf("%s and %s share counter_id %s", other, address, counterID)
			}
			seen[counterID] = address
		}
		if len(seen) != count {
			return fmt.Errorf("want %d services, found %d", count, len(seen))
		}
		return nil
	}
}

// expectImportedWithoutTeam checks that an import left team_id null.
func expectImportedWithoutTeam(serviceID string) resource.ImportStateCheckFunc {
	return func(states []*terraform.InstanceState) error {
		for _, imported := range states {
			if imported.ID != serviceID {
				continue
			}
			if teamID := imported.Attributes["team_id"]; teamID != "" {
				return fmt.Errorf("service %s is in no team of the organisation, but was imported with team_id %s", serviceID, teamID)
			}
			return nil
		}
		return fmt.Errorf("service %s was not imported", serviceID)
	}
}

// onlyServiceNamed returns the id of the one stored service with this name.
func onlyServiceNamed(t *testing.T, fake *fakeServices, name string) string {
	t.Helper()
	serviceIDs := fake.servicesNamed(name)
	if len(serviceIDs) != 1 {
		t.Fatalf("want exactly one service named %q, found %d", name, len(serviceIDs))
	}
	return serviceIDs[0]
}

// expectImported checks what an import put in state: an imported service in
// teamID numbered counterID, with no description. An empty serviceID skips the
// id comparison. With ImportStatePersist, earlier imports are listed too, so
// the matching instance is looked up rather than assumed to be the only one.
func expectImported(serviceID, teamID, counterID string) resource.ImportStateCheckFunc {
	return func(states []*terraform.InstanceState) error {
		for _, imported := range states {
			attributes := imported.Attributes
			if attributes["team_id"] != teamID || attributes["counter_id"] != counterID {
				continue
			}
			if serviceID != "" && imported.ID != serviceID {
				return fmt.Errorf("imported id %s, want %s", imported.ID, serviceID)
			}
			if description, present := attributes["description"]; present && description != "" {
				return fmt.Errorf("description should be null, got %q", description)
			}
			return nil
		}
		return fmt.Errorf("no imported service has team_id %s and counter_id %s", teamID, counterID)
	}
}
