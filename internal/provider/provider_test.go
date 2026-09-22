package provider_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	frameworkprovider "github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/provider"
	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
	"github.com/spikehq/terraform-provider-spike/internal/team"
)

var teamCatalog = provider.Catalog{DataSources: []func() datasource.DataSource{team.NewDataSource}}

// platformLookup is the smallest configuration that makes Terraform configure
// the provider: a data source read.
const platformLookup = `
data "spike_team" "platform" { uid = "plat" }
`

var platformFound = []statecheck.StateCheck{
	statecheck.ExpectKnownValue("data.spike_team.platform", tfjsonpath.New("id"),
		knownvalue.StringExact(spiketest.PlatformTeamID)),
}

const teamList = "Payments (" + spiketest.PaymentsTeamID + "), Platform (" + spiketest.PlatformTeamID + ")"

// clearSpikeEnvironment unsets every SPIKE_* variable the provider reads, so
// a developer's shell cannot leak into a test.
func clearSpikeEnvironment(t *testing.T) {
	t.Helper()
	for _, name := range []string{"SPIKE_API_KEY", "SPIKE_TEAM_ID", "SPIKE_API_URL", "SPIKE_HOOKS_URL"} {
		t.Setenv(name, "")
	}
}

// providerSettings is what a test writes in the provider block. Empty fields
// are left out of the block.
type providerSettings struct {
	APIKey   string
	TeamID   string
	BaseURL  string
	HooksURL string
}

func providerBlock(settings providerSettings) string {
	var block strings.Builder
	block.WriteString("provider \"spike\" {\n")
	for _, setting := range []struct{ name, value string }{
		{"api_key", settings.APIKey},
		{"team_id", settings.TeamID},
		{"base_url", settings.BaseURL},
		{"hooks_url", settings.HooksURL},
	} {
		if setting.value != "" {
			fmt.Fprintf(&block, "  %s = %q\n", setting.name, setting.value)
		}
	}
	block.WriteString("}\n")
	return block.String()
}

// errorMentioning matches phrases, in order, in Terraform's error output.
// Terraform wraps long diagnostic lines wherever it likes, so every space in a
// phrase matches any run of whitespace, line breaks included.
func errorMentioning(phrases ...string) *regexp.Regexp {
	patterns := make([]string, 0, len(phrases))
	for _, phrase := range phrases {
		words := strings.Fields(phrase)
		for index, word := range words {
			words[index] = regexp.QuoteMeta(word)
		}
		patterns = append(patterns, strings.Join(words, `\s+`))
	}
	return regexp.MustCompile(`(?s)` + strings.Join(patterns, `.*`))
}

// organisationServer stands in for the two routes Configure calls, for
// organisations the shared spiketest fake cannot describe: another status or
// other teams. spiketest registers /orgs/info itself, and registering a route
// twice panics, so these cases need their own server.
type organisationServer struct {
	URL string

	mutex      sync.Mutex
	userAgents []string
}

var (
	platformTeam = spiketest.Team{ID: spiketest.PlatformTeamID, Name: "Platform", UID: spiketest.PlatformTeamUID, Org: spiketest.OrgID}
	paymentsTeam = spiketest.Team{ID: spiketest.PaymentsTeamID, Name: "Payments", UID: spiketest.PaymentsTeamUID, Org: spiketest.OrgID}
)

func flaggedAsDefault(team spiketest.Team) spiketest.Team {
	team.DefaultTeam = true
	return team
}

func serveOrganisation(t *testing.T, status string, teams ...spiketest.Team) *organisationServer {
	t.Helper()
	organisation := &organisationServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /orgs/info", func(w http.ResponseWriter, _ *http.Request) {
		spiketest.WriteJSON(w, http.StatusOK, map[string]any{
			"_id": spiketest.OrgID, "name": spiketest.OrgName, "status": status, "plan": "business",
		})
	})
	mux.HandleFunc("GET /teams", func(w http.ResponseWriter, _ *http.Request) {
		spiketest.WriteJSON(w, http.StatusOK, map[string]any{"teams": teams})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		spiketest.WriteJSON(w, http.StatusNotFound, map[string]any{"page_found": false})
	})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		organisation.mutex.Lock()
		organisation.userAgents = append(organisation.userAgents, r.Header.Get("User-Agent"))
		organisation.mutex.Unlock()
		if r.Header.Get("x-api-key") != spiketest.APIKey {
			spiketest.WriteJSON(w, http.StatusUnauthorized, map[string]any{
				"message": "Unauthorized", "error": true, "statusCode": 401, "valid_api": false,
			})
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	organisation.URL = server.URL
	return organisation
}

