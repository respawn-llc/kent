package protoapi

import (
	"os"
	"strings"

	projectpb "core/shared/protoapi/gen/kent/api/project"

	"github.com/google/uuid"
)

func IsShortProjectID(selector string) bool {
	return Validate(&projectpb.ResolveIDPrefixRequest{Prefix: selector}) == nil
}

// IsProjectPathSelector gives a Project ID precedence over a matching filename.
// An explicit path can still select that file.
func IsProjectPathSelector(selector string, exists func() bool) bool {
	_, uuidErr := uuid.Parse(selector)
	return uuidErr != nil && !IsShortProjectID(selector) &&
		(selector == "." || selector == ".." || strings.ContainsRune(selector, os.PathSeparator) || exists())
}
