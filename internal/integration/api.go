package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/spikehq/terraform-provider-spike/internal/client"
)

// This file is the only place that knows the integration routes and their
// wire shapes.

const (
	createPath         = "/integrations/create"
	listPath           = "/integrations"
	availableTypesPath = "/integrations/available"
	disableTogglePath  = "/integrations/disable"

	// listPageSize is how many integrations one list request asks for. The
	// list route imposes no maximum page size.
	listPageSize = 100
)

// integrationPath addresses one integration by its _id. The read and update
// routes also accept the token, but the token is a secret and request URLs can
// be logged, so the provider only ever puts the _id in the path.
func integrationPath(integrationID string) string {
	return "/integrations/" + url.PathEscape(integrationID)
}

// integrationAPI calls the integration routes with the provider's client.
type integrationAPI struct {
	client *client.Client
}

// integrationRecord is an integration as the API returns it.
//
// GET /integrations/{id} returns a lean document that does not apply schema
// defaults: an integration created before a setting existed simply lacks that
// key. Every setting is therefore a pointer, and mapping.go decides what a
// missing key means.
type integrationRecord struct {
	ID       string `json:"_id"`
	Token    string `json:"token"`
	Slug     string `json:"slug"`
	TypeName string `json:"name"`

	CustomName  *string `json:"customName"`
	Description *string `json:"desc"`

	Teams      []string  `json:"teams"`
	Service    reference `json:"service"`
	Escalation reference `json:"escalation"`

	AckTimeout                 *float64            `json:"ackTimeout"`
	RepeatEscalation           *bool               `json:"repeatEscalation"`
	DisableIncidentSuppression *bool               `json:"disableIncidentSuppression"`
	TimerResolve               *timerResolveRecord `json:"timerResolve"`
	Disabled                   *bool               `json:"disabled"`
	EmailHooks                 *bool               `json:"emailHooks"`
	Archived                   *bool               `json:"archive"`
}

// timerResolveRecord is the stored auto-resolve setting. Legacy and
// dashboard-edited documents can hold fractional times, and a disabled
// setting can still carry a time and unit (see autoResolveFromRecord).
type timerResolveRecord struct {
	Enabled *bool    `json:"enabled"`
	Time    *float64 `json:"time"`
	Unit    *string  `json:"unit"`
}

// reference is a link to another record. GET populates it into a full object,
// while the create and update responses and list rows carry the bare id, and a
// reference to a document that no longer exists populates to null. All three
// decode to the id, or "" when there is none.
type reference struct {
	ID string
}

// UnmarshalJSON accepts an id string, a populated object with an _id, or null.
func (ref *reference) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	switch {
	case bytes.Equal(trimmed, []byte("null")):
		ref.ID = ""
		return nil
	case bytes.HasPrefix(trimmed, []byte(`"`)):
		return json.Unmarshal(trimmed, &ref.ID)
	default:
		var populated struct {
			ID string `json:"_id"`
		}
		if err := json.Unmarshal(trimmed, &populated); err != nil {
			return fmt.Errorf("a reference must be an id or an object with an _id: %w", err)
		}
		ref.ID = populated.ID
		return nil
	}
}

// createRequest is the body of POST /integrations/create. Create accepts
// exactly these keys and ignores disableIncidentSuppression, disabled and the
// x-team-id header, so those are applied by follow-up calls and the team
// travels in teams. Empty optional values are omitted, because create rejects
// an empty escalation as an invalid id rather than treating it as unset.
type createRequest struct {
	Slug             string               `json:"slug"`
	Service          string               `json:"service"`
	Escalation       string               `json:"escalation"`
	Teams            []string             `json:"teams"`
	CustomName       string               `json:"customName,omitempty"`
	Description      string               `json:"desc,omitempty"`
	AckTimeout       *int64               `json:"ackTimeout,omitempty"`
	RepeatEscalation bool                 `json:"repeatEscalation"`
	TimerResolve     *timerResolveSetting `json:"timerResolve,omitempty"`
}

