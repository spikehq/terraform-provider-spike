package directory_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/spikehq/terraform-provider-spike/internal/client"
	"github.com/spikehq/terraform-provider-spike/internal/directory"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// newClient builds an API client for baseURL with the fake server's key.
func newClient(t *testing.T, baseURL, apiKey string) *client.Client {
	t.Helper()
	api, err := client.New(client.Config{BaseURL: baseURL, APIKey: apiKey})
	if err != nil {
		t.Fatalf("building the client: %v", err)
	}
	return api
}

// loadFromFake loads a Directory from a fresh spiketest server.
func loadFromFake(t *testing.T) (*directory.Directory, *spiketest.Server) {
	t.Helper()
	server := spiketest.New(t)
	loaded, err := directory.Load(context.Background(), newClient(t, server.URL, spiketest.APIKey))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	return loaded, server
}

// serveRoutes starts a minimal API for the cases the shared fake cannot
// express (a failing route, an odd organisation). Unlisted routes answer with
// the catch-all 404.
func serveRoutes(t *testing.T, routes map[string]http.HandlerFunc) string {
	t.Helper()
	mux := http.NewServeMux()
	for pattern, handler := range routes {
		mux.HandleFunc(pattern, handler)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		spiketest.WriteJSON(w, http.StatusNotFound, map[string]any{"page_found": false})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server.URL
}

func answerJSON(status int, body any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { spiketest.WriteJSON(w, status, body) }
}

var acmeOrganisation = answerJSON(http.StatusOK, map[string]any{
	"_id": spiketest.OrgID, "name": spiketest.OrgName, "status": "active",
})

func TestLoadReadsTheOrganisationAndItsTeams(t *testing.T) {
	loaded, server := loadFromFake(t)

	organisation := loaded.Organization()
	if organisation != (directory.Organization{ID: spiketest.OrgID, Name: spiketest.OrgName, Status: "active"}) {
		t.Errorf("Organization() = %+v", organisation)
	}

	platform, found := loaded.Team(spiketest.PlatformTeamID)
	if !found {
		t.Fatalf("Team(Platform) not found")
	}
	if platform.Name != "Platform" || platform.UID != spiketest.PlatformTeamUID || !platform.IsDefault {
		t.Errorf("Team(Platform) = %+v", platform)
	}
	if strings.Join(platform.MemberIDs, ",") != spiketest.AdaUserID+","+spiketest.BenUserID {
		t.Errorf("Platform members = %v, want Ada and Ben", platform.MemberIDs)
	}

	if !loaded.HasTeam(spiketest.PaymentsTeamID) {
		t.Errorf("HasTeam(Payments) = false")
	}
	if loaded.HasTeam(spiketest.ForeignTeamID) {
		t.Errorf("HasTeam(foreign team) = true")
	}
	if _, found := loaded.Team(spiketest.ForeignTeamID); found {
		t.Errorf("Team(foreign team) found")
	}

	for _, request := range server.Requests() {
		if request.TeamID != "" {
			t.Errorf("%s %s sent x-team-id %q; loading the directory acts for no team", request.Method, request.Path, request.TeamID)
		}
	}
	if members := server.RequestsTo(http.MethodGet, "/orgs/members"); len(members) != 0 {
		t.Errorf("Load() listed members %d times; users are loaded only when a resource needs them", len(members))
	}
}

func TestTeamsAreSortedByNameAndReturnedAsACopy(t *testing.T) {
	loaded, _ := loadFromFake(t)

	teams := loaded.Teams()
	if len(teams) != 2 || teams[0].Name != "Payments" || teams[1].Name != "Platform" {
		t.Fatalf("Teams() = %+v, want Payments then Platform", teams)
	}

	teams[0].Name = "Changed by a caller"
	if loaded.Teams()[0].Name != "Payments" {
		t.Errorf("changing the returned slice changed the directory")
	}
}

func TestLoadExplainsARejectedAPIKey(t *testing.T) {
	server := spiketest.New(t)

	_, err := directory.Load(context.Background(), newClient(t, server.URL, "revoked-key"))

	if err == nil {
		t.Fatal("Load() succeeded with a wrong key")
	}
	if !strings.Contains(err.Error(), "could not identify the organisation for this API key") {
		t.Errorf("error = %q, want it to say the key could not be identified", err)
	}
	if client.StatusCode(err) != http.StatusUnauthorized {
		t.Errorf("StatusCode() = %d, want the 401 to stay reachable for ReportError's guidance", client.StatusCode(err))
	}
}

func TestLoadFailures(t *testing.T) {
	cases := []struct {
		name      string
		routes    map[string]http.HandlerFunc
		wantError string
	}{
		{
			name: "an organisation without an id",
			routes: map[string]http.HandlerFunc{
				"GET /orgs/info": answerJSON(http.StatusOK, map[string]any{}),
				"GET /teams":     answerJSON(http.StatusOK, map[string]any{"teams": []any{}}),
			},
			wantError: "the Spike API did not return an organisation for this API key",
		},
		{
			name: "a team list that fails",
			routes: map[string]http.HandlerFunc{
				"GET /orgs/info": acmeOrganisation,
				"GET /teams": answerJSON(http.StatusInternalServerError, map[string]any{
					"message": "connection pool exhausted", "internal_server_error": true,
				}),
			},
			wantError: "could not list the organisation's teams: GET /teams: HTTP 500 Internal Server Error: connection pool exhausted",
		},
		{
			name:      "an API without the organisation route",
			routes:    map[string]http.HandlerFunc{},
			wantError: "could not identify the organisation for this API key: GET /orgs/info: HTTP 404 Not Found: the Spike API has no such route",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			baseURL := serveRoutes(t, testCase.routes)

			loaded, err := directory.Load(context.Background(), newClient(t, baseURL, spiketest.APIKey))

			if err == nil || err.Error() != testCase.wantError {
				t.Errorf("Load() error = %v, want %q", err, testCase.wantError)
			}
			if loaded != nil {
				t.Errorf("Load() returned a directory alongside the error")
			}
		})
	}
}

