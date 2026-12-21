package alertroutingrule_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode"

	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// fakeSpike adds the alert routing rule routes, and the lookups the provider
// makes before writing, to the shared fake API. It reproduces Spike's handlers
// on the API-key path, quirks included, so the tests prove the provider routes
// around them:
//
//   - create persists whatever the body carries (enabled, archive, stale
//     arrays) and takes the owning team from x-team-id only;
//   - GET returns a rule by id and leaves confirming the organisation to the
//     provider, populates references (dropping ones that no longer exist) and
//     injects display names into actions;
//   - update is a full replace with the owner check on x-team-id, never clears
//     stale scope arrays, ignores enabled, updates archived rules, and fails
//     after saving when x-team-id is missing;
//   - /enable compares the body to the string "true";
//   - archive answers 200 again for an archived rule and fails after saving
//     when x-team-id is missing;
//   - the changeIntegration and routeToOtherTeam routing checks;
//   - the checks of the people, schedules and teams actions name, with their
//     coded 400 and 404 refusals, skipping targets the stored rule already
//     names;
//   - the on-call schedule read by id, scoped to the organisation, which
//     answers 200 with an empty record for a schedule it does not have and
//     still returns an archived one, flagged removed.
type fakeSpike struct {
	*spiketest.Server

	mutex        sync.Mutex
	rules        map[string]*fakeRule
	integrations map[string]fakeIntegration
	services     map[string]fakeService
	escalations  map[string]bool
	webhooks     map[string]fakeWebhook
	// schedules maps an on-call schedule id to the teams it belongs to.
	schedules map[string][]string
	// archivedSchedules are schedules deleted in the dashboard; the read by
	// id still returns them, flagged removed.
	archivedSchedules map[string]bool
	adminEmails       int

	// Fault injection for paths the real API takes rarely.
	createIgnoresEnabled    bool
	createFailsAfterSaving  bool
	archiveFailsAfterSaving bool
	createRefusal           map[string]any
	// archivedBeforeUpdate simulates someone archiving the rule between
	// Terraform's refresh and its /update. Tests flip it mid-run, so it is
	// read and written under the mutex.
	archivedBeforeUpdate bool
	// changedBeforeUpdate saves the rule (as the dashboard would) as the
	// next update arrives, after the provider's last read.
	changedBeforeUpdate bool
	// answersNoBranches is a Spike API from before rules had branches: it
	// answers no branches and reads neither branches nor __v from a body.
	answersNoBranches bool
	// refusedPattern is a pattern the fake refuses as Spike's RE2 would,
	// though the provider's own check accepts it.
	refusedPattern string
	// rulesCreated counts rules, to order the ones without a position.
	rulesCreated int
}

// fakeRule is a stored AlertConfig record. Conditions and actions are kept as
// the raw JSON that was sent, like a schemaless field.
type fakeRule struct {
	ID              string
	Name            *string
	Description     *string
	Enabled         bool
	AllIntegrations bool
	Archived        bool
	Org             string
	Teams           []string
	Integrations    []string
	Services        []string
	RoutesToTeams   []string
	Conditions      json.RawMessage
	Actions         json.RawMessage
	// Branches is the whole list of a rule saved with branches, its first
	// one kept equal to Conditions and Actions; nil for a rule that stores
	// none, which answers one branch with the rule's own id.
	Branches []fakeBranch
	// Version is __v: every update moves it.
	Version int
	// Position and OrderedIn are the rule's place in its team's run
	// order; Position 0 is none. Created orders rules without one.
	Position  int
	OrderedIn string
	Created   int
}

type fakeIntegration struct {
	Org      string
	Teams    []string
	Archived bool
}

type fakeService struct {
	Org      string
	Teams    []string
	Archived bool
}

type fakeWebhook struct {
	Org   string
	Teams []string
}

// foreignOrgID is another organisation, used to check that the provider
// refuses records that are not this organisation's.
const foreignOrgID = "64b000000000000000000001"

var objectIDShape = regexp.MustCompile(`^[0-9a-fA-F]{24}$`)

