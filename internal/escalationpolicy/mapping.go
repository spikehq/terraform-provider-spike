package escalationpolicy

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// hiddenWebhookURL stands in channel_id for an MS Teams incoming-webhook URL
// that a legacy webhook:"false" flag makes Spike deliver as a channel id.
// channel_id is not sensitive, so the secret URL itself never goes there. The
// placeholder contains "https://", which ValidateConfig refuses in an MS Teams
// channel_id, so no configuration can match it: the plan always shows the
// change, and the apply that drops the flag.
const hiddenWebhookURL = "(hidden https:// webhook URL that Spike delivers as a Teams channel)"

// privateSlackChannel is what the provider must send back for a legacy private
// Slack channel to stay private. Spike masks such a channel's name in the
// dashboard while channel.isPrivate is set, and an update replaces every alarm
// with the body it is given, so an update that did not repeat the flag would
// reveal the name to everyone.
type privateSlackChannel struct {
	// AlertCreatedBy is the alarm's stored creator; the mask names them.
	AlertCreatedBy json.RawMessage
}

// privateSlackChannels maps a Slack channel id to its private-channel details.
type privateSlackChannels map[string]privateSlackChannel

// policyBodyFrom builds the create/update body from a planned (fully known)
// policy. A target on a Slack channel listed in privateChannels keeps the
// channel private.
func policyBodyFrom(ctx context.Context, policy escalationPolicyModel, privateChannels privateSlackChannels) (policyBody, diag.Diagnostics) {
	body := policyBody{
		Name:         policy.Name.ValueString(),
		Description:  policy.Description.ValueString(),
		DelayMinutes: policy.DelayMinutes.ValueInt64(),
	}

	var steps []stepModel
	diagnostics := policy.Steps.ElementsAs(ctx, &steps, false)
	if diagnostics.HasError() {
		return body, diagnostics
	}

	for _, step := range steps {
		var targets []targetModel
		diagnostics.Append(step.Targets.ElementsAs(ctx, &targets, false)...)
		if diagnostics.HasError() {
			return body, diagnostics
		}

		interval := intervalText(step.EscalateAfterMinutes)
		alarms := make([]alarmBody, 0, len(targets))
		for _, target := range targets {
			alarms = append(alarms, alarmFrom(target, interval, privateChannels))
		}
		body.Steps = append(body.Steps, alarms)
	}
	return body, diagnostics
}

// intervalText is a step's wait as Spike stores it: a decimal string, or
// nothing for the engine's 10-minute default.
func intervalText(minutes types.Int64) string {
	if minutes.IsNull() || minutes.IsUnknown() {
		return ""
	}
	return strconv.FormatInt(minutes.ValueInt64(), 10)
}

// alarmFrom builds the alarm for one target. ValidateConfig has already made
// sure exactly the attributes of the target's via are set.
func alarmFrom(target targetModel, interval string, privateChannels privateSlackChannels) alarmBody {
	alarm := alarmBody{Via: target.Via.ValueString(), Interval: interval}

	switch {
	case !target.UserID.IsNull():
		alarm.User = &targetReference{ID: target.UserID.ValueString()}
	case !target.OncallScheduleID.IsNull():
		alarm.Oncall = scheduleReferenceFrom(target)
	case !target.TeamID.IsNull():
		alarm.Team = &targetReference{ID: target.TeamID.ValueString()}
	case !target.ChannelID.IsNull():
		channelID := target.ChannelID.ValueString()
		alarm.Channel = &channelBody{ID: channelID, Value: labelOrID(target.ChannelName, channelID)}
	case !target.WebhookURL.IsNull():
		// Never fall back to the id here: for a webhook the id is the secret
		// URL, and the label is shown in the dashboard and stored in plain text.
		alarm.Channel = &channelBody{ID: target.WebhookURL.ValueString(), Value: target.ChannelName.ValueString()}
	}

	if !target.Mention.IsNull() {
		mention := target.Mention.ValueString()
		alarm.Mention = &labelledIdentity{ID: mention, Value: labelOrID(target.MentionName, mention)}
	}

	if alarm.Via == viaSlack && alarm.Channel != nil {
		if privateChannel, isPrivate := privateChannels[alarm.Channel.ID]; isPrivate {
			alarm.Channel.IsPrivate = true
			alarm.AlertCreatedBy = privateChannel.AlertCreatedBy
		}
	}
	return alarm
}

