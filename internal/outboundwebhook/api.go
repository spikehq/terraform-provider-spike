package outboundwebhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spikehq/terraform-provider-spike/internal/client"
)

// webhooksPath is where the outbound webhook routes are mounted. Spike exposes
// the same routes under a few aliases; the provider only uses this one.
const webhooksPath = "/automation/webhooks"

// errWebhookNotFound means the webhook does not exist, is archived, or does not
// belong to the team the request named. Each call below decides which of
// Spike's answers mean that for its route, so the resource never inspects a
// status code itself.
var errWebhookNotFound = errors.New("the outbound webhook does not exist in Spike, or it was archived")

// webhooksAPI is the one owner of the outbound webhook routes and wire shapes.
type webhooksAPI struct {
	client *client.Client
}

// webhookDocument is an outbound webhook as GET /automation/webhooks/:id
// returns it, inside its {outboundIntegration} envelope.
//
// The response is a serialised document, which matters for three fields:
// defaults fill a missing method ('get') and type ('json'); an emptied
// metadata:{headers:{}} is dropped entirely; and desc is absent until
// something sets it, then comes back verbatim (even "").
//
// Metadata, which holds the request headers Spike sends with every delivery,
// is kept as raw JSON. Spike does not constrain its shape, so a webhook
// written by another API client can hold any JSON there: header values that
// are numbers or booleans, or headers that are not an object at all. Decoding
// it into a fixed shape here would make such a webhook unreadable; mapping.go
// decides what each shape means instead.
type webhookDocument struct {
	ID          string          `json:"_id"`
	Name        string          `json:"name"`
	Description *string         `json:"desc"`
	URL         string          `json:"url"`
	Method      string          `json:"method"`
	ContentType string          `json:"type"`
	Metadata    json.RawMessage `json:"metadata"`
	TeamIDs     []string        `json:"teams"`
	Archived    bool            `json:"archive"`
	CreatedAt   string          `json:"createdAt"`
}

// webhookSummary is one entry of GET /automation/webhooks. The list response
// does not apply schema defaults. Only the fields needed to find a webhook by
// name are decoded; its details are always re-read through get, so the list and
// by-id paths can never disagree about defaults.
type webhookSummary struct {
	ID   string `json:"_id"`
	Name string `json:"name"`
	URL  string `json:"url"`
}

// createRequest is the body of POST /automation/webhooks/create.
//
// This struct is a deliberate allow-list of the fields the provider sets:
// archive, slug, _id and the delivery counters are managed by Spike and must
// never be sent. The team travels only in teams; the create route does not read
// x-team-id.
type createRequest struct {
	Name        string           `json:"name"`
	Description *string          `json:"desc,omitempty"`
	URL         string           `json:"url"`
	Method      string           `json:"method"`
	ContentType string           `json:"type"`
	Metadata    *requestMetadata `json:"metadata,omitempty"`
	TeamIDs     []string         `json:"teams"`
}

// updateRequest is the body of PUT /automation/webhooks/:id/update.
//
// Update merges each key that is present, so the provider always sends every
// editable field:
//   - desc is "" to clear the description, because a null would leave the old
//     text in place;
//   - metadata replaces the stored object wholesale, so {headers:{}} is how every
//     header is removed.
//
// Update ignores teams and type, which is why team_id and content_type force a
// replacement instead of an update.
type updateRequest struct {
	Name        string          `json:"name"`
	Description string          `json:"desc"`
	URL         string          `json:"url"`
	Method      string          `json:"method"`
	Metadata    requestMetadata `json:"metadata"`
}

// requestMetadata carries headers on writes. Headers must never be nil in an
// update: a JSON null would be stored as metadata:{headers:null} rather than
// clearing the map.
type requestMetadata struct {
	Headers map[string]string `json:"headers"`
}

// featureFlagResponse is the body of create's 403: Spike's feature-flag check
// result itself.
//
// The top-level getAccessMessage is the plan's generic "Upgrade to Business"
// text. For a blocked or inactive organisation the real reason is nested one
// level deeper, and it is absent altogether when the org's plan is not in
// Spike's plan table, so the deepest message wins.
type featureFlagResponse struct {
	AccessMessage  string               `json:"getAccessMessage"`
	OrgFeatureFlag *featureFlagResponse `json:"orgFeatureFlag"`
}

// mostSpecificAccessMessage returns the most deeply nested getAccessMessage.
func (response featureFlagResponse) mostSpecificAccessMessage() string {
	if response.OrgFeatureFlag != nil {
		if nested := response.OrgFeatureFlag.mostSpecificAccessMessage(); nested != "" {
			return nested
		}
	}
	return strings.TrimSpace(response.AccessMessage)
}

// featureUnavailableError is create's 403: the organisation's plan does not
// include outbound webhooks, or the organisation is blocked or inactive. Only
// create is gated; read, update and archive keep working after a downgrade.
type featureUnavailableError struct {
	Reason string
	cause  error
}

func (e *featureUnavailableError) Error() string { return e.Reason }

func (e *featureUnavailableError) Unwrap() error { return e.cause }

