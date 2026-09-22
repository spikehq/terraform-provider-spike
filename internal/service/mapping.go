package service

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/directory"
	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// organisationTeams is what the mapping asks the directory: which teams
// belong to the API key's organisation. The directory answers from memory
// (it is loaded once, at Configure), so these functions stay free of I/O.
type organisationTeams interface {
	HasTeam(teamID string) bool
	Organization() directory.Organization
}

// requestBody turns a plan into the body of a create or an update. A null
// description is sent as "" because the update erases the description when desc
// is left out, and "" is what the provider reads back as "no description".
func requestBody(plan serviceModel) serviceWriteBody {
	description := ""
	if !plan.Description.IsNull() {
		description = plan.Description.ValueString()
	}
	return serviceWriteBody{
		Name:        plan.Name.ValueString(),
		Description: description,
	}
}

// flattenService maps a service document to Terraform values, tracking it in
// teamID, which trackedTeamID chooses. An empty teamID is a null team_id.
func flattenService(service serviceRecord, teamID string) serviceModel {
	model := serviceModel{
		ID:          types.StringValue(service.ID),
		CounterID:   types.Int64Value(service.CounterID),
		TeamID:      types.StringNull(),
		Name:        types.StringValue(service.Name),
		Description: descriptionValue(service.Description),
		CreatedAt:   types.StringValue(service.CreatedAt),
	}
	if teamID != "" {
		model.TeamID = types.StringValue(teamID)
	}
	return model
}

// descriptionValue follows the provider-wide description convention: a
// description that is absent (never set), null or "" is no description, and
// is null in Terraform.
func descriptionValue(description *string) types.String {
	if description == nil || *description == "" {
		return types.StringNull()
	}
	return types.StringValue(*description)
}

// trackedTeamID picks the one team Terraform tracks a service in, from the
// teams Spike lists for it. Only the organisation's own teams qualify, because
// every team tracked here is later sent as x-team-id and the provider must send
// only its own teams.
//
//   - The state's team, while the service is still in it.
//   - Otherwise the provider's default team, when the service is in it. This
//     is where a service imported by id lands when it is in several teams.
//   - Otherwise the first of the organisation's teams the service is in: it
//     was moved to another team (which keeps its counterId) or detached from a
//     deleted team. Recording the new team makes a configured team_id plan a
//     replacement, and lets an unset one follow the service.
//   - Otherwise, when none of its teams is the organisation's, the state's
//     team is kept (none, after an import by id). No team the provider may
//     name can address the service, and the write guards refuse to act on it
//     with an explanation (verifyTeamAndCounter). Some services, such as those
//     created by quick setup, have no team at all.
func trackedTeamID(serviceTeamIDs []string, stateTeamID, defaultTeamID string, organisation organisationTeams) string {
	ourTeamIDs := teamsOfOrganisation(serviceTeamIDs, organisation)
	switch {
	case slices.Contains(ourTeamIDs, stateTeamID):
		return stateTeamID
	case slices.Contains(ourTeamIDs, defaultTeamID):
		return defaultTeamID
	case len(ourTeamIDs) > 0:
		return ourTeamIDs[0]
	}
	return stateTeamID
}

// teamsOfOrganisation keeps the teams that belong to the organisation, in
// the order Spike lists them.
func teamsOfOrganisation(teamIDs []string, organisation organisationTeams) []string {
	var ours []string
	for _, teamID := range teamIDs {
		if organisation.HasTeam(teamID) {
			ours = append(ours, teamID)
		}
	}
	return ours
}

// counterIDPattern is the canonical decimal form of a positive integer: the
// only form the three counterId routes all read as the same number (see
// counterRoute).
var counterIDPattern = regexp.MustCompile(`^[1-9][0-9]*$`)

// parseCounterID reads a counter_id typed by a person, e.g. in an import id.
func parseCounterID(text string) (int64, error) {
	if !counterIDPattern.MatchString(text) {
		return 0, fmt.Errorf("%q is not a counter_id: use the service's number from the dashboard URL, "+
			"e.g. 7 (a positive whole number without leading zeros)", text)
	}
	counterID, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not a counter_id: %w", text, err)
	}
	return counterID, nil
}

