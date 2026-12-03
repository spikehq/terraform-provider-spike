# An on-call schedule decides who is on call at any moment. Escalation policies
# page its current on-call person by id.
#
# This resource needs two Spike API routes (GET /on-calls/:id/config and
# DELETE /on-calls/:id) that older deployments do not have yet. Until they are
# deployed, use the spike_oncall_schedule data source to reference a schedule
# managed in the Spike dashboard.

data "spike_team" "payments" {
  name = "Payments"
}

data "spike_user" "ada" {
  email = "ada@example.com"
}

data "spike_user" "ben" {
  email = "ben@example.com"
}

resource "spike_oncall_schedule" "payments_primary" {
  team_id = data.spike_team.payments.id
  name    = "Payments primary"

  # Handoff times and restriction windows below are wall-clock times in this
  # zone. Omit it to use the API key owner's time zone.
  timezone = "Europe/London"

  # Names for the schedule's positions, whichever layer is on call: position 0
  # ("Position 1" in the Spike dashboard) first. They win over a layer's own
  # position_labels. Leave this out to manage the names in the dashboard.
  position_labels = ["Primary", "Secondary"]

  # Layers are ordered by priority: a later layer overrides an earlier one, so
  # this weekday layer takes precedence over the round-the-clock base layer.
  layers = [
    {
      # Base layer: Ada and Ben alternate weekly, all day, every day.
      users    = [data.spike_user.ada.id, data.spike_user.ben.id]
      rotation = { length = 1, unit = "weeks", handoff = "09:00", handoff_day = "monday" }
    },
    {
      # Business-hours cover, two people at once: Ada is always the Primary
      # and Ben the Secondary, on call together. An escalation policy can page
      # everyone on call, take turns (round robin), or page one position.
      # Putting more than one person on call at once needs a Spike plan that
      # includes it.
      users            = [data.spike_user.ada.id, data.spike_user.ben.id]
      rotation         = { length = 1, unit = "days" }
      concurrency      = 2
      position_handoff = "together"

      # Only on call Monday 09:00 to Friday 18:00.
      restriction = {
        type    = "weekly"
        windows = [{ from_day = "monday", from_time = "09:00", to_day = "friday", to_time = "18:00" }]
      }
    },
  ]
}

# Pass the schedule's id to an escalation policy target so it pages whoever is
# on call. Destroy escalation policies that reference it before the schedule:
# archiving the schedule leaves their reference dangling.
output "payments_primary_schedule_id" {
  value = spike_oncall_schedule.payments_primary.id
}
