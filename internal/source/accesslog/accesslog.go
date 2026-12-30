package accesslog

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/mmrzaf/raedar/internal/aggregate"
	"github.com/mmrzaf/raedar/internal/backoff"
	"github.com/mmrzaf/raedar/internal/clock"
	"github.com/mmrzaf/raedar/internal/discovery"
	"github.com/mmrzaf/raedar/internal/docker"
	"github.com/mmrzaf/raedar/internal/sourcestatus"
	"github.com/mmrzaf/raedar/internal/store"
)

// SourceName names the access log in the source state.
const SourceName = "accesslog"

const (
	// pollInterval is how long file mode waits before it looks for new lines
	// again.
	pollInterval = 250 * time.Millisecond
	// retryBase and retryMax bound the delay before the source is tried again
	// after a failure.
	retryBase = time.Second
	retryMax  = 30 * time.Second
	// reconnectInterval is how long container mode waits while there is no
	// Traefik container to follow.
	reconnectInterval = 10 * time.Second
	// maxLineBytes caps how much of one line is buffered. A longer line is
	// skipped and recorded as a gap instead of growing memory without bound.
	maxLineBytes = 1 << 20
)

// Model provides the parts of the host model the source needs.
type Model interface {
	// LookupRoute returns the route for a router name, creating it when it is
	// unknown.
	LookupRoute(ctx context.Context, routerName string) (discovery.RouteLookup, error)
	// TraefikContainer returns the detected Traefik container, nil when there
	// is none.
	TraefikContainer() *discovery.Container
}

// State stores and returns the reader position and the source state.
type State interface {
	// SourcePosition returns the saved reader position, nil when there is
	// none.
	SourcePosition(ctx context.Context, source string) ([]byte, error)
	// RecordSourceStatus records the state of one source.
	RecordSourceStatus(ctx context.Context, source, status, lastError string, at time.Time) error
	// AddEvent records one event.
	AddEvent(ctx context.Context, event store.Event) (int64, error)
}

// Counter counts access log measurements.
type Counter interface {
	// Add counts one measurement. It waits while the counter cannot take
	// more, and returns ctx's error when ctx ends first.
	Add(ctx context.Context, measurement aggregate.Measurement) error
	// SetPosition records how far the source has read without a
	// measurement; the position is written with the next flush. Lines that
	// produce a measurement are recorded with AddAt when the counter supports
	// it, so the position and measurement cannot be separated by a flush.
	SetPosition(position []byte)
}

// positionedCounter records a measurement and the advanced reader position
// together. Implementations must apply both in one critical section.
type positionedCounter interface {
	AddAt(ctx context.Context, measurement aggregate.Measurement, position []byte) error
}

// gappedCounter records an advanced reader position together with a gap
// event, so both are written by one flush.
type gappedCounter interface {
	RecordGap(ctx context.Context, position []byte, event store.Event) error
}

// Options configure the source.
type Options struct {
	// Path is the access log file; when empty the log is read from the
	// Traefik container's output.
	Path string
	// DockerHost is the Docker API address used in container-output mode.
	DockerHost string
}

// Source reads the Traefik access log, in file mode or from the Traefik
// container's output, and turns every line into a measurement for the
// aggregator.
type Source struct {
	options   Options
	model     Model
	state     State
	counter   Counter
	logger    *slog.Logger
	status    *sourcestatus.Reporter
	clock     clock.Clock
	pollEvery time.Duration

	mu        sync.Mutex
	connected *docker.Client

	// loaded reports whether the saved position was read. From then on the
	// position is followed in memory: the saved one is behind the lines
	// already counted by up to a flush, or by a whole database outage, and a
	// retry that started from it would count them twice.
	loaded bool
	// position is where file mode reads next, nil before the first start.
	position *filePosition
	// lastTime is the Docker timestamp of the last line container mode read,
	// zero before the first one, and followed is when it started following.
	lastTime time.Time
	followed time.Time
}

