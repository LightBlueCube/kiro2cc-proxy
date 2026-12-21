package agy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// LogFile is one of agy's process logs or crash reports.
type LogFile struct {
	Name string
	// Kind is the process kind of a log ("front", "worker", "server",
	// "login"), "crash" for a crash report, "" for any other file.
	Kind string
	// PID is the process the log belongs to, 0 when the name has none.
	PID      int
	Running  bool
	Size     int64
	Modified time.Time

	dir string
}

// LogQuery selects log entries.
type LogQuery struct {
	// File is one file's name; "" searches them all.
	File string
	// MinLevel is the lowest glog severity shown ("I", "W", "E", "F");
	// "" shows every entry, the lines before a file's first entry too.
	MinLevel string
	// Contains keeps entries holding this text, ignoring case.
	Contains string
	// Limit (> 0) is how many of the newest matching entries are returned.
	Limit int
	// Before is an opaque pagination cursor returned in LogResult.NextBefore;
	// "" starts from the newest entry.
	Before string
}

// LogEntry is one glog entry: its header line and the lines that follow
// it up to the next header.
type LogEntry struct {
	File  string
	Level string
	Text  string
}

// LogResult is the newest matching entries, oldest first.
type LogResult struct {
	Entries []LogEntry
	// Matched counts matching entries scanned (every match when NextBefore == "").
	Matched int
	// Partial names the files only the end of which was read.
	Partial []string
	// NextBefore is the cursor to pass as LogQuery.Before to load older entries;
	// "" when the beginning of the matching logs was reached.
	NextBefore string
}

// ErrNoLogFile means the queried file is not among the account's logs.
var ErrNoLogFile = errors.New("no such agy log file")

// ErrLogLevel means the query's MinLevel is not a glog severity.
var ErrLogLevel = errors.New("level must be one of I, W, E, F")

// ErrLogCursor means the query's Before cursor is malformed.
var ErrLogCursor = errors.New("invalid log cursor")

const (
	// maxLogRead bounds how much of one file is read; longer files are read
	// from that far before their end.
	maxLogRead = 4 << 20
	// logChunkBytes is the backward read block size within a log file.
	logChunkBytes = 256 << 10
	// maxPageScanBytes caps how many raw log bytes one paginated ReadLogsPage
	// call scans before returning a continuation cursor.
	maxPageScanBytes = 32 << 20

	glogSeverities = "IWEF"
)

// LogFiles lists all of agy's logs and crash reports below geminiDir, newest first.
func LogFiles(geminiDir string) ([]LogFile, error) {
	files, _, err := ListLogFiles(context.Background(), geminiDir, 0)
	return files, err
}

// ListLogFiles lists agy's logs and crash reports below geminiDir, newest
// first, returning at most limit files (all when limit <= 0) and the total
// file count. Process liveness is checked only for the returned slice.
func ListLogFiles(ctx context.Context, geminiDir string, limit int) ([]LogFile, int, error) {
	files, err := listLogFilesRaw(ctx, geminiDir)
	if err != nil {
		return nil, 0, err
	}
	total := len(files)
	if limit > 0 && len(files) > limit {
		files = files[:limit]
	}
	for i := range files {
		if files[i].Kind != "" && files[i].Kind != "crash" && files[i].PID > 0 {
			files[i].Running = isProcessAlive(files[i].PID)
		}
	}
	return files, total, nil
}

