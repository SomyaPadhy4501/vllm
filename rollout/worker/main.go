// Rollout worker: runs the CanaryRollout workflow and its activities.
// You can kill it in the middle of a rollout; start it again and the
// rollout continues from where it stopped.
package main

import (
	"flag"
	"log"
	"os"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/SomyaPadhy4501/modelfleet/rollout"
)

func main() {
	gateway := flag.String("gateway", envOr("GATEWAY_ADMIN_URL", "http://localhost:8081"), "gateway admin API URL")
	temporalAddr := flag.String("temporal", envOr("TEMPORAL_ADDRESS", "localhost:7233"), "Temporal server address")
	namespace := flag.String("namespace", envOr("TEMPORAL_NAMESPACE", "default"), "Temporal namespace")
	flag.Parse()

	c, err := client.Dial(client.Options{HostPort: *temporalAddr, Namespace: *namespace})
	if err != nil {
		log.Fatalf("connect to Temporal at %s: %v", *temporalAddr, err)
	}
	defer c.Close()

	w := worker.New(c, rollout.TaskQueue, worker.Options{})
	w.RegisterWorkflow(rollout.CanaryRollout)
	w.RegisterActivity(&rollout.Activities{GatewayURL: *gateway, AdminToken: os.Getenv("ADMIN_TOKEN")})

	if err := w.Run(worker.InterruptCh()); err != nil {
		log.Fatal(err)
	}
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
