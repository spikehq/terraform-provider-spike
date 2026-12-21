package alertroutingrule

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// rule is the provider's own picture of an alert routing rule, free of both
// Terraform types and Spike's wire format. Plans, state, request bodies and
// responses all map through it, so each translation is written once.
type rule struct {
	TeamID      string
	Name        string
	Description *string
	Enabled     bool
	// IntegrationIDs is nil when the rule applies to every integration of its
	// team. An empty, non-nil list is a custom scope whose integrations have
	// all been deleted and which has no services: it matches nothing, and the
	// next plan replaces it with the configured scope. (A scope of services
	// alone does match incidents, but the API cannot write it, so such rules
	// are refused when read; see ruleFromStored.)
	IntegrationIDs []string
	ServiceIDs     []string
	// Branches are what the rule checks and does, in the order Spike checks
	// them. A rule always has at least one.
	Branches []ruleBranch
	// WrittenAsBranches is the form the configuration uses: `branches`, or
	// the one-branch form of condition_groups and actions. Spike stores both
	// alike; the form decides the request body and the state.
	WrittenAsBranches bool
	// Version is Spike's __v of the rule as last read, nil when unknown.
	Version *int64
}

// ruleBranch is one branch. ID and Name are Spike's: nil for a branch Spike
// has not stored yet, and for a name the branch does not have.
type ruleBranch struct {
	ID              *string
	Name            *string
	ConditionGroups [][]ruleCondition
	Actions         []ruleAction
}

// branchAttribute is the path of a branch's condition_groups or actions in
// the form the rule is written in.
func (current rule) branchAttribute(branchIndex int, name string) path.Path {
	if !current.WrittenAsBranches {
		return path.Root(name)
	}
	return path.Root("branches").AtListIndex(branchIndex).AtName(name)
}

// matchesEveryIncident reports whether one of the branch's condition groups
// is allIncidents alone, as Spike decides that no branch after it can run.
func (branch ruleBranch) matchesEveryIncident() bool {
	for _, conditions := range branch.ConditionGroups {
		if len(conditions) == 0 {
			continue
		}
		everyCondition := true
		for _, condition := range conditions {
			everyCondition = everyCondition && condition.Type == conditionAllIncidents
		}
		if everyCondition {
			return true
		}
	}
	return false
}

// ruleCondition is one condition; fields its Type does not use are nil.
type ruleCondition struct {
	Type             string
	Comparator       *string
	Text             *string
	Keypair          *string
	Occurrences      *int64
	TimeframeMinutes *int64
	Priority         *string
	Severity         *string
	Start            *string
	End              *string
	Timezone         *string
	Days             []int64
	// The on-call conditions' references and values. An oncallPerson
	// condition is scoped to one schedule exactly when OncallScheduleID is
	// set; otherwise it asks about the whole organisation.
	TeamID           *string
	OncallScheduleID *string
	UserID           *string
	Count            *int64
	State            *string
}

// ruleAction is one action; fields its Type does not use are nil.
type ruleAction struct {
	Type                     string
	UserID                   *string
	OncallScheduleID         *string
	TeamID                   *string
	EscalationPolicyID       *string
	OutboundWebhookID        *string
	DestinationTeamID        *string
	DestinationIntegrationID *string
	Priority                 *string
	Severity                 *string
	SendAlert                *bool
	After                    *int64
	Unit                     *string
	// Targets are pageTargets'. They are sorted and free of duplicates, so
	// two actions compare equal exactly when Spike would page the same
	// people. A page has no channel choice, so there is no `via`.
	Targets []ruleTarget
}

// ruleTarget is one target of a pageTargets action.
type ruleTarget struct {
	Kind   string
	ID     *string
	TeamID *string
}

// ---------------------------------------------------------------------------
// Terraform plan or state → rule

// ruleFromModel reads a plan or state. Every value must be known, which holds
// in Create, Update and Read.
func ruleFromModel(ctx context.Context, model ruleModel) (rule, diag.Diagnostics) {
	var diagnostics diag.Diagnostics

	current := rule{
		TeamID:      model.TeamID.ValueString(),
		Name:        model.Name.ValueString(),
		Description: model.Description.ValueStringPointer(),
		Enabled:     model.Enabled.ValueBool(),
	}
	current.IntegrationIDs = stringsFromSet(ctx, model.IntegrationIDs, &diagnostics)
	current.ServiceIDs = stringsFromSet(ctx, model.ServiceIDs, &diagnostics)
	current.Version = knownInt64Pointer(model.Version)

	if model.Branches.IsNull() || model.Branches.IsUnknown() {
		current.Branches = []ruleBranch{{
			ConditionGroups: conditionGroupsFromModel(ctx, model.ConditionGroups, &diagnostics),
			Actions:         actionsFromModel(ctx, model.Actions, &diagnostics),
		}}
		return current, diagnostics
	}

	current.WrittenAsBranches = true
	var branchModels []branchModel
	diagnostics.Append(model.Branches.ElementsAs(ctx, &branchModels, false)...)
	for _, terraformBranch := range branchModels {
		current.Branches = append(current.Branches, ruleBranch{
			// Unknown until Spike stores the branch: it is then sent without one.
			ID:              knownStringPointer(terraformBranch.ID),
			Name:            knownStringPointer(terraformBranch.Name),
			ConditionGroups: conditionGroupsFromModel(ctx, terraformBranch.ConditionGroups, &diagnostics),
			Actions:         actionsFromModel(ctx, terraformBranch.Actions, &diagnostics),
		})
	}
	return current, diagnostics
}

func conditionGroupsFromModel(ctx context.Context, list types.List, diagnostics *diag.Diagnostics) [][]ruleCondition {
	var groups []conditionGroupModel
	diagnostics.Append(list.ElementsAs(ctx, &groups, false)...)
	converted := make([][]ruleCondition, 0, len(groups))
	for _, group := range groups {
		var conditionModels []conditionModel
		diagnostics.Append(group.Conditions.ElementsAs(ctx, &conditionModels, false)...)
		conditions := make([]ruleCondition, 0, len(conditionModels))
		for _, terraformCondition := range conditionModels {
			conditions = append(conditions, conditionFromModel(ctx, terraformCondition, diagnostics))
		}
		converted = append(converted, conditions)
	}
	return converted
}

func actionsFromModel(ctx context.Context, list types.List, diagnostics *diag.Diagnostics) []ruleAction {
	var actionModels []actionModel
	diagnostics.Append(list.ElementsAs(ctx, &actionModels, false)...)
	converted := make([]ruleAction, 0, len(actionModels))
	for _, terraformAction := range actionModels {
		converted = append(converted, actionFromModel(ctx, terraformAction, diagnostics))
	}
	return converted
}

// knownStringPointer is the value of a known string, else nil.
func knownStringPointer(value types.String) *string {
	if value.IsNull() || value.IsUnknown() {
		return nil
	}
	text := value.ValueString()
	return &text
}

