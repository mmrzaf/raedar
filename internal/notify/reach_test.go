package notify

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mmrzaf/raedar/internal/store"
)

func TestSendingRecordsWhetherTheChannelIsReached(t *testing.T) {
	channel := &fakeChannel{kind: KindTelegram, fails: 1}
	notifier, st, clk := newTestNotifier(t, channel)
	st.addIncident(testIncident(1, store.SeverityCritical))
	runNotifierOnce(t, notifier)
	if got := st.reached["telegram"]; got != store.StatusUnavailable {
		t.Fatalf("state after a failed send = %q, want unavailable", got)
	}
	clk.now = clk.now.Add(time.Minute)
	runNotifierOnce(t, notifier)
	if got := st.reached["telegram"]; got != store.StatusOK {
		t.Errorf("state after the retry = %q, want ok", got)
	}
}

func TestReportChannel(t *testing.T) {
	notifier, st, _ := newTestNotifier(t, &fakeChannel{kind: KindTelegram})
	notifier.ReportChannel(t.Context(), KindTelegram, errors.New("connection refused"))
	// Raedar stopping says nothing about the channel.
	notifier.ReportChannel(t.Context(), KindTelegram, context.Canceled)
	if got := st.reached["telegram"]; got != store.StatusUnavailable {
		t.Errorf("state = %q, want unavailable", got)
	}
	notifier.ReportChannel(t.Context(), KindTelegram, &refusedError{err: errors.New("bot was blocked")})
	if got := st.reached["telegram"]; got != store.StatusOK {
		t.Errorf("state after a refusal = %q, want ok: Telegram answered", got)
	}
	st.reached["sms"] = store.StatusUnavailable
	if err := notifier.ForgetUnusedChannels(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.reached["sms"]; ok || st.reached["telegram"] == "" {
		t.Errorf("states = %v, want only the configured channel", st.reached)
	}
}

func TestReopenedIncidentPagesOnceItLasts(t *testing.T) {
	channel := &fakeChannel{kind: KindTelegram}
	notifier, st, clk := newTestNotifier(t, channel)
	notifier.gate.FlapWindow, notifier.gate.FlapMaxPages = time.Hour, 1
	incident := st.addIncident(testIncident(1, store.SeverityWarning))
	runNotifierOnce(t, notifier)

	clk.now = clk.now.Add(10 * time.Minute)
	incident.Episode, incident.OpenedAt = 2, clk.now
	st.updateIncident(incident)
	for range 29 {
		runNotifierOnce(t, notifier)
		clk.now = clk.now.Add(time.Minute)
	}
	if got := len(channel.messages()); got != 1 {
		t.Fatalf("messages after 29 minutes = %d, want only the first episode's", got)
	}
	for range 5 {
		clk.now = clk.now.Add(time.Minute)
		runNotifierOnce(t, notifier)
	}
	if got := len(channel.messages()); got != 2 {
		t.Errorf("messages after 34 minutes = %d, want one more for the incident that stayed open", got)
	}
}
