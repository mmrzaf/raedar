package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/mmrzaf/raedar/internal/config"
	"github.com/mmrzaf/raedar/internal/discovery"
	"github.com/mmrzaf/raedar/internal/humanize"
	"github.com/mmrzaf/raedar/internal/source/probe"
	"github.com/mmrzaf/raedar/internal/store"
)

// pageData is the common data of every page.
type pageData struct {
	Title    string
	HostName string
	Now      time.Time
	Version  string
	Location *time.Location
}

// page returns the common data of a page.
func (s *Server) page(title string, now time.Time) pageData {
	return pageData{Title: title, HostName: s.cfg.HostName, Now: now, Version: s.version, Location: s.cfg.Location}
}

// appChartsView is the data of the Now view of an app panel.
type appChartsView struct {
	App        *appDetail
	Range      rangeView
	Paths      []pathView
	Events     []eventView
	Containers []containerView
	// Checks are the active availability checks of the app's routes; nil when
	// the feature is off.
	Checks []checkView
}

// checkView is the active availability check of one route. It is synthetic:
// it says nothing about real user requests.
type checkView struct {
	Route string
	// Target is what is requested; empty when the route is not checked.
	Target string
	// NotChecked is why the route is not checked.
	NotChecked string
	// State is healthy, unhealthy, unreachable or unknown.
	State string
	// LastResult is the outcome of the newest single check; it can differ
	// from State while the verdict waits for more evidence.
	LastResult  string
	Since       time.Time
	LastChecked time.Time
	Status      int
	LatencyMS   int
	Error       string
	// Availability is the share of healthy checks in the range.
	Availability float64
	Checks       int64
}

// appDetail is the app header.
type appDetail struct {
	Name       string
	Status     appHealth
	Domains    []domainStatus
	Containers []containerView
}

// domainStatus is one domain with its certificate status.
type domainStatus struct {
	Name string
	// Cert is the latest check of the domain's certificate, nil before the
	// first check.
	Cert *certView
}

// containerView is one container row.
type containerView struct {
	SlotID  int64
	Slot    string
	Name    string
	Image   string
	State   string
	Health  string
	Uptime  time.Duration
	Crashes int
	// CPU is in millicores; nil while it is unknown.
	CPU    *float64
	Memory int64
	ID     string
}

// rangeView is the selected time range.
type rangeView struct {
	From   time.Time
	To     time.Time
	Preset string
}

// aboutPageData is the data of the about page.
type aboutPageData struct {
	pageData
	Uptime   time.Duration
	Settings []setting
	Notify   notifyView
	Sources  []sourceStateView
	Tables   []store.TableSize
}

// notifyView is the read-only notification configuration.
type notifyView struct {
	// Channels are the channel states in a fixed order.
	Channels []channelView
	// Warning and Critical are the routing lists.
	Warning, Critical string
	// Digest describes the daily digest.
	Digest string
	// Proxy describes the outbound proxy and its scope.
	Proxy string
}

// channelView is one notification channel on the About page.
type channelView struct {
	// Name is the channel name.
	Name string
	// Configured reports whether the channel has its settings.
	Configured bool
	// Route is proxy or direct when it is configured.
	Route string
}

// setting is one configuration value with secrets masked.
type setting struct {
	Name  string
	Value string
}

// sourceStateView is one source with its position.
type sourceStateView struct {
	Name      string
	Status    string
	LastError string
	Position  string
	Since     time.Time
}