func newFakeSpike(t *testing.T) *fakeSpike {
	t.Helper()
	fake := &fakeSpike{
		Server:       spiketest.New(t),
		rules:        map[string]*fakeRule{},
		integrations: map[string]fakeIntegration{},
		services:     map[string]fakeService{},
		escalations:  map[string]bool{},
		webhooks:     map[string]fakeWebhook{},
		schedules:    map[string][]string{},

		archivedSchedules: map[string]bool{},
	}
	fake.Handle("POST /automation/rules/create", fake.createRule)
	fake.Handle("GET /automation/rules", fake.listRules)
	fake.Handle("PUT /automation/rules/order", fake.reorderRules)
	fake.Handle("GET /automation/rules/{id}", fake.readRule)
	fake.Handle("PUT /automation/rules/{id}/update", fake.updateRule)
	fake.Handle("PUT /automation/rules/{id}/enable", fake.enableRule)
	fake.Handle("DELETE /automation/rules/{id}/archive", fake.archiveRule)
	fake.Handle("DELETE /automation/rules/{id}/delete", fake.archiveRule)
	fake.Handle("GET /integrations/{id}", fake.readIntegration)
	fake.Handle("GET /services/{id}", fake.readService)
	fake.Handle("GET /escalations/{id}", fake.readEscalationPolicy)
	fake.Handle("GET /automation/webhooks/{id}", fake.readOutboundWebhook)
	fake.Handle("GET /on-calls/{id}", fake.readSchedule)
	return fake
}

// ---------------------------------------------------------------------------
// seeding and inspection

func (fake *fakeSpike) addIntegration(orgID, teamID string) string {
	id := fake.NewID()
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.integrations[id] = fakeIntegration{Org: orgID, Teams: []string{teamID}}
	return id
}

func (fake *fakeSpike) archiveIntegration(integrationID string) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	integration := fake.integrations[integrationID]
	integration.Archived = true
	fake.integrations[integrationID] = integration
}

func (fake *fakeSpike) addService(teamID string, archived bool) string {
	id := fake.NewID()
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.services[id] = fakeService{Org: spiketest.OrgID, Teams: []string{teamID}, Archived: archived}
	return id
}

func (fake *fakeSpike) addEscalationPolicy() string {
	id := fake.NewID()
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.escalations[id] = true
	return id
}

func (fake *fakeSpike) addOutboundWebhook(orgID, teamID string) string {
	id := fake.NewID()
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.webhooks[id] = fakeWebhook{Org: orgID, Teams: []string{teamID}}
	return id
}

// addTeamSchedule registers an on-call schedule of teamID.
func (fake *fakeSpike) addTeamSchedule(teamID string) string {
	id := fake.NewID()
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.schedules[id] = []string{teamID}
	return id
}

// archiveSchedule deletes a schedule the way the dashboard does.
func (fake *fakeSpike) archiveSchedule(scheduleID string) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.archivedSchedules[scheduleID] = true
}

// storeRule seeds a rule as the dashboard or another client left it.
func (fake *fakeSpike) storeRule(document fakeRule) string {
	if document.ID == "" {
		document.ID = fake.NewID()
	}
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	stored := document
	fake.rulesCreated++
	stored.Created = fake.rulesCreated
	fake.rules[document.ID] = &stored
	return document.ID
}

// rule returns a copy of a stored rule.
func (fake *fakeSpike) rule(ruleID string) (fakeRule, bool) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	stored, found := fake.rules[ruleID]
	if !found {
		return fakeRule{}, false
	}
	return *stored, true
}

// onlyRule returns the one live rule.
func (fake *fakeSpike) onlyRule() (fakeRule, error) {
	live := fake.liveRules()
	if len(live) != 1 {
		return fakeRule{}, fmt.Errorf("expected exactly one live rule, found %d", len(live))
	}
	return live[0], nil
}

func (fake *fakeSpike) liveRules() []fakeRule {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	var live []fakeRule
	for _, stored := range fake.rules {
		if !stored.Archived {
			live = append(live, *stored)
		}
	}
	return live
}

// changeRule edits a stored rule out of band, as the dashboard would.
func (fake *fakeSpike) changeRule(ruleID string, change func(*fakeRule)) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	change(fake.rules[ruleID])
}

func (fake *fakeSpike) archiveAllRules() {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	for _, stored := range fake.rules {
		stored.Archived = true
	}
}

// archiveRulesBeforeUpdate turns the archivedBeforeUpdate fault on or off.
func (fake *fakeSpike) archiveRulesBeforeUpdate(enabled bool) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.archivedBeforeUpdate = enabled
}

func (fake *fakeSpike) emailsSent() int {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	return fake.adminEmails
}

// ---------------------------------------------------------------------------
// rule routes

// ruleBody is what the write handlers read from a request.
type ruleBody struct {
	Name         *string
	Description  *string
	Enabled      *bool
	Archive      *bool
	AppliesToAll bool
	Teams        []string
	Integrations []string
	Services     []string
	Conditions   json.RawMessage
	Actions      json.RawMessage
	Branches     json.RawMessage
	Version      json.RawMessage
}

