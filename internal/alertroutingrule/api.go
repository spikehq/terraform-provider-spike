package alertroutingrule

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"github.com/spikehq/terraform-provider-spike/internal/client"
)

// This file is the only place in the package that knows a Spike route or a
// JSON key. Alert routing rules are called "AlertConfig" records in Spike's
// API and are served under several aliases; the provider uses the canonical
// /automation/rules.

const rulesRoute = "/automation/rules"

// rulesAPI makes this package's calls: the rule's own routes, plus the
// read-only lookups that confirm the ids a rule references are real.
type rulesAPI struct {
	client *client.Client
}

// ruleRequestBody is the body of both create and update.
//
// Update is a full replace: name and desc are assigned unconditionally, so an
// omitted key erases the value. Create persists whatever keys the body
// carries, so a stray key such as `archive` would be stored. Hence the body
// always carries exactly these keys.
//
// teams is ignored for ownership on create (the x-team-id header decides the
// owning team), but the changeIntegration check reads it on both create and
// update, so it is always sent.
//
// What the rule checks and does travels in one of two formats, never both: a
// body with both would have its conditions and actions replace branch 1.
// conditions and actions are the one-branch form every version of the
// provider has sent; branches is the whole list of an if/else, and replaces
// the stored list on update (a branch with the _id of a stored one keeps it,
// one without is new, one left out is removed).
//
// __v is the version of the rule as Terraform last read it, sent on update
// only: Spike refuses the update with 409 ALERT_RULE_CHANGED when the rule has
// been saved since, so a change made in the dashboard is never overwritten
// unseen.
type ruleRequestBody struct {
	Name         string             `json:"name"`
	Description  string             `json:"desc"`
	Teams        []string           `json:"teams"`
	AppliesToAll bool               `json:"appliesToAll"`
	Integrations []string           `json:"integrations"`
	Services     []string           `json:"services"`
	Conditions   *[][]wireCondition `json:"conditions,omitempty"`
	Actions      *[]wireAction      `json:"actions,omitempty"`
	Branches     *[]wireBranch      `json:"branches,omitempty"`
	Version      *int64             `json:"__v,omitempty"`
}

// wireBranch is one branch of a branches body. _id names the stored branch it
// replaces and name keeps the name Spike stores; Spike drops a name on the
// first branch, which goes by the rule's.
type wireBranch struct {
	ID         string            `json:"_id,omitempty"`
	Name       string            `json:"name,omitempty"`
	Conditions [][]wireCondition `json:"conditions"`
	Actions    []wireAction      `json:"actions"`
}

// createRuleBody adds `enabled`, which create honours and update ignores.
type createRuleBody struct {
	ruleRequestBody
	Enabled bool `json:"enabled"`
}

// wireCondition is one condition as Spike's engine reads it. Only the keys its
// type uses are present. text is always a JSON string: the engine trims it,
// which fails on a number.
type wireCondition struct {
	ConditionType string  `json:"conditionType"`
	Comparator    string  `json:"comparator,omitempty"`
	Text          string  `json:"text,omitempty"`
	Keypair       string  `json:"keypair,omitempty"`
	Occurrences   int64   `json:"occurrences,omitempty"`
	Timeframe     int64   `json:"timeframe,omitempty"`
	Priority      string  `json:"priority,omitempty"`
	Severity      string  `json:"severity,omitempty"`
	Start         string  `json:"start,omitempty"`
	End           string  `json:"end,omitempty"`
	Timezone      string  `json:"timezone,omitempty"`
	Days          []int64 `json:"days,omitempty"`
	// The on-call conditions' keys. count is a pointer so that 0, "nobody is
	// on call", is sent.
	Team      string `json:"team,omitempty"`
	Oncall    string `json:"oncall,omitempty"`
	User      string `json:"user,omitempty"`
	Count     *int64 `json:"count,omitempty"`
	State     string `json:"state,omitempty"`
	ScopeKind string `json:"scopeKind,omitempty"`
}

