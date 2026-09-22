# An outbound webhook is an HTTP endpoint Spike calls with incident details.
# It only fires when something triggers it: an alert routing rule or playbook
# action, a responder in Slack, Teams or the dashboard, or an on-call
# schedule's shift notifications. Reference its id from those.

# The team that owns the webhook. Alert routing rules can only call webhooks of
# their own team. Omit team_id to use the provider's team_id.
data "spike_team" "payments" {
  name = "Payments"
}

variable "relay_token" {
  description = "Bearer token the automation service expects from Spike."
  type        = string
  sensitive   = true
}

# POSTs incident details, as JSON, to an internal automation service.
resource "spike_outbound_webhook" "incident_relay" {
  team_id     = data.spike_team.payments.id
  name        = "Incident relay"
  description = "Forwards incidents to the payments automation service."
  # Plans show the URL as (sensitive value): webhook URLs often carry a token.
  url    = "https://automation.example.com/hooks/spike"
  method = "POST"

  # Sent with every incident delivery (not with shift notifications). Spike
  # returns header values in plain text, so they end up in Terraform state.
  headers = {
    Authorization = "Bearer ${var.relay_token}"
    X-Source      = "spike"
  }
}

# A form-encoded POST for a receiver that does not accept JSON. content_type
# cannot be changed in place: changing it creates a new webhook and archives
# this one.
resource "spike_outbound_webhook" "legacy_ticketing" {
  team_id      = data.spike_team.payments.id
  name         = "Legacy ticketing bridge"
  url          = "https://tickets.example.com/intake/spike"
  method       = "POST"
  content_type = "url-encoded"
}

# A bodiless GET ping in the provider's default team, e.g. to start a
# diagnostics job. method defaults to GET.
resource "spike_outbound_webhook" "diagnostics" {
  name = "Start diagnostics job"
  url  = "https://ci.example.com/hooks/diagnostics"
}