func decodeRuleBody(r *http.Request) (ruleBody, bool) {
	var raw map[string]json.RawMessage
	if spiketest.DecodeBody(r, &raw) != nil {
		return ruleBody{}, false
	}
	body := ruleBody{Conditions: raw["conditions"], Actions: raw["actions"], Branches: raw["branches"],
		Version: raw["__v"]}
	for key, target := range map[string]any{
		"name": &body.Name, "desc": &body.Description, "enabled": &body.Enabled, "archive": &body.Archive,
		"appliesToAll": &body.AppliesToAll, "teams": &body.Teams, "integrations": &body.Integrations,
		"services": &body.Services,
	} {
		if value, present := raw[key]; present {
			_ = json.Unmarshal(value, target)
		}
	}
	return body, true
}

func (body ruleBody) conditionCount() int {
	var groups []json.RawMessage
	_ = json.Unmarshal(body.Conditions, &groups)
	return len(groups)
}

func (body ruleBody) actions() []map[string]any {
	var actions []map[string]any
	_ = json.Unmarshal(body.Actions, &actions)
	return actions
}

// createRule mirrors Spike's create handler on the API-key path.
func (fake *fakeSpike) createRule(w http.ResponseWriter, r *http.Request) {
	fake.mutex.Lock()
	refusal := fake.createRefusal
	fake.mutex.Unlock()
	if refusal != nil {
		spiketest.WriteJSON(w, http.StatusForbidden, refusal)
		return
	}

	body, decoded := decodeRuleBody(r)
	teamID := spiketest.TeamHeader(r)
	switch {
	case !decoded:
		spiketest.WriteError(w, http.StatusBadRequest, "Bad request")
		return
	case !fake.HasTeam(teamID):
		spiketest.WriteError(w, http.StatusBadRequest, "Team is required")
		return
	}
	fake.mutex.Lock()
	if fake.answersNoBranches {
		body.Branches, body.Version = nil, nil
	}
	fake.mutex.Unlock()
	written, writeRefusal := fake.readRuleWrite(body, nil)
	if writeRefusal != nil {
		writeRefusal.write(w)
		return
	}

	// Create persists every field the body carries.
	stored := &fakeRule{
		ID:              fake.NewID(),
		Enabled:         true,
		AllIntegrations: true,
		Org:             spiketest.OrgID,
		Teams:           []string{teamID},
		Integrations:    lowercased(body.Integrations),
		Services:        lowercased(body.Services),
		RoutesToTeams:   written.routesToTeams,
	}
	written.storeOn(stored)
	if body.Name != nil {
		trimmed := javaScriptTrim(*body.Name)
		stored.Name = &trimmed
	}
	stored.Description = body.Description
	if body.Enabled != nil && !fake.createIgnoresEnabled {
		stored.Enabled = *body.Enabled
	}
	if body.Archive != nil {
		stored.Archived = *body.Archive
	}
	if message := applyAPIKeyScope(stored, body); message != "" {
		spiketest.WriteError(w, http.StatusBadRequest, message)
		return
	}

	fake.mutex.Lock()
	fake.rulesCreated++
	stored.Created = fake.rulesCreated
	fake.rules[stored.ID] = stored
	fake.adminEmails++
	failAfterSaving := fake.createFailsAfterSaving
	fake.mutex.Unlock()

	if failAfterSaving {
		spiketest.WriteError(w, http.StatusInternalServerError, "Cannot read properties of undefined (reading '_id')")
		return
	}
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{
		"alertConfig": fake.unpopulatedDocument(stored),
		"featureFlag": map[string]any{"enabled": true},
	})
}

// applyAPIKeyScope mirrors Spike's API-key scope handling: an "applies to all"
// scope keeps whatever arrays the rule had.
func applyAPIKeyScope(stored *fakeRule, body ruleBody) string {
	if body.AppliesToAll || len(body.Integrations) == 0 {
		stored.AllIntegrations = true
		return ""
	}
	for _, integrationID := range body.Integrations {
		if !objectIDShape.MatchString(integrationID) {
			return "Invalid integration id in request"
		}
	}
	for _, serviceID := range body.Services {
		if !objectIDShape.MatchString(serviceID) {
			return "Invalid service id in request"
		}
	}
	stored.AllIntegrations = false
	stored.Integrations = unique(lowercased(body.Integrations))
	stored.Services = unique(lowercased(body.Services))
	return ""
}

// readRule mirrors Spike's read handler.
func (fake *fakeSpike) readRule(w http.ResponseWriter, r *http.Request) {
	ruleID := r.PathValue("id")
	if !objectIDShape.MatchString(ruleID) {
		writeCastError(w, ruleID)
		return
	}
	stored, found := fake.rule(ruleID)
	if !found || stored.Archived {
		spiketest.WriteRender404(w)
		return
	}
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{
		"alertConfig": fake.populatedDocument(stored),
		"featureFlag": map[string]any{"enabled": true},
		"isPinned":    false,
	})
}

