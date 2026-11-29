package agy

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestClassifyAuthLog(t *testing.T) {
	cases := []struct {
		name     string
		log      string
		found    bool
		definite bool
		detail   string
	}{
		{
			name:     "no_token",
			log:      "I1129 10:11:09.972383 52 server.go:722] Silent sign-in failed; session requests fail with auth_required until the client signs in.\n",
			found:    true,
			definite: true,
			detail:   "no stored sign-in token",
		},
		{
			name: "invalid_grant",
			log: "I1129 10:11:11.434610 304 keyring.go:64] keyringAuth: loaded token, expiry=0001-01-01 00:00:00 +0000 UTC expired=true\n" +
				"W1129 10:11:11.442648 304 browser.go:258] token refresh failed: oauth2: \"invalid_grant\" \"Token has been expired or revoked.\"\n" +
				"I1129 10:11:11.442714 304 keyring.go:76] keyringAuth: saved token invalid: oauth2: \"invalid_grant\" \"Token has been expired or revoked.\"\n" +
				"I1129 10:11:11.442736 103 server.go:722] Silent sign-in failed; session requests fail with auth_required until the client signs in.\n",
			found:    true,
			definite: true,
			detail:   `oauth2: "invalid_grant"`,
		},
		{
			name: "invalid_client",
			log: "W1129 10:11:11.442648 304 browser.go:258] token refresh failed: oauth2: \"invalid_client\" \"Unauthorized\"\n" +
				"I1129 10:11:11.442736 103 server.go:722] Silent sign-in failed; session requests fail with auth_required until the client signs in.\n",
			found:    true,
			definite: true,
			detail:   `oauth2: "invalid_client"`,
		},
		{
			name: "missing_refresh_token",
			log: "I1129 10:11:11.434610 304 keyring.go:64] keyringAuth: loaded token, expiry=0001-01-01 00:00:00 +0000 UTC expired=true\n" +
				"W1129 10:11:11.442648 304 browser.go:258] token refresh failed: oauth2: token expired and refresh token is not set\n" +
				"I1129 10:11:11.442736 103 server.go:722] Silent sign-in failed; session requests fail with auth_required until the client signs in.\n",
			found:    true,
			definite: true,
			detail:   "refresh token is not set",
		},
		{
			name: "corrupt_stored_token",
			log: "W1129 10:11:11.442648 304 keyring.go:50] keyringAuth: failed to load stored token: unexpected end of JSON input\n" +
				"I1129 10:11:11.442736 103 server.go:722] Silent sign-in failed; session requests fail with auth_required until the client signs in.\n",
			found:    true,
			definite: true,
			detail:   "failed to load stored token",
		},
		{
			name:     "incomplete_gcp_onboarding",
			log:      "W1129 10:11:11.442648 304 keyring.go:90] keyringAuth: incomplete GCP onboarding (no userTier or projectID), treating as unauthenticated\n",
			found:    true,
			definite: true,
			detail:   "incomplete GCP onboarding",
		},
		{
			name:     "failed_oauth_params",
			log:      "W1129 10:11:11.442648 304 keyring.go:55] keyringAuth: failed to get oauth params: empty client id\n",
			found:    true,
			definite: true,
			detail:   "failed to get oauth params",
		},
		{
			name: "network_eof",
			log: "I1129 10:11:10.463047 274 keyring.go:64] keyringAuth: loaded token, expiry=0001-01-01 00:00:00 +0000 UTC expired=true\n" +
				"W1129 10:11:10.464005 274 browser.go:256] token refresh failed due to network error: Post \"https://oauth2.googleapis.com/token\": unexpected EOF\n" +
				"W1129 10:11:10.464025 274 keyring.go:74] keyringAuth: token validation failed due to network error (token may still be valid): Post \"https://oauth2.googleapis.com/token\": unexpected EOF\n" +
				"I1129 10:11:10.464036 32 server.go:722] Silent sign-in failed; session requests fail with auth_required until the client signs in.\n",
			found:    true,
			definite: false,
			detail:   "unexpected EOF",
		},
		{
			name: "proxy_502",
			log: "I1129 10:11:10.947863 279 keyring.go:64] keyringAuth: loaded token, expiry=0001-01-01 00:00:00 +0000 UTC expired=true\n" +
				"W1129 10:11:10.948780 279 browser.go:258] token refresh failed: Post \"https://oauth2.googleapis.com/token\": Bad Gateway\n" +
				"I1129 10:11:10.948801 279 keyring.go:76] keyringAuth: saved token invalid: Post \"https://oauth2.googleapis.com/token\": Bad Gateway\n" +
				"I1129 10:11:10.948813 55 server.go:722] Silent sign-in failed; session requests fail with auth_required until the client signs in.\n",
			found:    true,
			definite: false,
			detail:   "Bad Gateway",
		},
		{
			name: "oauth_503_temporarily_unavailable",
			log: "I1129 10:11:11.928428 254 keyring.go:64] keyringAuth: loaded token, expiry=0001-01-01 00:00:00 +0000 UTC expired=true\n" +
				"W1129 10:11:11.933718 254 browser.go:258] token refresh failed: oauth2: \"temporarily_unavailable\" \"backend down\"\n" +
				"I1129 10:11:11.933775 254 keyring.go:76] keyringAuth: saved token invalid: oauth2: \"temporarily_unavailable\" \"backend down\"\n" +
				"I1129 10:11:11.933793 38 server.go:722] Silent sign-in failed; session requests fail with auth_required until the client signs in.\n",
			found:    true,
			definite: false,
			detail:   "temporarily_unavailable",
		},
		{
			name: "oauth_429_rate_limit",
			log: "I1129 10:11:12.440122 299 keyring.go:64] keyringAuth: loaded token, expiry=0001-01-01 00:00:00 +0000 UTC expired=true\n" +
				"W1129 10:11:12.445378 299 browser.go:258] token refresh failed: oauth2: \"rate_limit_exceeded\"\n" +
				"I1129 10:11:12.445416 299 keyring.go:76] keyringAuth: saved token invalid: oauth2: \"rate_limit_exceeded\"\n",
			found:    true,
			definite: false,
			detail:   "rate_limit_exceeded",
		},
		{
			name: "timeout_10s",
			log: "I1129 10:11:12.931313 293 keyring.go:64] keyringAuth: loaded token, expiry=0001-01-01 00:00:00 +0000 UTC expired=true\n" +
				"W1129 10:11:22.931838 48 keyring.go:111] keyringAuth: timed out after 10s, skipping keyring auth\n" +
				"I1129 10:11:22.931988 48 server.go:722] Silent sign-in failed; session requests fail with auth_required until the client signs in.\n" +
				"W1129 10:11:32.935310 263 browser.go:258] token refresh failed: Post \"https://oauth2.googleapis.com/token\": context canceled\n" +
				"I1129 10:11:32.935376 263 keyring.go:76] keyringAuth: saved token invalid: Post \"https://oauth2.googleapis.com/token\": context canceled\n",
			found:    true,
			definite: false,
			detail:   "context canceled",
		},
		{
			name: "healthy_worker_no_auth_failure",
			log: "I1129 10:11:12.931313 293 keyring.go:64] keyringAuth: loaded token, expiry=2026-11-29 11:11:12 +0000 UTC expired=false\n" +
				"I1129 10:11:12.950000 100 server.go:100] Language server listening on random port at 12345 for HTTP\n",
			found:    false,
			definite: false,
		},
		{
			name: "loaded_token_then_unknown_silent_failure",
			log: "I1129 10:11:12.931313 293 keyring.go:64] keyringAuth: loaded token, expiry=0001-01-01 00:00:00 +0000 UTC expired=true\n" +
				"I1129 10:11:12.940000 48 server.go:722] Silent sign-in failed; session requests fail with auth_required until the client signs in.\n",
			found:    true,
			definite: false,
			detail:   "silent sign-in failed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			found, definite, detail := classifyAuthLog(tc.log)
			if found != tc.found || definite != tc.definite {
				t.Fatalf("classifyAuthLog() = (found=%v, definite=%v, detail=%q), want (found=%v, definite=%v)",
					found, definite, detail, tc.found, tc.definite)
			}
			if tc.detail != "" && !strings.Contains(detail, tc.detail) {
				t.Fatalf("detail = %q, want substring %q", detail, tc.detail)
			}
		})
	}
}