// New returns an access log source.
func New(options Options, model Model, state State, counter Counter, logger *slog.Logger, clock clock.Clock) *Source {
	return &Source{
		options:   options,
		model:     model,
		state:     state,
		counter:   counter,
		logger:    logger,
		clock:     clock,
		pollEvery: pollInterval,
		status:    sourcestatus.New(SourceName, state, clock, logger),
	}
}

// Run reads the access log until ctx is done, retrying after failures.
func (s *Source) Run(ctx context.Context) error {
	retries := backoff.New(retryBase, retryMax)
	for ctx.Err() == nil {
		started := s.clock.Now()
		var err error
		if s.options.Path != "" {
			err = s.runFile(ctx)
		} else {
			err = s.runContainer(ctx)
		}
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			s.status.Report(ctx, store.StatusUnavailable, err)
			s.logger.Warn("access log source failed", slog.String("error", err.Error()))
		}
		if s.clock.Now().Sub(started) > retryMax {
			retries.Reset() // it ran for a while before failing
		}
		select {
		case <-ctx.Done():
			return nil
		case <-s.clock.After(retries.Next()):
		}
	}
	return nil
}

// runFile follows the access log file until ctx is done.
func (s *Source) runFile(ctx context.Context) error {
	if err := s.loadFilePosition(ctx); err != nil {
		return err
	}
	reader, started, err := openFollower(s.options.Path, s.position)
	if err != nil {
		return err
	}
	defer reader.close()
	if started.Lost {
		s.recordLoss(ctx, s.position)
	}
	if started.Lost || s.position == nil {
		s.setFilePosition(reader.position())
	}
	s.status.Report(ctx, store.StatusOK, nil)
	for ctx.Err() == nil {
		text, at, err := reader.next()
		switch {
		case errors.Is(err, errNoLine):
			if !s.wait(ctx, s.pollEvery) {
				return nil
			}
			continue
		case errors.Is(err, errLineTooLong):
			at.Time = s.position.Time
			if err := s.recordOversizedLine(ctx, marshalPosition(at)); err != nil {
				return err
			}
			s.position = &at
			continue
		case err != nil:
			return err
		}
		line, ok := parseLine([]byte(text))
		if ok {
			at.Time = line.Time
			if err := s.measure(ctx, line, marshalPosition(at)); err != nil {
				return err
			}
			s.position = &at
		} else {
			s.logger.Debug("skipping a line that is not an access log entry")
			at.Time = s.position.Time
			s.setFilePosition(at)
		}
	}
	return nil
}

// setFilePosition records that every line before position is dealt with.
func (s *Source) setFilePosition(position filePosition) {
	s.position = &position
	s.counter.SetPosition(marshalPosition(position))
}

// recordOversizedLine records that a line longer than the buffer was skipped,
// together with the advanced position so the event cannot be lost.
func (s *Source) recordOversizedLine(ctx context.Context, position []byte) error {
	title := fmt.Sprintf("access log line skipped: longer than %d bytes", maxLineBytes)
	s.logger.Warn(title)
	event := store.Event{
		TS:       s.clock.Now(),
		Kind:     store.EventGap,
		Severity: store.SeverityWarning,
		Subject:  SourceName,
		Title:    title,
		Data:     fmt.Appendf(nil, `{"limit_bytes":%d}`, maxLineBytes),
	}
	if counter, ok := s.counter.(gappedCounter); ok {
		return counter.RecordGap(ctx, position, event)
	}
	if _, err := s.state.AddEvent(ctx, event); err != nil {
		return err
	}
	s.counter.SetPosition(position)
	return nil
}

// recordLoss records that lines after the saved position could not be read
// because the access log was rotated away or truncated while Raedar was not
// reading it.
func (s *Source) recordLoss(ctx context.Context, position *filePosition) {
	now := s.clock.Now()
	title := "access log lines lost: the file was rotated or truncated while Raedar was not reading it"
	if !position.Time.IsZero() {
		title = fmt.Sprintf("access log lines after %s lost: the file was rotated or truncated while Raedar was not reading it",
			position.Time.UTC().Format(time.RFC3339))
	}
	s.logger.Warn(title)
	payload, err := json.Marshal(struct {
		From time.Time `json:"from,omitzero"`
		To   time.Time `json:"to"`
	}{From: position.Time, To: now})
	if err != nil {
		s.logger.Warn("encode gap event", slog.String("error", err.Error()))
		return
	}
	if _, err := s.state.AddEvent(ctx, store.Event{
		TS:       now,
		Kind:     store.EventGap,
		Severity: store.SeverityWarning,
		Subject:  SourceName,
		Title:    title,
		Data:     payload,
	}); err != nil {
		s.logger.Warn("record gap event", slog.String("error", err.Error()))
	}
}

