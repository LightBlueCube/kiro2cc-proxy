package agy

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// What agy 1.5.3 keeps per session below <gemini-dir>, the session id
// being the cascade id (seen on a live account; every conversations entry
// had a brain entry):
//
//	antigravity-cli/conversations/<id>.db (and -wal, -shm, -journal)
//	antigravity-cli/brain/<id>/  transcripts, uploaded images, scratch files
//	antigravity-cli/annotations/<id>.pbtxt
//
// conversation_summaries.db also holds a row per session; it stays, since
// running processes keep that database open.
const (
	conversationsDir   = "antigravity-cli/conversations"
	brainDir           = "antigravity-cli/brain"
	annotationsDir     = "antigravity-cli/annotations"
	logDir             = "antigravity-cli/log"
	crashDir           = "antigravity-cli/crashes"
	defaultProjectFile = "config/projects/default-cli-project.json"
)

// defaultProjectJSON matches the config agy's interactive CLI writes via
// project.GetOrCreateDefaultProject. agy acp 1.5.3 sets its backend project ID
// to "default-cli-project" without creating the file, which otherwise makes
// every session and turn log project_store_get_file_missing errors.
const defaultProjectJSON = "{\n  \"id\": \"default-cli-project\",\n  \"name\": \"CLI Project\",\n  \"projectResources\": {}\n}\n"

// ensureDefaultProject seeds <geminiDir>/config/projects/default-cli-project.json
// if absent; an existing file is left untouched.
func ensureDefaultProject(geminiDir string) error {
	path := filepath.Join(geminiDir, defaultProjectFile)
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return writePrivate(path, []byte(defaultProjectJSON))
}

// parseProcessLogName parses acp-<kind>-<YYYYMMDD_HHMMSS>-<pid>.log without regexes.
func parseProcessLogName(name string) (kind string, pid int, ok bool) {
	const tsPartLen = len("20060102_150405-")
	rest, hasPrefix := strings.CutPrefix(name, "acp-")
	if !hasPrefix {
		return "", 0, false
	}
	rest, hasSuffix := strings.CutSuffix(rest, ".log")
	if !hasSuffix {
		return "", 0, false
	}
	kind, rest, found := strings.Cut(rest, "-")
	if !found || kind == "" || len(rest) <= tsPartLen {
		return "", 0, false
	}
	for i := 0; i < len(kind); i++ {
		if kind[i] < 'a' || kind[i] > 'z' {
			return "", 0, false
		}
	}
	if rest[8] != '_' || rest[15] != '-' || !allDigits(rest[:8]) || !allDigits(rest[9:15]) {
		return "", 0, false
	}
	pidStr := rest[tsPartLen:]
	if !allDigits(pidStr) {
		return "", 0, false
	}
	pid, err := strconv.Atoi(pidStr)
	return kind, pid, err == nil
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// Conversations lists the sessions stored below geminiDir with the last
// change of each.
func Conversations(geminiDir string) (map[string]time.Time, error) {
	entries, err := os.ReadDir(filepath.Join(geminiDir, conversationsDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	stored := map[string]time.Time{}
	for _, entry := range entries {
		id, _, isDB := strings.Cut(entry.Name(), ".db")
		if !isDB {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted meanwhile
		}
		if err != nil {
			return nil, err
		}
		if info.ModTime().After(stored[id]) {
			stored[id] = info.ModTime()
		}
	}
	return stored, nil
}

// DeleteConversation removes a session's files. No process may hold the
// session open.
func DeleteConversation(geminiDir, sessionID string) error {
	db := filepath.Join(geminiDir, conversationsDir, sessionID+".db")
	paths := []string{db, db + "-wal", db + "-shm", db + "-journal",
		filepath.Join(geminiDir, annotationsDir, sessionID+".pbtxt")}
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return os.RemoveAll(filepath.Join(geminiDir, brainDir, sessionID))
}

// PruneLogs deletes process logs and crash reports last written before
// cutoff, except the logs of processes still running, and returns how many
// went.
func PruneLogs(geminiDir string, cutoff time.Time) (int, error) {
	removed := 0
	for _, dir := range []string{logDir, crashDir} {
		entries, err := os.ReadDir(filepath.Join(geminiDir, dir))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return removed, err
		}
		for _, entry := range entries {
			info, err := entry.Info()
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return removed, err
			}
			if !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) || ofRunningProcess(entry.Name()) {
				continue
			}
			if err := os.Remove(filepath.Join(geminiDir, dir, entry.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return removed, err
			}
			removed++
		}
	}
	return removed, nil
}

// ofRunningProcess reports whether name is the log of a live process: the
// relay reads the logs of running agy processes to find their language
// servers and workers.
func ofRunningProcess(name string) bool {
	_, pid, ok := parseProcessLogName(name)
	return ok && isProcessAlive(pid)
}

func isProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
