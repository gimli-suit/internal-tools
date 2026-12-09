package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/bgp-bot/internal/aperture"
	"github.com/bgp-bot/internal/config"
	"github.com/bgp-bot/internal/ghauth"
	"github.com/bgp-bot/internal/github"
	"github.com/bgp-bot/internal/intake"
	"github.com/bgp-bot/internal/pagerduty"
	"github.com/bgp-bot/internal/slack"
	"github.com/bgp-bot/internal/socketmode"
)

// runIntake watches each team's request channel and files support
// requests as GitHub issues.
//
// Unlike the health review, this runs as a single process. It needs
// inference, Slack, and GitHub — none of which are Aperture's
// customer-data connectors, so the no-egress split that Requirement Two
// depends on does not apply here.
func runIntake(cfg *config.Config) error {
	if cfg.SlackAppToken == "" {
		return fmt.Errorf("SLACK_APP_TOKEN is not set; Socket Mode cannot connect")
	}
	if cfg.ApertureBaseURL == "" {
		return fmt.Errorf("APERTURE_BASE_URL is not set")
	}

	handler, err := buildIntakeHandler(cfg)
	if err != nil {
		return err
	}

	// Identity first, as with the other modes: a token from the wrong app
	// authenticates perfectly and acts under that app's name.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	id, err := slack.New(cfg.SlackBotToken, nil).AuthTest(ctx)
	if err != nil {
		return fmt.Errorf("checking Slack identity: %w", err)
	}
	log.Printf("bgp-bot: intake running as @%s in %s", id.User, id.Team)

	watched := map[string]config.Team{}
	for _, team := range cfg.Teams {
		if team.Slack.RequestChannel == "" {
			log.Printf("bgp-bot: %s: no request_channel configured, not watching", team.Name)
			continue
		}
		watched[team.Slack.RequestChannel] = team
		where := team.Slack.RequestChannel
		if team.Shadow() {
			where += " (replies go to the thread; SHADOW mode affects alerts only)"
		}
		log.Printf("bgp-bot: %s: watching %s, filing to %s/%s",
			team.Name, where, os.Getenv("GITHUB_OWNER"), os.Getenv("GITHUB_REPO"))
	}
	if len(watched) == 0 {
		return fmt.Errorf("no team has a request_channel configured")
	}

	sm := socketmode.New(cfg.SlackAppToken, func(ctx context.Context, e socketmode.Event) {
		team, ok := watched[e.Channel]
		if !ok {
			return // a channel no team claims
		}
		if err := handler.Handle(ctx, team, e); err != nil {
			// Logged, not fatal. One failed request must not stop the bot
			// seeing the next one.
			log.Printf("bgp-bot: %s: handling message %s: %v", team.Name, e.TS, err)
		}
	})

	log.Printf("bgp-bot: connecting to Slack Socket Mode")
	sm.Run(ctx)
	log.Printf("bgp-bot: intake shutting down")
	return nil
}

// buildIntakeHandler assembles the handler from the configured services.
func buildIntakeHandler(cfg *config.Config) (*intake.Handler, error) {
	appID, err := strconv.ParseInt(os.Getenv("GITHUB_APP_ID"), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("GITHUB_APP_ID is not a number: %w", err)
	}
	installID, err := strconv.ParseInt(os.Getenv("GITHUB_APP_INSTALLATION_ID"), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("GITHUB_APP_INSTALLATION_ID is not a number: %w", err)
	}
	key, err := os.ReadFile(os.Getenv("GITHUB_APP_PRIVATE_KEY_PATH"))
	if err != nil {
		return nil, fmt.Errorf("reading the GitHub App private key: %w", err)
	}
	owner, repo := os.Getenv("GITHUB_OWNER"), os.Getenv("GITHUB_REPO")
	if owner == "" || repo == "" {
		return nil, fmt.Errorf("GITHUB_OWNER and GITHUB_REPO must be set")
	}

	app := ghauth.New(appID, installID, key, nil)
	// Checked at startup rather than on the first real request, which
	// would be the worst moment to discover the App is misconfigured.
	if _, err := app.Verify(context.Background()); err != nil {
		return nil, err
	}

	if err := os.MkdirAll(*stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating state directory %s: %w", *stateDir, err)
	}

	h := &intake.Handler{
		Extractor: intake.NewExtractor(aperture.New(cfg.ApertureBaseURL, nil)),
		Filer:     github.New(owner, repo, app.Token, nil),
		Poster:    slack.New(cfg.SlackBotToken, nil),
		StateDir:  *stateDir,
	}
	if cfg.PagerDutyToken != "" {
		h.OnCall = onCallName{pagerduty.New(cfg.PagerDutyToken, nil)}
	}
	return h, nil
}

// onCallName adapts the PagerDuty client to what intake needs, which is
// just a name to put in a Slack reply. Keeping the narrow interface in
// intake means that package does not depend on PagerDuty at all, and the
// handler's tests do not need a PagerDuty fake.
type onCallName struct{ c *pagerduty.Client }

func (o onCallName) CurrentOnCall(ctx context.Context, scheduleID string) (string, error) {
	oc, err := o.c.CurrentOnCall(ctx, scheduleID)
	if err != nil {
		return "", err
	}
	return oc.Name, nil
}
