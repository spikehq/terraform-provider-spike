# Import a rule by its id (24 hexadecimal characters). team_id and everything
# else are read from Spike, and a rule with several branches is read as
# branches. Rules that run a playbook, that use condition or action types this
# provider does not know, or that the dashboard scoped to services only (with
# no integrations) cannot be imported.
terraform import spike_alert_routing_rule.checkout_after_hours 66a1f0c2e4b0a1b2c3d4e5f6
