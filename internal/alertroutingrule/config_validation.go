package alertroutingrule

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	// Embed the IANA time zone database so time zone validation does not
	// depend on the machine running Terraform.

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// Spike stores conditions and actions as schemaless JSON and validates little
// about them, so the shape of a mistake decides what happens at incident time:
// an unknown or empty condition can match every incident, while a malformed
// one can make the whole rule silently never match. So the provider checks the
// shape of every condition and action itself, before anything reaches the API.

// attributeRequirements says which attributes a condition or action type
// needs and which it may take. Every other attribute must be left unset:
// Spike would store it and ignore it.
type attributeRequirements struct {
	required []string
	optional []string
}

// conditionRequirements follows what each condition type of Spike's engine
// reads.
var conditionRequirements = map[string]attributeRequirements{
	conditionAllIncidents:                {},
	conditionIncidentMessage:             {required: []string{"comparator", "text"}},
	conditionIncidentDetails:             {required: []string{"comparator", "keypair", "text"}},
	conditionIncidentOccurrence:          {required: []string{"occurrences"}},
	conditionIncidentOccurrenceTimeframe: {required: []string{"occurrences", "timeframe_minutes"}},
	conditionIncidentSuppressed:          {required: []string{"occurrences"}},
	conditionSuppressedInTimeframe:       {required: []string{"occurrences", "timeframe_minutes"}},
	conditionPriority:                    {required: []string{"priority"}},
	conditionSeverity:                    {required: []string{"severity"}},
	conditionIncidentTiming:              {required: []string{"start", "end"}, optional: []string{"timezone"}},
	conditionIncidentDays:                {required: []string{"days"}, optional: []string{"timezone"}},
	// The on-call conditions need what Spike's condition validation
	// requires. An oncallPerson names a schedule and its team together, or
	// neither: see checkOncallPersonScope.
	conditionOncallCount:    {required: []string{"team_id", "comparator", "count"}, optional: []string{"oncall_schedule_id"}},
	conditionOncallPerson:   {required: []string{"user_id", "state"}, optional: []string{"oncall_schedule_id", "team_id"}},
	conditionOncallOverride: {required: []string{"team_id", "oncall_schedule_id"}},
	conditionOncallPaused:   {required: []string{"team_id", "oncall_schedule_id"}},
}

// actionRequirements follows what each action reads and what Spike's routing
// validation requires.
var actionRequirements = map[string]attributeRequirements{
	// Exactly one of user_id and oncall_schedule_id, and team_id only with
	// user_id: see checkResponderShape.
	actionReassignIncident:    {optional: []string{"user_id", "oncall_schedule_id", "team_id"}},
	actionSuppressIncident:    {},
	actionAcknowledgeIncident: {optional: []string{"send_alert"}},
	actionResolveIncident:     {optional: []string{"send_alert"}},
	actionChangeEscalation:    {required: []string{"escalation_policy_id"}},
	actionPriority:            {required: []string{"priority"}},
	actionSeverity:            {required: []string{"severity"}},
	actionOutboundWebhook:     {required: []string{"outbound_webhook_id"}},
	actionTimerResolve:        {required: []string{"after", "unit"}},
	actionRouteToOtherTeam:    {required: []string{"destination_team_id", "destination_integration_id"}},
	actionChangeIntegration:   {required: []string{"destination_integration_id"}},
	actionPageTargets:         {required: []string{"targets"}},
}

// actionsAllowedAlongsideRouting are the only actions Spike accepts in a rule
// that routes to another team.
var actionsAllowedAlongsideRouting = []string{actionRouteToOtherTeam, actionPriority, actionSeverity}

// timerResolveLimitSeconds is the longest timerResolve delay. The server does
// not cap it, but the dashboard refuses anything beyond a year, so the
// provider does too.
const timerResolveLimitSeconds = 365 * 24 * 60 * 60

// numericTextPattern accepts the decimal numbers that JavaScript's isNaN and
// parseFloat agree on. Hexadecimal or "Infinity" pass isNaN but parseFloat
// reads them differently.
var numericTextPattern = regexp.MustCompile(`^[-+]?(\d+\.?\d*|\.\d+)([eE][-+]?\d+)?$`)

