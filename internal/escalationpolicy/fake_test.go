package escalationpolicy

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// fakeEscalationAPI adds Spike's escalation-policy routes to a
// spiketest.Server. It reproduces what the Spike API does on the API-key path,
// including the quirks the provider has to route around:
//
//   - create takes its team from x-team-id only and answers the bare
//     document; GET wraps it in {escalation} and renames nothing else;
//   - "escalation" in, "escalate" out; intervals clamped to "1".."10000"
//     except "0", which is stored untouched; user and schedule labels stamped;
//   - desc written only when the key is present; name and delay reset when
//     omitted; teams replaced on update;
//   - GET answers 404 {not_found:true} for archived policies, recomputes
//     issues, and masks legacy private Slack channels;
//   - archive needs an x-team-id the policy is in (500 without, 404 with
//     another), 409 without a code when already archived, 409
//     ESCALATION_IN_USE listing blockers, and repoints them to a replacement;
//   - a malformed id is a 500 CastError, never a 404;
//   - a step may alert a whole team only if it is one of the policy's teams
//     (TEAM_TARGET_NOT_POLICY_TEAM, TEAM_TARGET_NOT_FOUND), and not on phone,
//     SMS or WhatsApp above the member cap (TEAM_TARGET_TOO_LARGE); it may page
//     a person only from the policy's teams (USER_NOT_IN_POLICY_TEAM) and a
//     schedule only if it exists (TARGET_NOT_FOUND), except the people and
//     schedules the stored policy already pages;
//   - a schedule alarm may carry a mode (everyone, round-robin or position) and,
//     with mode "position" only, a whole 0-based position; any other target
//     carrying either is refused. Both are stored as sent and never filled in,
//     and GET adds positionLabel and positionExists to every position alarm.
//
// It can also stand behind a misbehaving proxy for one request, answering an
// HTML 404 that says nothing about the policy.
type fakeEscalationAPI struct {
	server *spiketest.Server

	mutex     sync.Mutex
	policies  map[string]*fakePolicy
	schedules map[string]string
	// schedulePositions is how many positions a schedule's busiest layer has;
	// a schedule missing here has one.
	schedulePositions map[string]int
	integrations      []*fakeBlocker
	alertRules        []*fakeBlocker
	createdCount      int

	// maxTeamMembers is the phone, SMS and WhatsApp cap on a team alarm.
	maxTeamMembers int

	failNextCreateAfterSave            bool
	archiveConcurrentlyWithNextArchive bool
	moveToTeamWithNextArchive          string
	answerNextRequestFromProxy         bool
}

// fakePolicy is a stored Escalation document.
type fakePolicy struct {
	ID          string
	Name        string
	Description *string
	Delay       int64
	// Steps is the stored escalate array, kept as generic JSON exactly like
	// Spike's schemaless field.
	Steps       []any
	TeamIDs     []string
	Archived    bool
	CreatedUser string
	createdRank int
}

// fakeBlocker is an integration or alert rule that routes to a policy.
type fakeBlocker struct {
	ID       string
	Name     string
	Token    string
	PolicyID string
}

// primaryScheduleName is the on-call schedule every fake knows about.
const primaryScheduleName = "Primary rotation"

func newFakeEscalationAPI(t testing.TB, server *spiketest.Server) *fakeEscalationAPI {
	t.Helper()
	fake := &fakeEscalationAPI{
		server:            server,
		policies:          map[string]*fakePolicy{},
		schedules:         map[string]string{},
		schedulePositions: map[string]int{},
		maxTeamMembers:    50,
	}
	server.Handle("POST /escalations/create", fake.create)
	server.Handle("GET /escalations/dropdown", fake.dropdown)
	server.Handle("GET /escalations/{id}", fake.read)
	server.Handle("PUT /escalations/{id}/update", fake.update)
	server.Handle("POST /escalations/{id}/archive", fake.archive)
	return fake
}

// --- routes ---------------------------------------------------------------

