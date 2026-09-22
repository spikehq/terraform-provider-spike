package integration

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spikehq/terraform-provider-spike/internal/client"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// newTestAPI points the integration calls straight at a test server.
func newTestAPI(t *testing.T, baseURL string) integrationAPI {
	t.Helper()
	apiClient, err := client.New(client.Config{BaseURL: baseURL, APIKey: spiketest.APIKey})
	if err != nil {
		t.Fatalf("building a client for %s: %v", baseURL, err)
	}
	return integrationAPI{client: apiClient}
}

func TestTokenCallsThatGetNoAnswerNeverShowTheToken(t *testing.T) {
	// Every request is cut off before an answer, as a reset connection or a
	// timeout would be. net/http then describes the request by its full URL.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hangUp(w) }))
	t.Cleanup(server.Close)
	api := newTestAPI(t, server.URL)
	ctx := context.Background()

	archiveErr := api.archive(ctx, testToken)
	_, _, lookupErr := api.getByToken(ctx, testToken) // a GET: retried twice first, which takes a few seconds

	for call, err := range map[string]error{"archive": archiveErr, "getByToken": lookupErr} {
		if err == nil {
			t.Errorf("%s: want an error, got none", call)
			continue
		}
		if strings.Contains(err.Error(), testToken) {
			t.Errorf("%s: the error shows the token: %v", call, err)
		}
		var transportError *client.TransportError
		if !errors.As(err, &transportError) {
			t.Errorf("%s: got a %T, want a *client.TransportError so callers still see no answer arrived", call, err)
		}
		if !mayHaveBeenApplied(err) {
			t.Errorf("%s: a request that got no answer may have been applied", call)
		}
	}
}

func TestArchivingATokenSpikeDoesNotKnowSucceeds(t *testing.T) {
	fake := newFakeSpike(t)
	api := newTestAPI(t, fake.URL)

	// The archive route answers 404 when no integration of the organisation
	// has the token: nothing is left to archive.
	if err := api.archive(context.Background(), "ffffffffffffffffffff"); err != nil {
		t.Errorf("archive = %v, want success", err)
	}
	if archives := fake.RequestsTo("DELETE", "/integrations/"); len(archives) != 1 {
		t.Errorf("sent %d archive requests, want 1", len(archives))
	}
}
