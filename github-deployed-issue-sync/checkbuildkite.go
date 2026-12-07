package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"

	"github.com/github-deployed-issue-sync/internal/buildkite"
	"github.com/github-deployed-issue-sync/internal/config"
)

// checkBuildkite prints recent builds from the configured deploy pipeline so
// the deploy filters (state/branch/meta_data) and sha_source can be determined
// from real data. It applies no filters when listing.
func checkBuildkite(ctx context.Context, httpClient *http.Client, cfg *config.Config, n int) error {
	if cfg.Buildkite == nil {
		return fmt.Errorf("no \"buildkite\" section in config.json")
	}
	bk := newBuildkiteClient(httpClient, cfg)

	fmt.Println("=== Buildkite Configuration ===")
	fmt.Printf("Org:        %s\n", bk.Org)
	fmt.Printf("Pipeline:   %s\n", bk.Pipeline)
	fmt.Printf("Token:      OK (%d chars)\n", len(bk.Token))
	fmt.Printf("Filters:    %s\n", bk.FilterSummary())
	fmt.Printf("SHA source: %s\n", bk.SHASource)

	fmt.Println("\n=== Pipeline ===")
	pipeline, err := bk.GetPipeline(ctx)
	if err != nil {
		fmt.Printf("Failed: %v\n", err)
	} else {
		fmt.Printf("Name:       %s\n", pipeline.Name)
		fmt.Printf("URL:        %s\n", pipeline.WebURL)
		// This is the important one: build commits belong to this repo. If it
		// is not tailscale/corp, sha_source must point at meta-data or env.
		fmt.Printf("Repository: %s\n", pipeline.Repository)
	}

	fmt.Printf("\n=== %d Most Recent Builds (unfiltered) ===\n", n)
	builds, err := bk.ListRecentBuilds(ctx, n)
	if err != nil {
		return err
	}
	if len(builds) == 0 {
		fmt.Println("(no builds)")
		return nil
	}

	for _, b := range builds {
		qualifies := ""
		if bk.RequireJob != "" {
			// The build's own state is not evidence the deploy ran; this is.
			if buildkite.JobPassed(&b, bk.RequireJob) {
				qualifies = "  [deployed]"
			} else {
				qualifies = "  [NOT deployed: " + bk.RequireJob + " did not pass]"
			}
		}
		fmt.Printf("\n#%d  state=%s  branch=%s  commit=%s%s\n", b.Number, b.State, b.Branch, b.Commit, qualifies)
		fmt.Printf("     url=%s\n", b.WebURL)
		fmt.Printf("     created=%s finished=%s\n", b.CreatedAt, b.FinishedAt)
		printStringMap("     meta_data", b.MetaData)
		printStringMap("     env", b.Env)
		if len(b.Jobs) > 0 {
			fmt.Println("     jobs:")
			for _, j := range b.Jobs {
				name := j.Name
				if name == "" {
					name = j.Label
				}
				fmt.Printf("       - %-40s %s\n", truncate(name, 40), j.State)
			}
		}
	}

	fmt.Println("\n=== Newest Build (raw JSON) ===")
	raw, err := json.MarshalIndent(builds[0], "", "  ")
	if err == nil {
		fmt.Println(string(raw))
	}

	fmt.Println("\n=== Selection With Current Filters ===")
	dep, err := bk.FetchLatestDeployment(ctx)
	if err != nil {
		fmt.Printf("Would select: nothing (%v)\n", err)
		return nil
	}
	fmt.Printf("Would select build #%d (%s)\n", dep.Number, dep.WebURL)
	fmt.Printf("Resolved deployed SHA: %s\n", dep.CommitSHA)
	fmt.Printf("\nVerify this SHA exists in the target repo:\n  https://github.com/%s/%s/commit/%s\n",
		cfg.GitHubOrg, cfg.GitHubRepo, dep.CommitSHA)

	return nil
}

// newBuildkiteClient builds the Buildkite client from config. Callers must
// check cfg.Buildkite != nil first.
func newBuildkiteClient(httpClient *http.Client, cfg *config.Config) *buildkite.Client {
	return &buildkite.Client{
		HTTPClient:    httpClient,
		BaseURL:       buildkiteAPIBaseURL,
		Token:         cfg.BuildkiteToken,
		Org:           cfg.Buildkite.Org,
		Pipeline:      cfg.Buildkite.Pipeline,
		State:         cfg.Buildkite.State,
		Branch:        cfg.Buildkite.Branch,
		MetaDataMatch: cfg.Buildkite.MetaData,
		RequireJob:    cfg.Buildkite.RequireJob,
		ScanLimit:     cfg.Buildkite.ScanLimit,
		SHASource:     cfg.Buildkite.SHASource,
	}
}

func printStringMap(label string, m map[string]string) {
	if len(m) == 0 {
		fmt.Printf("%s: (none)\n", label)
		return
	}
	fmt.Printf("%s:\n", label)
	for _, k := range sortedKeys(m) {
		fmt.Printf("%s    %s = %s\n", label, k, truncate(m[k], 120))
	}
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}
