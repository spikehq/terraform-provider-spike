terraform {
  required_providers {
    spike = {
      source = "spikehq/spike"
    }
  }
}

# Create an API key in Spike under Settings → API, and pass it in the
# SPIKE_API_KEY environment variable rather than writing it into configuration.
provider "spike" {
  # api_key = "..."   # or SPIKE_API_KEY

  # The team that resources without their own team_id belong to: the Platform
  # team's 24-character id (not its short uid). Or set SPIKE_TEAM_ID. When
  # omitted, the organisation's only team, or its default team, is used.
  team_id = "64f1c2a9e4b0a1b2c3d4e5f6"
}
