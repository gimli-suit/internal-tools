// Command bgp-bot is a multi-team Best Go-To Person bot. See README.md.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/bgp-bot/internal/config"
	"github.com/bgp-bot/internal/findings"
	"github.com/bgp-bot/internal/notify"
	"github.com/bgp-bot/internal/slack"
)

var (
	configPath = flag.String("config", "config.json", "path to the teams config file")
	envPath    = flag.String("env", ".env", "path to the environment file; real environment variables win")
	smokeTest  = flag.Bool("smoke-test", false, "post one message per team to its configured channel, then exit")
	preview    = flag.Bool("preview", false, "post sample findings so the message format can be reviewed before real data flows")
	agentMode  = flag.Bool("agent", false, "serve reviews over HTTP; no credentials, no internet egress")
	botMode    = flag.Bool("bot", false, "drive the schedule, post to Slack, own the state")
	stateDir   = flag.String("state-dir", "state", "directory holding each team's tracker state")
	once       = flag.Bool("once", false, "with -bot, run one cycle per team and exit")
	healthAddr = flag.String("health-addr", ":8080", "address for the bot's /healthz endpoint")
	listenAddr = flag.String("listen-addr", ":4200", "address the agent serves reviews on")

	intakeMode    = flag.Bool("intake", false, "watch each team's request channel and file support requests as GitHub issues")
	githubCheck   = flag.Bool("github-check", false, "verify the GitHub App credential and permissions, then exit")
	fileTestIssue = flag.Bool("file-test-issue", false, "with -github-check, actually file a test issue")
)

func main() {
	flag.Parse()
	log.SetFlags(0)

	cfg, err := config.Load(*configPath, *envPath)
	if err != nil {
		log.Fatalf("bgp-bot: %v", err)
	}

	if *smokeTest {
		if err := runSmokeTest(cfg); err != nil {
			log.Fatalf("bgp-bot: smoke test failed: %v", err)
		}
		return
	}

	if *preview {
		if err := runPreview(cfg); err != nil {
			log.Fatalf("bgp-bot: preview failed: %v", err)
		}
		return
	}

	if *githubCheck {
		if err := runGitHubCheck(cfg); err != nil {
			log.Fatalf("bgp-bot: github check failed: %v", err)
		}
		return
	}

	if *intakeMode {
		if err := runIntake(cfg); err != nil {
			log.Fatalf("bgp-bot: %v", err)
		}
		return
	}

	if *agentMode {
		if err := runAgent(cfg); err != nil {
			log.Fatalf("bgp-bot: %v", err)
		}
		return
	}

	if *botMode {
		if err := runBot(cfg); err != nil {
			log.Fatalf("bgp-bot: %v", err)
		}
		return
	}

	log.Fatal("bgp-bot: no mode selected; pass one of -intake, -agent, -bot, -smoke-test, -preview, or -github-check")
}

// sampleActions are invented findings in the shape the model is asked to
// produce, covering every message variant. They exist so the output format
// can be reviewed and argued with before the bot is pointed at real data.
func sampleActions() []findings.Action {
	return []findings.Action{
		{Kind: findings.New, Finding: findings.Finding{
			Team: "billing", Source: "abacus", Class: "stripe webhook timeout",
			Severity: "error", Title: "Stripe webhook deliveries are timing out",
			Summary: "14 webhook deliveries exceeded the 30s deadline in the last 30 minutes. Affected events are not being retried automatically.",
			Evidence: []string{
				`{"level":"error","msg":"webhook delivery timeout","endpoint":"/stripe/events","elapsed_ms":30014}`,
				`{"level":"error","msg":"webhook delivery timeout","endpoint":"/stripe/events","elapsed_ms":30002}`,
			},
			Count: 14,
		}},
		{Kind: findings.Escalated, Reason: "rate increased by an order of magnitude", Finding: findings.Finding{
			Team: "billing", Source: "legacy-billing", Class: "invoice render failure",
			Severity: "critical", Title: "Invoice rendering is failing for most requests",
			Summary:  "Render failures went from 9 to 240 in one cycle. Customers opening an invoice see an error page.",
			Evidence: []string{`panic: runtime error: invalid memory address or nil pointer dereference`},
			Count:    240,
		}},
		{Kind: findings.Ongoing, Finding: findings.Finding{
			Team: "billing", Source: "abacus", Class: "dunning job backlog",
			Severity: "warn", Title: "Dunning job queue is not draining",
			Summary: "Queue depth has held above 5,000 for four hours without recovering.",
			Count:   1,
		}},
		{Kind: findings.Recovered, Reason: "absent for 2 consecutive review cycles", Finding: findings.Finding{
			Team: "billing", Source: "abacus", Class: "tax service connection refused",
			Severity: "error", Title: "Tax service connection failures",
		}},
	}
}

