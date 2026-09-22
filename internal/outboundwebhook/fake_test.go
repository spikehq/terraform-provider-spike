package outboundwebhook

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// fakeWebhookAPI adds the outbound webhook routes to a spiketest.Server. It
// reproduces Spike's outbound webhook endpoints as this provider relies on
// them, including every quirk the provider routes around:
//
//   - create accepts the body's fields, persists the webhook before it looks
//     the team up, and is the only route behind the plan's feature gate
//     (403 + FeatureFlag body);
//   - get by id only finds a webhook through a team in its teams, skips
//     archived ones, and returns a server error when x-team-id does not
//     resolve to a team;
//   - the by-id read is a hydrated document (defaults applied, empty objects
//     minimised away) while the list omits both;
//   - update merges only the keys present, reads desc then description, ignores
//     teams and type, answers {done:true}, and reports a missing webhook as a
//     server error;
//   - archive succeeds even on an already-archived webhook, answers 404 for a
//     missing id, and can fail after the archive was saved.
type fakeWebhookAPI struct {
	server *spiketest.Server

	mutex     sync.Mutex
	documents map[string]map[string]any // stored webhook documents by _id
	ticks     int                       // advances createdAt/updatedAt so ordering is deterministic

	// The organisation's standing behind create's feature gate.
	planIncludesWebhooks bool
	organisationBlocked  bool

	pendingFailures map[injectedFailure]bool
}

// injectedFailure is a one-shot failure the next matching request suffers.
// Each is a real failure mode the provider must survive.
type injectedFailure string

const (
	// createFailsAfterSave: the request throws after the webhook was saved.
	createFailsAfterSave injectedFailure = "create fails after save"
	// updateFindsNothing: the webhook disappears between refresh and update.
	updateFindsNothing injectedFailure = "update finds nothing"
	// archiveFailsAfterSave: the request throws after the archive was saved.
	archiveFailsAfterSave injectedFailure = "archive fails after save"
	// archiveFailsBeforeSave: the database write itself fails.
	archiveFailsBeforeSave injectedFailure = "archive fails before save"
)

// schemaFields are the fields the outbound webhook model stores. Any other key
// of the body is dropped rather than saved.
var schemaFields = map[string]bool{
	"_id": true, "name": true, "desc": true, "url": true, "metadata": true, "type": true, "slug": true,
	"method": true, "kb": true, "successCount": true, "failCount": true, "archive": true, "teams": true,
	"org": true, "createdBy": true,
}

// schemaDefaults are the model's defaults. A new document gets them on
// construction; a hydrated document read back fills them where a legacy
// document never stored them.
var schemaDefaults = map[string]any{
	"type": "json", "slug": "outbound-webhook", "method": "get", "successCount": 0, "failCount": 0, "archive": false,
}

const upgradeMessage = "Upgrade to Business or higher plans to automate using outbound webhook"

var mongoObjectID = regexp.MustCompile(`^[0-9a-fA-F]{24}$`)

func newFakeWebhookAPI(t *testing.T) *fakeWebhookAPI {
	t.Helper()
	fake := &fakeWebhookAPI{
		server:               spiketest.New(t),
		documents:            map[string]map[string]any{},
		planIncludesWebhooks: true,
		pendingFailures:      map[injectedFailure]bool{},
	}
	fake.server.Handle("POST /automation/webhooks/create", fake.create)
	fake.server.Handle("GET /automation/webhooks", fake.list)
	fake.server.Handle("GET /automation/webhooks/{id}", fake.get)
	fake.server.Handle("PUT /automation/webhooks/{id}/update", fake.update)
	fake.server.Handle("DELETE /automation/webhooks/{id}/archive", fake.archive)

	// A failure that was injected but never triggered means the test did not
	// exercise the path it claims to.
	t.Cleanup(func() {
		fake.mutex.Lock()
		defer fake.mutex.Unlock()
		for failure := range fake.pendingFailures {
			t.Errorf("injected failure %q was never triggered", failure)
		}
	})
	return fake
}

