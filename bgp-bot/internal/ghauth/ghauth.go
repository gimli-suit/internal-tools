// Package ghauth mints GitHub App installation tokens.
//
// Ported from github-deployed-issue-sync/internal/ghauth, with two
// additions that matter for a long-running service rather than a cron job:
// tokens are cached until shortly before they expire, and Verify checks at
// startup that the App actually holds the permissions it needs.
package ghauth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// APIBaseURL is GitHub's REST API root.
const APIBaseURL = "https://api.github.com"

// refreshMargin is how long before expiry a cached token is discarded.
// Refreshing exactly at expiry races the clock: a token with a second left
// is useless by the time it reaches GitHub.
const refreshMargin = 5 * time.Minute

// jwtLifetime is how long the App JWT used to request a token is valid.
// GitHub rejects anything over 10 minutes.
const jwtLifetime = 9 * time.Minute

// clockSkew backdates the JWT's issued-at, so a slightly fast local clock
// does not produce a token GitHub considers issued in the future.
const clockSkew = 60 * time.Second

// An App mints installation tokens for one GitHub App installation.
// Safe for concurrent use.
type App struct {
	AppID          int64
	InstallationID int64
	PrivateKeyPEM  []byte
	BaseURL        string
	HTTPClient     *http.Client

	mu          sync.Mutex
	token       string
	expiresAt   time.Time
	permissions map[string]string
}

// New returns an App for the given installation.
func New(appID, installationID int64, privateKeyPEM []byte, hc *http.Client) *App {
	if hc == nil {
		hc = http.DefaultClient
	}
	return &App{
		AppID:          appID,
		InstallationID: installationID,
		PrivateKeyPEM:  privateKeyPEM,
		BaseURL:        APIBaseURL,
		HTTPClient:     hc,
	}
}

// Token returns a valid installation token, minting one if the cached
// token is absent or close to expiry.
//
// Satisfies github.TokenFunc.
func (a *App) Token(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.refreshLocked(ctx); err != nil {
		return "", err
	}
	return a.token, nil
}

// Verify mints a token and confirms the App can write issues, returning
// the installation's full permission set.
//
// Worth calling at startup: otherwise a misconfigured App surfaces as a
// 403 the first time someone files a support request, which is both the
// worst moment to find out and the hardest place to see it.
func (a *App) Verify(ctx context.Context) (map[string]string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.refreshLocked(ctx); err != nil {
		return nil, err
	}

	if got := a.permissions["issues"]; got != "write" {
		have := got
		if have == "" {
			have = "no issues permission at all"
		}
		return nil, fmt.Errorf("ghauth: App %d needs \"issues: write\" on its installation but has %s; "+
			"fix it under the App's Permissions & events, then accept the updated permissions on the installation",
			a.AppID, have)
	}
	return a.permissions, nil
}

// refreshLocked mints a token if needed. a.mu must be held.
func (a *App) refreshLocked(ctx context.Context) error {
	if a.token != "" && time.Until(a.expiresAt) > refreshMargin {
		return nil
	}

	signed, err := a.signJWT()
	if err != nil {
		return err
	}

	url := fmt.Sprintf("%s/app/installations/%d/access_tokens", a.BaseURL, a.InstallationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return fmt.Errorf("ghauth: building token request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+signed)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := a.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("ghauth: requesting installation token: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return fmt.Errorf("ghauth: reading token response: %w", err)
	}
	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("ghauth: token endpoint returned %s: %s", resp.Status, body)
	}

	var result struct {
		Token       string            `json:"token"`
		ExpiresAt   time.Time         `json:"expires_at"`
		Permissions map[string]string `json:"permissions"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return fmt.Errorf("ghauth: decoding token response: %w", err)
	}
	if result.Token == "" {
		return fmt.Errorf("ghauth: token endpoint returned an empty token")
	}

	a.token = result.Token
	a.expiresAt = result.ExpiresAt
	a.permissions = result.Permissions
	return nil
}

// signJWT builds the short-lived App JWT used to request a token.
func (a *App) signJWT() (string, error) {
	key, err := jwt.ParseRSAPrivateKeyFromPEM(a.PrivateKeyPEM)
	if err != nil {
		return "", fmt.Errorf("ghauth: parsing the App private key: %w "+
			"(it should be the full PEM downloaded from the App's settings, newlines intact)", err)
	}

	now := time.Now()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": strconv.FormatInt(a.AppID, 10),
		"iat": jwt.NewNumericDate(now.Add(-clockSkew)),
		"exp": jwt.NewNumericDate(now.Add(jwtLifetime)),
	})

	signed, err := token.SignedString(key)
	if err != nil {
		return "", fmt.Errorf("ghauth: signing the App JWT: %w", err)
	}
	return signed, nil
}
