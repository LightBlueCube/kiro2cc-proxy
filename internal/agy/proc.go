package agy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Protocol facts verified live against agy acp 1.5.x:
//
//   - clientInfo.name "zed" makes agy include Claude and GPT in its catalog;
//   - session/set_config_option takes configId "model" with the full slug
//     (effort tier baked in) and "mode";
//   - session/cancel is a notification; the prompt then ends "cancelled" and
//     the session stays usable;
//   - session/resume restores a session without replay and fails for unknown
//     ids; session/load replays history as notifications before answering and
//     silently returns an empty session for unknown ids;
//   - mcpServers entries are {name, type:"http", url, headers:[{name,value}]};
//   - agy exits when its stdin closes.

const (
	initTimeout = 30 * time.Second
	// sessionStartTimeout gives session/new and session/resume|load enough
	// headroom above lower-layer proxy dial, TLS, and HTTP/2 write timeouts
	// when starting a worker over a jittery proxy node.
	sessionStartTimeout = 40 * time.Second
	sessionOpTimeout    = 20 * time.Second
	killGrace           = 750 * time.Millisecond
	stderrTailBytes     = 8 << 10

	// agy compares os.Getenv("AGY_CLI_DISABLE_AUTO_UPDATE") == "true" literally;
	// the binary is pinned and must not replace itself.
	disableAutoUpdateEnv = "AGY_CLI_DISABLE_AUTO_UPDATE=true"
)

// ProcConfig describes one agy acp process.
type ProcConfig struct {
	Bin string
	// Home is the account's HOME; agy keeps credentials below it.
	Home string
	// GeminiDir is agy's data root (--gemini-dir).
	GeminiDir string
	// Workdir is the process working directory.
	Workdir string
	// Agent selects the custom agent profile (--agent).
	Agent string
	// CloudCodeEndpoint, when set, points agy at a loopback Cloud Code proxy.
	CloudCodeEndpoint string
	// Env is appended to the minimal environment (HOME, PATH, LANG).
	Env []string
	Log *slog.Logger
}

// MCPServer is an ACP mcpServers entry.
type MCPServer struct {
	Name    string       `json:"name"`
	Type    string       `json:"type"`
	URL     string       `json:"url"`
	Headers []HTTPHeader `json:"headers"`
}

type HTTPHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// SessionSpec carries what every session/new, resume, and load needs.
type SessionSpec struct {
	Cwd          string
	MCPServers   []MCPServer
	SystemAppend string
}

// ModelInfo is one entry of the ACP model catalog.
type ModelInfo struct {
	ModelID string `json:"modelId"`
	Name    string `json:"name,omitempty"`
}

// Usage is the turn-cumulative PromptResponse.usage. OutputTokens include
// ThoughtTokens (see ls.go).
type Usage struct {
	InputTokens       int64 `json:"inputTokens"`
	OutputTokens      int64 `json:"outputTokens"`
	ThoughtTokens     int64 `json:"thoughtTokens"`
	CachedReadTokens  int64 `json:"cachedReadTokens"`
	CachedWriteTokens int64 `json:"cachedWriteTokens"`
	TotalTokens       int64 `json:"totalTokens"`
}

// ContentBlock is an ACP prompt block.
type ContentBlock struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	Data     string    `json:"data,omitempty"`
	MimeType string    `json:"mimeType,omitempty"`
	Resource *Resource `json:"resource,omitempty"`
}

type Resource struct {
	URI      string `json:"uri"`
	MimeType string `json:"mimeType"`
	Text     string `json:"text"`
}

func TextBlock(text string) ContentBlock { return ContentBlock{Type: "text", Text: text} }

// MediaBlock encodes inline base64 media. ACP's "image" block is the wire
// carrier for all inline media once agy's isImageMimeType check is patched.
func MediaBlock(data, mimeType string) ContentBlock {
	return ContentBlock{Type: "image", Data: data, MimeType: mimeType}
}

