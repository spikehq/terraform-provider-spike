package oncallschedule

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/spikehq/terraform-provider-spike/internal/client"
	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// schedulesPath is the base path for the on-call schedule endpoints this
// provider uses.
const schedulesPath = "/on-calls"

var (
	// errScheduleNotFound means this organisation has no schedule with that id. A
	// read by id can come back with an empty record, which the provider treats as
	// not found. A schedule that belongs to another organisation is not returned
	// and reads the same way.
	errScheduleNotFound = errors.New("on-call schedule not found")

	// errScheduleArchived means the schedule was deleted in the dashboard. Spike
	// soft-deletes: the record is flagged removed and a read by id still returns
	// it, so the provider detects the flag itself.
	errScheduleArchived = errors.New("on-call schedule archived")
)

// scheduleDocument is the part of the read-by-id response's "oncall" object that
// this provider reads. The response also carries the schedule's members and
// other details the provider deliberately does not decode.
type scheduleDocument struct {
	ID   string `json:"_id"`
	Name string `json:"name"`
	// Timezone is absent on schedules created before Spike stored one on the
	// schedule; see effectiveTimezone.
	Timezone string `json:"timezone"`
	// TeamIDs are bare team ids here (the list route populates them instead).
	TeamIDs []string `json:"teams"`
	// CreatorID is the unpopulated createdBy user id.
	CreatorID string `json:"createdBy"`
	Removed   bool   `json:"removed"`
	// PositionLabels are the names the schedule gives its positions, absent
	// on a schedule that never named any and on an older Spike API.
	PositionLabels []string `json:"positionLabels"`
	// ActiveShifts is everyone on call now, in position order. A Spike API
	// from before concurrent on-call has only ActiveShift, the one person on
	// call (null when nobody is), which Spike keeps for compatibility but
	// plans to remove; see onCallNow.
	ActiveShifts *[]activeShift `json:"activeShifts"`
	ActiveShift  *activeShift   `json:"activeShift"`
}

// activeShift is one person on call now. Position is absent on a Spike API
// from before concurrent on-call, where a schedule has one position, 0.
type activeShift struct {
	User          shiftUser `json:"user"`
	Position      *int64    `json:"position"`
	PositionLabel *string   `json:"positionLabel"`
	Start         string    `json:"start"`
	End           string    `json:"end"`
}

// shiftUser is the person on a shift: Spike populates it as a member object,
// and as null when the member's user record was deleted. A bare id is read too.
type shiftUser struct {
	ID string
}

// UnmarshalJSON reads a populated member, a bare id or null.
func (user *shiftUser) UnmarshalJSON(data []byte) error {
	*user = shiftUser{}
	var bareID string
	if json.Unmarshal(data, &bareID) == nil {
		user.ID = bareID
		return nil
	}
	var member struct {
		ID string `json:"_id"`
	}
	if json.Unmarshal(data, &member) == nil {
		user.ID = member.ID
	}
	return nil
}

// onCallNow is everyone on call now: activeShifts, or the single activeShift
// on a Spike API that does not send the list.
func (schedule scheduleDocument) onCallNow() []activeShift {
	if schedule.ActiveShifts != nil {
		return *schedule.ActiveShifts
	}
	if schedule.ActiveShift != nil {
		return []activeShift{*schedule.ActiveShift}
	}
	return []activeShift{}
}

// nextShift is one person going on call next, as GET
// /on-calls/:id/who-is-on-call-next lists them.
type nextShift struct {
	UserID        string  `json:"userId"`
	Position      *int64  `json:"position"`
	PositionLabel *string `json:"positionLabel"`
	Start         string  `json:"startTimeInUTC"`
	End           string  `json:"endTimeInUTC"`
}

// whoIsOnCallNextResponse is the body of GET /on-calls/:id/who-is-on-call-next.
// NextShifts is everyone starting at the earliest upcoming start in the next
// seven days, in position order; NextShift, the first of them, is all a Spike
// API from before concurrent on-call sends, and absent when nobody is next.
type whoIsOnCallNextResponse struct {
	NextShifts *[]nextShift `json:"nextShifts"`
	NextShift  *nextShift   `json:"nextShift"`
}

// onCallNext is everyone going on call next: nextShifts, or the single
// nextShift on a Spike API that does not send the list.
func (response whoIsOnCallNextResponse) onCallNext() []nextShift {
	if response.NextShifts != nil {
		return *response.NextShifts
	}
	if response.NextShift != nil {
		return []nextShift{*response.NextShift}
	}
	return []nextShift{}
}