// knownInt64Pointer is the value of a known number, else nil.
func knownInt64Pointer(value types.Int64) *int64 {
	if value.IsNull() || value.IsUnknown() {
		return nil
	}
	number := value.ValueInt64()
	return &number
}

func conditionFromModel(ctx context.Context, model conditionModel, diagnostics *diag.Diagnostics) ruleCondition {
	converted := ruleCondition{
		Type:             model.Type.ValueString(),
		Comparator:       model.Comparator.ValueStringPointer(),
		Text:             model.Text.ValueStringPointer(),
		Keypair:          model.Keypair.ValueStringPointer(),
		Occurrences:      model.Occurrences.ValueInt64Pointer(),
		TimeframeMinutes: model.TimeframeMinutes.ValueInt64Pointer(),
		Priority:         model.Priority.ValueStringPointer(),
		Severity:         model.Severity.ValueStringPointer(),
		Start:            model.Start.ValueStringPointer(),
		End:              model.End.ValueStringPointer(),
		Timezone:         model.Timezone.ValueStringPointer(),
		TeamID:           model.TeamID.ValueStringPointer(),
		OncallScheduleID: model.OncallScheduleID.ValueStringPointer(),
		UserID:           model.UserID.ValueStringPointer(),
		Count:            model.Count.ValueInt64Pointer(),
		State:            model.State.ValueStringPointer(),
	}
	if !model.Days.IsNull() && !model.Days.IsUnknown() {
		var days []int64
		diagnostics.Append(model.Days.ElementsAs(ctx, &days, false)...)
		converted.Days = sortedUnique(days)
	}
	return converted
}

func actionFromModel(ctx context.Context, model actionModel, diagnostics *diag.Diagnostics) ruleAction {
	converted := ruleAction{
		Type:                     model.Type.ValueString(),
		UserID:                   model.UserID.ValueStringPointer(),
		OncallScheduleID:         model.OncallScheduleID.ValueStringPointer(),
		TeamID:                   model.TeamID.ValueStringPointer(),
		EscalationPolicyID:       model.EscalationPolicyID.ValueStringPointer(),
		OutboundWebhookID:        model.OutboundWebhookID.ValueStringPointer(),
		DestinationTeamID:        model.DestinationTeamID.ValueStringPointer(),
		DestinationIntegrationID: model.DestinationIntegrationID.ValueStringPointer(),
		Priority:                 model.Priority.ValueStringPointer(),
		Severity:                 model.Severity.ValueStringPointer(),
		SendAlert:                model.SendAlert.ValueBoolPointer(),
		After:                    model.After.ValueInt64Pointer(),
		Unit:                     model.Unit.ValueStringPointer(),
	}
	if !model.Targets.IsNull() && !model.Targets.IsUnknown() {
		var targetModels []pageTargetModel
		diagnostics.Append(model.Targets.ElementsAs(ctx, &targetModels, false)...)
		converted.Targets = []ruleTarget{}
		for _, target := range targetModels {
			converted.Targets = append(converted.Targets, ruleTarget{
				Kind:   target.Kind.ValueString(),
				ID:     target.ID.ValueStringPointer(),
				TeamID: target.TeamID.ValueStringPointer(),
			})
		}
		converted.Targets = sortedUniqueTargets(converted.Targets)
	}
	return converted
}

// sortedUniqueTargets orders targets by kind, id and team, keeping each once,
// as Spike pages each distinct target once.
func sortedUniqueTargets(targets []ruleTarget) []ruleTarget {
	sorted := slices.Clone(targets)
	slices.SortFunc(sorted, func(first, second ruleTarget) int {
		return strings.Compare(first.key(), second.key())
	})
	return slices.CompactFunc(sorted, func(first, second ruleTarget) bool { return first.key() == second.key() })
}

// key identifies a target the way Spike does: kind, id and team.
func (target ruleTarget) key() string {
	return target.Kind + ":" + valueOrEmpty(target.ID) + ":" + valueOrEmpty(target.TeamID)
}

// stringsFromSet returns a set's strings sorted, or nil for a null set.
func stringsFromSet(ctx context.Context, set types.Set, diagnostics *diag.Diagnostics) []string {
	if set.IsNull() || set.IsUnknown() {
		return nil
	}
	values := []string{}
	diagnostics.Append(set.ElementsAs(ctx, &values, false)...)
	slices.Sort(values)
	return values
}

// ---------------------------------------------------------------------------
// rule → Terraform state

// modelFromRule builds the Terraform state for a rule with the given id.
func modelFromRule(ctx context.Context, ruleID string, current rule) (ruleModel, diag.Diagnostics) {
	var diagnostics diag.Diagnostics

	model := ruleModel{
		ID:              types.StringValue(ruleID),
		TeamID:          types.StringValue(current.TeamID),
		Name:            types.StringValue(current.Name),
		Description:     types.StringPointerValue(current.Description),
		Enabled:         types.BoolValue(current.Enabled),
		Version:         types.Int64PointerValue(current.Version),
		ConditionGroups: types.ListNull(conditionGroupObjectType),
		Actions:         types.ListNull(actionObjectType),
		Branches:        types.ListNull(branchObjectType),
	}
	model.IntegrationIDs = setFromStrings(ctx, current.IntegrationIDs, &diagnostics)
	model.ServiceIDs = setFromStrings(ctx, current.ServiceIDs, &diagnostics)

	if !current.WrittenAsBranches {
		if len(current.Branches) > 0 {
			model.ConditionGroups = conditionGroupListFrom(ctx, current.Branches[0].ConditionGroups, &diagnostics)
			model.Actions = actionListFrom(ctx, current.Branches[0].Actions, &diagnostics)
		}
		return model, diagnostics
	}

	branchModels := make([]branchModel, 0, len(current.Branches))
	for _, branch := range current.Branches {
		branchModels = append(branchModels, branchModel{
			ID:              types.StringPointerValue(branch.ID),
			Name:            types.StringPointerValue(branch.Name),
			ConditionGroups: conditionGroupListFrom(ctx, branch.ConditionGroups, &diagnostics),
			Actions:         actionListFrom(ctx, branch.Actions, &diagnostics),
		})
	}
	branchList, branchDiagnostics := types.ListValueFrom(ctx, branchObjectType, branchModels)
	diagnostics.Append(branchDiagnostics...)
	model.Branches = branchList
	return model, diagnostics
}

func conditionGroupListFrom(ctx context.Context, groups [][]ruleCondition, diagnostics *diag.Diagnostics) types.List {
	groupModels := make([]conditionGroupModel, 0, len(groups))
	for _, conditions := range groups {
		conditionModels := make([]conditionModel, 0, len(conditions))
		for _, condition := range conditions {
			conditionModels = append(conditionModels, modelFromCondition(ctx, condition, diagnostics))
		}
		conditionList, listDiagnostics := types.ListValueFrom(ctx, conditionObjectType, conditionModels)
		diagnostics.Append(listDiagnostics...)
		groupModels = append(groupModels, conditionGroupModel{Conditions: conditionList})
	}
	groupList, groupDiagnostics := types.ListValueFrom(ctx, conditionGroupObjectType, groupModels)
	diagnostics.Append(groupDiagnostics...)
	return groupList
}

