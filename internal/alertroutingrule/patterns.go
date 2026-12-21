package alertroutingrule

import (
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
)

// Spike runs the pattern of a regexMatch condition with RE2, ignoring case,
// and refuses to save a pattern RE2 cannot run. It reads the pattern as the
// JavaScript regular expression the dashboard has always taken: a pattern
// JavaScript cannot read is refused too, and Spike translates a few
// JavaScript spellings into RE2's before compiling. Go's regexp package is a
// port of RE2 with the same syntax, so the provider makes the same
// translation, compiles the result with Go, and refuses at plan time what
// Spike would refuse at apply.

// The constructs RE2 refuses, named as Spike names them.
const (
	syntaxLookahead        = "lookahead"
	syntaxLookbehind       = "lookbehind"
	syntaxBackreference    = "backreference"
	syntaxLargeRepeatCount = "a repeat count above 1000"
)

// largestRepeatCount is the largest {n} or {n,m} RE2 accepts.
const largestRepeatCount = 1000

var repeatCountAt = regexp.MustCompile(`^\{(\d+)(?:,(\d*))?\}`)

// unicodeClassShortNames are the long general category names JavaScript
// writes in \p{...}, which Spike translates into RE2's short ones.
var unicodeClassShortNames = map[string]string{
	"Uppercase_Letter": "Lu", "Lowercase_Letter": "Ll", "Titlecase_Letter": "Lt", "Cased_Letter": "LC",
	"Modifier_Letter": "Lm", "Other_Letter": "Lo", "Letter": "L", "Nonspacing_Mark": "Mn", "Spacing_Mark": "Mc",
	"Enclosing_Mark": "Me", "Mark": "M", "Decimal_Number": "Nd", "Letter_Number": "Nl", "Other_Number": "No",
	"Number": "N", "Connector_Punctuation": "Pc", "Dash_Punctuation": "Pd", "Open_Punctuation": "Ps",
	"Close_Punctuation": "Pe", "Initial_Punctuation": "Pi", "Final_Punctuation": "Pf",
	"Other_Punctuation": "Po", "Punctuation": "P", "Math_Symbol": "Sm", "Currency_Symbol": "Sc",
	"Modifier_Symbol": "Sk", "Other_Symbol": "So", "Symbol": "S", "Space_Separator": "Zs",
	"Line_Separator": "Zl", "Paragraph_Separator": "Zp", "Separator": "Z", "Control": "Cc", "Format": "Cf",
	"Surrogate": "Cs", "Private_Use": "Co", "Unassigned": "Cn", "Other": "C",
}

// patternProblem says why Spike would refuse a regexMatch pattern, or ""
// when Spike runs it.
func patternProblem(pattern string) string {
	if unsupported := unsupportedSyntaxOf(pattern); len(unsupported) > 0 {
		return fmt.Sprintf("uses syntax RE2 cannot run (%s)", strings.Join(unsupported, ", "))
	}
	if construct := goOnlyConstructOf(pattern); construct != "" {
		return construct
	}
	if _, err := regexp.Compile("(?i)" + asRE2ReceivesIt(pattern)); err != nil {
		var syntaxError *syntax.Error
		if errors.As(err, &syntaxError) {
			return fmt.Sprintf("is not a regular expression RE2 can compile (%s: `%s`)", syntaxError.Code,
				strings.TrimPrefix(syntaxError.Expr, "(?i)"))
		}
		return fmt.Sprintf("is not a regular expression RE2 can compile (%v)", err)
	}
	return ""
}

// unsupportedSyntaxOf lists the constructs of a pattern RE2 refuses, read one
// character at a time as Spike reads them: an escaped character is never a
// construct, and inside [...] a bracket is a character.
func unsupportedSyntaxOf(pattern string) []string {
	found := map[string]bool{}
	inCharacterClass := false
	for index := 0; index < len(pattern); index++ {
		character := pattern[index]
		switch {
		case character == '\\':
			if !inCharacterClass && isBackreferenceAt(pattern, index) {
				found[syntaxBackreference] = true
			}
			index++
		case inCharacterClass:
			inCharacterClass = character != ']'
		case character == '[':
			inCharacterClass = true
		case character == '(':
			rest := pattern[index:]
			if strings.HasPrefix(rest, "(?=") || strings.HasPrefix(rest, "(?!") {
				found[syntaxLookahead] = true
			}
			if strings.HasPrefix(rest, "(?<=") || strings.HasPrefix(rest, "(?<!") {
				found[syntaxLookbehind] = true
			}
		case character == '{':
			if repeatCountOf(pattern[index:]) > largestRepeatCount {
				found[syntaxLargeRepeatCount] = true
			}
		}
	}
	var named []string
	for _, syntax := range []string{syntaxLookahead, syntaxLookbehind, syntaxBackreference, syntaxLargeRepeatCount} {
		if found[syntax] {
			named = append(named, syntax)
		}
	}
	return named
}

