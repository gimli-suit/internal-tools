package config

import (
	"bufio"
	"fmt"
	"os"
	"strings"
)

// Config is everything the bot needs to start: secrets from the environment
// and per-team settings from config.json.
type Config struct {
	SlackBotToken string
	SlackAppToken string

	ApertureBaseURL string
	GrafanaMCPURL   string
	LogzuiMCPURL    string

	// AgentURL and AgentToken connect the bot to the agent. The token is
	// generated at deploy time, not held in Setec, mirroring tada-tokens.
	AgentURL   string
	AgentToken string

	PagerDutyToken  string
	IncidentIOToken string
	NotionToken     string

	Teams []Team
}

// Load reads secrets from envPath (falling back to the real environment) and
// teams from configPath.
//
// Only the Slack bot token and Aperture URL are required to start: the review
// loop needs them, while the incident and knowledge base integrations belong
// to later milestones and are checked by the features that use them.
func Load(configPath, envPath string) (*Config, error) {
	loadEnvFile(envPath)

	cfg := &Config{
		SlackBotToken:   os.Getenv("SLACK_BOT_TOKEN"),
		SlackAppToken:   os.Getenv("SLACK_APP_TOKEN"),
		ApertureBaseURL: os.Getenv("APERTURE_BASE_URL"),
		GrafanaMCPURL:   os.Getenv("GRAFANA_MCP_URL"),
		LogzuiMCPURL:    os.Getenv("LOGZUI_MCP_URL"),
		AgentURL:        os.Getenv("AGENT_URL"),
		AgentToken:      os.Getenv("AGENT_TOKEN"),
		PagerDutyToken:  os.Getenv("PAGERDUTY_API_TOKEN"),
		IncidentIOToken: os.Getenv("INCIDENTIO_API_TOKEN"),
		NotionToken:     os.Getenv("NOTION_API_TOKEN"),
	}

	// Collected rather than returned one at a time, so a fresh setup learns
	// everything that is missing in a single run.
	var missing []string
	if cfg.SlackBotToken == "" {
		missing = append(missing, "SLACK_BOT_TOKEN")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing required environment variables: %s", strings.Join(missing, ", "))
	}

	teams, err := LoadTeams(configPath)
	if err != nil {
		return nil, err
	}
	cfg.Teams = teams

	return cfg, nil
}

// loadEnvFile sets any variable in path that is not already present in the
// real environment, so Setec-injected values always win over a stale file.
// A missing file is not an error: in the cluster there is no .env at all.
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
