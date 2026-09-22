package integration

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/client"
)

const (
	testHooksURL = "https://hooks.spike.sh"
	testToken    = "0123456789abcdef0123"
)

// fullModel is an integration with every optional attribute set.
func fullModel() integrationModel {
	return integrationModel{
		ID:                         types.StringValue("65a000000000000000000001"),
		TeamID:                     types.StringValue("64a000000000000000000011"),
		Slug:                       types.StringValue("datadog"),
		TypeName:                   types.StringValue("Datadog"),
		Name:                       types.StringValue("Checkout alerts"),
		Description:                types.StringValue("Datadog monitors for checkout"),
		ServiceID:                  types.StringValue(checkoutServiceID),
		EscalationPolicyID:         types.StringValue(primaryPolicyID),
		AckTimeoutMinutes:          types.Int64Value(30),
		RepeatEscalation:           types.BoolValue(true),
		DisableIncidentSuppression: types.BoolValue(true),
		AutoResolve:                autoResolveValue(6, "hours"),
		Enabled:                    types.BoolValue(false),
		Token:                      types.StringValue(testToken),
		WebhookURL:                 types.StringValue(testHooksURL + "/" + testToken + "/push-events"),
		EmailAddress:               types.StringNull(),
	}
}

// modelDifferences lists the attributes whose values differ.
func modelDifferences(got, want integrationModel) []string {
	var differences []string
	gotFields, wantFields := reflect.ValueOf(got), reflect.ValueOf(want)
	for index := range gotFields.NumField() {
		gotValue := gotFields.Field(index).Interface().(attr.Value)
		wantValue := wantFields.Field(index).Interface().(attr.Value)
		if !gotValue.Equal(wantValue) {
			differences = append(differences, fmt.Sprintf("%s = %v, want %v",
				gotFields.Type().Field(index).Tag.Get("tfsdk"), gotValue, wantValue))
		}
	}
	return differences
}

func decodeRecord(t *testing.T, document string) integrationRecord {
	t.Helper()
	var record integrationRecord
	if err := json.Unmarshal([]byte(document), &record); err != nil {
		t.Fatalf("decoding %s: %v", document, err)
	}
	return record
}

func encode(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encoding %#v: %v", value, err)
	}
	return string(encoded)
}

func warningSummaries(diagnostics diag.Diagnostics) []string {
	var summaries []string
	for _, diagnostic := range diagnostics {
		if diagnostic.Severity() != diag.SeverityWarning {
			continue
		}
		summaries = append(summaries, diagnostic.Summary())
	}
	return summaries
}

func TestReferenceAcceptsAnIDAPopulatedObjectOrNull(t *testing.T) {
	tests := []struct {
		name     string
		document string
		wantID   string
	}{
		{"bare id, as create and update return it", `{"service":"66c000000000000000000001"}`, checkoutServiceID},
		{"populated object, as GET returns it", `{"service":{"_id":"66c000000000000000000001","name":"Checkout"}}`, checkoutServiceID},
		{"null, when the referenced document is gone", `{"service":null}`, ""},
		{"absent, on integrations created without one", `{}`, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := decodeRecord(t, test.document).Service.ID; got != test.wantID {
				t.Errorf("service id = %q, want %q", got, test.wantID)
			}
		})
	}
}

