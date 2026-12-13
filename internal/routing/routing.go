// Package routing is the gateway's routing table: for each model alias,
// which deployments get traffic and how much.
package routing

import (
	"errors"
	"math/rand/v2"
	"sync"
)

// Backend is one deployment behind an alias.
type Backend struct {
	Deployment string   `json:"deployment"`
	Weight     int      `json:"weight"` // percent of traffic, 0-100
	Workers    []string `json:"workers"`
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

// ErrStale means the route was older than the one in use, so it was ignored.
var ErrStale = errors.New("stale route: a newer generation is already in use")

// Table holds every alias's route and every deployment's stats.
// One mutex protects both, because many requests use it at once.
type Table struct {
	mu     sync.Mutex
	routes map[string]Route
	stats  map[string]*Stats
}

func NewTable(routes map[string]Route) *Table {
	return &Table{routes: routes, stats: map[string]*Stats{}}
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

// Pick chooses a deployment using the weights, then one of its workers.
func (t *Table) Pick(alias string) (deployment, worker string, ok bool) {
	r, ok := t.Get(alias)
	if !ok {
		return "", "", false
	}
	n := rand.IntN(100) // a number from 0 to 99
	for _, b := range r.Backends {
		if n < b.Weight {
			return b.Deployment, b.Workers[rand.IntN(len(b.Workers))], true
		}
		n -= b.Weight
	}
	return "", "", false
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
