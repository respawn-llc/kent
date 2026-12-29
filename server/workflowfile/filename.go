package workflowfile

import "core/shared/pathutil"

func Filename(name string) *string {
	stem := pathutil.NormalizedStem(name)
	if stem == nil || pathutil.WindowsReservedFilename(*stem) {
		return nil
	}
	filename := *stem + ".kwf"
	return &filename
}