// ValidateConfig checks each condition and action against its type and the
// combinations Spike refuses or mishandles.
func (r *alertRoutingRuleResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config ruleModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	conditionTypesInUse := validateConditionGroups(config.ConditionGroups, &resp.Diagnostics)
	actionTypesInUse := validateActions(config.Actions, &resp.Diagnostics)
	warnAboutRoutingThatNeverFires(conditionTypesInUse, actionTypesInUse, &resp.Diagnostics)
}

// validateConditionGroups checks every condition and returns the condition
// types in use.
func validateConditionGroups(groups types.List, diagnostics *diag.Diagnostics) []string {
	var typesInUse []string
	for _, group := range knownObjects(groups) {
		conditions, isList := group.object.Attributes()["conditions"].(types.List)
		if !isList {
			continue
		}
		conditionsPath := path.Root("condition_groups").AtListIndex(group.index).AtName("conditions")
		conditionCount := len(conditions.Elements())

		for _, condition := range knownObjects(conditions) {
			attributes := condition.object.Attributes()
			conditionPath := conditionsPath.AtListIndex(condition.index)
			conditionType, known := knownString(attributes["type"])
			requirements, isManagedType := conditionRequirements[conditionType]
			if !known || !isManagedType {
				continue // an unknown type is reported by the attribute's OneOf validator
			}
			typesInUse = append(typesInUse, conditionType)

			checkAttributesForType(conditionPath, "condition", conditionType, requirements, attributes, diagnostics)
			checkConditionValues(conditionPath, conditionType, attributes, diagnostics)

			if conditionType == conditionAllIncidents && conditionCount > 1 {
				// allIncidents resets the group's result to true, silently
				// discarding the conditions before it.
				diagnostics.AddAttributeError(conditionPath.AtName("type"), "allIncidents must stand alone",
					"An allIncidents condition must be the only condition in its group: Spike's engine lets it "+
						"override the conditions before it. Put it in a group of its own, or remove it.")
			}
		}
	}
	return typesInUse
}

// checkConditionValues checks the values that depend on the condition type.
func checkConditionValues(conditionPath path.Path, conditionType string, attributes map[string]attr.Value, diagnostics *diag.Diagnostics) {
	comparator, comparatorKnown := knownString(attributes["comparator"])
	text, textKnown := knownString(attributes["text"])

	if conditionType == conditionIncidentMessage && comparatorKnown && !slices.Contains(messageComparators, comparator) {
		diagnostics.AddAttributeError(conditionPath.AtName("comparator"), "Comparator not supported here",
			fmt.Sprintf("incidentMessage conditions support %s. Numeric comparators only work on incidentDetails.",
				quotedList(messageComparators)))
	}

	if conditionType == conditionIncidentDetails && comparatorKnown && textKnown &&
		slices.Contains(numericComparators, comparator) && !numericTextPattern.MatchString(text) {
		diagnostics.AddAttributeError(conditionPath.AtName("text"), "Text must be a number",
			fmt.Sprintf("The %s comparator compares numbers, but %q is not a decimal number, so the condition "+
				"would never match.", comparator, text))
	}

	if conditionType == conditionOncallCount && comparatorKnown && !slices.Contains(countComparators, comparator) {
		diagnostics.AddAttributeError(conditionPath.AtName("comparator"), "Comparator not supported here",
			fmt.Sprintf("oncallCount conditions compare a number of people and support %s.",
				quotedList(countComparators)))
	}

	if conditionType == conditionOncallPerson {
		checkOncallPersonScope(conditionPath, attributes, diagnostics)
	}

	if comparatorKnown && textKnown && comparator == "regexMatch" {
		for _, warning := range regularExpressionWarnings(conditionType, text) {
			diagnostics.AddAttributeWarning(conditionPath.AtName("text"), "Regular expression may not behave as expected", warning)
		}
	}
}