// updateRule mirrors Spike's update handler on the API-key path.
func (fake *fakeSpike) updateRule(w http.ResponseWriter, r *http.Request) {
	ruleID := r.PathValue("id")
	if !objectIDShape.MatchString(ruleID) {
		writeCastError(w, ruleID)
		return
	}
	body, decoded := decodeRuleBody(r)
	fake.mutex.Lock()
	stored, found := fake.rules[ruleID]
	if found && fake.archivedBeforeUpdate {
		stored.Archived = true
	}
	if found && fake.changedBeforeUpdate {
		fake.changedBeforeUpdate = false
		stored.Version++
	}
	if fake.answersNoBranches {
		body.Branches, body.Version = nil, nil
	}
	fake.mutex.Unlock()
	switch {
	case !found: // archived rules are updated too
		spiketest.WriteError(w, http.StatusNotFound, "No such alert config found")
		return
	case !decoded:
		spiketest.WriteError(w, http.StatusBadRequest, "Bad request")
		return
	}
	fake.mutex.Lock()
	storedCopy := *stored
	fake.mutex.Unlock()
	written, refusal := fake.readRuleWrite(body, &storedCopy)
	if refusal != nil {
		refusal.write(w)
		return
	}

	teamID := spiketest.TeamHeader(r)
	teamIsValid := fake.HasTeam(teamID)

	fake.mutex.Lock()
	updated := *stored
	// A valid header team that does not own the rule leaves teams alone; a
	// missing header team applies the teams as sent.
	editorOwnsRule := !teamIsValid || len(updated.Teams) == 0 || slices.Contains(updated.Teams, teamID)
	if editorOwnsRule && body.Teams != nil {
		updated.Teams = unique(body.Teams)
	}
	// name and desc are assigned unconditionally, so omitting one unsets it.
	updated.Name = nil
	if body.Name != nil {
		trimmed := javaScriptTrim(*body.Name)
		updated.Name = &trimmed
	}
	updated.Description = body.Description
	updated.Org = spiketest.OrgID
	updated.RoutesToTeams = written.routesToTeams
	written.storeOn(&updated)
	updated.Version++
	if message := applyAPIKeyScope(&updated, body); message != "" {
		fake.mutex.Unlock()
		spiketest.WriteError(w, http.StatusBadRequest, message)
		return
	}
	*stored = updated
	fake.mutex.Unlock()

	if !teamIsValid {
		// The activity record is written from the header team after the save.
		spiketest.WriteError(w, http.StatusInternalServerError, "Cannot read properties of undefined (reading '_id')")
		return
	}
	fake.mutex.Lock()
	fake.adminEmails++
	fake.mutex.Unlock()
	spiketest.WriteJSON(w, http.StatusOK, fake.unpopulatedDocument(&updated))
}

// enableRule mirrors Spike's enable handler.
func (fake *fakeSpike) enableRule(w http.ResponseWriter, r *http.Request) {
	ruleID := r.PathValue("id")
	if !objectIDShape.MatchString(ruleID) {
		writeCastError(w, ruleID)
		return
	}
	var body map[string]any
	_ = spiketest.DecodeBody(r, &body)

	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	stored, found := fake.rules[ruleID] // archived rules too
	if !found {
		spiketest.WriteJSON(w, http.StatusNotFound, map[string]any{"not_found": true, "need_help?": "email support@spike.sh"})
		return
	}
	// Only the string "true" enables; a JSON boolean true disables the rule.
	stored.Enabled = body["enabled"] == "true"
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{"enabled": stored.Enabled})
}

// archiveRule mirrors Spike's archive handler.
func (fake *fakeSpike) archiveRule(w http.ResponseWriter, r *http.Request) {
	ruleID := r.PathValue("id")
	if !objectIDShape.MatchString(ruleID) {
		writeCastError(w, ruleID)
		return
	}
	fake.mutex.Lock()
	stored, found := fake.rules[ruleID] // archived rules too
	if found {
		stored.Archived = true
	}
	failAfterSaving := fake.archiveFailsAfterSaving || !fake.HasTeam(spiketest.TeamHeader(r))
	if found && !failAfterSaving {
		fake.adminEmails++
	}
	fake.mutex.Unlock()

	switch {
	case !found:
		spiketest.WriteJSON(w, http.StatusNotFound, map[string]any{"not_found": true, "need_help?": "email support@spike.sh"})
	case failAfterSaving:
		// The admin email subject reads the header team's name.
		spiketest.WriteError(w, http.StatusInternalServerError, "Cannot read properties of undefined (reading 'name')")
	default:
		spiketest.WriteJSON(w, http.StatusOK, map[string]any{"archive": true})
	}
}