func TestIntegrationFromRecord(t *testing.T) {
	tests := []struct {
		name         string
		hooksURL     string
		document     string
		inexact      inexactSettingHandling // approximateInexactSettings unless a case says otherwise
		check        func(t *testing.T, model integrationModel)
		wantWarnings []string
	}{
		{
			name:     "a fully configured integration read with GET",
			hooksURL: testHooksURL,
			document: `{"_id":"65a000000000000000000001","token":"0123456789abcdef0123","slug":"datadog",
				"name":"Datadog","customName":"Checkout alerts","desc":"Datadog monitors for checkout",
				"teams":["64a000000000000000000011"],
				"service":{"_id":"66c000000000000000000001","name":"Checkout"},
				"escalation":{"_id":"66e000000000000000000001","name":"Primary on-call"},
				"ackTimeout":30,"repeatEscalation":true,"disableIncidentSuppression":true,
				"timerResolve":{"enabled":true,"time":6,"unit":"hours"},"disabled":true,"emailHooks":false,
				"archive":false,"webhookUrl":"https://hooks.spike.sh/0123456789abcdef0123/push-events"}`,
			check: func(t *testing.T, model integrationModel) {
				for _, difference := range modelDifferences(model, fullModel()) {
					t.Error(difference)
				}
			},
		},
		{
			name:     "a legacy document missing every key added since it was created",
			hooksURL: testHooksURL,
			document: `{"_id":"65a000000000000000000002","token":"0123456789abcdef0123","slug":"webhook",
				"name":"Webhook","teams":["64a000000000000000000011"],
				"service":"66c000000000000000000001","escalation":"66e000000000000000000001"}`,
			check: func(t *testing.T, model integrationModel) {
				if !model.Name.IsNull() || !model.Description.IsNull() {
					t.Errorf("name/description = %v/%v, want null", model.Name, model.Description)
				}
				if !model.AckTimeoutMinutes.IsNull() || !model.AutoResolve.IsNull() {
					t.Errorf("ack timeout/auto-resolve = %v/%v, want null", model.AckTimeoutMinutes, model.AutoResolve)
				}
				if model.RepeatEscalation.ValueBool() || model.DisableIncidentSuppression.ValueBool() {
					t.Errorf("missing booleans must read as false")
				}
				if !model.Enabled.ValueBool() {
					t.Errorf("a missing disabled flag must read as enabled")
				}
			},
		},
		{
			name:     "an integration with no team and a deleted escalation policy",
			hooksURL: testHooksURL,
			document: `{"_id":"65a000000000000000000003","token":"0123456789abcdef0123","slug":"webhook",
				"name":"Webhook","teams":[],"service":{"_id":"66c000000000000000000001"},"escalation":null}`,
			check: func(t *testing.T, model integrationModel) {
				if !model.TeamID.IsNull() {
					t.Errorf("team_id = %v, want null", model.TeamID)
				}
				if !model.EscalationPolicyID.IsNull() {
					t.Errorf("escalation_policy_id = %v, want null", model.EscalationPolicyID)
				}
			},
			wantWarnings: []string{"Integration has no team"},
		},
		{
			name:     "an integration with no teams key at all",
			hooksURL: testHooksURL,
			document: `{"_id":"65a000000000000000000004","token":"0123456789abcdef0123","slug":"webhook","name":"Webhook"}`,
			check: func(t *testing.T, model integrationModel) {
				if !model.TeamID.IsNull() || !model.ServiceID.IsNull() {
					t.Errorf("team_id/service_id = %v/%v, want null", model.TeamID, model.ServiceID)
				}
			},
			wantWarnings: []string{"Integration has no team"},
		},
		{
			name:     "an integration tagged with two teams tracks the first",
			hooksURL: testHooksURL,
			document: `{"_id":"65a000000000000000000005","token":"0123456789abcdef0123","slug":"webhook","name":"Webhook",
				"teams":["64a000000000000000000012","64a000000000000000000011"]}`,
			check: func(t *testing.T, model integrationModel) {
				if model.TeamID.ValueString() != "64a000000000000000000012" {
					t.Errorf("team_id = %v, want the first team", model.TeamID)
				}
			},
			wantWarnings: []string{"Integration is in several teams"},
		},
		{
			name:     "fractional stored values are approximated with a warning",
			hooksURL: testHooksURL,
			document: `{"_id":"65a000000000000000000006","token":"0123456789abcdef0123","slug":"webhook","name":"Webhook",
				"teams":["64a000000000000000000011"],"ackTimeout":2.5,
				"timerResolve":{"enabled":true,"time":1.5,"unit":"days"}}`,
			check: func(t *testing.T, model integrationModel) {
				if model.AckTimeoutMinutes.ValueInt64() != 3 {
					t.Errorf("ack_timeout_minutes = %v, want 3", model.AckTimeoutMinutes)
				}
				if !model.AutoResolve.Equal(autoResolveValue(2, "days")) {
					t.Errorf("auto_resolve = %v, want 2 days", model.AutoResolve)
				}
			},
			wantWarnings: []string{"Ack timeout is not a whole number", "Auto-resolve time is not a whole number"},
		},
		{
			// Rounded to 3, 2.5 minutes would match ack_timeout_minutes = 3 and
			// never be rewritten.
			name:     "fractional stored values read for a refresh show 0 so the next plan rewrites them",
			hooksURL: testHooksURL,
			document: `{"_id":"65a000000000000000000006","token":"0123456789abcdef0123","slug":"webhook","name":"Webhook",
				"teams":["64a000000000000000000011"],"ackTimeout":2.5,
				"timerResolve":{"enabled":true,"time":1.5,"unit":"days"}}`,
			inexact: rewriteInexactSettings,
			check: func(t *testing.T, model integrationModel) {
				if !model.AckTimeoutMinutes.Equal(types.Int64Value(0)) {
					t.Errorf("ack_timeout_minutes = %v, want 0", model.AckTimeoutMinutes)
				}
				if !model.AutoResolve.Equal(autoResolveValue(0, "days")) {
					t.Errorf("auto_resolve = %v, want 0 days", model.AutoResolve)
				}
			},
			wantWarnings: []string{"Ack timeout is not a whole number", "Auto-resolve time is not a whole number"},
		},
		{
			name:     "whole stored values are exact under either handling",
			hooksURL: testHooksURL,
			document: `{"_id":"65a000000000000000000006","token":"0123456789abcdef0123","slug":"webhook","name":"Webhook",
				"teams":["64a000000000000000000011"],"ackTimeout":3,
				"timerResolve":{"enabled":true,"time":2,"unit":"days"}}`,
			inexact: rewriteInexactSettings,
			check: func(t *testing.T, model integrationModel) {
				if !model.AckTimeoutMinutes.Equal(types.Int64Value(3)) || !model.AutoResolve.Equal(autoResolveValue(2, "days")) {
					t.Errorf("ack_timeout_minutes/auto_resolve = %v/%v, want 3/2 days", model.AckTimeoutMinutes, model.AutoResolve)
				}
			},
		},
		{
			name:     "an ack timeout of zero is no ack timeout",
			hooksURL: testHooksURL,
			document: `{"_id":"65a000000000000000000007","token":"0123456789abcdef0123","slug":"webhook","name":"Webhook",
				"teams":["64a000000000000000000011"],"ackTimeout":0}`,
			check: func(t *testing.T, model integrationModel) {
				if !model.AckTimeoutMinutes.IsNull() {
					t.Errorf("ack_timeout_minutes = %v, want null", model.AckTimeoutMinutes)
				}
			},
		},
		{
			name:     "auto-resolve switched off but holding a time still auto-resolves",
			hooksURL: testHooksURL,
			document: `{"_id":"65a000000000000000000008","token":"0123456789abcdef0123","slug":"webhook","name":"Webhook",
				"teams":["64a000000000000000000011"],"timerResolve":{"enabled":false,"time":3,"unit":"hours"}}`,
			check: func(t *testing.T, model integrationModel) {
				if !model.AutoResolve.Equal(autoResolveValue(3, "hours")) {
					t.Errorf("auto_resolve = %v, want 3 hours (the engine ignores enabled)", model.AutoResolve)
				}
			},
			wantWarnings: []string{"Auto-resolve is switched off but still active"},
		},
		{
			// Shown as 3 hours, it would match a configuration that keeps
			// auto-resolve on, and the dashboard would show it off for good.
			name:     "auto-resolve switched off but holding a time, read for a refresh, shows 0 so it is rewritten",
			hooksURL: testHooksURL,
			document: `{"_id":"65a000000000000000000008","token":"0123456789abcdef0123","slug":"webhook","name":"Webhook",
				"teams":["64a000000000000000000011"],"timerResolve":{"enabled":false,"time":3,"unit":"hours"}}`,
			inexact: rewriteInexactSettings,
			check: func(t *testing.T, model integrationModel) {
				if !model.AutoResolve.Equal(autoResolveValue(0, "hours")) {
					t.Errorf("auto_resolve = %v, want 0 hours", model.AutoResolve)
				}
			},
			wantWarnings: []string{"Auto-resolve is switched off but still active"},
		},
		{
			name:     "auto-resolve with a time but no enabled flag counts as switched off, as in the dashboard",
			hooksURL: testHooksURL,
			document: `{"_id":"65a000000000000000000008","token":"0123456789abcdef0123","slug":"webhook","name":"Webhook",
				"teams":["64a000000000000000000011"],"timerResolve":{"time":3,"unit":"hours"}}`,
			inexact: rewriteInexactSettings,
			check: func(t *testing.T, model integrationModel) {
				if !model.AutoResolve.Equal(autoResolveValue(0, "hours")) {
					t.Errorf("auto_resolve = %v, want 0 hours", model.AutoResolve)
				}
			},
			wantWarnings: []string{"Auto-resolve is switched off but still active"},
		},
		{
			name:     "auto-resolve switched on without a unit is off",
			hooksURL: testHooksURL,
			document: `{"_id":"65a000000000000000000009","token":"0123456789abcdef0123","slug":"webhook","name":"Webhook",
				"teams":["64a000000000000000000011"],"timerResolve":{"enabled":true,"time":3}}`,
			check: func(t *testing.T, model integrationModel) {
				if !model.AutoResolve.IsNull() {
					t.Errorf("auto_resolve = %v, want null", model.AutoResolve)
				}
			},
		},
		{
			name:     "the webhook URL comes from the provider's hooks URL, not the API's hardcoded one",
			hooksURL: "https://staging-hooks.spike.sh",
			document: `{"_id":"65a00000000000000000000a","token":"0123456789abcdef0123","slug":"webhook","name":"Webhook",
				"teams":["64a000000000000000000011"],"webhookUrl":"https://hooks.spike.sh/0123456789abcdef0123/push-events"}`,
			check: func(t *testing.T, model integrationModel) {
				want := "https://staging-hooks.spike.sh/0123456789abcdef0123/push-events"
				if model.WebhookURL.ValueString() != want {
					t.Errorf("webhook_url = %v, want %s", model.WebhookURL, want)
				}
			},
		},
		{
			name:     "an email integration gets its inbound address",
			hooksURL: testHooksURL,
			document: `{"_id":"65a00000000000000000000b","token":"0123456789abcdef0123","slug":"email","name":"Email",
				"teams":["64a000000000000000000011"],"emailHooks":true}`,
			check: func(t *testing.T, model integrationModel) {
				if model.EmailAddress.ValueString() != "0123456789abcdef0123@email-hooks.spike.sh" {
					t.Errorf("email_address = %v", model.EmailAddress)
				}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			model, diagnostics := integrationFromRecord(decodeRecord(t, test.document), test.hooksURL, test.inexact)
			if diagnostics.HasError() {
				t.Fatalf("unexpected errors: %v", diagnostics)
			}
			test.check(t, model)
			if got := strings.Join(warningSummaries(diagnostics), "; "); got != strings.Join(test.wantWarnings, "; ") {
				t.Errorf("warnings = %q, want %q", got, strings.Join(test.wantWarnings, "; "))
			}
		})
	}
}

