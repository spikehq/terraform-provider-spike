# Alert routing rules act on incidents as they arrive. A rule matches when ANY
# of its condition_groups matches, and a group matches when ALL of its
# conditions do. Its actions then run in order.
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
    { type = "reassignIncident", user_id = data.spike_user.ada.id },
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
