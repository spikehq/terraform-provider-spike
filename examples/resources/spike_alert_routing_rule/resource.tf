# Alert routing rules act on incidents as they arrive. A rule matches when ANY
# of its condition_groups matches, and a group matches when ALL of its
# conditions do. Its actions then run in order.
#
# A rule is one branch (condition_groups and actions) or an if/else written as
# branches: Spike runs the actions of the first branch that matches, and no
# other. spike_alert_routing_rule_order sets the order a team's rules run in.
#
# Every create, change and destroy of a rule emails the organisation's admins
# (turning a rule on or off with `enabled` does not).

data "spike_team" "payments" {
  name = "Payments"
}

# The on-call lead who takes over checkout failures after hours.
data "spike_user" "ada" {
  email = "ada@example.com"
}

# The Platform team's on-call, added as a responder to checkout failures.
data "spike_team" "platform" {
  name = "Platform"
}

data "spike_oncall_schedule" "platform_primary" {
  name    = "Platform primary"
  team_id = data.spike_team.platform.id
}

# The records the first rule points at, looked up by name. If this
# configuration manages them instead, reference those resources (for example
# spike_integration.checkout_datadog.id): Terraform then creates them before
# the rule and destroys the rule before them.
data "spike_integration" "checkout_datadog" {
  name    = "Checkout - Datadog monitors"
  team_id = data.spike_team.payments.id
}

data "spike_service" "checkout" {
  name    = "Checkout API"
  team_id = data.spike_team.payments.id
}

data "spike_escalation_policy" "checkout_night" {
  name    = "Checkout night shift"
  team_id = data.spike_team.payments.id
}

# An outbound webhook must belong to the rule's own team.
data "spike_outbound_webhook" "incident_relay" {
  name    = "Incident relay"
  team_id = data.spike_team.payments.id
}

# Checkout failures outside office hours: raise priority, hand them to the
# on-call lead, page through the night escalation policy, and tell the
# automation service.
resource "spike_alert_routing_rule" "checkout_after_hours" {
  team_id     = data.spike_team.payments.id
  name        = "Checkout failures after hours"
  description = "Night and weekend checkout alerts go straight to the on-call lead."

  # Only incidents from this integration and this service (omit both for
  # every integration of the team). service_ids needs integration_ids.
  integration_ids = [data.spike_integration.checkout_datadog.id]
  service_ids     = [data.spike_service.checkout.id]

  condition_groups = [
    # Every night between 20:00 and 08:00 London time (a window whose end is
    # before its start runs overnight)...
    {
      conditions = [
        { type = "incidentMessage", comparator = "contains", text = "checkout" },
        { type = "incidentTiming", start = "20:00", end = "08:00", timezone = "Europe/London" },
      ]
    },
    # ...or any time at the weekend (0 is Sunday, 6 is Saturday).
    {
      conditions = [
        { type = "incidentMessage", comparator = "contains", text = "checkout" },
        { type = "incidentDays", days = [0, 6], timezone = "Europe/London" },
      ]
    },
  ]

  actions = [
    { type = "priority", priority = "p1" },
    # Ada is added through the Payments team, which the incident is shared
    # with when a private team owns it; without team_id she is added and
    # nothing is shared.
    { type = "reassignIncident", user_id = data.spike_user.ada.id, team_id = data.spike_team.payments.id },
    # Whoever is on call for Platform when the rule fires is added too, and a
    # private team's incident is shared with Platform.
    { type = "reassignIncident", oncall_schedule_id = data.spike_oncall_schedule.platform_primary.id },
    { type = "changeEscalation", escalation_policy_id = data.spike_escalation_policy.checkout_night.id },
    { type = "outboundWebhook", outbound_webhook_id = data.spike_outbound_webhook.incident_relay.id },
  ]
}

# Noisy staging alerts: acknowledge them without paging anyone, and resolve
# them automatically after an hour. Payload values are matched with
# incidentDetails, using a dotted path into the event.
resource "spike_alert_routing_rule" "staging_quiet" {
  team_id = data.spike_team.payments.id
  name    = "Quiet staging alerts"

  condition_groups = [
    {
      conditions = [
        { type = "incidentDetails", keypair = "labels.environment", comparator = "equals", text = "staging" },
      ]
    },
  ]

  actions = [
    { type = "acknowledgeIncident", send_alert = false },
    { type = "timerResolve", after = 1, unit = "hours" },
  ]
}

# Flapping alerts: once an incident has been suppressed 20 times in 10
# minutes, lower its severity. Turned off until the thresholds are agreed.
resource "spike_alert_routing_rule" "flapping" {
  team_id = data.spike_team.payments.id
  name    = "Flapping alerts"
  enabled = false

  condition_groups = [
    { conditions = [{ type = "suppressedInTimeframe", occurrences = 20, timeframe_minutes = 10 }] },
  ]

  actions = [
    { type = "severity", severity = "sev3" },
  ]
}

# Route fraud alerts that arrive on the Payments integrations to the Risk
# team's own intake integration. Only priority and severity actions may
# accompany routeToOtherTeam.
data "spike_team" "risk" {
  name = "Risk"
}

