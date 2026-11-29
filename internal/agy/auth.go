package agy

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ErrAuthRequired means agy's worker log confirmed the saved sign-in is absent,
// unreadable, or rejected by OAuth and the account must sign in again.
var ErrAuthRequired = errors.New("antigravity sign-in required")

// ErrAuthUncertain means agy returned -32000 (Authentication required), but its
// worker log did not confirm that the saved sign-in is invalid (e.g. network or
// proxy error, timeout, transient OAuth 5xx/429, or missing worker log).
var ErrAuthUncertain = errors.New("antigravity sign-in check failed")

// IsAuthError reports whether err confirms the account must sign in again.
func IsAuthError(err error) bool { return errors.Is(err, ErrAuthRequired) }

// IsUncertainAuthError reports whether err is a -32000 auth error whose cause
// was not confirmed to be an invalid sign-in.
func IsUncertainAuthError(err error) bool { return errors.Is(err, ErrAuthUncertain) }

const maxAuthDetailLen = 240

// Definite OAuth / keyring auth failure substrings verified against agy 1.5.3.
// Anything else behind RPC -32000 is treated as ErrAuthUncertain and rechecked
// in the background.
var definiteOAuthErrors = []string{
	`oauth2: "invalid_grant"`,
	`oauth2: "invalid_client"`,
	`oauth2: "unauthorized_client"`,
	`oauth2: "invalid_request"`,
	`oauth2: "invalid_scope"`,
	`oauth2: "unsupported_grant_type"`,
	`oauth2: token expired and refresh token is not set`,
}

var definiteKeyringPrefixes = []string{
	"keyringAuth: failed to load stored token:",
	"keyringAuth: failed to get oauth params:",
	"keyringAuth: incomplete GCP onboarding",
}

const (
	prefixSilentSignInFailed = "Silent sign-in failed"
	prefixKeyring            = "keyringAuth:"
	prefixSavedTokenInvalid  = "keyringAuth: saved token invalid:"
	prefixNetworkValidation  = "keyringAuth: token validation failed due to network error"
	prefixTimedOut           = "keyringAuth: timed out after "
	prefixContextCancelled   = "keyringAuth: context cancelled"
	prefixFetchUserInfo      = "keyringAuth: failed to fetch user info:"
	prefixRefreshNetwork     = "token refresh failed due to network error:"
	prefixRefreshFailed      = "token refresh failed:"
)

// authLogCursor records the front/worker log position before an RPC call so a
// -32000 error inspects only the worker spawned during that call (or the lines
// appended to an existing worker's log).
type authLogCursor struct {
	frontWorkers int
	workerPID    int
	workerPath   string
	workerOffset int64
}

func (p *Proc) snapshotAuthLog(sessionID string) authLogCursor {
	if p.cmd == nil || p.cmd.Process == nil {
		return authLogCursor{}
	}
	front, err := p.readLog("acp-front", p.cmd.Process.Pid)
	if err != nil {
		return authLogCursor{}
	}
	pids := startedWorkerPIDs(front)
	cursor := authLogCursor{frontWorkers: len(pids)}
	targetPID := 0
	if sessionID != "" {
		targetPID = workerPIDFromFront(front, sessionID)
	}
	if targetPID == 0 && len(pids) > 0 {
		targetPID = pids[len(pids)-1]
	}
	if targetPID == 0 {
		return cursor
	}
	path, err := p.newestLogPath("acp-worker", targetPID)
	if err != nil {
		return cursor
	}
	info, err := os.Stat(path)
	if err != nil {
		return cursor
	}
	cursor.workerPID = targetPID
	cursor.workerPath = path
	cursor.workerOffset = info.Size()
	return cursor
}

func (p *Proc) authError(method, sessionID string, cursor authLogCursor, err error) error {
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != codeAuthRequired {
		return err
	}
	return p.classifyRPCAuthError(method, sessionID, cursor, rpcErr)
}

func (p *Proc) classifyRPCAuthError(method, sessionID string, cursor authLogCursor, rpcErr *RPCError) error {
	if p.cmd != nil && p.cmd.Process != nil {
		if front, err := p.readLog("acp-front", p.cmd.Process.Pid); err == nil {
			pids := startedWorkerPIDs(front)
			// Priority 1: inspect newly started workers (newest first), skipping
			// concurrent workers that did not log an auth failure.
			for i := len(pids) - 1; i >= cursor.frontWorkers; i-- {
				text, err := p.readLog("acp-worker", pids[i])
				if err != nil {
					continue
				}
				if found, definite, detail := classifyAuthLog(text); found {
					return formatAuthError(method, definite, detail, rpcErr.Message)
				}
			}
			// Priority 2: inspect lines appended to an already-running worker
			// (e.g. session/prompt on an existing worker or single-worker fakes).
			targetPID := 0
			if sessionID != "" {
				targetPID = workerPIDFromFront(front, sessionID)
			}
			if targetPID == 0 {
				targetPID = cursor.workerPID
			}
			if targetPID == 0 && len(pids) > 0 {
				targetPID = pids[len(pids)-1]
			}
			if targetPID > 0 {
				if path, err := p.newestLogPath("acp-worker", targetPID); err == nil {
					if raw, err := os.ReadFile(path); err == nil {
						if targetPID == cursor.workerPID && path == cursor.workerPath && cursor.workerOffset > 0 && int64(len(raw)) >= cursor.workerOffset {
							raw = raw[cursor.workerOffset:]
						}
						if found, definite, detail := classifyAuthLog(string(raw)); found {
							return formatAuthError(method, definite, detail, rpcErr.Message)
						}
					}
				}
			}
		}
	}
	return fmt.Errorf("%w (%s: %s)", ErrAuthUncertain, method, rpcErr.Message)
}

