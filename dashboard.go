package main

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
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
	HistoryBackup        string            `json:"historyBackup,omitempty"`
}

const dashboardAddr = "127.0.0.1:9090"

// encodedState is a snapshot's response body, reused until the monitor publishes a new snapshot
type encodedState struct {
	state *dashboardState
	body  []byte
	etag  string
}

func dashboardHandler(latest *atomic.Pointer[dashboardState]) http.Handler {
	assets, _ := fs.Sub(dashboardFiles, "web")
	var cached atomic.Pointer[encodedState]
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		state := latest.Load()
		encoded := cached.Load()
		if encoded == nil || encoded.state != state {
			body, err := json.Marshal(state)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			sum := sha256.Sum256(body)
			encoded = &encodedState{state: state, body: append(body, '\n'), etag: `"` + hex.EncodeToString(sum[:16]) + `"`}
			cached.Store(encoded)
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("ETag", encoded.etag)
		// polls between batches send the tag back and skip the unchanged body
		if r.Header.Get("If-None-Match") == encoded.etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(encoded.body)
	})
	mux.Handle("GET /", http.FileServerFS(assets))
	return mux
}

func runDashboard(ctx context.Context, client *http.Client, targets []string, workers int, interval time.Duration, file, addr string, stdout, stderr io.Writer) int {
	listener, err := net.Listen("tcp4", addr)
	if err != nil {
		fmt.Fprintln(stderr, "open dashboard:", err)
		return 2
	}
	defer listener.Close()
	path := file + ".history.json"
	endpoints, recovered, err := loadHistory(path, targets)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	initial := &dashboardState{Source: filepath.Base(file), Interval: interval.String(),
		Limit: historyLimit, Endpoints: endpoints}
	if recovered != nil {
		fmt.Fprintf(stderr, "warning: history %s could not be used (%v); moved it to %s and started without it\n",
			path, recovered.cause, recovered.backup)
		initial.HistoryBackup = recovered.backup
	}
	var latest atomic.Pointer[dashboardState]
	latest.Store(initial)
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
