package service

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/directory"
)

const (
	platformTeamID = "64a000000000000000000011"
	paymentsTeamID = "64a000000000000000000012"
	// foreignTeamID belongs to another organisation; the provider must never
	// send it, so tests use it to prove foreign teams are refused.
	foreignTeamID  = "64b000000000000000000011"
	serviceID      = "650000000000000000000001"
	otherServiceID = "650000000000000000000002"
)

func pointerTo(text string) *string { return &text }

// acmeTeams is the organisation the mapping tests run in: Platform and
// Payments are its teams, foreignTeamID is not.
func acmeTeams() *directory.Directory {
	return directory.NewForTesting(
		directory.Organization{ID: "64a000000000000000000001", Name: "Acme"},
		[]directory.Team{{ID: platformTeamID, Name: "Platform"}, {ID: paymentsTeamID, Name: "Payments"}},
		nil,
	)
}

func TestRequestBodyAlwaysSendsNameAndDescription(t *testing.T) {
	tests := []struct {
		name        string
		description types.String
		want        serviceWriteBody
	}{
		{"with a description", types.StringValue("Card capture"), serviceWriteBody{Name: "Checkout", Description: "Card capture"}},
		{"without a description", types.StringNull(), serviceWriteBody{Name: "Checkout", Description: ""}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plan := serviceModel{Name: types.StringValue("Checkout"), Description: test.description}
			if got := requestBody(plan); got != test.want {
				t.Fatalf("requestBody() = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestDescriptionValueTreatsAbsentNullAndEmptyAlike(t *testing.T) {
	tests := []struct {
		name        string
		description *string
		want        types.String
	}{
		{"absent or null", nil, types.StringNull()},
		{"empty", pointerTo(""), types.StringNull()},
		{"set", pointerTo("Card capture"), types.StringValue("Card capture")},
		{"whitespace is kept verbatim", pointerTo(" "), types.StringValue(" ")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := descriptionValue(test.description); !got.Equal(test.want) {
				t.Fatalf("descriptionValue() = %s, want %s", got, test.want)
			}
		})
	}
}

func TestTrackedTeamID(t *testing.T) {
	tests := []struct {
		name           string
		serviceTeamIDs []string
		stateTeamID    string
		defaultTeamID  string
		want           string
	}{
		{"still in the state's team", []string{paymentsTeamID, platformTeamID}, platformTeamID, "", platformTeamID},
		{"the state's team wins over the default", []string{platformTeamID, paymentsTeamID}, paymentsTeamID, platformTeamID, paymentsTeamID},
		{"moved to another team", []string{paymentsTeamID}, platformTeamID, platformTeamID, paymentsTeamID},
		{"moved, and also in the default team", []string{paymentsTeamID, platformTeamID}, "", platformTeamID, platformTeamID},
		{"imported by id, not in the default team", []string{paymentsTeamID}, "", platformTeamID, paymentsTeamID},
		{"a foreign team listed first is skipped", []string{foreignTeamID, paymentsTeamID}, platformTeamID, "", paymentsTeamID},
		{"a foreign team is never taken over the default", []string{foreignTeamID, platformTeamID}, paymentsTeamID, platformTeamID, platformTeamID},
		{"only in a foreign team keeps the state's team", []string{foreignTeamID}, platformTeamID, platformTeamID, platformTeamID},
		{"in no team keeps the state's team", []string{}, platformTeamID, platformTeamID, platformTeamID},
		{"imported by id and in no team is in none, not the default", []string{}, "", platformTeamID, ""},
		{"imported by id and only in a foreign team is in none", []string{foreignTeamID}, "", platformTeamID, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := trackedTeamID(test.serviceTeamIDs, test.stateTeamID, test.defaultTeamID, acmeTeams())
			if got != test.want {
				t.Fatalf("trackedTeamID(%v, state %q, default %q) = %q, want %q",
					test.serviceTeamIDs, test.stateTeamID, test.defaultTeamID, got, test.want)
			}
		})
	}
}

func TestFlattenService(t *testing.T) {
	record := serviceRecord{
		ID:          serviceID,
		CounterID:   7,
		Name:        "Checkout",
		Description: pointerTo("Card capture"),
		TeamIDs:     []string{paymentsTeamID},
		CreatedAt:   "2026-09-18T10:00:00.000Z",
	}

	got := flattenService(record, paymentsTeamID)
	want := serviceModel{
		ID:          types.StringValue(serviceID),
		CounterID:   types.Int64Value(7),
		TeamID:      types.StringValue(paymentsTeamID),
		Name:        types.StringValue("Checkout"),
		Description: types.StringValue("Card capture"),
		CreatedAt:   types.StringValue("2026-09-18T10:00:00.000Z"),
	}
	if got != want {
		t.Fatalf("flattenService() =\n%+v\nwant\n%+v", got, want)
	}

	record.Description = nil
	withoutTeam := flattenService(record, "")
	if !withoutTeam.Description.IsNull() || !withoutTeam.TeamID.IsNull() {
		t.Fatalf("description and team_id should be null, got %s and %s", withoutTeam.Description, withoutTeam.TeamID)
	}
}

func TestParseCounterIDAcceptsOnlyCanonicalPositiveIntegers(t *testing.T) {
	accepted := map[string]int64{"1": 1, "7": 7, "120": 120, "9223372036854775807": 9223372036854775807}
	for text, want := range accepted {
		got, err := parseCounterID(text)
		if err != nil || got != want {
			t.Errorf("parseCounterID(%q) = %d, %v; want %d", text, got, err, want)
		}
	}

	// Each of these means different services to the read, the update and
	// the archive route, or none at all.
	rejected := []string{"", "0", "07", "-1", "+1", "1e1", "0x10", " 7", "7 ", "7.0", "7abc", "abc",
		"6af1a2b3c4d5e6f708091a2b", "9223372036854775808"}
	for _, text := range rejected {
		if got, err := parseCounterID(text); err == nil {
			t.Errorf("parseCounterID(%q) = %d, want an error", text, got)
		}
	}
}

func TestParseImportID(t *testing.T) {
	tests := []struct {
		importID  string
		want      importTarget
		wantError string
	}{
		{importID: serviceID, want: importTarget{ServiceID: serviceID}},
		{importID: platformTeamID + "/7", want: importTarget{TeamID: platformTeamID, CounterID: 7}},
		{importID: "650000000000000000000ABC", wantError: "is not a service id"},
		{importID: "checkout", wantError: "is not a service id"},
		{importID: "plat/7", wantError: `"plat" is not a team id`},
		{importID: platformTeamID + "/0", wantError: "is not a counter_id"},
		{importID: platformTeamID + "/7/8", wantError: "is not a counter_id"},
		{importID: platformTeamID + "/", wantError: "is not a counter_id"},
		{importID: "", wantError: "is not a service id"},
	}
	for _, test := range tests {
		t.Run(test.importID, func(t *testing.T) {
			got, err := parseImportID(test.importID)
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("parseImportID(%q) error = %v, want one containing %q", test.importID, err, test.wantError)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("parseImportID(%q) = %+v, %v; want %+v", test.importID, got, err, test.want)
			}
		})
	}
}

func TestServicesNamedMatchesExactlyAndSkipsArchived(t *testing.T) {
	services := []serviceRecord{
		{ID: "1", Name: "Checkout"},
		{ID: "2", Name: "checkout"},
		{ID: "3", Name: "Checkout API"},
		{ID: "4", Name: "Checkout", Archived: true},
		{ID: "5", Name: "Search", Description: pointerTo("Checkout search")},
	}

	exact := servicesNamed(services, "Checkout")
	if len(exact) != 1 || exact[0].ID != "1" {
		t.Fatalf("servicesNamed() = %+v, want only service 1", exact)
	}

	similar := servicesNamedIgnoringCase(services, "CHECKOUT")
	if len(similar) != 2 || similar[0].ID != "1" || similar[1].ID != "2" {
		t.Fatalf("servicesNamedIgnoringCase() = %+v, want services 1 and 2", similar)
	}
}

func TestServicesNumberedKeepsEveryLiveServiceWithTheCounterID(t *testing.T) {
	services := []serviceRecord{
		{ID: "1", CounterID: 3, Archived: true},
		{ID: "2", CounterID: 3},
		{ID: "3", CounterID: 4},
		{ID: "4", CounterID: 3},
		{ID: "5", CounterID: 30},
	}

	numbered := servicesNumbered(services, 3)
	if len(numbered) != 2 || numbered[0].ID != "2" || numbered[1].ID != "4" {
		t.Fatalf("servicesNumbered(3) = %+v, want the live services 2 and 4", numbered)
	}
	if numbered := servicesNumbered(services, 7); len(numbered) != 0 {
		t.Fatalf("servicesNumbered(7) = %+v, want none", numbered)
	}
}

func TestCreateFailureAdvice(t *testing.T) {
	const team = "Platform (" + platformTeamID + ")"
	sameName := []serviceRecord{{ID: serviceID, CounterID: 3, Name: "Checkout"}}
	const importAdvice = "import it with `terraform import <resource address> <id>` instead of applying again"
	const safeToApplyAgain = "applying again will not create a duplicate"

	tests := []struct {
		name         string
		outcome      createOutcome
		sameName     []serviceRecord
		searchFailed bool
		wantAll      []string
		wantNone     []string
	}{
		{
			name:     "finished without saving: re-applying is safe",
			outcome:  createFinishedMaybeSaved,
			wantAll:  []string{"may have saved the service before this failure", `No service named "Checkout" exists in team ` + team, safeToApplyAgain},
			wantNone: []string{importAdvice},
		},
		{
			name:     "finished after saving: import the saved service",
			outcome:  createFinishedMaybeSaved,
			sameName: sameName,
			wantAll:  []string{`Services named "Checkout" in team ` + team, serviceID, importAdvice},
			wantNone: []string{safeToApplyAgain},
		},
		{
			// The handler may save after the search looked, so an empty search
			// must not be presented as proof.
			name:     "no answer and nothing found yet: look again before re-applying",
			outcome:  createMayStillBeSaving,
			wantAll:  []string{"ended before Spike answered it", "may still appear", "Check the Spike dashboard before applying again"},
			wantNone: []string{safeToApplyAgain},
		},
		{
			name:     "no answer, and the service is already there",
			outcome:  createMayStillBeSaving,
			sameName: sameName,
			wantAll:  []string{serviceID, importAdvice},
			wantNone: []string{safeToApplyAgain},
		},
		{
			name:     "saved, but the answer was unreadable",
			outcome:  createSavedUnreadably,
			sameName: sameName,
			wantAll:  []string{"Spike saved the service", serviceID, importAdvice},
			wantNone: []string{safeToApplyAgain},
		},
		{
			name:     "saved, and the search found nothing yet",
			outcome:  createSavedUnreadably,
			wantAll:  []string{"Spike saved the service", "may still appear"},
			wantNone: []string{safeToApplyAgain},
		},
		{
			name:         "the search failed",
			outcome:      createFinishedMaybeSaved,
			searchFailed: true,
			wantAll:      []string{`Check the Spike dashboard for a service named "Checkout" in team ` + team, importAdvice},
			wantNone:     []string{safeToApplyAgain},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			advice := createFailureAdvice(test.outcome, team, "Checkout", test.sameName, test.searchFailed)
			for _, wanted := range test.wantAll {
				if !strings.Contains(advice, wanted) {
					t.Errorf("advice %q\ndoes not say %q", advice, wanted)
				}
			}
			for _, unwanted := range test.wantNone {
				if strings.Contains(advice, unwanted) {
					t.Errorf("advice %q\nmust not say %q", advice, unwanted)
				}
			}
		})
	}
}