func formatAuthError(method string, definite bool, detail, fallback string) error {
	reason := truncateDetail(detail)
	if reason == "" {
		reason = fallback
	}
	if definite {
		return fmt.Errorf("%w (%s: %s)", ErrAuthRequired, method, reason)
	}
	return fmt.Errorf("%w (%s: %s)", ErrAuthUncertain, method, reason)
}

// classifyAuthLog inspects an acp-worker log snippet from a -32000 failure.
// found is false when the log contains no auth-failure lines (e.g. a healthy
// concurrent worker). definite is true only for confirmed invalid/absent
// credentials; everything else returns definite=false (uncertain).
func classifyAuthLog(text string) (found bool, definite bool, detail string) {
	var (
		sawSilentFailed bool
		sawKeyring      bool
		definiteDetail  string
		uncertainDetail string
	)
	for line := range strings.SplitSeq(text, "\n") {
		msg := stripGlogPrefix(line)
		if msg == "" {
			continue
		}
		if strings.HasPrefix(msg, prefixSilentSignInFailed) {
			sawSilentFailed = true
			continue
		}
		if strings.HasPrefix(msg, prefixRefreshNetwork) {
			sawKeyring = true
			uncertainDetail = msg
			continue
		}
		if strings.HasPrefix(msg, prefixRefreshFailed) {
			sawKeyring = true
			rest := strings.TrimSpace(strings.TrimPrefix(msg, prefixRefreshFailed))
			if isDefiniteOAuthError(rest) {
				definiteDetail = msg
			} else {
				uncertainDetail = msg
			}
			continue
		}
		if !strings.HasPrefix(msg, prefixKeyring) {
			continue
		}
		sawKeyring = true
		if hasAnyPrefix(msg, definiteKeyringPrefixes) {
			definiteDetail = msg
			continue
		}
		if strings.HasPrefix(msg, prefixSavedTokenInvalid) {
			rest := strings.TrimSpace(strings.TrimPrefix(msg, prefixSavedTokenInvalid))
			normalized := "token refresh failed: " + rest
			if isDefiniteOAuthError(rest) {
				definiteDetail = normalized
			} else {
				uncertainDetail = normalized
			}
			continue
		}
		if strings.HasPrefix(msg, prefixNetworkValidation) ||
			strings.HasPrefix(msg, prefixTimedOut) ||
			strings.HasPrefix(msg, prefixContextCancelled) ||
			strings.HasPrefix(msg, prefixFetchUserInfo) {
			uncertainDetail = msg
		}
	}

	switch {
	case definiteDetail != "":
		return true, true, definiteDetail
	case uncertainDetail != "":
		return true, false, uncertainDetail
	case sawSilentFailed && !sawKeyring:
		return true, true, "no stored sign-in token"
	case sawSilentFailed:
		return true, false, "silent sign-in failed"
	default:
		return false, false, ""
	}
}

func isDefiniteOAuthError(s string) bool {
	for _, sub := range definiteOAuthErrors {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func stripGlogPrefix(line string) string {
	line = strings.TrimSpace(line)
	if len(line) > 0 && (line[0] == 'I' || line[0] == 'W' || line[0] == 'E' || line[0] == 'F') {
		if idx := strings.Index(line, "] "); idx >= 0 {
			return strings.TrimSpace(line[idx+2:])
		}
	}
	return line
}

func truncateDetail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxAuthDetailLen {
		return s
	}
	cut := maxAuthDetailLen - 3
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimSpace(s[:cut]) + "..."
}

func startedWorkerPIDs(front string) []int {
	matches := startedWorker.FindAllStringSubmatch(front, -1)
	if len(matches) == 0 {
		return nil
	}
	pids := make([]int, 0, len(matches))
	for _, m := range matches {
		if pid, err := strconv.Atoi(m[2]); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids
}

func workerPIDFromFront(front, sessionID string) int {
	servedBy := regexp.MustCompile(`session ` + regexp.QuoteMeta(sessionID) + ` served by worker (\d+)`)
	served := servedBy.FindAllStringSubmatch(front, -1)
	if served == nil {
		return 0
	}
	worker := served[len(served)-1][1]
	workerPid := 0
	for _, m := range startedWorker.FindAllStringSubmatch(front, -1) {
		if m[1] == worker {
			workerPid, _ = strconv.Atoi(m[2])
		}
	}
	return workerPid
}

func sessionIDFromParams(params any) string {
	switch m := params.(type) {
	case map[string]string:
		return m["sessionId"]
	case map[string]any:
		id, _ := m["sessionId"].(string)
		return id
	default:
		return ""
	}
}
