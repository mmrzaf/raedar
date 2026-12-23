package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mmrzaf/raedar/internal/config"
)

func TestHealthAddress(t *testing.T) {
	tests := []struct {
		name   string
		listen string
		want   string
	}{
		{name: "wildcard IPv4", listen: "0.0.0.0:8080", want: "127.0.0.1:8080"},
		{name: "wildcard IPv6", listen: "[::]:8080", want: "127.0.0.1:8080"},
		{name: "empty host", listen: ":8080", want: "127.0.0.1:8080"},
		{name: "loopback", listen: "127.0.0.1:9090", want: "127.0.0.1:9090"},
		{name: "private address", listen: "10.0.0.5:8080", want: "10.0.0.5:8080"},
		{name: "without a port", listen: "localhost", want: "localhost"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := healthAddress(tt.listen); got != tt.want {
				t.Errorf("healthAddress(%q) = %q, want %q", tt.listen, got, tt.want)
			}
		})
	}
}

func TestHealthCheck(t *testing.T) {
	t.Run("healthy", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/healthz" {
				t.Errorf("path = %q, want /healthz", r.URL.Path)
			}
			w.Write([]byte("ok\n"))
		}))
		defer server.Close()
		if err := healthCheck(context.Background(), strings.TrimPrefix(server.URL, "http://"), server.Client()); err != nil {
			t.Fatalf("healthCheck() error = %v", err)
		}
	})
	t.Run("unhealthy", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		}))
		defer server.Close()
		err := healthCheck(context.Background(), strings.TrimPrefix(server.URL, "http://"), server.Client())
		if err == nil || !strings.Contains(err.Error(), "503") {
			t.Fatalf("healthCheck() error = %v, want the 503", err)
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		client := &http.Client{Timeout: time.Second}
		if err := healthCheck(context.Background(), "127.0.0.1:1", client); err == nil {
			t.Fatal("healthCheck() error = nil, want a connection error")
		}
	})
}

func TestRunCheckInvalidConfiguration(t *testing.T) {
	t.Setenv("RAEDAR_DATABASE_URL", "mysql://raedar:raedar@mysql:3306/raedar")
	var stdout, stderr bytes.Buffer
	if code := runCheck(context.Background(), nil, &stdout, &stderr); code != exitError {
		t.Fatalf("runCheck() = %d, want %d", code, exitError)
	}
	if !strings.Contains(stderr.String(), "invalid configuration") {
		t.Errorf("stderr = %q, want the configuration error", stderr.String())
	}
	if strings.Contains(stdout.String(), "postgresql") {
		t.Error("a check ran although the configuration is invalid")
	}
}

func TestRunCheckRejectsArguments(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := runCheck(context.Background(), []string{"extra"}, &stdout, &stderr); code != exitUsage {
		t.Errorf("runCheck() = %d, want %d", code, exitUsage)
	}
	if code := runHealthcheck(context.Background(), []string{"extra"}, &stdout, &stderr); code != exitUsage {
		t.Errorf("runHealthcheck() = %d, want %d", code, exitUsage)
	}
}

func TestRunHealthcheckUnreachable(t *testing.T) {
	t.Setenv("RAEDAR_DATABASE_URL", "postgres://raedar:raedar@postgres:5432/raedar?sslmode=disable")
	t.Setenv("RAEDAR_LISTEN", "127.0.0.1:1")
	var stdout, stderr bytes.Buffer
	if code := runHealthcheck(context.Background(), nil, &stdout, &stderr); code != exitError {
		t.Fatalf("runHealthcheck() = %d, want %d", code, exitError)
	}
	if !strings.Contains(stderr.String(), "healthcheck") {
		t.Errorf("stderr = %q, want the healthcheck error", stderr.String())
	}
}

