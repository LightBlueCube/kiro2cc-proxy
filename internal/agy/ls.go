package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"syscall"
	"time"
)

// agy's language server holds each session's trajectory ("cascade", whose
// id is the ACP sessionId) as a list of steps. Facts verified against agy
// 1.5.3 with a signed-in account:
//
//   - Each worker runs its own server, started with its session, and logs
//     "Language server listening on random port at <port> for HTTP" to
//     <gemini-dir>/antigravity-cli/log/acp-worker-<ts>-<workerPid>.log; the
//     front's acp-front-<ts>-<pid>.log has "started worker N (pid P)" and
//     "session <id> served by worker N".
//   - Calls are unauthenticated JSON POSTs to lsServicePath + method.
//   - GetCascadeTrajectorySteps{cascadeId, stepOffset} lists the steps from
//     stepOffset on. A finished turn ends with a PLANNER_RESPONSE step.
//   - Every step of one session/prompt has the same metadata.executionId.
//     Each model call is a PLANNER_RESPONSE step whose metadata.modelUsage
//     holds that call's tokens as decimal strings, zero ones left out:
//     inputTokens (uncached), cacheReadTokens, and outputTokens, which
//     include thinkingOutputTokens. A turn's PromptResponse.usage is the
//     sum over its calls. When agy calls a client tool, the step of the
//     call that asked for it already has its modelUsage.
//   - RevertToCascadeStep{cascadeId, stepIndex, conversationOnly} keeps steps
//     0..stepIndex. It fails for sessions the process has not loaded. A
//     prompt that follows it streams stale text until session/resume.

const (
	lsServicePath = "/exa.language_server_pb.LanguageServerService/"
	lsCallTimeout = 15 * time.Second
)

var (
	lsListenLine  = regexp.MustCompile(`(?m)Language server listening on random port at (\d+) for HTTP$`)
	startedWorker = regexp.MustCompile(`started worker (\d+) \(pid (\d+)\)`)
)

// StepCount returns the session's native step count. known must not exceed
// it; only the steps after known are fetched.
func (p *Proc) StepCount(ctx context.Context, sessionID string, known int) (int, error) {
	var result struct {
		Steps []json.RawMessage `json:"steps"`
	}
	err := p.lsCall(ctx, sessionID, "GetCascadeTrajectorySteps", map[string]any{"cascadeId": sessionID, "stepOffset": known}, &result)
	if err != nil {
		return 0, err
	}
	return known + len(result.Steps), nil
}

// TurnUsage sums the model calls of the session's running turn from step
// from on (a lower bound is fine: earlier turns' steps are skipped), and
// returns the sum, the session's step count before the first model call in
// that range (0 when there was none or native tools already ran in it), and
// the session's total step count.
func (p *Proc) TurnUsage(ctx context.Context, sessionID string, from int) (Usage, int, int, error) {
	var result struct {
		Steps []struct {
			Metadata struct {
				ExecutionID string `json:"executionId"`
				ModelUsage  *struct {
					InputTokens     int64 `json:"inputTokens,string"`
					CacheReadTokens int64 `json:"cacheReadTokens,string"`
					OutputTokens    int64 `json:"outputTokens,string"`
					ThinkingTokens  int64 `json:"thinkingOutputTokens,string"`
				} `json:"modelUsage"`
			} `json:"metadata"`
		} `json:"steps"`
	}
	err := p.lsCall(ctx, sessionID, "GetCascadeTrajectorySteps", map[string]any{"cascadeId": sessionID, "stepOffset": from}, &result)
	if err != nil {
		return Usage{}, 0, 0, err
	}
	steps := result.Steps
	if len(steps) == 0 {
		return Usage{}, 0, from, nil
	}

	// The newest step belongs to the running turn.
	turn := steps[len(steps)-1].Metadata.ExecutionID
	var sum Usage
	calls, firstIdx := 0, 0
	for i, step := range steps {
		u := step.Metadata.ModelUsage
		if u == nil || step.Metadata.ExecutionID != turn {
			continue
		}
		if calls == 0 {
			firstIdx = i
		}
		calls++
		sum.InputTokens += u.InputTokens
		sum.CachedReadTokens += u.CacheReadTokens
		sum.OutputTokens += u.OutputTokens
		sum.ThoughtTokens += u.ThinkingTokens
	}
	inputSteps := 0
	if calls == 1 {
		inputSteps = from + firstIdx
	}
	return sum, inputSteps, from + len(steps), nil
}