// POST /automation/webhooks/create.
func (fake *fakeWebhookAPI) create(w http.ResponseWriter, r *http.Request) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()

	if gate, allowed := fake.featureGate(); !allowed {
		spiketest.WriteJSON(w, http.StatusForbidden, gate)
		return
	}

	var body map[string]any
	if err := spiketest.DecodeBody(r, &body); err != nil {
		spiketest.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Every stored field present in the body is assigned, including ones a
	// client should never set.
	document := copyJSON(schemaDefaults)
	for key, value := range body {
		if schemaFields[key] {
			document[key] = value
		}
	}
	if _, clientChoseID := document["_id"]; !clientChoseID {
		document["_id"] = fake.server.NewID()
	}
	document["org"] = spiketest.OrgID
	if slug, ok := body["slug"].(string); !ok || slug == "" {
		document["slug"] = "outbound-webhook"
	}
	document["createdBy"] = nil // API keys have no current user
	if document["desc"] == nil && body["description"] != nil {
		document["desc"] = body["description"]
	}

	// teams comes straight from the body; a malformed id fails the cast before
	// anything is saved.
	teamIDs, castProblem := castObjectIDs(body["teams"])
	if castProblem != "" {
		spiketest.WriteError(w, http.StatusInternalServerError,
			"OutboundIntegration validation failed: teams: Cast to [ObjectId] failed for value "+castProblem)
		return
	}
	document["teams"] = teamIDs

	now := fake.tick()
	document["createdAt"], document["updatedAt"], document["__v"] = now, now, 0
	webhookID := fmt.Sprint(document["_id"])
	fake.documents[webhookID] = document // the webhook is saved here

	if fake.takeFailure(createFailsAfterSave) {
		spiketest.WriteError(w, http.StatusInternalServerError, "Activity could not be registered")
		return
	}

	// The team is looked up after the save. With no teams key some team is
	// found: 200 with an invisible webhook. With [] or unknown ids none is
	// found: an error after the save.
	if _, sentTeams := body["teams"]; sentTeams && !fake.anyTeamExists(teamIDs) {
		spiketest.WriteError(w, http.StatusInternalServerError, "Cannot read properties of null (reading '_id')")
		return
	}

	spiketest.WriteJSON(w, http.StatusOK, hydrated(document))
}

// GET /automation/webhooks/:id.
func (fake *fakeWebhookAPI) get(w http.ResponseWriter, r *http.Request) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()

	// This route needs a resolvable team: it fails when x-team-id does not
	// resolve to one.
	teamID := spiketest.TeamHeader(r)
	if !fake.server.HasTeam(teamID) {
		spiketest.WriteError(w, http.StatusInternalServerError, "Cannot read properties of undefined (reading '_id')")
		return
	}
	webhookID := r.PathValue("id")
	if !mongoObjectID.MatchString(webhookID) {
		spiketest.WriteError(w, http.StatusInternalServerError, castErrorMessage(webhookID))
		return
	}

	document := fake.documents[webhookID]
	if document == nil || document["archive"] == true || !belongsToTeam(document, teamID) {
		spiketest.WriteRender404(w)
		return
	}

	webhook := hydrated(document)
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{
		"outboundIntegration": webhook,
		"headers":             headerPairsForPost(webhook),
		"featureFlag":         map[string]any{"enabled": fake.planIncludesWebhooks && !fake.organisationBlocked},
		"isPinned":            false,
	})
}

// GET /automation/webhooks.
func (fake *fakeWebhookAPI) list(w http.ResponseWriter, r *http.Request) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()

	teamID := spiketest.TeamHeader(r)
	if !fake.server.HasTeam(teamID) {
		spiketest.WriteJSON(w, http.StatusBadRequest,
			map[string]any{"message": "This request requires a team. Pass a valid x-team-id header."})
		return
	}

	var webhooks []map[string]any
	for _, document := range fake.documents {
		if document["archive"] == true || !belongsToTeam(document, teamID) {
			continue
		}
		// The list omits defaults and minimize, and returns full team documents.
		webhook := copyJSON(document)
		webhook["teams"] = fake.populatedTeams(document)
		webhook["isPinned"] = false
		webhooks = append(webhooks, webhook)
	}
	sort.Slice(webhooks, func(i, j int) bool {
		return fmt.Sprint(webhooks[i]["updatedAt"]) > fmt.Sprint(webhooks[j]["updatedAt"])
	})

	spiketest.WriteJSON(w, http.StatusOK, map[string]any{
		"outboundWebhook": webhooks,
		"featureFlag":     map[string]any{"enabled": fake.planIncludesWebhooks && !fake.organisationBlocked},
	})
}

