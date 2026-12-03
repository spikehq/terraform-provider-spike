package escalationpolicy

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"

	"github.com/spikehq/terraform-provider-spike/internal/client"
)

// Spike decides whom a step may page from the teams the policy belongs to:
//
//   - a team target must be one of the policy's own teams;
//   - a person must be an active member of one of them, except people the
//     stored policy already pages, who are kept when it is updated;
//   - an on-call schedule may belong to any team of the organisation;
//   - phone, SMS and WhatsApp may not page a team of more than 50 active
//     members.
//
// The provider knows the policy's teams only when it decides them itself: on
// create, and when team_id changes, Spike lists the policy in team_id alone
// (see teamIDsToSend). Otherwise the policy may be shared with teams the
// provider does not track. So the checks below refuse at plan time only what
// Spike is certain to refuse, and explainRefusedTargets turns every other
// refusal into an error on the attribute that caused it.

// policyTeamChecks is what the plan-time checks know about the policy's teams.
type policyTeamChecks struct {
	// teamID is the planned team_id, or "" while it is not known.
	teamID string
	// teamIsTheOnlyTeam is true when Spike will list the policy in teamID
	// alone after this apply.
	teamIsTheOnlyTeam bool
	// alreadyPagedUserIDs are the users the policy paged before this plan;
	// Spike keeps them whatever their team.
	alreadyPagedUserIDs []string
}

// checkTargetsAgainstPolicyTeam refuses the team and user targets Spike is
// certain to refuse. prior is the state (empty when creating).
func (r *policyResource) checkTargetsAgainstPolicyTeam(ctx context.Context, plan, prior escalationPolicyModel, creating bool, diagnostics *diag.Diagnostics) {
	checks := policyTeamChecks{}
	if isKnown(plan.TeamID) {
		checks.teamID = plan.TeamID.ValueString()
		movesTeam := isKnown(prior.TeamID) && prior.TeamID.ValueString() != checks.teamID
		checks.teamIsTheOnlyTeam = creating || movesTeam
	}
	if !creating {
		diagnostics.Append(forEachKnownTarget(ctx, prior.Steps, func(_ path.Path, target targetModel) {
			if isKnown(target.UserID) {
				checks.alreadyPagedUserIDs = append(checks.alreadyPagedUserIDs, target.UserID.ValueString())
			}
		})...)
	}

	diagnostics.Append(forEachKnownTarget(ctx, plan.Steps, func(targetPath path.Path, target targetModel) {
		if isKnown(target.TeamID) {
			r.checkTeamTarget(target.TeamID.ValueString(), targetPath.AtName("team_id"), checks, diagnostics)
		}
		if isKnown(target.UserID) {
			r.checkUserTarget(ctx, target.UserID.ValueString(), targetPath.AtName("user_id"), checks, diagnostics)
		}
	})...)
}

// checkTeamTarget requires a team of the organisation and, when the policy's
// teams are known, the policy's own team.
func (r *policyResource) checkTeamTarget(teamID string, attribute path.Path, checks policyTeamChecks, diagnostics *diag.Diagnostics) {
	if err := r.provider.Directory.RequireTeam(teamID); err != nil {
		diagnostics.AddAttributeError(attribute, "Unknown team", err.Error())
		return
	}
	if !checks.teamIsTheOnlyTeam || teamID == checks.teamID {
		return
	}
	diagnostics.AddAttributeError(attribute, "Team is not the policy's team", fmt.Sprintf(
		"A step can alert everyone only in the policy's own team, %s, and %s is another team. To page "+
			"someone in that team, page its on-call schedule with oncall_schedule_id.",
		r.describeTeam(checks.teamID), r.describeTeam(teamID)))
}

// checkUserTarget requires a person the policy newly pages to be on the
// policy's team, when that team is the policy's only one. A user who is not
// an active member of the organisation is reported by requireActiveMembers.
func (r *policyResource) checkUserTarget(ctx context.Context, userID string, attribute path.Path, checks policyTeamChecks, diagnostics *diag.Diagnostics) {
	if !checks.teamIsTheOnlyTeam || slices.Contains(checks.alreadyPagedUserIDs, userID) {
		return
	}
	team, teamFound := r.provider.Directory.Team(checks.teamID)
	user, userFound, err := r.provider.Directory.User(ctx, userID)
	if err != nil || !teamFound || !userFound || slices.Contains(team.MemberIDs, userID) {
		return
	}
	diagnostics.AddAttributeError(attribute, "User is not in the policy's team", fmt.Sprintf(
		"%s is not a member of %s, the policy's team, and a step can page a person directly only from the "+
			"policy's own team. Add them to the team, or page their own team's on-call schedule with "+
			"oncall_schedule_id.", describeUser(user.FullName(), userID), r.describeTeam(checks.teamID)))
}