// appChartsData gathers the charts view of an app: its charts, containers,
// checks, paths and events over the selected range.
func (s *Server) appChartsData(request *http.Request, app *discovery.App, timeRange rangeView) (map[string]any, error) {
	now := s.clock.Now()
	certs, err := s.certViews(request.Context(), now)
	if err != nil {
		return nil, fmt.Errorf("read the certificates: %w", err)
	}
	certByDomain := make(map[string]*certView, len(certs))
	for i := range certs {
		certByDomain[certs[i].Domain] = &certs[i]
	}
	incidents, err := s.store.OpenIncidents(request.Context())
	if err != nil {
		return nil, fmt.Errorf("read the open incidents: %w", err)
	}
	detail := &appDetail{Name: app.Name, Status: appStatus(incidents, app)}
	var domains []string
	for _, route := range appRoutes(app) {
		domains = append(domains, route.Domains...)
	}
	sort.Strings(domains)
	for _, domain := range dedupe(domains) {
		detail.Domains = append(detail.Domains, domainStatus{Name: domain, Cert: certByDomain[domain]})
	}
	slotSamples, err := s.store.SlotSamples(request.Context(), now.Add(-10*time.Minute))
	if err != nil {
		return nil, fmt.Errorf("read the container samples: %w", err)
	}
	crashes, err := s.store.Events(request.Context(), store.EventCrashed, timeRange.From, timeRange.To)
	if err != nil {
		return nil, fmt.Errorf("read the crash events: %w", err)
	}
	for _, slot := range app.Slots {
		view := containerView{SlotID: slot.ID, Slot: slot.Key}
		if slot.Container != nil {
			view.ID = slot.Container.ID
			view.Name = slot.Container.Name
			view.Image = slot.Container.ImageRef
			view.State = slot.Container.State
			view.Health = slot.Container.Health
			if !slot.Container.StartedAt.IsZero() {
				view.Uptime = now.Sub(slot.Container.StartedAt)
			}
		}
		for _, event := range crashes {
			if event.SlotID != nil && *event.SlotID == slot.ID {
				view.Crashes++
			}
		}
		if sample, ok := slotSamples[slot.ID]; ok {
			if sample.CPUMillicores != nil {
				view.CPU = new(float64(*sample.CPUMillicores))
			}
			view.Memory = sample.MemBytes
		}
		detail.Containers = append(detail.Containers, view)
	}
	paths, err := s.paths(request.Context(), appRoutes(app), timeRange.From, timeRange.To)
	if err != nil {
		return nil, fmt.Errorf("read the paths: %w", err)
	}
	events, err := s.eventsForApp(request, app.ID, timeRange)
	if err != nil {
		return nil, fmt.Errorf("read the events: %w", err)
	}
	checks, err := s.checkViews(request.Context(), app, timeRange)
	if err != nil {
		return nil, fmt.Errorf("read the availability checks: %w", err)
	}
	return map[string]any{
		"App":  detail,
		"Data": appChartsView{App: detail, Range: timeRange, Paths: paths, Events: events, Containers: detail.Containers, Checks: checks},
	}, nil
}

// hostChartsData gathers the charts view of the host: its charts, Docker
// disk, systemd units and certificates.
func (s *Server) hostChartsData(request *http.Request, timeRange rangeView) (map[string]any, error) {
	now := s.clock.Now()
	host, err := s.hostView(request.Context(), now)
	if err != nil {
		return nil, fmt.Errorf("read the host: %w", err)
	}
	units, err := s.unitViews(request.Context())
	if err != nil {
		return nil, fmt.Errorf("read the units: %w", err)
	}
	certs, err := s.certViews(request.Context(), now)
	if err != nil {
		return nil, fmt.Errorf("read the certificates: %w", err)
	}
	all, err := s.eventsForApp(request, 0, timeRange)
	if err != nil {
		return nil, fmt.Errorf("read the events: %w", err)
	}
	// The host's events are the ones of no app: units, certificates, sources.
	var events []eventView
	for _, event := range all {
		if event.App == "" {
			events = append(events, event)
		}
	}
	sources, err := s.sourceList(request.Context())
	if err != nil {
		return nil, fmt.Errorf("read the sources: %w", err)
	}
	return map[string]any{"Host": host, "Units": units, "UnitsRead": unitsRead(sources), "Certs": certs, "Range": timeRange, "Events": events}, nil
}

// aboutPage renders the about page.
func (s *Server) aboutPage(w http.ResponseWriter, request *http.Request) {
	sizes, err := s.store.TableSizes(request.Context())
	if err != nil {
		http.Error(w, "cannot read the table sizes", http.StatusInternalServerError)
		return
	}
	states, err := s.store.SourceStates(request.Context())
	if err != nil {
		http.Error(w, "cannot read the source states", http.StatusInternalServerError)
		return
	}
	var sources []sourceStateView
	for _, state := range states {
		view := sourceStateView{Name: state.Source, Status: state.Status, Since: state.Since}
		if state.LastError != nil {
			view.LastError = *state.LastError
		}
		if len(state.Position) > 0 {
			view.Position = string(state.Position)
		}
		sources = append(sources, view)
	}
	s.render(w, "about.html", map[string]any{
		"Page": s.page("About", s.clock.Now()),
		"Data": aboutPageData{Uptime: s.clock.Now().Sub(s.startedAt), Settings: s.settings(),
			Notify: s.notificationView(), Sources: sources, Tables: sizes},
	})
}

