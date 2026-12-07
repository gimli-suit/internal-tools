package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"net/http"
	"os"
	"time"

	"github.com/github-deployed-issue-sync/internal/buildkite"
	"github.com/github-deployed-issue-sync/internal/config"
	"github.com/github-deployed-issue-sync/internal/ghauth"
	"github.com/github-deployed-issue-sync/internal/github"
	"github.com/github-deployed-issue-sync/internal/prodver"
	"github.com/github-deployed-issue-sync/internal/sync"
)

func checkInstallationAuth(ctx context.Context, httpClient *http.Client, token string, cfg *config.Config) {
	fmt.Println("=== GitHub App Authentication Check ===")
	fmt.Printf("App ID: %d\n", cfg.GitHubAppID)
	fmt.Printf("Installation ID: %d\n", cfg.GitHubAppInstallationID)
	fmt.Println("Token: OK (obtained successfully)")

	// Check installation details.
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/installation/repositories?per_page=5", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := httpClient.Do(req)
	if err != nil {
		fmt.Printf("Repos check failed: %v\n", err)
	} else {
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		fmt.Printf("\n=== Accessible Repositories (first 5) ===\n")
		fmt.Printf("Status: %d\n", resp.StatusCode)
		var repos struct {
			TotalCount int `json:"total_count"`
			Repositories []struct {
				FullName string `json:"full_name"`
			} `json:"repositories"`
		}
		if json.Unmarshal(body, &repos) == nil {
			fmt.Printf("Total: %d\n", repos.TotalCount)
			for _, r := range repos.Repositories {
				fmt.Printf("  - %s\n", r.FullName)
			}
		} else {
			fmt.Printf("Response: %s\n", body)
		}
	}

	// Check org project access via GraphQL using the first configured project.
	projNum := cfg.Projects[0].ProjectNumber
	fmt.Printf("\n=== Configured Projects ===\n")
	for _, p := range cfg.Projects {
		name := p.Name
		if name == "" {
			name = fmt.Sprintf("(unnamed)")
		}
		fmt.Printf("  - #%d %s\n", p.ProjectNumber, name)
	}

	queries := []struct {
		name  string
		query string
	}{
		{
			fmt.Sprintf("Project Access (#%d)", projNum),
			fmt.Sprintf(`{"query":"query { organization(login: \"%s\") { projectV2(number: %d) { id title } } }"}`, cfg.GitHubOrg, projNum),
		},
		{
			"Direct repo issues (tailscale/corp)",
			fmt.Sprintf(`{"query":"query { repository(owner: \"%s\", name: \"%s\") { issues(first: 3, orderBy: {field: CREATED_AT, direction: DESC}) { nodes { number title } } } }"}`, cfg.GitHubOrg, cfg.GitHubRepo),
		},
		{
			fmt.Sprintf("Iteration field configuration (#%d)", projNum),
			fmt.Sprintf(`{"query":"query { organization(login: \"%s\") { projectV2(number: %d) { field(name: \"Iteration\") { ... on ProjectV2IterationField { id configuration { iterations { title startDate duration } completedIterations { title startDate duration } } } } } } }"}`, cfg.GitHubOrg, projNum),
		},
	}

	fmt.Printf("\n=== Deployment Comments ===\n")
	if !cfg.CommentsEnabled {
		fmt.Println("  disabled (set \"comments\": {\"enabled\": true, ...} in config.json)")
	} else {
		fmt.Printf("  enabled:       true\n")
		fmt.Printf("  control:       %t\n", cfg.CommentControl)
		fmt.Printf("  consoled:      %t\n", cfg.CommentConsoled)
		fmt.Printf("  min_closed_at: %s\n", cfg.CommentMinClosedAt.Format(time.RFC3339))
		fmt.Printf("  max_per_run:   %d\n", cfg.CommentMaxPerRun)
		fmt.Println("  note: posting comments requires the App permission Issues: Read and write")
	}

	for _, q := range queries {
		fmt.Printf("\n=== %s ===\n", q.name)
		req2, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.github.com/graphql", io.NopCloser(strings.NewReader(q.query)))
		req2.Header.Set("Authorization", "Bearer "+token)
		req2.Header.Set("Content-Type", "application/json")
		resp2, err := httpClient.Do(req2)
		if err != nil {
			fmt.Printf("GraphQL check failed: %v\n", err)
			continue
		}
		defer resp2.Body.Close()
		body2, _ := io.ReadAll(resp2.Body)
		var pretty json.RawMessage
		if json.Unmarshal(body2, &pretty) == nil {
			formatted, _ := json.MarshalIndent(pretty, "", "  ")
			fmt.Println(string(formatted))
		} else {
			fmt.Println(string(body2))
		}
	}
}

