package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SomyaPadhy4501/modelfleet/internal/routing"
)

// fakeWorker answers chat requests the way the test tells it to, and
// remembers the last request body it got.
type fakeWorker struct {
	status   int    // 0 = 200
	answer   string // the SSE body to send
	lastBody map[string]any
}

func (f *fakeWorker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/health" {
		w.WriteHeader(f.status)
		return
	}
	json.NewDecoder(r.Body).Decode(&f.lastBody)
	if f.status >= 400 {
		http.Error(w, "failed", f.status)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	io.WriteString(w, f.answer)
}

func newGateway(t *testing.T, backends ...routing.Backend) (*routing.Table, *httptest.Server) {
	t.Helper()
	table := routing.NewTable(map[string]routing.Route{"assistant-default": {Generation: 1, Backends: backends}})
	gw := httptest.NewServer(&proxy{table: table, client: http.DefaultClient})
	t.Cleanup(gw.Close)
	return table, gw
}

func chat(t *testing.T, gw *httptest.Server, model string) (*http.Response, string) {
	t.Helper()
	body := fmt.Sprintf(`{"model":%q,"max_tokens":3,"stream":true}`, model)
	resp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp, string(out)
}

// The client asks for the alias; the worker must get its own model name,
// with every other field left alone.
func TestProxySwapsInTheWorkersModelName(t *testing.T) {
	worker := &fakeWorker{answer: "data: {\"x\":1}\n\ndata: [DONE]\n\n"}
	ws := httptest.NewServer(worker)
	defer ws.Close()
	table, gw := newGateway(t, routing.Backend{Deployment: "A", Weight: 100, Workers: []string{ws.URL}, Model: "qwen3-32b"})

	resp, body := chat(t, gw, "assistant-default")
	if resp.StatusCode != 200 || !strings.Contains(body, "[DONE]") {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	if worker.lastBody["model"] != "qwen3-32b" || worker.lastBody["max_tokens"] != float64(3) || worker.lastBody["stream"] != true {
		t.Fatalf("worker got %v", worker.lastBody)
	}
	if got := resp.Header.Get("X-Served-By"); got != "A" {
		t.Fatalf("X-Served-By = %q", got)
	}
	if s := table.Stats("A"); s != (routing.Stats{Requests: 1, Errors: 0}) {
		t.Fatalf("stats %+v", s)
	}
}

// A 5xx, and a stream that ends without [DONE], both count as errors
// for the rollout to judge.
func TestProxyCountsFailures(t *testing.T) {
	cases := map[string]*fakeWorker{
		"5xx":              {status: 500},
		"stream cut short": {answer: "data: {\"x\":1}\n\n"},
	}
	for name, worker := range cases {
		t.Run(name, func(t *testing.T) {
			ws := httptest.NewServer(worker)
			defer ws.Close()
			table, gw := newGateway(t, routing.Backend{Deployment: "B", Weight: 100, Workers: []string{ws.URL}})
			chat(t, gw, "assistant-default")
			if s := table.Stats("B"); s != (routing.Stats{Requests: 1, Errors: 1}) {
				t.Fatalf("stats %+v, want 1 request and 1 error", s)
			}
		})
	}
}

func TestProxyAnswers503WhenNoWorkerIsReady(t *testing.T) {
	table, gw := newGateway(t, routing.Backend{Deployment: "A", Weight: 100, Workers: []string{"http://127.0.0.1:1"}})
	table.TrackReadiness() // and nothing marked ready

	resp, _ := chat(t, gw, "assistant-default")
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("got %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if resp, _ := chat(t, gw, "no-such-model"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown alias: got %d", resp.StatusCode)
	}
}

func TestIsReady(t *testing.T) {
	ready := httptest.NewServer(&fakeWorker{status: 200})
	defer ready.Close()
	loading := httptest.NewServer(&fakeWorker{status: 503})
	defer loading.Close()

	ctx := context.Background()
	if !isReady(ctx, http.DefaultClient, ready.URL) {
		t.Error("worker answering 200 should be ready")
	}
	if isReady(ctx, http.DefaultClient, loading.URL) {
		t.Error("worker answering 503 should not be ready")
	}
	if isReady(ctx, http.DefaultClient, "http://127.0.0.1:1") {
		t.Error("worker that refuses connections should not be ready")
	}
}

func TestAdminAPINeedsTheToken(t *testing.T) {
	table := routing.NewTable(map[string]routing.Route{"m": {Generation: 5, Backends: []routing.Backend{{Deployment: "A", Weight: 100, Workers: []string{"http://a"}}}}})
	admin := httptest.NewServer(adminAPI(table, "s3cret", make(chan struct{}, 1)))
	defer admin.Close()

	put := func(token string, generation int) int {
		body := fmt.Sprintf(`{"generation":%d,"backends":[{"deployment":"B","weight":100,"workers":["http://b"]}]}`, generation)
		req, _ := http.NewRequest("PUT", admin.URL+"/admin/routes/m", strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	if got := put("", 6); got != http.StatusUnauthorized {
		t.Errorf("no token: got %d, want 401", got)
	}
	if got := put("wrong", 6); got != http.StatusUnauthorized {
		t.Errorf("wrong token: got %d, want 401", got)
	}
	if got := put("s3cret", 4); got != http.StatusConflict {
		t.Errorf("older generation: got %d, want 409", got)
	}
	if got := put("s3cret", 6); got != http.StatusOK {
		t.Errorf("good token, newer generation: got %d, want 200", got)
	}
}
