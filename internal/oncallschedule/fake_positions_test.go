package oncallschedule

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"

	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// This file is the fake's concurrent on-call: a layer's positions on the
// public layer writes, and who is on call now and next on the reads the data
// source makes. It reproduces what the Spike API does for an API key:
//
//   - a layer write may send concurrency (a whole number from 1 to the layer's
//     users), positionLabels (strings, at most one per position, stored trimmed)
//     and positionHandoff ("together" or "staggered"). A create takes the
//     defaults (1, [], "together") for the keys it leaves out, an edit keeps the
//     stored value, and a null counts as left out;
//   - without the plan for it, a write that takes a layer above one person on
//     call, or changes the positions of a layer already above one, answers 403
//     with the plan's upgrade message, and so does one that leaves such a layer
//     fewer users than it puts on call; with or without the plan, a layer may
//     not put more people on call than it has users (400);
//   - every serialised layer carries all three keys;
//   - POST /on-calls and PUT /on-calls/:id take the schedule's own position
//     names in a top-level positionLabels, trimmed with trailing empty names
//     dropped (left out on PUT keeps them, [] clears them); every serialised
//     schedule carries them, [] for none, and GET /on-calls/:id has the key only
//     when the schedule names a position;
//   - GET /on-calls/:id lists everyone on call in `activeShifts` beside the
//     first of them in `activeShift`, and GET /:id/who-is-on-call-next lists
//     everyone starting next in `nextShifts` beside `nextShift`.
//
// predatesConcurrentOnCall turns all of it off, as a Spike API from before
// concurrent on-call: position keys are ignored and never serialised, and the
// reads carry the single-person keys only.

// fakePositions is what a layer stores of concurrent on-call. A zero
// Concurrency is a layer written before positions existed.
type fakePositions struct {
	Concurrency int
	Labels      []string
	Handoff     string
}

// withDefaults is what a layer's positions read as: a layer written before
// positions existed has one person on call, unnamed, handing off together.
func (positions fakePositions) withDefaults() fakePositions {
	if positions.Concurrency < 1 {
		positions.Concurrency = 1
	}
	if positions.Labels == nil {
		positions.Labels = []string{}
	}
	if positions.Handoff == "" {
		positions.Handoff = positionHandoffTogether
	}
	return positions
}

// Spike's answers to positions it refuses.
const (
	concurrencyRefusal     = "concurrency must be an integer between 1 and the number of users"
	positionLabelsRefusal  = "positionLabels must be a list of strings, at most one per position"
	positionHandoffRefusal = `positionHandoff must be "together" or "staggered"`
	concurrencyPlanRefusal = "Upgrade to Business or higher plans to put more than one person on call at once"
)

// fakePositionRules is what judging a layer's positions depends on beyond the
// layer itself. Read it under api.mutex.
type fakePositionRules struct {
	planIncludesConcurrency bool
	ignoresPositions        bool
}

func (api *fakeOncallAPI) positionRules() fakePositionRules {
	return fakePositionRules{
		planIncludesConcurrency: !api.planLacksConcurrentOnCall,
		ignoresPositions:        api.predatesConcurrentOnCall,
	}
}

