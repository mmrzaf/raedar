package notify

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/mmrzaf/raedar/internal/discovery"
	"github.com/mmrzaf/raedar/internal/rules"
	"github.com/mmrzaf/raedar/internal/store"
)

// These tests cover the ways a page could be lost for good: a cancelled page
// of an incident that gets worse, and messages Telegram cannot accept.

func TestNotifierCancelledPageReturnsOnEscalation(t *testing.T) {
	channel := &fakeChannel{kind: KindTelegram}
	notifier, st, clk := newTestNotifier(t, channel)
	notifier.gate.FlapWindow, notifier.gate.FlapMaxPages = time.Hour, 1
	first := st.addIncident(testIncident(1, store.SeverityWarning))
	notifier.IncidentsChanged(t.Context(), []rules.Change{{Incident: first, Kind: rules.ChangeOpened}})

	// The second episode inside the window is over the flap budget.
	clk.now = clk.now.Add(10 * time.Minute)
	first.Episode = 2
	first.OpenedAt = clk.now
	st.updateIncident(first)
	runNotifierOnce(t, notifier)
	if page := st.pageFor(1, KindTelegram, ""); len(channel.messages()) != 1 || page == nil {
		t.Fatalf("messages = %d, want the flapping episode held", len(channel.messages()))
	}

	clk.now = clk.now.Add(time.Minute)
	first.Severity = store.SeverityCritical
	st.updateIncident(first)
	runNotifierOnce(t, notifier)
	messages := channel.messages()
	if len(messages) != 2 || !strings.Contains(messages[1].Text, emojiCritical) {
		t.Fatalf("messages = %+v, want the escalation to page although the warning was held", messages)
	}
	runNotifierOnce(t, notifier)
	if got := len(channel.messages()); got != 2 {
		t.Fatalf("messages = %d, want the escalation once", got)
	}
}

func TestNotifierPendingPageEscalatesPastTheCooldown(t *testing.T) {
	channel := &fakeChannel{kind: KindTelegram}
	notifier, st, clk := newTestNotifier(t, channel)
	notifier.gate.Cooldown = 30 * time.Minute
	incident := st.addIncident(testIncident(1, store.SeverityWarning))
	runNotifierOnce(t, notifier)
	clk.now = clk.now.Add(5 * time.Minute)
	incident.Episode, incident.OpenedAt = 2, clk.now
	st.updateIncident(incident)
	runNotifierOnce(t, notifier)
	if got := len(channel.messages()); got != 1 {
		t.Fatalf("messages = %d, want the second episode to wait for the cooldown", got)
	}
	incident.Severity = store.SeverityCritical
	st.updateIncident(incident)
	runNotifierOnce(t, notifier)
	if got := len(channel.messages()); got != 2 {
		t.Fatalf("messages = %d, want the escalation at once", got)
	}
}

func TestNotifierUnroutedPageReturnsWhenRoutedAgain(t *testing.T) {
	sms := &fakeChannel{kind: KindSMS, fails: 1}
	notifier, st, clk := newTestNotifier(t, &fakeChannel{kind: KindTelegram}, sms)
	notifier.cfg.Notify.CriticalChannels = []string{"telegram", "sms"}
	incident := st.addIncident(testIncident(1, store.SeverityCritical))
	runNotifierOnce(t, notifier) // The SMS fails and waits for its retry.
	incident.Severity = store.SeverityWarning
	st.updateIncident(incident)
	runNotifierOnce(t, notifier) // Warnings do not go to SMS.
	incident.Severity = store.SeverityCritical
	st.updateIncident(incident)
	clk.now = clk.now.Add(time.Minute)
	runNotifierOnce(t, notifier)
	if got := len(sms.messages()); got != 1 {
		t.Fatalf("SMS messages = %d, want the critical incident once it is critical again", got)
	}
}

func TestNotifierDropsStaleResolution(t *testing.T) {
	channel := &fakeChannel{kind: KindTelegram}
	notifier, st, clk := newTestNotifier(t, channel)
	incident := st.addIncident(testIncident(1, store.SeverityWarning))
	runNotifierOnce(t, notifier)
	resolvedAt := clk.now.Add(time.Minute)
	incident.ResolvedAt = &resolvedAt
	st.updateIncident(incident)
	clk.now = resolvedAt
	channel.fails = 1000
	runNotifierOnce(t, notifier)
	clk.now = clk.now.Add(25 * time.Hour)
	runNotifierOnce(t, notifier)
	if page := st.pageFor(1, KindTelegram, ""); page == nil || page.Status != store.PageCancelled {
		t.Fatalf("page = %+v, want a day-old resolution given up", page)
	}
}