func (fake *fakeEscalationAPI) create(w http.ResponseWriter, r *http.Request) {
	var body map[string]json.RawMessage
	if err := spiketest.DecodeBody(r, &body); err != nil {
		spiketest.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	fake.mutex.Lock()
	defer fake.mutex.Unlock()

	teamID := spiketest.TeamHeader(r)
	if !fake.server.TeamExistsAnywhere(teamID) {
		spiketest.WriteError(w, http.StatusBadRequest, "Team is required")
		return
	}

	steps, status, message := fake.stepsFromBody(body)
	if status != http.StatusOK {
		spiketest.WriteError(w, status, message)
		return
	}
	if refusal := fake.refuseTargets(steps, []string{teamID}, nil); refusal != nil {
		refusal.write(w)
		return
	}

	fake.createdCount++
	policy := &fakePolicy{
		ID:          fake.server.NewID(),
		Name:        nameOrUntitled(body["name"]),
		Delay:       parseIntOrZero(body["delay"]),
		Steps:       steps,
		TeamIDs:     []string{teamID}, // body teams are ignored on create
		createdRank: fake.createdCount,
	}
	if description, present := body["desc"]; present {
		policy.Description = descriptionFromJSON(description)
	}
	fake.policies[policy.ID] = policy

	if fake.failNextCreateAfterSave {
		// The policy is saved; the post-save work then fails.
		fake.failNextCreateAfterSave = false
		spiketest.WriteError(w, http.StatusInternalServerError, "Cannot read properties of undefined (reading 'email')")
		return
	}
	spiketest.WriteJSON(w, http.StatusOK, fake.document(policy))
}

func (fake *fakeEscalationAPI) read(w http.ResponseWriter, r *http.Request) {
	if fake.answeredByProxy(w) {
		return
	}
	policyID := r.PathValue("id")
	if !validators.IsObjectID(policyID) {
		writeCastError(w, policyID)
		return
	}

	fake.mutex.Lock()
	defer fake.mutex.Unlock()

	policy, exists := fake.policies[policyID]
	if !exists || policy.Archived {
		spiketest.WriteRender404(w)
		return
	}

	document := fake.document(policy)
	delete(document, "__v")
	delete(document, "teamEmails")
	document["escalate"] = fake.describePositionAlarms(fake.maskPrivateSlackChannels(policy))
	document["issues"] = fake.issuesOf(policy)

	var integrations []map[string]any
	for _, integration := range fake.blockersOf(fake.integrations, policyID) {
		integrations = append(integrations, map[string]any{
			"_id": integration.ID, "name": integration.Name, "customName": nil, "slug": "custom",
			"token": integration.Token, "teams": policy.TeamIDs,
		})
	}
	var alertRules []map[string]any
	for _, rule := range fake.blockersOf(fake.alertRules, policyID) {
		alertRules = append(alertRules, map[string]any{"_id": rule.ID, "name": rule.Name})
	}

	spiketest.WriteJSON(w, http.StatusOK, map[string]any{
		"escalation": document, "integrations": integrations, "isPinned": false, "alertRules": alertRules,
	})
}

func (fake *fakeEscalationAPI) update(w http.ResponseWriter, r *http.Request) {
	if fake.answeredByProxy(w) {
		return
	}
	policyID := r.PathValue("id")
	if !validators.IsObjectID(policyID) {
		writeCastError(w, policyID)
		return
	}
	var body map[string]json.RawMessage
	if err := spiketest.DecodeBody(r, &body); err != nil {
		spiketest.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	fake.mutex.Lock()
	defer fake.mutex.Unlock()

	policy, exists := fake.policies[policyID]
	if !exists || policy.Archived {
		spiketest.WriteError(w, http.StatusNotFound, "No such escalation found")
		return
	}

	// Everything is validated before anything is written.
	steps, status, message := fake.stepsFromBody(body)
	if status != http.StatusOK {
		spiketest.WriteError(w, status, message)
		return
	}
	replacedTeamIDs, malformedTeamID := teamIDsFromBody(body["teams"])
	addedTeamIDs, malformedAddedTeamID := teamIDsFromBody(body["addTeams"])
	for _, malformed := range []string{malformedTeamID, malformedAddedTeamID} {
		if malformed != "" {
			writeCastError(w, malformed)
			return
		}
	}
	teamsAfterSave := slices.Clone(policy.TeamIDs)
	if _, present := body["teams"]; present {
		teamsAfterSave = replacedTeamIDs
	}
	teamsAfterSave = append(teamsAfterSave, addedTeamIDs...)
	if refusal := fake.refuseTargets(steps, teamsAfterSave, policy.Steps); refusal != nil {
		refusal.write(w)
		return
	}

	policy.Name = nameOrUntitled(body["name"])
	if description, present := body["desc"]; present {
		policy.Description = descriptionFromJSON(description)
	}
	policy.Delay = parseIntOrZero(body["delay"])
	policy.Steps = steps
	if _, present := body["teams"]; present {
		policy.TeamIDs = []string{}
		for _, teamID := range replacedTeamIDs {
			if !slices.Contains(policy.TeamIDs, teamID) {
				policy.TeamIDs = append(policy.TeamIDs, teamID)
			}
		}
	}
	for _, teamID := range addedTeamIDs {
		if !slices.Contains(policy.TeamIDs, teamID) {
			policy.TeamIDs = append(policy.TeamIDs, teamID)
		}
	}
	spiketest.WriteJSON(w, http.StatusOK, fake.document(policy))
}

// teamIDsFromBody decodes body.teams or body.addTeams. Spike validates neither
// beyond the ObjectId cast, so the first malformed id is returned to be
// answered with a CastError.
func teamIDsFromBody(raw json.RawMessage) (teamIDs []string, malformedTeamID string) {
	if len(raw) == 0 {
		return nil, ""
	}
	if err := json.Unmarshal(raw, &teamIDs); err != nil {
		return nil, string(raw)
	}
	for _, teamID := range teamIDs {
		if !validators.IsObjectID(teamID) {
			return nil, teamID
		}
	}
	return teamIDs, ""
}

func (fake *fakeEscalationAPI) archive(w http.ResponseWriter, r *http.Request) {
	if fake.answeredByProxy(w) {
		return
	}
	policyID := r.PathValue("id")
	if !validators.IsObjectID(policyID) {
		writeCastError(w, policyID)
		return
	}
	var body struct {
		ReplacementPolicyID string `json:"replacementEscalationId"`
	}
	_ = spiketest.DecodeBody(r, &body)

	fake.mutex.Lock()
	defer fake.mutex.Unlock()

	teamID := spiketest.TeamHeader(r)
	if !fake.server.TeamExistsAnywhere(teamID) {
		// A missing team header is a server error.
		spiketest.WriteError(w, http.StatusInternalServerError, "Cannot read properties of undefined (reading '_id')")
		return
	}

	policy, exists := fake.policies[policyID]
	if exists && fake.moveToTeamWithNextArchive != "" {
		// Someone moved it in the dashboard a moment before this request.
		policy.TeamIDs = []string{fake.moveToTeamWithNextArchive}
		fake.moveToTeamWithNextArchive = ""
	}
	if !exists || !slices.Contains(policy.TeamIDs, teamID) {
		spiketest.WriteError(w, http.StatusNotFound, "No such escalation found")
		return
	}
	if fake.archiveConcurrentlyWithNextArchive {
		// Someone archived it in the dashboard a moment before this request.
		fake.archiveConcurrentlyWithNextArchive = false
		policy.Archived = true
	}
	if policy.Archived {
		spiketest.WriteError(w, http.StatusConflict, "This escalation is already archived")
		return
	}

	if body.ReplacementPolicyID != "" {
		fake.archiveWithReplacement(w, policy, teamID, body.ReplacementPolicyID)
		return
	}

	integrations := fake.blockersOf(fake.integrations, policyID)
	alertRules := fake.blockersOf(fake.alertRules, policyID)
	if len(integrations) > 0 || len(alertRules) > 0 {
		blockingIntegrations := []map[string]any{}
		for _, integration := range integrations {
			blockingIntegrations = append(blockingIntegrations,
				map[string]any{"_id": integration.ID, "token": integration.Token, "name": integration.Name})
		}
		blockingRules := []map[string]any{}
		for _, rule := range alertRules {
			blockingRules = append(blockingRules, map[string]any{"_id": rule.ID, "name": rule.Name})
		}
		spiketest.WriteJSON(w, http.StatusConflict, map[string]any{
			"code": escalationInUseCode, "integrations": blockingIntegrations, "alertRules": blockingRules,
		})
		return
	}

	policy.Archived = true
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{"archived": true, "reassignedIntegrations": 0, "reassignedRules": 0})
}

// archiveWithReplacement moves the policy's integrations and alert rules to
// the replacement, then archives the policy, refusing an invalid replacement.
func (fake *fakeEscalationAPI) archiveWithReplacement(w http.ResponseWriter, policy *fakePolicy, teamID, replacementID string) {
	if replacementID == policy.ID {
		spiketest.WriteError(w, http.StatusBadRequest, "Replacement escalation cannot be the same as the one being archived")
		return
	}
	replacement, exists := fake.policies[replacementID]
	if !exists || !slices.Contains(replacement.TeamIDs, teamID) {
		spiketest.WriteError(w, http.StatusBadRequest, "Replacement escalation not found")
		return
	}
	if replacement.Archived {
		spiketest.WriteError(w, http.StatusBadRequest, "Replacement escalation is archived")
		return
	}

	reassignedIntegrations := fake.blockersOf(fake.integrations, policy.ID)
	reassignedRules := fake.blockersOf(fake.alertRules, policy.ID)
	for _, blocker := range append(reassignedIntegrations, reassignedRules...) {
		blocker.PolicyID = replacementID
	}
	policy.Archived = true
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{
		"archived": true, "reassignedIntegrations": len(reassignedIntegrations), "reassignedRules": len(reassignedRules),
	})
}