// isBackreferenceAt reports \1 to \9, or \k<name>, at the backslash at index.
func isBackreferenceAt(pattern string, index int) bool {
	if index+1 >= len(pattern) {
		return false
	}
	escaped := pattern[index+1]
	return (escaped >= '1' && escaped <= '9') || strings.HasPrefix(pattern[index+1:], "k<")
}

// repeatCountOf is the largest count of a {n}, {n,} or {n,m} at the start of
// text, or 0 when there is none.
func repeatCountOf(text string) int {
	match := repeatCountAt.FindStringSubmatch(text)
	if match == nil {
		return 0
	}
	largest := 0
	for _, digits := range match[1:] {
		if count, err := strconv.Atoi(digits); err == nil && count > largest {
			largest = count
		}
	}
	return largest
}

// goOnlyConstructOf names a construct Go's regexp reads but a JavaScript
// regular expression cannot, so Spike refuses the pattern before RE2 sees
// it: an inline flag group such as (?i), and the (?P<name>...) group.
func goOnlyConstructOf(pattern string) string {
	inCharacterClass := false
	for index := 0; index < len(pattern); index++ {
		character := pattern[index]
		switch {
		case character == '\\':
			index++
		case inCharacterClass:
			inCharacterClass = character != ']'
		case character == '[':
			inCharacterClass = true
		case character == '(' && strings.HasPrefix(pattern[index:], "(?P<"):
			return "uses (?P<name>...), which is not JavaScript: write the group as (?<name>...)"
		case character == '(' && index+2 < len(pattern) && pattern[index+1] == '?' &&
			strings.ContainsRune("imsU-", rune(pattern[index+2])):
			return "uses an inline flag group such as (?i), which a JavaScript regular expression does not have. " +
				"Spike already ignores case"
		}
	}
	return ""
}

// asRE2ReceivesIt translates the JavaScript spellings Spike translates
// before RE2 compiles the pattern: \cX, \uXXXX and \u{...}, the long names
// of Unicode classes, (?<name>...), and RE2's single byte \C outside a
// class, which Go does not know.
func asRE2ReceivesIt(pattern string) string {
	var translated strings.Builder
	insideClass := false
	for index := 0; index < len(pattern); index++ {
		character := pattern[index]
		if character != '\\' || index+1 >= len(pattern) {
			switch {
			case character == '[' && !insideClass:
				insideClass = true
			case character == ']' && insideClass:
				insideClass = false
			}
			translated.WriteByte(character)
			continue
		}
		rest := pattern[index+1:]
		switch {
		case rest[0] == 'C' && !insideClass:
			// RE2's single byte, which Spike accepts outside a class and Go
			// does not know. A byte is never shorter than a character.
			translated.WriteString(`(?s:.)`)
			index++
		case len(rest) >= 2 && rest[0] == 'c' && rest[1] >= 'A' && rest[1] <= 'Z':
			fmt.Fprintf(&translated, `\x%02X`, rest[1]-'@')
			index += 2
		case len(rest) >= 2 && rest[0] == 'u' && rest[1] == '{':
			translated.WriteString(`\x`)
			index++
		case len(rest) >= 2 && rest[0] == 'u' && isHexadecimal(rest[1]):
			digits := 1
			for digits < 4 && digits < len(rest)-1 && isHexadecimal(rest[1+digits]) {
				digits++
			}
			translated.WriteString(`\x{` + rest[1:1+digits] + `}`)
			index += digits + 1
		case len(rest) >= 2 && (rest[0] == 'p' || rest[0] == 'P') && rest[1] == '{':
			closing := strings.IndexByte(rest, '}')
			if closing < 0 {
				translated.WriteString(`\` + rest[:1])
				index++
				continue
			}
			translated.WriteString(unicodeClassAsRE2ReadsIt(rest[0], rest[2:closing]))
			index += closing + 1
		default:
			translated.WriteString(`\` + rest[:1])
			index++
		}
	}
	return strings.ReplaceAll(translated.String(), "(?<", "(?P<")
}

// unicodeClassAsRE2ReadsIt writes \p{name} the way Spike hands it to RE2.
// Spike also expands binary properties and script extensions (Emoji,
// scx=Hani) into ranges of its own, which Go does not know; such a class is
// replaced by \pL, so the rest of the pattern is still checked.
func unicodeClassAsRE2ReadsIt(kind byte, name string) string {
	for _, prefix := range []string{"General_Category=", "gc=", "Script=", "sc="} {
		name = strings.TrimPrefix(name, prefix)
	}
	if short, isLongName := unicodeClassShortNames[name]; isLongName {
		name = short
	}
	class := `\` + string(kind) + `{` + name + `}`
	if _, err := regexp.Compile(class); err != nil {
		return `\` + string(kind) + `L`
	}
	return class
}

func isHexadecimal(character byte) bool {
	return (character >= '0' && character <= '9') || (character >= 'a' && character <= 'f') ||
		(character >= 'A' && character <= 'F')
}
