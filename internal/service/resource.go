// Package service provides the spike_service resource and data source.
//
// A Spike service is a part of the customer's system that incidents are
// attributed to. It carries no routing of its own: each integration names a
// service and an escalation policy, so that wiring belongs to spike_integration.
//
// A service has two ids, and the API uses them unevenly, which shapes most of
// this package:
//
//   - _id, the global id. Reads accept it from any team, so it is the
//     Terraform id.
//   - counterId, a small number that is unique per team only on a best-effort
//     basis. Update and archive accept nothing else.
//
// Creates are therefore serialised per team and checked afterwards, and every
// write addressed by counterId is preceded by guards that prove it will reach
// the tracked service (guardCounterRoute).
package service

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
)

// NewResource is the spike_service resource constructor.
func NewResource() resource.Resource { return &serviceResource{} }

type serviceResource struct {
	provider *providerdata.Data
	api      servicesAPI
}

var (
	_ resource.ResourceWithConfigure   = &serviceResource{}
	_ resource.ResourceWithImportState = &serviceResource{}
	_ resource.ResourceWithModifyPlan  = &serviceResource{}
)

// sharedCounterAdvice follows the error raised when a new service turns out to
// share its counter_id with an older one.
const sharedCounterAdvice = "\n\nThe new service is recorded in Terraform state and marked tainted, so it is " +
	"not lost. While the counter_id is shared, neither Terraform nor the Spike dashboard can reliably update or " +
	"archive it, because both address services by counter_id. Ask Spike support to archive the new service, " +
	"then run terraform apply again to create a replacement."

func (r *serviceResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_service"
}

func (r *serviceResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = resourceSchema()
}

func (r *serviceResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.provider = providerdata.From(req.ProviderData, &resp.Diagnostics)
	if r.provider != nil {
		r.api = servicesAPI{client: r.provider.Client}
	}
}

// ModifyPlan fills in and validates team_id; the defaulting rule lives in
// providerdata.PlanTeamID.
func (r *serviceResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	r.provider.PlanTeamID(ctx, req, resp)
}

func (r *serviceResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan serviceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	teamID := plan.TeamID.ValueString()
	if err := r.provider.Directory.RequireTeam(teamID); err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("team_id"), "Unknown team", err.Error())
		return
	}

	// Spike does not assign counter_ids atomically, so two creates in one team
	// at the same time can get the same counter_id. Terraform creates up to ten
	// resources at once; holding a per-team lock across the create and its check
	// stops this provider from racing itself.
	unlock := r.provider.Lock("service-create:" + teamID)
	defer unlock()

	created, err := r.api.create(ctx, teamID, requestBody(plan))
	if err != nil {
		r.reportCreateFailure(ctx, &resp.Diagnostics, teamID, plan.Name.ValueString(), err)
		return
	}

	// Spike has saved the service. Record it before checking anything else, so
	// that a failure below leaves a tainted resource in state rather than a
	// service Terraform has lost track of.
	recorded := plan
	recorded.ID = types.StringValue(created.ID)
	recorded.CounterID = types.Int64Value(created.CounterID)
	recorded.CreatedAt = types.StringValue(created.CreatedAt)
	resp.Diagnostics.Append(resp.State.Set(ctx, recorded)...)
	if resp.Diagnostics.HasError() {
		return
	}

	resolved, err := r.api.readByCounter(ctx, teamID, created.CounterID)
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Created the service, but could not read it back", err)
		return
	}
	if err := verifyCounterReachesService(recorded, resolved); err != nil {
		resp.Diagnostics.AddError("The new service shares its counter_id with another service",
			err.Error()+sharedCounterAdvice)
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, serviceState(r.provider, resolved, teamID))...)
}

func (r *serviceResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state serviceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	service, found, err := r.readTracked(ctx, state)
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not read the service", err)
		return
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, serviceState(r.provider, service, state.TeamID.ValueString()))...)
}

