package service

import (
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	datasourceschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	resourceschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// serviceModel is the Terraform view of a service. The resource and the data
// source share it, so a single flatten function serves both.
type serviceModel struct {
	ID          types.String `tfsdk:"id"`
	CounterID   types.Int64  `tfsdk:"counter_id"`
	TeamID      types.String `tfsdk:"team_id"`
	Name        types.String `tfsdk:"name"`
	Description types.String `tfsdk:"description"`
	CreatedAt   types.String `tfsdk:"created_at"`
}

// Attribute descriptions shared by the resource and the data source.
const (
	idDescription = "Service id (24 hexadecimal characters). Integrations and alert routing rules refer to " +
		"the service by this id."
	counterIDDescription = "The service's number within its team, as seen in dashboard URLs " +
		"(`/<team uid>/services/<counter_id>`)."
	createdAtDescription = "When the service was created, as an RFC 3339 timestamp."
)

func resourceSchema() resourceschema.Schema {
	return resourceschema.Schema{
		MarkdownDescription: "A Spike service: a part of your system that incidents are attributed to, such as " +
			"`Checkout API`. A service has no routing of its own. Each integration names a service and an " +
			"escalation policy, so routing is configured on the integration.\n\n" +
			"Destroying a service **archives** it; the Spike API cannot undo an archive. " +
			"Integrations that still point at an archived service reject every event they receive, so " +
			"re-point or remove them first. Terraform orders this for you when they reference " +
			"`spike_service.<name>.id`; alert routing rules managed outside Terraform keep the archived id. " +
			"Changing `team_id` replaces the service; add `lifecycle { create_before_destroy = true }` so the " +
			"replacement exists before the old service is archived.\n\n" +
			"Spike emails the team's members whenever a service is created or archived, so a large apply or " +
			"destroy sends one email per service.",
		Attributes: map[string]resourceschema.Attribute{
			"id": resourceschema.StringAttribute{
				MarkdownDescription: idDescription,
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"counter_id": resourceschema.Int64Attribute{
				MarkdownDescription: counterIDDescription,
				Computed:            true,
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
			"team_id": resourceschema.StringAttribute{
				MarkdownDescription: "Id of the team that owns the service (24 hexadecimal characters, not the " +
					"team's short uid). Defaults to the provider's `team_id`. Changing it replaces the service: a " +
					"new service is created in the new team and the old one is archived. When it is not set and " +
					"the service is moved to another of your organisation's teams outside Terraform, Terraform " +
					"follows the service to its new team.",
				Optional:   true,
				Computed:   true,
				Validators: []validator.String{validators.ObjectID()},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					stringplanmodifier.RequiresReplace(),
				},
			},
			"name": resourceschema.StringAttribute{
				MarkdownDescription: "Service name, shown on incidents and in notifications. It must not start or " +
					"end with whitespace. Spike does not require names to be unique.",
				Required:   true,
				Validators: []validator.String{validators.Trimmed()},
			},
			"description": resourceschema.StringAttribute{
				MarkdownDescription: "What the service is. Omit it for no description; an empty string is " +
					"rejected.",
				Optional:   true,
				Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"created_at": resourceschema.StringAttribute{
				MarkdownDescription: createdAtDescription,
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

func dataSourceSchema() datasourceschema.Schema {
	return datasourceschema.Schema{
		MarkdownDescription: "Looks up an existing Spike service that has not been archived, by exactly one of " +
			"`id`, `name` or `counter_id`. `name` and `counter_id` are looked up within `team_id`, which defaults " +
			"to the provider's team.",
		Attributes: map[string]datasourceschema.Attribute{
			"id": datasourceschema.StringAttribute{
				MarkdownDescription: idDescription + " Looked up across all of the organisation's teams.",
				Optional:            true,
				Computed:            true,
				Validators:          []validator.String{validators.ObjectID()},
			},
			"name": datasourceschema.StringAttribute{
				MarkdownDescription: "Service name, matched exactly (case-sensitive). It is an error if no " +
					"service or more than one service in the team has this name.",
				Optional:   true,
				Computed:   true,
				Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"counter_id": datasourceschema.Int64Attribute{
				MarkdownDescription: counterIDDescription + " Spike does not keep these numbers unique, so it is an " +
					"error if more than one service in the team that is not archived has this number; look the " +
					"service up by `id` instead.",
				Optional:   true,
				Computed:   true,
				Validators: []validator.Int64{int64validator.AtLeast(1)},
			},
			"team_id": datasourceschema.StringAttribute{
				MarkdownDescription: "Team to look `name` or `counter_id` up in. Defaults to the provider's " +
					"`team_id`. Cannot be combined with `id`. After a lookup by `id` it holds the service's team: " +
					"the provider's `team_id` if the service is in it, else the first of your organisation's teams " +
					"it is in, or null when it is in none of them.",
				Optional:   true,
				Computed:   true,
				Validators: []validator.String{validators.ObjectID()},
			},
			"description": datasourceschema.StringAttribute{
				MarkdownDescription: "What the service is, or null when it has no description.",
				Computed:            true,
			},
			"created_at": datasourceschema.StringAttribute{
				MarkdownDescription: createdAtDescription,
				Computed:            true,
			},
		},
	}
}
