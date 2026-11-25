package workflowfile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"core/shared/fileinstall"
	"core/shared/pathutil"
)

func Filename(name string) *string {
	stem := pathutil.NormalizedStem(name)
	if stem == nil {
		return nil
	}
	switch *stem {
	case "con", "prn", "aux", "nul":
		return nil
	}
	for _, prefix := range []string{"com", "lpt"} {
		if suffix, ok := strings.CutPrefix(*stem, prefix); ok && len([]rune(suffix)) == 1 && strings.ContainsAny(suffix, "123456789¹²³") {
			return nil
		}
	}
	filename := *stem + ".kwf"
	return &filename
}

func Install(path string, data []byte, replace bool) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".kwf-*")
	if err != nil {
		return err
	}
	defer func() {
		if e := os.Remove(f.Name()); e != nil && !errors.Is(e, os.ErrNotExist) {
			err = errors.Join(err, e)
		}
	}()
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if replace {
		return fileinstall.Replace(f.Name(), path)
	}
	return os.Link(f.Name(), path)
}
