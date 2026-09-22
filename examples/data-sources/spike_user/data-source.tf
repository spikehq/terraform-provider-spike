# Look an active member of the organisation up by email (ignoring case) or id.
# Use the id in escalation policy targets and alert routing rule actions.
data "spike_user" "ada" {
  email = "ada@example.com"
}

output "ada_user_id" {
  value = data.spike_user.ada.id
}
