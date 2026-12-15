package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/teemow/inboxfewer/internal/instrumentation"
)

func TestResponseWriterStreaming(t *testing.T) {
	t.Run("forwards Flush and commits the header", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		rw := newResponseWriter(recorder)

		flusher, ok := any(rw).(http.Flusher)
		if !ok {
			t.Fatal("responseWriter does not implement http.Flusher")
		}
		flusher.Flush()

		if !recorder.Flushed {
			t.Error("Flush was not forwarded to the underlying writer")
		}
		if !rw.headerWritten || rw.statusCode != http.StatusOK {
			t.Errorf("headerWritten = %v, statusCode = %d, want true, %d", rw.headerWritten, rw.statusCode, http.StatusOK)
		}
	})

	t.Run("Unwrap returns the underlying writer", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		rw := newResponseWriter(recorder)

		if rw.Unwrap() != recorder {
			t.Error("Unwrap did not return the underlying writer")
		}
	})
}

// TestMCPListenStreamThroughMiddleware sends a subscriptions/listen request
// (MCP 2026-07-28), as muster does on every connection, through the
// wrappers that sit in front of mcp-go on /mcp. mcp-go only streams when its
// writer implements http.Flusher; a wrapper that hides it turns every listen
// into HTTP 500 "Streaming unsupported" (teemow/inboxfewer#401).
func TestMCPListenStreamThroughMiddleware(t *testing.T) {
	metrics, err := instrumentation.NewMetrics(noop.NewMeterProvider().Meter("test"), false)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	s := &OAuthHTTPServer{metrics: metrics}

	mcpSrv := mcpserver.NewMCPServer("inboxfewer", "test", mcpserver.WithToolCapabilities(true))
	handler := s.instrumentationMiddleware(s.oauthInstrumentationWrapper(mcpserver.NewStreamableHTTPServer(mcpSrv)))
	httpServer := httptest.NewServer(handler)
	t.Cleanup(httpServer.Close)

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  mcp.MethodSubscriptionsListen,
		"params": map[string]any{
			"notifications": map[string]any{"toolsListChanged": true},
			"_meta": map[string]any{
				mcp.MetaKeyProtocolVersion:    mcp.ProtocolVersion20260728,
				mcp.MetaKeyClientInfo:         map[string]any{"name": "test-client", "version": "1.0.0"},
				mcp.MetaKeyClientCapabilities: map[string]any{},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, httpServer.URL, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
	req.Header.Set(mcp.HeaderMethod, string(mcp.MethodSubscriptionsListen))

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("subscriptions/listen was not answered: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		var errBody bytes.Buffer
		_, _ = errBody.ReadFrom(resp.Body)
		t.Fatalf("status = %d, want %d; body: %s", resp.StatusCode, http.StatusOK, strings.TrimSpace(errBody.String()))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	// The stream stays open; its first event must be the acknowledgement,
	// delivered while the request is still running.
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		if data, ok := strings.CutPrefix(scanner.Text(), "data: "); ok {
			if !strings.Contains(data, mcp.MethodNotificationSubscriptionsAcknowledged) {
				t.Fatalf("first event = %s, want %s", data, mcp.MethodNotificationSubscriptionsAcknowledged)
			}
			return
		}
	}
	t.Fatalf("stream ended without an acknowledgement: %v", scanner.Err())
}

// TestInstrumentationMiddlewareListenStreams checks that listen streams are
// counted as requests but stay out of the latency histogram. Behind the
// gateway each of muster's subscriptions/listen streams lasted the gateway's
// 300s request timeout, and the chart's InboxfewerHighLatency fired on a P95
// held at the top bucket.
func TestInstrumentationMiddlewareListenStreams(t *testing.T) {
	tests := []struct {
		name      string
		method    string
		accept    string
		mcpMethod string
		latency   bool
	}{
		{"subscriptions/listen", http.MethodPost, "application/json, text/event-stream", string(mcp.MethodSubscriptionsListen), false},
		{"GET SSE listener", http.MethodGet, "text/event-stream", "", false},
		{"tools/call", http.MethodPost, "application/json, text/event-stream", string(mcp.MethodToolsCall), true},
		{"POST without Mcp-Method", http.MethodPost, "application/json, text/event-stream", "", true},
		{"plain GET", http.MethodGet, "", "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
			metrics, err := instrumentation.NewMetrics(provider.Meter("test"), false)
			if err != nil {
				t.Fatalf("NewMetrics: %v", err)
			}
			s := &OAuthHTTPServer{metrics: metrics}
			handler := s.instrumentationMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))

			req := httptest.NewRequest(tc.method, "/mcp", nil)
			if tc.accept != "" {
				req.Header.Set("Accept", tc.accept)
			}
			if tc.mcpMethod != "" {
				req.Header.Set(mcp.HeaderMethod, tc.mcpMethod)
			}
			handler.ServeHTTP(httptest.NewRecorder(), req)

			requests, durations := httpMetricCounts(t, reader)
			if requests != 1 {
				t.Errorf("http_requests_total = %d, want 1", requests)
			}
			want := uint64(0)
			if tc.latency {
				want = 1
			}
			if durations != want {
				t.Errorf("http_request_duration_seconds count = %d, want %d", durations, want)
			}
		})
	}
}

// httpMetricCounts sums http_requests_total and the observation count of
// http_request_duration_seconds over all their series.
func httpMetricCounts(t *testing.T, reader *sdkmetric.ManualReader) (requests int64, durations uint64) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				if m.Name == "http_requests_total" {
					for _, dp := range data.DataPoints {
						requests += dp.Value
					}
				}
			case metricdata.Histogram[float64]:
				if m.Name == "http_request_duration_seconds" {
					for _, dp := range data.DataPoints {
						durations += dp.Count
					}
				}
			}
		}
	}
	return requests, durations
}