func (r *serviceResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state serviceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// team_id requires replacement, so the service stays in the team it is
	// tracked in and addressed by.
	teamID := state.TeamID.ValueString()
	counterID := state.CounterID.ValueInt64()

	gone, err := r.guardCounterRoute(ctx, state)
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not update the service", err)
		return
	}
	if gone {
		addArchivedSinceRefreshError(&resp.Diagnostics, state)
		return
	}

	err = r.api.update(ctx, teamID, counterID, requestBody(plan))
	if isServiceNotFound(err) {
		addArchivedSinceRefreshError(&resp.Diagnostics, state)
		return
	}
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not update the service", err)
		return
	}

	refreshed, found, err := r.readTracked(ctx, state)
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Updated the service, but could not read it back", err)
		return
	}
	if !found {
		addArchivedSinceRefreshError(&resp.Diagnostics, state)
		return
	}

	updated := serviceState(r.provider, refreshed, teamID)
	// created_at never changes, so keep the recorded value. A service saved
	// before Spike stored timestamps has none, and the read then reports the
	// current time on every read, so keeping the first value avoids perpetual
	// drift.
	updated.CreatedAt = state.CreatedAt
	resp.Diagnostics.Append(resp.State.Set(ctx, updated)...)
}

func (r *serviceResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state serviceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	gone, err := r.guardCounterRoute(ctx, state)
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not archive the service", err)
		return
	}
	if gone {
		return // already archived or deleted outside Terraform
	}

	err = r.api.archive(ctx, state.TeamID.ValueString(), state.CounterID.ValueInt64())
	if err != nil && !isServiceNotFound(err) {
		providerdata.ReportError(&resp.Diagnostics, "Could not archive the service", err)
	}
}

// ImportState accepts "<service id>" or "<team_id>/<counter_id>". Read fills in
// everything else.
//
// A counter_id is looked up in the team's list of live services rather than
// through the counterId read, which returns whichever matching service Spike
// resolves the counterId to, archived or not. Spike does not keep counterIds
// unique, so a counter_id two live services share is refused instead of
// importing an arbitrary one of them.
func (r *serviceResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	target, err := parseImportID(req.ID)
	if err != nil {
		resp.Diagnostics.AddError("Invalid import id", err.Error())
		return
	}

	if target.ServiceID != "" {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), target.ServiceID)...)
		return
	}

	if err := r.provider.Directory.RequireTeam(target.TeamID); err != nil {
		resp.Diagnostics.AddError("Unknown team", err.Error())
		return
	}
	teamServices, err := r.api.listTeam(ctx, target.TeamID)
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not look up the service", err)
		return
	}

	numbered := servicesNumbered(teamServices, target.CounterID)
	switch len(numbered) {
	case 0:
		resp.Diagnostics.AddError("Service not found",
			fmt.Sprintf("Team %s has no service with counter_id %d that is not archived.",
				describeTeam(r.provider, target.TeamID), target.CounterID))
	case 1:
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), numbered[0].ID)...)
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("team_id"), target.TeamID)...)
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("counter_id"), numbered[0].CounterID)...)
	default:
		resp.Diagnostics.AddError("Several services share this counter_id",
			fmt.Sprintf("%d services in team %s have counter_id %d: %s. Spike does not keep counter_ids unique, "+
				"so import the one you mean by its id instead.",
				len(numbered), describeTeam(r.provider, target.TeamID), target.CounterID, describeServices(numbered)))
	}
}

