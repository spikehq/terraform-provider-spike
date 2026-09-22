package outboundwebhook

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func validateString(check validator.String, value string) string {
	response := &validator.StringResponse{}
	check.ValidateString(context.Background(), validator.StringRequest{
		Path:        path.Root("attribute"),
		ConfigValue: types.StringValue(value),
	}, response)

	var messages []string
	for _, diagnostic := range response.Diagnostics {
		messages = append(messages, diagnostic.Summary()+": "+diagnostic.Detail())
	}
	return strings.Join(messages, "\n")
}

func TestSecretBearingValuesAreNeverEchoedInErrors(t *testing.T) {
	tests := []struct {
		name   string
		check  validator.String
		secret string
	}{
		{name: "header value with a trailing newline", check: headerValue(), secret: "Bearer tok3n-from-a-file\n"},
		{name: "header value outside Latin-1", check: headerValue(), secret: "Bearer tok3n€"},
		{name: "URL carrying a token", check: absoluteHTTPURL(), secret: "hooks.example.com/services/tok3n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			message := validateString(test.check, test.secret)
			if message == "" {
				t.Fatal("the value was accepted")
			}
			if strings.Contains(message, "tok3n") {
				t.Errorf("the error repeats the secret:\n%s", message)
			}
		})
	}
}

func TestAbsoluteHTTPURL(t *testing.T) {
	accepted := []string{
		"https://hooks.example.com/spike",
		"http://10.0.0.5:8080/hook?source=spike",
		"HTTPS://hooks.example.com/spike",
	}
	for _, url := range accepted {
		if message := validateString(absoluteHTTPURL(), url); message != "" {
			t.Errorf("%q was rejected: %s", url, message)
		}
	}

	rejected := map[string]string{
		"ftp://files.example.com":           "does not start with http:// or https://",
		"hooks.example.com/spike":           "does not start with http:// or https://",
		"https:///spike":                    "has no host",
		" https://hooks.example.com":        "contains whitespace",
		"https://hooks.example.com/a b":     "contains whitespace",
		"https://hooks.example.com/spike\n": "contains whitespace",
	}
	for url, wantProblem := range rejected {
		if message := validateString(absoluteHTTPURL(), url); !strings.Contains(message, wantProblem) {
			t.Errorf("%q: got %q, want a message containing %q", url, message, wantProblem)
		}
	}
}

func TestHeaderValueAcceptsWhatHTTPCanCarry(t *testing.T) {
	for _, value := range []string{"", "Bearer abc.def", "tab\tseparated", "café"} {
		if message := validateString(headerValue(), value); message != "" {
			t.Errorf("%q was rejected: %s", value, message)
		}
	}
}

func TestNotContentTypeIgnoresCase(t *testing.T) {
	for _, name := range []string{"Content-Type", "content-type", "CONTENT-TYPE"} {
		if message := validateString(notContentType(), name); !strings.Contains(message, "Set content_type") {
			t.Errorf("%q was accepted", name)
		}
	}
	if message := validateString(notContentType(), "Content-Length"); message != "" {
		t.Errorf("Content-Length was rejected: %s", message)
	}
}

func validateHeaders(check validator.Map, headers map[string]attr.Value) string {
	response := &validator.MapResponse{}
	check.ValidateMap(context.Background(), validator.MapRequest{
		Path:        path.Root("headers"),
		ConfigValue: types.MapValueMust(types.StringType, headers),
	}, response)

	var messages []string
	for _, diagnostic := range response.Diagnostics {
		messages = append(messages, diagnostic.Summary()+": "+diagnostic.Detail())
	}
	return strings.Join(messages, "\n")
}

func TestDistinctHeaderNames(t *testing.T) {
	distinct := map[string]attr.Value{
		"Authorization": types.StringValue("Bearer s3cret"),
		"X-Source":      types.StringValue("spike"),
	}
	if message := validateHeaders(distinctHeaderNames(), distinct); message != "" {
		t.Errorf("distinct names were rejected: %s", message)
	}

	sameNameTwice := map[string]attr.Value{
		"X-Token": types.StringValue("first s3cret"),
		"x-token": types.StringValue("second s3cret"),
		"X-TOKEN": types.StringValue("third s3cret"),
	}
	message := validateHeaders(distinctHeaderNames(), sameNameTwice)
	for _, want := range []string{`Headers "X-TOKEN" and "X-Token" differ only in letter case`, `Headers "X-TOKEN" and "x-token"`} {
		if !strings.Contains(message, want) {
			t.Errorf("got %q, want a message containing %q", message, want)
		}
	}
	if strings.Contains(message, "s3cret") {
		t.Errorf("the error repeats a header value:\n%s", message)
	}
}

func TestNoNullHeaderValues(t *testing.T) {
	complete := map[string]attr.Value{"Authorization": types.StringValue("Bearer s3cret")}
	if message := validateHeaders(noNullHeaderValues(), complete); message != "" {
		t.Errorf("a complete map was rejected: %s", message)
	}

	// A value only known at apply time is checked when Terraform validates the
	// final configuration, not now.
	pending := map[string]attr.Value{"Authorization": types.StringUnknown()}
	if message := validateHeaders(noNullHeaderValues(), pending); message != "" {
		t.Errorf("an unknown value was rejected: %s", message)
	}

	withNull := map[string]attr.Value{
		"Authorization": types.StringValue("Bearer s3cret"),
		"X-Optional":    types.StringNull(),
	}
	if message := validateHeaders(noNullHeaderValues(), withNull); !strings.Contains(message, `Header "X-Optional" is null`) {
		t.Errorf("got %q, want the null header named", message)
	}
}

// The data source only looks webhooks up, so its team_id must not borrow the
// resource's warning that changing the team replaces the webhook.
func TestDataSourceTeamIDDescribesALookup(t *testing.T) {
	description := dataSourceSchema().Attributes["team_id"].GetMarkdownDescription()
	for _, resourceOnly := range []string{"creates a new webhook", "archives"} {
		if strings.Contains(description, resourceOnly) {
			t.Errorf("the data source's team_id description says %q: %s", resourceOnly, description)
		}
	}
}