func TestClassifyRPCAuthErrorConcurrentWorkers(t *testing.T) {
	geminiDir := t.TempDir()
	logDir := filepath.Join(geminiDir, "antigravity-cli", "log")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}

	frontPID := os.Getpid()
	frontPath := filepath.Join(logDir, fmt.Sprintf("acp-front-20261129_101110-%d.log", frontPID))
	// Worker 1 failed with invalid_grant earlier; before our call, front already saw worker 1.
	writeTestLog(t, frontPath, "I1129 10:11:10.000000 1 front.go:1] front: started worker 1 (pid 40001)\n")
	writeTestLog(t, filepath.Join(logDir, "acp-worker-20261129_101110-40001.log"),
		"W1129 10:11:10.100000 1 browser.go:258] token refresh failed: oauth2: \"invalid_grant\" \"revoked\"\n")

	p := &Proc{
		cfg: ProcConfig{GeminiDir: geminiDir},
		cmd: &exec.Cmd{Process: &os.Process{Pid: frontPID}},
	}
	cursor := p.snapshotAuthLog("")

	// During our call, worker 2 fails due to proxy 502 while concurrent worker 3 succeeds.
	writeTestLog(t, frontPath,
		"I1129 10:11:10.000000 1 front.go:1] front: started worker 1 (pid 40001)\n"+
			"I1129 10:11:11.000000 1 front.go:1] front: started worker 2 (pid 40002)\n"+
			"I1129 10:11:11.100000 1 front.go:1] front: started worker 3 (pid 40003)\n")
	writeTestLog(t, filepath.Join(logDir, "acp-worker-20261129_101111-40002.log"),
		"I1129 10:11:11.050000 1 keyring.go:64] keyringAuth: loaded token\n"+
			"W1129 10:11:11.060000 1 browser.go:258] token refresh failed: Post \"https://oauth2.googleapis.com/token\": Bad Gateway\n")
	writeTestLog(t, filepath.Join(logDir, "acp-worker-20261129_101111-40003.log"),
		"I1129 10:11:11.150000 1 keyring.go:64] keyringAuth: loaded token\n"+
			"I1129 10:11:11.160000 1 server.go:1] Language server listening on random port at 54321 for HTTP\n")

	err := p.authError("session/new", "", cursor, &RPCError{Code: codeAuthRequired, Message: "Authentication required"})
	if !IsUncertainAuthError(err) || IsAuthError(err) {
		t.Fatalf("err = %v, want ErrAuthUncertain from worker 2 (not old worker 1 or healthy worker 3)", err)
	}
	if !strings.Contains(err.Error(), "Bad Gateway") {
		t.Fatalf("err = %v, want Bad Gateway detail", err)
	}
}