func (organisation *organisationServer) receivedUserAgents() []string {
	organisation.mutex.Lock()
	defer organisation.mutex.Unlock()
	return append([]string(nil), organisation.userAgents...)
}

func unreachableURL(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.NotFoundHandler())
	address := server.URL
	server.Close()
	return address
}

// ---------------------------------------------------------------------------
// Configure through the real terraform binary: what a practitioner sees.
// ---------------------------------------------------------------------------

func TestConfigureRequiresAnAPIKey(t *testing.T) {
	clearSpikeEnvironment(t)
	server := spiketest.New(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(teamCatalog),
		Steps: []resource.TestStep{{
			Config: providerBlock(providerSettings{BaseURL: server.URL}) + platformLookup,
			ExpectError: errorMentioning("Missing Spike API key",
				"Set api_key in the provider block or the SPIKE_API_KEY environment variable"),
		}},
	})

	if requests := server.Requests(); len(requests) != 0 {
		t.Errorf("the provider called the API %d times without a key", len(requests))
	}
}

func TestConfigureExplainsARejectedAPIKey(t *testing.T) {
	clearSpikeEnvironment(t)
	server := spiketest.New(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(teamCatalog),
		Steps: []resource.TestStep{{
			Config: providerBlock(providerSettings{APIKey: "revoked-key", BaseURL: server.URL}) + platformLookup,
			ExpectError: errorMentioning("Could not connect to Spike",
				"could not identify the organisation for this API key: GET /orgs/info: HTTP 401 Unauthorized",
				"Spike rejected the API key", "Check the key in Spike → Settings → API."),
		}},
	})
}

func TestConfigureRefusesATeamUIDInPlaceOfItsID(t *testing.T) {
	server := spiketest.New(t)

	t.Run("in the provider block", func(t *testing.T) {
		clearSpikeEnvironment(t)
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: acctest.Factories(teamCatalog),
			Steps: []resource.TestStep{{
				Config: providerBlock(providerSettings{
					APIKey: spiketest.APIKey, BaseURL: server.URL, TeamID: spiketest.PlatformTeamUID,
				}) + platformLookup,
				ExpectError: errorMentioning("must be a Spike id: 24 lowercase hexadecimal characters"),
			}},
		})
	})

	t.Run("in SPIKE_TEAM_ID", func(t *testing.T) {
		clearSpikeEnvironment(t)
		t.Setenv("SPIKE_TEAM_ID", spiketest.PlatformTeamUID)
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: acctest.Factories(teamCatalog),
			Steps: []resource.TestStep{{
				Config: providerBlock(providerSettings{APIKey: spiketest.APIKey, BaseURL: server.URL}) + platformLookup,
				ExpectError: errorMentioning("Invalid team_id",
					`"plat" is not a team id. Use the 24-character id, not the short uid. Teams: `+teamList),
			}},
		})
	})
}

func TestConfigureRefusesATeamOfAnotherOrganisation(t *testing.T) {
	server := spiketest.New(t)
	refusal := errorMentioning("Unknown team",
		`team "`+spiketest.ForeignTeamID+`" is not a team of the "Acme" organisation. Teams this API key can use: `+teamList)

	t.Run("in the provider block", func(t *testing.T) {
		clearSpikeEnvironment(t)
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: acctest.Factories(teamCatalog),
			Steps: []resource.TestStep{{
				Config: providerBlock(providerSettings{
					APIKey: spiketest.APIKey, BaseURL: server.URL, TeamID: spiketest.ForeignTeamID,
				}) + platformLookup,
				ExpectError: refusal,
			}},
		})
	})

	t.Run("in SPIKE_TEAM_ID", func(t *testing.T) {
		clearSpikeEnvironment(t)
		t.Setenv("SPIKE_TEAM_ID", spiketest.ForeignTeamID)
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: acctest.Factories(teamCatalog),
			Steps: []resource.TestStep{{
				Config:      providerBlock(providerSettings{APIKey: spiketest.APIKey, BaseURL: server.URL}) + platformLookup,
				ExpectError: refusal,
			}},
		})
	})
}

