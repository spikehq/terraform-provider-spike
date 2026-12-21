package alertroutingrule

import (
	"context"
	"maps"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// A configured branch has no id of its own: Spike gives each branch one. An
// update sends each branch with the id of the stored branch it replaces, so
// Spike keeps that branch (and its name) rather than making a new one. Which
// stored branch a configured one is decides that, and the plan shows it.
//
// Branches are paired in three passes:
//
//  1. an else (the last of several branches, matching every incident) is the
//     stored catch-all: the rule's last branch in Spike, when it matches every
//     incident, however many branches the rule has. Spike refuses a new else,
//     and keeps the catch-all as the else only when it is sent with its own
//     id, which also lets a rule of one catch-all branch gain branches above
//     it;
//  2. a branch whose conditions and actions are those of a stored branch is
//     that branch, wherever it moved;
//  3. the remaining branches take the remaining stored branches in order, so
//     an edited branch keeps its id. A branch left over is new.
//
// A state in the one-branch form holds that branch without its id: it is
// paired like any other, its id is known only after the apply, and Update
// sends the catch-all with the id Spike has for it (catchAllIDFor).

// saveOutlook is whether the planned update saves the rule's settings, which
// makes Spike drop the first branch's name.
type saveOutlook int

const (
	savedUnknown saveOutlook = iota
	notSaved
	saved
)

// saveOutlookOf compares the planned settings with the state's, once the
// configuration is known.
func saveOutlookOf(ctx context.Context, config tfsdk.Config, plan ruleModel, state *ruleModel) saveOutlook {
	if state == nil || !config.Raw.IsFullyKnown() {
		return savedUnknown
	}
	planned, planDiagnostics := ruleFromModel(ctx, plan)
	current, stateDiagnostics := ruleFromModel(ctx, *state)
	if planDiagnostics.HasError() || stateDiagnostics.HasError() {
		return savedUnknown
	}
	if sameSettings(planned, current) {
		return notSaved
	}
	return saved
}

// planBranchIdentities plans the id and name of every configured branch, and
// refuses a new else.
func planBranchIdentities(ctx context.Context, plan ruleModel, state *ruleModel, outlook saveOutlook, resp *resource.ModifyPlanResponse) {
	planned, allKnown := branchObjectsOf(plan.Branches)
	if !allKnown {
		return // planned again once known; Spike's refusal covers an apply that meets it first
	}
	stored := storedBranchObjectsOf(state, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	pairs := pairBranches(planned, stored)
	if plannedElse := elseIndexOf(planned); plannedElse >= 0 {
		catchAll := catchAllIndexOf(stored)
		if catchAll < 0 || pairs[plannedElse] != catchAll {
			resp.Diagnostics.AddAttributeError(
				path.Root("branches").AtListIndex(plannedElse).AtName("condition_groups"),
				"An else branch cannot be added", elseAdvice)
			return
		}
	}

	identified := make([]attr.Value, 0, len(planned))
	for index, branch := range planned {
		attributes := maps.Clone(branch.Attributes())
		attributes["id"], attributes["name"] = plannedIdentity(index, pairs[index], stored, outlook)
		object, diagnostics := types.ObjectValue(branchAttributeTypes, attributes)
		resp.Diagnostics.Append(diagnostics...)
		identified = append(identified, object)
	}
	branches, diagnostics := types.ListValue(branchObjectType, identified)
	resp.Diagnostics.Append(diagnostics...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("branches"), branches)...)
}

// storedBranchObjectsOf is the state's branches: its branches list, or the
// one branch of a state in the one-branch form, whose id and name the state
// does not know.
func storedBranchObjectsOf(state *ruleModel, diagnostics *diag.Diagnostics) []types.Object {
	if state == nil {
		return nil
	}
	if !state.Branches.IsNull() {
		stored, _ := branchObjectsOf(state.Branches)
		return stored
	}
	if state.ConditionGroups.IsNull() || state.Actions.IsNull() {
		return nil
	}
	onlyBranch, objectDiagnostics := types.ObjectValue(branchAttributeTypes, map[string]attr.Value{
		"id": types.StringNull(), "name": types.StringUnknown(),
		"condition_groups": state.ConditionGroups, "actions": state.Actions,
	})
	diagnostics.Append(objectDiagnostics...)
	return []types.Object{onlyBranch}
}

// plannedIdentity is the id and name a configured branch will have.
//
// A stored branch keeps both, and a new one gets an id from Spike and has no
// name. Spike drops the name of the first branch, which goes by the rule's,
// whenever it saves the rule's settings.
func plannedIdentity(index, storedIndex int, stored []types.Object, outlook saveOutlook) (attr.Value, attr.Value) {
	if storedIndex < 0 {
		return types.StringUnknown(), types.StringNull()
	}
	storedAttributes := stored[storedIndex].Attributes()
	id := storedAttributes["id"]
	if id.IsNull() {
		id = types.StringUnknown()
	}
	name := storedAttributes["name"]
	if index > 0 || name.IsNull() {
		return id, name
	}
	switch outlook {
	case notSaved:
		return id, name
	case saved:
		return id, types.StringNull()
	default:
		return id, types.StringUnknown()
	}
}

// pairBranches returns, for each planned branch, the index of the stored
// branch it is, or -1 for a new one.
func pairBranches(planned, stored []types.Object) []int {
	pairs := make([]int, len(planned))
	for index := range pairs {
		pairs[index] = -1
	}
	taken := make([]bool, len(stored))
	pair := func(plannedIndex, storedIndex int) {
		pairs[plannedIndex] = storedIndex
		taken[storedIndex] = true
	}

	catchAll, plannedElse := catchAllIndexOf(stored), elseIndexOf(planned)
	if catchAll >= 0 && plannedElse >= 0 {
		pair(plannedElse, catchAll)
	}
	for plannedIndex := range planned {
		for storedIndex := range stored {
			if pairs[plannedIndex] < 0 && !taken[storedIndex] && sameBranchContent(planned[plannedIndex], stored[storedIndex]) {
				pair(plannedIndex, storedIndex)
			}
		}
	}
	// The catch-all's id stays with an else: a branch that is not one never
	// takes it by place, and a new else never takes another branch's.
	nextStored := 0
	for plannedIndex := range planned {
		if pairs[plannedIndex] >= 0 || plannedIndex == plannedElse {
			continue
		}
		for nextStored < len(stored) && (taken[nextStored] || nextStored == catchAll) {
			nextStored++
		}
		if nextStored < len(stored) {
			pair(plannedIndex, nextStored)
		}
	}
	return pairs
}

// elseIndexOf is the index of the else of a planned list of branches: the
// last of two or more, when it matches every incident. It is -1 when there
// is none.
func elseIndexOf(branches []types.Object) int {
	if len(branches) < 2 {
		return -1
	}
	return catchAllIndexOf(branches)
}

// catchAllIndexOf is the index of the last of a list of branches when it
// matches every incident, however many there are, or -1. Of a stored rule,
// it is the branch Spike keeps as the else when it is sent with its id.
func catchAllIndexOf(branches []types.Object) int {
	if len(branches) == 0 {
		return -1
	}
	last := len(branches) - 1
	groups, _ := branches[last].Attributes()["condition_groups"].(types.List)
	if !conditionGroupsMatchEveryIncident(groups) {
		return -1
	}
	return last
}

// catchAllIDFor gives the planned else the id Spike has for the stored
// catch-all, when the state did not know it: a state in the one-branch form
// keeps no branch id. It changes nothing when the planned rule has no else
// without an id, or the stored rule has no catch-all.
func catchAllIDFor(planned *rule, stored rule) {
	plannedLast, storedLast := len(planned.Branches)-1, len(stored.Branches)-1
	if !planned.WrittenAsBranches || plannedLast < 1 || storedLast < 0 ||
		planned.Branches[plannedLast].ID != nil || !planned.Branches[plannedLast].matchesEveryIncident() ||
		!stored.Branches[storedLast].matchesEveryIncident() {
		return
	}
	planned.Branches[plannedLast].ID = stored.Branches[storedLast].ID
}

// sameBranchContent reports whether two branches check and do the same.
func sameBranchContent(first, second types.Object) bool {
	firstAttributes, secondAttributes := first.Attributes(), second.Attributes()
	return firstAttributes["condition_groups"].Equal(secondAttributes["condition_groups"]) &&
		firstAttributes["actions"].Equal(secondAttributes["actions"])
}

// branchObjectsOf returns a branches list's objects, and whether the list
// and every branch in it are known.
func branchObjectsOf(branches types.List) ([]types.Object, bool) {
	if branches.IsNull() || branches.IsUnknown() {
		return nil, false
	}
	objects := make([]types.Object, 0, len(branches.Elements()))
	for _, element := range branches.Elements() {
		object, isObject := element.(types.Object)
		if !isObject || object.IsNull() || object.IsUnknown() {
			return nil, false
		}
		objects = append(objects, object)
	}
	return objects, true
}