// fakeRefusal is a coded 4xx, as Spike answers a target it refuses. fields
// are the client fields Spike puts beside the message.
type fakeRefusal struct {
	status  int
	message string
	code    string
	fields  map[string]any
}

func (refusal *fakeRefusal) write(w http.ResponseWriter) {
	body := map[string]any{}
	for key, value := range refusal.fields {
		body[key] = value
	}
	body["message"] = refusal.message
	if refusal.code != "" {
		body["code"] = refusal.code
	}
	spiketest.WriteJSON(w, refusal.status, body)
}

// fakeTarget is one target an action names, keyed as Spike keys it.
type fakeTarget struct {
	kind, id, team string
}

func (target fakeTarget) key() string { return target.kind + ":" + target.id + ":" + target.team }

// targetsNamedBy lists the targets actions name, or a refusal of a
// reassignIncident shape Spike does not accept.
func targetsNamedBy(actions []map[string]any) ([]fakeTarget, *fakeRefusal) {
	var targets []fakeTarget
	for _, action := range actions {
		if action["actionType"] == "pageTargets" {
			pageTargets, refusal := pageTargetsOf(action)
			if refusal != nil {
				return nil, refusal
			}
			targets = append(targets, pageTargets...)
			continue
		}
		if action["actionType"] != "reassignIncident" {
			continue
		}
		user, _ := action["user"].(string)
		schedule, _ := action["oncall"].(string)
		team, _ := action["team"].(string)
		switch {
		case user != "" && schedule != "":
			return nil, &fakeRefusal{status: http.StatusBadRequest,
				message: "A reassignIncident action names either a user or an on-call schedule (oncall), not both"}
		case team != "" && user == "":
			return nil, &fakeRefusal{status: http.StatusBadRequest,
				message: "A reassignIncident action's team is the team its user was picked through; name the user too"}
		case schedule != "":
			targets = append(targets, fakeTarget{kind: "oncall", id: schedule})
		case team != "":
			targets = append(targets, fakeTarget{kind: "user", id: user, team: team})
		}
	}
	return targets, nil
}

// pageTargetsOf reads a pageTargets action as Spike's save check does: at
// least one target of a known kind, each but everyone with an id. A `via` is
// neither checked nor refused: Spike keeps it as sent and ignores it.
func pageTargetsOf(action map[string]any) ([]fakeTarget, *fakeRefusal) {
	invalid := func(reason string) *fakeRefusal {
		return &fakeRefusal{status: http.StatusBadRequest, code: "TARGETS_INVALID",
			message: "Alert targets are not valid: " + reason}
	}
	rawTargets, isList := action["targets"].([]any)
	if !isList || len(rawTargets) == 0 {
		return nil, invalid("name at least one person, schedule or team to page")
	}
	var targets []fakeTarget
	for _, rawTarget := range rawTargets {
		fields, isObject := rawTarget.(map[string]any)
		if !isObject {
			return nil, invalid("each target must be an object with a kind")
		}
		target := fakeTarget{}
		target.kind, _ = fields["kind"].(string)
		target.id, _ = fields["id"].(string)
		target.team, _ = fields["team"].(string)
		switch target.kind {
		case "everyone":
			target.id, target.team = "", ""
		case "user", "oncall", "team_members", "team_oncall":
			if target.id == "" {
				return nil, invalid(fmt.Sprintf("a %s target must name an id", target.kind))
			}
			if target.kind != "user" {
				target.team = ""
			}
		default:
			return nil, &fakeRefusal{status: http.StatusBadRequest, code: "TARGET_KIND_NOT_ALLOWED",
				message: fmt.Sprintf(`"%s" cannot be alerted from here`, target.kind)}
		}
		targets = append(targets, target)
	}
	return targets, nil
}

// refuseTargets mirrors Spike's save-time target checks for the targets the
// actions add to storedActions.
func (fake *fakeSpike) refuseTargets(actions, storedActions []map[string]any) *fakeRefusal {
	targets, refusal := targetsNamedBy(actions)
	if refusal != nil {
		return refusal
	}
	storedTargets, _ := targetsNamedBy(storedActions)
	alreadyNamed := map[string]bool{}
	for _, target := range storedTargets {
		alreadyNamed[target.key()] = true
	}
	for _, target := range targets {
		if alreadyNamed[target.key()] {
			continue
		}
		if refusal := fake.refuseTarget(target); refusal != nil {
			return refusal
		}
	}
	return nil
}

