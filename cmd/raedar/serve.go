package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/mmrzaf/raedar/internal/aggregate"
	"github.com/mmrzaf/raedar/internal/clock"
	"github.com/mmrzaf/raedar/internal/config"
	"github.com/mmrzaf/raedar/internal/digest"
	"github.com/mmrzaf/raedar/internal/discovery"
	"github.com/mmrzaf/raedar/internal/docker"
	"github.com/mmrzaf/raedar/internal/heartbeat"
	"github.com/mmrzaf/raedar/internal/inbox"
	"github.com/mmrzaf/raedar/internal/memlimit"
	"github.com/mmrzaf/raedar/internal/notify"
	"github.com/mmrzaf/raedar/internal/rules"
	"github.com/mmrzaf/raedar/internal/source/accesslog"
	"github.com/mmrzaf/raedar/internal/source/containers"
	"github.com/mmrzaf/raedar/internal/source/host"
	"github.com/mmrzaf/raedar/internal/source/probe"
	"github.com/mmrzaf/raedar/internal/source/systemd"
	"github.com/mmrzaf/raedar/internal/source/tlscheck"
	"github.com/mmrzaf/raedar/internal/store"
	"github.com/mmrzaf/raedar/internal/web"
)

// cgroupRoot is where the cgroup filesystem is mounted inside the container.
const cgroupRoot = "/sys/fs/cgroup"

// procRoot is where the host's /proc is visible inside the container.
const procRoot = "/proc"

// lockCheckInterval is how often the instance lock is verified while running.
const lockCheckInterval = 30 * time.Second

// lockCheckTimeout bounds one verification of the instance lock.
const lockCheckTimeout = 10 * time.Second

// stopFlushTimeout bounds the flush of the open buckets on shutdown.
const stopFlushTimeout = 10 * time.Second

// httpReadTimeout bounds reading one HTTP request. Log streams only write, so
// WriteTimeout is left unset to keep them open.
const httpReadTimeout = 30 * time.Second

// httpIdleTimeout bounds an idle keep-alive connection.
const httpIdleTimeout = 120 * time.Second