// PUT /automation/webhooks/:id/update.
func (fake *fakeWebhookAPI) update(w http.ResponseWriter, r *http.Request) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()

	webhookID := r.PathValue("id")
	if !mongoObjectID.MatchString(webhookID) {
		spiketest.WriteError(w, http.StatusInternalServerError, castErrorMessage(webhookID))
		return
	}
	var body map[string]any
	if err := spiketest.DecodeBody(r, &body); err != nil {
		spiketest.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	// The lookup is by id, regardless of organisation or archive state.
	document := fake.documents[webhookID]
	if fake.takeFailure(updateFindsNothing) {
		document = nil
	}
	if document == nil {
		spiketest.WriteError(w, http.StatusInternalServerError, "Integration not found")
		return
	}

	// Each key is applied only when present; a JSON null is present, so it is
	// applied. teams and type are ignored.
	for _, key := range []string{"name", "url", "method", "metadata"} {
		if value, present := body[key]; present {
			document[key] = value
		}
	}
	// desc falls back to description when desc is absent.
	description, present := body["desc"]
	if !present || description == nil {
		description, present = body["description"]
	}
	if present {
		document["desc"] = description
	}
	document["updatedAt"] = fake.tick()

	spiketest.WriteJSON(w, http.StatusOK, map[string]any{"done": true})
}

// DELETE /automation/webhooks/:id/archive.
func (fake *fakeWebhookAPI) archive(w http.ResponseWriter, r *http.Request) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()

	webhookID := r.PathValue("id")
	if !mongoObjectID.MatchString(webhookID) {
		spiketest.WriteError(w, http.StatusInternalServerError, castErrorMessage(webhookID))
		return
	}

	// The lookup is by id regardless of archive state, so archiving twice
	// succeeds.
	document := fake.documents[webhookID]
	if document == nil {
		spiketest.WriteRender404(w)
		return
	}
	if fake.takeFailure(archiveFailsBeforeSave) {
		spiketest.WriteError(w, http.StatusInternalServerError, "connection to the database was lost")
		return
	}

	document["archive"] = true
	document["updatedAt"] = fake.tick()

	// The webhook's first team is looked up after the save.
	if fake.takeFailure(archiveFailsAfterSave) || !fake.firstTeamExists(document) {
		spiketest.WriteError(w, http.StatusInternalServerError, "Cannot read properties of null (reading '_id')")
		return
	}
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{"archive": true})
}

// featureGate reproduces the create route's plan feature gate, returning the
// 403 body when access is denied.
func (fake *fakeWebhookAPI) featureGate() (map[string]any, bool) {
	if fake.organisationBlocked {
		// A blocked organisation nests the blocked-org flag under another
		// orgFeatureFlag, with the plan's generic upgrade message on top.
		return map[string]any{
			"enabled": false,
			"orgFeatureFlag": map[string]any{
				"enabled":        false,
				"orgFeatureFlag": map[string]any{"enabled": false, "getAccessMessage": "Org is blocked or inactive"},
			},
			"getAccessMessage": upgradeMessage,
		}, false
	}
	if !fake.planIncludesWebhooks {
		// The starter plan's copy of the feature.
		return map[string]any{
			"enabled": false,
			"orgFeatureFlag": map[string]any{
				"name": "Outbound webhooks", "enabled": false, "limits": false, "getAccessMessage": upgradeMessage,
			},
			"getAccessMessage": upgradeMessage,
		}, false
	}
	return nil, true
}

// hydrated is how a stored document serialises on the way out: defaults fill
// fields a legacy document never stored, and empty objects such as an emptied
// metadata:{headers:{}} are dropped.
func hydrated(document map[string]any) map[string]any {
	webhook := copyJSON(document)
	for key, value := range schemaDefaults {
		if _, stored := webhook[key]; !stored {
			webhook[key] = value
		}
	}
	minimize(webhook)
	return webhook
}

// minimize removes empty objects, depth first, matching Spike's serialisation.
func minimize(object map[string]any) {
	for key, value := range object {
		nested, isObject := value.(map[string]any)
		if !isObject {
			continue
		}
		minimize(nested)
		if len(nested) == 0 {
			delete(object, key)
		}
	}
}

