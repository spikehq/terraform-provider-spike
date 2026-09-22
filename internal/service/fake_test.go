package service_test

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// Messages the service endpoints answer with, always inside the global error
// envelope.
const (
	notFoundMessage          = "No such service found"
	missingNameMessage       = "Service name is required"
	missingTeamMessage       = "A valid team is required. Pass a valid x-team-id header (the team _id, not its uid)."
	invalidIdentifierMessage = "Invalid service identifier"
)

// fakeServices adds the /services routes to a spiketest.Server. It mirrors
// what the real API does on the API-key path, including every quirk the
// provider has to route around:
//
//   - counterId is the team's service count plus one, then the next free
//     number, counting archived services, and is not assigned atomically: a
//     create waits between numbering and saving, so parallel creates in one
//     team collide unless the provider serialises them.
//   - GET /services/{id} finds an _id in any team but needs an x-team-id that
//     names an existing team, returns archived services, and wraps the service
//     in a large envelope of unrelated fields.
//   - update and archive take only a counterId; update Number-casts it and
//     overwrites desc even when it is absent; archive parses it as an integer,
//     so an _id would address service #6.
//   - an unknown x-team-id is silently dropped, so a list without a valid team
//     is not scoped to one team.
//   - a create can fail after saving, lose its connection, or answer without
//     the document.
type fakeServices struct {
	server *spiketest.Server

	mutex sync.Mutex
	// services is kept in insertion order, which is the order Spike resolves
	// duplicates in.
	services        []*fakeService
	forcedCounterID int64
	// nextCreateFailure is how the next create goes wrong, if at all.
	nextCreateFailure createFailure
	// createGap is how long a create waits between numbering the service
	// and saving it, reproducing the gap in the real create.
	createGap time.Duration
}

// createFailure is a way a real create can go wrong around its save.
type createFailure int

const (
	createSucceeds createFailure = iota
	// createFailsAfterSaving answers 500 after the service is saved, as the
	// real create can.
	createFailsAfterSaving
	// createLosesConnectionBeforeSaving closes the connection while the service
	// is still being numbered, as a timeout or a proxy restart does. Nothing is
	// saved yet, but the caller cannot know that.
	createLosesConnectionBeforeSaving
	// createAnswersWithoutTheService saves the service and answers 200 with a
	// body that is not the saved document.
	createAnswersWithoutTheService
)

// fakeService is one stored service document.
type fakeService struct {
	ID          string
	CounterID   int64
	Name        string
	Description *string
	Teams       []string
	Archived    bool
	CreatedAt   string
	UpdatedAt   string
	// CreatedThroughAPI marks services the provider created, which must all
	// be archived when a test ends.
	CreatedThroughAPI bool
}

// newFakeServices starts a fake Spike API that serves /services.
func newFakeServices(t *testing.T) (*spiketest.Server, *fakeServices) {
	t.Helper()
	server := spiketest.New(t)
	fake := &fakeServices{server: server, createGap: 20 * time.Millisecond}

	server.Handle("POST /services/create", fake.create)
	server.Handle("GET /services", fake.list)
	server.Handle("GET /services/{counter_id}", fake.read)
	server.Handle("PUT /services/{counter_id}/update", fake.update)
	server.Handle("DELETE /services/{id}/archive", fake.archive)
	return server, fake
}

// ---------------------------------------------------------------------------
// Routes

// create mirrors POST /services/create.
func (f *fakeServices) create(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := spiketest.DecodeBody(r, &body); err != nil {
		spiketest.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	name, _ := body["name"].(string)
	if name == "" {
		spiketest.WriteError(w, http.StatusBadRequest, missingNameMessage)
		return
	}
	teamID := f.server.ResolveTeamHeader(r)
	if teamID == "" {
		spiketest.WriteError(w, http.StatusBadRequest, missingTeamMessage)
		return
	}

	f.mutex.Lock()
	counterID := f.nextCounterID(teamID)
	failure := f.nextCreateFailure
	f.nextCreateFailure = createSucceeds
	f.mutex.Unlock()

	if failure == createLosesConnectionBeforeSaving {
		closeConnectionWithoutAnswering(w)
		return
	}

	// The real create awaits the count and each probe before it saves, so
	// another create in the same team can count the same total meanwhile.
	time.Sleep(f.createGap)

	now := timestamp()
	service := &fakeService{
		ID:                f.server.NewID(),
		CounterID:         counterID,
		Name:              name,
		Teams:             []string{teamID},
		CreatedAt:         now,
		UpdatedAt:         now,
		CreatedThroughAPI: true,
	}
	// The create stores whatever the body carries: desc is stored only when
	// sent, and a body `teams` replaces the header team.
	if description, sent := body["desc"].(string); sent {
		service.Description = &description
	}
	if teams, sent := body["teams"].([]any); sent {
		service.Teams = stringsOf(teams)
	}

	f.mutex.Lock()
	f.services = append(f.services, service)
	document := service.document(true)
	f.mutex.Unlock()

	switch failure {
	case createFailsAfterSaving:
		spiketest.WriteError(w, http.StatusInternalServerError, "Activity validation failed: action.child: Path `child` is required.")
	case createAnswersWithoutTheService:
		spiketest.WriteJSON(w, http.StatusOK, map[string]any{"status": "OK"})
	default:
		spiketest.WriteJSON(w, http.StatusOK, document)
	}
}

// closeConnectionWithoutAnswering drops the connection mid-request, so the
// caller gets no HTTP answer at all.
func closeConnectionWithoutAnswering(w http.ResponseWriter) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		panic("fake: the test server's connections cannot be hijacked")
	}
	connection, _, err := hijacker.Hijack()
	if err != nil {
		panic("fake: " + err.Error())
	}
	_ = connection.Close()
}