func (fake *fakeSpike) refuseTarget(target fakeTarget) *fakeRefusal {
	notFound := func(kindName string) *fakeRefusal {
		return &fakeRefusal{status: http.StatusNotFound, code: "TARGET_NOT_FOUND",
			message: fmt.Sprintf("No %s %s exists in this organisation", kindName, target.id)}
	}
	switch target.kind {
	case "oncall":
		fake.mutex.Lock()
		_, exists := fake.schedules[target.id]
		fake.mutex.Unlock()
		if !exists {
			return notFound("on-call schedule")
		}
	case "user":
		if !fake.IsActiveMember(target.id) {
			return notFound("user")
		}
		if target.team != "" && !fake.teamHasMember(target.team, target.id) {
			return &fakeRefusal{status: http.StatusBadRequest, code: "TEAM_NOT_USERS_TEAM",
				message: fmt.Sprintf("User %s is not an active member of team %s", target.id, target.team)}
		}
		if target.team == "" && fake.teamCountOf(target.id) > 1 {
			return &fakeRefusal{status: http.StatusBadRequest, code: "TEAM_REQUIRED", message: fmt.Sprintf(
				"User %s belongs to more than one team; say which team they are alerted through", target.id)}
		}
	case "team_members", "team_oncall":
		if !fake.HasTeam(target.id) {
			return notFound("team")
		}
	}
	return nil
}

// teamCountOf counts the teams whose roster lists userID.
func (fake *fakeSpike) teamCountOf(userID string) int {
	count := 0
	for _, team := range fake.Teams() {
		if slices.Contains(team.Users, userID) {
			count++
		}
	}
	return count
}

// teamHasMember reports whether userID is on the roster of this
// organisation's team teamID.
func (fake *fakeSpike) teamHasMember(teamID, userID string) bool {
	for _, team := range fake.Teams() {
		if team.ID == teamID {
			return slices.Contains(team.Users, userID)
		}
	}
	return false
}

// validateChangeIntegration mirrors Spike's changeIntegration check, including
// that it checks the destination against body.teams, not the rule's team.
func (fake *fakeSpike) validateChangeIntegration(actions []map[string]any, bodyTeams []string) string {
	var changeActions []map[string]any
	hasRouting := false
	for _, action := range actions {
		switch action["actionType"] {
		case "changeIntegration":
			changeActions = append(changeActions, action)
		case "routeToOtherTeam":
			hasRouting = true
		}
	}
	switch {
	case len(changeActions) == 0:
		return ""
	case len(changeActions) > 1:
		return "Only one change-integration action is allowed per rule"
	case changeActions[0]["destinationIntegration"] == nil:
		return "Destination integration is required for change-integration action"
	case hasRouting:
		return "Change-integration cannot be combined with route-to-other-team"
	}
	integrationID, _ := changeActions[0]["destinationIntegration"].(string)
	fake.mutex.Lock()
	integration, found := fake.integrations[integrationID]
	fake.mutex.Unlock()
	for _, teamID := range bodyTeams {
		if found && slices.Contains(integration.Teams, teamID) {
			return ""
		}
	}
	return "Destination integration does not belong to this rule's team"
}

// validateRouteToOtherTeam mirrors Spike's routeToOtherTeam check.
func (fake *fakeSpike) validateRouteToOtherTeam(actions []map[string]any) ([]string, string) {
	var routing []map[string]any
	for _, action := range actions {
		if action["actionType"] == "routeToOtherTeam" {
			routing = append(routing, action)
		}
	}
	if len(routing) == 0 {
		return []string{}, ""
	}
	if len(routing) > 1 {
		return nil, "Only one route-to-other-team action is allowed per rule"
	}
	destinationTeam, _ := routing[0]["destinationTeam"].(string)
	destinationIntegration, _ := routing[0]["destinationIntegration"].(string)
	if destinationTeam == "" {
		return nil, "Destination team is required for routing action"
	}
	if destinationIntegration == "" {
		return nil, "Destination integration is required for routing action"
	}
	for _, action := range actions {
		if !slices.Contains([]any{"routeToOtherTeam", "severity", "priority"}, action["actionType"]) {
			return nil, "Only severity and priority actions are allowed alongside routing"
		}
	}
	fake.mutex.Lock()
	integration, found := fake.integrations[destinationIntegration]
	fake.mutex.Unlock()
	if !found || !slices.Contains(integration.Teams, destinationTeam) {
		return nil, "Destination integration does not belong to the selected team"
	}
	return []string{destinationTeam}, ""
}