func actionListFrom(ctx context.Context, actions []ruleAction, diagnostics *diag.Diagnostics) types.List {
	actionModels := make([]actionModel, 0, len(actions))
	for _, action := range actions {
		actionModels = append(actionModels, modelFromAction(ctx, action, diagnostics))
	}
	actionList, actionDiagnostics := types.ListValueFrom(ctx, actionObjectType, actionModels)
	diagnostics.Append(actionDiagnostics...)
	return actionList
}

func modelFromCondition(ctx context.Context, condition ruleCondition, diagnostics *diag.Diagnostics) conditionModel {
	days := types.SetNull(types.Int64Type)
	if condition.Days != nil {
		daySet, setDiagnostics := types.SetValueFrom(ctx, types.Int64Type, condition.Days)
		diagnostics.Append(setDiagnostics...)
		days = daySet
	}
	return conditionModel{
		Type:             types.StringValue(condition.Type),
		Comparator:       types.StringPointerValue(condition.Comparator),
		Text:             types.StringPointerValue(condition.Text),
		Keypair:          types.StringPointerValue(condition.Keypair),
		Occurrences:      types.Int64PointerValue(condition.Occurrences),
		TimeframeMinutes: types.Int64PointerValue(condition.TimeframeMinutes),
		Priority:         types.StringPointerValue(condition.Priority),
		Severity:         types.StringPointerValue(condition.Severity),
		Start:            types.StringPointerValue(condition.Start),
		End:              types.StringPointerValue(condition.End),
		Timezone:         types.StringPointerValue(condition.Timezone),
		Days:             days,
		TeamID:           types.StringPointerValue(condition.TeamID),
		OncallScheduleID: types.StringPointerValue(condition.OncallScheduleID),
		UserID:           types.StringPointerValue(condition.UserID),
		Count:            types.Int64PointerValue(condition.Count),
		State:            types.StringPointerValue(condition.State),
	}
}

func modelFromAction(ctx context.Context, action ruleAction, diagnostics *diag.Diagnostics) actionModel {
	targets := types.SetNull(pageTargetObjectType)
	if action.Targets != nil {
		targetModels := make([]pageTargetModel, 0, len(action.Targets))
		for _, target := range action.Targets {
			targetModels = append(targetModels, pageTargetModel{
				Kind:   types.StringValue(target.Kind),
				ID:     types.StringPointerValue(target.ID),
				TeamID: types.StringPointerValue(target.TeamID),
			})
		}
		targetSet, setDiagnostics := types.SetValueFrom(ctx, pageTargetObjectType, targetModels)
		diagnostics.Append(setDiagnostics...)
		targets = targetSet
	}
	return actionModel{
		Type:                     types.StringValue(action.Type),
		UserID:                   types.StringPointerValue(action.UserID),
		OncallScheduleID:         types.StringPointerValue(action.OncallScheduleID),
		TeamID:                   types.StringPointerValue(action.TeamID),
		EscalationPolicyID:       types.StringPointerValue(action.EscalationPolicyID),
		OutboundWebhookID:        types.StringPointerValue(action.OutboundWebhookID),
		DestinationTeamID:        types.StringPointerValue(action.DestinationTeamID),
		DestinationIntegrationID: types.StringPointerValue(action.DestinationIntegrationID),
		Priority:                 types.StringPointerValue(action.Priority),
		Severity:                 types.StringPointerValue(action.Severity),
		SendAlert:                types.BoolPointerValue(action.SendAlert),
		After:                    types.Int64PointerValue(action.After),
		Unit:                     types.StringPointerValue(action.Unit),
		Targets:                  targets,
	}
}

// setFromStrings returns a null set for nil and a (possibly empty) set
// otherwise: null integration_ids means "every integration", while an empty
// set is a custom scope that matches nothing, and the two must not blur.
func setFromStrings(ctx context.Context, values []string, diagnostics *diag.Diagnostics) types.Set {
	if values == nil {
		return types.SetNull(types.StringType)
	}
	set, setDiagnostics := types.SetValueFrom(ctx, types.StringType, values)
	diagnostics.Append(setDiagnostics...)
	return set
}

// ---------------------------------------------------------------------------
// rule → request body

// requestBodyFromRule builds the create and update body. It is deterministic
// (sets are sorted) so two bodies can be compared to tell whether anything
// other than `enabled` changed.
//
// A rule in the one-branch form sends conditions and actions, exactly as
// every version of the provider has; one written as branches sends branches,
// each with the id and name Spike gave it, so Spike keeps them. The version
// is the caller's to add: only an update sends it.
func requestBodyFromRule(current rule) ruleRequestBody {
	// Only nil means "every integration". A stored custom scope whose
	// integrations were all deleted is an empty list; it must not compare
	// equal to "every integration", or re-scoping it would be skipped.
	appliesToAll := current.IntegrationIDs == nil
	body := ruleRequestBody{
		Name:         current.Name,
		Description:  valueOrEmpty(current.Description),
		Teams:        []string{current.TeamID},
		AppliesToAll: appliesToAll,
		// A rule for every integration sends empty scope arrays: create
		// stores the arrays as sent and update leaves them alone, so nothing
		// stale is added, and services without integrations would be ignored
		// anyway.
		Integrations: []string{},
		Services:     []string{},
	}
	if !appliesToAll {
		body.Integrations = sortedUnique(current.IntegrationIDs)
		if current.ServiceIDs != nil {
			body.Services = sortedUnique(current.ServiceIDs)
		}
	}
	if !current.WrittenAsBranches {
		var firstBranch ruleBranch
		if len(current.Branches) > 0 {
			firstBranch = current.Branches[0]
		}
		conditions := wireConditionGroupsFrom(firstBranch.ConditionGroups)
		actions := wireActionsFrom(firstBranch.Actions)
		body.Conditions, body.Actions = &conditions, &actions
		return body
	}
	branches := make([]wireBranch, 0, len(current.Branches))
	for _, branch := range current.Branches {
		branches = append(branches, wireBranch{
			ID:         valueOrEmpty(branch.ID),
			Name:       valueOrEmpty(branch.Name),
			Conditions: wireConditionGroupsFrom(branch.ConditionGroups),
			Actions:    wireActionsFrom(branch.Actions),
		})
	}
	body.Branches = &branches
	return body
}

func wireConditionGroupsFrom(groups [][]ruleCondition) [][]wireCondition {
	wire := make([][]wireCondition, 0, len(groups))
	for _, conditions := range groups {
		group := make([]wireCondition, 0, len(conditions))
		for _, condition := range conditions {
			group = append(group, wireConditionFrom(condition))
		}
		wire = append(wire, group)
	}
	return wire
}