// runContainer follows the Traefik container's output until ctx is done.
func (s *Source) runContainer(ctx context.Context) error {
	if err := s.loadContainerPosition(ctx); err != nil {
		return err
	}
	for ctx.Err() == nil {
		traefik := s.model.TraefikContainer()
		if traefik == nil {
			s.status.Report(ctx, store.StatusUnavailable, errors.New("no Traefik container found"))
			if !s.wait(ctx, reconnectInterval) {
				return nil
			}
			continue
		}
		client, err := s.client(ctx)
		if err != nil {
			return err
		}
		logs, err := client.Logs(ctx, traefik.ID, docker.LogOptions{
			Follow:     true,
			Timestamps: true,
			Since:      s.since(),
			TTY:        traefik.TTY,
		})
		if err != nil {
			return err
		}
		s.status.Report(ctx, store.StatusOK, nil)
		readErr := s.readLogs(ctx, logs)
		logs.Close()
		if ctx.Err() != nil {
			return nil
		}
		if readErr != nil {
			return readErr
		}
		if !s.wait(ctx, retryBase) {
			return nil
		}
	}
	return nil
}

// readLogs reads the container's output line by line until the stream ends or
// a line cannot be counted.
func (s *Source) readLogs(ctx context.Context, logs io.ReadCloser) error {
	reader := bufio.NewReader(logs)
	// Docker repeats the line the stream was requested from.
	read := s.lastTime
	for {
		text, oversized, err := readBoundedLine(reader, maxLineBytes)
		if oversized {
			if handleErr := s.handleOversizedContainerLine(ctx, text, read); handleErr != nil {
				return handleErr
			}
		} else if text != "" {
			if handleErr := s.handleContainerLine(ctx, strings.TrimRight(text, "\r\n"), read); handleErr != nil {
				return handleErr
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("read container logs: %w", err)
		}
	}
}

// readBoundedLine reads one line, keeping at most limit bytes of it. When the
// line is longer, the rest up to its newline is discarded and oversized is
// true; the returned prefix still starts with the line's timestamp.
func readBoundedLine(reader *bufio.Reader, limit int) (text string, oversized bool, err error) {
	var buffer []byte
	for {
		chunk, readErr := reader.ReadSlice('\n')
		if !oversized {
			if len(buffer)+len(chunk) > limit {
				oversized = true
			} else {
				buffer = append(buffer, chunk...)
			}
		}
		switch {
		case readErr == nil:
			if oversized {
				return string(buffer), true, nil
			}
			return string(buffer), false, nil
		case errors.Is(readErr, bufio.ErrBufferFull):
			continue
		case errors.Is(readErr, io.EOF):
			if len(buffer) == 0 && !oversized {
				return "", false, io.EOF
			}
			return string(buffer), oversized, io.EOF
		default:
			return "", false, readErr
		}
	}
}

// handleContainerLine parses one container log line, which Docker prefixes
// with its own timestamp. Lines that are not access log entries, such as
// Traefik's own log output, are skipped, and so are the lines up to read, which
// an earlier stream returned. A line that cannot be counted is an error, and
// the next stream returns it again.
func (s *Source) handleContainerLine(ctx context.Context, text string, read time.Time) error {
	stamp, rest, found := strings.Cut(text, " ")
	if !found {
		return nil
	}
	when, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		s.logger.Debug("skipping a container log line without a timestamp")
		return nil
	}
	if !read.IsZero() && !when.After(read) {
		return nil
	}
	position := marshalPosition(containerPosition{Time: when})
	if line, ok := parseLine([]byte(rest)); ok {
		if err := s.measure(ctx, line, position); err != nil {
			return err
		}
	} else {
		s.advanceContainer(when, position)
		return nil
	}
	s.lastTime = when
	return nil
}

