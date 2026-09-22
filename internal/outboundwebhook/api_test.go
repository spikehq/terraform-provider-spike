package outboundwebhook

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/spikehq/terraform-provider-spike/internal/client"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// These tests pin down what each route's answers mean, directly against the
// fake and without Terraform, so the resource can rely on api.go's errors.

func newTestAPI(t *testing.T, fake *fakeWebhookAPI) webhooksAPI {
	t.Helper()
	apiClient, err := client.New(client.Config{BaseURL: fake.server.URL, APIKey: spiketest.APIKey})
	if err != nil {
		t.Fatalf("building a client: %v", err)
	}
	return webhooksAPI{client: apiClient}
}

func createTestWebhook(t *testing.T, api webhooksAPI, teamID string) string {
	t.Helper()
	webhookID, err := api.create(context.Background(), teamID, createRequest{
		Name: "Pager bridge", URL: "https://hooks.example.com/spike", Method: "GET", ContentType: "json",
		TeamIDs: []string{teamID},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return webhookID
}

func TestGetOnlyFindsAWebhookThroughItsTeam(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	api := newTestAPI(t, fake)
	ctx := context.Background()
	webhookID := createTestWebhook(t, api, spiketest.PlatformTeamID)

	if _, err := api.get(ctx, spiketest.PlatformTeamID, webhookID); err != nil {
		t.Fatalf("get through its own team: %v", err)
	}
	if _, err := api.get(ctx, spiketest.PaymentsTeamID, webhookID); !errors.Is(err, errWebhookNotFound) {
		t.Errorf("get through another team = %v, want errWebhookNotFound", err)
	}

	fake.archiveInDashboard(webhookID)
	if _, err := api.get(ctx, spiketest.PlatformTeamID, webhookID); !errors.Is(err, errWebhookNotFound) {
		t.Errorf("get of an archived webhook = %v, want errWebhookNotFound", err)
	}
}

func TestGetThroughADeletedTeamIsAServerErrorNotANotFound(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	api := newTestAPI(t, fake)
	webhookID := createTestWebhook(t, api, spiketest.PaymentsTeamID)
	fake.deleteTeamInDashboard(spiketest.PaymentsTeamID)

	_, err := api.get(context.Background(), spiketest.PaymentsTeamID, webhookID)

	if errors.Is(err, errWebhookNotFound) || client.StatusCode(err) != http.StatusInternalServerError {
		t.Errorf("get = %v, want the 500 that makes Read check the team first", err)
	}
}

func TestUpdateOfAMissingWebhookIsNotFound(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	api := newTestAPI(t, fake)

	err := api.update(context.Background(), spiketest.PlatformTeamID, "650000000000000000000999", updateRequest{Name: "x"})

	if !errors.Is(err, errWebhookNotFound) {
		t.Errorf("update = %v, want errWebhookNotFound for Spike's 500 'Integration not found'", err)
	}
}

func TestArchiveOfAMissingWebhookCountsAsDone(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	api := newTestAPI(t, fake)

	if err := api.archive(context.Background(), spiketest.PlatformTeamID, "650000000000000000000999"); err != nil {
		t.Errorf("archive = %v, want nil for the 404", err)
	}
}

func TestArchiveTwiceSucceeds(t *testing.T) {
	fake := newFakeWebhookAPI(t)
	api := newTestAPI(t, fake)
	webhookID := createTestWebhook(t, api, spiketest.PlatformTeamID)

	for attempt := 1; attempt <= 2; attempt++ {
		if err := api.archive(context.Background(), spiketest.PlatformTeamID, webhookID); err != nil {
			t.Fatalf("archive attempt %d: %v", attempt, err)
		}
	}
}

func TestCreateOnAPlanWithoutWebhooksExplainsWhy(t *testing.T) {
	tests := []struct {
		name       string
		arrange    func(fake *fakeWebhookAPI)
		wantReason string
	}{
		{name: "starter plan", arrange: (*fakeWebhookAPI).moveToStarterPlan, wantReason: upgradeMessage},
		{name: "blocked organisation", arrange: (*fakeWebhookAPI).blockOrganisation, wantReason: "Org is blocked or inactive"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := newFakeWebhookAPI(t)
			test.arrange(fake)

			_, err := newTestAPI(t, fake).create(context.Background(), spiketest.PlatformTeamID, createRequest{
				Name: "n", URL: "https://x.test", Method: "GET", ContentType: "json", TeamIDs: []string{spiketest.PlatformTeamID},
			})

			var unavailable *featureUnavailableError
			if !errors.As(err, &unavailable) || unavailable.Reason != test.wantReason {
				t.Fatalf("create = %v, want featureUnavailableError %q", err, test.wantReason)
			}
			if client.StatusCode(err) != http.StatusForbidden {
				t.Errorf("the original 403 should stay reachable through Unwrap, got status %d", client.StatusCode(err))
			}
		})
	}
}

func TestMostSpecificAccessMessage(t *testing.T) {
	tests := []struct {
		name     string
		response featureFlagResponse
		want     string
	}{
		{name: "plan message only", response: featureFlagResponse{AccessMessage: "Upgrade"}, want: "Upgrade"},
		{
			name: "the nested blocked-org reason beats the generic upgrade text",
			response: featureFlagResponse{
				AccessMessage: "Upgrade",
				OrgFeatureFlag: &featureFlagResponse{
					OrgFeatureFlag: &featureFlagResponse{AccessMessage: "Org is blocked or inactive"},
				},
			},
			want: "Org is blocked or inactive",
		},
		{
			name:     "a plan missing from Spike's plan table has only the org's copy",
			response: featureFlagResponse{OrgFeatureFlag: &featureFlagResponse{AccessMessage: "Upgrade"}},
			want:     "Upgrade",
		},
		{name: "nothing to say", response: featureFlagResponse{}, want: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.response.mostSpecificAccessMessage(); got != test.want {
				t.Errorf("got %q, want %q", got, test.want)
			}
		})
	}
}

func TestWriteMayHaveHappened(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "server error", err: &client.APIError{StatusCode: 500}, want: true},
		{name: "gateway timeout", err: &client.APIError{StatusCode: 504}, want: true},
		{name: "no answer at all", err: &client.TransportError{Method: "POST", Path: "/x", Err: errors.New("reset")}, want: true},
		{name: "refused by the plan gate", err: &client.APIError{StatusCode: 403}, want: false},
		{name: "rejected key", err: &client.APIError{StatusCode: 401}, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := writeMayHaveHappened(test.err); got != test.want {
				t.Errorf("writeMayHaveHappened = %v, want %v", got, test.want)
			}
		})
	}
}
