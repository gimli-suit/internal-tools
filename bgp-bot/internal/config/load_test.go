package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("writing %s: %v", name, err)
	}
	return path
}

const minimalTeams = `{"teams":[{"name":"billing","slack":{"alerts_channel":"C1"}}]}`

func TestLoadReadsTokensFromEnvFile(t *testing.T) {
	dir := t.TempDir()
	env := writeFile(t, dir, ".env", strings.Join([]string{
		"# a comment",
		"",
		`SLACK_BOT_TOKEN="xoxb-quoted"`,
		"SLACK_APP_TOKEN=xapp-plain",
		"APERTURE_BASE_URL=https://ai.corp.ts.net/",
	}, "\n"))
	cfg := writeFile(t, dir, "config.json", minimalTeams)

	got, err := Load(cfg, env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if got.SlackBotToken != "xoxb-quoted" {
		t.Errorf("SlackBotToken = %q, want the value with quotes stripped", got.SlackBotToken)
	}
	if got.SlackAppToken != "xapp-plain" {
		t.Errorf("SlackAppToken = %q", got.SlackAppToken)
	}
	if got.ApertureBaseURL != "https://ai.corp.ts.net/" {
		t.Errorf("ApertureBaseURL = %q", got.ApertureBaseURL)
	}
	if len(got.Teams) != 1 {
		t.Errorf("got %d teams, want 1", len(got.Teams))
	}
}

func TestRealEnvironmentBeatsTheEnvFile(t *testing.T) {
	// Deployments inject secrets as real environment variables from Setec;
	// a stale .env left in the image must not override them.
	t.Setenv("SLACK_BOT_TOKEN", "xoxb-from-environment")

	dir := t.TempDir()
	env := writeFile(t, dir, ".env", "SLACK_BOT_TOKEN=xoxb-from-file")
	cfg := writeFile(t, dir, "config.json", minimalTeams)

	got, err := Load(cfg, env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if got.SlackBotToken != "xoxb-from-environment" {
		t.Errorf("SlackBotToken = %q, want the real environment to win", got.SlackBotToken)
	}
}

func TestMissingEnvFileIsNotAnError(t *testing.T) {
	// In the cluster there is no .env at all; everything arrives as real
	// environment variables.
	t.Setenv("SLACK_BOT_TOKEN", "xoxb-from-environment")
	dir := t.TempDir()
	cfg := writeFile(t, dir, "config.json", minimalTeams)

	if _, err := Load(cfg, filepath.Join(dir, "does-not-exist")); err != nil {
		t.Errorf("Load with no .env: %v", err)
	}
}

func TestLoadReportsEveryMissingRequirementAtOnce(t *testing.T) {
	// Listing them one per run turns setup into a guessing game.
	t.Setenv("SLACK_BOT_TOKEN", "")
	dir := t.TempDir()
	cfg := writeFile(t, dir, "config.json", minimalTeams)

	_, err := Load(cfg, filepath.Join(dir, "none"))

	if err == nil {
		t.Fatal("got nil error with no tokens set")
	}
	if !strings.Contains(err.Error(), "SLACK_BOT_TOKEN") {
		t.Errorf("error %q does not name SLACK_BOT_TOKEN", err)
	}
}
