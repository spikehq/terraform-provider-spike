package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// Records the fake seeds besides the core server's org, teams and users. The
// service and escalation-policy routes belong to other packages; this fake
// only needs records for integrations to point at.
const (
	checkoutServiceID = "66c000000000000000000001"
	billingServiceID  = "66c000000000000000000002"
	// foreignServiceID belongs to another organisation. Create and update
	// refuse a service that is not this organisation's, so it is rejected
	// with a 400.
	foreignServiceID = "66c0000000000000000000ff"

	primaryPolicyID   = "66e000000000000000000001"
	secondaryPolicyID = "66e000000000000000000002"
)

// fakeCatalog mirrors the integration type catalog, with the quirk that
// matters: key "influx" carries the slug "influxdata". GET
// /integrations/available serves it without "all".
var fakeCatalog = map[string]map[string]any{
	"webhook": {"name": "Webhook", "slug": "webhook", "image": "webhook",
		"kb":   "https://docs.spike.sh/integrations-guideline/integrating-with-webhooks",
		"desc": "Use our webhook and create an incident from your code."},
	"email": {"name": "Email", "slug": "email", "image": "email",
		"kb": "https://docs.spike.sh/integrations-guideline/integrate-spike-with-email"},
	"datadog": {"name": "Datadog", "slug": "datadog", "image": "datadog",
		"kb": "https://docs.spike.sh/integrations-guideline/integrate-spike-with-datadog", "desc": "Error Monitoring"},
	"gcp": {"name": "Google Cloud", "slug": "gcp", "image": "google-cloud",
		"kb": "https://docs.spike.sh/integrations-guideline/integrate-google-cloud-with-spike"},
	"influx": {"name": "InfluxData", "slug": "influxdata", "image": "influxdata",
		"kb": "https://docs.spike.sh/integrations-guideline/integrate-spike-with-influxdata"},
	"uptime-robot": {"name": "Uptime Robot", "slug": "uptime-robot", "image": "uptime-robot",
		"kb": "https://docs.spike.sh/integrations-guideline/integrate-spike-with-uptime-robot"},
}

// fakeIntegration is a stored integration document. A nil pointer or slice
// is a key the document does not have, as in integrations created before the
// field existed.
type fakeIntegration struct {
	ID, Token, Slug, TypeName  string
	CustomName, Description    *string
	Teams                      []string
	Service, Escalation        *string
	AckTimeout                 *float64
	RepeatEscalation           *bool
	DisableIncidentSuppression *bool
	Disabled                   *bool
	TimerResolve               map[string]any
	EmailHooks                 bool
	Archived                   bool
}

// fakeLinkedRecord is a service or escalation policy an integration points at.
type fakeLinkedRecord struct {
	Name     string
	Archived bool
	Foreign  bool
}

// fakeSpike is the in-memory Spike API for this package: spiketest's core
// server plus the integration routes, reproducing the API behaviour the
// provider relies on.
type fakeSpike struct {
	*spiketest.Server

	mutex        sync.Mutex
	integrations []*fakeIntegration // in creation order
	services     map[string]*fakeLinkedRecord
	escalations  map[string]*fakeLinkedRecord
	tokensIssued int

	// Failure switches. Each is consumed by the next request of its kind.
	//
	// failNextCreateAfterSaving: create saves, then the awaited org update
	// throws.
	failNextCreateAfterSaving bool
	// failNextUpdateAfterSaving: update saves, then the awaited activity log
	// throws.
	failNextUpdateAfterSaving bool
	// failNextUpdateBeforeSaving: update fails before saving (a cast error).
	failNextUpdateBeforeSaving bool
	// failNextArchiveBeforeSaving: archive fails before saving.
	failNextArchiveBeforeSaving bool
	// hangUpOnNextArchive: archive closes the connection before saving,
	// without answering, as a reset proxy or a crashed api worker would.
	hangUpOnNextArchive bool
	// archiveBeforeNextUpdate: someone archives the integration in the
	// dashboard between Terraform's refresh and its update.
	archiveBeforeNextUpdate bool
	// concurrentToggleOnNext: someone else toggles the integration at the same
	// moment, so the next toggle has no net effect.
	concurrentToggleOnNext bool

	// listPageCap caps perPage on the list route. The real route has no cap;
	// tests lower it to make the provider page through results.
	listPageCap int
}

