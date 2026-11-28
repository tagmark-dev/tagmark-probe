// Command fieldmark-probe sends one canary through each model route a team
// uses, from the team's own CI, with the team's own key.
//
// It runs as a GitHub Action (action.yml) and reads its settings from the
// environment. See README.md.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	cfg, err := configFromEnv(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fieldmark-probe:", err)
		os.Exit(2)
	}
	if !run(ctx, cfg, os.Stdout) {
		os.Exit(1)
	}
}
