// Package agytest provides a scripted stand-in for `agy acp`, run by test
// binaries in place of the real agy.
//
// The live input of each prompt (text after the last </history>, or the
// whole last text block) may hold one directive line:
//
//	@tool NAME JSON      call the client tool NAME, reply "tool said: <result>";
//	                     a result "@hang" makes it produce nothing until cancelled
//	@toolchain A B ...   one model call per tool: call A, then call B after A's
//	                     result, ..., reply "tool said: <last result>"
//	@nativetool NAME JSON
//	                     run a native tool step (2 model calls), then call the
//	                     client tool NAME
//	@parallel A B ...    call tools A, B, ... through the parallel tool
//	@serial A B ...      one model call that asks for tools A, B, ... one
//	                     after the other
//	@hang                produce nothing until cancelled
//	@think-hang          a thought, then nothing until cancelled
//	@overflow            fail the model call: input over the window
//	@retry429            fail the model call (capacity), stream RetryNotice,
//	                     then reply "retried" from a call that succeeds
//	@steps               reply "steps: N", N the steps before this prompt
//	@ok                  report a model call that succeeded, reply "ok"
//	@risk429             risk control: report RiskError (a 429 naming no
//	                     wait) up to RiskAttempts times, then end the turn
//	@stuck               report StuckError (a 200 with nothing in it) up to
//	                     StuckAttempts times, as agy retries it without
//	                     end, then end the turn
//	@blocked             report BlockedError, then end the turn
//	@maxtokens           report a call cut off at the output token limit,
//	                     reply "cut"
//	@failonce            fail the model call with FailOnceError the first
//	                     time this process sees this input; later ones get
//	                     the usual reply
//
// Anything else gets a thought and "reply to: <input>".
//
// With --login the fake signs in like `agy acp --login`: it prints a
// Google link and accepts LoginCode.
//
// A failed model call is reported, before agy's line about it, as a
// ModelCall posted to the --cloud_code_endpoint path plus ModelCallPath;
// so is a later call that succeeds. Calls that just succeed are not,
// except those of "@ok".
//
// Its language server also answers GetUserStatus and
// RetrieveUserQuotaSummary; the gemini-weekly bucket loses
// QuotaPerPrompt for every prompt the process served.
//
// Like agy, the fake runs a language server with the session's steps
// (stored in its conversation file) and logs its port. Each model call
// step reports Step* tokens, and a turn's usage sums them. After
// RevertToCascadeStep the next prompt replies "stale stream" unless the
// session was resumed, as agy streams stale text then. Environment:
//
//	FAKE_AGY_LOG    append every request as a JSON line; language server
//	                calls have the method "ls/<Name>"
//	FAKE_AGY_QUOTA  fail every prompt's model call: weekly quota (QuotaError)
//	FAKE_AGY_MODELS report these comma-separated model ids instead of
//	                Models
//	FAKE_AGY_IGNORE_CLOSE
//	                never answer session/close
//	FAKE_AGY_OPEN_DELAY
//	                a duration, e.g. 300ms: session/new, resume and load
//	                take that long, as agy does while it starts a worker
//	FAKE_AGY_INIT_DELAY
//	                a duration: initialize takes that long
//	FAKE_AGY_CONFIG_DELAY
//	                a duration: session/set_config_option takes that long
//	FAKE_AGY_AUTH_MODE
//	                comma-separated auth modes for session/new and reopen
//	                (ok, network, proxy_502, timeout, oauth_503, unknown,
//	                invalid_grant, no_token); holds on the last entry
//	FAKE_AGY_AUTH_FILE
//	                file read on each session/new and reopen for the current
//	                auth mode (overrides FAKE_AGY_AUTH_MODE)
package agytest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Step types the fake records, as agy names them.
const (
	stepUserInput  = "CORTEX_STEP_TYPE_USER_INPUT"
	stepSteerInput = "CORTEX_STEP_TYPE_USER_INPUT:steer"
	stepPlanner    = "CORTEX_STEP_TYPE_PLANNER_RESPONSE"
	stepGeneric    = "CORTEX_STEP_TYPE_GENERIC"
	// stepErrorMessage records a failed model call.
	stepErrorMessage = "CORTEX_STEP_TYPE_ERROR_MESSAGE"
)

// Tokens of each model call (PLANNER_RESPONSE step): uncached input,
// cache reads, and output, which includes the thoughts.
const (
	StepInput   = 60
	StepCached  = 40
	StepOutput  = 10
	StepThought = 5
)

// stepModelUsage is a step's metadata.modelUsage, in agy's format.
var stepModelUsage = map[string]string{
	"inputTokens": fmt.Sprint(StepInput), "cacheReadTokens": fmt.Sprint(StepCached),
	"outputTokens": fmt.Sprint(StepOutput), "thinkingOutputTokens": fmt.Sprint(StepThought),
}

// OverflowError is the model error of the "@overflow" prompt, as agy
// words it for Gemini.
const OverflowError = "INVALID_ARGUMENT (code 400): The input token count exceeds the maximum number of tokens allowed 1048576."

// EnvRun makes a test binary act as the fake agent (see Main).
const EnvRun = "FAKE_AGY"

