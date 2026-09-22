package outboundwebhook

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const (
	testTeamID    = "64a000000000000000000011"
	testWebhookID = "650000000000000000000001"
)

func plannedWebhook(changes func(plan *webhookModel)) webhookModel {
	plan := webhookModel{
		ID:          types.StringUnknown(),
		TeamID:      types.StringValue(testTeamID),
		Name:        types.StringValue("Pager bridge"),
		Description: types.StringNull(),
		URL:         types.StringValue("https://hooks.example.com/spike"),
		Method:      types.StringValue("GET"),
		ContentType: types.StringValue("json"),
		Headers:     types.MapNull(types.StringType),
		CreatedAt:   types.StringUnknown(),
	}
	if changes != nil {
		changes(&plan)
	}
	return plan
}

func headerMap(headers map[string]string) types.Map {
	elements := map[string]attr.Value{}
	for name, value := range headers {
		elements[name] = types.StringValue(value)
	}
	return types.MapValueMust(types.StringType, elements)
}

func encode(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encoding %T: %v", value, err)
	}
	return string(encoded)
}

func TestBuildCreateRequest(t *testing.T) {
	tests := []struct {
		name string
		plan webhookModel
		want string
	}{
		{
			name: "a minimal webhook leaves out desc and metadata rather than sending nulls",
			plan: plannedWebhook(nil),
			want: `{"name":"Pager bridge","url":"https://hooks.example.com/spike","method":"GET","type":"json",` +
				`"teams":["64a000000000000000000011"]}`,
		},
		{
			name: "every attribute set",
			plan: plannedWebhook(func(plan *webhookModel) {
				plan.Description = types.StringValue("Forwards to the pager")
				plan.Method = types.StringValue("POST")
				plan.ContentType = types.StringValue("url-encoded")
				plan.Headers = headerMap(map[string]string{"Authorization": "Bearer token"})
			}),
			want: `{"name":"Pager bridge","desc":"Forwards to the pager","url":"https://hooks.example.com/spike",` +
				`"method":"POST","type":"url-encoded","metadata":{"headers":{"Authorization":"Bearer token"}},` +
				`"teams":["64a000000000000000000011"]}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := encode(t, buildCreateRequest(test.plan)); got != test.want {
				t.Errorf("create body\n got: %s\nwant: %s", got, test.want)
			}
		})
	}
}

func TestBuildUpdateRequest(t *testing.T) {
	tests := []struct {
		name string
		plan webhookModel
		want string
	}{
		{
			name: "removed description and headers are cleared explicitly, never sent as null",
			plan: plannedWebhook(nil),
			want: `{"name":"Pager bridge","desc":"","url":"https://hooks.example.com/spike","method":"GET",` +
				`"metadata":{"headers":{}}}`,
		},
		{
			name: "type and teams are not sent because the handler ignores them",
			plan: plannedWebhook(func(plan *webhookModel) {
				plan.Description = types.StringValue("Forwards to the pager")
				plan.ContentType = types.StringValue("url-encoded")
				plan.Headers = headerMap(map[string]string{"X-Source": "spike"})
			}),
			want: `{"name":"Pager bridge","desc":"Forwards to the pager","url":"https://hooks.example.com/spike",` +
				`"method":"GET","metadata":{"headers":{"X-Source":"spike"}}}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := encode(t, buildUpdateRequest(test.plan)); got != test.want {
				t.Errorf("update body\n got: %s\nwant: %s", got, test.want)
			}
		})
	}
}

