package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/spikehq/terraform-provider-spike/internal/client"
	"github.com/spikehq/terraform-provider-spike/internal/directory"
	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
)

func TestCounterRouteBuildsOnlyCanonicalCounterPaths(t *testing.T) {
	tests := []struct {
		counterID int64
		action    string
		want      string
	}{
		{1, "", "/services/1"},
		{7, "update", "/services/7/update"},
		{120, "archive", "/services/120/archive"},
		{9223372036854775807, "archive", "/services/9223372036854775807/archive"},
	}
	for _, test := range tests {
		got, err := counterRoute(test.counterID, test.action)
		if err != nil || got != test.want {
			t.Errorf("counterRoute(%d, %q) = %q, %v; want %q", test.counterID, test.action, got, err, test.want)
		}
	}

	// A zero counter would be "/services/0/archive"; a null counter_id in
	// state must never reach the API.
	for _, counterID := range []int64{0, -1} {
		if got, err := counterRoute(counterID, "archive"); err == nil {
			t.Errorf("counterRoute(%d) = %q, want an error", counterID, got)
		}
	}
}

func TestIsServiceNotFoundTrustsOnlyTheHandlersOwnMessage(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"the service handlers' not-found", &client.APIError{StatusCode: 404, Message: "No such service found"}, true},
		{"a route Spike does not have", &client.APIError{StatusCode: 404, Message: "the Spike API has no such route", RouteMissing: true}, false},
		{"another route's not-found shape", &client.APIError{StatusCode: 404, Message: "not found"}, false},
		{"the same message with another status", &client.APIError{StatusCode: 500, Message: "No such service found"}, false},
		{"a transport failure", &client.TransportError{Method: "GET", Path: "/services/x", Err: errors.New("reset")}, false},
		{"no error", nil, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isServiceNotFound(test.err); got != test.want {
				t.Fatalf("isServiceNotFound() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestClassifyCreateFailure(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want createOutcome
	}{
		{"400 before the save", &client.APIError{StatusCode: 400, Message: "Service name is required"}, createNotSaved},
		{"401", &client.APIError{StatusCode: 401}, createNotSaved},
		{"a request that was never sent", errors.New("POST /services/create: could not encode the request body"), createNotSaved},
		{"500 from the handler, which has finished", &client.APIError{StatusCode: 500}, createFinishedMaybeSaved},
		{"lost connection or timeout", &client.TransportError{Method: "POST", Path: "/services/create", Err: errors.New("timeout")}, createMayStillBeSaving},
		{"502 from a gateway", &client.APIError{StatusCode: 502}, createMayStillBeSaving},
		{"503 from a gateway", &client.APIError{StatusCode: 503}, createMayStillBeSaving},
		{"504 from a gateway", &client.APIError{StatusCode: 504}, createMayStillBeSaving},
		{"a 2xx that could not be read", &unreadableCreateAnswerError{problem: "no id"}, createSavedUnreadably},
		{"a 2xx that could not be read, wrapped", fmt.Errorf("creating: %w", &unreadableCreateAnswerError{problem: "no id"}), createSavedUnreadably},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := classifyCreateFailure(test.err); got != test.want {
				t.Fatalf("classifyCreateFailure() = %v, want %v", got, test.want)
			}
		})
	}
}

// Spike answers a create with 2xx only after saving, so an answer the provider
// cannot read still means the service exists.
func TestCreateReportsAnUnreadable2xxAsSaved(t *testing.T) {
	answers := map[string]string{
		"no id":                   `{"status": "OK"}`,
		"an empty body":           ``,
		"not JSON":                `<html>OK</html>`,
		"a field of another type": `{"_id": "` + serviceID + `", "counterId": "seven"}`,
	}
	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(answer))
			}))
			defer server.Close()

			api := servicesAPI{client: newTestClient(t, server.URL)}
			_, err := api.create(context.Background(), platformTeamID, serviceWriteBody{Name: "Checkout"})
			if err == nil {
				t.Fatal("create() succeeded, want an error")
			}
			if outcome := classifyCreateFailure(err); outcome != createSavedUnreadably {
				t.Fatalf("create() error %q is classified %v, want createSavedUnreadably", err, outcome)
			}
		})
	}
}

// The read route also takes a counterId, and reads anything that is not an
// ObjectId as one, so only ids are ever sent.
func TestReadSendsOnlyServiceIDs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("no request may be sent, got %s", r.URL)
	}))
	defer server.Close()

	api := servicesAPI{client: newTestClient(t, server.URL)}
	for _, notAServiceID := range []string{"7", "7abc", "1e1", "", "650000000000000000000ABC", "65000000000000000000000", "abcdefghijkl"} {
		_, err := api.read(context.Background(), notAServiceID, platformTeamID)
		if err == nil || !strings.Contains(err.Error(), "is not a service id") {
			t.Errorf("read(%q) = %v, want a refusal", notAServiceID, err)
		}
	}
}

