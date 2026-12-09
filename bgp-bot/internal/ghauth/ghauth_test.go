package ghauth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// testKey generates a throwaway RSA key in PEM form. Small for speed; it
// never protects anything.
func testKey(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
}

type fakeGitHub struct {
	mu sync.Mutex

	calls       int
	status      int
	token       string
	expiresIn   time.Duration
	permissions map[string]string
	gotJWT      string
	gotPath     string
}

func (f *fakeGitHub) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls++
		f.gotPath = r.URL.Path
		f.gotJWT = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")

		if f.status != 0 {
			w.WriteHeader(f.status)
			w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}
		tok := f.token
		if tok == "" {
			tok = "ghs-installation-token"
		}
		exp := f.expiresIn
		if exp == 0 {
			exp = time.Hour
		}
		perms := f.permissions
		if perms == nil {
			perms = map[string]string{"issues": "write", "metadata": "read"}
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{
			"token":       tok,
			"expires_at":  time.Now().UTC().Add(exp).Format(time.RFC3339),
			"permissions": perms,
		})
	}
}

func newFake(t *testing.T) (*fakeGitHub, *App) {
	t.Helper()
	f := &fakeGitHub{}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	app := New(12345, 67890, testKey(t), srv.Client())
	app.BaseURL = srv.URL
	return f, app
}

func (f *fakeGitHub) seen() (int, string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.gotPath, f.gotJWT
}

func TestTokenIsMintedFromTheApp(t *testing.T) {
	f, app := newFake(t)

	tok, err := app.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}

	if tok != "ghs-installation-token" {
		t.Errorf("token = %q", tok)
	}
	calls, path, jwtStr := f.seen()
	if calls != 1 {
		t.Errorf("made %d calls, want 1", calls)
	}
	if path != "/app/installations/67890/access_tokens" {
		t.Errorf("path = %q", path)
	}
	// A JWT is three dot-separated base64 segments.
	if strings.Count(jwtStr, ".") != 2 {
		t.Errorf("Authorization did not carry a JWT: %q", jwtStr)
	}
}

func TestTokenIsCachedBetweenCalls(t *testing.T) {
	// Installation tokens last an hour. Minting one per issue burns the
	// App's rate limit and adds a round trip to every request.
	f, app := newFake(t)

	for i := 0; i < 5; i++ {
		if _, err := app.Token(context.Background()); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}

	if calls, _, _ := f.seen(); calls != 1 {
		t.Errorf("minted %d tokens for 5 calls, want 1", calls)
	}
}

func TestTokenIsRefreshedBeforeItExpires(t *testing.T) {
	// Refreshing exactly at expiry races the clock: a token minted with
	// one second left is useless by the time it reaches GitHub.
	f, app := newFake(t)
	f.expiresIn = 2 * time.Minute // inside the refresh margin

	if _, err := app.Token(context.Background()); err != nil {
		t.Fatalf("first: %v", err)
	}
	if _, err := app.Token(context.Background()); err != nil {
		t.Fatalf("second: %v", err)
	}

	if calls, _, _ := f.seen(); calls != 2 {
		t.Errorf("made %d calls, want 2 — a near-expiry token should not be reused", calls)
	}
}

func TestVerifyAcceptsAnAppThatCanWriteIssues(t *testing.T) {
	_, app := newFake(t)

	perms, err := app.Verify(context.Background())
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if perms["issues"] != "write" {
		t.Errorf("permissions = %v", perms)
	}
}

func TestVerifyRejectsAnAppWithoutIssueWrite(t *testing.T) {
	// Catching this at startup turns a misconfigured App into one clear
	// message, instead of a 403 the first time someone files a request.
	f, app := newFake(t)
	f.permissions = map[string]string{"issues": "read", "metadata": "read"}

	_, err := app.Verify(context.Background())

	if err == nil {
		t.Fatal("got nil error for an App with only read access to issues")
	}
	if !strings.Contains(err.Error(), "issues") || !strings.Contains(err.Error(), "write") {
		t.Errorf("error %q does not say which permission is missing", err)
	}
}

func TestVerifyRejectsAnAppWithNoIssuePermissionAtAll(t *testing.T) {
	f, app := newFake(t)
	f.permissions = map[string]string{"metadata": "read"}

	if _, err := app.Verify(context.Background()); err == nil {
		t.Fatal("got nil error for an App with no issues permission")
	}
}

func TestBadCredentialsAreSurfaced(t *testing.T) {
	f, app := newFake(t)
	f.status = http.StatusUnauthorized

	_, err := app.Token(context.Background())

	if err == nil {
		t.Fatal("got nil error from a 401")
	}
	if !strings.Contains(err.Error(), "Bad credentials") {
		t.Errorf("error %q does not carry GitHub's message", err)
	}
}

func TestUnparseablePrivateKeyIsSurfaced(t *testing.T) {
	// The likeliest setup mistake: pasting the wrong file, or a key that
	// lost its newlines passing through a secret store.
	app := New(1, 2, []byte("-----BEGIN RSA PRIVATE KEY-----\nnot a key\n-----END RSA PRIVATE KEY-----"), nil)

	_, err := app.Token(context.Background())

	if err == nil {
		t.Fatal("got nil error for an unparseable private key")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "key") {
		t.Errorf("error %q does not point at the private key", err)
	}
}

func TestConcurrentCallersMintOneToken(t *testing.T) {
	f, app := newFake(t)

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			app.Token(context.Background())
		}()
	}
	wg.Wait()

	if calls, _, _ := f.seen(); calls != 1 {
		t.Errorf("minted %d tokens from 10 concurrent callers, want 1", calls)
	}
}