// unpopulatedDocument is the document as create and update return it:
// references are plain ids.
func (fake *fakeSpike) unpopulatedDocument(stored *fakeRule) map[string]any {
	document := map[string]any{
		"_id":             stored.ID,
		"enabled":         stored.Enabled,
		"allIntegrations": stored.AllIntegrations,
		"archive":         stored.Archived,
		"org":             stored.Org,
		"teams":           nonNil(stored.Teams),
		"integrations":    nonNil(stored.Integrations),
		"services":        nonNil(stored.Services),
		"routesToTeams":   nonNil(stored.RoutesToTeams),
		"escalations":     []any{nil},
		"users":           []any{nil},
		"createdBy":       nil,
		"conditions":      stored.Conditions,
		"actions":         stored.Actions,
		"branches":        stored.answeredBranches(),
		"__v":             stored.Version,
	}
	if stored.Name != nil {
		document["name"] = *stored.Name
	}
	if stored.Description != nil {
		document["desc"] = *stored.Description
	}
	if fake.answersNoBranches {
		delete(document, "branches")
	}
	return document
}

// populatedDocument is the document as GET returns it: teams, integrations
// and services are populated, references to deleted documents are dropped, and
// actions carry display names.
func (fake *fakeSpike) populatedDocument(stored fakeRule) map[string]any {
	document := fake.unpopulatedDocument(&stored)

	// Team lookups resolve ids regardless of organisation.
	var teams []map[string]any
	for _, teamID := range stored.Teams {
		if teamID == spiketest.ForeignTeamID {
			teams = append(teams, map[string]any{"_id": teamID, "name": spiketest.ForeignTeamName, "uid": spiketest.ForeignTeamUID})
		}
		for _, team := range fake.Teams() {
			if team.ID == teamID {
				teams = append(teams, map[string]any{"_id": team.ID, "name": team.Name, "uid": team.UID})
			}
		}
	}
	document["teams"] = nonNilMaps(teams)

	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	var integrations []map[string]any
	for _, integrationID := range stored.Integrations {
		if integration, found := fake.integrations[integrationID]; found {
			integrations = append(integrations, map[string]any{
				"_id": integrationID, "name": "Integration", "token": "secret-ingestion-token",
				"basicAuth": map[string]any{"password": "secret"}, "teams": integration.Teams,
				"archive": integration.Archived,
			})
		}
	}
	document["integrations"] = nonNilMaps(integrations)

	var services []map[string]any
	for _, serviceID := range stored.Services {
		if _, found := fake.services[serviceID]; found {
			services = append(services, map[string]any{"_id": serviceID, "name": "Service"})
		}
	}
	document["services"] = nonNilMaps(services)

	document["actions"] = fake.withDisplayNames(stored.Actions)
	branches := stored.answeredBranches()
	for _, branch := range branches {
		branch["actions"] = fake.withDisplayNames(branch["actions"].(json.RawMessage))
	}
	document["branches"] = branches
	if fake.answersNoBranches {
		delete(document, "branches")
	}
	return document
}

// withDisplayNames injects the display names Spike's read adds to actions.
func (fake *fakeSpike) withDisplayNames(rawActions json.RawMessage) json.RawMessage {
	var actions []map[string]any
	if json.Unmarshal(rawActions, &actions) != nil {
		return rawActions
	}
	for _, action := range actions {
		switch action["actionType"] {
		case "reassignIncident":
			if userID, _ := action["user"].(string); fake.MemberName(userID) != "" {
				action["name"] = fake.MemberName(userID)
			}
		case "changeEscalation", "outboundWebhook":
			action["name"] = "Display name"
		case "routeToOtherTeam":
			action["destinationTeamName"] = "Payments"
			action["destinationIntegrationName"] = "Integration"
		}
	}
	encoded, _ := json.Marshal(actions)
	return encoded
}

// ---------------------------------------------------------------------------
// lookups made before writing

// readIntegration mirrors Spike's integration read: scoped to this
// organisation, archived hidden.
func (fake *fakeSpike) readIntegration(w http.ResponseWriter, r *http.Request) {
	integrationID := r.PathValue("id")
	fake.mutex.Lock()
	integration, found := fake.integrations[integrationID]
	fake.mutex.Unlock()
	if !found || integration.Archived || integration.Org != spiketest.OrgID {
		spiketest.WriteError(w, http.StatusNotFound, "Integration not found")
		return
	}
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{
		"integration": map[string]any{
			"_id": integrationID, "token": "secret-ingestion-token", "teams": integration.Teams,
			"org": integration.Org, "webhookUrl": "https://hooks.spike.sh/secret-ingestion-token/push-events",
		},
	})
}

