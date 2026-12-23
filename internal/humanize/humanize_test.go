package humanize

import (
	"testing"
	"time"
)

func TestDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0:                               "less than a minute",
		59 * time.Second:                "less than a minute",
		time.Minute:                     "1 min",
		59*time.Minute + 40*time.Second: "1 h",
		125 * time.Minute:               "2 h 5 min",
		24 * time.Hour:                  "1 d",
		76*time.Hour + 20*time.Minute:   "3 d 4 h",
	} {
		if got := Duration(d); got != want {
			t.Errorf("Duration(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestBytes(t *testing.T) {
	for value, want := range map[int64]string{
		-1: "0 B", 0: "0 B", 1023: "1023 B", 1024: "1.0 KB", 1536 << 20: "1.5 GB", 5000 << 40: "5000.0 TB",
	} {
		if got := Bytes(value); got != want {
			t.Errorf("Bytes(%d) = %q, want %q", value, got, want)
		}
	}
}

func TestCountAndPlural(t *testing.T) {
	if got := Count(999) + " " + Count(1250); got != "999 1.2k" {
		t.Errorf("Count() = %q", got)
	}
	if got := Plural(0, "restart") + ", " + Plural(1, "restart"); got != "0 restarts, 1 restart" {
		t.Errorf("Plural() = %q", got)
	}
}
