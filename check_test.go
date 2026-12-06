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

func TestCheck(t *testing.T) {
	var followed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/destination":
			followed.Store(true)
		case "/302":
			http.Redirect(w, r, "/destination", http.StatusFound)
		case "/slow":
			<-r.Context().Done()
		default:
			code, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
			w.WriteHeader(code)
		}
	}))
	defer server.Close()
	client := newClient(5 * time.Second)
	defer client.CloseIdleConnections()
	for _, tc := range []struct {
		code int
		want outcome
	}{
		{200, up}, {204, up}, {302, down}, {404, down}, {503, down},
	} {
		got := check(context.Background(), client, server.URL+"/"+strconv.Itoa(tc.code))
		if got.status != tc.code || got.outcome != tc.want {
			t.Errorf("status %d: %+v", tc.code, got)
		}
	}
	if followed.Load() {
		t.Error("followed redirect")
	}
	client.Timeout = 100 * time.Millisecond
	got := check(context.Background(), client, server.URL+"/slow")
	if got.outcome != timedOut || got.status != 0 || got.reason == "" {
		t.Errorf("slow response: %+v", got)
	}
	server.Close()
	client.Timeout = 5 * time.Second
	got = check(context.Background(), client, server.URL)
	if got.outcome != failed || got.status != 0 || got.reason == "" {
		t.Errorf("closed listener: %+v", got)
	}
}
