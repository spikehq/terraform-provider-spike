package oncallschedule

import (
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// foreignOrgID owns schedules that the API key's organisation must never see.
const foreignOrgID = "64b000000000000000000001"

// fakeSchedule is an on-call schedule held by the fake API.
type fakeSchedule struct {
	ID    string
	OrgID string
	Name  string
	// Timezone "" reproduces a schedule created before Spike stored a zone on
	// every schedule: the field is then absent from the JSON.
	Timezone  string
	TeamIDs   []string
	CreatorID string
	MemberIDs []string
	// LayerIDs are rotation layers as GET /on-calls/:id (the data source read)
	// returns them: bare ids. OverrideLayerIDs share the same layers array in
	// Spike, so that read returns both mixed together.
	LayerIDs         []string
	OverrideLayerIDs []string
	// Layers is the full rotation configuration GET /on-calls/:id/config (the
	// resource read) and every public write return. It is seeded by the create
	// handler and by resource import tests; the data source never reads it.
	Layers  []*fakeLayer
	Removed bool
	// OnCallNow and OnCallNext are who the data source reads as on call now
	// and next, in position order.
	OnCallNow  []fakeShift
	OnCallNext []fakeShift
	// PositionLabels are the schedule's own position names; nil for a schedule
	// that never named any, whose document then has no such key.
	PositionLabels []string
}

// fakeLayer is a rotation layer with the configuration Spike returns. Everything
// is stored already canonicalised, the way it reads back: unit plural lowercase,
// handoff "HH:mm", condition ids stripped.
//
// It carries only the fields Spike emits. Spike does not return a layer `desc`,
// nor the dashboard-only `start`/`end`/`hasGaps`, so the fake does not either,
// mirroring what the deployed API actually returns.
type fakeLayer struct {
	ID          string
	Index       int
	Users       []string
	Length      *int
	Unit        string
	Handoff     string
	HandoffDay  *string
	Restriction *fakeRestriction
	// Positions is what the layer stores of concurrent on-call; the zero
	// value is a layer written before positions existed, which serialises
	// with the defaults.
	Positions fakePositions
}

// fakeRestriction is a layer's customTimings: a daily window (CustomiseFor
// "day") or a set of weekly windows (CustomiseFor "week").
type fakeRestriction struct {
	CustomiseFor string
	FromTime     string
	ToTime       string
	Conditions   []fakeCondition
}

// fakeCondition is one weekly restriction window, with the JSON keys the wire
// uses so it decodes straight from a request body.
type fakeCondition struct {
	FromDayOfWeek string `json:"fromDayOfWeek"`
	FromTime      string `json:"fromTime"`
	ToDayOfWeek   string `json:"toDayOfWeek"`
	ToTime        string `json:"toTime"`
}

// fakeOncallAPI adds the two on-call schedule reads to a spiketest.Server,
// reproducing what the API does for an API key:
//
//   - GET /on-calls/:id answers a malformed id with a plain-text 400, a missing
//     or foreign id with an empty record, and an archived schedule like a live
//     one apart from removed:true. It returns teams and layers as bare ids
//     (override layers included) and members with the extra detail the provider
//     does not decode.
//   - GET /on-calls needs an x-team-id naming an existing team, else it answers
//     400. It lists this organisation's live schedules for that team, sorted by
//     name, with teams and shifts populated.
type fakeOncallAPI struct {
	server *spiketest.Server

	mutex     sync.Mutex
	schedules []*fakeSchedule
	// answersMissingWith404 switches GET /on-calls/:id to answer a missing id with
	// the route's own 404 instead of an empty record, so the provider is proven to
	// treat both the same way.
	answersMissingWith404 bool
	// failCreateAfterSaving makes POST /on-calls store the schedule and then answer
	// 500, reproducing a failure after the schedule is persisted but before its
	// shifts are scheduled.
	failCreateAfterSaving bool
	// planLacksConcurrentOnCall makes the organisation's plan exclude more
	// than one person on call at once, so the concurrency gate answers 403.
	planLacksConcurrentOnCall bool
	// predatesConcurrentOnCall makes the fake a Spike API from before
	// concurrent on-call: it ignores the position keys, serialises none, and
	// reads on-call people with the single-person keys only.
	predatesConcurrentOnCall bool
}

// newFakeOncallAPI starts a fake Spike API that serves on-call schedules.
func newFakeOncallAPI(t *testing.T) *fakeOncallAPI {
	t.Helper()
	api := &fakeOncallAPI{server: spiketest.New(t)}
	// The data source's reads.
	api.server.Handle("GET /on-calls", api.listSchedules)
	api.server.Handle("GET /on-calls/{id}", api.readSchedule)
	api.server.Handle("GET /on-calls/{id}/who-is-on-call-next", api.readWhoIsOnCallNext)
	// The resource's routes: the public writes plus GET /:id/config and
	// DELETE /:id.
	api.server.Handle("POST /on-calls", api.createSchedule)
	api.server.Handle("GET /on-calls/{id}/config", api.readScheduleConfig)
	api.server.Handle("PUT /on-calls/{id}", api.updateSchedule)
	api.server.Handle("DELETE /on-calls/{id}", api.archiveSchedule)
	api.server.Handle("POST /on-calls/{id}/layers", api.addLayer)
	api.server.Handle("PUT /on-calls/{id}/layers/{layerId}", api.updateLayer)
	api.server.Handle("DELETE /on-calls/{id}/layers/{layerId}", api.deleteLayer)
	return api
}

// addSchedule stores a schedule and returns its id. Unset fields get the
// values a schedule created through the public API would have.
func (api *fakeOncallAPI) addSchedule(schedule fakeSchedule) string {
	if schedule.ID == "" {
		schedule.ID = api.server.NewID()
	}
	if schedule.OrgID == "" {
		schedule.OrgID = spiketest.OrgID
	}
	if schedule.MemberIDs == nil {
		schedule.MemberIDs = []string{spiketest.AdaUserID}
	}
	if len(schedule.LayerIDs) == 0 {
		schedule.LayerIDs = []string{api.server.NewID()}
	}

	api.mutex.Lock()
	defer api.mutex.Unlock()
	api.schedules = append(api.schedules, &schedule)
	return schedule.ID
}

// answerMissingSchedulesWith404 switches GET /on-calls/:id to answer a missing id
// with the route's own 404; see answersMissingWith404.
func (api *fakeOncallAPI) answerMissingSchedulesWith404() {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	api.answersMissingWith404 = true
}

// archive does what deleting a schedule in the dashboard does: it only flags the
// schedule removed:true.
func (api *fakeOncallAPI) archive(scheduleID string) {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	for _, schedule := range api.schedules {
		if schedule.ID == scheduleID {
			schedule.Removed = true
		}
	}
}

func (api *fakeOncallAPI) readSchedule(w http.ResponseWriter, r *http.Request) {
	scheduleID := r.PathValue("id")

	// An invalid id gets a plain-text 400.
	if !isMongooseObjectID(scheduleID) {
		spiketest.WriteStatusText(w, http.StatusBadRequest)
		return
	}

	api.mutex.Lock()
	defer api.mutex.Unlock()

	// The hex id is matched case-insensitively, the read is scoped to the caller's
	// organisation, and an archived schedule is still returned.
	for _, schedule := range api.schedules {
		if schedule.ID == strings.ToLower(scheduleID) && schedule.OrgID == spiketest.OrgID {
			spiketest.WriteJSON(w, http.StatusOK, map[string]any{"oncall": api.slimDocument(schedule)})
			return
		}
	}
	if api.answersMissingWith404 {
		spiketest.WriteJSON(w, http.StatusNotFound, map[string]any{"status": "oncall not found"})
		return
	}
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{"oncall": map[string]any{}})
}

