package escalationpolicy

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"

	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// The vias Spike can page through. They are the dashboard's alert methods in
// the API's spelling. The legacy pushover and webhook vias are no longer
// offered anywhere and are left out.
const (
	viaPhone            = "phone"
	viaSMS              = "sms"
	viaEmail            = "email"
	viaWhatsApp         = "whatsapp"
	viaTelegram         = "telegram"
	viaPushNotification = "push-notification"
	viaSlack            = "slack"
	viaMSTeams          = "msteams"
	viaDiscord          = "discord"
)

// supportedVias lists every via in the order the documentation shows them.
var supportedVias = []string{
	viaPhone, viaSMS, viaEmail, viaWhatsApp, viaTelegram, viaPushNotification, viaSlack, viaMSTeams, viaDiscord,
}

// maximumTeamMembersForPerRecipientVias is the largest team Spike lets a phone,
// SMS or WhatsApp target page, counted in active members: every member costs a
// call or message on every escalation. Spike checks it when the policy is
// saved; the provider only documents it, because only Spike knows which
// members are active.
const maximumTeamMembersForPerRecipientVias = 50

// maximumEscalateAfterMinutes is the largest wait Spike stores as given; it
// clamps anything above to this.
const maximumEscalateAfterMinutes = 10000

// maximumDelayMinutes is the largest delay Spike stores exactly. The delay is
// read with JavaScript numbers, which round every integer above
// Number.MAX_SAFE_INTEGER, 2^53 - 1: a larger value would come back different
// from the plan. Spike sets no smaller limit; the dashboard offers up to 100
// days.
const maximumDelayMinutes = 1<<53 - 1

// webhookURLPattern matches an http(s) URL. The engine delivers an MS Teams
// alert by incoming webhook exactly when the id contains "http://" or
// "https://".
var webhookURLPattern = regexp.MustCompile(`^https?://\S+$`)

// escalationPolicyModel is the spike_escalation_policy resource.
type escalationPolicyModel struct {
	ID                         types.String `tfsdk:"id"`
	TeamID                     types.String `tfsdk:"team_id"`
	Name                       types.String `tfsdk:"name"`
	Description                types.String `tfsdk:"description"`
	DelayMinutes               types.Int64  `tfsdk:"delay_minutes"`
	Steps                      types.List   `tfsdk:"steps"`
	ArchiveReplacementPolicyID types.String `tfsdk:"archive_replacement_policy_id"`
}

// stepModel is one step: targets paged together, then a wait.
type stepModel struct {
	EscalateAfterMinutes types.Int64 `tfsdk:"escalate_after_minutes"`
	Targets              types.List  `tfsdk:"targets"`
}

// targetModel is one way of paging someone within a step.
type targetModel struct {
	Via              types.String `tfsdk:"via"`
	UserID           types.String `tfsdk:"user_id"`
	OncallScheduleID types.String `tfsdk:"oncall_schedule_id"`
	TeamID           types.String `tfsdk:"team_id"`
	ChannelID        types.String `tfsdk:"channel_id"`
	ChannelName      types.String `tfsdk:"channel_name"`
	WebhookURL       types.String `tfsdk:"webhook_url"`
	Mention          types.String `tfsdk:"mention"`
	MentionName      types.String `tfsdk:"mention_name"`
	// Mode and Position choose who on an on-call schedule a schedule target
	// pages; both are null on every other target.
	Mode     types.String `tfsdk:"mode"`
	Position types.Int64  `tfsdk:"position"`
}

// The Terraform types of the nested lists, derived from the schema itself so
// the mapping code can never drift from it.
var (
	stepsListType    = policySchema().Attributes["steps"].GetType().(types.ListType)
	stepObjectType   = stepsListType.ElemType.(types.ObjectType)
	targetsListType  = stepObjectType.AttrTypes["targets"].(types.ListType)
	targetObjectType = targetsListType.ElemType.(types.ObjectType)
)

