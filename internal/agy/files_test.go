package agy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func touch(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestConversationFiles(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-48 * time.Hour)
	recent := time.Now().Add(-time.Minute)
	conv := filepath.Join(dir, conversationsDir)
	touch(t, filepath.Join(conv, "a.db"), old)
	touch(t, filepath.Join(conv, "a.db-wal"), recent)
	touch(t, filepath.Join(conv, "b.db"), old)
	touch(t, filepath.Join(conv, "notes.txt"), old)
	touch(t, filepath.Join(dir, brainDir, "a", ".system_generated", "logs", "transcript.jsonl"), old)
	touch(t, filepath.Join(dir, annotationsDir, "a.pbtxt"), old)
	touch(t, filepath.Join(dir, brainDir, "b", "scratch", "x"), old)

	stored, err := Conversations(dir)
	if err != nil {
		t.Fatal(err)
	}
	// a's newest file is its WAL.
	if len(stored) != 2 || stored["a"].Sub(recent).Abs() > time.Second || stored["b"].Sub(old).Abs() > time.Second {
		t.Fatalf("stored = %v", stored)
	}

	if err := DeleteConversation(dir, "a"); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"a.db", "a.db-wal"} {
		if exists(filepath.Join(conv, gone)) {
			t.Errorf("%s left", gone)
		}
	}
	if exists(filepath.Join(dir, brainDir, "a")) || exists(filepath.Join(dir, annotationsDir, "a.pbtxt")) {
		t.Error("brain or annotations of a left")
	}
	if !exists(filepath.Join(conv, "b.db")) || !exists(filepath.Join(dir, brainDir, "b", "scratch", "x")) || !exists(filepath.Join(conv, "notes.txt")) {
		t.Error("b was touched")
	}
	if stored, _ := Conversations(t.TempDir()); stored != nil {
		t.Errorf("no conversations dir: %v", stored)
	}
}

func TestPruneLogs(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-10 * 24 * time.Hour)
	logs := filepath.Join(dir, logDir)
	running := fmt.Sprintf("acp-front-20260101_000000-%d.log", os.Getpid())
	touch(t, filepath.Join(logs, running), old)
	touch(t, filepath.Join(logs, "acp-worker-20260101_000000-999999999.log"), old)
	touch(t, filepath.Join(logs, "acp-worker-20260101_000001-999999998.log"), time.Now())
	touch(t, filepath.Join(dir, crashDir, "crash_1_x.log"), old)

	removed, err := PruneLogs(dir, time.Now().Add(-7*24*time.Hour))
	if err != nil || removed != 2 {
		t.Fatalf("removed %d, %v", removed, err)
	}
	if !exists(filepath.Join(logs, running)) || !exists(filepath.Join(logs, "acp-worker-20260101_000001-999999998.log")) {
		t.Error("a running process's log or a recent log went")
	}
	if exists(filepath.Join(logs, "acp-worker-20260101_000000-999999999.log")) || exists(filepath.Join(dir, crashDir, "crash_1_x.log")) {
		t.Error("old logs stayed")
	}
}

func TestLiveWorkersUnassignedSessions(t *testing.T) {
	pid := os.Getpid()
	_, group, err := readResources(pid)
	if err != nil {
		t.Fatal(err)
	}
	front := fmt.Sprintf("I1114 10:04:17.812704 11 front.go:1064] front: started worker 1 (pid %d)\n", pid)
	workers := liveWorkers(front, group)
	if len(workers) != 1 || workers[0].Sessions == nil || len(workers[0].Sessions) != 0 {
		t.Fatalf("workers = %#v, want non-nil empty Sessions slice", workers)
	}
}

func TestParseProcStatStates(t *testing.T) {
	live := []byte("1234 (agy (worker)) S 100 100 100 0 -1 0 0 0 0 0 150 50 0 0 20 0 1 0 100\n")
	cpu, group, err := parseProcStat(live)
	if err != nil {
		t.Fatalf("live stat rejected: %v", err)
	}
	if group != 100 || cpu != 2.0 {
		t.Fatalf("live stat = (cpu=%v, group=%d), want (2.0, 100)", cpu, group)
	}

	for _, state := range []string{"Z", "X"} {
		dead := []byte(fmt.Sprintf("1234 (agy) %s 100 100 100 0 -1 0 0 0 0 0 10 5 0 0 20 0 1 0 100\n", state))
		if _, _, err := parseProcStat(dead); err == nil {
			t.Fatalf("state %s accepted, want error", state)
		}
	}
}

