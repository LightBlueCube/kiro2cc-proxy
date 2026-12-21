// Package store keeps agyrelay's mutable state in one SQLite database:
// settings, accounts, API keys, admin sessions, request records, quota
// samples, and the audit log.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	_ "modernc.org/sqlite"
)

// NewUUID returns a random RFC 4122 version 4 UUID in lowercase hex.
func NewUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// migrations[i] moves the schema from version i to i+1.
var migrations = []string{
	// api_keys.hash is the key's lowercase hex SHA-256 and identifies it;
	// requests keep the key's name for display after the key is deleted.
	// key_usage keeps each key's list-price spend after old requests are
	// pruned; key limits count it. key_totals likewise keeps each key's
	// successful requests and tokens by model, and key_quota keeps each
	// key's attributed weekly-quota shares by account and quota group.
	// flagged_prompts keeps the system prompts Google's risk control
	// refused, whole: the admin cancels a flag by ending it and the row
	// stays, deleting the key does not touch it, and PruneFlaggedPrompts
	// deletes it once it has been idle for the retention. A pinned prompt
	// stays refused and is never deleted; released_at is when the admin
	// last unpinned or cancelled it, which restarts its retention.
	// upstream_calls keeps the Cloud Code generation calls agy made for a
	// request (debug capture), gzipped and tied to the request by
	// call_token; UpstreamRetention bounds them, not retention_days.
	`CREATE TABLE settings (
		name  TEXT PRIMARY KEY,
		value TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE accounts (
		id           TEXT PRIMARY KEY,
		name         TEXT NOT NULL UNIQUE,
		env          TEXT NOT NULL DEFAULT '[]',
		proxy        TEXT NOT NULL DEFAULT '',
		paused       INTEGER NOT NULL DEFAULT 0,
		pause_reason TEXT NOT NULL DEFAULT '',
		priority     INTEGER NOT NULL DEFAULT 0,
		dedicated    INTEGER NOT NULL DEFAULT 0,
		models       TEXT NOT NULL DEFAULT '[]',
		created_at   INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE api_keys (
		hash          TEXT PRIMARY KEY,
		name          TEXT NOT NULL UNIQUE,
		note          TEXT NOT NULL DEFAULT '',
		models        TEXT NOT NULL DEFAULT '[]',
		accounts      TEXT NOT NULL DEFAULT '[]',
		max_workers   INTEGER,
		evict_waiting INTEGER NOT NULL DEFAULT 0,
		auto_retry    INTEGER NOT NULL DEFAULT 0,
		limit_total   REAL,
		limits        TEXT NOT NULL DEFAULT '{}',
		risk_hits     INTEGER NOT NULL DEFAULT 0,
		banned_at     INTEGER,
		banned_until  INTEGER,
		created_at    INTEGER NOT NULL DEFAULT 0,
		revoked_at    INTEGER
	);
	CREATE TABLE admin_sessions (
		token_hash BLOB PRIMARY KEY,
		public_id  TEXT NOT NULL UNIQUE,
		csrf       TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL DEFAULT 0,
		seen_at    INTEGER NOT NULL DEFAULT 0,
		expires_at INTEGER NOT NULL DEFAULT 0,
		ip         TEXT NOT NULL DEFAULT '',
		user_agent TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE audit (
		id     INTEGER PRIMARY KEY,
		at     INTEGER NOT NULL DEFAULT 0,
		ip     TEXT NOT NULL DEFAULT '',
		action TEXT NOT NULL DEFAULT '',
		detail TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX audit_at ON audit (at);
	CREATE TABLE quota_samples (
		account   TEXT NOT NULL,
		at        INTEGER NOT NULL,
		bucket    TEXT NOT NULL,
		grp       TEXT NOT NULL DEFAULT '',
		win       TEXT NOT NULL DEFAULT '',
		remaining REAL NOT NULL DEFAULT 0,
		reset_at  INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (account, bucket, at)
	);
	CREATE INDEX quota_samples_at ON quota_samples (at);
	CREATE TABLE quota_cursors (
		account TEXT NOT NULL,
		bucket  TEXT NOT NULL,
		at      INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (account, bucket)
	);
	CREATE TABLE requests (
		id            INTEGER PRIMARY KEY,
		at            INTEGER NOT NULL DEFAULT 0,
		key_hash      TEXT NOT NULL DEFAULT '',
		key_name      TEXT NOT NULL DEFAULT '',
		account       TEXT NOT NULL DEFAULT '',
		account_name  TEXT NOT NULL DEFAULT '',
		model         TEXT NOT NULL DEFAULT '',
		slug          TEXT NOT NULL DEFAULT '',
		effort        TEXT NOT NULL DEFAULT '',
		api           TEXT NOT NULL DEFAULT '',
		stream        INTEGER NOT NULL DEFAULT 0,
		anchor        TEXT NOT NULL DEFAULT '',
		mode          TEXT NOT NULL DEFAULT '',
		replay_reason TEXT NOT NULL DEFAULT '',
		status        TEXT NOT NULL DEFAULT '',
		error         TEXT NOT NULL DEFAULT '',
		finish        TEXT NOT NULL DEFAULT '',
		duration_ms   INTEGER NOT NULL DEFAULT 0,
		ttft_ms       INTEGER,
		input         INTEGER NOT NULL DEFAULT 0,
		cached        INTEGER NOT NULL DEFAULT 0,
		output        INTEGER NOT NULL DEFAULT 0,
		reasoning     INTEGER NOT NULL DEFAULT 0,
		cost_usd      REAL,
		quota_group     TEXT NOT NULL DEFAULT '',
		quota_used      REAL,
		quota_skip      TEXT NOT NULL DEFAULT '',
		key_quota_reset INTEGER NOT NULL DEFAULT 0,
		call_token      TEXT NOT NULL DEFAULT '',
		parent_id       INTEGER NOT NULL DEFAULT 0,
		parent_token    TEXT NOT NULL DEFAULT '',
		session         TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX requests_at ON requests (at);
	CREATE INDEX requests_key_at ON requests (key_hash, at);
	CREATE INDEX requests_account_at ON requests (account, quota_group, at);
	CREATE INDEX requests_parent ON requests (parent_id) WHERE parent_id != 0;
	CREATE INDEX requests_call_token ON requests (call_token) WHERE call_token != '';
	CREATE INDEX requests_pending_parent ON requests (parent_token) WHERE parent_token != '' AND parent_id = 0;
	CREATE INDEX requests_unsettled ON requests (account, quota_group, at) WHERE quota_used IS NULL AND quota_skip = '';
	CREATE TABLE key_usage (
		key_hash TEXT NOT NULL,
		grp      TEXT NOT NULL,
		cost_usd REAL NOT NULL DEFAULT 0,
		PRIMARY KEY (key_hash, grp)
	);
	CREATE TABLE key_totals (
		key_hash TEXT NOT NULL,
		model    TEXT NOT NULL,
		requests INTEGER NOT NULL DEFAULT 0,
		input    INTEGER NOT NULL DEFAULT 0,
		output   INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (key_hash, model)
	);
	CREATE TABLE key_quota (
		key_hash     TEXT NOT NULL,
		account      TEXT NOT NULL,
		account_name TEXT NOT NULL DEFAULT '',
		grp          TEXT NOT NULL,
		used         REAL NOT NULL DEFAULT 0,
		PRIMARY KEY (key_hash, account, grp)
	);
	CREATE TABLE flagged_prompts (
		fingerprint   TEXT PRIMARY KEY,
		text          TEXT NOT NULL DEFAULT '',
		first_at      INTEGER NOT NULL DEFAULT 0,
		last_at       INTEGER NOT NULL DEFAULT 0,
		flagged_until INTEGER NOT NULL DEFAULT 0,
		pinned        INTEGER NOT NULL DEFAULT 0,
		released_at   INTEGER NOT NULL DEFAULT 0,
		hits          INTEGER NOT NULL DEFAULT 0,
		key_hash      TEXT NOT NULL DEFAULT '',
		key_name      TEXT NOT NULL DEFAULT '',
		account       TEXT NOT NULL DEFAULT '',
		account_name  TEXT NOT NULL DEFAULT '',
		model         TEXT NOT NULL DEFAULT '',
		session       TEXT NOT NULL DEFAULT '',
		request       BLOB NOT NULL DEFAULT x'',
		response      BLOB NOT NULL DEFAULT x''
	);
	CREATE TABLE upstream_calls (
		id                 INTEGER PRIMARY KEY,
		at                 INTEGER NOT NULL DEFAULT 0,
		call_token         TEXT NOT NULL DEFAULT '',
		account            TEXT NOT NULL DEFAULT '',
		account_name       TEXT NOT NULL DEFAULT '',
		session            TEXT NOT NULL DEFAULT '',
		seq                INTEGER NOT NULL DEFAULT 0,
		model              TEXT NOT NULL DEFAULT '',
		status             INTEGER NOT NULL DEFAULT 0,
		request            BLOB NOT NULL DEFAULT x'',
		response           BLOB NOT NULL DEFAULT x'',
		request_bytes      INTEGER NOT NULL DEFAULT 0,
		response_bytes     INTEGER NOT NULL DEFAULT 0,
		response_truncated INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX upstream_calls_token_at ON upstream_calls (call_token, at);
	CREATE INDEX upstream_calls_at ON upstream_calls (at);`,
}

