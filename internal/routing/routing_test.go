package routing

import "testing"

// The gateway must accept newer routes and repeats, and ignore older ones.
func TestGenerationFencing(t *testing.T) {
	a := Backend{Deployment: "A", Weight: 100, Workers: []string{"http://a"}}
	b := Backend{Deployment: "B", Weight: 100, Workers: []string{"http://b"}}
	table := NewTable(map[string]Route{"m": {Generation: 1, Backends: []Backend{a}}})

	if err := table.Publish("m", Route{Generation: 2, Backends: []Backend{b}}); err != nil {
		t.Fatalf("newer route: %v", err)
	}
	if err := table.Publish("m", Route{Generation: 2, Backends: []Backend{b}}); err != nil {
		t.Fatalf("repeated route (a retry): %v", err)
	}
	if err := table.Publish("m", Route{Generation: 1, Backends: []Backend{a}}); err != ErrStale {
		t.Fatalf("older route: got %v, want ErrStale", err)
	}
	if r, _ := table.Get("m"); r.Generation != 2 || r.Backends[0].Deployment != "B" {
		t.Fatalf("route in use: %+v", r)
	}
}