func TestVerifyTeamAndCounter(t *testing.T) {
	tracked := serviceModel{
		ID:        types.StringValue(serviceID),
		TeamID:    types.StringValue(platformTeamID),
		CounterID: types.Int64Value(3),
	}
	tests := []struct {
		name      string
		current   serviceRecord
		wantError string
	}{
		{"unchanged", serviceRecord{ID: serviceID, CounterID: 3, TeamIDs: []string{platformTeamID}}, ""},
		{"also in another team", serviceRecord{ID: serviceID, CounterID: 3, TeamIDs: []string{paymentsTeamID, platformTeamID}}, ""},
		{"moved", serviceRecord{ID: serviceID, CounterID: 3, TeamIDs: []string{paymentsTeamID}}, "it is now in team " + paymentsTeamID},
		{"moved, with a foreign team listed first", serviceRecord{ID: serviceID, CounterID: 3, TeamIDs: []string{foreignTeamID, paymentsTeamID}},
			"it is now in team " + paymentsTeamID + ". Run"},
		{"in no team", serviceRecord{ID: serviceID, CounterID: 3, TeamIDs: []string{}}, `is in no team of the "Acme" organisation (Spike lists its teams as: none)`},
		{"only in a foreign team", serviceRecord{ID: serviceID, CounterID: 3, TeamIDs: []string{foreignTeamID}},
			`is in no team of the "Acme" organisation (Spike lists its teams as: ` + foreignTeamID + ")"},
		{"renumbered", serviceRecord{ID: serviceID, CounterID: 4, TeamIDs: []string{platformTeamID}}, "has counter_id 4 in Spike but 3"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := verifyTeamAndCounter(tracked, test.current, acmeTeams())
			if test.wantError == "" {
				if err != nil {
					t.Fatalf("verifyTeamAndCounter() = %v, want no error", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("verifyTeamAndCounter() = %v, want an error containing %q", err, test.wantError)
			}
		})
	}
}

// A team that is not the organisation's never reaches x-team-id, even when
// state names it and the service is in it (hand-edited or old state).
func TestVerifyTeamAndCounterRefusesATrackedTeamOfAnotherOrganisation(t *testing.T) {
	tracked := serviceModel{
		ID:        types.StringValue(serviceID),
		TeamID:    types.StringValue(foreignTeamID),
		CounterID: types.Int64Value(3),
	}

	onlyForeign := serviceRecord{ID: serviceID, CounterID: 3, TeamIDs: []string{foreignTeamID}}
	if err := verifyTeamAndCounter(tracked, onlyForeign, acmeTeams()); err == nil || !strings.Contains(err.Error(), "in no team of") {
		t.Fatalf("a service only in a foreign team must be refused, got %v", err)
	}

	alsoInPlatform := serviceRecord{ID: serviceID, CounterID: 3, TeamIDs: []string{foreignTeamID, platformTeamID}}
	err := verifyTeamAndCounter(tracked, alsoInPlatform, acmeTeams())
	if err == nil || !strings.Contains(err.Error(), "is no longer in team "+foreignTeamID+"; it is now in team "+platformTeamID) {
		t.Fatalf("the foreign tracked team must be refused and Platform offered, got %v", err)
	}
}

func TestVerifyCounterReachesService(t *testing.T) {
	tracked := serviceModel{
		ID:        types.StringValue(serviceID),
		TeamID:    types.StringValue(platformTeamID),
		CounterID: types.Int64Value(3),
	}

	if err := verifyCounterReachesService(tracked, serviceRecord{ID: serviceID, CounterID: 3}); err != nil {
		t.Fatalf("the counter_id leads to the tracked service, got %v", err)
	}

	err := verifyCounterReachesService(tracked, serviceRecord{ID: otherServiceID, CounterID: 3, Name: "Legacy"})
	if err == nil || !strings.Contains(err.Error(), otherServiceID) || !strings.Contains(err.Error(), "did not send") {
		t.Fatalf("a counter_id shared with another service must be refused, got %v", err)
	}
}