func TestDefaultTeam(t *testing.T) {
	organisation := directory.Organization{ID: spiketest.OrgID, Name: spiketest.OrgName}
	platform := directory.Team{ID: spiketest.PlatformTeamID, Name: "Platform"}
	payments := directory.Team{ID: spiketest.PaymentsTeamID, Name: "Payments"}
	flaggedPayments := directory.Team{ID: spiketest.PaymentsTeamID, Name: "Payments", IsDefault: true}

	cases := []struct {
		name        string
		teams       []directory.Team
		wantTeamID  string
		wantDefault bool
	}{
		{"the only team, even without the flag", []directory.Team{platform}, spiketest.PlatformTeamID, true},
		{"the team flagged as the org default", []directory.Team{platform, flaggedPayments}, spiketest.PaymentsTeamID, true},
		// Some organisations have no team flagged as the default, so several
		// unflagged teams are common.
		{"ambiguous: several teams and none flagged", []directory.Team{platform, payments}, "", false},
		{"an organisation with no teams", nil, "", false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			loaded := directory.NewForTesting(organisation, testCase.teams, nil)

			team, found := loaded.DefaultTeam()

			if found != testCase.wantDefault || team.ID != testCase.wantTeamID {
				t.Errorf("DefaultTeam() = %q, %v; want %q, %v", team.ID, found, testCase.wantTeamID, testCase.wantDefault)
			}
		})
	}
}

