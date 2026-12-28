package session

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"core/shared/runtimeids"
)

func FormatAutomaticSessionName(agentRole string, identity runtimeids.SessionIdentity) string {
	words := strings.FieldsFunc(agentRole, func(character rune) bool {
		return character == '_' || character == '-'
	})
	if len(words) == 0 {
		words = []string{agentRole}
	}
	for index, word := range words {
		first, size := utf8.DecodeRuneInString(word)
		words[index] = string(unicode.ToUpper(first)) + word[size:]
	}
	return strings.Join(words, " ") + ": " + identity.String()
}