func policySchema() schema.Schema {
	return schema.Schema{
		MarkdownDescription: "An escalation policy: who Spike pages for an incident, how, and in which order. " +
			"Each step pages all of its targets at once; if nobody acknowledges, the next step fires after " +
			"`escalate_after_minutes`. Integrations and alert routing rules point incidents at a policy by its " +
			"`id`.\n\n" +
			"Destroying a policy **archives** it; the Spike API cannot undo an archive. Spike refuses to archive a " +
			"policy while integrations or alert rules still route to it, unless `archive_replacement_policy_id` " +
			"names a policy to move them to. Archiving does not stop incidents that are already escalating " +
			"through the policy, nor call-routing numbers that page it directly: they keep paging its targets. " +
			"Changing `team_id` moves the policy in place; no change replaces it.\n\n" +
			"Creating or archiving a policy emails the organisation's admins and the users it pages.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Policy id (24 hexadecimal characters).",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"team_id": schema.StringAttribute{
				MarkdownDescription: "Id of the team that owns the policy (24 hexadecimal characters, not the " +
					"team's short uid). Defaults to the provider's `team_id`. Changing it moves the policy in place, " +
					"after which Spike lists it in this team only. Other changes leave the teams alone, so a policy " +
					"Spike shares between several teams stays shared; the provider tracks one of them.",
				Optional:      true,
				Computed:      true,
				Validators:    []validator.String{validators.ObjectID()},
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Policy name, shown in the Spike dashboard. It must not start or end with " +
					"whitespace. Spike does not require names to be unique.",
				Required:   true,
				Validators: []validator.String{validators.Trimmed()},
			},
			"description": schema.StringAttribute{
				MarkdownDescription: "What the policy is for. Omit it for no description; an empty string is " +
					"rejected.",
				Optional:   true,
				Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"delay_minutes": schema.Int64Attribute{
				MarkdownDescription: "Minutes Spike waits after an incident opens before the first step fires. " +
					"Defaults to `0`.",
				Optional:   true,
				Computed:   true,
				Default:    int64default.StaticInt64(0),
				Validators: []validator.Int64{int64validator.Between(0, maximumDelayMinutes)},
			},
			"steps": schema.ListNestedAttribute{
				MarkdownDescription: "The steps, in the order they fire. At least one.",
				Required:            true,
				Validators:          []validator.List{listvalidator.SizeAtLeast(1)},
				NestedObject:        stepSchema(),
			},
			"archive_replacement_policy_id": schema.StringAttribute{
				MarkdownDescription: "Used only when the policy is destroyed. Spike first moves every integration " +
					"and alert rule that uses this policy to the named policy, which must be an active policy of " +
					"the same team, and then archives this one. Without it, destroying a policy that is still in " +
					"use fails and lists what uses it.",
				Optional:   true,
				Validators: []validator.String{validators.ObjectID()},
			},
		},
	}
}

func stepSchema() schema.NestedAttributeObject {
	return schema.NestedAttributeObject{
		Attributes: map[string]schema.Attribute{
			"escalate_after_minutes": schema.Int64Attribute{
				MarkdownDescription: fmt.Sprintf("Minutes to wait for an acknowledgement before the next step "+
					"fires, from `0` (the next minute) to `%d`. Omit it for Spike's default of 10 minutes. On the "+
					"last step it only matters when the integration repeats the escalation.\n\n"+
					"The Spike dashboard will not save any edit to a policy in which a step other than the last "+
					"omits this or sets `0` until that wait is at least `1`, a change Terraform then reports as "+
					"drift. Set at least `1` on every step but the last to keep the policy editable in the dashboard.",
					maximumEscalateAfterMinutes),
				Optional:   true,
				Validators: []validator.Int64{int64validator.Between(0, maximumEscalateAfterMinutes)},
			},
			"targets": schema.ListNestedAttribute{
				MarkdownDescription: "Who or where this step pages. All targets of a step are paged together. " +
					"At least one.",
				Required:     true,
				Validators:   []validator.List{listvalidator.SizeAtLeast(1)},
				NestedObject: targetSchema(),
			},
		},
	}
}

