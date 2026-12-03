// Package validators holds the attribute validators shared by every resource.
package validators

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	// Embed the IANA time zone database so TimeZone gives the same answer on
	// every machine, including ones without a system zoneinfo directory.
	_ "time/tzdata"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

// objectIDPattern matches a Mongo ObjectId in the canonical lowercase form the
// API returns. Uppercase input is rejected rather than accepted: Spike stores
// some id fields verbatim and lowercases others, so accepting both would make
// Terraform report a spurious change after apply.
var objectIDPattern = regexp.MustCompile(`^[0-9a-f]{24}$`)

// ObjectIDPattern exposes the id pattern for import-id parsing.
func ObjectIDPattern() *regexp.Regexp { return objectIDPattern }

// IsObjectID reports whether value is a lowercase 24-hex Mongo ObjectId.
func IsObjectID(value string) bool { return objectIDPattern.MatchString(value) }

// ObjectID validates a Spike record id (a lowercase 24-character hex string).
// A malformed id would otherwise reach the API and come back as a confusing
// server error rather than a clear "not found".
func ObjectID() validator.String {
	return stringvalidator.RegexMatches(objectIDPattern,
		"must be a Spike id: 24 lowercase hexadecimal characters")
}

// clockPattern matches a 24-hour HH:MM wall-clock time.
var clockPattern = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

// ClockTime validates a 24-hour "HH:MM" time such as "09:30".
func ClockTime() validator.String {
	return stringvalidator.RegexMatches(clockPattern, `must be a 24-hour time in "HH:MM" form, e.g. "09:30"`)
}

// ServiceURL checks that raw can be the root of a Spike service (the API or
// the hooks service) and returns it without trailing slashes.
//
// The provider builds request and webhook URLs by appending paths to these
// roots, so a root must be an absolute http or https URL with a host and
// nothing that a path would land after: no query string, no fragment, and no
// embedded credentials. Otherwise "https://hooks.spike.sh?x=1" would put an
// integration's token into the query string of its webhook_url, "/" would
// produce a relative URL, and credentials would be copied into every
// webhook_url. A path prefix such as "https://example.com/spike" is fine.
func ServiceURL(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	switch {
	case err != nil, parsed.Scheme != "http" && parsed.Scheme != "https", parsed.Host == "":
		return "", fmt.Errorf("%q is not an absolute http or https URL", raw)
	case strings.ContainsAny(raw, "?#"):
		return "", fmt.Errorf("%q must not contain a query string or fragment (anything from \"?\" or \"#\" on)", raw)
	case parsed.User != nil:
		return "", fmt.Errorf("%q must not contain a user name or password", raw)
	}
	return strings.TrimRight(raw, "/"), nil
}

// Trimmed accepts a non-empty value that JavaScript's String.prototype.trim
// would leave unchanged.
//
// Spike trims some names with the same rule as JavaScript's
// String.prototype.trim; other fields are stored verbatim, where surrounding
// whitespace only makes look-alike duplicates.
// JavaScript strips more than ASCII whitespace (no-break space, U+2000-U+200A,
// line and paragraph separators, U+3000, the byte order mark), so a regular
// expression's \s is not enough: a name ending in a no-break space would pass,
// be stored trimmed, and fail the apply with "inconsistent result".
func Trimmed() validator.String { return trimmedValidator{allowEmpty: false} }

// TrimmedOrEmpty is Trimmed that also accepts "", for a field where an empty
// value means something, such as an unnamed position.
func TrimmedOrEmpty() validator.String { return trimmedValidator{allowEmpty: true} }

type trimmedValidator struct {
	allowEmpty bool
}

func (validator trimmedValidator) Description(context.Context) string {
	if validator.allowEmpty {
		return "must not start or end with whitespace"
	}
	return "must not be empty or start or end with whitespace"
}

func (validator trimmedValidator) MarkdownDescription(ctx context.Context) string {
	return validator.Description(ctx)
}

func (validator trimmedValidator) ValidateString(ctx context.Context, request validator.StringRequest, response *validator.StringResponse) {
	if request.ConfigValue.IsNull() || request.ConfigValue.IsUnknown() {
		return
	}
	value := request.ConfigValue.ValueString()
	isEmptyAndRefused := value == "" && !validator.allowEmpty
	if isEmptyAndRefused || strings.TrimFunc(value, isJavaScriptWhitespace) != value {
		response.Diagnostics.AddAttributeError(request.Path, "Invalid Attribute Value",
			fmt.Sprintf("Attribute %s %s, got: %q", request.Path, validator.Description(ctx), value))
	}
}

// isJavaScriptWhitespace reports whether String.prototype.trim strips the
// character: ECMAScript's WhiteSpace and LineTerminator sets. They are
// Unicode's White_Space set (unicode.IsSpace) minus the next-line character
// U+0085, plus the byte order mark U+FEFF.
func isJavaScriptWhitespace(character rune) bool {
	const nextLine, byteOrderMark = 0x0085, 0xFEFF
	switch character {
	case nextLine:
		return false
	case byteOrderMark:
		return true
	}
	return unicode.IsSpace(character)
}

// TimeZone accepts a canonically spelled IANA zone name such as
// "Europe/London". Spike stores whatever zone it is given and uses it when it
// evaluates schedules and rules, where an unknown zone silently falls back to
// UTC.
func TimeZone() validator.String { return timeZoneValidator{} }

type timeZoneValidator struct{}

func (timeZoneValidator) Description(context.Context) string {
	return "must be an IANA time zone name such as Europe/London"
}

func (validator timeZoneValidator) MarkdownDescription(ctx context.Context) string {
	return validator.Description(ctx)
}

func (timeZoneValidator) ValidateString(_ context.Context, request validator.StringRequest, response *validator.StringResponse) {
	if request.ConfigValue.IsNull() || request.ConfigValue.IsUnknown() {
		return
	}
	name := request.ConfigValue.ValueString()
	// LoadLocation also accepts "" (UTC) and "Local" (the machine's zone),
	// neither of which is a zone name Spike understands. Requiring canonical
	// capitalisation keeps the answer identical on case-insensitive file
	// systems, where "europe/london" would otherwise be found.
	_, err := time.LoadLocation(name)
	if name == "" || name == "Local" || err != nil || !isCanonicallyCapitalised(name) {
		response.Diagnostics.AddAttributeError(request.Path, "Invalid time zone",
			fmt.Sprintf("%q is not an IANA time zone name. Use a name such as Europe/London or America/New_York.", name))
	}
}

// isCanonicallyCapitalised reports whether every "/"-separated part of a zone
// name starts with an uppercase letter, as all IANA names do ("Etc/GMT+5").
func isCanonicallyCapitalised(name string) bool {
	for _, part := range strings.Split(name, "/") {
		if part == "" || part[0] < 'A' || part[0] > 'Z' {
			return false
		}
	}
	return true
}