func TestIntegrationFoundInTeamReportsTheLookupTeam(t *testing.T) {
	const paymentsTeamID, platformTeamID = "64a000000000000000000012", "64a000000000000000000011"
	multiTeam := `{"_id":"65a000000000000000000005","token":"0123456789abcdef0123","slug":"webhook","name":"Webhook",
		"teams":["64a000000000000000000012","64a000000000000000000011"]}`

	tests := []struct {
		name         string
		lookupTeamID string
		wantTeamID   string
		wantWarnings []string
	}{
		{"found in its second team", platformTeamID, platformTeamID, nil},
		{"found in its first team", paymentsTeamID, paymentsTeamID, nil},
		{"a team it is not in falls back to the first", "64a000000000000000000013", paymentsTeamID,
			[]string{"Integration is in several teams"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			record := decodeRecord(t, multiTeam)
			model, diagnostics := integrationFoundInTeam(record, test.lookupTeamID, testHooksURL)
			if model.TeamID.ValueString() != test.wantTeamID {
				t.Errorf("team_id = %v, want %s", model.TeamID, test.wantTeamID)
			}
			if got := strings.Join(warningSummaries(diagnostics), "; "); got != strings.Join(test.wantWarnings, "; ") {
				t.Errorf("warnings = %q, want %q", got, strings.Join(test.wantWarnings, "; "))
			}
			if len(record.Teams) != 2 {
				t.Errorf("the caller's record was changed: teams = %v", record.Teams)
			}
		})
	}
}