func TestConfigureReadsTheEnvironment(t *testing.T) {
	clearSpikeEnvironment(t)
	server := spiketest.New(t)
	t.Setenv("SPIKE_API_KEY", spiketest.APIKey)
	t.Setenv("SPIKE_API_URL", server.URL)
	t.Setenv("SPIKE_TEAM_ID", spiketest.PaymentsTeamID)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(teamCatalog),
		Steps: []resource.TestStep{{
			Config:            acctest.LiveProviderBlock + platformLookup,
			ConfigStateChecks: platformFound,
		}},
	})

	if members := server.RequestsTo(http.MethodGet, "/orgs/members"); len(members) != 0 {
		t.Errorf("Configure listed the organisation's members %d times; that waits until a resource needs them", len(members))
	}
}

// Every environment variable here would fail on its own: a revoked key, an API
// that is not listening, a team of another organisation. The step passes only
// if the provider block wins for every setting.
func TestTheProviderBlockWinsOverTheEnvironment(t *testing.T) {
	clearSpikeEnvironment(t)
	server := spiketest.New(t)
	t.Setenv("SPIKE_API_KEY", "revoked-key")
	t.Setenv("SPIKE_API_URL", unreachableURL(t))
	t.Setenv("SPIKE_TEAM_ID", spiketest.ForeignTeamID)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(teamCatalog),
		Steps: []resource.TestStep{{
			Config:            acctest.FakeProviderBlock(server) + platformLookup,
			ConfigStateChecks: platformFound,
		}},
	})
}

func TestAnInactiveOrganisationIsAWarningNotAnError(t *testing.T) {
	clearSpikeEnvironment(t)
	organisation := serveOrganisation(t, "blocked", flaggedAsDefault(platformTeam), paymentsTeam)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(teamCatalog),
		Steps: []resource.TestStep{{
			Config:            providerBlock(providerSettings{APIKey: spiketest.APIKey, BaseURL: organisation.URL}) + platformLookup,
			ConfigStateChecks: platformFound,
		}},
	})
}

// ---------------------------------------------------------------------------
// Configure called directly: what it hands to resources, and its warnings,
// which Terraform prints but the testing framework cannot assert on.
// ---------------------------------------------------------------------------

const terraformVersion = "1.16.1"

func known(value string) tftypes.Value { return tftypes.NewValue(tftypes.String, value) }

// configure runs the provider's Configure the way Terraform does. Attributes
// missing from settings are null.
func configure(t *testing.T, settings map[string]tftypes.Value) (*providerdata.Data, diag.Diagnostics) {
	t.Helper()
	ctx := context.Background()
	spike := provider.New("test", provider.Catalog{})()

	var schemaResponse frameworkprovider.SchemaResponse
	spike.Schema(ctx, frameworkprovider.SchemaRequest{}, &schemaResponse)

	attributes := map[string]tftypes.Value{}
	for name := range schemaResponse.Schema.Attributes {
		attributes[name] = tftypes.NewValue(tftypes.String, nil)
	}
	for name, value := range settings {
		attributes[name] = value
	}
	config := tfsdk.Config{
		Schema: schemaResponse.Schema,
		Raw:    tftypes.NewValue(schemaResponse.Schema.Type().TerraformType(ctx), attributes),
	}

	var response frameworkprovider.ConfigureResponse
	spike.Configure(ctx, frameworkprovider.ConfigureRequest{Config: config, TerraformVersion: terraformVersion}, &response)

	if response.ResourceData != response.DataSourceData {
		t.Errorf("resources and data sources were handed different provider data")
	}
	data, _ := response.ResourceData.(*providerdata.Data)
	if response.Diagnostics.HasError() && data != nil {
		t.Errorf("Configure failed but still handed resources provider data")
	}
	return data, response.Diagnostics
}

func expectNoErrors(t *testing.T, diagnostics diag.Diagnostics) {
	t.Helper()
	if diagnostics.HasError() {
		t.Fatalf("Configure failed: %v", diagnostics)
	}
}

func expectOneError(t *testing.T, diagnostics diag.Diagnostics, attribute, summary, detail string) {
	t.Helper()
	errorsReported := diagnostics.Errors()
	if len(errorsReported) != 1 {
		t.Fatalf("got %d errors, want 1: %v", len(errorsReported), diagnostics)
	}
	reported := errorsReported[0]
	if reported.Summary() != summary || !strings.Contains(reported.Detail(), detail) {
		t.Errorf("error = %q: %q\nwant %q containing %q", reported.Summary(), reported.Detail(), summary, detail)
	}
	withPath, ok := reported.(diag.DiagnosticWithPath)
	if !ok || !withPath.Path().Equal(path.Root(attribute)) {
		t.Errorf("the error is not attached to %s", attribute)
	}
}