// wireAction is one action as Spike's engine reads it.
//
// reassignIncident names a responder as user, user and team (the team the
// user is added through, which the incident is shared with), or oncall (a
// schedule whose on-call person is added when the rule fires).
//
// sendAlert is the STRING "true" or "false": the engine treats only the
// string "true" as enabled, so a JSON boolean true would mean false.
type wireAction struct {
	ActionType             string `json:"actionType"`
	User                   string `json:"user,omitempty"`
	Oncall                 string `json:"oncall,omitempty"`
	Team                   string `json:"team,omitempty"`
	Escalation             string `json:"escalation,omitempty"`
	OutboundWebhook        string `json:"outboundWebhook,omitempty"`
	DestinationTeam        string `json:"destinationTeam,omitempty"`
	DestinationIntegration string `json:"destinationIntegration,omitempty"`
	Priority               string `json:"priority,omitempty"`
	Severity               string `json:"severity,omitempty"`
	SendAlert              string `json:"sendAlert,omitempty"`
	Time                   int64  `json:"time,omitempty"`
	Unit                   string `json:"unit,omitempty"`
	// Targets are pageTargets': whom to page. A page has no channel choice,
	// so there is no `via`.
	Targets []wireTarget `json:"targets,omitempty"`
}

// wireTarget is one target of a pageTargets action. Team is the team a user
// is paged through; everyone names no id.
type wireTarget struct {
	Kind string `json:"kind"`
	ID   string `json:"id,omitempty"`
	Team string `json:"team,omitempty"`
}

// storedRule is the rule as GET /automation/rules/{id} returns it.
//
// Spike answers what the rule checks and does twice: as branches, the whole
// list in the order Spike checks it, and as conditions and actions, which are
// always branch 1. branches is read whenever it is present; an API from before
// branches answers only conditions and actions.
//
// Only what the provider maps is decoded, and references are reduced to their
// id alone rather than the full populated document. conditions and actions are
// schemaless and come back verbatim, with whatever JSON types they were
// written with, so they stay raw here. mapping.go walks them the way Spike's
// engine does (a malformed group or entry must not fail the whole decode) and
// decodes each entry into storedCondition or storedAction below.
type storedRule struct {
	ID              string          `json:"_id"`
	Name            string          `json:"name"`
	Description     *string         `json:"desc"`
	Enabled         *bool           `json:"enabled"`
	AllIntegrations *bool           `json:"allIntegrations"`
	Org             documentRef     `json:"org"`
	Teams           []documentRef   `json:"teams"`
	Integrations    []documentRef   `json:"integrations"`
	Services        []documentRef   `json:"services"`
	Conditions      json.RawMessage `json:"conditions"`
	Actions         json.RawMessage `json:"actions"`
	Branches        json.RawMessage `json:"branches"`
	Version         *int64          `json:"__v"`
}

// storedCondition is one entry of a stored condition group, with the keys
// Spike's engine reads. conditions is a schemaless field, so each value comes
// back with whatever JSON type it was written with: the dashboard stores
// counts as strings and numeric text as a number. The values therefore stay
// raw, and mapping.go interprets them the way the engine does.
type storedCondition struct {
	ConditionType json.RawMessage
	Comparator    json.RawMessage
	Text          json.RawMessage
	Keypair       json.RawMessage
	Occurrences   json.RawMessage
	Timeframe     json.RawMessage
	Priority      json.RawMessage
	Severity      json.RawMessage
	Start         json.RawMessage
	End           json.RawMessage
	Timezone      json.RawMessage
	Days          json.RawMessage
	Team          json.RawMessage
	Oncall        json.RawMessage
	User          json.RawMessage
	Count         json.RawMessage
	State         json.RawMessage
	ScopeKind     json.RawMessage
}

// UnmarshalJSON takes the keys exactly as spelled on the wire. JavaScript
// property names are case-sensitive, whereas encoding/json would also match
// "Text" to text, which the engine never reads.
func (entry *storedCondition) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*entry = storedCondition{
		ConditionType: fields["conditionType"],
		Comparator:    fields["comparator"],
		Text:          fields["text"],
		Keypair:       fields["keypair"],
		Occurrences:   fields["occurrences"],
		Timeframe:     fields["timeframe"],
		Priority:      fields["priority"],
		Severity:      fields["severity"],
		Start:         fields["start"],
		End:           fields["end"],
		Timezone:      fields["timezone"],
		Days:          fields["days"],
		Team:          fields["team"],
		Oncall:        fields["oncall"],
		User:          fields["user"],
		Count:         fields["count"],
		State:         fields["state"],
		ScopeKind:     fields["scopeKind"],
	}
	return nil
}

// storedAction is one stored action, with the keys Spike's engine reads. Like
// conditions, actions is a schemaless field whose values keep the JSON type
// they were written with. The display names the read response injects,
// `reassignTo`, and the dashboard's bookkeeping keys are not read.
type storedAction struct {
	ActionType             json.RawMessage
	User                   json.RawMessage
	Oncall                 json.RawMessage
	Team                   json.RawMessage
	Escalation             json.RawMessage
	OutboundWebhook        json.RawMessage
	DestinationTeam        json.RawMessage
	DestinationIntegration json.RawMessage
	Priority               json.RawMessage
	Severity               json.RawMessage
	SendAlert              json.RawMessage
	Time                   json.RawMessage
	Unit                   json.RawMessage
	Targets                json.RawMessage
}

