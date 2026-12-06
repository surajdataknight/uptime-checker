package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// historyRecovery describes a saved history file that could not be used
type historyRecovery struct {
	cause  error
	backup string // where the unusable file was moved
}

// loadHistory matches saved checks to targets. an unusable file is moved
// aside, so it never blocks monitoring and later saves never overwrite it
func loadHistory(path string, targets []string) ([]endpointHistory, *historyRecovery, error) {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	byURL := make(map[string][]endpointHistory)
	var recovered *historyRecovery
	if err == nil {
		saved, err := parseHistory(data)
		if err != nil {
			backup, moveErr := moveAside(path)
			if moveErr != nil {
				return nil, nil, fmt.Errorf("history %s could not be used (%v) or moved aside: %w", path, err, moveErr)
			}
			recovered = &historyRecovery{cause: err, backup: backup}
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
	return entries, recovered, nil
}

func parseHistory(data []byte) (historyFile, error) {
	var saved historyFile
	if err := json.Unmarshal(data, &saved); err != nil {
		return historyFile{}, err
	}
	if saved.Version != 1 {
		return historyFile{}, fmt.Errorf("unsupported history version %d", saved.Version)
	}
	if saved.Endpoints == nil {
		return historyFile{}, errors.New("history has no endpoints list")
	}
	return saved, nil
}

// moveAside renames path to a new unique name beside it. the name keeps the
// .history.json suffix so ignore rules for history files still match it
func moveAside(path string) (string, error) {
	stem := strings.TrimSuffix(filepath.Base(path), ".history.json")
	f, err := os.CreateTemp(filepath.Dir(path), stem+".damaged-*.history.json")
	if err != nil {
		return "", err
	}
	backup := filepath.Clean(f.Name())
	f.Close()
	if err := os.Rename(path, backup); err != nil {
		os.Remove(backup)
		return "", err
	}
	return backup, nil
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
