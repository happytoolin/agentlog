package redact

import (
	"regexp"
	"strings"
)

// personal are the rules of the "pii" set. Each has a check digit or a clear written form,
// because plain numbers are everywhere in transcripts. Names and postal addresses have
// neither, so they are not covered.
var personal = []Rule{
	{Name: "email", Pattern: `[A-Za-z0-9][A-Za-z0-9._%+-]{0,63}@(?:[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?\.){1,6}[A-Za-z]{2,24}\b`,
		Hints: []string{"@"}, inStrings: true, check: realEmail},
	{Name: "credit-card", Pattern: `\b(?:4\d{3}|5[1-5]\d{2}|2[2-7]\d{2}|6(?:011|5\d{2}))(?:[ -]?\d{4}){3}\b|\b3[47]\d{2}[ -]?\d{6}[ -]?\d{5}\b`,
		inStrings: true, find: manyDigits, check: func(_, s string) bool { return luhn(s) }},
	{Name: "iban", Pattern: `\b[A-Z]{2}\d{2}(?: ?[A-Z0-9]{4}){2,7}(?: ?[A-Z0-9]{1,3})?\b`,
		inStrings: true, find: ibanStart, check: func(_, s string) bool { return iban(s) }},
	{Name: "us-ssn", Pattern: `\b\d{3}-\d{2}-\d{4}\b`, inStrings: true, find: manyDigits, check: func(_, s string) bool {
		return s[:3] != "000" && s[:3] != "666" && s[0] != '9' && s[4:6] != "00" && s[7:] != "0000"
	}},
	// International numbers with +, or the North American form with separators.
	{Name: "phone", Pattern: `(^|[^\w+./-])(?:\+[1-9]\d{0,2}[ .-]?(?:\(\d{1,4}\)[ .-]?)?\d{2,4}(?:[ .-]?\d{2,4}){2,3}|\(\d{3}\) ?\d{3}[ .-]\d{4}|\d{3}-\d{3}-\d{4})\b`,
		Keep: true, inStrings: true, find: manyDigits, check: func(_, s string) bool {
			n := len(digits(s))
			return n >= 10 && n <= 15
		}},
}

var (
	noAddress = regexp.MustCompile(`(?i)^(?:git|hg|svn|no-?reply|noreply\+.*|.*\bnoreply|actions|dependabot.*|root|user(?:name)?|you|me|foo|bar|test|example)@|@(?:[^@]*\.)?(?:example\.(?:com|org|net)|noreply\.github\.com|localhost|local|internal|invalid|test|example|lan)$`)
	// Names of files that look like an address, such as an image for screens of double density.
	fileEnd = regexp.MustCompile(`(?i)\.(?:png|jpe?g|gif|webp|svg|ico|js|mjs|cjs|jsx|ts|tsx|css|html?|json|ya?ml|toml|md|go|rs|py|rb|sh|zip|tgz|gz|lock|map|service|timer|socket|target)$`)
)

func realEmail(_, s string) bool { return !noAddress.MatchString(s) && !fileEnd.MatchString(s) }

// manyDigits finds where s has nine digits in a row, not counting separators. It is much
// faster than the patterns, and most strings have none.
func manyDigits(s string) (at []int) {
	n, gap := 0, 0
	for i := range len(s) {
		switch c := s[i]; {
		case c >= '0' && c <= '9':
			if n++; n%9 == 0 {
				at = append(at, i+1)
			}
			gap = 0
		case (c == ' ' || c == '-' || c == '.' || c == '(' || c == ')') && gap < 2:
			gap++
		default:
			n, gap = 0, 0
		}
	}
	return at
}

// ibanStart finds two capitals followed by two digits.
func ibanStart(s string) (at []int) {
	up := func(c byte) bool { return c >= 'A' && c <= 'Z' }
	num := func(c byte) bool { return c >= '0' && c <= '9' }
	for i := 3; i < len(s); i++ {
		if num(s[i]) && num(s[i-1]) && up(s[i-2]) && up(s[i-3]) {
			at = append(at, i+1)
		}
	}
	return at
}

func digits(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
}

func luhn(s string) bool {
	d := digits(s)
	sum := 0
	for i := range len(d) {
		n := int(d[len(d)-1-i] - '0')
		if i%2 == 1 {
			if n *= 2; n > 9 {
				n -= 9
			}
		}
		sum += n
	}
	return sum%10 == 0 && strings.Trim(d, d[:1]) != ""
}

func iban(s string) bool {
	s = strings.ReplaceAll(s, " ", "")
	if len(s) < 15 || len(s) > 34 {
		return false
	}
	rem := 0
	for _, r := range s[4:] + s[:4] {
		if r >= 'A' {
			rem = (rem*100 + int(r-'A') + 10) % 97
		} else {
			rem = (rem*10 + int(r-'0')) % 97
		}
	}
	return rem == 1
}
