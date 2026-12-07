package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func chdir(t *testing.T, dir string) {
	t.Helper()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(orig) })
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

var appEnvVars = []string{
	"GITHUB_APP_ID",
	"GITHUB_APP_INSTALLATION_ID",
	"GITHUB_APP_PRIVATE_KEY",
	"GITHUB_APP_PRIVATE_KEY_PATH",
	"BUILDKITE_API_TOKEN",
}

func clearEnv(t *testing.T) {
	t.Helper()
	for _, key := range appEnvVars {
		orig := os.Getenv(key)
		os.Unsetenv(key)
		t.Cleanup(func() {
			if orig != "" {
				os.Setenv(key, orig)
			}
		})
	}
}

func setAppEnv(t *testing.T) {
	t.Helper()
	os.Setenv("GITHUB_APP_ID", "12345")
	os.Setenv("GITHUB_APP_INSTALLATION_ID", "67890")
	os.Setenv("GITHUB_APP_PRIVATE_KEY", "fake-pem-content")
	t.Cleanup(func() {
		for _, key := range appEnvVars {
			os.Unsetenv(key)
		}
	})
}

const validConfig = `{
  "prodver_url": "http://prodver/control",
  "shard_name": "shard1",
  "github_org": "tailscale",
  "github_repo": "corp",
  "project_number": 42
}`

func TestLoadSuccess(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	clearEnv(t)
	setAppEnv(t)

	writeFile(t, dir, "config.json", validConfig)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.GitHubAppID != 12345 {
		t.Errorf("got app ID %d, want %d", cfg.GitHubAppID, 12345)
	}
	if cfg.GitHubAppInstallationID != 67890 {
		t.Errorf("got installation ID %d, want %d", cfg.GitHubAppInstallationID, 67890)
	}
	if string(cfg.GitHubAppPrivateKey) != "fake-pem-content" {
		t.Errorf("got private key %q, want %q", cfg.GitHubAppPrivateKey, "fake-pem-content")
	}
	if cfg.ProdverURL != "http://prodver/control" {
		t.Errorf("got prodver_url %q, want %q", cfg.ProdverURL, "http://prodver/control")
	}
	if cfg.ShardName != "shard1" {
		t.Errorf("got shard_name %q, want %q", cfg.ShardName, "shard1")
	}
	if cfg.GitHubOrg != "tailscale" {
		t.Errorf("got github_org %q, want %q", cfg.GitHubOrg, "tailscale")
	}
	if cfg.GitHubRepo != "corp" {
		t.Errorf("got github_repo %q, want %q", cfg.GitHubRepo, "corp")
	}
	if len(cfg.Projects) != 1 || cfg.Projects[0].ProjectNumber != 42 {
		t.Errorf("got projects %+v, want [{ProjectNumber:42}]", cfg.Projects)
	}
}

func TestLoadMissingAppID(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	clearEnv(t)

	os.Setenv("GITHUB_APP_INSTALLATION_ID", "67890")
	os.Setenv("GITHUB_APP_PRIVATE_KEY", "fake-pem")
	t.Cleanup(func() {
		os.Unsetenv("GITHUB_APP_INSTALLATION_ID")
		os.Unsetenv("GITHUB_APP_PRIVATE_KEY")
	})

	writeFile(t, dir, "config.json", validConfig)

	_, err := Load()
	if err == nil {
		t.Fatal("expected error for missing GITHUB_APP_ID")
	}
}

func TestLoadMissingInstallationID(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	clearEnv(t)

	os.Setenv("GITHUB_APP_ID", "12345")
	os.Setenv("GITHUB_APP_PRIVATE_KEY", "fake-pem")
	t.Cleanup(func() {
		os.Unsetenv("GITHUB_APP_ID")
		os.Unsetenv("GITHUB_APP_PRIVATE_KEY")
	})

	writeFile(t, dir, "config.json", validConfig)

	_, err := Load()
	if err == nil {
		t.Fatal("expected error for missing GITHUB_APP_INSTALLATION_ID")
	}
}

func TestLoadMissingPrivateKey(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	clearEnv(t)

	os.Setenv("GITHUB_APP_ID", "12345")
	os.Setenv("GITHUB_APP_INSTALLATION_ID", "67890")
	t.Cleanup(func() {
		os.Unsetenv("GITHUB_APP_ID")
		os.Unsetenv("GITHUB_APP_INSTALLATION_ID")
	})

	writeFile(t, dir, "config.json", validConfig)

	_, err := Load()
	if err == nil {
		t.Fatal("expected error for missing private key")
	}
}

