package alertroutingrule_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
)

// This file reproduces how Spike reads what a rule checks and does on create
// and update, in both formats:
//
//   - a body sends conditions and actions (branch 1), or branches (the whole
//     list, 1 to 10). An update in the old format replaces branch 1 and keeps
//     the others;
//   - each branch needs a condition and an action, and a refusal of one of
//     its checks names it: "Branch n: ..." and `branch` beside the message;
//   - only the last branch may match every incident, a rule with several
//     branches cannot use conditions that need the incident, and a new else
//     (the last of several branches, matching every incident) is refused
//     with ELSE_NOT_ALLOWED. The stored catch-all (the last branch, when it
//     matches every incident, however many branches there are) is kept as
//     the else only when sent with its own _id;
//   - a branch with a stored _id is that branch; when none carries one, each
//     takes the stored id at its place; branch 1's name is dropped;
//   - a regex pattern Spike's RE2 would not run is refused with REGEX_REFUSED;
//   - an update naming a __v other than the stored one is refused with 409
//     ALERT_RULE_CHANGED, and every update moves __v.

// fakeBranch is one stored branch.
type fakeBranch struct {
	ID         string
	Name       string
	Conditions json.RawMessage
	Actions    json.RawMessage
}

// answeredBranches is the rule's branches as every read answers them. The
// first is always the rule's own conditions and actions.
func (stored *fakeRule) answeredBranches() []map[string]any {
	if len(stored.Branches) == 0 {
		return []map[string]any{{"_id": stored.ID, "conditions": stored.Conditions, "actions": stored.Actions}}
	}
	answered := make([]map[string]any, 0, len(stored.Branches))
	for index, branch := range stored.Branches {
		entry := map[string]any{"_id": branch.ID, "conditions": branch.Conditions, "actions": branch.Actions}
		if index == 0 {
			entry["conditions"], entry["actions"] = stored.Conditions, stored.Actions
		}
		if branch.Name != "" {
			entry["name"] = branch.Name
		}
		answered = append(answered, entry)
	}
	return answered
}

// branchIDs are the ids of the rule's branches, as answered.
func (stored *fakeRule) branchIDs() []string {
	var ids []string
	for _, branch := range stored.answeredBranches() {
		ids = append(ids, branch["_id"].(string))
	}
	return ids
}

// catchAllID is the id of the rule's last branch when it matches every
// alert, whatever the number of branches, or "". It is the branch a write may
// send back as its else.
func (stored *fakeRule) catchAllID() string {
	branches := stored.answeredBranches()
	last := branches[len(branches)-1]
	if !matchesEveryAlert(last["conditions"].(json.RawMessage)) {
		return ""
	}
	return last["_id"].(string)
}

// matchesEveryAlert is a group of allIncidents alone.
func matchesEveryAlert(conditions json.RawMessage) bool {
	var groups [][]map[string]any
	_ = json.Unmarshal(conditions, &groups)
	for _, group := range groups {
		every := len(group) > 0
		for _, condition := range group {
			every = every && condition["conditionType"] == "allIncidents"
		}
		if every {
			return true
		}
	}
	return false
}

// fakeWrite is what a create or update body asks to store.
type fakeWrite struct {
	asBranches    bool
	branches      []fakeBranch
	routesToTeams []string
}

// storeOn writes the branches onto a rule. The old format replaces branch 1
// and keeps the rest.
func (written fakeWrite) storeOn(stored *fakeRule) {
	first := written.branches[0]
	stored.Conditions, stored.Actions = first.Conditions, first.Actions
	switch {
	case written.asBranches:
		stored.Branches = written.branches
	case len(stored.Branches) > 0:
		stored.Branches = slices.Clone(stored.Branches)
		stored.Branches[0].Conditions, stored.Branches[0].Actions = first.Conditions, first.Actions
	}
}

var regexComparators = []any{"regex", "regexMatch", "regex-match"}