func TestEmailHooksDomain(t *testing.T) {
	tests := map[string]string{
		"https://hooks.spike.sh":         "email-hooks.spike.sh",
		"https://staging-hooks.spike.sh": "email-hooks.spike.sh",
		"http://localhost:4444":          "email-hooks-dev.spike.sh",
		"https://hooks.spike.test":       "email-hooks-dev.spike.sh",
		"https://notspike.sh":            "email-hooks-dev.spike.sh",
	}
	for hooksURL, want := range tests {
		if got := emailHooksDomain(hooksURL); got != want {
			t.Errorf("emailHooksDomain(%q) = %q, want %q", hooksURL, got, want)
		}
	}
}

func TestNewCreateRequest(t *testing.T) {
	minimal := integrationModel{
		TeamID:                     types.StringValue("64a000000000000000000011"),
		Slug:                       types.StringValue("webhook"),
		Name:                       types.StringUnknown(),
		Description:                types.StringUnknown(),
		ServiceID:                  types.StringValue(checkoutServiceID),
		EscalationPolicyID:         types.StringValue(primaryPolicyID),
		AckTimeoutMinutes:          types.Int64Null(),
		RepeatEscalation:           types.BoolValue(false),
		DisableIncidentSuppression: types.BoolValue(false),
		AutoResolve:                types.ObjectNull(autoResolveAttributeTypes),
		Enabled:                    types.BoolValue(true),
	}

	tests := []struct {
		name string
		plan integrationModel
		want string
	}{
		{
			name: "every setting create accepts; suppression and enabled wait for follow-up calls",
			plan: fullModel(),
			want: `{"slug":"datadog","service":"66c000000000000000000001","escalation":"66e000000000000000000001",` +
				`"teams":["64a000000000000000000011"],"customName":"Checkout alerts",` +
				`"desc":"Datadog monitors for checkout","ackTimeout":30,"repeatEscalation":true,` +
				`"timerResolve":{"enabled":true,"time":6,"unit":"hours"}}`,
		},
		{
			name: "unset optional values are omitted, never sent empty",
			plan: minimal,
			want: `{"slug":"webhook","service":"66c000000000000000000001","escalation":"66e000000000000000000001",` +
				`"teams":["64a000000000000000000011"],"repeatEscalation":false}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := encode(t, newCreateRequest(test.plan)); got != test.want {
				t.Errorf("body =\n%s\nwant\n%s", got, test.want)
			}
		})
	}
}

func TestNewUpdateRequestSendsOnlyWhatChanged(t *testing.T) {
	tests := []struct {
		name   string
		change func(plan *integrationModel)
		want   string
	}{
		{
			name:   "nothing changed",
			change: func(*integrationModel) {},
			want:   `{}`,
		},
		{
			name:   "a rename leaves the unchanged service and policy out, so they are not re-validated",
			change: func(plan *integrationModel) { plan.Name = types.StringValue("Checkout pages") },
			want:   `{"customName":"Checkout pages"}`,
		},
		{
			name: "a slug change sends only the slug",
			change: func(plan *integrationModel) {
				plan.Slug = types.StringValue("prometheus")
				plan.TypeName = types.StringUnknown()
			},
			want: `{"slug":"prometheus"}`,
		},
		{
			name:   "a removed name is not sent: the API cannot clear it",
			change: func(plan *integrationModel) { plan.Name = types.StringNull() },
			want:   `{}`,
		},
		{
			name:   "a removed ack timeout is sent as null, which unsets it",
			change: func(plan *integrationModel) { plan.AckTimeoutMinutes = types.Int64Null() },
			want:   `{"ackTimeout":null}`,
		},
		{
			name:   "a removed auto-resolve is sent as exactly enabled:false",
			change: func(plan *integrationModel) { plan.AutoResolve = types.ObjectNull(autoResolveAttributeTypes) },
			want:   `{"timerResolve":{"enabled":false}}`,
		},
		{
			name: "references and settings",
			change: func(plan *integrationModel) {
				plan.ServiceID = types.StringValue(billingServiceID)
				plan.EscalationPolicyID = types.StringValue(secondaryPolicyID)
				plan.Description = types.StringValue("Now for billing")
				plan.AckTimeoutMinutes = types.Int64Value(45)
				plan.RepeatEscalation = types.BoolValue(false)
				plan.DisableIncidentSuppression = types.BoolValue(false)
				plan.AutoResolve = autoResolveValue(2, "days")
			},
			want: `{"desc":"Now for billing","service":"66c000000000000000000002","escalation":"66e000000000000000000002",` +
				`"ackTimeout":45,"repeatEscalation":false,"disableIncidentSuppression":false,` +
				`"timerResolve":{"enabled":true,"time":2,"unit":"days"}}`,
		},
		{
			name:   "enabled is not part of the update body",
			change: func(plan *integrationModel) { plan.Enabled = types.BoolValue(true) },
			want:   `{}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state := fullModel()
			plan := fullModel()
			test.change(&plan)
			request := newUpdateRequest(plan, state)
			if got := encode(t, request); got != test.want {
				t.Errorf("body = %s, want %s", got, test.want)
			}
			if request.isEmpty() != (test.want == `{}`) {
				t.Errorf("isEmpty() = %v for body %s", request.isEmpty(), test.want)
			}
		})
	}
}

