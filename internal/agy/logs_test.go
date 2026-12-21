package agy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func writeLog(t *testing.T, path, text string, at time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// Lines as agy 1.5.3 writes them; the 403 body is shortened.
const workerLog = `I1113 08:51:32.100000      46 server.go:313] Creating CLI server backend
W1113 08:51:32.200000     114 cache.go:157] Cache(loadCodeAssistResponse): Singleflight refresh failed: PERMISSION_DENIED (code 403): Verify your account to continue.
I1113 08:51:32.578620     103 http_helpers.go:820] Failed to make code assist backend request (http://127.0.0.1:41319/main/v1internal:loadCodeAssist): {"error": {"code": 403,
  "details": [{"metadata": {"validation_url": "https://accounts.google.com/signin/continue?plt=X"}}]}}
E1113 08:51:33.000000     103 errorreport.go:273] PERMISSION_DENIED (code 403): Verify your account to continue.
`

func TestReadLogsSelectsEntries(t *testing.T) {
	dir := t.TempDir()
	older := time.Now().Add(-time.Hour)
	writeLog(t, filepath.Join(dir, logDir, "acp-front-20261113_085132-999999998.log"), "I1113 08:51:31.000000       1 options.go:467] Starting ACP front\n", older)
	writeLog(t, filepath.Join(dir, logDir, "acp-worker-20261113_085132-999999999.log"), "panic: boom\ngoroutine 1\n"+workerLog, time.Now())
	writeLog(t, filepath.Join(dir, crashDir, "crash_6123_77c67d78-d233-4ccb-aeb2-c98795a40958.log"), "", older.Add(-time.Hour))

	files, err := LogFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, f := range files {
		kinds = append(kinds, f.Kind)
	}
	if !slices.Equal(kinds, []string{"worker", "front", "crash"}) || files[0].PID != 999999999 || files[0].Running || files[2].PID != 6123 {
		t.Fatalf("files = %+v", files)
	}

	all, err := ReadLogs(dir, LogQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if all.Matched != 6 || all.Entries[0].File != files[1].Name || all.Entries[1].Text != "panic: boom\ngoroutine 1" || all.Entries[1].Level != "" {
		t.Fatalf("all = %+v", all)
	}

	link, err := ReadLogs(dir, LogQuery{Contains: "VALIDATION_URL", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if link.Matched != 1 || !strings.HasSuffix(link.Entries[0].Text, `"https://accounts.google.com/signin/continue?plt=X"}}]}}`) {
		t.Fatalf("a multi-line entry is searched whole: %+v", link)
	}

	warnings, err := ReadLogs(dir, LogQuery{File: files[0].Name, MinLevel: "W", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if warnings.Matched != 2 || len(warnings.Entries) != 1 || warnings.Entries[0].Level != "E" {
		t.Fatalf("the newest of the W+ entries: %+v", warnings)
	}

	if _, err := ReadLogs(dir, LogQuery{File: "../../etc/passwd", Limit: 1}); !errors.Is(err, ErrNoLogFile) {
		t.Fatalf("a name outside the listing: %v", err)
	}
}

func TestReadLogsReadsTheEndOfLongFiles(t *testing.T) {
	dir := t.TempDir()
	line := "I1113 08:51:32.100000      46 server.go:313] " + strings.Repeat("x", 99) + "\n"
	text := strings.Repeat(line, maxLogRead/len(line)+10) + "E1113 08:51:33.000000     103 errorreport.go:273] last\n"
	writeLog(t, filepath.Join(dir, logDir, "acp-worker-20261113_085132-999999999.log"), text, time.Now())

	got, err := ReadLogs(dir, LogQuery{Limit: 1_000_000})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Partial) != 1 || got.Entries[len(got.Entries)-1].Text != "E1113 08:51:33.000000     103 errorreport.go:273] last" {
		t.Fatalf("partial %v, last %q", got.Partial, got.Entries[len(got.Entries)-1].Text)
	}
	if got.Entries[0].Text != strings.TrimSuffix(line, "\n") {
		t.Fatalf("the read starts at a whole line: %q", got.Entries[0].Text)
	}
}

func TestReadLogsPageCursorAcrossChunksFilesAndLiveAppend(t *testing.T) {
	dir := t.TempDir()
	base := time.Now().Truncate(time.Second)

	f1 := filepath.Join(dir, logDir, "acp-front-20261220_080000-999999991.log")
	f2 := filepath.Join(dir, logDir, "acp-worker-20261220_080001-999999992.log")
	f3 := filepath.Join(dir, logDir, "acp-worker-20261220_080002-999999993.log")

	writeLog(t, f1, "preamble line\nI1220 08:00:00.100000 1 front.go:1] first\nW1220 08:00:00.200000 1 front.go:2] second\n", base.Add(-2*time.Minute))
	// Make f2 exceed logChunkBytes (256 KiB) with multi-line entries crossing chunk boundaries.
	var f2Buf strings.Builder
	for i := 0; i < 600; i++ {
		fmt.Fprintf(&f2Buf, "I1220 08:01:%02d.%06d 2 worker.go:%d] entry-%03d %s\n  detail-%03d\n",
			i%60, i, i+1, i, strings.Repeat("p", 450), i)
	}
	writeLog(t, f2, f2Buf.String(), base.Add(-time.Minute))
	f3Initial := "W1220 08:02:00.100000 3 worker.go:10] newer-1\nE1220 08:02:00.200000 3 worker.go:11] newer-2\nI1220 08:02:00.300000 3 worker.go:12] newer-3\n"
	writeLog(t, f3, f3Initial, base)

	listed, total, err := ListLogFiles(context.Background(), dir, 2)
	if err != nil || total != 3 || len(listed) != 2 {
		t.Fatalf("ListLogFiles(limit=2) = len %d, total %d, err %v", len(listed), total, err)
	}

	full, err := ReadLogs(dir, LogQuery{Limit: 10000})
	if err != nil {
		t.Fatal(err)
	}

	var paged []LogEntry
	cursor := ""
	pageNum := 0
	for {
		res, err := ReadLogsPage(context.Background(), dir, LogQuery{Limit: 75, Before: cursor})
		if err != nil {
			t.Fatalf("page %d: %v", pageNum, err)
		}
		// Simulate a live append to the newest file after page 0 was loaded.
		if pageNum == 0 {
			writeLog(t, f3, f3Initial+"E1220 08:02:05.000000 3 worker.go:99] appended-later\n", base.Add(5*time.Second))
		}
		paged = append(slices.Clone(res.Entries), paged...)
		pageNum++
		if res.NextBefore == "" {
			break
		}
		cursor = res.NextBefore
		if pageNum > 20 {
			t.Fatal("pagination did not terminate")
		}
	}
	if !slices.Equal(paged, full.Entries) {
		t.Fatalf("paged len = %d, want %d matching ReadLogs exactly", len(paged), len(full.Entries))
	}

	if _, err := ReadLogsPage(context.Background(), dir, LogQuery{Limit: 10, Before: "bad-cursor"}); !errors.Is(err, ErrLogCursor) {
		t.Fatalf("bad cursor err = %v, want ErrLogCursor", err)
	}
}
