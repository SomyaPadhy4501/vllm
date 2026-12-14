package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/SomyaPadhy4501/modelfleet/internal/routing"
)

// proxy forwards one chat request to a worker and streams the answer back.
type proxy struct {
	table  *routing.Table
	client *http.Client
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Read the whole body: we need the "model" field to choose a worker,
	// and then we forward it to that worker.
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

	choice, err := p.table.Pick(req.Model)
	switch {
	case errors.Is(err, routing.ErrUnknownAlias):
		http.Error(w, fmt.Sprintf("unknown model %q", req.Model), http.StatusNotFound)
		return
	case errors.Is(err, routing.ErrNoReadyWorker):
		w.Header().Set("Retry-After", "5")
		http.Error(w, "no worker for this model is ready yet; try again shortly", http.StatusServiceUnavailable)
		return
	}

	// Clients ask for the alias ("assistant-default"). The vLLM server
	// only knows its own model name, so swap it in.
	if choice.Model != "" {
		if body, err = setModel(body, choice.Model); err != nil {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
	}

	// Using r.Context() means that if the client goes away,
	// the request to the worker is cancelled too.
	out, err := http.NewRequestWithContext(r.Context(), "POST", choice.Worker+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		http.Error(w, "bad worker URL", http.StatusInternalServerError)
		return
	}
	out.Header.Set("Content-Type", "application/json")

	resp, err := p.client.Do(out)
	if err != nil {
		if r.Context().Err() == nil { // the client didn't give up, so the worker failed
			p.table.Record(choice.Deployment, true)
		}
		http.Error(w, "worker unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	// Pass the worker's status and headers back.
	for name, values := range resp.Header {
		w.Header()[name] = values
	}
	w.Header().Set("X-Served-By", choice.Deployment)
	w.WriteHeader(resp.StatusCode)

	broken, done := stream(w, resp.Body)

	// Count the request for the deployment's error rate, which is what
	// the rollout judges. A 5xx is the worker's fault, and so is a stream
	// that stopped before "data: [DONE]" (the worker crashed mid-answer)
	// unless the client was the one who hung up.
	isSSE := strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
	clientLeft := r.Context().Err() != nil
	failed := resp.StatusCode >= 500 || (!clientLeft && (broken || (isSSE && resp.StatusCode == http.StatusOK && !done)))
	if clientLeft && !failed {
		return // nothing to judge: the client hung up
	}
	p.table.Record(choice.Deployment, failed)
}

// stream copies the answer piece by piece, flushing each piece right away
// so tokens reach the client as soon as the worker sends them.
// It reports whether the stream broke instead of ending normally, and
// whether its last bytes held the SSE end marker "[DONE]".
func stream(w http.ResponseWriter, from io.Reader) (broken, done bool) {
	rc := http.NewResponseController(w)
	buf := make([]byte, 4096)
	var tail []byte // the last bytes seen, to spot "[DONE]"
	for {
		n, err := from.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return false, false // the client went away; not the worker's fault
			}
			rc.Flush()
			tail = append(tail, buf[:n]...)
			if len(tail) > 64 {
				tail = tail[len(tail)-64:]
			}
		}
		if err == io.EOF {
			return false, bytes.Contains(tail, []byte("[DONE]"))
		}
		if err != nil {
			log.Printf("stream from worker broke: %v", err)
			return true, false
		}
	}
}

// setModel replaces the "model" field of a JSON request body and keeps
// every other field as it was.
func setModel(body []byte, model string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	name, _ := json.Marshal(model)
	fields["model"] = name
	return json.Marshal(fields)
}
