package cloudcode

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// catalog mirrors the shape of agy 1.5.3's fetchAvailableModels reply.
const catalog = `{
  "models": {
    "gemini-3.8-flash-high": {
      "maxTokens": 1048576,
      "maxOutputTokens": 65536,
      "modelExperiments": {"experiments": {
        "CASCADE_USE_EXPERIMENT_CHECKPOINTER": {"stringValue": "{\n \"strategy\": \"CHECKPOINT_STRATEGY_SAME_MODEL\",\n \"max_token_limit\": \"256000\",\n \"token_threshold\": \"50000\",\n \"enabled\": true\n}"},
        "retry_model_capacity_exhausted": {"boolValue": true}
      }}
    },
    "tab_flash_lite_preview": {"maxTokens": 16384, "maxOutputTokens": 4096},
    "gemini-4-hydrogen-disabled": {"displayName": "Gemini 4 Hydrogen", "maxTokens": 1048576, "disabled": true, "tagTitle": "Unavailable",
      "supportedMimeTypes": {"image/png": true}}
  },
  "defaultAgentModelId": "gemini-3.8-flash-high",
  "agentModelSorts": [{"displayName": "Recommended", "groups": [{"modelIds": ["gemini-3.8-flash-high", "gemini-4-hydrogen-disabled"]}]}]
}`

func TestAgentModelsKeepsTheRecordsAsSent(t *testing.T) {
	models, err := agentModels([]byte(catalog))
	if err != nil || len(models) != 2 {
		t.Fatalf("models %+v, err %v", models, err)
	}
	flash, hydrogen := models[0], models[1]
	// Before the rewrite: the upstream window, not disabledModelWindow.
	if flash.Slug != "gemini-3.8-flash-high" || flash.Disabled || flash.Fields["maxTokens"] != json.Number("1048576") {
		t.Fatalf("flash %+v", flash)
	}
	if _, ok := flash.Fields["modelExperiments"]; ok {
		t.Fatal("experiments must be left out")
	}
	if hydrogen.Slug != "gemini-4-hydrogen" || !hydrogen.Disabled || hydrogen.Fields["tagTitle"] != "Unavailable" || hydrogen.Fields["supportedMimeTypes"] != nil {
		t.Fatalf("hydrogen %+v", hydrogen)
	}
}