// handleOversizedContainerLine advances past a line that was too long to
// buffer and records its loss.
func (s *Source) handleOversizedContainerLine(ctx context.Context, text string, read time.Time) error {
	stamp, _, found := strings.Cut(text, " ")
	if !found {
		return nil
	}
	when, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		s.logger.Debug("skipping an oversized container log line without a timestamp")
		return nil
	}
	if !read.IsZero() && !when.After(read) {
		return nil
	}
	if err := s.recordOversizedLine(ctx, marshalPosition(containerPosition{Time: when})); err != nil {
		return err
	}
	s.lastTime = when
	return nil
}

// advanceContainer records a container line that produced no measurement.
func (s *Source) advanceContainer(when time.Time, position []byte) {
	s.lastTime = when
	s.counter.SetPosition(position)
}

// measure counts one parsed line and advances the reader position to
// position in the same step when the counter supports it.
func (s *Source) measure(ctx context.Context, line Line, position []byte) error {
	route, err := s.model.LookupRoute(ctx, line.RouterName)
	if err != nil {
		return err
	}
	measurement := aggregate.Measurement{
		RouteID:      route.ID,
		Time:         line.Time,
		Method:       line.Method,
		Path:         line.Path,
		Status:       line.Status,
		NoBackend:    line.noBackend(),
		Bytes:        line.Bytes,
		LatencyMS:    float64(line.Duration) / float64(time.Millisecond),
		CountLatency: line.countLatency(route.LatencyIgnore),
	}
	if counter, ok := s.counter.(positionedCounter); ok {
		return counter.AddAt(ctx, measurement, position)
	}
	if err := s.counter.Add(ctx, measurement); err != nil {
		return err
	}
	s.counter.SetPosition(position)
	return nil
}

// client returns the connected Docker client, connecting when needed.
func (s *Source) client(ctx context.Context) (*docker.Client, error) {
	s.mu.Lock()
	client := s.connected
	s.mu.Unlock()
	if client != nil {
		return client, nil
	}
	client, err := docker.Connect(ctx, s.options.DockerHost)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.connected = client
	s.mu.Unlock()
	return client, nil
}

// since returns the time container logs are requested from: the last line
// read, or when Raedar started to follow while there is none.
func (s *Source) since() time.Time {
	if s.lastTime.IsZero() {
		return s.followed
	}
	return s.lastTime
}

// wait waits for d, reporting false when ctx is done.
func (s *Source) wait(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-s.clock.After(d):
		return true
	}
}

// loadFilePosition reads the saved position, once. A position saved in
// container mode is ignored.
func (s *Source) loadFilePosition(ctx context.Context) error {
	if s.loaded {
		return nil
	}
	data, err := s.state.SourcePosition(ctx, SourceName)
	if err != nil {
		return err
	}
	s.loaded = true
	var position filePosition
	if len(data) == 0 || json.Unmarshal(data, &position) != nil || position.Inode == 0 {
		return nil
	}
	s.position = &position
	return nil
}

// loadContainerPosition reads the saved position, once. A position saved in
// file mode names the time of its last line, which serves as well.
func (s *Source) loadContainerPosition(ctx context.Context) error {
	if s.loaded {
		return nil
	}
	data, err := s.state.SourcePosition(ctx, SourceName)
	if err != nil {
		return err
	}
	s.loaded = true
	s.followed = s.clock.Now()
	var position containerPosition
	if len(data) == 0 || json.Unmarshal(data, &position) != nil {
		return nil
	}
	s.lastTime = position.Time.UTC()
	return nil
}

// containerPosition is the reader position in container-output mode.
type containerPosition struct {
	Time time.Time `json:"time"`
}

// marshalPosition encodes a reader position.
func marshalPosition(position any) []byte {
	data, err := json.Marshal(position)
	if err != nil {
		return nil
	}
	return data
}