func wireActionsFrom(actions []ruleAction) []wireAction {
	wire := make([]wireAction, 0, len(actions))
	for _, action := range actions {
		wire = append(wire, wireActionFrom(action))
	}
	return wire
}

func wireConditionFrom(condition ruleCondition) wireCondition {
	wire := wireCondition{
		ConditionType: condition.Type,
		Comparator:    valueOrEmpty(condition.Comparator),
		Text:          valueOrEmpty(condition.Text),
		Keypair:       valueOrEmpty(condition.Keypair),
		Priority:      valueOrEmpty(condition.Priority),
		Severity:      valueOrEmpty(condition.Severity),
		Start:         valueOrEmpty(condition.Start),
		End:           valueOrEmpty(condition.End),
		Timezone:      valueOrEmpty(condition.Timezone),
		Team:          valueOrEmpty(condition.TeamID),
		Oncall:        valueOrEmpty(condition.OncallScheduleID),
		User:          valueOrEmpty(condition.UserID),
		Count:         condition.Count,
		State:         valueOrEmpty(condition.State),
	}
	if condition.Type == conditionOncallPerson {
		wire.ScopeKind = personScopeOrganisation
		if condition.OncallScheduleID != nil {
			wire.ScopeKind = personScopeSchedule
		}
	}
	if condition.Occurrences != nil {
		wire.Occurrences = *condition.Occurrences
	}
	if condition.TimeframeMinutes != nil {
		wire.Timeframe = *condition.TimeframeMinutes
	}
	if condition.Days != nil {
		wire.Days = sortedUnique(condition.Days)
	}
	return wire
}

func wireActionFrom(action ruleAction) wireAction {
	wire := wireAction{
		ActionType:             action.Type,
		User:                   valueOrEmpty(action.UserID),
		Oncall:                 valueOrEmpty(action.OncallScheduleID),
		Team:                   valueOrEmpty(action.TeamID),
		Escalation:             valueOrEmpty(action.EscalationPolicyID),
		OutboundWebhook:        valueOrEmpty(action.OutboundWebhookID),
		DestinationTeam:        valueOrEmpty(action.DestinationTeamID),
		DestinationIntegration: valueOrEmpty(action.DestinationIntegrationID),
		Priority:               valueOrEmpty(action.Priority),
		Severity:               valueOrEmpty(action.Severity),
		Unit:                   valueOrEmpty(action.Unit),
	}
	if action.SendAlert != nil {
		wire.SendAlert = strconv.FormatBool(*action.SendAlert)
	}
	if action.After != nil {
		wire.Time = *action.After
	}
	for _, target := range sortedUniqueTargets(action.Targets) {
		wire.Targets = append(wire.Targets, wireTarget{
			Kind: target.Kind,
			ID:   valueOrEmpty(target.ID),
			Team: valueOrEmpty(target.TeamID),
		})
	}
	return wire
}

// sameSettings reports whether two rules do the same, i.e. whether they
// differ in `enabled` at most. Toggling a rule goes through /enable, which
// unlike /update does not email every admin. Neither the form a rule is
// written in nor its branches' ids, names and version change what it does,
// so moving a one-branch rule between the two forms writes nothing.
func sameSettings(planned, current rule) bool {
	return reflect.DeepEqual(requestBodyFromRule(settingsOf(planned)), requestBodyFromRule(settingsOf(current)))
}

func settingsOf(current rule) rule {
	settings := current
	settings.WrittenAsBranches = true
	settings.Version = nil
	settings.Branches = make([]ruleBranch, 0, len(current.Branches))
	for _, branch := range current.Branches {
		settings.Branches = append(settings.Branches, ruleBranch{
			ConditionGroups: branch.ConditionGroups,
			Actions:         branch.Actions,
		})
	}
	return settings
}

// ---------------------------------------------------------------------------
// stored rule → rule

// unsupportedRuleError means a stored rule cannot be represented faithfully:
// managing it would change what it does.
type unsupportedRuleError struct {
	reason string
}

func (err unsupportedRuleError) Error() string { return err.reason }

func unsupported(format string, arguments ...any) error {
	return unsupportedRuleError{reason: fmt.Sprintf(format, arguments...)}
}

// ruleFromStored interprets a rule read back from Spike.
//
// It reads conditions and actions the way the engine evaluates them, so that
// rules written by the dashboard or by older clients are shown for what they
// do: comparator aliases become the canonical spelling, numbers written as
// strings become numbers, and keys a type does not read are ignored. What the
// engine would treat differently from any configuration this provider can
// express is an unsupportedRuleError. Stored values the engine cannot use
// (text stored as a number, counts that are not whole numbers) read as unset,
// so the next plan rewrites them, and each comes with a warning saying why.
//
// priorTeamID is the team in state (empty on import). It is kept when the
// rule still lists it, so a rule shared with a second team is not replaced.
func ruleFromStored(stored storedRule, priorTeamID string) (rule, []string, error) {
	teamID, err := owningTeamID(stored.Teams, priorTeamID)
	if err != nil {
		return rule{}, nil, err
	}

	current := rule{
		TeamID: teamID,
		Name:   stored.Name,
		// Spike's default is true.
		Enabled: stored.Enabled == nil || *stored.Enabled,
	}
	// Absent and "" both mean "no description"; the provider never sends "".
	if stored.Description != nil && *stored.Description != "" {
		description := *stored.Description
		current.Description = &description
	}

	// When a rule applies to all integrations, the arrays still hold whatever
	// they held before (Spike never clears them), so they are ignored rather
	// than shown.
	appliesToAll := stored.AllIntegrations == nil || *stored.AllIntegrations
	if !appliesToAll {
		integrationIDs := sortedUnique(referenceIDs(stored.Integrations))
		serviceIDs := referenceIDs(stored.Services)
		if len(integrationIDs) == 0 && len(serviceIDs) > 0 {
			// The dashboard can scope a rule to services alone, and the engine
			// then runs it for those services' incidents. The API-key path
			// cannot write that scope: it turns a scope without integrations
			// into every integration of the team. Any configuration would
			// therefore change what the rule matches.
			return rule{}, nil, unsupported("it applies to services only, with no integrations, and Spike's API " +
				"turns such a scope into every integration of the team, so Terraform cannot keep what the rule matches")
		}
		current.IntegrationIDs = integrationIDs
		if len(serviceIDs) > 0 {
			current.ServiceIDs = sortedUnique(serviceIDs)
		}
	}

	branches, warnings, err := branchesFromStored(stored)
	if err != nil {
		return rule{}, nil, err
	}
	current.Branches = branches
	current.Version = stored.Version
	return current, warnings, nil
}