// checkOncallPersonScope requires an oncallPerson's schedule and team
// together. With both, the condition asks about that one schedule; with
// neither, about the whole organisation. Spike refuses a schedule scope
// without the team it was picked through, and a team alone would be stored
// and ignored.
func checkOncallPersonScope(conditionPath path.Path, attributes map[string]attr.Value, diagnostics *diag.Diagnostics) {
	schedule := attributes["oncall_schedule_id"]
	team := attributes["team_id"]
	if schedule.IsUnknown() || team.IsUnknown() || schedule.IsNull() == team.IsNull() {
		return
	}
	missing := "team_id"
	if schedule.IsNull() {
		missing = "oncall_schedule_id"
	}
	diagnostics.AddAttributeError(conditionPath.AtName(missing), "Schedule and team go together",
		"An oncallPerson condition names an on-call schedule and the team it belongs to together, to ask whether "+
			"the person is on call on that schedule, or neither, to ask whether they are on call anywhere in the "+
			"organisation.")
}

var (
	uppercaseEscapePattern = regexp.MustCompile(`\\[A-Z]`)
	unicodeClassPattern    = regexp.MustCompile(`\\[pP]\{[^}]*\}`)
	escapeSequencePattern  = regexp.MustCompile(`\\.`)
	uppercaseLetterPattern = regexp.MustCompile(`[A-Z]`)
)

// regularExpressionWarnings flags patterns that cannot work the way they
// read. Spike lowercases incidentMessage patterns along with the message,
// which turns \S \W \D \B into their opposites; for incidentDetails it
// lowercases the value but not the pattern, so uppercase letters can never
// match. A pattern that throws makes the whole rule never match.
func regularExpressionWarnings(conditionType, pattern string) []string {
	var warnings []string
	if _, err := regexp.Compile(pattern); err != nil {
		warnings = append(warnings, fmt.Sprintf("Spike evaluates patterns as JavaScript regular expressions, and "+
			"this one could not be checked (%v). If JavaScript cannot compile it either, the whole rule never "+
			"matches.", err))
	}
	switch conditionType {
	case conditionIncidentMessage:
		if uppercaseEscapePattern.MatchString(pattern) {
			warnings = append(warnings, "Spike lowercases incidentMessage patterns before using them, so an "+
				`uppercase escape such as \S, \W, \D or \B becomes \s, \w, \d or \b and matches the opposite.`)
		}
	case conditionIncidentDetails:
		withoutEscapes := escapeSequencePattern.ReplaceAllString(unicodeClassPattern.ReplaceAllString(pattern, ""), "")
		if uppercaseLetterPattern.MatchString(withoutEscapes) {
			warnings = append(warnings, "Spike lowercases the payload value but not an incidentDetails pattern, "+
				"so uppercase letters in the pattern can never match. Write the pattern in lowercase.")
		}
	}
	return warnings
}

// validateActions checks every action and the combinations Spike refuses,
// and returns the action types in use.
func validateActions(actions types.List, diagnostics *diag.Diagnostics) []string {
	var inUse []actionInUse
	for _, element := range knownObjects(actions) {
		attributes := element.object.Attributes()
		actionPath := path.Root("actions").AtListIndex(element.index)
		actionType, known := knownString(attributes["type"])
		requirements, isManagedType := actionRequirements[actionType]
		if !known || !isManagedType {
			continue // an unknown type is reported by the attribute's OneOf validator
		}
		inUse = append(inUse, actionInUse{actionType: actionType, typePath: actionPath.AtName("type")})

		checkAttributesForType(actionPath, "action", actionType, requirements, attributes, diagnostics)
		switch actionType {
		case actionTimerResolve:
			checkTimerResolveDelay(actionPath, attributes, diagnostics)
		case actionReassignIncident:
			checkResponderShape(actionPath, attributes, diagnostics)
		case actionPageTargets:
			checkPageTargetShapes(actionPath, attributes, diagnostics)
		}
	}
	checkActionCombinations(inUse, diagnostics)

	typesInUse := make([]string, 0, len(inUse))
	for _, action := range inUse {
		typesInUse = append(typesInUse, action.actionType)
	}
	return typesInUse
}

// actionInUse is a configured action whose type is known.
type actionInUse struct {
	actionType string
	typePath   path.Path
}