// updateRequest is the body of PUT /integrations/{id}/update, a partial merge:
// a nil field is left unchanged.
//
// Update re-validates every reference it is given, even an unchanged one, so
// resending a service that was archived since would fail an unrelated rename.
// Only changed fields may be set here; newUpdateRequest in mapping.go
// guarantees that.
type updateRequest struct {
	Slug                       *string              `json:"slug,omitempty"`
	CustomName                 *string              `json:"customName,omitempty"`
	Description                *string              `json:"desc,omitempty"`
	Service                    *string              `json:"service,omitempty"`
	Escalation                 *string              `json:"escalation,omitempty"`
	AckTimeout                 *ackTimeoutChange    `json:"ackTimeout,omitempty"`
	RepeatEscalation           *bool                `json:"repeatEscalation,omitempty"`
	DisableIncidentSuppression *bool                `json:"disableIncidentSuppression,omitempty"`
	TimerResolve               *timerResolveSetting `json:"timerResolve,omitempty"`
}

// isEmpty reports whether the update would change nothing.
func (request updateRequest) isEmpty() bool {
	return request == updateRequest{}
}

// ackTimeoutChange is a new ack timeout, or an explicit JSON null that removes
// it. Update assigns ackTimeout whenever the key is present, and sending null
// removes the stored timeout.
type ackTimeoutChange struct {
	minutes *int64
}

// MarshalJSON writes the minutes, or null to remove the timeout.
func (change ackTimeoutChange) MarshalJSON() ([]byte, error) {
	if change.minutes == nil {
		return []byte("null"), nil
	}
	return json.Marshal(*change.minutes)
}

// timerResolveSetting is the auto-resolve setting as the API accepts it. To
// turn auto-resolve off the provider sends exactly {"enabled": false}: update
// replaces the nested object whole, which drops time and unit, and Spike
// auto-resolves whenever a time and unit are set, whatever enabled says.
type timerResolveSetting struct {
	Enabled bool   `json:"enabled"`
	Time    int64  `json:"time,omitempty"`
	Unit    string `json:"unit,omitempty"`
}

// integrationType is one entry of the integration type catalog.
type integrationType struct {
	Name        string  `json:"name"`
	Slug        string  `json:"slug"`
	Description *string `json:"desc"`
	DocsURL     string  `json:"kb"`
}

// create sends POST /integrations/create. It is never retried: nothing makes
// the call idempotent, so a retry after a lost response creates a second
// integration with a different token.
func (api integrationAPI) create(ctx context.Context, body createRequest) (integrationRecord, error) {
	var created integrationRecord
	err := api.client.Do(ctx, client.Request{Method: http.MethodPost, Path: createPath, Body: body}, &created)
	return created, err
}

// get reads one integration by its _id. found is false when the integration
// is archived, belongs to another organisation or never existed: the API
// answers all three with 404 "Integration not found", and the archive flag is
// checked too in case a future version starts returning archived records.
func (api integrationAPI) get(ctx context.Context, integrationID string) (record integrationRecord, found bool, err error) {
	return api.read(ctx, client.Request{Method: http.MethodGet, Path: integrationPath(integrationID)})
}

// getByToken reads one integration by its token, which is what the dashboard
// shows in its URLs. The token is a secret, so it never reaches a log line or
// an error message.
func (api integrationAPI) getByToken(ctx context.Context, token string) (record integrationRecord, found bool, err error) {
	record, found, err = api.read(ctx, client.Request{
		Method:      http.MethodGet,
		Path:        "/integrations/" + url.PathEscape(token),
		DisplayPath: "/integrations/{token}",
	})
	return record, found, err
}

func (api integrationAPI) read(ctx context.Context, request client.Request) (integrationRecord, bool, error) {
	var response struct {
		Integration *integrationRecord `json:"integration"`
	}
	err := api.client.Do(ctx, request, &response)
	if client.IsNotFound(err) {
		return integrationRecord{}, false, nil
	}
	if err != nil {
		return integrationRecord{}, false, err
	}
	if response.Integration == nil || response.Integration.ID == "" {
		return integrationRecord{}, false, fmt.Errorf("%s %s: the response did not contain an integration",
			request.Method, displayPath(request))
	}
	if response.Integration.Archived != nil && *response.Integration.Archived {
		return integrationRecord{}, false, nil
	}
	return *response.Integration, true, nil
}