// branchesFromStored reads every branch of a stored rule, in order. The first
// branch Spike answers is the rule's own conditions and actions, so a rule
// stored before branches reads as one branch whose id is the rule's. A Spike
// API from before branches answers no branches: its one branch is the rule's
// conditions and actions, without an id.
func branchesFromStored(stored storedRule) ([]ruleBranch, []string, error) {
	if isJSONNull(stored.Branches) {
		branch, warnings, err := branchFromStored(stored.Conditions, stored.Actions)
		return []ruleBranch{branch}, warnings, err
	}
	var rawBranches []json.RawMessage
	if json.Unmarshal(stored.Branches, &rawBranches) != nil || len(rawBranches) == 0 {
		return nil, nil, unsupported("its branches are not a list of branches")
	}

	branches := make([]ruleBranch, 0, len(rawBranches))
	var warnings []string
	for index, rawBranch := range rawBranches {
		var fields map[string]json.RawMessage
		if json.Unmarshal(rawBranch, &fields) != nil || fields == nil {
			return nil, nil, unsupported("branch %d is not an object", index+1)
		}
		branch, branchWarnings, err := branchFromStored(fields["conditions"], fields["actions"])
		// A rule of one branch says nothing about branches, as before them.
		if len(rawBranches) > 1 {
			if err != nil {
				err = fmt.Errorf("branch %d: %w", index+1, err)
			}
			for warningIndex, warning := range branchWarnings {
				branchWarnings[warningIndex] = fmt.Sprintf("branch %d: %s", index+1, warning)
			}
		}
		if err != nil {
			return nil, nil, err
		}
		if id, readable := idFromStored(fields["_id"]); readable {
			branch.ID = id
		}
		if name, isText := jsonString(fields["name"]); isText && name != "" {
			branch.Name = &name
		}
		branches = append(branches, branch)
		warnings = append(warnings, branchWarnings...)
	}
	return branches, warnings, nil
}

// branchFromStored reads what one branch checks and does.
func branchFromStored(rawConditions, rawActions json.RawMessage) (ruleBranch, []string, error) {
	groups, warnings, err := conditionGroupsFromStored(rawConditions)
	if err != nil {
		return ruleBranch{}, nil, err
	}
	actions, actionWarnings, err := actionsFromStored(rawActions)
	if err != nil {
		return ruleBranch{}, nil, err
	}
	return ruleBranch{ConditionGroups: groups, Actions: actions}, append(warnings, actionWarnings...), nil
}

// owningTeamID picks the rule's team: the prior one if the rule still lists
// it, else the first listed team, else (teams emptied out of band) the prior
// one again.
func owningTeamID(teams []documentRef, priorTeamID string) (string, error) {
	teamIDs := referenceIDs(teams)
	if priorTeamID != "" && slices.Contains(teamIDs, priorTeamID) {
		return priorTeamID, nil
	}
	if len(teamIDs) > 0 {
		return teamIDs[0], nil
	}
	if priorTeamID != "" {
		return priorTeamID, nil
	}
	return "", unsupported("the rule belongs to no team, so Terraform cannot tell which team_id it has")
}

// conditionGroupsFromStored reads the OR-of-AND condition groups.
//
// Spike's engine iterates the outer array and each group, skips an entry that
// is null or has no conditionType, treats an unknown type as "no opinion",
// resets the group to true on allIncidents, and turns any exception into "the
// rule does not match". Groups are read accordingly.
func conditionGroupsFromStored(raw json.RawMessage) ([][]ruleCondition, []string, error) {
	var rawGroups []json.RawMessage
	if isJSONNull(raw) || json.Unmarshal(raw, &rawGroups) != nil {
		return nil, nil, unsupported("its conditions are not a list of condition groups, so Spike never matches it")
	}
	if len(rawGroups) == 0 {
		return nil, nil, unsupported("it has no condition groups, so Spike never matches it")
	}

	var warnings []string
	groups := make([][]ruleCondition, 0, len(rawGroups))
	for groupIndex, rawGroup := range rawGroups {
		var rawEntries []json.RawMessage
		if isJSONNull(rawGroup) || json.Unmarshal(rawGroup, &rawEntries) != nil {
			// Iterating a null or non-array group throws, and the engine
			// then treats the whole rule as not matching.
			return nil, nil, unsupported("condition group %d is not a list, so Spike never matches the rule", groupIndex+1)
		}

		conditions := []ruleCondition{}
		for _, rawEntry := range rawEntries {
			entry, isCondition := conditionEntry(rawEntry)
			if !isCondition {
				continue
			}
			condition, conditionWarnings, err := conditionFromStored(entry)
			if err != nil {
				return nil, nil, fmt.Errorf("condition group %d: %w", groupIndex+1, err)
			}
			conditions = append(conditions, condition)
			for _, warning := range conditionWarnings {
				warnings = append(warnings, fmt.Sprintf("condition group %d: %s", groupIndex+1, warning))
			}
		}
		groups = append(groups, collapseAllIncidents(conditions))
	}
	return groups, warnings, nil
}

// conditionEntry decodes one group entry. It reports false for the entries
// the engine skips: null, non-objects, and objects without a truthy
// conditionType.
func conditionEntry(raw json.RawMessage) (storedCondition, bool) {
	var entry *storedCondition
	if json.Unmarshal(raw, &entry) != nil || entry == nil {
		return storedCondition{}, false
	}
	return *entry, isTruthy(entry.ConditionType)
}

// collapseAllIncidents rewrites a group the way the engine evaluates it.
// allIncidents resets the group's result to true, so conditions before the
// last allIncidents never count; conditions after it still do, which makes
// the allIncidents itself redundant. A group with nothing left (empty, or
// only null entries) matches every incident.
func collapseAllIncidents(conditions []ruleCondition) []ruleCondition {
	lastAllIncidents := -1
	for index, condition := range conditions {
		if condition.Type == conditionAllIncidents {
			lastAllIncidents = index
		}
	}
	remaining := conditions
	if lastAllIncidents >= 0 {
		remaining = conditions[lastAllIncidents+1:]
	}
	if len(remaining) == 0 {
		return []ruleCondition{{Type: conditionAllIncidents}}
	}
	return remaining
}

