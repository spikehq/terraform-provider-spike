package integration

import (
	"fmt"
	"math"
	"net/url"
	"slices"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// Pure conversions between Terraform values and the integration wire shapes.
// Nothing here does I/O; mapping_test.go covers every function.

// newCreateRequest builds the create body from a plan whose team_id is known.
// Unknown optional values (name and description left to the server) are
// omitted rather than sent empty.
func newCreateRequest(plan integrationModel) createRequest {
	request := createRequest{
		Slug:             plan.Slug.ValueString(),
		Service:          plan.ServiceID.ValueString(),
		Escalation:       plan.EscalationPolicyID.ValueString(),
		Teams:            []string{plan.TeamID.ValueString()},
		CustomName:       plan.Name.ValueString(),
		Description:      plan.Description.ValueString(),
		AckTimeout:       plan.AckTimeoutMinutes.ValueInt64Pointer(),
		RepeatEscalation: plan.RepeatEscalation.ValueBool(),
	}
	if !plan.AutoResolve.IsNull() {
		setting := timerResolveFor(plan.AutoResolve)
		request.TimerResolve = &setting
	}
	return request
}

// newUpdateRequest builds an update body holding only what the plan changes.
//
// Sending an unchanged field is not harmless: update re-validates every
// reference it receives, and a stored slug that has since left the catalog
// fails validation too. name and description are sent only when set, because
// the API ignores empty values and the plan keeps the current value when they
// are removed from config.
func newUpdateRequest(plan, state integrationModel) updateRequest {
	var request updateRequest

	if !plan.Slug.Equal(state.Slug) {
		request.Slug = plan.Slug.ValueStringPointer()
	}
	if isSetAndChanged(plan.Name, state.Name) {
		request.CustomName = plan.Name.ValueStringPointer()
	}
	if isSetAndChanged(plan.Description, state.Description) {
		request.Description = plan.Description.ValueStringPointer()
	}
	if !plan.ServiceID.Equal(state.ServiceID) {
		request.Service = plan.ServiceID.ValueStringPointer()
	}
	if !plan.EscalationPolicyID.Equal(state.EscalationPolicyID) {
		request.Escalation = plan.EscalationPolicyID.ValueStringPointer()
	}
	if !plan.AckTimeoutMinutes.Equal(state.AckTimeoutMinutes) {
		request.AckTimeout = &ackTimeoutChange{minutes: plan.AckTimeoutMinutes.ValueInt64Pointer()}
	}
	if !plan.RepeatEscalation.Equal(state.RepeatEscalation) {
		request.RepeatEscalation = plan.RepeatEscalation.ValueBoolPointer()
	}
	if !plan.DisableIncidentSuppression.Equal(state.DisableIncidentSuppression) {
		request.DisableIncidentSuppression = plan.DisableIncidentSuppression.ValueBoolPointer()
	}
	if !plan.AutoResolve.Equal(state.AutoResolve) {
		setting := timerResolveFor(plan.AutoResolve)
		request.TimerResolve = &setting
	}

	return request
}

func isSetAndChanged(planned, current types.String) bool {
	return !planned.IsNull() && !planned.IsUnknown() && !planned.Equal(current)
}

// timerResolveFor converts auto_resolve into the API's timerResolve. An unset
// auto_resolve becomes exactly {"enabled": false}; see timerResolveSetting.
func timerResolveFor(autoResolve types.Object) timerResolveSetting {
	if autoResolve.IsNull() || autoResolve.IsUnknown() {
		return timerResolveSetting{Enabled: false}
	}
	attributes := autoResolve.Attributes()
	after := attributes["after"].(types.Int64)
	unit := attributes["unit"].(types.String)
	return timerResolveSetting{Enabled: true, Time: after.ValueInt64(), Unit: unit.ValueString()}
}

// updateWasApplied reports whether the record already holds everything the
// update asked for. Update saves and then does follow-up work that can fail, so
// an error can arrive after the change was stored; comparing a fresh read with
// the request tells the two apart.
func updateWasApplied(request updateRequest, record integrationRecord) bool {
	switch {
	case request.Slug != nil && record.Slug != *request.Slug:
		return false
	case request.CustomName != nil && !pointsTo(record.CustomName, *request.CustomName):
		return false
	case request.Description != nil && !pointsTo(record.Description, *request.Description):
		return false
	case request.Service != nil && record.Service.ID != *request.Service:
		return false
	case request.Escalation != nil && record.Escalation.ID != *request.Escalation:
		return false
	case request.RepeatEscalation != nil && isTrue(record.RepeatEscalation) != *request.RepeatEscalation:
		return false
	case request.DisableIncidentSuppression != nil &&
		isTrue(record.DisableIncidentSuppression) != *request.DisableIncidentSuppression:
		return false
	case request.AckTimeout != nil && !ackTimeoutMatches(request.AckTimeout.minutes, record.AckTimeout):
		return false
	case request.TimerResolve != nil && !timerResolveMatches(*request.TimerResolve, record.TimerResolve):
		return false
	}
	return true
}

func ackTimeoutMatches(wanted *int64, stored *float64) bool {
	minutes, isSet := storedAckTimeout(stored)
	if wanted == nil {
		return !isSet
	}
	return isSet && minutes == float64(*wanted)
}

// timerResolveMatches reports whether the stored setting is the one sent. An
// auto-resolve that was sent switched on must also be stored switched on: a
// stored {enabled: false, time, unit} has the same time and unit, but the
// update that would have switched it on did not land.
func timerResolveMatches(wanted timerResolveSetting, stored *timerResolveRecord) bool {
	rule, isSet := autoResolveRuleOf(stored)
	if !wanted.Enabled {
		return !isSet
	}
	return isSet && isTrue(stored.Enabled) && rule.after == float64(wanted.Time) && rule.unit == wanted.Unit
}

// inexactSettingHandling is how integrationFromRecord shows a stored setting
// that has no exact Terraform value:
//
//   - an ack timeout or auto-resolve time that is not a whole number, which
//     the API accepts and the dashboard can save, while Terraform works in
//     whole numbers;
//   - an auto-resolve whose enabled flag is not true but which still holds a
//     time and unit. Spike resolves incidents whenever a time and unit are
//     held, while the dashboard shows auto-resolve as off.
type inexactSettingHandling int

const (
	// approximateInexactSettings shows the nearest value Terraform can hold:
	// the rounded number, and auto_resolve as set. The data source uses it,
	// and so do Create and Update, which must store the planned value when
	// Spike holds one Terraform cannot tell apart from it.
	approximateInexactSettings inexactSettingHandling = iota

	// rewriteInexactSettings shows the setting with a time of 0, a value
	// that every validator refuses, so no configuration can match it and the
	// next plan rewrites the setting with the configured value. Read (which
	// import runs too) and the refresh after a failed update use it. A
	// rounded value could equal the configuration, and
	// Terraform would then never correct Spike's value: 2.5 minutes stored
	// against ack_timeout_minutes = 3, or an auto-resolve the dashboard shows
	// as off against a configuration that has it on.
	rewriteInexactSettings
)

// integrationFromRecord maps an integration the API returned onto Terraform
// state. Create, Read, Update, import and the data source all use it, so an
// integration always reads back the same way. The diagnostics are warnings
// about stored values Terraform cannot hold exactly; they never fail a read.
//
// Missing keys get the model defaults the API would have applied on save,
// because GET returns a lean document without them for integrations older than
// the field.
func integrationFromRecord(record integrationRecord, hooksURL string, inexact inexactSettingHandling) (integrationModel, diag.Diagnostics) {
	var warnings diag.Diagnostics

	model := integrationModel{
		ID:                         types.StringValue(record.ID),
		TeamID:                     teamIDFromRecord(record.Teams, &warnings),
		Slug:                       types.StringValue(record.Slug),
		TypeName:                   types.StringValue(record.TypeName),
		Name:                       types.StringPointerValue(record.CustomName),
		Description:                types.StringPointerValue(record.Description),
		ServiceID:                  idOrNull(record.Service),
		EscalationPolicyID:         idOrNull(record.Escalation),
		AckTimeoutMinutes:          ackTimeoutFromRecord(record.AckTimeout, inexact, &warnings),
		RepeatEscalation:           types.BoolValue(isTrue(record.RepeatEscalation)),
		DisableIncidentSuppression: types.BoolValue(isTrue(record.DisableIncidentSuppression)),
		AutoResolve:                autoResolveFromRecord(record.TimerResolve, inexact, &warnings),
		Enabled:                    types.BoolValue(isEnabled(record)),
		Token:                      types.StringValue(record.Token),
		WebhookURL:                 types.StringValue(webhookURL(hooksURL, record.Token)),
		EmailAddress:               types.StringNull(),
	}
	if isTrue(record.EmailHooks) {
		model.EmailAddress = types.StringValue(record.Token + "@" + emailHooksDomain(hooksURL))
	}

	return model, warnings
}

// integrationFoundInTeam maps an integration that the data source found by
// name in teamID. The name lookup matches every integration whose teams
// include teamID, and Spike can list another team first, so the team
// reported is the one the lookup asked about rather than teams[0]. The
// several-teams warning, which is about the team the resource tracks, does
// not apply to such a lookup either.
func integrationFoundInTeam(record integrationRecord, teamID, hooksURL string) (integrationModel, diag.Diagnostics) {
	if slices.Contains(record.Teams, teamID) {
		record.Teams = []string{teamID} // record is a copy; the caller's is untouched
	}
	return integrationFromRecord(record, hooksURL, approximateInexactSettings)
}

// teamIDFromRecord reads the team from teams[0]. The API tags an integration
// with a teams array but uses only its first element (the archive emails and
// activity log read teams[0]), and integrations created without a team have
// none at all.
func teamIDFromRecord(teams []string, warnings *diag.Diagnostics) types.String {
	switch {
	case len(teams) == 0:
		warnings.AddAttributeWarning(path.Root("team_id"), "Integration has no team",
			"Spike has this integration in no team, so it is missing from team views in the dashboard. "+
				"Setting team_id replaces it with an integration in that team.")
		return types.StringNull()
	case len(teams) > 1:
		warnings.AddAttributeWarning(path.Root("team_id"), "Integration is in several teams",
			fmt.Sprintf("Spike has this integration in %d teams; Terraform tracks the first, %s, which is "+
				"the one Spike uses for emails and activity.", len(teams), teams[0]))
	}
	return types.StringValue(teams[0])
}

func idOrNull(link reference) types.String {
	if link.ID == "" {
		return types.StringNull()
	}
	return types.StringValue(link.ID)
}

// storedAckTimeout reads the stored ack timeout. Zero means none: the API
// treats any falsy value as "no timeout" and the dashboard saves 0 to remove
// one.
func storedAckTimeout(stored *float64) (minutes float64, isSet bool) {
	if stored == nil || *stored <= 0 {
		return 0, false
	}
	return *stored, true
}

// timeNeedingRewrite is the time rewriteInexactSettings shows. Both
// ack_timeout_minutes and auto_resolve.after must be at least 1, so no
// configuration holds it and the next plan always rewrites the setting.
const timeNeedingRewrite = 0

func ackTimeoutFromRecord(stored *float64, inexact inexactSettingHandling, warnings *diag.Diagnostics) types.Int64 {
	minutes, isSet := storedAckTimeout(stored)
	if !isSet {
		return types.Int64Null()
	}
	whole := math.Round(minutes)
	if whole == minutes {
		return types.Int64Value(int64(whole))
	}

	problem := fmt.Sprintf("Spike stores an ack timeout of %v minutes, and Terraform works in whole minutes.", minutes)
	if inexact == rewriteInexactSettings {
		warnings.AddAttributeWarning(path.Root("ack_timeout_minutes"), "Ack timeout is not a whole number",
			fmt.Sprintf("%s Terraform shows it as %d, which no configuration can hold, so that the next apply "+
				"replaces it with the configured value.", problem, timeNeedingRewrite))
		return types.Int64Value(timeNeedingRewrite)
	}
	warnings.AddAttributeWarning(path.Root("ack_timeout_minutes"), "Ack timeout is not a whole number",
		fmt.Sprintf("%s Terraform shows it as %d.", problem, int64(whole)))
	return types.Int64Value(int64(whole))
}

// autoResolveRule is auto-resolve as the incident engine sees it.
type autoResolveRule struct {
	after float64
	unit  string
}

// autoResolveRuleOf reads the stored timerResolve the way Spike's incident
// engine does: auto-resolve is on whenever both time and unit are set, and the
// enabled flag is never consulted.
func autoResolveRuleOf(stored *timerResolveRecord) (autoResolveRule, bool) {
	if stored == nil || stored.Time == nil || *stored.Time == 0 || stored.Unit == nil || *stored.Unit == "" {
		return autoResolveRule{}, false
	}
	return autoResolveRule{after: *stored.Time, unit: *stored.Unit}, true
}

// autoResolveFromRecord reads auto_resolve as set whenever the incident
// engine acts on it. A stored setting that is switched off but holds a time,
// or whose time is not a whole number, is inexact (see
// inexactSettingHandling). A missing enabled flag counts as switched off, as
// it does in the dashboard.
func autoResolveFromRecord(stored *timerResolveRecord, inexact inexactSettingHandling, warnings *diag.Diagnostics) types.Object {
	rule, isSet := autoResolveRuleOf(stored)
	if !isSet {
		return types.ObjectNull(autoResolveAttributeTypes)
	}

	whole := math.Round(rule.after)
	switchedOff := !isTrue(stored.Enabled)
	fractional := whole != rule.after
	if !switchedOff && !fractional {
		return autoResolveValue(int64(whole), rule.unit)
	}

	summary := "Auto-resolve time is not a whole number"
	problem := fmt.Sprintf("Spike stores an auto-resolve time of %v %s, and Terraform works in whole numbers.",
		rule.after, rule.unit)
	if switchedOff {
		summary = "Auto-resolve is switched off but still active"
		problem = fmt.Sprintf("Spike has auto-resolve switched off for this integration but still holds a time "+
			"of %v %s. Spike resolves incidents whenever a time is held, while the dashboard shows "+
			"auto-resolve as off.", rule.after, rule.unit)
	}

	if inexact == rewriteInexactSettings {
		warnings.AddAttributeWarning(path.Root("auto_resolve"), summary,
			fmt.Sprintf("%s Terraform shows after = %d, which no configuration can hold, so that the next "+
				"apply saves auto_resolve as configured: switched on with the configured time, or cleared "+
				"when the configuration has no auto_resolve.", problem, timeNeedingRewrite))
		return autoResolveValue(timeNeedingRewrite, rule.unit)
	}
	warnings.AddAttributeWarning(path.Root("auto_resolve"), summary,
		fmt.Sprintf("%s Terraform shows auto_resolve as %d %s.", problem, int64(whole), rule.unit))
	return autoResolveValue(int64(whole), rule.unit)
}

func autoResolveValue(after int64, unit string) types.Object {
	return types.ObjectValueMust(autoResolveAttributeTypes, map[string]attr.Value{
		"after": types.Int64Value(after),
		"unit":  types.StringValue(unit),
	})
}

// webhookURL is where a monitoring tool sends events: the push-events route of
// the hooks service. The provider builds it from its own hooks_url because the
// API returns a webhook URL on the production host in every environment.
func webhookURL(hooksURL, token string) string {
	return hooksURL + "/" + token + "/push-events"
}

// emailHooksDomain is the mail domain whose addresses reach email
// integrations. Spike's hosted hooks services (the spike.sh hosts, staging
// included) accept mail on the production domain; any other hooks host is a
// development stack that uses the dev domain.
func emailHooksDomain(hooksURL string) string {
	parsed, err := url.Parse(hooksURL)
	if err == nil {
		host := parsed.Hostname()
		if host == "spike.sh" || strings.HasSuffix(host, ".spike.sh") {
			return "email-hooks.spike.sh"
		}
	}
	return "email-hooks-dev.spike.sh"
}

// configuredText remembers which of name and description the configuration
// set at the last apply. Spike cannot clear either, so when one disappears
// from the configuration the plan keeps the current value, and this is how
// the provider knows to warn that the removal will not take effect.
type configuredText struct {
	Name        bool `json:"name"`
	Description bool `json:"description"`
}

// configuredTextPrivateKey is the private-state key that holds configuredText.
const configuredTextPrivateKey = "configured_text"

func configuredTextOf(config integrationModel) configuredText {
	return configuredText{Name: !config.Name.IsNull(), Description: !config.Description.IsNull()}
}

// unclearableTextWarnings warns about name or description having been removed
// from the configuration while Spike still holds a value for it.
func unclearableTextWarnings(config, state integrationModel, lastApplied configuredText) diag.Diagnostics {
	var warnings diag.Diagnostics
	removed := []struct {
		attribute  string
		wasSet     bool
		configured types.String
		current    types.String
	}{
		{"name", lastApplied.Name, config.Name, state.Name},
		{"description", lastApplied.Description, config.Description, state.Description},
	}
	for _, field := range removed {
		if !field.wasSet || !field.configured.IsNull() || field.current.IsNull() {
			continue
		}
		warnings.AddAttributeWarning(path.Root(field.attribute), "Spike cannot remove this value",
			fmt.Sprintf("%s was removed from the configuration, but the Spike API cannot clear an "+
				"integration's %s, so it stays %q. Set %s to the value you want instead of removing it.",
				field.attribute, field.attribute, field.current.ValueString(), field.attribute))
	}
	return warnings
}

// integrationTypesFromCatalog turns the type catalog into a list sorted by
// slug. The slug is the catalog KEY, which is what create accepts, never the
// entry's own slug field ("influx" is keyed "influx" but says "influxdata").
func integrationTypesFromCatalog(catalog map[string]integrationType) []integrationTypeModel {
	keys := make([]string, 0, len(catalog))
	for key := range catalog {
		if key == catalogPseudoSlug || key == uptimeSlug {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)

	typeList := make([]integrationTypeModel, 0, len(keys))
	for _, key := range keys {
		entry := catalog[key]
		typeList = append(typeList, integrationTypeModel{
			Slug:        types.StringValue(key),
			Name:        types.StringValue(entry.Name),
			Description: types.StringPointerValue(entry.Description),
			DocsURL:     types.StringValue(entry.DocsURL),
		})
	}
	return typeList
}

// slugProblem explains why slug cannot be used to create an integration, or
// returns "" when the catalog has it. A value that is some entry's own slug
// field rather than its key (such as "influxdata") gets the key to use.
func slugProblem(slug string, catalog map[string]integrationType) string {
	if _, isKey := catalog[slug]; isKey {
		return ""
	}
	for key, entry := range catalog {
		if entry.Slug == slug && key != slug {
			return fmt.Sprintf("Spike lists %q under the slug %q; use slug = %q.", entry.Name, key, key)
		}
	}
	return fmt.Sprintf("%q is not an integration type this Spike deployment supports. "+
		"The spike_integration_types data source lists the slugs you can use.", slug)
}

// isEnabled reads the disabled flag, which integrations older than the flag
// do not have: they were never disabled.
func isEnabled(record integrationRecord) bool {
	return !isTrue(record.Disabled)
}

func pointsTo(stored *string, wanted string) bool {
	return stored != nil && *stored == wanted
}

func isTrue(flag *bool) bool {
	return flag != nil && *flag
}