// dropdown is the name-search route with pagination.
func (fake *fakeEscalationAPI) dropdown(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	teamID := query.Get("team")
	if teamID == "" {
		teamID = spiketest.TeamHeader(r)
	}
	if teamID != "" && !validators.IsObjectID(teamID) {
		writeCastError(w, teamID)
		return
	}

	perPage := 20
	if value, err := strconv.Atoi(query.Get("perPage")); err == nil {
		perPage = value
	}
	page := 1
	if value, err := strconv.Atoi(query.Get("page")); err == nil && value > 1 {
		page = value
	}

	fake.mutex.Lock()
	defer fake.mutex.Unlock()

	var matching []*fakePolicy
	search := strings.ToLower(query.Get("q"))
	for _, policy := range fake.policies {
		if policy.Archived || (teamID != "" && !slices.Contains(policy.TeamIDs, teamID)) {
			continue
		}
		if strings.Contains(strings.ToLower(policy.Name), search) {
			matching = append(matching, policy)
		}
	}
	sort.Slice(matching, func(i, j int) bool { return matching[i].createdRank > matching[j].createdRank })

	skip := (page - 1) * perPage
	results := []map[string]any{}
	for index := skip; index < len(matching) && index < skip+perPage; index++ {
		results = append(results, map[string]any{"_id": matching[index].ID, "name": matching[index].Name})
	}
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{
		"results": results,
		"pagination": map[string]any{
			"perPage": perPage, "page": page, "skip": skip, "total": len(matching),
			"pages": 0, "more": len(matching) > perPage*page,
		},
	})
}

