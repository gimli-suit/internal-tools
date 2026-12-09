package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/bgp-bot/internal/config"
	"github.com/bgp-bot/internal/ghauth"
	"github.com/bgp-bot/internal/github"
)

// runGitHubCheck proves the GitHub App is wired up correctly, in the same
// spirit as -smoke-test for Slack: confirm the credential, the permissions,
// and — optionally — that an issue can actually be filed.
//
// Permissions are checked before anything is created, because a 403 raised
// while filing a real support request is the worst possible moment to
// discover the App was misconfigured.
func runGitHubCheck(cfg *config.Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	appID, err := strconv.ParseInt(os.Getenv("GITHUB_APP_ID"), 10, 64)
	if err != nil {
		return fmt.Errorf("GITHUB_APP_ID is not a number: %w", err)
	}
	installID, err := strconv.ParseInt(os.Getenv("GITHUB_APP_INSTALLATION_ID"), 10, 64)
	if err != nil {
		return fmt.Errorf("GITHUB_APP_INSTALLATION_ID is not a number: %w", err)
	}
	keyPath := os.Getenv("GITHUB_APP_PRIVATE_KEY_PATH")
	key, err := os.ReadFile(keyPath)
	if err != nil {
		return fmt.Errorf("reading GITHUB_APP_PRIVATE_KEY_PATH (%s): %w", keyPath, err)
	}

	app := ghauth.New(appID, installID, key, nil)
	perms, err := app.Verify(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("ok    authenticated as App %d, installation %d\n", appID, installID)
	fmt.Printf("ok    issues: %s\n", perms["issues"])
	for name, level := range perms {
		if name != "issues" {
			fmt.Printf("      also granted: %s: %s\n", name, level)
		}
	}

	if !*fileTestIssue {
		fmt.Println("\nPermissions look right. Re-run with -file-test-issue to file a real issue")
		fmt.Println("(it will be clearly marked as a test; close it afterwards).")
		return nil
	}

	owner, repo := os.Getenv("GITHUB_OWNER"), os.Getenv("GITHUB_REPO")
	if owner == "" || repo == "" {
		return fmt.Errorf("set GITHUB_OWNER and GITHUB_REPO to file a test issue")
	}

	gh := github.New(owner, repo, app.Token, nil)
	issue, err := gh.CreateSupportRequest(ctx, github.SupportRequest{
		Title:        "[bgp-bot test] please close — verifying issue creation",
		Severity:     "Sev4 - Low",
		Priority:     "P3 - Low",
		CustomerName: "N/A — automated test",
		TailnetID:    "N/A — automated test",
		Description: "This issue was filed by `bgp-bot -github-check -file-test-issue` to verify " +
			"that the GitHub App can create issues with the right template shape and labels. " +
			"Nothing is wrong. Please close it.",
		Requester: "bgp-bot setup check",
	}, "")
	if err != nil {
		return err
	}
	fmt.Printf("ok    filed test issue #%d: %s\n", issue.Number, issue.URL)
	fmt.Println("      check it renders like a real support request, then close it")
	return nil
}
