// Package routing is the gateway's routing table: for each model alias,
// which deployments get traffic and how much, and which workers are ready.
package routing

import (
	"errors"
	"math/rand/v2"
	"slices"
	"sync"
)

// Backend is one deployment behind an alias.
type Backend struct {
	Deployment string   `json:"deployment"`
	Weight     int      `json:"weight"` // percent of traffic, 0-100
	Workers    []string `json:"workers"`
	// Model is the name the deployment's vLLM server knows its model by
	// (its --served-model-name). The gateway puts it in the request's
	// "model" field, so clients only ever need the alias. Empty means
	// "forward the request unchanged".
	Model string `json:"model,omitempty"`
}

// Route says how an alias's traffic is split.
//
// Generation is a counter that only goes up. Every new route must have
// a bigger generation than the one in use, so an old, delayed update can
// never overwrite a newer one. (This is called a "fencing token".)
type Route struct {
	Generation int64     `json:"generation"`
	Backends   []Backend `json:"backends"`
}

// Stats counts the requests a deployment has served.
type Stats struct {
	Requests int64 `json:"requests"`
	Errors   int64 `json:"errors"`
}

// Choice is where Pick sends one request.
type Choice struct {
	Deployment string
	Worker     string
	Model      string
}

var (
	// ErrStale means the route was older than the one in use, so it was ignored.
	ErrStale = errors.New("stale route: a newer generation is already in use")
	// ErrUnknownAlias means no route exists for the requested model.
	ErrUnknownAlias = errors.New("unknown model alias")
	// ErrNoReadyWorker means every worker behind the alias is down or still loading.
	ErrNoReadyWorker = errors.New("no ready worker for this model")
)

// Table holds every alias's route, every deployment's stats and every
// worker's readiness. One mutex protects all three, because many
// requests use the table at once.
type Table struct {
	mu     sync.Mutex
	routes map[string]Route
	stats  map[string]*Stats
	// ready is nil until TrackReadiness is called. While it is nil every
	// worker counts as ready (handy for tests and for running without
	// health checks). After that, only workers marked ready get traffic.
	ready map[string]bool
}

func NewTable(routes map[string]Route) *Table {
	return &Table{routes: routes, stats: map[string]*Stats{}}
}

// TrackReadiness makes Pick use only workers that SetReady marked ready.
// Until a worker has been checked, it gets no traffic.
func (t *Table) TrackReadiness() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ready == nil {
		t.ready = map[string]bool{}
	}
}

// SetReady records whether a worker is ready to serve.
func (t *Table) SetReady(worker string, ready bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ready != nil {
		t.ready[worker] = ready
	}
}

// Workers lists every worker any route uses, without repeats.
func (t *Table) Workers() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var all []string
	for _, r := range t.routes {
		for _, b := range r.Backends {
			all = append(all, b.Workers...)
		}
	}
	slices.Sort(all)
	return slices.Compact(all)
}

func (t *Table) Get(alias string) (Route, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.routes[alias]
	return r, ok
}

// Publish installs a new route for an alias.
func (t *Table) Publish(alias string, r Route) error {
	total := 0
	for _, b := range r.Backends {
		if b.Weight < 0 {
			return errors.New("backend weights can't be negative")
		}
		if b.Weight > 0 && len(b.Workers) == 0 {
			return errors.New("a backend with traffic needs at least one worker")
		}
		total += b.Weight
	}
	if total != 100 {
		return errors.New("backend weights must add up to 100")
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	current := t.routes[alias]
	if r.Generation < current.Generation {
		return ErrStale
	}
	// Same generation = the same update arriving twice (a retry). Keeping
	// the current route makes retries harmless.
	if r.Generation > current.Generation {
		t.routes[alias] = r
	}
	return nil
}

// Pick chooses a deployment using the weights, then one of its ready
// workers. A deployment with no ready worker is skipped and its share
// goes to the others: during a rollout, if the new version's workers
// die, its traffic falls back to the old version instead of failing.
func (t *Table) Pick(alias string) (Choice, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.routes[alias]
	if !ok {
		return Choice{}, ErrUnknownAlias
	}

	type option struct {
		backend Backend
		ready   []string
	}
	var options []option
	total := 0
	for _, b := range r.Backends {
		if b.Weight <= 0 {
			continue
		}
		var ready []string
		for _, w := range b.Workers {
			if t.ready == nil || t.ready[w] {
				ready = append(ready, w)
			}
		}
		if len(ready) > 0 {
			options = append(options, option{b, ready})
			total += b.Weight
		}
	}
	if total == 0 {
		return Choice{}, ErrNoReadyWorker
	}

	n := rand.IntN(total) // a number from 0 to total-1
	for _, o := range options {
		if n < o.backend.Weight {
			worker := o.ready[rand.IntN(len(o.ready))]
			return Choice{Deployment: o.backend.Deployment, Worker: worker, Model: o.backend.Model}, nil
		}
		n -= o.backend.Weight
	}
	panic("unreachable: n is always below the sum of the weights")
}

// Record counts one finished request for a deployment.
func (t *Table) Record(deployment string, failed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.stats[deployment]
	if s == nil {
		s = &Stats{}
		t.stats[deployment] = s
	}
	s.Requests++
	if failed {
		s.Errors++
	}
}

func (t *Table) Stats(deployment string) Stats {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s := t.stats[deployment]; s != nil {
		return *s
	}
	return Stats{}
}
