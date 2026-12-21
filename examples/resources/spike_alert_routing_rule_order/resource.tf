# The order the Payments team's alert routing rules run in: the first runs
# first, and each rule sees what the rules before it changed. rule_ids lists
# every rule of the team, including any made in the dashboard (by id). A rule
# added outside Terraform shows as a change here, and the apply stops until it
# is listed or archived.
data "spike_team" "payments" {
  name = "Payments"
}

resource "spike_alert_routing_rule_order" "payments" {
  team_id = data.spike_team.payments.id

  rule_ids = [
    spike_alert_routing_rule.checkout_outage.id,
    spike_alert_routing_rule.checkout_triage.id,
    spike_alert_routing_rule.staging_quiet.id,
    # A rule made in the dashboard.
    "66a1f0c2e4b0a1b2c3d4e5f7",
  ]
}
