package escalationpolicy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/spikehq/terraform-provider-spike/internal/client"
	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// This file is the only place that knows the escalation-policy routes of the
// Spike API and the JSON they exchange:
//
//	POST /escalations/create
//	GET  /escalations/{id}
//	PUT  /escalations/{id}/update
//	POST /escalations/{id}/archive
//	GET  /escalations/dropdown

// escalationInUseCode marks the 409 that lists what still routes to a policy.
const escalationInUseCode = "ESCALATION_IN_USE"

// The codes Spike puts on the 4xx it answers a save with when a step names
// someone it will not page. Only the policy's
// own team may be alerted as a whole, only its members may be paged directly,
// and a schedule must be one the API key can open.
const (
	teamTargetNotFoundCode      = "TEAM_TARGET_NOT_FOUND"
	teamTargetTooLargeCode      = "TEAM_TARGET_TOO_LARGE"
	teamTargetNotPolicyTeamCode = "TEAM_TARGET_NOT_POLICY_TEAM"
	userNotInPolicyTeamCode     = "USER_NOT_IN_POLICY_TEAM"
	oncallTargetNotFoundCode    = "TARGET_NOT_FOUND"
)

// noSuchEscalationMessage is how update and archive say they found no policy
// to act on.
const noSuchEscalationMessage = "No such escalation found"

// alreadyArchivedMessage is the "already archived" 409, which carries no code.
const alreadyArchivedMessage = "This escalation is already archived"

// errPolicyArchived is update's answer for a policy that is archived, deleted
// or not in this organisation: Spike finds no active policy with this id to
// act on.
var errPolicyArchived = errors.New("the escalation policy is archived or no longer exists")

// errPolicyNotInTeam is archive's answer when the policy is not in the team
// sent as x-team-id, so the policy was moved to another team or is gone.
var errPolicyNotInTeam = errors.New("Spike does not list the escalation policy in that team")

// searchPageSize is how many policies the name search asks for per page.
const searchPageSize = 100

// searchPageLimit stops the name search from paging forever if the API keeps
// answering more:true.
const searchPageLimit = 50

// policyAPI makes the escalation-policy calls.
type policyAPI struct {
	client *client.Client
}

// policyBody is what create and update send. Spike calls the steps
// "escalation" on the way in and "escalate" on the way out.
type policyBody struct {
	Name string `json:"name"`
	// Description is always sent, "" when unset: update only touches desc when
	// the key is present, so omitting it could never clear it.
	Description string `json:"desc"`
	// DelayMinutes is always sent: update resets an omitted delay to 0.
	DelayMinutes int64         `json:"delay"`
	Steps        [][]alarmBody `json:"escalation"`
	// TeamIDs replaces the policy's teams on update whenever it is sent; left
	// out, the teams stay as they are. Create ignores it and takes the team
	// from x-team-id alone.
	TeamIDs []string `json:"teams,omitempty"`
}

// alarmBody is one target of a step as the API stores it. Spike's word for a
// target is "alarm".
type alarmBody struct {
	Via string `json:"via"`
	// Interval is the step's wait in minutes as a decimal string, repeated on
	// every alarm of the step. The engine reads it from the step's first alarm.
	Interval string           `json:"interval,omitempty"`
	User     *targetReference `json:"user,omitempty"`
	Oncall   *targetReference `json:"oncall,omitempty"`
	// Team pages every active member of the team.
	Team    *targetReference  `json:"team,omitempty"`
	Channel *channelBody      `json:"channel,omitempty"`
	Mention *labelledIdentity `json:"mention,omitempty"`
	// AlertCreatedBy is only ever a value Read found on a legacy private Slack
	// channel alarm, sent back unchanged so Spike keeps masking the channel's
	// name.
	AlertCreatedBy json.RawMessage `json:"alertCreatedBy,omitempty"`
}

// targetReference names a user, on-call schedule or team. Spike stamps its own
// display label into value, so the provider never sends one.
type targetReference struct {
	ID string `json:"id"`
	// Mode and Position are sent on a schedule only, and only when the target
	// pages someone other than everyone on call: Spike reads an alarm without a
	// mode as everyone, so a policy that never chooses keeps the body it always
	// had. Position is 0-based and accompanies mode "position" alone, since
	// Spike refuses it with any other mode.
	Mode     string `json:"mode,omitempty"`
	Position *int64 `json:"position,omitempty"`
}

// labelledIdentity is an id plus the label the dashboard shows for it.
type labelledIdentity struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

