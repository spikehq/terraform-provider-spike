# Changelog

All notable changes to the Spike provider are listed here, newest first. Versions follow
[Semantic Versioning](https://semver.org); see [RELEASING.md](RELEASING.md) for what counts as a breaking
change.

## 0.1.0 (Unreleased)

First release.

FEATURES:

* **New Resource:** `spike_alert_routing_rule`
* **New Resource:** `spike_escalation_policy`
* **New Resource:** `spike_integration`
* **New Resource:** `spike_oncall_schedule` (requires a Spike API that serves `GET /on-calls/:id/config` and `DELETE /on-calls/:id`)
* **New Resource:** `spike_outbound_webhook`
* **New Resource:** `spike_service`
* **New Data Source:** `spike_escalation_policy`
* **New Data Source:** `spike_integration`
* **New Data Source:** `spike_integration_types`
* **New Data Source:** `spike_oncall_schedule`
* **New Data Source:** `spike_outbound_webhook`
* **New Data Source:** `spike_service`
* **New Data Source:** `spike_team`
* **New Data Source:** `spike_user`
