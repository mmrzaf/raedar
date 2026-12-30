package notify

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/mmrzaf/raedar/internal/config"
	"github.com/mmrzaf/raedar/internal/discovery"
	"github.com/mmrzaf/raedar/internal/humanize"
	"github.com/mmrzaf/raedar/internal/sourcestatus"
	"github.com/mmrzaf/raedar/internal/store"
)

// Severity indicators.
const (
	emojiCritical = "🔴"
	emojiWarning  = "🟠"
	emojiResolved = "✅"
)

// maxSMS is the longest SMS message.
const maxSMS = 160

// maxTelegram is the longest Telegram message, in UTF-16 code units.
const maxTelegram = 4096

// maxGroup is the number of incidents one message lists.
const maxGroup = 5

// group is the incidents of one kind of change that are sent together.
type group struct {
	// kind is what the group announces.
	kind store.DeliveryKind
	// incidents are the incidents in the group.
	incidents []store.Incident
	// reopened marks the incidents that opened again.
	reopened map[int64]bool
}

// sorted returns the incidents ordered by severity, then by opening time.
func (g group) sorted() []store.Incident {
	incidents := slices.Clone(g.incidents)
	slices.SortStableFunc(incidents, func(a, b store.Incident) int {
		if order := cmp.Compare(severityLevel(b.Severity), severityLevel(a.Severity)); order != 0 {
			return order
		}
		return a.OpenedAt.Compare(b.OpenedAt)
	})
	return incidents
}

// document is the webhook JSON body.
type document struct {
	Version   int                `json:"version"`
	Host      string             `json:"host"`
	Kind      string             `json:"kind"`
	SentAt    time.Time          `json:"sent_at"`
	URL       string             `json:"url,omitempty"`
	Text      string             `json:"text,omitempty"`
	Incidents []documentIncident `json:"incidents,omitempty"`
}

// documentIncident is one incident in the webhook body.
type documentIncident struct {
	ID         int64          `json:"id"`
	Rule       string         `json:"rule"`
	Subject    string         `json:"subject"`
	App        string         `json:"app"`
	Severity   store.Severity `json:"severity"`
	OpenedAt   time.Time      `json:"opened_at"`
	ResolvedAt *time.Time     `json:"resolved_at"`
	Reopened   bool           `json:"reopened"`
	Title      string         `json:"title"`
	Summary    string         `json:"summary"`
	Context    []string       `json:"context"`
	Details    map[string]any `json:"details"`
}

// formatter turns incidents into messages.
type formatter struct {
	// host is the host name in messages.
	host string
	// publicURL is the UI's public URL, empty when messages contain no links.
	publicURL string
	// location is the time zone of the displayed times.
	location *time.Location
	// deploys holds the deploy that preceded an incident, by incident ID.
	deploys map[int64]deployContext
	// names renames an incident subject for display.
	names config.SubjectNames
	// now is the time the message is built at.
	now time.Time
}

// subjectName returns the display name of what an incident is about.
func (f formatter) subjectName(incident store.Incident) string {
	return discovery.IncidentName(incident, f.names)
}

// deployContext describes the deploy that preceded an incident.
type deployContext struct {
	app     string
	from    string
	to      string
	minutes int
}

// String returns the deploy as messages show it.
func (d deployContext) String() string {
	return fmt.Sprintf("%d min after deploy %s %s → %s", d.minutes, d.app, d.from, d.to)
}

// imageChange names the two sides of an image change as briefly as they can be
// told apart: the tags of the same image, the IDs of a rebuilt tag, or both
// references.
func imageChange(oldImage, newImage, oldID, newID string) (from, to string) {
	if oldImage == newImage {
		return oldID, newID
	}
	oldName, oldTag := splitImage(oldImage)
	newName, newTag := splitImage(newImage)
	if oldName == newName && oldTag != "" && newTag != "" {
		return oldTag, newTag
	}
	return oldImage, newImage
}

// splitImage separates the tag of an image reference from its name. The colon
// of a registry port is part of the name.
func splitImage(ref string) (name, tag string) {
	if colon := strings.LastIndexByte(ref, ':'); colon > strings.LastIndexByte(ref, '/') {
		return ref[:colon], ref[colon+1:]
	}
	return ref, ""
}

// text returns the Telegram text of a group.
func (f formatter) text(g group) string {
	incidents := g.sorted()
	if len(incidents) > maxGroup {
		incidents = incidents[:maxGroup]
	}
	var blocks []string
	for _, incident := range incidents {
		blocks = append(blocks, f.block(incident, g.kind, g.reopened[incident.ID]))
	}
	if more := len(g.incidents) - len(incidents); more > 0 {
		blocks = append(blocks, fmt.Sprintf("and %d more incidents", more))
	}
	return strings.Join(blocks, "\n\n")
}