// judge reads the position keys of a layer write against the stored layer
// (nil for a new one) and the users the layer has once written. It returns the
// positions to store, or the status and message Spike refuses the write with.
func (rules fakePositionRules) judge(stored *fakeLayer, fields map[string]json.RawMessage, usersAfter int) (fakePositions, int, string) {
	var storedPositions fakePositions
	if stored != nil {
		storedPositions = stored.Positions
	}
	if rules.ignoresPositions {
		return storedPositions, http.StatusOK, ""
	}
	kept := storedPositions.withDefaults()
	after := kept

	if raw, sent := sentKey(fields, "concurrency"); sent {
		var concurrency float64
		if json.Unmarshal(raw, &concurrency) != nil || concurrency != math.Trunc(concurrency) ||
			concurrency < 1 || int(concurrency) > usersAfter {
			return fakePositions{}, http.StatusBadRequest, concurrencyRefusal
		}
		after.Concurrency = int(concurrency)
	}
	if raw, sent := sentKey(fields, "positionLabels"); sent {
		var labels []string
		if json.Unmarshal(raw, &labels) != nil || labels == nil || len(labels) > after.Concurrency {
			return fakePositions{}, http.StatusBadRequest, positionLabelsRefusal
		}
		for index, label := range labels {
			labels[index] = strings.TrimSpace(label)
		}
		after.Labels = labels
	}
	if raw, sent := sentKey(fields, "positionHandoff"); sent {
		var handoff string
		if json.Unmarshal(raw, &handoff) != nil ||
			(handoff != positionHandoffTogether && handoff != positionHandoffStaggered) {
			return fakePositions{}, http.StatusBadRequest, positionHandoffRefusal
		}
		after.Handoff = handoff
	}

	storedAboveOne := stored != nil && kept.Concurrency > 1
	if !rules.planIncludesConcurrency && (storedAboveOne || after.Concurrency > 1) {
		switch {
		case !storedAboveOne:
			return fakePositions{}, http.StatusForbidden, concurrencyPlanRefusal
		case positionsChanged(kept, after):
			return fakePositions{}, http.StatusForbidden, concurrencyPlanRefusal
		case usersAfter < kept.Concurrency:
			return fakePositions{}, http.StatusForbidden, fmt.Sprintf("This layer has %d people on call at "+
				"once, which needs the Business plan. Its positions are locked until you upgrade, so it must "+
				"keep at least %d members.", kept.Concurrency, kept.Concurrency)
		}
	}
	if after.Concurrency > 1 && after.Concurrency > usersAfter {
		return fakePositions{}, http.StatusBadRequest,
			fmt.Sprintf("This layer has %d people, so at most %d can be on call at once", usersAfter, usersAfter)
	}
	return after, http.StatusOK, ""
}

// sentKey returns a key the body sent with a value; a null is not sent.
func sentKey(fields map[string]json.RawMessage, key string) (json.RawMessage, bool) {
	raw, present := fields[key]
	if !present || isJSONNull(raw) {
		return nil, false
	}
	return raw, true
}

// positionsChanged compares positions as the plan gate does: a missing name and
// an empty one are the same.
func positionsChanged(stored, after fakePositions) bool {
	if stored.Concurrency != after.Concurrency || stored.Handoff != after.Handoff {
		return true
	}
	for position := 0; position < max(len(stored.Labels), len(after.Labels)); position++ {
		if labelAt(stored.Labels, position) != labelAt(after.Labels, position) {
			return true
		}
	}
	return false
}

func labelAt(labels []string, position int) string {
	if position < len(labels) {
		return labels[position]
	}
	return ""
}

// withoutConcurrentOnCallPlan makes the organisation's plan exclude concurrent
// on-call.
func (api *fakeOncallAPI) withoutConcurrentOnCallPlan() {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	api.planLacksConcurrentOnCall = true
}

// actAsAPIBeforeConcurrentOnCall makes the fake a Spike API from before
// concurrent on-call.
func (api *fakeOncallAPI) actAsAPIBeforeConcurrentOnCall() {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	api.predatesConcurrentOnCall = true
}

// storedPositions returns the positions of a schedule's layer as stored.
func (api *fakeOncallAPI) storedPositions(scheduleID string, layerPlace int) fakePositions {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	return api.ownedSchedule(scheduleID).Layers[layerPlace].Positions
}

// setStoredPositions changes a layer's positions as the dashboard would.
func (api *fakeOncallAPI) setStoredPositions(scheduleID string, layerPlace int, positions fakePositions) {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	api.ownedSchedule(scheduleID).Layers[layerPlace].Positions = positions
}

// ---------------------------------------------------------------------------
// who is on call

// fakeShift is one person on call now, or going on call next.
type fakeShift struct {
	UserID   string
	Position int
	// Label is the position's name; nil when it has none.
	Label *string
	Start string
	End   string
}

// addActiveShifts adds who is on call now to the GET /on-calls/:id document.
// An API from before concurrent on-call has only the single activeShift,
// without positions.
func (api *fakeOncallAPI) addActiveShifts(document map[string]any, schedule *fakeSchedule) {
	if len(schedule.OnCallNow) == 0 {
		document["activeShift"] = nil
		if !api.predatesConcurrentOnCall {
			document["activeShifts"] = []any{}
		}
		return
	}
	shifts := make([]map[string]any, 0, len(schedule.OnCallNow))
	for _, shift := range schedule.OnCallNow {
		shifts = append(shifts, api.activeShiftDocument(schedule, shift))
	}
	if api.predatesConcurrentOnCall {
		first := shifts[0]
		delete(first, "position")
		delete(first, "positionLabel")
		document["activeShift"] = first
		return
	}
	document["activeShift"] = shifts[0]
	document["activeShifts"] = shifts
}

