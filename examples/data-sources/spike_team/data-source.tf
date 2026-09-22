# Look a team up by exactly one of name (ignoring case), uid or id. Every
# team_id argument takes the team's id, never its name or uid.
data "spike_team" "payments" {
  name = "Payments"
}

# The uid is the short slug in dashboard URLs, e.g. app.spike.sh/plat/...
data "spike_team" "platform" {
  uid = "plat"
}

output "payments_team_id" {
  value = data.spike_team.payments.id
}