// headerPairsForPost is the top-level headers array, filled only for POST
// webhooks. The provider must not rely on it.
func headerPairsForPost(webhook map[string]any) [][]any {
	pairs := [][]any{}
	method, _ := webhook["method"].(string)
	metadata, _ := webhook["metadata"].(map[string]any)
	headers, _ := metadata["headers"].(map[string]any)
	if !strings.EqualFold(method, "post") {
		return pairs
	}
	for name, value := range headers {
		pairs = append(pairs, []any{name, value})
	}
	return pairs
}

func (fake *fakeWebhookAPI) populatedTeams(document map[string]any) []spiketest.Team {
	populated := []spiketest.Team{}
	for _, team := range fake.server.Teams() {
		if belongsToTeam(document, team.ID) {
			populated = append(populated, team)
		}
	}
	return populated
}

func (fake *fakeWebhookAPI) anyTeamExists(teamIDs []any) bool {
	for _, teamID := range teamIDs {
		if fake.server.HasTeam(fmt.Sprint(teamID)) {
			return true
		}
	}
	return false
}

// firstTeamExists mirrors the archive route's team lookup: with no teams, some
// team is matched.
func (fake *fakeWebhookAPI) firstTeamExists(document map[string]any) bool {
	teamIDs, _ := document["teams"].([]any)
	if len(teamIDs) == 0 {
		return true
	}
	return fake.server.HasTeam(fmt.Sprint(teamIDs[0]))
}

func belongsToTeam(document map[string]any, teamID string) bool {
	teamIDs, _ := document["teams"].([]any)
	for _, member := range teamIDs {
		if member == teamID {
			return true
		}
	}
	return false
}

// castObjectIDs casts a teams value the way Spike casts a list of object ids:
// lowercase hex strings, or a description of the value that failed.
func castObjectIDs(value any) ([]any, string) {
	if value == nil {
		return []any{}, ""
	}
	elements, isArray := value.([]any)
	if !isArray {
		elements = []any{value}
	}
	teamIDs := make([]any, 0, len(elements))
	for _, element := range elements {
		text, isText := element.(string)
		if !isText || !mongoObjectID.MatchString(text) {
			return nil, fmt.Sprintf("%v", element)
		}
		teamIDs = append(teamIDs, strings.ToLower(text))
	}
	return teamIDs, ""
}

func castErrorMessage(value string) string {
	return fmt.Sprintf(`Cast to ObjectId failed for value "%s" (type string) at path "_id" for model "OutboundIntegration"`, value)
}

func (fake *fakeWebhookAPI) tick() string {
	fake.ticks++
	base := time.Date(2026, time.September, 18, 9, 0, 0, 0, time.UTC)
	return base.Add(time.Duration(fake.ticks) * time.Second).Format("2006-01-02T15:04:05.000Z")
}

func (fake *fakeWebhookAPI) takeFailure(failure injectedFailure) bool {
	pending := fake.pendingFailures[failure]
	delete(fake.pendingFailures, failure)
	return pending
}

// Test controls. Each takes the lock: the provider's requests are served on
// other goroutines.

// failNext makes the next request of the matching kind fail.
func (fake *fakeWebhookAPI) failNext(failure injectedFailure) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.pendingFailures[failure] = true
}

// moveToStarterPlan removes outbound webhooks from the organisation's plan.
func (fake *fakeWebhookAPI) moveToStarterPlan() {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.planIncludesWebhooks = false
}

// blockOrganisation marks the organisation blocked, as billing does.
func (fake *fakeWebhookAPI) blockOrganisation() {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.organisationBlocked = true
}

// seed stores a document exactly as given, like a webhook created by an older
// dashboard or another API client, and returns its id.
func (fake *fakeWebhookAPI) seed(document map[string]any) string {
	webhookID := fake.server.NewID()
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	stored := copyJSON(document)
	stored["_id"] = webhookID
	stored["org"] = spiketest.OrgID
	if _, hasCreatedAt := stored["createdAt"]; !hasCreatedAt {
		now := fake.tick()
		stored["createdAt"], stored["updatedAt"] = now, now
	}
	fake.documents[webhookID] = stored
	return webhookID
}

// archiveInDashboard archives a webhook outside Terraform.
func (fake *fakeWebhookAPI) archiveInDashboard(webhookID string) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	if document := fake.documents[webhookID]; document != nil {
		document["archive"] = true
	}
}