func targetSchema() schema.NestedAttributeObject {
	return schema.NestedAttributeObject{
		Attributes: map[string]schema.Attribute{
			"via": schema.StringAttribute{
				MarkdownDescription: "How to page: `phone`, `sms`, `email`, `whatsapp`, `telegram` and " +
					"`push-notification` page people (set one of `user_id`, `oncall_schedule_id` or `team_id`); " +
					"`slack` posts " +
					"to `channel_id`; `msteams` posts to a Teams `channel_id` or an incoming `webhook_url`; " +
					"`discord` posts to a `webhook_url`.",
				Required:   true,
				Validators: []validator.String{stringvalidator.OneOf(supportedVias...)},
			},
			"user_id": schema.StringAttribute{
				MarkdownDescription: "User to page, from the `spike_user` data source. It must be an active " +
					"member of the policy's team: Spike refuses to add anyone else, and a person in another team is " +
					"reached through that team's on-call schedule (`oncall_schedule_id`). People a policy already " +
					"paged before Spike introduced this rule are kept when it is updated.",
				Optional:   true,
				Validators: []validator.String{validators.ObjectID()},
			},
			"oncall_schedule_id": schema.StringAttribute{
				MarkdownDescription: "On-call schedule whose current on-call person is paged. The schedule may " +
					"belong to any team of the organisation, which is how a step pages someone in another team; " +
					"when it pages and a private team owns the incident, Spike shares the incident with that " +
					"team. Take the id from the " +
					"`spike_oncall_schedule` data source. Spike refuses an id that names no live schedule of the " +
					"organisation, or a schedule of a private team the API key cannot open, as not found.",
				Optional:   true,
				Validators: []validator.String{validators.ObjectID()},
			},
			"team_id": schema.StringAttribute{
				MarkdownDescription: fmt.Sprintf("Team whose active members are all paged, as of the minute the "+
					"step fires. It must be the policy's own team (its `team_id`): a step alerts everyone only in "+
					"the policy's team, and another team is reached through its on-call schedule. Spike refuses "+
					"`phone`, `sms` and `whatsapp` to a team of more than %d active members, because each member "+
					"costs a call or message on every escalation; use `push-notification` or `email` for a larger "+
					"team.", maximumTeamMembersForPerRecipientVias),
				Optional:   true,
				Validators: []validator.String{validators.ObjectID()},
			},
			"channel_id": schema.StringAttribute{
				MarkdownDescription: "Slack channel id (e.g. `C0123ABCD`) or MS Teams channel id " +
					"(e.g. `19:…@thread.tacv2`), not the channel's name. On a policy created in the dashboard, an " +
					"MS Teams webhook URL that an older Spike option stored as a channel reads back as a " +
					"placeholder, never as the URL, and the next apply rewrites it.",
				Optional:   true,
				Validators: []validator.String{validators.Trimmed()},
			},
			"channel_name": schema.StringAttribute{
				MarkdownDescription: "Label the Spike dashboard shows for the channel. Optional for Slack and " +
					"Teams channels, where the dashboard falls back to the id, and required for webhooks so the " +
					"secret URL is never used as a label. Legacy private Slack channels stay private: the provider " +
					"keeps Spike's private-channel flag for the same channel id when it updates the policy.",
				Optional:   true,
				Validators: []validator.String{validators.Trimmed()},
			},
			"webhook_url": schema.StringAttribute{
				MarkdownDescription: "Incoming webhook URL, for `discord` and for `msteams` incoming webhooks. " +
					"Anyone holding it can post to the channel, so it is marked sensitive.",
				Optional:  true,
				Sensitive: true,
				Validators: []validator.String{
					stringvalidator.RegexMatches(webhookURLPattern, "must be an http(s) URL"),
				},
			},
			"mention": schema.StringAttribute{
				MarkdownDescription: "Slack only: who to mention in the post: `here`, `channel`, a Slack user " +
					"group id (`S…`) or a Slack user id (`U…`). Omit it for no mention.",
				Optional: true,
				Validators: []validator.String{
					validators.Trimmed(),
					stringvalidator.NoneOf("false", "none"),
				},
			},
			"mention_name": schema.StringAttribute{
				MarkdownDescription: "Label the Spike dashboard shows for the mention, e.g. `@oncall-team`.",
				Optional:            true,
				Validators:          []validator.String{validators.Trimmed()},
			},
			"mode": schema.StringAttribute{
				MarkdownDescription: "Schedule targets only: who among the people on call on " +
					"`oncall_schedule_id` the target pages, when the schedule puts several people on call at " +
					"once. `everyone` (the default) pages everyone on call. `round-robin` pages one person per " +
					"alert, taking turns in position order; if that person does not answer, nobody else on the " +
					"schedule is rung and the policy's next step takes over. `position` pages whoever holds " +
					"`position` now, or nobody when no one does. Left unset on a schedule target it reads as " +
					"`everyone`, so a policy changed in the dashboard to another mode shows as drift. It cannot " +
					"be set on any other target.",
				Optional: true,
				Computed: true,
				Validators: []validator.String{
					stringvalidator.OneOf(oncallModeEveryone, oncallModeRoundRobin, oncallModePosition),
				},
				PlanModifiers: []planmodifier.String{everyoneOnScheduleTargets()},
			},
			"position": schema.Int64Attribute{
				MarkdownDescription: "Schedule targets with `mode = \"position\"` only, where it is required: the " +
					"position to page, **counted from 0** as the Spike API counts it, so `0` is the position the " +
					"Spike dashboard calls \"Position 1\" and `1` is \"Position 2\". Positions belong to the " +
					"schedule: position `1` exists while any of its layers puts at least two people on call at " +
					"once (`concurrency` of `spike_oncall_schedule`). A position no layer reaches pages nobody; " +
					"the provider warns when Spike reports one.",
				Optional:   true,
				Validators: []validator.Int64{int64validator.AtLeast(0)},
			},
		},
	}
}