// scheduleSummary is one entry of the schedule list. Only the id and name are
// decoded: each entry carries more detail than the provider needs, which is
// deliberately not held.
type scheduleSummary struct {
	ID   string `json:"_id"`
	Name string `json:"name"`
}

// scheduleAPI is the only code that knows the on-call schedule routes and
// their wire shapes.
type scheduleAPI struct {
	client *client.Client
}

// get reads one schedule by id. It returns errScheduleNotFound or
// errScheduleArchived when the id names no live schedule of this organisation.
//
// It sends neither x-team-id nor from/to. The read by id is already scoped to
// your organisation, and a `to` bound would make the API compute the schedule's
// future shifts, which this provider does not need.
func (api scheduleAPI) get(ctx context.Context, scheduleID string) (scheduleDocument, error) {
	// A malformed id gets a plain-text 400 rather than a JSON error, so an
	// unrecognisable id is rejected here before the call.
	if !validators.IsObjectID(scheduleID) {
		return scheduleDocument{}, fmt.Errorf("%q is not a Spike on-call schedule id", scheduleID)
	}

	var response struct {
		Schedule scheduleDocument `json:"oncall"`
	}
	request := client.Request{Method: http.MethodGet, Path: schedulesPath + "/" + scheduleID}
	if err := api.client.Do(ctx, request, &response); err != nil {
		// A read by id may report a missing schedule as an empty record or as the
		// route's own 404; a missing schedule must read as missing either way.
		// client.IsNotFound excludes the catch-all "route not found" 404, which
		// says the route is absent, not the schedule, and stays an error.
		if client.IsNotFound(err) {
			return scheduleDocument{}, errScheduleNotFound
		}
		return scheduleDocument{}, err
	}

	schedule := response.Schedule
	switch {
	case schedule.ID == "":
		return scheduleDocument{}, errScheduleNotFound
	case schedule.Removed:
		return schedule, errScheduleArchived
	}
	return schedule, nil
}

// whoIsOnCallNext reads who goes on call next on a schedule, looking up to
// seven days ahead. A schedule Spike no longer finds reads as nobody.
func (api scheduleAPI) whoIsOnCallNext(ctx context.Context, scheduleID string) ([]nextShift, error) {
	if !validators.IsObjectID(scheduleID) {
		return nil, fmt.Errorf("%q is not a Spike on-call schedule id", scheduleID)
	}
	var response whoIsOnCallNextResponse
	request := client.Request{Method: http.MethodGet, Path: schedulesPath + "/" + scheduleID + "/who-is-on-call-next"}
	if err := api.client.Do(ctx, request, &response); err != nil {
		return nil, err
	}
	return response.onCallNext(), nil
}

// listInTeam returns the live schedules of one team, sorted by name.
//
// The team travels in x-team-id, which this route requires. The listing is
// already scoped to your organisation and leaves out archived schedules. Callers
// pass a team the directory has confirmed belongs to this organisation, so the
// listing only ever covers a team that is yours.
func (api scheduleAPI) listInTeam(ctx context.Context, teamID string) ([]scheduleSummary, error) {
	var response struct {
		Schedules []scheduleSummary `json:"oncalls"`
	}
	request := client.Request{Method: http.MethodGet, Path: schedulesPath, TeamID: teamID}
	if err := api.client.Do(ctx, request, &response); err != nil {
		return nil, err
	}
	return response.Schedules, nil
}

// ---------------------------------------------------------------------------
// The resource's routes.
//
// These are the public API-key write routes, plus GET /:id/config and
// DELETE /:id. Every write answers with the serialized schedule under `data`,
// and the config read returns the same shape, so create, update, every layer
// write and the config read all share scheduleConfig.

// scheduleConfig is the schedule as GET /:id/config and every public write
// return it, under {"success": true, "data": <this>}. Its layers exclude
// override and removed layers and are sorted by index.
//
// PositionLabels are the names the schedule gives its positions, by 0-based
// position; Spike always serialises them, [] for none. A Spike API from before
// schedule-level names sends no such key, which leaves it nil.
type scheduleConfig struct {
	ID             string        `json:"id"`
	Name           string        `json:"name"`
	Timezone       string        `json:"timezone"`
	Teams          []string      `json:"teams"`
	Layers         []layerConfig `json:"layers"`
	PositionLabels *[]string     `json:"positionLabels"`
}

