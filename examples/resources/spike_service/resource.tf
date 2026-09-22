# A service is a part of your system that incidents are attributed to.
# Integrations point at a service (and at an escalation policy), so create
# services first and reference their ids from integrations.

# In the provider's default team (the provider block's team_id).
resource "spike_service" "search" {
  name        = "Search API"
  description = "Full-text search behind the storefront."
}

# In a specific team, looked up by name.
data "spike_team" "payments" {
  name = "Payments"
}

resource "spike_service" "checkout" {
  name        = "Checkout API"
  description = "Card authorisation and capture for web and mobile checkout."
  team_id     = data.spike_team.payments.id

  # Changing team_id replaces the service, and destroying a service archives
  # it: integrations still pointing at an archived service drop every event.
  # Creating the replacement first lets integrations move to it before the
  # old service is archived.
  lifecycle {
    create_before_destroy = true
  }
}

output "checkout_service_id" {
  value = spike_service.checkout.id
}