func TestProcAuthClassificationLiveFake(t *testing.T) {
	authFile := filepath.Join(t.TempDir(), "auth-mode")
	proc, _ := startFakeProc(t, "FAKE_AGY_AUTH_FILE="+authFile)
	ctx := context.Background()
	cwd := t.TempDir()

	setMode := func(mode string) {
		t.Helper()
		if err := os.WriteFile(authFile, []byte(mode), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Definite failures classify as ErrAuthRequired.
	for _, mode := range []string{"invalid_grant", "no_token"} {
		setMode(mode)
		_, _, err := proc.NewSession(ctx, SessionSpec{Cwd: cwd})
		if !IsAuthError(err) || IsUncertainAuthError(err) {
			t.Fatalf("mode %q: err = %v, want ErrAuthRequired", mode, err)
		}
	}

	// Uncertain failures — including "unknown" (no log lines written after
	// previous invalid_grant!) — classify as ErrAuthUncertain.
	for _, mode := range []string{"unknown", "network", "proxy_502", "timeout", "oauth_503"} {
		setMode(mode)
		_, _, err := proc.NewSession(ctx, SessionSpec{Cwd: cwd})
		if !IsUncertainAuthError(err) || IsAuthError(err) {
			t.Fatalf("mode %q: err = %v, want ErrAuthUncertain", mode, err)
		}
	}

	// Recovery succeeds normally.
	setMode("ok")
	if _, _, err := proc.NewSession(ctx, SessionSpec{Cwd: cwd}); err != nil {
		t.Fatalf("mode ok: err = %v", err)
	}
}

func writeTestLog(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