// layerConfig is one serialized layer. customTimings is null when the layer has
// no restriction.
//
// The response returns only these fields. The API has a few layer features —
// a per-layer description, rotation gaps and a fixed start/end — that it never
// serialises back, so the provider does not read them: a description would never
// round-trip, and a gap or fixed start/end is invisible here (see the schedule's
// schema note).
//
// Concurrency, PositionLabels and PositionHandoff are a layer's positions: how
// many people it puts on call at once, what each position (by 0-based index) is
// called, and whether the group hands off "together" or "staggered". Spike
// serialises all three on every layer, with the defaults 1, [] and "together"
// for a layer that never set them. A Spike API from before concurrent on-call
// sends none of them, which leaves Concurrency nil.
type layerConfig struct {
	ID              string              `json:"id"`
	Index           int64               `json:"index"`
	Users           []string            `json:"users"`
	Rotation        rotationConfig      `json:"rotation"`
	CustomTimings   customTimingsConfig `json:"customTimings"`
	Concurrency     *int64              `json:"concurrency"`
	PositionLabels  []string            `json:"positionLabels"`
	PositionHandoff string              `json:"positionHandoff"`
}

// rotationConfig is a layer's serialized rotation. length is null for a legacy
// layer without a stored quantity; unit is canonical lowercase plural.
type rotationConfig struct {
	Length     *int64  `json:"length"`
	Unit       string  `json:"unit"`
	Handoff    string  `json:"handoff"`
	HandoffDay *string `json:"handoffDay"`
}

// customTimingsConfig is a layer's serialized restriction. A null customTimings
// decodes to the zero value, whose empty CustomiseFor means "no restriction".
// The serializer strips the server-minted conditions[].id and hoists a "day"
// restriction's times to the top level, so only these fields appear.
type customTimingsConfig struct {
	CustomiseFor string                  `json:"customiseFor"`
	FromTime     string                  `json:"fromTime"`
	ToTime       string                  `json:"toTime"`
	Conditions   []customTimingCondition `json:"conditions"`
}

// customTimingCondition is one window of a weekly ("week") restriction.
type customTimingCondition struct {
	FromDayOfWeek string `json:"fromDayOfWeek"`
	FromTime      string `json:"fromTime"`
	ToDayOfWeek   string `json:"toDayOfWeek"`
	ToTime        string `json:"toTime"`
}

// createScheduleBody is POST /on-calls. The team travels in x-team-id, the only
// way to set it on create; body teams/teamId are ignored. timezone is omitted to
// take the key owner's zone.
//
// PositionLabels is sent only when the schedule names a position: a create
// without it has none.
type createScheduleBody struct {
	Name           string      `json:"name"`
	Timezone       string      `json:"timezone,omitempty"`
	Layers         []layerBody `json:"layers"`
	PositionLabels *[]string   `json:"positionLabels,omitempty"`
}

// updateScheduleBody is PUT /on-calls/:id: a partial merge of only these keys.
// Each is a pointer so only the changed keys are sent; the provider never sends
// an empty name or timezone, which Spike ignores.
//
// PositionLabels left out keeps the stored names, and an empty list clears
// them, so it is a pointer to tell the two apart.
type updateScheduleBody struct {
	Name           *string   `json:"name,omitempty"`
	Timezone       *string   `json:"timezone,omitempty"`
	TeamID         *string   `json:"teamId,omitempty"`
	PositionLabels *[]string `json:"positionLabels,omitempty"`
}

// layerBody is a layer in a create body, or the body of POST/PUT /:id/layers.
// On a layer PUT it is a partial merge: an omitted key keeps the stored value,
// so the provider sends only the top-level keys that changed. CustomTimings is
// json.RawMessage so it can be an object (set), the literal null (clear) or
// omitted (keep) — omitempty drops it only when nil, never when it is `null`.
//
// The API also accepts a `desc`, but never reads it back, so the provider never
// sends one: an attribute Terraform could set but never observe would fail with
// "inconsistent result after apply".
//
// The position keys follow the same rule: Spike gives a new layer the defaults
// for any it leaves out, and an edit that leaves one out keeps the stored value
// (a null counts as left out). PositionLabels is a pointer so that an empty
// list, which clears the names, is sent rather than dropped.
type layerBody struct {
	Users           []string        `json:"users,omitempty"`
	Rotation        *rotationBody   `json:"rotation,omitempty"`
	CustomTimings   json.RawMessage `json:"customTimings,omitempty"`
	Concurrency     *int64          `json:"concurrency,omitempty"`
	PositionLabels  *[]string       `json:"positionLabels,omitempty"`
	PositionHandoff string          `json:"positionHandoff,omitempty"`
}

// rotationBody is a layer's rotation in a write body. It is always sent whole:
// HandoffDay is an explicit null when unset, because the server keeps an omitted
// handoffDay but clears it on null, and Handoff is never null, because null
// resets it to "00:00".
type rotationBody struct {
	Length     int64   `json:"length"`
	Unit       string  `json:"unit"`
	Handoff    string  `json:"handoff"`
	HandoffDay *string `json:"handoffDay"`
}

