package alertroutingrule

import (
	"testing"
)

func TestRegularExpressionWarnings(t *testing.T) {
	cases := []struct {
		name          string
		conditionType string
		pattern       string
		warnings      int
	}{
		{"plain message pattern", conditionIncidentMessage, `checkout (failed|timeout)`, 0},
		{"uppercase escape in a message pattern", conditionIncidentMessage, `^\S+ failed$`, 1},
		{"uppercase letters in a message pattern are fine", conditionIncidentMessage, `CheckOut`, 0},
		{"uppercase letters in a details pattern never match", conditionIncidentDetails, `^PROD`, 1},
		{"escapes and unicode classes in a details pattern are fine", conditionIncidentDetails, `^\S+\p{Greek}$`, 0},
		{"a pattern Go cannot parse", conditionIncidentDetails, `(?<=prod)-eu`, 1},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			warnings := regularExpressionWarnings(testCase.conditionType, testCase.pattern)
			if len(warnings) != testCase.warnings {
				t.Fatalf("expected %d warnings, got %q", testCase.warnings, warnings)
			}
		})
	}
}

func TestNumericTextMatchesWhatJavaScriptComparesAsANumber(t *testing.T) {
	for value, want := range map[string]bool{
		"250": true, "-1.5": true, ".5": true, "1e3": true, "+7": true, "12.": true,
		"0x10": false, "Infinity": false, "12abc": false, "": false, "1,000": false,
	} {
		if got := numericTextPattern.MatchString(value); got != want {
			t.Errorf("%q: got %t, want %t", value, got, want)
		}
	}
}