// buildkiteAPIBaseURL is the Buildkite REST API root.
const buildkiteAPIBaseURL = "https://api.buildkite.com/v2"

func main() {
	dryRun := flag.Bool("dry-run", false, "print issues that would be updated without making changes")
	checkAuth := flag.Bool("check-auth", false, "authenticate and print installation token scopes, then exit")
	checkBK := flag.Bool("check-buildkite", false, "print recent builds from the configured deploy pipeline, then exit")
	bkBuilds := flag.Int("buildkite-builds", 5, "number of builds to print with -check-buildkite")
	flag.Parse()

	cfg, err := config.Load()
	if err != nil {
		slog.Error("configuration error", "error", err)
		os.Exit(1)
	}

	if cfg.Buildkite != nil {
		if err := buildkite.ValidateSHASource(cfg.Buildkite.SHASource); err != nil {
			slog.Error("configuration error", "error", err)
			os.Exit(1)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	httpClient := &http.Client{Timeout: 15 * time.Second}

	// The Buildkite diagnostic runs before GitHub auth so it works without
	// GitHub App credentials.
	if *checkBK {
		if err := checkBuildkite(ctx, httpClient, cfg, *bkBuilds); err != nil {
			slog.Error("buildkite check failed", "error", err)
			os.Exit(1)
		}
		return
	}

	ghToken, permissions, err := ghauth.GetInstallationToken(ctx, httpClient, "https://api.github.com", cfg.GitHubAppID, cfg.GitHubAppInstallationID, cfg.GitHubAppPrivateKey)
	if err != nil {
		slog.Error("github app authentication failed", "error", err)
		os.Exit(1)
	}

	if *checkAuth {
		fmt.Println("\n=== Token Permissions ===")
		for k, v := range permissions {
			fmt.Printf("  %s: %s\n", k, v)
		}
		checkInstallationAuth(ctx, httpClient, ghToken, cfg)
		return
	}

	prodverClient := &prodver.Client{
		HTTPClient: httpClient,
		URL:        cfg.ProdverURL,
		ShardName:  cfg.ShardName,
	}

	ghClient := &github.Client{
		HTTPClient:  httpClient,
		Token:       ghToken,
		GraphQLURL:  "https://api.github.com/graphql",
		RestBaseURL: "https://api.github.com",
		Org:         cfg.GitHubOrg,
	}

	syncer := &sync.Syncer{
		Prodver:          prodverClient,
		ProjectQuerier:   ghClient,
		AncestorChecker:  ghClient,
		StatusUpdater:    ghClient,
		IterationUpdater: ghClient,
		Commenter:        ghClient,
		CommitChecker:    ghClient,
		Org:              cfg.GitHubOrg,
		Repo:             cfg.GitHubRepo,
		DryRun:           *dryRun,
		Logger:           slog.Default(),

		ProdverURL:         cfg.ProdverURL,
		CommentsEnabled:    cfg.CommentsEnabled,
		CommentControl:     cfg.CommentControl,
		CommentConsoled:    cfg.CommentConsoled,
		CommentMinClosedAt: cfg.CommentMinClosedAt,
		CommentMaxPerRun:   cfg.CommentMaxPerRun,
	}

	// Assign inside the guard: a typed nil stored in the interface would make
	// the consoled pass think a fetcher is configured.
	if cfg.Buildkite != nil {
		syncer.Consoled = newBuildkiteClient(httpClient, cfg)
	}

	var failed bool
	for _, proj := range cfg.Projects {
		if err := syncer.Run(ctx, proj.ProjectNumber, proj.Name); err != nil {
			slog.Error("sync failed", "project", proj.Name, "project_number", proj.ProjectNumber, "error", err)
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
}