// update sends PUT /integrations/{id}/update, addressing the integration by
// its _id.
func (api integrationAPI) update(ctx context.Context, integrationID string, body updateRequest) error {
	return api.client.Do(ctx, client.Request{
		Method: http.MethodPut,
		Path:   integrationPath(integrationID) + "/update",
		Body:   body,
	}, nil)
}

// toggleEnabled flips the integration between enabled and disabled.
//
// PUT /integrations/disable is a toggle, not a setter: it flips the current
// value. Callers must read the current value first and call this only when it
// differs, then read again to confirm. The route takes the _id in the body.
func (api integrationAPI) toggleEnabled(ctx context.Context, integrationID string) error {
	body := map[string]string{"integrationId": integrationID}
	return api.client.Do(ctx, client.Request{Method: http.MethodPut, Path: disableTogglePath, Body: body}, nil)
}

// archive soft-deletes the integration: DELETE /integrations/{token}/archive.
//
// This route matches the token only, so the secret has to go in the path;
// DisplayPath keeps it out of logs and errors. Archiving an integration that is
// already archived still succeeds, and a 404 means no integration of this org
// has the token: nothing is left to archive, which is not an error either.
func (api integrationAPI) archive(ctx context.Context, token string) error {
	err := api.client.Do(ctx, client.Request{
		Method:      http.MethodDelete,
		Path:        "/integrations/" + url.PathEscape(token) + "/archive",
		DisplayPath: "/integrations/{token}/archive",
	}, nil)
	if client.IsNotFound(err) {
		return nil
	}
	return err
}

// findByName lists the team's active integrations whose name contains name
// and returns those whose name is exactly name. The list route matches q as a
// case-insensitive substring of customName and pages through results, so this
// keeps asking until it has seen every match. The team goes in the teams query
// parameter so the list stays scoped to that team.
func (api integrationAPI) findByName(ctx context.Context, teamID, name string) ([]integrationRecord, error) {
	var matches []integrationRecord
	for page := 1; ; page++ {
		query := url.Values{}
		query.Set("teams", teamID)
		query.Set("q", name)
		query.Set("perPage", strconv.Itoa(listPageSize))
		query.Set("page", strconv.Itoa(page))

		var response struct {
			Integrations []integrationRecord `json:"integrations"`
			Skip         int                 `json:"skip"`
			Total        int                 `json:"total"`
		}
		err := api.client.Do(ctx, client.Request{Method: http.MethodGet, Path: listPath, Query: query}, &response)
		if err != nil {
			return nil, err
		}

		for _, row := range response.Integrations {
			if row.CustomName != nil && *row.CustomName == name {
				matches = append(matches, row)
			}
		}

		seenSoFar := response.Skip + len(response.Integrations)
		if len(response.Integrations) == 0 || seenSoFar >= response.Total {
			return matches, nil
		}
	}
}

// availableTypes reads the integration type catalog, keyed by the value that
// create accepts as slug. The key is not always the entry's own slug field:
// key "influx" carries slug "influxdata", and create rejects "influxdata".
func (api integrationAPI) availableTypes(ctx context.Context) (map[string]integrationType, error) {
	var catalog map[string]integrationType
	err := api.client.Do(ctx, client.Request{Method: http.MethodGet, Path: availableTypesPath}, &catalog)
	return catalog, err
}

// mayHaveBeenApplied reports whether a failed write could still have taken
// effect. Several integration writes save first and only then do follow-up
// work that can fail (create updates the organisation, update writes an
// activity log, archive sends emails), and a request that got no answer at all
// may have landed too. Such failures must be checked with a fresh read before
// they are reported.
func mayHaveBeenApplied(err error) bool {
	if err == nil {
		return false
	}
	statusCode := client.StatusCode(err)
	return statusCode == 0 || statusCode >= http.StatusInternalServerError
}

func displayPath(request client.Request) string {
	if request.DisplayPath != "" {
		return request.DisplayPath
	}
	return request.Path
}
