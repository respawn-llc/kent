package llm

import (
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
	if isASCIIDigitSequence(value) {
		seconds, err := strconv.ParseUint(value, 10, 64)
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

func isASCIIDigitSequence(value string) bool {
	if value == "" {
		return false
	}
	for index := range len(value) {
		if value[index] < '0' || value[index] > '9' {
			return false
		}
	}
	return true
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

func retryNotBeforeFromEventHeaders(rawHeaders json.RawMessage) *time.Time {
	var headers map[string]json.RawMessage
	if err := json.Unmarshal(rawHeaders, &headers); err != nil {
		return nil
	}
	var notBefore *time.Time
	for name, rawValue := range headers {
		if !strings.EqualFold(name, "Retry-After") {
			continue
		}
		var value string
		if err := json.Unmarshal(rawValue, &value); err != nil {
			var number json.Number
			if err := json.Unmarshal(rawValue, &number); err != nil {
				continue
			}
			value = number.String()
		}
		notBefore = laterRetryNotBefore(notBefore, parseRetryAfter(value))
	}
	return notBefore
}
