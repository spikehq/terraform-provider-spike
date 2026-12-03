package oncallschedule

import (
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// defaultScheduleTimezone is the zone Spike falls back to when neither the
// schedule nor its creator has one.
const defaultScheduleTimezone = "Etc/UTC"

// flattenSchedule turns a schedule read from the API into data source state.
//
// searchedTeamID is the team a name lookup searched, and empty for a lookup by
// id; see reportedTeamID. creatorTimezone is the profile time zone of the
// member who created the schedule, needed only when the schedule has no zone
// of its own; see effectiveTimezone.
//
// onCallNext is everyone going on call next, read from its own route.
func flattenSchedule(schedule scheduleDocument, onCallNext []nextShift, searchedTeamID, creatorTimezone string) dataSourceModel {
	return dataSourceModel{
		ID:           types.StringValue(schedule.ID),
		Name:         types.StringValue(schedule.Name),
		TeamID:       reportedTeamID(schedule.TeamIDs, searchedTeamID),
		TeamIDs:      stringList(schedule.TeamIDs),
		Timezone:     types.StringValue(effectiveTimezone(schedule.Timezone, creatorTimezone)),
		ActiveShifts: activeShiftList(schedule.onCallNow()),
		NextShifts:   nextShiftList(onCallNext),
		// A schedule that never named a position has no positionLabels key.
		PositionLabels: stringList(schedule.PositionLabels),
	}
}

// activeShiftList maps everyone on call now, in the order Spike lists them.
func activeShiftList(shifts []activeShift) types.List {
	elements := make([]attr.Value, 0, len(shifts))
	for _, shift := range shifts {
		elements = append(elements, shiftObject(shift.User.ID, shift.Position, shift.PositionLabel, shift.Start, shift.End))
	}
	return types.ListValueMust(shiftObjectType, elements)
}

// nextShiftList maps everyone going on call next, in the order Spike lists
// them.
func nextShiftList(shifts []nextShift) types.List {
	elements := make([]attr.Value, 0, len(shifts))
	for _, shift := range shifts {
		elements = append(elements, shiftObject(shift.UserID, shift.Position, shift.PositionLabel, shift.Start, shift.End))
	}
	return types.ListValueMust(shiftObjectType, elements)
}

// shiftObject builds one element of active_shifts or next_shifts. A shift with
// no position comes from a Spike API from before concurrent on-call, where a
// schedule has a single position, 0. An empty name is no name.
func shiftObject(userID string, position *int64, positionLabel *string, start, end string) attr.Value {
	heldPosition := int64(0)
	if position != nil {
		heldPosition = *position
	}
	label := types.StringNull()
	if positionLabel != nil && *positionLabel != "" {
		label = types.StringValue(*positionLabel)
	}
	return types.ObjectValueMust(shiftObjectType.AttrTypes, map[string]attr.Value{
		"user_id":        textOrNull(userID),
		"position":       types.Int64Value(heldPosition),
		"position_label": label,
		"start":          textOrNull(start),
		"end":            textOrNull(end),
	})
}

// textOrNull maps an empty string to null.
func textOrNull(text string) types.String {
	if text == "" {
		return types.StringNull()
	}
	return types.StringValue(text)
}

// reportedTeamID chooses the single team_id to report for a schedule.
//
// A lookup by id reports the schedule's first team. A lookup by name reports
// the team it searched, even when that is not the first of several: the
// searched team is either configured, and Terraform expects a configured value
// back unchanged, or the provider default, and reporting a different team than
// the one the user implicitly searched would be surprising. The list route
// only returns schedules that belong to the searched team, so it is always one
// of team_ids.
func reportedTeamID(scheduleTeamIDs []string, searchedTeamID string) types.String {
	if searchedTeamID != "" {
		return types.StringValue(searchedTeamID)
	}
	if len(scheduleTeamIDs) == 0 {
		return types.StringNull()
	}
	return types.StringValue(scheduleTeamIDs[0])
}

// effectiveTimezone reproduces how Spike's rotation engine chooses the zone a
// schedule's handoffs and restriction windows are wall-clock times in: the
// schedule's own zone, else its creator's profile zone, else Etc/UTC.
//
// Schedules created before Spike stamped a zone on every schedule have none.
// The rotation engine still sees their creator's zone, because it loads the
// schedule with its creator populated. GET /on-calls/:id, by contrast, leaves
// the creator as a bare id, and the API's own serializer therefore reports
// Etc/UTC for such a schedule while its handoffs fire in the creator's zone.
// Reporting the zone the engine uses keeps this data source truthful.
//
// A zone the schedule does have is reported exactly as stored. Spike does not
// validate it, and it places a name it does not know, such as "Asia/Kolkatta"
// or "Local", in UTC. The provider cannot reproduce that check faithfully:
// Spike matches names case-insensitively, while Go's time.LoadLocation is
// case-sensitive on Linux and depends on the host's tz database. So the stored
// name is reported and the schema description says what the engine does with an
// unknown one.
func effectiveTimezone(scheduleTimezone, creatorTimezone string) string {
	// resolveScheduleTimezone tests truthiness, so an empty string counts as
	// "no zone" exactly like a missing field.
	if scheduleTimezone != "" {
		return scheduleTimezone
	}
	if creatorTimezone != "" {
		return creatorTimezone
	}
	return defaultScheduleTimezone
}

// The summaries of a failed name lookup. "Not found" and "ambiguous" need
// different headlines: a user told a schedule is "not found" while the detail
// lists two schedules with that very name would reasonably be confused.
const (
	summaryNoScheduleNamed       = "On-call schedule not found"
	summaryAmbiguousScheduleName = "Ambiguous on-call schedule name"
)

// nameLookupFailure explains why a name picked out no single schedule, as the
// summary and detail of the diagnostic Read reports on `name`.
type nameLookupFailure struct {
	summary string
	detail  string
}

// scheduleNamed picks the one schedule whose name is exactly name. It returns
// a nameLookupFailure, and no schedule, when none or several match.
//
// Spike neither trims nor deduplicates schedule names (it only checks that a
// name is given), so the match is exact and more than one match is an error
// rather than a guess.
// teamName only makes the messages readable.
func scheduleNamed(schedules []scheduleSummary, name, teamName string) (scheduleSummary, *nameLookupFailure) {
	var matches []scheduleSummary
	for _, schedule := range schedules {
		if schedule.Name == name {
			matches = append(matches, schedule)
		}
	}

	switch {
	case len(matches) == 1:
		return matches[0], nil
	case len(matches) > 1:
		return scheduleSummary{}, &nameLookupFailure{
			summary: summaryAmbiguousScheduleName,
			detail: fmt.Sprintf("%d on-call schedules in the %q team are named %q: %s. "+
				"Spike does not require schedule names to be unique; look the schedule up by id instead.",
				len(matches), teamName, name, describeSchedules(matches)),
		}
	case len(schedules) == 0:
		return scheduleSummary{}, &nameLookupFailure{
			summary: summaryNoScheduleNamed,
			detail:  fmt.Sprintf("The %q team has no on-call schedules.", teamName),
		}
	default:
		return scheduleSummary{}, &nameLookupFailure{
			summary: summaryNoScheduleNamed,
			detail: fmt.Sprintf("No on-call schedule in the %q team is named %q. Its schedules: %s.",
				teamName, name, describeSchedules(schedules)),
		}
	}
}

// maxDescribedSchedules caps how many schedules an error message lists. The
// list route is not paginated, so a large team would otherwise turn one
// diagnostic into a wall of text.
const maxDescribedSchedules = 20

// describeSchedules lists schedules as "Name (id)" for error messages, the
// first maxDescribedSchedules of them followed by how many were left out.
func describeSchedules(schedules []scheduleSummary) string {
	listed := schedules
	if len(listed) > maxDescribedSchedules {
		listed = listed[:maxDescribedSchedules]
	}

	described := make([]string, 0, len(listed))
	for _, schedule := range listed {
		described = append(described, fmt.Sprintf("%q (%s)", schedule.Name, schedule.ID))
	}
	description := strings.Join(described, ", ")

	if leftOut := len(schedules) - len(listed); leftOut > 0 {
		description += fmt.Sprintf(" and %d more", leftOut)
	}
	return description
}

// stringList converts ids to a Terraform list, reporting no ids as an empty
// list rather than null so references to it never need a null check.
func stringList(values []string) types.List {
	elements := make([]attr.Value, 0, len(values))
	for _, value := range values {
		elements = append(elements, types.StringValue(value))
	}
	return types.ListValueMust(types.StringType, elements)
}
