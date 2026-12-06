package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBatchBoundAndOrder(t *testing.T) {
	const count = 6
	var active, peak atomic.Int32
	var hits [count]atomic.Int32
	arrived := make(chan int, count)
	gates := make([]chan struct{}, count)
	for i := range gates {
		gates[i] = make(chan struct{})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
		if err != nil || i < 0 || i >= count {
			http.Error(w, "unexpected path", 400)
			return
		}
		hits[i].Add(1)
		n := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); old < n && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		select {
		case arrived <- i:
		case <-ctx.Done():
			return
		}
		select {
		case <-gates[i]:
		case <-ctx.Done():
			return
		}
		w.WriteHeader(200 + i)
	}))
	defer server.Close()
	defer cancel() // release every handler before closing the server, including on failure
	targets := make([]string, count)
	for i := range targets {
		targets[i] = server.URL + "/" + strconv.Itoa(i)
	}
	done := make(chan []result, 1)
	client := newClient(10 * time.Second)
	defer client.CloseIdleConnections()
	go func() { done <- checkBatch(ctx, client, targets, 2) }()
	next := func() int {
		t.Helper()
		select {
		case i := <-arrived:
			return i
		case <-ctx.Done():
			t.Fatal("waiting for handler:", ctx.Err())
			return -1
		}
	}
	first, second := next(), next()
	if !((first == 0 && second == 1) || (first == 1 && second == 0)) {
		t.Fatalf("first pair = %d, %d", first, second)
	}
	// keep input zero in flight while the other worker completes later inputs
	close(gates[1])
	for i := 2; i < count; i++ {
		if got := next(); got != i {
			t.Fatalf("arrived %d, want %d", got, i)
		}
		close(gates[i])
	}
	close(gates[0])
	select {
	case results := <-done:
		if len(results) != count || peak.Load() != 2 {
			t.Fatalf("results=%d peak=%d", len(results), peak.Load())
		}
		for i, r := range results {
			if hits[i].Load() != 1 || r.target != targets[i] || r.status != 200+i || r.outcome != up {
				t.Errorf("input %d: %d calls, result %+v", i, hits[i].Load(), r)
			}
		}
	case <-ctx.Done():
		t.Fatal("waiting for workers:", ctx.Err())
	}
}

func BenchmarkCheckBatch(b *testing.B) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	targets := make([]string, 20)
	for i := range targets {
		targets[i] = server.URL
	}
	for _, workers := range []int{1, 5} {
		b.Run("workers="+strconv.Itoa(workers), func(b *testing.B) {
			client := newClient(10 * time.Second)
			defer client.CloseIdleConnections()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				results := checkBatch(context.Background(), client, targets, workers)
				b.StopTimer()
				for _, r := range results {
					if r.outcome != up {
						b.Fatalf("check failed: %+v", r)
					}
				}
				if i+1 < b.N {
					b.StartTimer()
				}
			}
		})
	}
}
