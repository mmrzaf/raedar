package clock

import (
	"testing"
	"time"
)

func TestUntilNextNeverSkipsAMinute(t *testing.T) {
	now := time.Date(2026, 10, 18, 10, 0, 58, 0, time.UTC)
	for range 500 {
		next := now.Add(UntilNext(now, time.Minute))
		if got := next.Truncate(time.Minute).Sub(now.Truncate(time.Minute)); got != time.Minute {
			t.Fatalf("the sample after %v is at %v", now, next)
		}
		now = next.Add(3700 * time.Millisecond) // the time a sample takes
	}
}
