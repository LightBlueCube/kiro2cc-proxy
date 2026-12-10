// Package cloudcode is the loopback reverse proxy for agy's Cloud Code
// API. Each account's agy runs with --cloud_code_endpoint pointing at its
// own path prefix here; the proxy dials the real endpoint through the
// account's injected egress dialer, so routing and traffic stats stay in
// egress without an extra loopback TCP hop.
//
//	agy ──http──▶ 127.0.0.1:port/<account>/v1internal:… ──DialFunc──▶ egress ──▶ daily-cloudcode-pa.googleapis.com
//
// Only the model catalog (fetchAvailableModels) is rewritten: agy's
// checkpointer experiments are disabled and the window of models that have
// them raised, so agy neither summarizes ("auto-compacts") a long
// conversation nor drops its oldest history. Everything else, generation
// streams included, passes through unchanged; refusals of accounts that
// need verifying are read on the way for Google's link (verify.go), and
// each generation call's outcome for the session it serves (calls.go).
package cloudcode

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DialFunc opens an outbound TCP connection for an account's Cloud Code traffic.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// DefaultUpstream is the endpoint agy 1.5.3 uses without the flag.
const DefaultUpstream = "https://daily-cloudcode-pa.googleapis.com"

// Catalog rewrite: disable checkpointer experiments and raise model windows.
const (
	catalogSuffix      = "/v1internal:fetchAvailableModels"
	checkpointerPrefix = "CASCADE_USE_EXPERIMENT_CHECKPOINTER"
	// disabledTokenLimit and disabledModelWindow keep a checkpointer that
	// ignores enabled=false from ever triggering.
	disabledTokenLimit  = "2147483647"
	disabledModelWindow = 1_000_000_000
	maxCatalogBytes     = 16 << 20
)

const (
	readHeaderTimeout     = 30 * time.Second
	idleConnTimeout       = 90 * time.Second
	tlsHandshakeTimeout   = 15 * time.Second
	http2WriteByteTimeout = 15 * time.Second
	// maxReplayableBody caps buffering non-generation request bodies so Go's
	// HTTP/2 transport can retry unprocessed streams after GOAWAY or
	// REFUSED_STREAM via Request.GetBody.
	maxReplayableBody = 1 << 20
)

// Server is the proxy shared by all accounts.
type Server struct {
	log      *slog.Logger
	upstream *url.URL
	listener net.Listener
	http     *http.Server

	// capture records generation calls; nil while recording is off.
	capture atomic.Pointer[Capture]

	mu       sync.Mutex
	accounts map[string]*accountProxy
	// agentModels is each account's last upstream catalog, by account.
	agentModels map[string][]AgentModel
	// refused maps an account's paths Google refused for a missing
	// verification to the link it gave.
	refused map[string]map[string]string
}

// AgentModel is one agent model of an account's upstream catalog, as
// Google sent it, before the rewrite.
type AgentModel struct {
	// Slug is the catalog key ("gemini-3.8-flash-high"); a disabled
	// model's lacks the "-disabled" suffix the catalog gives it.
	Slug     string
	Disabled bool
	// Fields is the model's record without its experiment configuration
	// and MIME type list.
	Fields map[string]any
}

// Record fields left out of AgentModel.Fields: long, and about agy's
// internals rather than the model.
var omittedFields = []string{"modelExperiments", "modelExperimentIds", "supportedMimeTypes"}

const disabledSuffix = "-disabled"

type accountProxy struct {
	log                   *slog.Logger
	proxy                 *httputil.ReverseProxy
	transport             *http.Transport
	onVerification        VerificationFunc
	onLocationUnsupported LocationUnsupportedFunc
	onAccountDisabled     AccountDisabledFunc
	onModelCall           ModelCallFunc

	mu sync.Mutex
	// stopped maps the sessions whose generation calls are refused to when
	// they were stopped.
	stopped map[string]time.Time
}

