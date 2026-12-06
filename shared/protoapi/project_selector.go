package protoapi

import (
	"os"
	"strings"

	projectpb "core/shared/protoapi/gen/kent/api/project"

	"github.com/google/uuid"
)

func IsProjectKey(selector string) bool {
	return Validate(&projectpb.ResolveKeyRequest{ProjectKey: selector}) == nil
}

type ProjectSelectorKind uint8

const (
	ProjectSelectorID ProjectSelectorKind = iota
	ProjectSelectorKey
	ProjectSelectorPath
)

// ClassifyProjectSelector gives Project identity syntax precedence over a bare path.
func ClassifyProjectSelector(selector string, exists func() bool) ProjectSelectorKind {
	if id, err := uuid.Parse(selector); err == nil && id.String() == selector {
		return ProjectSelectorID
	}
	if IsProjectKey(selector) {
		return ProjectSelectorKey
	}
	if selector == "." || selector == ".." || strings.ContainsRune(selector, '/') ||
		strings.ContainsRune(selector, os.PathSeparator) || exists() {
		return ProjectSelectorPath
	}
	return ProjectSelectorID
}
