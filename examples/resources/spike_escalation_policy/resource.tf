# An escalation policy decides who Spike pages for an incident, how, and in
# which order. Integrations and alert routing rules point at it by id.

data "spike_team" "payments" {
  name = "Payments"
}

data "spike_user" "ada" {
  email = "ada@example.com"
}

data "spike_user" "ben" {
  email = "ben@example.com"
}

# Whoever is on call on this schedule is paged by the targets that use it.
# Schedules are managed in the Spike dashboard; the provider only looks them up.
data "spike_oncall_schedule" "payments_primary" {
  name    = "Payments primary"
  team_id = data.spike_team.payments.id
}

# Incoming webhook URLs are secrets: pass them in, never commit them.
variable "discord_incidents_webhook" {
  type      = string
  sensitive = true
}

resource "spike_escalation_policy" "checkout" {
  team_id     = data.spike_team.payments.id
  name        = "Checkout primary"
  description = "Pages whoever is on call for payments, then the team leads."

  # Give auto-resolving alerts two minutes before anyone is paged.
  delay_minutes = 2

  # On destroy, move the integrations and alert rules that still use this
  # policy to the fallback instead of failing.
  archive_replacement_policy_id = spike_escalation_policy.fallback.id

  steps = [
    {
      # Everyone in a step is paged at once. If nobody acknowledges within
      # 5 minutes, the next step fires.
      escalate_after_minutes = 5
      targets = [
        { via = "push-notification", oncall_schedule_id = data.spike_oncall_schedule.payments_primary.id },
        { via = "slack", channel_id = "C0123ABCD", channel_name = "#checkout-alerts", mention = "here" },
      ]
    },
    {
      escalate_after_minutes = 10
      targets = [
        { via = "phone", oncall_schedule_id = data.spike_oncall_schedule.payments_primary.id },
        { via = "sms", user_id = data.spike_user.ada.id },
      ]
    },
    {
      # The last step's wait only matters when the integration repeats the
      # escalation.
      targets = [
        { via = "phone", user_id = data.spike_user.ada.id },
        { via = "phone", user_id = data.spike_user.ben.id },
        { via = "discord", webhook_url = var.discord_incidents_webhook, channel_name = "#incidents" },
      ]
    },
  ]
}

# The policy the checkout policy hands over to when it is destroyed.
resource "spike_escalation_policy" "fallback" {
  team_id = data.spike_team.payments.id
  name    = "Checkout fallback"

  steps = [
    { targets = [{ via = "email", user_id = data.spike_user.ben.id }] },
  ]
}
