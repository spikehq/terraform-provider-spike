package alertroutingrule_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	frameworkresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/alertroutingrule"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// ruleUnderTest is the resource configured against a fake, plus an empty
// state carrying its schema, so its CRUD methods can be called with states
// Terraform's test harness cannot produce.
type ruleUnderTest struct {
	resource   frameworkresource.Resource
	emptyState tfsdk.State
}

func newRuleUnderTest(t *testing.T, fake *fakeSpike) ruleUnderTest {
	t.Helper()
	ctx := context.Background()
	rule := alertroutingrule.NewResource()

	var configureResponse frameworkresource.ConfigureResponse
	rule.(frameworkresource.ResourceWithConfigure).Configure(ctx,
		frameworkresource.ConfigureRequest{ProviderData: acctest.FakeProviderData(t, fake.Server)}, &configureResponse)
	failOnDiagnostics(t, "configure", configureResponse.Diagnostics)

	var schemaResponse frameworkresource.SchemaResponse
	rule.Schema(ctx, frameworkresource.SchemaRequest{}, &schemaResponse)
	emptyState := tfsdk.State{
		Schema: schemaResponse.Schema,
		Raw:    tftypes.NewValue(schemaResponse.Schema.Type().TerraformType(ctx), nil),
	}
	return ruleUnderTest{resource: rule, emptyState: emptyState}
}

// readState is the state a refresh produces for ruleID right now.
func (under ruleUnderTest) readState(t *testing.T, ruleID string) tfsdk.State {
	t.Helper()
	ctx := context.Background()
	prior := under.emptyState
	prior.Raw = under.emptyState.Raw.Copy()
	failOnDiagnostics(t, "seed id", prior.SetAttribute(ctx, path.Root("id"), ruleID))
	failOnDiagnostics(t, "seed team", prior.SetAttribute(ctx, path.Root("team_id"), spiketest.PlatformTeamID))

	response := frameworkresource.ReadResponse{State: tfsdk.State{Schema: prior.Schema, Raw: prior.Raw.Copy()}}
	under.resource.Read(ctx, frameworkresource.ReadRequest{State: prior}, &response)
	failOnDiagnostics(t, "read", response.Diagnostics)
	return response.State
}

// update applies a plan that renames and disables the rule, which needs both
// /update and /enable.
func (under ruleUnderTest) update(t *testing.T, staleState tfsdk.State) diag.Diagnostics {
	t.Helper()
	ctx := context.Background()
	plan := tfsdk.Plan{Schema: staleState.Schema, Raw: staleState.Raw.Copy()}
	failOnDiagnostics(t, "plan name", plan.SetAttribute(ctx, path.Root("name"), "Renamed by Terraform"))
	failOnDiagnostics(t, "plan enabled", plan.SetAttribute(ctx, path.Root("enabled"), false))

	response := frameworkresource.UpdateResponse{State: tfsdk.State{Schema: staleState.Schema, Raw: staleState.Raw.Copy()}}
	under.resource.Update(ctx, frameworkresource.UpdateRequest{
		Config: tfsdk.Config{Schema: plan.Schema, Raw: plan.Raw},
		Plan:   plan,
		State:  staleState,
	}, &response)
	return response.Diagnostics
}

func (under ruleUnderTest) delete(staleState tfsdk.State) diag.Diagnostics {
	response := frameworkresource.DeleteResponse{State: tfsdk.State{Schema: staleState.Schema, Raw: staleState.Raw.Copy()}}
	under.resource.Delete(context.Background(), frameworkresource.DeleteRequest{State: staleState}, &response)
	return response.Diagnostics
}

func storeOwnedRule(fake *fakeSpike) string {
	name := "Everything to p2"
	return fake.storeRule(fakeRule{
		Name:            &name,
		Enabled:         true,
		AllIntegrations: true,
		Org:             spiketest.OrgID,
		Teams:           []string{spiketest.PlatformTeamID},
		Conditions:      json.RawMessage(`[[{"conditionType": "allIncidents"}]]`),
		Actions:         json.RawMessage(`[{"actionType": "priority", "priority": "p2"}]`),
	})
}

// Regression: the write routes address a rule by id alone, so Update and
// Delete must re-read the rule and confirm it still belongs to this
// organisation immediately before writing. An apply that skips the refresh
// (-refresh=false, or another organisation's API key) otherwise writes to, or
// takes over, a rule this organisation no longer owns. The stale state here is
// exactly what such an apply works from.
func TestAlertRoutingRuleNeverWritesToARuleAnotherOrganisationOwns(t *testing.T) {
	fake := newFakeSpike(t)
	ruleID := storeOwnedRule(fake)
	under := newRuleUnderTest(t, fake)
	staleState := under.readState(t, ruleID)

	fake.changeRule(ruleID, func(stored *fakeRule) { stored.Org = foreignOrgID })
	requestsBeforeTheWrites := len(fake.Requests())

	for operation, diagnostics := range map[string]diag.Diagnostics{
		"update": under.update(t, staleState),
		"delete": under.delete(staleState),
	} {
		if !diagnostics.HasError() || !strings.Contains(diagnosticText(diagnostics), "not a rule of") {
			t.Errorf("%s: want a refusal naming the organisation, got %v", operation, diagnostics)
		}
	}

	for _, request := range fake.Requests()[requestsBeforeTheWrites:] {
		if request.Method != http.MethodGet {
			t.Errorf("%s %s reached Spike for a rule another organisation owns", request.Method, request.Path)
		}
	}
	stored, _ := fake.rule(ruleID)
	if stored.Org != foreignOrgID || *stored.Name != "Everything to p2" || !stored.Enabled || stored.Archived {
		t.Errorf("another organisation's rule was changed: %+v", stored)
	}
}

// A rule archived after the refresh: Delete has nothing left to do and sends
// no archive, and Update stops with an explanation instead of writing to an
// archived rule (the /update route updates archived rules too).
func TestAlertRoutingRuleArchivedAfterTheRefreshIsNotWrittenTo(t *testing.T) {
	fake := newFakeSpike(t)
	ruleID := storeOwnedRule(fake)
	under := newRuleUnderTest(t, fake)
	staleState := under.readState(t, ruleID)

	fake.changeRule(ruleID, func(stored *fakeRule) { stored.Archived = true })
	requestsBeforeTheWrites := len(fake.Requests())

	if diagnostics := under.delete(staleState); diagnostics.HasError() {
		t.Errorf("delete of an already archived rule: want success, got %v", diagnostics)
	}
	if diagnostics := under.update(t, staleState); !strings.Contains(diagnosticText(diagnostics), "no longer exists") {
		t.Errorf("update of an archived rule: want 'no longer exists', got %v", diagnostics)
	}
	for _, request := range fake.Requests()[requestsBeforeTheWrites:] {
		if request.Method != http.MethodGet {
			t.Errorf("%s %s was sent for a rule that was already archived", request.Method, request.Path)
		}
	}
}

func diagnosticText(diagnostics diag.Diagnostics) string {
	var text strings.Builder
	for _, diagnostic := range diagnostics {
		text.WriteString(diagnostic.Summary() + ": " + diagnostic.Detail() + "\n")
	}
	return text.String()
}

func failOnDiagnostics(t *testing.T, step string, diagnostics diag.Diagnostics) {
	t.Helper()
	if diagnostics.HasError() {
		t.Fatalf("%s: %v", step, diagnostics)
	}
}