// conditionsNeedingTheIncident are refused in a rule with several branches.
var conditionsNeedingTheIncident = []any{"incidentSuppressed", "suppressedInTimeframe", "incidentTags"}

// readRuleWrite reads a create (stored nil) or update body, or refuses it.
func (fake *fakeSpike) readRuleWrite(body ruleBody, stored *fakeRule) (fakeWrite, *fakeRefusal) {
	badRequest := func(message string) *fakeRefusal {
		return &fakeRefusal{status: http.StatusBadRequest, message: message}
	}
	written := fakeWrite{asBranches: len(body.Branches) > 0 && string(body.Branches) != "null"}
	if !written.asBranches {
		written.branches = []fakeBranch{{Conditions: body.Conditions, Actions: body.Actions}}
	} else {
		var sent []map[string]json.RawMessage
		if json.Unmarshal(body.Branches, &sent) != nil || len(sent) < 1 || len(sent) > 10 {
			return fakeWrite{}, badRequest("branches must be a list of 1 to 10 branches")
		}
		for index, entry := range sent {
			branch := fakeBranch{Conditions: entry["conditions"], Actions: entry["actions"]}
			_ = json.Unmarshal(entry["_id"], &branch.ID)
			if index > 0 {
				_ = json.Unmarshal(entry["name"], &branch.Name)
			}
			written.branches = append(written.branches, branch)
		}
	}

	nameBranch := func(index int, refusal *fakeRefusal) *fakeRefusal {
		if !written.asBranches || refusal == nil {
			return refusal
		}
		named := *refusal
		if named.status == http.StatusBadRequest {
			named.message = fmt.Sprintf("Branch %d: %s", index+1, refusal.message)
		}
		named.fields = map[string]any{"branch": index + 1}
		for key, value := range refusal.fields {
			named.fields[key] = value
		}
		return &named
	}

	for index, branch := range written.branches {
		var groups []json.RawMessage
		var actions []map[string]any
		_ = json.Unmarshal(branch.Conditions, &groups)
		_ = json.Unmarshal(branch.Actions, &actions)
		switch {
		case len(groups) == 0:
			return fakeWrite{}, nameBranch(index, badRequest("Need atleast one condition"))
		case len(actions) == 0:
			return fakeWrite{}, nameBranch(index, badRequest("Need atleast one action"))
		}
		if refusal := fake.refusePatterns(branch.Conditions); refusal != nil {
			return fakeWrite{}, nameBranch(index, refusal)
		}
	}

	if written.asBranches {
		for _, branch := range written.branches[:len(written.branches)-1] {
			if matchesEveryAlert(branch.Conditions) {
				return fakeWrite{}, badRequest("Only the last branch may match every incident")
			}
		}
		if refusal := assignBranchIDs(fake, written.branches, stored); refusal != nil {
			return fakeWrite{}, refusal
		}
	}

	branchCount := len(written.branches)
	if !written.asBranches && stored != nil {
		branchCount = len(stored.answeredBranches())
	}
	if branchCount > 1 {
		for _, branch := range written.branches {
			var groups [][]map[string]any
			_ = json.Unmarshal(branch.Conditions, &groups)
			for _, group := range groups {
				for _, condition := range group {
					if slices.Contains(conditionsNeedingTheIncident, condition["conditionType"]) {
						return fakeWrite{}, badRequest("A rule with more than one branch cannot use these conditions: " +
							"incidentSuppressed, suppressedInTimeframe, incidentTags")
					}
				}
			}
		}
	}

	if written.asBranches && len(written.branches) > 1 {
		last := len(written.branches) - 1
		keepsTheStoredElse := stored != nil && stored.catchAllID() != "" && written.branches[last].ID == stored.catchAllID()
		if matchesEveryAlert(written.branches[last].Conditions) && !keepsTheStoredElse {
			return fakeWrite{}, &fakeRefusal{status: http.StatusBadRequest, code: "ELSE_NOT_ALLOWED",
				message: fmt.Sprintf("Branch %d: A rule can no longer gain an else", last+1),
				fields:  map[string]any{"branch": last + 1}}
		}
	}

	if stored != nil && len(body.Version) > 0 {
		var versionSent int
		if json.Unmarshal(body.Version, &versionSent) != nil || versionSent < 0 {
			return fakeWrite{}, badRequest("__v must be a whole number of 0 or more: the __v of the rule as it was read")
		}
		if versionSent != stored.Version {
			return fakeWrite{}, &fakeRefusal{status: http.StatusConflict, code: "ALERT_RULE_CHANGED",
				message: "Someone else has updated this rule. Please refresh and try again.",
				fields:  map[string]any{"__v": stored.Version}}
		}
	}

	var storedActions []map[string]any
	if stored != nil {
		for _, branch := range stored.answeredBranches() {
			var actions []map[string]any
			_ = json.Unmarshal(branch["actions"].(json.RawMessage), &actions)
			storedActions = append(storedActions, actions...)
		}
	}
	written.routesToTeams = []string{}
	for index, branch := range written.branches {
		var actions []map[string]any
		_ = json.Unmarshal(branch.Actions, &actions)
		if message := fake.validateChangeIntegration(actions, body.Teams); message != "" {
			return fakeWrite{}, nameBranch(index, badRequest(message))
		}
		routesToTeams, message := fake.validateRouteToOtherTeam(actions)
		if message != "" {
			return fakeWrite{}, nameBranch(index, badRequest(message))
		}
		written.routesToTeams = append(written.routesToTeams, routesToTeams...)
		if refusal := fake.refuseTargets(actions, storedActions); refusal != nil {
			return fakeWrite{}, nameBranch(index, refusal)
		}
	}
	return written, nil
}