// Who a schedule target pages among the people on call, spelled as Spike
// stores it. Spike reads an alarm without a mode as everyone.
const (
	oncallModeEveryone   = "everyone"
	oncallModeRoundRobin = "round-robin"
	oncallModePosition   = "position"
)

// targetShape says which attributes a target of one via must, may, and must
// not set. The provider enforces this itself: Spike would store a Slack alarm
// with no channel, or a person alarm with both a user and a schedule, and the
// alarm would then quietly page nobody.
type targetShape struct {
	// required attributes must be set.
	required []string
	// exactlyOneOf is a group of attributes of which exactly one must be set.
	exactlyOneOf []string
	// optional attributes may be set. Anything not listed anywhere must be null.
	optional []string
}

var personTargetShape = targetShape{exactlyOneOf: []string{"user_id", "oncall_schedule_id", "team_id"}}

// targetShapes is the shape of a target for every supported via.
var targetShapes = map[string]targetShape{
	viaPhone:            personTargetShape,
	viaSMS:              personTargetShape,
	viaEmail:            personTargetShape,
	viaWhatsApp:         personTargetShape,
	viaTelegram:         personTargetShape,
	viaPushNotification: personTargetShape,
	viaSlack:            {required: []string{"channel_id"}, optional: []string{"channel_name", "mention", "mention_name"}},
	viaMSTeams:          {exactlyOneOf: []string{"channel_id", "webhook_url"}, optional: []string{"channel_name"}},
	viaDiscord:          {required: []string{"webhook_url", "channel_name"}},
}

// targetAttributeNames lists every attribute of a target except via, in the
// order the schema documents them, so diagnostics come out in a stable order.
var targetAttributeNames = []string{
	"user_id", "oncall_schedule_id", "team_id", "channel_id", "channel_name", "webhook_url", "mention", "mention_name",
}

// targetAttributes returns every attribute of a target except via, by name.
func (target targetModel) targetAttributes() map[string]types.String {
	return map[string]types.String{
		"user_id":            target.UserID,
		"oncall_schedule_id": target.OncallScheduleID,
		"team_id":            target.TeamID,
		"channel_id":         target.ChannelID,
		"channel_name":       target.ChannelName,
		"webhook_url":        target.WebhookURL,
		"mention":            target.Mention,
		"mention_name":       target.MentionName,
	}
}

