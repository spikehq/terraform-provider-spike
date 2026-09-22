package oncallschedule

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/directory"
	"github.com/spikehq/terraform-provider-spike/internal/provider"
	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

var testCatalog = provider.Catalog{DataSources: []func() datasource.DataSource{NewDataSource}}

// expectString is a shorthand for one string attribute check.
func expectString(address, attribute, want string) statecheck.StateCheck {
	return statecheck.ExpectKnownValue(address, tfjsonpath.New(attribute), knownvalue.StringExact(want))
}

// expectStrings checks a list attribute element by element, in order.
func expectStrings(address, attribute string, want ...string) statecheck.StateCheck {
	elements := make([]knownvalue.Check, 0, len(want))
	for _, value := range want {
		elements = append(elements, knownvalue.StringExact(value))
	}
	return statecheck.ExpectKnownValue(address, tfjsonpath.New(attribute), knownvalue.ListExact(elements))
}

func TestOncallScheduleDataSourceLooksUpByID(t *testing.T) {
	api := newFakeOncallAPI(t)
	scheduleID := api.addSchedule(fakeSchedule{
		Name:             "Platform primary",
		Timezone:         "Asia/Kolkata",
		TeamIDs:          []string{spiketest.PlatformTeamID},
		CreatorID:        spiketest.AdaUserID,
		MemberIDs:        []string{spiketest.AdaUserID, spiketest.BenUserID},
		OverrideLayerIDs: []string{api.server.NewID()},
	})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(api.server) + `
data "spike_oncall_schedule" "primary" { id = "` + scheduleID + `" }
`,
			ConfigStateChecks: []statecheck.StateCheck{
				expectString("data.spike_oncall_schedule.primary", "id", scheduleID),
				expectString("data.spike_oncall_schedule.primary", "name", "Platform primary"),
				expectString("data.spike_oncall_schedule.primary", "timezone", "Asia/Kolkata"),
				expectString("data.spike_oncall_schedule.primary", "team_id", spiketest.PlatformTeamID),
				expectStrings("data.spike_oncall_schedule.primary", "team_ids", spiketest.PlatformTeamID),
			},
		}},
	})

	reads := api.server.RequestsTo(http.MethodGet, "/on-calls/")
	if len(reads) == 0 {
		t.Fatal("the data source never read GET /on-calls/:id")
	}
	for _, read := range reads {
		// A `to` bound makes Spike compute future shifts; the read needs none.
		if read.RawQuery != "" {
			t.Errorf("GET %s carried query %q; the read must not ask for rendered shifts", read.Path, read.RawQuery)
		}
	}
	if lists := api.server.RequestsTo(http.MethodGet, "/on-calls"); len(lists) != len(reads) {
		t.Errorf("a lookup by id listed the team's schedules (%d list calls)", len(lists)-len(reads))
	}
	if memberReads := api.server.RequestsTo(http.MethodGet, "/orgs/members"); len(memberReads) != 0 {
		t.Errorf("the members were fetched although the schedule has its own time zone")
	}
}