// assignBranchIDs gives each branch the id of the stored branch it is, or a
// new one.
func assignBranchIDs(fake *fakeSpike, branches []fakeBranch, stored *fakeRule) *fakeRefusal {
	var storedIDs []string
	if stored != nil {
		storedIDs = stored.branchIDs()
	}
	var sent []string
	for index := range branches {
		if stored == nil {
			branches[index].ID = ""
		}
		if branches[index].ID != "" {
			sent = append(sent, branches[index].ID)
		}
	}
	if len(sent) == 0 {
		for index := range branches {
			if index < len(storedIDs) {
				branches[index].ID = storedIDs[index]
			}
		}
	} else {
		for index, id := range sent {
			if !slices.Contains(storedIDs, id) || slices.Index(sent, id) != index {
				return &fakeRefusal{status: http.StatusBadRequest,
					message: "A branch _id must be the _id of a branch of this rule, named once"}
			}
		}
	}
	for index := range branches {
		if branches[index].ID == "" {
			branches[index].ID = fake.NewID()
		}
	}
	return nil
}

// refusePatterns refuses a regex pattern Spike would not run: one Go cannot
// compile, or the one the test told the fake to refuse.
func (fake *fakeSpike) refusePatterns(conditions json.RawMessage) *fakeRefusal {
	fake.mutex.Lock()
	refused := fake.refusedPattern
	fake.mutex.Unlock()
	var groups [][]map[string]any
	_ = json.Unmarshal(conditions, &groups)
	for _, group := range groups {
		for _, condition := range group {
			if !slices.Contains(regexComparators, condition["comparator"]) {
				continue
			}
			pattern, _ := condition["text"].(string)
			if _, err := regexp.Compile(pattern); err == nil && pattern != refused {
				continue
			}
			conditionType, _ := condition["conditionType"].(string)
			return &fakeRefusal{status: http.StatusBadRequest, code: "REGEX_REFUSED",
				message: fmt.Sprintf("The %s condition's text uses syntax Spike can't run safely. Rewrite the "+
					"pattern without it.", conditionType),
				fields: map[string]any{"conditionType": conditionType, "field": "text",
					"reason": "unsupported_syntax", "unsupportedSyntax": []string{}}}
		}
	}
	return nil
}