func TestConfigureChoosesTheDefaultTeam(t *testing.T) {
	cases := []struct {
		name          string
		teams         []spiketest.Team
		configured    string
		environment   string
		wantDefaultID string
	}{
		{"the organisation's defaultTeam", []spiketest.Team{platformTeam, flaggedAsDefault(paymentsTeam)}, "", "",
			spiketest.PaymentsTeamID},
		{"the organisation's only team", []spiketest.Team{paymentsTeam}, "", "", spiketest.PaymentsTeamID},
		// Resources then ask for their own team_id (see ResolveTeamID).
		{"none when several teams have no default", []spiketest.Team{platformTeam, paymentsTeam}, "", "", ""},
		{"team_id from the provider block over the org default", []spiketest.Team{flaggedAsDefault(platformTeam), paymentsTeam},
			spiketest.PaymentsTeamID, "", spiketest.PaymentsTeamID},
		{"SPIKE_TEAM_ID over the org default", []spiketest.Team{flaggedAsDefault(platformTeam), paymentsTeam},
			"", spiketest.PaymentsTeamID, spiketest.PaymentsTeamID},
		{"team_id from the provider block over SPIKE_TEAM_ID", []spiketest.Team{platformTeam, paymentsTeam},
			spiketest.PlatformTeamID, spiketest.PaymentsTeamID, spiketest.PlatformTeamID},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			clearSpikeEnvironment(t)
			t.Setenv("SPIKE_TEAM_ID", testCase.environment)
			organisation := serveOrganisation(t, "active", testCase.teams...)
			settings := map[string]tftypes.Value{"api_key": known(spiketest.APIKey), "base_url": known(organisation.URL)}
			if testCase.configured != "" {
				settings["team_id"] = known(testCase.configured)
			}

			data, diagnostics := configure(t, settings)

			expectNoErrors(t, diagnostics)
			if data.DefaultTeamID != testCase.wantDefaultID {
				t.Errorf("DefaultTeamID = %q, want %q", data.DefaultTeamID, testCase.wantDefaultID)
			}
		})
	}
}

func TestConfigureHandsResourcesTheClientAndDirectory(t *testing.T) {
	clearSpikeEnvironment(t)
	server := spiketest.New(t)

	data, diagnostics := configure(t, map[string]tftypes.Value{
		"api_key": known(spiketest.APIKey), "base_url": known(server.URL),
	})

	expectNoErrors(t, diagnostics)
	if data.Client == nil {
		t.Fatal("Client is nil")
	}
	if organisation := data.Directory.Organization(); organisation.ID != spiketest.OrgID || organisation.Name != spiketest.OrgName {
		t.Errorf("Directory.Organization() = %+v", organisation)
	}
	if !data.Directory.HasTeam(spiketest.PaymentsTeamID) {
		t.Errorf("the directory does not know the Payments team")
	}
	if data.DefaultTeamID != spiketest.PlatformTeamID {
		t.Errorf("DefaultTeamID = %q, want the flagged Platform team", data.DefaultTeamID)
	}
}

func TestConfigureChoosesTheHooksURL(t *testing.T) {
	cases := []struct {
		name        string
		configured  string
		environment string
		want        string
	}{
		{"Spike's hooks service by default", "", "", "https://hooks.spike.sh"},
		{"SPIKE_HOOKS_URL", "", "https://hooks.staging.test", "https://hooks.staging.test"},
		{"the provider block over SPIKE_HOOKS_URL", "https://hooks.local.test", "https://hooks.staging.test", "https://hooks.local.test"},
		// The webhook URL is <hooks_url>/<token>/push-events: no double slash.
		{"without a trailing slash", "https://hooks.local.test/", "", "https://hooks.local.test"},
		{"with a path prefix", "https://proxy.local.test/spike-hooks/", "", "https://proxy.local.test/spike-hooks"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			clearSpikeEnvironment(t)
			t.Setenv("SPIKE_HOOKS_URL", testCase.environment)
			server := spiketest.New(t)
			settings := map[string]tftypes.Value{"api_key": known(spiketest.APIKey), "base_url": known(server.URL)}
			if testCase.configured != "" {
				settings["hooks_url"] = known(testCase.configured)
			}

			data, diagnostics := configure(t, settings)

			expectNoErrors(t, diagnostics)
			if data.HooksURL != testCase.want {
				t.Errorf("HooksURL = %q, want %q", data.HooksURL, testCase.want)
			}
		})
	}
}