// answeredByProxy plays a proxy in front of Spike that answers one request
// with its own HTML 404 page, when a test asked for it.
func (fake *fakeEscalationAPI) answeredByProxy(w http.ResponseWriter) bool {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	if !fake.answerNextRequestFromProxy {
		return false
	}
	fake.answerNextRequestFromProxy = false
	w.Header().Set("Content-Type", "text/html")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte("<html><body><h1>404 Not Found</h1><p>nginx</p></body></html>"))
	return true
}

// --- handler behaviour ----------------------------------------------------

// stepsFromBody validates and normalises body.escalation the way create and
// update do. It returns 200 when the steps are acceptable.
func (fake *fakeEscalationAPI) stepsFromBody(body map[string]json.RawMessage) ([]any, int, string) {
	raw := body["escalation"]
	var encoded string
	if json.Unmarshal(raw, &encoded) == nil {
		raw = json.RawMessage(encoded) // escalation may be a JSON string
	}
	var steps []any
	if json.Unmarshal(raw, &steps) != nil || len(steps) == 0 {
		return nil, http.StatusBadRequest, "Escalation is required"
	}

	for _, step := range steps {
		alarms, isArray := step.([]any)
		if !isArray {
			return nil, http.StatusInternalServerError, "this.body.escalation is not iterable"
		}
		for _, alarmValue := range alarms {
			alarm, isObject := alarmValue.(map[string]any)
			if !isObject {
				return nil, http.StatusInternalServerError, "Cannot read properties of null (reading 'via')"
			}
			if !isTruthy(alarm["via"]) {
				return nil, http.StatusBadRequest, "Select alarm via integration"
			}
			if isMessagingVia(alarm["via"]) {
				if carriesOncallChoice(alarm) || carriesOncallChoice(alarm["channel"]) || carriesOncallChoice(alarm["oncall"]) {
					return nil, http.StatusBadRequest, modeNotAllowedMessage
				}
				continue
			}
			_, namesTeam := alarm["team"].(map[string]any)
			_, namesUser := alarm["user"].(map[string]any)
			_, namesSchedule := alarm["oncall"].(map[string]any)
			if namesTeam && (namesUser || namesSchedule) {
				return nil, http.StatusBadRequest, "An alarm in step 1 names a team and another recipient; " +
					"an alarm pages one user, on-call schedule or team"
			}
			if !hasObjectIDField(alarm["user"]) && !hasObjectIDField(alarm["oncall"]) && !hasObjectIDField(alarm["team"]) {
				return nil, http.StatusBadRequest, "Unable to set user on alarm"
			}
			if message := refuseOncallChoice(alarm); message != "" {
				return nil, http.StatusBadRequest, message
			}
		}
	}

	for _, step := range steps {
		for _, alarmValue := range step.([]any) {
			alarm := alarmValue.(map[string]any)
			clampInterval(alarm)
			fake.stampLabels(alarm)
		}
	}
	return steps, http.StatusOK, ""
}

// stampLabels writes the display labels Spike derives from the ids. Unknown
// ids are stored silently.
func (fake *fakeEscalationAPI) stampLabels(alarm map[string]any) {
	if isMessagingVia(alarm["via"]) {
		return
	}
	if user, isObject := alarm["user"].(map[string]any); isObject {
		if name := fake.server.MemberName(fmt.Sprint(user["id"])); name != "" {
			user["value"] = name
		}
		return
	}
	if schedule, isObject := alarm["oncall"].(map[string]any); isObject {
		if name, exists := fake.schedules[fmt.Sprint(schedule["id"])]; exists {
			schedule["value"] = name
		}
		return
	}
	if team, isObject := alarm["team"].(map[string]any); isObject {
		for _, known := range fake.server.Teams() {
			if known.ID == fmt.Sprint(team["id"]) {
				team["value"] = known.Name
			}
		}
	}
}