func (api *fakeOncallAPI) activeShiftDocument(schedule *fakeSchedule, shift fakeShift) map[string]any {
	var user any
	if name := api.server.MemberName(shift.UserID); name != "" {
		user = map[string]any{
			"_id": shift.UserID, "firstName": strings.Fields(name)[0], "email": "member@acme.example",
			"timezone": "Europe/London", "color": map[string]any{"background": "#007bff", "text": "#ffffff"},
		}
	}
	return map[string]any{
		"_id": api.server.NewID(), "oncall": schedule.ID, "layer": schedule.LayerIDs[0], "active": true,
		"start": shift.Start, "end": shift.End, "position": shift.Position, "positionLabel": shift.Label,
		"user": user,
	}
}

// readWhoIsOnCallNext mirrors GET /on-calls/:id/who-is-on-call-next: a plain
// 400 for a malformed id, {} for a schedule that is missing or another
// organisation's, {"nextShifts": []} when nobody goes on call next, and
// otherwise everyone starting next with the first of them in nextShift.
func (api *fakeOncallAPI) readWhoIsOnCallNext(w http.ResponseWriter, r *http.Request) {
	scheduleID := r.PathValue("id")
	if !isMongooseObjectID(scheduleID) {
		spiketest.WriteStatusText(w, http.StatusBadRequest)
		return
	}

	api.mutex.Lock()
	defer api.mutex.Unlock()

	var schedule *fakeSchedule
	for _, candidate := range api.schedules {
		if candidate.ID == strings.ToLower(scheduleID) && candidate.OrgID == spiketest.OrgID {
			schedule = candidate
		}
	}
	if schedule == nil {
		spiketest.WriteJSON(w, http.StatusOK, map[string]any{})
		return
	}

	entries := make([]map[string]any, 0, len(schedule.OnCallNext))
	for _, shift := range schedule.OnCallNext {
		entries = append(entries, map[string]any{
			"userId": shift.UserID, "startTimeInUTC": shift.Start, "endTimeInUTC": shift.End,
			"position": shift.Position, "positionLabel": shift.Label, "concurrency": len(schedule.OnCallNext),
			"layerId": schedule.LayerIDs[0], "isGap": false,
		})
	}
	switch {
	case api.predatesConcurrentOnCall && len(entries) == 0:
		spiketest.WriteJSON(w, http.StatusOK, map[string]any{})
	case api.predatesConcurrentOnCall:
		first := entries[0]
		for _, key := range []string{"position", "positionLabel", "concurrency"} {
			delete(first, key)
		}
		spiketest.WriteJSON(w, http.StatusOK, map[string]any{"nextShift": first})
	case len(entries) == 0:
		spiketest.WriteJSON(w, http.StatusOK, map[string]any{"nextShifts": []any{}})
	default:
		spiketest.WriteJSON(w, http.StatusOK, map[string]any{"nextShift": entries[0], "nextShifts": entries})
	}
}

// labelled is a position name for fakeShift.Label.
func labelled(name string) *string { return &name }

// scheduleNamesRefusal is Spike's answer to schedule position names that are
// not a list of strings.
const scheduleNamesRefusal = "positionLabels must be a list of strings"

// readScheduleNames reads a schedule write's positionLabels as Spike does: left
// out (absent, null or "") keeps the stored names; otherwise a list of strings,
// each trimmed, with the trailing empty names dropped, so [] or a list of empty
// names clears them. An API from before schedule-level names ignores the key.
func (rules fakePositionRules) readScheduleNames(raw json.RawMessage) (names []string, sent bool, refusal string) {
	if rules.ignoresPositions || raw == nil || isJSONNull(raw) || strings.TrimSpace(string(raw)) == `""` {
		return nil, false, ""
	}
	if json.Unmarshal(raw, &names) != nil || names == nil {
		return nil, false, scheduleNamesRefusal
	}
	for index, name := range names {
		names[index] = strings.TrimSpace(name)
	}
	for len(names) > 0 && names[len(names)-1] == "" {
		names = names[:len(names)-1]
	}
	return names, true, ""
}

// setScheduleNames names a schedule's positions as the dashboard would.
func (api *fakeOncallAPI) setScheduleNames(scheduleID string, names []string) {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	api.ownedSchedule(scheduleID).PositionLabels = names
}

// storedScheduleNames returns a schedule's own position names as stored.
func (api *fakeOncallAPI) storedScheduleNames(scheduleID string) []string {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	return api.ownedSchedule(scheduleID).PositionLabels
}