// Proc is one running `agy acp --process-per-session` front process; each
// session runs in its own worker process.
//
// Sessions must not share a process: agy serves every session's bridge MCP
// tools from the first such server registered in the process
// (its tool list and its calls, verified on 1.5.3), so a second session
// would call the first session's tools.
type Proc struct {
	cfg   ProcConfig
	log   *slog.Logger
	cmd   *exec.Cmd
	stdin io.WriteCloser
	rpc   *rpcConn

	canResume bool
	version   string
	started   time.Time

	done    chan struct{}
	exitErr error
	stderr  tailBuffer

	mu         sync.Mutex
	listeners  map[string]func(json.RawMessage)
	suppressed map[string]bool
	live       map[string]bool
	// reopening counts the session/resume and session/load requests in
	// flight per session id, abandoned ones included until agy resolves
	// them.
	reopening map[string]int
	// lastActive is when the process was last handed to a caller, or last
	// opened or closed a session; RetireIfIdle measures idleness from it.
	lastActive time.Time

	logMu        sync.Mutex
	frontLogPath string
	workerLogs   map[int]string
	knownWorkers int
}

// StartProc spawns agy and completes the initialize handshake.
func StartProc(ctx context.Context, cfg ProcConfig) (*Proc, error) {
	log := cfg.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if cfg.GeminiDir != "" {
		if err := ensureDefaultProject(cfg.GeminiDir); err != nil {
			return nil, fmt.Errorf("ensure default project: %w", err)
		}
	}
	args := []string{"acp", "--gemini-dir", cfg.GeminiDir, "--disable-telemetry", "--sandbox", "--process-per-session"}
	if cfg.Agent != "" {
		args = append(args, "--agent", cfg.Agent)
	}
	if cfg.CloudCodeEndpoint != "" {
		args = append(args, "--cloud_code_endpoint", cfg.CloudCodeEndpoint)
	}

	cmd := exec.Command(cfg.Bin, args...)
	cmd.Dir = cfg.Workdir
	cmd.Env = append([]string{
		"HOME=" + cfg.Home,
		"PATH=" + os.Getenv("PATH"),
		"LANG=C.UTF-8",
		disableAutoUpdateEnv,
	}, cfg.Env...)
	// Own process group: teardown also kills agy's helpers and workers.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("agy stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("agy stdout: %w", err)
	}
	p := &Proc{
		cfg:        cfg,
		log:        log.With("agent", cfg.Agent),
		cmd:        cmd,
		stdin:      stdin,
		done:       make(chan struct{}),
		listeners:  map[string]func(json.RawMessage){},
		suppressed: map[string]bool{},
		live:       map[string]bool{},
		reopening:  map[string]int{},
	}
	p.stderr.limit = stderrTailBytes
	cmd.Stderr = &p.stderr
	p.rpc = newRPCConn(stdin, rpcHandlers{
		onRequest: p.onServerRequest,
		onNotify:  p.onNotification,
		onBadLine: func(line []byte) { p.log.Debug("agy stdout noise", "line", truncate(string(line), 200)) },
	})

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("run %s: %w", cfg.Bin, err)
	}
	p.started = time.Now()
	p.lastActive = p.started
	go p.wait(stdout)

	if err := p.initialize(ctx); err != nil {
		p.Kill()
		<-p.done
		return nil, err
	}
	return p, nil
}

func (p *Proc) wait(stdout io.Reader) {
	readErr := p.rpc.readLoop(stdout)
	waitErr := p.cmd.Wait()
	reason := describeExit(waitErr, readErr)
	if tail := lastLine(p.stderr.String()); tail != "" {
		reason = fmt.Sprintf("%s: %s", reason, tail)
	}
	p.exitErr = errors.New(reason)
	p.rpc.close(p.exitErr)
	p.log.Info("agy exited", "reason", reason)
	close(p.done)
}

func describeExit(waitErr, readErr error) string {
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		return "agy " + exitErr.ProcessState.String()
	}
	if waitErr != nil {
		return "agy: " + waitErr.Error()
	}
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return "agy stdout: " + readErr.Error()
	}
	return "agy exited"
}