// conditionFromStored reads one condition, taking only the keys its type
// uses.
func conditionFromStored(entry storedCondition) (ruleCondition, []string, error) {
	conditionType, isString := jsonString(entry.ConditionType)
	if !isString {
		return ruleCondition{}, nil, unsupported("a condition's type is %s rather than a name, which this provider "+
			"does not know (Spike treats unknown conditions as always true)", string(entry.ConditionType))
	}
	// incidentDayOfWeek is the engine's older name for incidentDays.
	if conditionType == legacyConditionIncidentDayOfWeek {
		conditionType = conditionIncidentDays
	}

	var warnings []string
	converted := ruleCondition{Type: conditionType}
	switch conditionType {
	case conditionAllIncidents:
	case conditionIncidentMessage, conditionIncidentDetails:
		converted.Comparator = canonicalComparator(stringFromStored(entry.Comparator))
		var textIsNumber bool
		converted.Text, textIsNumber = textFromStored(entry.Text)
		if textIsNumber {
			warnings = append(warnings, fmt.Sprintf("the %s condition's text %s is stored as a number, which "+
				"Spike's engine cannot compare, so the whole rule never matches. It reads as unset, so the next "+
				"apply writes the configured text back as a string", conditionType, string(entry.Text)))
		}
		if conditionType == conditionIncidentDetails {
			converted.Keypair = stringFromStored(entry.Keypair)
		}
	case conditionIncidentOccurrence, conditionIncidentSuppressed:
		converted.Occurrences = wholeNumberFromStored(entry.Occurrences, "occurrences", &warnings)
	case conditionIncidentOccurrenceTimeframe, conditionSuppressedInTimeframe:
		converted.Occurrences = wholeNumberFromStored(entry.Occurrences, "occurrences", &warnings)
		converted.TimeframeMinutes = wholeNumberFromStored(entry.Timeframe, "timeframe_minutes", &warnings)
	case conditionPriority:
		converted.Priority = stringFromStored(entry.Priority)
	case conditionSeverity:
		converted.Severity = stringFromStored(entry.Severity)
	case conditionIncidentTiming:
		converted.Start = stringFromStored(entry.Start)
		converted.End = stringFromStored(entry.End)
		converted.Timezone = timezoneFromStored(entry.Timezone)
	case conditionIncidentDays:
		converted.Days = daysFromStored(entry.Days)
		converted.Timezone = timezoneFromStored(entry.Timezone)
	case conditionOncallCount:
		converted.TeamID = conditionIDFromStored(entry.Team, conditionType, "team", &warnings)
		converted.OncallScheduleID = conditionIDFromStored(entry.Oncall, conditionType, "oncall", &warnings)
		converted.Comparator = stringFromStored(entry.Comparator)
		converted.Count = countFromStored(entry.Count, &warnings)
	case conditionOncallPerson:
		converted.UserID = conditionIDFromStored(entry.User, conditionType, "user", &warnings)
		converted.State = stringFromStored(entry.State)
		readPersonScope(entry, &converted, &warnings)
	case conditionOncallOverride, conditionOncallPaused:
		converted.TeamID = conditionIDFromStored(entry.Team, conditionType, "team", &warnings)
		converted.OncallScheduleID = conditionIDFromStored(entry.Oncall, conditionType, "oncall", &warnings)
	default:
		return ruleCondition{}, nil, unsupported("it uses the condition type %q, which this provider does not know "+
			"(Spike's engine treats unknown conditions as always true)", conditionType)
	}
	return converted, warnings, nil
}

// readPersonScope reads an oncallPerson condition's scope. At organisation
// scope the engine ignores team and oncall, which the dashboard still stores
// (the team it was in, an empty schedule), so they are not read. A scope the
// engine does not know, or a schedule scope naming no schedule, never
// matches: the state then reads as unset, which differs from every valid
// configuration, so the next apply rewrites the condition.
func readPersonScope(entry storedCondition, converted *ruleCondition, warnings *[]string) {
	scopeKind, _ := jsonString(entry.ScopeKind)
	switch scopeKind {
	case personScopeOrganisation:
		return
	case personScopeSchedule:
		converted.TeamID = conditionIDFromStored(entry.Team, conditionOncallPerson, "team", warnings)
		converted.OncallScheduleID = conditionIDFromStored(entry.Oncall, conditionOncallPerson, "oncall", warnings)
		if converted.OncallScheduleID != nil {
			return
		}
		*warnings = append(*warnings, "the oncallPerson condition is scoped to a schedule but names none, so "+
			"Spike never matches it. Its state reads as unset, so the next apply rewrites the condition")
	default:
		*warnings = append(*warnings, fmt.Sprintf("the oncallPerson condition's scopeKind %s is neither \"org\" "+
			"nor \"oncall\", so Spike never matches it. Its state reads as unset, so the next apply rewrites the "+
			"condition", string(entry.ScopeKind)))
	}
	converted.State = nil
}

// idFromStored reads an id a condition or action names: a string, or a
// number written as one. Absent, null and the empty string the dashboard
// stores for an id a row does not need all mean none. readable is false for
// any other JSON value; each caller decides what that means.
func idFromStored(raw json.RawMessage) (id *string, readable bool) {
	if len(raw) == 0 || isJSONNull(raw) {
		return nil, true
	}
	id = stringFromStored(raw)
	if id == nil {
		return nil, false
	}
	if *id == "" {
		return nil, true
	}
	return id, true
}

// conditionIDFromStored reads an id an on-call condition names. One the
// provider cannot read reaches Spike's on-call reads as a value no schedule,
// team or person has, so the condition answers "nobody" or "not paused": it
// reads as unset, with a warning, and the next apply writes the configured id.
func conditionIDFromStored(raw json.RawMessage, conditionType, key string, warnings *[]string) *string {
	id, readable := idFromStored(raw)
	if !readable {
		*warnings = append(*warnings, fmt.Sprintf("the %s condition's %s %s is not an id, so Spike reads it as "+
			"naming nobody. It reads as unset, so the next apply writes the configured id", conditionType, key,
			string(bytes.TrimSpace(raw))))
	}
	return id
}

// countFromStored reads an oncallCount condition's count the way the engine
// does: Number(value), which must be a whole number of at least 0. The
// dashboard stores it as a number or as the input's string. The engine
// refuses an empty string rather than reading it as 0, because 0 means
// "nobody is on call". A count it cannot read never matches, so it reads as
// unset, with a warning, and the next apply writes the configured count.
func countFromStored(raw json.RawMessage, warnings *[]string) *int64 {
	if len(raw) == 0 || isJSONNull(raw) {
		return nil
	}
	var digits string
	if number, isNumber := jsonNumber(raw); isNumber {
		digits = number.String()
	} else if stored, isString := jsonString(raw); isString {
		digits = strings.TrimSpace(stored)
	}
	value, err := strconv.ParseFloat(digits, 64)
	if digits == "" || err != nil || value < 0 || value != math.Trunc(value) || value > math.MaxInt64 {
		*warnings = append(*warnings, fmt.Sprintf("the oncallCount condition's count %s is not a whole number of "+
			"at least 0, so Spike never matches it. It reads as unset, so the next apply writes the configured count",
			string(raw)))
		return nil
	}
	count := int64(value)
	return &count
}