func TestRewriteCatalogDisablesCheckpointer(t *testing.T) {
	body, changed, err := rewriteCatalog([]byte(catalog))
	if err != nil || changed != 1 {
		t.Fatalf("changed %d, err %v", changed, err)
	}
	var got struct {
		Models map[string]struct {
			MaxTokens        int64 `json:"maxTokens"`
			MaxOutputTokens  int64 `json:"maxOutputTokens"`
			ModelExperiments struct {
				Experiments map[string]struct {
					StringValue string `json:"stringValue"`
					BoolValue   *bool  `json:"boolValue"`
				} `json:"experiments"`
			} `json:"modelExperiments"`
		} `json:"models"`
		Default string `json:"defaultAgentModelId"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	flash := got.Models["gemini-3.8-flash-high"]
	if flash.MaxTokens != disabledModelWindow || flash.MaxOutputTokens != 65536 {
		t.Fatalf("flash limits %d/%d", flash.MaxTokens, flash.MaxOutputTokens)
	}
	var config map[string]any
	if err := json.Unmarshal([]byte(flash.ModelExperiments.Experiments[checkpointerPrefix].StringValue), &config); err != nil {
		t.Fatal(err)
	}
	if config["enabled"] != false || config["max_token_limit"] != disabledTokenLimit || config["strategy"] != "CHECKPOINT_STRATEGY_SAME_MODEL" {
		t.Fatalf("checkpointer config %v", config)
	}
	if retry := flash.ModelExperiments.Experiments["retry_model_capacity_exhausted"].BoolValue; retry == nil || !*retry {
		t.Fatal("other experiments must stay")
	}
	if tab := got.Models["tab_flash_lite_preview"]; tab.MaxTokens != 16384 {
		t.Fatalf("a model without checkpointer keeps its window, got %d", tab.MaxTokens)
	}
	if got.Default != "gemini-3.8-flash-high" {
		t.Fatal("unrelated fields must stay")
	}
}

func TestRewriteCatalogWithoutCheckpointerKeepsBytes(t *testing.T) {
	raw := []byte(`{"models":{"m":{"maxTokens":5}}}`)
	body, changed, err := rewriteCatalog(raw)
	if err != nil || changed != 0 || string(body) != string(raw) {
		t.Fatalf("body %s, changed %d, err %v", body, changed, err)
	}
}

func TestRewriteCatalogRejectsInvalidJSON(t *testing.T) {
	if _, _, err := rewriteCatalog([]byte("{")); err == nil {
		t.Fatal("want an error")
	}
}

func TestRegisterTransportConfig(t *testing.T) {
	srv, err := Start("https://example.invalid", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	if _, err := srv.Register("main", nil, nil, nil, nil, nil); err == nil {
		t.Fatal("nil dialer succeeded, want error")
	}

	if _, err := srv.Register("main", (&net.Dialer{}).DialContext, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}

	srv.mu.Lock()
	tr := srv.accounts["main"].transport
	srv.mu.Unlock()

	if tr.Proxy != nil {
		t.Fatal("Proxy is non-nil, want direct in-process DialContext")
	}
	if tr.DialContext == nil {
		t.Fatal("DialContext is nil")
	}
	if !tr.ForceAttemptHTTP2 {
		t.Fatal("ForceAttemptHTTP2 is false")
	}
	if !tr.DisableCompression {
		t.Fatal("DisableCompression is false")
	}
	if tr.IdleConnTimeout != idleConnTimeout || tr.TLSHandshakeTimeout != tlsHandshakeTimeout {
		t.Fatalf("timeouts = idle %v / tls %v, want %v / %v", tr.IdleConnTimeout, tr.TLSHandshakeTimeout, idleConnTimeout, tlsHandshakeTimeout)
	}
	if tr.HTTP2 == nil {
		t.Fatal("HTTP2 config is nil")
	}
	if tr.HTTP2.SendPingTimeout != 0 ||
		tr.HTTP2.PingTimeout != 0 ||
		tr.HTTP2.WriteByteTimeout != http2WriteByteTimeout {
		t.Fatalf("HTTP2 = %+v, want zero ping timeouts and WriteByteTimeout=%v", tr.HTTP2, http2WriteByteTimeout)
	}
}

// TestHTTP2GoAwayRetriesRequestsWithBody verifies that both non-generation
// control POSTs (e.g. loadCodeAssist) and generation POSTs
// (streamGenerateContent) carry Request.GetBody so Go's HTTP/2 transport
// transparently retries them on a new connection when a reused connection
// receives GOAWAY for an unprocessed stream.
func TestHTTP2GoAwayRetriesRequestsWithBody(t *testing.T) {
	sseReply := "data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n"
	cases := []struct {
		name     string
		path     string
		reqBody  string
		respBody string
		genCall  bool
	}{
		{
			name:     "loadCodeAssist",
			path:     "/v1internal:loadCodeAssist",
			reqBody:  `{"metadata":{"ideType":"ANTIGRAVITY"}}`,
			respBody: `{"ok":true}`,
		},
		{
			name:     "streamGenerateContent",
			path:     "/v1internal:streamGenerateContent",
			reqBody:  `{"requestId":"agent/S1/1/x/1","model":"gemini-3.8-flash","request":{"contents":[{"parts":[{"text":"hi"}]}]}}`,
			respBody: sseReply,
			genCall:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runHTTP2GoAwayRetryCase(t, tc.path, tc.reqBody, tc.respBody, tc.genCall)
		})
	}
}

func runHTTP2GoAwayRetryCase(t *testing.T, path, reqBody, respBody string, genCall bool) {
	t.Helper()

	var sawHTTP2On1, sawHTTP2On2 atomic.Bool
	var gotMu sync.Mutex
	var gotPath, gotBody string

	server1 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			sawHTTP2On1.Store(true)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"warmup":true}`)
	}))
	server1.EnableHTTP2 = true
	server1.StartTLS()
	defer server1.Close()

	server2 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			sawHTTP2On2.Store(true)
		}
		raw, _ := io.ReadAll(r.Body)
		gotMu.Lock()
		gotPath, gotBody = r.URL.Path, string(raw)
		gotMu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, respBody)
	}))
	server2.EnableHTTP2 = true
	server2.StartTLS()
	defer server2.Close()

	// Relay for connection #1 so we can hold server1's GOAWAY frame until
	// request #2 has written its request body onto connection #1, then release
	// GOAWAY to force Go's HTTP/2 retry path.
	relayLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var holdServer, watchClient atomic.Bool
	sawGoAway := make(chan struct{}, 1)
	sawClientWrite := make(chan struct{}, 1)
	releaseGoAway := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseGoAway) }) }

	var connsMu sync.Mutex
	var openConns []net.Conn
	trackConn := func(c net.Conn) {
		connsMu.Lock()
		openConns = append(openConns, c)
		connsMu.Unlock()
	}
	t.Cleanup(func() {
		release()
		relayLn.Close()
		connsMu.Lock()
		for _, c := range openConns {
			c.Close()
		}
		connsMu.Unlock()
	})

	server1Addr := server1.Listener.Addr().String()
	server2Addr := server2.Listener.Addr().String()
	go func() {
		client, err := relayLn.Accept()
		if err != nil {
			return
		}
		trackConn(client)
		defer client.Close()
		target, err := net.Dial("tcp", server1Addr)
		if err != nil {
			return
		}
		trackConn(target)
		defer target.Close()

		done := make(chan struct{})
		go func() {
			defer close(done)
			buf := make([]byte, 4096)
			for {
				n, err := client.Read(buf)
				if n > 0 {
					if watchClient.Load() {
						select {
						case sawClientWrite <- struct{}{}:
						default:
						}
					}
					if _, werr := target.Write(buf[:n]); werr != nil {
						return
					}
				}
				if err != nil {
					return
				}
			}
		}()

		buf := make([]byte, 4096)
		for {
			n, err := target.Read(buf)
			if n > 0 {
				chunk := append([]byte(nil), buf[:n]...)
				if holdServer.Load() {
					select {
					case sawGoAway <- struct{}{}:
					default:
					}
					<-releaseGoAway
				}
				if _, werr := client.Write(chunk); werr != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
		<-done
	}()

	srv, err := Start(server1.URL, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	var dialCount atomic.Int32
	relayAddr := relayLn.Addr().String()
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		if dialCount.Add(1) == 1 {
			return (&net.Dialer{}).DialContext(ctx, network, relayAddr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, server2Addr)
	}

	var callMu sync.Mutex
	var reported int
	var reportedErr *CallError
	endpoint, err := srv.Register("main", dial, nil, nil, nil, func(session, model string, err *CallError) bool {
		callMu.Lock()
		reported++
		reportedErr = err
		callMu.Unlock()
		return false
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	srv.accounts["main"].transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	srv.mu.Unlock()

	doPost := func(reqPath, body string) (int, string) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+reqPath, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s failed: %v", reqPath, err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read %s body: %v", reqPath, err)
		}
		return resp.StatusCode, string(raw)
	}

	// 1. Warm the HTTP/2 connection to server1 (stream 1).
	if status, _ := doPost("/v1internal:loadCodeAssist", `{"warmup":true}`); status != http.StatusOK {
		t.Fatalf("warmup status = %d, want 200", status)
	}
	if !sawHTTP2On1.Load() {
		t.Fatal("server1 did not negotiate HTTP/2")
	}

	// 2. Hold server1's outbound frames and trigger graceful shutdown so
	// server1 emits a real HTTP/2 GOAWAY(LastStreamID=1) frame.
	holdServer.Store(true)
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server1.Config.Shutdown(ctx)
	}()
	select {
	case <-sawGoAway:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for server1 GOAWAY frame")
	}

	// 3. Issue request #2 onto the pooled connection so its headers and body
	// are written before the held GOAWAY reaches the transport.
	watchClient.Store(true)
	type result struct {
		status int
		body   string
	}
	resCh := make(chan result, 1)
	go func() {
		status, body := doPost(path, reqBody)
		resCh <- result{status: status, body: body}
	}()
	select {
	case <-sawClientWrite:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for request #2 bytes on connection #1")
	}

	// 4. Release GOAWAY; Go must rewind via Request.GetBody and retry on server2.
	release()
	res := <-resCh
	<-shutdownDone

	if res.status != http.StatusOK || res.body != respBody {
		t.Fatalf("retried response = %d %q, want 200 %q", res.status, res.body, respBody)
	}
	if got := dialCount.Load(); got != 2 {
		t.Fatalf("dialCount = %d, want 2", got)
	}
	if !sawHTTP2On2.Load() {
		t.Fatal("server2 did not negotiate HTTP/2")
	}
	gotMu.Lock()
	defer gotMu.Unlock()
	if gotPath != path || gotBody != reqBody {
		t.Fatalf("server2 saw %s %q, want %s %q", gotPath, gotBody, path, reqBody)
	}
	if genCall {
		callMu.Lock()
		defer callMu.Unlock()
		if reported != 1 || reportedErr != nil {
			t.Fatalf("generation call report = count %d err %+v, want 1 nil", reported, reportedErr)
		}
	}
}