// UnmarshalJSON takes the keys exactly as spelled on the wire, for the same
// reason as storedCondition's.
func (entry *storedAction) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*entry = storedAction{
		ActionType:             fields["actionType"],
		User:                   fields["user"],
		Oncall:                 fields["oncall"],
		Team:                   fields["team"],
		Escalation:             fields["escalation"],
		OutboundWebhook:        fields["outboundWebhook"],
		DestinationTeam:        fields["destinationTeam"],
		DestinationIntegration: fields["destinationIntegration"],
		Priority:               fields["priority"],
		Severity:               fields["severity"],
		SendAlert:              fields["sendAlert"],
		Time:                   fields["time"],
		Unit:                   fields["unit"],
		Targets:                fields["targets"],
	}
	return nil
}

// documentRef is a reference that may come back as a bare id string or as a
// populated document; either way only its _id is kept.
type documentRef struct {
	ID string
}

// UnmarshalJSON accepts "<id>" and {"_id": "<id>", ...}.
func (reference *documentRef) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if len(trimmed) > 0 && trimmed[0] == '"' {
		return json.Unmarshal(trimmed, &reference.ID)
	}
	var document struct {
		ID string `json:"_id"`
	}
	if err := json.Unmarshal(trimmed, &document); err != nil {
		return fmt.Errorf("expected an id or a document with an _id: %w", err)
	}
	reference.ID = document.ID
	return nil
}

// createdRule is what the provider needs from the create response.
type createdRule struct {
	ID      string
	Enabled *bool
}

// createRule posts a new rule owned by teamID.
//
// The x-team-id header decides the owning team; without a valid one the answer
// is 400 "Team is required". The response wraps the record under `alertConfig`
// alongside a feature flag, with references as plain ids. A 403 carries the
// feature flag as its body when the plan lacks alert rules or has reached its
// limit.
func (api rulesAPI) createRule(ctx context.Context, teamID string, body ruleRequestBody, enabled bool) (createdRule, error) {
	var response struct {
		AlertConfig struct {
			ID      string `json:"_id"`
			Enabled *bool  `json:"enabled"`
		} `json:"alertConfig"`
	}
	err := api.client.Do(ctx, client.Request{
		Method: http.MethodPost,
		Path:   rulesRoute + "/create",
		Body:   createRuleBody{ruleRequestBody: body, Enabled: enabled},
		TeamID: teamID,
	}, &response)
	if err != nil {
		return createdRule{}, err
	}
	if response.AlertConfig.ID == "" {
		return createdRule{}, fmt.Errorf("POST %s/create: the response did not include the new rule's id", rulesRoute)
	}
	return createdRule{ID: response.AlertConfig.ID, Enabled: response.AlertConfig.Enabled}, nil
}

// readRule fetches a rule, reporting found=false for a missing or archived
// one. The route answers both with 404 {not_found:true}. The caller confirms
// the rule belongs to this organisation before using it.
func (api rulesAPI) readRule(ctx context.Context, ruleID, teamID string) (storedRule, bool, error) {
	var response struct {
		AlertConfig *storedRule `json:"alertConfig"`
	}
	err := api.client.Do(ctx, client.Request{
		Method: http.MethodGet,
		Path:   rulePath(ruleID),
		TeamID: teamID,
	}, &response)
	if client.IsNotFound(err) {
		return storedRule{}, false, nil
	}
	if err != nil {
		return storedRule{}, false, err
	}
	if response.AlertConfig == nil || response.AlertConfig.ID == "" {
		return storedRule{}, false, nil
	}
	return *response.AlertConfig, true, nil
}

// updateRule replaces the rule's settings. It ignores `enabled` and emails
// every admin.
//
// x-team-id must name the owning team, or the request fails after the rule is
// saved. A missing rule answers 404 "No such alert config found". The success
// body is the raw record with no envelope; the provider re-reads with GET
// instead of decoding it.
func (api rulesAPI) updateRule(ctx context.Context, ruleID, teamID string, body ruleRequestBody) error {
	return api.client.Do(ctx, client.Request{
		Method: http.MethodPut,
		Path:   rulePath(ruleID) + "/update",
		Body:   body,
		TeamID: teamID,
	}, nil)
}