// read mirrors GET /services/{counter_id}. The real read parses the counterId
// with a radixless parseInt, so it would read "0x10" as 16; the fake parses
// with radix 10, which agrees on every canonical decimal the provider sends.
func (f *fakeServices) read(w http.ResponseWriter, r *http.Request) {
	identifier := r.PathValue("counter_id")
	teamID := f.server.ResolveTeamHeader(r)

	isObjectID := looksLikeObjectID(identifier)
	counterID, isNumeric := parseIntLikeJavaScript(identifier)
	if !isObjectID && !isNumeric {
		spiketest.WriteError(w, http.StatusBadRequest, invalidIdentifierMessage)
		return
	}

	f.mutex.Lock()
	var service *fakeService
	if isObjectID {
		service = f.byID(identifier) // any team, archived included
	} else if teamID != "" {
		service = f.byCounterID(teamID, float64(counterID))
	}
	var document map[string]any
	if service != nil {
		document = service.document(false)
	}
	f.mutex.Unlock()

	if service == nil {
		spiketest.WriteError(w, http.StatusNotFound, notFoundMessage)
		return
	}
	if teamID == "" {
		// The real read dereferences the team after the lookup, so a request
		// with no existing team fails here.
		spiketest.WriteError(w, http.StatusInternalServerError, "Cannot read properties of undefined (reading 'uid')")
		return
	}

	perPage := r.URL.Query().Get("perPage")
	if perPage == "" {
		perPage = "100"
	}
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{
		"service": document,
		// A large envelope of unrelated fields wraps the service; the fake
		// includes some so tests prove the provider decodes only the service.
		"org": map[string]any{
			"_id":  spiketest.OrgID,
			"name": spiketest.OrgName,
			"plan": "business",
			"teamIds": []map[string]any{{
				"_id":       spiketest.AdaUserID,
				"firstName": "Ada",
			}},
		},
		"openIncidentsCountForService": 0,
		"incidents":                    []any{},
		"badgeURL":                     "https://badges.spike.test",
		"taskManagementFlag":           false,
		"videoConferencingFlag":        false,
		"featureFlag":                  false,
		"helpdeskFlag":                 false,
		"isPinned":                     false,
		"perPage":                      perPage,
		"currentPage":                  1,
		"urlPathWithQuery":             "/services/" + identifier + "?",
	})
}

// list mirrors GET /services.
func (f *fakeServices) list(w http.ResponseWriter, r *http.Request) {
	teamID := f.server.ResolveTeamHeader(r) // "" is not scoped to one team
	search := strings.ToLower(r.URL.Query().Get("q"))
	perPage := positiveIntOr(r.URL.Query().Get("perPage"), 20)
	page := positiveIntOr(r.URL.Query().Get("page"), 1)

	f.mutex.Lock()
	var matching []map[string]any
	for _, service := range f.services {
		if service.Archived {
			continue
		}
		if teamID != "" && !slices.Contains(service.Teams, teamID) {
			continue
		}
		description := ""
		if service.Description != nil {
			description = *service.Description
		}
		if search != "" && !strings.Contains(strings.ToLower(service.Name), search) &&
			!strings.Contains(strings.ToLower(description), search) {
			continue
		}
		item := service.document(false)
		// List items carry extra unrelated fields; the fake includes some so
		// tests prove the provider decodes only the fields it needs.
		item["createdBy"] = map[string]any{"_id": spiketest.AdaUserID, "firstName": "Ada"}
		item["integrations"] = []map[string]any{{"_id": f.server.NewID(), "name": "Datadog"}}
		item["isPinned"] = false
		matching = append(matching, item)
	}
	f.mutex.Unlock()

	total := len(matching)
	start := min((page-1)*perPage, total)
	end := min(start+perPage, total)
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{
		"totalServices": total,
		"services":      nonNilDocuments(matching[start:end]),
		"pagination":    map[string]any{"perPage": perPage, "currentPage": page, "total": total},
	})
}

