package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"github.com/SomyaPadhy4501/modelfleet/internal/routing"
)

// adminAPI is what the rollout workflow calls: read and change an alias's
// route, and read a deployment's request and error counts.
//
// If token is set, every call needs the header "Authorization: Bearer <token>".
// checkNow is poked after a route change so new workers get health-checked at once.
func adminAPI(table *routing.Table, token string, checkNow chan<- struct{}) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/routes/{alias}", func(w http.ResponseWriter, r *http.Request) {
		route, ok := table.Get(r.PathValue("alias"))
		if !ok {
			http.Error(w, "unknown alias", http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(route)
	})
	mux.HandleFunc("PUT /admin/routes/{alias}", func(w http.ResponseWriter, r *http.Request) {
		var route routing.Route
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&route); err != nil {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
		err := table.Publish(r.PathValue("alias"), route)
		if errors.Is(err, routing.ErrStale) {
			http.Error(w, err.Error(), http.StatusConflict) // 409: ignored, retrying won't help
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		select {
		case checkNow <- struct{}{}:
		default: // a check is already queued
		}
		log.Printf("route %s -> generation %d %v", r.PathValue("alias"), route.Generation, route.Backends)
	})
	mux.HandleFunc("GET /admin/stats/{deployment}", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(table.Stats(r.PathValue("deployment")))
	})

	if token == "" {
		return mux
	}
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(got, want) != 1 {
			http.Error(w, "missing or wrong admin token", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
}