func TestRequireTeamListsTheTeamsThisKeyCanUse(t *testing.T) {
	loaded, _ := loadFromFake(t)

	if err := loaded.RequireTeam(spiketest.PaymentsTeamID); err != nil {
		t.Errorf("RequireTeam(Payments) = %v, want nil", err)
	}

	err := loaded.RequireTeam(spiketest.ForeignTeamID)
	want := `team "` + spiketest.ForeignTeamID + `" is not a team of the "Acme" organisation. Teams this API key can use: ` +
		"Payments (" + spiketest.PaymentsTeamID + "), Platform (" + spiketest.PlatformTeamID + ")"
	if err == nil || err.Error() != want {
		t.Errorf("RequireTeam(foreign) = %v\nwant %s", err, want)
	}

	empty := directory.NewForTesting(directory.Organization{Name: "Empty"}, nil, nil)
	if err := empty.RequireTeam(spiketest.PlatformTeamID); err == nil || !strings.HasSuffix(err.Error(), "can use: none") {
		t.Errorf("RequireTeam on an org without teams = %v, want it to say none", err)
	}
}

func TestUsersSkipsRemovedMembersAndListsThemOnce(t *testing.T) {
	loaded, server := loadFromFake(t)
	ctx := context.Background()

	users, err := loaded.Users(ctx)
	if err != nil {
		t.Fatalf("Users() error = %v", err)
	}
	var ids []string
	for _, user := range users {
		ids = append(ids, user.ID)
	}
	if strings.Join(ids, ",") != spiketest.AdaUserID+","+spiketest.BenUserID {
		t.Errorf("Users() = %v, want Ada and Ben but not the removed Cy", ids)
	}

	ada := users[0]
	if ada.Email != spiketest.AdaEmail || ada.FullName() != "Ada Lovelace" || ada.Role != "admin" ||
		ada.Timezone != "Europe/London" || len(ada.TeamIDs) != 1 {
		t.Errorf("Ada = %+v", ada)
	}

	// Every lookup after the first reuses the same list.
	_, _ = loaded.Users(ctx)
	_, _, _ = loaded.User(ctx, spiketest.BenUserID)
	_, _, _ = loaded.UserByEmail(ctx, spiketest.BenEmail)
	_ = loaded.RequireUser(ctx, spiketest.AdaUserID)
	if listed := len(server.RequestsTo(http.MethodGet, "/orgs/members")); listed != 1 {
		t.Errorf("GET /orgs/members was called %d times, want once per provider run", listed)
	}
}

func TestUsersAreListedOnceEvenWhenAskedConcurrently(t *testing.T) {
	loaded, server := loadFromFake(t)

	var waitGroup sync.WaitGroup
	for range 10 {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			if err := loaded.RequireUser(context.Background(), spiketest.BenUserID); err != nil {
				t.Errorf("RequireUser(Ben) = %v", err)
			}
		}()
	}
	waitGroup.Wait()

	if listed := len(server.RequestsTo(http.MethodGet, "/orgs/members")); listed != 1 {
		t.Errorf("GET /orgs/members was called %d times by 10 parallel lookups, want 1", listed)
	}
}

func TestUserLookups(t *testing.T) {
	loaded, _ := loadFromFake(t)
	ctx := context.Background()

	cases := []struct {
		name       string
		lookup     func() (directory.User, bool, error)
		wantUserID string
	}{
		{"by id", func() (directory.User, bool, error) { return loaded.User(ctx, spiketest.BenUserID) }, spiketest.BenUserID},
		{"by id of a removed member", func() (directory.User, bool, error) { return loaded.User(ctx, spiketest.RemovedUserID) }, ""},
		{"by an unknown id", func() (directory.User, bool, error) { return loaded.User(ctx, spiketest.ForeignTeamID) }, ""},
		// Spike stores emails lowercased at signup but matches them exactly,
		// so the directory is the one place that forgives case.
		{"by email in upper case", func() (directory.User, bool, error) { return loaded.UserByEmail(ctx, "ADA@Acme.TEST") }, spiketest.AdaUserID},
		{"by email of a removed member", func() (directory.User, bool, error) { return loaded.UserByEmail(ctx, spiketest.RemovedEmail) }, ""},
		{"by an unknown email", func() (directory.User, bool, error) { return loaded.UserByEmail(ctx, "nobody@acme.test") }, ""},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			user, found, err := testCase.lookup()
			if err != nil {
				t.Fatalf("lookup error = %v", err)
			}
			if found != (testCase.wantUserID != "") || user.ID != testCase.wantUserID {
				t.Errorf("lookup = %q, %v; want %q", user.ID, found, testCase.wantUserID)
			}
		})
	}
}

