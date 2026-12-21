package alertroutingrule

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/client"
	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// The order a team's alert routing rules run in is one setting of the team,
// not of any rule: Spike sets it in one request that lists every rule of the
// team. So it is its own resource, with one instance per team.
//
// Spike refuses an order that leaves a rule of the team out. A rule removed
// from the configuration with its place in the order is usually archived
// before the order is written. When it is still there (a rule replaced with
// create_before_destroy, whose old copy is archived after the order is
// written), the provider places it last, because the last apply wrote it
// into the order. Any other rule the configuration leaves out was created
// outside Terraform, and the apply stops so that it is placed on purpose.

// NewOrderResource is the spike_alert_routing_rule_order constructor.
func NewOrderResource() resource.Resource { return &ruleOrderResource{} }

type ruleOrderResource struct {
	provider *providerdata.Data
	api      rulesAPI
}

var (
	_ resource.ResourceWithConfigure   = &ruleOrderResource{}
	_ resource.ResourceWithImportState = &ruleOrderResource{}
	_ resource.ResourceWithModifyPlan  = &ruleOrderResource{}
)

// writtenRuleIDsPrivateKey is the private-state key that holds the rule ids
// the last apply wrote, in order.
const writtenRuleIDsPrivateKey = "written_rule_ids"

type ruleOrderModel struct {
	ID      types.String `tfsdk:"id"`
	TeamID  types.String `tfsdk:"team_id"`
	RuleIDs types.List   `tfsdk:"rule_ids"`
}

func (r *ruleOrderResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_alert_routing_rule_order"
}

func (r *ruleOrderResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The order a team's alert routing rules run in. Spike walks a team's rules in this " +
			"order for each incident, so a rule sees what the rules before it changed.\n\n" +
			"`rule_ids` must list every alert routing rule of the team, including any made in the dashboard: " +
			"Spike orders all of them at once. A rule added outside Terraform shows as a change to `rule_ids` " +
			"in the next plan, and the apply stops until the rule is listed or archived. A rule removed from " +
			"the configuration together with its id here is archived before the order is written, or placed " +
			"last until it is archived.\n\n" +
			"Rules of other teams that route incidents into this team run after its own rules, and have no " +
			"place in this list.\n\n" +
			"Destroying this resource only stops Terraform managing the order: the rules keep running in the " +
			"order they have.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "The team's id: a team has one order.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"team_id": schema.StringAttribute{
				MarkdownDescription: "Id of the team whose rules are ordered. Defaults to the provider's `team_id`.",
				Optional:            true,
				Computed:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					stringplanmodifier.RequiresReplace(),
				},
				Validators: []validator.String{validators.ObjectID()},
			},
			"rule_ids": schema.ListAttribute{
				MarkdownDescription: "Ids of every alert routing rule of the team, in the order they run: the " +
					"first runs first. Usually `spike_alert_routing_rule.<name>.id`.",
				ElementType: types.StringType,
				Required:    true,
				Validators: []validator.List{
					listvalidator.SizeAtLeast(1),
					listvalidator.UniqueValues(),
					listvalidator.ValueStringsAre(validators.ObjectID()),
				},
			},
		},
	}
}

func (r *ruleOrderResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.provider = providerdata.From(req.ProviderData, &resp.Diagnostics)
	if r.provider != nil {
		r.api = rulesAPI{client: r.provider.Client}
	}
}

func (r *ruleOrderResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	r.provider.PlanTeamID(ctx, req, resp)
}

func (r *ruleOrderResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan ruleOrderModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	r.writeOrder(ctx, plan, nil, &resp.State, resp.Private, &resp.Diagnostics)
}

func (r *ruleOrderResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan ruleOrderModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	written, diagnostics := readWrittenRuleIDs(ctx, req.Private)
	resp.Diagnostics.Append(diagnostics...)
	if resp.Diagnostics.HasError() {
		return
	}
	r.writeOrder(ctx, plan, written, &resp.State, resp.Private, &resp.Diagnostics)
}

// stateSetter is the part of tfsdk.State writeOrder uses.
type stateSetter interface {
	Set(ctx context.Context, value any) diag.Diagnostics
}

// writeOrder sets the team's run order to the planned rule ids, and records
// them as the state and as the ids this apply wrote.
func (r *ruleOrderResource) writeOrder(ctx context.Context, plan ruleOrderModel, previouslyWritten []string, state stateSetter, private privateState, diagnostics *diag.Diagnostics) {
	teamID := plan.TeamID.ValueString()
	var configured []string
	diagnostics.Append(plan.RuleIDs.ElementsAs(ctx, &configured, false)...)
	if diagnostics.HasError() {
		return
	}

	listed, err := r.api.listRulesInRunOrder(ctx, teamID)
	if err != nil {
		providerdata.ReportError(diagnostics, "Could not read the order of the team's alert routing rules", err)
		return
	}
	own, routedIn := ownRuleIDsOf(listed, teamID), routedInRuleIDsOf(listed, teamID)

	for index, ruleID := range configured {
		if slices.Contains(own, ruleID) {
			continue
		}
		reason := fmt.Sprintf("Rule %s is not a live alert routing rule of team %s: it does not exist, was "+
			"archived, or belongs to another team.", ruleID, teamID)
		if slices.Contains(routedIn, ruleID) {
			reason = fmt.Sprintf("Rule %s belongs to another team and routes incidents into team %s. It runs "+
				"after the team's own rules, in its own team's order.", ruleID, teamID)
		}
		diagnostics.AddAttributeError(path.Root("rule_ids").AtListIndex(index), "Not a rule of this team",
			reason+" List only the team's own rules.")
	}

	order := slices.Clone(configured)
	var createdOutsideTerraform []string
	for _, ruleID := range own {
		switch {
		case slices.Contains(configured, ruleID):
		case slices.Contains(previouslyWritten, ruleID):
			// Removed from the configuration, and archived later in this
			// apply.
			order = append(order, ruleID)
		default:
			createdOutsideTerraform = append(createdOutsideTerraform, ruleID)
		}
	}
	if len(createdOutsideTerraform) > 0 {
		diagnostics.AddAttributeError(path.Root("rule_ids"), "The order leaves out rules of the team",
			fmt.Sprintf("Team %s has alert routing rules that rule_ids does not list: %s. They were created "+
				"outside Terraform, or by a spike_alert_routing_rule that this order does not name. Spike orders "+
				"every rule of a team at once, so add each one to rule_ids where it should run, or archive it.",
				teamID, strings.Join(createdOutsideTerraform, ", ")))
	}
	if diagnostics.HasError() {
		return
	}

	if err := r.api.setRunOrder(ctx, teamID, order); err != nil {
		reportOrderFailure(diagnostics, teamID, err)
		return
	}
	diagnostics.Append(writeWrittenRuleIDs(ctx, private, configured)...)
	diagnostics.Append(state.Set(ctx, ruleOrderModel{
		ID: types.StringValue(teamID), TeamID: types.StringValue(teamID), RuleIDs: plan.RuleIDs,
	})...)
}

