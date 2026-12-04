package kb

import (
	"strings"
	"unicode"
)

// Resolve returns each fact once: a repeat of the same kind and text, however
// spaced or cased, is dropped. A current copy takes precedence, at the first
// copy's position. The input is not modified.
func Resolve(facts []Fact) []Fact {
	out := make([]Fact, 0, len(facts))
	seen := map[string]int{}
	for _, f := range facts {
		key := string(f.Kind) + "|" + normalize(f.Fact)
		if i, ok := seen[key]; ok {
			if !out[i].Current() && f.Current() {
				out[i] = f
			}
			continue
		}
		seen[key] = len(out)
		out = append(out, f)
	}
	return out
}

func normalize(s string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '.' && r != '_'
	}), " ")
}