// The weekly quota error of FAKE_AGY_QUOTA (Claude's, agy 1.5.3) and the
// wait Google names; agy replies "⚠ " + QuotaUserError.
const (
	QuotaUserError  = "Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 2h0m0s."
	QuotaError      = "RESOURCE_EXHAUSTED (code 429): " + QuotaUserError
	QuotaRetryAfter = 2 * time.Hour
)

// FailOnceError is the model error of "@failonce".
const FailOnceError = "UNAVAILABLE (code 503): No capacity available for model on the server"

// failedOnce holds the inputs "@failonce" already failed in this process.
var failedOnce sync.Map

// CapacityError is the model error of "@retry429"; RetryNotice is the
// line agy streams before it retries.
const (
	CapacityError = "RESOURCE_EXHAUSTED (code 429): You have exhausted your capacity on this model. Resets in 0s."
	RetryNotice   = "⚠ API error (attempt 1): " + CapacityError
)

// ModelCallPath is where the fake posts a ModelCall, under its
// --cloud_code_endpoint.
const ModelCallPath = "/fake/model-call"

// ModelCall is the outcome of one of the fake's model calls: Code 200 for
// one that succeeded. Model is the upstream model it named.
type ModelCall struct {
	Session    string        `json:"session"`
	Model      string        `json:"model"`
	Code       int           `json:"code"`
	Message    string        `json:"message,omitempty"`
	RetryAfter time.Duration `json:"retryAfter,omitempty"`
	// Truncated marks a call that answered but stopped at the output
	// token limit (Code 200).
	Truncated bool `json:"truncated,omitempty"`
}

// UpstreamModel is the model every model call of the fake names.
const UpstreamModel = "fake-upstream-model"

// RiskError is the 429 that Google's risk control answers "@risk429" with
// (live, 2026-11-15): no RetryInfo, no Retry-After. The fake repeats the
// call RiskAttempts times, RiskRetryDelay apart, unless the call report is
// refused, as agy retries, and then ends the turn.
const (
	RiskError      = "RESOURCE_EXHAUSTED (code 429): Resource has been exhausted (e.g. check quota)."
	RiskAttempts   = 6
	RiskRetryDelay = 20 * time.Millisecond
)

// StuckError is the call failure of "@stuck": the proxy's verdict on a
// stream that held nothing. The fake repeats the call StuckAttempts times
// unless the call report is refused, and then ends the turn; a relay that
// never stops the session sees the whole run.
const (
	StuckError    = "empty response"
	StuckAttempts = 15
)

// BlockedError is the call failure of "@blocked": a stream Google's
// content safety filter stopped.
const BlockedError = "response blocked by Google's content safety filter (finishReason SAFETY)"

// LoginCode is the authorization code the fake login accepts; it signs in
// LoginEmail.
const (
	LoginCode  = "4/fake-code"
	LoginEmail = "fake@example.com"
)

// QuotaPerPrompt is the gemini-weekly share each prompt uses.
const QuotaPerPrompt = 0.01

func login() {
	fmt.Println("Open this link in a browser to log in with Google:")
	fmt.Println()
	fmt.Println("  https://accounts.google.com/o/oauth2/auth?client_id=fake&redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback")
	fmt.Println()
	fmt.Println("Then paste the authorization code, or the full URL of the page you land on, and press Enter:")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if strings.TrimSpace(line) != LoginCode {
		fmt.Println(`couldn't log in: token exchange failed: oauth2: "invalid_grant" "Bad Request"`)
		os.Exit(1)
	}
	fmt.Printf("Logged in as %s.\n", LoginEmail)
}

// RefreshToken is the imported refresh token the fake accepts.
const RefreshToken = "1//fake-refresh-token"

// checkTokenFile mirrors agy's check of an imported sign-in: with a token file,
// session/new needs its refresh token and auth_method "consumer". Without one
// the fake counts as signed in, as before imports existed. When invalid, it
// writes matching agy 1.5.3 worker auth logs and returns true.
func (f *fake) checkTokenFile() bool {
	raw, err := os.ReadFile(filepath.Join(f.geminiDir, "antigravity-cli", "antigravity-oauth-token"))
	if err != nil {
		return false
	}
	var record struct {
		Token struct {
			RefreshToken string `json:"refresh_token"`
		} `json:"token"`
		AuthMethod string `json:"auth_method"`
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		f.appendLogs("acp-worker",
			fmt.Sprintf("keyringAuth: failed to load stored token: %v", err),
			"Silent sign-in failed; session requests fail with auth_required until the client signs in.",
		)
		return true
	}
	if record.Token.RefreshToken == "" {
		f.appendLogs("acp-worker",
			"keyringAuth: loaded token, expiry=0001-01-01 00:00:00 +0000 UTC expired=true",
			"token refresh failed: oauth2: token expired and refresh token is not set",
			"keyringAuth: saved token invalid: oauth2: token expired and refresh token is not set",
			"Silent sign-in failed; session requests fail with auth_required until the client signs in.",
		)
		return true
	}
	if record.Token.RefreshToken != RefreshToken || record.AuthMethod != "consumer" {
		f.appendLogs("acp-worker",
			"keyringAuth: loaded token, expiry=0001-01-01 00:00:00 +0000 UTC expired=true",
			`token refresh failed: oauth2: "invalid_grant" "Token has been expired or revoked."`,
			`keyringAuth: saved token invalid: oauth2: "invalid_grant" "Token has been expired or revoked."`,
			"Silent sign-in failed; session requests fail with auth_required until the client signs in.",
		)
		return true
	}
	return false
}

