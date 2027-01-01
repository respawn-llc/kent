package workflowfile

import (
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"core/shared/pathutil"
)

const Extension = ".kwf"

// Use a byte budget so generated filenames also fit byte-limited filesystems.
const maxStemBytes = 255 - len(Extension)

func IsNativePath(path string) bool {
	return utf8.ValidString(path) && filepath.Ext(path) == Extension
}

func GlobalDirectory(persistenceRoot string) string {
	return filepath.Join(persistenceRoot, "workflows")
}

func Filename(name string) *string {
	stem := pathutil.NormalizedStem(name)
	if stem == nil || len(*stem) > maxStemBytes || pathutil.WindowsReservedFilename(*stem) {
		return nil
	}
	return new(*stem + Extension)
}

// NumberedFilename adds a collision suffix to an already normalized filename.
func NumberedFilename(filename string, number int) string {
	stem := strings.TrimSuffix(filename, Extension)
	suffix := "-" + strconv.Itoa(number)
	if limit := maxStemBytes - len(suffix); len(stem) > limit {
		for !utf8.RuneStart(stem[limit]) {
			limit--
		}
		stem = strings.TrimRight(stem[:limit], "-")
	}
	return stem + suffix + Extension
}