// Start listens on a loopback port and forwards to upstream.
func Start(upstream string, log *slog.Logger) (*Server, error) {
	target, err := url.Parse(upstream)
	if err != nil || target.Scheme != "https" || target.Host == "" {
		return nil, fmt.Errorf("cloud code upstream %q: want an https:// URL", upstream)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("cloud code proxy: %w", err)
	}
	s := &Server{log: log, upstream: target, listener: listener, accounts: map[string]*accountProxy{}, agentModels: map[string][]AgentModel{},
		refused: map[string]map[string]string{}}
	s.http = &http.Server{Handler: s, ReadHeaderTimeout: readHeaderTimeout}
	go func() {
		if err := s.http.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			log.Error("cloud code proxy stopped", "err", err)
		}
	}()
	return s, nil
}

// Close stops the proxy; requests in flight fail.
func (s *Server) Close() error { return s.http.Close() }

// Register routes the account's Cloud Code traffic through dial and returns
// the endpoint its agy must use. A nil dial is rejected so traffic cannot
// silently bypass egress routing. onVerification learns whether Google wants
// the account verified; onLocationUnsupported learns when Google rejects a
// call for the account's exit location; onAccountDisabled learns when Google
// bans the account; onModelCall learns how each generation call went and may
// stop a session.
func (s *Server) Register(name string, dial DialFunc, onVerification VerificationFunc, onLocationUnsupported LocationUnsupportedFunc, onAccountDisabled AccountDisabledFunc, onModelCall ModelCallFunc) (string, error) {
	if dial == nil {
		return "", fmt.Errorf("egress dialer for %s is nil", name)
	}
	transport := &http.Transport{
		DialContext:         dial,
		ForceAttemptHTTP2:   true,
		DisableCompression:  true,
		IdleConnTimeout:     idleConnTimeout,
		TLSHandshakeTimeout: tlsHandshakeTimeout,
		HTTP2: &http.HTTP2Config{
			WriteByteTimeout: http2WriteByteTimeout,
		},
	}
	prefix := "/" + name
	ap := &accountProxy{
		log:                   s.log,
		transport:             transport,
		onVerification:        onVerification,
		onLocationUnsupported: onLocationUnsupported,
		onAccountDisabled:     onAccountDisabled,
		onModelCall:           onModelCall,
		stopped:               map[string]time.Time{},
	}
	ap.proxy = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Path = strings.TrimPrefix(r.In.URL.Path, prefix)
			r.Out.URL.RawPath = ""
			r.SetURL(s.upstream)
		},
		Transport: transport,
		// Generation responses are server-sent events.
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			s.watchVerification(name, resp)
			ap.watchUnsupportedLocation(resp)
			ap.watchAccountDisabled(resp)
			ap.watchModelCall(resp)
			recordResponse(resp)
			if !isCatalog(resp.Request) || resp.StatusCode != http.StatusOK {
				return nil
			}
			return s.rewriteCatalog(name, resp)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() != nil {
				return
			}
			s.log.Error("cloud code request failed", "account", name, "path", r.URL.Path, "err", err)
			if c := callOf(r); c.session != "" {
				ap.report(c, &CallError{Code: http.StatusBadGateway, Message: "upstream request failed", Request: c.request})
			}
			if c := callOf(r); c.capture != nil {
				c.capture.finish(http.StatusBadGateway, nil, false)
			}
			http.Error(w, "Cloud Code upstream request failed", http.StatusBadGateway)
		},
	}
	s.mu.Lock()
	old := s.accounts[name]
	s.accounts[name] = ap
	s.mu.Unlock()
	if old != nil {
		old.transport.CloseIdleConnections()
	}
	return "http://" + s.listener.Addr().String() + prefix, nil
}

// Forget stops routing the account.
func (s *Server) Forget(name string) {
	s.mu.Lock()
	ap := s.accounts[name]
	delete(s.accounts, name)
	delete(s.agentModels, name)
	delete(s.refused, name)
	s.mu.Unlock()
	if ap != nil {
		ap.transport.CloseIdleConnections()
	}
}