// runServe loads the configuration and runs the service until SIGTERM or
// SIGINT.
func runServe(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprint(stderr, "raedar: serve takes no arguments\n")
		return exitUsage
	}
	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		fmt.Fprintf(stderr, "raedar: invalid configuration:\n%v\n", err)
		return exitError
	}
	logger := slog.New(slog.NewJSONHandler(stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := serve(ctx, cfg, logger); err != nil {
		logger.Error("stopped with error", slog.String("error", err.Error()))
		return exitError
	}
	return exitOK
}

// serve runs the startup sequence, starts every component and blocks until
// ctx is done or a component fails.
func serve(ctx context.Context, cfg *config.Config, logger *slog.Logger) error {
	logger.Info("starting", slog.String("version", version), slog.String("host", cfg.HostName))
	if limit, err := memlimit.Apply(cgroupRoot); err != nil {
		logger.Debug("container memory limit not detected", slog.String("reason", err.Error()))
	} else if limit > 0 {
		logger.Info("memory limit set", slog.Int64("bytes", limit))
	}
	st, err := store.Open(ctx, cfg.DatabaseURL, logger)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		return err
	}
	if err := st.Lock(ctx); err != nil {
		return err
	}
	if hours, err := st.RealignRollups(ctx, cfg.Location, cfg.Retention.Minute, time.Now().UTC()); err != nil {
		return err
	} else if hours > 0 {
		logger.Info("hourly rows rebuilt on local hour boundaries", slog.Int("hours", hours), slog.String("zone", cfg.Location.String()))
	}
	logger.Info("running")
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	components := &sync.WaitGroup{}
	failures := make(chan error, 1)
	start := func(run func(context.Context) error) {
		components.Add(1)
		go func() {
			defer components.Done()
			if err := run(runCtx); err != nil {
				select {
				case failures <- err:
				default:
				}
			}
		}()
	}
	self, err := os.Hostname()
	if err != nil {
		logger.Debug("cannot determine the container host name", slog.String("error", err.Error()))
	}
	connector := docker.NewConnector(cfg.Docker.Host)
	discoverer := discovery.New(cfg.Docker.Host, cfg.Docker.TraefikContainer, self, st, logger, clock.System())
	discoverer.SetDeploySilence(cfg.Notify.Silent.DeploySilence)
	if err := discoverer.Load(ctx); err != nil {
		return err
	}
	aggregator := aggregate.New(st, accesslog.SourceName, logger, clock.System(), cfg.Retention.Minute)
	accessLog := accesslog.New(accesslog.Options{
		Path:       cfg.Docker.AccessLogPath,
		DockerHost: cfg.Docker.Host,
	}, discoverer, st, aggregator, logger, clock.System())
	containerStats := containers.New(discoverer, connector, st, logger, clock.System())
	hostStats := host.New(cfg.Host.Disks, procRoot, connector, st, logger, clock.System())
	tlsChecks := tlscheck.New(cfg.Docker.TLSCheckAddr, discoverer, cfg.Docker.TLSDomains, st, logger,
		clock.System(), cfg.Rules.CertWarn)
	if enabled, err := systemd.Enabled(cfg.Host.Systemd, systemd.BusAvailable()); err != nil {
		return err
	} else if enabled {
		bus := systemd.NewBus(systemd.BusSocket)
		defer bus.Close()
		// In auto mode the reader connects by itself on its first pass, so a
		// host whose D-Bus is not ready yet never delays startup.
		if cfg.Host.Systemd == config.SystemdOn {
			if err := bus.Connect(ctx); err != nil {
				return fmt.Errorf("connect to systemd: %w", err)
			}
		}
		start(systemd.New(bus, st, logger, clock.System(), cfg.Host.SystemdIgnore, cfg.Host.SystemdCritical).Run)
	} else if err := forgetSystemd(ctx, st); err != nil {
		return err
	}
	if !cfg.Probe.Enabled {
		if err := st.ForgetSource(ctx, probe.SourceName); err != nil {
			return err
		}
	}
	notification, err := notify.New(cfg, st, discoverer, logger, clock.System())
	if err != nil {
		return err
	}
	if err := notification.FailInterrupted(ctx); err != nil {
		return err
	}
	if err := notification.ForgetUnusedChannels(ctx); err != nil {
		return err
	}
	engine := rules.New(st, discoverer, aggregator, cfg, logger, clock.System(), notification)
	webOptions := web.Options{Version: version, DevStatic: os.Getenv("RAEDAR_DEV_STATIC")}
	if len(cfg.Heartbeat.Peers) > 0 {
		webOptions.Heartbeat = heartbeat.NewReceiver(cfg.Heartbeat.Peers, cfg.Heartbeat.ReceiveToken,
			st, logger, clock.System())
	}
	webServer, err := web.New(st, cfg, connector, discoverer, logger, clock.System(), webOptions)
	if err != nil {
		return err
	}
	httpServer := newHTTPServer(cfg.Listen, webServer.Handler(), runCtx)
	go func() {
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			select {
			case failures <- fmt.Errorf("serve web: %w", err):
			default:
			}
		}
	}()
	start(func(ctx context.Context) error {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return httpServer.Shutdown(shutdownCtx)
	})
	if cfg.Notify.Telegram.Token != "" && len(cfg.Notify.Telegram.ChatIDs) > 0 {
		dispatcher := &inbox.Dispatcher{
			Store:    st,
			Notifier: notification,
			Logger:   logger,
			Host:     cfg.HostName,
			Location: cfg.Location,
		}
		source, err := inbox.NewSource(cfg, logger, clock.System(),
			func(ctx context.Context, updateID int64) (bool, error) {
				return st.ClaimUpdate(ctx, updateID)
			}, dispatcher)
		if err != nil {
			return err
		}
		source.Report = func(ctx context.Context, err error) {
			notification.ReportChannel(ctx, notify.KindTelegram, err)
		}
		start(source.Run)
		// Prune the claimed update ids once an hour. Telegram redelivers
		// unconfirmed updates after a restart, so the ids of the last two days
		// are kept to recognise them.
		start(func(ctx context.Context) error {
			ticker := time.NewTicker(time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return nil
				case <-ticker.C:
					if _, err := st.PruneProcessedUpdates(ctx, 48*time.Hour); err != nil {
						logger.Warn("prune inbox", slog.String("error", err.Error()))
					}
				}
			}
		})
	}
	start(discoverer.Run)
	start(aggregator.Run)
	start(notification.Run)
	start(engine.Run)
	start(func(ctx context.Context) error { return maintenance(ctx, st, cfg, logger, notification) })
	if cfg.Heartbeat.URL != "" {
		client, err := notify.OutboundClient(cfg, cfg.UsesProxy(config.ProxyTargetHeartbeat))
		if err != nil {
			return err
		}
		sender := heartbeat.NewSender(cfg, client, logger, clock.System(), func(ctx context.Context) bool {
			return discoverer.Healthy() && databaseWritable(ctx, st, time.Now().UTC())
		})
		start(sender.Run)
	}
	start(accessLog.Run)
	start(containerStats.Run)
	start(hostStats.Run)
	start(tlsChecks.Run)
	if cfg.Probe.Enabled {
		checker := probe.New(cfg.Probe, probe.Options{Address: cfg.Docker.TLSCheckAddr, UserAgent: accesslog.ProbeUserAgentPrefix + version},
			discoverer, st, logger, clock.System())
		start(checker.Run)
	}
	start(func(ctx context.Context) error { return keepLock(ctx, st, logger) })
	var failure error
	select {
	case <-runCtx.Done():
		logger.Info("stopping")
	case failure = <-failures:
		logger.Error("a component failed, stopping", slog.String("error", failure.Error()))
	}
	stop()
	components.Wait()
	if failure != nil {
		// A failed component may mean that the instance lock was lost, and
		// another instance then owns the access log position; writing the
		// buffered buckets could count lines twice.
		return failure
	}
	flushCtx, cancel := context.WithTimeout(context.Background(), stopFlushTimeout)
	defer cancel()
	if err := aggregator.Flush(flushCtx); err != nil {
		logger.Warn("flush access log buckets", slog.String("error", err.Error()))
	}
	return nil
}

