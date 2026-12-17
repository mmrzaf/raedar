package web

import (
	"time"

	"github.com/mmrzaf/raedar/internal/store"
)

// The alerts column's bounds: the newest resolved incidents of the last 30
// days, silences and deliveries. The column is refreshed with the screen, so
// it holds what a reader scans, not the whole history.
const (
	sideHistory  = 30 * 24 * time.Hour
	sideLimit    = 50
	sideSilences = 50
)

// resolvedView is one resolved incident of the alerts column.
type resolvedView struct {
	ID       int64
	Rule     string
	Subject  string
	App      string
	Severity store.Severity
	Summary  string
	OpenedAt time.Time
	// Duration is how long it lasted.
	Duration time.Duration
}

// sideView is the data of the alerts column below the attention list, which
// holds the open incidents.
type sideView struct {
	Incidents  []resolvedView
	Silences   []silenceView
	Active     int
	Deliveries []store.DeliveryRow
	Error      string
	// Limit is how many incidents and deliveries the column holds at most.
	Limit int
}
