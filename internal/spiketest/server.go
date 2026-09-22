// Package spiketest runs an in-memory stand-in for the Spike API so resources
// can be exercised end to end with the real terraform binary and no network.
//
// The core server reproduces the behaviour every Spike route shares: API-key
// authentication, the org/teams/members lookups the provider makes on
// Configure, the catch-all 404 for unknown routes, and the error envelopes.
// Each resource package registers its own routes on top, mirroring the
// behaviour of its endpoints (including their quirks).
package spiketest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// APIKey is the only key the fake server accepts.
const APIKey = "test-api-key"

// Fixed identities seeded into every server.
const (
	OrgID   = "64a000000000000000000001"
	OrgName = "Acme"

	PlatformTeamID  = "64a000000000000000000011"
	PlatformTeamUID = "plat"
	PaymentsTeamID  = "64a000000000000000000012"
	PaymentsTeamUID = "pay"

	AdaUserID     = "64a000000000000000000021"
	AdaEmail      = "ada@acme.test"
	BenUserID     = "64a000000000000000000022"
	BenEmail      = "ben@acme.test"
	RemovedUserID = "64a000000000000000000023"
	RemovedEmail  = "cy@acme.test"

	// ForeignTeamID belongs to another organisation. The provider must refuse
	// to send it, so tests use it to prove that refusal.
	ForeignTeamID   = "64b000000000000000000011"
	ForeignTeamName = "Rivals"
	ForeignTeamUID  = "riv"
)

// Team is the team document as GET /teams returns it for an API key.
type Team struct {
	ID          string   `json:"_id"`
	Name        string   `json:"name"`
	UID         string   `json:"uid"`
	Description string   `json:"desc,omitempty"`
	Private     bool     `json:"private"`
	DefaultTeam bool     `json:"defaultTeam"`
	Users       []string `json:"users"`
	Org         string   `json:"org"`
}

// Member is a user as GET /orgs/members returns it.
type Member struct {
	ID        string   `json:"_id"`
	Email     string   `json:"email"`
	FirstName string   `json:"firstName"`
	LastName  string   `json:"lastName"`
	Role      string   `json:"role"`
	Timezone  string   `json:"timezone"`
	Teams     []string `json:"teams"`
	Removed   bool     `json:"removed"`
	Phone     string   `json:"phone"`
}

// RecordedRequest is one request the server received.
type RecordedRequest struct {
	Method   string
	Path     string
	RawQuery string
	TeamID   string
	Body     []byte
}

// Server is a running fake Spike API.
type Server struct {
	URL string

	mutex    sync.Mutex
	mux      *http.ServeMux
	teams    []Team
	members  []Member
	requests []RecordedRequest
	nextID   int
}

// New starts a fake API seeded with one organisation, two teams (Platform and
// Payments) and three users (Ada and Ben active, Cy removed). It stops when the
// test ends.
func New(t testing.TB) *Server {
	t.Helper()

	server := &Server{
		mux: http.NewServeMux(),
		teams: []Team{
			{ID: PlatformTeamID, Name: "Platform", UID: PlatformTeamUID, Org: OrgID, DefaultTeam: true,
				Users: []string{AdaUserID, BenUserID}},
			{ID: PaymentsTeamID, Name: "Payments", UID: PaymentsTeamUID, Org: OrgID,
				Users: []string{BenUserID}},
		},
		members: []Member{
			{ID: AdaUserID, Email: AdaEmail, FirstName: "Ada", LastName: "Lovelace", Role: "admin",
				Timezone: "Europe/London", Teams: []string{PlatformTeamID}, Phone: "+440000000000"},
			{ID: BenUserID, Email: BenEmail, FirstName: "Ben", LastName: "Okafor", Role: "responder",
				Timezone: "Africa/Lagos", Teams: []string{PlatformTeamID, PaymentsTeamID}},
			{ID: RemovedUserID, Email: RemovedEmail, FirstName: "Cy", LastName: "Tan", Role: "responder",
				Removed: true},
		},
	}

	server.Handle("GET /orgs/info", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]any{
			"_id": OrgID, "name": OrgName, "status": "active", "plan": "business",
		})
	})
	server.Handle("GET /teams", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]any{"teams": server.Teams()})
	})
	server.Handle("GET /orgs/members", func(w http.ResponseWriter, _ *http.Request) {
		server.mutex.Lock()
		members := append([]Member(nil), server.members...)
		server.mutex.Unlock()
		WriteJSON(w, http.StatusOK, members)
	})
	// The API answers any unknown route with this body, never with the
	// resource-specific not-found shapes.
	server.mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusNotFound, map[string]any{"page_found": false})
	})

	httpServer := httptest.NewServer(http.HandlerFunc(server.serve))
	t.Cleanup(httpServer.Close)
	server.URL = httpServer.URL
	return server
}