// scheduleReferenceFrom names the schedule a target pages and, unless it pages
// everyone on call, whom on it. An unset or "everyone" mode sends no mode at
// all, which Spike reads as everyone.
func scheduleReferenceFrom(target targetModel) *targetReference {
	reference := &targetReference{ID: target.OncallScheduleID.ValueString()}
	mode := target.Mode.ValueString()
	if !isKnown(target.Mode) || mode == oncallModeEveryone {
		return reference
	}
	reference.Mode = mode
	if mode == oncallModePosition && !target.Position.IsNull() && !target.Position.IsUnknown() {
		position := target.Position.ValueInt64()
		reference.Position = &position
	}
	return reference
}

// labelOrID is the label to store for an id: the configured one, or the id
// itself, which is what the dashboard stores when it has no name and shows
// as-is.
func labelOrID(label types.String, id string) string {
	if label.IsNull() || label.IsUnknown() {
		return id
	}
	return label.ValueString()
}

// policyStateFrom maps a stored policy into Terraform state. prior is the
// planned value after Create or Update, the previous state on Read, and empty
// after import; it supplies team_id when Spike lists several teams and the
// state-only archive_replacement_policy_id. Warnings describe stored data the
// provider cannot represent exactly.
func policyStateFrom(ctx context.Context, stored storedPolicy, prior escalationPolicyModel) (escalationPolicyModel, diag.Diagnostics) {
	var diagnostics diag.Diagnostics

	state := escalationPolicyModel{
		ID:                         types.StringValue(stored.ID),
		TeamID:                     teamIDFrom(stored, prior.TeamID, &diagnostics),
		Name:                       types.StringValue(stored.Name),
		Description:                descriptionFrom(stored.Description),
		DelayMinutes:               types.Int64Value(delayFrom(stored.Delay)),
		ArchiveReplacementPolicyID: prior.ArchiveReplacementPolicyID,
	}

	steps, stepDiagnostics := stepsFrom(ctx, stored.Steps)
	diagnostics.Append(stepDiagnostics...)
	state.Steps = steps
	return state, diagnostics
}

// teamIDFrom picks the team to record. Spike stores a list of teams; the
// provider manages one. The prior team is kept while the policy is still in
// it, otherwise the first listed team is taken (for example after import). A
// policy in no team at all reads as null, so a configured team_id plans the
// update that re-attaches it. Until then it cannot be archived, because Spike
// archives a policy only through one of its teams.
func teamIDFrom(stored storedPolicy, prior types.String, diagnostics *diag.Diagnostics) types.String {
	if isKnown(prior) && slices.Contains(stored.TeamIDs, prior.ValueString()) {
		return prior
	}
	if len(stored.TeamIDs) > 0 {
		return types.StringValue(stored.TeamIDs[0])
	}

	diagnostics.AddAttributeWarning(path.Root("team_id"), "Escalation policy belongs to no team",
		fmt.Sprintf("Spike lists no team for escalation policy %q, and it archives a policy only through one "+
			"of its teams, so this policy cannot be destroyed yet. Set team_id and apply to attach it to a team.",
			stored.Name))
	return types.StringNull()
}

// teamIDsToSend decides whether an update moves the policy, and returns the
// teams to send when it does. Spike replaces a policy's teams wholesale
// whenever an update carries them, which would silently take a policy Spike
// shares between teams out of all but team_id. So they are sent only when the
// policy has to move: team_id changed, or Spike no longer lists the policy in
// it (moved in the dashboard since the last refresh, or in no team at all).
// Otherwise nothing is sent and the teams stay as they are.
func teamIDsToSend(planned, prior types.String, storedTeamIDs []string) []string {
	if !isKnown(planned) {
		return nil
	}
	teamID := planned.ValueString()
	teamChanged := !planned.Equal(prior)
	if teamChanged || !slices.Contains(storedTeamIDs, teamID) {
		return []string{teamID}
	}
	return nil
}