// notificationView describes the notification configuration without its
// secrets.
func (s *Server) notificationView() notifyView {
	view := notifyView{
		Warning:  channelList(s.cfg.Notify.WarningChannels),
		Critical: "all configured",
		Digest:   "disabled",
	}
	if s.cfg.Notify.CriticalChannels != nil {
		view.Critical = channelList(s.cfg.Notify.CriticalChannels)
	}
	if s.cfg.Notify.DigestAt != nil {
		view.Digest = fmt.Sprintf("%02d:%02d to %s", s.cfg.Notify.DigestAt.Hour,
			s.cfg.Notify.DigestAt.Minute, strings.Join(s.cfg.Notify.DigestChannels, ", "))
	}
	switch {
	case s.cfg.Notify.OutboundProxy == "":
		view.Proxy = "none"
	case len(s.cfg.Notify.ProxyFor) == 0:
		view.Proxy = maskURL(s.cfg.Notify.OutboundProxy) + " (all requests)"
	default:
		view.Proxy = maskURL(s.cfg.Notify.OutboundProxy) + " (" + strings.Join(s.cfg.Notify.ProxyFor, ", ") + ")"
	}
	channels := []struct {
		name       string
		target     string
		configured bool
	}{
		{"telegram", config.ProxyTargetTelegram, s.cfg.Notify.Telegram.Token != "" && len(s.cfg.Notify.Telegram.ChatIDs) > 0},
		{"sms", config.ProxyTargetSMS, s.cfg.Notify.SMS.HTTP.URL != "" && len(s.cfg.Notify.SMS.To) > 0},
		{"webhook", config.ProxyTargetWebhook, s.cfg.Notify.Webhook.URL != ""},
	}
	for _, channel := range channels {
		entry := channelView{Name: channel.name, Configured: channel.configured, Route: "direct"}
		if s.cfg.UsesProxy(channel.target) {
			entry.Route = "proxy"
		}
		view.Channels = append(view.Channels, entry)
	}
	return view
}

// channelList names the channels of one kind of message.
func channelList(channels []string) string {
	if len(channels) == 0 {
		return "none"
	}
	return strings.Join(channels, ", ")
}

// rangePresets returns the documented time range presets.
func rangePresets() []struct{ Name, Value string } {
	return []struct{ Name, Value string }{
		{"1 h", "1h"}, {"6 h", "6h"}, {"24 h", "24h"}, {"7 d", "7d"}, {"14 d", "14d"}, {"90 d", "90d"},
	}
}

// rangeFromQuery returns the selected range, defaulting to the last six hours.
func (s *Server) rangeFromQuery(request *http.Request) rangeView {
	now := s.clock.Now()
	query := request.URL.Query()
	from, okFrom := parseTime(query.Get("from"))
	to, okTo := parseTime(query.Get("to"))
	if okFrom && okTo && to.After(from) {
		return rangeView{From: from, To: to, Preset: "custom"}
	}
	preset := query.Get("range")
	length := 6 * time.Hour
	switch preset {
	case "1h":
		length = time.Hour
	case "6h", "":
		length = 6 * time.Hour
		preset = "6h"
	case "24h":
		length = 24 * time.Hour
	case "7d":
		length = 7 * 24 * time.Hour
	case "14d":
		length = 14 * 24 * time.Hour
	case "90d":
		length = 90 * 24 * time.Hour
	}
	return rangeView{From: now.Add(-length), To: now, Preset: preset}
}

// sortedKeys returns the keys of a map in order.
func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// decodeJSON decodes a JSON value.
func decodeJSON(data []byte, value any) error {
	return json.Unmarshal(data, value)
}

// render writes one page. A template error becomes a 500 instead of a
// half-written page.
func (s *Server) render(w http.ResponseWriter, name string, data map[string]any) {
	s.renderStatus(w, name, data, http.StatusOK)
}

