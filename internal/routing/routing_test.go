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

func TestPublishRejectsBadRoutes(t *testing.T) {
	table := NewTable(map[string]Route{})
	bad := map[string]Route{
		"weights below 100":  {Generation: 1, Backends: []Backend{{Deployment: "A", Weight: 90, Workers: []string{"http://a"}}}},
		"negative weight":    {Generation: 1, Backends: []Backend{{Deployment: "A", Weight: 110, Workers: []string{"http://a"}}, {Deployment: "B", Weight: -10, Workers: []string{"http://b"}}}},
		"traffic, no worker": {Generation: 1, Backends: []Backend{{Deployment: "A", Weight: 100}}},
	}
	for name, r := range bad {
		if err := table.Publish("m", r); err == nil {
			t.Errorf("%s: accepted, want an error", name)
		}
	}
}

// Once readiness is tracked, a worker gets traffic only after it is marked
// ready, and a deployment with no ready worker hands its share to the others.
func TestPickUsesOnlyReadyWorkers(t *testing.T) {
	table := NewTable(map[string]Route{"m": {Generation: 1, Backends: []Backend{
		{Deployment: "A", Weight: 75, Workers: []string{"http://a1", "http://a2"}, Model: "model-a"},
		{Deployment: "B", Weight: 25, Workers: []string{"http://b1"}, Model: "model-b"},
	}}})
	table.TrackReadiness()

	if _, err := table.Pick("m"); err != ErrNoReadyWorker {
		t.Fatalf("nothing checked yet: got %v, want ErrNoReadyWorker", err)
	}

	table.SetReady("http://a2", true)
	for range 200 {
		c, err := table.Pick("m")
		if err != nil {
			t.Fatal(err)
		}
		if c.Worker != "http://a2" || c.Deployment != "A" || c.Model != "model-a" {
			t.Fatalf("only a2 is ready, but picked %+v", c)
		}
	}

	table.SetReady("http://b1", true)
	counts := map[string]int{}
	for range 4000 {
		c, _ := table.Pick("m")
		counts[c.Deployment]++
	}
	// B should get about 25% (1000 of 4000). Allow plenty of room for chance.
	if counts["B"] < 800 || counts["B"] > 1200 {
		t.Fatalf("B got %d of 4000 picks, want about 1000", counts["B"])
	}

	if _, err := table.Pick("other"); err != ErrUnknownAlias {
		t.Fatalf("unknown alias: got %v", err)
	}
}

func TestWorkersListsEachOnce(t *testing.T) {
	table := NewTable(map[string]Route{
		"m1": {Generation: 1, Backends: []Backend{{Deployment: "A", Weight: 100, Workers: []string{"http://a", "http://b"}}}},
		"m2": {Generation: 1, Backends: []Backend{{Deployment: "A", Weight: 100, Workers: []string{"http://a"}}}},
	})
	if got := table.Workers(); len(got) != 2 || got[0] != "http://a" || got[1] != "http://b" {
		t.Fatalf("Workers() = %v", got)
	}
}
