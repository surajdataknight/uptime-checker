package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDashboardRecordsRecoveryAndResumes(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch hits.Add(1) {
		case 1, 3:
			w.WriteHeader(204)
		case 2:
			w.WriteHeader(503)
		default:
			<-r.Context().Done()
		}
	}))
	defer target.Close()
	targets := []string{target.URL}
	path := filepath.Join(t.TempDir(), "urls.txt.history.json")
	initial, _, err := loadHistory(path, targets)
	if err != nil {
		t.Fatal(err)
	}
	var latest atomic.Pointer[dashboardState]
	latest.Store(&dashboardState{Source: "urls.txt", Limit: historyLimit, Endpoints: initial})
	ui := httptest.NewServer(dashboardHandler(&latest))
	defer ui.Close()
	for _, path := range []string{"/", "/dashboard.js", "/dashboard.css"} {
		resp, err := ui.Client().Get(ui.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s: %d", path, resp.StatusCode)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		monitor(ctx, target.Client(), targets, 2, time.Millisecond, path, &latest, io.Discard)
	}()
	defer func() { cancel(); <-done }()
	for hits.Load() < 4 {
		select {
		case <-ctx.Done():
			t.Fatal("monitor did not reach the fourth check")
		case <-time.After(time.Millisecond):
		}
	}
	// the fourth request is in flight; shutdown must leave the three real observations intact
	running := readDashboardStatus(t, ui)
	if running.LastBatchCompletedAt.IsZero() || running.BatchStartedAt.IsZero() ||
		running.BatchStartedAt.Before(running.LastBatchCompletedAt) || len(running.Endpoints[0].Checks) != 3 {
		t.Fatalf("expected active fourth batch and third batch results: %+v", running)
	}
	cancel()
	<-done
	view := readDashboardStatus(t, ui)
	if !view.BatchStartedAt.IsZero() || !view.LastBatchCompletedAt.Equal(running.LastBatchCompletedAt) {
		t.Fatalf("interrupted batch changed completion state: %+v", view)
	}
	if len(view.Endpoints) != 1 || len(view.Endpoints[0].Checks) != 3 || view.SaveError != "" {
		t.Fatalf("unexpected snapshot: %+v", view)
	}
	for i, want := range []outcome{up, down, up} {
		check := view.Endpoints[0].Checks[i]
		if check.Outcome != want || check.Status != []int{204, 503, 204}[i] || check.CheckedAt.IsZero() || check.ElapsedMS < 0 {
			t.Fatalf("check %d: %+v", i, check)
		}
	}
	reloaded, _, err := loadHistory(path, targets)
	if err != nil || !reflect.DeepEqual(reloaded, view.Endpoints) {
		t.Fatalf("resume: %+v, %v", reloaded, err)
	}
}

func TestDashboardKeepsRestoredHistoryUntilFreshBatch(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
			w.WriteHeader(http.StatusServiceUnavailable)
		case <-r.Context().Done():
		}
	}))
	defer target.Close()
	targets := []string{target.URL}
	path := filepath.Join(t.TempDir(), "history.json")
	old := observation{CheckedAt: time.Unix(1, 0).UTC(), Outcome: up, Status: http.StatusOK}
	if err := saveHistory(path, []endpointHistory{{URL: target.URL, Checks: []observation{old}}}); err != nil {
		t.Fatal(err)
	}
	initial, _, err := loadHistory(path, targets)
	if err != nil {
		t.Fatal(err)
	}
	var latest atomic.Pointer[dashboardState]
	latest.Store(&dashboardState{Endpoints: initial, Limit: historyLimit})
	ui := httptest.NewServer(dashboardHandler(&latest))
	defer ui.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		monitor(ctx, target.Client(), targets, 1, time.Hour, path, &latest, io.Discard)
	}()
	defer func() { cancel(); <-done }()

	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("first request did not start")
	}
	before := readDashboardStatus(t, ui)
	if before.BatchStartedAt.IsZero() || !before.LastBatchCompletedAt.IsZero() ||
		!reflect.DeepEqual(before.Endpoints[0].Checks, []observation{old}) {
		t.Fatalf("expected only restored history during first batch: %+v", before)
	}
	close(release)
	for {
		after := readDashboardStatus(t, ui)
		if !after.LastBatchCompletedAt.IsZero() {
			checks := after.Endpoints[0].Checks
			if !after.BatchStartedAt.IsZero() || after.LastBatchCompletedAt.Before(before.BatchStartedAt) ||
				len(checks) != 2 || checks[0] != old || checks[1].Outcome != down {
				t.Fatalf("expected fresh DOWN after restored UP: %+v", checks)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("first batch did not publish")
		case <-time.After(time.Millisecond):
		}
	}
}

