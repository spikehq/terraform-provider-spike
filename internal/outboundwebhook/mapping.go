package outboundwebhook

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// buildCreateRequest turns a planned webhook into the create body. An absent
// description is left out rather than sent as null, because a null description
// would be stored and echoed back rather than treated as unset.
func buildCreateRequest(plan webhookModel) createRequest {
	request := createRequest{
		Name:        plan.Name.ValueString(),
		URL:         plan.URL.ValueString(),
		Method:      plan.Method.ValueString(),
		ContentType: plan.ContentType.ValueString(),
		TeamIDs:     []string{plan.TeamID.ValueString()},
	}
	if !plan.Description.IsNull() {
		description := plan.Description.ValueString()
		request.Description = &description
	}
	if headers := headersFromPlan(plan.Headers); len(headers) > 0 {
		request.Metadata = &requestMetadata{Headers: headers}
	}
	return request
}

// buildUpdateRequest turns a planned webhook into the update body, which always
// carries every editable field so a removed attribute is cleared in Spike
// rather than kept (see updateRequest).
func buildUpdateRequest(plan webhookModel) updateRequest {
	return updateRequest{
		Name:        plan.Name.ValueString(),
		Description: plan.Description.ValueString(), // "" when null: the only way to clear it
		URL:         plan.URL.ValueString(),
		Method:      plan.Method.ValueString(),
		Metadata:    requestMetadata{Headers: headersFromPlan(plan.Headers)},
	}
}

// headersFromPlan returns the configured headers, or an empty (never nil) map
// when there are none.
func headersFromPlan(headers types.Map) map[string]string {
	result := map[string]string{}
	for name, value := range headers.Elements() {
		if text, ok := value.(types.String); ok {
			result[name] = text.ValueString()
		}
	}
	return result
}

// flattenWebhook maps a webhook read through teamID into Terraform state. Read,
// the re-read after Create and Update, and the data source all go through it,
// so they agree on every normalisation:
//
//   - method comes back as stored, and older webhooks (and the model default)
//     hold it in lowercase. Spike treats the method case-insensitively when
//     delivering, so it is shown in the uppercase form the schema accepts
//     rather than as a spurious change;
//   - a description that was never set is absent, and one that was cleared
//     comes back as ""; both mean "no description";
//   - an emptied header map is dropped from the response; absent and empty
//     both mean "no headers".
func flattenWebhook(document webhookDocument, teamID string) (webhookModel, diag.Diagnostics) {
	headers, diagnostics := headersFromDocument(document.ID, document.Metadata)

	model := webhookModel{
		ID:          types.StringValue(document.ID),
		TeamID:      types.StringValue(teamID),
		Name:        types.StringValue(document.Name),
		Description: nullWhenEmpty(pointerValue(document.Description)),
		URL:         types.StringValue(document.URL),
		Method:      nullWhenEmpty(strings.ToUpper(document.Method)),
		ContentType: nullWhenEmpty(document.ContentType),
		Headers:     headers,
		CreatedAt:   nullWhenEmpty(document.CreatedAt),
	}
	return model, diagnostics
}

// headersFromDocument maps metadata.headers to a Terraform map, null when the
// webhook has no headers.
//
// Spike stores metadata as-is, so it may hold something other than
// {headers: {name: value}}. For example, another client may have stored the
// headers as [[name, value]] pairs. Failing on that would make the webhook
// unreadable, and the update that would repair it could then never run. Such
// headers read as null with a warning instead. If the configuration sets
// headers, the next plan is an update that rewrites metadata in the expected
// shape.
func headersFromDocument(webhookID string, metadata json.RawMessage) (types.Map, diag.Diagnostics) {
	noHeaders := types.MapNull(types.StringType)
	if isAbsentJSON(metadata) {
		return noHeaders, nil
	}

	var metadataObject map[string]json.RawMessage
	if json.Unmarshal(metadata, &metadataObject) != nil {
		return noHeaders, unrecognisedHeadersWarning(webhookID, "its metadata is not a JSON object")
	}
	rawHeaders := metadataObject["headers"]
	if isAbsentJSON(rawHeaders) {
		return noHeaders, nil
	}

	var headers map[string]json.RawMessage
	if json.Unmarshal(rawHeaders, &headers) != nil {
		return noHeaders, unrecognisedHeadersWarning(webhookID, "its headers are not a JSON object of header names to values")
	}
	if len(headers) == 0 {
		return noHeaders, nil
	}

	elements := make(map[string]attr.Value, len(headers))
	for name, rawValue := range headers {
		elements[name] = types.StringValue(headerValueText(rawValue))
	}
	return types.MapValue(types.StringType, elements)
}