// create saves a webhook and returns its id. The x-team-id header is sent for
// consistency with every other call for this webhook; only the body's teams
// decides where the webhook lives.
func (api webhooksAPI) create(ctx context.Context, teamID string, body createRequest) (string, error) {
	request := client.Request{Method: http.MethodPost, Path: webhooksPath + "/create", Body: body, TeamID: teamID}

	var created struct {
		ID string `json:"_id"`
	}
	err := api.client.Do(ctx, request, &created)
	if err != nil {
		return "", describeCreateError(err)
	}
	if created.ID == "" {
		return "", fmt.Errorf("%s %s: Spike answered without the new webhook's id", request.Method, request.Path)
	}
	return created.ID, nil
}

// describeCreateError turns create's feature-gate 403 into a
// featureUnavailableError carrying Spike's reason. Everything else is returned
// unchanged.
func describeCreateError(err error) error {
	apiError, ok := client.AsAPIError(err)
	if !ok || apiError.StatusCode != http.StatusForbidden {
		return err
	}
	var gate featureFlagResponse
	if json.Unmarshal(apiError.Body, &gate) != nil {
		return err
	}
	reason := gate.mostSpecificAccessMessage()
	if reason == "" {
		return err
	}
	return &featureUnavailableError{Reason: reason, cause: err}
}

// writeMayHaveHappened reports whether a failed create or archive could still
// have changed the webhook. Both routes save first and do their side effects
// (team lookup, activity log, notification emails) afterwards, so a 5xx, or a
// request whose answer never arrived, proves nothing either way. A 4xx is
// decided before any write.
func writeMayHaveHappened(err error) bool {
	apiError, ok := client.AsAPIError(err)
	if !ok {
		return true
	}
	return apiError.StatusCode >= http.StatusInternalServerError
}

// get reads one webhook through a team it belongs to.
//
// The route filters on the team in x-team-id and skips archived documents,
// answering the same 404 for a missing id, an archived webhook and a webhook
// outside the team alike. An x-team-id that no longer resolves to a team is a
// 500 rather than a 404, so callers must check the team still exists before
// asking. As with every other id the provider sends, the team must be one from
// the directory (the id-ownership rule), so callers only ever ask through a team
// the API key's organisation owns.
func (api webhooksAPI) get(ctx context.Context, teamID, webhookID string) (webhookDocument, error) {
	request := client.Request{Method: http.MethodGet, Path: webhookPath(webhookID), TeamID: teamID}

	var envelope struct {
		Webhook *webhookDocument `json:"outboundIntegration"`
	}
	err := api.client.Do(ctx, request, &envelope)
	if client.IsNotFound(err) {
		return webhookDocument{}, errWebhookNotFound
	}
	if err != nil {
		return webhookDocument{}, err
	}
	if envelope.Webhook == nil || envelope.Webhook.ID == "" {
		return webhookDocument{}, fmt.Errorf("%s %s: the response did not contain the webhook", request.Method, request.Path)
	}
	if envelope.Webhook.Archived {
		return webhookDocument{}, errWebhookNotFound
	}
	return *envelope.Webhook, nil
}

// list returns the team's active webhooks, most recently updated first. The
// route requires x-team-id (400 without it).
func (api webhooksAPI) list(ctx context.Context, teamID string) ([]webhookSummary, error) {
	request := client.Request{Method: http.MethodGet, Path: webhooksPath, TeamID: teamID}

	var response struct {
		Webhooks []webhookSummary `json:"outboundWebhook"`
	}
	if err := api.client.Do(ctx, request, &response); err != nil {
		return nil, err
	}
	return response.Webhooks, nil
}

// update rewrites a webhook's editable fields.
//
// Update answers {done:true} with no document, so callers re-read with get.
// When no webhook matches the id, Spike answers 'Integration not found' as a
// 500, not a 404.
func (api webhooksAPI) update(ctx context.Context, teamID, webhookID string, body updateRequest) error {
	request := client.Request{Method: http.MethodPut, Path: webhookPath(webhookID) + "/update", Body: body, TeamID: teamID}

	err := api.client.Do(ctx, request, nil)
	if isIntegrationNotFound(err) {
		return errWebhookNotFound
	}
	return err
}

// isIntegrationNotFound recognises update's not-found answer, which Spike sends
// as a 500 with this exact message.
func isIntegrationNotFound(err error) bool {
	apiError, ok := client.AsAPIError(err)
	return ok && apiError.StatusCode == http.StatusInternalServerError && apiError.Message == "Integration not found"
}

// archive soft-deletes a webhook; Spike has no hard delete and no restore. A
// missing id answers a 404, which counts as done. The archive is saved before
// its notification emails are prepared, so a 5xx can arrive after the webhook
// was already archived: callers confirm with get.
func (api webhooksAPI) archive(ctx context.Context, teamID, webhookID string) error {
	request := client.Request{Method: http.MethodDelete, Path: webhookPath(webhookID) + "/archive", TeamID: teamID}

	err := api.client.Do(ctx, request, nil)
	if client.IsNotFound(err) {
		return nil
	}
	return err
}

func webhookPath(webhookID string) string {
	return webhooksPath + "/" + url.PathEscape(webhookID)
}