// importTarget is what an import id names: a service by its id, or a team and
// the service's counter_id within that team.
type importTarget struct {
	ServiceID string
	TeamID    string
	CounterID int64
}

// importIDFormats is shown whenever an import id cannot be understood.
const importIDFormats = "Import a service by its id, e.g. 6a1f0c2b9d8e7f6a5b4c3d2e, or by " +
	"<team_id>/<counter_id>, e.g. 64f1c2a9e4b0a1b2c3d4e5f6/7 (the team's id, not its uid)."

// parseImportID accepts "<service id>" or "<team_id>/<counter_id>".
func parseImportID(importID string) (importTarget, error) {
	if validators.IsObjectID(importID) {
		return importTarget{ServiceID: importID}, nil
	}

	teamID, counterText, hasSeparator := strings.Cut(importID, "/")
	if !hasSeparator {
		return importTarget{}, fmt.Errorf("%q is not a service id. %s", importID, importIDFormats)
	}
	if !validators.IsObjectID(teamID) {
		return importTarget{}, fmt.Errorf("%q is not a team id. %s", teamID, importIDFormats)
	}
	counterID, err := parseCounterID(counterText)
	if err != nil {
		return importTarget{}, fmt.Errorf("%w. %s", err, importIDFormats)
	}
	return importTarget{TeamID: teamID, CounterID: counterID}, nil
}

// servicesNamed keeps the live services whose name is exactly name. The list's
// q parameter is a case-insensitive substring match on name or description, so
// its results need this filter.
func servicesNamed(services []serviceRecord, name string) []serviceRecord {
	var matching []serviceRecord
	for _, service := range services {
		if !service.Archived && service.Name == name {
			matching = append(matching, service)
		}
	}
	return matching
}

// servicesNumbered keeps the live services whose counterId is counterID.
// Spike does not keep counterIds unique within a team, so there can be more
// than one, or an archived one alongside a live one.
func servicesNumbered(services []serviceRecord, counterID int64) []serviceRecord {
	var matching []serviceRecord
	for _, service := range services {
		if !service.Archived && service.CounterID == counterID {
			matching = append(matching, service)
		}
	}
	return matching
}

// servicesNamedIgnoringCase keeps the live services whose name matches name
// apart from letter case. It only feeds "did you mean" hints.
func servicesNamedIgnoringCase(services []serviceRecord, name string) []serviceRecord {
	var matching []serviceRecord
	for _, service := range services {
		if !service.Archived && strings.EqualFold(service.Name, name) {
			matching = append(matching, service)
		}
	}
	return matching
}

// describeServices lists services as `"Name" (id …, counter_id …)` for
// diagnostics.
func describeServices(services []serviceRecord) string {
	described := make([]string, 0, len(services))
	for _, service := range services {
		described = append(described, fmt.Sprintf("%q (id %s, counter_id %d)", service.Name, service.ID, service.CounterID))
	}
	return strings.Join(described, ", ")
}

