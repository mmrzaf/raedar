package rules

import (
	"math"
	"slices"
	"sort"
	"time"

	"github.com/mmrzaf/raedar/internal/config"
	"github.com/mmrzaf/raedar/internal/source/systemd"
	"github.com/mmrzaf/raedar/internal/source/tlscheck"
	"github.com/mmrzaf/raedar/internal/sourcestatus"
	"github.com/mmrzaf/raedar/internal/store"
)

// hostSampleMaxAge is how old the newest host sample may be before the memory
// rule stops trusting it. The host collector writes one sample every minute.
const hostSampleMaxAge = 3 * time.Minute

// maxForecastDays clamps a projection so a tiny growth rate cannot produce an
// overflowing or non-finite duration.
const maxForecastDays = 365 * 100

// hostReadings evaluates the host rules.
func (e *Engine) hostReadings(now time.Time, s *snapshot) []reading {
	var readings []reading
	disks := make([]string, 0, len(s.disks))
	for disk := range s.disks {
		disks = append(disks, disk)
	}
	sort.Strings(disks)
	critical := make(map[string]bool)
	for _, name := range disks {
		samples := s.disks[name]
		if len(samples) == 0 {
			continue
		}
		latest := samples[len(samples)-1]
		usage := diskUsage(latest)
		growth, growthKnown := diskGrowthPerDay(samples)
		disk := diskReading(RuleHostDisk, name, usage, latest, growth, growthKnown, e.cfg, s.open, "filesystem almost full")
		readings = append(readings, disk)
		inodes := inodeUsage(latest)
		readings = append(readings, diskReading(RuleHostInodes, name, inodes, latest, growth, growthKnown, e.cfg, s.open, "inodes almost full"))
		if disk.severity == store.SeverityCritical {
			critical[name] = true
		}
		forecast, ok := e.forecastReading(name, samples, e.cfg, s.open)
		if !ok {
			continue
		}
		// The forecast stays quiet while the filesystem is critical, unless it
		// is open and has to be able to resolve.
		if critical[name] {
			if _, open := s.open[store.IncidentKey{Rule: RuleHostDiskForecast, Subject: name}]; !open {
				continue
			}
		}
		readings = append(readings, forecast)
	}
	memory := reading{
		rule:         RuleHostMemory,
		subject:      e.cfg.HostName,
		severity:     store.SeverityWarning,
		alerts:       true,
		openAfter:    hostMemoryOpenAfter,
		resolveAfter: e.cfg.Rules.ResolveAfter,
		summary:      "available memory low",
	}
	if s.host == nil || s.host.MemTotal <= 0 || now.Sub(s.host.TS) > hostSampleMaxAge {
		memory.unknown = true
	} else {
		available := 100 * float64(s.host.MemAvailable) / float64(s.host.MemTotal)
		memory.firing = available < float64(e.cfg.Rules.HostMemoryMinAvailable)
		memory.details = map[string]any{
			"available_percent": available,
			"available_bytes":   s.host.MemAvailable,
			"total_bytes":       s.host.MemTotal,
			"threshold":         float64(e.cfg.Rules.HostMemoryMinAvailable),
		}
	}
	readings = append(readings, memory)
	return readings
}

// diskMargin is how many points usage must drop below a threshold before the
// incident steps down or resolves, so usage around it does not flap.
const diskMargin = 2

// diskReading evaluates host.disk or host.inodes for one filesystem.
func diskReading(rule, subject string, usage float64, sample store.DiskMinute, growth float64, growthKnown bool, cfg *config.Config, open map[store.IncidentKey]store.Incident, summary string) reading {
	warn := float64(cfg.Rules.DiskWarn)
	crit := float64(cfg.Rules.DiskCrit)
	incident, isOpen := open[store.IncidentKey{Rule: rule, Subject: subject}]
	firing := usage >= warn || isOpen && usage >= warn-diskMargin
	severity := store.SeverityWarning
	if usage >= crit || isOpen && incident.Severity == store.SeverityCritical && usage >= crit-diskMargin {
		severity = store.SeverityCritical
	}
	details := map[string]any{
		"usage":       usage,
		"threshold":   warn,
		"critical":    crit,
		"used_bytes":  sample.UsedBytes,
		"size_bytes":  sample.SizeBytes,
		"avail_bytes": sample.AvailBytes,
	}
	if rule == RuleHostInodes {
		free := sample.Inodes - sample.InodesUsed
		if free < 0 {
			free = 0
		}
		details["inodes_used"] = sample.InodesUsed
		details["inodes_total"] = sample.Inodes
		details["avail_inodes"] = free
	}
	if growthKnown {
		details["growth_bytes_per_day"] = growth
	}
	return reading{
		rule:         rule,
		subject:      subject,
		severity:     severity,
		firing:       firing,
		alerts:       true,
		openSamples:  2,
		resolveAfter: 0,
		summary:      summary,
		details:      details,
	}
}