func (api *fakeOncallAPI) listSchedules(w http.ResponseWriter, r *http.Request) {
	teamID := spiketest.TeamHeader(r)

	// The listing accepts any team that exists; an unknown team is rejected.
	teamExists := api.server.TeamExistsAnywhere(teamID)
	if !teamExists {
		spiketest.WriteJSON(w, http.StatusBadRequest, map[string]any{
			"message": "On-call listing requires a team. Pass a valid x-team-id header.",
		})
		return
	}

	api.mutex.Lock()
	defer api.mutex.Unlock()

	var listed []*fakeSchedule
	for _, schedule := range api.schedules {
		if schedule.OrgID == spiketest.OrgID && !schedule.Removed && slices.Contains(schedule.TeamIDs, teamID) {
			listed = append(listed, schedule)
		}
	}
	sort.SliceStable(listed, func(i, j int) bool { return listed[i].Name < listed[j].Name })

	entries := make([]map[string]any, 0, len(listed))
	for _, schedule := range listed {
		entries = append(entries, api.listEntry(schedule))
	}
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{
		"oncalls":                  entries,
		"oncallReportsFeatureFlag": map[string]any{"enabled": false},
	})
}

// slimDocument is the "oncall" object of GET /on-calls/:id for an API key.
func (api *fakeOncallAPI) slimDocument(schedule *fakeSchedule) map[string]any {
	document := map[string]any{
		"_id":              schedule.ID,
		"name":             schedule.Name,
		"teams":            nonNilStrings(schedule.TeamIDs),
		"layers":           append(append([]string{}, schedule.LayerIDs...), schedule.OverrideLayerIDs...),
		"shifts":           []string{api.server.NewID()},
		"users":            api.populatedMembers(schedule.MemberIDs),
		"removed":          schedule.Removed,
		"active":           true,
		"org":              schedule.OrgID,
		"escalations":      []string{},
		"services":         []string{},
		"integrations":     []string{},
		"issues":           []any{},
		"neverEnds":        false,
		"holidayMode":      "display",
		"holidayCalendars": []string{},
		"createdAt":        "2026-01-05T09:00:00.000Z",
		"updatedAt":        "2026-09-01T09:00:00.000Z",
		"__v":              0,
		"activeShift":      nil,
		"renderedShifts":   []any{},
	}
	api.addActiveShifts(document, schedule)
	if schedule.PositionLabels != nil && !api.predatesConcurrentOnCall {
		document["positionLabels"] = schedule.PositionLabels
	}
	if schedule.CreatorID != "" {
		document["createdBy"] = schedule.CreatorID
	}
	if schedule.Timezone != "" {
		document["timezone"] = schedule.Timezone
	}
	return document
}

