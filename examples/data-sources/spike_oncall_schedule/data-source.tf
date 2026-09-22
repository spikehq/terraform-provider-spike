# On-call schedules are managed in the Spike dashboard; the provider looks them
# up so escalation policies can page whoever is on call.

# By exact name within a team. The team defaults to the provider's team_id;
# name another team to search there instead.
data "spike_team" "payments" {
  name = "Payments"
}

data "spike_oncall_schedule" "payments_primary" {
  name    = "Payments primary"
  team_id = data.spike_team.payments.id
}

# Schedule names need not be unique in Spike. When several schedules in a team
# share a name, look the one you mean up by id: it is the last part of the
# schedule's URL in the Spike dashboard.
data "spike_oncall_schedule" "platform_secondary" {
  id = "64b7e2a1c3d4e5f60718293a"
}

# Handoff times and restriction windows are wall-clock times in this zone.
output "payments_primary_timezone" {
  value = data.spike_oncall_schedule.payments_primary.timezone
}

# Pass the id wherever an escalation policy should page whoever is on call.
output "payments_primary_schedule_id" {
  value = data.spike_oncall_schedule.payments_primary.id
}