// channelBody is a Slack channel, an MS Teams channel or incoming webhook, or
// a Discord webhook. For webhooks the id is the secret webhook URL.
type channelBody struct {
	ID    string `json:"id"`
	Value string `json:"value"`
	// IsPrivate is re-sent for legacy private Slack channels only; without it
	// Spike would show the channel's real name to everyone.
	IsPrivate bool `json:"isPrivate,omitempty"`
}

// storedPolicy is the escalation document GET /escalations/{id} returns,
// decoding only what the provider maps. teamIds, oncalls, services, org,
// updatedAt and fromTemplate are deliberately ignored.
type storedPolicy struct {
	ID          string          `json:"_id"`
	Name        string          `json:"name"`
	Description *string         `json:"desc"`
	Delay       *float64        `json:"delay"`
	Steps       [][]storedAlarm `json:"escalate"`
	TeamIDs     []string        `json:"teams"`
	// Archived is always false in practice: GET filters archived policies out.
	// get still checks it, so an archived policy can never reach Terraform
	// state if that filter changes.
	Archived bool `json:"archive"`
	// Issues are recomputed on every GET. Create and update responses carry a
	// stale copy, which is why they are never read from there.
	Issues []storedIssue `json:"issues"`
}

// storedAlarm is one alarm as Spike stores it. The steps live in a schemaless
// field and hold whatever each client wrote over the years, so every field is
// decoded tolerantly.
type storedAlarm struct {
	Via            storedText       `json:"via"`
	Interval       json.RawMessage  `json:"interval"`
	User           *storedReference `json:"user"`
	Oncall         *storedReference `json:"oncall"`
	Team           *storedReference `json:"team"`
	Channel        *storedChannel   `json:"channel"`
	Mention        *storedReference `json:"mention"`
	AlertCreatedBy json.RawMessage  `json:"alertCreatedBy"`
}

// storedReference is a stored {id, value} pair. On a schedule it also carries
// who the alarm pages among the people on call: mode (absent means everyone)
// and, with mode "position", the 0-based position. GET adds positionExists to a
// position alarm, false when no layer of the schedule reaches that position;
// it is worked out on every read and never stored.
type storedReference struct {
	ID             storedText      `json:"id"`
	Value          storedText      `json:"value"`
	Mode           storedText      `json:"mode"`
	Position       json.RawMessage `json:"position"`
	PositionExists json.RawMessage `json:"positionExists"`
}

// UnmarshalJSON treats anything but an object as absent. Every alert sender
// reads reference.id, so a legacy bare string pages no one; Read shows it as
// unset and the next apply rewrites it.
func (reference *storedReference) UnmarshalJSON(data []byte) error {
	*reference = storedReference{}
	if !isJSONObject(data) {
		return nil
	}
	type referenceFields storedReference
	return json.Unmarshal(data, (*referenceFields)(reference))
}

// storedChannel is a stored channel. GET masks legacy private Slack channels
// and moves the real id and name to originalId and originalName.
type storedChannel struct {
	ID           storedText      `json:"id"`
	Value        storedText      `json:"value"`
	OriginalID   storedText      `json:"originalId"`
	OriginalName storedText      `json:"originalName"`
	IsPrivate    json.RawMessage `json:"isPrivate"`
	// Webhook is a legacy MS Teams flag, true/"true"/"false", that overrides
	// the engine's URL detection.
	Webhook json.RawMessage `json:"webhook"`
}

// UnmarshalJSON treats anything but an object as absent, for the same reason
// as storedReference: the senders read channel.id.
func (channel *storedChannel) UnmarshalJSON(data []byte) error {
	*channel = storedChannel{}
	if !isJSONObject(data) {
		return nil
	}
	type channelFields storedChannel
	return json.Unmarshal(data, (*channelFields)(channel))
}

// realID is the channel's stored id, looking through the private-channel mask.
func (channel storedChannel) realID() storedText {
	if channel.OriginalID != "" {
		return channel.OriginalID
	}
	return channel.ID
}

// realName is the channel's stored label, looking through the mask.
func (channel storedChannel) realName() storedText {
	if channel.OriginalName != "" {
		return channel.OriginalName
	}
	return channel.Value
}

// storedIssue is one "needs attention" finding.
type storedIssue struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// storedText decodes a scalar from a schemaless field: a string as itself,
// a number or boolean as its JSON text, and null, objects and arrays as "".
type storedText string

func (text *storedText) UnmarshalJSON(data []byte) error {
	var plain string
	if json.Unmarshal(data, &plain) == nil {
		*text = storedText(plain)
		return nil
	}
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) || isJSONObject(trimmed) || bytes.HasPrefix(trimmed, []byte("[")) {
		*text = ""
		return nil
	}
	*text = storedText(trimmed)
	return nil
}

func isJSONObject(data []byte) bool {
	return bytes.HasPrefix(bytes.TrimSpace(data), []byte("{"))
}

