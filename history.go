package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const historyLimit = 60

type observation struct {
	CheckedAt time.Time `json:"checkedAt"`
	Outcome   outcome   `json:"outcome"`
	Status    int       `json:"status,omitempty"`
	ElapsedMS float64   `json:"elapsedMs"`
	Reason    string    `json:"reason,omitempty"`
}

type endpointHistory struct {
	URL    string        `json:"url"`
	Checks []observation `json:"checks"` // oldest first
}

type historyFile struct {
	Version   int               `json:"version"`
	Endpoints []endpointHistory `json:"endpoints"`
}

func loadHistory(path string, targets []string) ([]endpointHistory, error) {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	byURL := make(map[string][]endpointHistory)
	if err == nil {
		var saved historyFile
		if err := json.Unmarshal(data, &saved); err != nil {
			return nil, fmt.Errorf("read history %s: %w", path, err)
		}
		if saved.Version != 1 || saved.Endpoints == nil {
			return nil, fmt.Errorf("unrecognized history format in %s", path)
		}
		for _, endpoint := range saved.Endpoints {
			byURL[endpoint.URL] = append(byURL[endpoint.URL], endpoint)
		}
	}
	entries := make([]endpointHistory, len(targets))
	for i, url := range targets {
		entries[i] = endpointHistory{URL: url, Checks: []observation{}}
		// match duplicates by occurrence even when other URLs change position
		if matches := byURL[url]; len(matches) > 0 {
			checks := matches[0].Checks
			entries[i].Checks = append(entries[i].Checks, checks[max(0, len(checks)-historyLimit):]...)
			byURL[url] = matches[1:]
		}
	}
	return entries, nil
}

func recordBatch(previous []endpointHistory, results []result) []endpointHistory {
	next := make([]endpointHistory, len(results))
	for i, r := range results {
		old := previous[i].Checks
		recent := old[max(0, len(old)-historyLimit+1):]
		// HTTP readers can still be rendering the previous snapshot
		checks := make([]observation, len(recent), len(recent)+1)
		copy(checks, recent)
		next[i] = endpointHistory{URL: r.target, Checks: append(checks, observation{
			CheckedAt: r.checkedAt.UTC(), Outcome: r.outcome, Status: r.status,
			ElapsedMS: float64(r.elapsed) / float64(time.Millisecond), Reason: r.reason,
		})}
	}
	return next
}

func saveHistory(path string, endpoints []endpointHistory) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".uptime-history-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(historyFile{Version: 1, Endpoints: endpoints})
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