// validateTarget checks one target against the shape of its via, plus the
// rules that keep what Read maps back identical to what was configured.
func validateTarget(target targetModel, targetPath path.Path, diagnostics *diag.Diagnostics) {
	if !isKnown(target.Via) {
		return
	}
	via := target.Via.ValueString()
	shape, supported := targetShapes[via]
	if !supported {
		return // the OneOf validator on via reports this
	}

	attributes := target.targetAttributes()
	allowed := map[string]bool{}
	for _, group := range [][]string{shape.required, shape.exactlyOneOf, shape.optional} {
		for _, name := range group {
			allowed[name] = true
		}
	}

	for _, name := range targetAttributeNames {
		if isKnown(attributes[name]) && !allowed[name] {
			diagnostics.AddAttributeError(targetPath.AtName(name), "Attribute not used by this via",
				fmt.Sprintf("%s cannot be set on a target with via = %q.", name, via))
		}
	}

	for _, name := range shape.required {
		if attributes[name].IsNull() {
			diagnostics.AddAttributeError(targetPath.AtName(name), "Missing target attribute",
				fmt.Sprintf("A target with via = %q needs %s.", via, name))
		}
	}

	if len(shape.exactlyOneOf) > 0 {
		setCount, unknownCount := 0, 0
		for _, name := range shape.exactlyOneOf {
			switch {
			case attributes[name].IsUnknown():
				unknownCount++
			case !attributes[name].IsNull():
				setCount++
			}
		}
		if unknownCount == 0 && setCount != 1 {
			diagnostics.AddAttributeError(targetPath, "Invalid target",
				fmt.Sprintf("A target with via = %q needs exactly one of %s.",
					via, alternatives(shape.exactlyOneOf)))
		}
	}

	validateMSTeamsTarget(target, targetPath, diagnostics)
	validateLabels(target, targetPath, diagnostics)
	validateScheduleChoice(target, targetPath, diagnostics)
}

// validateScheduleChoice keeps mode and position on schedule targets, and
// position exactly where mode is "position": Spike refuses a mode on any other
// target, a position mode without a position, and a position with another mode.
func validateScheduleChoice(target targetModel, targetPath path.Path, diagnostics *diag.Diagnostics) {
	pagesSchedule := !target.OncallScheduleID.IsNull()
	modeSet := !target.Mode.IsNull()
	positionSet := !target.Position.IsNull()

	if !pagesSchedule {
		if modeSet {
			diagnostics.AddAttributeError(targetPath.AtName("mode"), "Attribute not used by this target",
				"mode chooses who on an on-call schedule is paged, so it can be set only on a target with "+
					"oncall_schedule_id.")
		}
		if positionSet {
			diagnostics.AddAttributeError(targetPath.AtName("position"), "Attribute not used by this target",
				"position chooses which person on an on-call schedule is paged, so it can be set only on a "+
					"target with oncall_schedule_id and mode = \"position\".")
		}
		return
	}
	if target.Mode.IsUnknown() || target.Position.IsUnknown() {
		return
	}

	pagesOnePosition := target.Mode.ValueString() == oncallModePosition
	switch {
	case pagesOnePosition && !positionSet:
		diagnostics.AddAttributeError(targetPath.AtName("position"), "Missing target attribute",
			"A target with mode = \"position\" needs position: the position to page, counted from 0 "+
				"(0 is \"Position 1\" in the Spike dashboard).")
	case !pagesOnePosition && positionSet:
		diagnostics.AddAttributeError(targetPath.AtName("position"), "Attribute not used by this mode",
			"position applies only when mode = \"position\". Set mode = \"position\", or remove position.")
	}
}

// validateMSTeamsTarget keeps a Teams target on the delivery path it names.
// The engine picks webhook delivery from the id alone.
func validateMSTeamsTarget(target targetModel, targetPath path.Path, diagnostics *diag.Diagnostics) {
	if target.Via.ValueString() != viaMSTeams {
		return
	}
	if isKnown(target.ChannelID) && looksLikeURL(target.ChannelID.ValueString()) {
		diagnostics.AddAttributeError(targetPath.AtName("channel_id"), "Webhook URL in channel_id",
			"Spike delivers to any MS Teams id containing http:// or https:// as an incoming webhook. "+
				"Put webhook URLs in webhook_url, which is kept out of plan output.")
	}
	if isKnown(target.WebhookURL) && target.ChannelName.IsNull() {
		diagnostics.AddAttributeError(targetPath.AtName("channel_name"), "Missing target attribute",
			"An MS Teams webhook target needs channel_name, the label Spike shows for it. "+
				"Without one, the secret webhook URL would be the label.")
	}
}

