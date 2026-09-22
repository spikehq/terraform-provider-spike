# Look up an integration created in the dashboard by its exact name, within a
# team (the provider's team when team_id is omitted)...
data "spike_team" "payments" {
  name = "Payments"
}

data "spike_integration" "checkout_uptime" {
  name    = "Checkout - Uptime Robot"
  team_id = data.spike_team.payments.id
}

# ...or by id, which needs no team.
data "spike_integration" "legacy_webhook" {
  id = "64f1c2a9e4b0a1b2c3d4e5f6"
}

# Point another tool at the existing integration. webhook_url embeds the
# integration's secret token, so it is sensitive.
output "checkout_uptime_webhook_url" {
  value     = data.spike_integration.checkout_uptime.webhook_url
  sensitive = true
}
