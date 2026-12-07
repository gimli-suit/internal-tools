package config

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// ProjectConfig describes a single GitHub Project V2 to sync.
type ProjectConfig struct {
	ProjectNumber int    `json:"project_number"`
	Name          string `json:"name,omitempty"` // optional, for logging
}

// BuildkiteConfig describes the pipeline that deploys consoled. It is optional:
// when absent, consoled deployment detection is disabled entirely.
type BuildkiteConfig struct {
	Org      string `json:"org"`      // organization slug, e.g. "tailscale"
	Pipeline string `json:"pipeline"` // pipeline slug, e.g. "deploy-consoled"

	// Build filters identifying a deployment. All optional.
	State    string            `json:"state,omitempty"`  // e.g. "passed"
	Branch   string            `json:"branch,omitempty"` // e.g. "main"
	MetaData map[string]string `json:"meta_data,omitempty"`

	// RequireJob names a job that must have passed for the build to count as a
	// deployment. Needed whenever the deploy step sits behind a manual block:
	// such a build reports "passed" while the deploy job never runs.
	RequireJob string `json:"require_job,omitempty"`
	// ScanLimit is how many builds to scan for one whose RequireJob passed.
	ScanLimit int `json:"scan_limit,omitempty"`

	// SHASource selects where the deployed corp commit is read from:
	// "commit" (default), "meta_data:<key>", or "env:<KEY>".
	SHASource string `json:"sha_source,omitempty"`
}

// CommentsConfig controls the deployment comments posted to GitHub issues.
// It is optional and disabled by default: comments notify every subscriber and
// cannot be recalled, so they must be opted into explicitly.
type CommentsConfig struct {
	Enabled bool `json:"enabled"`

	// MinClosedAt is required when Enabled. Issues closed before this date are
	// never commented on, which is what stops the first run from commenting on
	// every historical issue. Accepts "2006-01-02" or RFC 3339.
	MinClosedAt string `json:"min_closed_at"`

	// MaxPerRun caps comments posted in a single run. 0 means the default
	// (defaultMaxCommentsPerRun); -1 means unlimited.
	MaxPerRun int `json:"max_per_run,omitempty"`

	// Control and Consoled are pointers so that omitting them means "on"
	// rather than silently disabling both when comments are enabled.
	Control  *bool `json:"control,omitempty"`
	Consoled *bool `json:"consoled,omitempty"`
}

// defaultMaxCommentsPerRun bounds the blast radius of a misconfiguration.
const defaultMaxCommentsPerRun = 10

type Config struct {
	GitHubAppID             int64
	GitHubAppInstallationID int64
	GitHubAppPrivateKey     []byte
	ProdverURL              string
	ShardName               string
	GitHubOrg               string
	GitHubRepo              string
	Projects                []ProjectConfig

	// Buildkite is nil when no "buildkite" section is configured.
	Buildkite      *BuildkiteConfig
	BuildkiteToken string

	// Normalized comment settings, always populated.
	CommentsEnabled    bool
	CommentControl     bool
	CommentConsoled    bool
	CommentMinClosedAt time.Time
	CommentMaxPerRun   int
}

type configFile struct {
	ProdverURL    string          `json:"prodver_url"`
	ShardName     string          `json:"shard_name"`
	GitHubOrg     string          `json:"github_org"`
	GitHubRepo    string          `json:"github_repo"`
	ProjectNumber int             `json:"project_number"` // backward compat: single project
	Projects      []ProjectConfig `json:"projects"`       // preferred: multiple projects

	Buildkite *BuildkiteConfig `json:"buildkite,omitempty"`
	Comments  *CommentsConfig  `json:"comments,omitempty"`
}

// Load reads the GitHub App credentials from .env/environment and settings from config.json.
func Load() (*Config, error) {
	loadEnvFile(".env")

	appIDStr := os.Getenv("GITHUB_APP_ID")
	if appIDStr == "" {
		return nil, fmt.Errorf("missing required environment variable: GITHUB_APP_ID")
	}
	appID, err := strconv.ParseInt(appIDStr, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid GITHUB_APP_ID %q: %w", appIDStr, err)
	}

	installIDStr := os.Getenv("GITHUB_APP_INSTALLATION_ID")
	if installIDStr == "" {
		return nil, fmt.Errorf("missing required environment variable: GITHUB_APP_INSTALLATION_ID")
	}
	installID, err := strconv.ParseInt(installIDStr, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid GITHUB_APP_INSTALLATION_ID %q: %w", installIDStr, err)
	}

	privateKey, err := loadPrivateKey()
	if err != nil {
		return nil, err
	}

	cf, err := loadConfigFile("config.json")
	if err != nil {
		return nil, err
	}

	// Build projects list: prefer "projects" array, fall back to single "project_number".
	projects := cf.Projects
	if len(projects) == 0 && cf.ProjectNumber != 0 {
		projects = []ProjectConfig{{ProjectNumber: cf.ProjectNumber}}
	}
	if len(projects) == 0 {
		return nil, fmt.Errorf("config file must specify at least one project via \"projects\" or \"project_number\"")
	}

	cfg := &Config{
		GitHubAppID:             appID,
		GitHubAppInstallationID: installID,
		GitHubAppPrivateKey:     privateKey,
		ProdverURL:              cf.ProdverURL,
		ShardName:               cf.ShardName,
		GitHubOrg:               cf.GitHubOrg,
		GitHubRepo:              cf.GitHubRepo,
		Projects:                projects,
		Buildkite:               cf.Buildkite,
	}

	if cf.Buildkite != nil {
		cfg.BuildkiteToken = os.Getenv("BUILDKITE_API_TOKEN")
		if cfg.BuildkiteToken == "" {
			return nil, fmt.Errorf("missing required environment variable: BUILDKITE_API_TOKEN (required when config.json has a \"buildkite\" section)")
		}
	}

	if err := applyCommentsConfig(cfg, cf); err != nil {
		return nil, err
	}

	return cfg, nil
}

