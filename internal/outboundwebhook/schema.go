package outboundwebhook

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	datasourceschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// The HTTP methods and body encodings Spike can deliver with. The dashboard
// offers exactly these, and its form defaults are the resource's defaults.
const (
	methodGet  = "GET"
	methodPost = "POST"

	contentTypeJSON       = "json"
	contentTypeURLEncoded = "url-encoded"

	defaultMethod      = methodGet
	defaultContentType = contentTypeJSON
)

// webhookModel is the state of spike_outbound_webhook, and the result of the
// spike_outbound_webhook data source, which exposes the same attributes.
type webhookModel struct {
	ID          types.String `tfsdk:"id"`
	TeamID      types.String `tfsdk:"team_id"`
	Name        types.String `tfsdk:"name"`
	Description types.String `tfsdk:"description"`
	URL         types.String `tfsdk:"url"`
	Method      types.String `tfsdk:"method"`
	ContentType types.String `tfsdk:"content_type"`
	Headers     types.Map    `tfsdk:"headers"`
	CreatedAt   types.String `tfsdk:"created_at"`
}

// Attribute descriptions shared by the resource and the data source.
const (
	descriptionOfURL = "URL Spike calls. Marked sensitive because webhook URLs often carry a token in the path " +
		"(Slack, Teams and Zapier style hooks), so plans show it as `(sensitive value)`; it is still stored " +
		"in plain text in Terraform state."
	descriptionOfMethod = "HTTP method Spike calls the URL with: `GET` or `POST`. Only `POST` carries the " +
		"incident as the request body; a `GET` delivery has no body."
	descriptionOfContentType = "How a `POST` body is encoded: `json` (sent as `application/json`) or " +
		"`url-encoded` (sent as `application/x-www-form-urlencoded`). Spike cannot change this on an existing " +
		"webhook, so changing it creates a new webhook and archives the old one."
	descriptionOfHeaders = "Extra HTTP headers sent with every incident delivery, for example an " +
		"`Authorization` token for the receiving endpoint. Spike returns header values in plain text, so they are " +
		"stored in Terraform state; protect your state accordingly. `Content-Type` cannot be set here because " +
		"Spike always derives it from `content_type`. On-call shift notifications sent to this webhook do not " +
		"include these headers."
)