// checkAuthFail evaluates FAKE_AGY_AUTH_FILE / FAKE_AGY_AUTH_MODE (and, when
// checkToken is true, the account's token file), writes matching agy 1.5.3
// worker logs, and reports whether the RPC should fail with -32000.
func (f *fake) checkAuthFail(checkToken bool) bool {
	mode := ""
	if path := os.Getenv("FAKE_AGY_AUTH_FILE"); path != "" {
		if raw, err := os.ReadFile(path); err == nil {
			mode = strings.TrimSpace(string(raw))
		}
	} else if len(f.authModes) > 0 {
		f.mu.Lock()
		idx := min(f.authStep, len(f.authModes)-1)
		mode = f.authModes[idx]
		f.authStep++
		f.mu.Unlock()
	}

	switch mode {
	case "", "ok":
		if checkToken {
			return f.checkTokenFile()
		}
		return false
	case "network":
		f.appendLogs("acp-worker",
			"keyringAuth: loaded token, expiry=0001-01-01 00:00:00 +0000 UTC expired=true",
			`token refresh failed due to network error: Post "https://oauth2.googleapis.com/token": unexpected EOF`,
			`keyringAuth: token validation failed due to network error (token may still be valid): Post "https://oauth2.googleapis.com/token": unexpected EOF`,
			"Silent sign-in failed; session requests fail with auth_required until the client signs in.",
		)
		return true
	case "proxy_502":
		f.appendLogs("acp-worker",
			"keyringAuth: loaded token, expiry=0001-01-01 00:00:00 +0000 UTC expired=true",
			`token refresh failed: Post "https://oauth2.googleapis.com/token": Bad Gateway`,
			`keyringAuth: saved token invalid: Post "https://oauth2.googleapis.com/token": Bad Gateway`,
			"Silent sign-in failed; session requests fail with auth_required until the client signs in.",
		)
		return true
	case "timeout":
		f.appendLogs("acp-worker",
			"keyringAuth: loaded token, expiry=0001-01-01 00:00:00 +0000 UTC expired=true",
			"keyringAuth: timed out after 10s, skipping keyring auth",
			"Silent sign-in failed; session requests fail with auth_required until the client signs in.",
		)
		return true
	case "oauth_503":
		f.appendLogs("acp-worker",
			"keyringAuth: loaded token, expiry=0001-01-01 00:00:00 +0000 UTC expired=true",
			`token refresh failed: oauth2: "temporarily_unavailable" "backend down"`,
			`keyringAuth: saved token invalid: oauth2: "temporarily_unavailable" "backend down"`,
			"Silent sign-in failed; session requests fail with auth_required until the client signs in.",
		)
		return true
	case "unknown", "no_log":
		return true
	case "invalid_grant":
		f.appendLogs("acp-worker",
			"keyringAuth: loaded token, expiry=0001-01-01 00:00:00 +0000 UTC expired=true",
			`token refresh failed: oauth2: "invalid_grant" "Token has been expired or revoked."`,
			`keyringAuth: saved token invalid: oauth2: "invalid_grant" "Token has been expired or revoked."`,
			"Silent sign-in failed; session requests fail with auth_required until the client signs in.",
		)
		return true
	case "no_token":
		f.appendLogs("acp-worker",
			"Silent sign-in failed; session requests fail with auth_required until the client signs in.",
		)
		return true
	default:
		return true
	}
}

// Models is the catalog the fake reports.
var Models = []map[string]string{
	{"modelId": "gemini-3.8-flash-low", "name": "Gemini 3.8 Flash (Low)"},
	{"modelId": "gemini-3.8-flash-high", "name": "Gemini 3.8 Flash (High)"},
	{"modelId": "claude-opus-5-5-high", "name": "Claude Opus 5.5 (High)"},
}

// catalog is Models, or the ids FAKE_AGY_MODELS lists.
func catalog() []map[string]string {
	ids := os.Getenv("FAKE_AGY_MODELS")
	if ids == "" {
		return Models
	}
	var out []map[string]string
	for _, id := range strings.Split(ids, ",") {
		out = append(out, map[string]string{"modelId": id, "name": id})
	}
	return out
}

type fake struct {
	geminiDir         string
	cloudCodeEndpoint string
	started           string // log file timestamp
	log               *os.File
	lsOnce            sync.Once

	outMu sync.Mutex
	out   *bufio.Writer
	logMu sync.Mutex

	// Delays controlled by FAKE_AGY_*_DELAY.
	openDelay   time.Duration
	initDelay   time.Duration
	configDelay time.Duration
	authModes   []string

	mu        sync.Mutex
	sessions  map[string]*fakeSession
	nextID    int
	prompts   int
	prompts3p int
	authStep  int
}

type fakeSession struct {
	url, headerName, token string
	model                  string
	cancel                 context.CancelFunc
	turn                   *fakeTurn
	steps                  []string
	stale                  bool
}

type fakeTurn struct {
	ownerID   json.RawMessage
	stepStart int
	steered   []fakeSteer
}

type fakeSteer struct {
	echo    string
	summary string
}

type promptBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	MimeType string `json:"mimeType"`
	Resource *struct {
		Text string `json:"text"`
	} `json:"resource"`
}

type rpcMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
}

// Main serves ACP on stdin/stdout until stdin closes.
func Main() {
	f := &fake{out: bufio.NewWriter(os.Stdout), sessions: map[string]*fakeSession{}, started: time.Now().Format("20060102_150405")}
	for i, arg := range os.Args {
		if i+1 == len(os.Args) {
			break
		}
		switch arg {
		case "--gemini-dir":
			f.geminiDir = os.Args[i+1]
		case "--cloud_code_endpoint":
			f.cloudCodeEndpoint = os.Args[i+1]
		}
	}
	if slices.Contains(os.Args, "--login") {
		login()
		return
	}
	f.openDelay = envDuration("FAKE_AGY_OPEN_DELAY")
	f.initDelay = envDuration("FAKE_AGY_INIT_DELAY")
	f.configDelay = envDuration("FAKE_AGY_CONFIG_DELAY")
	if raw := strings.TrimSpace(os.Getenv("FAKE_AGY_AUTH_MODE")); raw != "" {
		for _, mode := range strings.Split(raw, ",") {
			f.authModes = append(f.authModes, strings.TrimSpace(mode))
		}
	}
	// The fake is its own only worker (agy acp --process-per-session).
	f.appendLog("acp-front", fmt.Sprintf("front: started worker 1 (pid %d)", os.Getpid()))
	if path := os.Getenv("FAKE_AGY_LOG"); path != "" {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			fmt.Fprintln(os.Stderr, "fake agy:", err)
			os.Exit(1)
		}
		f.log = file
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 1<<20), 64<<20)
	for scanner.Scan() {
		var msg rpcMessage
		if json.Unmarshal(scanner.Bytes(), &msg) != nil || msg.Method == "" {
			continue // responses to our requests are not used
		}
		f.record(scanner.Bytes())
		go f.handle(msg)
	}
}

func (f *fake) record(line []byte) {
	if f.log == nil {
		return
	}
	f.outMu.Lock()
	defer f.outMu.Unlock()
	f.log.Write(append(append([]byte{}, line...), '\n'))
}

func (f *fake) send(v any) {
	raw, _ := json.Marshal(v)
	f.outMu.Lock()
	defer f.outMu.Unlock()
	f.out.Write(raw)
	f.out.WriteByte('\n')
	f.out.Flush()
}