// block returns one incident's Telegram block.
func (f formatter) block(incident store.Incident, kind store.DeliveryKind, reopened bool) string {
	header := f.incidentHeader(incident, kind)
	if reopened && kind != store.DeliveryResolved {
		header += " (again)"
	}
	if kind == store.DeliveryResolved {
		return header + " resolved after " + humanize.Duration(incidentDuration(incident))
	}
	var lines []string
	lines = append(lines, header)
	if summary := incidentSummary(incident); summary != "" {
		lines = append(lines, summary)
	}
	since := "since " + f.clock(incident.OpenedAt)
	if deploy, ok := f.deploys[incident.ID]; ok {
		since += " · " + deploy.String()
	}
	lines = append(lines, since)
	lines = append(lines, contextLines(incident)...)
	if action := actionLine(incident); action != "" {
		lines = append(lines, "action: "+action)
	}
	if f.publicURL != "" && incident.ID != 0 {
		lines = append(lines, fmt.Sprintf("%s/?incident=%d", f.publicURL, incident.ID))
	}
	return strings.Join(lines, "\n")
}

// incidentHeader returns the first line of an incident's message.
func (f formatter) incidentHeader(incident store.Incident, kind store.DeliveryKind) string {
	emoji := emojiWarning
	if incident.Severity == store.SeverityCritical {
		emoji = emojiCritical
	}
	if kind == store.DeliveryResolved {
		emoji = emojiResolved
	}
	return fmt.Sprintf("%s %s · %s — %s", emoji, f.host, f.subjectName(incident), incident.Summary)
}

// clock returns a time of day in the configured zone.
func (f formatter) clock(at time.Time) string {
	return at.In(f.location).Format("15:04")
}

// incidentDuration returns how long an incident lasted.
func incidentDuration(incident store.Incident) time.Duration {
	if incident.ResolvedAt == nil {
		return 0
	}
	return incident.ResolvedAt.Sub(incident.OpenedAt)
}

// incidentSummary returns the numeric line of an incident.
func incidentSummary(incident store.Incident) string {
	details := decodeDetails(incident)
	switch incident.Rule {
	case "route.errors":
		line := fmt.Sprintf("%s of requests fail", percent(details["rate"], 1))
		if baseline, ok := number(details["baseline"]); ok && baseline > 0 {
			line += fmt.Sprintf(" (usual at this hour: %s)", percent(details["baseline"], 1))
		}
		return line
	case "route.slow":
		line := fmt.Sprintf("p95 latency %s", milliseconds(details["p95_ms"]))
		if baseline, ok := number(details["baseline_ms"]); ok && baseline > 0 {
			line += fmt.Sprintf(" (usual at this hour: %s)", milliseconds(details["baseline_ms"]))
		}
		return line
	case "probe.failed":
		return probeLine(incident)
	case "route.down":
		requests, _ := number(details["requests"])
		noBackend, _ := number(details["no_backend"])
		line := "requests reached no backend"
		if requests > 0 {
			line = fmt.Sprintf("no backend for %s of requests", percent(noBackend/requests, 0))
		}
		if domains := stringListDetail(incident, "domains"); len(domains) > 0 {
			return strings.Join(domains, ", ") + ": " + line
		}
		return line
	case "container.crashed":
		return exitText(details)
	case "container.restarting":
		crashes, _ := number(details["crashes"])
		return fmt.Sprintf("%d crashes in 10 minutes", int(crashes))
	case "container.stopped":
		return "stopped after a crash, " + exitText(details)
	case "container.unhealthy":
		return "health check is failing"
	case "container.memory":
		return fmt.Sprintf("memory at %s of the limit (%s of %s)",
			percent(details["usage"], 0), bytesText(details["used_bytes"]), bytesText(details["limit_bytes"]))
	case "host.disk":
		line := fmt.Sprintf("%s used", percent(details["usage"], 1))
		if _, ok := number(details["avail_bytes"]); ok {
			line += fmt.Sprintf(" (free %s)", bytesText(details["avail_bytes"]))
		}
		return line
	case "host.inodes":
		line := fmt.Sprintf("%s used", percent(details["usage"], 1))
		if free, ok := number(details["avail_inodes"]); ok {
			line += fmt.Sprintf(" (free %s inodes)", humanize.Count(int64(free)))
		}
		return line
	case "host.disk_forecast":
		if days, ok := number(details["days_until_full"]); ok {
			return fmt.Sprintf("full in about %.1f days (growing %s a day)", days, bytesText(details["growth_bytes_per_day"]))
		}
		return "growing towards a full filesystem"
	case "host.memory":
		return fmt.Sprintf("%s of memory available", percent(details["available_percent"], 1))
	case "host.unit_failed":
		line := "unit failed"
		if result := stringDetail(incident, "result"); result != "" {
			line += ": " + result
		}
		if exit, ok := number(details["exit_status"]); ok {
			line += fmt.Sprintf(", exit status %d", int(exit))
		}
		return line
	case "cert.expiry":
		if days, ok := number(details["days_left"]); ok {
			if days < 0 {
				return "expired"
			}
			return fmt.Sprintf("expires in %d days", int(math.Ceil(days)))
		}
		return "expiring"
	case "cert.invalid":
		if stringDetail(incident, "status") == "default" {
			return "If this host is behind a proxy, this may be expected."
		}
		return "The certificate served does not cover this domain."
	case "peer.silent":
		return "no heartbeat received"
	case "raedar.source":
		if sourcestatus.IsChannel(incident.Subject) {
			return "messages through it do not arrive"
		}
		return "source is failing (" + stringDetail(incident, "status") + ")"
	}
	return ""
}