// setRuleEnabled turns a rule on or off and returns the state Spike saved.
//
// The handler treats only the string "true" as enabled: a JSON boolean, a
// missing body or anything else disables the rule, so the value travels as a
// string. Unlike /update this sends no email.
func (api rulesAPI) setRuleEnabled(ctx context.Context, ruleID, teamID string, enabled bool) (bool, error) {
	var response struct {
		Enabled *bool `json:"enabled"`
	}
	err := api.client.Do(ctx, client.Request{
		Method: http.MethodPut,
		Path:   rulePath(ruleID) + "/enable",
		Body:   map[string]string{"enabled": fmt.Sprint(enabled)},
		TeamID: teamID,
	}, &response)
	if err != nil {
		return false, err
	}
	if response.Enabled == nil {
		return false, fmt.Errorf("PUT %s/enable: the response did not say whether the rule is enabled", rulePath(ruleID))
	}
	return *response.Enabled, nil
}

// archiveRule soft-deletes a rule.
//
// It answers 200 {archive:true} even for a rule that is already archived, and
// 404 for an unknown id. The admin email is built from the x-team-id team, so
// a missing header makes the request fail after the archive was saved.
func (api rulesAPI) archiveRule(ctx context.Context, ruleID, teamID string) error {
	return api.client.Do(ctx, client.Request{
		Method: http.MethodDelete,
		Path:   rulePath(ruleID) + "/archive",
		TeamID: teamID,
	}, nil)
}

// listedRule is the part of a listed rule the run order needs.
type listedRule struct {
	ID    string        `json:"_id"`
	Teams []documentRef `json:"teams"`
}

// listRulesInRunOrder lists the rules a team sees, in the order they run.
//
// With ?sort=run the list answers the team's own rules (those whose teams
// include it) in run order, then the rules of other teams that route
// incidents into it. Archived rules are left out.
func (api rulesAPI) listRulesInRunOrder(ctx context.Context, teamID string) ([]listedRule, error) {
	var response struct {
		AlertConfigs *[]listedRule `json:"alertConfigs"`
	}
	err := api.client.Do(ctx, client.Request{
		Method: http.MethodGet,
		Path:   rulesRoute,
		Query:  url.Values{"sort": {"run"}},
		TeamID: teamID,
	}, &response)
	if err != nil {
		return nil, err
	}
	if response.AlertConfigs == nil {
		return nil, fmt.Errorf("GET %s: the response did not list the team's alert rules", rulesRoute)
	}
	return *response.AlertConfigs, nil
}

// setRunOrder sets the order a team's rules run in.
//
// ruleIds must list every rule of the team exactly once; Spike answers 400
// otherwise, and while one of them belongs to more than one team. It changes
// no rule's version.
func (api rulesAPI) setRunOrder(ctx context.Context, teamID string, ruleIDs []string) error {
	return api.client.Do(ctx, client.Request{
		Method: http.MethodPut,
		Path:   rulesRoute + "/order",
		Body:   map[string][]string{"ruleIds": ruleIDs},
		TeamID: teamID,
	}, nil)
}

func rulePath(ruleID string) string {
	return rulesRoute + "/" + url.PathEscape(ruleID)
}

// integrationSummary is the part of an integration a rule depends on.
type integrationSummary struct {
	ID      string
	TeamIDs []string
}

// findIntegration looks an integration up by _id. The route is scoped to this
// organisation and hides archived integrations, answering 404 "Integration not
// found" for both. Only the id and teams are decoded.
func (api rulesAPI) findIntegration(ctx context.Context, integrationID string) (integrationSummary, bool, error) {
	var response struct {
		Integration struct {
			ID    string        `json:"_id"`
			Teams []documentRef `json:"teams"`
		} `json:"integration"`
	}
	err := api.client.Do(ctx, client.Request{
		Method: http.MethodGet,
		Path:   "/integrations/" + url.PathEscape(integrationID),
	}, &response)
	if client.IsNotFound(err) {
		return integrationSummary{}, false, nil
	}
	if err != nil {
		return integrationSummary{}, false, err
	}
	return integrationSummary{
		ID:      response.Integration.ID,
		TeamIDs: referenceIDs(response.Integration.Teams),
	}, response.Integration.ID != "", nil
}