func resourceSchema() schema.Schema {
	return schema.Schema{
		MarkdownDescription: "An outbound webhook: an HTTP endpoint Spike calls with incident details. A webhook " +
			"fires only when something triggers it, such as an alert rule or playbook action, a responder in " +
			"Slack, Teams or the dashboard, or an on-call schedule's shift notifications.\n\n" +
			"Destroying this resource **archives** the webhook; the Spike API cannot undo an archive. " +
			"**Archived webhooks still fire from alert rules and playbooks that reference them**, so remove " +
			"those references first. Referencing `spike_outbound_webhook.<name>.id` from other Terraform " +
			"resources makes Terraform do that in the right order.\n\n" +
			"Changing `team_id` or `content_type` replaces the webhook: Spike cannot change either in place.\n\n" +
			"Spike emails every organisation admin (unless they opted out) whenever a webhook is created or " +
			"archived, so a replacement sends two emails.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Webhook id (24 hexadecimal characters).",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"team_id": schema.StringAttribute{
				MarkdownDescription: "Id of the team the webhook belongs to (24 hexadecimal characters, not the " +
					"team's short uid). Defaults to the provider's `team_id`; a webhook keeps its team if the " +
					"provider default changes later. Spike only shows a webhook through its team, and cannot move " +
					"one to another team, so changing this creates a new webhook and archives the old one. If the " +
					"team is deleted while the webhook is shared with another team, the webhook is tracked through " +
					"that team from then on.",
				Optional:   true,
				Computed:   true,
				Validators: []validator.String{validators.ObjectID()},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					stringplanmodifier.RequiresReplace(),
				},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Name shown in the dashboard and in alert rule, playbook and Slack pickers. It " +
					"must not start or end with whitespace. Spike does not require names to be unique.",
				Required:   true,
				Validators: []validator.String{validators.Trimmed()},
			},
			"description": schema.StringAttribute{
				MarkdownDescription: "What the webhook is for. Omit it for no description; an empty string is " +
					"rejected.",
				Optional:   true,
				Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"url": schema.StringAttribute{
				MarkdownDescription: "Absolute `http://` or `https://` " + descriptionOfURL,
				Required:            true,
				Sensitive:           true,
				Validators:          []validator.String{absoluteHTTPURL()},
			},
			"method": schema.StringAttribute{
				MarkdownDescription: descriptionOfMethod + " Defaults to `" + defaultMethod + "`, as in the dashboard.",
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString(defaultMethod),
				Validators:          []validator.String{stringvalidator.OneOf(methodGet, methodPost)},
			},
			"content_type": schema.StringAttribute{
				MarkdownDescription: descriptionOfContentType + " Defaults to `" + defaultContentType + "`.",
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString(defaultContentType),
				Validators:          []validator.String{stringvalidator.OneOf(contentTypeJSON, contentTypeURLEncoded)},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"headers": schema.MapAttribute{
				MarkdownDescription: descriptionOfHeaders + " Omit it for no extra headers; an empty map is rejected.",
				ElementType:         types.StringType,
				Optional:            true,
				Sensitive:           true,
				Validators: []validator.Map{
					mapvalidator.SizeAtLeast(1),
					mapvalidator.KeysAre(headerName(), notContentType()),
					mapvalidator.ValueStringsAre(headerValue()),
					noNullHeaderValues(),
					distinctHeaderNames(),
				},
			},
			"created_at": schema.StringAttribute{
				MarkdownDescription: "When the webhook was created, as an RFC 3339 timestamp.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

func dataSourceSchema() datasourceschema.Schema {
	return datasourceschema.Schema{
		MarkdownDescription: "Looks up an active outbound webhook by exactly one of `id` or `name`, within a " +
			"team. Use its `id` in alert routing rule and playbook actions. Archived webhooks are never returned.",
		Attributes: map[string]datasourceschema.Attribute{
			"id": datasourceschema.StringAttribute{
				MarkdownDescription: "Webhook id (24 hexadecimal characters).",
				Optional:            true,
				Computed:            true,
				Validators:          []validator.String{validators.ObjectID()},
			},
			"name": datasourceschema.StringAttribute{
				MarkdownDescription: "Webhook name, matched exactly (case-sensitive). Spike allows duplicate " +
					"names, so the lookup fails if more than one webhook in the team has this name.",
				Optional: true,
				Computed: true,
			},
			"team_id": datasourceschema.StringAttribute{
				MarkdownDescription: "Team to look in, for both `id` and `name` (24 hexadecimal characters, not the " +
					"team's short uid). Spike only finds a webhook through a team it belongs to. Defaults to the " +
					"provider's `team_id`.",
				Optional:   true,
				Computed:   true,
				Validators: []validator.String{validators.ObjectID()},
			},
			"description": datasourceschema.StringAttribute{
				MarkdownDescription: "What the webhook is for, or null when it has no description.",
				Computed:            true,
			},
			"url": datasourceschema.StringAttribute{
				MarkdownDescription: descriptionOfURL,
				Computed:            true,
				Sensitive:           true,
			},
			"method": datasourceschema.StringAttribute{
				MarkdownDescription: descriptionOfMethod,
				Computed:            true,
			},
			"content_type": datasourceschema.StringAttribute{
				MarkdownDescription: descriptionOfContentType,
				Computed:            true,
			},
			"headers": datasourceschema.MapAttribute{
				MarkdownDescription: descriptionOfHeaders,
				ElementType:         types.StringType,
				Computed:            true,
				Sensitive:           true,
			},
			"created_at": datasourceschema.StringAttribute{
				MarkdownDescription: "When the webhook was created, as an RFC 3339 timestamp.",
				Computed:            true,
			},
		},
	}
}

// absoluteHTTPURL validates the webhook URL. Spike stores whatever it is given,
// and a bad URL only fails when an incident is being delivered, so the provider
// validates it up front the way the dashboard does.
func absoluteHTTPURL() validator.String { return absoluteHTTPURLValidator{} }

type absoluteHTTPURLValidator struct{}

func (absoluteHTTPURLValidator) Description(context.Context) string {
	return `must be an absolute http:// or https:// URL, e.g. "https://hooks.example.com/spike"`
}

func (v absoluteHTTPURLValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v absoluteHTTPURLValidator) ValidateString(ctx context.Context, request validator.StringRequest, response *validator.StringResponse) {
	if request.ConfigValue.IsNull() || request.ConfigValue.IsUnknown() {
		return
	}
	value := request.ConfigValue.ValueString()

	problem := ""
	parsed, err := url.Parse(value)
	switch {
	case strings.IndexFunc(value, unicode.IsSpace) >= 0:
		problem = "it contains whitespace"
	case err != nil:
		problem = "it cannot be parsed"
	case parsed.Scheme != "http" && parsed.Scheme != "https":
		problem = "it does not start with http:// or https://"
	case parsed.Host == "":
		problem = "it has no host"
	}
	if problem == "" {
		return
	}

	// The URL is not repeated here: webhook URLs often carry a token, and
	// Terraform already shows the configuration line.
	response.Diagnostics.AddAttributeError(request.Path, "Invalid webhook URL",
		fmt.Sprintf("The URL is not usable because %s. It %s.", problem, v.Description(ctx)))
}

// headerNamePattern is an HTTP field name (an RFC 9110 token). A header name
// that is anything else cannot be sent, so such a webhook would fail on every
// delivery.
var headerNamePattern = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

func headerName() validator.String {
	return stringvalidator.RegexMatches(headerNamePattern,
		"must be a valid HTTP header name: letters, digits and !#$%&'*+-.^_`|~, with no spaces")
}

// headerValuePattern is what an HTTP header value may contain: tab, printable
// ASCII and Latin-1. A line break or a character outside Latin-1 would make
// every delivery fail.
var headerValuePattern = regexp.MustCompile(`^[\t\x{20}-\x{7e}\x{80}-\x{ff}]*$`)

// headerValue validates one header value without ever repeating it: header
// values are usually credentials, and the stock validators print the rejected
// value into plan output and CI logs.
func headerValue() validator.String { return headerValueValidator{} }

type headerValueValidator struct{}

func (headerValueValidator) Description(context.Context) string {
	return "must be a valid HTTP header value: no line breaks or control characters, and only Latin-1 characters"
}

func (v headerValueValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v headerValueValidator) ValidateString(ctx context.Context, request validator.StringRequest, response *validator.StringResponse) {
	if request.ConfigValue.IsNull() || request.ConfigValue.IsUnknown() {
		return
	}
	if headerValuePattern.MatchString(request.ConfigValue.ValueString()) {
		return
	}
	response.Diagnostics.AddAttributeError(request.Path, "Invalid header value",
		"This header value "+v.Description(ctx)+", so Spike could never deliver the webhook. A trailing "+
			"newline read from a file is the usual cause: wrap it in trimspace(). The value is not shown "+
			"because headers are sensitive.")
}

// notContentType rejects a Content-Type header. Spike sets Content-Type from
// the webhook's content_type on every delivery, so a value configured here
// would be stored but never sent.
func notContentType() validator.String { return notContentTypeValidator{} }

type notContentTypeValidator struct{}

func (notContentTypeValidator) Description(context.Context) string {
	return "must not be Content-Type, which Spike sets from content_type"
}

func (v notContentTypeValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (notContentTypeValidator) ValidateString(_ context.Context, request validator.StringRequest, response *validator.StringResponse) {
	if request.ConfigValue.IsNull() || request.ConfigValue.IsUnknown() {
		return
	}
	if !strings.EqualFold(request.ConfigValue.ValueString(), "Content-Type") {
		return
	}
	response.Diagnostics.AddAttributeError(request.Path, "Content-Type cannot be set as a header",
		"Spike replaces the Content-Type header on every delivery with the one content_type implies, so a "+
			"value here would never be sent. Set content_type to \"json\" or \"url-encoded\" instead.")
}

// noNullHeaderValues rejects a header whose value is null, which usually comes
// from a variable that defaults to null. The value validators skip nulls, so
// without this the header would be sent to Spike as "" and read back as "".
// Terraform would report an inconsistent result after apply, taint the
// webhook, and replace it on every later apply.
func noNullHeaderValues() validator.Map { return noNullHeaderValuesValidator{} }

type noNullHeaderValuesValidator struct{}

func (noNullHeaderValuesValidator) Description(context.Context) string {
	return "every header must have a value: leave a header out rather than setting it to null"
}

func (v noNullHeaderValuesValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (noNullHeaderValuesValidator) ValidateMap(_ context.Context, request validator.MapRequest, response *validator.MapResponse) {
	if request.ConfigValue.IsNull() || request.ConfigValue.IsUnknown() {
		return
	}
	headers := request.ConfigValue.Elements()
	for _, name := range sortedHeaderNames(request.ConfigValue) {
		if !headers[name].IsNull() {
			continue
		}
		response.Diagnostics.AddAttributeError(request.Path.AtMapKey(name), "Header without a value",
			fmt.Sprintf("Header %q is null, and every header needs a value. To send a header only sometimes, "+
				"leave it out of the map, for example with a for expression that drops nulls: "+
				"{ for name, value in { ... } : name => value if value != null }.", name))
	}
}

// distinctHeaderNames rejects two header names that differ only in case, such
// as X-Token and x-token. Spike stores both, but HTTP header names are
// case-insensitive, so only one of them is ever sent.
func distinctHeaderNames() validator.Map { return distinctHeaderNamesValidator{} }

type distinctHeaderNamesValidator struct{}

func (distinctHeaderNamesValidator) Description(context.Context) string {
	return "header names must differ by more than letter case"
}

func (v distinctHeaderNamesValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (distinctHeaderNamesValidator) ValidateMap(_ context.Context, request validator.MapRequest, response *validator.MapResponse) {
	if request.ConfigValue.IsNull() || request.ConfigValue.IsUnknown() {
		return
	}
	firstSpellingOf := map[string]string{}
	for _, name := range sortedHeaderNames(request.ConfigValue) {
		caseless := strings.ToLower(name)
		earlierName, seen := firstSpellingOf[caseless]
		if !seen {
			firstSpellingOf[caseless] = name
			continue
		}
		// Only names are quoted: they are not secret, the values may be.
		response.Diagnostics.AddAttributeError(request.Path, "Duplicate header name",
			fmt.Sprintf("Headers %q and %q differ only in letter case. HTTP header names are case-insensitive, "+
				"so Spike would send only one of them. Keep one.", earlierName, name))
	}
}

// sortedHeaderNames returns the map's keys in a stable order, so diagnostics
// come out the same on every run.
func sortedHeaderNames(headers types.Map) []string {
	names := make([]string, 0, len(headers.Elements()))
	for name := range headers.Elements() {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