// Read reads the run order of the team's own rules. A rule added or archived
// outside Terraform shows as a change to rule_ids.
func (r *ruleOrderResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state ruleOrderModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	teamID := state.TeamID.ValueString()
	if !r.provider.Directory.HasTeam(teamID) {
		// The team is gone, and its order with it.
		resp.State.RemoveResource(ctx)
		return
	}

	listed, err := r.api.listRulesInRunOrder(ctx, teamID)
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not read the order of the team's alert routing rules", err)
		return
	}
	ruleIDs, diagnostics := types.ListValueFrom(ctx, types.StringType, ownRuleIDsOf(listed, teamID))
	resp.Diagnostics.Append(diagnostics...)
	if resp.Diagnostics.HasError() {
		return
	}
	state.ID = types.StringValue(teamID)
	state.RuleIDs = ruleIDs
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

// Delete stops managing the order. Spike keeps it: there is no order to
// remove, and a team's rules always run in some order.
func (r *ruleOrderResource) Delete(context.Context, resource.DeleteRequest, *resource.DeleteResponse) {
}

// ImportState takes the team's id.
func (r *ruleOrderResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !validators.IsObjectID(req.ID) {
		resp.Diagnostics.AddError("Invalid import id",
			fmt.Sprintf("%q is not a team id. Import a team's rule order by the team's id: 24 lowercase "+
				"hexadecimal characters.", req.ID))
		return
	}
	if err := r.provider.Directory.RequireTeam(req.ID); err != nil {
		resp.Diagnostics.AddError("Unknown team", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("team_id"), req.ID)...)
}

// ownRuleIDsOf are the ids of the team's own rules, in the order listed.
func ownRuleIDsOf(listed []listedRule, teamID string) []string {
	ids := []string{}
	for _, entry := range listed {
		if slices.Contains(referenceIDs(entry.Teams), teamID) {
			ids = append(ids, strings.ToLower(entry.ID))
		}
	}
	return ids
}

// routedInRuleIDsOf are the ids of the other teams' rules that route
// incidents into the team.
func routedInRuleIDsOf(listed []listedRule, teamID string) []string {
	var ids []string
	for _, entry := range listed {
		if !slices.Contains(referenceIDs(entry.Teams), teamID) {
			ids = append(ids, strings.ToLower(entry.ID))
		}
	}
	return ids
}

// reportOrderFailure explains a refused order.
func reportOrderFailure(diagnostics *diag.Diagnostics, teamID string, err error) {
	apiError, isAPIError := client.AsAPIError(err)
	if !isAPIError || apiError.StatusCode != 400 {
		providerdata.ReportError(diagnostics, "Could not set the order of the team's alert routing rules", err)
		return
	}
	advice := "Run terraform apply again: the team's rules may have changed while the order was written."
	if strings.Contains(apiError.Message, "more than one team") {
		advice = "A rule of team " + teamID + " also belongs to another team, and Spike orders only rules that " +
			"belong to one team. Remove the other team from that rule in the Spike dashboard."
	}
	diagnostics.AddAttributeError(path.Root("rule_ids"), "Spike refused the order of the team's alert routing rules",
		apiError.Message+"\n\n"+advice)
}

func readWrittenRuleIDs(ctx context.Context, private privateState) ([]string, diag.Diagnostics) {
	encoded, diagnostics := private.GetKey(ctx, writtenRuleIDsPrivateKey)
	var written []string
	if diagnostics.HasError() || len(encoded) == 0 {
		return nil, diagnostics
	}
	// An unreadable record only means a removed rule is reported rather
	// than placed last; it must never fail an apply on its own.
	if err := json.Unmarshal(encoded, &written); err != nil {
		return nil, diagnostics
	}
	return written, diagnostics
}

func writeWrittenRuleIDs(ctx context.Context, private privateState, ruleIDs []string) diag.Diagnostics {
	encoded, err := json.Marshal(ruleIDs)
	if err != nil {
		var diagnostics diag.Diagnostics
		diagnostics.AddError("Could not record the rule order", err.Error())
		return diagnostics
	}
	return private.SetKey(ctx, writtenRuleIDsPrivateKey, encoded)
}

// privateState is the part of the framework's private-state API this
// package uses; the request and response types of every CRUD method provide
// it.
type privateState interface {
	GetKey(ctx context.Context, key string) ([]byte, diag.Diagnostics)
	SetKey(ctx context.Context, key string, value []byte) diag.Diagnostics
}