// deleteTeamInDashboard reproduces how deleting a team affects webhooks:
// archive the ones the team owned alone, detach it from the rest, then remove
// the team.
func (fake *fakeWebhookAPI) deleteTeamInDashboard(teamID string) {
	fake.mutex.Lock()
	for _, document := range fake.documents {
		teamIDs, _ := document["teams"].([]any)
		if len(teamIDs) == 1 && teamIDs[0] == teamID {
			document["archive"] = true
		}
		remaining := []any{}
		for _, member := range teamIDs {
			if member != teamID {
				remaining = append(remaining, member)
			}
		}
		document["teams"] = remaining
	}
	fake.mutex.Unlock()
	fake.server.DeleteTeam(teamID)
}

// The organisation anotherOrganisationURL answers as.
const (
	otherOrganisationID     = "64c000000000000000000001"
	otherOrganisationName   = "Globex"
	otherOrganisationTeamID = "64c000000000000000000011"
)

// anotherOrganisationURL returns a base URL at which the fake answers as if
// the API key belonged to another organisation, Globex, with one team of its
// own: /orgs/info and /teams describe Globex, and every other request reaches
// the fake unchanged. It reproduces a provider whose API key was swapped for
// another organisation's while the state still holds Acme's webhooks.
func (fake *fakeWebhookAPI) anotherOrganisationURL(t *testing.T) string {
	t.Helper()
	fakeURL, err := url.Parse(fake.server.URL)
	if err != nil {
		t.Fatalf("parsing the fake's URL: %v", err)
	}
	passThrough := httputil.NewSingleHostReverseProxy(fakeURL)

	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orgs/info":
			spiketest.WriteJSON(w, http.StatusOK, map[string]any{
				"_id": otherOrganisationID, "name": otherOrganisationName, "status": "active", "plan": "business",
			})
		case "/teams":
			spiketest.WriteJSON(w, http.StatusOK, map[string]any{"teams": []spiketest.Team{{
				ID: otherOrganisationTeamID, Name: "Operations", UID: "ops", Org: otherOrganisationID, DefaultTeam: true,
			}}})
		default:
			passThrough.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(front.Close)
	return front.URL
}

// webhookRequestCount is how many requests for outbound webhooks the fake has
// received, whatever their method.
func (fake *fakeWebhookAPI) webhookRequestCount() int {
	count := 0
	for _, request := range fake.server.Requests() {
		if strings.HasPrefix(request.Path, webhooksPath) {
			count++
		}
	}
	return count
}

// stored returns a copy of the document as Spike holds it.
func (fake *fakeWebhookAPI) stored(t *testing.T, webhookID string) map[string]any {
	t.Helper()
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	document := fake.documents[webhookID]
	if document == nil {
		t.Fatalf("the fake has no webhook %s", webhookID)
	}
	return copyJSON(document)
}

// webhookIDs returns every stored webhook id, archived or not, oldest first.
func (fake *fakeWebhookAPI) webhookIDs() []string {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	ids := make([]string, 0, len(fake.documents))
	for webhookID := range fake.documents {
		ids = append(ids, webhookID)
	}
	sort.Strings(ids)
	return ids
}

// checkEveryWebhookArchived is a CheckDestroy: Spike never hard-deletes, so a
// destroyed webhook must still exist, archived.
func (fake *fakeWebhookAPI) checkEveryWebhookArchived(state *terraform.State) error {
	return fake.checkEveryWebhookArchivedExcept()(state)
}

// checkEveryWebhookArchivedExcept is checkEveryWebhookArchived for tests that
// seeded webhooks Terraform never managed.
func (fake *fakeWebhookAPI) checkEveryWebhookArchivedExcept(unmanagedIDs ...string) func(*terraform.State) error {
	return func(*terraform.State) error {
		fake.mutex.Lock()
		defer fake.mutex.Unlock()
		for webhookID, document := range fake.documents {
			if slices.Contains(unmanagedIDs, webhookID) {
				continue
			}
			if document["archive"] != true {
				return fmt.Errorf("webhook %s (%v) is still active after destroy", webhookID, document["name"])
			}
		}
		return nil
	}
}

// copyJSON deep-copies a JSON-shaped value through encoding/json.
func copyJSON(value map[string]any) map[string]any {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	var copied map[string]any
	if err := json.Unmarshal(encoded, &copied); err != nil {
		panic(err)
	}
	return copied
}