// fakeRefusal is a typed 4xx: a message and the code a client branches on.
type fakeRefusal struct {
	status  int
	message string
	code    string
}

func (refusal *fakeRefusal) write(w http.ResponseWriter) {
	spiketest.WriteJSON(w, refusal.status, map[string]any{"message": refusal.message, "code": refusal.code})
}

// refuseTargets applies Spike's save-time rules for whom a step may page,
// given the teams the policy has after the save and the steps it had before.
// People and schedules the stored steps already page are kept as they are.
func (fake *fakeEscalationAPI) refuseTargets(steps []any, policyTeamIDs []string, storedSteps []any) *fakeRefusal {
	alreadyPaged := map[string]bool{}
	for _, step := range storedSteps {
		alarms, _ := step.([]any)
		for _, alarmValue := range alarms {
			alarm, _ := alarmValue.(map[string]any)
			for _, key := range []string{"user", "oncall"} {
				if reference, isObject := alarm[key].(map[string]any); isObject {
					alreadyPaged[fmt.Sprint(reference["id"])] = true
				}
			}
		}
	}

	policyMembers := map[string]bool{}
	for _, team := range fake.server.Teams() {
		if slices.Contains(policyTeamIDs, team.ID) {
			for _, userID := range team.Users {
				policyMembers[userID] = fake.server.IsActiveMember(userID)
			}
		}
	}

	for _, step := range steps {
		for _, alarmValue := range step.([]any) {
			alarm := alarmValue.(map[string]any)
			if team, isObject := alarm["team"].(map[string]any); isObject {
				if refusal := fake.refuseTeamAlarm(fmt.Sprint(team["id"]), fmt.Sprint(alarm["via"]), policyTeamIDs); refusal != nil {
					return refusal
				}
			}
			if user, isObject := alarm["user"].(map[string]any); isObject {
				userID := fmt.Sprint(user["id"])
				if !alreadyPaged[userID] && !policyMembers[userID] {
					name := fake.server.MemberName(userID)
					if name == "" {
						name = userID
					}
					return &fakeRefusal{status: http.StatusBadRequest, code: userNotInPolicyTeamCode, message: fmt.Sprintf(
						`"%s" is not a member of this escalation policy's team; a step can page a person directly `+
							`only from the policy's own teams`, name)}
				}
			}
			if schedule, isObject := alarm["oncall"].(map[string]any); isObject {
				scheduleID := fmt.Sprint(schedule["id"])
				if _, exists := fake.schedules[scheduleID]; !exists && !alreadyPaged[scheduleID] {
					return &fakeRefusal{status: http.StatusNotFound, code: oncallTargetNotFoundCode,
						message: fmt.Sprintf("No on-call schedule %s exists in this organisation", scheduleID)}
				}
			}
		}
	}
	return nil
}

// refuseTeamAlarm applies Spike's team alarm rules: one of the policy's teams,
// and no more active members than the cap on phone, SMS and WhatsApp.
func (fake *fakeEscalationAPI) refuseTeamAlarm(teamID, via string, policyTeamIDs []string) *fakeRefusal {
	for _, team := range fake.server.Teams() {
		if team.ID != teamID {
			continue
		}
		if !slices.Contains(policyTeamIDs, teamID) {
			return &fakeRefusal{status: http.StatusBadRequest, code: teamTargetNotPolicyTeamCode, message: fmt.Sprintf(
				`Team "%s" is not a team this escalation policy belongs to; a step can alert everyone only in `+
					`the policy's own teams`, team.Name)}
		}
		activeMembers := 0
		for _, userID := range team.Users {
			if fake.server.IsActiveMember(userID) {
				activeMembers++
			}
		}
		if slices.Contains([]string{viaPhone, viaSMS, viaWhatsApp}, via) && activeMembers > fake.maxTeamMembers {
			return &fakeRefusal{status: http.StatusBadRequest, code: teamTargetTooLargeCode, message: fmt.Sprintf(
				`Team "%s" has %d active members; a %s alarm can page a team of at most %d`,
				team.Name, activeMembers, via, fake.maxTeamMembers)}
		}
		return nil
	}
	return &fakeRefusal{status: http.StatusBadRequest, code: teamTargetNotFoundCode,
		message: fmt.Sprintf("No team %s exists in this organisation", teamID)}
}

// clampInterval reproduces Spike's interval handling: a truthy interval other
// than "0" is parsed, clamped to 1..10000 and stored as a string; "NaN" when
// unparsable.
func clampInterval(alarm map[string]any) {
	interval := alarm["interval"]
	if !isTruthy(interval) || interval == "0" {
		return
	}
	minutes, parsed := parseIntLikeJavaScript(interval)
	if !parsed {
		alarm["interval"] = "NaN"
		return
	}
	alarm["interval"] = strconv.FormatInt(max(1, min(minutes, 10000)), 10)
}