func TestOncallScheduleDataSourceLooksUpByExactNameInATeam(t *testing.T) {
	api := newFakeOncallAPI(t)
	platformPrimaryID := api.addSchedule(fakeSchedule{
		Name: "Primary", Timezone: "Europe/London", TeamIDs: []string{spiketest.PlatformTeamID},
	})
	api.addSchedule(fakeSchedule{Name: "primary", Timezone: "Europe/London", TeamIDs: []string{spiketest.PlatformTeamID}})
	api.addSchedule(fakeSchedule{Name: "Primary ", Timezone: "Europe/London", TeamIDs: []string{spiketest.PlatformTeamID}})
	// An archived namesake is not listed, so it cannot make the name ambiguous.
	archivedPrimaryID := api.addSchedule(fakeSchedule{
		Name: "Primary", Timezone: "Europe/London", TeamIDs: []string{spiketest.PlatformTeamID},
	})
	api.archive(archivedPrimaryID)
	paymentsPrimaryID := api.addSchedule(fakeSchedule{
		Name: "Primary", Timezone: "Africa/Lagos", TeamIDs: []string{spiketest.PaymentsTeamID},
	})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(api.server) + `
data "spike_oncall_schedule" "provider_team" {
  name = "Primary"
}

data "spike_oncall_schedule" "payments" {
  name    = "Primary"
  team_id = "` + spiketest.PaymentsTeamID + `"
}
`,
			ConfigStateChecks: []statecheck.StateCheck{
				expectString("data.spike_oncall_schedule.provider_team", "id", platformPrimaryID),
				expectString("data.spike_oncall_schedule.provider_team", "team_id", spiketest.PlatformTeamID),
				expectString("data.spike_oncall_schedule.provider_team", "timezone", "Europe/London"),
				expectString("data.spike_oncall_schedule.payments", "id", paymentsPrimaryID),
				expectString("data.spike_oncall_schedule.payments", "team_id", spiketest.PaymentsTeamID),
				expectString("data.spike_oncall_schedule.payments", "timezone", "Africa/Lagos"),
			},
		}},
	})

	searchedTeams := map[string]bool{}
	for _, list := range api.server.RequestsTo(http.MethodGet, "/on-calls") {
		if list.Path == "/on-calls" {
			searchedTeams[list.TeamID] = true
		}
	}
	for _, teamID := range []string{spiketest.PlatformTeamID, spiketest.PaymentsTeamID} {
		if !searchedTeams[teamID] {
			t.Errorf("no GET /on-calls carried x-team-id %s; searched: %v", teamID, searchedTeams)
		}
	}
	if len(searchedTeams) != 2 {
		t.Errorf("GET /on-calls was sent with unexpected teams: %v", searchedTeams)
	}
}

func TestOncallScheduleDataSourceNameLookupErrors(t *testing.T) {
	api := newFakeOncallAPI(t)
	primaryID := api.addSchedule(fakeSchedule{Name: "Primary", TeamIDs: []string{spiketest.PlatformTeamID}})
	firstRotaID := api.addSchedule(fakeSchedule{Name: "Rota", TeamIDs: []string{spiketest.PlatformTeamID}})
	secondRotaID := api.addSchedule(fakeSchedule{Name: "Rota", TeamIDs: []string{spiketest.PlatformTeamID}})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config: acctest.FakeProviderBlock(api.server) + `data "spike_oncall_schedule" "missing" { name = "Secondary" }`,
				ExpectError: regexp.MustCompile(`(?s)On-call schedule not found.*No on-call schedule in the "Platform".*` +
					`team is named "Secondary".*"Primary" \(` + primaryID + `\)`),
			},
			{
				// The headline says "ambiguous", not "not found": the detail
				// lists two schedules with exactly that name.
				Config: acctest.FakeProviderBlock(api.server) + `data "spike_oncall_schedule" "ambiguous" { name = "Rota" }`,
				ExpectError: regexp.MustCompile(`(?s)Ambiguous on-call schedule name.*` +
					`2 on-call schedules in the "Platform" team are named "Rota".*` + firstRotaID + `.*` + secondRotaID),
			},
			{
				Config: acctest.FakeProviderBlock(api.server) + `
data "spike_oncall_schedule" "empty_team" {
  name    = "Primary"
  team_id = "` + spiketest.PaymentsTeamID + `"
}
`,
				ExpectError: regexp.MustCompile(`(?s)On-call schedule not found.*The "Payments" team has no on-call schedules`),
			},
		},
	})
}