// listEntry is one element of GET /on-calls, with users, shifts and teams
// populated.
func (api *fakeOncallAPI) listEntry(schedule *fakeSchedule) map[string]any {
	members := api.populatedMembers(schedule.MemberIDs)
	shifts := make([]map[string]any, 0, len(members))
	for index, member := range members {
		shifts = append(shifts, map[string]any{
			"_id": api.server.NewID(), "oncall": schedule.ID, "index": index, "layerIndex": 0,
			"layer": schedule.LayerIDs[0], "org": schedule.OrgID, "teams": schedule.TeamIDs,
			"active": index == 0, "isGap": false, "user": member,
		})
	}

	entry := map[string]any{
		"_id":                    schedule.ID,
		"name":                   schedule.Name,
		"desc":                   "",
		"updated":                []any{map[string]any{"change": "name", "user": schedule.CreatorID}},
		"active":                 true,
		"removed":                false,
		"org":                    schedule.OrgID,
		"users":                  members,
		"createdBy":              schedule.CreatorID,
		"services":               []string{},
		"escalations":            []string{},
		"shifts":                 shifts,
		"layers":                 append(append([]string{}, schedule.LayerIDs...), schedule.OverrideLayerIDs...),
		"teams":                  api.populatedTeams(schedule.TeamIDs),
		"createdAt":              "2026-01-05T09:00:00.000Z",
		"updatedAt":              "2026-09-01T09:00:00.000Z",
		"belongsToMe":            false,
		"usernameOfOnCallPerson": "Ada",
	}
	if schedule.Timezone != "" {
		entry["timezone"] = schedule.Timezone
	}
	return entry
}

// populatedMembers mirrors the members the read returns, including extra fields
// the provider must never hold.
func (api *fakeOncallAPI) populatedMembers(memberIDs []string) []map[string]any {
	members := make([]map[string]any, 0, len(memberIDs))
	for _, memberID := range memberIDs {
		members = append(members, map[string]any{
			"_id":       memberID,
			"firstName": api.server.MemberName(memberID),
			"timezone":  "Etc/UTC",
			"slack":     map[string]any{"id": "U0000"},
		})
	}
	return members
}

// populatedTeams mirrors how the read returns teams: ids of teams that no longer
// exist drop out of the array, and every team is returned in full.
func (api *fakeOncallAPI) populatedTeams(teamIDs []string) []spiketest.Team {
	teams := []spiketest.Team{}
	for _, team := range api.server.Teams() {
		if slices.Contains(teamIDs, team.ID) {
			teams = append(teams, team)
		}
	}
	return teams
}

