package runtimeids

const MinimumProjectIDPrefixLength = 8

func IsShortProjectID(selector string) bool {
	if len(selector) < MinimumProjectIDPrefixLength || len(selector) >= 36 {
		return false
	}
	for _, c := range selector {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c == '-':
		default:
			return false
		}
	}
	return true
}
