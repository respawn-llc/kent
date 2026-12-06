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

type ProjectSelectorKind uint8

const (
	ProjectSelectorID ProjectSelectorKind = iota
	ProjectSelectorPrefix
	ProjectSelectorPath
)

// ClassifyProjectSelector gives Project ID syntax precedence over a matching filename.
func ClassifyProjectSelector(selector string, exists func() bool) ProjectSelectorKind {
	if _, err := uuid.Parse(selector); err == nil {
		return ProjectSelectorID
	}
	if IsShortProjectID(selector) {
		return ProjectSelectorPrefix
	}
	if selector == "." || selector == ".." || strings.ContainsRune(selector, os.PathSeparator) || exists() {
		return ProjectSelectorPath
	}
	return ProjectSelectorID
}