func TestLoadInvalidAppID(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	clearEnv(t)

	os.Setenv("GITHUB_APP_ID", "not-a-number")
	os.Setenv("GITHUB_APP_INSTALLATION_ID", "67890")
	os.Setenv("GITHUB_APP_PRIVATE_KEY", "fake-pem")
	t.Cleanup(func() {
		for _, key := range appEnvVars {
			os.Unsetenv(key)
		}
	})

	writeFile(t, dir, "config.json", validConfig)

	_, err := Load()
	if err == nil {
		t.Fatal("expected error for invalid GITHUB_APP_ID")
	}
}

func TestLoadPrivateKeyFromFile(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	clearEnv(t)

	keyPath := filepath.Join(dir, "app.pem")
	if err := os.WriteFile(keyPath, []byte("pem-from-file"), 0600); err != nil {
		t.Fatal(err)
	}

	os.Setenv("GITHUB_APP_ID", "12345")
	os.Setenv("GITHUB_APP_INSTALLATION_ID", "67890")
	os.Setenv("GITHUB_APP_PRIVATE_KEY_PATH", keyPath)
	t.Cleanup(func() {
		for _, key := range appEnvVars {
			os.Unsetenv(key)
		}
	})

	writeFile(t, dir, "config.json", validConfig)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(cfg.GitHubAppPrivateKey) != "pem-from-file" {
		t.Errorf("got private key %q, want %q", cfg.GitHubAppPrivateKey, "pem-from-file")
	}
}

func TestLoadDirectKeyTakesPrecedence(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	clearEnv(t)

	keyPath := filepath.Join(dir, "app.pem")
	if err := os.WriteFile(keyPath, []byte("pem-from-file"), 0600); err != nil {
		t.Fatal(err)
	}

	os.Setenv("GITHUB_APP_ID", "12345")
	os.Setenv("GITHUB_APP_INSTALLATION_ID", "67890")
	os.Setenv("GITHUB_APP_PRIVATE_KEY", "pem-direct")
	os.Setenv("GITHUB_APP_PRIVATE_KEY_PATH", keyPath)
	t.Cleanup(func() {
		for _, key := range appEnvVars {
			os.Unsetenv(key)
		}
	})

	writeFile(t, dir, "config.json", validConfig)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(cfg.GitHubAppPrivateKey) != "pem-direct" {
		t.Errorf("got private key %q, want %q (direct should take precedence)", cfg.GitHubAppPrivateKey, "pem-direct")
	}
}

func TestLoadMissingConfigFile(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	clearEnv(t)
	setAppEnv(t)

	_, err := Load()
	if err == nil {
		t.Fatal("expected error for missing config.json")
	}
}

func TestLoadInvalidJSON(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	clearEnv(t)
	setAppEnv(t)

	writeFile(t, dir, "config.json", "not json")

	_, err := Load()
	if err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}

func TestLoadMissingFields(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	clearEnv(t)
	setAppEnv(t)

	writeFile(t, dir, "config.json", `{"prodver_url": "http://prodver/control"}`)

	_, err := Load()
	if err == nil {
		t.Fatal("expected error for missing fields")
	}
}