// diskGrowthPerDay returns the filesystem's growth in bytes per day over the
// sampled history, reporting false when the samples do not span time.
func diskGrowthPerDay(samples []store.DiskMinute) (float64, bool) {
	if len(samples) < 2 {
		return 0, false
	}
	first, latest := samples[0], samples[len(samples)-1]
	hours := latest.TS.Sub(first.TS).Hours()
	if hours <= 0 {
		return 0, false
	}
	return float64(latest.UsedBytes-first.UsedBytes) / hours * 24, true
}

// forecastReading evaluates host.disk_forecast for one filesystem.
func (e *Engine) forecastReading(name string, samples []store.DiskMinute, cfg *config.Config, open map[store.IncidentKey]store.Incident) (reading, bool) {
	if len(samples) < 2 {
		return reading{}, false
	}
	first, latest := samples[0], samples[len(samples)-1]
	hours := latest.TS.Sub(first.TS).Hours()
	if hours < diskForecastMinHistory.Hours() || latest.SizeBytes <= 0 {
		return reading{}, false
	}
	growthPerHour := float64(latest.UsedBytes-first.UsedBytes) / hours
	usage := diskUsage(latest)
	horizon := cfg.Rules.DiskFullWithin
	limit := horizon
	if _, isOpen := open[store.IncidentKey{Rule: RuleHostDiskForecast, Subject: name}]; isOpen {
		limit = horizon * 3 / 2
	}
	projecting := growthPerHour > 0
	var daysUntilFull float64
	if projecting {
		days := float64(latest.AvailBytes) / growthPerHour / 24
		if math.IsNaN(days) || math.IsInf(days, 0) || days > maxForecastDays {
			days = maxForecastDays
		}
		if days < 0 {
			days = 0
		}
		daysUntilFull = days
	}
	firing := usage >= diskForecastMinUsage && projecting && daysUntilFull <= limit.Hours()/24
	details := map[string]any{
		"used_bytes":           latest.UsedBytes,
		"size_bytes":           latest.SizeBytes,
		"avail_bytes":          latest.AvailBytes,
		"usage":                usage,
		"growth_bytes_per_day": growthPerHour * 24,
	}
	if projecting {
		details["days_until_full"] = daysUntilFull
	}
	return reading{
		rule:         RuleHostDiskForecast,
		subject:      name,
		severity:     store.SeverityWarning,
		firing:       firing,
		alerts:       true,
		resolveAfter: 0,
		summary:      "filesystem filling up",
		details:      details,
	}, true
}

// diskUsage returns how full a filesystem is, as df reports it.
func diskUsage(sample store.DiskMinute) float64 {
	total := sample.UsedBytes + sample.AvailBytes
	if total <= 0 {
		return 0
	}
	return 100 * float64(sample.UsedBytes) / float64(total)
}

// inodeUsage returns how many of a filesystem's inodes are used.
func inodeUsage(sample store.DiskMinute) float64 {
	if sample.Inodes <= 0 {
		return 0
	}
	return 100 * float64(sample.InodesUsed) / float64(sample.Inodes)
}

// unitReadings evaluates host.unit_failed for every recorded unit.
func (e *Engine) unitReadings(now time.Time, s *snapshot) []reading {
	readings := make([]reading, 0, len(s.units))
	for _, unit := range s.units {
		severity := store.SeverityWarning
		if systemd.Matches(e.cfg.Host.SystemdCritical, unit.Name) {
			severity = store.SeverityCritical
		}
		details := map[string]any{
			"state":     unit.ActiveState,
			"sub_state": unit.SubState,
			"result":    unit.Result,
		}
		if unit.ExitStatus != nil {
			details["exit_status"] = *unit.ExitStatus
		}
		readings = append(readings, reading{
			rule:         RuleHostUnitFailed,
			subject:      unit.Name,
			severity:     severity,
			firing:       unit.ActiveState == "failed",
			alerts:       true,
			resolveAfter: 0,
			summary:      "unit failed",
			details:      details,
		})
	}
	return readings
}

