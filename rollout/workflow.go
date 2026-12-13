// Package rollout moves a model alias from a stable deployment to a new
// (candidate) deployment a little at a time, using a Temporal workflow.
//
// Why Temporal? Temporal saves every step the workflow takes. If the
// worker running it crashes, a new worker replays those saved steps,
// rebuilds the workflow's variables, and carries on. So a rollout is
// never left stuck halfway.
package rollout

import (
	"fmt"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/SomyaPadhy4501/modelfleet/internal/routing"
)

// TaskQueue is where the worker listens for rollout work.
const TaskQueue = "modelfleet-rollouts"

type Deployment struct {
	ID      string   `json:"id"`
	Workers []string `json:"workers"`
}

// Input describes one rollout.
type Input struct {
	Alias        string     `json:"alias"`
	Stable       Deployment `json:"stable"`
	Candidate    Deployment `json:"candidate"`
	Steps        []int      `json:"steps"`          // candidate traffic %, e.g. [5, 25, 50, 100]
	BakeSeconds  int        `json:"bake_seconds"`   // how long each step runs before we check it
	MaxErrorRate float64    `json:"max_error_rate"` // e.g. 0.02 = roll back above 2% errors
}

// State is what the "status" query returns, and the final result.
type State struct {
	Stage  string       `json:"stage"` // e.g. "Canary 25%", "Promoted", "RolledBack"
	Reason string       `json:"reason,omitempty"`
	Steps  []StepResult `json:"steps"`
}

// StepResult is the candidate's traffic during one step.
type StepResult struct {
	Percent  int   `json:"percent"`
	Requests int64 `json:"requests"`
	Errors   int64 `json:"errors"`
}

// CanaryRollout is the workflow.
//
// Rule for workflow code: it must do the same thing every time it is
// replayed. So no time.Now, no random numbers, no network calls here.
// Waiting uses workflow timers, and anything that talks to the outside
// world is an activity (see activities.go).
func CanaryRollout(ctx workflow.Context, in Input) (State, error) {
	state := State{Stage: "WaitingForCandidate"}

	// Let anyone ask "what is the rollout doing?" with a "status" query.
	err := workflow.SetQueryHandler(ctx, "status", func() (State, error) { return state, nil })
	if err != nil {
		return state, err
	}

	// If an activity fails (say the gateway is briefly down), Temporal
	// retries it: after 1s, 2s, 4s, ... up to 5 tries.
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 5},
	})
	var a *Activities // used only to name the activities below

	// 1. Wait until the candidate's workers have loaded the model.
	// WaitForReady fails while a worker is still starting, and Temporal
	// keeps retrying it for up to 5 minutes.
	readyCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout:    10 * time.Second,
		ScheduleToCloseTimeout: 5 * time.Minute,
		RetryPolicy:            &temporal.RetryPolicy{MaximumInterval: 5 * time.Second},
	})
	if err := workflow.ExecuteActivity(readyCtx, a.WaitForReady, in.Candidate.Workers).Get(ctx, nil); err != nil {
		state.Stage, state.Reason = "CandidateNotReady", err.Error()
		return state, nil // traffic was never moved, so nothing to undo
	}

	// 2. Find the route's current generation. Each route we publish gets
	// the next number, so the gateway can ignore old, delayed updates.
	var generation int64
	if err := workflow.ExecuteActivity(ctx, a.GetGeneration, in.Alias).Get(ctx, &generation); err != nil {
		return state, err
	}
	publish := func(backends ...routing.Backend) error {
		generation++
		route := routing.Route{Generation: generation, Backends: backends}
		return workflow.ExecuteActivity(ctx, a.PublishRoute, in.Alias, route).Get(ctx, nil)
	}
	rollback := func(reason string) (State, error) {
		state.Stage, state.Reason = "RolledBack", reason
		return state, publish(routing.Backend{Deployment: in.Stable.ID, Weight: 100, Workers: in.Stable.Workers})
	}

	abort := workflow.GetSignalChannel(ctx, "abort")

	// 3. Move traffic one step at a time.
	for _, percent := range in.Steps {
		state.Stage = fmt.Sprintf("Canary %d%%", percent)
		err := publish(
			routing.Backend{Deployment: in.Stable.ID, Weight: 100 - percent, Workers: in.Stable.Workers},
			routing.Backend{Deployment: in.Candidate.ID, Weight: percent, Workers: in.Candidate.Workers},
		)
		if err != nil {
			return state, err
		}

		var before, after routing.Stats
		if err := workflow.ExecuteActivity(ctx, a.GetStats, in.Candidate.ID).Get(ctx, &before); err != nil {
			return state, err
		}

		// Bake: wait BakeSeconds, unless an "abort" signal arrives first.
		// The timer is stored by Temporal, so it keeps running even if
		// our worker crashes.
		aborted, abortReason := false, ""
		timer := workflow.NewTimer(ctx, time.Duration(in.BakeSeconds)*time.Second)
		selector := workflow.NewSelector(ctx)
		selector.AddFuture(timer, func(workflow.Future) {})
		selector.AddReceive(abort, func(c workflow.ReceiveChannel, _ bool) {
			c.Receive(ctx, &abortReason)
			aborted = true
		})
		selector.Select(ctx)
		if aborted {
			return rollback("aborted: " + abortReason)
		}

		if err := workflow.ExecuteActivity(ctx, a.GetStats, in.Candidate.ID).Get(ctx, &after); err != nil {
			return state, err
		}

		// Judge the step: how many candidate requests failed during the bake?
		step := StepResult{Percent: percent, Requests: after.Requests - before.Requests, Errors: after.Errors - before.Errors}
		state.Steps = append(state.Steps, step)
		if step.Requests == 0 {
			return rollback(fmt.Sprintf("no traffic reached the candidate at %d%%", percent))
		}
		errorRate := float64(step.Errors) / float64(step.Requests)
		if errorRate > in.MaxErrorRate {
			return rollback(fmt.Sprintf("candidate error rate %.1f%% at %d%% is above the %.1f%% limit",
				100*errorRate, percent, 100*in.MaxErrorRate))
		}
	}

	// 4. Every step passed: the candidate takes all the traffic.
	state.Stage = "Promoted"
	return state, publish(routing.Backend{Deployment: in.Candidate.ID, Weight: 100, Workers: in.Candidate.Workers})
}