// findService reports whether a live service with this _id exists in the
// organisation. The _id lookup is scoped to this organisation but includes
// archived services, and it needs a valid x-team-id or the request fails.
// perPage=1 keeps the embedded incident page small; only the service's _id and
// archive flag are decoded.
func (api rulesAPI) findService(ctx context.Context, teamID, serviceID string) (bool, error) {
	var response struct {
		Service struct {
			ID       string `json:"_id"`
			Archived bool   `json:"archive"`
		} `json:"service"`
	}
	err := api.client.Do(ctx, client.Request{
		Method: http.MethodGet,
		Path:   "/services/" + url.PathEscape(serviceID),
		Query:  url.Values{"perPage": []string{"1"}},
		TeamID: teamID,
	}, &response)
	if client.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return response.Service.ID != "" && !response.Service.Archived, nil
}

// findEscalationPolicy reports whether a live escalation policy with this _id
// exists in the organisation. The route is scoped to this organisation and
// answers 404 for a missing or archived policy.
func (api rulesAPI) findEscalationPolicy(ctx context.Context, escalationID string) (bool, error) {
	var response struct {
		Escalation struct {
			ID string `json:"_id"`
		} `json:"escalation"`
	}
	err := api.client.Do(ctx, client.Request{
		Method: http.MethodGet,
		Path:   "/escalations/" + url.PathEscape(escalationID),
	}, &response)
	if client.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return response.Escalation.ID != "", nil
}

// scheduleSummary is the part of an on-call schedule a condition depends on.
type scheduleSummary struct {
	TeamIDs []string
}

// findOncallSchedule looks a live on-call schedule up by _id. The read by id
// is scoped to this organisation, answers 200 with an empty record for a
// schedule it does not have, and still returns an archived schedule, flagged
// removed. It sends no x-team-id, and the caller passes a well-formed id: a
// malformed one gets a plain-text 400.
func (api rulesAPI) findOncallSchedule(ctx context.Context, scheduleID string) (scheduleSummary, bool, error) {
	var response struct {
		Schedule struct {
			ID      string   `json:"_id"`
			TeamIDs []string `json:"teams"`
			Removed bool     `json:"removed"`
		} `json:"oncall"`
	}
	err := api.client.Do(ctx, client.Request{
		Method: http.MethodGet,
		Path:   "/on-calls/" + url.PathEscape(scheduleID),
	}, &response)
	if client.IsNotFound(err) {
		return scheduleSummary{}, false, nil
	}
	if err != nil {
		return scheduleSummary{}, false, err
	}
	schedule := response.Schedule
	if schedule.ID == "" || schedule.Removed {
		return scheduleSummary{}, false, nil
	}
	return scheduleSummary{TeamIDs: schedule.TeamIDs}, true, nil
}

// webhookSummary is the part of an outbound webhook a rule depends on.
type webhookSummary struct {
	ID    string
	OrgID string
}

// findOutboundWebhook looks a live outbound webhook up by _id among the
// webhooks of teamID. The route matches the webhook to the x-team-id team and
// answers 404 otherwise; only the id and org are decoded, and the caller
// compares the organisation itself.
func (api rulesAPI) findOutboundWebhook(ctx context.Context, teamID, webhookID string) (webhookSummary, bool, error) {
	var response struct {
		OutboundIntegration struct {
			ID  string      `json:"_id"`
			Org documentRef `json:"org"`
		} `json:"outboundIntegration"`
	}
	err := api.client.Do(ctx, client.Request{
		Method: http.MethodGet,
		Path:   "/automation/webhooks/" + url.PathEscape(webhookID),
		TeamID: teamID,
	}, &response)
	if client.IsNotFound(err) {
		return webhookSummary{}, false, nil
	}
	if err != nil {
		return webhookSummary{}, false, err
	}
	summary := webhookSummary{ID: response.OutboundIntegration.ID, OrgID: response.OutboundIntegration.Org.ID}
	return summary, summary.ID != "", nil
}

// featureFlagRefusal is the body of create's 403: the feature flag itself.
type featureFlagRefusal struct {
	GetAccessMessage string `json:"getAccessMessage"`
	OrgFeatureFlag   struct {
		GetAccessMessage string `json:"getAccessMessage"`
	} `json:"orgFeatureFlag"`
}

// describeCreateRefusal explains a 403 from create using the message the
// feature flag carries, when it has one.
func describeCreateRefusal(apiError *client.APIError) string {
	var refusal featureFlagRefusal
	if json.Unmarshal(apiError.Body, &refusal) != nil {
		return ""
	}
	if refusal.GetAccessMessage != "" {
		return refusal.GetAccessMessage
	}
	return refusal.OrgFeatureFlag.GetAccessMessage
}

func referenceIDs(references []documentRef) []string {
	ids := make([]string, 0, len(references))
	for _, reference := range references {
		if reference.ID != "" {
			ids = append(ids, reference.ID)
		}
	}
	return ids
}