func (p *Proc) initialize(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, initTimeout)
	defer cancel()
	var result struct {
		AgentInfo struct {
			Version string `json:"version"`
		} `json:"agentInfo"`
		AgentCapabilities struct {
			SessionCapabilities struct {
				Resume json.RawMessage `json:"resume"`
			} `json:"sessionCapabilities"`
		} `json:"agentCapabilities"`
	}
	err := p.call(ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs":       map[string]bool{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
		// Without a Zed-family clientInfo agy filters its catalog to Gemini.
		"clientInfo": map[string]string{"name": "zed", "title": "Zed", "version": "0.1.0"},
	}, &result)
	if err != nil {
		return fmt.Errorf("agy initialize: %w", err)
	}
	resume := result.AgentCapabilities.SessionCapabilities.Resume
	p.canResume = len(resume) > 0 && string(resume) != "null"
	p.version = result.AgentInfo.Version
	p.log.Info("agy initialized", "version", p.version, "resume", p.canResume)
	return nil
}

// Done is closed when the process has exited.
func (p *Proc) Done() <-chan struct{} { return p.done }

// Err is the exit reason once Done is closed.
func (p *Proc) Err() error {
	select {
	case <-p.done:
		return p.exitErr
	default:
		return nil
	}
}

func (p *Proc) Alive() bool { return p.Err() == nil }

// PID is the front process id.
func (p *Proc) PID() int { return p.cmd.Process.Pid }

// Agent is the profile this process runs.
func (p *Proc) Agent() string { return p.cfg.Agent }

// Kill terminates the process group: SIGTERM, then SIGKILL after a grace.
func (p *Proc) Kill() {
	if p.cmd.Process == nil {
		return
	}
	pgid := -p.cmd.Process.Pid
	_ = syscall.Kill(pgid, syscall.SIGTERM)
	go func() {
		select {
		case <-p.done:
		case <-time.After(killGrace):
			_ = syscall.Kill(pgid, syscall.SIGKILL)
		}
	}()
}

// killWorker terminates only the per-session worker serving sessionID, leaving
// the front process and other sessions' workers alive. It returns false when
// no separate worker in the front's process group can be verified.
func (p *Proc) killWorker(sessionID string) bool {
	if p.cmd.Process == nil {
		return false
	}
	frontPID := p.cmd.Process.Pid
	workerPID, err := p.workerPID(sessionID)
	if err != nil || workerPID <= 0 || workerPID == frontPID {
		return false
	}
	if _, group, err := readResources(workerPID); err != nil || group != frontPID {
		return false
	}
	p.mu.Lock()
	delete(p.live, sessionID)
	p.lastActive = time.Now()
	p.mu.Unlock()
	_ = syscall.Kill(workerPID, syscall.SIGTERM)
	go func() {
		timer := time.NewTimer(killGrace)
		defer timer.Stop()
		select {
		case <-p.done:
			return
		case <-timer.C:
		}
		if _, group, err := readResources(workerPID); err == nil && group == frontPID {
			_ = syscall.Kill(workerPID, syscall.SIGKILL)
		}
	}()
	return true
}

// NewSession creates a session and returns its id and the model catalog.
func (p *Proc) NewSession(ctx context.Context, spec SessionSpec) (string, []ModelInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, sessionStartTimeout)
	defer cancel()
	var result struct {
		SessionID string `json:"sessionId"`
		Models    struct {
			AvailableModels []ModelInfo `json:"availableModels"`
		} `json:"models"`
	}
	if _, err := p.callLate(ctx, "session/new", sessionParams("", spec), &result, p.closeAbandonedNew); err != nil {
		return "", nil, err
	}
	if result.SessionID == "" {
		return "", nil, errors.New("session/new returned no sessionId")
	}
	p.markLive(result.SessionID)
	return result.SessionID, result.Models.AvailableModels, nil
}

// HasSession reports whether this process holds the session in memory.
func (p *Proc) HasSession(sessionID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.live[sessionID]
}

// ReopenSession restores a persisted session: session/resume when agy
// advertises it, else session/load with its history replay dropped. Callers
// must check that the session's conversation store exists, because load of
// an unknown id yields an empty session.
func (p *Proc) ReopenSession(ctx context.Context, sessionID string, spec SessionSpec) error {
	ctx, cancel := context.WithTimeout(ctx, sessionStartTimeout)
	defer cancel()
	params := sessionParams(sessionID, spec)
	if p.canResume {
		return p.reopen(ctx, "session/resume", sessionID, params)
	}
	p.setSuppressed(sessionID, true)
	defer p.setSuppressed(sessionID, false)
	return p.reopen(ctx, "session/load", sessionID, params)
}