func TestConfigureIdentifiesTheProviderBuild(t *testing.T) {
	clearSpikeEnvironment(t)
	organisation := serveOrganisation(t, "active", flaggedAsDefault(platformTeam))

	_, diagnostics := configure(t, map[string]tftypes.Value{
		"api_key": known(spiketest.APIKey), "base_url": known(organisation.URL),
	})

	expectNoErrors(t, diagnostics)
	want := "terraform-provider-spike/test (Terraform " + terraformVersion + ")"
	userAgents := organisation.receivedUserAgents()
	if len(userAgents) == 0 {
		t.Fatal("Configure made no requests")
	}
	for _, userAgent := range userAgents {
		if userAgent != want {
			t.Errorf("User-Agent = %q, want %q", userAgent, want)
		}
	}
}

func TestConfigureWarnsWhenTheOrganisationIsNotActive(t *testing.T) {
	cases := []struct {
		status      string
		wantWarning bool
	}{
		{"blocked", true},
		{"inactive", true},
		{"active", false},
		// Older organisations predate the field; silence is the safe reading.
		{"", false},
	}
	for _, testCase := range cases {
		t.Run(fmt.Sprintf("status %q", testCase.status), func(t *testing.T) {
			clearSpikeEnvironment(t)
			organisation := serveOrganisation(t, testCase.status, flaggedAsDefault(platformTeam))

			data, diagnostics := configure(t, map[string]tftypes.Value{
				"api_key": known(spiketest.APIKey), "base_url": known(organisation.URL),
			})

			expectNoErrors(t, diagnostics)
			if data == nil {
				t.Fatal("a warning must not stop the provider from being configured")
			}
			warnings := diagnostics.Warnings()
			if !testCase.wantWarning {
				if len(warnings) != 0 {
					t.Errorf("unexpected warnings: %v", warnings)
				}
				return
			}
			if len(warnings) != 1 {
				t.Fatalf("got %d warnings, want 1", len(warnings))
			}
			wantDetail := fmt.Sprintf(`The "Acme" organisation has status %q. Changes may be refused.`, testCase.status)
			if warnings[0].Summary() != "Spike organisation is not active" || warnings[0].Detail() != wantDetail {
				t.Errorf("warning = %q: %q", warnings[0].Summary(), warnings[0].Detail())
			}
		})
	}
}

func TestConfigureRefusesValuesThatAreNotYetKnown(t *testing.T) {
	for _, attribute := range []string{"api_key", "team_id", "base_url", "hooks_url"} {
		t.Run(attribute, func(t *testing.T) {
			clearSpikeEnvironment(t)
			organisation := serveOrganisation(t, "active", flaggedAsDefault(platformTeam))
			settings := map[string]tftypes.Value{"api_key": known(spiketest.APIKey), "base_url": known(organisation.URL)}
			settings[attribute] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)

			data, diagnostics := configure(t, settings)

			if data != nil {
				t.Errorf("Configure handed out provider data built from an unknown %s", attribute)
			}
			expectOneError(t, diagnostics, attribute, "Value not yet known", attribute+" must be known")
			if requests := organisation.receivedUserAgents(); len(requests) != 0 {
				t.Errorf("Configure called the API %d times with an unknown %s", len(requests), attribute)
			}
		})
	}
}

func TestConfigureRejectsAnUnusableBaseURL(t *testing.T) {
	clearSpikeEnvironment(t)

	data, diagnostics := configure(t, map[string]tftypes.Value{
		"api_key": known(spiketest.APIKey), "base_url": known("api.spike.sh"),
	})

	if data != nil {
		t.Errorf("Configure handed out provider data for an unusable base URL")
	}
	expectOneError(t, diagnostics, "base_url", "Invalid base_url", `"api.spike.sh" is not an absolute http or https URL`)
}