// mongooseObjectIDPattern is what the API's id check accepts from a string:
// 24 hex characters in either case, or any 12-character string.
var mongooseObjectIDPattern = regexp.MustCompile(`^([0-9a-fA-F]{24}|.{12})$`)

func isMongooseObjectID(value string) bool { return mongooseObjectIDPattern.MatchString(value) }

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// ---------------------------------------------------------------------------
// The resource's routes.
//
// These reproduce the public API-key write handlers plus GET /:id/config and
// DELETE /:id. Create, update, every layer write and the config read all return
// {"success": true, "data": <serialized schedule>}; the archive returns
// {"success": true}. The serializer sorts layers by index, strips condition ids,
// returns units canonical plural, and falls back to Etc/UTC for the timezone.

// createSchedule mirrors POST /on-calls: the team comes only from x-team-id,
// which must be a same-org team, and each layer gets its list position as index.
func (api *fakeOncallAPI) createSchedule(w http.ResponseWriter, r *http.Request) {
	teamID := spiketest.TeamHeader(r)
	if !api.server.HasTeam(teamID) {
		writeScheduleError(w, http.StatusBadRequest, "A valid x-team-id header is required to create an on-call")
		return
	}
	var body struct {
		Name           string            `json:"name"`
		Timezone       string            `json:"timezone"`
		Layers         []json.RawMessage `json:"layers"`
		PositionLabels json.RawMessage   `json:"positionLabels"`
	}
	if spiketest.DecodeBody(r, &body) != nil {
		writeScheduleError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if body.Name == "" {
		writeScheduleError(w, http.StatusBadRequest, "name is required")
		return
	}
	if len(body.Layers) == 0 {
		writeScheduleError(w, http.StatusBadRequest, "At least one layer is required")
		return
	}

	api.mutex.Lock()
	positionRules := api.positionRules()
	api.mutex.Unlock()

	scheduleNames, namesSent, namesRefusal := positionRules.readScheduleNames(body.PositionLabels)
	if namesRefusal != "" {
		writeScheduleError(w, http.StatusBadRequest, namesRefusal)
		return
	}

	schedule := &fakeSchedule{
		ID:        api.server.NewID(),
		OrgID:     spiketest.OrgID,
		Name:      body.Name,
		Timezone:  body.Timezone,
		TeamIDs:   []string{teamID},
		MemberIDs: []string{spiketest.AdaUserID},
	}
	for index, rawLayer := range body.Layers {
		fields, ok := decodeLayerFields(rawLayer)
		if !ok {
			writeScheduleError(w, http.StatusBadRequest, "Invalid layer")
			return
		}
		layer := &fakeLayer{ID: api.server.NewID(), Index: index, Handoff: defaultHandoff}
		if message := applyLayerBody(layer, fields, true); message != "" {
			writeScheduleError(w, http.StatusBadRequest, message)
			return
		}
		positions, status, message := positionRules.judge(nil, fields, len(layer.Users))
		if status != http.StatusOK {
			writeScheduleError(w, status, message)
			return
		}
		layer.Positions = positions
		schedule.Layers = append(schedule.Layers, layer)
	}
	if namesSent {
		schedule.PositionLabels = scheduleNames
	}

	api.mutex.Lock()
	api.schedules = append(api.schedules, schedule)
	failAfterSaving := api.failCreateAfterSaving
	payload := api.scheduleEnvelope(schedule)
	api.mutex.Unlock()

	if failAfterSaving {
		// The schedule is saved before the shift scheduler runs, so a failure here
		// leaves an orphan the provider must not retry.
		writeScheduleError(w, http.StatusInternalServerError, "Something went wrong while processing your request")
		return
	}
	spiketest.WriteJSON(w, http.StatusCreated, payload)
}

// readScheduleConfig mirrors the new GET /on-calls/:id/config: a 400 JSON for a
// malformed id, a 404 for a missing, archived or foreign schedule, else the
// serialized schedule.
func (api *fakeOncallAPI) readScheduleConfig(w http.ResponseWriter, r *http.Request) {
	scheduleID := r.PathValue("id")
	if !isMongooseObjectID(scheduleID) {
		writeScheduleError(w, http.StatusBadRequest, "Invalid on-call id")
		return
	}
	api.mutex.Lock()
	schedule := api.ownedSchedule(scheduleID)
	if schedule == nil {
		api.mutex.Unlock()
		writeScheduleError(w, http.StatusNotFound, "On-call not found")
		return
	}
	payload := api.scheduleEnvelope(schedule)
	api.mutex.Unlock()
	spiketest.WriteJSON(w, http.StatusOK, payload)
}

// updateSchedule mirrors PUT /on-calls/:id: a partial merge of name, teamId and
// timezone, where an empty name or timezone is ignored and teamId replaces the
// whole teams array.
func (api *fakeOncallAPI) updateSchedule(w http.ResponseWriter, r *http.Request) {
	scheduleID := r.PathValue("id")
	if !isMongooseObjectID(scheduleID) {
		writeScheduleError(w, http.StatusBadRequest, "Invalid on-call id")
		return
	}
	var body map[string]json.RawMessage
	if spiketest.DecodeBody(r, &body) != nil {
		writeScheduleError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	api.mutex.Lock()
	schedule := api.ownedSchedule(scheduleID)
	if schedule == nil {
		api.mutex.Unlock()
		writeScheduleError(w, http.StatusNotFound, "On-call not found")
		return
	}
	// Everything is judged before anything is written.
	scheduleNames, namesSent, namesRefusal := api.positionRules().readScheduleNames(body["positionLabels"])
	if namesRefusal != "" {
		api.mutex.Unlock()
		writeScheduleError(w, http.StatusBadRequest, namesRefusal)
		return
	}
	if name, ok := decodeString(body, "name"); ok && name != "" {
		schedule.Name = name
	}
	if timezone, ok := decodeString(body, "timezone"); ok && timezone != "" {
		schedule.Timezone = timezone
	}
	if teamID, ok := decodeString(body, "teamId"); ok {
		schedule.TeamIDs = []string{teamID}
	}
	if namesSent {
		schedule.PositionLabels = scheduleNames
	}
	payload := api.scheduleEnvelope(schedule)
	api.mutex.Unlock()
	spiketest.WriteJSON(w, http.StatusOK, payload)
}

// archiveSchedule mirrors the new DELETE /on-calls/:id: it flags the schedule
// removed and answers {"success": true}. A second call answers the route's own
// 404, which makes it idempotent.
func (api *fakeOncallAPI) archiveSchedule(w http.ResponseWriter, r *http.Request) {
	scheduleID := r.PathValue("id")
	if !isMongooseObjectID(scheduleID) {
		writeScheduleError(w, http.StatusBadRequest, "Invalid on-call id")
		return
	}
	api.mutex.Lock()
	schedule := api.ownedSchedule(scheduleID)
	if schedule == nil {
		api.mutex.Unlock()
		writeScheduleError(w, http.StatusNotFound, "On-call not found")
		return
	}
	schedule.Removed = true
	api.mutex.Unlock()
	spiketest.WriteJSON(w, http.StatusOK, map[string]any{"success": true})
}

// addLayer mirrors POST /on-calls/:id/layers: it appends a layer at index
// max+1.
func (api *fakeOncallAPI) addLayer(w http.ResponseWriter, r *http.Request) {
	scheduleID := r.PathValue("id")
	if !isMongooseObjectID(scheduleID) {
		writeScheduleError(w, http.StatusBadRequest, "Invalid on-call id")
		return
	}
	fields, ok := decodeLayerBody(r)
	if !ok {
		writeScheduleError(w, http.StatusBadRequest, "Invalid layer")
		return
	}
	layerID := api.server.NewID()

	api.mutex.Lock()
	schedule := api.ownedSchedule(scheduleID)
	if schedule == nil {
		api.mutex.Unlock()
		writeScheduleError(w, http.StatusNotFound, "On-call not found")
		return
	}
	layer := &fakeLayer{ID: layerID, Index: maxLayerIndex(schedule) + 1, Handoff: defaultHandoff}
	if message := applyLayerBody(layer, fields, true); message != "" {
		api.mutex.Unlock()
		writeScheduleError(w, http.StatusBadRequest, message)
		return
	}
	positions, status, message := api.positionRules().judge(nil, fields, len(layer.Users))
	if status != http.StatusOK {
		api.mutex.Unlock()
		writeScheduleError(w, status, message)
		return
	}
	layer.Positions = positions
	schedule.Layers = append(schedule.Layers, layer)
	payload := api.scheduleEnvelope(schedule)
	api.mutex.Unlock()
	spiketest.WriteJSON(w, http.StatusCreated, payload)
}

// updateLayer mirrors PUT /on-calls/:id/layers/:layerId: a partial merge over
// the stored layer, where an omitted key keeps its value.
func (api *fakeOncallAPI) updateLayer(w http.ResponseWriter, r *http.Request) {
	scheduleID, layerID := r.PathValue("id"), r.PathValue("layerId")
	if !isMongooseObjectID(scheduleID) {
		writeScheduleError(w, http.StatusBadRequest, "Invalid on-call id")
		return
	}
	if !isMongooseObjectID(layerID) {
		writeScheduleError(w, http.StatusBadRequest, "Invalid layer id")
		return
	}
	fields, ok := decodeLayerBody(r)
	if !ok {
		writeScheduleError(w, http.StatusBadRequest, "Invalid layer")
		return
	}

	api.mutex.Lock()
	schedule := api.ownedSchedule(scheduleID)
	if schedule == nil {
		api.mutex.Unlock()
		writeScheduleError(w, http.StatusNotFound, "On-call not found")
		return
	}
	layer := findLayer(schedule, layerID)
	if layer == nil {
		api.mutex.Unlock()
		writeScheduleError(w, http.StatusNotFound, "Layer not found")
		return
	}
	// Everything is judged before anything is written.
	edited := *layer
	if message := applyLayerBody(&edited, fields, false); message != "" {
		api.mutex.Unlock()
		writeScheduleError(w, http.StatusBadRequest, message)
		return
	}
	positions, status, message := api.positionRules().judge(layer, fields, len(edited.Users))
	if status != http.StatusOK {
		api.mutex.Unlock()
		writeScheduleError(w, status, message)
		return
	}
	edited.Positions = positions
	*layer = edited
	payload := api.scheduleEnvelope(schedule)
	api.mutex.Unlock()
	spiketest.WriteJSON(w, http.StatusOK, payload)
}

// deleteLayer mirrors DELETE /on-calls/:id/layers/:layerId. Its ">= 1 layer"
// guard counts override layers too.
func (api *fakeOncallAPI) deleteLayer(w http.ResponseWriter, r *http.Request) {
	scheduleID, layerID := r.PathValue("id"), r.PathValue("layerId")
	if !isMongooseObjectID(scheduleID) {
		writeScheduleError(w, http.StatusBadRequest, "Invalid on-call id")
		return
	}
	if !isMongooseObjectID(layerID) {
		writeScheduleError(w, http.StatusBadRequest, "Invalid layer id")
		return
	}

	api.mutex.Lock()
	schedule := api.ownedSchedule(scheduleID)
	if schedule == nil {
		api.mutex.Unlock()
		writeScheduleError(w, http.StatusNotFound, "On-call not found")
		return
	}
	position := layerPosition(schedule, layerID)
	if position < 0 {
		api.mutex.Unlock()
		writeScheduleError(w, http.StatusNotFound, "Layer not found")
		return
	}
	if len(schedule.Layers)+len(schedule.OverrideLayerIDs) <= 1 {
		api.mutex.Unlock()
		writeScheduleError(w, http.StatusConflict, "Cannot delete the only layer. An on-call must have at least one layer")
		return
	}
	schedule.Layers = append(schedule.Layers[:position], schedule.Layers[position+1:]...)
	payload := api.scheduleEnvelope(schedule)
	api.mutex.Unlock()
	spiketest.WriteJSON(w, http.StatusOK, payload)
}

// ---------------------------------------------------------------------------
// serialization

// scheduleEnvelope builds the {"success": true, "data": ...} body. Callers hold
// api.mutex while calling it, so it can read the schedule safely.
func (api *fakeOncallAPI) scheduleEnvelope(schedule *fakeSchedule) map[string]any {
	return map[string]any{"success": true, "data": api.serializeSchedule(schedule)}
}

func (api *fakeOncallAPI) serializeSchedule(schedule *fakeSchedule) map[string]any {
	sorted := append([]*fakeLayer{}, schedule.Layers...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Index < sorted[j].Index })
	layers := make([]map[string]any, 0, len(sorted))
	for _, layer := range sorted {
		serialized := serializeLayer(layer)
		if !api.predatesConcurrentOnCall {
			// Every layer serialises its positions, a legacy one with the defaults.
			positions := layer.Positions.withDefaults()
			serialized["concurrency"] = positions.Concurrency
			serialized["positionLabels"] = positions.Labels
			serialized["positionHandoff"] = positions.Handoff
		}
		layers = append(layers, serialized)
	}
	timezone := schedule.Timezone
	if timezone == "" {
		timezone = "Etc/UTC"
	}
	serialized := map[string]any{
		"id":        schedule.ID,
		"name":      schedule.Name,
		"timezone":  timezone,
		"teams":     nonNilStrings(schedule.TeamIDs),
		"layers":    layers,
		"createdAt": "2026-01-05T09:00:00.000Z",
		"updatedAt": "2026-09-01T09:00:00.000Z",
	}
	if !api.predatesConcurrentOnCall {
		// Always present, [] for none.
		serialized["positionLabels"] = nonNilStrings(schedule.PositionLabels)
	}
	return serialized
}

func serializeLayer(layer *fakeLayer) map[string]any {
	rotation := map[string]any{
		"unit":       layer.Unit,
		"handoff":    layer.Handoff,
		"length":     nil,
		"handoffDay": nil,
	}
	if layer.Length != nil {
		rotation["length"] = *layer.Length
	}
	if layer.HandoffDay != nil {
		rotation["handoffDay"] = *layer.HandoffDay
	}

	var customTimings any
	if layer.Restriction != nil {
		if layer.Restriction.CustomiseFor == "day" {
			customTimings = map[string]any{
				"customiseFor": "day",
				"fromTime":     layer.Restriction.FromTime,
				"toTime":       layer.Restriction.ToTime,
			}
		} else {
			conditions := make([]map[string]any, 0, len(layer.Restriction.Conditions))
			for _, condition := range layer.Restriction.Conditions {
				// The serializer strips the server-minted conditions[].id.
				conditions = append(conditions, map[string]any{
					"fromDayOfWeek": condition.FromDayOfWeek,
					"fromTime":      condition.FromTime,
					"toDayOfWeek":   condition.ToDayOfWeek,
					"toTime":        condition.ToTime,
				})
			}
			customTimings = map[string]any{"customiseFor": "week", "conditions": conditions}
		}
	}

	return map[string]any{
		"id":            layer.ID,
		"index":         layer.Index,
		"users":         nonNilStrings(layer.Users),
		"rotation":      rotation,
		"customTimings": customTimings,
	}
}

// ---------------------------------------------------------------------------
// request-body parsing

func decodeLayerBody(r *http.Request) (map[string]json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if spiketest.DecodeBody(r, &fields) != nil {
		return nil, false
	}
	return fields, true
}

func decodeLayerFields(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil, false
	}
	return fields, true
}

