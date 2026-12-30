package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mmrzaf/raedar/internal/config"
	"github.com/mmrzaf/raedar/internal/store"
)

// silenceView is one silence of the alerts column.
type silenceView struct {
	ID        int64
	Kind      string
	Scope     string
	Reason    string
	EndsAt    time.Time
	Active    bool
	Remaining time.Duration
}

// silenceView renders one silence for the alerts column.
func (s *Server) silenceView(silence store.Silence, now time.Time) silenceView {
	scope := "everything"
	parts := make([]string, 0, 2)
	if silence.Rule != nil {
		parts = append(parts, "rule "+*silence.Rule)
	}
	if silence.Subject != nil {
		parts = append(parts, "subject "+s.cfg.SubjectNames.Display(*silence.Subject))
	}
	if silence.AppID != nil {
		name := s.appName(s.model.Model(), *silence.AppID)
		if name == "" {
			name = fmt.Sprintf("#%d", *silence.AppID)
		}
		parts = append(parts, "app "+name)
	}
	if len(parts) > 0 {
		scope = strings.Join(parts, ", ")
	}
	return silenceView{
		ID:        silence.ID,
		Kind:      silenceKindLabel(silence.Kind),
		Scope:     scope,
		Reason:    silence.Reason,
		EndsAt:    silence.EndsAt,
		Active:    silence.EndsAt.After(now),
		Remaining: silence.EndsAt.Sub(now),
	}
}

// silenceKindLabel returns the human-readable name of a silence kind.
func silenceKindLabel(kind store.SilenceKind) string {
	switch kind {
	case store.SilenceMaintenanceWindow:
		return "maintenance window"
	case store.SilenceOneShotMute:
		return "one-shot mute"
	case store.SilenceAutoDeploy:
		return "auto deploy"
	default:
		return strings.ReplaceAll(string(kind), "_", " ")
	}
}

// createSilence handles the silences form. It creates a maintenance
// window, which is the same silence the operator could add from
// Telegram as a mute.
func (s *Server) createSilence(w http.ResponseWriter, request *http.Request) {
	if !sameOrigin(request) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if err := request.ParseForm(); err != nil {
		s.renderRadar(w, request, http.StatusBadRequest, "cannot read the form")
		return
	}
	reason := strings.TrimSpace(request.PostForm.Get("reason"))
	rule := strings.TrimSpace(request.PostForm.Get("rule"))
	subject := strings.TrimSpace(request.PostForm.Get("subject"))
	rawDuration := strings.TrimSpace(request.PostForm.Get("duration"))

	if reason == "" {
		s.renderRadar(w, request, http.StatusBadRequest, "a reason is required")
		return
	}
	if rule == "" && subject == "" {
		s.renderRadar(w, request, http.StatusBadRequest, "a rule or a subject is required; a silence must not cover everything")
		return
	}
	duration, err := config.ParseDuration(rawDuration)
	if err != nil {
		s.renderRadar(w, request, http.StatusBadRequest, "duration: "+err.Error())
		return
	}
	if duration > store.MaxSilenceDuration {
		s.renderRadar(w, request, http.StatusBadRequest,
			fmt.Sprintf("duration must be at most %d days", int(store.MaxSilenceDuration/(24*time.Hour))))
		return
	}
	now := s.clock.Now()
	silence := store.Silence{
		Kind:      store.SilenceMaintenanceWindow,
		Reason:    reason,
		StartsAt:  now,
		EndsAt:    now.Add(duration),
		CreatedBy: strPtr("ui"),
	}
	if rule != "" {
		silence.Rule = &rule
	}
	if subject != "" {
		silence.Subject = &subject
	}
	if _, err := s.store.CreateSilence(request.Context(), silence); err != nil {
		s.logger.Error("create silence", "error", err)
		s.renderRadar(w, request, http.StatusInternalServerError, "could not save the silence")
		return
	}
	http.Redirect(w, request, "/#silences", http.StatusSeeOther)
}

// deleteSilence removes one silence and redirects back to the list.
func (s *Server) deleteSilence(w http.ResponseWriter, request *http.Request) {
	if !sameOrigin(request) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	id, err := strconv.ParseInt(request.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid silence id", http.StatusBadRequest)
		return
	}
	if _, err := s.store.DeleteSilence(request.Context(), id); err != nil {
		s.logger.Error("delete silence", "error", err, "silence", id)
		http.Error(w, "cannot delete the silence", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, request, "/#silences", http.StatusSeeOther)
}

// sameOrigin reports whether a form POST comes from this scheme and host. It
// refuses absent and foreign origins so a cross-site form cannot mutate state.
func sameOrigin(request *http.Request) bool {
	source := request.Header.Get("Origin")
	if source == "" {
		source = request.Header.Get("Referer")
	}
	if source == "" {
		return false
	}
	parsed, err := url.Parse(source)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return false
	}
	return strings.EqualFold(parsed.Scheme, requestScheme(request)) && strings.EqualFold(parsed.Host, request.Host)
}

// requestScheme returns the scheme the browser used to reach Raedar. TLS
// terminates at Traefik in production, which forwards the original scheme.
func requestScheme(request *http.Request) string {
	if request.TLS != nil {
		return "https"
	}
	if forwarded := request.Header.Get("X-Forwarded-Proto"); forwarded != "" {
		scheme, _, _ := strings.Cut(forwarded, ",")
		if scheme = strings.ToLower(strings.TrimSpace(scheme)); scheme != "" {
			return scheme
		}
	}
	return "http"
}

// strPtr returns a pointer to s.
func strPtr(s string) *string { return &s }