// contextLines returns the context lines of an incident: what the summary line
// does not say already.
func contextLines(incident store.Incident) []string {
	details := decodeDetails(incident)
	switch incident.Rule {
	case "route.errors":
		var lines []string
		if domains := stringListDetail(incident, "domains"); len(domains) > 0 {
			lines = append(lines, "host: "+strings.Join(domains, ", "))
		}
		if path, ok := details["path"].(string); ok && path != "" {
			lines = append(lines, "most errors: "+path)
		}
		return lines
	case "route.slow":
		var lines []string
		if domains := stringListDetail(incident, "domains"); len(domains) > 0 {
			lines = append(lines, "host: "+strings.Join(domains, ", "))
		}
		if path, ok := details["path"].(string); ok && path != "" {
			lines = append(lines, fmt.Sprintf("slowest: %s (%s)", path, milliseconds(details["path_p95_ms"])))
		}
		return lines
	case "container.restarting":
		return []string{exitText(details)}
	case "host.disk", "host.inodes":
		if growth, ok := number(details["growth_bytes_per_day"]); ok && growth > 0 {
			return []string{fmt.Sprintf("grown %s in 24 hours", bytesText(growth))}
		}
	case "host.disk_forecast":
		if avail, ok := number(details["avail_bytes"]); ok {
			return []string{"free " + bytesText(avail)}
		}
	case "cert.expiry", "cert.invalid":
		var lines []string
		if issuer, ok := details["issuer"].(string); ok && issuer != "" {
			lines = append(lines, "issuer: "+issuer)
		}
		if notAfter, ok := details["not_after"].(string); ok && notAfter != "" {
			lines = append(lines, "expires: "+notAfter)
		}
		return lines
	}
	return nil
}

// exitText describes a container's exit.
func exitText(details map[string]any) string {
	line := "exit code unknown"
	if exit, ok := number(details["exit_code"]); ok {
		line = fmt.Sprintf("exit code %d", int(exit))
	} else if exit, ok := number(details["last_exit_code"]); ok {
		line = fmt.Sprintf("last exit code %d", int(exit))
	}
	if oom, ok := details["oom"].(bool); ok && oom {
		line += ", out of memory"
	}
	return line
}

// smsText returns the one-line SMS of a group.
func (f formatter) smsText(g group) string {
	incidents := g.sorted()
	var text string
	switch len(incidents) {
	case 0:
		return ""
	case 1:
		incident := incidents[0]
		severity := strings.ToUpper(string(incident.Severity))
		name := f.subjectName(incident)
		summary := smsSummary(incident)
		if g.kind == store.DeliveryResolved {
			minutes := int(incidentDuration(incident).Round(time.Minute) / time.Minute)
			text = fmt.Sprintf("RAEDAR %s RESOLVED %s: %s (%d min)", f.host, name, summary, minutes)
		} else {
			text = fmt.Sprintf("RAEDAR %s %s %s: %s since %s", f.host, severity, name, summary, f.clock(incident.OpenedAt))
		}
	default:
		var names []string
		limit := min(len(incidents), 2)
		for _, incident := range incidents[:limit] {
			names = append(names, f.subjectName(incident)+" "+shortRule(incident.Rule))
		}
		if remaining := len(incidents) - limit; remaining > 0 {
			names = append(names, fmt.Sprintf("+%d", remaining))
		}
		// The incidents are sorted, so the first has the highest severity.
		what := strings.ToUpper(string(incidents[0].Severity))
		noun := "problems"
		if g.kind == store.DeliveryResolved {
			what, noun = "RESOLVED", "incidents"
		}
		text = fmt.Sprintf("RAEDAR %s %s %d %s: %s", f.host, what, len(incidents), noun, strings.Join(names, ", "))
	}
	return truncateSMS(text)
}