func TestOncallScheduleDataSourceTreatsTheEmptyObjectAndArchivedAsNotFound(t *testing.T) {
	api := newFakeOncallAPI(t)
	foreignScheduleID := api.addSchedule(fakeSchedule{
		Name: "Their primary", OrgID: foreignOrgID, TeamIDs: []string{spiketest.ForeignTeamID},
	})
	archivedScheduleID := api.addSchedule(fakeSchedule{Name: "Old rota", TeamIDs: []string{spiketest.PlatformTeamID}})
	api.archive(archivedScheduleID)
	neverCreatedID := api.server.NewID()

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				// Spike returns an empty record for an id it does not know.
				Config: acctest.FakeProviderBlock(api.server) +
					`data "spike_oncall_schedule" "missing" { id = "` + neverCreatedID + `" }`,
				ExpectError: regexp.MustCompile(`(?s)On-call schedule not found.*The "Acme" organisation has no.*` + neverCreatedID),
			},
			{
				// Another organisation's schedule looks exactly like a missing one.
				Config: acctest.FakeProviderBlock(api.server) +
					`data "spike_oncall_schedule" "foreign" { id = "` + foreignScheduleID + `" }`,
				ExpectError: regexp.MustCompile(`(?s)On-call schedule not found.*` + foreignScheduleID),
			},
			{
				// An archived schedule is still returned, flagged removed:true.
				Config: acctest.FakeProviderBlock(api.server) +
					`data "spike_oncall_schedule" "archived" { id = "` + archivedScheduleID + `" }`,
				ExpectError: regexp.MustCompile(`(?s)On-call schedule deleted.*"Old rota".*` + archivedScheduleID),
			},
		},
	})
}

func TestOncallScheduleDataSourceTreatsTheRoutesOwn404AsNotFound(t *testing.T) {
	// When the API answers a missing id with the route's own 404 instead of an
	// empty record, the data source must keep saying "not found", not start
	// reporting a failed read.
	api := newFakeOncallAPI(t)
	api.answerMissingSchedulesWith404()
	neverCreatedID := api.server.NewID()

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(api.server) +
				`data "spike_oncall_schedule" "missing" { id = "` + neverCreatedID + `" }`,
			ExpectError: regexp.MustCompile(`(?s)On-call schedule not found.*The "Acme" organisation has no.*` + neverCreatedID),
		}},
	})
}

func TestOncallScheduleDataSourceReportsAMissingRouteAsAnError(t *testing.T) {
	// A Spike API without GET /on-calls/:id answers the catch-all "route not
	// found" 404. That says nothing about the schedule, so it must stay an error
	// and never read as "not found".
	serverWithoutOncallRoutes := spiketest.New(t)
	scheduleID := serverWithoutOncallRoutes.NewID()

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(serverWithoutOncallRoutes) +
				`data "spike_oncall_schedule" "unrouted" { id = "` + scheduleID + `" }`,
			ExpectError: regexp.MustCompile(`(?s)Could not read the on-call schedule.*does not recognise this route`),
		}},
	})
}

func TestOncallScheduleDataSourceRejectsMalformedIDsBeforeCallingSpike(t *testing.T) {
	api := newFakeOncallAPI(t)
	scheduleID := api.addSchedule(fakeSchedule{Name: "Primary", TeamIDs: []string{spiketest.PlatformTeamID}})
	uppercaseID := "65A" + scheduleID[3:]

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				// Spike would find the schedule for an upper-case id, then report
				// it back in lower case.
				Config:      acctest.FakeProviderBlock(api.server) + `data "spike_oncall_schedule" "upper" { id = "` + uppercaseID + `" }`,
				ExpectError: regexp.MustCompile(`must be a Spike id`),
			},
			{
				// A 12-character string passes the API's id check upstream.
				Config:      acctest.FakeProviderBlock(api.server) + `data "spike_oncall_schedule" "short" { id = "abcdefghijkl" }`,
				ExpectError: regexp.MustCompile(`must be a Spike id`),
			},
			{
				// Spike answers this one with a plain-text 400.
				Config:      acctest.FakeProviderBlock(api.server) + `data "spike_oncall_schedule" "slug" { id = "primary" }`,
				ExpectError: regexp.MustCompile(`must be a Spike id`),
			},
			{
				Config: acctest.FakeProviderBlock(api.server) + `
data "spike_oncall_schedule" "team_uid" {
  name    = "Primary"
  team_id = "plat"
}
`,
				ExpectError: regexp.MustCompile(`must be a Spike id`),
			},
			{
				Config:      acctest.FakeProviderBlock(api.server) + `data "spike_oncall_schedule" "blank" { name = "" }`,
				ExpectError: regexp.MustCompile(`Invalid Attribute Value Length`),
			},
		},
	})

	if reads := api.server.RequestsTo(http.MethodGet, "/on-calls"); len(reads) != 0 {
		t.Errorf("malformed input reached the API: %+v", reads)
	}
}