func readDashboardStatus(t *testing.T, ui *httptest.Server) dashboardState {
	t.Helper()
	resp, err := ui.Client().Get(ui.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/status: %d", resp.StatusCode)
	}
	var view dashboardState
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	return view
}

func TestDashboardHistoryRetentionAndURLMatching(t *testing.T) {
	targets := []string{"http://a.local", "http://b.local", "http://a.local"}
	path := filepath.Join(t.TempDir(), "history.json")
	entries, _, err := loadHistory(path, targets)
	if err != nil {
		t.Fatal(err)
	}
	for n := 0; n < historyLimit+2; n++ {
		results := make([]result, len(targets))
		for i, target := range targets {
			results[i] = result{target: target, outcome: up, status: 200 + i, checkedAt: time.Unix(int64(n), 0)}
		}
		entries = recordBatch(entries, results)
	}
	if err := saveHistory(path, entries); err != nil {
		t.Fatal(err)
	}
	reordered := []string{targets[1], "http://new.local", targets[0], targets[0]}
	resumed, _, err := loadHistory(path, reordered)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{201, 0, 200, 202} {
		checks := resumed[i].Checks
		if resumed[i].URL != reordered[i] {
			t.Fatal("wrong URL", resumed[i].URL)
		}
		if want == 0 {
			if len(checks) != 0 {
				t.Fatal("new URL inherited history")
			}
		} else if len(checks) != historyLimit || checks[0].Status != want || checks[0].CheckedAt.Unix() != 2 {
			t.Fatalf("history mismatch for entry %d: %+v", i, checks)
		}
	}
}

func TestDashboardMovesDamagedHistoryAside(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "urls.txt.history.json")
	targets := []string{"http://a.local"}
	moved := make(map[string]string)
	for _, damaged := range []string{"{", "", `{"version":2,"endpoints":[]}`, `{"version":1}`, `{"version":"1"}`} {
		if err := os.WriteFile(path, []byte(damaged), 0600); err != nil {
			t.Fatal(err)
		}
		entries, recovered, err := loadHistory(path, targets)
		if err != nil || recovered == nil || recovered.cause == nil || len(entries) != 1 || len(entries[0].Checks) != 0 {
			t.Fatalf("%q: entries=%+v recovered=%+v err=%v", damaged, entries, recovered, err)
		}
		name := filepath.Base(recovered.backup)
		ignored, _ := filepath.Match("*.history.json", name)
		if filepath.Dir(recovered.backup) != dir || !strings.HasPrefix(name, "urls.txt.damaged-") || !ignored || moved[recovered.backup] != "" {
			t.Fatalf("%q: unexpected backup name %s", damaged, recovered.backup)
		}
		moved[recovered.backup] = damaged
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%q: damaged file still at %s: %v", damaged, path, err)
		}
		// fresh checks are saved to the usual path and leave the moved file alone
		entries = recordBatch(entries, []result{{target: targets[0], outcome: up, status: 200, checkedAt: time.Unix(1, 0)}})
		if err := saveHistory(path, entries); err != nil {
			t.Fatal(err)
		}
		reloaded, again, err := loadHistory(path, targets)
		if err != nil || again != nil || len(reloaded[0].Checks) != 1 {
			t.Fatalf("%q: reload after save: %+v %+v %v", damaged, reloaded, again, err)
		}
	}
	for backup, want := range moved {
		if got, err := os.ReadFile(backup); err != nil || string(got) != want {
			t.Errorf("%s: got %q, %v; want %q", backup, got, err, want)
		}
	}
}