// update mirrors PUT /services/{counter_id}/update.
func (f *fakeServices) update(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := spiketest.DecodeBody(r, &body); err != nil {
		spiketest.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	name, _ := body["name"].(string)
	if name == "" {
		spiketest.WriteError(w, http.StatusBadRequest, missingNameMessage)
		return
	}
	teamID := f.server.ResolveTeamHeader(r)
	if teamID == "" {
		spiketest.WriteError(w, http.StatusBadRequest, missingTeamMessage)
		return
	}
	counterText := r.PathValue("counter_id")
	counterID, castOK := castToNumberLikeMongoose(counterText)
	if !castOK {
		spiketest.WriteError(w, http.StatusInternalServerError, fmt.Sprintf(
			`Cast to Number failed for value "%s" (type string) at path "counterId" for model "Service"`, counterText))
		return
	}

	f.mutex.Lock()
	defer f.mutex.Unlock()
	service := f.byCounterID(teamID, counterID)
	if service == nil {
		spiketest.WriteError(w, http.StatusNotFound, notFoundMessage)
		return
	}

	service.Name = name
	// desc is assigned every time, so an absent desc unsets it.
	service.Description = nil
	if description, sent := body["desc"].(string); sent {
		service.Description = &description
	}
	if teams, sent := body["teams"].([]any); sent {
		service.Teams = stringsOf(teams)
	}
	if teams, sent := body["addTeams"].([]any); sent {
		for _, teamID := range stringsOf(teams) {
			if !slices.Contains(service.Teams, teamID) {
				service.Teams = append(service.Teams, teamID)
			}
		}
	}
	service.UpdatedAt = timestamp()
	spiketest.WriteJSON(w, http.StatusOK, service.document(true))
}

// archive mirrors DELETE /services/{id}/archive.
func (f *fakeServices) archive(w http.ResponseWriter, r *http.Request) {
	teamID := f.server.ResolveTeamHeader(r)
	if teamID == "" {
		// The real archive reads the team with no guard, so a request with no
		// team fails here.
		spiketest.WriteError(w, http.StatusInternalServerError, "Cannot read properties of undefined (reading '_id')")
		return
	}
	counterID, isNumeric := parseIntLikeJavaScript(r.PathValue("id"))
	if !isNumeric {
		spiketest.WriteError(w, http.StatusInternalServerError,
			`Cast to Number failed for value "NaN" (type number) at path "counterId" for model "Service"`)
		return
	}

	f.mutex.Lock()
	defer f.mutex.Unlock()
	service := f.byCounterID(teamID, float64(counterID))
	if service == nil {
		spiketest.WriteError(w, http.StatusNotFound, notFoundMessage)
		return
	}
	service.Archived = true // archiving twice answers 200 again, so repeats are harmless
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{"archive": true})
}

// nextCounterID numbers a new service in a team: the number of services the
// team has ever had (archived included) plus one, then upwards until free.
// Callers hold the mutex.
func (f *fakeServices) nextCounterID(teamID string) int64 {
	if f.forcedCounterID > 0 {
		counterID := f.forcedCounterID
		f.forcedCounterID = 0
		return counterID
	}
	var count int64
	for _, service := range f.services {
		if slices.Contains(service.Teams, teamID) {
			count++
		}
	}
	counterID := count + 1
	for f.byCounterID(teamID, float64(counterID)) != nil {
		counterID++
	}
	return counterID
}

// byID finds a service by _id. Callers hold the mutex.
func (f *fakeServices) byID(serviceID string) *fakeService {
	for _, service := range f.services {
		if service.ID == serviceID {
			return service
		}
	}
	return nil
}

// byCounterID resolves a counterId within a team: the first match in insertion
// order, archived or not, as Spike does. Callers hold the mutex.
func (f *fakeServices) byCounterID(teamID string, counterID float64) *fakeService {
	for _, service := range f.services {
		if float64(service.CounterID) == counterID && slices.Contains(service.Teams, teamID) {
			return service
		}
	}
	return nil
}

