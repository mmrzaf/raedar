package digest

import (
	"testing"
	"time"

	"github.com/mmrzaf/raedar/internal/store"
)

func TestAppDayWindowEndsAtCompleteLocalHour(t *testing.T) {
	tehran, err := time.LoadLocation("Asia/Tehran")
	if err != nil {
		t.Fatalf("LoadLocation() error = %v", err)
	}
	now := time.Date(2026, 10, 19, 9, 30, 15, 0, tehran)
	from, previousFrom, to := appDayWindow(now, tehran)
	wantTo := time.Date(2026, 10, 19, 9, 0, 0, 0, tehran).UTC()
	wantFrom := time.Date(2026, 10, 18, 9, 0, 0, 0, tehran).UTC()
	wantPrevious := time.Date(2026, 10, 17, 9, 0, 0, 0, tehran).UTC()
	if !to.Equal(wantTo) || !from.Equal(wantFrom) || !previousFrom.Equal(wantPrevious) {
		t.Errorf("window = [%v, %v) previous [%v, %v); want local hour boundaries",
			from, to, previousFrom, from)
	}
	if !from.Equal(store.TruncateLocalHour(from, tehran)) {
		t.Errorf("from = %v, want a local hour boundary", from)
	}
	if to.Sub(from) != 24*time.Hour || from.Sub(previousFrom) != 24*time.Hour {
		t.Errorf("window lengths = %v and %v, want 24 h each", to.Sub(from), from.Sub(previousFrom))
	}
}
