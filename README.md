# Terraform Provider for Spike

Manage [Spike](https://spike.sh) incident-management configuration as code with Terraform or OpenTofu:
who gets paged and how (escalation policies), what incidents belong to (services), where alerts enter
Spike (integrations), what happens to incidents as they arrive (alert routing rules) and which HTTP
endpoints Spike calls (outbound webhooks).

- Registry: [`spikehq/spike`](https://registry.terraform.io/providers/spikehq/spike/latest)
- Documentation: [`docs/`](docs/) (generated from the provider schema and [`examples/`](examples/))
- Changes: [CHANGELOG.md](CHANGELOG.md)

## Resources and data sources

| Name | Resource | Data source | What it is |
|---|:---:|:---:|---|
| `spike_escalation_policy` | ✓ | ✓ | Who is paged for an incident, how (phone, SMS, email, push, Slack, Teams, Discord, …) and in which order |
| `spike_service` | ✓ | ✓ | A part of your system that incidents are attributed to |
| `spike_integration` | ✓ | ✓ | An inbound alert source (webhook or email) that turns monitoring events into incidents on a service |
| `spike_alert_routing_rule` | ✓ | | Conditions on incoming incidents and the actions to take (reassign, suppress, re-prioritise, call a webhook, route to another team, …), as one branch or as an if/else of up to 10 branches |
| `spike_alert_routing_rule_order` | ✓ | | The order a team's alert routing rules run in |
| `spike_outbound_webhook` | ✓ | ✓ | An HTTP endpoint Spike calls with incident details |
| `spike_integration_types` | | ✓ | Every integration type (`slug`) Spike supports |
| `spike_oncall_schedule` | | ✓ | An on-call schedule, to page whoever is on call |
| `spike_team` | | ✓ | A team of your organisation, to find its `id` |
| `spike_user` | | ✓ | An active member of your organisation, to find their `id` |

Teams, users and on-call schedules are managed in the Spike dashboard; the provider only looks them up.

## Requirements

- [Terraform](https://developer.hashicorp.com/terraform/install) 1.0 or later, or
  [OpenTofu](https://opentofu.org) 1.6 or later.
- A Spike organisation and an organisation API key (Spike → Settings → API). Some features, such as
  outbound webhooks and alert routing rules, depend on your Spike subscription.
- To build the provider yourself: [Go](https://go.dev/dl/) 1.26.1 or later (see `go.mod`).

## Authentication and configuration

The provider authenticates with an organisation API key. Every setting can come from the provider block
or from an environment variable; the provider block wins when both are set.

| Provider argument | Environment variable | Default | Purpose |
|---|---|---|---|
| `api_key` | `SPIKE_API_KEY` | none (required) | Organisation API key. Prefer the environment variable so the key never lands in configuration. |
| `team_id` | `SPIKE_TEAM_ID` | the organisation's only team, else its default team | Team that resources without their own `team_id` belong to. Use the team's 24-character id, not its short uid. |
| `base_url` | `SPIKE_API_URL` | `https://api.spike.sh` | Spike API URL. Change it only to reach a different Spike environment. |
| `hooks_url` | `SPIKE_HOOKS_URL` | `https://hooks.spike.sh` | Event-ingestion URL used to build each integration's `webhook_url`. Change it only together with `base_url`. |

```shell
export SPIKE_API_KEY="..."                     # Spike → Settings → API
export SPIKE_TEAM_ID="64f1c2a9e4b0a1b2c3d4e5f6" # optional
```

## Quick start

This configuration looks up a team and two people, then builds the whole path an alert takes: an
escalation policy that pages them, a service, a Datadog integration that routes to both, an alert routing
rule that raises the priority of critical checkout alerts, and an outbound webhook the rule calls.

```hcl
terraform {
  required_providers {
    spike = {
      source  = "spikehq/spike"
      version = "~> 0.1"
    }
  }
}

# Reads SPIKE_API_KEY (and SPIKE_TEAM_ID, when set) from the environment.
provider "spike" {}

# Teams and people are managed in the Spike dashboard; look up their ids.
data "spike_team" "payments" {
  name = "Payments"
}

data "spike_user" "ada" {
  email = "ada@example.com"
}

data "spike_user" "ben" {
  email = "ben@example.com"
}

# Who gets paged: Ada first, by push notification and SMS; Ben by phone if
# nobody acknowledges within 5 minutes.
resource "spike_escalation_policy" "checkout" {
  team_id     = data.spike_team.payments.id
  name        = "Checkout primary"
  description = "Pages the checkout on-call engineers."

  steps = [
    {
      escalate_after_minutes = 5
      targets = [
        { via = "push-notification", user_id = data.spike_user.ada.id },
        { via = "sms", user_id = data.spike_user.ada.id },
      ]
    },
    {
      targets = [
        { via = "phone", user_id = data.spike_user.ben.id },
      ]
    },
  ]
}

# What the incidents are about.
resource "spike_service" "checkout" {
  team_id     = data.spike_team.payments.id
  name        = "Checkout API"
  description = "Card authorisation and capture for web and mobile checkout."
}

# Where the alerts come from: Datadog sends events to this integration's
# webhook_url, and Spike opens incidents on the service and pages through the
# policy.
resource "spike_integration" "checkout_datadog" {
  team_id              = data.spike_team.payments.id
  slug                 = "datadog" # see the spike_integration_types data source
  name                 = "Checkout - Datadog monitors"
  service_id           = spike_service.checkout.id
  escalation_policy_id = spike_escalation_policy.checkout.id
}

# What happens to the alerts: critical checkout incidents become P1 and are
# forwarded to the automation service.
resource "spike_alert_routing_rule" "checkout_critical" {
  team_id         = data.spike_team.payments.id
  name            = "Critical checkout alerts"
  integration_ids = [spike_integration.checkout_datadog.id]

  condition_groups = [
    { conditions = [{ type = "incidentMessage", comparator = "contains", text = "critical" }] },
  ]

  actions = [
    { type = "priority", priority = "p1" },
    { type = "outboundWebhook", outbound_webhook_id = spike_outbound_webhook.incident_relay.id },
  ]
}

# The endpoint the rule calls, with the incident as a JSON body.
resource "spike_outbound_webhook" "incident_relay" {
  team_id = data.spike_team.payments.id
  name    = "Incident relay"
  url     = "https://automation.example.com/hooks/spike"
  method  = "POST"
}

# Give this URL to Datadog (a webhook in its Webhooks integration). It embeds
# the integration's secret token: read it with
#   terraform output -raw checkout_datadog_webhook_url
output "checkout_datadog_webhook_url" {
  value     = spike_integration.checkout_datadog.webhook_url
  sensitive = true
}
```

Run `terraform init`, `terraform plan` and `terraform apply`. Every resource and data source has a fuller,
commented example in [`examples/`](examples/) and on its documentation page.

## Important behaviours

- **Destroy archives.** Spike never hard-deletes configuration. `terraform destroy`, and the destroy half
  of a replacement, archive the record, and the Spike API cannot undo an archive (an archived integration
  can be restored from the dashboard). Plan changes that replace a resource with care.
- **Spike sends emails.** Spike emails the people concerned (team members, responders or organisation
  admins; each resource's documentation says who) when services, escalation policies, outbound webhooks
  and alert routing rules are created or archived, when a rule's settings change, and when integrations are
  archived, enabled or disabled. A large apply or destroy sends many emails.
- **`team_id` defaulting.** Every resource belongs to one team. When a resource does not set `team_id`,
  it gets the provider's `team_id` when it is created, and keeps that team afterwards: changing the
  provider default later never moves or replaces existing resources. An explicit `team_id` must be one of
  your organisation's teams, and it is always the team's 24-character id, never its uid. Changing
  `team_id` moves an escalation policy in place, and replaces a service, integration, alert routing rule
  or outbound webhook.
- **Ids, not uids or tokens.** Every `*_id` argument takes a record's 24-character hexadecimal id. Look ids
  up with the data sources rather than copying them from the dashboard: team uids (`/plat/...`), service
  numbers and integration tokens are not ids.
- **On-call schedules are data-source only for now.** Spike's API cannot yet return a schedule's rotation
  layers or archive a schedule with an API key, so the provider cannot manage schedules. Create them in
  the dashboard and use `spike_oncall_schedule` to page them from escalation policies.
- **Secrets end up in state.** Integration tokens, webhook URLs and outbound webhook headers are marked
  sensitive, so plans hide them, but Terraform state holds them in plain text. Store state securely.
- **Integration changes are eventually consistent.** They take up to a minute to reach Spike's event
  ingestion, which caches each integration for 60 seconds.

## Importing existing configuration

Every resource can be imported, so configuration built in the dashboard can move to Terraform. (A few
alert routing rules cannot; the resource's documentation lists which.)

| Resource | Import id |
|---|---|
| `spike_escalation_policy` | `<policy id>` |
| `spike_service` | `<service id>` or `<team id>/<service number>` |
| `spike_integration` | `<integration id>` (the token is also accepted, but it is a secret) |
| `spike_alert_routing_rule` | `<rule id>` |
| `spike_alert_routing_rule_order` | `<team id>` |
| `spike_outbound_webhook` | `<webhook id>` (provider team) or `<team id>/<webhook id>` |

```shell
terraform import spike_escalation_policy.checkout 64f1c2a9e4b0a1b2c3d4e5f6
```

## Developing the provider

```shell
git clone https://github.com/spikehq/terraform-provider-spike
cd terraform-provider-spike
go install .          # builds terraform-provider-spike into $(go env GOPATH)/bin
```

To make Terraform use your build instead of the registry release, add a `dev_overrides` block to a CLI
configuration file, for example `~/.terraformrc` (OpenTofu reads `~/.tofurc`):

```hcl
provider_installation {
  dev_overrides {
    "spikehq/spike" = "/Users/you/go/bin" # the output of: go env GOPATH, plus /bin
  }
  direct {}
}
```

With the override in place, skip `terraform init` for this provider and run `terraform plan` directly;
Terraform prints a warning that development overrides are in effect. To keep your normal configuration
untouched, put the block in a separate file and point `TF_CLI_CONFIG_FILE` at it.

Useful targets:

| Command | What it does |
|---|---|
| `make build` | `go build ./...` |
| `make install` | Build and install the provider binary |
| `make fmt` / `make vet` | `gofmt` and `go vet` |
| `make test` | Unit and fake-API tests |
| `make testacc` | Live acceptance tests against a real Spike API |
| `make generate` | Format `examples/` and regenerate `docs/` |

The code is organised as one package per resource under `internal/` (API calls, schema, mapping, CRUD and
tests side by side), with shared foundations in `internal/client`, `internal/directory`,
`internal/providerdata` and `internal/validators`. `internal/catalog` lists everything the provider serves.

After changing a schema description or an example, run `make generate` and commit `docs/` with the change.

## Testing

`make test` runs the unit tests and the fake-API tests. The fake-API tests drive the real `terraform`
binary against an in-memory fake of the Spike API, so `terraform` must be on your `PATH`; they need no
Spike account and never contact Spike.

Live acceptance tests (`TestAcc…`) run against a real Spike API and **create, change and archive real
records, which makes Spike send real emails**. Point them at a test organisation or a local Spike stack,
never at production. Put the settings in `.env.acceptance` (ignored by git):

```shell
SPIKE_API_KEY=...                         # API key of the test organisation
SPIKE_TEAM_ID=64f1c2a9e4b0a1b2c3d4e5f6    # a team of that organisation
SPIKE_API_URL=http://localhost:2222       # the Spike API to test against
# SPIKE_ONCALL_SCHEDULE_ID=...            # optional: an existing schedule for the spike_oncall_schedule test
# SPIKE_ACC_REORDER_TEAM=1                # optional: lets the spike_alert_routing_rule_order test reorder
#                                         # SPIKE_TEAM_ID's rules for good; set it only for a scratch team
```

Then run:

```shell
set -a; source .env.acceptance; set +a
make testacc
```

## Releasing

Releases are built and signed by hand with GoReleaser; see [RELEASING.md](RELEASING.md).