// validateLabels rejects labels Read could not tell apart from "no label".
// When channel_name or mention_name is omitted, the provider sends the id as
// the label, as the dashboard does, and Read maps a label equal to its id back
// to null. A mention_name without a mention has nothing to label.
func validateLabels(target targetModel, targetPath path.Path, diagnostics *diag.Diagnostics) {
	if sameKnownValue(target.ChannelName, target.ChannelID) || sameKnownValue(target.ChannelName, target.WebhookURL) {
		diagnostics.AddAttributeError(targetPath.AtName("channel_name"), "Invalid channel_name",
			"channel_name is the label Spike shows and cannot repeat the channel id or webhook URL. "+
				"Omit it to have Spike show the channel id.")
	}
	if sameKnownValue(target.MentionName, target.Mention) {
		diagnostics.AddAttributeError(targetPath.AtName("mention_name"), "Invalid mention_name",
			"mention_name is the label Spike shows and cannot repeat mention. Omit it to have Spike show mention.")
	}
	if target.Via.ValueString() == viaSlack && isKnown(target.MentionName) && target.Mention.IsNull() {
		diagnostics.AddAttributeError(targetPath.AtName("mention_name"), "Missing target attribute",
			"mention_name labels a mention, so it needs mention.")
	}
}

// forEachKnownTarget calls visit for every target of steps whose value
// Terraform already knows, with the target's attribute path. Steps or targets
// that are still unknown (computed from other resources) are skipped; they are
// checked again once known.
func forEachKnownTarget(ctx context.Context, steps types.List, visit func(targetPath path.Path, target targetModel)) diag.Diagnostics {
	var diagnostics diag.Diagnostics
	diagnostics.Append(forEachKnownObject(ctx, steps, func(stepIndex int, step stepModel) {
		stepPath := path.Root("steps").AtListIndex(stepIndex)
		diagnostics.Append(forEachKnownObject(ctx, step.Targets, func(targetIndex int, target targetModel) {
			visit(stepPath.AtName("targets").AtListIndex(targetIndex), target)
		})...)
	})...)
	return diagnostics
}

// forEachKnownObject decodes every known element of a list of objects into
// Model and calls visit with its index.
func forEachKnownObject[Model any](ctx context.Context, list types.List, visit func(index int, element Model)) diag.Diagnostics {
	var diagnostics diag.Diagnostics
	if list.IsNull() || list.IsUnknown() {
		return diagnostics
	}
	for index, element := range list.Elements() {
		object, isObject := element.(types.Object)
		if !isObject || object.IsNull() || object.IsUnknown() {
			continue
		}
		var decoded Model
		diagnostics.Append(object.As(ctx, &decoded, basetypes.ObjectAsOptions{})...)
		if diagnostics.HasError() {
			return diagnostics
		}
		visit(index, decoded)
	}
	return diagnostics
}

// alternatives joins attribute names as "a or b", or "a, b or c".
func alternatives(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}

// isKnown reports a value that is neither null nor unknown.
func isKnown(value types.String) bool {
	return !value.IsNull() && !value.IsUnknown()
}

// sameKnownValue reports two known, equal values.
func sameKnownValue(first, second types.String) bool {
	return isKnown(first) && isKnown(second) && first.ValueString() == second.ValueString()
}

// looksLikeURL applies the engine's own webhook test.
func looksLikeURL(id string) bool {
	return strings.Contains(id, "https://") || strings.Contains(id, "http://")
}

// everyoneOnScheduleTargets plans an unset mode the way Read maps it back: as
// "everyone" on a schedule target, the mode Spike applies to an alarm stored
// without one, and as null on every other target. A configuration that never
// sets mode therefore plans no change, while a mode changed in the dashboard
// shows as drift back to "everyone".
func everyoneOnScheduleTargets() planmodifier.String { return everyoneOnScheduleTargetsModifier{} }

type everyoneOnScheduleTargetsModifier struct{}

func (everyoneOnScheduleTargetsModifier) Description(context.Context) string {
	return "defaults to \"everyone\" on a schedule target and stays null on any other target"
}

func (modifier everyoneOnScheduleTargetsModifier) MarkdownDescription(ctx context.Context) string {
	return modifier.Description(ctx)
}

func (everyoneOnScheduleTargetsModifier) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if !req.ConfigValue.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var scheduleID types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, req.Path.ParentPath().AtName("oncall_schedule_id"), &scheduleID)...)
	if scheduleID.IsNull() {
		resp.PlanValue = types.StringNull()
		return
	}
	resp.PlanValue = types.StringValue(oncallModeEveryone)
}