// readService mirrors Spike's service read for an _id: scoped to this
// organisation, archived included, and it fails without a valid x-team-id.
func (fake *fakeSpike) readService(w http.ResponseWriter, r *http.Request) {
	if !fake.HasTeam(spiketest.TeamHeader(r)) {
		spiketest.WriteError(w, http.StatusInternalServerError, "Cannot read properties of undefined (reading 'uid')")
		return
	}
	serviceID := r.PathValue("id")
	fake.mutex.Lock()
	service, found := fake.services[serviceID]
	fake.mutex.Unlock()
	if !found || service.Org != spiketest.OrgID {
		spiketest.WriteError(w, http.StatusNotFound, "No such service found")
		return
	}
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{
		"service": map[string]any{"_id": serviceID, "archive": service.Archived, "teams": service.Teams},
		"org":     map[string]any{"_id": spiketest.OrgID, "name": spiketest.OrgName},
	})
}

// readEscalationPolicy mirrors Spike's escalation read.
func (fake *fakeSpike) readEscalationPolicy(w http.ResponseWriter, r *http.Request) {
	escalationID := r.PathValue("id")
	fake.mutex.Lock()
	live := fake.escalations[escalationID]
	fake.mutex.Unlock()
	if !live {
		spiketest.WriteRender404(w)
		return
	}
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{
		"escalation": map[string]any{"_id": escalationID, "name": "Primary"}, "integrations": []any{},
	})
}

// readSchedule mirrors Spike's on-call schedule read by id. It is scoped to
// the organisation, answers 200 with an empty record for a schedule it does
// not have, and returns an archived schedule flagged removed.
func (fake *fakeSpike) readSchedule(w http.ResponseWriter, r *http.Request) {
	scheduleID := r.PathValue("id")
	fake.mutex.Lock()
	teams, exists := fake.schedules[scheduleID]
	archived := fake.archivedSchedules[scheduleID]
	fake.mutex.Unlock()
	if !exists {
		spiketest.WriteJSON(w, http.StatusOK, map[string]any{"oncall": map[string]any{}})
		return
	}
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{"oncall": map[string]any{
		"_id": scheduleID, "name": "Primary rota", "teams": teams, "removed": archived,
	}})
}

// readOutboundWebhook mirrors Spike's outbound webhook read: it matches the
// webhook to the x-team-id team, leaves the organisation check to the caller,
// and fails without a team.
func (fake *fakeSpike) readOutboundWebhook(w http.ResponseWriter, r *http.Request) {
	teamID := spiketest.TeamHeader(r)
	if !fake.HasTeam(teamID) {
		spiketest.WriteError(w, http.StatusInternalServerError, "Cannot read properties of undefined (reading '_id')")
		return
	}
	webhookID := r.PathValue("id")
	fake.mutex.Lock()
	webhook, found := fake.webhooks[webhookID]
	fake.mutex.Unlock()
	if !found || !slices.Contains(webhook.Teams, teamID) {
		spiketest.WriteRender404(w)
		return
	}
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{
		"outboundIntegration": map[string]any{
			"_id": webhookID, "org": webhook.Org, "teams": webhook.Teams,
			"metadata": map[string]any{"headers": map[string]string{"Authorization": "secret"}},
		},
	})
}

// ---------------------------------------------------------------------------
// helpers

// writeCastError is what a malformed id becomes in Spike's global error
// handler.
func writeCastError(w http.ResponseWriter, value string) {
	spiketest.WriteError(w, http.StatusInternalServerError,
		`Cast to ObjectId failed for value "`+value+`" (type string) at path "_id" for model "AlertConfig"`)
}

// javaScriptTrim is String.prototype.trim, which Spike applies to name. Go's
// strings.TrimSpace differs: it also strips U+0085 and keeps U+FEFF.
func javaScriptTrim(value string) string {
	return strings.TrimFunc(value, isJavaScriptWhitespace)
}

func isJavaScriptWhitespace(character rune) bool {
	const nextLine, byteOrderMark = 0x0085, 0xFEFF
	switch character {
	case nextLine:
		return false
	case byteOrderMark:
		return true
	}
	return unicode.IsSpace(character)
}

func lowercased(values []string) []string {
	lowered := make([]string, 0, len(values))
	for _, value := range values {
		lowered = append(lowered, strings.ToLower(value))
	}
	return lowered
}

func unique(values []string) []string {
	var kept []string
	for _, value := range values {
		if !slices.Contains(kept, value) {
			kept = append(kept, value)
		}
	}
	return nonNil(kept)
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func nonNilMaps(values []map[string]any) []map[string]any {
	if values == nil {
		return []map[string]any{}
	}
	return values
}
