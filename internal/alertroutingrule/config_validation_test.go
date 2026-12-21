package alertroutingrule

import (
	"strings"
	"testing"
)

// Regression: a pattern Go could not compile was only a warning, and its
// message said Spike runs JavaScript regular expressions. Spike runs RE2 and
// refuses on save what RE2 cannot run, so the plan refuses it first.
func TestPatternProblemRefusesWhatSpikesRE2Refuses(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		problem string
	}{
		{"a plain pattern", `checkout (failed|timeout)`, ""},
		{"uppercase escapes keep their meaning", `^\S+ failed$`, ""},
		{"uppercase letters are fine: Spike ignores case", `^PROD`, ""},
		{"a Unicode class", `^\S+\p{Greek}$`, ""},
		{"a long Unicode class name Spike translates", `\p{Letter}+`, ""},
		{"a binary property Spike expands itself", `\p{Emoji}`, ""},
		{"JavaScript's unicode escape", `caf\u00e9`, ""},
		{"JavaScript's named group", `(?<region>eu|us)-prod`, ""},
		{"a control escape", `\cJ`, ""},
		{"a repeat count of 1000", `a{1000}`, ""},
		{"RE2's single byte", `a\Cb`, ""},
		{"RE2's single byte inside a class", `[a\C]`, "RE2 can compile"},
		{"a lookbehind", `(?<=prod)-eu`, "lookbehind"},
		{"a lookahead", `prod(?!-eu)`, "lookahead"},
		{"a backreference", `(a)\1`, "backreference"},
		{"a named backreference", `(?<x>a)\k<x>`, "backreference"},
		{"a repeat count above 1000", `a{1001}`, "a repeat count above 1000"},
		{"escaped syntax is no construct", `\(?=x\)`, ""},
		{"syntax inside a class is no construct", `[(?=]`, ""},
		{"an inline flag group is not JavaScript", `(?i)prod`, "inline flag group"},
		{"Go's named group is not JavaScript", `(?P<x>a)`, "(?P<name>"},
		{"a pattern that does not compile", `payments(`, "RE2 can compile"},
		{"an escape RE2 does not know", `\e`, "RE2 can compile"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			problem := patternProblem(testCase.pattern)
			if testCase.problem == "" && problem != "" {
				t.Fatalf("want no problem, got %q", problem)
			}
			if !strings.Contains(problem, testCase.problem) {
				t.Fatalf("want a problem naming %q, got %q", testCase.problem, problem)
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
