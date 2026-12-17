package web

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mmrzaf/raedar/internal/discovery"
	"github.com/mmrzaf/raedar/internal/store"
)

// Raedar's UI is one live screen: the host, every app and the alerts column.
// A subject expands in place into its panel. Which subject, in which view and
// over which range is in the URL, so every state can be linked, reloaded and
// opened from a notification.

// The views of a panel.
const (
	viewCharts   = "charts"
	viewPatterns = "patterns"
	viewCompare  = "compare"
)

// panelView is the expanded subject of the screen: an app or the host.
type panelView struct {
	// Kind is app or host.
	Kind string
	// Name is the app name; empty for the host.
	Name  string
	View  string
	Views []string
	Range rangeView
	// Incident is set when the panel was opened for an incident: the panel
	// shows its subject around the time it happened.
	Incident *incidentDetail
	Charts   map[string]any
	Patterns map[string]any
	Compare  *compareView
}

// query returns the URL query of the panel's state.
func (p *panelView) query() url.Values {
	query := url.Values{}
	switch {
	case p.Incident != nil:
		query.Set("incident", strconv.FormatInt(p.Incident.Incident.ID, 10))
	case p.Kind == "app":
		query.Set("app", p.Name)
	default:
		query.Set("host", "1")
	}
	if p.View != viewCharts {
		query.Set("view", p.View)
	}
	if p.Compare != nil && len(p.Compare.Selected) > 1 {
		query.Set("apps", strings.Join(p.Compare.Selected[1:], ","))
	}
	if p.Range.Preset == "custom" {
		query.Set("from", strconv.FormatInt(p.Range.From.Unix(), 10))
		query.Set("to", strconv.FormatInt(p.Range.To.Unix(), 10))
	} else {
		query.Set("range", p.Range.Preset)
	}
	return query
}

// ViewLink returns the URL of the panel in another view, over the same range.
func (p *panelView) ViewLink(view string) template.URL {
	query := p.query()
	query.Del("view")
	if view != viewCharts {
		query.Set("view", view)
	}
	return template.URL("/?" + query.Encode())
}

// RangeLink returns the URL of the panel over a preset range.
func (p *panelView) RangeLink(preset string) template.URL {
	query := p.query()
	query.Del("from")
	query.Del("to")
	query.Set("range", preset)
	return template.URL("/?" + query.Encode())
}

// GroupLink returns the URL of the compare view with an app group.
func (p *panelView) GroupLink(group string) template.URL {
	query := p.query()
	query.Del("apps")
	query.Set("view", viewCompare)
	query.Set("group", group)
	return template.URL("/?" + query.Encode())
}

// Fields returns the panel's state as form fields, leaving out the ones a
// form sets itself, so a form in the panel keeps the rest of the state.
func (p *panelView) Fields(own ...string) []formField {
	query := p.query()
	for _, name := range own {
		query.Del(name)
	}
	var fields []formField
	for _, name := range sortedKeys(query) {
		fields = append(fields, formField{Name: name, Value: query.Get(name)})
	}
	return fields
}

// formField is a hidden form field.
type formField struct{ Name, Value string }

// incidentDetail is one incident with its notification record.
type incidentDetail struct {
	Incident   *store.Incident
	Subject    string
	Duration   time.Duration
	Details    map[string]any
	Pages      []store.Page
	Deliveries []store.Delivery
}

// errNoPanel is a panel request for a subject that does not exist.
var errNoPanel = errors.New("no such subject")

// radarPage renders the screen with the panel the URL asks for.
func (s *Server) radarPage(w http.ResponseWriter, request *http.Request) {
	s.renderRadar(w, request, http.StatusOK, "")
}

// renderRadar renders the screen with a status and an optional error for the
// silence form, which then opens with it.
func (s *Server) renderRadar(w http.ResponseWriter, request *http.Request, status int, message string) {
	ctx := request.Context()
	overview, err := s.loadOverview(ctx)
	if err != nil {
		s.fail(w, "read the overview", err)
		return
	}
	side, err := s.sideData(ctx, message)
	if err != nil {
		s.fail(w, "read the alerts", err)
		return
	}
	panel, err := s.panel(request)
	if err != nil && !errors.Is(err, errNoPanel) {
		s.fail(w, "read the panel", err)
		return
	}
	title := s.cfg.HostName
	if panel != nil && panel.Name != "" {
		title = panel.Name
	} else if panel != nil {
		title = "Host"
	}
	s.renderStatus(w, "radar.html", map[string]any{
		"Page": s.page(title, s.clock.Now()), "Overview": overview, "Side": side,
		"Panel": panel, "RangePresets": rangePresets(),
	}, status)
}

// panelFragment renders the panel alone, for the screen to expand in place.
func (s *Server) panelFragment(w http.ResponseWriter, request *http.Request) {
	panel, err := s.panel(request)
	if errors.Is(err, errNoPanel) || (err == nil && panel == nil) {
		http.NotFound(w, request)
		return
	}
	if err != nil {
		s.fail(w, "read the panel", err)
		return
	}
	s.render(w, "panel", map[string]any{"Panel": panel, "RangePresets": rangePresets(), "Page": s.page("", s.clock.Now())})
}

