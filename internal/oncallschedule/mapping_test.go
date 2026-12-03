package oncallschedule

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

const (
	platformTeamID = spiketest.PlatformTeamID
	paymentsTeamID = spiketest.PaymentsTeamID
)

func TestFlattenScheduleReportsWhatTheReadReturned(t *testing.T) {
	schedule := scheduleDocument{
		ID:        "65a000000000000000000001",
		Name:      "Payments primary",
		Timezone:  "Asia/Kolkata",
		TeamIDs:   []string{paymentsTeamID, platformTeamID},
		CreatorID: "64a000000000000000000021",
	}

	state := flattenSchedule(schedule, nil, "", "Europe/London")

	if state.ID.ValueString() != schedule.ID || state.Name.ValueString() != schedule.Name {
		t.Errorf("id/name = %s/%s, want %s/%s", state.ID, state.Name, schedule.ID, schedule.Name)
	}
	if state.Timezone.ValueString() != "Asia/Kolkata" {
		t.Errorf("timezone = %s, want the schedule's own zone over its creator's", state.Timezone)
	}
	if state.TeamID.ValueString() != paymentsTeamID {
		t.Errorf("team_id = %s, want the first team", state.TeamID)
	}
	wantTeamIDs := types.ListValueMust(types.StringType, []attr.Value{
		types.StringValue(paymentsTeamID), types.StringValue(platformTeamID),
	})
	if !state.TeamIDs.Equal(wantTeamIDs) {
		t.Errorf("team_ids = %s, want %s in stored order", state.TeamIDs, wantTeamIDs)
	}
}

func TestReportedTeamID(t *testing.T) {
	tests := []struct {
		name            string
		scheduleTeamIDs []string
		searchedTeamID  string
		want            types.String
	}{
		{"lookup by id reports the first team", []string{paymentsTeamID, platformTeamID}, "", types.StringValue(paymentsTeamID)},
		{"lookup by name reports the searched team", []string{paymentsTeamID, platformTeamID}, platformTeamID, types.StringValue(platformTeamID)},
		{"a schedule without teams has no team_id", nil, "", types.StringNull()},
		{"an empty team list has no team_id", []string{}, "", types.StringNull()},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := reportedTeamID(test.scheduleTeamIDs, test.searchedTeamID); !got.Equal(test.want) {
				t.Errorf("reportedTeamID() = %s, want %s", got, test.want)
			}
		})
	}
}

func TestEffectiveTimezoneMirrorsSpikesRotationEngine(t *testing.T) {
	tests := []struct {
		name             string
		scheduleTimezone string
		creatorTimezone  string
		want             string
	}{
		{"the schedule's own zone wins", "America/New_York", "Europe/London", "America/New_York"},
		{"a legacy schedule uses its creator's zone", "", "Europe/London", "Europe/London"},
		{"a legacy schedule whose creator has no zone uses UTC", "", "", "Etc/UTC"},
		// Spike stores any string; the schema description explains that its
		// engine treats an unknown name as UTC. The value is not second-guessed.
		{"a stored zone Spike's engine does not know is reported as stored", "Asia/Kolkatta", "Europe/London", "Asia/Kolkatta"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := effectiveTimezone(test.scheduleTimezone, test.creatorTimezone); got != test.want {
				t.Errorf("effectiveTimezone(%q, %q) = %q, want %q",
					test.scheduleTimezone, test.creatorTimezone, got, test.want)
			}
		})
	}
}

func TestScheduleNamed(t *testing.T) {
	primary := scheduleSummary{ID: "65a000000000000000000001", Name: "Primary"}
	lowercasePrimary := scheduleSummary{ID: "65a000000000000000000002", Name: "primary"}
	paddedPrimary := scheduleSummary{ID: "65a000000000000000000003", Name: "Primary "}
	secondRota := scheduleSummary{ID: "65a000000000000000000004", Name: "Rota"}
	thirdRota := scheduleSummary{ID: "65a000000000000000000005", Name: "Rota"}

	tests := []struct {
		name         string
		schedules    []scheduleSummary
		lookFor      string
		wantID       string
		wantSummary  string
		wantDetailIn []string
	}{
		{
			name:      "matches case and spacing exactly",
			schedules: []scheduleSummary{lowercasePrimary, paddedPrimary, primary},
			lookFor:   "Primary",
			wantID:    primary.ID,
		},
		{
			name:         "lists the team's schedules when nothing matches",
			schedules:    []scheduleSummary{primary, secondRota},
			lookFor:      "Secondary",
			wantSummary:  "On-call schedule not found",
			wantDetailIn: []string{`No on-call schedule in the "Platform" team is named "Secondary"`, `"Primary" (` + primary.ID + `)`},
		},
		{
			name:         "says so when the team has no schedules at all",
			schedules:    nil,
			lookFor:      "Primary",
			wantSummary:  "On-call schedule not found",
			wantDetailIn: []string{`The "Platform" team has no on-call schedules`},
		},
		{
			name:         "refuses to guess between schedules sharing a name, and says it is ambiguous",
			schedules:    []scheduleSummary{primary, secondRota, thirdRota},
			lookFor:      "Rota",
			wantSummary:  "Ambiguous on-call schedule name",
			wantDetailIn: []string{`2 on-call schedules in the "Platform" team are named "Rota"`, secondRota.ID, thirdRota.ID, "look the schedule up by id"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			match, failure := scheduleNamed(test.schedules, test.lookFor, "Platform")
			if test.wantSummary == "" {
				if failure != nil || match.ID != test.wantID {
					t.Fatalf("scheduleNamed() = %+v, %+v; want id %s", match, failure, test.wantID)
				}
				return
			}
			if failure == nil {
				t.Fatalf("scheduleNamed() = %+v, want a failure", match)
			}
			if failure.summary != test.wantSummary {
				t.Errorf("summary = %q, want %q", failure.summary, test.wantSummary)
			}
			for _, fragment := range test.wantDetailIn {
				if !strings.Contains(failure.detail, fragment) {
					t.Errorf("detail %q does not mention %q", failure.detail, fragment)
				}
			}
		})
	}
}

func TestDescribeSchedulesListsAtMostTwentyAndCountsTheRest(t *testing.T) {
	var schedules []scheduleSummary
	for number := 1; number <= 25; number++ {
		schedules = append(schedules, scheduleSummary{
			ID:   fmt.Sprintf("65a%021d", number),
			Name: fmt.Sprintf("Rota %02d", number),
		})
	}

	description := describeSchedules(schedules)

	if !strings.Contains(description, `"Rota 20" (`+schedules[19].ID+`)`) {
		t.Errorf("description %q leaves out the 20th schedule", description)
	}
	if strings.Contains(description, "Rota 21") {
		t.Errorf("description %q lists more than 20 schedules", description)
	}
	if !strings.HasSuffix(description, " and 5 more") {
		t.Errorf("description %q does not say how many schedules were left out", description)
	}
	if exactlyTwenty := describeSchedules(schedules[:20]); strings.Contains(exactlyTwenty, "more") {
		t.Errorf("describeSchedules(20 schedules) = %q, want every schedule and no remainder", exactlyTwenty)
	}
}

func TestStringListReportsNoIDsAsAnEmptyList(t *testing.T) {
	list := stringList(nil)
	if list.IsNull() || len(list.Elements()) != 0 {
		t.Errorf("stringList(nil) = %s, want an empty, non-null list", list)
	}
}