// comparatorAliases maps every spelling the engine accepts to the canonical
// one. Spellings the engine does not accept (the dashboard's
// "startWith"/"endWith") are kept as they are: they never match, and showing
// them lets Terraform correct them.
var comparatorAliases = map[string]string{
	"contain":               "contains",
	"does not contain":      "doesNotContain",
	"doesn't contain":       "doesNotContain",
	"does not contains":     "doesNotContain",
	"doesn't contains":      "doesNotContain",
	"doesNotContains":       "doesNotContain",
	"equal":                 "equals",
	"does not equal":        "doesNotEqual",
	"does not equals":       "doesNotEqual",
	"doesn't equal":         "doesNotEqual",
	"doesn't equals":        "doesNotEqual",
	"doesNotEquals":         "doesNotEqual",
	"startswith":            "startsWith",
	"starts-with":           "startsWith",
	"starts with":           "startsWith",
	"endswith":              "endsWith",
	"ends-with":             "endsWith",
	"ends with":             "endsWith",
	"regex":                 "regexMatch",
	"regex-match":           "regexMatch",
	"greater than":          "greaterThan",
	"less than":             "lessThan",
	"greater than or equal": "greaterThanOrEqual",
	"less than or equal":    "lessThanOrEqual",
}

func canonicalComparator(comparator *string) *string {
	if comparator == nil {
		return nil
	}
	if canonical, isAlias := comparatorAliases[*comparator]; isAlias {
		return &canonical
	}
	return comparator
}

// actionsFromStored reads the ordered actions, taking only the keys each type
// uses.
func actionsFromStored(raw json.RawMessage) ([]ruleAction, []string, error) {
	var rawEntries []json.RawMessage
	if isJSONNull(raw) || json.Unmarshal(raw, &rawEntries) != nil {
		return nil, nil, unsupported("its actions are not a list")
	}
	if len(rawEntries) == 0 {
		// Spike stored branches with no actions while a branch could stop the
		// rules after it instead. Such a branch changes nothing when it runs.
		// It reads as no actions, which no configuration has, so the next plan
		// writes the configured ones.
		return []ruleAction{}, []string{"it has no actions, so it changes nothing when it matches. The next " +
			"apply writes the configured actions"}, nil
	}

	var warnings []string
	actions := make([]ruleAction, 0, len(rawEntries))
	for index, rawEntry := range rawEntries {
		var entry *storedAction
		if json.Unmarshal(rawEntry, &entry) != nil || entry == nil {
			return nil, nil, unsupported("action %d is empty", index+1)
		}
		actionType, _ := jsonString(entry.ActionType)
		if actionType == "" {
			return nil, nil, unsupported("action %d has no type, so Spike ignores it", index+1)
		}

		converted := ruleAction{Type: actionType}
		switch actionType {
		case actionReassignIncident:
			responder, err := responderFromStored(*entry, index)
			if err != nil {
				return nil, nil, err
			}
			converted = responder
		case actionSuppressIncident:
		case actionAcknowledgeIncident, actionResolveIncident:
			converted.SendAlert = sendAlertFromStored(entry.SendAlert)
		case actionChangeEscalation:
			converted.EscalationPolicyID = stringFromStored(entry.Escalation)
		case actionPriority:
			converted.Priority = stringFromStored(entry.Priority)
		case actionSeverity:
			converted.Severity = stringFromStored(entry.Severity)
		case actionOutboundWebhook:
			converted.OutboundWebhookID = stringFromStored(entry.OutboundWebhook)
		case actionTimerResolve:
			var timeWarnings []string
			converted.After = wholeNumberFromStored(entry.Time, "time", &timeWarnings)
			converted.Unit = stringFromStored(entry.Unit)
			for _, warning := range timeWarnings {
				warnings = append(warnings, fmt.Sprintf("action %d: %s", index+1, warning))
			}
		case actionRouteToOtherTeam:
			converted.DestinationTeamID = stringFromStored(entry.DestinationTeam)
			converted.DestinationIntegrationID = stringFromStored(entry.DestinationIntegration)
		case actionChangeIntegration:
			converted.DestinationIntegrationID = stringFromStored(entry.DestinationIntegration)
		case actionPageTargets:
			page, err := pageFromStored(*entry, index)
			if err != nil {
				return nil, nil, err
			}
			converted = page
		case unmanagedActionExecutePlaybook:
			return nil, nil, unsupported("action %d runs a playbook, which this provider cannot manage yet", index+1)
		default:
			return nil, nil, unsupported("action %d has the type %q, which this provider does not know (Spike "+
				"ignores it)", index+1, actionType)
		}
		actions = append(actions, converted)
	}
	return actions, warnings, nil
}

// responderFromStored reads a reassignIncident action in each shape Spike
// accepts: { user }, { user, team } and { oncall }. A shape the provider
// cannot represent is an unsupportedRuleError, never an empty value: reading
// an unknown shape as "no user" would hide what the rule does, and the next
// apply would overwrite it without the plan saying so.
//
// Spike treats a missing, null or "" value as absent. An action naming no one
// reads with every attribute unset, which no configuration matches, so the
// next plan shows the configured responder being written.
func responderFromStored(entry storedAction, index int) (ruleAction, error) {
	responder := ruleAction{Type: actionReassignIncident}
	var err error
	if responder.UserID, err = storedReferenceID(entry.User, index, "user"); err != nil {
		return ruleAction{}, err
	}
	if responder.OncallScheduleID, err = storedReferenceID(entry.Oncall, index, "on-call schedule"); err != nil {
		return ruleAction{}, err
	}
	if responder.TeamID, err = storedReferenceID(entry.Team, index, "team"); err != nil {
		return ruleAction{}, err
	}

	switch {
	case responder.UserID != nil && responder.OncallScheduleID != nil:
		return ruleAction{}, unsupported("action %d adds both a user and an on-call schedule as responders, "+
			"which Spike no longer accepts", index+1)
	case responder.TeamID != nil && responder.UserID == nil:
		return ruleAction{}, unsupported("action %d names the team a responder is added through, but no user", index+1)
	}
	return responder, nil
}

// pageFromStored reads a pageTargets action. Every target kind Spike accepts
// is mapped; any other value is an unsupportedRuleError, never a target
// quietly left out, so the next apply cannot drop whom Spike would page.
// Values Spike ignores are ignored here too: an id on everyone, a team on a
// kind other than user, and `via`, which Spike keeps as sent but no longer
// reads, so a rule saved with any via is never refused.
func pageFromStored(entry storedAction, index int) (ruleAction, error) {
	page := ruleAction{Type: actionPageTargets}

	var rawTargets []json.RawMessage
	if isJSONNull(entry.Targets) || json.Unmarshal(entry.Targets, &rawTargets) != nil {
		return ruleAction{}, unsupported("action %d pages targets that are not a list", index+1)
	}
	page.Targets = []ruleTarget{}
	for _, rawTarget := range rawTargets {
		target, err := pageTargetFromStored(rawTarget, index)
		if err != nil {
			return ruleAction{}, err
		}
		page.Targets = append(page.Targets, target)
	}
	page.Targets = sortedUniqueTargets(page.Targets)
	return page, nil
}

