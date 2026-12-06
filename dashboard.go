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
	"strconv"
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

// statusBody is a snapshot without its endpoint data, which is encoded and tagged separately
type statusBody struct {
	*dashboardState
	Endpoints    []endpointHistory `json:"endpoints,omitempty"` // always empty: hides dashboardState.Endpoints
	EndpointsTag string            `json:"endpointsTag"`
}

// encodedState holds a snapshot's encoded parts, reused until the monitor publishes a new snapshot
type encodedState struct {
	state        *dashboardState
	light        []byte // the status body without the endpoint data
	endpoints    []byte
	endpointsTag string
	etag         string
}

var endpointsKey = []byte(`,"endpoints":`)

func encodeState(state *dashboardState, previous *encodedState) (*encodedState, error) {
	encoded := &encodedState{state: state}
	// a batch start publishes a snapshot that keeps the previous endpoint data
	if previous != nil && sameEndpoints(previous.state.Endpoints, state.Endpoints) {
		encoded.endpoints, encoded.endpointsTag = previous.endpoints, previous.endpointsTag
	} else {
		data, err := json.Marshal(state.Endpoints)
		if err != nil {
			return nil, err
		}
		encoded.endpoints, encoded.endpointsTag = data, digest(data)
	}
	light, err := json.Marshal(statusBody{dashboardState: state, EndpointsTag: encoded.endpointsTag})
	if err != nil {
		return nil, err
	}
	encoded.light = append(light, '\n')
	// the light body names the endpoint data by its tag, so its digest identifies the whole snapshot
	encoded.etag = `"` + digest(encoded.light) + `"`
	return encoded, nil
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:16])
}

// sameEndpoints reports whether two snapshots share one endpoints slice. snapshots
// never change it in place: a completed batch publishes a new one
func sameEndpoints(a, b []endpointHistory) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

func dashboardHandler(latest *atomic.Pointer[dashboardState]) http.Handler {
	assets, _ := fs.Sub(dashboardFiles, "web")
	var cached atomic.Pointer[encodedState]
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		state := latest.Load()
		encoded := cached.Load()
		if encoded == nil || encoded.state != state {
			next, err := encodeState(state, encoded)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			encoded = next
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
		// a page that still holds this endpoint data names it and gets the rest of the snapshot
		if r.URL.Query().Get("endpointsTag") == encoded.endpointsTag {
			w.Write(encoded.light)
			return
		}
		// the full body is the light body with the endpoint data added before its closing brace
		light := encoded.light[:len(encoded.light)-2]
		w.Header().Set("Content-Length", strconv.Itoa(len(encoded.light)+len(endpointsKey)+len(encoded.endpoints)))
		w.Write(light)
		w.Write(endpointsKey)
		w.Write(encoded.endpoints)
		w.Write([]byte("}\n"))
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
