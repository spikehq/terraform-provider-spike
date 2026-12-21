# Changelog

All notable changes to the Spike provider are listed here, newest first. Versions follow
[Semantic Versioning](https://semver.org); see [RELEASING.md](RELEASING.md) for what counts as a breaking
change.

## 0.3.0 (December 21, 2026)

This release requires the Spike API release that adds alert rule branches, versions, run order and RE2 regex. Do not use it against an older Spike API.

BREAKING CHANGES:

* resource/spike_alert_routing_rule: a `regexMatch` pattern that Spike's RE2 cannot run is now an error at plan time instead of a warning: lookahead, lookbehind, backreferences, a repeat count above 1000, inline flag groups such as `(?i)`, and anything RE2 cannot compile. Spike now refuses such a pattern on save and matches every pattern with RE2, without regard to case. A configuration whose pattern uses one of these must be rewritten before it plans.

FEATURES:

* resource/spike_alert_routing_rule: new `branches` writes a rule as an if/else of up to 10 branches, each with its own `condition_groups` and `actions`: Spike runs the actions of the first branch that matches. Each branch has a computed `id` and `name`, read from Spike, so a name given in the dashboard is kept and every update sends each branch back with its id. A branch keeps its id when it is edited in place or moved; a new one gets an id from Spike. `branches` conflicts with the top-level `condition_groups` and `actions`, which stay the one-branch form: a configuration written before branches plans no change.
* resource/spike_alert_routing_rule: an else (the last of several branches, matching every incident) can no longer be added, as in Spike. The branch a rule ends with in Spike, when it matches every incident, is kept as the else and sent back with its own id: an else the rule already has, or the only branch of a rule that matches every incident, so branches can be added above such a rule, whether its state is in the one-branch form or written as branches. Any other new else is refused at plan time.
* resource/spike_alert_routing_rule: a rule with several branches that uses `incidentSuppressed` or `suppressedInTimeframe`, or a branch other than the last that matches every incident, is refused at plan time.
* resource/spike_alert_routing_rule: a rule that has several branches in Spike while the configuration uses the one-branch form is refused at plan time, with a message to write it as branches, instead of showing and rewriting only its first branch. Refresh switches such a state to branches with a warning, and import reads a rule of several branches as branches.
* resource/spike_alert_routing_rule: new computed `version` is the rule's version in Spike. Every update sends the version Terraform last read, so an update over a change made outside Terraform since (for example in the dashboard) is refused, never retried, and reported as "changed outside Terraform": refresh (run terraform apply without `-refresh=false`) and apply again.
* resource/spike_alert_routing_rule_order: new resource for the order a team's alert routing rules run in. `rule_ids` lists every rule of the team, first to run first. A rule added outside Terraform shows as a change to `rule_ids`, and the apply stops until the rule is listed or archived. Destroying the resource only stops Terraform managing the order. Import it by the team's id.

BUG FIXES:

* resource/spike_alert_routing_rule: the pattern check no longer says that Spike runs JavaScript regular expressions, and no longer warns about uppercase patterns, which Spike matches without regard to case.
* resource/spike_alert_routing_rule: a pattern Spike refuses on save (`REGEX_REFUSED`) is reported on the condition's `text`, and a refusal that names a branch is reported on that branch.
* resource/spike_alert_routing_rule: refresh and import no longer fail on a rule saved with no actions. It is read with a warning, and the next apply writes the configured actions.

## 0.2.0 (December 3, 2026)

FEATURES:

CONCURRENT ON-CALL (needs a Spike API that serves concurrent on-call; more than one person on call at once needs a Spike plan that includes it):

* resource/spike_oncall_schedule: each layer gains `concurrency` (people on call at once, 1 to the number of users), `position_labels` (names of the positions, by 0-based position) and `position_handoff` (`together` or `staggered`). Left unset, a new layer takes Spike's defaults (1, `[]`, `together`) and an existing layer keeps what Spike stores, so a configuration written before concurrent on-call never resets a layer changed in the dashboard and plans no change. Layers are still matched by their place in `layers`; the plan warns when a layer whose users change keeps several people on call only because of the layer stored at its place.
* resource/spike_oncall_schedule: a layer with more people on call than users, or more position names than people on call, is refused at plan time, including a layer that keeps its concurrency from Spike while its users shrink. Spike's plan refusal (403) is reported as "Concurrent on-call is not in your Spike plan" with Spike's upgrade message, and an apply that sets positions against a Spike API without concurrent on-call fails with a clear error instead of an inconsistent result.
* resource/spike_oncall_schedule: new schedule-level `position_labels` names the schedule's positions, by 0-based position, whichever layer is on call; a name there wins over a layer's own. Left unset, Terraform does not manage the names: a new schedule has none, an existing one keeps what Spike stores (names set in the dashboard are reported without planning a change), and no write sends them. Once set, a change made in the dashboard shows as drift; `[]` clears them, and removing the attribute keeps the last names. An apply that sets them against a Spike API that does not take schedule names fails with a clear error.
* data-source/spike_oncall_schedule: new `position_labels` reports the schedule's own position names.
* resource/spike_escalation_policy: a schedule target gains `mode` (`everyone`, the default; `round-robin`; `position`) and `position` (0-based, as the Spike API counts it: `0` is "Position 1" in the dashboard; required with, and only with, `mode = "position"`). Both are read back, so a mode changed in the dashboard shows as drift. A configuration without `mode` plans no change and sends the same body as before.
* resource/spike_escalation_policy: fixed an update silently resetting a schedule step that pages round robin or one position back to paging everyone on call. An update replaces every step, and the provider used to send a schedule target as its id alone; it also never read the mode back, so no plan showed the change.
* resource/spike_escalation_policy: warns when a target pages a position that no layer of its schedule reaches, which pages nobody.
* data-source/spike_oncall_schedule: new `active_shifts` and `next_shifts` list everyone on call now and everyone going on call next, in position order, each with `user_id`, `position`, `position_label`, `start` and `end`. They read Spike's `activeShifts` and `nextShifts`, and fall back to the single-person `activeShift` and `nextShift` only when the lists are absent (an older Spike API), so the data source keeps working once Spike removes the single-person keys.

ON-CALL CONDITIONS:

* resource/spike_alert_routing_rule: conditions can read the rota rather than the incident: `oncallCount` (how many people are on call in a team, or in one of its schedules), `oncallPerson` (whether one person is, or is not, on call anywhere or on one schedule), `oncallOverride` (whether an override is on call on a schedule) and `oncallPaused` (whether a break pauses a schedule's rotation, even when an override covers the break). `oncallPaused` needs a Spike API that serves it; the other three work against the current API.
* resource/spike_alert_routing_rule: an on-call condition's team, person and schedule are checked before anything is written. Spike stores any id there and reads an unknown schedule as "nobody is on call", so a mistyped schedule under `equals` 0 would match every incident.
* resource/spike_alert_routing_rule: a rule built in the dashboard with on-call conditions now imports. It used to be refused as using an unknown condition type.

TEAM COLLABORATION (needs a Spike API that serves Team collaboration):

* resource/spike_escalation_policy: a step target can page everyone in the policy's own team with `team_id`. A person target must be a member of the policy's team, and a schedule of any team may be paged. Targets Spike refuses are reported on the offending attribute.
* resource/spike_alert_routing_rule: `reassignIncident` can add another team's on-call (`oncall_schedule_id`) or a person through a team the incident is shared with (`team_id`).
* resource/spike_alert_routing_rule: new `pageTargets` action pages people, a team, a team's on-call or everyone. A page only alerts people and adds nobody as a responder; `reassignIncident` adds responders. A page has no channel choice: each person is told by push notification, Slack DM and Microsoft Teams DM wherever those reach them, or by email when none does, and nobody is phoned or texted.
* resource/spike_alert_routing_rule: a `pageTargets` action has no `via`, since a page has no channel choice. A rule another client saved with a `via`, which Spike keeps and ignores, is still read.
* resource/spike_alert_routing_rule: a rule whose actions use a shape the provider cannot represent is refused on read instead of being read back as empty and overwritten on the next apply.
* Spike shares an incident with another team (an alert rule's page or added responder, an escalation step paging another team's on-call schedule) only when a private team owns it: an incident a public team owns is already open to the whole organisation.

## 0.1.0 (September 23, 2026)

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
