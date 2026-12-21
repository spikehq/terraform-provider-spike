package alertroutingrule

import (
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// Condition types, spelled exactly as Spike's rule engine switches on them.
// They are kept in camelCase so an imported rule reads the same as the
// dashboard's JSON.
const (
	conditionAllIncidents                = "allIncidents"
	conditionIncidentMessage             = "incidentMessage"
	conditionIncidentDetails             = "incidentDetails"
	conditionIncidentOccurrence          = "incidentOccurrence"
	conditionIncidentOccurrenceTimeframe = "incidentOccurrenceTimeframe"
	conditionIncidentSuppressed          = "incidentSuppressed"
	conditionSuppressedInTimeframe       = "suppressedInTimeframe"
	conditionPriority                    = "priority"
	conditionSeverity                    = "severity"
	conditionIncidentTiming              = "incidentTiming"
	conditionIncidentDays                = "incidentDays"

	// The on-call conditions read the rota rather than the incident, at the
	// moment the incident arrives. oncallPaused reads whether a break pauses the
	// schedule's rotation, even when an override covers the break.
	conditionOncallCount    = "oncallCount"
	conditionOncallPerson   = "oncallPerson"
	conditionOncallOverride = "oncallOverride"
	conditionOncallPaused   = "oncallPaused"
)

// legacyConditionIncidentDayOfWeek is the engine's older name for
// incidentDays. Stored rules may still use it; it reads as incidentDays and is
// never written.
const legacyConditionIncidentDayOfWeek = "incidentDayOfWeek"

// conditionTypes lists every condition type the provider manages.
var conditionTypes = []string{
	conditionAllIncidents, conditionIncidentMessage, conditionIncidentDetails, conditionIncidentOccurrence,
	conditionIncidentOccurrenceTimeframe, conditionIncidentSuppressed, conditionSuppressedInTimeframe,
	conditionPriority, conditionSeverity, conditionIncidentTiming, conditionIncidentDays,
	conditionOncallCount, conditionOncallPerson, conditionOncallOverride, conditionOncallPaused,
}

// postCreationConditionTypes only become true after an incident exists
// (repeats and suppressed duplicates), so a route-to-other-team action, which
// runs while the incident is being created, never fires on them.
var postCreationConditionTypes = []string{
	conditionIncidentOccurrence, conditionIncidentOccurrenceTimeframe,
	conditionIncidentSuppressed, conditionSuppressedInTimeframe,
}

// Action types, spelled exactly as the engine switches on them.
// executePlaybook exists upstream but is not managed here: there is no
// playbook resource to reference, and the dashboard hides it too.
const (
	actionReassignIncident    = "reassignIncident"
	actionSuppressIncident    = "suppressIncident"
	actionAcknowledgeIncident = "acknowledgeIncident"
	actionResolveIncident     = "resolveIncident"
	actionChangeEscalation    = "changeEscalation"
	actionPriority            = "priority"
	actionSeverity            = "severity"
	actionOutboundWebhook     = "outboundWebhook"
	actionTimerResolve        = "timerResolve"
	actionRouteToOtherTeam    = "routeToOtherTeam"
	actionChangeIntegration   = "changeIntegration"
	actionPageTargets         = "pageTargets"

	// unmanagedActionExecutePlaybook is recognised only to refuse it with a
	// clear message when a stored rule uses it.
	unmanagedActionExecutePlaybook = "executePlaybook"
)

// actionTypes lists every action type the provider manages.
var actionTypes = []string{
	actionReassignIncident, actionSuppressIncident, actionAcknowledgeIncident, actionResolveIncident,
	actionChangeEscalation, actionPriority, actionSeverity, actionOutboundWebhook, actionTimerResolve,
	actionRouteToOtherTeam, actionChangeIntegration, actionPageTargets,
}

// The kinds of target a pageTargets action pages, spelled as Spike stores
// them.
const (
	targetKindUser        = "user"
	targetKindOncall      = "oncall"
	targetKindTeamMembers = "team_members"
	targetKindTeamOncall  = "team_oncall"
	targetKindEveryone    = "everyone"
)

// targetKinds lists every kind in the order the documentation shows them.
var targetKinds = []string{
	targetKindUser, targetKindOncall, targetKindTeamMembers, targetKindTeamOncall, targetKindEveryone,
}

// messageComparators are the comparators both text conditions understand.
var messageComparators = []string{
	"contains", "doesNotContain", "equals", "doesNotEqual", "startsWith", "endsWith", "regexMatch",
}

// numericComparators are understood by incidentDetails only. Both sides go
// through parseFloat.
var numericComparators = []string{"greaterThan", "lessThan", "greaterThanOrEqual", "lessThanOrEqual"}

// detailsComparators are every comparator incidentDetails understands.
var detailsComparators = append(append([]string{}, messageComparators...), numericComparators...)

// countComparators are the comparators an oncallCount condition understands
// (COUNT_COMPARATORS in the engine's oncall.js). Each is also one of
// detailsComparators, so the comparator attribute's validator admits them.
var countComparators = []string{
	"greaterThanOrEqual", "lessThanOrEqual", "equals", "greaterThan", "lessThan", "doesNotEqual",
}

// The states an oncallPerson condition asks about. notOnCall matches exactly
// when the person is not on call.
const (
	personOnCall    = "onCall"
	personNotOnCall = "notOnCall"
)

var personStates = []string{personOnCall, personNotOnCall}

// An oncallPerson condition's scopeKind on the wire: anywhere in the
// organisation, or on one named schedule. The provider derives it from
// whether oncall_schedule_id is set.
const (
	personScopeOrganisation = "org"
	personScopeSchedule     = "oncall"
)

// priorities and severities are Spike's fixed scales.
var (
	priorities = []string{"p1", "p2", "p3", "p4", "p5"}
	severities = []string{"sev1", "sev2", "sev3"}
)

// timerUnitSeconds are the units timerResolve accepts, with their length.
var timerUnitSeconds = map[string]int64{"minutes": 60, "hours": 60 * 60, "days": 24 * 60 * 60}

// timerResolveUnits lists timerUnitSeconds' keys in a stable order.
var timerResolveUnits = []string{"minutes", "hours", "days"}

// mostBranches is the most branches Spike accepts in one rule.
const mostBranches = 10

// ruleModel is the Terraform state and plan of one spike_alert_routing_rule.
//
// A rule is written in one of two forms. The one-branch form sets
// condition_groups and actions, as every configuration written before
// branches does. The branches form sets branches instead, and is the only
// form for a rule with more than one branch.
type ruleModel struct {
	ID              types.String `tfsdk:"id"`
	TeamID          types.String `tfsdk:"team_id"`
	Name            types.String `tfsdk:"name"`
	Description     types.String `tfsdk:"description"`
	Enabled         types.Bool   `tfsdk:"enabled"`
	IntegrationIDs  types.Set    `tfsdk:"integration_ids"`
	ServiceIDs      types.Set    `tfsdk:"service_ids"`
	ConditionGroups types.List   `tfsdk:"condition_groups"`
	Actions         types.List   `tfsdk:"actions"`
	Branches        types.List   `tfsdk:"branches"`
	Version         types.Int64  `tfsdk:"version"`
}

// branchModel is one branch: what it checks and what it then does. Its id
// and name are Spike's.
type branchModel struct {
	ID              types.String `tfsdk:"id"`
	Name            types.String `tfsdk:"name"`
	ConditionGroups types.List   `tfsdk:"condition_groups"`
	Actions         types.List   `tfsdk:"actions"`
}

// conditionGroupModel is one OR'd group of AND'd conditions.
type conditionGroupModel struct {
	Conditions types.List `tfsdk:"conditions"`
}

// conditionModel is one condition. Which attributes apply depends on Type.
type conditionModel struct {
	Type             types.String `tfsdk:"type"`
	Comparator       types.String `tfsdk:"comparator"`
	Text             types.String `tfsdk:"text"`
	Keypair          types.String `tfsdk:"keypair"`
	Occurrences      types.Int64  `tfsdk:"occurrences"`
	TimeframeMinutes types.Int64  `tfsdk:"timeframe_minutes"`
	Priority         types.String `tfsdk:"priority"`
	Severity         types.String `tfsdk:"severity"`
	Start            types.String `tfsdk:"start"`
	End              types.String `tfsdk:"end"`
	Timezone         types.String `tfsdk:"timezone"`
	Days             types.Set    `tfsdk:"days"`
	TeamID           types.String `tfsdk:"team_id"`
	OncallScheduleID types.String `tfsdk:"oncall_schedule_id"`
	UserID           types.String `tfsdk:"user_id"`
	Count            types.Int64  `tfsdk:"count"`
	State            types.String `tfsdk:"state"`
}

// actionModel is one action. Which attributes apply depends on Type.
type actionModel struct {
	Type                     types.String `tfsdk:"type"`
	UserID                   types.String `tfsdk:"user_id"`
	OncallScheduleID         types.String `tfsdk:"oncall_schedule_id"`
	TeamID                   types.String `tfsdk:"team_id"`
	EscalationPolicyID       types.String `tfsdk:"escalation_policy_id"`
	OutboundWebhookID        types.String `tfsdk:"outbound_webhook_id"`
	DestinationTeamID        types.String `tfsdk:"destination_team_id"`
	DestinationIntegrationID types.String `tfsdk:"destination_integration_id"`
	Priority                 types.String `tfsdk:"priority"`
	Severity                 types.String `tfsdk:"severity"`
	SendAlert                types.Bool   `tfsdk:"send_alert"`
	After                    types.Int64  `tfsdk:"after"`
	Unit                     types.String `tfsdk:"unit"`
	Targets                  types.Set    `tfsdk:"targets"`
}

// pageTargetModel is one target of a pageTargets action.
type pageTargetModel struct {
	Kind   types.String `tfsdk:"kind"`
	ID     types.String `tfsdk:"id"`
	TeamID types.String `tfsdk:"team_id"`
}

// conditionAttributeTypes, conditionGroupAttributeTypes and
// actionAttributeTypes describe the nested objects for building values.
var (
	conditionAttributeTypes = map[string]attr.Type{
		"type":               types.StringType,
		"comparator":         types.StringType,
		"text":               types.StringType,
		"keypair":            types.StringType,
		"occurrences":        types.Int64Type,
		"timeframe_minutes":  types.Int64Type,
		"priority":           types.StringType,
		"severity":           types.StringType,
		"start":              types.StringType,
		"end":                types.StringType,
		"timezone":           types.StringType,
		"days":               types.SetType{ElemType: types.Int64Type},
		"team_id":            types.StringType,
		"oncall_schedule_id": types.StringType,
		"user_id":            types.StringType,
		"count":              types.Int64Type,
		"state":              types.StringType,
	}
	conditionObjectType          = types.ObjectType{AttrTypes: conditionAttributeTypes}
	conditionGroupAttributeTypes = map[string]attr.Type{
		"conditions": types.ListType{ElemType: conditionObjectType},
	}
	conditionGroupObjectType = types.ObjectType{AttrTypes: conditionGroupAttributeTypes}

	pageTargetAttributeTypes = map[string]attr.Type{
		"kind":    types.StringType,
		"id":      types.StringType,
		"team_id": types.StringType,
	}
	pageTargetObjectType = types.ObjectType{AttrTypes: pageTargetAttributeTypes}

	actionAttributeTypes = map[string]attr.Type{
		"type":                       types.StringType,
		"user_id":                    types.StringType,
		"oncall_schedule_id":         types.StringType,
		"team_id":                    types.StringType,
		"escalation_policy_id":       types.StringType,
		"outbound_webhook_id":        types.StringType,
		"destination_team_id":        types.StringType,
		"destination_integration_id": types.StringType,
		"priority":                   types.StringType,
		"severity":                   types.StringType,
		"send_alert":                 types.BoolType,
		"after":                      types.Int64Type,
		"unit":                       types.StringType,
		"targets":                    types.SetType{ElemType: pageTargetObjectType},
	}
	actionObjectType = types.ObjectType{AttrTypes: actionAttributeTypes}

	branchAttributeTypes = map[string]attr.Type{
		"id":               types.StringType,
		"name":             types.StringType,
		"condition_groups": types.ListType{ElemType: conditionGroupObjectType},
		"actions":          types.ListType{ElemType: actionObjectType},
	}
	branchObjectType = types.ObjectType{AttrTypes: branchAttributeTypes}
)

// ruleSchema is the spike_alert_routing_rule schema.
func ruleSchema() schema.Schema {
	return schema.Schema{
		MarkdownDescription: "An alert routing rule (called an *alert rule* in the Spike dashboard) belongs to one " +
			"team. When an incident from the integrations it covers matches its `condition_groups`, Spike runs " +
			"its `actions` in order: add a responder (a person, a person through their team, or another team's " +
			"on-call), page people, teams, on-call people or everyone, suppress, acknowledge, resolve, change the " +
			"escalation policy, set " +
			"priority or severity, call an outbound webhook, resolve on a timer, route to another team, or move " +
			"the incident to another integration.\n\n" +
			"Destroying a rule **archives** it; the Spike API cannot undo an archive. Archived rules still count " +
			"toward your Spike subscription's alert rule limit, so avoid needless replacements: changing " +
			"`team_id` replaces the rule. Every create, settings change and destroy emails the organisation's " +
			"admins (turning a rule on or off with `enabled` does not).\n\n" +
			"A rule is either one set of `condition_groups` and `actions`, or an if/else written as `branches`: " +
			"Spike checks the branches in order and runs the actions of the first one whose conditions match. A " +
			"rule edited in the dashboard into more than one branch must be written as `branches`.\n\n" +
			"Rules that use a playbook action, that use condition or action types or action shapes this provider " +
			"does not know, or " +
			"that the dashboard scoped to services only (with no integrations) cannot be imported: manage those in " +
			"the dashboard.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Rule id (24 hexadecimal characters).",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"team_id": schema.StringAttribute{
				MarkdownDescription: "Id of the team that owns the rule (24 hexadecimal characters, not the team's " +
					"short uid). Defaults to the provider's `team_id`. Changing it replaces the rule: a new rule is " +
					"created in the new team and the old one is archived.",
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					stringplanmodifier.RequiresReplace(),
				},
				Validators: []validator.String{validators.ObjectID()},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Rule name, shown in the Spike dashboard. It must not start or end with " +
					"whitespace. Spike does not require names to be unique.",
				Required: true,
				// Spike trims names with JavaScript's trim, so surrounding
				// whitespace would come back different from the plan.
				Validators: []validator.String{validators.Trimmed()},
			},
			"description": schema.StringAttribute{
				MarkdownDescription: "What the rule is for. Omit it for no description; an empty string is rejected.",
				Optional:            true,
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"enabled": schema.BoolAttribute{
				MarkdownDescription: "Whether Spike evaluates the rule. Defaults to `true`.",
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(true),
			},
			"integration_ids": schema.SetAttribute{
				MarkdownDescription: "Ids of the integrations whose incidents the rule applies to. Omit it to apply " +
					"the rule to every integration of the team; an empty set is rejected. These are integration " +
					"ids, not tokens.",
				ElementType: types.StringType,
				Optional:    true,
				Validators: []validator.Set{
					setvalidator.SizeAtLeast(1),
					setvalidator.ValueStringsAre(validators.ObjectID()),
				},
			},
			"service_ids": schema.SetAttribute{
				MarkdownDescription: "Ids of services whose incidents the rule also applies to. Requires " +
					"`integration_ids`: without integrations Spike ignores services and applies the rule to every " +
					"integration.",
				ElementType: types.StringType,
				Optional:    true,
				Validators: []validator.Set{
					setvalidator.SizeAtLeast(1),
					setvalidator.ValueStringsAre(validators.ObjectID()),
					// Spike turns a services-only scope into "all integrations"
					// without saying so.
					setvalidator.AlsoRequires(path.MatchRoot("integration_ids")),
				},
			},
			"condition_groups": schema.ListNestedAttribute{
				MarkdownDescription: "When the rule matches. The rule matches when ANY group matches, and a group " +
					"matches when ALL of its conditions do. At least one. Set `condition_groups` and `actions`, or " +
					"`branches`.",
				Optional: true,
				Validators: []validator.List{
					listvalidator.SizeAtLeast(1),
					listvalidator.ExactlyOneOf(path.MatchRoot("branches")),
				},
				NestedObject: schema.NestedAttributeObject{Attributes: conditionGroupAttributes()},
			},
			"actions": schema.ListNestedAttribute{
				MarkdownDescription: "What the rule does, in order. At least one. Set `condition_groups` and " +
					"`actions`, or `branches`.",
				Optional: true,
				Validators: []validator.List{
					listvalidator.SizeAtLeast(1),
					listvalidator.ExactlyOneOf(path.MatchRoot("branches")),
				},
				NestedObject: schema.NestedAttributeObject{Attributes: actionAttributes()},
			},
			"branches": schema.ListNestedAttribute{
				MarkdownDescription: "The rule as an if/else, instead of `condition_groups` and `actions`: 1 to " +
					fmt.Sprint(mostBranches) + " branches. Spike checks them in order and runs the `actions` of the " +
					"first branch whose `condition_groups` match; the branches after it are not checked. A rule " +
					"with one branch works exactly like one written with `condition_groups` and `actions`.\n\n" +
					"In a rule with more than one branch:\n\n" +
					"- only the last branch may match every incident (a condition group of `allIncidents`);\n" +
					"- an else (a last branch that matches every incident) cannot be added: Spike refuses a new one. " +
					"The branch the rule ends with in Spike, when it matches every incident, is kept as the else, " +
					"together with its `id`: an else the rule already has, or the only branch of a rule that " +
					"matches every incident, to which branches may be added above;\n" +
					"- `incidentSuppressed` and `suppressedInTimeframe` conditions are refused, because Spike " +
					"chooses the branch before the incident exists.\n\n" +
					"Needs a Spike API that serves alert rule branches.",
				Optional: true,
				Validators: []validator.List{
					listvalidator.SizeBetween(1, mostBranches),
				},
				NestedObject: schema.NestedAttributeObject{Attributes: branchAttributes()},
			},
			"version": schema.Int64Attribute{
				MarkdownDescription: "Spike's version of the rule, which moves on every change of its settings. An " +
					"update sends the version Terraform last read, so Spike refuses it when the rule was changed " +
					"outside Terraform since; run `terraform apply` again to see and apply the difference.",
				Computed: true,
			},
		},
	}
}

func branchAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"id": schema.StringAttribute{
			MarkdownDescription: "Spike's id of the branch. A branch keeps its id while its conditions and " +
				"actions stay the same, wherever it moves; a changed branch takes the id of a changed or removed " +
				"branch in its place, and a branch added beyond them gets a new id. An else keeps the id of " +
				"the branch the rule ends with in Spike when that branch matches every incident, and no other " +
				"branch takes it.",
			Computed: true,
		},
		"name": schema.StringAttribute{
			MarkdownDescription: "The branch's name, as Spike stores it. Terraform keeps it and never sets it. The " +
				"first branch goes by the rule's `name` and has none.",
			Computed: true,
		},
		"condition_groups": schema.ListNestedAttribute{
			MarkdownDescription: "When the branch runs, as the rule's `condition_groups`: ANY group, each of " +
				"ALL its conditions. At least one.",
			Required:     true,
			Validators:   []validator.List{listvalidator.SizeAtLeast(1)},
			NestedObject: schema.NestedAttributeObject{Attributes: conditionGroupAttributes()},
		},
		"actions": schema.ListNestedAttribute{
			MarkdownDescription: "What the branch does, in order, as the rule's `actions`. At least one.",
			Required:            true,
			Validators:          []validator.List{listvalidator.SizeAtLeast(1)},
			NestedObject:        schema.NestedAttributeObject{Attributes: actionAttributes()},
		},
	}
}

func conditionGroupAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"conditions": schema.ListNestedAttribute{
			MarkdownDescription: "Conditions that must all match. An empty group would match every incident, so " +
				"use a single `allIncidents` condition for that.",
			Required:     true,
			Validators:   []validator.List{listvalidator.SizeAtLeast(1)},
			NestedObject: schema.NestedAttributeObject{Attributes: conditionAttributes()},
		},
	}
}

func conditionAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"type": schema.StringAttribute{
			MarkdownDescription: "One of " + quotedList(conditionTypes) + ". `allIncidents` must be the only " +
				"condition in its group. The `oncall…` types read the rota rather than the incident, when the " +
				"incident arrives: while one is true it matches every incident the rule applies to, so a rule for " +
				"every integration takes them all.",
			Required:   true,
			Validators: []validator.String{stringvalidator.OneOf(conditionTypes...)},
		},
		"comparator": schema.StringAttribute{
			MarkdownDescription: "How `text` is compared, for `incidentMessage` (" + quotedList(messageComparators) +
				") and `incidentDetails` (those, plus " + quotedList(numericComparators) + "), which ignore " +
				"case, and how `oncallCount` compares `count` (" + quotedList(countComparators) + ").",
			Optional:   true,
			Validators: []validator.String{stringvalidator.OneOf(detailsComparators...)},
		},
		"text": schema.StringAttribute{
			MarkdownDescription: "Text, number or regular expression compared against the incident message " +
				"(`incidentMessage`) or a payload value (`incidentDetails`).",
			Optional:   true,
			Validators: []validator.String{validators.Trimmed()},
		},
		"keypair": schema.StringAttribute{
			MarkdownDescription: "Dotted path of the payload value `incidentDetails` compares, e.g. " +
				"`labels.environment` or `alerts[0].status`.",
			Optional:   true,
			Validators: []validator.String{validators.Trimmed()},
		},
		"occurrences": schema.Int64Attribute{
			MarkdownDescription: "How many times the incident must have occurred (`incidentOccurrence`, " +
				"`incidentOccurrenceTimeframe`) or been suppressed (`incidentSuppressed`, `suppressedInTimeframe`).",
			Optional:   true,
			Validators: []validator.Int64{int64validator.AtLeast(1)},
		},
		"timeframe_minutes": schema.Int64Attribute{
			MarkdownDescription: "Window, in minutes, for `incidentOccurrenceTimeframe` and `suppressedInTimeframe`.",
			Optional:            true,
			Validators:          []validator.Int64{int64validator.AtLeast(1)},
		},
		"priority": schema.StringAttribute{
			MarkdownDescription: "Priority the incident must have (`priority`): one of " + quotedList(priorities) + ".",
			Optional:            true,
			Validators:          []validator.String{stringvalidator.OneOf(priorities...)},
		},
		"severity": schema.StringAttribute{
			MarkdownDescription: "Severity the incident must have (`severity`): one of " + quotedList(severities) + ".",
			Optional:            true,
			Validators:          []validator.String{stringvalidator.OneOf(severities...)},
		},
		"start": schema.StringAttribute{
			MarkdownDescription: "Start of the `incidentTiming` window, `HH:MM` (24-hour). A window whose end is " +
				"before its start runs overnight.",
			Optional:   true,
			Validators: []validator.String{validators.ClockTime()},
		},
		"end": schema.StringAttribute{
			MarkdownDescription: "End of the `incidentTiming` window, `HH:MM` (24-hour), inclusive.",
			Optional:            true,
			Validators:          []validator.String{validators.ClockTime()},
		},
		"timezone": schema.StringAttribute{
			MarkdownDescription: "IANA time zone for `incidentTiming` and `incidentDays`, e.g. `Europe/London`. " +
				"Spike uses UTC when it is omitted.",
			Optional:   true,
			Validators: []validator.String{validators.TimeZone()},
		},
		"days": schema.SetAttribute{
			MarkdownDescription: "Days of the week for `incidentDays`, 0 (Sunday) to 6 (Saturday).",
			ElementType:         types.Int64Type,
			Optional:            true,
			Validators: []validator.Set{
				setvalidator.SizeAtLeast(1),
				setvalidator.ValueInt64sAre(int64validator.Between(0, 6)),
			},
		},
		"team_id": schema.StringAttribute{
			MarkdownDescription: "Team the on-call schedule belongs to (`oncallCount`, `oncallOverride`, " +
				"`oncallPaused`, and `oncallPerson` with `oncall_schedule_id`). On `oncallCount` without " +
				"`oncall_schedule_id` it is the team whose schedules are all counted.",
			Optional:   true,
			Validators: []validator.String{validators.ObjectID()},
		},
		"oncall_schedule_id": schema.StringAttribute{
			MarkdownDescription: "On-call schedule the condition reads, from the `spike_oncall_schedule` data " +
				"source. It must belong to `team_id`. Required for `oncallOverride` and `oncallPaused`; omit it " +
				"on `oncallCount` to count every schedule of the team, and on `oncallPerson` to ask whether the " +
				"person is on call anywhere in the organisation.",
			Optional:   true,
			Validators: []validator.String{validators.ObjectID()},
		},
		"user_id": schema.StringAttribute{
			MarkdownDescription: "Person `oncallPerson` asks about, from the `spike_user` data source.",
			Optional:            true,
			Validators:          []validator.String{validators.ObjectID()},
		},
		"count": schema.Int64Attribute{
			MarkdownDescription: "How many people `oncallCount` compares against, using `comparator` (one of " +
				quotedList(countComparators) + "). Each person counts once. `equals` 0 means nobody is on call.",
			Optional:   true,
			Validators: []validator.Int64{int64validator.AtLeast(0)},
		},
		"state": schema.StringAttribute{
			MarkdownDescription: "Whether `oncallPerson` matches while the person is on call (`onCall`) or while " +
				"they are not (`notOnCall`).",
			Optional:   true,
			Validators: []validator.String{stringvalidator.OneOf(personStates...)},
		},
	}
}

func actionAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"type": schema.StringAttribute{
			MarkdownDescription: "One of " + quotedList(actionTypes) + ".",
			Required:            true,
			Validators:          []validator.String{stringvalidator.OneOf(actionTypes...)},
		},
		"user_id": schema.StringAttribute{
			MarkdownDescription: "Id of the user to add as a responder (`reassignIncident`), from the `spike_user` " +
				"data source. The user may be in any team of the organisation. Set exactly one of `user_id` and " +
				"`oncall_schedule_id`.",
			Optional:   true,
			Validators: []validator.String{validators.ObjectID()},
		},
		"oncall_schedule_id": schema.StringAttribute{
			MarkdownDescription: "Id of an on-call schedule whose on-call person, when the rule fires, is added " +
				"as a responder (`reassignIncident`). The schedule may belong to any team; when a private team " +
				"owns the incident, it is then shared with the schedule's teams. Spike refuses a schedule of a " +
				"private team the API key cannot open as not found.",
			Optional:   true,
			Validators: []validator.String{validators.ObjectID()},
		},
		"team_id": schema.StringAttribute{
			MarkdownDescription: "With `user_id` (`reassignIncident`): the team the user is added through. The " +
				"user must be a member of it, and when a private team owns the incident, the incident is shared " +
				"with it. Omit it to add the user without sharing the incident with anyone.",
			Optional:   true,
			Validators: []validator.String{validators.ObjectID()},
		},
		"escalation_policy_id": schema.StringAttribute{
			MarkdownDescription: "Id of the escalation policy to switch the incident to (`changeEscalation`).",
			Optional:            true,
			Validators:          []validator.String{validators.ObjectID()},
		},
		"outbound_webhook_id": schema.StringAttribute{
			MarkdownDescription: "Id of the outbound webhook to call (`outboundWebhook`). It must belong to the " +
				"rule's team.",
			Optional:   true,
			Validators: []validator.String{validators.ObjectID()},
		},
		"destination_team_id": schema.StringAttribute{
			MarkdownDescription: "Id of the team to hand the incident to (`routeToOtherTeam`). It must differ " +
				"from the rule's team.",
			Optional:   true,
			Validators: []validator.String{validators.ObjectID()},
		},
		"destination_integration_id": schema.StringAttribute{
			MarkdownDescription: "Id of the integration the incident moves to: one of the destination team's " +
				"integrations (`routeToOtherTeam`), or one of the rule's own team (`changeIntegration`).",
			Optional:   true,
			Validators: []validator.String{validators.ObjectID()},
		},
		"priority": schema.StringAttribute{
			MarkdownDescription: "Priority to set (`priority`): one of " + quotedList(priorities) + ".",
			Optional:            true,
			Validators:          []validator.String{stringvalidator.OneOf(priorities...)},
		},
		"severity": schema.StringAttribute{
			MarkdownDescription: "Severity to set (`severity`): one of " + quotedList(severities) + ".",
			Optional:            true,
			Validators:          []validator.String{stringvalidator.OneOf(severities...)},
		},
		"send_alert": schema.BoolAttribute{
			MarkdownDescription: "For `acknowledgeIncident` and `resolveIncident`: whether responders are still " +
				"alerted. Omitting it behaves like `false`.",
			Optional: true,
		},
		"after": schema.Int64Attribute{
			MarkdownDescription: "How long `timerResolve` waits before resolving the incident, in `unit`s. At " +
				"most a year: 525600 minutes, 8760 hours or 365 days.",
			Optional:   true,
			Validators: []validator.Int64{int64validator.AtLeast(1)},
		},
		"unit": schema.StringAttribute{
			MarkdownDescription: "Unit of `after`: one of " + quotedList(timerResolveUnits) + ".",
			Optional:            true,
			Validators:          []validator.String{stringvalidator.OneOf(timerResolveUnits...)},
		},
		"targets": schema.SetNestedAttribute{
			MarkdownDescription: "Who `pageTargets` pages when the rule fires, after the incident is created. At " +
				"least one. A page only alerts people: nobody it reaches is added as a responder (a " +
				"`reassignIncident` action does that). When a private team owns the incident, it is shared with " +
				"the teams the people are paged through; an incident a public team owns is already open to the " +
				"whole organisation and is never shared. Spike sets no size limit: `everyone` or a large team is " +
				"paged as asked.",
			Optional:     true,
			Validators:   []validator.Set{setvalidator.SizeAtLeast(1)},
			NestedObject: schema.NestedAttributeObject{Attributes: pageTargetAttributes()},
		},
	}
}

func pageTargetAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"kind": schema.StringAttribute{
			MarkdownDescription: "`user` pages one person; `oncall` whoever is on call on a schedule; " +
				"`team_members` every active member of a team; `team_oncall` everyone on call across a team's " +
				"schedules; `everyone` every active member of the organisation.",
			Required:   true,
			Validators: []validator.String{stringvalidator.OneOf(targetKinds...)},
		},
		"id": schema.StringAttribute{
			MarkdownDescription: "The user (`user`), on-call schedule (`oncall`) or team (`team_members`, " +
				"`team_oncall`) to page. Omit it for `everyone`. Users, schedules and teams of any team may be " +
				"paged; one in a private team the API key cannot open is refused as not found.",
			Optional:   true,
			Validators: []validator.String{validators.ObjectID()},
		},
		"team_id": schema.StringAttribute{
			MarkdownDescription: "For `user`: the team the person is paged through, which the incident is shared " +
				"with when a private team owns it. The person must be a member of it. It is required when the person belongs to several " +
				"teams; for a person in one team, that team is used.",
			Optional:   true,
			Validators: []validator.String{validators.ObjectID()},
		},
	}
}

// quotedList renders values as "`a`, `b` or `c`" for attribute descriptions.
func quotedList(values []string) string {
	quoted := make([]string, len(values))
	for index, value := range values {
		quoted[index] = "`" + value + "`"
	}
	if len(quoted) == 1 {
		return quoted[0]
	}
	return strings.Join(quoted[:len(quoted)-1], ", ") + " or " + quoted[len(quoted)-1]
}