// renderStatus renders a page with an explicit status. Headers are set
// before WriteHeader so the content type is not lost.
func (s *Server) renderStatus(w http.ResponseWriter, name string, data map[string]any, status int) {
	var page bytes.Buffer
	if err := s.templates.ExecuteTemplate(&page, name, data); err != nil {
		s.logger.Error("render page", "page", name, "error", err)
		http.Error(w, "cannot render the page", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	w.Write(page.Bytes())
}

// settings returns the effective configuration with secrets masked.
func (s *Server) settings() []setting {
	cfg := s.cfg
	mask := func(value string) string {
		if value == "" {
			return ""
		}
		return hidden
	}
	settings := []setting{
		{"RAEDAR_DATABASE_URL", maskURL(cfg.DatabaseURL)},
		{"RAEDAR_LISTEN", cfg.Listen},
		{"RAEDAR_PUBLIC_URL", cfg.PublicURL},
		{"RAEDAR_HOST_NAME", cfg.HostName},
		{"RAEDAR_TZ", cfg.Location.String()},
		{"RAEDAR_LOG_LEVEL", cfg.LogLevel.String()},
		{"RAEDAR_DOCKER_HOST", cfg.Docker.Host},
		{"RAEDAR_ACCESSLOG_PATH", cfg.Docker.AccessLogPath},
		{"RAEDAR_HOST_ROOT", cfg.Host.Root},
		{"RAEDAR_SYSTEMD", string(cfg.Host.Systemd)},
		{"RAEDAR_TELEGRAM_TOKEN", mask(cfg.Notify.Telegram.Token)},
		{"RAEDAR_SMS_FROM", cfg.Notify.SMS.From},
		{"RAEDAR_SMS_HTTP_API_KEY", mask(cfg.Notify.SMS.HTTP.APIKey)},
		{"RAEDAR_WEBHOOK_SECRET", mask(cfg.Notify.Webhook.Secret)},
		{"RAEDAR_HEARTBEAT_RECEIVE_TOKEN", mask(cfg.Heartbeat.ReceiveToken)},
		{"RAEDAR_RETENTION_MINUTE", humanize.Duration(cfg.Retention.Minute)},
		{"RAEDAR_RETENTION_HOUR", humanize.Duration(cfg.Retention.Hour)},
	}
	return settings
}

// hidden replaces a secret on the About page.
const hidden = "••••••"

// passwordSetting matches the password settings of a connection string: a
// query parameter of a URL, or a pair of the keyword form, where the value may
// be quoted and may escape characters with a backslash.
var passwordSetting = regexp.MustCompile(`(?i)((?:^|[?&\s])(?:ssl)?password\s*=\s*)(?:'(?:\\.|[^'\\])*'|(?:\\.|[^\s&])+)`)

// maskURL hides the passwords of a URL or of a PostgreSQL connection string in
// the keyword form.
func maskURL(value string) string {
	value = passwordSetting.ReplaceAllString(value, "${1}"+hidden)
	scheme, rest, found := strings.Cut(value, "://")
	if !found {
		return value
	}
	// The password may contain an @ of its own, so the last one ends it.
	at := strings.LastIndexByte(rest, '@')
	if at < 0 {
		return value
	}
	user, _, found := strings.Cut(rest[:at], ":")
	if !found {
		return value
	}
	return scheme + "://" + user + ":" + hidden + rest[at:]
}

// checkViews returns the active check of every HTTP route of an app, or nil
// when active checks are off. Routes that cannot be checked are listed with
// the reason, so a missing history is explained.
func (s *Server) checkViews(ctx context.Context, app *discovery.App, r rangeView) ([]checkView, error) {
	if !s.cfg.Probe.Enabled {
		return nil, nil
	}
	states, err := s.store.ProbeStates(ctx)
	if err != nil {
		return nil, err
	}
	window := store.Range{From: r.From, To: r.To}
	source, _ := store.Resolution(window, s.cfg.Retention.Minute, s.clock.Now())
	var views []checkView
	for _, name := range sortedKeys(app.Routes) {
		route := app.Routes[name]
		if route.Kind != "http" || discovery.IsCatchAllRoute(name) {
			continue
		}
		view := checkView{Route: name, State: store.ProbeUnknown}
		target, reason := probe.Plan(route, s.cfg.Probe.Path)
		if reason != "" {
			view.NotChecked = reason
			views = append(views, view)
			continue
		}
		view.Target = target.String()
		if state, ok := states[route.ID]; ok {
			view.State, view.LastResult, view.Since, view.LastChecked, view.Error = state.State, state.LastResult, state.Since, state.LastChecked, state.Error
			if state.StatusCode != nil {
				view.Status = *state.StatusCode
			}
			if state.LatencyMS != nil {
				view.LatencyMS = *state.LatencyMS
			}
		}
		total, err := s.store.ProbeAvailability(ctx, []int64{route.ID}, window, source)
		if err != nil {
			return nil, err
		}
		view.Checks = total.Checks
		view.Availability, _ = total.Percent()
		views = append(views, view)
	}
	return views, nil
}