// newFakeSpike starts the fake with two services and two escalation policies.
func newFakeSpike(t *testing.T) *fakeSpike {
	t.Helper()
	fake := &fakeSpike{
		Server: spiketest.New(t),
		services: map[string]*fakeLinkedRecord{
			checkoutServiceID: {Name: "Checkout"},
			billingServiceID:  {Name: "Billing"},
			foreignServiceID:  {Name: "Another org's service", Foreign: true},
		},
		escalations: map[string]*fakeLinkedRecord{
			primaryPolicyID:   {Name: "Primary on-call"},
			secondaryPolicyID: {Name: "Secondary on-call"},
		},
	}

	fake.Handle("GET /integrations/available", fake.serveCatalog)
	fake.Handle("GET /integrations", fake.serveList)
	fake.Handle("GET /integrations/{token}", fake.serveOne)
	fake.Handle("POST /integrations/create", fake.serveCreate)
	fake.Handle("PUT /integrations/{token}/update", fake.serveUpdate)
	fake.Handle("PUT /integrations/disable", fake.serveDisableToggle)
	fake.Handle("DELETE /integrations/{token}/archive", fake.serveArchive)
	return fake
}

var mongoObjectIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{24}$`)

func (fake *fakeSpike) serveCatalog(w http.ResponseWriter, _ *http.Request) {
	spiketest.WriteJSON(w, http.StatusOK, fakeCatalog)
}

// serveCreate reproduces POST /integrations/create.
func (fake *fakeSpike) serveCreate(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := spiketest.DecodeBody(r, &body); err != nil {
		spiketest.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	fake.mutex.Lock()
	defer fake.mutex.Unlock()

	slug, _ := body["slug"].(string)
	if slug == "" {
		spiketest.WriteError(w, http.StatusBadRequest, "Invalid or unsupported integration type")
		return
	}
	if status, message := fake.validate(body, true); status != 0 {
		spiketest.WriteError(w, status, message)
		return
	}
	// An empty escalation is not treated as unset; it is rejected as an invalid id.
	if escalation, present := body["escalation"]; present && escalation == "" {
		spiketest.WriteError(w, http.StatusInternalServerError,
			`Integration validation failed: escalation: Cast to ObjectId failed for value "" at path "escalation"`)
		return
	}

	fake.tokensIssued++
	integration := &fakeIntegration{
		ID:       fake.NewID(),
		Token:    fmt.Sprintf("70%018d", fake.tokensIssued),
		Slug:     slug,
		TypeName: fakeCatalog[slug]["name"].(string),
		// Never read from the body: create ignores both.
		DisableIncidentSuppression: pointerTo(false),
		Disabled:                   pointerTo(false),
		RepeatEscalation:           pointerTo(isTruthy(body["repeatEscalation"])),
		TimerResolve:               map[string]any{"enabled": false},
		Teams:                      teamList(body["teams"]),
		EmailHooks:                 slug == "email",
	}
	if name, isString := body["customName"].(string); isString {
		integration.CustomName = &name
	}
	if description, isString := body["desc"].(string); isString {
		integration.Description = &description
	}
	if isTruthy(body["ackTimeout"]) {
		minutes := body["ackTimeout"].(float64)
		integration.AckTimeout = &minutes
	}
	if service, isString := body["service"].(string); isString {
		integration.Service = &service
	}
	if escalation, isString := body["escalation"].(string); isString {
		integration.Escalation = &escalation
	}
	if timerResolve, isObject := body["timerResolve"].(map[string]any); isObject {
		integration.TimerResolve = timerResolve
	}
	fake.integrations = append(fake.integrations, integration)

	if fake.failNextCreateAfterSaving {
		fake.failNextCreateAfterSaving = false
		spiketest.WriteError(w, http.StatusInternalServerError, "Org validation failed")
		return
	}
	spiketest.WriteJSON(w, http.StatusOK, integration.document(fake, false))
}

// serveOne reproduces GET /integrations/:token: an _id or a token, archived
// integrations hidden, references populated, a webhookUrl on the production
// host whatever the environment.
func (fake *fakeSpike) serveOne(w http.ResponseWriter, r *http.Request) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()

	integration := fake.findActive(r.PathValue("token"))
	if integration == nil {
		spiketest.WriteError(w, http.StatusNotFound, "Integration not found")
		return
	}
	document := integration.document(fake, true)
	document["isPinned"] = false
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{
		"integration":        document,
		"kb":                 fakeCatalog[integration.Slug],
		"badgeURL":           "https://badges.spike.sh",
		"totalIncidents":     0,
		"totalOpenIncidents": 0,
	})
}

// serveUpdate reproduces PUT /integrations/:token/update: a partial merge
// with per-key presence rules.
func (fake *fakeSpike) serveUpdate(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := spiketest.DecodeBody(r, &body); err != nil {
		spiketest.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	fake.mutex.Lock()
	defer fake.mutex.Unlock()

	if fake.archiveBeforeNextUpdate {
		fake.archiveBeforeNextUpdate = false
		fake.findActive(r.PathValue("token")).Archived = true
	}
	integration := fake.findActive(r.PathValue("token"))
	if integration == nil {
		spiketest.WriteError(w, http.StatusNotFound, "No such integration found")
		return
	}
	if service, present := body["service"]; present && !isTruthy(service) {
		spiketest.WriteError(w, http.StatusBadRequest,
			"Service cannot be removed from an integration. Attach a different service instead.")
		return
	}
	// Every reference present in the body is validated, changed or not.
	if status, message := fake.validate(body, false); status != 0 {
		spiketest.WriteError(w, status, message)
		return
	}
	if fake.failNextUpdateBeforeSaving {
		fake.failNextUpdateBeforeSaving = false
		spiketest.WriteError(w, http.StatusInternalServerError, "Cast to Number failed")
		return
	}

	// Truthiness guards: these can be set but never cleared.
	if name, isString := body["customName"].(string); isString && name != "" {
		integration.CustomName = &name
	}
	if slug, isString := body["slug"].(string); isString && slug != "" && slug != integration.Slug {
		integration.Slug = slug
		integration.TypeName = fakeCatalog[slug]["name"].(string)
		integration.EmailHooks = slug == "email"
	}
	if description, isString := body["desc"].(string); isString && description != "" {
		integration.Description = &description
	}
	if escalation, isString := body["escalation"].(string); isString && escalation != "" {
		integration.Escalation = &escalation
	}
	if service, isString := body["service"].(string); isString && service != "" {
		integration.Service = &service
	}
	// Replaced whole, never merged.
	if timerResolve, isObject := body["timerResolve"].(map[string]any); isObject {
		integration.TimerResolve = timerResolve
	}

	// Presence guards: a present key is applied, falsy values included.
	if ackTimeout, present := body["ackTimeout"]; present {
		integration.AckTimeout = nil
		if isTruthy(ackTimeout) {
			minutes := ackTimeout.(float64)
			integration.AckTimeout = &minutes
		}
	}
	if repeatEscalation, present := body["repeatEscalation"]; present {
		integration.RepeatEscalation = pointerTo(isTruthy(repeatEscalation))
	}
	if suppression, present := body["disableIncidentSuppression"]; present {
		integration.DisableIncidentSuppression = pointerTo(isTruthy(suppression))
	}

	if fake.failNextUpdateAfterSaving {
		fake.failNextUpdateAfterSaving = false
		spiketest.WriteError(w, http.StatusInternalServerError, "Activity validation failed")
		return
	}
	spiketest.WriteJSON(w, http.StatusOK, integration.document(fake, false))
}

// serveDisableToggle reproduces PUT /integrations/disable: a toggle keyed by
// the _id in the body.
func (fake *fakeSpike) serveDisableToggle(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := spiketest.DecodeBody(r, &body); err != nil {
		spiketest.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	fake.mutex.Lock()
	defer fake.mutex.Unlock()

	integrationID, _ := body["integrationId"].(string)
	if integrationID == "" {
		spiketest.WriteError(w, http.StatusNotFound, "Integration ID is required")
		return
	}
	if !mongoObjectIDPattern.MatchString(integrationID) {
		spiketest.WriteError(w, http.StatusInternalServerError,
			`Cast to ObjectId failed for value "`+integrationID+`" at path "_id" for model "Integration"`)
		return
	}
	integration := fake.findActive(integrationID)
	if integration == nil || integration.ID != integrationID {
		spiketest.WriteError(w, http.StatusNotFound, "No such integration found")
		return
	}
	integration.Disabled = pointerTo(!isTrue(integration.Disabled))
	if fake.concurrentToggleOnNext {
		fake.concurrentToggleOnNext = false
		integration.Disabled = pointerTo(!isTrue(integration.Disabled))
	}
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{"success": true})
}

// serveArchive reproduces DELETE /integrations/:token/archive: token only, and
// a failure after saving when the escalation policy is gone.
func (fake *fakeSpike) serveArchive(w http.ResponseWriter, r *http.Request) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()

	token := r.PathValue("token")
	var integration *fakeIntegration
	for _, candidate := range fake.integrations {
		if candidate.Token == token {
			integration = candidate
		}
	}
	if integration == nil {
		spiketest.WriteError(w, http.StatusNotFound, "No such integration found")
		return
	}
	if fake.failNextArchiveBeforeSaving {
		fake.failNextArchiveBeforeSaving = false
		spiketest.WriteError(w, http.StatusInternalServerError, "MongoNetworkError: connection reset")
		return
	}
	if fake.hangUpOnNextArchive {
		fake.hangUpOnNextArchive = false
		hangUp(w)
		return
	}

	integration.Archived = true
	if integration.Escalation == nil || fake.escalations[*integration.Escalation] == nil {
		spiketest.WriteError(w, http.StatusInternalServerError, "Cannot read properties of null (reading 'teamIds')")
		return
	}
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{"integration_archive": true})
}

// serveList reproduces GET /integrations: teams and q filters, pagination,
// unpopulated rows without a webhookUrl.
func (fake *fakeSpike) serveList(w http.ResponseWriter, r *http.Request) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()

	query := r.URL.Query()
	perPage := 20
	if value, err := strconv.Atoi(query.Get("perPage")); err == nil {
		perPage = value
	}
	if fake.listPageCap > 0 && perPage > fake.listPageCap {
		perPage = fake.listPageCap
	}
	page := 1
	if value, err := strconv.Atoi(query.Get("page")); err == nil && value > 0 {
		page = value
	}
	nameFragment := strings.ToLower(query.Get("q"))

	var matching []*fakeIntegration
	for index := len(fake.integrations) - 1; index >= 0; index-- { // newest first
		integration := fake.integrations[index]
		if integration.Archived || integration.Slug == uptimeSlug {
			continue
		}
		if teams := query["teams"]; len(teams) > 0 && !sharesAny(integration.Teams, teams) {
			continue
		}
		if nameFragment != "" &&
			(integration.CustomName == nil || !strings.Contains(strings.ToLower(*integration.CustomName), nameFragment)) {
			continue
		}
		matching = append(matching, integration)
	}

	skip := (page - 1) * perPage
	pageRows := []map[string]any{}
	for index := skip; index < len(matching) && index < skip+perPage; index++ {
		row := matching[index].document(fake, false)
		delete(row, "webhookUrl")
		row["isPinned"] = false
		row["totalIncidents"] = 0
		row["openIncidents"] = 0
		row["lastIncidentAt"] = nil
		pageRows = append(pageRows, row)
	}

	spiketest.WriteJSON(w, http.StatusOK, map[string]any{
		"totalIntegrations": len(pageRows),
		"integrations":      pageRows,
		"perPage":           perPage,
		"currentPage":       page,
		"skip":              skip,
		"total":             len(matching),
		"pages":             []int{},
		"filters":           map[string]any{},
	})
}

// validate reproduces the create and update validation. Callers hold the mutex.
func (fake *fakeSpike) validate(body map[string]any, serviceIsRequired bool) (status int, message string) {
	if slug, isString := body["slug"].(string); isString && slug != "" {
		if _, known := fakeCatalog[slug]; !known {
			return http.StatusBadRequest, "Invalid or unsupported integration type"
		}
	}

	if serviceIsRequired && !isTruthy(body["service"]) {
		return http.StatusBadRequest, "Service is required"
	}
	if service, isString := body["service"].(string); isString && service != "" {
		if !mongoObjectIDPattern.MatchString(service) {
			return http.StatusBadRequest, "Service must be a valid ID"
		}
		if record := fake.services[service]; record == nil || record.Archived || record.Foreign {
			return http.StatusBadRequest, "Service not found or not accessible"
		}
	}

	if escalation, isString := body["escalation"].(string); isString && escalation != "" {
		if !mongoObjectIDPattern.MatchString(escalation) {
			return http.StatusBadRequest, "Escalation policy must be a valid ID"
		}
		if record := fake.escalations[escalation]; record == nil || record.Archived || record.Foreign {
			return http.StatusBadRequest, "Escalation policy not found or not accessible"
		}
	}

	// Team ids are checked for format only.
	for _, teamID := range teamList(body["teams"]) {
		if !mongoObjectIDPattern.MatchString(teamID) {
			return http.StatusBadRequest, "Team ID must be valid"
		}
	}

	if ackTimeout := body["ackTimeout"]; isTruthy(ackTimeout) {
		minutes, _ := ackTimeout.(float64)
		if minutes <= 0 || minutes > 10000 {
			return http.StatusBadRequest, "Acknowledge timeout must be between 1 and 10000"
		}
	}

	if timerResolve, isObject := body["timerResolve"].(map[string]any); isObject {
		enabled := timerResolve["enabled"] == true || timerResolve["enabled"] == "true"
		timerResolve["enabled"] = enabled
		if enabled {
			if time, _ := timerResolve["time"].(float64); time <= 0 {
				return http.StatusBadRequest, "Timer resolve time must be greater than 0"
			}
			if unit, _ := timerResolve["unit"].(string); !slices.Contains(autoResolveUnits, unit) {
				return http.StatusBadRequest, "Timer resolve unit must be one of: days, hours, minutes"
			}
		}
	}
	return 0, ""
}

// findActive finds a non-archived integration by _id or token. Callers hold
// the mutex.
func (fake *fakeSpike) findActive(idOrToken string) *fakeIntegration {
	for _, integration := range fake.integrations {
		if integration.Archived {
			continue
		}
		if integration.ID == idOrToken || integration.Token == idOrToken {
			return integration
		}
	}
	return nil
}

// document renders the integration as the API does: missing keys stay
// missing, and references are populated objects (GET) or bare ids (create,
// update and list responses). A populated reference to a deleted document is
// null.
func (integration *fakeIntegration) document(fake *fakeSpike, populate bool) map[string]any {
	document := map[string]any{
		"_id":         integration.ID,
		"token":       integration.Token,
		"slug":        integration.Slug,
		"name":        integration.TypeName,
		"org":         spiketest.OrgID,
		"archive":     integration.Archived,
		"emailHooks":  integration.EmailHooks,
		"authEnabled": integration.Slug == "gcp",
		"default":     false,
		"components":  []string{},
		"__v":         0,
		"createdAt":   "2026-09-01T10:00:00.000Z",
		"updatedAt":   "2026-09-18T10:00:00.000Z",
		"webhookUrl":  "https://hooks.spike.sh/" + integration.Token + "/push-events",
	}
	if integration.Slug == "gcp" {
		document["basicAuth"] = map[string]any{"username": "acme", "password": "0123456789abcdef"}
	}

	optional := map[string]any{
		"customName":                 integration.CustomName,
		"desc":                       integration.Description,
		"ackTimeout":                 integration.AckTimeout,
		"repeatEscalation":           integration.RepeatEscalation,
		"disableIncidentSuppression": integration.DisableIncidentSuppression,
		"disabled":                   integration.Disabled,
	}
	for key, value := range optional {
		if !isNilPointer(value) {
			document[key] = value
		}
	}
	if integration.Teams != nil {
		document["teams"] = integration.Teams
	}
	if integration.TimerResolve != nil {
		document["timerResolve"] = integration.TimerResolve
	}

	references := map[string]struct {
		id      *string
		records map[string]*fakeLinkedRecord
	}{
		"service":    {integration.Service, fake.services},
		"escalation": {integration.Escalation, fake.escalations},
	}
	for key, link := range references {
		if link.id == nil {
			continue
		}
		if !populate {
			document[key] = *link.id
			continue
		}
		record := link.records[*link.id]
		if record == nil {
			document[key] = nil
			continue
		}
		document[key] = map[string]any{"_id": *link.id, "name": record.Name, "org": spiketest.OrgID}
	}
	return document
}

// withLock runs change while holding the fake's lock. Tests use it to flip
// the failure switches while terraform may be calling the server.
func (fake *fakeSpike) withLock(change func()) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	change()
}

// Out-of-band changes, as someone using the dashboard would make them.

func (fake *fakeSpike) archiveOutOfBand(integrationID string) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.findActive(integrationID).Archived = true
}

func (fake *fakeSpike) setDisabledOutOfBand(integrationID string, disabled bool) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.findActive(integrationID).Disabled = pointerTo(disabled)
}

func (fake *fakeSpike) archiveService(serviceID string) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.services[serviceID].Archived = true
}

// archiveEscalationPolicy archives a policy. Integrations that point at an
// archived policy still archive cleanly; only /update refuses it.
func (fake *fakeSpike) archiveEscalationPolicy(policyID string) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.escalations[policyID].Archived = true
}

func (fake *fakeSpike) deleteEscalationPolicy(policyID string) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	delete(fake.escalations, policyID)
}

// seed stores an integration as-is, the way an old or dashboard-made one
// would be stored, and returns its id and token.
func (fake *fakeSpike) seed(integration fakeIntegration) (integrationID, token string) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.tokensIssued++
	integration.ID = fake.NewID()
	integration.Token = fmt.Sprintf("80%018d", fake.tokensIssued)
	fake.integrations = append(fake.integrations, &integration)
	return integration.ID, integration.Token
}

// stored returns a copy of the integration with this id, archived or not.
func (fake *fakeSpike) stored(t *testing.T, integrationID string) fakeIntegration {
	t.Helper()
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	for _, integration := range fake.integrations {
		if integration.ID == integrationID {
			return *integration
		}
	}
	t.Fatalf("the fake holds no integration %s", integrationID)
	return fakeIntegration{}
}

// all returns copies of every stored integration.
func (fake *fakeSpike) all() []fakeIntegration {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	copies := make([]fakeIntegration, 0, len(fake.integrations))
	for _, integration := range fake.integrations {
		copies = append(copies, *integration)
	}
	return copies
}

// bodiesSentTo decodes the JSON bodies of the recorded requests with this
// method whose path ends with suffix.
func (fake *fakeSpike) bodiesSentTo(t *testing.T, method, pathSuffix string) []map[string]any {
	t.Helper()
	var bodies []map[string]any
	for _, request := range fake.Requests() {
		if request.Method != method || !strings.HasSuffix(request.Path, pathSuffix) {
			continue
		}
		var body map[string]any
		if err := json.Unmarshal(request.Body, &body); err != nil {
			t.Fatalf("decoding the body of %s %s: %v", request.Method, request.Path, err)
		}
		bodies = append(bodies, body)
	}
	return bodies
}

// hangUp closes the connection without writing a response, so the client
// sees a transport failure rather than an HTTP status.
func hangUp(w http.ResponseWriter) {
	connection, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		panic(fmt.Sprintf("the fake cannot hang up: %v", err))
	}
	connection.Close()
}

// isTruthy is JavaScript truthiness for decoded JSON values.
func isTruthy(value any) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case bool:
		return typed
	case float64:
		return typed != 0
	case string:
		return typed != ""
	default:
		return true
	}
}

// teamList reads body teams, which the API casts from a string or an array.
func teamList(value any) []string {
	switch typed := value.(type) {
	case string:
		return []string{typed}
	case []any:
		teams := []string{}
		for _, element := range typed {
			if teamID, isString := element.(string); isString {
				teams = append(teams, teamID)
			}
		}
		return teams
	default:
		return []string{}
	}
}

func sharesAny(teams, wanted []string) bool {
	for _, teamID := range teams {
		if slices.Contains(wanted, teamID) {
			return true
		}
	}
	return false
}

func isNilPointer(value any) bool {
	switch typed := value.(type) {
	case *string:
		return typed == nil
	case *float64:
		return typed == nil
	case *bool:
		return typed == nil
	default:
		return value == nil
	}
}

func pointerTo[T any](value T) *T { return &value }