// descriptionFrom maps both "never set" (the schema default null) and
// "cleared" ("") to null.
func descriptionFrom(description *string) types.String {
	if description == nil || *description == "" {
		return types.StringNull()
	}
	return types.StringValue(*description)
}

// delayFrom reads the stored delay, a number the API always writes as an
// integer.
func delayFrom(delay *float64) int64 {
	if delay == nil {
		return 0
	}
	return int64(math.Trunc(*delay))
}

// stepsFrom maps the stored steps, in order.
func stepsFrom(ctx context.Context, storedSteps [][]storedAlarm) (types.List, diag.Diagnostics) {
	var diagnostics diag.Diagnostics

	steps := make([]stepModel, 0, len(storedSteps))
	for stepIndex, alarms := range storedSteps {
		stepPath := path.Root("steps").AtListIndex(stepIndex)

		targets := make([]targetModel, 0, len(alarms))
		for targetIndex, alarm := range alarms {
			targetPath := stepPath.AtName("targets").AtListIndex(targetIndex)
			targets = append(targets, targetFrom(alarm, targetPath, &diagnostics))
		}
		targetList, listDiagnostics := types.ListValueFrom(ctx, targetObjectType, targets)
		diagnostics.Append(listDiagnostics...)

		steps = append(steps, stepModel{
			EscalateAfterMinutes: escalateAfterMinutesOfStep(alarms, stepPath, &diagnostics),
			Targets:              targetList,
		})
	}

	stepList, listDiagnostics := types.ListValueFrom(ctx, stepObjectType, steps)
	diagnostics.Append(listDiagnostics...)
	return stepList, diagnostics
}

// escalateAfterMinutesOfStep reads a step's wait from its first alarm, the
// only one the engine consults.
func escalateAfterMinutesOfStep(alarms []storedAlarm, stepPath path.Path, diagnostics *diag.Diagnostics) types.Int64 {
	if len(alarms) == 0 {
		return types.Int64Null()
	}
	minutes, understood := escalateAfterMinutesFrom(alarms[0].Interval)
	if !understood {
		diagnostics.AddAttributeWarning(stepPath.AtName("escalate_after_minutes"), "Unrecognised step interval",
			fmt.Sprintf("Spike stores this step's interval as %s, which is not a whole number of minutes. "+
				"Set escalate_after_minutes on the step and apply to replace it.", strings.TrimSpace(string(alarms[0].Interval))))
	}
	return minutes
}

// escalateAfterMinutesFrom interprets a stored interval exactly as the engine
// does: any JavaScript-falsy value (absent, null, "", the number 0) means
// "use the 10-minute default" and maps to null. The string "0" is truthy, so
// the engine waits zero minutes and it maps to 0; Spike stores it untouched.
// understood is false for values that are not a whole number of minutes.
func escalateAfterMinutesFrom(interval json.RawMessage) (minutes types.Int64, understood bool) {
	if !isJSONTruthy(interval) {
		return types.Int64Null(), true
	}

	var text string
	if json.Unmarshal(interval, &text) == nil {
		value, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return types.Int64Null(), false
		}
		return types.Int64Value(value), true
	}

	var number float64
	if json.Unmarshal(interval, &number) == nil && number == math.Trunc(number) && math.Abs(number) <= math.MaxInt32 {
		return types.Int64Value(int64(number)), true
	}
	return types.Int64Null(), false
}

