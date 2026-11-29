package traewire

import (
	"strings"
	"unicode"
)

// ECMAScript lowercases the whole identifier, not one rune at a time. The
// default Unicode special-casing rules that affect lower (not upper/title)
// are expanding dotted I and contextual Greek final sigma.
func lowerKey(s string) string {
	if !strings.ContainsAny(s, "İΣ") {
		return strings.ToLower(s)
	}
	rs := []rune(s)
	var out strings.Builder
	preceded := false
	for i, r := range rs {
		switch r {
		case 'İ':
			out.WriteString("i\u0307")
		case 'Σ':
			final := preceded
			for j := i + 1; final && j < len(rs); j++ {
				if !caseIgnorable(rs[j]) {
					final = !cased(rs[j])
					break
				}
			}
			if final {
				out.WriteRune('ς')
			} else {
				out.WriteRune('σ')
			}
		default:
			out.WriteRune(unicode.ToLower(r))
		}
		if !caseIgnorable(r) {
			preceded = cased(r)
		}
	}
	return out.String()
}

func cased(r rune) bool {
	return unicode.In(r, unicode.Lu, unicode.Ll, unicode.Lt, unicode.Other_Lowercase, unicode.Other_Uppercase)
}

func caseIgnorable(r rune) bool {
	// Case_Ignorable = Mn, Me, Cf, Lm, Sk or Word_Break
	// MidLetter, MidNumLet, Single_Quote (Unicode default casing).
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk) ||
		strings.ContainsRune("'·:·՟״‧︓﹕：.‘’․﹒＇．", r)
}
