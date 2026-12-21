// Package admin serves the admin UI under /admin/ and the key usage view
// under /user/: an embedded single-page app and its JSON API.
//
//	/admin/            static app (no data; public)
//	/admin/api/login   password → session cookie + CSRF token
//	/admin/api/...     session required; changes also need X-CSRF-Token
//	/user/             static app (key usage view)
//	/user/api/...      Bearer API key required; scoped to that key
package admin

import (
	"cmp"
	"compress/gzip"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"agyrelay/internal/control"
	"agyrelay/internal/guard"
	"agyrelay/internal/logbuf"
	"agyrelay/internal/pool"
	"agyrelay/internal/store"
	"agyrelay/internal/usage"
)

//go:embed static
var staticFiles embed.FS

const maxBodyBytes = 64 << 10

type Config struct {
	Store   *store.Store
	Control *control.Control
	Pool    *pool.Pool
	Monitor *usage.Monitor
	Logs    *logbuf.Buffer
	Log     *slog.Logger
	// Proxies may name the client of a request and its scheme.
	Proxies guard.Proxies
}

type Handler struct {
	store        *store.Store
	control      *control.Control
	pool         *pool.Pool
	monitor      *usage.Monitor
	logs         *logbuf.Buffer
	log          *slog.Logger
	proxies      guard.Proxies
	loginLimiter *guard.Limiter
	keyLimiter   *guard.Limiter
	hashing      chan struct{}
	userQueries  chan struct{}
	mux          *http.ServeMux
}

