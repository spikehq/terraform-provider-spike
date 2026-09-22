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
}

// actionRequirements follows what each action reads and what Spike's routing
// validation requires.
var actionRequirements = map[string]attributeRequirements{
	actionReassignIncident:    {required: []string{"user_id"}},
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

	if comparatorKnown && textKnown && comparator == "regexMatch" {
		for _, warning := range regularExpressionWarnings(conditionType, text) {
			diagnostics.AddAttributeWarning(conditionPath.AtName("text"), "Regular expression may not behave as expected", warning)
		}
	}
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
		if actionType == actionTimerResolve {
			checkTimerResolveDelay(actionPath, attributes, diagnostics)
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
