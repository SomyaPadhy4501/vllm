package rollout

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"

	"github.com/SomyaPadhy4501/modelfleet/internal/routing"
)

// runWorkflow runs a rollout in Temporal's test environment with fake
// activities. Timers are skipped, so it finishes instantly.
// In each step, the candidate gets 100 requests and errorPercent of them fail.
// It returns the final state and every route the workflow published.
func runWorkflow(t *testing.T, errorPercent int64) (State, []routing.Route) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterActivity(&Activities{})

	var published []routing.Route
	var stats routing.Stats
	env.OnActivity("WaitForReady", mock.Anything, mock.Anything).Return(nil)
	env.OnActivity("GetGeneration", mock.Anything, mock.Anything).Return(int64(1), nil)
	env.OnActivity("PublishRoute", mock.Anything, mock.Anything, mock.Anything).Return(
		func(_ context.Context, _ string, r routing.Route) error {
			published = append(published, r)
			return nil
		})
	// GetStats runs before and after each bake; the "after" call sees
	// 100 more requests than the "before" call.
	env.OnActivity("GetStats", mock.Anything, mock.Anything).Return(
		func(context.Context, string) (routing.Stats, error) {
			stats.Requests += 50
			stats.Errors += errorPercent / 2
			return stats, nil
		})

	env.ExecuteWorkflow(CanaryRollout, Input{
		Alias:        "assistant-default",
		Stable:       Deployment{ID: "A", Workers: []string{"http://a"}},
		Candidate:    Deployment{ID: "B", Workers: []string{"http://b"}},
		Steps:        []int{5, 50, 100},
		BakeSeconds:  60,
		MaxErrorRate: 0.02,
	})
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	var state State
	env.GetWorkflowResult(&state)
	return state, published
}

func TestHealthyCandidateIsPromoted(t *testing.T) {
	state, routes := runWorkflow(t, 0)
	if state.Stage != "Promoted" {
		t.Fatalf("stage %q (%s), want Promoted", state.Stage, state.Reason)
	}
	// 3 canary steps, then 100% to B. Generations go 2, 3, 4, 5.
	last := routes[len(routes)-1]
	if len(routes) != 4 || last.Generation != 5 || last.Backends[0].Deployment != "B" {
		t.Fatalf("published routes: %+v", routes)
	}
}

func TestFailingCandidateIsRolledBack(t *testing.T) {
	state, routes := runWorkflow(t, 10) // 10% errors, limit is 2%
	if state.Stage != "RolledBack" {
		t.Fatalf("stage %q, want RolledBack", state.Stage)
	}
	// The 5% step, then straight back to 100% A.
	last := routes[len(routes)-1]
	if len(routes) != 2 || last.Backends[0].Deployment != "A" || last.Backends[0].Weight != 100 {
		t.Fatalf("published routes: %+v", routes)
	}
}

// TestReplay replays real rollout histories (recorded from the demo)
// against the current code. If a code change would break rollouts that
// are already running, this test fails.
func TestReplay(t *testing.T) {
	files, _ := filepath.Glob("testdata/*.json")
	if len(files) == 0 {
		t.Fatal("no histories in testdata/")
	}
	for _, f := range files {
		replayer := worker.NewWorkflowReplayer()
		replayer.RegisterWorkflow(CanaryRollout)
		if err := replayer.ReplayWorkflowHistoryFromJSONFile(nil, f); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}