// checkActionCombinations mirrors Spike's routing validation, so the plan
// fails instead of the apply.
func checkActionCombinations(inUse []actionInUse, diagnostics *diag.Diagnostics) {
	var routing, integrationChanges []actionInUse
	for _, action := range inUse {
		switch action.actionType {
		case actionRouteToOtherTeam:
			routing = append(routing, action)
		case actionChangeIntegration:
			integrationChanges = append(integrationChanges, action)
		}
	}

	if len(routing) > 1 {
		diagnostics.AddAttributeError(routing[1].typePath, "Only one routeToOtherTeam action allowed",
			"Spike accepts at most one routeToOtherTeam action per rule.")
	}
	if len(integrationChanges) > 1 {
		diagnostics.AddAttributeError(integrationChanges[1].typePath, "Only one changeIntegration action allowed",
			"Spike accepts at most one changeIntegration action per rule.")
	}
	if len(routing) == 0 {
		return
	}
	for _, action := range inUse {
		switch {
		case action.actionType == actionChangeIntegration:
			diagnostics.AddAttributeError(action.typePath, "changeIntegration cannot be combined with routing",
				"A rule cannot both move an incident to another integration of its team and route it to another team.")
		case !slices.Contains(actionsAllowedAlongsideRouting, action.actionType):
			diagnostics.AddAttributeError(action.typePath, "Action not allowed alongside routing",
				fmt.Sprintf("A rule with a routeToOtherTeam action may only also set priority or severity; "+
					"%s is not allowed. The destination team's own rules handle everything else.", action.actionType))
		}
	}
}

// addRoutingToOwnTeamError refuses a routeToOtherTeam action aimed at the
// rule's own team. Spike accepts it but the dashboard forbids it: the incident
// would be handed to the team it already belongs to.
func addRoutingToOwnTeamError(diagnostics *diag.Diagnostics, attribute path.Path) {
	diagnostics.AddAttributeError(attribute, "Cannot route to the rule's own team",
		"destination_team_id must be another team; use changeIntegration to move incidents within a team.")
}

// checkResponderShape enforces the three shapes Spike accepts for
// reassignIncident: a user, a user and the team they are added through, or an
// on-call schedule. A user with a schedule, or a team without a user, is
// refused by Spike.
func checkResponderShape(actionPath path.Path, attributes map[string]attr.Value, diagnostics *diag.Diagnostics) {
	user, schedule, team := attributes["user_id"], attributes["oncall_schedule_id"], attributes["team_id"]
	if user.IsUnknown() || schedule.IsUnknown() {
		return // checked again once known
	}
	if user.IsNull() == schedule.IsNull() {
		diagnostics.AddAttributeError(actionPath, "Invalid reassignIncident action",
			"reassignIncident actions need exactly one of user_id or oncall_schedule_id.")
	}
	if !team.IsNull() && !team.IsUnknown() && user.IsNull() {
		diagnostics.AddAttributeError(actionPath.AtName("team_id"), "team_id needs user_id",
			"team_id is the team the user is added through, so it needs user_id. To add a team's on-call "+
				"person, set oncall_schedule_id to one of the team's schedules.")
	}
}

// checkPageTargetShapes enforces what each kind of page target names: an id
// for every kind but everyone, which names none, and a team_id only for a
// user, the team they are paged through. Spike ignores an id on everyone and a
// team on the other kinds, so they would read back unset.
func checkPageTargetShapes(actionPath path.Path, attributes map[string]attr.Value, diagnostics *diag.Diagnostics) {
	targets, isSet := attributes["targets"].(types.Set)
	if !isSet || targets.IsNull() || targets.IsUnknown() {
		return
	}
	for _, element := range targets.Elements() {
		target, isObject := element.(types.Object)
		if !isObject || target.IsNull() || target.IsUnknown() {
			continue
		}
		targetPath := actionPath.AtName("targets").AtSetValue(target)
		targetAttributes := target.Attributes()
		kind, kindKnown := knownString(targetAttributes["kind"])
		if !kindKnown {
			continue
		}
		id, team := targetAttributes["id"], targetAttributes["team_id"]

		switch {
		case kind == targetKindEveryone && !id.IsNull() && !id.IsUnknown():
			diagnostics.AddAttributeError(targetPath.AtName("id"), "Attribute does not apply",
				"An everyone target pages the whole organisation and names no id. Remove id.")
		case kind != targetKindEveryone && id.IsNull():
			diagnostics.AddAttributeError(targetPath.AtName("id"), "Missing required attribute",
				fmt.Sprintf("A target of kind %q needs id.", kind))
		}
		if kind != targetKindUser && !team.IsNull() && !team.IsUnknown() {
			diagnostics.AddAttributeError(targetPath.AtName("team_id"), "Attribute does not apply",
				fmt.Sprintf("team_id is the team a user is paged through, so it applies to user targets only; "+
					"Spike would ignore it on a %s target. Remove it.", kind))
		}
	}
}

