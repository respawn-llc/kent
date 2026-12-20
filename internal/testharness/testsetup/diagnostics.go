package testsetup

import (
	"bytes"
	"io"
)

func OpenMemoryRunLog(string) (io.Writer, io.Closer, error) {
	return new(bytes.Buffer), nil, nil
}