// Handle registers a route using net/http patterns, e.g. "GET /services/{id}".
func (s *Server) Handle(pattern string, handler http.HandlerFunc) {
	s.mux.HandleFunc(pattern, handler)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))

	s.mutex.Lock()
	s.requests = append(s.requests, RecordedRequest{
		Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery, TeamID: r.Header.Get("x-team-id"), Body: body,
	})
	s.mutex.Unlock()

	if r.URL.Query().Has("apiKey") {
		WriteError(w, http.StatusBadRequest, "the provider must never send the API key in the query string")
		return
	}
	if r.Header.Get("x-api-key") != APIKey {
		WriteJSON(w, http.StatusUnauthorized, map[string]any{
			"message": "Unauthorized", "error": true, "statusCode": 401, "valid_api": false,
		})
		return
	}
	s.mux.ServeHTTP(w, r)
}

// NewID returns a fresh, unique, lowercase 24-hex id.
func (s *Server) NewID() string {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.nextID++
	return fmt.Sprintf("65%022x", s.nextID)
}

// Teams returns a copy of the organisation's teams.
func (s *Server) Teams() []Team {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return append([]Team(nil), s.teams...)
}

// HasTeam reports whether teamID is one of the organisation's teams. Fakes use
// it to reproduce how the API treats an x-team-id that is missing or not one of
// the organisation's teams.
func (s *Server) HasTeam(teamID string) bool {
	for _, team := range s.Teams() {
		if team.ID == teamID {
			return true
		}
	}
	return false
}

// TeamExistsAnywhere reports whether teamID names any team the fake knows: one
// of this organisation's teams, or the other organisation's team. It lets a
// handler accept a team id the provider should have refused, so tests can prove
// the provider refuses it first.
func (s *Server) TeamExistsAnywhere(teamID string) bool {
	return s.HasTeam(teamID) || teamID == ForeignTeamID
}

// ResolveTeamHeader returns the team the x-team-id header resolves to: any team
// the fake knows is accepted, and an unknown or malformed id resolves to no
// team rather than an error. Tests rely on this so the provider's own id
// validation is what stands between an unrecognised id and the API.
func (s *Server) ResolveTeamHeader(r *http.Request) string {
	teamID := TeamHeader(r)
	if s.TeamExistsAnywhere(teamID) {
		return teamID
	}
	return ""
}

// DeleteTeam removes a team, as deleting it in the dashboard does. Records it
// owned keep the dangling team id, exactly like the real hard delete.
func (s *Server) DeleteTeam(teamID string) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	kept := s.teams[:0]
	for _, team := range s.teams {
		if team.ID != teamID {
			kept = append(kept, team)
		}
	}
	s.teams = kept
}

// IsActiveMember reports whether userID is a non-removed user of the org.
func (s *Server) IsActiveMember(userID string) bool {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	for _, member := range s.members {
		if member.ID == userID {
			return !member.Removed
		}
	}
	return false
}

// MemberName returns "First Last" for a user id, or "" when unknown.
func (s *Server) MemberName(userID string) string {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	for _, member := range s.members {
		if member.ID == userID {
			return strings.TrimSpace(member.FirstName + " " + member.LastName)
		}
	}
	return ""
}

// Requests returns every request received so far.
func (s *Server) Requests() []RecordedRequest {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return append([]RecordedRequest(nil), s.requests...)
}

// RequestsTo returns the requests whose path starts with prefix and whose
// method is method; an empty method matches every method.
func (s *Server) RequestsTo(method, pathPrefix string) []RecordedRequest {
	var matching []RecordedRequest
	for _, request := range s.Requests() {
		if (method == "" || request.Method == method) && strings.HasPrefix(request.Path, pathPrefix) {
			matching = append(matching, request)
		}
	}
	return matching
}

// WriteJSON writes body as JSON with the given status.
func WriteJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// WriteError writes the error envelope the API uses for a forwarded error,
// 4xx included.
func WriteError(w http.ResponseWriter, status int, message string) {
	WriteJSON(w, status, map[string]any{"message": message, "internal_server_error": true})
}

// WriteRender404 writes the JSON body the API returns from its not-found handler.
func WriteRender404(w http.ResponseWriter) {
	WriteJSON(w, http.StatusNotFound, map[string]any{"not_found": true, "need_help?": "email support@spike.sh"})
}

// WriteStatusText writes the status text as text/plain. Several Spike routes
// answer an invalid id this way.
func WriteStatusText(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(http.StatusText(status)))
}

// DecodeBody decodes a JSON request body into target.
func DecodeBody(r *http.Request, target any) error {
	return json.NewDecoder(r.Body).Decode(target)
}

// TeamHeader returns the x-team-id header.
func TeamHeader(r *http.Request) string { return r.Header.Get("x-team-id") }
