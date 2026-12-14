// Gateway: the single front door clients call. It looks up the
// requested model alias, picks a deployment and a ready worker, and
// streams the answer back.
//
// It listens on two ports:
//   - the public port (8080) serves POST /v1/chat/completions, plus
//     /healthz and /readyz for Kubernetes;
//   - the admin port (8081) is the API the rollout workflow uses to
//     change the traffic split and read error counts. In Kubernetes only
//     an internal Service exposes it, and it can require a token.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/SomyaPadhy4501/modelfleet/internal/routing"
)

func main() {
	port := flag.Int("port", 8080, "public port (chat requests and health endpoints)")
	adminPort := flag.Int("admin-port", 8081, "admin API port (routes and stats); keep it off the internet")
	routesFile := flag.String("routes", "gateway/routes.json", "file with the starting route for each model alias")
	healthEvery := flag.Duration("health-interval", 2*time.Second, "how often to check each worker's /health (0 = never check, treat all as ready)")
	dialTimeout := flag.Duration("dial-timeout", 3*time.Second, "give up connecting to a worker after this long")
	firstByteTimeout := flag.Duration("first-byte-timeout", 60*time.Second, "give up if a worker sends no response headers for this long")
	drainTimeout := flag.Duration("drain-timeout", 30*time.Second, "on shutdown, how long to let streams that are still running finish")
	flag.Parse()
	adminToken := os.Getenv("ADMIN_TOKEN") // empty = admin API needs no token (local development)

	data, err := os.ReadFile(*routesFile)
	if err != nil {
		log.Fatal(err)
	}
	var routes map[string]routing.Route
	if err := json.Unmarshal(data, &routes); err != nil {
		log.Fatalf("bad routes file: %v", err)
	}
	table := routing.NewTable(routes)

	client := &http.Client{Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: *dialTimeout}).DialContext,
		ResponseHeaderTimeout: *firstByteTimeout,
		MaxIdleConnsPerHost:   100,
		IdleConnTimeout:       90 * time.Second,
	}}

	// SIGTERM is how Kubernetes asks a pod to stop.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Check workers' health in the background. The gateway reports itself
	// ready only after the first round, so it never starts out sending
	// traffic to workers it knows nothing about.
	var ready, draining atomic.Bool
	checkNow := make(chan struct{}, 1)
	if *healthEvery > 0 {
		table.TrackReadiness()
		go watchHealth(ctx, table, client, *healthEvery, checkNow, func() { ready.Store(true) })
	} else {
		ready.Store(true)
	}

	public := http.NewServeMux()
	public.Handle("POST /v1/chat/completions", &proxy{table: table, client: client})
	public.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok") // liveness: the process is running
	})
	public.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if !ready.Load() || draining.Load() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ready")
	})

	servers := []*http.Server{
		newServer(*port, public),
		newServer(*adminPort, adminAPI(table, adminToken, checkNow)),
	}
	for _, s := range servers {
		go func() {
			log.Printf("gateway listening on %s", s.Addr)
			if err := s.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				log.Fatal(err)
			}
		}()
	}

	<-ctx.Done()
	// Shutting down: first fail /readyz so Kubernetes stops sending new
	// requests here, then let the streams that are still running finish.
	log.Printf("shutting down: draining for up to %s", *drainTimeout)
	draining.Store(true)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), *drainTimeout)
	defer cancel()
	for _, s := range servers {
		if err := s.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown %s: %v", s.Addr, err)
		}
	}
}

func newServer(port int, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              fmt.Sprintf(":%d", port),
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		// No WriteTimeout: a streamed answer can take minutes.
	}
}
