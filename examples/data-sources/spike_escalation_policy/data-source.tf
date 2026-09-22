# Look up a policy managed outside this configuration, by exactly one of name
# or id. Archived policies are never returned.
data "spike_team" "payments" {
  name = "Payments"
}

# By exact name in a team...
data "spike_escalation_policy" "checkout" {
  name    = "Checkout primary"
  team_id = data.spike_team.payments.id
}

# ...by exact name in the provider's default team...
data "spike_escalation_policy" "platform" {
  name = "Platform primary"
}

# ...or by id, which needs no team.
data "spike_escalation_policy" "by_id" {
  id = "64f1c2a9e4b0a1b2c3d4e5f6"
}

output "checkout_policy_id" {
  value = data.spike_escalation_policy.checkout.id
}