// AgentModels is the account's agent models from the catalog its agy
// fetched last, in the catalog's order; nil before agy fetched one.
func (s *Server) AgentModels(name string) []AgentModel {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.agentModels[name]
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	s.mu.Lock()
	ap := s.accounts[name]
	s.mu.Unlock()
	if ap == nil {
		http.Error(w, "unknown account", http.StatusNotFound)
		return
	}
	if isGeneration(r) {
		tagged, err := s.withSession(name, r)
		if err != nil {
			s.log.Warn("generation call unreadable", "account", name, "err", err)
			http.Error(w, "request body unreadable", http.StatusBadRequest)
			return
		}
		r = tagged
		if c := callOf(r); c.session != "" {
			if ap.isStopped(c.session) {
				s.log.Warn("generation call refused: its session was stopped", "account", name, "session", c.session)
				http.Error(w, "this session was stopped by risk control", http.StatusForbidden)
				return
			}
			if len(c.nativeTools) > 0 {
				s.log.Error("generation call refused: agy fell back to default agent", "account", name, "session", c.session, "tools", c.nativeTools)
				ap.report(c, &CallError{Code: http.StatusBadGateway, Message: "upstream request failed", Request: c.request})
				if c.capture != nil {
					c.capture.finish(http.StatusBadGateway, nil, false)
				}
				http.Error(w, "upstream request failed", http.StatusBadGateway)
				return
			}
		}
	} else if err := bufferReplayableBody(r); err != nil {
		if r.Context().Err() == nil {
			s.log.Warn("cloud code request unreadable", "account", name, "path", r.URL.Path, "err", err)
			http.Error(w, "request body unreadable", http.StatusBadRequest)
		}
		return
	}
	ap.proxy.ServeHTTP(w, r)
}

// setReplayableBody attaches raw as both Body and GetBody so Go's HTTP/2
// transport can retry the request if the server rejects it unprocessed with
// GOAWAY or REFUSED_STREAM.
func setReplayableBody(r *http.Request, raw []byte) {
	r.ContentLength = int64(len(raw))
	r.TransferEncoding = nil
	if len(raw) == 0 {
		r.Body = http.NoBody
		r.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(raw)), nil
	}
}

// bufferReplayableBody buffers small non-generation request bodies up to
// maxReplayableBody so HTTP/2 GOAWAY retries work; oversized bodies stay
// streamed without GetBody.
func bufferReplayableBody(r *http.Request) error {
	if r.Body == nil || r.Body == http.NoBody || r.GetBody != nil {
		return nil
	}
	if r.ContentLength > maxReplayableBody {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxReplayableBody+1))
	if err != nil {
		return err
	}
	if len(raw) > maxReplayableBody {
		orig := r.Body
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(raw), orig), orig}
		return nil
	}
	r.Body.Close()
	setReplayableBody(r, raw)
	return nil
}

func isCatalog(r *http.Request) bool {
	return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, catalogSuffix)
}

// rewriteCatalog replaces the catalog body with its rewritten form. An
// unreadable catalog fails the request: passing it through would let agy
// compact conversations.
func (s *Server) rewriteCatalog(account string, resp *http.Response) error {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
	resp.Body.Close()
	if err != nil {
		return fmt.Errorf("read model catalog: %w", err)
	}
	if len(raw) > maxCatalogBytes {
		return fmt.Errorf("model catalog exceeds %d bytes", maxCatalogBytes)
	}
	encoding := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	switch encoding {
	case "", "identity":
	case "gzip":
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return fmt.Errorf("gunzip model catalog: %w", err)
		}
		unzipped, err := io.ReadAll(io.LimitReader(zr, maxCatalogBytes+1))
		_ = zr.Close()
		if err != nil {
			return fmt.Errorf("gunzip model catalog: %w", err)
		}
		if len(unzipped) > maxCatalogBytes {
			return fmt.Errorf("decompressed model catalog exceeds %d bytes", maxCatalogBytes)
		}
		raw = unzipped
	default:
		return fmt.Errorf("model catalog arrived with Content-Encoding %q", encoding)
	}
	// The admin page shows the catalog; an unreadable one is only logged
	// here, rewriteCatalog decides whether agy gets it.
	if models, err := agentModels(raw); err != nil {
		s.log.Warn("model catalog not kept for the admin page", "account", account, "err", err)
	} else {
		s.mu.Lock()
		s.agentModels[account] = models
		s.mu.Unlock()
	}
	body, changed, err := rewriteCatalog(raw)
	if err != nil {
		return fmt.Errorf("rewrite model catalog: %w", err)
	}
	if changed == 0 {
		s.log.Warn("model catalog has no checkpointer configuration to disable", "account", account)
	} else {
		s.log.Debug("model catalog rewritten", "account", account, "checkpointer_configs", changed)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Del("Content-Encoding")
	resp.Header.Set("Content-Length", fmt.Sprint(len(body)))
	return nil
}

