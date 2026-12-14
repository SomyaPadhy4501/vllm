package rollout

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"go.temporal.io/sdk/temporal"

	"github.com/SomyaPadhy4501/modelfleet/internal/routing"
)

// Activities are the steps that talk to the outside world (the gateway
// and the workers). Temporal may run an activity more than once if it
// fails or times out, so each one must be safe to repeat.
type Activities struct {
	GatewayURL string // the gateway's admin API, e.g. http://localhost:8081
	AdminToken string // sent as "Authorization: Bearer <token>" if set
}

// WaitForReady returns an error if any worker is not ready yet.
// The workflow's retry policy calls it again until they all are.
func (a *Activities) WaitForReady(ctx context.Context, workers []string) error {
	for _, w := range workers {
		if err := call(ctx, "GET", w+"/health", "", nil, nil); err != nil {
			return fmt.Errorf("worker %s not ready: %w", w, err)
		}
	}
	return nil
}

// GetGeneration returns the generation of the alias's current route.
func (a *Activities) GetGeneration(ctx context.Context, alias string) (int64, error) {
	var route routing.Route
	err := call(ctx, "GET", a.GatewayURL+"/admin/routes/"+alias, a.AdminToken, nil, &route)
	return route.Generation, err
}

// PublishRoute sends a new route to the gateway. Sending the same route
// twice is fine (the gateway ignores the repeat), so retries are safe.
func (a *Activities) PublishRoute(ctx context.Context, alias string, route routing.Route) error {
	return call(ctx, "PUT", a.GatewayURL+"/admin/routes/"+alias, a.AdminToken, route, nil)
}

// GetStats returns the gateway's request and error counts for a deployment.
func (a *Activities) GetStats(ctx context.Context, deployment string) (routing.Stats, error) {
	var stats routing.Stats
	err := call(ctx, "GET", a.GatewayURL+"/admin/stats/"+deployment, a.AdminToken, nil, &stats)
	return stats, err
}

// call sends a JSON request and decodes the JSON answer into out.
func call(ctx context.Context, method, url, token string, in, out any) error {
	var body bytes.Buffer
	if in != nil {
		json.NewEncoder(&body).Encode(in)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, &body)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusConflict {
		// The gateway already has a newer route. Retrying can't fix
		// that, so tell Temporal not to retry.
		return temporal.NewNonRetryableApplicationError("gateway has a newer route", "StaleRoute", nil)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		// A wrong token won't fix itself, so don't retry.
		return temporal.NewNonRetryableApplicationError("gateway rejected the admin token", "Unauthorized", nil)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s %s: HTTP %d", method, url, resp.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}