func TestUpdateWasApplied(t *testing.T) {
	stored := `{"_id":"65a000000000000000000001","token":"0123456789abcdef0123","slug":"datadog","name":"Datadog",
		"customName":"Checkout pages","service":"66c000000000000000000002","escalation":"66e000000000000000000001",
		"repeatEscalation":true,"timerResolve":{"enabled":false}}`
	record := decodeRecord(t, stored)

	// Holds a time and unit but is switched off: the engine resolves with it,
	// yet an update that switched it on would have stored enabled:true.
	switchedOff := decodeRecord(t, `{"_id":"65a000000000000000000001","slug":"webhook",
		"timerResolve":{"enabled":false,"time":2,"unit":"days"}}`)

	thirty := int64(30)
	tests := []struct {
		name    string
		request updateRequest
		stored  *integrationRecord // record unless a case says otherwise
		want    bool
	}{
		{"the rename was saved", updateRequest{CustomName: pointerTo("Checkout pages")}, nil, true},
		{"the rename was not saved", updateRequest{CustomName: pointerTo("Something else")}, nil, false},
		{"the service move was saved", updateRequest{Service: pointerTo(billingServiceID)}, nil, true},
		{"the ack timeout removal was saved", updateRequest{AckTimeout: &ackTimeoutChange{}}, nil, true},
		{"the new ack timeout was not saved", updateRequest{AckTimeout: &ackTimeoutChange{minutes: &thirty}}, nil, false},
		{"auto-resolve was switched off", updateRequest{TimerResolve: &timerResolveSetting{Enabled: false}}, nil, true},
		{"auto-resolve was not switched on",
			updateRequest{TimerResolve: &timerResolveSetting{Enabled: true, Time: 2, Unit: "days"}}, nil, false},
		{"auto-resolve has the time sent but is still switched off",
			updateRequest{TimerResolve: &timerResolveSetting{Enabled: true, Time: 2, Unit: "days"}}, &switchedOff, false},
		{"suppression is still at its default", updateRequest{DisableIncidentSuppression: pointerTo(true)}, nil, false},
		{"every field must match", updateRequest{CustomName: pointerTo("Checkout pages"), Slug: pointerTo("webhook")}, nil, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			storedRecord := record
			if test.stored != nil {
				storedRecord = *test.stored
			}
			if got := updateWasApplied(test.request, storedRecord); got != test.want {
				t.Errorf("updateWasApplied = %v, want %v", got, test.want)
			}
		})
	}
}