// maskPrivateSlackChannels reproduces Spike's API-key behaviour: the viewer
// has no Slack identity, so the creator's name masks the channel.
func (fake *fakeEscalationAPI) maskPrivateSlackChannels(policy *fakePolicy) []any {
	steps := copySteps(policy.Steps)
	for _, step := range steps {
		alarms, _ := step.([]any)
		for _, alarmValue := range alarms {
			alarm, _ := alarmValue.(map[string]any)
			channel, isObject := alarm["channel"].(map[string]any)
			if alarm["via"] != viaSlack || !isObject || !isTruthy(channel["isPrivate"]) {
				continue
			}
			maskedName := "Private channel"
			if creator := fake.server.MemberName(policy.CreatedUser); creator != "" {
				maskedName = strings.Fields(creator)[0] + "'s private channel"
			}
			alarm["channel"] = map[string]any{
				"id": channel["id"], "value": maskedName, "isPrivate": true, "isUserPartOfChannel": false,
				"originalName": channel["value"], "originalId": channel["id"],
			}
		}
	}
	return steps
}

// issuesOf recomputes "needs attention": users outside the policy's teams and
// schedules Spike does not know.
func (fake *fakeEscalationAPI) issuesOf(policy *fakePolicy) []map[string]any {
	teamMembers := map[string]bool{}
	for _, team := range fake.server.Teams() {
		if slices.Contains(policy.TeamIDs, team.ID) {
			for _, userID := range team.Users {
				teamMembers[userID] = true
			}
		}
	}

	issues := []map[string]any{}
	alarmCount := 0
	for stepIndex, step := range policy.Steps {
		alarms, _ := step.([]any)
		for _, alarmValue := range alarms {
			alarmCount++
			alarm, _ := alarmValue.(map[string]any)
			if user, isObject := alarm["user"].(map[string]any); isObject && !teamMembers[fmt.Sprint(user["id"])] {
				issues = append(issues, map[string]any{
					"code": "USER_REMOVED", "stepIndex": stepIndex, "targetId": user["id"],
					"message": fmt.Sprintf("Step %d → %v was removed from the team", stepIndex+1, user["value"]),
				})
			}
			if schedule, isObject := alarm["oncall"].(map[string]any); isObject {
				if _, exists := fake.schedules[fmt.Sprint(schedule["id"])]; !exists {
					issues = append(issues, map[string]any{
						"code": "ONCALL_DELETED", "stepIndex": stepIndex, "targetId": schedule["id"],
						"message": fmt.Sprintf("Step %d → on-call 'Unnamed' was deleted", stepIndex+1),
					})
				}
			}
		}
	}
	if alarmCount == 0 {
		return []map[string]any{{"code": "NO_ALERTS", "message": "No alerts configured"}}
	}
	return issues
}

// document is the stored policy as JSON. Create and update answer it bare,
// with __v and teamEmails, and with the stale stored issues.
func (fake *fakeEscalationAPI) document(policy *fakePolicy) map[string]any {
	var description any
	if policy.Description != nil {
		description = *policy.Description
	}
	return map[string]any{
		"_id": policy.ID, "name": policy.Name, "desc": description, "delay": policy.Delay,
		"escalate": copySteps(policy.Steps), "teams": policy.TeamIDs, "archive": policy.Archived,
		"org": spiketest.OrgID, "issues": []any{}, "services": []any{}, "teamIds": []any{}, "oncalls": []any{},
		"teamEmails": []any{}, "__v": 0,
	}
}

func (fake *fakeEscalationAPI) blockersOf(blockers []*fakeBlocker, policyID string) []*fakeBlocker {
	var pointing []*fakeBlocker
	for _, blocker := range blockers {
		if blocker.PolicyID == policyID {
			pointing = append(pointing, blocker)
		}
	}
	return pointing
}

// --- test controls --------------------------------------------------------

// seedPolicy stores a policy as another client (the dashboard, MCP, an old
// release) would have written it, and returns its id.
func (fake *fakeEscalationAPI) seedPolicy(t testing.TB, policy fakePolicy, stepsJSON string) string {
	t.Helper()
	if err := json.Unmarshal([]byte(stepsJSON), &policy.Steps); err != nil {
		t.Fatalf("seed steps: %v", err)
	}
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.createdCount++
	policy.ID = fake.server.NewID()
	policy.createdRank = fake.createdCount
	fake.policies[policy.ID] = &policy
	return policy.ID
}

// addSchedule registers an on-call schedule and returns its id.
func (fake *fakeEscalationAPI) addSchedule(name string) string {
	scheduleID := fake.server.NewID()
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.schedules[scheduleID] = name
	return scheduleID
}

