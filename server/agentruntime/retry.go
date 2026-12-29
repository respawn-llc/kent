package runtime

import (
	"time"

	"core/server/llm"
)

var generationRetrySchedule = llm.DefaultGenerationRetrySchedule()
var compactionRetryDelays = []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second}

func remoteCompactionDelays(p llm.GenerationRetryPolicy) []time.Duration {
	switch p {
	case llm.RetryOrdinary:
		return compactionRetryDelays
	case llm.RetrySingleAttempt:
		return nil
	default:
		panic("invalid model request retry policy")
	}
}
