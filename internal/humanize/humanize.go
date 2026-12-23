// Package humanize formats durations, sizes and counts for people, the same
// way on the screen, in messages and in the digest.
package humanize

import (
	"fmt"
	"strconv"
	"time"
)

// Duration returns a compact duration such as "18 min", "2 h 5 min" or
// "3 d 4 h".
func Duration(d time.Duration) string {
	if d < time.Minute {
		return "less than a minute"
	}
	minutes := int(d.Round(time.Minute) / time.Minute)
	days, hours, minutes := minutes/(24*60), minutes/60%24, minutes%60
	switch {
	case days > 0 && hours == 0:
		return fmt.Sprintf("%d d", days)
	case days > 0:
		return fmt.Sprintf("%d d %d h", days, hours)
	case hours == 0:
		return fmt.Sprintf("%d min", minutes)
	case minutes == 0:
		return fmt.Sprintf("%d h", hours)
	}
	return fmt.Sprintf("%d h %d min", hours, minutes)
}

// Bytes returns a byte count in binary units, such as "1.5 GB".
func Bytes(value int64) string {
	if value <= 0 {
		return "0 B"
	}
	if value < 1024 {
		return fmt.Sprintf("%d B", value)
	}
	number, unit := float64(value)/1024, 0
	units := []string{"KB", "MB", "GB", "TB"}
	for number >= 1024 && unit < len(units)-1 {
		number /= 1024
		unit++
	}
	return fmt.Sprintf("%.1f %s", number, units[unit])
}

// Count returns a count, with a k suffix from a thousand on.
func Count(value int64) string {
	if value >= 1000 {
		return fmt.Sprintf("%.1fk", float64(value)/1000)
	}
	return strconv.FormatInt(value, 10)
}

// Plural returns a count with a noun, adding an s for anything but one.
func Plural(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return strconv.Itoa(n) + " " + noun
}