func New(cfg Config) *Handler {
	h := &Handler{
		store:        cfg.Store,
		control:      cfg.Control,
		pool:         cfg.Pool,
		monitor:      cfg.Monitor,
		logs:         cfg.Logs,
		log:          cfg.Log,
		proxies:      cfg.Proxies,
		loginLimiter: guard.NewLimiter(loginLimits),
		keyLimiter:   guard.NewLimiter(userKeyLimits),
		hashing:      make(chan struct{}, maxHashing),
		userQueries:  make(chan struct{}, maxUserQueries),
		mux:          http.NewServeMux(),
	}
	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic(err) // the embedded tree is fixed at build time
	}
	h.mux.Handle("GET /admin/", http.StripPrefix("/admin/", http.FileServerFS(static)))
	h.mux.Handle("GET /user/", http.StripPrefix("/user/", http.FileServerFS(static)))

	h.mux.HandleFunc("POST /admin/api/login", h.login)
	h.mux.HandleFunc("POST /admin/api/logout", h.authed(h.logout))
	h.mux.HandleFunc("GET /admin/api/session", h.authed(h.sessionInfo))
	h.mux.HandleFunc("POST /admin/api/password", h.authed(h.changePassword))
	h.mux.HandleFunc("GET /admin/api/sessions", h.authed(h.listSessions))
	h.mux.HandleFunc("DELETE /admin/api/sessions/{id}", h.authed(h.revokeSession))
	h.mux.HandleFunc("GET /admin/api/audit", h.authed(h.auditLog))

	h.mux.HandleFunc("GET /admin/api/settings", h.authed(h.getSettings))
	h.mux.HandleFunc("PUT /admin/api/settings", h.authed(h.putSettings))

	h.mux.HandleFunc("GET /admin/api/accounts", h.authed(h.listAccounts))
	h.mux.HandleFunc("POST /admin/api/accounts", h.authed(h.addAccount))
	h.mux.HandleFunc("DELETE /admin/api/accounts/{id}", h.authed(h.removeAccount))
	h.mux.HandleFunc("PUT /admin/api/accounts/{id}/name", h.authed(h.renameAccount))
	h.mux.HandleFunc("POST /admin/api/accounts/{id}/pause", h.authed(h.pauseAccount(true)))
	h.mux.HandleFunc("POST /admin/api/accounts/{id}/resume", h.authed(h.pauseAccount(false)))
	h.mux.HandleFunc("POST /admin/api/accounts/{id}/refresh", h.authed(h.refreshAccount))
	h.mux.HandleFunc("POST /admin/api/accounts/{id}/test", h.authed(h.testAccount))
	h.mux.HandleFunc("PUT /admin/api/accounts/{id}/proxy", h.authed(h.setAccountProxy))
	h.mux.HandleFunc("PUT /admin/api/accounts/{id}/routing", h.authed(h.setAccountRouting))
	h.mux.HandleFunc("POST /admin/api/accounts/{id}/signin", h.authed(h.startLogin))
	h.mux.HandleFunc("POST /admin/api/accounts/{id}/signin/code", h.authed(h.submitLogin))
	h.mux.HandleFunc("DELETE /admin/api/accounts/{id}/signin", h.authed(h.cancelLogin))
	h.mux.HandleFunc("POST /admin/api/accounts/{id}/signin/import", h.authed(h.importSignIn))

	h.mux.HandleFunc("GET /admin/api/workers", h.authed(h.listWorkers))
	h.mux.HandleFunc("POST /admin/api/workers/{account}/sessions/{id}/cancel", h.authed(h.cancelTurn))
	h.mux.HandleFunc("POST /admin/api/workers/{account}/sessions/{id}/close", h.authed(h.closeSession))
	h.mux.HandleFunc("POST /admin/api/workers/{account}/restart", h.authed(h.restartAccount))
	h.mux.HandleFunc("GET /admin/api/workers/{account}/logs", h.authed(h.listAgyLogs))
	h.mux.HandleFunc("GET /admin/api/workers/{account}/logs/entries", h.authed(h.agyLogEntries))

	h.mux.HandleFunc("GET /admin/api/logs", h.authed(h.listLogs))
	h.mux.HandleFunc("GET /admin/api/logs/stream", h.authed(h.streamLogs))

	h.mux.HandleFunc("GET /admin/api/requests", h.authed(h.listRequests))
	h.mux.HandleFunc("GET /admin/api/requests/{id}/upstream", h.authed(h.listUpstreamCalls))
	h.mux.HandleFunc("GET /admin/api/upstream-calls/{id}", h.authed(h.getUpstreamCall))
	h.mux.HandleFunc("GET /admin/api/usage", h.authed(h.summarize))
	h.mux.HandleFunc("GET /admin/api/usage/filters", h.authed(h.filterValues))
	h.mux.HandleFunc("GET /admin/api/usage/quota", h.authed(h.quota))

	h.mux.HandleFunc("GET /admin/api/models", h.authed(h.listModels))
	h.mux.HandleFunc("GET /admin/api/keys", h.authed(h.listKeys))
	h.mux.HandleFunc("POST /admin/api/keys", h.authed(h.createKey))
	h.mux.HandleFunc("PATCH /admin/api/keys/{hash}", h.authed(h.updateKey))
	h.mux.HandleFunc("POST /admin/api/keys/{hash}/reset-usage", h.authed(h.resetKeyUsage))
	h.mux.HandleFunc("POST /admin/api/keys/{hash}/revoke", h.authed(h.revokeKey))
	h.mux.HandleFunc("POST /admin/api/keys/{hash}/restore", h.authed(h.restoreKey))
	h.mux.HandleFunc("POST /admin/api/keys/{hash}/enable", h.authed(h.enableKey))
	h.mux.HandleFunc("DELETE /admin/api/keys/{hash}", h.authed(h.deleteKey))
	h.mux.HandleFunc("GET /admin/api/flagged-prompts", h.authed(h.listFlaggedPrompts))
	h.mux.HandleFunc("GET /admin/api/flagged-prompts/{fingerprint}", h.authed(h.getFlaggedPrompt))
	h.mux.HandleFunc("DELETE /admin/api/flagged-prompts/{fingerprint}", h.authed(h.deleteFlaggedPrompt))
	h.mux.HandleFunc("POST /admin/api/flagged-prompts/{fingerprint}/cancel", h.authed(h.cancelFlaggedPrompt))
	h.mux.HandleFunc("POST /admin/api/flagged-prompts/{fingerprint}/pin", h.authed(h.pinFlaggedPrompt(true)))
	h.mux.HandleFunc("POST /admin/api/flagged-prompts/{fingerprint}/unpin", h.authed(h.pinFlaggedPrompt(false)))
	h.mux.HandleFunc("GET /admin/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "no such endpoint")
	})

	h.mux.HandleFunc("GET /user/api/key", h.userAuthed(h.userKey))
	h.mux.HandleFunc("GET /user/api/requests", h.userAuthed(h.listRequests))
	h.mux.HandleFunc("GET /user/api/usage", h.userAuthed(h.summarize))
	h.mux.HandleFunc("GET /user/api/usage/filters", h.userAuthed(h.filterValues))
	h.mux.HandleFunc("GET /user/api/usage/quota", h.userAuthed(h.quota))
	h.mux.HandleFunc("GET /user/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "no such endpoint")
	})
	return h
}

// contentSecurityPolicy allows only the app's own files: no inline code,
// no framing, no foreign connections.
const contentSecurityPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; " +
	"connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Content-Security-Policy", contentSecurityPolicy)
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("X-Frame-Options", "DENY")
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("Cross-Origin-Opener-Policy", "same-origin")
	header.Set("Cross-Origin-Resource-Policy", "same-origin")
	header.Set("Cache-Control", "no-store")
	if h.proxies.ViaHTTPS(r) {
		header.Set("Strict-Transport-Security", "max-age=31536000")
	}
	if r.Method != http.MethodHead && r.Header.Get("Range") == "" && r.URL.Path != "/admin/api/logs/stream" {
		header.Add("Vary", "Accept-Encoding")
		if acceptsGzip(r.Header.Get("Accept-Encoding")) {
			gw := &gzipResponseWriter{ResponseWriter: w}
			defer gw.finish()
			h.mux.ServeHTTP(gw, r)
			return
		}
	}
	h.mux.ServeHTTP(w, r)
}