// reopen sends a session/resume or session/load and marks the session live
// when agy answers.
//
// If ctx ends first, agy may still open the session, and nobody is left to
// use or close it; closeAbandonedReopen then closes it.
func (p *Proc) reopen(ctx context.Context, method, sessionID string, params any) error {
	p.mu.Lock()
	p.reopening[sessionID]++
	p.mu.Unlock()
	abandoned, err := p.callLate(ctx, method, params, nil, func(_ json.RawMessage, answered bool) {
		p.closeAbandonedReopen(sessionID, answered)
	})
	if abandoned {
		return err // closeAbandonedReopen ends the count
	}
	if err == nil {
		p.markLive(sessionID)
	}
	p.endReopen(sessionID)
	return err
}

func (p *Proc) endReopen(sessionID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reopening[sessionID]--; p.reopening[sessionID] == 0 {
		delete(p.reopening, sessionID)
	}
}

// closeAbandonedReopen is the end of an abandoned session/resume or
// session/load. A session another reopen has opened, or still is opening,
// is that request's now: closing it would pull it from under that caller.
func (p *Proc) closeAbandonedReopen(sessionID string, answered bool) {
	p.endReopen(sessionID)
	p.mu.Lock()
	taken := p.live[sessionID] || p.reopening[sessionID] > 0
	p.mu.Unlock()
	if answered && !taken {
		p.closeAbandoned(sessionID)
	}
}

// closeAbandonedNew is the end of an abandoned session/new: the session id
// is in the answer alone, so nobody else knows it.
func (p *Proc) closeAbandonedNew(result json.RawMessage, answered bool) {
	if !answered {
		return
	}
	var created struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(result, &created); err != nil || created.SessionID == "" {
		p.log.Warn("abandoned session/new answered without a session id", "err", err)
		return
	}
	p.closeAbandoned(created.SessionID)
}

func (p *Proc) closeAbandoned(sessionID string) {
	p.log.Info("closing a session its requester gave up on", "session", sessionID)
	if err := p.CloseSession(context.Background(), sessionID); err != nil {
		p.log.Warn("closing an abandoned session failed", "session", sessionID, "err", err)
	}
}

func sessionParams(sessionID string, spec SessionSpec) map[string]any {
	servers := spec.MCPServers
	if servers == nil {
		servers = []MCPServer{}
	}
	params := map[string]any{"cwd": spec.Cwd, "mcpServers": servers}
	if sessionID != "" {
		params["sessionId"] = sessionID
	}
	antigravity := map[string]any{"eagerMcpServers": []string{BridgeServer}}
	if spec.SystemAppend != "" {
		antigravity["systemPrompt"] = map[string]string{"append": spec.SystemAppend}
	}
	params["_meta"] = map[string]any{"antigravity": antigravity}
	return params
}

// SetConfigOption sets a session option ("model", "mode").
func (p *Proc) SetConfigOption(ctx context.Context, sessionID, configID, value string) error {
	ctx, cancel := context.WithTimeout(ctx, sessionOpTimeout)
	defer cancel()
	return p.call(ctx, "session/set_config_option", map[string]string{
		"sessionId": sessionID, "configId": configID, "value": value,
	}, nil)
}

type promptResult struct {
	StopReason string `json:"stopReason"`
	Usage      *Usage `json:"usage"`
}

// sendPrompt writes session/prompt synchronously and returns a wait function
// that blocks until agy answers. Separating write from wait lets Turn ensure
// session/cancel is never written ahead of session/prompt. There is no request
// timeout: the turn's inactivity guard governs it.
func (p *Proc) sendPrompt(ctx context.Context, sessionID string, blocks []ContentBlock) (func() (promptResult, error), error) {
	cursor := p.snapshotAuthLog(sessionID)
	pending, err := p.rpc.send(ctx, "session/prompt", map[string]any{"sessionId": sessionID, "prompt": blocks})
	if err != nil {
		return nil, p.authError("session/prompt", sessionID, cursor, err)
	}
	return func() (promptResult, error) {
		var result promptResult
		_, err := pending.wait(ctx, &result, nil)
		if err != nil {
			return result, p.authError("session/prompt", sessionID, cursor, err)
		}
		if result.StopReason == "" {
			return result, errors.New("session/prompt returned no stopReason")
		}
		return result, nil
	}, nil
}

