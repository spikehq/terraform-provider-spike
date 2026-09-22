package providerdata_test

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	resourcetest "github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/provider"
	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// teamScopedProbe is the smallest resource with a team_id. It keeps whatever
// Terraform plans and calls nothing but PlanTeamID, so these tests exercise
// the team defaulting rule itself rather than any real resource's API.
type teamScopedProbe struct {
	provider *providerdata.Data
}

type teamScopedProbeModel struct {
	ID     types.String `tfsdk:"id"`
	Name   types.String `tfsdk:"name"`
	TeamID types.String `tfsdk:"team_id"`
}

func newTeamScopedProbe() resource.Resource { return &teamScopedProbe{} }

var (
	_ resource.ResourceWithConfigure  = &teamScopedProbe{}
	_ resource.ResourceWithModifyPlan = &teamScopedProbe{}
)

func (probe *teamScopedProbe) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_team_scoped_probe"
}

// Schema declares team_id exactly as PlanTeamID requires of every resource:
// Optional+Computed with UseStateForUnknown.
func (probe *teamScopedProbe) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{Required: true},
			"team_id": schema.StringAttribute{
				Optional:      true,
				Computed:      true,
				Validators:    []validator.String{validators.ObjectID()},
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

func (probe *teamScopedProbe) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	probe.provider = providerdata.From(req.ProviderData, &resp.Diagnostics)
}

func (probe *teamScopedProbe) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	probe.provider.PlanTeamID(ctx, req, resp)
}

func (probe *teamScopedProbe) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var planned teamScopedProbeModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &planned)...)
	planned.ID = types.StringValue("probe-" + planned.Name.ValueString())
	resp.Diagnostics.Append(resp.State.Set(ctx, planned)...)
}

func (probe *teamScopedProbe) Read(context.Context, resource.ReadRequest, *resource.ReadResponse) {}

func (probe *teamScopedProbe) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var planned teamScopedProbeModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &planned)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, planned)...)
}

func (probe *teamScopedProbe) Delete(context.Context, resource.DeleteRequest, *resource.DeleteResponse) {
}

var probeCatalog = provider.Catalog{Resources: []func() resource.Resource{newTeamScopedProbe}}

const probeAddress = "spike_team_scoped_probe.example"

// providerBlockWithDefaultTeam configures the provider against server with
// defaultTeamID as its team_id.
func providerBlockWithDefaultTeam(server *spiketest.Server, defaultTeamID string) string {
	return fmt.Sprintf(`
provider "spike" {
  api_key  = %q
  base_url = %q
  team_id  = %q
}
`, spiketest.APIKey, server.URL, defaultTeamID)
}

func probeConfig(name, teamIDLine string) string {
	return fmt.Sprintf(`
resource "spike_team_scoped_probe" "example" {
  name = %q
  %s
}
`, name, teamIDLine)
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

func expectTeam(teamID string) statecheck.StateCheck {
	return statecheck.ExpectKnownValue(probeAddress, tfjsonpath.New("team_id"), knownvalue.StringExact(teamID))
}

func TestPlanTeamIDGivesANewResourceTheProviderDefault(t *testing.T) {
	server := spiketest.New(t)
	config := acctest.FakeProviderBlock(server) + probeConfig("checkout", "")

	resourcetest.UnitTest(t, resourcetest.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(probeCatalog),
		Steps: []resourcetest.TestStep{
			{
				Config: config,
				ConfigPlanChecks: resourcetest.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(probeAddress, plancheck.ResourceActionCreate),
					// Known at plan time, so the plan shows the team it will use.
					plancheck.ExpectKnownValue(probeAddress, tfjsonpath.New("team_id"),
						knownvalue.StringExact(spiketest.PlatformTeamID)),
				}},
				ConfigStateChecks: []statecheck.StateCheck{expectTeam(spiketest.PlatformTeamID)},
			},
			{
				Config: config,
				ConfigPlanChecks: resourcetest.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectEmptyPlan(),
				}},
			},
		},
	})
}