// Regression: hooks_url and base_url are roots that paths are appended to, so
// they must be validated before use. A query string would put the integration
// token into webhook_url's query, "/" would produce a relative URL, and
// credentials would be copied into every webhook_url. Values from the
// environment are checked the same way, and the check happens before any
// request is sent.
func TestConfigureRejectsServiceURLsAPathCannotBeAppendedTo(t *testing.T) {
	cases := []struct {
		name      string
		attribute string
		value     string
		fromEnv   string
		detail    string
	}{
		{"hooks_url with a query string", "hooks_url", "https://hooks.example.com?region=eu", "", "must not contain a query string"},
		{"hooks_url with a fragment", "hooks_url", "https://hooks.example.com#top", "", "must not contain a query string or fragment"},
		{"hooks_url that is only a path", "hooks_url", "/", "", "is not an absolute http or https URL"},
		{"hooks_url with credentials", "hooks_url", "https://user:secret@hooks.example.com", "", "must not contain a user name or password"},
		{"hooks_url that is not http", "hooks_url", "ftp://hooks.example.com", "", "is not an absolute http or https URL"},
		{"SPIKE_HOOKS_URL that is only a path", "hooks_url", "", "/", "is not an absolute http or https URL"},
		{"base_url with a query string", "base_url", "https://api.example.com?x=1", "", "must not contain a query string"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			clearSpikeEnvironment(t)
			server := spiketest.New(t)
			settings := map[string]tftypes.Value{"api_key": known(spiketest.APIKey), "base_url": known(server.URL)}
			if testCase.value != "" {
				settings[testCase.attribute] = known(testCase.value)
			}
			if testCase.fromEnv != "" {
				t.Setenv("SPIKE_HOOKS_URL", testCase.fromEnv)
			}

			data, diagnostics := configure(t, settings)

			if data != nil {
				t.Errorf("Configure handed out provider data for an unusable %s", testCase.attribute)
			}
			expectOneError(t, diagnostics, testCase.attribute, "Invalid "+testCase.attribute, testCase.detail)
			if requests := server.Requests(); len(requests) != 0 {
				t.Errorf("%d requests were sent before the URL was checked", len(requests))
			}
		})
	}
}

func TestConfigureReportsAnUnreachableAPI(t *testing.T) {
	clearSpikeEnvironment(t)

	_, diagnostics := configure(t, map[string]tftypes.Value{
		"api_key": known(spiketest.APIKey), "base_url": known(unreachableURL(t)),
	})

	errorsReported := diagnostics.Errors()
	if len(errorsReported) != 1 || errorsReported[0].Summary() != "Could not connect to Spike" ||
		!strings.Contains(errorsReported[0].Detail(), "GET /orgs/info: could not reach the Spike API") {
		t.Errorf("diagnostics = %v", diagnostics)
	}
}

// ---------------------------------------------------------------------------
// The provider's identity, schema and injected catalog.
// ---------------------------------------------------------------------------

func TestProviderMetadataAndSchema(t *testing.T) {
	ctx := context.Background()
	spike := provider.New("1.2.3", provider.Catalog{})()

	var metadata frameworkprovider.MetadataResponse
	spike.Metadata(ctx, frameworkprovider.MetadataRequest{}, &metadata)
	if metadata.TypeName != "spike" || metadata.Version != "1.2.3" {
		t.Errorf("Metadata() = %q %q, want spike 1.2.3", metadata.TypeName, metadata.Version)
	}

	var schemaResponse frameworkprovider.SchemaResponse
	spike.Schema(ctx, frameworkprovider.SchemaRequest{}, &schemaResponse)
	if diagnostics := schemaResponse.Schema.ValidateImplementation(ctx); diagnostics.HasError() {
		t.Errorf("the provider schema is invalid: %v", diagnostics)
	}
	for name, attribute := range schemaResponse.Schema.Attributes {
		if attribute.IsRequired() {
			t.Errorf("%s is required; every setting must be able to come from the environment", name)
		}
		if attribute.IsSensitive() != (name == "api_key") {
			t.Errorf("%s: Sensitive = %v, want only api_key sensitive", name, attribute.IsSensitive())
		}
	}
}

func TestProviderServesItsInjectedCatalog(t *testing.T) {
	ctx := context.Background()
	spike := provider.New("test", teamCatalog)()

	dataSources := spike.DataSources(ctx)
	if len(dataSources) != 1 {
		t.Fatalf("DataSources() returned %d constructors, want the 1 injected", len(dataSources))
	}
	var metadata datasource.MetadataResponse
	dataSources[0]().Metadata(ctx, datasource.MetadataRequest{ProviderTypeName: "spike"}, &metadata)
	if metadata.TypeName != "spike_team" {
		t.Errorf("the served data source is %q, want spike_team", metadata.TypeName)
	}
	if resources := spike.Resources(ctx); len(resources) != 0 {
		t.Errorf("Resources() returned %d constructors, want none injected", len(resources))
	}
}