// cancel asks agy to end the session's running prompt.
func (p *Proc) cancel(sessionID string) {
	if err := p.rpc.Notify("session/cancel", map[string]string{"sessionId": sessionID}); err != nil {
		p.log.Warn("session/cancel failed", "session", sessionID, "err", err)
	}
}

func (p *Proc) call(ctx context.Context, method string, params, out any) error {
	sessionID := sessionIDFromParams(params)
	cursor := p.snapshotAuthLog(sessionID)
	return p.authError(method, sessionID, cursor, p.rpc.Call(ctx, method, params, out))
}

// callLate is call through rpcConn.CallLate.
func (p *Proc) callLate(ctx context.Context, method string, params, out any, late func(json.RawMessage, bool)) (abandoned bool, err error) {
	sessionID := sessionIDFromParams(params)
	cursor := p.snapshotAuthLog(sessionID)
	abandoned, err = p.rpc.CallLate(ctx, method, params, out, late)
	return abandoned, p.authError(method, sessionID, cursor, err)
}

// subscribe routes the session's live updates to fn until the returned
// function is called.
func (p *Proc) subscribe(sessionID string, fn func(json.RawMessage)) func() {
	p.mu.Lock()
	p.listeners[sessionID] = fn
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		delete(p.listeners, sessionID)
		p.mu.Unlock()
	}
}

func (p *Proc) markLive(sessionID string) {
	p.mu.Lock()
	p.live[sessionID] = true
	p.lastActive = time.Now()
	p.mu.Unlock()
}

// Touch records that a caller is about to use the process, so RetireIfIdle
// leaves it be for another idle period.
func (p *Proc) Touch() {
	p.mu.Lock()
	p.lastActive = time.Now()
	p.mu.Unlock()
}

// RetireIfIdle kills the process when it holds no session and has had no
// caller, session opening or session closing for idle. It reports whether
// it killed the process.
func (p *Proc) RetireIfIdle(idle time.Duration) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.Alive() || len(p.live) > 0 || time.Since(p.lastActive) <= idle {
		return false
	}
	p.Kill()
	return true
}

func (p *Proc) setSuppressed(sessionID string, on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if on {
		p.suppressed[sessionID] = true
		return
	}
	delete(p.suppressed, sessionID)
}

func (p *Proc) onNotification(method string, params json.RawMessage) {
	if method != "session/update" {
		return
	}
	var frame struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &frame) != nil {
		return
	}
	p.mu.Lock()
	fn := p.listeners[frame.SessionID]
	suppressed := p.suppressed[frame.SessionID]
	p.mu.Unlock()
	if fn == nil || suppressed {
		return // load replay, or no turn running on this session
	}
	fn(frame.Update)
}

type permissionOption struct {
	OptionID string `json:"optionId"`
	Kind     string `json:"kind"`
}

// onServerRequest answers agy's requests. Permission requests are denied:
// under the profile agy has no native tool worth approving, and approving
// would let a model act on this server.
func (p *Proc) onServerRequest(method string, params json.RawMessage) (any, error) {
	if method != "session/request_permission" {
		return nil, fmt.Errorf("client capability not enabled: %s", method)
	}
	var req struct {
		Options []permissionOption `json:"options"`
	}
	_ = json.Unmarshal(params, &req)
	for _, option := range req.Options {
		if strings.HasPrefix(option.Kind, "reject") {
			p.log.Warn("denied agy permission request", "option", option.OptionID)
			return map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": option.OptionID}}, nil
		}
	}
	return map[string]any{"outcome": map[string]string{"outcome": "cancelled"}}, nil
}

// tailBuffer keeps the last limit bytes written.
type tailBuffer struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

func (t *tailBuffer) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, b...)
	if len(t.buf) > t.limit {
		t.buf = t.buf[len(t.buf)-t.limit:]
	}
	return len(b), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return truncate(strings.TrimSpace(lines[len(lines)-1]), 300)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