// checkTimerResolveDelay caps the delay at a year.
func checkTimerResolveDelay(actionPath path.Path, attributes map[string]attr.Value, diagnostics *diag.Diagnostics) {
	delay, delayKnown := attributes["after"].(types.Int64)
	unit, unitKnown := knownString(attributes["unit"])
	if !delayKnown || delay.IsNull() || delay.IsUnknown() || !unitKnown {
		return
	}
	unitSeconds, isUnit := timerUnitSeconds[unit]
	if !isUnit {
		return
	}
	if delay.ValueInt64() > timerResolveLimitSeconds/unitSeconds {
		diagnostics.AddAttributeError(actionPath.AtName("after"), "Timer too long",
			fmt.Sprintf("timerResolve can wait at most 365 days; %d %s is longer.", delay.ValueInt64(), unit))
	}
}

// warnAboutRoutingThatNeverFires flags routing on conditions that are only
// true after an incident exists: routing happens while the incident is
// created, so it never fires for them.
func warnAboutRoutingThatNeverFires(conditionTypesInUse, actionTypesInUse []string, diagnostics *diag.Diagnostics) {
	if !slices.Contains(actionTypesInUse, actionRouteToOtherTeam) {
		return
	}
	for _, conditionType := range conditionTypesInUse {
		if slices.Contains(postCreationConditionTypes, conditionType) {
			diagnostics.AddAttributeWarning(path.Root("actions"), "Routing will not fire on this condition",
				fmt.Sprintf("routeToOtherTeam runs while an incident is being created, but %s conditions only "+
					"become true afterwards, so a group relying on them never routes.", conditionType))
			return
		}
	}
}

// checkAttributesForType reports required attributes that are missing and
// attributes the type does not use. Unknown values are given the benefit of
// the doubt; they are checked again when known.
func checkAttributesForType(elementPath path.Path, kind, elementType string, requirements attributeRequirements,
	attributes map[string]attr.Value, diagnostics *diag.Diagnostics) {
	for _, name := range slices.Sorted(maps.Keys(attributes)) {
		if name == "type" {
			continue
		}
		value := attributes[name]
		isRequired := slices.Contains(requirements.required, name)
		isAllowed := isRequired || slices.Contains(requirements.optional, name)

		switch {
		case isRequired && value.IsNull():
			diagnostics.AddAttributeError(elementPath.AtName(name), "Missing required attribute",
				fmt.Sprintf("%s %ss require %s.", elementType, kind, name))
		case !isAllowed && !value.IsNull() && !value.IsUnknown():
			diagnostics.AddAttributeError(elementPath.AtName(name), "Attribute does not apply",
				fmt.Sprintf("%s does not apply to %s %ss: Spike would store it and ignore it. Remove it.",
					name, elementType, kind))
		}
	}
}

// indexedObject is a nested object with its position in its list.
type indexedObject struct {
	index  int
	object types.Object
}

// knownObjects returns the list's known, non-null objects in order. Unknown
// ones are skipped: they are checked again once known.
func knownObjects(list types.List) []indexedObject {
	var objects []indexedObject
	if list.IsNull() || list.IsUnknown() {
		return objects
	}
	for index, element := range list.Elements() {
		object, isObject := element.(types.Object)
		if isObject && !object.IsNull() && !object.IsUnknown() {
			objects = append(objects, indexedObject{index: index, object: object})
		}
	}
	return objects
}

func knownString(value attr.Value) (string, bool) {
	text, isString := value.(types.String)
	if !isString || text.IsNull() || text.IsUnknown() {
		return "", false
	}
	return text.ValueString(), true
}