func TestPlanTeamIDRefusesATeamOfAnotherOrganisation(t *testing.T) {
	server := spiketest.New(t)

	resourcetest.UnitTest(t, resourcetest.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(probeCatalog),
		Steps: []resourcetest.TestStep{{
			Config: acctest.FakeProviderBlock(server) +
				probeConfig("checkout", fmt.Sprintf("team_id = %q", spiketest.ForeignTeamID)),
			ExpectError: errorMentioning("Error running pre-apply plan", "Unknown team", `is not a team of the "Acme" organisation`,
				"Payments ("+spiketest.PaymentsTeamID+"), Platform ("+spiketest.PlatformTeamID+")"),
		}},
	})
}

func TestPlanTeamIDKeepsTheTeamOfAnExistingResource(t *testing.T) {
	server := spiketest.New(t)
	providerBlock := acctest.FakeProviderBlock(server)

	resourcetest.UnitTest(t, resourcetest.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(probeCatalog),
		Steps: []resourcetest.TestStep{
			{
				Config:            providerBlock + probeConfig("checkout", fmt.Sprintf("team_id = %q", spiketest.PaymentsTeamID)),
				ConfigStateChecks: []statecheck.StateCheck{expectTeam(spiketest.PaymentsTeamID)},
			},
			{
				// Removing team_id from the configuration does not move the
				// resource to the provider's default team.
				Config: providerBlock + probeConfig("checkout", ""),
				ConfigPlanChecks: resourcetest.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectEmptyPlan(),
				}},
				ConfigStateChecks: []statecheck.StateCheck{expectTeam(spiketest.PaymentsTeamID)},
			},
			{
				// Nor does changing something else at the same time, when the
				// framework would otherwise mark every computed value unknown.
				Config: providerBlock + probeConfig("checkout-v2", ""),
				ConfigPlanChecks: resourcetest.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(probeAddress, plancheck.ResourceActionUpdate),
					plancheck.ExpectKnownValue(probeAddress, tfjsonpath.New("team_id"),
						knownvalue.StringExact(spiketest.PaymentsTeamID)),
				}},
				ConfigStateChecks: []statecheck.StateCheck{expectTeam(spiketest.PaymentsTeamID)},
			},
		},
	})
}

func TestPlanTeamIDIgnoresALaterChangeOfTheProviderDefault(t *testing.T) {
	server := spiketest.New(t)

	resourcetest.UnitTest(t, resourcetest.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(probeCatalog),
		Steps: []resourcetest.TestStep{
			{
				Config:            providerBlockWithDefaultTeam(server, spiketest.PlatformTeamID) + probeConfig("checkout", ""),
				ConfigStateChecks: []statecheck.StateCheck{expectTeam(spiketest.PlatformTeamID)},
			},
			{
				Config: providerBlockWithDefaultTeam(server, spiketest.PaymentsTeamID) + probeConfig("checkout", ""),
				ConfigPlanChecks: resourcetest.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectEmptyPlan(),
				}},
				ConfigStateChecks: []statecheck.StateCheck{expectTeam(spiketest.PlatformTeamID)},
			},
		},
	})
}

// A team_id that comes from another resource is unknown while planning, so it
// can only be checked when Terraform plans again during apply. It must still
// be checked then.
func TestPlanTeamIDChecksATeamOnlyKnownAtApply(t *testing.T) {
	server := spiketest.New(t)

	resourcetest.UnitTest(t, resourcetest.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(probeCatalog),
		Steps: []resourcetest.TestStep{{
			Config: acctest.FakeProviderBlock(server) + fmt.Sprintf(`
resource "terraform_data" "team" {
  input = %q
}
`, spiketest.ForeignTeamID) + probeConfig("checkout", "team_id = terraform_data.team.output"),
			ExpectError: errorMentioning("Error running apply", "Unknown team"),
		}},
	})
}
