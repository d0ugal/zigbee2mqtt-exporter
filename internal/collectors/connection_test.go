package collectors

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d0ugal/promexporter/app"
	promexporter_config "github.com/d0ugal/promexporter/config"
	promexporter_metrics "github.com/d0ugal/promexporter/metrics"
	"github.com/d0ugal/zigbee2mqtt-exporter/internal/config"
	"github.com/d0ugal/zigbee2mqtt-exporter/internal/metrics"
	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func websocketServer(t *testing.T, serve func(*websocket.Conn)) string {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}

		defer func() { _ = conn.Close() }()

		serve(conn)
	}))
	t.Cleanup(server.Close)

	return "ws" + strings.TrimPrefix(server.URL, "http")
}

func connectionCollector(t *testing.T, url string, tracing bool) *Z2MCollector {
	t.Helper()

	cfg := &config.Config{WebSocket: config.WebSocketConfig{URL: url}}

	if tracing {
		sink := httptest.NewServer(http.NotFoundHandler())
		t.Cleanup(sink.Close)

		cfg.Tracing = promexporter_config.TracingConfig{Enabled: &tracing, ServiceName: "test", Endpoint: sink.URL}
	}

	base := promexporter_metrics.NewRegistry("connection_test_info")
	testApp := app.New("test").WithConfig(&cfg.BaseConfig).WithMetrics(base).Build()

	return NewZ2MCollector(cfg, metrics.NewZ2MRegistry(base), testApp)
}

// A connection stays open for weeks, so each message needs its own trace.
func TestEachMessageIsItsOwnTrace(t *testing.T) {
	url := websocketServer(t, func(conn *websocket.Conn) {
		for range 3 {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"topic":"bridge/state","payload":{"state":"online"}}`))
		}

		_, _, _ = conn.ReadMessage() // hold the connection open
	})
	c := connectionCollector(t, url, true)

	recorder := tracetest.NewSpanRecorder()
	otel.GetTracerProvider().(*sdktrace.TracerProvider).RegisterSpanProcessor(recorder)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	c.Start(ctx)
	time.Sleep(300 * time.Millisecond)

	traces := map[string]int{}

	for _, span := range recorder.Ended() {
		if span.Name() == "process-message" {
			traces[span.SpanContext().TraceID().String()]++
		}
	}

	if len(traces) != 3 {
		t.Errorf("3 messages produced %d traces", len(traces))
	}
}

// A peer that vanishes without closing must not look connected forever.
func TestSilentConnectionTimesOut(t *testing.T) {
	release := make(chan struct{})
	url := websocketServer(t, func(*websocket.Conn) { <-release }) // never reads, so never answers pings
	t.Cleanup(func() { close(release) })

	c := connectionCollector(t, url, false)
	c.pingInterval, c.readTimeout = 50*time.Millisecond, 200*time.Millisecond

	if err := c.connect(context.Background()); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)

	go func() { done <- c.readMessages(context.Background()) }()

	select {
	case err := <-done:
		if err == nil {
			t.Error("want a timeout error")
		}
	case <-time.After(2 * time.Second):
		t.Error("read is still blocked")
	}
}

// A quiet but healthy connection must stay up.
func TestIdleConnectionStaysUp(t *testing.T) {
	url := websocketServer(t, func(conn *websocket.Conn) {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})

	c := connectionCollector(t, url, false)
	c.pingInterval, c.readTimeout = 50*time.Millisecond, 200*time.Millisecond

	if err := c.connect(context.Background()); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)

	go func() { done <- c.readMessages(context.Background()) }()

	select {
	case err := <-done:
		t.Errorf("idle connection dropped: %v", err)
	case <-time.After(600 * time.Millisecond):
	}

	_ = c.conn.Close()
}

func TestBridgeStateClearedOnDisconnect(t *testing.T) {
	url := websocketServer(t, func(conn *websocket.Conn) {
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"topic":"bridge/state","payload":{"state":"online"}}`))
	})
	c := connectionCollector(t, url, false)

	if err := c.connect(context.Background()); err != nil {
		t.Fatal(err)
	}

	if err := c.readMessages(context.Background()); err == nil {
		t.Fatal("want an error when the server closes")
	}

	if n := testutil.CollectAndCount(c.metrics.BridgeState); n != 0 {
		t.Errorf("bridge_state series = %d, want none while disconnected", n)
	}
}

// Zigbee2MQTT accepts a connection with a wrong token and closes it at once. That
// must not turn into a tight loop of connections.
func TestDroppedConnectionIsRetriedSlowly(t *testing.T) {
	var connections atomic.Int32

	url := websocketServer(t, func(*websocket.Conn) { connections.Add(1) })
	c := connectionCollector(t, url, false)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c.Start(ctx)
	time.Sleep(1500 * time.Millisecond)

	if n := connections.Load(); n != 2 {
		t.Errorf("connected %d times in 1.5 s, want 2", n)
	}

	if got := testutil.ToFloat64(c.metrics.WebSocketReconnectsTotal); got != 1 {
		t.Errorf("reconnects = %v, want 1", got)
	}

	if got := testutil.ToFloat64(c.metrics.WebSocketConnectionStatus); got != 0 {
		t.Errorf("connection status = %v while disconnected, want 0", got)
	}
}
