// Package digest composes the daily summary of the previous 24 hours.
package digest

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/mmrzaf/raedar/internal/clock"
	"github.com/mmrzaf/raedar/internal/config"
	"github.com/mmrzaf/raedar/internal/discovery"
	"github.com/mmrzaf/raedar/internal/humanize"
	"github.com/mmrzaf/raedar/internal/store"
)

// Composer builds the daily digest.
type Composer struct {
	store  *store.Store
	cfg    *config.Config
	logger *slog.Logger
	clock  clock.Clock
}

// New returns a digest composer.
func New(st *store.Store, cfg *config.Config, logger *slog.Logger, clock clock.Clock) *Composer {
	return &Composer{store: st, cfg: cfg, logger: logger, clock: clock}
}

// Text composes the digest of the previous 24 hours.
func (c *Composer) Text(ctx context.Context) (string, error) {
	now := c.clock.Now()
	location := c.cfg.Location
	// The digest runs on the hour, before the hourly rollup at :05, so roll
	// up the complete hours first; otherwise the last hour before the cutoff
	// is still missing from the hourly tables.
	if _, err := c.store.Rollup(ctx, now, location, c.cfg.Retention.Minute); err != nil {
		return "", fmt.Errorf("roll up hours for the digest: %w", err)
	}
	from := now.Add(-24 * time.Hour)
	var lines []string
	lines = append(lines, fmt.Sprintf("Raedar digest — %s — %s", c.cfg.HostName, now.In(location).Format("2006-01-02")))

	incidents, err := c.store.Incidents(ctx, from, now)
	if err != nil {
		return "", err
	}
	open, err := c.store.OpenIncidents(ctx)
	if err != nil {
		return "", err
	}
	lines = append(lines, c.headline(incidents, open))
	if len(open) > 0 {
		lines = append(lines, "Open incidents:")
		for _, incident := range sortedIncidents(open) {
			lines = append(lines, fmt.Sprintf("  • %s · %s since %s", discovery.IncidentName(incident, c.cfg.SubjectNames), incident.Summary,
				sinceText(incident.OpenedAt.In(location), now)))
		}
	}
	if len(incidents) > 0 {
		lines = append(lines, "Incidents of the last 24 hours:")
		for _, entry := range groupIncidents(incidents, now) {
			lines = append(lines, fmt.Sprintf("  %s: %d (longest %s)", entry.rule, entry.count, humanize.Duration(entry.longest)))
		}
	}

	deploys, err := c.store.Events(ctx, store.EventDeploy, from, now)
	if err != nil {
		return "", err
	}
	if len(deploys) > 0 {
		lines = append(lines, "Deploys:")
		counts := make(map[string]int)
		for _, event := range deploys {
			counts[event.Subject]++
		}
		for _, name := range sortedKeys(counts) {
			lines = append(lines, fmt.Sprintf("  %s: %d", name, counts[name]))
		}
	}

	dayFrom, dayPreviousFrom, dayTo := appDayWindow(now, location)
	today, err := c.store.AppDayStats(ctx, dayFrom, dayTo)
	if err != nil {
		return "", err
	}
	yesterday, err := c.store.AppDayStats(ctx, dayPreviousFrom, dayFrom)
	if err != nil {
		return "", err
	}
	lines = append(lines, appLines(today, yesterday)...)

	disks, err := c.store.DiskSamples(ctx, from)
	if err != nil {
		return "", err
	}
	lines = append(lines, diskLines(disks, now)...)

	usage, err := c.store.DockerDiskLatest(ctx)
	if err != nil {
		return "", err
	}
	if usage != nil && usage.ImagesReclaimableBytes > 0 {
		lines = append(lines, "Docker disk usage:", "  "+humanize.Bytes(usage.ImagesReclaimableBytes)+" reclaimable")
	}

	certs, err := c.store.Certs(ctx)
	if err != nil {
		return "", err
	}
	lines = append(lines, certLines(certs, now)...)

	units, err := c.store.Units(ctx)
	if err != nil {
		return "", err
	}
	lines = append(lines, unitLines(units)...)
	return strings.Join(lines, "\n"), nil
}

// appDayWindow returns the 24 complete local hours before the current local
// hour, and the 24 hours before them. Hourly rows start on local hour
// boundaries, so the digest cuts its comparison at the same boundary instead
// of a fractional timestamp in the current hour.
func appDayWindow(now time.Time, location *time.Location) (from, previousFrom, to time.Time) {
	to = store.TruncateLocalHour(now, location)
	from = to.Add(-24 * time.Hour)
	previousFrom = from.Add(-24 * time.Hour)
	return from, previousFrom, to
}

// headline returns the first line of the digest.
func (c *Composer) headline(incidents []store.Incident, open map[store.IncidentKey]store.Incident) string {
	if len(incidents) == 0 && len(open) == 0 {
		return "All quiet."
	}
	if len(incidents) == 0 {
		return fmt.Sprintf("No new incidents; %d still open.", len(open))
	}
	return fmt.Sprintf("%s in the last 24 hours, %d still open.", humanize.Plural(len(incidents), "incident"), len(open))
}

// incidentGroup is the incidents of one rule.
type incidentGroup struct {
	rule    string
	count   int
	longest time.Duration
}

// groupIncidents groups incidents by rule.
func groupIncidents(incidents []store.Incident, now time.Time) []incidentGroup {
	groups := make(map[string]*incidentGroup)
	var order []string
	for _, incident := range incidents {
		group := groups[incident.Rule]
		if group == nil {
			group = &incidentGroup{rule: incident.Rule}
			groups[incident.Rule] = group
			order = append(order, incident.Rule)
		}
		group.count++
		if length := incidentLength(incident, now); length > group.longest {
			group.longest = length
		}
	}
	sort.Strings(order)
	entries := make([]incidentGroup, 0, len(order))
	for _, rule := range order {
		entries = append(entries, *groups[rule])
	}
	return entries
}