func TestFlattenWebhook(t *testing.T) {
	decode := func(t *testing.T, body string) webhookDocument {
		t.Helper()
		var document webhookDocument
		if err := json.Unmarshal([]byte(body), &document); err != nil {
			t.Fatalf("decoding %s: %v", body, err)
		}
		return document
	}

	tests := []struct {
		name        string
		body        string
		wantWarning bool
		check       func(t *testing.T, model webhookModel)
	}{
		{
			name: "a lowercase method from an older webhook reads as its uppercase form",
			body: `{"_id":"650000000000000000000001","name":"n","url":"https://x.test","method":"post","type":"json"}`,
			check: func(t *testing.T, model webhookModel) {
				expectString(t, "method", model.Method, "POST")
			},
		},
		{
			name: "a description that was never set is null",
			body: `{"_id":"650000000000000000000001","name":"n","url":"https://x.test","method":"GET","type":"json"}`,
			check: func(t *testing.T, model webhookModel) {
				expectNull(t, "description", model.Description)
			},
		},
		{
			name: "a cleared description comes back as an empty string and is null",
			body: `{"_id":"650000000000000000000001","name":"n","desc":"","url":"https://x.test","method":"GET","type":"json"}`,
			check: func(t *testing.T, model webhookModel) {
				expectNull(t, "description", model.Description)
			},
		},
		{
			name: "a null description (create with desc:null) is null",
			body: `{"_id":"650000000000000000000001","name":"n","desc":null,"url":"https://x.test","method":"GET","type":"json"}`,
			check: func(t *testing.T, model webhookModel) {
				expectNull(t, "description", model.Description)
			},
		},
		{
			name: "a description is kept verbatim",
			body: `{"_id":"650000000000000000000001","name":"n","desc":" spaced ","url":"https://x.test","method":"GET","type":"json"}`,
			check: func(t *testing.T, model webhookModel) {
				expectString(t, "description", model.Description, " spaced ")
			},
		},
		{
			name: "no metadata means no headers",
			body: `{"_id":"650000000000000000000001","name":"n","url":"https://x.test","method":"GET","type":"json"}`,
			check: func(t *testing.T, model webhookModel) {
				if !model.Headers.IsNull() {
					t.Errorf("headers = %s, want null", model.Headers)
				}
			},
		},
		{
			name: "an empty header map means no headers",
			body: `{"_id":"650000000000000000000001","name":"n","url":"https://x.test","method":"GET","type":"json","metadata":{"headers":{}}}`,
			check: func(t *testing.T, model webhookModel) {
				if !model.Headers.IsNull() {
					t.Errorf("headers = %s, want null", model.Headers)
				}
			},
		},
		{
			name: "non-string header values stored by other clients become text",
			body: `{"_id":"650000000000000000000001","name":"n","url":"https://x.test","method":"GET","type":"json",` +
				`"metadata":{"headers":{"X-Retry":3,"X-Verbose":true,"Authorization":"Bearer t"}}}`,
			check: func(t *testing.T, model webhookModel) {
				want := headerMap(map[string]string{"X-Retry": "3", "X-Verbose": "true", "Authorization": "Bearer t"})
				if !model.Headers.Equal(want) {
					t.Errorf("headers = %s, want %s", model.Headers, want)
				}
			},
		},
		{
			name: "headers explicitly null mean no headers",
			body: `{"_id":"650000000000000000000001","name":"n","url":"https://x.test","method":"GET","type":"json","metadata":{"headers":null}}`,
			check: func(t *testing.T, model webhookModel) {
				if !model.Headers.IsNull() {
					t.Errorf("headers = %s, want null", model.Headers)
				}
			},
		},
		{
			// Metadata is Mixed, so a client can store [[name, value]] pairs.
			// Failing to decode them would make the webhook unreadable.
			name: "headers stored as name-value pairs read as null, with a warning",
			body: `{"_id":"650000000000000000000001","name":"n","url":"https://x.test","method":"POST","type":"json",` +
				`"metadata":{"headers":[["Authorization","Bearer s3cret"]]}}`,
			wantWarning: true,
			check: func(t *testing.T, model webhookModel) {
				if !model.Headers.IsNull() {
					t.Errorf("headers = %s, want null", model.Headers)
				}
			},
		},
		{
			name:        "metadata that is not an object reads as no headers, with a warning",
			body:        `{"_id":"650000000000000000000001","name":"n","url":"https://x.test","method":"GET","type":"json","metadata":"Bearer s3cret"}`,
			wantWarning: true,
			check: func(t *testing.T, model webhookModel) {
				if !model.Headers.IsNull() {
					t.Errorf("headers = %s, want null", model.Headers)
				}
				expectString(t, "name", model.Name, "n")
			},
		},
		{
			name: "identity, team and timestamps",
			body: `{"_id":"650000000000000000000001","name":"n","url":"https://x.test","method":"GET","type":"url-encoded",` +
				`"teams":["64a000000000000000000011","64a000000000000000000012"],"createdAt":"2026-09-18T09:00:01.000Z"}`,
			check: func(t *testing.T, model webhookModel) {
				expectString(t, "id", model.ID, testWebhookID)
				expectString(t, "team_id", model.TeamID, testTeamID)
				expectString(t, "content_type", model.ContentType, "url-encoded")
				expectString(t, "created_at", model.CreatedAt, "2026-09-18T09:00:01.000Z")
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			model, diagnostics := flattenWebhook(decode(t, test.body), testTeamID)
			if diagnostics.HasError() {
				t.Fatalf("flattenWebhook: %v", diagnostics)
			}
			if gotWarning := diagnostics.WarningsCount() > 0; gotWarning != test.wantWarning {
				t.Errorf("warnings = %v, want a warning: %v", diagnostics, test.wantWarning)
			}
			for _, warning := range diagnostics.Warnings() {
				if strings.Contains(warning.Detail(), "s3cret") {
					t.Errorf("the warning quotes a stored header value:\n%s", warning.Detail())
				}
			}
			test.check(t, model)
		})
	}
}

func TestHeaderValueText(t *testing.T) {
	tests := []struct {
		stored string
		want   string
	}{
		{stored: `"Bearer token"`, want: "Bearer token"},
		{stored: `"line \"quoted\""`, want: `line "quoted"`},
		{stored: `""`, want: ""},
		{stored: `3`, want: "3"},
		{stored: `2.50`, want: "2.50"},
		{stored: `true`, want: "true"},
		{stored: `null`, want: "null"},
		{stored: `{ "nested": [1, 2] }`, want: `{"nested":[1,2]}`},
	}
	for _, test := range tests {
		if got := headerValueText(json.RawMessage(test.stored)); got != test.want {
			t.Errorf("headerValueText(%s) = %q, want %q", test.stored, got, test.want)
		}
	}
}

