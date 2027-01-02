package commandenv

import (
	"errors"
	"path/filepath"
	"strings"
)

func normalizeCapturedPath(raw string) (string, error) {
	entries := filepath.SplitList(raw)
	absolute := make([]string, 0, len(entries))
	for _, entry := range entries {
		if filepath.IsAbs(entry) {
			absolute = append(absolute, entry)
		}
	}
	if len(absolute) == 0 {
		return "", errors.New("captured PATH has no absolute directories")
	}
	return strings.Join(absolute, string(filepath.ListSeparator)), nil
}