// sinceText returns the time of day an incident opened, with the date once it
// has been open for a day.
func sinceText(openedAt, now time.Time) string {
	if now.Sub(openedAt) >= 24*time.Hour {
		return openedAt.Format("Mon 02 Jan 15:04")
	}
	return openedAt.Format("15:04")
}

// incidentLength returns how long an incident lasted, up to now while it is
// open.
func incidentLength(incident store.Incident, now time.Time) time.Duration {
	if incident.ResolvedAt == nil {
		return now.Sub(incident.OpenedAt)
	}
	return incident.ResolvedAt.Sub(incident.OpenedAt)
}

// appLines returns the app section of the digest.
func appLines(today, yesterday []store.AppDayStats) []string {
	yesterdayStats := make(map[int64]store.AppDayStats, len(yesterday))
	for _, stats := range yesterday {
		yesterdayStats[stats.AppID] = stats
	}
	type entry struct {
		stats store.AppDayStats
		p95   float64
	}
	entries := make([]entry, 0, len(today))
	for _, stats := range today {
		p95, _ := stats.Latency.Percentile(95)
		entries = append(entries, entry{stats: stats, p95: p95})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].stats.Requests > entries[j].stats.Requests })
	var lines []string
	selected := 0
	for _, item := range entries {
		interesting := item.stats.Requests > 0 && item.stats.S5xx*100 >= item.stats.Requests
		if previous, ok := yesterdayStats[item.stats.AppID]; ok && item.stats.Requests > 0 && previous.Requests > 0 {
			p95, _ := previous.Latency.Percentile(95)
			if p95 > 0 && item.p95 > 1.5*p95 {
				interesting = true
			}
		}
		if selected >= 5 && !interesting {
			continue
		}
		selected++
		rate := 0.0
		if item.stats.Requests > 0 {
			rate = 100 * float64(item.stats.S5xx) / float64(item.stats.Requests)
		}
		lines = append(lines, fmt.Sprintf("  %s: %s requests, %.1f%% errors, p95 %.0f ms",
			item.stats.Name, humanize.Count(item.stats.Requests), rate, item.p95))
	}
	if len(lines) == 0 {
		return nil
	}
	return append([]string{"Apps:"}, lines...)
}

// diskLines returns the filesystem section of the digest.
func diskLines(disks map[string][]store.DiskMinute, now time.Time) []string {
	names := make([]string, 0, len(disks))
	for name := range disks {
		names = append(names, name)
	}
	sort.Strings(names)
	var lines []string
	for _, name := range names {
		samples := disks[name]
		if len(samples) == 0 {
			continue
		}
		first, latest := samples[0], samples[len(samples)-1]
		total := latest.UsedBytes + latest.AvailBytes
		if total <= 0 {
			continue
		}
		usage := 100 * float64(latest.UsedBytes) / float64(total)
		line := fmt.Sprintf("  %s: %.0f%% used", name, usage)
		growth := latest.UsedBytes - first.UsedBytes
		switch {
		case growth > 0:
			line += fmt.Sprintf(" (+%s in 24 h)", humanize.Bytes(growth))
		case growth < 0:
			line += fmt.Sprintf(" (−%s in 24 h)", humanize.Bytes(-growth))
		}
		if growth > 0 {
			hours := latest.TS.Sub(first.TS).Hours()
			if hours > 0 {
				perHour := float64(growth) / hours
				days := float64(latest.AvailBytes) / perHour / 24
				if days >= 0 && days < 3650 {
					line += ", full in about " + humanize.Plural(int(math.Round(max(days, 1))), "day")
				}
			}
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return nil
	}
	return append([]string{"Filesystems:"}, lines...)
}

// certLines returns the certificate section of the digest.
func certLines(certs []store.Cert, now time.Time) []string {
	var lines []string
	for _, cert := range certs {
		if cert.NotAfter == nil {
			continue
		}
		days := cert.NotAfter.Sub(now).Hours() / 24
		if days > 30 {
			continue
		}
		if days < 0 {
			lines = append(lines, "  "+cert.Domain+": expired")
			continue
		}
		lines = append(lines, "  "+cert.Domain+": expires in "+humanize.Plural(int(days), "day"))
	}
	if len(lines) == 0 {
		return nil
	}
	return append([]string{"Certificates:"}, lines...)
}

// unitLines returns the failed-unit section of the digest.
func unitLines(units []store.Unit) []string {
	var lines []string
	for _, unit := range units {
		if unit.ActiveState != "failed" {
			continue
		}
		line := "  " + unit.Name
		if unit.Result != "" {
			line += " (" + unit.Result + ")"
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return nil
	}
	return append([]string{"Failed units:"}, lines...)
}

// sortedIncidents returns the open incidents ordered by severity and time.
func sortedIncidents(open map[store.IncidentKey]store.Incident) []store.Incident {
	incidents := make([]store.Incident, 0, len(open))
	for _, incident := range open {
		incidents = append(incidents, incident)
	}
	sort.Slice(incidents, func(i, j int) bool {
		if incidents[i].Severity != incidents[j].Severity {
			return incidents[i].Severity == store.SeverityCritical
		}
		return incidents[i].OpenedAt.Before(incidents[j].OpenedAt)
	})
	return incidents
}

// sortedKeys returns the keys of a map in order.
func sortedKeys(values map[string]int) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