// agentModels reads the agent models from a catalog: the models
// agentModelSorts lists, in its order (agy 1.5.3 offers the enabled ones
// over ACP).
func agentModels(raw []byte) ([]AgentModel, error) {
	var catalog struct {
		Models          map[string]map[string]any `json:"models"`
		AgentModelSorts []struct {
			Groups []struct {
				ModelIDs []string `json:"modelIds"`
			} `json:"groups"`
		} `json:"agentModelSorts"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&catalog); err != nil {
		return nil, err
	}
	out := []AgentModel{}
	seen := map[string]bool{}
	for _, sort := range catalog.AgentModelSorts {
		for _, group := range sort.Groups {
			for _, key := range group.ModelIDs {
				record, ok := catalog.Models[key]
				if !ok || seen[key] {
					continue
				}
				seen[key] = true
				fields := maps.Clone(record)
				for _, name := range omittedFields {
					delete(fields, name)
				}
				disabled := record["disabled"] == true
				slug := key
				if disabled {
					slug = strings.TrimSuffix(key, disabledSuffix)
				}
				out = append(out, AgentModel{Slug: slug, Disabled: disabled, Fields: fields})
			}
		}
	}
	return out, nil
}

// rewriteCatalog disables every checkpointer experiment and raises
// maxTokens of the records carrying one. It returns the new body and the
// number of experiment configurations changed.
func rewriteCatalog(raw []byte) ([]byte, int, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var payload any
	if err := decoder.Decode(&payload); err != nil {
		return nil, 0, err
	}
	changed := visit(payload)
	if changed == 0 {
		return raw, 0, nil
	}
	body, err := json.Marshal(payload)
	return body, changed, err
}

func visit(node any) int {
	changed := 0
	switch node := node.(type) {
	case []any:
		for _, v := range node {
			changed += visit(v)
		}
	case map[string]any:
		if hasCheckpointer(node["modelExperiments"]) {
			for _, key := range []string{"maxTokens", "max_tokens"} {
				if _, ok := node[key].(json.Number); ok {
					node[key] = json.Number(fmt.Sprint(disabledModelWindow))
				}
			}
		}
		for key, value := range node {
			if !strings.HasPrefix(key, checkpointerPrefix) {
				changed += visit(value)
				continue
			}
			if rewritten, ok := disableExperiment(value); ok {
				node[key] = rewritten
				changed++
			}
		}
	}
	return changed
}

func hasCheckpointer(modelExperiments any) bool {
	wrapper, _ := modelExperiments.(map[string]any)
	experiments, _ := wrapper["experiments"].(map[string]any)
	for key := range experiments {
		if strings.HasPrefix(key, checkpointerPrefix) {
			return true
		}
	}
	return false
}

// disableExperiment handles the shapes an experiment value takes: a JSON
// config object, that object encoded as a string, or a {stringValue}
// wrapper around the string.
func disableExperiment(value any) (any, bool) {
	switch value := value.(type) {
	case string:
		var config map[string]any
		decoder := json.NewDecoder(strings.NewReader(value))
		decoder.UseNumber()
		if decoder.Decode(&config) != nil || config == nil || !disableConfig(config) {
			return value, false
		}
		encoded, err := json.Marshal(config)
		if err != nil {
			return value, false
		}
		return string(encoded), true
	case map[string]any:
		for _, key := range []string{"stringValue", "string_value"} {
			if inner, ok := value[key].(string); ok {
				rewritten, changed := disableExperiment(inner)
				value[key] = rewritten
				return value, changed
			}
		}
		return value, disableConfig(value)
	}
	return value, false
}

func disableConfig(config map[string]any) bool {
	changed := false
	if config["enabled"] != false {
		config["enabled"] = false
		changed = true
	}
	if config["max_token_limit"] != disabledTokenLimit {
		config["max_token_limit"] = disabledTokenLimit
		changed = true
	}
	return changed
}