// applyLayerBody applies the present keys of a layer body. With requireAll it
// insists on users and a rotation, as create and the layer POST do; without it,
// omitted keys keep their stored value, as the layer PUT does.
func applyLayerBody(layer *fakeLayer, fields map[string]json.RawMessage, requireAll bool) string {
	if raw, present := fields["users"]; present {
		var users []string
		if json.Unmarshal(raw, &users) != nil {
			return "Invalid users"
		}
		layer.Users = users
	} else if requireAll {
		return "At least one user is required for a rotation"
	}
	if len(layer.Users) == 0 {
		return "At least one user is required for a rotation"
	}

	if raw, present := fields["rotation"]; present {
		if message := applyRotationBody(layer, raw); message != "" {
			return message
		}
	} else if requireAll {
		return "A rotation is required"
	}

	if raw, present := fields["customTimings"]; present {
		if isJSONNull(raw) {
			layer.Restriction = nil
		} else {
			restriction, message := parseRestriction(raw)
			if message != "" {
				return message
			}
			layer.Restriction = restriction
		}
	}

	return ""
}

func applyRotationBody(layer *fakeLayer, raw json.RawMessage) string {
	var rotation map[string]json.RawMessage
	if json.Unmarshal(raw, &rotation) != nil {
		return "Invalid rotation"
	}
	if value, present := rotation["length"]; present {
		var length int
		if json.Unmarshal(value, &length) != nil {
			return "rotation.length must be a number"
		}
		if length < 1 {
			return "rotation.length must be at least 1"
		}
		layer.Length = &length
	}
	if value, present := rotation["unit"]; present {
		var unit string
		_ = json.Unmarshal(value, &unit)
		layer.Unit = canonicalUnit(unit)
	}
	if !slices.Contains(rotationUnits, layer.Unit) {
		return "rotation.unit is not a valid unit"
	}
	if value, present := rotation["handoff"]; present {
		if isJSONNull(value) {
			layer.Handoff = defaultHandoff
		} else {
			var handoff string
			_ = json.Unmarshal(value, &handoff)
			layer.Handoff = handoff
		}
	}
	if layer.Handoff == "" {
		layer.Handoff = defaultHandoff
	}
	if value, present := rotation["handoffDay"]; present {
		if isJSONNull(value) {
			layer.HandoffDay = nil
		} else {
			var day string
			_ = json.Unmarshal(value, &day)
			if day == "" {
				layer.HandoffDay = nil
			} else {
				lowered := strings.ToLower(day)
				layer.HandoffDay = &lowered
			}
		}
	}
	// handoffDay is silently dropped for any non-weekly unit.
	if layer.Unit != "weeks" {
		layer.HandoffDay = nil
	}
	return ""
}