func (f *fake) reply(id json.RawMessage, result any) {
	f.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (f *fake) fail(id json.RawMessage, code int, message string) {
	f.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
}

func (f *fake) update(sessionID string, update map[string]any) {
	f.send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": sessionID, "update": update}})
}

func (f *fake) chunk(sessionID, kind, text string) {
	f.update(sessionID, map[string]any{"sessionUpdate": kind, "content": map[string]string{"type": "text", "text": text}})
}

type sessionParams struct {
	SessionID  string `json:"sessionId"`
	MCPServers []struct {
		URL     string `json:"url"`
		Headers []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"headers"`
	} `json:"mcpServers"`
}

func envDuration(name string) time.Duration {
	raw := os.Getenv(name)
	if raw == "" {
		return 0
	}
	delay, err := time.ParseDuration(raw)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake agy:", err)
		os.Exit(1)
	}
	return delay
}

func (f *fake) handle(msg rpcMessage) {
	switch msg.Method {
	case "initialize":
		time.Sleep(f.initDelay)
		f.reply(msg.ID, map[string]any{
			"protocolVersion":   1,
			"agentInfo":         map[string]string{"name": "fake-agy", "version": "1.5.3"},
			"agentCapabilities": map[string]any{"sessionCapabilities": map[string]any{"resume": map[string]any{}}},
		})
	case "session/new":
		if f.checkAuthFail(true) {
			f.fail(msg.ID, -32000, "Authentication required")
			return
		}
		var p sessionParams
		json.Unmarshal(msg.Params, &p)
		time.Sleep(f.openDelay)
		f.mu.Lock()
		f.nextID++
		id := fmt.Sprintf("fake-%d-%d", os.Getpid(), f.nextID)
		f.mu.Unlock()
		os.MkdirAll(filepath.Dir(f.store(id)), 0o700)
		f.open(id, p, nil)
		f.reply(msg.ID, map[string]any{"sessionId": id, "models": map[string]any{"availableModels": catalog()}})
	case "session/resume", "session/load":
		if f.checkAuthFail(false) {
			f.fail(msg.ID, -32000, "Authentication required")
			return
		}
		var p sessionParams
		json.Unmarshal(msg.Params, &p)
		time.Sleep(f.openDelay)
		raw, err := os.ReadFile(f.store(p.SessionID))
		if err != nil {
			f.fail(msg.ID, -32602, "unknown session")
			return
		}
		var steps []string
		json.Unmarshal(raw, &steps)
		f.open(p.SessionID, p, steps)
		f.reply(msg.ID, map[string]any{})
	case "session/close":
		if os.Getenv("FAKE_AGY_IGNORE_CLOSE") != "" {
			return
		}
		var p sessionParams
		json.Unmarshal(msg.Params, &p)
		f.mu.Lock()
		delete(f.sessions, p.SessionID)
		f.mu.Unlock()
		f.reply(msg.ID, map[string]any{})
	case "session/set_config_option":
		var p struct {
			SessionID string `json:"sessionId"`
			ConfigID  string `json:"configId"`
			Value     string `json:"value"`
		}
		json.Unmarshal(msg.Params, &p)
		time.Sleep(f.configDelay)
		offered := slices.ContainsFunc(catalog(), func(m map[string]string) bool { return m["modelId"] == p.Value })
		if p.ConfigID == "model" && !offered {
			// agy 1.5.3's answer to a slug outside the account's catalog.
			f.fail(msg.ID, -32602, "Unknown model ID: "+p.Value)
			return
		}
		if p.ConfigID == "model" {
			f.mu.Lock()
			if s := f.sessions[p.SessionID]; s != nil {
				s.model = p.Value
			}
			f.mu.Unlock()
		}
		f.reply(msg.ID, map[string]any{"configOptions": []any{}})
	case "session/prompt":
		f.prompt(msg)
	case "session/cancel":
		var p sessionParams
		json.Unmarshal(msg.Params, &p)
		f.mu.Lock()
		if s := f.sessions[p.SessionID]; s != nil && s.cancel != nil {
			s.cancel()
		}
		f.mu.Unlock()
	default:
		if msg.ID != nil {
			f.fail(msg.ID, -32601, "method not found")
		}
	}
}

func (f *fake) store(id string) string {
	return filepath.Join(f.geminiDir, "antigravity-cli", "conversations", id+".db")
}

func (f *fake) open(id string, p sessionParams, steps []string) {
	f.lsOnce.Do(f.startLanguageServer)
	s := &fakeSession{steps: steps}
	if len(p.MCPServers) > 0 {
		s.url = p.MCPServers[0].URL
		for _, h := range p.MCPServers[0].Headers {
			s.headerName = h.Name
			s.token = h.Value
		}
	}
	f.mu.Lock()
	f.sessions[id] = s
	f.saveLocked(id, s)
	f.mu.Unlock()
	f.appendLog("acp-front", fmt.Sprintf("front: session %s served by worker 1", id))
}

// addSteps appends steps to the session's trajectory.
func (f *fake) addSteps(id string, s *fakeSession, steps ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s.steps = append(s.steps, steps...)
	f.saveLocked(id, s)
}

func (f *fake) saveLocked(id string, s *fakeSession) {
	raw, _ := json.Marshal(s.steps)
	os.WriteFile(f.store(id), raw, 0o600)
}

// appendLog writes a glog-style line to <kind>-<ts>-<pid>.log.
func (f *fake) appendLog(kind, line string) {
	f.appendLogs(kind, line)
}

func (f *fake) appendLogs(kind string, lines ...string) {
	f.logMu.Lock()
	defer f.logMu.Unlock()
	dir := filepath.Join(f.geminiDir, "antigravity-cli", "log")
	os.MkdirAll(dir, 0o700)
	file, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("%s-%s-%d.log", kind, f.started, os.Getpid())), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake agy:", err)
		os.Exit(1)
	}
	defer file.Close()
	ts := time.Now().Format("0102 15:04:05.000000")
	var buf bytes.Buffer
	for _, line := range lines {
		fmt.Fprintf(&buf, "I%s       1 fake.go:1] %s\n", ts, line)
	}
	file.Write(buf.Bytes())
}

func (f *fake) startLanguageServer() {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake agy:", err)
		os.Exit(1)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /exa.language_server_pb.LanguageServerService/{method}", f.serveLanguageServer)
	go http.Serve(listener, mux)
	f.appendLog("acp-worker", fmt.Sprintf("Language server listening on random port at %d for HTTP", listener.Addr().(*net.TCPAddr).Port))
}

func (f *fake) serveLanguageServer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		CascadeID        string `json:"cascadeId"`
		StepOffset       int    `json:"stepOffset"`
		StepIndex        int    `json:"stepIndex"`
		ConversationOnly bool   `json:"conversationOnly"`
	}
	var raw []byte
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	logged, _ := json.Marshal(map[string]any{"method": "ls/" + r.PathValue("method"), "params": req})
	f.record(logged)

	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.PathValue("method") {
	case "GetUserStatus":
		writeJSON(w, map[string]any{"userStatus": map[string]any{
			"email": LoginEmail, "name": "Fake User",
			"planStatus": map[string]any{"planInfo": map[string]any{"planName": "Pro"}},
			"userTier":   map[string]any{"name": "Google AI Pro"},
		}})
		return
	case "RetrieveUserQuotaSummary":
		resetHours := 72
		if raw := os.Getenv("FAKE_AGY_QUOTA_RESET_HOURS"); raw != "" {
			if h, err := strconv.Atoi(raw); err == nil && h > 0 {
				resetHours = h
			}
		}
		reset := time.Now().Add(time.Duration(resetHours) * time.Hour).UTC().Format(time.RFC3339)
		writeJSON(w, map[string]any{"response": map[string]any{"groups": []any{
			map[string]any{"displayName": "Gemini Models", "buckets": []any{
				map[string]any{"bucketId": "gemini-weekly", "displayName": "Weekly Limit Remaining", "window": "weekly", "remainingFraction": max(0.0, 1-QuotaPerPrompt*float64(f.prompts)), "resetTime": reset},
				map[string]any{"bucketId": "gemini-5h", "displayName": "Five Hour Limit Remaining", "window": "5h", "remainingFraction": 1, "resetTime": reset},
			}},
			map[string]any{"displayName": "Claude and GPT models", "buckets": []any{
				map[string]any{"bucketId": "3p-weekly", "displayName": "Weekly Limit Remaining", "window": "weekly", "remainingFraction": max(0.0, 1-QuotaPerPrompt*float64(f.prompts3p)), "resetTime": reset},
			}},
		}}})
		return
	}
	s := f.sessions[req.CascadeID]
	if s == nil {
		http.Error(w, "run state not found", http.StatusInternalServerError)
		return
	}
	switch r.PathValue("method") {
	case "GetCascadeTrajectorySteps":
		steps := []map[string]any{}
		execution := ""
		for i, step := range s.steps {
			// Like agy, each turn's steps (including mid-turn steers) share an executionId.
			if step == stepUserInput {
				execution = fmt.Sprintf("exec-%d", i)
			}
			if i < req.StepOffset {
				continue
			}
			stepType := step
			if step == stepSteerInput {
				stepType = stepUserInput
			}
			metadata := map[string]any{"executionId": execution}
			entry := map[string]any{"type": stepType, "metadata": metadata}
			switch step {
			case stepPlanner:
				metadata["modelUsage"] = stepModelUsage
			}
			steps = append(steps, entry)
		}
		raw, _ = json.Marshal(map[string]any{"steps": steps})
	case "RevertToCascadeStep":
		s.steps = s.steps[:min(req.StepIndex+1, len(s.steps))]
		s.stale = true
		f.saveLocked(req.CascadeID, s)
		raw, _ = json.Marshal(map[string]any{"metadata": map[string]any{}})
	default:
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(raw)
}

func writeJSON(w http.ResponseWriter, v any) {
	raw, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.Write(raw)
}

func parsePrompt(blocks []promptBlock) (text string, steer fakeSteer) {
	var parts []string
	for _, block := range blocks {
		switch block.Type {
		case "image":
			parts = append(parts, fmt.Sprintf("[image:%s]", block.MimeType))
		case "resource":
			if block.Resource != nil && block.Resource.Text != "" {
				parts = append(parts, strings.TrimSpace(block.Resource.Text))
			}
		case "text":
			text = block.Text
		}
	}
	if strings.TrimSpace(text) != "" {
		parts = append(parts, text)
	}
	return text, fakeSteer{echo: text, summary: strings.Join(parts, " ")}
}

// endTurnReply formats a prompt's end_turn result, summing the model calls in
// steps and omitting usage when none ran in that prompt's window (as agy does).
func endTurnReply(steps []string) map[string]any {
	calls := int64(0)
	for _, step := range steps {
		if step == stepPlanner {
			calls++
		}
	}
	reply := map[string]any{"stopReason": "end_turn"}
	if calls > 0 {
		reply["usage"] = map[string]int64{
			"inputTokens":      calls * StepInput,
			"cachedReadTokens": calls * StepCached,
			"outputTokens":     calls * StepOutput,
			"thoughtTokens":    calls * StepThought,
			"totalTokens":      calls * (StepInput + StepCached + StepOutput),
		}
	}
	return reply
}

func (f *fake) prompt(msg rpcMessage) {
	var p struct {
		SessionID string        `json:"sessionId"`
		Prompt    []promptBlock `json:"prompt"`
	}
	json.Unmarshal(msg.Params, &p)
	input, steer := parsePrompt(p.Prompt)

	f.mu.Lock()
	s := f.sessions[p.SessionID]
	if s == nil {
		f.mu.Unlock()
		f.fail(msg.ID, -32602, "unknown session")
		return
	}
	if s.turn != nil {
		if strings.TrimSpace(input) == "@failsteer" {
			f.mu.Unlock()
			f.fail(msg.ID, -32603, "Failed to send user message")
			return
		}
		s.steps = append(s.steps, stepSteerInput)
		f.saveLocked(p.SessionID, s)
		prevID := s.turn.ownerID
		prevReply := endTurnReply(s.steps[s.turn.stepStart:])
		s.turn.ownerID = msg.ID
		s.turn.stepStart = len(s.steps)
		s.turn.steered = append(s.turn.steered, steer)
		f.mu.Unlock()
		f.reply(prevID, prevReply)
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turn := &fakeTurn{ownerID: msg.ID, stepStart: len(s.steps)}
	s.cancel = cancel
	s.turn = turn
	stepsBefore, stale := len(s.steps), s.stale
	if strings.HasPrefix(s.model, "claude-") || strings.HasPrefix(s.model, "gpt-oss-") {
		f.prompts3p++
	} else {
		f.prompts++
	}
	f.mu.Unlock()

	finishTurn := func() json.RawMessage {
		f.mu.Lock()
		defer f.mu.Unlock()
		ownerID := turn.ownerID
		if s.turn == turn {
			s.turn = nil
		}
		return ownerID
	}

	f.chunk(p.SessionID, "user_message_chunk", input)
	if i := strings.LastIndex(input, "</history>"); i >= 0 {
		input = input[i+len("</history>"):]
	}
	input = strings.TrimSpace(input)

	f.addSteps(p.SessionID, s, stepUserInput)
	if failure, line := scriptedFailure(input); failure != nil {
		// agy ends the turn with a line about the error as the reply.
		failure.Session = p.SessionID
		if err := f.modelCall(*failure); err != nil {
			f.fail(finishTurn(), -32603, err.Error())
			return
		}
		f.addSteps(p.SessionID, s, stepErrorMessage)
		f.chunk(p.SessionID, "agent_message_chunk", "\n"+line+"\n")
		f.reply(finishTurn(), map[string]any{"stopReason": "end_turn"})
		return
	}
	text, err := f.respond(ctx, s, turn, p.SessionID, input)
	if ctx.Err() != nil {
		f.reply(finishTurn(), map[string]any{"stopReason": "cancelled"})
		return
	}
	if err != nil {
		f.fail(finishTurn(), -32603, err.Error())
		return
	}
	if input == "@steps" {
		text = fmt.Sprintf("steps: %d", stepsBefore)
	}
	if stale {
		text = "stale stream"
	}
	f.addSteps(p.SessionID, s, stepPlanner)
	f.chunk(p.SessionID, "agent_message_chunk", text)

	f.mu.Lock()
	reply := endTurnReply(s.steps[turn.stepStart:])
	ownerID := turn.ownerID
	if s.turn == turn {
		s.turn = nil
	}
	f.mu.Unlock()
	f.reply(ownerID, reply)
}

// scriptedFailure is the failed model call that ends a prompt with this
// input, and the line agy replies with; nil when the call succeeds.
func scriptedFailure(input string) (*ModelCall, string) {
	if os.Getenv("FAKE_AGY_QUOTA") != "" {
		wait := QuotaRetryAfter
		if raw := os.Getenv("FAKE_AGY_QUOTA_WAIT"); raw != "" {
			if d, err := time.ParseDuration(raw); err == nil {
				wait = d
			}
		}
		// An error with a user message: agy shows that message.
		return &ModelCall{Code: http.StatusTooManyRequests, Message: QuotaError, RetryAfter: wait}, "⚠ " + QuotaUserError
	}
	if strings.Contains(input, "@failonce") {
		if _, seen := failedOnce.LoadOrStore(input, true); !seen {
			return &ModelCall{Code: http.StatusServiceUnavailable, Message: FailOnceError}, "⚠ " + FailOnceError
		}
	}
	if rawCode := os.Getenv("FAKE_AGY_FAIL_CODE"); rawCode != "" {
		code, err := strconv.Atoi(rawCode)
		if err == nil && code > 0 {
			var wait time.Duration
			if rawWait := os.Getenv("FAKE_AGY_FAIL_RETRY_AFTER"); rawWait != "" {
				wait, _ = time.ParseDuration(rawWait)
			}
			msg := os.Getenv("FAKE_AGY_FAIL_MSG")
			return &ModelCall{Code: code, Message: msg, RetryAfter: wait}, msg
		}
	}
	if input == "@overflow" {
		return &ModelCall{Code: http.StatusBadRequest, Message: OverflowError}, "⚠ Agent execution terminated due to error."
	}
	return nil, ""
}

// modelCall posts the outcome of a model call to the Cloud Code endpoint.
func (f *fake) modelCall(call ModelCall) error {
	if f.cloudCodeEndpoint == "" {
		return errors.New("fake agy: no --cloud_code_endpoint to report model calls to")
	}
	call.Model = UpstreamModel
	body, _ := json.Marshal(call)
	resp, err := http.Post(f.cloudCodeEndpoint+ModelCallPath, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fake agy: model call report: %s", resp.Status)
	}
	return nil
}

func (f *fake) drainSteered(sessionID string, turn *fakeTurn) []string {
	f.mu.Lock()
	items := turn.steered
	turn.steered = nil
	f.mu.Unlock()

	var out []string
	for _, item := range items {
		f.chunk(sessionID, "user_message_chunk", item.echo)
		out = append(out, item.summary)
	}
	return out
}

func formatToolReply(result string, steered []string) string {
	reply := "tool said: " + result
	if len(steered) > 0 {
		reply += "\nuser steered: " + strings.Join(steered, " | ")
	}
	return reply
}

func (f *fake) respond(ctx context.Context, s *fakeSession, turn *fakeTurn, sessionID, input string) (string, error) {
	fields := strings.Fields(input)
	directive := ""
	if len(fields) > 0 {
		directive = fields[0]
	}
	switch directive {
	case "@hang":
		<-ctx.Done()
		return "", nil
	case "@think-hang":
		f.chunk(sessionID, "agent_thought_chunk", "thinking")
		<-ctx.Done()
		return "", nil
	case "@ok":
		if err := f.modelCall(ModelCall{Session: sessionID, Code: http.StatusOK}); err != nil {
			return "", err
		}
		return "ok", nil
	case "@risk429":
		for range RiskAttempts {
			// A refused report means the relay stopped the session.
			if err := f.modelCall(ModelCall{Session: sessionID, Code: http.StatusTooManyRequests, Message: RiskError}); err != nil {
				break
			}
			select {
			case <-ctx.Done():
				return "", nil
			case <-time.After(RiskRetryDelay):
			}
		}
		f.addSteps(sessionID, s, stepErrorMessage)
		return "⚠ " + RiskError, nil
	case "@stuck":
		for range StuckAttempts {
			// A refused report means the relay stopped the session.
			if err := f.modelCall(ModelCall{Session: sessionID, Code: http.StatusBadGateway, Message: StuckError}); err != nil {
				break
			}
			select {
			case <-ctx.Done():
				return "", nil
			case <-time.After(RiskRetryDelay):
			}
		}
		f.addSteps(sessionID, s, stepErrorMessage)
		return "⚠ Model produced invalid output.", nil
	case "@blocked":
		if err := f.modelCall(ModelCall{Session: sessionID, Code: http.StatusBadRequest, Message: BlockedError}); err != nil {
			return "", err
		}
		f.addSteps(sessionID, s, stepErrorMessage)
		return "⚠ Agent execution terminated due to error.", nil
	case "@maxtokens":
		if err := f.modelCall(ModelCall{Session: sessionID, Code: http.StatusOK, Truncated: true}); err != nil {
			return "", err
		}
		return "cut", nil
	case "@retry429":
		if err := f.modelCall(ModelCall{Session: sessionID, Code: http.StatusTooManyRequests, Message: CapacityError}); err != nil {
			return "", err
		}
		f.addSteps(sessionID, s, stepErrorMessage)
		f.chunk(sessionID, "agent_message_chunk", "\n"+RetryNotice+"\n")
		if err := f.modelCall(ModelCall{Session: sessionID, Code: http.StatusOK}); err != nil {
			return "", err
		}
		return "retried", nil
	case "@tool":
		name, args, _ := strings.Cut(strings.TrimSpace(strings.TrimPrefix(input, "@tool")), " ")
		f.addSteps(sessionID, s, stepPlanner, stepGeneric)
		result, err := callTool(ctx, s, name, json.RawMessage(args))
		if err != nil {
			return "", err
		}
		steered := f.drainSteered(sessionID, turn)
		if result == "@hang" {
			<-ctx.Done()
			return "", nil
		}
		return formatToolReply(result, steered), nil
	case "@toolchain":
		result := ""
		var steered []string
		for _, name := range fields[1:] {
			f.addSteps(sessionID, s, stepPlanner, stepGeneric)
			var err error
			if result, err = callTool(ctx, s, name, json.RawMessage("{}")); err != nil {
				return "", err
			}
			steered = append(steered, f.drainSteered(sessionID, turn)...)
			if result == "@hang" {
				<-ctx.Done()
				return "", nil
			}
		}
		return formatToolReply(result, steered), nil
	case "@nativetool":
		name, args, _ := strings.Cut(strings.TrimSpace(strings.TrimPrefix(input, "@nativetool")), " ")
		f.chunk(sessionID, "tool_call", "")
		f.addSteps(sessionID, s, stepPlanner, stepGeneric, stepPlanner, stepGeneric)
		result, err := callTool(ctx, s, name, json.RawMessage(args))
		if err != nil {
			return "", err
		}
		return formatToolReply(result, f.drainSteered(sessionID, turn)), nil
	case "@serial":
		names := fields[1:]
		initSteps := make([]string, 0, 1+len(names))
		initSteps = append(initSteps, stepPlanner)
		for range names {
			initSteps = append(initSteps, stepGeneric)
		}
		f.addSteps(sessionID, s, initSteps...)
		result := ""
		for _, name := range names {
			var err error
			if result, err = callTool(ctx, s, name, json.RawMessage("{}")); err != nil {
				return "", err
			}
		}
		return formatToolReply(result, f.drainSteered(sessionID, turn)), nil
	case "@parallel":
		var calls []map[string]any
		for _, name := range fields[1:] {
			calls = append(calls, map[string]any{"name": name, "arguments": map[string]any{}})
		}
		args, _ := json.Marshal(map[string]any{"calls": calls})
		f.addSteps(sessionID, s, stepPlanner, stepGeneric)
		result, err := callTool(ctx, s, "parallel", args)
		if err != nil {
			return "", err
		}
		return formatToolReply(result, f.drainSteered(sessionID, turn)), nil
	}
	f.chunk(sessionID, "agent_thought_chunk", "thinking")
	return "reply to: " + input, nil
}

type tokenTransport struct {
	header, token string
}

func (t tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	header := t.header
	if header == "" {
		header = "X-MCP-Token"
	}
	r.Header.Set(header, t.token)
	return http.DefaultTransport.RoundTrip(r)
}

func callTool(ctx context.Context, s *fakeSession, name string, args json.RawMessage) (string, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "fake-agy", Version: "1.5.3"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             s.url,
		HTTPClient:           &http.Client{Transport: tokenTransport{header: s.headerName, token: s.token}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return "", fmt.Errorf("connect bridge: %w", err)
	}
	defer session.Close()
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "", fmt.Errorf("call %s: %w", name, err)
	}
	var texts []string
	for _, content := range result.Content {
		switch item := content.(type) {
		case *mcp.TextContent:
			texts = append(texts, item.Text)
		case *mcp.ImageContent:
			texts = append(texts, fmt.Sprintf("[media:%s:%d]", item.MIMEType, len(item.Data)))
		}
	}
	return strings.Join(texts, "\n"), nil
}
