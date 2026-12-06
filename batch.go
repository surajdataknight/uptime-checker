package main

import (
	"context"
	"net/http"
	"sync"
)

func checkBatch(ctx context.Context, client *http.Client, targets []string, workers int) []result {
	type indexedResult struct {
		index int
		value result
	}
	jobs := make(chan int)
	results := make(chan indexedResult)
	var wg sync.WaitGroup
	n := min(workers, len(targets))
	wg.Add(n)
	for range n {
		go func() {
			defer wg.Done()
			for i := range jobs {
				if ctx.Err() != nil {
					return
				}
				results <- indexedResult{i, check(ctx, client, targets[i])}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for i := range targets {
			select {
			case jobs <- i:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(results)
	}()
	ordered := make([]result, len(targets))
	for r := range results {
		ordered[r.index] = r.value
	}
	return ordered
}