// runPreview posts the sample findings so a human can judge the format.
func runPreview(cfg *config.Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	client := slack.New(cfg.SlackBotToken, nil)
	id, err := client.AuthTest(ctx)
	if err != nil {
		return fmt.Errorf("checking token identity: %w", err)
	}
	fmt.Printf("ok    authenticated as @%s in %s\n", id.User, id.Team)

	for _, team := range cfg.Teams {
		if !team.Shadow() {
			// Refusing rather than warning: these are invented findings, and
			// posting them to a real alerts channel would have someone
			// investigating a problem that does not exist.
			fmt.Fprintf(os.Stderr, "SKIP  %-10s has no shadow_channel; refusing to post sample findings to a live alerts channel\n", team.Name)
			continue
		}

		msgs := notify.Messages(team, sampleActions(), []string{"grafana-mcp: not reachable from this host"})
		for i, m := range msgs {
			if _, err := client.PostMessage(ctx, m); err != nil {
				return fmt.Errorf("posting sample %d for %s: %w", i+1, team.Name, err)
			}
			// Slack allows roughly one post per second per channel.
			time.Sleep(1200 * time.Millisecond)
		}
		fmt.Printf("ok    %-10s posted %d sample messages to %s\n", team.Name, len(msgs), team.PostChannel())
	}
	return nil
}

// runSmokeTest proves the parts that cannot be tested offline: that the token
// is valid, that its scopes are sufficient, and that the bot has actually
// been invited to the channel it is configured to post in.
func runSmokeTest(cfg *config.Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client := slack.New(cfg.SlackBotToken, nil)

	// Identity first. A token from another app in the same workspace
	// authenticates perfectly and posts under that app's name, so checking
	// turns a confusing success into an obvious one.
	id, err := client.AuthTest(ctx)
	if err != nil {
		return fmt.Errorf("checking token identity: %w", err)
	}
	fmt.Printf("ok    authenticated as @%s (%s) in %s\n", id.User, id.UserID, id.Team)

	var failed bool
	for _, team := range cfg.Teams {
		channel := team.PostChannel()
		where := "alerts channel"
		if team.Shadow() {
			where = "shadow channel"
		}

		text := fmt.Sprintf(
			":wave: `bgp-bot` smoke test for *%s* — posting to this %s. "+
				"No review has run; this only checks that the token, scopes, and channel membership work.",
			team.Name, where)

		ts, err := client.PostMessage(ctx, slack.Message{Channel: channel, Text: text})
		if err != nil {
			fmt.Fprintf(os.Stderr, "FAIL  %-10s %s: %v\n", team.Name, channel, err)
			// Printed here rather than in the error itself, because only
			// this layer knows the handle Slack actually assigned.
			fmt.Fprintf(os.Stderr, "      the exact command is: /invite @%s\n", id.User)
			failed = true
			continue
		}
		fmt.Printf("ok    %-10s posted to %s (%s) at ts=%s\n", team.Name, channel, where, ts)

		if !team.Shadow() {
			fmt.Printf("      note: %s has no shadow_channel, so this went to the real alerts channel\n", team.Name)
		}
	}

	if failed {
		return fmt.Errorf("at least one team could not be posted to")
	}
	return nil
}
