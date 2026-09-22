package alertroutingrule

import (
	"context"
	"fmt"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
)

// verifyReferences confirms, before anything is written, that every id the
// rule points at exists and belongs to this organisation.
//
// Spike does not check this itself. A missing integration or service id is
// silently dropped when the rule is read back, which Terraform would report as
// an inconsistent result. Action ids are not checked at all and are resolved
// only at incident time, so a typo'd user or escalation id would make every
// matching event fail to create an incident, and a webhook id that is not the
// team's would send incidents to the wrong endpoint. Checking here turns all of
// these into a clear plan-time error.
func verifyReferences(ctx context.Context, provider *providerdata.Data, api rulesAPI, planned rule) diag.Diagnostics {
	verifier := referenceVerifier{ctx: ctx, provider: provider, api: api, teamID: planned.TeamID}

	for _, integrationID := range planned.IntegrationIDs {
		verifier.integrationInScope(integrationID)
	}
	for _, serviceID := range planned.ServiceIDs {
		verifier.service(serviceID)
	}
	for index, action := range planned.Actions {
		verifier.actionReferences(path.Root("actions").AtListIndex(index), action)
	}
	return verifier.diagnostics
}

// referenceVerifier accumulates every problem, so one plan lists them all.
type referenceVerifier struct {
	ctx         context.Context
	provider    *providerdata.Data
	api         rulesAPI
	teamID      string
	diagnostics diag.Diagnostics
}

func (verifier *referenceVerifier) integrationInScope(integrationID string) {
	attribute := path.Root("integration_ids").AtSetValue(types.StringValue(integrationID))
	integration, found := verifier.findIntegration(attribute, integrationID)
	if !found {
		return
	}
	// Spike only runs a team's rules for that team's incidents, so another
	// team's integration never triggers this rule. Spike allows it, so this is
	// a warning.
	if !slices.Contains(integration.TeamIDs, verifier.teamID) {
		verifier.diagnostics.AddAttributeWarning(attribute, "Integration belongs to another team",
			fmt.Sprintf("Integration %s does not belong to team %s, so this rule will not run for its incidents.",
				integrationID, verifier.teamID))
	}
}

func (verifier *referenceVerifier) service(serviceID string) {
	found, err := verifier.api.findService(verifier.ctx, verifier.teamID, serviceID)
	if verifier.failed(err, "service "+serviceID) {
		return
	}
	if !found {
		verifier.diagnostics.AddAttributeError(path.Root("service_ids").AtSetValue(types.StringValue(serviceID)),
			"Service not found",
			fmt.Sprintf("Service %s does not exist in this organisation or has been archived. Use the service's "+
				"id (24 hexadecimal characters), not its number.", serviceID))
	}
}

func (verifier *referenceVerifier) actionReferences(actionPath path.Path, action ruleAction) {
	switch action.Type {
	case actionReassignIncident:
		if action.UserID != nil {
			if err := verifier.provider.Directory.RequireUser(verifier.ctx, *action.UserID); err != nil {
				verifier.diagnostics.AddAttributeError(actionPath.AtName("user_id"), "Unknown user", err.Error())
			}
		}
	case actionChangeEscalation:
		if action.EscalationPolicyID != nil {
			verifier.escalationPolicy(actionPath.AtName("escalation_policy_id"), *action.EscalationPolicyID)
		}
	case actionOutboundWebhook:
		if action.OutboundWebhookID != nil {
			verifier.outboundWebhook(actionPath.AtName("outbound_webhook_id"), *action.OutboundWebhookID)
		}
	case actionRouteToOtherTeam:
		if action.DestinationTeamID != nil && action.DestinationIntegrationID != nil {
			verifier.routingDestination(actionPath, *action.DestinationTeamID, *action.DestinationIntegrationID)
		}
	case actionChangeIntegration:
		if action.DestinationIntegrationID != nil {
			attribute := actionPath.AtName("destination_integration_id")
			verifier.integrationOfTeam(attribute, *action.DestinationIntegrationID, verifier.teamID,
				"changeIntegration can only move incidents to another integration of the rule's own team")
		}
	}
}

func (verifier *referenceVerifier) escalationPolicy(attribute path.Path, escalationID string) {
	found, err := verifier.api.findEscalationPolicy(verifier.ctx, escalationID)
	if verifier.failed(err, "escalation policy "+escalationID) {
		return
	}
	if !found {
		verifier.diagnostics.AddAttributeError(attribute, "Escalation policy not found",
			fmt.Sprintf("Escalation policy %s does not exist in this organisation or has been archived.", escalationID))
	}
}

// outboundWebhook requires the webhook to be one of the rule's team's
// webhooks, as the dashboard offers, and confirms it belongs to this
// organisation before using it.
func (verifier *referenceVerifier) outboundWebhook(attribute path.Path, webhookID string) {
	webhook, found, err := verifier.api.findOutboundWebhook(verifier.ctx, verifier.teamID, webhookID)
	if verifier.failed(err, "outbound webhook "+webhookID) {
		return
	}
	if !found || webhook.OrgID != verifier.provider.Directory.Organization().ID {
		verifier.diagnostics.AddAttributeError(attribute, "Outbound webhook not found",
			fmt.Sprintf("Outbound webhook %s is not a live webhook of team %s.", webhookID, verifier.teamID))
	}
}

// routingDestination checks a routeToOtherTeam target. Spike checks that the
// integration belongs to the destination team, but the provider also confirms
// both the team and the integration belong to this organisation.
func (verifier *referenceVerifier) routingDestination(actionPath path.Path, destinationTeamID, destinationIntegrationID string) {
	teamAttribute := actionPath.AtName("destination_team_id")
	if destinationTeamID == verifier.teamID {
		addRoutingToOwnTeamError(&verifier.diagnostics, teamAttribute)
		return
	}
	if err := verifier.provider.Directory.RequireTeam(destinationTeamID); err != nil {
		verifier.diagnostics.AddAttributeError(teamAttribute, "Unknown team", err.Error())
		return
	}
	verifier.integrationOfTeam(actionPath.AtName("destination_integration_id"), destinationIntegrationID,
		destinationTeamID, "routeToOtherTeam must name one of the destination team's integrations")
}

// integrationOfTeam requires a live integration of this organisation that
// belongs to teamID.
func (verifier *referenceVerifier) integrationOfTeam(attribute path.Path, integrationID, teamID, requirement string) {
	integration, found := verifier.findIntegration(attribute, integrationID)
	if found && !slices.Contains(integration.TeamIDs, teamID) {
		verifier.diagnostics.AddAttributeError(attribute, "Integration belongs to another team",
			fmt.Sprintf("Integration %s does not belong to team %s: %s.", integrationID, teamID, requirement))
	}
}

func (verifier *referenceVerifier) findIntegration(attribute path.Path, integrationID string) (integrationSummary, bool) {
	integration, found, err := verifier.api.findIntegration(verifier.ctx, integrationID)
	if verifier.failed(err, "integration "+integrationID) {
		return integrationSummary{}, false
	}
	if !found {
		verifier.diagnostics.AddAttributeError(attribute, "Integration not found",
			fmt.Sprintf("Integration %s does not exist in this organisation or has been archived. Use the "+
				"integration's id (24 hexadecimal characters), not its webhook token.", integrationID))
	}
	return integration, found
}

// failed records a lookup that could not be made and reports whether it did.
func (verifier *referenceVerifier) failed(err error, subject string) bool {
	if err == nil {
		return false
	}
	providerdata.ReportError(&verifier.diagnostics, "Could not check "+subject, err)
	return true
}