// newHTTPServer builds the web server with read and idle timeouts. WriteTimeout
// is left unset because container log streams stay open.
func newHTTPServer(addr string, handler http.Handler, baseCtx context.Context) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       httpReadTimeout,
		IdleTimeout:       httpIdleTimeout,
		// Open log streams end with baseCtx. Shutdown would wait for them, and
		// the final flush would come after the container runtime's patience.
		BaseContext: func(net.Listener) context.Context { return baseCtx },
	}
}

// maxSampleAge is how old the newest host sample may be while the database
// still counts as accepting writes.
const maxSampleAge = 3 * time.Minute

// sampleReader reads the newest host sample.
type sampleReader interface {
	LatestHostSample(ctx context.Context) (*store.HostMinute, error)
}

// databaseWritable reports whether the database accepted writes recently. The
// host collector writes one sample every minute whatever the traffic, so a
// recent one proves both the connection and the write path, which the access
// log buckets cannot while a server is idle.
func databaseWritable(ctx context.Context, samples sampleReader, now time.Time) bool {
	sample, err := samples.LatestHostSample(ctx)
	return err == nil && sample != nil && now.Sub(sample.TS) <= maxSampleAge
}

// rollupQueueCheck is how often maintenance looks for queued hours between
// the hourly rollups.
const rollupQueueCheck = 5 * time.Minute

// maintenanceHour is the local hour of the daily retention.
const maintenanceHour = 3

// digestFlushDelay leaves time for the aggregator to flush the last minute of
// the hour before the digest rolls up and reads its complete-hour window.
const digestFlushDelay = 20 * time.Second

// maintenance runs the hourly rollup with baselines, the daily retention and
// the daily digest until ctx is done.
func maintenance(ctx context.Context, st *store.Store, cfg *config.Config, logger *slog.Logger, notification *notify.Notifier) error {
	composer := digest.New(st, cfg, logger, clock.System())
	now := time.Now().UTC()
	// Hours the access log catches up on are queued as it writes them, and
	// the hours since the newest hourly row are queued here, for the hour
	// Raedar stopped in. The rollup runs at every hour, and in between
	// whenever a check finds queued hours, so they reach the hourly views
	// within minutes. The first check is at once.
	if err := st.QueueUnrolledHours(ctx, now, cfg.Retention.Minute); err != nil {
		logger.Error("queue unrolled hours failed", slog.String("error", err.Error()))
	}
	nextRollup := nextRollupTime(now, cfg.Location)
	nextQueueCheck := now
	nextRetention := nextTimeOfDay(now, cfg.Location, maintenanceHour, 0)
	var nextDigest time.Time
	if cfg.Notify.DigestAt != nil {
		last, err := st.LastDigestAt(ctx)
		if err != nil {
			logger.Error("last digest unknown", slog.String("error", err.Error()))
		}
		nextDigest = firstDigest(now, cfg.Location, *cfg.Notify.DigestAt, last)
	}
	for {
		wait := nextRollup.Sub(now)
		if nextQueueCheck.Before(now.Add(wait)) {
			wait = nextQueueCheck.Sub(now)
		}
		if nextRetention.Before(now.Add(wait)) {
			wait = nextRetention.Sub(now)
		}
		if !nextDigest.IsZero() && nextDigest.Before(now.Add(wait)) {
			wait = nextDigest.Sub(now)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		now = time.Now().UTC()
		if !now.Before(nextQueueCheck) {
			pending, err := st.RollupPending(ctx)
			if err != nil {
				logger.Error("rollup queue check failed", slog.String("error", err.Error()))
			} else if pending {
				nextRollup = now
			}
			nextQueueCheck = now.Add(rollupQueueCheck)
		}
		if !now.Before(nextRollup) {
			if hours, err := st.Rollup(ctx, now, cfg.Location, cfg.Retention.Minute); err != nil {
				logger.Error("hourly rollup failed", slog.String("error", err.Error()))
			} else if err := st.ComputeBaselines(ctx, cfg.Location, cfg.Rules.ErrorsMinRequests, now); err != nil {
				logger.Error("baseline computation failed", slog.String("error", err.Error()))
			} else {
				logger.Debug("hourly rollup done", slog.Int("hours", hours))
			}
			nextRollup = nextRollupTime(now, cfg.Location)
		}
		if !now.Before(nextRetention) {
			policy := store.Retention{
				Minute: cfg.Retention.Minute,
				Paths:  cfg.Retention.Paths,
				Hour:   cfg.Retention.Hour,
				Events: cfg.Retention.Events,
			}
			if err := st.Retention(ctx, policy, now); err != nil {
				logger.Error("retention failed", slog.String("error", err.Error()))
			} else {
				logger.Info("retention done")
			}
			if pruned, err := st.PruneSilences(ctx, now); err != nil {
				logger.Error("silence cleanup failed", slog.String("error", err.Error()))
			} else if pruned > 0 {
				logger.Info("expired silences removed", slog.Int64("silences", pruned))
			}
			nextRetention = nextTimeOfDay(now, cfg.Location, maintenanceHour, 0)
		}
		if !nextDigest.IsZero() && !now.Before(nextDigest) {
			text, err := composer.Text(ctx)
			if err != nil {
				logger.Error("compose digest", slog.String("error", err.Error()))
			} else {
				notification.SendDigest(ctx, text)
			}
			nextDigest = nextDigestAt(now, cfg.Location, *cfg.Notify.DigestAt)
		}
	}
}

// nextRollupTime returns the next hourly rollup: five minutes after the next
// local hour boundary.
func nextRollupTime(now time.Time, location *time.Location) time.Time {
	next := store.TruncateLocalHour(now, location).Add(5 * time.Minute)
	if !next.After(now) {
		next = next.Add(time.Hour)
	}
	return next
}

// firstDigest returns when the first digest after a start is due: at once when
// today's was missed while Raedar was down, otherwise at the next digest time.
// last is the newest digest; without one Raedar is new here and missed nothing.
func firstDigest(now time.Time, location *time.Location, at config.TimeOfDay, last *time.Time) time.Time {
	local := now.In(location)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, location)
	next := nextDigestAt(now, location, at)
	passedToday := !next.Before(today.AddDate(0, 0, 1))
	if passedToday && last != nil && last.Before(today) {
		return now
	}
	return next
}

