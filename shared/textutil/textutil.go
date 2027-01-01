package textutil

import "strings"

// BoundedValidUTF8 returns valid UTF-8 text bounded in runes while keeping the beginning and ending.
func BoundedValidUTF8(text string, limit int) string {
	return strings.ToValidUTF8(MiddleTruncate(text, limit), "\uFFFD")
}

func FirstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