// verifyTeamAndCounter is the first write guard. Update and archive find the
// service by its counterId within a team, so before either runs, the service as
// read by its _id must still be in the tracked team and still carry the tracked
// counter_id. A service moved to another team keeps its counterId, so the old
// team's counter_id may now name a different service or none.
//
// The tracked team must also be one of the organisation's, because the write
// sends it as x-team-id and the provider must send only its own teams. A team
// can only be tracked while the service is in it, so this guard is also what
// keeps the write path's team ours.
func verifyTeamAndCounter(tracked serviceModel, current serviceRecord, organisation organisationTeams) error {
	serviceID := tracked.ID.ValueString()
	teamID := tracked.TeamID.ValueString()

	ourTeamIDs := teamsOfOrganisation(current.TeamIDs, organisation)
	if len(ourTeamIDs) == 0 {
		return fmt.Errorf("service %s is in no team of the %q organisation (Spike lists its teams as: %s). "+
			"Spike updates and archives a service only through one of its teams, and Terraform never sends "+
			"a team id that is not yours, so it did not send the change. Ask Spike support to move the service "+
			"into one of your teams, which Terraform then follows on the next refresh, or to archive it, and "+
			"then remove it from Terraform state with `terraform state rm`",
			serviceID, organisation.Organization().Name, listOrNone(current.TeamIDs))
	}
	if !slices.Contains(ourTeamIDs, teamID) {
		return fmt.Errorf("service %s is no longer in team %s; it is now in team %s. Run "+
			"`terraform apply -refresh-only` to follow it to its new team, then try again",
			serviceID, teamID, strings.Join(ourTeamIDs, ", "))
	}
	if current.CounterID != tracked.CounterID.ValueInt64() {
		return fmt.Errorf("service %s has counter_id %d in Spike but %d in Terraform state. Run "+
			"`terraform apply -refresh-only`, then try again",
			serviceID, current.CounterID, tracked.CounterID.ValueInt64())
	}
	return nil
}

// verifyCounterReachesService is the second write guard, and the check after
// create. Spike does not guarantee counterIds are unique within a team, so two
// services can share one, and update and archive then act on whichever one
// Spike resolves the counterId to. The counterId read resolves it the same way,
// so it shows which service a write would hit; unless that is the tracked
// service, the write must not happen.
func verifyCounterReachesService(tracked serviceModel, resolved serviceRecord) error {
	if resolved.ID == tracked.ID.ValueString() {
		return nil
	}
	return fmt.Errorf("in team %s, counter_id %d leads to another service, %s, not to service %s. Spike "+
		"can give two services the same counter_id, and it updates and archives services by counter_id "+
		"alone, so acting now would change the other service. Terraform did not send the change",
		tracked.TeamID.ValueString(), tracked.CounterID.ValueInt64(),
		describeServices([]serviceRecord{resolved}), tracked.ID.ValueString())
}

// createFailureAdvice tells the person what a failed create may have left
// behind, and what to do before applying again. team describes the team the
// create was for, sameName lists that team's live services with the name
// Terraform tried to create, and searchFailed says the list could not be read.
// Re-applying is called safe only when the handler has finished and no such
// service exists; otherwise the advice is to look, and import what is there.
func createFailureAdvice(outcome createOutcome, team, name string, sameName []serviceRecord, searchFailed bool) string {
	var advice string
	switch outcome {
	case createSavedUnreadably:
		advice = "Spike saved the service, but its answer did not say which service it saved, so Terraform " +
			"could not record it. "
	case createMayStillBeSaving:
		advice = "The request ended before Spike answered it, so Spike may have saved the service or may " +
			"still be saving it. "
	default:
		advice = "Spike may have saved the service before this failure. "
	}

	importAdvice := "import it with `terraform import <resource address> <id>` instead of applying again."
	switch {
	case searchFailed:
		return advice + fmt.Sprintf("Check the Spike dashboard for a service named %q in team %s. If it is there, %s",
			name, team, importAdvice)
	case len(sameName) > 0:
		return advice + fmt.Sprintf("Services named %q in team %s: %s. If one of them is the service Terraform "+
			"tried to create, %s", name, team, describeServices(sameName), importAdvice)
	case outcome == createFinishedMaybeSaved:
		return advice + fmt.Sprintf("No service named %q exists in team %s now, so applying again will not "+
			"create a duplicate.", name, team)
	default:
		return advice + fmt.Sprintf("Terraform found no service named %q in team %s, but it may still appear. "+
			"Check the Spike dashboard before applying again; if the service is there, %s", name, team, importAdvice)
	}
}

// listOrNone joins ids for a diagnostic, or says "none".
func listOrNone(ids []string) string {
	if len(ids) == 0 {
		return "none"
	}
	return strings.Join(ids, ", ")
}
