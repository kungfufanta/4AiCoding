package llm

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// reqLog records the requests a test server received.
type reqLog struct {
	mu      sync.Mutex
	bodies  []string
	methods []string
}

func (l *reqLog) add(method string, body []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.methods = append(l.methods, method)
	l.bodies = append(l.bodies, string(body))
}

func (l *reqLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.bodies)
}

func (l *reqLog) allStreamed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, b := range l.bodies {
		if !strings.Contains(b, `"stream":true`) {
			return false
		}
	}
	return true
}

// webhubStub mimics the stream-only WebHub: POST chat/completions
// streams a text answer and silently drops the tools field; anything
// else (GET /models, a non-stream POST) is a 404/400.
func webhubStub(t *testing.T, log *reqLog, streamBody string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		log.add(r.Method, raw)
		if r.Method != http.MethodPost || !strings.Contains(string(raw), `"stream":true`) {
			http.Error(w, `{"error":{"message":"stream must be true"}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(streamBody))
	}))
}

// fullProviderStub mimics a complete OpenAI-compatible provider:
// non-stream JSON answers, /models list, and — when forceTool is
// set in the request — native streamed tool_calls for ok_ping.
func fullProviderStub(t *testing.T, log *reqLog, probeCalls bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		log.add(r.Method, raw)
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-test"}]}`))
		case strings.Contains(string(raw), `"stream":true`):
			w.Header().Set("Content-Type", "text/event-stream")
			if probeCalls && strings.Contains(string(raw), `"tools"`) {
				_, _ = w.Write([]byte(
					`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"ok_ping","arguments":""}}]}}]}` + "\n\n" +
						`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}"}}]}}]}` + "\n\n" +
						`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" +
						"data: [DONE]\n\n"))
				return
			}
			_, _ = w.Write([]byte(
				`data: {"choices":[{"delta":{"content":"ok"}}]}` + "\n\n" +
					`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
					"data: [DONE]\n\n"))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model":"gpt-test","choices":[{"message":{"content":"ok"}}]}`))
		}
	}))
}

// TestTestWebhubGoesStraightToStream — flavor webhub never sends the
// doomed non-stream call: every request the hub sees is streamed, and
// the tools probe over the same stream answers text-only →
// supports_tools=false (issue #110).
func TestTestWebhubGoesStraightToStream(t *testing.T) {
	var log reqLog
	srv := webhubStub(t, &log,
		`data: {"choices":[{"delta":{"content":"ok"}}]}`+"\n\n"+`data: [DONE]`+"\n\n")
	defer srv.Close()
	c := &Client{BaseURL: srv.URL + "/v1", Flavor: "webhub"}
	res := c.Test(context.Background(), "glm-4.6")
	if !res.OK || res.Reply != "ok" {
		t.Fatalf("Test = %+v, want OK reply ok", res)
	}
	if log.count() != 2 {
		t.Fatalf("requests = %d, want 2 (test prompt + tools probe)", log.count())
	}
	if !log.allStreamed() {
		t.Fatalf("a non-streamed request reached the stream-only hub")
	}
	if res.SupportsTools == nil || *res.SupportsTools {
		t.Fatalf("SupportsTools = %v, want false (hub strips tools)", res.SupportsTools)
	}
}

// TestTestFullProviderReportsTools — a complete OpenAI-compatible
// provider keeps its non-stream test call, and the probe sees the
// native tool_calls it forced → supports_tools=true (issue #110).
func TestTestFullProviderReportsTools(t *testing.T) {
	var log reqLog
	srv := fullProviderStub(t, &log, true)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL + "/v1"}
	res := c.Test(context.Background(), "gpt-test")
	if !res.OK || res.Reply != "ok" || res.Model != "gpt-test" {
		t.Fatalf("Test = %+v, want OK reply ok model gpt-test", res)
	}
	if res.SupportsTools == nil || !*res.SupportsTools {
		t.Fatalf("SupportsTools = %v, want true", res.SupportsTools)
	}
	// Request 1 is the non-stream test prompt, request 2 the streamed
	// probe — the full provider must not change behavior.
	if log.count() != 2 || log.allStreamed() {
		t.Fatalf("requests = %v, want [non-stream, stream]", log.methods)
	}
	if !strings.Contains(log.bodies[1], `"tool_choice"`) {
		t.Fatalf("probe request lacks tool_choice: %s", log.bodies[1])
	}
}

// TestTestFullProviderProbeTextOnly — the provider honors the request
// but the model answers text anyway: the probe reports false while
// the test itself still passes (best-effort, issue #110).
func TestTestFullProviderProbeTextOnly(t *testing.T) {
	var log reqLog
	srv := fullProviderStub(t, &log, false)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL + "/v1"}
	res := c.Test(context.Background(), "gpt-test")
	if !res.OK {
		t.Fatalf("Test = %+v, want OK", res)
	}
	if res.SupportsTools == nil || *res.SupportsTools {
		t.Fatalf("SupportsTools = %v, want false", res.SupportsTools)
	}
}

// TestTestProbeErrorLeavesUnknown — when the probe cannot run (the
// provider 500s the streamed probe), the test still passes and
// supports_tools stays unset so the stored flag is kept (issue #110).
func TestTestProbeErrorLeavesUnknown(t *testing.T) {
	var probeCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), `"stream":true`) && strings.Contains(string(raw), `"tools"`) {
			probeCalls++
			http.Error(w, `{"error":{"message":"boom"}}`, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"gpt-test","choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL + "/v1", RetryBackoff: []time.Duration{}}
	res := c.Test(context.Background(), "gpt-test")
	if !res.OK {
		t.Fatalf("Test = %+v, want OK (probe failure is best-effort)", res)
	}
	if res.SupportsTools != nil {
		t.Fatalf("SupportsTools = %v, want nil (probe unknown)", res.SupportsTools)
	}
	if probeCalls != 1 {
		t.Fatalf("probe attempts = %d, want 1 (no retry storm)", probeCalls)
	}
}

// TestProbeToolsRejectedBy400 — a provider that rejects the tools
// field outright (400 blaming tools) probes as supports_tools=false
// (issue #110).
func TestProbeToolsRejectedBy400(t *testing.T) {
	var log reqLog
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		log.add(r.Method, raw)
		if strings.Contains(string(raw), `"tools"`) {
			http.Error(w, `{"error":{"message":"tools are not accepted"}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"gpt-test","choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL + "/v1"}
	res := c.Test(context.Background(), "gpt-test")
	if !res.OK {
		t.Fatalf("Test = %+v, want OK", res)
	}
	if res.SupportsTools == nil || *res.SupportsTools {
		t.Fatalf("SupportsTools = %v, want false (provider rejects tools)", res.SupportsTools)
	}
}
