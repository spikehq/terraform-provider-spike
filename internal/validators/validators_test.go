package validators

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func validate(stringValidator validator.String, value string) bool {
	response := &validator.StringResponse{}
	stringValidator.ValidateString(context.Background(), validator.StringRequest{
		Path: path.Root("attribute"), ConfigValue: types.StringValue(value),
	}, response)
	return !response.Diagnostics.HasError()
}

func TestObjectIDAcceptsOnlyCanonicalLowercaseIDs(t *testing.T) {
	for value, valid := range map[string]bool{
		"64f1c2a9e4b0a1b2c3d4e5f6": true,
		"64F1C2A9E4B0A1B2C3D4E5F6": false, // Spike lowercases some id fields and not others
		"64f1c2a9e4b0a1b2c3d4e5f":  false,
		"plat":                     false, // a team uid is not a team id
		"":                         false,
	} {
		if got := validate(ObjectID(), value); got != valid {
			t.Errorf("ObjectID(%q) valid = %t, want %t", value, got, valid)
		}
	}
}

func TestClockTimeAcceptsTwentyFourHourTimes(t *testing.T) {
	for value, valid := range map[string]bool{
		"00:00": true, "09:30": true, "23:59": true,
		"24:00": false, "9:30": false, "09:60": false, "09:30:00": false,
	} {
		if got := validate(ClockTime(), value); got != valid {
			t.Errorf("ClockTime(%q) valid = %t, want %t", value, got, valid)
		}
	}
}

// Trimmed must reject everything String.prototype.trim strips, because Spike
// trims names with it and a trimmed read-back fails the apply.
func TestTrimmedFollowsJavaScriptTrim(t *testing.T) {
	cases := []struct {
		name  string
		value string
		valid bool
	}{
		{"plain", "Checkout errors", true},
		{"inner spaces and line breaks are kept by trim", "Checkout\nerrors", true},
		{"empty", "", false},
		{"trailing space", "Rule ", false},
		{"leading tab", "\tRule", false},
		{"trailing vertical tab", "Rule\v", false},
		{"trailing no-break space", "Rule\u00a0", false},
		{"leading byte order mark", "\ufeffRule", false},
		{"trailing ideographic space", "Rule\u3000", false},
		{"trailing line separator", "Rule\u2028", false},
		{"trailing en quad", "Rule\u2000", false},
		// JavaScript's trim keeps the next-line character, so it round-trips.
		{"trailing next line is not trimmed by JavaScript", "Rule\u0085", true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := validate(Trimmed(), testCase.value); got != testCase.valid {
				t.Errorf("Trimmed(%q) valid = %t, want %t", testCase.value, got, testCase.valid)
			}
		})
	}
}

// TrimmedOrEmpty differs from Trimmed only in accepting "": an empty position
// label leaves the position unnamed, and Spike trims every label it stores.
func TestTrimmedOrEmptyAcceptsOnlyTheEmptyValueBeyondTrimmed(t *testing.T) {
	cases := map[string]bool{
		"":             true,
		"Primary":      true,
		"Primary ":     false,
		"\u00a0Backup": false,
		" ":            false,
	}
	for value, valid := range cases {
		if got := validate(TrimmedOrEmpty(), value); got != valid {
			t.Errorf("TrimmedOrEmpty(%q) valid = %t, want %t", value, got, valid)
		}
	}
}

// Regression: webhook_url is built by appending to hooks_url, so a root with a
// query string, fragment, credentials or no host would produce a broken webhook
// URL, or put the integration token somewhere other than the path.
func TestServiceURLAcceptsOnlyAbsoluteRootsAPathCanBeAppendedTo(t *testing.T) {
	accepted := map[string]string{
		"https://hooks.spike.sh":           "https://hooks.spike.sh",
		"https://hooks.spike.sh/":          "https://hooks.spike.sh",
		"http://localhost:4444":            "http://localhost:4444",
		"https://example.com/spike-hooks/": "https://example.com/spike-hooks",
	}
	for raw, want := range accepted {
		got, err := ServiceURL(raw)
		if err != nil || got != want {
			t.Errorf("ServiceURL(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}

	for _, raw := range []string{
		"", "/", "hooks.spike.sh", "//hooks.spike.sh", "ftp://hooks.spike.sh", "https://",
		"https://hooks.spike.sh?region=eu", "https://hooks.spike.sh/?", "https://hooks.spike.sh#top",
		"https://user:secret@hooks.spike.sh",
	} {
		if got, err := ServiceURL(raw); err == nil {
			t.Errorf("ServiceURL(%q) = %q; want an error", raw, got)
		}
	}
}

func TestTimeZoneAcceptsCanonicalIANANames(t *testing.T) {
	for zone, valid := range map[string]bool{
		"Europe/London": true, "America/New_York": true, "America/Argentina/Buenos_Aires": true,
		"UTC": true, "Etc/UTC": true, "Etc/GMT+5": true,
		"": false, "Local": false, "Mars/Olympus": false, "europe/london": false,
	} {
		if got := validate(TimeZone(), zone); got != valid {
			t.Errorf("TimeZone(%q) valid = %t, want %t", zone, got, valid)
		}
	}
}
