// Package provider is the Terraform provider for Spike: its configuration
// schema and the Configure step that builds the API client and directory.
//
// The resources and data sources it serves are injected as a Catalog, so each
// resource package can be tested with a provider that serves only itself.
package provider

import (
	"context"
	"fmt"
	"os"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/client"
	"github.com/spikehq/terraform-provider-spike/internal/directory"
	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

const (
	defaultBaseURL  = "https://api.spike.sh"
	defaultHooksURL = "https://hooks.spike.sh"

	envAPIKey   = "SPIKE_API_KEY"
	envTeamID   = "SPIKE_TEAM_ID"
	envBaseURL  = "SPIKE_API_URL"
	envHooksURL = "SPIKE_HOOKS_URL"
)

// Catalog lists what the provider serves.
type Catalog struct {
	Resources   []func() resource.Resource
	DataSources []func() datasource.DataSource
}

// New returns a constructor for the provider, as providerserver expects.
func New(version string, catalog Catalog) func() provider.Provider {
	return func() provider.Provider {
		return &spikeProvider{version: version, catalog: catalog}
	}
}

type spikeProvider struct {
	version string
	catalog Catalog
}

type providerModel struct {
	APIKey   types.String `tfsdk:"api_key"`
	TeamID   types.String `tfsdk:"team_id"`
	BaseURL  types.String `tfsdk:"base_url"`
	HooksURL types.String `tfsdk:"hooks_url"`
}

var _ provider.Provider = &spikeProvider{}

func (p *spikeProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "spike"
	resp.Version = p.version
}

func (p *spikeProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manage [Spike](https://spike.sh) incident-management configuration as code: " +
			"escalation policies, services, integrations, alert routing rules and outbound webhooks. Teams, " +
			"users, on-call schedules and integration types can be looked up with data sources.\n\n" +
			"The provider authenticates with an organisation API key. Every resource belongs to one team; " +
			"resources that do not set `team_id` use the provider's `team_id`.\n\n" +
			"Spike never hard-deletes configuration: destroying a resource **archives** it, and the Spike API " +
			"cannot undo an archive. Creating and archiving most resources also makes Spike email the " +
			"people concerned, as each resource's page describes.",
		Attributes: map[string]schema.Attribute{
			"api_key": schema.StringAttribute{
				MarkdownDescription: "Organisation API key, created in Spike under Settings → API. Required: set " +
					"it here or, preferably, with the `" + envAPIKey + "` environment variable.",
				Optional:  true,
				Sensitive: true,
			},
			"team_id": schema.StringAttribute{
				MarkdownDescription: "Id of the team that resources belong to when they do not set their own " +
					"`team_id`: the team's 24-character hexadecimal id, not its short uid (use the `spike_team` " +
					"data source to find it). Can also be set with `" + envTeamID + "`. When omitted, the " +
					"organisation's only team is used, or else its default team; if it has several teams and none " +
					"is the default, every resource must set `team_id`. Changing this later never moves or replaces " +
					"existing resources: they keep the team they were created in.",
				Optional:   true,
				Validators: []validator.String{validators.ObjectID()},
			},
			"base_url": schema.StringAttribute{
				MarkdownDescription: "Spike API URL. Defaults to `" + defaultBaseURL + "`. " +
					"Can also be set with `" + envBaseURL + "`. Change it only to reach a different Spike environment. " +
					"Must be an absolute `http` or `https` URL without a query string, fragment or credentials.",
				Optional: true,
			},
			"hooks_url": schema.StringAttribute{
				MarkdownDescription: "Spike event-ingestion URL, used to build each integration's `webhook_url` as " +
					"`<hooks_url>/<token>/push-events`. Defaults to `" + defaultHooksURL + "`. Can also be set with `" +
					envHooksURL + "`. Change it only together with `base_url`. Must be an absolute `http` or `https` " +
					"URL without a query string, fragment or credentials.",
				Optional: true,
			},
		},
	}
}

func (p *spikeProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var config providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	for attribute, value := range map[string]types.String{
		"api_key": config.APIKey, "team_id": config.TeamID, "base_url": config.BaseURL, "hooks_url": config.HooksURL,
	} {
		if value.IsUnknown() {
			providerdata.UnknownAttributeError(&resp.Diagnostics, path.Root(attribute), attribute)
		}
	}
	if resp.Diagnostics.HasError() {
		return
	}

	apiKey := firstNonEmpty(config.APIKey.ValueString(), os.Getenv(envAPIKey))
	if apiKey == "" {
		resp.Diagnostics.AddAttributeError(path.Root("api_key"), "Missing Spike API key",
			"Set api_key in the provider block or the "+envAPIKey+" environment variable. "+
				"Create a key in Spike → Settings → API.")
		return
	}

	baseURL, err := validators.ServiceURL(firstNonEmpty(config.BaseURL.ValueString(), os.Getenv(envBaseURL), defaultBaseURL))
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("base_url"), "Invalid base_url",
			"The Spike API URL (base_url or "+envBaseURL+"): "+err.Error()+".")
	}
	hooksURL, err := validators.ServiceURL(firstNonEmpty(config.HooksURL.ValueString(), os.Getenv(envHooksURL), defaultHooksURL))
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("hooks_url"), "Invalid hooks_url",
			"The Spike event-ingestion URL (hooks_url or "+envHooksURL+"): "+err.Error()+".")
	}
	if resp.Diagnostics.HasError() {
		return
	}

	api, err := client.New(client.Config{
		BaseURL:   baseURL,
		APIKey:    apiKey,
		UserAgent: fmt.Sprintf("terraform-provider-spike/%s (Terraform %s)", p.version, req.TerraformVersion),
	})
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("base_url"), "Invalid Spike API configuration", err.Error())
		return
	}

	organisation, err := directory.Load(ctx, api)
	if err != nil {
		providerdata.ReportError(&resp.Diagnostics, "Could not connect to Spike", err)
		return
	}
	if status := organisation.Organization().Status; status != "" && status != "active" {
		resp.Diagnostics.AddWarning("Spike organisation is not active",
			fmt.Sprintf("The %q organisation has status %q. Changes may be refused.",
				organisation.Organization().Name, status))
	}

	defaultTeamID := firstNonEmpty(config.TeamID.ValueString(), os.Getenv(envTeamID))
	if defaultTeamID != "" {
		if !validators.IsObjectID(defaultTeamID) {
			resp.Diagnostics.AddAttributeError(path.Root("team_id"), "Invalid team_id",
				fmt.Sprintf("%q is not a team id. Use the 24-character id, not the short uid. Teams: %s",
					defaultTeamID, organisation.DescribeTeams()))
			return
		}
		if err := organisation.RequireTeam(defaultTeamID); err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("team_id"), "Unknown team", err.Error())
			return
		}
	} else if team, found := organisation.DefaultTeam(); found {
		defaultTeamID = team.ID
	}

	data := &providerdata.Data{
		Client:        api,
		Directory:     organisation,
		DefaultTeamID: defaultTeamID,
		HooksURL:      hooksURL,
	}
	resp.ResourceData = data
	resp.DataSourceData = data
}

func (p *spikeProvider) Resources(_ context.Context) []func() resource.Resource {
	return p.catalog.Resources
}

func (p *spikeProvider) DataSources(_ context.Context) []func() datasource.DataSource {
	return p.catalog.DataSources
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