// Rewind keeps the session's first keep steps (keep ≥ 1) and resumes it, so
// the next prompt streams correctly. The session must be live in p.
func (p *Proc) Rewind(ctx context.Context, sessionID string, keep int, spec SessionSpec) error {
	if !p.canResume {
		return errors.New("rewind needs session/resume, which this agy does not offer")
	}
	params := map[string]any{"cascadeId": sessionID, "stepIndex": keep - 1, "conversationOnly": true}
	if err := p.lsCall(ctx, sessionID, "RevertToCascadeStep", params, &struct{}{}); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, sessionOpTimeout)
	defer cancel()
	return p.call(ctx, "session/resume", sessionParams(sessionID, spec), nil)
}

func (p *Proc) lsCall(ctx context.Context, sessionID, method string, params, out any) error {
	port, err := p.lsPort(sessionID)
	if err != nil {
		return fmt.Errorf("find language server of session %s: %w", sessionID, err)
	}
	return lsPost(ctx, port, method, params, out)
}

// lsPost calls method on the language server at port.
func lsPost(ctx context.Context, port, method string, params, out any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, lsCallTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:"+port+lsServicePath+method, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("language server %s: %w", method, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("language server %s: %w", method, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("language server %s: %s: %s", method, resp.Status, truncate(string(raw), 300))
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("language server %s: %w", method, err)
	}
	return nil
}

// ErrNoLanguageServer means no running language server is reachable for the
// process: none has started yet, or every candidate worker exited before
// accepting the connection.
var ErrNoLanguageServer = errors.New("no language server yet")

// accountCall calls an account-level method on any of the process's
// language servers, newest first; workers exit with their sessions, so
// earlier ones may be gone.
func (p *Proc) accountCall(ctx context.Context, method string, out any) error {
	ports, err := p.lsPorts()
	if err != nil {
		return err
	}
	if len(ports) == 0 {
		return ErrNoLanguageServer
	}
	var errs []error
	allRefused := true
	for _, port := range ports {
		err := lsPost(ctx, port, method, map[string]any{}, out)
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			allRefused = false
		}
		errs = append(errs, err)
	}
	joined := errors.Join(errs...)
	if allRefused {
		return fmt.Errorf("%w: %w", ErrNoLanguageServer, joined)
	}
	return joined
}

// HasLanguageServer reports whether one of the process's language servers
// runs. It starts with the first session and exits with the last worker,
// e.g. when idle sessions were closed.
func (p *Proc) HasLanguageServer() (bool, error) {
	ports, err := p.lsPorts()
	return len(ports) > 0, err
}

// lsPorts lists the ports of the process's running language servers,
// newest first.
func (p *Proc) lsPorts() ([]string, error) {
	pid := p.cmd.Process.Pid
	front, err := p.readLog("acp-front", pid)
	if err != nil {
		return nil, err
	}
	var ports []string
	workers := liveWorkers(front, pid)
	for i := len(workers) - 1; i >= 0; i-- {
		if port, err := p.listenPort("acp-worker", workers[i].PID); err == nil {
			ports = append(ports, port)
		}
	}
	return ports, nil
}

// lsPort finds the HTTP port of the language server holding the session.
// It reads the logs on every call: a worker may have been replaced.
func (p *Proc) lsPort(sessionID string) (string, error) {
	workerPid, err := p.workerPID(sessionID)
	if err != nil {
		return "", err
	}
	return p.listenPort("acp-worker", workerPid)
}

