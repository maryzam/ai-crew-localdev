package modelproxy

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func testCodexJWT(expires time.Time) string {
	claims, _ := json.Marshal(map[string]int64{"exp": expires.Unix()})
	return "test." + base64.RawURLEncoding.EncodeToString(claims) + ".signature"
}

func writeCodexAuth(t *testing.T, path, access string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]string{
			"access_token":  access,
			"refresh_token": "TEST_REFRESH_ONLY",
			"account_id":    "acct_test",
		},
	})
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func pinnedTestBinary(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func TestCodexAuthRejectsIncompleteLogin(t *testing.T) {
	for name, data := range map[string]string{
		"malformed token": `{"auth_mode":"chatgpt","tokens":{"access_token":"not-a-jwt","refresh_token":"r","account_id":"a"}}`,
		"api key login":   `{"auth_mode":"apikey","OPENAI_API_KEY":"test"}`,
		"missing account": `{"auth_mode":"chatgpt","tokens":{"access_token":"` + testCodexJWT(time.Now().Add(time.Hour)) + `","refresh_token":"r"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseCodexAuth([]byte(data)); err == nil {
				t.Fatal("incomplete Codex login was accepted")
			}
		})
	}
}

func TestCodexAuthFailsClosedBeforeUnauditedRefresh(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	writeCodexAuth(t, path, testCodexJWT(time.Now().Add(time.Minute)), 0o600)
	setRefreshFixture(t, path, "success", testCodexJWT(time.Now().Add(time.Hour)))
	source, _ := testCodexSource(t, path, failingAfter(0))
	if _, err := source.Resolve(context.Background()); err == nil || fixtureAttempts(t, path) != 0 {
		t.Fatalf("refresh proceeded without evidence: %v", err)
	}
}

func TestCodexRefreshBudgetStopsRepeatedProviderFailures(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	access := testCodexJWT(time.Now().Add(time.Hour))
	writeCodexAuth(t, path, access, 0o600)
	recorder := newRecorder()
	source, _ := testCodexSource(t, path, recorder)
	now := time.Now()
	source.now = func() time.Time { return now }
	called := 0
	source.refresh = func(context.Context, string, string, [sha256.Size]byte) error {
		called++
		return errors.New("provider unavailable")
	}
	source.Invalidate(access)
	for i := 0; i < 2; i++ {
		if _, err := source.Resolve(context.Background()); err == nil {
			t.Fatal("failed refresh returned a credential")
		}
	}
	if called != 1 {
		t.Fatalf("rapid refresh made %d provider calls", called)
	}
	events := recorder.waitAttempts(t, 2)
	if events[0].Decision != RefreshRequested || events[1].Decision != RefreshFailed {
		t.Fatalf("refresh budget evidence: %+v", events)
	}
	for i := 0; i < 2; i++ {
		now = now.Add(codexRefreshInterval)
		if _, err := source.Resolve(context.Background()); err == nil {
			t.Fatal("failed refresh returned a credential")
		}
	}
	now = now.Add(codexRefreshInterval)
	if _, err := source.Resolve(context.Background()); err == nil || called != 3 {
		t.Fatal("hourly refresh budget did not fail closed")
	}
}