// nextDigestAt returns the next digest time, delayed a few seconds so the
// last minute of the hour has been flushed before the digest reads it.
func nextDigestAt(now time.Time, location *time.Location, at config.TimeOfDay) time.Time {
	local := now.In(location)
	next := time.Date(local.Year(), local.Month(), local.Day(), at.Hour, at.Minute, 0, 0, location).Add(digestFlushDelay)
	if !next.After(now) {
		next = time.Date(local.Year(), local.Month(), local.Day()+1, at.Hour, at.Minute, 0, 0, location).Add(digestFlushDelay)
	}
	return next
}

// nextTimeOfDay returns the next occurrence of a time of day in a location.
func nextTimeOfDay(now time.Time, location *time.Location, hour, minute int) time.Time {
	local := now.In(location)
	next := time.Date(local.Year(), local.Month(), local.Day(), hour, minute, 0, 0, location)
	if !next.After(local) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}

// forgetSystemd removes what the systemd source recorded before it was
// switched off. Nothing would update it, and a failed unit would stay an open
// incident.
func forgetSystemd(ctx context.Context, st *store.Store) error {
	units, err := st.Units(ctx)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(units))
	for _, unit := range units {
		names = append(names, unit.Name)
	}
	if err := st.ForgetUnits(ctx, names); err != nil {
		return err
	}
	return st.ForgetSource(ctx, systemd.SourceName)
}

// lockKeeper verifies the instance lock and takes it again when it was lost.
type lockKeeper interface {
	KeepLock(ctx context.Context) error
}

// keepLock verifies the instance lock every lockCheckInterval until ctx is
// done or another instance took it.
func keepLock(ctx context.Context, st lockKeeper, logger *slog.Logger) error {
	ticker := time.NewTicker(lockCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := checkLock(ctx, st, logger); err != nil {
				return err
			}
		}
	}
}

// checkLock verifies the instance lock once. It fails only when another
// instance holds the lock. A database that does not answer is an outage that
// Raedar waits out with its buckets in memory, so it is not a reason to stop.
func checkLock(ctx context.Context, st lockKeeper, logger *slog.Logger) error {
	checkCtx, cancel := context.WithTimeout(ctx, lockCheckTimeout)
	defer cancel()
	err := st.KeepLock(checkCtx)
	if err == nil || ctx.Err() != nil {
		return nil
	}
	if errors.Is(err, store.ErrLockTaken) {
		return err
	}
	logger.Warn("instance lock not verified, trying again", slog.String("error", err.Error()))
	return nil
}