// policySummary is one result of the name search.
type policySummary struct {
	ID   string `json:"_id"`
	Name string `json:"name"`
}

// policyInUseError says what still routes incidents to a policy, by name.
// Integration tokens are credentials and are never decoded.
type policyInUseError struct {
	IntegrationNames []string
	AlertRuleNames   []string
}

func (e *policyInUseError) Error() string {
	return fmt.Sprintf("the escalation policy is still used by %d integration(s) and %d alert rule(s)",
		len(e.IntegrationNames), len(e.AlertRuleNames))
}

// replacementRejectedError is archive's 400 for a replacement policy Spike
// will not move anything to: the policy itself, one that is not in the
// archiving team, or an archived one. Those checks are the only 400s the
// archive route has.
type replacementRejectedError struct {
	// Reason is Spike's own message, such as "Replacement escalation not found".
	Reason string
}

func (e *replacementRejectedError) Error() string {
	return "Spike refused the replacement policy: " + e.Reason
}

// createMayHaveSavedError wraps a create failure after which the new policy
// may nevertheless exist. Spike validates everything before it saves, so a 4xx
// proves nothing was saved; but it saves before it finishes answering, so a
// server error, a lost response or an answer without an id proves nothing
// either way.
type createMayHaveSavedError struct {
	cause error
}

func (e *createMayHaveSavedError) Error() string { return e.cause.Error() }

func (e *createMayHaveSavedError) Unwrap() error { return e.cause }

// create saves a new policy in teamID and returns its id.
//
// The team travels only in x-team-id; a missing or unresolvable header is a
// 400 "Team is required". The response is the bare document, not the
// {escalation} envelope GET uses.
//
// A failure that does not prove the policy was left unsaved comes back as a
// *createMayHaveSavedError. The client never retries a POST.
func (api policyAPI) create(ctx context.Context, teamID string, body policyBody) (string, error) {
	body.TeamIDs = nil

	var created struct {
		ID string `json:"_id"`
	}
	request := client.Request{Method: http.MethodPost, Path: "/escalations/create", TeamID: teamID, Body: body}
	err := api.client.Do(ctx, request, &created)
	status := client.StatusCode(err)
	switch {
	case err != nil && status >= 400 && status < 500:
		return "", err
	case err != nil:
		return "", &createMayHaveSavedError{cause: err}
	case !validators.IsObjectID(created.ID):
		return "", &createMayHaveSavedError{
			cause: errors.New("POST /escalations/create succeeded but did not return the new policy's id"),
		}
	}
	return created.ID, nil
}

// get reads one policy. found is false only when Spike itself says the policy
// is gone: a missing, archived or other-organisation id answers the render404
// body {not_found:true}. Any other 404, such as a proxy's error page, says
// nothing about the policy and is returned as an error.
func (api policyAPI) get(ctx context.Context, policyID string) (policy storedPolicy, found bool, err error) {
	path, err := policyPath(policyID, "")
	if err != nil {
		return storedPolicy{}, false, err
	}

	var envelope struct {
		Escalation storedPolicy `json:"escalation"`
	}
	err = api.client.Do(ctx, client.Request{Method: http.MethodGet, Path: path}, &envelope)
	if isRender404(err) {
		return storedPolicy{}, false, nil
	}
	if err != nil {
		return storedPolicy{}, false, err
	}
	if envelope.Escalation.ID == "" {
		return storedPolicy{}, false, fmt.Errorf("GET %s answered without an escalation policy", path)
	}
	if envelope.Escalation.Archived {
		return storedPolicy{}, false, nil
	}
	return envelope.Escalation, true, nil
}

// update replaces the policy's name, description, delay and steps, and its
// teams when body.TeamIDs is set. x-team-id plays no part in it. It returns
// errPolicyArchived when Spike finds no active policy with this id.
func (api policyAPI) update(ctx context.Context, policyID string, body policyBody) error {
	path, err := policyPath(policyID, "/update")
	if err != nil {
		return err
	}
	err = api.client.Do(ctx, client.Request{Method: http.MethodPut, Path: path, Body: body}, nil)
	if isNoSuchEscalation(err) {
		return errPolicyArchived
	}
	return err
}