// targetFrom maps one stored alarm, reading the fields the engine reads for
// its via and ignoring leftovers from other vias or older shapes.
func targetFrom(alarm storedAlarm, targetPath path.Path, diagnostics *diag.Diagnostics) targetModel {
	target := targetModel{
		Via:              types.StringValue(string(alarm.Via)),
		UserID:           types.StringNull(),
		OncallScheduleID: types.StringNull(),
		TeamID:           types.StringNull(),
		ChannelID:        types.StringNull(),
		ChannelName:      types.StringNull(),
		WebhookURL:       types.StringNull(),
		Mention:          types.StringNull(),
		MentionName:      types.StringNull(),
		Mode:             types.StringNull(),
		Position:         types.Int64Null(),
	}

	var channel storedChannel
	if alarm.Channel != nil {
		channel = *alarm.Channel
	}

	switch string(alarm.Via) {
	case viaSlack:
		channelID := channel.realID()
		target.ChannelID = textOrNull(channelID)
		target.ChannelName = labelUnlessID(channel.realName(), channelID)
		target.Mention, target.MentionName = mentionFrom(alarm.Mention)

	case viaMSTeams:
		switch {
		case msTeamsDeliversByWebhook(channel):
			target.WebhookURL = textOrNull(channel.ID)
		case looksLikeURL(string(channel.ID)):
			// A legacy flag makes Spike post to this webhook URL as if it were a
			// channel id. The URL is a secret and channel_id is not sensitive.
			target.ChannelID = types.StringValue(hiddenWebhookURL)
		default:
			target.ChannelID = textOrNull(channel.ID)
		}
		target.ChannelName = labelUnlessID(channel.Value, channel.ID)
		if msTeamsWebhookFlagContradictsID(channel) {
			diagnostics.AddAttributeWarning(targetPath, "Legacy MS Teams webhook flag",
				"Spike stores an old webhook flag on this MS Teams target that contradicts its id, so Spike "+
					"delivers it the wrong way. A webhook URL stored this way is shown as a placeholder in "+
					"channel_id, never in plain text. The next apply of this policy drops the flag, after which "+
					"Spike posts to an http(s) id as an incoming webhook and to any other id as a Teams channel.")
		}

	case viaDiscord:
		target.WebhookURL = textOrNull(channel.ID)
		target.ChannelName = labelUnlessID(channel.Value, channel.ID)

	default:
		// A person alarm. The engine pages the user when the alarm has one,
		// else the on-call schedule, else every active member of the team.
		switch {
		case alarm.User != nil:
			target.UserID = textOrNull(alarm.User.ID)
		case alarm.Oncall != nil:
			target.OncallScheduleID = textOrNull(alarm.Oncall.ID)
			target.Mode, target.Position = scheduleChoiceFrom(*alarm.Oncall, targetPath, diagnostics)
		case alarm.Team != nil:
			target.TeamID = textOrNull(alarm.Team.ID)
		}
	}
	return target
}

// scheduleChoiceFrom reads whom a schedule alarm pages, as the engine does: no
// mode means everyone, and a position counts only with mode "position". It
// warns when Spike reports that no layer of the schedule reaches the position,
// because such a target pages nobody and the step falls through.
func scheduleChoiceFrom(schedule storedReference, targetPath path.Path, diagnostics *diag.Diagnostics) (mode types.String, position types.Int64) {
	if schedule.Mode == "" {
		return types.StringValue(oncallModeEveryone), types.Int64Null()
	}
	mode = types.StringValue(string(schedule.Mode))
	if schedule.Mode != oncallModePosition {
		return mode, types.Int64Null()
	}

	var stored float64
	if json.Unmarshal(schedule.Position, &stored) != nil || stored != math.Trunc(stored) || stored < 0 {
		return mode, types.Int64Null()
	}
	position = types.Int64Value(int64(stored))
	if strings.TrimSpace(string(schedule.PositionExists)) == "false" {
		diagnostics.AddAttributeWarning(targetPath.AtName("position"), "Schedule has no such position",
			fmt.Sprintf("This target pages position %d (\"Position %d\" in the Spike dashboard) of on-call "+
				"schedule %s, but no layer of that schedule puts that many people on call at once, so the "+
				"target pages nobody. Raise a layer's concurrency on the schedule, or page another position.",
				int64(stored), int64(stored)+1, schedule.ID))
	}
	return mode, position
}

