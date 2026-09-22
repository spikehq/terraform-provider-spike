# Import a webhook of another team as <team_id>/<webhook_id>, both 24
# hexadecimal characters. Use the team's id, not its short uid.
terraform import spike_outbound_webhook.incident_relay 64f1c2a9e4b0a1b2c3d4e5f6/66f1c2a9e4b0a1b2c3d4e5f7

# A webhook of the provider's team_id can be imported by its id alone.
terraform import spike_outbound_webhook.diagnostics 66f1c2a9e4b0a1b2c3d4e5f8
