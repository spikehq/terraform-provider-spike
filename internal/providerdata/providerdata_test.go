package providerdata_test

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/client"
	"github.com/spikehq/terraform-provider-spike/internal/directory"
	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// acmeDirectory is the fake organisation's directory without an API behind it.
func acmeDirectory() *directory.Directory {
	return directory.NewForTesting(
		directory.Organization{ID: spiketest.OrgID, Name: spiketest.OrgName, Status: "active"},
		[]directory.Team{
			{ID: spiketest.PlatformTeamID, Name: "Platform", UID: spiketest.PlatformTeamUID, IsDefault: true},
			{ID: spiketest.PaymentsTeamID, Name: "Payments", UID: spiketest.PaymentsTeamUID},
		},
		nil,
	)
}

const acmeTeamList = "Payments (" + spiketest.PaymentsTeamID + "), Platform (" + spiketest.PlatformTeamID + ")"

func TestFromReturnsNothingBeforeTheProviderIsConfigured(t *testing.T) {
	var diagnostics diag.Diagnostics

	data := providerdata.From(nil, &diagnostics)

	if data != nil {
		t.Errorf("From(nil) = %v, want nil", data)
	}
	if diagnostics.HasError() || diagnostics.WarningsCount() > 0 {
		t.Errorf("From(nil) reported %v; the framework validates before configuring, which is not an error", diagnostics)
	}
}

func TestFromRejectsProviderDataOfTheWrongType(t *testing.T) {
	var diagnostics diag.Diagnostics

	data := providerdata.From(providerdata.Data{}, &diagnostics)

	if data != nil {
		t.Errorf("From(a value, not a pointer) = %v, want nil", data)
	}
	errorsReported := diagnostics.Errors()
	if len(errorsReported) != 1 {
		t.Fatalf("From() reported %d errors, want 1", len(errorsReported))
	}
	if detail := errorsReported[0].Detail(); !strings.Contains(detail, "Expected *providerdata.Data, got providerdata.Data") ||
		!strings.Contains(detail, "bug in the Spike provider") {
		t.Errorf("detail = %q", detail)
	}
}

func TestFromReturnsTheConfiguredData(t *testing.T) {
	configured := &providerdata.Data{DefaultTeamID: spiketest.PlatformTeamID}
	var diagnostics diag.Diagnostics

	if data := providerdata.From(configured, &diagnostics); data != configured || diagnostics.HasError() {
		t.Errorf("From() = %p, %v; want the same *Data", data, diagnostics)
	}
}

func TestResolveTeamID(t *testing.T) {
	attribute := path.Root("team_id")

	cases := []struct {
		name          string
		defaultTeamID string
		configured    types.String
		wantTeamID    string
		wantError     string
	}{
		{
			name:          "an explicit team of the organisation wins over the default",
			defaultTeamID: spiketest.PlatformTeamID,
			configured:    types.StringValue(spiketest.PaymentsTeamID),
			wantTeamID:    spiketest.PaymentsTeamID,
		},
		{
			name:          "an explicit team of another organisation is refused",
			defaultTeamID: spiketest.PlatformTeamID,
			configured:    types.StringValue(spiketest.ForeignTeamID),
			wantError: `team "` + spiketest.ForeignTeamID + `" is not a team of the "Acme" organisation. ` +
				"Teams this API key can use: " + acmeTeamList,
		},
		{
			name:          "no team_id falls back to the provider default",
			defaultTeamID: spiketest.PaymentsTeamID,
			configured:    types.StringNull(),
			wantTeamID:    spiketest.PaymentsTeamID,
		},
		{
			name:       "no team_id and no provider default asks for one",
			configured: types.StringNull(),
			wantError:  "Set team_id here, or team_id in the provider block (or SPIKE_TEAM_ID). Teams: " + acmeTeamList,
		},
		{
			name:          "a provider default that is not a team of the organisation is refused",
			defaultTeamID: spiketest.ForeignTeamID,
			configured:    types.StringNull(),
			wantError:     `team "` + spiketest.ForeignTeamID + `" is not a team of the "Acme" organisation.`,
		},
		{
			// Terraform plans again at apply time, once the value is known.
			name:          "a team_id not yet known resolves to nothing, silently",
			defaultTeamID: spiketest.PlatformTeamID,
			configured:    types.StringUnknown(),
			wantTeamID:    "",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			data := &providerdata.Data{Directory: acmeDirectory(), DefaultTeamID: testCase.defaultTeamID}
			var diagnostics diag.Diagnostics

			teamID := data.ResolveTeamID(testCase.configured, attribute, &diagnostics)

			if teamID != testCase.wantTeamID {
				t.Errorf("ResolveTeamID() = %q, want %q", teamID, testCase.wantTeamID)
			}
			if testCase.wantError == "" {
				if diagnostics.HasError() {
					t.Errorf("unexpected diagnostics: %v", diagnostics)
				}
				return
			}
			if diagnostics.ErrorsCount() != 1 {
				t.Fatalf("got %d errors, want 1: %v", diagnostics.ErrorsCount(), diagnostics)
			}
			reported := diagnostics.Errors()[0]
			if !strings.Contains(reported.Detail(), testCase.wantError) {
				t.Errorf("detail = %q\nwant it to contain %q", reported.Detail(), testCase.wantError)
			}
			withPath, ok := reported.(diag.DiagnosticWithPath)
			if !ok || !withPath.Path().Equal(attribute) {
				t.Errorf("the error is not attached to team_id")
			}
		})
	}
}