func TestOncallScheduleDataSourceRequiresExactlyOneLookup(t *testing.T) {
	api := newFakeOncallAPI(t)
	scheduleID := api.addSchedule(fakeSchedule{Name: "Primary", TeamIDs: []string{spiketest.PlatformTeamID}})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				Config:      acctest.FakeProviderBlock(api.server) + `data "spike_oncall_schedule" "nothing" {}`,
				ExpectError: regexp.MustCompile(`(?s)Missing Attribute Configuration.*Exactly one of these attributes must be configured`),
			},
			{
				Config: acctest.FakeProviderBlock(api.server) + `
data "spike_oncall_schedule" "both" {
  id   = "` + scheduleID + `"
  name = "Primary"
}
`,
				ExpectError: regexp.MustCompile(`Invalid Attribute Combination`),
			},
			{
				// A lookup by id ignores teams, so a team to search in is refused.
				Config: acctest.FakeProviderBlock(api.server) + `
data "spike_oncall_schedule" "id_in_team" {
  id      = "` + scheduleID + `"
  team_id = "` + spiketest.PlatformTeamID + `"
}
`,
				ExpectError: regexp.MustCompile(`(?s)Invalid Attribute Combination.*cannot be configured together`),
			},
		},
	})
}

func TestOncallScheduleDataSourceRefusesAForeignTeam(t *testing.T) {
	api := newFakeOncallAPI(t)
	// This schedule belongs to another organisation. The provider refuses the
	// foreign team before calling, so it is never sent to Spike.
	api.addSchedule(fakeSchedule{Name: "Primary", OrgID: foreignOrgID, TeamIDs: []string{spiketest.ForeignTeamID}})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(api.server) + `
data "spike_oncall_schedule" "foreign" {
  name    = "Primary"
  team_id = "` + spiketest.ForeignTeamID + `"
}
`,
			ExpectError: regexp.MustCompile(`(?s)Unknown team.*is not a team of the "Acme" organisation`),
		}},
	})

	for _, request := range api.server.Requests() {
		if request.TeamID == spiketest.ForeignTeamID {
			t.Errorf("the foreign team was sent to Spike: %s %s", request.Method, request.Path)
		}
	}
}

func TestOncallScheduleDataSourceReportsTheTimezoneSpikesEngineUses(t *testing.T) {
	api := newFakeOncallAPI(t)
	createdByAdaID := api.addSchedule(fakeSchedule{
		Name: "Legacy, Ada", TeamIDs: []string{spiketest.PlatformTeamID}, CreatorID: spiketest.AdaUserID,
	})
	createdByRemovedMemberID := api.addSchedule(fakeSchedule{
		Name: "Legacy, Cy", TeamIDs: []string{spiketest.PlatformTeamID}, CreatorID: spiketest.RemovedUserID,
	})
	createdByNobodyID := api.addSchedule(fakeSchedule{Name: "Legacy, nobody", TeamIDs: []string{spiketest.PlatformTeamID}})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(api.server) + `
data "spike_oncall_schedule" "created_by_ada" { id = "` + createdByAdaID + `" }
data "spike_oncall_schedule" "created_by_removed_member" { id = "` + createdByRemovedMemberID + `" }
data "spike_oncall_schedule" "created_by_nobody" { id = "` + createdByNobodyID + `" }
`,
			ConfigStateChecks: []statecheck.StateCheck{
				// Ada's profile zone, which the rotation engine uses for her
				// schedules that have no zone of their own.
				expectString("data.spike_oncall_schedule.created_by_ada", "timezone", "Europe/London"),
				// A removed creator's profile is invisible to the provider. This
				// only proves the read still succeeds, with Etc/UTC; the warning
				// that the engine may use another zone is asserted in
				// TestCreatorTimezoneWarnsWhenTheCreatorHasLeft.
				expectString("data.spike_oncall_schedule.created_by_removed_member", "timezone", "Etc/UTC"),
				expectString("data.spike_oncall_schedule.created_by_nobody", "timezone", "Etc/UTC"),
			},
		}},
	})
}