func TestLoadEnvFilePrecedence(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	clearEnv(t)

	writeFile(t, dir, ".env", "GITHUB_APP_ID=111\nGITHUB_APP_INSTALLATION_ID=222\nGITHUB_APP_PRIVATE_KEY=from_file")
	writeFile(t, dir, "config.json", validConfig)

	// Set env vars — should take precedence over .env file.
	os.Setenv("GITHUB_APP_ID", "999")
	os.Setenv("GITHUB_APP_INSTALLATION_ID", "888")
	os.Setenv("GITHUB_APP_PRIVATE_KEY", "from_env")
	t.Cleanup(func() {
		for _, key := range appEnvVars {
			os.Unsetenv(key)
		}
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.GitHubAppID != 999 {
		t.Errorf("got app ID %d, want %d (env should take precedence)", cfg.GitHubAppID, 999)
	}
}

func TestLoadFromEnvFile(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	clearEnv(t)

	writeFile(t, dir, ".env", "GITHUB_APP_ID=111\nGITHUB_APP_INSTALLATION_ID=222\nGITHUB_APP_PRIVATE_KEY=from_dotenv")
	writeFile(t, dir, "config.json", validConfig)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.GitHubAppID != 111 {
		t.Errorf("got app ID %d, want %d", cfg.GitHubAppID, 111)
	}
	if string(cfg.GitHubAppPrivateKey) != "from_dotenv" {
		t.Errorf("got private key %q, want %q", cfg.GitHubAppPrivateKey, "from_dotenv")
	}
}

// loadWith writes a config file and loads it with the app env set.
func loadWith(t *testing.T, configJSON string, env map[string]string) (*Config, error) {
	t.Helper()
	dir := t.TempDir()
	chdir(t, dir)
	clearEnv(t)
	setAppEnv(t)
	for k, v := range env {
		os.Setenv(k, v)
		key := k
		t.Cleanup(func() { os.Unsetenv(key) })
	}
	writeFile(t, dir, "config.json", configJSON)
	return Load()
}

// The installed config predates these sections and must keep working.
func TestLoad_NoBuildkiteOrCommentsSections(t *testing.T) {
	cfg, err := loadWith(t, validConfig, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Buildkite != nil {
		t.Error("expected Buildkite to be nil when no section is configured")
	}
	if cfg.CommentsEnabled {
		t.Error("comments must be off by default")
	}
}

const buildkiteConfig = `{
  "prodver_url": "http://prodver/control",
  "shard_name": "control",
  "github_org": "tailscale",
  "github_repo": "corp",
  "project_number": 42,
  "buildkite": {"org": "tailscale", "pipeline": "deploy-consoled", "state": "passed"}
}`

func TestLoad_BuildkiteSection(t *testing.T) {
	cfg, err := loadWith(t, buildkiteConfig, map[string]string{"BUILDKITE_API_TOKEN": "bkua_test"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Buildkite == nil {
		t.Fatal("expected a Buildkite config")
	}
	if cfg.Buildkite.Pipeline != "deploy-consoled" {
		t.Errorf("pipeline = %q", cfg.Buildkite.Pipeline)
	}
	if cfg.Buildkite.SHASource != "commit" {
		t.Errorf("sha_source should default to \"commit\", got %q", cfg.Buildkite.SHASource)
	}
	if cfg.BuildkiteToken != "bkua_test" {
		t.Errorf("token = %q", cfg.BuildkiteToken)
	}
}

func TestLoad_BuildkiteMissingToken(t *testing.T) {
	_, err := loadWith(t, buildkiteConfig, nil)
	if err == nil {
		t.Fatal("expected an error when BUILDKITE_API_TOKEN is unset")
	}
	if !strings.Contains(err.Error(), "BUILDKITE_API_TOKEN") {
		t.Errorf("error should name the variable, got: %v", err)
	}
}

func TestLoad_BuildkiteMissingPipeline(t *testing.T) {
	cfgJSON := `{
	  "prodver_url": "http://prodver/control",
	  "shard_name": "control",
	  "github_org": "tailscale",
	  "github_repo": "corp",
	  "project_number": 42,
	  "buildkite": {"org": "tailscale"}
	}`
	_, err := loadWith(t, cfgJSON, map[string]string{"BUILDKITE_API_TOKEN": "bkua_test"})
	if err == nil {
		t.Fatal("expected an error for a buildkite section without a pipeline")
	}
	if !strings.Contains(err.Error(), "pipeline") {
		t.Errorf("error should name the missing field, got: %v", err)
	}
}

func commentsConfig(comments string) string {
	return `{
	  "prodver_url": "http://prodver/control",
	  "shard_name": "control",
	  "github_org": "tailscale",
	  "github_repo": "corp",
	  "project_number": 42,
	  "buildkite": {"org": "tailscale", "pipeline": "deploy-consoled"},
	  "comments": ` + comments + `
	}`
}

func TestLoad_CommentsDefaults(t *testing.T) {
	cfg, err := loadWith(t, commentsConfig(`{"enabled": true, "min_closed_at": "2026-08-01"}`),
		map[string]string{"BUILDKITE_API_TOKEN": "bkua_test"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.CommentsEnabled {
		t.Error("expected comments to be enabled")
	}
	// Omitting the sub-switches must mean "on", not "off".
	if !cfg.CommentControl || !cfg.CommentConsoled {
		t.Errorf("control=%t consoled=%t, want both true", cfg.CommentControl, cfg.CommentConsoled)
	}
	if cfg.CommentMaxPerRun != defaultMaxCommentsPerRun {
		t.Errorf("max_per_run = %d, want %d", cfg.CommentMaxPerRun, defaultMaxCommentsPerRun)
	}
	if cfg.CommentMinClosedAt.Format("2006-01-02") != "2026-08-01" {
		t.Errorf("min_closed_at = %v", cfg.CommentMinClosedAt)
	}
}

func TestLoad_CommentsRFC3339Cutoff(t *testing.T) {
	cfg, err := loadWith(t, commentsConfig(`{"enabled": true, "min_closed_at": "2026-08-01T12:30:00Z"}`),
		map[string]string{"BUILDKITE_API_TOKEN": "bkua_test"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.CommentMinClosedAt.Hour() != 12 {
		t.Errorf("min_closed_at = %v, want the RFC 3339 time preserved", cfg.CommentMinClosedAt)
	}
}

func TestLoad_CommentsEnabledWithoutCutoff(t *testing.T) {
	_, err := loadWith(t, commentsConfig(`{"enabled": true}`),
		map[string]string{"BUILDKITE_API_TOKEN": "bkua_test"})
	if err == nil {
		t.Fatal("expected an error: the cutoff is what prevents a backfill flood")
	}
	if !strings.Contains(err.Error(), "min_closed_at") {
		t.Errorf("error should name the field, got: %v", err)
	}
}

func TestLoad_CommentsInvalidCutoff(t *testing.T) {
	_, err := loadWith(t, commentsConfig(`{"enabled": true, "min_closed_at": "last tuesday"}`),
		map[string]string{"BUILDKITE_API_TOKEN": "bkua_test"})
	if err == nil {
		t.Fatal("expected an error for an unparseable cutoff")
	}
}

func TestLoad_CommentsDisabledIgnoresRest(t *testing.T) {
	cfg, err := loadWith(t, commentsConfig(`{"enabled": false}`),
		map[string]string{"BUILDKITE_API_TOKEN": "bkua_test"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.CommentsEnabled {
		t.Error("expected comments to stay disabled")
	}
}

func TestLoad_ConsoledCommentsWithoutBuildkite(t *testing.T) {
	cfgJSON := `{
	  "prodver_url": "http://prodver/control",
	  "shard_name": "control",
	  "github_org": "tailscale",
	  "github_repo": "corp",
	  "project_number": 42,
	  "comments": {"enabled": true, "min_closed_at": "2026-08-01"}
	}`
	_, err := loadWith(t, cfgJSON, nil)
	if err == nil {
		t.Fatal("expected an error: consoled comments need a buildkite section")
	}
	if !strings.Contains(err.Error(), "buildkite") {
		t.Errorf("error should mention the buildkite section, got: %v", err)
	}
}

func TestLoad_ControlOnlyCommentsWithoutBuildkite(t *testing.T) {
	cfgJSON := `{
	  "prodver_url": "http://prodver/control",
	  "shard_name": "control",
	  "github_org": "tailscale",
	  "github_repo": "corp",
	  "project_number": 42,
	  "comments": {"enabled": true, "min_closed_at": "2026-08-01", "consoled": false}
	}`
	cfg, err := loadWith(t, cfgJSON, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.CommentControl || cfg.CommentConsoled {
		t.Errorf("control=%t consoled=%t, want control only", cfg.CommentControl, cfg.CommentConsoled)
	}
}

func TestLoad_CommentsBothDisabled(t *testing.T) {
	_, err := loadWith(t, commentsConfig(`{"enabled": true, "min_closed_at": "2026-08-01", "control": false, "consoled": false}`),
		map[string]string{"BUILDKITE_API_TOKEN": "bkua_test"})
	if err == nil {
		t.Fatal("expected an error when comments are enabled but both environments are off")
	}
}

func TestLoad_CommentsUnlimitedCap(t *testing.T) {
	cfg, err := loadWith(t, commentsConfig(`{"enabled": true, "min_closed_at": "2026-08-01", "max_per_run": -1}`),
		map[string]string{"BUILDKITE_API_TOKEN": "bkua_test"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.CommentMaxPerRun != -1 {
		t.Errorf("max_per_run = %d, want -1 (unlimited)", cfg.CommentMaxPerRun)
	}
}
