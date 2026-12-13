package workflowfile

import (
	"core/shared/fileinstall"
	"core/shared/pathutil"
)

func Filename(name string) *string {
	stem := pathutil.NormalizedStem(name)
	if stem == nil || pathutil.WindowsReservedFilename(*stem) {
		return nil
	}
	filename := *stem + ".kwf"
	return &filename
}

func Install(path string, data []byte, mode fileinstall.Mode) error {
	_, err := (fileinstall.Options{}).Write(path, data, mode, nil)
	return err
}
