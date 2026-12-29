package pathutil

import (
	"strings"
	"unicode"
)

func WindowsReservedFilename(value string) bool {
	base := strings.ToLower(strings.TrimSuffix(value, "."))
	switch base {
	case "con", "prn", "aux", "nul", "clock$":
		return true
	}
	for _, prefix := range []string{"com", "lpt"} {
		if suffix, ok := strings.CutPrefix(base, prefix); ok {
			switch suffix {
			case "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³":
				return true
			}
		}
	}
	return false
}

func NormalizedStem(raw string) *string {
	var builder strings.Builder
	separator := false
	for _, r := range strings.ToLower(raw) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if separator {
				builder.WriteRune('-')
			}
			builder.WriteRune(r)
			separator = false
		} else if builder.Len() > 0 {
			separator = true
		}
	}
	if builder.Len() == 0 {
		return nil
	}
	result := builder.String()
	return &result
}
