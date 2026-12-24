package commandenv

import (
	"bytes"
	"errors"
	"strings"
)

func parseCapturedEnvironment(output, start, end []byte) (Environment, error) {
	if len(start) == 0 || len(end) == 0 {
		return Environment{}, errors.New("environment capture frame markers are required")
	}
	frameStart := bytes.Index(output, start)
	if frameStart < 0 {
		return Environment{}, errors.New("environment capture start frame is missing")
	}
	payloadStart := frameStart + len(start)
	frameEnd := bytes.Index(output[payloadStart:], end)
	if frameEnd < 0 {
		return Environment{}, errors.New("environment capture end frame is missing")
	}
	payload := output[payloadStart : payloadStart+frameEnd]
	if len(payload) == 0 || payload[len(payload)-1] != 0 {
		return Environment{}, errors.New("environment capture frame is incomplete")
	}

	values := make(map[string]string)
	for _, entry := range bytes.Split(payload[:len(payload)-1], []byte{0}) {
		separator := bytes.IndexByte(entry, '=')
		if separator <= 0 {
			return Environment{}, errors.New("environment capture contains an invalid export")
		}
		values[string(entry[:separator])] = string(entry[separator+1:])
	}
	path, err := normalizeCapturedPath(values["PATH"])
	if err != nil {
		return Environment{}, err
	}
	values["PATH"] = path
	return Environment{values: values}, nil
}

func parseEnvironmentEntries(entries []string) (Environment, error) {
	values := make(map[string]string, len(entries))
	for _, entry := range entries {
		key, value, found := strings.Cut(entry, "=")
		if !found || key == "" {
			return Environment{}, errors.New("process environment contains an invalid entry")
		}
		values[key] = value
	}
	return Environment{values: values}, nil
}