// archive soft-deletes the policy, acting for teamID, which must be one of the
// policy's teams; a missing team header is a server error, so the provider
// always sends one.
//
// It returns nil on success and on the 409 that says the policy is already
// archived. The handler's other answers become:
//   - errPolicyNotInTeam for its 404: no policy with this id in teamID;
//   - *policyInUseError for the 409 listing what still routes to the policy;
//   - *replacementRejectedError for a 400 about replacementPolicyID.
//
// With replacementPolicyID set, Spike first repoints those integrations and
// alert rules to the replacement, then archives.
func (api policyAPI) archive(ctx context.Context, policyID, teamID, replacementPolicyID string) error {
	path, err := policyPath(policyID, "/archive")
	if err != nil {
		return err
	}

	body := struct {
		ReplacementPolicyID string `json:"replacementEscalationId,omitempty"`
	}{ReplacementPolicyID: replacementPolicyID}

	err = api.client.Do(ctx, client.Request{Method: http.MethodPost, Path: path, TeamID: teamID, Body: body}, nil)
	apiError, isAPIError := client.AsAPIError(err)
	switch {
	case err == nil:
		return nil
	case isNoSuchEscalation(err):
		return errPolicyNotInTeam
	case !isAPIError:
		return err
	case apiError.StatusCode == http.StatusConflict && apiError.Message == alreadyArchivedMessage:
		return nil
	case apiError.StatusCode == http.StatusConflict:
		if inUse := policyInUseErrorFrom(apiError.Body); inUse != nil {
			return inUse
		}
		return err
	case apiError.StatusCode == http.StatusBadRequest && replacementPolicyID != "":
		return &replacementRejectedError{Reason: apiError.Message}
	}
	return err
}

// policyInUseErrorFrom decodes the ESCALATION_IN_USE body
// {code, integrations: [{_id, token, name}], alertRules: [{_id, name}]},
// keeping names only: integration tokens are credentials and are never
// decoded. It returns nil for any other body.
func policyInUseErrorFrom(body []byte) *policyInUseError {
	var conflict struct {
		Code         string `json:"code"`
		Integrations []struct {
			Name string `json:"name"`
		} `json:"integrations"`
		AlertRules []struct {
			Name string `json:"name"`
		} `json:"alertRules"`
	}
	if json.Unmarshal(body, &conflict) != nil || conflict.Code != escalationInUseCode {
		return nil
	}

	inUse := &policyInUseError{}
	for _, integration := range conflict.Integrations {
		inUse.IntegrationNames = append(inUse.IntegrationNames, integration.Name)
	}
	for _, rule := range conflict.AlertRules {
		inUse.AlertRuleNames = append(inUse.AlertRuleNames, rule.Name)
	}
	return inUse
}

// searchByName lists the active policies of teamID whose name contains query,
// ignoring case, newest first. Pages start at 1: page=0 silently returns the
// second page. Paging stops on the `more` flag, because totalPages is 0
// whenever everything fits on one page.
func (api policyAPI) searchByName(ctx context.Context, teamID, query string) ([]policySummary, error) {
	var found []policySummary
	for page := 1; page <= searchPageLimit; page++ {
		var response struct {
			Results    []policySummary `json:"results"`
			Pagination struct {
				More bool `json:"more"`
			} `json:"pagination"`
		}
		request := client.Request{
			Method: http.MethodGet,
			Path:   "/escalations/dropdown",
			Query: url.Values{
				"q":       {query},
				"team":    {teamID},
				"page":    {strconv.Itoa(page)},
				"perPage": {strconv.Itoa(searchPageSize)},
			},
		}
		if err := api.client.Do(ctx, request, &response); err != nil {
			return nil, err
		}
		found = append(found, response.Results...)
		if !response.Pagination.More {
			return found, nil
		}
	}
	return nil, fmt.Errorf("more than %d escalation policies match %q; look the policy up by id instead",
		searchPageSize*searchPageLimit, query)
}

// isRender404 reports Spike's own not-found body,
// {not_found:true, "need_help?": …}.
func isRender404(err error) bool {
	apiError, isAPIError := client.AsAPIError(err)
	if !isAPIError || apiError.StatusCode != http.StatusNotFound {
		return false
	}
	var body struct {
		NotFound bool `json:"not_found"`
	}
	return json.Unmarshal(apiError.Body, &body) == nil && body.NotFound
}

// isNoSuchEscalation reports the escalation handlers' own 404,
// {message: "No such escalation found"}.
func isNoSuchEscalation(err error) bool {
	apiError, isAPIError := client.AsAPIError(err)
	return isAPIError && apiError.StatusCode == http.StatusNotFound && apiError.Message == noSuchEscalationMessage
}

// policyPath builds /escalations/{id}{suffix}. A malformed id would be a server
// error upstream rather than a clean 404, so the id's format is validated here
// and a malformed one never reaches Spike.
func policyPath(policyID, suffix string) (string, error) {
	if !validators.IsObjectID(policyID) {
		return "", fmt.Errorf("%q is not an escalation policy id (24 lowercase hexadecimal characters)", policyID)
	}
	return "/escalations/" + policyID + suffix, nil
}
