# An integration is where alerts enter Spike. A monitoring tool sends events to
# the integration's webhook_url; Spike turns them into incidents on the
# integration's service and pages people through its escalation policy.

data "spike_team" "payments" {
  name = "Payments"
}

data "spike_user" "ada" {
  email = "ada@example.com"
}

# The service the incidents belong to and the policy that pages for them,
# managed in the same configuration. Referencing them, rather than pasting
# ids, makes Terraform create them before the integration and destroy the
# integration first. To use ones made in the dashboard instead, look them up
# with the spike_service and spike_escalation_policy data sources.
resource "spike_service" "checkout" {
  team_id = data.spike_team.payments.id
  name    = "Checkout API"
}

resource "spike_escalation_policy" "checkout" {
  team_id = data.spike_team.payments.id
  name    = "Checkout primary"

  steps = [
    { targets = [{ via = "phone", user_id = data.spike_user.ada.id }] },
  ]
}

# Datadog monitors for the checkout service.
resource "spike_integration" "checkout_datadog" {
  team_id              = data.spike_team.payments.id
  slug                 = "datadog" # see the spike_integration_types data source
  name                 = "Checkout - Datadog monitors"
  description          = "Card authorisation latency and error-rate monitors."
  service_id           = spike_service.checkout.id
  escalation_policy_id = spike_escalation_policy.checkout.id

  # Page again if nobody acknowledges within 15 minutes, and keep cycling
  # through the escalation policy until someone does.
  ack_timeout_minutes = 15
  repeat_escalation   = true

  # Close incidents nobody resolved after a day.
  auto_resolve = {
    after = 1
    unit  = "days"
  }
}

# Hand this URL to the monitoring tool: paste it into a webhook in Datadog's
# Webhooks integration, or pass the value to whatever manages Datadog (for
# example a Datadog provider resource in the same configuration). It embeds
# the integration's secret token, so it is sensitive; print it with
#   terraform output -raw checkout_datadog_webhook_url
output "checkout_datadog_webhook_url" {
  value     = spike_integration.checkout_datadog.webhook_url
  sensitive = true
}

# An email integration receives alerts at email_address instead of a webhook.
# Keep it switched off until the mail rules that forward to it are in place.
resource "spike_integration" "checkout_email" {
  team_id              = data.spike_team.payments.id
  slug                 = "email"
  name                 = "Checkout - payment provider status emails"
  service_id           = spike_service.checkout.id
  escalation_policy_id = spike_escalation_policy.checkout.id

  # Every status email is its own incident rather than a repeat of the last.
  disable_incident_suppression = true
  enabled                      = false
}

output "checkout_alert_email_address" {
  value     = spike_integration.checkout_email.email_address
  sensitive = true
}
