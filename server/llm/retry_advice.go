package llm

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const maximumRetryDelay = time.Duration(1<<63 - 1)

func retryNotBeforeFromHTTPHeaders(headers http.Header, acceptMilliseconds bool) *time.Time {
	if acceptMilliseconds {
		if notBefore := parseRetryAfterMilliseconds(headers.Get("Retry-After-Ms")); notBefore != nil {
			return notBefore
		}
		return parseOpenAIRetryAfter(headers.Get("Retry-After"))
	}
	return parseRetryAfter(headers.Get("Retry-After"))
}

func parseRetryAfterMilliseconds(value string) *time.Time {
	delay, valid := openAINumericRetryDelay(value, time.Millisecond)
	if !valid {
		return nil
	}
	notBefore := time.Now().Add(delay)
	return &notBefore
}

func parseOpenAIRetryAfter(value string) *time.Time {
	if delay, valid := openAINumericRetryDelay(value, time.Second); valid {
		notBefore := time.Now().Add(delay)
		return &notBefore
	}
	return parseRetryAfter(value)
}

func openAINumericRetryDelay(value string, unit time.Duration) (time.Duration, bool) {
	number, err := strconv.ParseFloat(value, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, false
	}
	if math.IsNaN(number) || math.IsInf(number, -1) || number < 0 {
		return 0, false
	}
	if math.IsInf(number, 1) {
		return maximumRetryDelay, errors.Is(err, strconv.ErrRange)
	}
	if number == 0 {
		return 0, true
	}
	if number > float64(maximumRetryDelay)/float64(unit) {
		return maximumRetryDelay, true
	}
	nanoseconds := number * float64(unit)
	if math.IsInf(nanoseconds, 1) || nanoseconds >= float64(maximumRetryDelay) {
		return maximumRetryDelay, true
	}
	return time.Duration(nanoseconds), true
}

func parseRetryAfter(value string) *time.Time {
	value = strings.TrimSpace(value)
	if value != "" && strings.Trim(value, "0123456789") == "" {
		seconds, err := strconv.ParseUint(value, 10, 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return nil
		}
		delay := maximumRetryDelay
		if err == nil && seconds <= uint64(maximumRetryDelay/time.Second) {
			delay = time.Duration(seconds) * time.Second
		}
		notBefore := time.Now().Add(delay)
		return &notBefore
	}
	notBefore, err := http.ParseTime(value)
	if err != nil {
		return nil
	}
	return &notBefore
}

func laterRetryNotBefore(first, second *time.Time) *time.Time {
	switch {
	case first == nil:
		return second
	case second == nil:
		return first
	case first.After(*second):
		return first
	default:
		return second
	}
}

func latestRetryNotBefore(values ...*time.Time) *time.Time {
	var latest *time.Time
	for _, value := range values {
		if value != nil {
			latest = laterRetryNotBefore(latest, value)
		}
	}
	return latest
}

func retryNotBeforeFromJSONHeader(raw json.RawMessage) *time.Time {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	var value string
	if json.Unmarshal(raw, &value) == nil {
		return parseRetryAfter(value)
	}
	var number json.Number
	if json.Unmarshal(raw, &number) != nil {
		return nil
	}
	return parseRetryAfter(number.String())
}