// isAbsentJSON reports a JSON value that is missing altogether or null.
func isAbsentJSON(value json.RawMessage) bool {
	trimmed := bytes.TrimSpace(value)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

// unrecognisedHeadersWarning explains headers that read as null because Spike
// holds them in a shape the provider cannot map. It never quotes what Spike
// holds, because header values are usually credentials.
func unrecognisedHeadersWarning(webhookID, problem string) diag.Diagnostics {
	var diagnostics diag.Diagnostics
	diagnostics.AddAttributeWarning(path.Root("headers"), "Unrecognised webhook headers",
		fmt.Sprintf("Spike holds the headers of outbound webhook %s in a shape this provider does not recognise: "+
			"%s. Another API client probably wrote them. They are shown as null (and not quoted here, because "+
			"headers are sensitive). If the configuration sets headers, the next apply rewrites them in the "+
			"expected shape.", webhookID, problem))
	return diagnostics
}

// headerValueText turns one stored header value into text. Strings are used
// as they are. Anything else (a number, boolean, null or object stored by
// another API client, which Spike's schema-less metadata allows) is shown as
// its JSON text: for numbers and booleans that is exactly what the delivery
// sends ("3", "true"). If the configuration differs, the next apply rewrites it
// as a string.
func headerValueText(rawValue json.RawMessage) string {
	trimmed := bytes.TrimSpace(rawValue)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var text string
		if json.Unmarshal(trimmed, &text) == nil {
			return text
		}
	}

	var compacted bytes.Buffer
	if json.Compact(&compacted, trimmed) == nil {
		return compacted.String()
	}
	return string(trimmed)
}

// stateForUnreadableWebhook is what Create records when Spike saved the webhook
// but the follow-up read failed: the planned values plus the new id. Keeping
// the id in state means Terraform marks the webhook tainted and replaces it on
// the next apply, instead of losing track of it.
func stateForUnreadableWebhook(plan webhookModel, webhookID string) webhookModel {
	state := plan
	state.ID = types.StringValue(webhookID)
	if state.CreatedAt.IsUnknown() {
		state.CreatedAt = types.StringNull()
	}
	return state
}

// parseImportID accepts "<webhook_id>", which uses the provider's default
// team, or "<team_id>/<webhook_id>". The team is needed because Spike only
// finds a webhook through one of its teams.
func parseImportID(importID, defaultTeamID string) (teamID, webhookID string, err error) {
	parts := strings.Split(importID, "/")
	switch len(parts) {
	case 1:
		teamID, webhookID = defaultTeamID, parts[0]
		if teamID == "" {
			return "", "", fmt.Errorf("the provider has no default team, so the import id must name one: " +
				"<team_id>/<webhook_id>")
		}
	case 2:
		teamID, webhookID = parts[0], parts[1]
	default:
		return "", "", fmt.Errorf("expected <webhook_id> or <team_id>/<webhook_id>, got %q", importID)
	}

	if !validators.IsObjectID(webhookID) {
		return "", "", fmt.Errorf("%q is not a webhook id: expected 24 lowercase hexadecimal characters", webhookID)
	}
	if !validators.IsObjectID(teamID) {
		return "", "", fmt.Errorf("%q is not a team id: expected 24 lowercase hexadecimal characters", teamID)
	}
	return teamID, webhookID, nil
}

// webhookIDNamed finds the one webhook in a team's list with exactly this
// name. Spike allows duplicate names, so several matches is an error rather
// than a guess.
func webhookIDNamed(webhooks []webhookSummary, name string) (string, error) {
	var matchingIDs []string
	for _, webhook := range webhooks {
		if webhook.Name == name {
			matchingIDs = append(matchingIDs, webhook.ID)
		}
	}

	switch len(matchingIDs) {
	case 1:
		return matchingIDs[0], nil
	case 0:
		return "", fmt.Errorf("no active outbound webhook in this team is named %q. Webhooks in the team: %s",
			name, describeWebhookNames(webhooks))
	default:
		return "", fmt.Errorf("%d outbound webhooks in this team are named %q (ids %s); look the webhook up by id instead",
			len(matchingIDs), name, strings.Join(matchingIDs, ", "))
	}
}

// likelyOrphanIDs lists the team's webhooks that match what a failed create
// was trying to make, so the error can say exactly what to import.
func likelyOrphanIDs(webhooks []webhookSummary, name, url string) []string {
	var matchingIDs []string
	for _, webhook := range webhooks {
		if webhook.Name == name && webhook.URL == url {
			matchingIDs = append(matchingIDs, webhook.ID)
		}
	}
	return matchingIDs
}

func describeWebhookNames(webhooks []webhookSummary) string {
	if len(webhooks) == 0 {
		return "none"
	}
	names := make([]string, 0, len(webhooks))
	for _, webhook := range webhooks {
		names = append(names, fmt.Sprintf("%q", webhook.Name))
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

func pointerValue(text *string) string {
	if text == nil {
		return ""
	}
	return *text
}

func nullWhenEmpty(text string) types.String {
	if text == "" {
		return types.StringNull()
	}
	return types.StringValue(text)
}