// addIntegration points a new integration at a policy.
func (fake *fakeEscalationAPI) addIntegration(policyID, name string) {
	integrationID := fake.server.NewID()
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.integrations = append(fake.integrations, &fakeBlocker{
		ID: integrationID, Name: name, Token: "secret-token-" + integrationID, PolicyID: policyID,
	})
}

// addAlertRule points a new alert rule's changeEscalation action at a policy.
func (fake *fakeEscalationAPI) addAlertRule(policyID, name string) {
	ruleID := fake.server.NewID()
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.alertRules = append(fake.alertRules, &fakeBlocker{ID: ruleID, Name: name, PolicyID: policyID})
}

// policyIDsRoutedBy returns the policy each integration and rule points at.
func (fake *fakeEscalationAPI) policyIDsRoutedBy() []string {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	var policyIDs []string
	for _, blocker := range append(append([]*fakeBlocker{}, fake.integrations...), fake.alertRules...) {
		policyIDs = append(policyIDs, blocker.PolicyID)
	}
	return policyIDs
}

// archiveOutOfBand archives a policy as the dashboard would.
func (fake *fakeEscalationAPI) archiveOutOfBand(policyID string) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.policies[policyID].Archived = true
}

// moveToTeam moves a policy to another team as the dashboard would.
func (fake *fakeEscalationAPI) moveToTeam(policyID, teamID string) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.policies[policyID].TeamIDs = []string{teamID}
}

// deleteTeam deletes a team the way Spike does: policies it owned alone are
// archived, shared ones lose the team.
func (fake *fakeEscalationAPI) deleteTeam(teamID string) {
	fake.server.DeleteTeam(teamID)
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	for _, policy := range fake.policies {
		if slices.Equal(policy.TeamIDs, []string{teamID}) {
			policy.Archived = true
		}
		policy.TeamIDs = slices.DeleteFunc(policy.TeamIDs, func(id string) bool { return id == teamID })
	}
}

// failCreateAfterSaving makes the next create save the policy and then 500.
func (fake *fakeEscalationAPI) failCreateAfterSaving() {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.failNextCreateAfterSave = true
}

// archiveJustBeforeNextArchiveRequest makes the next archive request find
// its policy already archived, as if someone archived it in the dashboard
// between the provider's read and its archive.
func (fake *fakeEscalationAPI) archiveJustBeforeNextArchiveRequest() {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.archiveConcurrentlyWithNextArchive = true
}

// moveJustBeforeNextArchiveRequest makes the next archive request find its
// policy moved to teamID, as if someone moved it in the dashboard between the
// provider's read and its archive.
func (fake *fakeEscalationAPI) moveJustBeforeNextArchiveRequest(teamID string) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.moveToTeamWithNextArchive = teamID
}

// answerNextRequestWithProxy404 makes a proxy answer the next policy read,
// update or archive with an HTML 404 page instead of Spike.
func (fake *fakeEscalationAPI) answerNextRequestWithProxy404() {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.answerNextRequestFromProxy = true
}

// stored returns a copy of a stored policy.
func (fake *fakeEscalationAPI) stored(t testing.TB, policyID string) fakePolicy {
	t.Helper()
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	policy, exists := fake.policies[policyID]
	if !exists {
		t.Fatalf("no policy %s", policyID)
	}
	copied := *policy
	copied.Steps = copySteps(policy.Steps)
	copied.TeamIDs = slices.Clone(policy.TeamIDs)
	return copied
}

// storedAlarm returns one stored alarm of a policy.
func (fake *fakeEscalationAPI) storedAlarm(t testing.TB, policyID string, stepIndex, alarmIndex int) map[string]any {
	t.Helper()
	steps := fake.stored(t, policyID).Steps
	return steps[stepIndex].([]any)[alarmIndex].(map[string]any)
}

// activePolicyIDs lists the ids of policies that are not archived.
func (fake *fakeEscalationAPI) activePolicyIDs() []string {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	var policyIDs []string
	for policyID, policy := range fake.policies {
		if !policy.Archived {
			policyIDs = append(policyIDs, policyID)
		}
	}
	return policyIDs
}

// policyCount is how many policies exist, archived included.
func (fake *fakeEscalationAPI) policyCount() int {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	return len(fake.policies)
}

// --- JavaScript semantics -------------------------------------------------

// isTruthy is JavaScript truthiness for decoded JSON.
func isTruthy(value any) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case bool:
		return typed
	case float64:
		return typed != 0 && !math.IsNaN(typed)
	case string:
		return typed != ""
	default:
		return true
	}
}

// parseIntLikeJavaScript is parseInt(String(value), 10).
func parseIntLikeJavaScript(value any) (int64, bool) {
	text := strings.TrimSpace(fmt.Sprint(value))
	end := 0
	if end < len(text) && (text[end] == '-' || text[end] == '+') {
		end++
	}
	digitsStart := end
	for end < len(text) && text[end] >= '0' && text[end] <= '9' {
		end++
	}
	if end == digitsStart {
		return 0, false
	}
	parsed, err := strconv.ParseInt(text[:end], 10, 64)
	return parsed, err == nil
}

