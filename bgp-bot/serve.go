package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/bgp-bot/internal/aperture"
	"github.com/bgp-bot/internal/config"
	"github.com/bgp-bot/internal/cycle"
	"github.com/bgp-bot/internal/mcp"
	"github.com/bgp-bot/internal/review"
	"github.com/bgp-bot/internal/slack"
	"github.com/bgp-bot/internal/tools"
)

// reviewInterval is how often a team's health review runs.
//
// The per-team health_cron field in config is not honoured yet: a real cron
// parser is a dependency this does not need while every team runs on the
// same cadence. When one does not, this is where that changes.
const reviewInterval = 30 * time.Minute

// cycleTimeout bounds one review. Generous, because the gather loop makes
// several model calls, but finite so a wedged cycle cannot stall the
// schedule indefinitely.
const cycleTimeout = 10 * time.Minute

// runServe runs review cycles until the process is told to stop.
func runServe(cfg *config.Config) error {
	if cfg.ApertureBaseURL == "" {
		return fmt.Errorf("APERTURE_BASE_URL is not set; the review loop cannot run without it")
	}
	if err := os.MkdirAll(*stateDir, 0o700); err != nil {
		return fmt.Errorf("creating state directory %s: %w", *stateDir, err)
	}

	servers := map[string]*mcp.Client{}
	if cfg.GrafanaMCPURL != "" {
		servers["grafana"] = mcp.New(cfg.GrafanaMCPURL, nil)
	}
	if cfg.LogzuiMCPURL != "" {
		servers["logz"] = mcp.New(cfg.LogzuiMCPURL, nil)
	}
	if len(servers) == 0 {
		// Refused rather than warned. With no evidence source the model
		// would review nothing and report no problems every cycle, which
		// reads exactly like a healthy service.
		return fmt.Errorf("no MCP servers configured; set GRAFANA_MCP_URL and/or LOGZUI_MCP_URL")
	}

	runner := &cycle.Runner{
		Reviewer: &review.Reviewer{
			LLM:   aperture.New(cfg.ApertureBaseURL, nil),
			Tools: tools.New(servers),
		},
		Poster:   slack.New(cfg.SlackBotToken, nil),
		StateDir: *stateDir,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go serveHealth(ctx)

	for _, team := range cfg.Teams {
		where := "alerts channel " + team.PostChannel()
		if team.Shadow() {
			where = "SHADOW channel " + team.PostChannel() + " (no group pings)"
		}
		log.Printf("bgp-bot: %s: reviewing every %s, posting to %s", team.Name, reviewInterval, where)
	}

	if *once {
		runAllTeams(ctx, runner, cfg.Teams)
		return nil
	}

	// Run immediately rather than waiting out the first interval: a pod
	// that restarts should not leave a 30-minute hole in coverage.
	runAllTeams(ctx, runner, cfg.Teams)

	ticker := time.NewTicker(reviewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("bgp-bot: shutting down")
			return nil
		case <-ticker.C:
			runAllTeams(ctx, runner, cfg.Teams)
		}
	}
}

// runAllTeams reviews every team concurrently.
//
// One team's failure must not delay or cancel another's: they share nothing
// but the process, and a slow or broken review for one should not cost
// another its cycle.
func runAllTeams(ctx context.Context, runner *cycle.Runner, teams []config.Team) {
	var wg sync.WaitGroup
	for _, team := range teams {
		wg.Add(1)
		go func(t config.Team) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, cycleTimeout)
			defer cancel()

			started := time.Now()
			if err := runner.RunTeam(cctx, t, started); err != nil {
				// Logged, not fatal. A failed cycle is normal operational
				// noise — a model timeout, a flaky dependency — and the
				// next cycle should still run.
				log.Printf("bgp-bot: %s: cycle failed after %s: %v", t.Name, time.Since(started).Round(time.Second), err)
				return
			}
			log.Printf("bgp-bot: %s: cycle completed in %s", t.Name, time.Since(started).Round(time.Second))
		}(team)
	}
	wg.Wait()
}

// serveHealth exposes /healthz for the kubelet probes.
//
// It reports process liveness only, deliberately not review success: a
// failing review is a reporting problem, and restarting the pod over it
// would lose the schedule without fixing anything.
func serveHealth(ctx context.Context) {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, "ok")
	})

	srv := &http.Server{
		Addr:              *healthAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdownCtx)
	}()

	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Printf("bgp-bot: health server: %v", err)
	}
}
