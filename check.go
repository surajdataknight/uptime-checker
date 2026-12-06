package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"time"
)

type outcome string

const (
	up       outcome = "UP"
	down     outcome = "DOWN"
	timedOut outcome = "TIMEOUT"
	failed   outcome = "ERROR"
	canceled outcome = "CANCELED"
)

type result struct {
	target    string
	checkedAt time.Time
	outcome   outcome
	status    int
	elapsed   time.Duration
	reason    string
}

func newClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func check(ctx context.Context, client *http.Client, target string) result {
	r := result{target: target}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		r.checkedAt = time.Now()
		r.outcome, r.reason = failed, err.Error()
		return r
	}
	start := time.Now()
	resp, err := client.Do(req)
	r.checkedAt = time.Now()
	r.elapsed = r.checkedAt.Sub(start)
	if err != nil {
		var netErr net.Error
		switch {
		case ctx.Err() != nil:
			r.outcome, r.reason = canceled, ctx.Err().Error()
		case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
			r.outcome, r.reason = timedOut, "request timed out"
		default:
			var urlErr *url.Error
			if errors.As(err, &urlErr) {
				err = urlErr.Err
			}
			r.outcome, r.reason = failed, err.Error()
		}
		return r
	}
	resp.Body.Close()
	r.status, r.outcome = resp.StatusCode, down
	if r.status >= 200 && r.status < 300 {
		r.outcome = up
	}
	return r
}