// parseIntOrZero is parseInt(value) || 0.
func parseIntOrZero(raw json.RawMessage) int64 {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return 0
	}
	parsed, ok := parseIntLikeJavaScript(value)
	if !ok {
		return 0
	}
	return parsed
}

// nameOrUntitled is `body.name || 'untitled'`.
func nameOrUntitled(raw json.RawMessage) string {
	var value any
	if json.Unmarshal(raw, &value) != nil || !isTruthy(value) {
		return "untitled"
	}
	return fmt.Sprint(value)
}

func descriptionFromJSON(raw json.RawMessage) *string {
	var description *string
	_ = json.Unmarshal(raw, &description)
	return description
}

func isMessagingVia(via any) bool {
	return via == viaSlack || via == viaMSTeams || via == viaDiscord
}

// hasObjectIDField is `_.isObject(x) && ObjectId.isValid(x.id)`.
func hasObjectIDField(value any) bool {
	object, isObject := value.(map[string]any)
	if !isObject {
		return false
	}
	id, isString := object["id"].(string)
	return isString && validators.IsObjectID(strings.ToLower(id))
}

func writeCastError(w http.ResponseWriter, value string) {
	spiketest.WriteError(w, http.StatusInternalServerError,
		fmt.Sprintf(`Cast to ObjectId failed for value "%s" (type string) at path "_id" for model "Escalation"`, value))
}

// The messages Spike refuses a schedule alarm's choice of whom to page with.
const (
	modeNotAllowedMessage    = "Only a schedule alert can choose who it pages; the alert in step 1 pages a person or a channel"
	invalidModeMessage       = "Choose who the schedule alert in step 1 pages: everyone on call, round robin or one position"
	invalidPositionMessage   = "Choose which position the schedule alert in step 1 pages"
	positionNeedsModeMessage = "A position can only be set when the schedule alert in step 1 pages one position"
)

// carriesOncallChoice reports an object with a mode or a position.
func carriesOncallChoice(value any) bool {
	object, isObject := value.(map[string]any)
	if !isObject {
		return false
	}
	return object["mode"] != nil || object["position"] != nil
}

// refuseOncallChoice judges a person alarm's mode and position as Spike's
// step validation does, returning the refusal's message or "". The user wins
// over the schedule when an alarm names both, so only an alarm whose target is
// the schedule may choose.
func refuseOncallChoice(alarm map[string]any) string {
	pagesSchedule := !hasObjectIDField(alarm["user"]) && hasObjectIDField(alarm["oncall"])
	if !pagesSchedule {
		for _, key := range []string{"user", "oncall", "team"} {
			if carriesOncallChoice(alarm[key]) {
				return modeNotAllowedMessage
			}
		}
		if carriesOncallChoice(alarm) {
			return modeNotAllowedMessage
		}
		return ""
	}
	schedule := alarm["oncall"].(map[string]any)
	mode, modeSet := schedule["mode"], schedule["mode"] != nil
	if modeSet && !slices.Contains([]any{"everyone", "round-robin", "position"}, mode) {
		return invalidModeMessage
	}
	if mode == "position" {
		position, isNumber := schedule["position"].(float64)
		if !isNumber || position != math.Trunc(position) || position < 0 {
			return invalidPositionMessage
		}
		return ""
	}
	if schedule["position"] != nil {
		return positionNeedsModeMessage
	}
	return ""
}

// describePositionAlarms adds what GET adds to an alarm paging one position:
// positionLabel (null here, as for an unnamed position) and positionExists.
// steps is the read's copy; nothing is stored.
func (fake *fakeEscalationAPI) describePositionAlarms(steps []any) []any {
	for _, step := range steps {
		alarms, _ := step.([]any)
		for _, alarmValue := range alarms {
			alarm, _ := alarmValue.(map[string]any)
			schedule, isObject := alarm["oncall"].(map[string]any)
			if !isObject || schedule["mode"] != "position" {
				continue
			}
			position, _ := schedule["position"].(float64)
			positions, known := fake.schedulePositions[fmt.Sprint(schedule["id"])]
			if !known {
				positions = 1
			}
			schedule["positionLabel"] = nil
			schedule["positionExists"] = int(position) < positions
		}
	}
	return steps
}

// setSchedulePositions makes a schedule's busiest layer put this many people
// on call at once.
func (fake *fakeEscalationAPI) setSchedulePositions(scheduleID string, positions int) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.schedulePositions[scheduleID] = positions
}

// copySteps deep-copies stored steps so responses never alias the store.
func copySteps(steps []any) []any {
	encoded, _ := json.Marshal(steps)
	copied := []any{}
	_ = json.Unmarshal(encoded, &copied)
	return copied
}