func TestNotifierDeployContextIsOfTheSameApp(t *testing.T) {
	channel := &fakeChannel{kind: KindTelegram}
	notifier, st, _ := newTestNotifier(t, channel)
	notifier.model = fakeModel{model: &discovery.Model{Apps: map[string]*discovery.App{
		"shop": {ID: 7, Name: "shop", Alerts: true}, "blog": {ID: 8, Name: "blog", Alerts: true},
	}}}
	shop, blog := int64(7), int64(8)
	incident := testIncident(1, store.SeverityWarning)
	incident.AppID = &shop
	deploy := func(app *int64, before time.Duration, from, to string) store.Event {
		return store.Event{Kind: store.EventDeploy, AppID: app, TS: incident.OpenedAt.Add(-before),
			Data: []byte(`{"changes":[{"service":"web","old_image":"` + from + `","new_image":"` + to + `"}]}`)}
	}
	st.events[store.EventDeploy] = []store.Event{
		deploy(&shop, 4*time.Minute, "registry.example.com:5000/shop:2.3.0", "registry.example.com:5000/shop:2.4.0"),
		deploy(&blog, time.Minute, "blog:1", "blog:2"),
	}
	st.addIncident(incident)
	runNotifierOnce(t, notifier)
	messages := channel.messages()
	if len(messages) != 1 {
		t.Fatalf("messages = %d, want 1", len(messages))
	}
	if want := "since 14:32 · 4 min after deploy shop 2.3.0 → 2.4.0"; !strings.Contains(messages[0].Text, want) {
		t.Errorf("text = %q, want %q", messages[0].Text, want)
	}
	if want := "4 min after deploy shop 2.3.0 → 2.4.0"; !strings.Contains(string(messages[0].Document), want) {
		t.Errorf("document = %s, want the deploy in the context", messages[0].Document)
	}
}

func TestTelegramSendsAnyTextAsItIs(t *testing.T) {
	srv := newServer(t, http.StatusOK, `{"ok":true}`)
	channel := &telegramChannel{apiURL: srv.URL, token: "123:x", chatIDs: []string{"42"}, client: srv.Client()}
	long := "a <b & c>\n" + strings.Repeat("🔴 line\n", 2000)
	if err := channel.Send(t.Context(), Message{Text: long}); err != nil {
		t.Fatal(err)
	}
	form, err := url.ParseQuery(srv.received()[0].body)
	if err != nil {
		t.Fatal(err)
	}
	// With a parse mode, Telegram refuses a text whose < does not start a tag.
	if form.Has("parse_mode") {
		t.Errorf("parse_mode = %q, want plain text", form.Get("parse_mode"))
	}
	text := form.Get("text")
	if !strings.HasPrefix(text, "a <b & c>\n🔴") {
		t.Errorf("text starts with %.20q, want it unchanged", text)
	}
	if got := len(utf16.Encode([]rune(text))); got > maxTelegram || got < maxTelegram/2 {
		t.Errorf("text length = %d, want it cut to at most %d", got, maxTelegram)
	}
}

func TestTelegramBadRequestIsARefusalOnlyWithoutAChat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		if r.PostFormValue("chat_id") == "gone" {
			io.WriteString(w, `{"ok":false,"description":"Bad Request: chat not found"}`)
			return
		}
		io.WriteString(w, `{"ok":false,"description":"Bad Request: message text is empty"}`)
	}))
	defer srv.Close()
	channel := &telegramChannel{apiURL: srv.URL, token: "123:x", chatIDs: []string{"gone", "here"}, client: srv.Client()}
	results := channel.SendEach(t.Context(), Message{Text: "hello"}, nil)
	var refused *refusedError
	if !errors.As(results[0].err, &refused) {
		t.Errorf("missing chat error = %v, want a refusal", results[0].err)
	}
	if results[1].err == nil || errors.As(results[1].err, &refused) {
		t.Errorf("rejected message error = %v, want it retryable", results[1].err)
	}
}