// applyCommentsConfig normalizes the optional "comments" section onto cfg.
// Comments are off unless explicitly enabled.
func applyCommentsConfig(cfg *Config, cf *configFile) error {
	if cf.Comments == nil || !cf.Comments.Enabled {
		return nil
	}
	c := cf.Comments

	cfg.CommentsEnabled = true
	cfg.CommentControl = c.Control == nil || *c.Control
	cfg.CommentConsoled = c.Consoled == nil || *c.Consoled

	if !cfg.CommentControl && !cfg.CommentConsoled {
		return fmt.Errorf("config file: \"comments.enabled\" is true but both \"comments.control\" and \"comments.consoled\" are false")
	}
	if cfg.CommentConsoled && cf.Buildkite == nil {
		return fmt.Errorf("config file: \"comments.consoled\" requires a \"buildkite\" section")
	}

	if c.MinClosedAt == "" {
		return fmt.Errorf("config file: \"comments.min_closed_at\" is required when comments are enabled (it prevents commenting on every historical issue)")
	}
	cutoff, err := parseCutoff(c.MinClosedAt)
	if err != nil {
		return err
	}
	cfg.CommentMinClosedAt = cutoff

	cfg.CommentMaxPerRun = c.MaxPerRun
	if cfg.CommentMaxPerRun == 0 {
		cfg.CommentMaxPerRun = defaultMaxCommentsPerRun
	}

	return nil
}

// parseCutoff accepts a plain date or a full RFC 3339 timestamp.
func parseCutoff(s string) (time.Time, error) {
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("config file: invalid \"comments.min_closed_at\" %q: want \"2006-01-02\" or RFC 3339", s)
}

// loadPrivateKey reads the GitHub App private key from GITHUB_APP_PRIVATE_KEY
// (raw PEM content, with literal "\n" escape sequences supported) or
// GITHUB_APP_PRIVATE_KEY_PATH (file path). Direct content takes precedence
// if both are set.
func loadPrivateKey() ([]byte, error) {
	if key := os.Getenv("GITHUB_APP_PRIVATE_KEY"); key != "" {
		// Support PEM keys pasted with literal \n instead of real newlines.
		return []byte(strings.ReplaceAll(key, `\n`, "\n")), nil
	}
	if path := os.Getenv("GITHUB_APP_PRIVATE_KEY_PATH"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading private key file %s: %w", path, err)
		}
		return data, nil
	}
	return nil, fmt.Errorf("missing required environment variable: GITHUB_APP_PRIVATE_KEY or GITHUB_APP_PRIVATE_KEY_PATH")
}

func loadConfigFile(path string) (*configFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config file %s: %w", path, err)
	}

	var cf configFile
	if err := json.Unmarshal(data, &cf); err != nil {
		return nil, fmt.Errorf("parsing config file %s: %w", path, err)
	}

	var missing []string
	if cf.ProdverURL == "" {
		missing = append(missing, "prodver_url")
	}
	if cf.ShardName == "" {
		missing = append(missing, "shard_name")
	}
	if cf.GitHubOrg == "" {
		missing = append(missing, "github_org")
	}
	if cf.GitHubRepo == "" {
		missing = append(missing, "github_repo")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("config file %s missing required fields: %s", path, strings.Join(missing, ", "))
	}

	if bk := cf.Buildkite; bk != nil {
		var bkMissing []string
		if bk.Org == "" {
			bkMissing = append(bkMissing, "org")
		}
		if bk.Pipeline == "" {
			bkMissing = append(bkMissing, "pipeline")
		}
		if len(bkMissing) > 0 {
			return nil, fmt.Errorf("config file %s: \"buildkite\" section missing required fields: %s", path, strings.Join(bkMissing, ", "))
		}
		if bk.SHASource == "" {
			bk.SHASource = "commit"
		}
	}

	return &cf, nil
}

// loadEnvFile reads a .env file and sets any variables not already present
// in the environment. Real env vars always take precedence.
// If the file doesn't exist, this is a no-op.
func loadEnvFile(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		if os.Getenv(key) == "" {
			os.Setenv(key, value)
		}
	}
}