// liveFragment renders the parts of the screen that change by themselves:
// the status, the host strip, the app rows and the alerts column. The screen
// fetches it to stay current without touching an expanded panel.
func (s *Server) liveFragment(w http.ResponseWriter, request *http.Request) {
	ctx := request.Context()
	overview, err := s.loadOverview(ctx)
	if err != nil {
		s.fail(w, "read the overview", err)
		return
	}
	side, err := s.sideData(ctx, "")
	if err != nil {
		s.fail(w, "read the alerts", err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.render(w, "live", map[string]any{"Page": s.page("", s.clock.Now()), "Overview": overview, "Side": side})
}

// fail logs a failed read and answers 500.
func (s *Server) fail(w http.ResponseWriter, what string, err error) {
	s.logger.Error(what, "error", err)
	http.Error(w, "cannot "+what, http.StatusInternalServerError)
}

// panel builds the panel the request asks for; nil when it asks for none.
func (s *Server) panel(request *http.Request) (*panelView, error) {
	query := request.URL.Query()
	model := s.model.Model()
	panel := &panelView{View: query.Get("view")}
	if id := query.Get("incident"); id != "" {
		if err := s.openIncident(request, panel, id); err != nil {
			return nil, err
		}
	} else if name := query.Get("app"); name != "" {
		panel.Kind, panel.Name = "app", name
	} else if query.Has("host") {
		panel.Kind = "host"
	} else {
		return nil, nil
	}
	if panel.Range.To.IsZero() {
		panel.Range = s.rangeFromQuery(request)
	}
	var app *discovery.App
	switch panel.Kind {
	case "app":
		if model == nil || model.Apps[panel.Name] == nil {
			return nil, errNoPanel
		}
		app = model.Apps[panel.Name]
		panel.Views = []string{viewCharts, viewPatterns, viewCompare}
	default:
		panel.Views = []string{viewCharts, viewPatterns}
	}
	if !containsString(panel.Views, panel.View) {
		panel.View = viewCharts
	}
	var err error
	switch {
	case panel.View == viewPatterns:
		panel.Patterns = s.patternsData(request, s.panelSubjects(app))
	case panel.View == viewCompare:
		var data compareView
		data, err = s.compareData(request, model, app, panel.Range)
		panel.Compare = &data
	case app != nil:
		panel.Charts, err = s.appChartsData(request, app, panel.Range)
	default:
		panel.Charts, err = s.hostChartsData(request, panel.Range)
	}
	if err != nil {
		return nil, err
	}
	return panel, nil
}

// openIncident points the panel at an incident: its app, or the host when it
// has none, over the time around it unless the URL picks a range.
func (s *Server) openIncident(request *http.Request, panel *panelView, raw string) error {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return errNoPanel
	}
	ctx := request.Context()
	incident, err := s.store.IncidentByID(ctx, id)
	if err != nil {
		return fmt.Errorf("read incident %d: %w", id, err)
	}
	if incident == nil {
		return errNoPanel
	}
	detail := &incidentDetail{Incident: incident, Subject: s.cfg.SubjectNames.Display(incident.Subject)}
	if detail.Pages, err = s.store.PagesForEpisode(ctx, id, incident.Episode); err != nil {
		return fmt.Errorf("read the notification state of incident %d: %w", id, err)
	}
	if detail.Deliveries, err = s.store.Deliveries(ctx, id); err != nil {
		return fmt.Errorf("read the deliveries of incident %d: %w", id, err)
	}
	now := s.clock.Now()
	end := now
	if incident.ResolvedAt != nil {
		end = *incident.ResolvedAt
	}
	detail.Duration = end.Sub(incident.OpenedAt)
	if len(incident.Details) > 0 {
		if err := decodeJSON(incident.Details, &detail.Details); err != nil {
			return fmt.Errorf("decode the details of incident %d: %w", id, err)
		}
	}
	panel.Incident = detail
	panel.Kind = "host"
	if name := s.incidentAppName(*incident); name != "" {
		panel.Kind, panel.Name = "app", name
	}
	query := request.URL.Query()
	if !query.Has("range") && !query.Has("from") {
		to := end.Add(30 * time.Minute)
		if to.After(now) {
			to = now
		}
		panel.Range = rangeView{From: incident.OpenedAt.Add(-30 * time.Minute), To: to, Preset: "custom"}
	}
	return nil
}

// incidentAppName returns the app an incident belongs to, by its app or route
// link or, for rules that name it, its details.
func (s *Server) incidentAppName(incident store.Incident) string {
	model := s.model.Model()
	if model != nil {
		for name, app := range model.Apps {
			if incident.AppID != nil && app.ID == *incident.AppID {
				return name
			}
			for _, route := range app.Routes {
				if incident.RouteID != nil && route.ID == *incident.RouteID {
					return name
				}
			}
		}
	}
	if name := s.incidentApp(incident); model != nil && model.Apps[name] != nil {
		return name
	}
	return ""
}

// panelSubjects returns what the patterns view of a panel can chart: the app,
// its routes and its containers, or the host and its disks.
func (s *Server) panelSubjects(app *discovery.App) []patternSubject {
	var subjects []patternSubject
	for _, subject := range s.patternSubjects() {
		switch subject.Kind {
		case subjectHost, subjectDisk:
			if app == nil {
				subjects = append(subjects, subject)
			}
		case subjectApp:
			if app != nil && subject.Subject == app.Name {
				subjects = append(subjects, subject)
			}
		case subjectRoute:
			if app != nil && app.Routes[subject.Subject] != nil {
				subjects = append(subjects, subject)
			}
		case subjectSlot:
			if app != nil && strings.HasPrefix(subject.Label, "slot: "+app.Name+" / ") {
				subjects = append(subjects, subject)
			}
		}
	}
	return subjects
}

// sideData gathers the alerts column: incidents, silences and deliveries,
// which together answer what fired, who was told and what is muted.
func (s *Server) sideData(ctx context.Context, message string) (sideView, error) {
	now := s.clock.Now()
	incidents, err := s.store.ResolvedIncidents(ctx, now.Add(-sideHistory), sideLimit)
	if err != nil {
		return sideView{}, fmt.Errorf("read incidents: %w", err)
	}
	silences, err := s.store.ListSilences(ctx, now, sideSilences)
	if err != nil {
		return sideView{}, fmt.Errorf("read silences: %w", err)
	}
	deliveries, err := s.store.RecentDeliveries(ctx, sideLimit)
	if err != nil {
		return sideView{}, fmt.Errorf("read deliveries: %w", err)
	}
	data := sideView{Deliveries: deliveries, Error: message, Limit: sideLimit}
	for _, incident := range incidents {
		data.Incidents = append(data.Incidents, resolvedView{
			ID: incident.ID, Rule: incident.Rule, Subject: s.cfg.SubjectNames.Display(incident.Subject),
			App: s.incidentApp(incident), Severity: incident.Severity, Summary: incident.Summary,
			OpenedAt: incident.OpenedAt, Duration: incident.ResolvedAt.Sub(incident.OpenedAt),
		})
	}
	for _, silence := range silences {
		view := s.silenceView(silence, now)
		if view.Active {
			data.Active++
		}
		data.Silences = append(data.Silences, view)
	}
	return data, nil
}

// moved redirects a 1.0 page to the state of the screen that replaced it,
// so bookmarks and links in sent notifications keep working.
func moved(w http.ResponseWriter, request *http.Request, query url.Values, fragment string) {
	for _, key := range []string{"range", "from", "to"} {
		if value := request.URL.Query().Get(key); value != "" {
			query.Set(key, value)
		}
	}
	target := url.URL{Path: "/", RawQuery: query.Encode(), Fragment: fragment}
	http.Redirect(w, request, target.String(), http.StatusMovedPermanently)
}

// movedApp redirects /apps/{app}.
func movedApp(w http.ResponseWriter, request *http.Request) {
	moved(w, request, url.Values{"app": {request.PathValue("app")}}, "")
}

// movedHost redirects /host.
func movedHost(w http.ResponseWriter, request *http.Request) {
	moved(w, request, url.Values{"host": {"1"}}, "")
}

// movedIncident redirects /incidents/{id}.
func movedIncident(w http.ResponseWriter, request *http.Request) {
	moved(w, request, url.Values{"incident": {request.PathValue("id")}}, "")
}

// movedCompare redirects /compare to the compare view of its first app.
func movedCompare(w http.ResponseWriter, request *http.Request) {
	query := url.Values{}
	if apps := splitApps(strings.Join(request.URL.Query()["apps"], ",")); len(apps) > 0 {
		query.Set("app", apps[0])
		query.Set("view", viewCompare)
		query.Set("apps", strings.Join(apps, ","))
	}
	moved(w, request, query, "")
}

// movedPatterns redirects /patterns to the patterns view of the subject's
// app, or of the host.
func (s *Server) movedPatterns(w http.ResponseWriter, request *http.Request) {
	source := request.URL.Query()
	query := url.Values{"view": {viewPatterns}, "host": {"1"}}
	subject := source.Get("subject")
	if model := s.model.Model(); model != nil {
		for name, app := range model.Apps {
			for _, candidate := range s.panelSubjects(app) {
				if candidate.Value() == subject {
					query.Del("host")
					query.Set("app", name)
				}
			}
		}
	}
	for _, key := range []string{"subject", "metric", "weeks"} {
		if value := source.Get(key); value != "" {
			query.Set(key, value)
		}
	}
	moved(w, request, query, "")
}

// movedTo redirects a page that became a part of the screen.
func movedTo(fragment string) http.HandlerFunc {
	return func(w http.ResponseWriter, request *http.Request) {
		moved(w, request, url.Values{}, fragment)
	}
}