const maxReadConns = 4

// ErrNotFound means the named row does not exist.
var ErrNotFound = errors.New("not found")

// ErrExists means a row with the same unique name exists.
var ErrExists = errors.New("already exists")

type Store struct {
	db *sql.DB
	ro *sql.DB
}

// Open opens (creating if needed) the database and migrates its schema.
func Open(path string) (*Store, error) {
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection serializes writers; read-only queries run concurrently on ro.
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	ro, err := sql.Open("sqlite", dsn+"&_pragma=query_only(1)")
	if err != nil {
		db.Close()
		return nil, err
	}
	ro.SetMaxOpenConns(maxReadConns)
	ro.SetMaxIdleConns(maxReadConns)
	s.ro = ro
	return s, nil
}

func (s *Store) Close() error {
	var roErr error
	if s.ro != nil {
		roErr = s.ro.Close()
	}
	return errors.Join(roErr, s.db.Close())
}

type legacyAccount struct {
	id, name, env, proxy, models string
	paused, priority, created    int64
}

func readLegacyAccounts(tx *sql.Tx) ([]legacyAccount, error) {
	cols, err := tableColumns(tx, "accounts")
	if err != nil || len(cols) == 0 || cols["id"] {
		return nil, err
	}
	priorityExpr := "0"
	if cols["priority"] {
		priorityExpr = "priority"
	}
	modelsExpr := "'[]'"
	if cols["models"] {
		modelsExpr = "models"
	}
	rows, err := tx.Query(`SELECT name, env, proxy, paused, ` + priorityExpr + `, ` + modelsExpr + `, created_at FROM accounts ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []legacyAccount
	for rows.Next() {
		var a legacyAccount
		if err := rows.Scan(&a.name, &a.env, &a.proxy, &a.paused, &a.priority, &a.models, &a.created); err != nil {
			return nil, err
		}
		a.id = NewUUID()
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if _, err := tx.Exec(`DROP TABLE accounts`); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) migrate() error {
	var version int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version > len(migrations) {
		return fmt.Errorf("schema version %d is newer than this agyrelay (%d)", version, len(migrations))
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var hadKeyQuota int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'key_quota'`).Scan(&hadKeyQuota); err != nil {
		return err
	}

	reqCols, err := tableColumns(tx, "requests")
	if err != nil {
		return err
	}
	kqCols, err := tableColumns(tx, "key_quota")
	if err != nil {
		return err
	}
	flagCols, err := tableColumns(tx, "flagged_prompts")
	if err != nil {
		return err
	}
	upCols, err := tableColumns(tx, "upstream_calls")
	if err != nil {
		return err
	}
	legacyAccounts, err := readLegacyAccounts(tx)
	if err != nil {
		return err
	}

	for i, m := range migrations {
		if err := applySchema(tx, m); err != nil {
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
	}
	for _, initSQL := range []string{
		`UPDATE accounts SET env = '[]' WHERE env = ''`,
		`UPDATE accounts SET models = '[]' WHERE models = ''`,
		`UPDATE api_keys SET models = '[]' WHERE models = ''`,
		`UPDATE api_keys SET accounts = '[]' WHERE accounts = ''`,
		`UPDATE api_keys SET limits = '{}' WHERE limits = ''`,
	} {
		if _, err := tx.Exec(initSQL); err != nil {
			return err
		}
	}
	for _, backfill := range []struct {
		had  bool
		stmt string
	}{
		{len(reqCols) > 0 && !reqCols["account_name"], `UPDATE requests SET account_name = account WHERE account_name = '' AND account != ''`},
		{len(kqCols) > 0 && !kqCols["account_name"], `UPDATE key_quota SET account_name = account WHERE account_name = '' AND account != ''`},
		{len(flagCols) > 0 && !flagCols["account_name"], `UPDATE flagged_prompts SET account_name = account WHERE account_name = '' AND account != ''`},
		{len(upCols) > 0 && !upCols["account_name"], `UPDATE upstream_calls SET account_name = account WHERE account_name = '' AND account != ''`},
	} {
		if backfill.had {
			if _, err := tx.Exec(backfill.stmt); err != nil {
				return err
			}
		}
	}
	for _, a := range legacyAccounts {
		env, models := a.env, a.models
		if env == "" {
			env = "[]"
		}
		if models == "" {
			models = "[]"
		}
		if _, err := tx.Exec(`INSERT INTO accounts (id, name, env, proxy, paused, priority, models, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			a.id, a.name, env, a.proxy, a.paused, a.priority, models, a.created); err != nil {
			return err
		}
		for _, stmt := range []struct {
			sql  string
			args []any
		}{
			{`UPDATE requests SET account = ?, account_name = ? WHERE account = ?`, []any{a.id, a.name, a.name}},
			{`UPDATE quota_samples SET account = ? WHERE account = ?`, []any{a.id, a.name}},
			{`UPDATE quota_cursors SET account = ? WHERE account = ?`, []any{a.id, a.name}},
			{`UPDATE key_quota SET account = ?, account_name = ? WHERE account = ?`, []any{a.id, a.name, a.name}},
			{`UPDATE flagged_prompts SET account = ?, account_name = ? WHERE account = ?`, []any{a.id, a.name, a.name}},
			{`UPDATE upstream_calls SET account = ?, account_name = ? WHERE account = ?`, []any{a.id, a.name, a.name}},
		} {
			if _, err := tx.Exec(stmt.sql, stmt.args...); err != nil {
				return err
			}
		}
	}
	if hadKeyQuota == 0 {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO key_quota (key_hash, account, account_name, grp, used)
			SELECT key_hash, account, MAX(account_name), quota_group, SUM(quota_used)
			FROM requests
			WHERE quota_used > 0 AND account != '' AND quota_group != '' AND key_hash IN (SELECT hash FROM api_keys)
			GROUP BY key_hash, account, quota_group`); err != nil {
			return err
		}
	}
	if err := dropLegacyArgonPool(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP INDEX IF EXISTS upstream_calls_token`); err != nil {
		return err
	}
	if len(reqCols) > 0 && !reqCols["parent_id"] {
		if err := backfillSerialParents(tx); err != nil {
			return err
		}
	}
	if version < len(migrations) {
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, len(migrations))); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// backfillSerialParents links historical 0-token serial tool-call continuations
// to the tool-call request in the same session that made the model call.
func backfillSerialParents(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT id, key_hash, account, session, mode, status, finish, input, output
		FROM requests WHERE session != '' ORDER BY session, id ASC`)
	if err != nil {
		return err
	}
	type link struct{ childID, parentID int64 }
	var links []link
	var curKey, curAccount, curSession string
	var originID int64
	for rows.Next() {
		var id, input, output int64
		var keyHash, account, session, mode, status, finish string
		if err := rows.Scan(&id, &keyHash, &account, &session, &mode, &status, &finish, &input, &output); err != nil {
			rows.Close()
			return err
		}
		if session != curSession || account != curAccount || keyHash != curKey {
			curKey, curAccount, curSession = keyHash, account, session
			originID = 0
		}
		isToolCalls := status == StatusOK && finish == "tool_calls"
		hasTokens := input > 0 || output > 0
		if isToolCalls && hasTokens {
			originID = id
			continue
		}
		if isToolCalls && !hasTokens && mode == "continue" && originID != 0 {
			links = append(links, link{childID: id, parentID: originID})
			continue
		}
		originID = 0
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for _, l := range links {
		if _, err := tx.Exec(`UPDATE requests SET parent_id = ? WHERE id = ?`, l.parentID, l.childID); err != nil {
			return err
		}
	}
	return nil
}

// applySchema creates missing tables, adds missing columns with their
// defaults, and creates missing indexes so existing databases pick up new
// state columns and tables on startup.
func applySchema(tx *sql.Tx, schema string) error {
	var indexes []string
	for _, raw := range strings.Split(schema, ";") {
		stmt := strings.TrimSpace(raw)
		if stmt == "" {
			continue
		}
		if strings.HasPrefix(stmt, "CREATE TABLE ") {
			if err := applyTable(tx, stmt); err != nil {
				return err
			}
			continue
		}
		if rest, ok := strings.CutPrefix(stmt, "CREATE INDEX "); ok {
			indexes = append(indexes, "CREATE INDEX IF NOT EXISTS "+strings.TrimSpace(rest))
			continue
		}
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	for _, idx := range indexes {
		if _, err := tx.Exec(idx); err != nil {
			return err
		}
	}
	return nil
}

func applyTable(tx *sql.Tx, stmt string) error {
	rest := strings.TrimSpace(strings.TrimPrefix(stmt, "CREATE TABLE "))
	if _, err := tx.Exec("CREATE TABLE IF NOT EXISTS " + rest); err != nil {
		return err
	}
	head, body, ok := strings.Cut(rest, "(")
	if !ok {
		return nil
	}
	table := strings.TrimSpace(head)
	body = strings.TrimSuffix(strings.TrimSpace(body), ")")
	have, err := tableColumns(tx, table)
	if err != nil {
		return err
	}
	for _, clause := range splitClauses(body) {
		fields := strings.Fields(clause)
		if len(fields) == 0 || isTableConstraint(fields[0]) || have[fields[0]] {
			continue
		}
		if _, err := tx.Exec("ALTER TABLE " + table + " ADD COLUMN " + clause); err != nil {
			return fmt.Errorf("add %s.%s: %w", table, fields[0], err)
		}
	}
	return nil
}

func tableColumns(tx *sql.Tx, table string) (map[string]bool, error) {
	rows, err := tx.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

func splitClauses(body string) []string {
	var out []string
	depth := 0
	inQuote := false
	start := 0
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '\'':
			inQuote = !inQuote
		case '(':
			if !inQuote {
				depth++
			}
		case ')':
			if !inQuote {
				depth--
			}
		case ',':
			if !inQuote && depth == 0 {
				if c := strings.TrimSpace(body[start:i]); c != "" {
					out = append(out, c)
				}
				start = i + 1
			}
		}
	}
	if c := strings.TrimSpace(body[start:]); c != "" {
		out = append(out, c)
	}
	return out
}

func isTableConstraint(word string) bool {
	switch strings.ToUpper(word) {
	case "PRIMARY", "UNIQUE", "CHECK", "FOREIGN", "CONSTRAINT":
		return true
	default:
		return false
	}
}

// Setting decodes the named setting into v; it reports false when unset.
func (s *Store) Setting(ctx context.Context, name string, v any) (bool, error) {
	var raw string
	err := s.ro.QueryRowContext(ctx, `SELECT value FROM settings WHERE name = ?`, name).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal([]byte(raw), v); err != nil {
		return false, fmt.Errorf("setting %s: %w", name, err)
	}
	return true, nil
}

func (s *Store) SetSetting(ctx context.Context, name string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO settings (name, value) VALUES (?, ?)
		ON CONFLICT (name) DO UPDATE SET value = excluded.value`, name, string(raw))
	return err
}

// ---- Legacy compatibility: separate Argon pool removal --------------------
// Delete dropLegacyArgonPool and its call in migrate() once pre-upgrade
// databases no longer need migration.

func dropLegacyArgonPool(tx *sql.Tx) error {
	cols, err := tableColumns(tx, "api_keys")
	if err != nil {
		return err
	}
	if cols["merge_argon"] {
		if _, err := tx.Exec(`ALTER TABLE api_keys DROP COLUMN merge_argon`); err != nil {
			return err
		}
	}
	for _, stmt := range []string{
		`UPDATE api_keys SET limits = json_remove(limits, '$.argon') WHERE json_valid(limits) AND json_type(limits, '$.argon') IS NOT NULL`,
		`INSERT INTO key_usage (key_hash, grp, cost_usd)
			SELECT key_hash, 'gemini', cost_usd FROM key_usage WHERE grp = 'argon'
			ON CONFLICT (key_hash, grp) DO UPDATE SET cost_usd = cost_usd + excluded.cost_usd`,
		`DELETE FROM key_usage WHERE grp = 'argon'`,
		`DELETE FROM quota_samples WHERE bucket LIKE 'gemini-argon-%'`,
		`DELETE FROM quota_cursors WHERE bucket LIKE 'gemini-argon-%'`,
		`DELETE FROM key_quota WHERE grp = 'argon'`,
		`UPDATE requests SET quota_group = 'gemini', quota_used = NULL, quota_skip = 'no_bucket' WHERE quota_group = 'argon'`,
		`UPDATE settings SET value = json_remove(value, '$.warmup_models.argon') WHERE name = 'settings' AND json_valid(value) AND json_type(value, '$.warmup_models.argon') IS NOT NULL`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}
