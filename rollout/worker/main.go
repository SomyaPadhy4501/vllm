// Rollout worker: runs the CanaryRollout workflow and its activities.
// You can kill it in the middle of a rollout; start it again and the
// rollout continues from where it stopped.
package main

import (
	"flag"
	"log"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/SomyaPadhy4501/modelfleet/rollout"
)

func main() {
	gateway := flag.String("gateway", "http://localhost:8080", "gateway URL")
	flag.Parse()

	// Connect to the Temporal server (localhost:7233 by default).
	c, err := client.Dial(client.Options{})
	if err != nil {
		log.Fatalf("connect to Temporal: %v", err)
	}
	defer c.Close()

	w := worker.New(c, rollout.TaskQueue, worker.Options{})
	w.RegisterWorkflow(rollout.CanaryRollout)
	w.RegisterActivity(&rollout.Activities{GatewayURL: *gateway})

	if err := w.Run(worker.InterruptCh()); err != nil {
		log.Fatal(err)
	}
}
