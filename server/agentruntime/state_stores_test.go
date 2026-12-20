package runtime

import "testing"

func TestCompactionReminderRunway(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name               string
		currentUsedTokens  int
		reservedOutput     int
		estimatedToolCalls int
	}{
		{name: "at reminder threshold", currentUsedTokens: 765_000, reservedOutput: 8_000, estimatedToolCalls: 52},
		{name: "near forced limit", currentUsedTokens: 880_000, estimatedToolCalls: 8},
		{name: "reserved output reduces runway", currentUsedTokens: 891_000, reservedOutput: 8_000, estimatedToolCalls: 0},
		{name: "less than one call budget", currentUsedTokens: 897_601, estimatedToolCalls: 0},
		{name: "exactly one call budget", currentUsedTokens: 897_600, estimatedToolCalls: 1},
		{name: "partial second call is not promised", currentUsedTokens: 895_201, estimatedToolCalls: 1},
		{name: "exactly two call budgets", currentUsedTokens: 895_200, estimatedToolCalls: 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			budget := compactionBudget{limit: 900_000, used: test.currentUsedTokens + test.reservedOutput}
			if got, eligible := budget.reminderRunway(); !eligible || got != test.estimatedToolCalls {
				t.Fatalf("estimatedToolCallsUntilForcedHandoff()=%d, want %d", got, test.estimatedToolCalls)
			}
		})
	}
}

func TestCompactionReminderBand(t *testing.T) {
	for _, test := range []struct {
		limit, used      int
		reminder, forced bool
	}{
		{900_000, 764_999, false, false},
		{900_000, 765_000, true, false},
		{900_000, 899_999, true, false},
		{900_000, 900_000, false, true},
		{900_000, 903_000, false, true},
		{1, 0, false, false},
	} {
		b := compactionBudget{limit: test.limit, used: test.used}
		if _, ok := b.reminderRunway(); ok != test.reminder || b.forced() != test.forced {
			t.Fatalf("budget %+v: reminder=%t forced=%t", b, ok, b.forced())
		}
	}
}
