package traeenterprisewire

import (
	"strings"
	"unicode"
)

// Lowercase catalog keys with the default contextual rules used by
// JavaScript toLowerCase, not case folding or locale-specific lowercasing.
// simple rune lowercasing collapses İ to i and misses final sigma.
func lowerKey(s string) string {
	if !strings.ContainsAny(s, "İΣ") {
		return strings.ToLower(s)
	}
	runes := []rune(s)
	var result strings.Builder
	result.Grow(len(s))
	leftCased := false
	for i, r := range runes {
		switch r {
		case 'İ':
			result.WriteString("i\u0307")
		case 'Σ':
			if leftCased && !firstSignificantCased(runes[i+1:]) {
				result.WriteRune('ς')
			} else {
				result.WriteRune('σ')
			}
		default:
			result.WriteRune(unicode.ToLower(r))
		}
		if !caseIgnorable(r) {
			leftCased = isCased(r)
		}
	}
	return result.String()
}

func firstSignificantCased(runes []rune) bool {
	for _, r := range runes {
		if !caseIgnorable(r) {
			return isCased(r)
		}
	}
	return false
}

func isCased(r rune) bool {
	return unicode.In(r, unicode.Lu, unicode.Ll, unicode.Lt, unicode.Other_Lowercase, unicode.Other_Uppercase)
}

func caseIgnorable(r rune) bool {
	// General categories plus Word_Break's MidLetter, MidNumLet, Single_Quote.
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk) ||
		strings.ContainsRune("'·:·՟״‧︓﹕：.‘’․﹒＇．", r)
}