func TestDashboardRetriesFailedHistorySave(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()
	dir := filepath.Join(t.TempDir(), "unavailable")
	path := filepath.Join(dir, "history.json")
	targets := []string{target.URL}
	var latest atomic.Pointer[dashboardState]
	latest.Store(&dashboardState{Endpoints: []endpointHistory{{URL: target.URL}}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		monitor(ctx, target.Client(), targets, 1, 5*time.Millisecond, path, &latest, io.Discard)
	}()
	defer func() { cancel(); <-done }()
	await := func(ready func(*dashboardState) bool) {
		t.Helper()
		for !ready(latest.Load()) {
			select {
			case <-ctx.Done():
				t.Fatal("timed out waiting for history save state")
			case <-time.After(time.Millisecond):
			}
		}
	}
	await(func(state *dashboardState) bool { return state.SaveError != "" })
	first := latest.Load().Endpoints[0].Checks[0]
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	await(func(state *dashboardState) bool { return state.SaveError == "" })
	cancel()
	<-done
	reloaded, _, err := loadHistory(path, targets)
	if err != nil {
		t.Fatal(err)
	}
	if checks := reloaded[0].Checks; len(checks) < 2 || checks[0] != first {
		t.Fatalf("retry lost the original observation: %+v", checks)
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var dashboardURL = regexp.MustCompile(`Dashboard: http://(\S+)/`)

func TestRunDashboardServesUntilCanceled(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()
	for _, damaged := range []bool{false, true} {
		t.Run(map[bool]string{false: "fresh", true: "damaged history"}[damaged], func(t *testing.T) {
			file := targetFile(t, target.URL)
			if damaged {
				if err := os.WriteFile(file+".history.json", []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			deadline := time.After(5 * time.Second)
			var stdout lockedBuffer
			var stderr bytes.Buffer // read only after runDashboard returns
			done := make(chan int, 1)
			go func() {
				done <- runDashboard(ctx, target.Client(), []string{target.URL}, 1, time.Hour, file, "127.0.0.1:0", &stdout, &stderr)
			}()
			wait := func(what string) {
				t.Helper()
				select {
				case code := <-done:
					t.Fatalf("%s: dashboard exited with %d: %s", what, code, &stderr)
				case <-deadline:
					t.Fatalf("%s: timed out", what)
				case <-time.After(time.Millisecond):
				}
			}
			var addr string
			for {
				if m := dashboardURL.FindStringSubmatch(stdout.String()); m != nil {
					addr = m[1]
					break
				}
				wait("waiting for the listener")
			}
			client := &http.Client{Timeout: time.Second}
			var view dashboardState
			for view.LastBatchCompletedAt.IsZero() {
				resp, err := client.Get("http://" + addr + "/api/status")
				if err != nil {
					t.Fatal(err)
				}
				view = dashboardState{}
				err = json.NewDecoder(resp.Body).Decode(&view)
				resp.Body.Close()
				if err != nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("GET /api/status: %d %v", resp.StatusCode, err)
				}
				if view.LastBatchCompletedAt.IsZero() {
					wait("waiting for the first batch")
				}
			}
			checks := view.Endpoints[0].Checks
			if view.Source != "urls.txt" || len(view.Endpoints) != 1 || len(checks) != 1 || checks[0].Outcome != up ||
				view.SaveError != "" || (view.HistoryBackup != "") != damaged {
				t.Fatalf("unexpected status: %+v", view)
			}
			cancel()
			select {
			case code := <-done:
				if code != 130 {
					t.Fatalf("exit code %d, want 130: %s", code, &stderr)
				}
			case <-deadline:
				t.Fatal("dashboard did not stop")
			}
			client.CloseIdleConnections()
			if _, err := client.Get("http://" + addr + "/api/status"); err == nil {
				t.Fatal("dashboard still answers after it returned")
			}
			reopened, err := net.Listen("tcp4", addr)
			if err != nil {
				t.Fatalf("listener was not closed: %v", err)
			}
			reopened.Close()
			warning := "warning: history " + file + ".history.json could not be used"
			if damaged && (!strings.HasPrefix(stderr.String(), warning) || !strings.Contains(stderr.String(), view.HistoryBackup)) ||
				!damaged && stderr.Len() != 0 {
				t.Fatalf("stderr %q", &stderr)
			}
			saved, recovered, err := loadHistory(file+".history.json", []string{target.URL})
			if err != nil || recovered != nil || len(saved[0].Checks) != 1 {
				t.Fatalf("saved history: %+v %+v %v", saved, recovered, err)
			}
		})
	}
}

func TestRunDashboardPortInUse(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer target.Close()
	busy, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	file := targetFile(t, target.URL)
	var stdout, stderr bytes.Buffer
	code := runDashboard(context.Background(), target.Client(), []string{target.URL}, 1, time.Hour, file, busy.Addr().String(), &stdout, &stderr)
	if code != 2 || stdout.Len() != 0 || !strings.HasPrefix(stderr.String(), "open dashboard: ") || hits.Load() != 0 {
		t.Fatalf("exit=%d requests=%d stdout=%q stderr=%q", code, hits.Load(), &stdout, &stderr)
	}
	if _, err := os.Stat(file + ".history.json"); !os.IsNotExist(err) {
		t.Fatalf("history file touched: %v", err)
	}
}

// fullHistory builds a snapshot with every entry holding the maximum retained checks
func fullHistory(entries int) []endpointHistory {
	start := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	endpoints := make([]endpointHistory, entries)
	for i := range endpoints {
		checks := make([]observation, historyLimit)
		for j := range checks {
			elapsed := 20*time.Millisecond + time.Duration(i*historyLimit+j)*12345*time.Nanosecond
			checks[j] = observation{CheckedAt: start.Add(time.Duration(j)*time.Minute + elapsed), Outcome: up, Status: 200,
				ElapsedMS: float64(elapsed) / float64(time.Millisecond)}
			if j%20 == 19 {
				checks[j] = observation{CheckedAt: checks[j].CheckedAt, Outcome: failed, ElapsedMS: checks[j].ElapsedMS,
					Reason: "dial tcp 203.0.113.10:443: connectex: No connection could be made because the target machine actively refused it."}
			}
		}
		endpoints[i] = endpointHistory{URL: "https://service-" + strconv.Itoa(i) + ".example.com/health", Checks: checks}
	}
	return endpoints
}

func TestDashboardStatusNotModified(t *testing.T) {
	var latest atomic.Pointer[dashboardState]
	latest.Store(&dashboardState{Source: "urls.txt", Endpoints: fullHistory(2)})
	handler := dashboardHandler(&latest)
	poll := func(tag string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		if tag != "" {
			req.Header.Set("If-None-Match", tag)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	first := poll("")
	tag := first.Header().Get("ETag")
	var view dashboardState
	if first.Code != http.StatusOK || tag == "" || json.Unmarshal(first.Body.Bytes(), &view) != nil || len(view.Endpoints) != 2 {
		t.Fatalf("first poll: %d %q %q", first.Code, tag, first.Body)
	}
	if again := poll(tag); again.Code != http.StatusNotModified || again.Body.Len() != 0 || again.Header().Get("ETag") != tag {
		t.Fatalf("unchanged poll: %d %q body=%d bytes", again.Code, again.Header().Get("ETag"), again.Body.Len())
	}
	if other := poll(`"stale"`); other.Code != http.StatusOK || other.Body.String() != first.Body.String() {
		t.Fatalf("stale tag: %d", other.Code)
	}
	next := *latest.Load()
	next.SaveError = "disk full"
	latest.Store(&next)
	changed := poll(tag)
	if changed.Code != http.StatusOK || changed.Header().Get("ETag") == tag || !strings.Contains(changed.Body.String(), "disk full") {
		t.Fatalf("new snapshot: %d %q", changed.Code, changed.Header().Get("ETag"))
	}
}

func TestDashboardStatusLeavesOutHeldEndpoints(t *testing.T) {
	var latest atomic.Pointer[dashboardState]
	completed := &dashboardState{Source: "urls.txt", Interval: "1m0s", Limit: historyLimit, Endpoints: fullHistory(3),
		LastBatchCompletedAt: time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)}
	latest.Store(completed)
	handler := dashboardHandler(&latest)
	type reply struct {
		code   int
		etag   string
		body   string
		fields map[string]json.RawMessage
		view   dashboardState
	}
	poll := func(endpointsTag, etag string) reply {
		t.Helper()
		target := "/api/status"
		if endpointsTag != "" {
			target += "?endpointsTag=" + url.QueryEscape(endpointsTag)
		}
		req := httptest.NewRequest(http.MethodGet, target, nil)
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		got := reply{code: rec.Code, etag: rec.Header().Get("ETag"), body: rec.Body.String()}
		if rec.Code == http.StatusOK {
			if length := rec.Header().Get("Content-Length"); length != "" && length != strconv.Itoa(rec.Body.Len()) {
				t.Fatalf("Content-Length %s for %d bytes", length, rec.Body.Len())
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got.fields); err != nil {
				t.Fatalf("invalid JSON: %v\n%s", err, rec.Body)
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got.view); err != nil {
				t.Fatal(err)
			}
		}
		return got
	}
	head := func(s string) string { return s[:min(len(s), 200)] }
	endpointsTag := func(r reply) string {
		t.Helper()
		var tag string
		if err := json.Unmarshal(r.fields["endpointsTag"], &tag); err != nil || tag == "" {
			t.Fatalf("no endpointsTag: %v %q", err, head(r.body))
		}
		return tag
	}

	first := poll("", "")
	held := endpointsTag(first)
	if first.code != http.StatusOK || first.fields["endpoints"] == nil || !reflect.DeepEqual(first.view.Endpoints, completed.Endpoints) {
		t.Fatalf("first poll: %d %q", first.code, head(first.body))
	}

	// a batch starts: same endpoint data, so the page gets the snapshot without it
	running := *completed
	running.BatchStartedAt = time.Date(2026, 12, 6, 1, 1, 0, 0, time.UTC)
	latest.Store(&running)
	start := poll(held, first.etag)
	if start.code != http.StatusOK || start.etag == first.etag || start.fields["endpoints"] != nil ||
		endpointsTag(start) != held || !start.view.BatchStartedAt.Equal(running.BatchStartedAt) || len(start.body) > 400 {
		t.Fatalf("batch start: %d %q %q", start.code, start.etag, start.body)
	}
	if again := poll(held, start.etag); again.code != http.StatusNotModified || again.body != "" {
		t.Fatalf("unchanged after batch start: %d %q", again.code, again.body)
	}
	// the light reply plus the held endpoint data is the full snapshot
	merged := start.view
	merged.Endpoints = first.view.Endpoints
	full := poll("", "")
	if full.code != http.StatusOK || full.etag != start.etag || !reflect.DeepEqual(full.view, merged) || endpointsTag(full) != held {
		t.Fatalf("full body: %d %q\nmerged %+v\nfull   %+v", full.code, full.etag, merged, full.view)
	}
	if stale := poll("0123", start.etag+"x"); stale.code != http.StatusOK || stale.body != full.body {
		t.Fatalf("unknown endpointsTag: %d", stale.code)
	}

	// a batch completes: new endpoint data, so even a page naming the old data gets it
	done := *completed
	done.Endpoints = recordBatch(completed.Endpoints, []result{
		{target: completed.Endpoints[0].URL, outcome: up, status: 200, checkedAt: done.LastBatchCompletedAt},
		{target: completed.Endpoints[1].URL, outcome: down, status: 503, checkedAt: done.LastBatchCompletedAt},
		{target: completed.Endpoints[2].URL, outcome: up, status: 204, checkedAt: done.LastBatchCompletedAt},
	})
	done.LastBatchCompletedAt = done.LastBatchCompletedAt.Add(time.Minute)
	latest.Store(&done)
	next := poll(held, start.etag)
	if next.code != http.StatusOK || next.fields["endpoints"] == nil || endpointsTag(next) == held ||
		!reflect.DeepEqual(next.view.Endpoints, done.Endpoints) {
		t.Fatalf("batch completed: %d %q", next.code, head(next.body))
	}

	// equal endpoint data in a new slice gets the same tags
	copied := done
	copied.Endpoints = slices.Clone(done.Endpoints)
	latest.Store(&copied)
	if same := poll(endpointsTag(next), next.etag); same.code != http.StatusNotModified {
		t.Fatalf("equal snapshot: %d %q", same.code, head(same.body))
	}
}

// BenchmarkDashboardStatus times one page poll: with nothing new, when a batch
// starts, and when a batch completes with new results
func BenchmarkDashboardStatus(b *testing.B) {
	for _, entries := range []int{10, 100, 1000} {
		state := &dashboardState{Source: "urls.txt", Interval: "1m0s", Limit: historyLimit, Endpoints: fullHistory(entries),
			LastBatchCompletedAt: time.Now().UTC()}
		for _, poll := range []string{"unchanged", "batch-start", "new-results"} {
			b.Run("entries="+strconv.Itoa(entries)+"/"+poll, func(b *testing.B) {
				var latest atomic.Pointer[dashboardState]
				latest.Store(state)
				handler := dashboardHandler(&latest)
				warm := httptest.NewRecorder()
				handler.ServeHTTP(warm, httptest.NewRequest(http.MethodGet, "/api/status", nil))
				tag := warm.Header().Get("ETag")
				var held struct {
					EndpointsTag string `json:"endpointsTag"`
				}
				if err := json.Unmarshal(warm.Body.Bytes(), &held); err != nil {
					b.Fatal(err)
				}
				target := "/api/status"
				if held.EndpointsTag != "" {
					target += "?endpointsTag=" + url.QueryEscape(held.EndpointsTag)
				}
				var size int
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					next := *state
					switch poll {
					case "batch-start":
						next.BatchStartedAt = time.Unix(int64(i), 0).UTC()
						latest.Store(&next)
					case "new-results":
						// a completed batch publishes a new endpoints slice. the page's copy is then
						// out of date, so the request sends no tags
						next.Endpoints = slices.Clone(state.Endpoints)
						latest.Store(&next)
					}
					req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
					if poll != "new-results" {
						req = httptest.NewRequest(http.MethodGet, target, nil)
						req.Header.Set("If-None-Match", tag)
					}
					rec := httptest.NewRecorder()
					handler.ServeHTTP(rec, req)
					size = rec.Body.Len()
				}
				b.ReportMetric(float64(size), "bytes/poll")
			})
		}
	}
}

// BenchmarkFailureVisibility measures how long a received 503 waits before the monitor publishes it
func BenchmarkFailureVisibility(b *testing.B) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fail":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/hang":
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	for _, timeouts := range []int{0, 1, 6} {
		b.Run("timeouts="+strconv.Itoa(timeouts), func(b *testing.B) {
			// 20 entries for 5 workers with the default 5s timeout: a 503 first, then timeouts, successes and a final 503
			targets := []string{server.URL + "/fail"}
			for i := range 18 {
				if i < timeouts {
					targets = append(targets, server.URL+"/hang")
				} else {
					targets = append(targets, server.URL+"/ok")
				}
			}
			targets = append(targets, server.URL+"/fail")
			client := newClient(5 * time.Second)
			defer client.CloseIdleConnections()
			path := filepath.Join(b.TempDir(), "urls.txt.history.json")
			var total time.Duration
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var latest atomic.Pointer[dashboardState]
				latest.Store(&dashboardState{Endpoints: make([]endpointHistory, len(targets))})
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				go func() {
					defer close(done)
					monitor(ctx, client, targets, 5, time.Hour, path, &latest, io.Discard)
				}()
				for latest.Load().LastBatchCompletedAt.IsZero() {
					time.Sleep(100 * time.Microsecond)
				}
				cancel()
				<-done
				state := latest.Load()
				first := state.Endpoints[0].Checks[0]
				if first.Status != http.StatusServiceUnavailable || state.SaveError != "" {
					b.Fatalf("unexpected first check %+v, save error %q", first, state.SaveError)
				}
				total += state.LastBatchCompletedAt.Sub(first.CheckedAt)
			}
			b.ReportMetric(float64(total)/float64(b.N)/float64(time.Millisecond), "ms-503-to-publish")
		})
	}
}