func TestStateForUnreadableWebhookKeepsThePlanAndTheNewID(t *testing.T) {
	plan := plannedWebhook(func(plan *webhookModel) { plan.Description = types.StringValue("kept") })

	state := stateForUnreadableWebhook(plan, testWebhookID)

	expectString(t, "id", state.ID, testWebhookID)
	expectString(t, "description", state.Description, "kept")
	expectNull(t, "created_at", state.CreatedAt)
}

func TestParseImportID(t *testing.T) {
	const otherTeamID = "64a000000000000000000012"
	tests := []struct {
		importID      string
		defaultTeamID string
		wantTeamID    string
		wantWebhookID string
		wantError     string
	}{
		{importID: testWebhookID, defaultTeamID: testTeamID, wantTeamID: testTeamID, wantWebhookID: testWebhookID},
		{importID: otherTeamID + "/" + testWebhookID, defaultTeamID: testTeamID, wantTeamID: otherTeamID, wantWebhookID: testWebhookID},
		{importID: testWebhookID, defaultTeamID: "", wantError: "no default team"},
		{importID: "a/b/c", defaultTeamID: testTeamID, wantError: "expected <webhook_id> or <team_id>/<webhook_id>"},
		{importID: "not-an-id", defaultTeamID: testTeamID, wantError: `"not-an-id" is not a webhook id`},
		{importID: "65000000000000000000ABCD", defaultTeamID: testTeamID, wantError: "is not a webhook id"},
		{importID: "plat/" + testWebhookID, defaultTeamID: testTeamID, wantError: `"plat" is not a team id`},
	}
	for _, test := range tests {
		t.Run(test.importID, func(t *testing.T) {
			teamID, webhookID, err := parseImportID(test.importID, test.defaultTeamID)
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("error = %v, want one containing %q", err, test.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if teamID != test.wantTeamID || webhookID != test.wantWebhookID {
				t.Errorf("got team %q webhook %q, want team %q webhook %q", teamID, webhookID, test.wantTeamID, test.wantWebhookID)
			}
		})
	}
}

func TestWebhookIDNamed(t *testing.T) {
	webhooks := []webhookSummary{
		{ID: "650000000000000000000001", Name: "Pager bridge"},
		{ID: "650000000000000000000002", Name: "Status page"},
		{ID: "650000000000000000000003", Name: "Status page"},
	}
	tests := []struct {
		name      string
		lookup    string
		wantID    string
		wantError string
	}{
		{name: "one exact match", lookup: "Pager bridge", wantID: "650000000000000000000001"},
		{name: "names are matched case-sensitively", lookup: "pager bridge",
			wantError: `no active outbound webhook in this team is named "pager bridge". Webhooks in the team: "Pager bridge", "Status page", "Status page"`},
		{name: "duplicates are refused rather than guessed", lookup: "Status page",
			wantError: "2 outbound webhooks in this team are named \"Status page\" (ids 650000000000000000000002, 650000000000000000000003)"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			webhookID, err := webhookIDNamed(webhooks, test.lookup)
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("error = %v, want one containing %q", err, test.wantError)
				}
				return
			}
			if err != nil || webhookID != test.wantID {
				t.Errorf("got %q, %v; want %q", webhookID, err, test.wantID)
			}
		})
	}

	if _, err := webhookIDNamed(nil, "anything"); err == nil || !strings.Contains(err.Error(), "Webhooks in the team: none") {
		t.Errorf("an empty team should say it has no webhooks, got %v", err)
	}
}

func TestLikelyOrphanIDsMatchNameAndURL(t *testing.T) {
	webhooks := []webhookSummary{
		{ID: "650000000000000000000001", Name: "Pager bridge", URL: "https://hooks.example.com/spike"},
		{ID: "650000000000000000000002", Name: "Pager bridge", URL: "https://elsewhere.example.com"},
		{ID: "650000000000000000000003", Name: "Other", URL: "https://hooks.example.com/spike"},
	}

	got := likelyOrphanIDs(webhooks, "Pager bridge", "https://hooks.example.com/spike")

	if len(got) != 1 || got[0] != "650000000000000000000001" {
		t.Errorf("likelyOrphanIDs = %v, want only the webhook matching both name and URL", got)
	}
	if none := likelyOrphanIDs(webhooks, "Missing", "https://nowhere.example.com"); len(none) != 0 {
		t.Errorf("likelyOrphanIDs = %v, want none", none)
	}
}

func expectString(t *testing.T, attribute string, value types.String, want string) {
	t.Helper()
	if value.IsNull() || value.IsUnknown() || value.ValueString() != want {
		t.Errorf("%s = %s, want %q", attribute, value, want)
	}
}

func expectNull(t *testing.T, attribute string, value types.String) {
	t.Helper()
	if !value.IsNull() {
		t.Errorf("%s = %s, want null", attribute, value)
	}
}