// workerPID finds the pid of the worker process serving sessionID from the front log.
func (p *Proc) workerPID(sessionID string) (int, error) {
	if p.cmd.Process == nil {
		return 0, errors.New("process not started")
	}
	pid := p.cmd.Process.Pid
	front, err := p.readLog("acp-front", pid)
	if err != nil {
		return 0, err
	}
	servedBy := regexp.MustCompile(`session ` + regexp.QuoteMeta(sessionID) + ` served by worker (\d+)`)
	served := servedBy.FindAllStringSubmatch(front, -1)
	if served == nil {
		return 0, errors.New("no worker serves it")
	}
	worker := served[len(served)-1][1]
	workerPid := 0
	for _, m := range startedWorker.FindAllStringSubmatch(front, -1) {
		if m[1] == worker {
			workerPid, _ = strconv.Atoi(m[2])
		}
	}
	if workerPid == 0 {
		return 0, fmt.Errorf("worker %s has no logged pid", worker)
	}
	return workerPid, nil
}

func (p *Proc) listenPort(kind string, pid int) (string, error) {
	text, err := p.readLog(kind, pid)
	if err != nil {
		return "", err
	}
	m := lsListenLine.FindStringSubmatch(text)
	if m == nil {
		return "", fmt.Errorf("%s log of pid %d names no port", kind, pid)
	}
	return m[1], nil
}

// readLog reads the newest <kind>-<ts>-<pid>.log; pids may repeat over time.
func (p *Proc) readLog(kind string, pid int) (string, error) {
	path, err := p.newestLogPath(kind, pid)
	if err != nil {
		return "", err
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		p.dropCachedLogPath(kind, pid, path)
		path, err = p.newestLogPath(kind, pid)
		if err != nil {
			return "", err
		}
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return "", err
	}
	text := string(raw)
	if kind == "acp-front" {
		p.noteStartedWorkers(text)
	}
	return text, nil
}

func (p *Proc) newestLogPath(kind string, pid int) (string, error) {
	if cached := p.cachedLogPath(kind, pid); cached != "" {
		if _, err := os.Stat(cached); err == nil {
			return cached, nil
		}
		p.dropCachedLogPath(kind, pid, cached)
	}
	pattern := filepath.Join(p.cfg.GeminiDir, "antigravity-cli", "log", fmt.Sprintf("%s-*-%d.log", kind, pid))
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return "", err
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("no %s log for pid %d", kind, pid)
	}
	newest := matches[len(matches)-1]
	p.storeCachedLogPath(kind, pid, newest)
	return newest, nil
}

func (p *Proc) cachedLogPath(kind string, pid int) string {
	p.logMu.Lock()
	defer p.logMu.Unlock()
	switch kind {
	case "acp-front":
		if p.cmd != nil && p.cmd.Process != nil && pid == p.cmd.Process.Pid {
			return p.frontLogPath
		}
	case "acp-worker":
		return p.workerLogs[pid]
	}
	return ""
}

func (p *Proc) storeCachedLogPath(kind string, pid int, path string) {
	p.logMu.Lock()
	defer p.logMu.Unlock()
	switch kind {
	case "acp-front":
		if p.cmd != nil && p.cmd.Process != nil && pid == p.cmd.Process.Pid {
			p.frontLogPath = path
		}
	case "acp-worker":
		if p.workerLogs == nil {
			p.workerLogs = map[int]string{}
		}
		p.workerLogs[pid] = path
	}
}

func (p *Proc) dropCachedLogPath(kind string, pid int, path string) {
	p.logMu.Lock()
	defer p.logMu.Unlock()
	switch kind {
	case "acp-front":
		if p.frontLogPath == path {
			p.frontLogPath = ""
		}
	case "acp-worker":
		if p.workerLogs[pid] == path {
			delete(p.workerLogs, pid)
		}
	}
}

// noteStartedWorkers invalidates cached worker log paths for any newly spawned
// worker PIDs in case the OS recycled a previous worker's PID.
func (p *Proc) noteStartedWorkers(front string) {
	matches := startedWorker.FindAllStringSubmatch(front, -1)
	p.logMu.Lock()
	defer p.logMu.Unlock()
	if len(matches) <= p.knownWorkers {
		return
	}
	for _, m := range matches[p.knownWorkers:] {
		if pid, err := strconv.Atoi(m[2]); err == nil {
			delete(p.workerLogs, pid)
		}
	}
	p.knownWorkers = len(matches)
}
