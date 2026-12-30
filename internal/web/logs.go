package web

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/mmrzaf/raedar/internal/discovery"
	"github.com/mmrzaf/raedar/internal/docker"
)

// maxLogBytes caps the log text returned for a window, so one chatty
// container cannot exhaust memory.
const maxLogBytes = 8 << 20

// streamLines writes container log lines as server-sent events until the
// stream ends or the client disconnects.
func (s *Server) streamLines(w io.Writer, logs io.Reader) {
	flusher, _ := w.(interface{ Flush() })
	scanner := bufio.NewScanner(logs)
	scanner.Buffer(make([]byte, 0, 64<<10), maxLogBytes)
	for scanner.Scan() {
		data, err := json.Marshal(map[string]string{"line": scanner.Text()})
		if err != nil {
			continue
		}
		if _, err := w.Write([]byte("data: " + string(data) + "\n\n")); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// trimLines keeps the log lines that are stamped at or before until.
func trimLines(body []byte, until time.Time) []byte {
	if until.IsZero() {
		return body
	}
	var kept bytes.Buffer
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64<<10), maxLogBytes)
	for scanner.Scan() {
		line := scanner.Text()
		if stamp, _, found := strings.Cut(line, " "); found {
			if at, err := time.Parse(time.RFC3339Nano, stamp); err == nil && at.After(until) {
				break
			}
		}
		kept.WriteString(line)
		kept.WriteByte('\n')
	}
	return kept.Bytes()
}

// dockerLogOptions builds the log request options.
func dockerLogOptions(since, until time.Time, follow, tty bool) docker.LogOptions {
	return docker.LogOptions{Follow: follow, Timestamps: true, Since: since, Until: until, TTY: tty}
}

// logsAPI returns container logs, streamed as server-sent events when follow is set.
func (s *Server) logsAPI(w http.ResponseWriter, request *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	query := request.URL.Query()
	container := query.Get("container")
	if container == "" {
		badRequest(w, "container is required")
		return
	}
	since, okSince := parseTime(query.Get("since"))
	if !okSince {
		badRequest(w, "since is required")
		return
	}
	follow := query.Get("follow") == "true"
	var until time.Time
	if !follow {
		var okUntil bool
		until, okUntil = parseTime(query.Get("until"))
		if !okUntil {
			if query.Get("until") != "" {
				badRequest(w, "until must be Unix seconds or an RFC3339 time")
				return
			}
			until = since.Add(4 * time.Minute)
		}
		if until.Before(since) {
			badRequest(w, "until must not be before since")
			return
		}
	}
	s.streamLogs(w, request, container, since, until, follow)
}

// findContainer returns the container with this ID or name, or nil.
func findContainer(model *discovery.Model, name string) *discovery.Container {
	if container := model.Containers[name]; container != nil {
		return container
	}
	for _, container := range model.Containers {
		if container.Name == name {
			return container
		}
	}
	return nil
}

// streamLogs sends one container's logs: the lines from since to until as
// plain text, or, when follow is set, every line from since on as server-sent
// events until the client goes away.
func (s *Server) streamLogs(w http.ResponseWriter, request *http.Request, container string, since, until time.Time, follow bool) {
	known := findContainer(s.model.Model(), container)
	if known == nil {
		http.Error(w, "the container no longer exists", http.StatusNotFound)
		return
	}
	client, err := s.connector.Client(request.Context())
	if err != nil {
		s.logger.Warn("container logs unavailable", "error", err)
		http.Error(w, "the Docker API is not reachable", http.StatusServiceUnavailable)
		return
	}
	logs, err := client.Logs(request.Context(), known.ID, dockerLogOptions(since, until, follow, known.TTY))
	if docker.IsNotFound(err) {
		http.Error(w, "the container no longer exists", http.StatusNotFound)
		return
	}
	if err != nil {
		s.logger.Warn("container logs unavailable", "error", err)
		http.Error(w, "cannot read the container logs", http.StatusBadGateway)
		return
	}
	defer logs.Close()
	if follow {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming is not supported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()
		s.streamLines(w, logs)
		return
	}
	body, truncated, err := readLogBody(logs, maxLogBytes)
	if err != nil {
		http.Error(w, "cannot read the container logs", http.StatusBadGateway)
		return
	}
	if truncated {
		http.Error(w, fmt.Sprintf("the logs in this window exceed %d MiB", maxLogBytes>>20), http.StatusRequestEntityTooLarge)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if _, err := w.Write(trimLines(body, until)); err != nil {
		s.logger.Debug("write container logs", "error", err)
	}
}

// readLogBody reads up to limit bytes and reports whether there was more, so
// a large window is reported instead of silently truncated.
func readLogBody(logs io.Reader, limit int64) ([]byte, bool, error) {
	body, err := io.ReadAll(io.LimitReader(logs, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(body)) > limit {
		return body[:limit], true, nil
	}
	return body, false, nil
}
