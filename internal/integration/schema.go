package integration

import (
	"context"
	"fmt"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	datasourceschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"

	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// integrationModel is spike_integration's state, and also the spike_integration
// data source's, so that both are filled by the one mapping in mapping.go.
type integrationModel struct {
	ID                         types.String `tfsdk:"id"`
	TeamID                     types.String `tfsdk:"team_id"`
	Slug                       types.String `tfsdk:"slug"`
	TypeName                   types.String `tfsdk:"type_name"`
	Name                       types.String `tfsdk:"name"`
	Description                types.String `tfsdk:"description"`
	ServiceID                  types.String `tfsdk:"service_id"`
	EscalationPolicyID         types.String `tfsdk:"escalation_policy_id"`
	AckTimeoutMinutes          types.Int64  `tfsdk:"ack_timeout_minutes"`
	RepeatEscalation           types.Bool   `tfsdk:"repeat_escalation"`
	DisableIncidentSuppression types.Bool   `tfsdk:"disable_incident_suppression"`
	AutoResolve                types.Object `tfsdk:"auto_resolve"`
	Enabled                    types.Bool   `tfsdk:"enabled"`
	Token                      types.String `tfsdk:"token"`
	WebhookURL                 types.String `tfsdk:"webhook_url"`
	EmailAddress               types.String `tfsdk:"email_address"`
}

// autoResolveModel is the auto_resolve object.
type autoResolveModel struct {
	After types.Int64  `tfsdk:"after"`
	Unit  types.String `tfsdk:"unit"`
}

// autoResolveAttributeTypes describes auto_resolve for building object values.
var autoResolveAttributeTypes = map[string]attr.Type{
	"after": types.Int64Type,
	"unit":  types.StringType,
}

// autoResolveUnits are the units the API accepts.
var autoResolveUnits = []string{"minutes", "hours", "days"}

// longestAutoResolve is the longest auto_resolve Terraform accepts, a year,
// in each unit.
//
// The API sets no upper limit, but it keeps the time as a JavaScript number,
// which cannot hold every int64 exactly: above 2^53 a value reads back
// different from what was applied. The incident engine also hands the delay
// straight to its resolve-timer queue, whose delayed-job scores lose precision
// for far-off times. A year is longer than any auto-resolve anyone means.
var longestAutoResolve = map[string]int64{"minutes": 525600, "hours": 8760, "days": 365}

// autoResolveAtMostAYear refuses an auto_resolve longer than longestAutoResolve.
// It checks the object as a whole because the limit depends on the unit.
type autoResolveAtMostAYear struct{}

var _ validator.Object = autoResolveAtMostAYear{}

func (autoResolveAtMostAYear) Description(context.Context) string {
	return "must not be longer than a year: at most 525600 minutes, 8760 hours or 365 days"
}

func (check autoResolveAtMostAYear) MarkdownDescription(ctx context.Context) string {
	return check.Description(ctx)
}

func (autoResolveAtMostAYear) ValidateObject(ctx context.Context, request validator.ObjectRequest, response *validator.ObjectResponse) {
	if request.ConfigValue.IsNull() || request.ConfigValue.IsUnknown() {
		return
	}
	var autoResolve autoResolveModel
	response.Diagnostics.Append(request.ConfigValue.As(ctx, &autoResolve, basetypes.ObjectAsOptions{})...)
	if response.Diagnostics.HasError() || !isKnownValue(autoResolve.After) || !isKnownValue(autoResolve.Unit) {
		return
	}

	unit := autoResolve.Unit.ValueString()
	limit, isKnownUnit := longestAutoResolve[unit]
	if !isKnownUnit {
		return // the unit's own validator reports this
	}
	if after := autoResolve.After.ValueInt64(); after > limit {
		response.Diagnostics.AddAttributeError(request.Path.AtName("after"), "Auto-resolve longer than a year",
			fmt.Sprintf("auto_resolve of %d %s is longer than a year. Use at most %d %s.", after, unit, limit, unit))
	}
}

func isKnownValue(value attr.Value) bool {
	return !value.IsNull() && !value.IsUnknown()
}

// slugPattern is the shape of every key in the integration type catalog:
// lowercase words joined by hyphens, e.g. "uptime-robot" or "site24x7". The API
// stores the slug verbatim, so anything else could never read back the same.
var slugPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

const (
	// uptimeSlug is Spike's own uptime monitor. Those integrations are created
	// and archived by the uptime feature, not through the integration routes,
	// and are hidden from integration lists.
	uptimeSlug = "spike-uptime"

	// catalogPseudoSlug is the catalog's "All" filter entry. It is not an
	// integration type, so the provider never offers it as a slug.
	catalogPseudoSlug = "all"
)

const resourceDescription = "Manages a Spike integration: an inbound alert source that turns events " +
	"from a monitoring tool into incidents on a service, paged through an escalation policy.\n\n" +
	"Monitoring tools send events to `webhook_url` (or, for the `email` type, to `email_address`). " +
	"Both embed the integration's secret `token`, so they are marked sensitive; anyone who has them " +
	"can create incidents.\n\n" +
	"Changes are eventually consistent: Spike's event ingestion caches each integration for up to 60 " +
	"seconds, so for up to a minute after an apply or a destroy, events may still be routed with the " +
	"previous settings or accepted for an archived integration.\n\n" +
	"Destroying an integration **archives** it; the Spike API cannot undo an archive, only the Spike " +
	"dashboard can restore it. Spike emails the team and the escalation policy's responders when an " +
	"integration is archived. Changing `team_id` replaces the integration, and the replacement has a new " +
	"token and webhook URL, so the monitoring tool must be given the new `webhook_url`.\n\n" +
	"Import by `id`; the `spike_integration` data source finds it by name. Import also accepts the token " +
	"from the integration's dashboard URL, but Terraform prints the import id in its output (and a " +
	"`terraform import` command lands in shell history), so importing by token exposes the secret."

// resourceSchema is the spike_integration schema.
func resourceSchema() schema.Schema {
	return schema.Schema{
		MarkdownDescription: resourceDescription,
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Integration id (24 hexadecimal characters). This is not the token.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"team_id": schema.StringAttribute{
				MarkdownDescription: "Id of the team the integration belongs to (24 hexadecimal characters, not " +
					"the team's short uid). Defaults to the provider's `team_id`. Spike cannot move an integration " +
					"between teams, so changing this replaces the integration, and the replacement has a new token " +
					"and webhook URL.",
				Optional:   true,
				Computed:   true,
				Validators: []validator.String{validators.ObjectID()},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					stringplanmodifier.RequiresReplace(),
				},
			},
			"slug": schema.StringAttribute{
				MarkdownDescription: "Integration type, e.g. `webhook`, `email`, `datadog` or `prometheus`. " +
					"List the types with the `spike_integration_types` data source and use its `slug`. " +
					"Changing it keeps the token and webhook URL.",
				Required: true,
				Validators: []validator.String{
					stringvalidator.RegexMatches(slugPattern,
						"must be an integration type slug such as \"webhook\" or \"uptime-robot\" "+
							"(lowercase letters, digits and hyphens)"),
					stringvalidator.NoneOf(uptimeSlug, catalogPseudoSlug),
				},
			},
			"type_name": schema.StringAttribute{
				MarkdownDescription: "Display name of the integration type, e.g. `Datadog`.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Name shown in Spike. It must not start or end with whitespace. When omitted, " +
					"Spike shows the type name. The Spike API cannot remove a name once it is set: removing this " +
					"argument leaves the current name in place, and the plan warns about it.",
				Optional:      true,
				Computed:      true,
				Validators:    []validator.String{validators.Trimmed()},
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"description": schema.StringAttribute{
				MarkdownDescription: "What the integration is for. An empty string is rejected. Like `name`, it " +
					"cannot be removed once set: removing this argument leaves the current description in place.",
				Optional:      true,
				Computed:      true,
				Validators:    []validator.String{stringvalidator.LengthAtLeast(1)},
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"service_id": schema.StringAttribute{
				MarkdownDescription: "Id of the service that this integration's incidents belong to " +
					"(the service's `id`, not its counter id).",
				Required:   true,
				Validators: []validator.String{validators.ObjectID()},
			},
			"escalation_policy_id": schema.StringAttribute{
				MarkdownDescription: "Id of the escalation policy that pages people for this integration's " +
					"incidents. Required, because an integration without one routes incidents nowhere.",
				Required:   true,
				Validators: []validator.String{validators.ObjectID()},
			},
			"ack_timeout_minutes": schema.Int64Attribute{
				MarkdownDescription: "Re-trigger an incident that nobody acknowledges within this many minutes " +
					"(1 to 10000). Omit it for no acknowledgement timeout.",
				Optional:   true,
				Validators: []validator.Int64{int64validator.Between(1, 10000)},
			},
			"repeat_escalation": schema.BoolAttribute{
				MarkdownDescription: "Start the escalation policy again when it runs out of steps without an " +
					"acknowledgement. Defaults to `false`.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
			},
			"disable_incident_suppression": schema.BoolAttribute{
				MarkdownDescription: "Create a new incident for every repeated alert instead of suppressing " +
					"repeats into the open incident. Defaults to `false`.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
			},
			"auto_resolve": schema.SingleNestedAttribute{
				MarkdownDescription: "Resolve incidents automatically after a fixed time, at most a year. " +
					"Omit it to leave incidents open until someone resolves them.",
				Optional:   true,
				Validators: []validator.Object{autoResolveAtMostAYear{}},
				Attributes: map[string]schema.Attribute{
					"after": schema.Int64Attribute{
						MarkdownDescription: "How many `unit`s after an incident is created to resolve it: " +
							"at most 525600 minutes, 8760 hours or 365 days.",
						Required:   true,
						Validators: []validator.Int64{int64validator.AtLeast(1)},
					},
					"unit": schema.StringAttribute{
						MarkdownDescription: "`minutes`, `hours` or `days`.",
						Required:            true,
						Validators:          []validator.String{stringvalidator.OneOf(autoResolveUnits...)},
					},
				},
			},
			"enabled": schema.BoolAttribute{
				MarkdownDescription: "Whether events create incidents. A disabled integration still accepts " +
					"events but creates no incidents. Defaults to `true`. Every change emails the escalation " +
					"policy's responders and the organisation's admins.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(true),
			},
			"token": schema.StringAttribute{
				MarkdownDescription: "Secret token that identifies the integration to Spike's event ingestion. " +
					"It is part of `webhook_url` and `email_address`, and is stored in plain text in Terraform state.",
				Computed:      true,
				Sensitive:     true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"webhook_url": schema.StringAttribute{
				MarkdownDescription: "URL that the monitoring tool sends events to. Built from the provider's " +
					"`hooks_url` and the token.",
				Computed:      true,
				Sensitive:     true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"email_address": schema.StringAttribute{
				MarkdownDescription: "Address to send alert emails to, for integrations that receive email " +
					"(the `email` type). Null for every other type.",
				Computed:      true,
				Sensitive:     true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

// dataSourceSchema is the spike_integration data source schema. Its attributes
// match resourceSchema so that both fill integrationModel.
func dataSourceSchema() datasourceschema.Schema {
	return datasourceschema.Schema{
		MarkdownDescription: "Looks up an active Spike integration by exactly one of `id` or `name` (within a " +
			"team). Use it to hand an existing integration's `webhook_url` to a monitoring tool, or to refer to " +
			"it from alert routing rules. Archived integrations are never returned.",
		Attributes: map[string]datasourceschema.Attribute{
			"id": datasourceschema.StringAttribute{
				MarkdownDescription: "Integration id (24 hexadecimal characters). This is not the token.",
				Optional:            true,
				Computed:            true,
				Validators:          []validator.String{validators.ObjectID()},
			},
			"name": datasourceschema.StringAttribute{
				MarkdownDescription: "Integration name, matched exactly (case-sensitive). Looks in `team_id`, " +
					"which defaults to the provider's team. Spike allows duplicate names, so the lookup fails if " +
					"more than one integration in the team has this name.",
				Optional: true,
				Computed: true,
			},
			"team_id": datasourceschema.StringAttribute{
				MarkdownDescription: "Team to look for `name` in. Defaults to the provider's `team_id`. Cannot be " +
					"combined with `id`. Found by name, the integration reports this team even when Spike also " +
					"lists it under others; found by `id`, it reports the first team Spike lists.",
				Optional:   true,
				Computed:   true,
				Validators: []validator.String{validators.ObjectID()},
			},
			"slug": datasourceschema.StringAttribute{
				MarkdownDescription: "Integration type, as listed by the `spike_integration_types` data source.",
				Computed:            true,
			},
			"type_name": datasourceschema.StringAttribute{
				MarkdownDescription: "Display name of the integration type, e.g. `Datadog`.",
				Computed:            true,
			},
			"description": datasourceschema.StringAttribute{
				MarkdownDescription: "What the integration is for, or null when it has no description.",
				Computed:            true,
			},
			"service_id": datasourceschema.StringAttribute{
				MarkdownDescription: "Id of the service the integration's incidents belong to.",
				Computed:            true,
			},
			"escalation_policy_id": datasourceschema.StringAttribute{
				MarkdownDescription: "Id of the escalation policy that pages for the integration.",
				Computed:            true,
			},
			"ack_timeout_minutes": datasourceschema.Int64Attribute{
				MarkdownDescription: "Acknowledgement timeout in minutes, or null for none.",
				Computed:            true,
			},
			"repeat_escalation": datasourceschema.BoolAttribute{
				MarkdownDescription: "Whether the escalation policy starts again when it runs out of steps.",
				Computed:            true,
			},
			"disable_incident_suppression": datasourceschema.BoolAttribute{
				MarkdownDescription: "Whether repeated alerts create new incidents.",
				Computed:            true,
			},
			"auto_resolve": datasourceschema.SingleNestedAttribute{
				MarkdownDescription: "Auto-resolve setting, or null when incidents stay open.",
				Computed:            true,
				Attributes: map[string]datasourceschema.Attribute{
					"after": datasourceschema.Int64Attribute{Computed: true, MarkdownDescription: "How many `unit`s after an incident is created it is resolved."},
					"unit":  datasourceschema.StringAttribute{Computed: true, MarkdownDescription: "`minutes`, `hours` or `days`."},
				},
			},
			"enabled": datasourceschema.BoolAttribute{
				MarkdownDescription: "Whether events create incidents.",
				Computed:            true,
			},
			"token": datasourceschema.StringAttribute{
				MarkdownDescription: "Secret token that identifies the integration to Spike's event ingestion.",
				Computed:            true,
				Sensitive:           true,
			},
			"webhook_url": datasourceschema.StringAttribute{
				MarkdownDescription: "URL that the monitoring tool sends events to. It embeds the token.",
				Computed:            true,
				Sensitive:           true,
			},
			"email_address": datasourceschema.StringAttribute{
				MarkdownDescription: "Address to send alert emails to, for the `email` type; null for every other " +
					"type. It embeds the token.",
				Computed:  true,
				Sensitive: true,
			},
		},
	}
}

// integrationTypesModel is the spike_integration_types data source's state.
type integrationTypesModel struct {
	Types []integrationTypeModel `tfsdk:"types"`
}

// integrationTypeModel is one element of spike_integration_types.types.
type integrationTypeModel struct {
	Slug        types.String `tfsdk:"slug"`
	Name        types.String `tfsdk:"name"`
	Description types.String `tfsdk:"description"`
	DocsURL     types.String `tfsdk:"docs_url"`
}

// typesDataSourceSchema is the spike_integration_types schema.
func typesDataSourceSchema() datasourceschema.Schema {
	return datasourceschema.Schema{
		MarkdownDescription: "Lists the integration types this Spike deployment supports. Use an element's " +
			"`slug` as `spike_integration.slug`. The list grows as Spike adds integrations.",
		Attributes: map[string]datasourceschema.Attribute{
			"types": datasourceschema.ListNestedAttribute{
				MarkdownDescription: "Integration types, sorted by slug.",
				Computed:            true,
				NestedObject: datasourceschema.NestedAttributeObject{
					Attributes: map[string]datasourceschema.Attribute{
						"slug": datasourceschema.StringAttribute{
							MarkdownDescription: "Value to use as `spike_integration.slug`.",
							Computed:            true,
						},
						"name": datasourceschema.StringAttribute{
							MarkdownDescription: "Display name, e.g. `Datadog`.",
							Computed:            true,
						},
						"description": datasourceschema.StringAttribute{
							MarkdownDescription: "Short description, when Spike has one.",
							Computed:            true,
						},
						"docs_url": datasourceschema.StringAttribute{
							MarkdownDescription: "URL of the type's setup guide in the Spike documentation.",
							Computed:            true,
						},
					},
				},
			},
		},
	}
}