// readTracked reads the tracked service by its _id. found is false when Spike
// says the service does not exist, or when it is archived: Spike's soft
// delete, which Terraform treats exactly like a deletion. The x-team-id sent is
// one that still exists (teamForReadByID), because the read needs a team that
// currently exists even though it does not use the team to find the service.
func (r *serviceResource) readTracked(ctx context.Context, tracked serviceModel) (service serviceRecord, found bool, err error) {
	lookupTeamID, err := teamForReadByID(r.provider, tracked.TeamID.ValueString())
	if err != nil {
		return serviceRecord{}, false, err
	}

	service, err = r.api.read(ctx, tracked.ID.ValueString(), lookupTeamID)
	if isServiceNotFound(err) {
		return serviceRecord{}, false, nil
	}
	if err != nil {
		return serviceRecord{}, false, err
	}
	if service.Archived {
		return serviceRecord{}, false, nil
	}
	return service, true, nil
}

// guardCounterRoute proves that an update or archive addressed by counter_id
// will reach the tracked service and no other. It returns gone when the
// service no longer exists or is archived, and an error when the write must
// not be sent:
//
//  1. Read by _id (from any team) and require the service to still be in the
//     tracked team with the tracked counter_id. A service moved to another
//     team, or detached from a deleted one, would otherwise be reported as gone
//     by the team-scoped routes while it is still live.
//  2. Read by counter_id in the tracked team and require it to lead to this
//     service. Two services can share a counter_id, and update and archive act
//     on whichever Spike resolves it to, just as this read does.
func (r *serviceResource) guardCounterRoute(ctx context.Context, tracked serviceModel) (gone bool, err error) {
	current, found, err := r.readTracked(ctx, tracked)
	if err != nil {
		return false, err
	}
	if !found {
		return true, nil
	}
	if err := verifyTeamAndCounter(tracked, current, r.provider.Directory); err != nil {
		return false, err
	}

	resolved, err := r.api.readByCounter(ctx, tracked.TeamID.ValueString(), tracked.CounterID.ValueInt64())
	if err != nil {
		return false, err
	}
	if err := verifyCounterReachesService(tracked, resolved); err != nil {
		return false, err
	}
	return false, nil
}

// reportCreateFailure explains a failed create. When the failure could have
// come after Spike saved the service, it looks for services with the same name
// in the team, so the person can import the right one instead of creating a
// duplicate. Creates are never retried (create is not idempotent).
func (r *serviceResource) reportCreateFailure(ctx context.Context, diagnostics *diag.Diagnostics, teamID, name string, err error) {
	outcome := classifyCreateFailure(err)
	if outcome == createNotSaved {
		providerdata.ReportError(diagnostics, "Could not create the service", err)
		return
	}

	candidates, searchErr := r.api.search(ctx, teamID, name)
	advice := createFailureAdvice(outcome, describeTeam(r.provider, teamID), name,
		servicesNamed(candidates, name), searchErr != nil)
	providerdata.ReportError(diagnostics, "Could not create the service", fmt.Errorf("%w\n\n%s", err, advice))
}

// serviceState maps a service read from Spike to Terraform values, tracking
// it in the team trackedTeamID picks: the state's team while the service is
// still in it, otherwise one of the organisation's teams it is in. The
// resource and the data source both go through here.
func serviceState(provider *providerdata.Data, service serviceRecord, stateTeamID string) serviceModel {
	teamID := trackedTeamID(service.TeamIDs, stateTeamID, provider.DefaultTeamID, provider.Directory)
	return flattenService(service, teamID)
}

// describeTeam names a team as "Name (id)" for diagnostics.
func describeTeam(provider *providerdata.Data, teamID string) string {
	if team, found := provider.Directory.Team(teamID); found {
		return fmt.Sprintf("%s (%s)", team.Name, team.ID)
	}
	return teamID
}

// addArchivedSinceRefreshError is raised when an update finds the service
// gone. Update cannot drop a resource from state, so the next refresh does it.
func addArchivedSinceRefreshError(diagnostics *diag.Diagnostics, tracked serviceModel) {
	diagnostics.AddError("Service no longer exists",
		fmt.Sprintf("Service %s was archived or deleted outside Terraform after the last refresh. Run "+
			"terraform apply again: the refresh will notice, and the plan will create the service anew.",
			tracked.ID.ValueString()))
}