// describeUser names a user for a diagnostic: "Ada Lovelace (64a…)".
func describeUser(fullName, userID string) string {
	if fullName == "" {
		return userID
	}
	return fmt.Sprintf("%s (%s)", fullName, userID)
}

// targetRefusal says how to explain one of Spike's target refusal codes.
type targetRefusal struct {
	// attribute is the target attribute the refusal is about.
	attribute string
	summary   string
	advice    string
}

var targetRefusals = map[string]targetRefusal{
	teamTargetNotFoundCode: {
		attribute: "team_id",
		summary:   "Unknown team",
		advice:    "Use the id of one of the organisation's teams, from the spike_team data source.",
	},
	teamTargetNotPolicyTeamCode: {
		attribute: "team_id",
		summary:   "Team is not the policy's team",
		advice: "A step can alert everyone only in one of the policy's own teams. To page another team, " +
			"page its on-call schedule with oncall_schedule_id.",
	},
	teamTargetTooLargeCode: {
		attribute: "team_id",
		summary:   "Team too large for this via",
		advice: fmt.Sprintf("phone, sms and whatsapp can page a team of at most %d active members. Use "+
			"push-notification or email for this team, or page its on-call schedule instead.",
			maximumTeamMembersForPerRecipientVias),
	},
	userNotInPolicyTeamCode: {
		attribute: "user_id",
		summary:   "User is not in the policy's team",
		advice: "A step can page a person directly only from the policy's own teams. Add them to the team, " +
			"or page their own team's on-call schedule with oncall_schedule_id.",
	},
	oncallTargetNotFoundCode: {
		attribute: "oncall_schedule_id",
		summary:   "On-call schedule not found",
		advice: "The schedule does not exist, was deleted, or belongs to a private team this API key cannot " +
			"open. Take the id from the spike_oncall_schedule data source.",
	},
}

// explainRefusedTargets turns Spike's refusal of a target into an error on
// that target's attribute, and reports whether err was such a refusal. Spike
// names the target in its message, by id or, for teams and users, by name.
// When no configured target matches, the error is reported without a path.
func (r *policyResource) explainRefusedTargets(ctx context.Context, plan escalationPolicyModel, err error, diagnostics *diag.Diagnostics) bool {
	apiError, isAPIError := client.AsAPIError(err)
	if !isAPIError || (apiError.StatusCode != http.StatusBadRequest && apiError.StatusCode != http.StatusNotFound) {
		return false
	}
	refusal, isTargetRefusal := targetRefusals[apiError.Code]
	if !isTargetRefusal {
		return false
	}
	detail := fmt.Sprintf("Spike refused the escalation policy: %s.\n\n%s", apiError.Message, refusal.advice)

	matched := false
	diagnostics.Append(forEachKnownTarget(ctx, plan.Steps, func(targetPath path.Path, target targetModel) {
		if r.refusalNamesTarget(ctx, apiError, refusal, target) {
			diagnostics.AddAttributeError(targetPath.AtName(refusal.attribute), refusal.summary, detail)
			matched = true
		}
	})...)
	if !matched {
		diagnostics.AddError(refusal.summary, detail)
	}
	return true
}

// refusalNamesTarget reports whether Spike's message names this target.
func (r *policyResource) refusalNamesTarget(ctx context.Context, apiError *client.APIError, refusal targetRefusal, target targetModel) bool {
	value := target.targetAttributes()[refusal.attribute]
	if !isKnown(value) {
		return false
	}
	id := value.ValueString()
	message := apiError.Message

	if apiError.Code == teamTargetTooLargeCode && !strings.Contains(message, "a "+target.Via.ValueString()+" alarm") {
		return false // the same team may also be paged on a via without a cap
	}
	if strings.Contains(message, id) {
		return true
	}
	name := r.displayNameOf(ctx, refusal.attribute, id)
	return name != "" && strings.Contains(message, `"`+name+`"`)
}

// displayNameOf is the name Spike quotes a team or user by in its messages,
// or "" when the directory does not know it.
func (r *policyResource) displayNameOf(ctx context.Context, attribute, id string) string {
	switch attribute {
	case "team_id":
		if team, found := r.provider.Directory.Team(id); found {
			return team.Name
		}
	case "user_id":
		if user, found, err := r.provider.Directory.User(ctx, id); err == nil && found {
			return user.FullName()
		}
	}
	return ""
}
