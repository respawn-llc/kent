package runtime

import (
	"time"

	"core/server/llm"
)

var generateRetryDelays = llm.DefaultGenerationRetrySchedule().Failures
var idleStallRetryDelays = llm.DefaultGenerationRetrySchedule().StreamStalls
var compactionRetryDelays = []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second}