// smsSummary returns the short SMS phrase of an incident.
func smsSummary(incident store.Incident) string {
	details := decodeDetails(incident)
	switch incident.Rule {
	case "route.errors":
		return fmt.Sprintf("%s of requests fail", percent(details["rate"], 0))
	case "route.slow":
		return fmt.Sprintf("slow p95 %s", milliseconds(details["p95_ms"]))
	case "probe.failed":
		return "check " + stringDetail(incident, "state")
	case "route.down":
		requests, _ := number(details["requests"])
		noBackend, _ := number(details["no_backend"])
		if requests > 0 {
			return fmt.Sprintf("no backend for %s of requests", percent(noBackend/requests, 0))
		}
		return "no backend"
	case "container.crashed":
		return "container crashed (" + exitText(details) + ")"
	case "container.restarting":
		return "container restarting"
	case "container.stopped":
		return "container stopped"
	case "container.unhealthy":
		return "health check failing"
	case "container.memory":
		return fmt.Sprintf("memory at %s", percent(details["usage"], 0))
	case "host.disk":
		return fmt.Sprintf("disk %s full", percent(details["usage"], 0))
	case "host.inodes":
		return fmt.Sprintf("inodes %s used", percent(details["usage"], 0))
	case "host.disk_forecast":
		return "disk filling up"
	case "host.memory":
		return "memory low"
	case "host.unit_failed":
		return "unit failed"
	case "cert.expiry":
		return "certificate expiring"
	case "cert.invalid":
		return "certificate invalid"
	case "peer.silent":
		return "peer silent"
	case "raedar.source":
		if sourcestatus.IsChannel(incident.Subject) {
			return "channel cannot be reached"
		}
		return "source failing"
	}
	return incident.Summary
}

// shortRule returns a one-word label for a rule.
func shortRule(rule string) string {
	switch rule {
	case "probe.failed":
		return "check failed"
	case "route.down":
		return "down"
	case "route.errors":
		return "errors"
	case "route.slow":
		return "slow"
	case "container.crashed":
		return "crash"
	case "container.restarting":
		return "restarting"
	case "container.stopped":
		return "stopped"
	case "container.unhealthy":
		return "unhealthy"
	case "container.memory":
		return "memory"
	case "host.disk":
		return "disk"
	case "host.inodes":
		return "inodes"
	case "host.disk_forecast":
		return "disk"
	case "host.memory":
		return "memory"
	case "host.unit_failed":
		return "failed"
	case "cert.expiry":
		return "certificate"
	case "cert.invalid":
		return "certificate"
	case "peer.silent":
		return "silent"
	case "raedar.source":
		return "source"
	}
	return rule
}

// truncateSMS cuts a message to the SMS length, keeping it valid UTF-8.
func truncateSMS(text string) string {
	if len(text) <= maxSMS {
		return text
	}
	runes := []rune(text)
	for len(string(runes)) > maxSMS {
		runes = runes[:len(runes)-1]
	}
	return string(runes)
}

// truncateTelegram cuts a message to the length Telegram accepts, at the end
// of a line when there is one to cut at.
func truncateTelegram(text string) string {
	const mark = "\n…"
	units, cut, line := 0, 0, 0
	for i, r := range text {
		if units <= maxTelegram-len(mark) {
			cut = i
			if r == '\n' {
				line = i
			}
		}
		units += utf16.RuneLen(r)
	}
	if units <= maxTelegram {
		return text
	}
	if line > 0 {
		cut = line
	}
	return text[:cut] + mark
}