const minGzipBytes = 1024

var gzipWriterPool = sync.Pool{
	New: func() any {
		zw, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return zw
	},
}

func acceptsGzip(header string) bool {
	for part := range strings.SplitSeq(header, ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		allowed := true
		for p := range strings.SplitSeq(params, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				q := strings.TrimSpace(v)
				if q == "0" || q == "0.0" || q == "0.00" || q == "0.000" {
					allowed = false
				}
			}
		}
		if allowed {
			return true
		}
	}
	return false
}

type gzipResponseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	passthrough bool
	buf         []byte
	zw          *gzip.Writer
}

func (g *gzipResponseWriter) WriteHeader(code int) {
	if g.wroteHeader {
		return
	}
	g.status = code
	g.wroteHeader = true
	h := g.Header()
	noBody := code < 200 || code == http.StatusNoContent || code == http.StatusNotModified
	isSSE := strings.HasPrefix(h.Get("Content-Type"), "text/event-stream")
	if noBody || isSSE || h.Get("Content-Encoding") != "" {
		g.passthrough = true
		g.ResponseWriter.WriteHeader(code)
	}
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	if g.passthrough {
		return g.ResponseWriter.Write(p)
	}
	if g.zw != nil {
		return g.zw.Write(p)
	}
	if len(g.buf)+len(p) < minGzipBytes {
		g.buf = append(g.buf, p...)
		return len(p), nil
	}
	h := g.Header()
	if h.Get("Content-Type") == "" {
		sample := append(g.buf[:len(g.buf):len(g.buf)], p...)
		if len(sample) > 512 {
			sample = sample[:512]
		}
		h.Set("Content-Type", http.DetectContentType(sample))
	}
	h.Del("Content-Length")
	h.Set("Content-Encoding", "gzip")
	g.ResponseWriter.WriteHeader(cmp.Or(g.status, http.StatusOK))

	zw := gzipWriterPool.Get().(*gzip.Writer)
	zw.Reset(g.ResponseWriter)
	g.zw = zw
	if len(g.buf) > 0 {
		if _, err := zw.Write(g.buf); err != nil {
			g.buf = nil
			return 0, err
		}
		g.buf = nil
	}
	return zw.Write(p)
}

func (g *gzipResponseWriter) Flush() {
	if g.zw != nil {
		_ = g.zw.Flush()
	} else if !g.passthrough {
		g.passthrough = true
		if g.wroteHeader || len(g.buf) > 0 {
			g.ResponseWriter.WriteHeader(cmp.Or(g.status, http.StatusOK))
		}
		if len(g.buf) > 0 {
			_, _ = g.ResponseWriter.Write(g.buf)
			g.buf = nil
		}
	}
	if flusher, ok := g.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (g *gzipResponseWriter) finish() {
	if g.zw != nil {
		_ = g.zw.Close()
		g.zw.Reset(io.Discard)
		gzipWriterPool.Put(g.zw)
		g.zw = nil
		return
	}
	if g.passthrough {
		return
	}
	if g.wroteHeader || len(g.buf) > 0 {
		g.ResponseWriter.WriteHeader(cmp.Or(g.status, http.StatusOK))
	}
	if len(g.buf) > 0 {
		_, _ = g.ResponseWriter.Write(g.buf)
		g.buf = nil
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// A write error means the client left.
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

// internalError logs err and answers 500 without details.
func (h *Handler) internalError(w http.ResponseWriter, what string, err error) {
	h.log.Error("admin request failed", "what", what, "err", err)
	writeError(w, http.StatusInternalServerError, what+" failed; see the server log")
}

// fail answers an error from the control plane: admin input errors and
// missing rows are shown, anything else is internal.
func (h *Handler) fail(w http.ResponseWriter, what string, err error) {
	var input *control.InputError
	switch {
	case errors.As(err, &input):
		writeError(w, http.StatusBadRequest, input.Message)
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	default:
		h.internalError(w, what, err)
	}
}

// audit records an admin action; a failure is logged, not shown.
func (h *Handler) audit(r *http.Request, action, detail string) {
	entry := store.AuditEntry{At: time.Now(), IP: h.proxies.ClientIP(r).String(), Action: action, Detail: detail}
	if err := h.store.Audit(r.Context(), entry); err != nil {
		h.log.Error("audit entry lost", "action", action, "err", err)
	}
	h.log.Info("admin action", "action", action, "detail", detail, "ip", entry.IP)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