func TestMayHaveBeenApplied(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"no error", nil, false},
		{"a server error after saving", &client.APIError{StatusCode: http.StatusInternalServerError}, true},
		{"a validation error", &client.APIError{StatusCode: http.StatusBadRequest}, false},
		{"not found", &client.APIError{StatusCode: http.StatusNotFound}, false},
		{"no answer at all", &client.TransportError{Err: errors.New("timeout")}, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := mayHaveBeenApplied(test.err); got != test.want {
				t.Errorf("mayHaveBeenApplied = %v, want %v", got, test.want)
			}
		})
	}
}

func TestIntegrationTypesFromCatalogUsesTheKeyAsSlug(t *testing.T) {
	description := "Error Monitoring"
	catalog := map[string]integrationType{
		"influx":  {Name: "InfluxData", Slug: "influxdata", DocsURL: "https://docs.spike.sh/influx"},
		"datadog": {Name: "Datadog", Slug: "datadog", Description: &description, DocsURL: "https://docs.spike.sh/datadog"},
		"all":     {Name: "All", Slug: "all"},
	}

	got := integrationTypesFromCatalog(catalog)
	want := []integrationTypeModel{
		{Slug: types.StringValue("datadog"), Name: types.StringValue("Datadog"),
			Description: types.StringValue("Error Monitoring"), DocsURL: types.StringValue("https://docs.spike.sh/datadog")},
		{Slug: types.StringValue("influx"), Name: types.StringValue("InfluxData"),
			Description: types.StringNull(), DocsURL: types.StringValue("https://docs.spike.sh/influx")},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d types, want %d: %+v", len(got), len(want), got)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Errorf("types[%d] = %+v, want %+v", index, got[index], want[index])
		}
	}
}