func TestBufferReplayableBodyOversizedStreamsWithoutGetBody(t *testing.T) {
	payload := bytes.Repeat([]byte("a"), maxReplayableBody+128)
	req := httptest.NewRequest(http.MethodPost, "http://example.local/v1internal:loadCodeAssist", bytes.NewReader(payload))
	req.ContentLength = -1 // chunked: unknown length until read
	req.GetBody = nil

	if err := bufferReplayableBody(req); err != nil {
		t.Fatalf("bufferReplayableBody: %v", err)
	}
	if req.GetBody != nil {
		t.Fatal("oversized body unexpectedly set GetBody")
	}
	got, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read streamed body: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("streamed body len = %d, want %d", len(got), len(payload))
	}
}

// TestAcceptEncodingPassthroughAndGzippedCatalogRewrite verifies that cloudcode
// preserves agy's Accept-Encoding header verbatim (including its absence) while
// decoding gzipped fetchAvailableModels responses for checkpointer rewriting.
func TestAcceptEncodingPassthroughAndGzippedCatalogRewrite(t *testing.T) {
	var gzCatalog bytes.Buffer
	zw := gzip.NewWriter(&gzCatalog)
	if _, err := io.WriteString(zw, catalog); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var seenEncodings []string
	var badGzip atomic.Bool
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenEncodings = append(seenEncodings, r.Header.Get("Accept-Encoding"))
		mu.Unlock()
		switch r.URL.Path {
		case catalogSuffix:
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			if badGzip.Load() {
				_, _ = io.WriteString(w, "not valid gzip")
				return
			}
			_, _ = w.Write(gzCatalog.Bytes())
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"ok":true}`)
		}
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()

	srv, err := Start(upstream.URL, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	upstreamAddr := upstream.Listener.Addr().String()
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, upstreamAddr)
	}
	endpoint, err := srv.Register("main", dial, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	srv.accounts["main"].transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	srv.mu.Unlock()

	rawClient := &http.Client{Transport: &http.Transport{DisableCompression: true}}

	// 1. fetchAvailableModels with Accept-Encoding: gzip must pass gzip
	// upstream, decompress + rewrite the catalog, and drop Content-Encoding.
	req1, err := http.NewRequest(http.MethodPost, endpoint+catalogSuffix, strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req1.Header.Set("Accept-Encoding", "gzip")
	resp1, err := rawClient.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	body1, err := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("catalog status = %d, want 200", resp1.StatusCode)
	}
	if enc := resp1.Header.Get("Content-Encoding"); enc != "" {
		t.Fatalf("rewritten catalog Content-Encoding = %q, want empty", enc)
	}
	if !strings.Contains(string(body1), `\"enabled\":false`) && !strings.Contains(string(body1), `"enabled":false`) {
		t.Fatalf("rewritten catalog missing disabled checkpointer: %s", body1)
	}
	if got := srv.AgentModels("main"); len(got) != 2 {
		t.Fatalf("AgentModels = %+v, want 2 models", got)
	}

	// 2. Request with no Accept-Encoding must arrive upstream without
	// cloudcode injecting Accept-Encoding: gzip.
	req2, err := http.NewRequest(http.MethodPost, endpoint+"/v1internal:loadCodeAssist", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp2, err := rawClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("loadCodeAssist status = %d, want 200", resp2.StatusCode)
	}

	// 3. Corrupt gzip catalog must fail with 502 rather than pass through.
	badGzip.Store(true)
	req3, err := http.NewRequest(http.MethodPost, endpoint+catalogSuffix, strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req3.Header.Set("Accept-Encoding", "gzip")
	resp3, err := rawClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusBadGateway {
		t.Fatalf("corrupt gzip catalog status = %d, want 502", resp3.StatusCode)
	}

	mu.Lock()
	defer mu.Unlock()
	wantEncodings := []string{"gzip", "", "gzip"}
	if len(seenEncodings) != len(wantEncodings) {
		t.Fatalf("seenEncodings = %q, want %q", seenEncodings, wantEncodings)
	}
	for i := range wantEncodings {
		if seenEncodings[i] != wantEncodings[i] {
			t.Fatalf("seenEncodings[%d] = %q, want %q (all=%q)", i, seenEncodings[i], wantEncodings[i], seenEncodings)
		}
	}
}
