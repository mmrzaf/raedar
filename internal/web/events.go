package web

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/mmrzaf/raedar/internal/discovery"
	"github.com/mmrzaf/raedar/internal/store"
)

// eventView is one event in a list, with the steps that belong to it.
type eventView struct {
	TS       time.Time
	Kind     store.EventKind
	Severity store.Severity
	// Title is the description without the kind, which the badge shows.
	Title   string
	Subject string
	App     string
	Steps   []eventView
}

// eventViews returns the list rows of events.
func (s *Server) eventViews(model *discovery.Model, events []store.Event) []eventView {
	views := make([]eventView, 0, len(events))
	for _, event := range events {
		view := eventView{TS: event.TS, Kind: event.Kind, Severity: event.Severity,
			Title: displayTitle(event.Kind, event.Title), Subject: s.cfg.SubjectNames.Display(event.Subject)}
		if event.AppID != nil {
			view.App = s.appName(model, *event.AppID)
		}
		if view.App == view.Subject {
			view.Subject = ""
		}
		view.Steps = s.eventViews(model, event.Steps)
		views = append(views, view)
	}
	return views
}

// displayTitle returns an event title without the kind it starts with, so a
// list does not say "deploy" in the badge and again in the text.
func displayTitle(kind store.EventKind, title string) string {
	if title == string(kind) {
		return ""
	}
	if rest, ok := strings.CutPrefix(title, string(kind)+": "); ok {
		return rest
	}
	return title
}

// eventsAPI returns the events and incidents of a range.
func (s *Server) eventsAPI(w http.ResponseWriter, request *http.Request) {
	query := request.URL.Query()
	timeRange, err := seriesRange(query)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	model := s.model.Model()
	var appID int64
	if name := query.Get("app"); name != "" {
		app, ok := model.Apps[name]
		if !ok {
			http.NotFound(w, request)
			return
		}
		appID = app.ID
	}
	kind := query.Get("kind")
	events, err := s.store.AllEvents(request.Context(), timeRange.From, timeRange.To)
	if err != nil {
		http.Error(w, "cannot read the events", http.StatusInternalServerError)
		return
	}
	type eventJSON struct {
		ID       int64           `json:"id"`
		TS       time.Time       `json:"ts"`
		Kind     store.EventKind `json:"kind"`
		Severity store.Severity  `json:"severity"`
		Subject  string          `json:"subject"`
		Title    string          `json:"title"`
		App      string          `json:"app"`
	}
	var items []eventJSON
	for _, event := range events {
		if appID != 0 && (event.AppID == nil || *event.AppID != appID) {
			continue
		}
		if kind != "" && string(event.Kind) != kind {
			continue
		}
		item := eventJSON{ID: event.ID, TS: event.TS, Kind: event.Kind, Severity: event.Severity,
			Subject: s.cfg.SubjectNames.Display(event.Subject), Title: event.Title}
		if event.AppID != nil {
			item.App = s.appName(model, *event.AppID)
		}
		items = append(items, item)
	}
	incidents, err := s.store.Incidents(request.Context(), timeRange.From, timeRange.To)
	if err != nil {
		http.Error(w, "cannot read the incidents", http.StatusInternalServerError)
		return
	}
	type incidentJSON struct {
		ID         int64          `json:"id"`
		Rule       string         `json:"rule"`
		Subject    string         `json:"subject"`
		Severity   store.Severity `json:"severity"`
		OpenedAt   time.Time      `json:"opened_at"`
		ResolvedAt *time.Time     `json:"resolved_at"`
		Summary    string         `json:"summary"`
		App        string         `json:"app"`
	}
	var incidentItems []incidentJSON
	for _, incident := range incidents {
		if appID != 0 && (incident.AppID == nil || *incident.AppID != appID) {
			continue
		}
		if kind != "" && kind != "incident" && kind != incident.Rule {
			continue
		}
		incidentItems = append(incidentItems, incidentJSON{ID: incident.ID, Rule: incident.Rule,
			Subject: s.cfg.SubjectNames.Display(incident.Subject), Severity: incident.Severity, OpenedAt: incident.OpenedAt,
			ResolvedAt: incident.ResolvedAt, Summary: incident.Summary, App: s.incidentApp(incident)})
	}
	writeJSON(w, map[string]any{"events": items, "incidents": incidentItems})
}

// eventKinds returns the kinds present in events, sorted, so the filter offers
// exactly what the range contains.
func eventKinds(events []eventView) []string {
	seen := make(map[string]bool)
	var kinds []string
	for _, event := range events {
		kind := string(event.Kind)
		if !seen[kind] {
			seen[kind] = true
			kinds = append(kinds, kind)
		}
	}
	sort.Strings(kinds)
	return kinds
}

// eventsForApp returns the events of an app, or of every app.
func (s *Server) eventsForApp(request *http.Request, appID int64, timeRange rangeView) ([]eventView, error) {
	events, err := s.store.AllEvents(request.Context(), timeRange.From, timeRange.To)
	if err != nil {
		return nil, err
	}
	if appID == 0 {
		return s.eventViews(s.model.Model(), events), nil
	}
	kept := events[:0]
	for _, event := range events {
		if event.AppID != nil && *event.AppID == appID {
			kept = append(kept, event)
		}
	}
	views := s.eventViews(s.model.Model(), kept)
	for i := range views {
		clearApp(&views[i])
	}
	return views, nil
}

// clearApp drops the app name of a row and its steps, for a list that shows
// one app only.
func clearApp(view *eventView) {
	view.App = ""
	for i := range view.Steps {
		clearApp(&view.Steps[i])
	}
}