func TestRequireUser(t *testing.T) {
	loaded, _ := loadFromFake(t)
	ctx := context.Background()

	if err := loaded.RequireUser(ctx, spiketest.AdaUserID); err != nil {
		t.Errorf("RequireUser(Ada) = %v, want nil", err)
	}

	for name, userID := range map[string]string{
		"a removed member": spiketest.RemovedUserID,
		"an unknown id":    "65f000000000000000000099",
	} {
		t.Run(name, func(t *testing.T) {
			err := loaded.RequireUser(ctx, userID)
			want := `user "` + userID + `" is not an active member of the "Acme" organisation. Look users up with the spike_user data source`
			if err == nil || err.Error() != want {
				t.Errorf("RequireUser() = %v\nwant %s", err, want)
			}
		})
	}
}

func TestAMemberListFailureReachesEveryLookup(t *testing.T) {
	baseURL := serveRoutes(t, map[string]http.HandlerFunc{
		"GET /orgs/info": acmeOrganisation,
		"GET /teams":     answerJSON(http.StatusOK, map[string]any{"teams": []any{}}),
		"GET /orgs/members": answerJSON(http.StatusInternalServerError, map[string]any{
			"message": "members query timed out", "internal_server_error": true,
		}),
	})
	loaded, err := directory.Load(context.Background(), newClient(t, baseURL, spiketest.APIKey))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	ctx := context.Background()
	want := "could not list the organisation's members: GET /orgs/members: HTTP 500 Internal Server Error: members query timed out"

	if _, err := loaded.Users(ctx); err == nil || err.Error() != want {
		t.Errorf("Users() error = %v, want %q", err, want)
	}
	if _, found, err := loaded.User(ctx, spiketest.AdaUserID); err == nil || found {
		t.Errorf("User() = found %v, error %v; want the listing error", found, err)
	}
	if _, found, err := loaded.UserByEmail(ctx, spiketest.AdaEmail); err == nil || found {
		t.Errorf("UserByEmail() = found %v, error %v; want the listing error", found, err)
	}
	// A listing failure must not read as "this user is not a member".
	if err := loaded.RequireUser(ctx, spiketest.AdaUserID); err == nil || err.Error() != want {
		t.Errorf("RequireUser() error = %v, want the listing error %q", err, want)
	}
}

func TestFullName(t *testing.T) {
	cases := map[string]directory.User{
		"Ada Lovelace": {FirstName: "Ada", LastName: "Lovelace"},
		"Ada":          {FirstName: "Ada"},
		"Lovelace":     {LastName: "Lovelace"},
		"":             {},
	}
	for want, user := range cases {
		if got := user.FullName(); got != want {
			t.Errorf("FullName(%+v) = %q, want %q", user, got, want)
		}
	}
}

func TestNewForTestingNeverCallsTheAPI(t *testing.T) {
	users := []directory.User{{ID: spiketest.AdaUserID, Email: spiketest.AdaEmail}}
	loaded := directory.NewForTesting(directory.Organization{Name: "Acme"}, nil, users)

	// The directory has no client; a lookup that tried to list members would panic.
	user, found, err := loaded.UserByEmail(context.Background(), spiketest.AdaEmail)
	if err != nil || !found || user.ID != spiketest.AdaUserID {
		t.Errorf("UserByEmail() = %+v, %v, %v", user, found, err)
	}
}
