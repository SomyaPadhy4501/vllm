// Gateway: the single front door clients call. It looks up the
// requested model alias, picks a deployment and worker, and streams the
// answer back.
//
// It also has a small admin API. The rollout workflow uses it to change
// the traffic split and to read each deployment's error counts.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"

	"github.com/SomyaPadhy4501/modelfleet/internal/routing"
)

func main() {
	port := flag.Int("port", 8080, "port to listen on")
	routesFile := flag.String("routes", "gateway/routes.json", "file with the starting route for each model alias")
	flag.Parse()

	data, err := os.ReadFile(*routesFile)
	if err != nil {
		log.Fatal(err)
	}
	var routes map[string]routing.Route
	if err := json.Unmarshal(data, &routes); err != nil {
		log.Fatalf("bad routes file: %v", err)
	}
	table := routing.NewTable(routes)

	http.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		proxy(table, w, r)
	})

	// Admin API (no login: for local development only).
	http.HandleFunc("GET /admin/routes/{alias}", func(w http.ResponseWriter, r *http.Request) {
		route, ok := table.Get(r.PathValue("alias"))
		if !ok {
			http.Error(w, "unknown alias", http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(route)
	})
	http.HandleFunc("PUT /admin/routes/{alias}", func(w http.ResponseWriter, r *http.Request) {
		var route routing.Route
		if err := json.NewDecoder(r.Body).Decode(&route); err != nil {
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
		log.Printf("route %s -> generation %d %v", r.PathValue("alias"), route.Generation, route.Backends)
	})
	http.HandleFunc("GET /admin/stats/{deployment}", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(table.Stats(r.PathValue("deployment")))
	})

	addr := fmt.Sprintf(":%d", *port)
	log.Printf("gateway listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}

// proxy forwards one chat request to a worker and streams the answer back.
func proxy(table *routing.Table, w http.ResponseWriter, r *http.Request) {
	// Read the whole body: we need the "model" field to choose a worker,
	// and then we forward the same bytes to that worker.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "could not read request body (limit 1 MB)", http.StatusBadRequest)
		return
	}
	var req struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	deployment, worker, ok := table.Pick(req.Model)
	if !ok {
		http.Error(w, fmt.Sprintf("unknown model %q", req.Model), http.StatusNotFound)
		return
	}

	// Using r.Context() means that if the client goes away,
	// the request to the worker is cancelled too.
	out, err := http.NewRequestWithContext(r.Context(), "POST", worker+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		http.Error(w, "bad worker URL", http.StatusInternalServerError)
		return
	}
	out.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(out)
	if err != nil {
		table.Record(deployment, true)
		http.Error(w, "worker unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	// A 5xx answer is the worker's fault, so it counts as an error.
	table.Record(deployment, resp.StatusCode >= 500)

	// Pass the worker's status and headers back.
	for name, values := range resp.Header {
		w.Header()[name] = values
	}
	w.WriteHeader(resp.StatusCode)

	// Copy the answer piece by piece, flushing each piece right away
	// so tokens reach the client as soon as the worker sends them.
	rc := http.NewResponseController(w)
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			w.Write(buf[:n])
			rc.Flush()
		}
		if err != nil {
			return // worker finished (or the stream broke)
		}
	}
}
