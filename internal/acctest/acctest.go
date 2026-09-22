// Package acctest builds providers and configurations for tests.
//
// Two kinds of test use it:
//
//   - Fake tests (resource.UnitTest) run the real terraform binary against the
//     in-memory API from package spiketest. They always run.
//   - Live acceptance tests (resource.Test) run against a real Spike API and
//     only when TF_ACC=1 and SPIKE_API_KEY, SPIKE_TEAM_ID and SPIKE_API_URL are
//     set. Point them at a local or staging stack, never at production data you
//     care about: they create and archive real records.
package acctest

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"

	"github.com/spikehq/terraform-provider-spike/internal/client"
	"github.com/spikehq/terraform-provider-spike/internal/directory"
	"github.com/spikehq/terraform-provider-spike/internal/provider"
	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// Factories returns provider factories that serve only the given catalog.
func Factories(catalog provider.Catalog) map[string]func() (tfprotov6.ProviderServer, error) {
	return map[string]func() (tfprotov6.ProviderServer, error){
		"spike": providerserver.NewProtocol6WithError(provider.New("test", catalog)()),
	}
}

// FakeProviderBlock configures the provider against a fake server, with the
// Platform team as the default team.
func FakeProviderBlock(server *spiketest.Server) string {
	return FakeProviderBlockWithTeam(server, spiketest.PlatformTeamID)
}

// FakeProviderBlockWithTeam configures the provider against a fake server with
// the given default team.
func FakeProviderBlockWithTeam(server *spiketest.Server, defaultTeamID string) string {
	return fmt.Sprintf(`
provider "spike" {
  api_key   = %q
  base_url  = %q
  hooks_url = "https://hooks.spike.test"
  team_id   = %q
}
`, spiketest.APIKey, server.URL, defaultTeamID)
}

// FakeProviderData is what a configured provider hands its resources, built
// against a fake server with the Platform team as the default team. Tests use
// it to call a resource's CRUD methods directly, for states Terraform's own
// test harness cannot produce, such as an apply that skipped the refresh.
func FakeProviderData(t *testing.T, server *spiketest.Server) *providerdata.Data {
	t.Helper()
	api, err := client.New(client.Config{BaseURL: server.URL, APIKey: spiketest.APIKey})
	if err != nil {
		t.Fatalf("building a client for the fake API: %v", err)
	}
	organisation, err := directory.Load(context.Background(), api)
	if err != nil {
		t.Fatalf("loading the fake organisation: %v", err)
	}
	return &providerdata.Data{
		Client:        api,
		Directory:     organisation,
		DefaultTeamID: spiketest.PlatformTeamID,
		HooksURL:      "https://hooks.spike.test",
	}
}

// ErrorText matches fragments of text, in order, in Terraform's output, which
// wraps long lines wherever a space falls. Use it for ExpectError instead of a
// literal pattern that breaks when a message wraps.
func ErrorText(fragments ...string) *regexp.Regexp {
	patterns := make([]string, 0, len(fragments))
	for _, fragment := range fragments {
		words := strings.Fields(fragment)
		for index, word := range words {
			words[index] = regexp.QuoteMeta(word)
		}
		patterns = append(patterns, strings.Join(words, `\s+`))
	}
	return regexp.MustCompile(`(?s)` + strings.Join(patterns, ".*"))
}

// LiveProviderBlock configures the provider from the SPIKE_* environment.
const LiveProviderBlock = `
provider "spike" {}
`

// PreCheckLive fails fast when a live acceptance run is missing its settings.
func PreCheckLive(t *testing.T) {
	t.Helper()
	for _, name := range []string{"SPIKE_API_KEY", "SPIKE_TEAM_ID", "SPIKE_API_URL"} {
		if os.Getenv(name) == "" {
			t.Fatalf("%s must be set for live acceptance tests", name)
		}
	}
}

// LiveTeamID is the team live acceptance tests create records in.
func LiveTeamID() string { return os.Getenv("SPIKE_TEAM_ID") }

// LiveClient returns an API client for CheckDestroy functions in live tests.
func LiveClient(t *testing.T) *client.Client {
	t.Helper()
	api, err := client.New(client.Config{
		BaseURL: os.Getenv("SPIKE_API_URL"),
		APIKey:  os.Getenv("SPIKE_API_KEY"),
	})
	if err != nil {
		t.Fatalf("building a live client: %v", err)
	}
	return api
}

// LiveContext is the context CheckDestroy calls use.
func LiveContext() context.Context { return context.Background() }

// LiveMemberEmail picks an active member for live tests to page, preferring a
// member of the SPIKE_TEAM_ID team so Spike does not flag the escalation as
// needing attention.
func LiveMemberEmail(t *testing.T) string {
	t.Helper()
	organisation, err := directory.Load(LiveContext(), LiveClient(t))
	if err != nil {
		t.Fatalf("loading the live organisation: %v", err)
	}
	members, err := organisation.Users(LiveContext())
	if err != nil {
		t.Fatalf("listing the live organisation's members: %v", err)
	}
	if len(members) == 0 {
		t.Fatal("the live organisation has no active members to page")
	}
	for _, member := range members {
		if slices.Contains(member.TeamIDs, LiveTeamID()) {
			return member.Email
		}
	}
	return members[0].Email
}

// RandomName returns a name that identifies records created by acceptance
// tests, so leftovers are easy to find and clean up.
func RandomName(kind string) string {
	return fmt.Sprintf("tf-acc-%s-%06d", kind, rand.Intn(1_000_000))
}
