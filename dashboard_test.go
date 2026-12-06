package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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
	initial, err := loadHistory(path, targets)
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
	reloaded, err := loadHistory(path, targets)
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
	initial, err := loadHistory(path, targets)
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
	entries, err := loadHistory(path, targets)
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
	resumed, err := loadHistory(path, reordered)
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
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadHistory(path, targets); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("expected diagnostic for corrupt history: %v", err)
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
	reloaded, err := loadHistory(path, targets)
	if err != nil {
		t.Fatal(err)
	}
	if checks := reloaded[0].Checks; len(checks) < 2 || checks[0] != first {
		t.Fatalf("retry lost the original observation: %+v", checks)
	}
}
