package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"time"
)

//go:embed web
var dashboardFiles embed.FS

type dashboardState struct {
	Source               string            `json:"source"`
	Interval             string            `json:"interval"`
	Limit                int               `json:"limit"`
	Endpoints            []endpointHistory `json:"endpoints"`
	BatchStartedAt       time.Time         `json:"batchStartedAt,omitzero"`
	LastBatchCompletedAt time.Time         `json:"lastBatchCompletedAt,omitzero"`
	SaveError            string            `json:"saveError,omitempty"`
}

func dashboardHandler(latest *atomic.Pointer[dashboardState]) http.Handler {
	assets, _ := fs.Sub(dashboardFiles, "web")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(latest.Load())
	})
	mux.Handle("GET /", http.FileServerFS(assets))
	return mux
}

func runDashboard(ctx context.Context, client *http.Client, targets []string, workers int, interval time.Duration, file string, stdout, stderr io.Writer) int {
	listener, err := net.Listen("tcp4", "127.0.0.1:9090")
	if err != nil {
		fmt.Fprintln(stderr, "open dashboard:", err)
		return 2
	}
	defer listener.Close()
	path := file + ".history.json"
	endpoints, err := loadHistory(path, targets)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	var latest atomic.Pointer[dashboardState]
	latest.Store(&dashboardState{Source: filepath.Base(file), Interval: interval.String(),
		Limit: historyLimit, Endpoints: endpoints})
	server := &http.Server{Handler: dashboardHandler(&latest), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	fmt.Fprintf(stdout, "Dashboard: http://%s/\nTargets: %s | Interval: %s | History: %s\nPress Ctrl+C to stop.\n", listener.Addr(), file, interval, path)
	done := make(chan struct{})
	go func() {
		defer close(done)
		monitor(ctx, client, targets, workers, interval, path, &latest, stderr)
	}()
	code := 130
	select {
	case <-ctx.Done():
	case err := <-serveErr:
		fmt.Fprintln(stderr, "serve dashboard:", err)
		code = 2
	}
	cancel()
	server.Close()
	<-done
	return code
}

func monitor(ctx context.Context, client *http.Client, targets []string, workers int, interval time.Duration, path string, latest *atomic.Pointer[dashboardState], stderr io.Writer) {
	for ctx.Err() == nil {
		state := *latest.Load()
		running := state
		running.BatchStartedAt = time.Now().UTC()
		latest.Store(&running)

		results := checkBatch(ctx, client, targets, workers)
		if ctx.Err() != nil {
			latest.Store(&state)
			return
		}
		state.Endpoints = recordBatch(state.Endpoints, results)
		if err := saveHistory(path, state.Endpoints); err != nil {
			if state.SaveError == "" {
				fmt.Fprintln(stderr, "save history:", err)
			}
			state.SaveError = err.Error()
		} else {
			state.SaveError = ""
		}
		state.LastBatchCompletedAt = time.Now().UTC()
		latest.Store(&state)
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}
