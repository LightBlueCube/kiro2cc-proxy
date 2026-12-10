package cloudcode

import (
	"bufio"
	"context"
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

	if _, err := srv.Register("main", "http://127.0.0.1:1", nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}

	srv.mu.Lock()
	tr := srv.accounts["main"].transport
	srv.mu.Unlock()

	if tr.DialContext == nil {
		t.Fatal("DialContext is nil")
	}
	if !tr.ForceAttemptHTTP2 {
		t.Fatal("ForceAttemptHTTP2 is false")
	}
	if tr.IdleConnTimeout != idleConnTimeout || tr.TLSHandshakeTimeout != tlsHandshakeTimeout {
		t.Fatalf("timeouts = idle %v / tls %v, want %v / %v", tr.IdleConnTimeout, tr.TLSHandshakeTimeout, idleConnTimeout, tlsHandshakeTimeout)
	}
	if tr.HTTP2 == nil {
		t.Fatal("HTTP2 config is nil")
	}
	if tr.HTTP2.SendPingTimeout != http2SendPingTimeout ||
		tr.HTTP2.PingTimeout != http2PingTimeout ||
		tr.HTTP2.WriteByteTimeout != http2WriteByteTimeout {
		t.Fatalf("HTTP2 = %+v", tr.HTTP2)
	}
}

// TestHTTP2PingRecoversFromBlackholedTunnel verifies that a silently dropped
// tunnel behind a loopback CONNECT proxy is detected by HTTP/2 PING and
// replaced with a fresh connection rather than hanging subsequent requests.
func TestHTTP2PingRecoversFromBlackholedTunnel(t *testing.T) {
	var sawHTTP2 atomic.Bool
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			sawHTTP2.Store(true)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()

	// Local CONNECT proxy whose first tunnel can be switched to silently drop
	// traffic while leaving both TCP sockets open.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var blackholeFirst atomic.Bool
	var tunnelCount atomic.Int32
	var connsMu sync.Mutex
	var openConns []net.Conn
	trackConn := func(c net.Conn) {
		connsMu.Lock()
		openConns = append(openConns, c)
		connsMu.Unlock()
	}
	t.Cleanup(func() {
		ln.Close()
		connsMu.Lock()
		for _, c := range openConns {
			c.Close()
		}
		connsMu.Unlock()
	})

	forward := func(dst, src net.Conn, drop *atomic.Bool) {
		buf := make([]byte, 4096)
		for {
			n, err := src.Read(buf)
			if n > 0 && (drop == nil || !drop.Load()) {
				if _, werr := dst.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}

	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			trackConn(client)
			go func() {
				defer client.Close()
				br := bufio.NewReader(client)
				req, err := http.ReadRequest(br)
				if err != nil || req.Method != http.MethodConnect {
					return
				}
				target, err := net.Dial("tcp", req.Host)
				if err != nil {
					return
				}
				trackConn(target)
				defer target.Close()
				if _, err := io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
					return
				}
				var drop *atomic.Bool
				if tunnelCount.Add(1) == 1 {
					drop = &blackholeFirst
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					buf := make([]byte, 4096)
					for {
						n, err := br.Read(buf)
						if n > 0 && (drop == nil || !drop.Load()) {
							if _, werr := target.Write(buf[:n]); werr != nil {
								return
							}
						}
						if err != nil {
							return
						}
					}
				}()
				forward(client, target, drop)
				<-done
			}()
		}
	}()

	srv, err := Start(upstream.URL, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	endpoint, err := srv.Register("main", "http://"+ln.Addr().String(), nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	tr := srv.accounts["main"].transport
	tr.TLSClientConfig = upstream.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tr.HTTP2.SendPingTimeout = 80 * time.Millisecond
	tr.HTTP2.PingTimeout = 80 * time.Millisecond
	srv.mu.Unlock()

	doPost := func() int {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/v1internal:loadCodeAssist", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST failed: %v", err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}

	if status := doPost(); status != http.StatusOK {
		t.Fatalf("first request status = %d, want 200", status)
	}
	if !sawHTTP2.Load() {
		t.Fatal("upstream did not negotiate HTTP/2")
	}

	// Silently blackhole the pooled HTTP/2 tunnel.
	blackholeFirst.Store(true)

	// Next request must not hang: it either fails fast with 502 when PING times
	// out mid-flight, or succeeds immediately if an idle PING already evicted
	// the dead connection.
	status2 := doPost()
	if status2 != http.StatusBadGateway && status2 != http.StatusOK {
		t.Fatalf("second request status = %d, want 502 or 200", status2)
	}

	// Subsequent request must recover over a fresh tunnel.
	if status3 := doPost(); status3 != http.StatusOK {
		t.Fatalf("third request status = %d, want 200", status3)
	}
	if got := tunnelCount.Load(); got < 2 {
		t.Fatalf("tunnelCount = %d, want >= 2 after dead HTTP/2 tunnel recovery", got)
	}
}
