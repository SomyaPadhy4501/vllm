package main

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/SomyaPadhy4501/modelfleet/internal/routing"
)

// watchHealth checks every worker's GET /health over and over, and tells
// the routing table which workers are ready. A vLLM server answers 200
// only once its model is loaded; the mock worker answers 503 while it is
// "starting". Anything else (an error, a timeout, a refused connection)
// counts as not ready.
//
// It checks right away whenever something arrives on checkNow (the admin
// API sends one after a route change, so new workers are checked within
// milliseconds instead of at the next tick). firstRound runs once, after
// the first round of checks.
func watchHealth(ctx context.Context, table *routing.Table, client *http.Client, every time.Duration, checkNow <-chan struct{}, firstRound func()) {
	checkAll := func() {
		var wg sync.WaitGroup
		for _, worker := range table.Workers() {
			wg.Go(func() { table.SetReady(worker, isReady(ctx, client, worker)) })
		}
		wg.Wait()
	}

	checkAll()
	firstRound()

	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-checkNow:
		}
		checkAll()
	}
}

func isReady(ctx context.Context, client *http.Client, worker string) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", worker+"/health", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}