data "spike_integration" "risk_intake" {
  name    = "Risk intake"
  team_id = data.spike_team.risk.id
}

resource "spike_alert_routing_rule" "fraud_to_risk" {
  team_id = data.spike_team.payments.id
  name    = "Fraud alerts belong to Risk"

  condition_groups = [
    { conditions = [{ type = "incidentMessage", comparator = "regexMatch", text = "fraud|chargeback" }] },
  ]

  actions = [
    {
      type                       = "routeToOtherTeam"
      destination_team_id        = data.spike_team.risk.id
      destination_integration_id = data.spike_integration.risk_intake.id
    },
    { type = "severity", severity = "sev1" },
  ]
}

# A checkout outage pages the whole Payments team, the Platform on-call and
# Ada. A page only alerts them: nobody is added as a responder (use a
# reassignIncident action for that). When a private team owns the incident,
# it is shared with the teams they are paged through; an incident a public
# team owns is open to everyone already. A page has no channel choice: each
# person is told by push notification, Slack DM and Microsoft Teams DM wherever
# those reach them, or by email when none does, and nobody is phoned or
# texted. { kind = "everyone" } pages every active member of the organisation.
resource "spike_alert_routing_rule" "checkout_outage" {
  team_id = data.spike_team.payments.id
  name    = "Checkout outage pages Payments and Platform"

  condition_groups = [
    { conditions = [{ type = "incidentMessage", comparator = "contains", text = "checkout down" }] },
  ]

  actions = [
    {
      type = "pageTargets"
      targets = [
        { kind = "team_members", id = data.spike_team.payments.id },
        { kind = "team_oncall", id = data.spike_team.platform.id },
        # A person on several teams names the team they are paged through.
        { kind = "user", id = data.spike_user.ada.id, team_id = data.spike_team.payments.id },
      ]
    },
  ]
}

# While the Platform rotation is on a break (Pause rotation in the dashboard),
# send Platform's alerts to the holiday cover policy, and when nobody at all
# is on call in the Platform team, add Ada as a responder. On-call conditions
# read the rota rather than the incident, so while one is true it matches
# every incident the rule applies to: name the integrations it is meant for
# rather than applying it to every integration.
data "spike_integration" "platform_alerts" {
  name    = "Platform - Prometheus"
  team_id = data.spike_team.platform.id
}

data "spike_escalation_policy" "platform_holiday_cover" {
  name    = "Platform holiday cover"
  team_id = data.spike_team.platform.id
}

resource "spike_alert_routing_rule" "platform_on_a_break" {
  team_id         = data.spike_team.platform.id
  name            = "Platform on a break"
  integration_ids = [data.spike_integration.platform_alerts.id]

  condition_groups = [
    {
      conditions = [{
        type               = "oncallPaused"
        team_id            = data.spike_team.platform.id
        oncall_schedule_id = data.spike_oncall_schedule.platform_primary.id
      }]
    },
  ]

  actions = [
    { type = "changeEscalation", escalation_policy_id = data.spike_escalation_policy.platform_holiday_cover.id },
  ]
}

resource "spike_alert_routing_rule" "platform_nobody_on_call" {
  team_id         = data.spike_team.platform.id
  name            = "Nobody on call in Platform"
  integration_ids = [data.spike_integration.platform_alerts.id]

  condition_groups = [
    # Omitting oncall_schedule_id counts every schedule of the team.
    { conditions = [{ type = "oncallCount", team_id = data.spike_team.platform.id, comparator = "equals", count = 0 }] },
  ]

  actions = [
    { type = "reassignIncident", user_id = data.spike_user.ada.id },
  ]
}

# An if/else: critical checkout incidents page the on-call lead, other
# checkout incidents are raised to p2, and nothing else is changed. Spike
# runs the first branch that matches. Each branch's id and name are read
# from Spike: a name given in the dashboard is kept.
#
# An else (a last branch that matches every incident) can no longer be added
# to a rule. The branch a rule ends with in Spike, when it matches every
# incident, is kept as the else: an else the rule already has, or the only
# branch of a rule that matches every incident, so branches can be added
# above such a rule. Conditions that need
# the incident (incidentSuppressed, suppressedInTimeframe) are refused in a
# rule with several branches.
resource "spike_alert_routing_rule" "checkout_triage" {
  team_id = data.spike_team.payments.id
  name    = "Checkout triage"

  branches = [
    {
      condition_groups = [
        {
          conditions = [
            { type = "incidentMessage", comparator = "contains", text = "checkout" },
            { type = "priority", priority = "p1" },
          ]
        },
      ]
      actions = [
        { type = "reassignIncident", user_id = data.spike_user.ada.id, team_id = data.spike_team.payments.id },
      ]
    },
    {
      # Patterns are RE2, matched without regard to case.
      condition_groups = [
        { conditions = [{ type = "incidentMessage", comparator = "regexMatch", text = "^checkout(-api)? " }] },
      ]
      actions = [{ type = "priority", priority = "p2" }]
    },
  ]
}
