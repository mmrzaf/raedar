package notify

import (
	"context"
	"errors"

	"github.com/mmrzaf/raedar/internal/store"
)

// ReportChannel records whether a channel can be reached, as the outcome of a
// message or, for Telegram, of a poll for commands. A dead channel cannot
// report itself, so its state is kept like a source's: the screen shows it and
// raedar.source opens an incident.
func (n *Notifier) ReportChannel(ctx context.Context, kind Kind, err error) {
	reporter := n.reach[kind]
	if reporter == nil || errors.Is(err, context.Canceled) {
		return
	}
	var refused *refusedError
	if err == nil || errors.As(err, &refused) {
		// A chat that refuses the bot was reached.
		reporter.Report(ctx, store.StatusOK, nil)
		return
	}
	reporter.Report(ctx, store.StatusUnavailable, SafeError(err))
}

// ForgetUnusedChannels removes the state of the channels that are not
// configured any more. Nothing would update it, and its incident would stay
// open.
func (n *Notifier) ForgetUnusedChannels(ctx context.Context) error {
	for _, kind := range []Kind{KindTelegram, KindSMS, KindWebhook} {
		if n.channels[kind] != nil {
			continue
		}
		if err := n.store.ForgetSource(ctx, string(kind)); err != nil {
			return err
		}
	}
	return nil
}