func parseRestriction(raw json.RawMessage) (*fakeRestriction, string) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil, "Invalid customTimings"
	}
	customiseFor, _ := decodeString(fields, "customiseFor")
	switch strings.ToLower(customiseFor) {
	case "day":
		fromTime, _ := decodeString(fields, "fromTime")
		toTime, _ := decodeString(fields, "toTime")
		return &fakeRestriction{CustomiseFor: "day", FromTime: fromTime, ToTime: toTime}, ""
	case "week":
		var conditions []fakeCondition
		if raw, present := fields["conditions"]; present {
			_ = json.Unmarshal(raw, &conditions)
		}
		if len(conditions) == 0 {
			return nil, "A weekly restriction needs at least one condition"
		}
		return &fakeRestriction{CustomiseFor: "week", Conditions: conditions}, ""
	default:
		// No customiseFor is treated as no restriction.
		return nil, ""
	}
}

// ---------------------------------------------------------------------------
// helpers and inspection

// ownedSchedule finds a live schedule of the key's organisation. Callers hold
// api.mutex. The id is matched case-insensitively; the provider only ever sends
// lowercase.
func (api *fakeOncallAPI) ownedSchedule(scheduleID string) *fakeSchedule {
	for _, schedule := range api.schedules {
		if schedule.ID == strings.ToLower(scheduleID) && schedule.OrgID == spiketest.OrgID && !schedule.Removed {
			return schedule
		}
	}
	return nil
}