// pageTargetFromStored reads one { kind, id?, team? } target.
func pageTargetFromStored(raw json.RawMessage, index int) (ruleTarget, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return ruleTarget{}, unsupported("action %d pages a target that is not an object", index+1)
	}
	kind, isString := jsonString(fields["kind"])
	if !isString || !slices.Contains(targetKinds, kind) {
		return ruleTarget{}, unsupported("action %d pages a target of kind %s, which this provider does not know",
			index+1, strings.TrimSpace(string(fields["kind"])))
	}

	target := ruleTarget{Kind: kind}
	if kind == targetKindEveryone {
		return target, nil
	}
	var err error
	if target.ID, err = storedReferenceID(fields["id"], index, kind+" target's id"); err != nil {
		return ruleTarget{}, err
	}
	if target.ID == nil {
		return ruleTarget{}, unsupported("action %d pages a %s target that names no id", index+1, kind)
	}
	if kind == targetKindUser {
		if target.TeamID, err = storedReferenceID(fields["team"], index, "user target's team"); err != nil {
			return ruleTarget{}, err
		}
	}
	return target, nil
}

// storedReferenceID reads an id a stored action names: a string, or a number
// kept as its literal text. Absent, null and "" mean "not named". Anything
// else (an object, a list, a boolean) is a shape the provider does not know.
func storedReferenceID(raw json.RawMessage, index int, subject string) (*string, error) {
	id, readable := idFromStored(raw)
	if !readable {
		return nil, unsupported("action %d names its %s as %s, which this provider cannot read", index+1, subject,
			string(bytes.TrimSpace(raw)))
	}
	return id, nil
}

// sendAlertFromStored reads sendAlert with the engine's semantics: only the
// string "true" alerts. The dashboard stores booleans, which the engine reads
// as false; such a rule reads as false here and Terraform rewrites it as the
// string "true" if configured so. An absent value stays absent, so an unset
// send_alert is not changed.
func sendAlertFromStored(raw json.RawMessage) *bool {
	if isJSONNull(raw) {
		return nil
	}
	sendsAlert := bytes.Equal(bytes.TrimSpace(raw), []byte(`"true"`))
	return &sendsAlert
}

// stringFromStored reads a string field. Numbers are kept as their literal
// text; anything else reads as unset.
func stringFromStored(raw json.RawMessage) *string {
	if text, isString := jsonString(raw); isString {
		return &text
	}
	if number, isNumber := jsonNumber(raw); isNumber {
		text := number.String()
		return &text
	}
	return nil
}

// textFromStored reads a condition's text and reports whether it was stored
// as a JSON number, which the dashboard does for numeric comparisons.
//
// Such text reads as unset rather than as the string it looks like. The engine
// trims the text, which throws on a number, and then treats the whole rule as
// never matching, not just this condition. Reading it as "250" would make the
// broken rule look identical to a working configuration, so Terraform would
// never repair it; unset differs from every valid configuration (text is
// required), so the next plan rewrites it as a string, as wholeNumberFromStored
// does for unusable counts.
func textFromStored(raw json.RawMessage) (*string, bool) {
	if _, isNumber := jsonNumber(raw); isNumber {
		return nil, true
	}
	return stringFromStored(raw), false
}

// timezoneFromStored treats "" like an absent zone: the engine falls back to
// UTC for both.
func timezoneFromStored(raw json.RawMessage) *string {
	timezone := stringFromStored(raw)
	if timezone == nil || *timezone == "" {
		return nil
	}
	return timezone
}

// wholeNumberFromStored reads a count or duration that may be stored as a
// number or as a numeric string ("12" from dashboard forms). A value that is
// not a whole number reads as unset, with a warning naming the attribute, so
// Terraform rewrites it.
func wholeNumberFromStored(raw json.RawMessage, attribute string, warnings *[]string) *int64 {
	if isJSONNull(raw) {
		return nil
	}
	var text string
	if number, isNumber := jsonNumber(raw); isNumber {
		text = number.String()
	} else if stored, isString := jsonString(raw); isString {
		text = strings.TrimSpace(stored)
	}
	value, err := strconv.ParseFloat(text, 64)
	// Beyond 2^53 JavaScript numbers are no longer exact, so no such value
	// was ever meant.
	if err != nil || value != math.Trunc(value) || math.Abs(value) > 1<<53 {
		*warnings = append(*warnings, fmt.Sprintf("%s is stored as %s, which is not a whole number, so it reads as "+
			"unset and the next apply writes the configured value", attribute, string(raw)))
		return nil
	}
	whole := int64(value)
	return &whole
}

// daysFromStored reads incidentDays' days the way the engine does, with
// parseInt(day, 10), dropping values that parse to nothing because they can
// never match.
func daysFromStored(raw json.RawMessage) []int64 {
	var entries []json.RawMessage
	if isJSONNull(raw) || json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	days := []int64{}
	for _, entry := range entries {
		if day, parsed := javaScriptParseInt(entry); parsed {
			days = append(days, day)
		}
	}
	return sortedUnique(days)
}

// javaScriptParseInt mimics parseInt(value, 10) for a JSON number or string:
// leading whitespace, an optional sign, then as many digits as there are.
func javaScriptParseInt(raw json.RawMessage) (int64, bool) {
	var text string
	if number, isNumber := jsonNumber(raw); isNumber {
		text = number.String()
	} else if stored, isString := jsonString(raw); isString {
		text = stored
	} else {
		return 0, false
	}
	text = strings.TrimLeft(text, " \t\n\r")
	sign := ""
	if strings.HasPrefix(text, "-") || strings.HasPrefix(text, "+") {
		sign, text = text[:1], text[1:]
	}
	digits := 0
	for digits < len(text) && text[digits] >= '0' && text[digits] <= '9' {
		digits++
	}
	if digits == 0 {
		return 0, false
	}
	value, err := strconv.ParseInt(sign+text[:digits], 10, 64)
	return value, err == nil
}

// ---------------------------------------------------------------------------
// small helpers

func jsonString(raw json.RawMessage) (string, bool) {
	var text string
	if len(raw) == 0 || json.Unmarshal(raw, &text) != nil {
		return "", false
	}
	return text, true
}

func jsonNumber(raw json.RawMessage) (json.Number, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || (trimmed[0] != '-' && (trimmed[0] < '0' || trimmed[0] > '9')) {
		return "", false
	}
	var number json.Number
	if json.Unmarshal(trimmed, &number) != nil {
		return "", false
	}
	return number, true
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

// isTruthy applies JavaScript truthiness to a JSON value.
func isTruthy(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	switch {
	case isJSONNull(trimmed), bytes.Equal(trimmed, []byte("false")), bytes.Equal(trimmed, []byte(`""`)):
		return false
	}
	if number, isNumber := jsonNumber(trimmed); isNumber {
		value, err := number.Float64()
		return err != nil || value != 0
	}
	return true
}

func valueOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func sortedUnique[Value int64 | string](values []Value) []Value {
	unique := slices.Clone(values)
	slices.Sort(unique)
	return slices.Compact(unique)
}