// document returns the webhook body of a group.
func (f formatter) document(g group) []byte {
	body := document{
		Version: 1,
		Host:    f.host,
		Kind:    "incident." + string(g.kind),
		SentAt:  f.now,
	}
	incidents := g.sorted()
	if len(incidents) > maxGroup {
		incidents = incidents[:maxGroup]
	}
	for _, incident := range incidents {
		context := contextLines(incident)
		if deploy, ok := f.deploys[incident.ID]; ok {
			context = append([]string{deploy.String()}, context...)
		}
		body.Incidents = append(body.Incidents, documentIncident{
			ID:         incident.ID,
			Rule:       incident.Rule,
			Subject:    incident.Subject,
			App:        incident.App,
			Severity:   incident.Severity,
			OpenedAt:   incident.OpenedAt,
			ResolvedAt: incident.ResolvedAt,
			Reopened:   g.reopened[incident.ID],
			Title:      incident.Summary,
			Summary:    incidentSummary(incident),
			Context:    context,
			Details:    decodeDetails(incident),
		})
	}
	if len(body.Incidents) > 0 && f.publicURL != "" && body.Incidents[0].ID != 0 {
		body.URL = fmt.Sprintf("%s/?incident=%d", f.publicURL, body.Incidents[0].ID)
	}
	data, err := json.Marshal(body)
	if err != nil {
		return []byte(`{"version":1}`)
	}
	return data
}

// decodeDetails decodes an incident's details.
func decodeDetails(incident store.Incident) map[string]any {
	details := map[string]any{}
	if len(incident.Details) > 0 {
		if err := json.Unmarshal(incident.Details, &details); err != nil {
			return map[string]any{}
		}
	}
	return details
}

// number reads a JSON number from details.
func number(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case int64:
		return float64(typed), true
	case int:
		return float64(typed), true
	case json.Number:
		parsed, err := typed.Float64()
		return parsed, err == nil
	}
	return 0, false
}

// stringDetail returns one string detail of an incident.
func stringDetail(incident store.Incident, key string) string {
	details := decodeDetails(incident)
	value, _ := details[key].(string)
	return value
}

// stringListDetail returns one string-list detail of an incident.
func stringListDetail(incident store.Incident, key string) []string {
	value, ok := decodeDetails(incident)[key]
	if !ok {
		return nil
	}
	switch typed := value.(type) {
	case []string:
		return typed
	case []any:
		values := make([]string, 0, len(typed))
		for _, item := range typed {
			if text, ok := item.(string); ok && text != "" {
				values = append(values, text)
			}
		}
		return values
	}
	return nil
}

// actionLine returns one short instruction for an incident, or an empty
// string when there is nothing useful to say.
func actionLine(incident store.Incident) string {
	switch incident.Rule {
	case "probe.failed":
		return "check the container and Traefik routing behind this route"
	case "route.down":
		return "check the container behind this route"
	case "route.errors":
		return "check the app logs for the most failing path"
	case "route.slow":
		return "check the slowest path, or exclude it with raedar.latency.ignore if it is long-lived"
	case "container.crashed", "container.restarting", "container.stopped":
		return "check the container logs"
	case "container.unhealthy":
		return "check the health check and the app logs"
	case "container.memory":
		return "raise the limit or reduce the app's memory"
	case "host.disk", "host.disk_forecast", "host.inodes":
		return "free space or grow the filesystem"
	case "host.memory":
		return "find the process using the memory"
	case "host.unit_failed":
		return "systemctl status " + incident.Subject
	case "cert.expiry":
		return "renew the certificate"
	case "cert.invalid":
		if stringDetail(incident, "status") == "default" {
			return "add a certificate, or silence this domain if it is proxied"
		}
		return "serve a certificate that covers the domain"
	case "peer.silent":
		return "check the peer's Raedar instance"
	case "raedar.source":
		if sourcestatus.IsChannel(incident.Subject) {
			return "run raedar check, and look at the outbound proxy"
		}
		return "check Raedar's logs and the source"
	}
	return ""
}

// percent formats a fraction as a percentage.
func percent(value any, decimals int) string {
	fraction, ok := number(value)
	if !ok {
		return "0%"
	}
	return strconv.FormatFloat(fraction*100, 'f', decimals, 64) + "%"
}

// milliseconds formats a millisecond value.
func milliseconds(value any) string {
	number, ok := number(value)
	if !ok {
		return "0 ms"
	}
	if number >= 60000 {
		return "over 60 s"
	}
	return fmt.Sprintf("%.0f ms", number)
}

// bytesText formats a byte count from an incident's details.
func bytesText(value any) string {
	count, _ := number(value)
	return humanize.Bytes(int64(count))
}

// probeLine describes a failed active availability check. The check is
// synthetic: the line says so, so it is not mistaken for user traffic.
func probeLine(incident store.Incident) string {
	line := "availability check " + stringDetail(incident, "state")
	if status, ok := number(decodeDetails(incident)["status"]); ok {
		line += fmt.Sprintf(" (HTTP %d)", int(status))
	} else if reason := stringDetail(incident, "error"); reason != "" {
		line += " (" + reason + ")"
	}
	if target := stringDetail(incident, "target"); target != "" {
		line = target + ": " + line
	}
	return line
}