// certReadings evaluates the certificate rules.
func (e *Engine) certReadings(now time.Time, s *snapshot) []reading {
	readings := make([]reading, 0, 2*len(s.certs))
	for _, cert := range s.certs {
		// A certificate belongs to a route while that route exists. When the
		// route disappears, drop its readings so the incident can resolve
		// instead of lingering until the certificate row is pruned after
		// seven days. A certificate without a route belongs to
		// RAEDAR_TLS_DOMAINS in the same way.
		if cert.RouteID != nil {
			info, ok := s.routes[*cert.RouteID]
			if !ok || e.routeIgnored(info.route.Name) || !slices.Contains(info.route.Domains, cert.Domain) {
				continue
			}
		} else if !slices.Contains(e.cfg.Docker.TLSDomains, cert.Domain) {
			continue
		}
		severity := store.SeverityWarning
		expiring := false
		if cert.NotAfter != nil {
			remaining := cert.NotAfter.Sub(now)
			switch {
			case remaining <= 0, remaining <= e.cfg.Rules.CertCrit:
				severity, expiring = store.SeverityCritical, true
			case remaining <= e.cfg.Rules.CertWarn:
				severity, expiring = store.SeverityWarning, true
			}
		}
		details := map[string]any{
			"status":  cert.Status,
			"issuer":  cert.Issuer,
			"subject": cert.Subject,
		}
		if cert.NotAfter != nil {
			details["not_after"] = cert.NotAfter
			details["days_left"] = cert.NotAfter.Sub(now).Hours() / 24
		}
		if cert.Error != "" {
			details["error"] = cert.Error
		}
		readings = append(readings, reading{
			rule:         RuleCertExpiry,
			subject:      cert.Domain,
			routeID:      cert.RouteID,
			severity:     severity,
			firing:       expiring,
			alerts:       true,
			resolveAfter: 0,
			summary:      "certificate expiring",
			details:      details,
		})
		// A failed check does not tell whether the certificate is right now, so
		// an open incident stays open until a check sees the certificate.
		_, open := s.open[store.IncidentKey{Rule: RuleCertInvalid, Subject: cert.Domain}]
		invalid := cert.Status == tlscheck.StatusDefault || cert.Status == tlscheck.StatusMismatch ||
			cert.Status == tlscheck.StatusError && open
		summary := "certificate does not match the domain"
		switch cert.Status {
		case tlscheck.StatusDefault:
			summary = "Traefik serves its default certificate"
		case tlscheck.StatusMismatch:
			summary = "certificate does not cover the domain"
		}
		readings = append(readings, reading{
			rule:         RuleCertInvalid,
			subject:      cert.Domain,
			routeID:      cert.RouteID,
			severity:     store.SeverityWarning,
			firing:       invalid,
			alerts:       true,
			resolveAfter: 0,
			summary:      summary,
			details:      details,
		})
	}
	return readings
}

// peerReadings evaluates peer.silent for every configured peer. Raedar could
// not hear a peer before it started, so a new incident needs a silent timeout
// since then too; one that is already open waits for the next heartbeat.
func (e *Engine) peerReadings(now time.Time, s *snapshot) []reading {
	last := make(map[string]time.Time, len(s.peers))
	for _, peer := range s.peers {
		last[peer.Name] = peer.LastHeartbeat
	}
	readings := make([]reading, 0, len(e.cfg.Heartbeat.Peers))
	for _, name := range e.cfg.Heartbeat.Peers {
		at, seen := last[name]
		if !seen {
			at = e.startedAt
		}
		_, open := s.open[store.IncidentKey{Rule: RulePeerSilent, Subject: name}]
		listening := now.Sub(e.startedAt) >= e.cfg.Heartbeat.Timeout
		readings = append(readings, reading{
			rule:         RulePeerSilent,
			subject:      name,
			severity:     store.SeverityCritical,
			firing:       open && !seen || now.Sub(at) >= e.cfg.Heartbeat.Timeout && (open || listening),
			alerts:       true,
			resolveAfter: 0,
			summary:      "peer is silent",
			details: map[string]any{
				"last_heartbeat": at,
				"timeout":        e.cfg.Heartbeat.Timeout.String(),
			},
		})
	}
	return readings
}

// sourceReadings evaluates raedar.source for every recorded source and
// notification channel.
func (e *Engine) sourceReadings(now time.Time, s *snapshot) []reading {
	readings := make([]reading, 0, len(s.sources))
	for _, state := range s.sources {
		details := map[string]any{"status": state.Status, "since": state.Since}
		if state.LastError != nil {
			details["error"] = *state.LastError
		}
		summary := "source failed"
		if sourcestatus.IsChannel(state.Source) {
			summary = "cannot be reached"
		}
		readings = append(readings, reading{
			rule:         RuleSourceFailed,
			subject:      state.Source,
			severity:     store.SeverityWarning,
			firing:       state.Status != store.StatusOK && now.Sub(state.Since) >= sourceFailedAfter,
			alerts:       true,
			resolveAfter: 0,
			summary:      summary,
			details:      details,
		})
	}
	return readings
}