// document renders a service as JSON. Create and update return the saved
// document with every field; reads and lists drop status and __v.
func (s *fakeService) document(saved bool) map[string]any {
	document := map[string]any{
		"_id":           s.ID,
		"counterId":     s.CounterID,
		"name":          s.Name,
		"autoGenerated": false,
		"archive":       s.Archived,
		"issues":        []any{},
		"teamEmails":    []any{},
		"teamIds":       []any{},
		"integrations":  []any{},
		"teams":         append([]string{}, s.Teams...),
		"org":           spiketest.OrgID,
		"createdAt":     s.CreatedAt,
		"updatedAt":     s.UpdatedAt,
	}
	if s.Description != nil {
		document["desc"] = *s.Description
	}
	if saved {
		document["status"] = "OK"
		document["__v"] = 0
	}
	return document
}

// ---------------------------------------------------------------------------
// Out-of-band changes: what people and other Spike features do to services
// behind Terraform's back.

// insert stores a service as if it had been created in the dashboard. A zero
// CounterID is numbered like a create would number it.
func (f *fakeServices) insert(service fakeService) string {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	if service.ID == "" {
		service.ID = f.server.NewID()
	}
	if service.CounterID == 0 {
		service.CounterID = f.nextCounterID(service.Teams[0])
	}
	if service.CreatedAt == "" {
		service.CreatedAt = timestamp()
		service.UpdatedAt = service.CreatedAt
	}
	f.services = append(f.services, &service)
	return service.ID
}

// archiveOutOfBand archives a service, as the dashboard does.
func (f *fakeServices) archiveOutOfBand(serviceID string) {
	f.mutate(serviceID, func(service *fakeService) { service.Archived = true })
}

// forget removes a service entirely, so reads answer "No such service found".
func (f *fakeServices) forget(serviceID string) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.services = slices.DeleteFunc(f.services, func(service *fakeService) bool { return service.ID == serviceID })
}

// moveToTeam does what migrate-to-team does: replace the service's teams and
// keep its counterId.
func (f *fakeServices) moveToTeam(serviceID, teamID string) {
	f.mutate(serviceID, func(service *fakeService) { service.Teams = []string{teamID} })
}

// addTeam does what an update with `addTeams` does.
func (f *fakeServices) addTeam(serviceID, teamID string) {
	f.mutate(serviceID, func(service *fakeService) { service.Teams = append(service.Teams, teamID) })
}

// setTeams does what an update with a body `teams` does: replace the service's
// teams with the given ids, which can include a team from another organisation.
func (f *fakeServices) setTeams(serviceID string, teamIDs ...string) {
	f.mutate(serviceID, func(service *fakeService) { service.Teams = append([]string{}, teamIDs...) })
}

// failNextCreate makes the next create go wrong in the given way.
func (f *fakeServices) failNextCreate(failure createFailure) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.nextCreateFailure = failure
}

// servicesNamed returns the ids of the stored services with this name.
func (f *fakeServices) servicesNamed(name string) []string {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	var serviceIDs []string
	for _, service := range f.services {
		if service.Name == name {
			serviceIDs = append(serviceIDs, service.ID)
		}
	}
	return serviceIDs
}

// deleteTeamWithDependents does what deleting a team in the dashboard does:
// archive the services the team owned alone, detach the team from every
// service, then delete it.
func (f *fakeServices) deleteTeamWithDependents(teamID string) {
	f.mutex.Lock()
	for _, service := range f.services {
		if len(service.Teams) == 1 && service.Teams[0] == teamID {
			service.Archived = true
		}
		service.Teams = slices.DeleteFunc(service.Teams, func(id string) bool { return id == teamID })
	}
	f.mutex.Unlock()
	f.server.DeleteTeam(teamID)
}

// forceNextCounterID makes the next create reuse a counterId, as two racing
// creates would.
func (f *fakeServices) forceNextCounterID(counterID int64) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.forcedCounterID = counterID
}

func (f *fakeServices) mutate(serviceID string, change func(*fakeService)) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	service := f.byID(serviceID)
	if service == nil {
		panic("fake: no service " + serviceID)
	}
	change(service)
}

// get returns a copy of a stored service.
func (f *fakeServices) get(serviceID string) (fakeService, bool) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	service := f.byID(serviceID)
	if service == nil {
		return fakeService{}, false
	}
	return *service, true
}

// ---------------------------------------------------------------------------
// Checks

// counterAddressedWrite is the only shape an update or archive path may have:
// a canonical positive decimal counterId, never an _id.
var counterAddressedWrite = regexp.MustCompile(`^/services/[1-9][0-9]*/(update|archive)$`)