func TestSlugProblem(t *testing.T) {
	catalog := map[string]integrationType{
		"influx":  {Name: "InfluxData", Slug: "influxdata"},
		"webhook": {Name: "Webhook", Slug: "webhook"},
	}
	tests := []struct {
		slug        string
		wantProblem string
	}{
		{"webhook", ""},
		{"influx", ""},
		{"influxdata", `use slug = "influx"`},
		{"nagios", "is not an integration type"},
	}
	for _, test := range tests {
		problem := slugProblem(test.slug, catalog)
		if test.wantProblem == "" && problem != "" || !strings.Contains(problem, test.wantProblem) {
			t.Errorf("slugProblem(%q) = %q, want it to contain %q", test.slug, problem, test.wantProblem)
		}
	}
}

func TestUnclearableTextWarnings(t *testing.T) {
	state := fullModel()
	removedName := fullModel()
	removedName.Name = types.StringNull()

	tests := []struct {
		name        string
		config      integrationModel
		lastApplied configuredText
		want        []string
	}{
		{"name removed after Terraform set it", removedName, configuredText{Name: true, Description: true},
			[]string{"Spike cannot remove this value"}},
		{"name never set by Terraform (imported or dashboard-set)", removedName, configuredText{Description: true}, nil},
		{"nothing removed", fullModel(), configuredText{Name: true, Description: true}, nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := warningSummaries(unclearableTextWarnings(test.config, state, test.lastApplied))
			if strings.Join(got, "; ") != strings.Join(test.want, "; ") {
				t.Errorf("warnings = %q, want %q", got, test.want)
			}
		})
	}
}