// getConfig reads a schedule's full configuration. It returns errScheduleNotFound
// for the route's own 404 (a missing or archived schedule, or one that is not
// this organisation's); a catch-all "route not found" 404 from a deployment
// without the route stays an error, so the caller learns the Spike API is older
// than this resource needs.
func (api scheduleAPI) getConfig(ctx context.Context, scheduleID string) (scheduleConfig, error) {
	if !validators.IsObjectID(scheduleID) {
		return scheduleConfig{}, fmt.Errorf("%q is not a Spike on-call schedule id", scheduleID)
	}
	var response struct {
		Data scheduleConfig `json:"data"`
	}
	request := client.Request{Method: http.MethodGet, Path: configPath(scheduleID)}
	if err := api.client.Do(ctx, request, &response); err != nil {
		if client.IsNotFound(err) {
			return scheduleConfig{}, errScheduleNotFound
		}
		return scheduleConfig{}, err
	}
	return response.Data, nil
}

// create posts a new schedule owned by teamID and returns it as serialized. The
// create is not atomic: a 5xx after the schedule is saved leaves an orphan, so
// it must never be retried.
func (api scheduleAPI) create(ctx context.Context, teamID string, body createScheduleBody) (scheduleConfig, error) {
	var response struct {
		Data scheduleConfig `json:"data"`
	}
	request := client.Request{Method: http.MethodPost, Path: schedulesPath, Body: body, TeamID: teamID}
	if err := api.client.Do(ctx, request, &response); err != nil {
		return scheduleConfig{}, err
	}
	if response.Data.ID == "" {
		return scheduleConfig{}, fmt.Errorf("POST %s: the response did not include the new schedule's id", schedulesPath)
	}
	return response.Data, nil
}

// updateSettings sends a partial PUT /on-calls/:id. It sends no x-team-id: a
// destroy must work after the team is gone, and here the header would only
// attribute activity. The provider never sends a no-op body.
func (api scheduleAPI) updateSettings(ctx context.Context, scheduleID string, body updateScheduleBody) error {
	request := client.Request{Method: http.MethodPut, Path: schedulesPath + "/" + scheduleID, Body: body}
	return api.client.Do(ctx, request, nil)
}

// addLayer appends a layer (POST /:id/layers). Spike sets its index to the
// current maximum plus one.
func (api scheduleAPI) addLayer(ctx context.Context, scheduleID string, body layerBody) error {
	request := client.Request{Method: http.MethodPost, Path: schedulesPath + "/" + scheduleID + "/layers", Body: body}
	return api.client.Do(ctx, request, nil)
}

// updateLayer merges changes into one layer (PUT /:id/layers/:layerId). Every
// layer PUT regenerates the layer's shifts, whatever it changes, so the caller
// sends it only for a layer that actually differs.
func (api scheduleAPI) updateLayer(ctx context.Context, scheduleID, layerID string, body layerBody) error {
	request := client.Request{Method: http.MethodPut, Path: layerPath(scheduleID, layerID), Body: body}
	return api.client.Do(ctx, request, nil)
}

// deleteLayer hard-deletes one layer (DELETE /:id/layers/:layerId). Spike
// answers 409 when it is the schedule's last layer.
func (api scheduleAPI) deleteLayer(ctx context.Context, scheduleID, layerID string) error {
	request := client.Request{Method: http.MethodDelete, Path: layerPath(scheduleID, layerID)}
	return api.client.Do(ctx, request, nil)
}

// archive deletes the schedule through DELETE /on-calls/:id. It sends no
// x-team-id, so a destroy still works after the schedule's team has been
// deleted. The route's own 404 (missing or already archived) is returned as
// errScheduleNotFound so the caller can treat it as success; a catch-all 404
// stays an error.
func (api scheduleAPI) archive(ctx context.Context, scheduleID string) error {
	request := client.Request{Method: http.MethodDelete, Path: schedulesPath + "/" + scheduleID}
	err := api.client.Do(ctx, request, nil)
	if client.IsNotFound(err) {
		return errScheduleNotFound
	}
	return err
}

// configPath is GET /on-calls/:id/config.
func configPath(scheduleID string) string {
	return schedulesPath + "/" + scheduleID + "/config"
}

// layerPath is /on-calls/:id/layers/:layerId.
func layerPath(scheduleID, layerID string) string {
	return schedulesPath + "/" + scheduleID + "/layers/" + layerID
}