func TestTeamForReadByIDNeverPicksADeletedTeam(t *testing.T) {
	organisation := directory.Organization{ID: "64a000000000000000000001", Name: "Acme"}
	teams := []directory.Team{
		{ID: paymentsTeamID, Name: "Payments"},
		{ID: platformTeamID, Name: "Platform"},
	}
	const deletedTeamID = "64a000000000000000000019"

	withDefault := &providerdata.Data{Directory: directory.NewForTesting(organisation, teams, nil), DefaultTeamID: platformTeamID}
	withoutDefault := &providerdata.Data{Directory: directory.NewForTesting(organisation, teams, nil)}
	withoutTeams := &providerdata.Data{Directory: directory.NewForTesting(organisation, nil, nil)}

	tests := []struct {
		name       string
		provider   *providerdata.Data
		candidates []string
		want       string
	}{
		{"the tracked team when it exists", withDefault, []string{paymentsTeamID}, paymentsTeamID},
		{"the default team when the tracked one was deleted", withDefault, []string{deletedTeamID}, platformTeamID},
		{"the default team when nothing is tracked", withDefault, []string{""}, platformTeamID},
		{"any team when there is no default", withoutDefault, []string{deletedTeamID}, paymentsTeamID},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := teamForReadByID(test.provider, test.candidates...)
			if err != nil || got != test.want {
				t.Fatalf("teamForReadByID() = %q, %v; want %q", got, err, test.want)
			}
		})
	}

	if _, err := teamForReadByID(withoutTeams, deletedTeamID); err == nil {
		t.Fatal("an organisation with no teams cannot read a service, want an error")
	}
}

func TestSearchPagesThroughLargeTeamsAndDropsDuplicates(t *testing.T) {
	var (
		mutex    sync.Mutex
		requests []*http.Request
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mutex.Lock()
		requests = append(requests, r)
		mutex.Unlock()

		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		var services []map[string]any
		switch page {
		case 1:
			for index := range searchPageSize {
				services = append(services, map[string]any{"_id": fmt.Sprintf("s%d", index), "name": "api"})
			}
		case 2:
			// Unsorted skip/limit paging can repeat a row across pages.
			services = []map[string]any{{"_id": "s0", "name": "api"}, {"_id": "last", "name": "api"}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"totalServices": searchPageSize + 2, "services": services})
	}))
	defer server.Close()

	api := servicesAPI{client: newTestClient(t, server.URL)}
	found, err := api.search(context.Background(), platformTeamID, "api")
	if err != nil {
		t.Fatalf("search() error = %v", err)
	}
	if len(found) != searchPageSize+1 || found[len(found)-1].ID != "last" {
		t.Fatalf("search() found %d services, want %d distinct ones ending with \"last\"", len(found), searchPageSize+1)
	}
	if len(requests) != 2 {
		t.Fatalf("search() made %d requests, want 2", len(requests))
	}
	for _, request := range requests {
		query := request.URL.Query()
		if request.Header.Get("x-team-id") != platformTeamID || query.Get("q") != "api" ||
			query.Get("perPage") != strconv.Itoa(searchPageSize) {
			t.Fatalf("unexpected search request %s with x-team-id %q", request.URL, request.Header.Get("x-team-id"))
		}
	}

	if _, err := api.search(context.Background(), "", "api"); err == nil || !strings.Contains(err.Error(), "needs a team") {
		t.Fatalf("a search without a team would go org-wide, want an error, got %v", err)
	}
	if _, err := api.listTeam(context.Background(), ""); err == nil {
		t.Fatal("listing without a team would go org-wide, want an error")
	}
}

func TestListTeamSendsNoSearchText(t *testing.T) {
	var query url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"totalServices": 1, "services": [{"_id": "` + serviceID + `", "counterId": 1}]}`))
	}))
	defer server.Close()

	api := servicesAPI{client: newTestClient(t, server.URL)}
	services, err := api.listTeam(context.Background(), platformTeamID)
	if err != nil || len(services) != 1 {
		t.Fatalf("listTeam() = %+v, %v", services, err)
	}
	if query.Has("q") || query.Get("perPage") != strconv.Itoa(searchPageSize) {
		t.Fatalf("listTeam() sent ?%s, want a large page and no q", query.Encode())
	}
}

func TestReadDecodesOnlyTheService(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "perPage=1" {
			t.Errorf("read sent ?%s, want perPage=1", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"service": {"_id": "` + serviceID + `", "counterId": 3, "name": "Checkout", "teams": ["` + platformTeamID + `"],
			            "archive": false, "createdAt": "2026-09-18T10:00:00.000Z"},
			"org": {"plan": "business", "teamIds": [{"firstName": "Ada"}]},
			"incidents": [], "perPage": "1"
		}`))
	}))
	defer server.Close()

	api := servicesAPI{client: newTestClient(t, server.URL)}
	got, err := api.read(context.Background(), serviceID, platformTeamID)
	if err != nil {
		t.Fatalf("read() error = %v", err)
	}
	if got.ID != serviceID || got.CounterID != 3 || got.Description != nil || got.Archived {
		t.Fatalf("read() = %+v", got)
	}
}

func newTestClient(t *testing.T, baseURL string) *client.Client {
	t.Helper()
	api, err := client.New(client.Config{BaseURL: baseURL, APIKey: "test-api-key"})
	if err != nil {
		t.Fatal(err)
	}
	return api
}