func listLogFilesRaw(ctx context.Context, geminiDir string) ([]LogFile, error) {
	files := []LogFile{}
	for _, dir := range []string{logDir, crashDir} {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		crashes := dir == crashDir
		fullDir := filepath.Join(geminiDir, dir)
		entries, err := os.ReadDir(fullDir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for i, entry := range entries {
			if i&255 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			info, err := entry.Info()
			if errors.Is(err, fs.ErrNotExist) {
				continue // pruned meanwhile
			}
			if err != nil {
				return nil, err
			}
			if !info.Mode().IsRegular() {
				continue
			}
			files = append(files, describeLog(fullDir, info, crashes))
		}
	}
	slices.SortFunc(files, compareLogFilesNewest)
	return files, nil
}

func compareLogFilesNewest(a, b LogFile) int {
	if c := b.Modified.Compare(a.Modified); c != 0 {
		return c
	}
	return strings.Compare(b.Name, a.Name)
}

func describeLog(dir string, info fs.FileInfo, crashes bool) LogFile {
	f := LogFile{Name: info.Name(), Size: info.Size(), Modified: info.ModTime(), dir: dir}
	if crashes {
		f.Kind = "crash"
		f.PID = parseCrashPID(f.Name)
		return f
	}
	if kind, pid, ok := parseProcessLogName(f.Name); ok {
		f.Kind = kind
		f.PID = pid
	}
	return f
}

// parseCrashPID parses crash_<pid>_... without regexes.
func parseCrashPID(name string) int {
	rest, ok := strings.CutPrefix(name, "crash_")
	if !ok {
		return 0
	}
	pidStr, _, ok := strings.Cut(rest, "_")
	if !ok || !allDigits(pidStr) {
		return 0
	}
	pid, _ := strconv.Atoi(pidStr)
	return pid
}

func singleLogFile(geminiDir, name string) (LogFile, error) {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name || strings.ContainsAny(name, `/\`) {
		return LogFile{}, ErrNoLogFile
	}
	for _, dir := range []string{logDir, crashDir} {
		fullDir := filepath.Join(geminiDir, dir)
		info, err := os.Lstat(filepath.Join(fullDir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return LogFile{}, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		return describeLog(fullDir, info, dir == crashDir), nil
	}
	return LogFile{}, ErrNoLogFile
}

// ReadLogs returns the entries of agy's logs below geminiDir that q selects,
// scanning all matching files so Matched counts every match across them.
func ReadLogs(geminiDir string, q LogQuery) (LogResult, error) {
	return readLogs(context.Background(), geminiDir, q, false)
}

// ReadLogsPage returns up to q.Limit newest matching entries before q.Before,
// stopping early once a page is filled (or maxPageScanBytes is scanned) and
// setting LogResult.NextBefore when older entries remain.
func ReadLogsPage(ctx context.Context, geminiDir string, q LogQuery) (LogResult, error) {
	return readLogs(ctx, geminiDir, q, true)
}

type logTarget struct {
	file      LogFile
	endOffset int64 // -1 means full file size
}

type logHit struct {
	entry  LogEntry
	mtime  time.Time
	offset int64
}

func readLogs(ctx context.Context, geminiDir string, q LogQuery, paginate bool) (LogResult, error) {
	if q.MinLevel != "" && (len(q.MinLevel) != 1 || !strings.Contains(glogSeverities, q.MinLevel)) {
		return LogResult{}, ErrLogLevel
	}
	var beforeMtime time.Time
	var beforeOffset int64
	var beforeFile string
	if q.Before != "" {
		var err error
		beforeMtime, beforeOffset, beforeFile, err = parseLogCursor(q.Before)
		if err != nil {
			return LogResult{}, err
		}
		if q.File != "" && beforeFile != q.File {
			return LogResult{}, ErrLogCursor
		}
	}

	var files []LogFile
	if q.File != "" {
		f, err := singleLogFile(geminiDir, q.File)
		if err != nil {
			return LogResult{}, err
		}
		files = []LogFile{f}
	} else {
		var err error
		files, err = listLogFilesRaw(ctx, geminiDir)
		if err != nil {
			return LogResult{}, err
		}
	}

	targets := make([]logTarget, 0, len(files))
	if q.Before == "" {
		for _, f := range files {
			targets = append(targets, logTarget{file: f, endOffset: -1})
		}
	} else {
		for _, f := range files {
			if f.Name == beforeFile {
				if beforeOffset > 0 {
					targets = append(targets, logTarget{file: f, endOffset: beforeOffset})
				}
				break
			}
		}
		if q.File == "" {
			for _, f := range files {
				if f.Name == beforeFile {
					continue
				}
				older := f.Modified.Before(beforeMtime) || (f.Modified.Equal(beforeMtime) && f.Name < beforeFile)
				if older {
					targets = append(targets, logTarget{file: f, endOffset: -1})
				}
			}
		}
	}

	maxScan := int64(0)
	if paginate {
		maxScan = maxPageScanBytes
	}
	match := entryFilter(q)
	result := LogResult{Entries: []LogEntry{}, Partial: []string{}}
	var hits []logHit
	var scanned int64

	for idx, target := range targets {
		if maxScan > 0 && scanned >= maxScan && idx > 0 {
			result.NextBefore = formatLogCursor(target.file.Modified, target.file.Size, target.file.Name)
			break
		}
		var lookaheadCursor string
		partial, stopped, stopOffset, err := scanLogBackwards(ctx, target.file, target.endOffset, &scanned, maxScan, func(e LogEntry, startOff int64) bool {
			if !match(e) {
				return false
			}
			result.Matched++
			if q.Limit <= 0 || len(hits) < q.Limit {
				hits = append(hits, logHit{entry: e, mtime: target.file.Modified, offset: startOff})
				return false
			}
			if paginate {
				oldest := hits[len(hits)-1]
				lookaheadCursor = formatLogCursor(oldest.mtime, oldest.offset, oldest.entry.File)
				return true
			}
			return false
		})
		if errors.Is(err, fs.ErrNotExist) {
			continue // pruned meanwhile
		}
		if err != nil {
			return LogResult{}, err
		}
		if partial {
			result.Partial = append(result.Partial, target.file.Name)
		}
		if stopped {
			if lookaheadCursor != "" {
				result.NextBefore = lookaheadCursor
			} else if stopOffset > 0 {
				result.NextBefore = formatLogCursor(target.file.Modified, stopOffset, target.file.Name)
			}
			break
		}
	}

	if !paginate {
		slices.Reverse(result.Partial)
	}
	result.Entries = make([]LogEntry, len(hits))
	for i := range hits {
		result.Entries[i] = hits[len(hits)-1-i].entry
	}
	return result, nil
}

func formatLogCursor(mtime time.Time, offset int64, file string) string {
	return fmt.Sprintf("%d:%d:%s", mtime.UnixNano(), offset, file)
}

func parseLogCursor(raw string) (time.Time, int64, string, error) {
	mtimeStr, rest, ok := strings.Cut(raw, ":")
	if !ok {
		return time.Time{}, 0, "", ErrLogCursor
	}
	offStr, file, ok := strings.Cut(rest, ":")
	if !ok || file == "" || filepath.Base(file) != file || strings.ContainsAny(file, `/\`) {
		return time.Time{}, 0, "", ErrLogCursor
	}
	nanos, err := strconv.ParseInt(mtimeStr, 10, 64)
	if err != nil {
		return time.Time{}, 0, "", ErrLogCursor
	}
	offset, err := strconv.ParseInt(offStr, 10, 64)
	if err != nil || offset < 0 {
		return time.Time{}, 0, "", ErrLogCursor
	}
	return time.Unix(0, nanos), offset, file, nil
}

func entryFilter(q LogQuery) func(LogEntry) bool {
	minIdx := -1
	if q.MinLevel != "" {
		minIdx = strings.Index(glogSeverities, q.MinLevel)
	}
	needle := strings.ToLower(q.Contains)
	asciiNeedle := true
	for i := 0; i < len(needle); i++ {
		if needle[i] >= 0x80 {
			asciiNeedle = false
			break
		}
	}
	return func(e LogEntry) bool {
		if minIdx >= 0 && strings.Index(glogSeverities, e.Level) < minIdx {
			return false
		}
		return needle == "" || containsFoldLog(e.Text, needle, asciiNeedle)
	}
}

func containsFoldLog(s, lowerNeedle string, asciiNeedle bool) bool {
	n := len(lowerNeedle)
	if len(s) < n {
		return false
	}
	if !asciiNeedle {
		return strings.Contains(strings.ToLower(s), lowerNeedle)
	}
	first := lowerNeedle[0]
	last := len(s) - n
	for i := 0; i <= last; i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' {
			c |= 0x20
		}
		if c != first {
			continue
		}
		matched := true
		for j := 1; j < n; j++ {
			cj := s[i+j]
			if 'A' <= cj && cj <= 'Z' {
				cj |= 0x20
			}
			if cj != lowerNeedle[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// scanLogBackwards reads f backwards in chunks from endOffset (or EOF when < 0)
// down to max(0, size-maxLogRead), passing each entry from newest to oldest to
// emit with its byte start offset in f.
func scanLogBackwards(ctx context.Context, f LogFile, endOffset int64, scanned *int64, maxScan int64, emit func(LogEntry, int64) bool) (partial bool, stopped bool, stopOffset int64, err error) {
	file, err := os.Open(filepath.Join(f.dir, f.Name))
	if err != nil {
		return false, false, 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return false, false, 0, err
	}
	size := info.Size()
	partial = size > maxLogRead
	minStart := int64(0)
	if partial {
		minStart = size - maxLogRead
	}
	if endOffset < 0 || endOffset > size {
		endOffset = size
	}
	if endOffset <= minStart {
		return partial, false, minStart, nil
	}

	readEnd := endOffset
	var tail []byte
	for readEnd > minStart {
		if err := ctx.Err(); err != nil {
			return partial, false, 0, err
		}
		if maxScan > 0 && *scanned >= maxScan {
			return partial, true, readEnd + int64(len(tail)), nil
		}
		chunkLen := min(int64(logChunkBytes), readEnd-minStart)
		chunkStart := readEnd - chunkLen
		buf := make([]byte, int(chunkLen)+len(tail))
		if _, err := io.ReadFull(io.NewSectionReader(file, chunkStart, chunkLen), buf[:chunkLen]); err != nil {
			return partial, false, 0, err
		}
		copy(buf[chunkLen:], tail)
		*scanned += chunkLen
		readEnd = chunkStart

		safeRel := 0
		if chunkStart > 0 {
			nl := bytes.IndexByte(buf, '\n')
			if nl < 0 {
				if chunkStart > minStart {
					tail = buf
					continue
				}
				tail = nil
				break
			}
			safeRel = nl + 1
		}

		entryEndRel := len(buf)
		lineEnd := len(buf)
		for lineEnd > safeRel {
			searchEnd := lineEnd
			if buf[searchEnd-1] == '\n' {
				searchEnd--
			}
			lineStart := safeRel
			if prevNL := bytes.LastIndexByte(buf[safeRel:searchEnd], '\n'); prevNL >= 0 {
				lineStart = safeRel + prevNL + 1
			}
			if level, ok := parseGlogHeader(buf[lineStart:lineEnd]); ok {
				startOff := chunkStart + int64(lineStart)
				text := trimTrailingNewline(buf[lineStart:entryEndRel])
				if emit(LogEntry{File: f.Name, Level: level, Text: text}, startOff) {
					return partial, true, startOff, nil
				}
				entryEndRel = lineStart
			}
			lineEnd = lineStart
		}

		if chunkStart == minStart {
			if entryEndRel > safeRel {
				startOff := chunkStart + int64(safeRel)
				text := trimTrailingNewline(buf[safeRel:entryEndRel])
				if emit(LogEntry{File: f.Name, Level: "", Text: text}, startOff) {
					return partial, true, startOff, nil
				}
			}
			tail = nil
			break
		}
		tail = buf[:entryEndRel]
	}
	return partial, false, minStart, nil
}

func trimTrailingNewline(b []byte) string {
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return string(b)
}

// parseGlogHeader matches "^([IWEF])\d{4} \d{2}:\d{2}:\d{2}\.\d{6}\s+\d+ \S+:\d+\] ".
func parseGlogHeader(line []byte) (string, bool) {
	if len(line) < 28 {
		return "", false
	}
	var level string
	switch line[0] {
	case 'I':
		level = "I"
	case 'W':
		level = "W"
	case 'E':
		level = "E"
	case 'F':
		level = "F"
	default:
		return "", false
	}
	if line[5] != ' ' || line[8] != ':' || line[11] != ':' || line[14] != '.' {
		return "", false
	}
	if !allDigitsBytes(line[1:5]) || !allDigitsBytes(line[6:8]) || !allDigitsBytes(line[9:11]) ||
		!allDigitsBytes(line[12:14]) || !allDigitsBytes(line[15:21]) {
		return "", false
	}
	i := 21
	if !isASCIISpace(line[i]) {
		return "", false
	}
	for i < len(line) && isASCIISpace(line[i]) {
		i++
	}
	pidStart := i
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if i == pidStart || i >= len(line) || line[i] != ' ' {
		return "", false
	}
	i++ // step past the space before \S+:\d+\]

	// None of \S+, :, \d+, ] can match whitespace, so the closing "] " must end
	// at the very first whitespace character in line[i:].
	tokStart := i
	for i < len(line) && !isASCIISpace(line[i]) {
		i++
	}
	if i >= len(line) || line[i] != ' ' {
		return "", false
	}
	token := line[tokStart:i]
	if len(token) < 4 || token[len(token)-1] != ']' {
		return "", false
	}
	withoutBracket := token[:len(token)-1]
	colon := bytes.LastIndexByte(withoutBracket, ':')
	if colon < 1 || !allDigitsBytes(withoutBracket[colon+1:]) {
		return "", false
	}
	return level, true
}

func allDigitsBytes(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func isASCIISpace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	default:
		return false
	}
}