func TestRunHealthcheckSuccess(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok\n"))
	}))
	defer server.Close()
	t.Setenv("RAEDAR_DATABASE_URL", "postgres://raedar:raedar@postgres:5432/raedar?sslmode=disable")
	t.Setenv("RAEDAR_LISTEN", strings.TrimPrefix(server.URL, "http://"))
	var stdout, stderr bytes.Buffer
	if code := runHealthcheck(context.Background(), nil, &stdout, &stderr); code != exitOK {
		t.Fatalf("runHealthcheck() = %d, want %d (stderr %q)", code, exitOK, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "ok" {
		t.Errorf("stdout = %q, want ok", stdout.String())
	}
}

func TestParseChannel(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		want        string
		wantProblem bool
	}{
		{name: "all channels", want: ""},
		{name: "telegram", args: []string{"--channel", "telegram"}, want: "telegram"},
		{name: "equals form", args: []string{"--channel=sms"}, want: "sms"},
		{name: "webhook", args: []string{"--channel=webhook"}, want: "webhook"},
		{name: "unknown channel", args: []string{"--channel=pager"}, wantProblem: true},
		{name: "missing value", args: []string{"--channel"}, wantProblem: true},
		{name: "unknown argument", args: []string{"--verbose"}, wantProblem: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			channel, problem := parseChannel(tt.args)
			if tt.wantProblem {
				if problem == "" {
					t.Fatal("parseChannel() problem = \"\", want an error")
				}
				return
			}
			if problem != "" {
				t.Fatalf("parseChannel() problem = %q", problem)
			}
			if channel != tt.want {
				t.Errorf("parseChannel() = %q, want %q", channel, tt.want)
			}
		})
	}
}

func TestCheckChannels(t *testing.T) {
	bot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot123:x/getMe" {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer bot.Close()
	telegram := config.TelegramConfig{APIURL: bot.URL, Token: "123:x", ChatIDs: []string{"42"}}
	unreachable := config.TelegramConfig{APIURL: "http://127.0.0.1:1", Token: "123:x", ChatIDs: []string{"42"}}
	tests := []struct {
		name   string
		notify config.NotifyConfig
		want   []string
		absent string
	}{
		{name: "nothing configured", want: []string{"no channel is configured"}},
		{name: "defaults", notify: config.NotifyConfig{Telegram: telegram}, want: []string{"the bot answers", "1 configured"}, absent: "warn"},
		{name: "telegram out of reach", notify: config.NotifyConfig{Telegram: unreachable},
			want: []string{"warn  telegram", "cannot be reached", "connection refused"}, absent: "123:x"},
		{name: "routed to a missing channel", notify: config.NotifyConfig{Telegram: telegram, CriticalChannels: []string{"telegram", "sms"}},
			want: []string{"RAEDAR_NOTIFY_CRITICAL names sms, which is not configured", "1 configured"}},
		{name: "critical switched off", notify: config.NotifyConfig{Telegram: telegram, CriticalChannels: []string{}},
			want: []string{"critical incidents reach no channel"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			checkChannels(t.Context(), &config.Config{Notify: tt.notify}, &report{out: &out})
			for _, want := range tt.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("output = %q, want %q", out.String(), want)
				}
			}
			if tt.absent != "" && strings.Contains(out.String(), tt.absent) {
				t.Errorf("output = %q, want no %q", out.String(), tt.absent)
			}
		})
	}
}

func TestCheckAccessLogNeedsAReadableFile(t *testing.T) {
	directory := t.TempDir()
	file := filepath.Join(directory, "access.log")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for path, failed := range map[string]bool{file: false, directory: true, file + ".1": true} {
		var out bytes.Buffer
		result := &report{out: &out}
		checkAccessLog(t.Context(), &config.Config{DatabaseURL: "postgres://127.0.0.1:1/nope", Docker: config.DockerConfig{AccessLogPath: path}}, result)
		if result.failed != failed {
			t.Errorf("checkAccessLog(%s) failed = %v, want %v (%s)", path, result.failed, failed, out.String())
		}
	}
}