// mentionFrom reads a Slack mention. Legacy alarms store the string "false"
// for "no mention".
func mentionFrom(mention *storedReference) (id, name types.String) {
	if mention == nil || mention.ID == "" || mention.ID == "false" {
		return types.StringNull(), types.StringNull()
	}
	return types.StringValue(string(mention.ID)), labelUnlessID(mention.Value, mention.ID)
}

// msTeamsDeliversByWebhook applies the engine's rule: a set webhook flag
// decides, true or "true" meaning webhook and any other truthy value (such as
// "false") meaning channel; without a flag, an id that contains http:// or
// https:// is an incoming webhook.
func msTeamsDeliversByWebhook(channel storedChannel) bool {
	if isJSONTruthy(channel.Webhook) {
		return isJSONTrue(channel.Webhook)
	}
	return looksLikeURL(string(channel.ID))
}

// msTeamsWebhookFlagContradictsID reports a legacy flag that makes the engine
// treat a URL as a channel id, or a channel id as a URL.
func msTeamsWebhookFlagContradictsID(channel storedChannel) bool {
	return isJSONTruthy(channel.Webhook) && msTeamsDeliversByWebhook(channel) != looksLikeURL(string(channel.ID))
}

// labelUnlessID maps a stored label to null when it is empty or merely
// repeats its id, which is what the provider stores when no label is set.
func labelUnlessID(label, id storedText) types.String {
	if label == "" || label == id {
		return types.StringNull()
	}
	return types.StringValue(string(label))
}

func textOrNull(text storedText) types.String {
	if text == "" {
		return types.StringNull()
	}
	return types.StringValue(string(text))
}

// isJSONTruthy applies JavaScript truthiness to a stored JSON value: absent,
// null, false, 0 and "" are falsy; everything else, "0" and "false" included,
// is truthy.
func isJSONTruthy(value json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(value))
	switch trimmed {
	case "", "null", "false", `""`:
		return false
	}
	var number float64
	if json.Unmarshal([]byte(trimmed), &number) == nil {
		return number != 0
	}
	return true
}

// isJSONTrue reports the boolean true or the string "true".
func isJSONTrue(value json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(value))
	return trimmed == "true" || trimmed == `"true"`
}

// needsAttentionWarning turns the issues Spike computes on every read into one
// warning. Issues change with team membership and schedules, not with
// configuration, so they are reported rather than stored.
func needsAttentionWarning(stored storedPolicy) diag.Diagnostics {
	var diagnostics diag.Diagnostics
	if len(stored.Issues) == 0 {
		return diagnostics
	}

	problems := make([]string, 0, len(stored.Issues))
	for _, issue := range stored.Issues {
		problem := issue.Message
		if problem == "" {
			problem = issue.Code
		}
		problems = append(problems, "  - "+problem)
	}
	diagnostics.AddWarning("Escalation policy needs attention",
		fmt.Sprintf("Spike flags escalation policy %q (%s):\n%s\n\nThe affected targets may not be paged. "+
			"Add the users to the policy's team, attach the schedules to it, or change the targets.",
			stored.Name, stored.ID, strings.Join(problems, "\n")))
	return diagnostics
}

// privateSlackChannelsIn lists the stored Slack channels Spike keeps private,
// looking through the mask GET puts on them.
func privateSlackChannelsIn(stored storedPolicy) privateSlackChannels {
	channels := privateSlackChannels{}
	for _, alarms := range stored.Steps {
		for _, alarm := range alarms {
			if string(alarm.Via) != viaSlack || alarm.Channel == nil || !isJSONTruthy(alarm.Channel.IsPrivate) {
				continue
			}
			channelID := string(alarm.Channel.realID())
			if channelID == "" {
				continue
			}
			var alertCreatedBy json.RawMessage
			if isJSONTruthy(alarm.AlertCreatedBy) {
				alertCreatedBy = alarm.AlertCreatedBy
			}
			channels[channelID] = privateSlackChannel{AlertCreatedBy: alertCreatedBy}
		}
	}
	return channels
}
