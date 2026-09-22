// Package providerdata is what the configured provider hands to every resource
// and data source: the API client, the organisation directory, and the rules
// for choosing which team a resource belongs to.
package providerdata

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/client"
	"github.com/spikehq/terraform-provider-spike/internal/directory"
)

// Data is shared, read-only configuration for one provider instance.
type Data struct {
	Client    *client.Client
	Directory *directory.Directory
	// DefaultTeamID is the team resources belong to when their configuration
	// does not name one. Empty when the org has several teams and none was
	// configured; resources then require an explicit team_id.
	DefaultTeamID string
	// HooksURL is the root of Spike's event-ingestion service, used to build
	// an integration's webhook URL: <HooksURL>/<token>/push-events.
	HooksURL string

	locks sync.Map
}

// Lock serialises work that the API cannot do safely in parallel (Terraform
// applies up to ten resources at once). It returns the unlock function.
func (d *Data) Lock(key string) func() {
	value, _ := d.locks.LoadOrStore(key, &sync.Mutex{})
	mutex := value.(*sync.Mutex)
	mutex.Lock()
	return mutex.Unlock
}

// From converts the ProviderData a resource or data source receives in
// Configure. It returns nil without a diagnostic when the provider has not been
// configured yet, which the framework does during validation.
func From(providerData any, diagnostics *diag.Diagnostics) *Data {
	if providerData == nil {
		return nil
	}
	data, ok := providerData.(*Data)
	if !ok {
		diagnostics.AddError("Unexpected provider data",
			fmt.Sprintf("Expected *providerdata.Data, got %T. This is a bug in the Spike provider.", providerData))
		return nil
	}
	return data
}

// ResolveTeamID picks the team a resource acts for: its own team_id when set,
// else the provider default. The result is checked against the directory so a
// foreign or deleted team fails at plan time with the list of valid teams.
func (d *Data) ResolveTeamID(configured types.String, attribute path.Path, diagnostics *diag.Diagnostics) string {
	if configured.IsUnknown() {
		return ""
	}

	teamID := configured.ValueString()
	if configured.IsNull() {
		teamID = d.DefaultTeamID
	}
	if teamID == "" {
		diagnostics.AddAttributeError(attribute, "Team required",
			"This organisation has several teams and the provider has no team_id, so this resource must name "+
				"its team. Set team_id here, or team_id in the provider block (or SPIKE_TEAM_ID). "+
				"Teams: "+d.Directory.DescribeTeams())
		return ""
	}
	if err := d.Directory.RequireTeam(teamID); err != nil {
		diagnostics.AddAttributeError(attribute, "Unknown team", err.Error())
		return ""
	}
	return teamID
}

// PlanTeamID fills in and validates a resource's top-level team_id while
// Terraform plans it. Every resource with a team_id calls it from ModifyPlan,
// so the defaulting rule lives in exactly one place:
//
//   - a new resource with no team_id gets the provider's default team;
//   - an existing resource with no team_id keeps the team it was created in
//     (changing the provider default never moves or replaces anything);
//   - an explicit team_id must belong to the organisation.
//
// The attribute must be Optional+Computed with UseStateForUnknown.
func (d *Data) PlanTeamID(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if d == nil || req.Plan.Raw.IsNull() {
		return // provider not configured yet (validation), or the resource is being destroyed
	}

	attribute := path.Root("team_id")
	var configured types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, attribute, &configured)...)
	if resp.Diagnostics.HasError() || configured.IsUnknown() {
		return
	}

	if configured.IsNull() && !req.State.Raw.IsNull() {
		var current types.String
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, attribute, &current)...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, attribute, current)...)
		return
	}

	teamID := d.ResolveTeamID(configured, attribute, &resp.Diagnostics)
	if teamID == "" {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, attribute, types.StringValue(teamID))...)
}

// ReportError adds an API failure to diagnostics with guidance for the
// statuses that have one meaning for every Spike route.
func ReportError(diagnostics *diag.Diagnostics, summary string, err error) {
	detail := err.Error()

	if apiError, ok := client.AsAPIError(err); ok {
		switch {
		case apiError.RouteMissing:
			detail += "\n\nThe Spike API does not recognise this route. Your Spike deployment may be older than " +
				"this provider expects; please report this to Spike support."
		case apiError.StatusCode == 401:
			detail += "\n\nSpike rejected the API key, or this route cannot be used with an API key. " +
				"Check the key in Spike → Settings → API."
		case apiError.StatusCode == 403:
			detail += "\n\nThe API key is not allowed to do this. The feature may need a higher Spike plan, " +
				"or the route may require a signed-in user."
		}
	}

	diagnostics.AddError(summary, detail)
}

// UnknownAttributeError is used when a value must be known before the provider
// can act, e.g. a team_id that depends on a resource not yet created.
func UnknownAttributeError(diagnostics *diag.Diagnostics, attribute path.Path, name string) {
	diagnostics.AddAttributeError(attribute, "Value not yet known",
		fmt.Sprintf("%s must be known when this resource is planned. Use a literal value or a data source.",
			strings.TrimSpace(name)))
}