// checkDestroyed is the CheckDestroy for fake tests. Every service the
// provider created, and every service the final state manages, must be
// archived, and every request must have respected the API's quirks. Data
// sources in the state only read services, so they are skipped.
func (f *fakeServices) checkDestroyed(state *terraform.State) error {
	var trackedIDs []string
	if state != nil && state.RootModule() != nil {
		for address, resourceState := range state.RootModule().Resources {
			isManaged := !strings.HasPrefix(address, "data.")
			if isManaged && resourceState.Type == "spike_service" && resourceState.Primary != nil {
				trackedIDs = append(trackedIDs, resourceState.Primary.ID)
			}
		}
	}

	f.mutex.Lock()
	for _, service := range f.services {
		if service.CreatedThroughAPI && !service.Archived {
			trackedIDs = append(trackedIDs, service.ID)
		}
	}
	f.mutex.Unlock()

	for _, serviceID := range trackedIDs {
		if service, found := f.get(serviceID); found && !service.Archived {
			return fmt.Errorf("service %s (%q) is still live after destroy", serviceID, service.Name)
		}
	}
	return f.checkRequestsRespectQuirks()
}

// checkRequestsRespectQuirks inspects every request the provider sent to
// /services: never another organisation's team in x-team-id, writes only by
// canonical counterId, single-service reads always with perPage=1, and nothing
// but name and desc in a write body.
func (f *fakeServices) checkRequestsRespectQuirks() error {
	for _, request := range f.server.Requests() {
		if !strings.HasPrefix(request.Path, "/services") {
			continue
		}
		if request.TeamID == spiketest.ForeignTeamID {
			return fmt.Errorf("%s %s sent another organisation's team in x-team-id", request.Method, request.Path)
		}
		switch request.Method {
		case http.MethodPut, http.MethodDelete:
			if !counterAddressedWrite.MatchString(request.Path) {
				return fmt.Errorf("%s %s does not address the service by a canonical counterId", request.Method, request.Path)
			}
		case http.MethodGet:
			if request.Path != "/services" && request.RawQuery != "perPage=1" {
				return fmt.Errorf("GET %s?%s: single-service reads must send exactly perPage=1", request.Path, request.RawQuery)
			}
		}
		if request.Method == http.MethodPost || request.Method == http.MethodPut {
			var body map[string]any
			if err := json.Unmarshal(request.Body, &body); err != nil {
				return fmt.Errorf("%s %s: body is not JSON: %w", request.Method, request.Path, err)
			}
			if len(body) != 2 || body["name"] == nil || body["desc"] == nil {
				return fmt.Errorf("%s %s: body must be exactly {name, desc}, got %s", request.Method, request.Path, request.Body)
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// JavaScript and Mongoose parsing, reproduced

// hexObjectID is the 24-hex-character form of an ObjectId, in either case.
var hexObjectID = regexp.MustCompile(`^[0-9a-fA-F]{24}$`)

// looksLikeObjectID is mongoose.Types.ObjectId.isValid in mongoose 7: 24 hex
// characters, or any 12-character string.
func looksLikeObjectID(text string) bool {
	return len(text) == 12 || hexObjectID.MatchString(text)
}

// parseIntLikeJavaScript is parseInt(text, 10): leading whitespace, an
// optional sign, then as many digits as there are ("6af1…" is 6). The archive
// route uses exactly this; the read route's radixless parseInt is approximated
// by it (see read).
func parseIntLikeJavaScript(text string) (int64, bool) {
	trimmed := strings.TrimLeft(text, " \t\n\r")
	sign := int64(1)
	if strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "+") {
		if trimmed[0] == '-' {
			sign = -1
		}
		trimmed = trimmed[1:]
	}
	digits := 0
	for digits < len(trimmed) && trimmed[digits] >= '0' && trimmed[digits] <= '9' {
		digits++
	}
	if digits == 0 {
		return 0, false
	}
	value, err := strconv.ParseInt(trimmed[:digits], 10, 64)
	if err != nil {
		return math.MaxInt64, true
	}
	return sign * value, true
}

// castToNumberLikeMongoose is Mongoose's Number cast of a path parameter:
// surrounding whitespace is ignored and "1e1" is 10.
func castToNumberLikeMongoose(text string) (float64, bool) {
	value, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	return value, err == nil
}

// ---------------------------------------------------------------------------
// Small helpers

func timestamp() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

func stringsOf(values []any) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		if text, ok := value.(string); ok {
			result = append(result, text)
		}
	}
	return result
}

func positiveIntOr(text string, fallback int) int {
	value, err := strconv.Atoi(text)
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

func nonNilDocuments(documents []map[string]any) []map[string]any {
	if documents == nil {
		return []map[string]any{}
	}
	return documents
}