func TestReportErrorAddsGuidanceForStatusesWithOneMeaning(t *testing.T) {
	routeMissing := &client.APIError{Method: http.MethodGet, Path: "/services", StatusCode: http.StatusNotFound,
		Message: "the Spike API has no such route", RouteMissing: true}
	rejectedKey := &client.APIError{Method: http.MethodGet, Path: "/orgs/info", StatusCode: http.StatusUnauthorized,
		Message: "Unauthorized"}
	forbidden := &client.APIError{Method: http.MethodPost, Path: "/teams/create", StatusCode: http.StatusForbidden,
		Message: "This endpoint acts on behalf of a user"}
	serverError := &client.APIError{Method: http.MethodGet, Path: "/services/65a", StatusCode: http.StatusInternalServerError,
		Message: "Cast to ObjectId failed"}
	recordMissing := &client.APIError{Method: http.MethodGet, Path: "/services/65a", StatusCode: http.StatusNotFound,
		Message: "not found"}

	cases := []struct {
		name         string
		err          error
		wantGuidance string
	}{
		{"a route the API does not have", routeMissing, "The Spike API does not recognise this route"},
		{"a rejected key", rejectedKey, "Spike rejected the API key, or this route cannot be used with an API key"},
		{"a forbidden action", forbidden, "The API key is not allowed to do this"},
		{"a rejected key, wrapped", fmt.Errorf("could not identify the organisation: %w", rejectedKey), "Spike rejected the API key"},
		{"a server error", serverError, ""},
		{"a missing record", recordMissing, ""},
		{"a transport failure", errors.New("GET /teams: could not reach the Spike API: connection refused"), ""},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var diagnostics diag.Diagnostics

			providerdata.ReportError(&diagnostics, "Could not read service", testCase.err)

			if diagnostics.ErrorsCount() != 1 {
				t.Fatalf("got %d errors, want 1", diagnostics.ErrorsCount())
			}
			reported := diagnostics.Errors()[0]
			if reported.Summary() != "Could not read service" {
				t.Errorf("summary = %q", reported.Summary())
			}
			if !strings.HasPrefix(reported.Detail(), testCase.err.Error()) {
				t.Errorf("detail = %q, want it to start with the error text", reported.Detail())
			}
			if testCase.wantGuidance == "" {
				if reported.Detail() != testCase.err.Error() {
					t.Errorf("detail = %q, want only the error text", reported.Detail())
				}
				return
			}
			if !strings.Contains(reported.Detail(), testCase.wantGuidance) {
				t.Errorf("detail = %q, want guidance %q", reported.Detail(), testCase.wantGuidance)
			}
		})
	}
}

func TestUnknownAttributeErrorNamesTheAttribute(t *testing.T) {
	var diagnostics diag.Diagnostics

	providerdata.UnknownAttributeError(&diagnostics, path.Root("team_id"), " team_id ")

	reported := diagnostics.Errors()
	if len(reported) != 1 {
		t.Fatalf("got %d errors, want 1", len(reported))
	}
	if reported[0].Summary() != "Value not yet known" ||
		!strings.HasPrefix(reported[0].Detail(), "team_id must be known when this resource is planned.") {
		t.Errorf("diagnostic = %q: %q", reported[0].Summary(), reported[0].Detail())
	}
	if withPath, ok := reported[0].(diag.DiagnosticWithPath); !ok || !withPath.Path().Equal(path.Root("team_id")) {
		t.Errorf("the error is not attached to team_id")
	}
}

func TestLockSerialisesWorkThatSharesAKey(t *testing.T) {
	data := &providerdata.Data{}
	const workers = 20

	var inside, mostInsideAtOnce atomic.Int32
	var waitGroup sync.WaitGroup
	for range workers {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			unlock := data.Lock("team:" + spiketest.PlatformTeamID)
			defer unlock()

			now := inside.Add(1)
			for {
				most := mostInsideAtOnce.Load()
				if now <= most || mostInsideAtOnce.CompareAndSwap(most, now) {
					break
				}
			}
			time.Sleep(time.Millisecond)
			inside.Add(-1)
		}()
	}
	waitGroup.Wait()

	if most := mostInsideAtOnce.Load(); most != 1 {
		t.Errorf("%d workers held the same lock at once, want 1", most)
	}
}

func TestLockLetsDifferentKeysRunInParallel(t *testing.T) {
	data := &providerdata.Data{}
	unlockPlatform := data.Lock("team:" + spiketest.PlatformTeamID)

	paymentsAcquired := make(chan struct{})
	go func() {
		unlock := data.Lock("team:" + spiketest.PaymentsTeamID)
		close(paymentsAcquired)
		unlock()
	}()
	select {
	case <-paymentsAcquired:
	case <-time.After(5 * time.Second):
		t.Fatal("a lock on another key waited for an unrelated holder")
	}

	platformAcquiredAgain := make(chan struct{})
	go func() {
		unlock := data.Lock("team:" + spiketest.PlatformTeamID)
		close(platformAcquiredAgain)
		unlock()
	}()
	select {
	case <-platformAcquiredAgain:
		t.Fatal("a second holder acquired a lock that was still held")
	case <-time.After(50 * time.Millisecond):
	}

	unlockPlatform()
	select {
	case <-platformAcquiredAgain:
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting holder never acquired the lock after it was released")
	}
}