func TestOncallScheduleDataSourceReportsEveryTeamOfAMultiTeamSchedule(t *testing.T) {
	api := newFakeOncallAPI(t)
	sharedID := api.addSchedule(fakeSchedule{
		Name: "Shared", Timezone: "Etc/UTC", TeamIDs: []string{spiketest.PaymentsTeamID, spiketest.PlatformTeamID},
	})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{{
			Config: acctest.FakeProviderBlock(api.server) + `
data "spike_oncall_schedule" "by_id" { id = "` + sharedID + `" }
data "spike_oncall_schedule" "by_name_in_platform" { name = "Shared" }
`,
			ConfigStateChecks: []statecheck.StateCheck{
				expectString("data.spike_oncall_schedule.by_id", "team_id", spiketest.PaymentsTeamID),
				expectStrings("data.spike_oncall_schedule.by_id", "team_ids", spiketest.PaymentsTeamID, spiketest.PlatformTeamID),
				expectString("data.spike_oncall_schedule.by_name_in_platform", "id", sharedID),
				expectString("data.spike_oncall_schedule.by_name_in_platform", "team_id", spiketest.PlatformTeamID),
				expectStrings("data.spike_oncall_schedule.by_name_in_platform", "team_ids", spiketest.PaymentsTeamID, spiketest.PlatformTeamID),
			},
		}},
	})
}

func TestCreatorTimezoneWarnsWhenTheCreatorHasLeft(t *testing.T) {
	// The directory holds active members only, exactly as directory.Users returns
	// them: Cy, who created the legacy schedule and has since been removed, is
	// absent, although Spike's engine still uses Cy's profile zone.
	activeMembers := directory.NewForTesting(
		directory.Organization{ID: spiketest.OrgID, Name: spiketest.OrgName},
		nil,
		[]directory.User{{ID: spiketest.AdaUserID, Timezone: "Europe/London"}},
	)
	source := &dataSource{provider: &providerdata.Data{Directory: activeMembers}}
	legacyScheduleID := "65a000000000000000000009"

	tests := []struct {
		name         string
		schedule     scheduleDocument
		wantTimezone string
		wantWarning  bool
	}{
		{
			name:     "a schedule with its own zone needs no creator",
			schedule: scheduleDocument{Timezone: "Asia/Kolkata", CreatorID: spiketest.RemovedUserID},
		},
		{
			name:         "an active creator's profile zone",
			schedule:     scheduleDocument{CreatorID: spiketest.AdaUserID},
			wantTimezone: "Europe/London",
		},
		{
			// resolveScheduleTimezone then falls back to Etc/UTC as well.
			name:     "a schedule without a creator needs no warning",
			schedule: scheduleDocument{},
		},
		{
			name:        "a creator who has left gives no zone and a warning",
			schedule:    scheduleDocument{ID: legacyScheduleID, Name: "Legacy rota", CreatorID: spiketest.RemovedUserID},
			wantWarning: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var diagnostics diag.Diagnostics
			timezone, ok := source.creatorTimezone(context.Background(), test.schedule, &diagnostics)
			if !ok || diagnostics.HasError() {
				t.Fatalf("creatorTimezone() failed: %v", diagnostics)
			}
			if timezone != test.wantTimezone {
				t.Errorf("creatorTimezone() = %q, want %q", timezone, test.wantTimezone)
			}

			warnings := diagnostics.Warnings()
			if !test.wantWarning {
				if len(warnings) != 0 {
					t.Errorf("unexpected warnings: %v", warnings)
				}
				return
			}
			if len(warnings) != 1 {
				t.Fatalf("got %d warnings, want 1: %v", len(warnings), warnings)
			}
			warning := warnings[0]
			if withPath, hasPath := warning.(diag.DiagnosticWithPath); !hasPath || !withPath.Path().Equal(path.Root("timezone")) {
				t.Errorf("the warning is not attached to timezone: %v", warning)
			}
			for _, fragment := range []string{`"Legacy rota"`, legacyScheduleID, spiketest.RemovedUserID, `"Acme" organisation`, "Etc/UTC"} {
				if !strings.Contains(warning.Detail(), fragment) {
					t.Errorf("warning detail %q does not mention %s", warning.Detail(), fragment)
				}
			}
		})
	}
}