// liveSchedule returns the one live schedule of the organisation, for post-apply
// assertions. It fails when there is not exactly one.
func (api *fakeOncallAPI) liveSchedule(t *testing.T) *fakeSchedule {
	t.Helper()
	api.mutex.Lock()
	defer api.mutex.Unlock()
	var live []*fakeSchedule
	for _, schedule := range api.schedules {
		if schedule.OrgID == spiketest.OrgID && !schedule.Removed {
			live = append(live, schedule)
		}
	}
	if len(live) != 1 {
		t.Fatalf("expected exactly one live schedule, found %d", len(live))
	}
	return live[0]
}

// liveScheduleCount reports how many live schedules the organisation has.
func (api *fakeOncallAPI) liveScheduleCount() int {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	count := 0
	for _, schedule := range api.schedules {
		if schedule.OrgID == spiketest.OrgID && !schedule.Removed {
			count++
		}
	}
	return count
}

func findLayer(schedule *fakeSchedule, layerID string) *fakeLayer {
	for _, layer := range schedule.Layers {
		if layer.ID == strings.ToLower(layerID) {
			return layer
		}
	}
	return nil
}

func layerPosition(schedule *fakeSchedule, layerID string) int {
	for position, layer := range schedule.Layers {
		if layer.ID == strings.ToLower(layerID) {
			return position
		}
	}
	return -1
}

func maxLayerIndex(schedule *fakeSchedule) int {
	highest := -1
	for _, layer := range schedule.Layers {
		if layer.Index > highest {
			highest = layer.Index
		}
	}
	return highest
}

func writeScheduleError(w http.ResponseWriter, status int, message string) {
	spiketest.WriteJSON(w, status, map[string]any{"success": false, "message": message})
}

func decodeString(fields map[string]json.RawMessage, key string) (string, bool) {
	raw, present := fields[key]
	if !present {
		return "", false
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed == "" || trimmed == "null"
}

func canonicalUnit(unit string) string {
	unit = strings.ToLower(strings.TrimSpace(unit))
	if strings.HasSuffix(unit, "s") {
		return unit
	}
	return unit + "s"
}

// intPointer builds the pointer fields test fixtures need (a layer's rotation
// length).
func intPointer(value int) *int { return &value }
