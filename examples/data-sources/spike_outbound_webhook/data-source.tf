# Spike only finds a webhook through a team it belongs to, so both lookups
# search one team: team_id, or the provider's team_id when it is omitted.
# Archived webhooks are never returned.
data "spike_team" "payments" {
  name = "Payments"
}

# By exact name...
data "spike_outbound_webhook" "incident_relay" {
  name    = "Incident relay"
  team_id = data.spike_team.payments.id
}

# ...or by id, here in the provider's team.
data "spike_outbound_webhook" "diagnostics" {
  id = "66f1c2a9e4b0a1b2c3d4e5f8"
}

output "incident_relay_id" {
  description = "Use this id in alert routing rule and playbook actions."
  value       = data.spike_outbound_webhook.incident_relay.id
}
