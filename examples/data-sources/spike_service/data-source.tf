# Look up a service that Terraform does not manage, by exactly one of id,
# name or counter_id. name and counter_id are looked up in team_id, which
# defaults to the provider's team.

# By exact name in the provider's default team.
data "spike_service" "search" {
  name = "Search API"
}

# By name in another team. Names need not be unique; if two services in the
# team share a name, look the service up by id or counter_id instead.
data "spike_team" "payments" {
  name = "Payments"
}

data "spike_service" "checkout" {
  name    = "Checkout API"
  team_id = data.spike_team.payments.id
}

# By the number in the service's dashboard URL (/<team uid>/services/7).
data "spike_service" "billing" {
  counter_id = 7
  team_id    = data.spike_team.payments.id
}

output "checkout_service_id" {
  value = data.spike_service.checkout.id
}