func TestAccountCallErrNoLanguageServer(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	startSleep := func(pgid int) *exec.Cmd {
		cmd := exec.Command(exe)
		cmd.Env = append(os.Environ(), envWorkerSleepStub+"=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		return cmd
	}
	closedPort := func() string {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		_, port, _ := net.SplitHostPort(ln.Addr().String())
		_ = ln.Close()
		return port
	}

	front := startSleep(0)
	worker2 := startSleep(front.Process.Pid)

	geminiDir := t.TempDir()
	logs := filepath.Join(geminiDir, logDir)
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	frontLog := filepath.Join(logs, fmt.Sprintf("acp-front-20260101_000000-%d.log", front.Process.Pid))
	worker1Log := filepath.Join(logs, fmt.Sprintf("acp-worker-20260101_000000-%d.log", front.Process.Pid))
	worker2Log := filepath.Join(logs, fmt.Sprintf("acp-worker-20260101_000001-%d.log", worker2.Process.Pid))
	p := &Proc{cfg: ProcConfig{GeminiDir: geminiDir}, cmd: front}

	// No workers started -> ErrNoLanguageServer.
	if err := os.WriteFile(frontLog, []byte("I0101 00:00:00.000000 1 front.go:1] front: ready\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := p.accountCall(context.Background(), "GetUserStatus", &out); !errors.Is(err, ErrNoLanguageServer) {
		t.Fatalf("empty workers err = %v, want ErrNoLanguageServer", err)
	}

	// Single worker with closed port -> ErrNoLanguageServer wrapping ECONNREFUSED.
	deadPort := closedPort()
	frontText := fmt.Sprintf("I0101 00:00:00.000000 1 front.go:1] front: started worker 1 (pid %d)\n", front.Process.Pid)
	if err := os.WriteFile(frontLog, []byte(frontText), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(worker1Log, []byte("Language server listening on random port at "+deadPort+" for HTTP\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = p.accountCall(context.Background(), "GetUserStatus", &out)
	if !errors.Is(err, ErrNoLanguageServer) || !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("all refused err = %v, want ErrNoLanguageServer + ECONNREFUSED", err)
	}

	// Newest worker refused, older worker returns HTTP 500 -> real error, NOT ErrNoLanguageServer.
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer failSrv.Close()
	_, failPort, _ := net.SplitHostPort(failSrv.Listener.Addr().String())
	frontBoth := fmt.Sprintf(
		"I0101 00:00:00.000000 1 front.go:1] front: started worker 1 (pid %d)\n"+
			"I0101 00:00:00.000001 1 front.go:1] front: started worker 2 (pid %d)\n",
		front.Process.Pid, worker2.Process.Pid,
	)
	if err := os.WriteFile(frontLog, []byte(frontBoth), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(worker1Log, []byte("Language server listening on random port at "+failPort+" for HTTP\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(worker2Log, []byte("Language server listening on random port at "+deadPort+" for HTTP\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = p.accountCall(context.Background(), "GetUserStatus", &out)
	if err == nil || errors.Is(err, ErrNoLanguageServer) {
		t.Fatalf("mixed refused + 500 err = %v, want non-nil real error (not ErrNoLanguageServer)", err)
	}

	// Newest worker refused, older worker answers 200 OK -> succeeds via fallback port.
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer okSrv.Close()
	_, okPort, _ := net.SplitHostPort(okSrv.Listener.Addr().String())
	if err := os.WriteFile(worker1Log, []byte("Language server listening on random port at "+okPort+" for HTTP\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.accountCall(context.Background(), "GetUserStatus", &out); err != nil {
		t.Fatalf("fallback to older live port failed: %v", err)
	}
}

func TestEnsureDefaultProject(t *testing.T) {
	geminiDir := t.TempDir()
	path := filepath.Join(geminiDir, defaultProjectFile)

	if err := ensureDefaultProject(geminiDir); err != nil {
		t.Fatalf("ensureDefaultProject: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat default project: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("default project mode = %o, want 600", perm)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read default project: %v", err)
	}
	var got struct {
		ID               string         `json:"id"`
		Name             string         `json:"name"`
		ProjectResources map[string]any `json:"projectResources"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal default project: %v", err)
	}
	if got.ID != "default-cli-project" || got.Name != "CLI Project" || got.ProjectResources == nil {
		t.Fatalf("unexpected default project content: %+v (%q)", got, string(raw))
	}

	// Existing file must not be overwritten or touched.
	custom := []byte(`{"id":"default-cli-project","name":"Custom"}`)
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.WriteFile(path, custom, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	if err := ensureDefaultProject(geminiDir); err != nil {
		t.Fatalf("second ensureDefaultProject: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(custom) {
		t.Fatalf("existing file overwritten: got %q, want %q", after, custom)
	}
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !afterInfo.ModTime().Equal(past) {
		t.Fatalf("existing file mtime changed: got %v, want %v", afterInfo.ModTime(), past)
	}

	// StartProc seeds the default project file before spawning agy.
	proc, _ := startFakeProc(t)
	procProj := filepath.Join(proc.cfg.GeminiDir, defaultProjectFile)
	if _, err := os.Stat(procProj); err != nil {
		t.Fatalf("StartProc did not seed %s: %v", procProj, err)
	}
}
