package collectors

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/d0ugal/promexporter/app"
	"github.com/d0ugal/promexporter/tracing"
	"github.com/d0ugal/zigbee2mqtt-exporter/internal/config"
	"github.com/d0ugal/zigbee2mqtt-exporter/internal/metrics"
	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/attribute"
)

// Z2MCollector handles WebSocket connections to Zigbee2MQTT
type Z2MCollector struct {
	pingInterval time.Duration
	readTimeout  time.Duration

	cfg     *config.Config
	metrics *metrics.Z2MRegistry
	app     *app.App
	conn    *websocket.Conn
	done    chan struct{}
	// Device metadata cache - maps device name to device info
	deviceInfo map[string]DeviceInfo
	// Maps IEEE address to friendly name; bridge/health keys devices by IEEE address
	ieeeToName map[string]string
}

// safeWebSocketURL removes URL credentials and query parameters before a
// configured endpoint is written to logs or traces. Query parameters can
// contain Zigbee2MQTT's auth token (or other credentials).
func safeWebSocketURL(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "<redacted websocket URL>"
	}

	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""

	return parsed.String()
}

// safeWebSocketError keeps useful dial diagnostics while preventing the
// configured URL, including its authentication query, from being emitted.
func (c *Z2MCollector) safeWebSocketError(err error) error {
	if err == nil {
		return nil
	}

	message := err.Error()
	rawURL := c.cfg.WebSocket.URL
	message = strings.ReplaceAll(message, rawURL, safeWebSocketURL(rawURL))

	// The HTTP client can rewrite ws:// and wss:// URLs to http:// and
	// https:// in its errors, so redact each credential separately too.
	if parsed, parseErr := url.Parse(rawURL); parseErr == nil {
		if parsed.User != nil {
			if username := parsed.User.Username(); username != "" {
				message = strings.ReplaceAll(message, username, "<redacted>")
			}

			if password, ok := parsed.User.Password(); ok && password != "" {
				message = strings.ReplaceAll(message, password, "<redacted>")
			}
		}

		for _, values := range parsed.Query() {
			for _, value := range values {
				if value != "" {
					message = strings.ReplaceAll(message, value, "<redacted>")
					message = strings.ReplaceAll(message, url.QueryEscape(value), "<redacted>")
				}
			}
		}
	}

	return fmt.Errorf("%s", message)
}

// DeviceInfo stores device metadata from bridge/devices message
type DeviceInfo struct {
	Type            string
	PowerSource     string
	Manufacturer    string
	ModelID         string
	Supported       bool
	Disabled        bool
	InterviewState  string
	NetworkAddress  int
	SoftwareBuildID string
	DateCode        string
}

// Z2MMessage represents a message from Zigbee2MQTT
type Z2MMessage struct {
	Topic   string      `json:"topic"`
	Payload interface{} `json:"payload"`
}

// BridgeDevice represents a device from bridge/devices message
type BridgeDevice struct {
	IEEEAddress        string `json:"ieee_address"`
	Type               string `json:"type"`
	NetworkAddress     int    `json:"network_address"`
	Supported          bool   `json:"supported"`
	FriendlyName       string `json:"friendly_name"`
	Disabled           bool   `json:"disabled"`
	Description        string `json:"description"`
	PowerSource        string `json:"power_source"`
	SoftwareBuildID    string `json:"software_build_id"`
	DateCode           string `json:"date_code"`
	ModelID            string `json:"model_id"`
	Interviewing       bool   `json:"interviewing"`
	InterviewCompleted bool   `json:"interview_completed"`
	InterviewState     string `json:"interview_state"`
	Manufacturer       string `json:"manufacturer"`
}

// NewZ2MCollector creates a new Z2M collector
func NewZ2MCollector(cfg *config.Config, metrics *metrics.Z2MRegistry, app *app.App) *Z2MCollector {
	return &Z2MCollector{
		cfg:     cfg,
		metrics: metrics,
		app:     app,
		done:    make(chan struct{}),

		pingInterval: 30 * time.Second,
		readTimeout:  90 * time.Second,

		deviceInfo: make(map[string]DeviceInfo),
		ieeeToName: make(map[string]string),
	}
}

// Start begins collecting metrics from Zigbee2MQTT
func (c *Z2MCollector) Start(ctx context.Context) {
	go c.run(ctx)
}

// run handles the main collection loop with automatic reconnection
func (c *Z2MCollector) run(ctx context.Context) {
	reconnectDelay := time.Second
	maxReconnectDelay := time.Minute

	for {
		// Create a span for each connection attempt
		tracer := c.app.GetTracer()

		var collectorSpan *tracing.CollectorSpan

		if tracer != nil && tracer.IsEnabled() {
			collectorSpan = tracer.NewCollectorSpan(ctx, "z2m-collector", "connection-attempt")
			collectorSpan.SetAttributes(
				attribute.String("websocket.url", safeWebSocketURL(c.cfg.WebSocket.URL)),
			)
		}

		select {
		case <-ctx.Done():
			if collectorSpan != nil {
				collectorSpan.AddEvent("shutdown_requested")
				collectorSpan.End()
			}

			return
		case <-c.done:
			if collectorSpan != nil {
				collectorSpan.AddEvent("stop_requested")
				collectorSpan.End()
			}

			return
		default:
		}

		var connectCtx context.Context //nolint:contextcheck // Extracting context from span for child operations

		if collectorSpan != nil {
			connectCtx = collectorSpan.Context()
		} else {
			connectCtx = ctx
		}

		if err := c.connect(connectCtx); err != nil {
			slog.Error("Failed to connect to Zigbee2MQTT",
				"error", c.safeWebSocketError(err),
				"url", safeWebSocketURL(c.cfg.WebSocket.URL),
				"reconnect_delay", reconnectDelay,
			)

			if collectorSpan != nil {
				collectorSpan.RecordError(c.safeWebSocketError(err), attribute.String("websocket.url", safeWebSocketURL(c.cfg.WebSocket.URL)))
				collectorSpan.End()
			}

			if !c.waitToReconnect(ctx, reconnectDelay) {
				return
			}

			reconnectDelay = minDuration(reconnectDelay*2, maxReconnectDelay)

			continue
		}

		connectedAt := time.Now()

		if collectorSpan != nil {
			collectorSpan.AddEvent("connection_successful")
			collectorSpan.End()
		}

		slog.Info("Successfully connected to Zigbee2MQTT", "url", safeWebSocketURL(c.cfg.WebSocket.URL))
		c.metrics.WebSocketConnectionStatus.With(prometheus.Labels{}).Set(1)

		// Reading lasts as long as the connection, so it is not a child of the
		// connection-attempt span: each message gets its own trace.
		if err := c.readMessages(ctx); err != nil {
			slog.Error("Error reading messages", "error", err)
		}

		// Zigbee2MQTT accepts a connection with a wrong token and then closes it, so
		// only one that lasted shows that there is no need to slow down.
		if time.Since(connectedAt) > maxReconnectDelay {
			reconnectDelay = time.Second
		}

		if !c.waitToReconnect(ctx, reconnectDelay) {
			return
		}

		reconnectDelay = minDuration(reconnectDelay*2, maxReconnectDelay)
	}
}

// waitToReconnect records a lost or failed connection and waits before the next
// attempt. It returns false if the collector is stopped first.
func (c *Z2MCollector) waitToReconnect(ctx context.Context, delay time.Duration) bool {
	c.metrics.WebSocketConnectionStatus.With(prometheus.Labels{}).Set(0)

	select {
	case <-ctx.Done():
		return false
	case <-c.done:
		return false
	case <-time.After(delay):
	}

	c.metrics.WebSocketReconnectsTotal.With(prometheus.Labels{}).Inc()
	slog.Info("Attempting Zigbee2MQTT reconnection",
		"url", safeWebSocketURL(c.cfg.WebSocket.URL),
		"delay", delay,
	)

	return true
}

// connect establishes a WebSocket connection to Zigbee2MQTT
func (c *Z2MCollector) connect(ctx context.Context) error {
	tracer := c.app.GetTracer()

	var (
		span    *tracing.CollectorSpan
		spanCtx context.Context //nolint:contextcheck // Extracting context from span for child operations
	)

	if tracer != nil && tracer.IsEnabled() {
		span = tracer.NewCollectorSpan(ctx, "z2m-collector", "connect")

		span.SetAttributes(
			attribute.String("websocket.url", safeWebSocketURL(c.cfg.WebSocket.URL)),
		)

		spanCtx = span.Context()
		defer span.End()
	} else {
		spanCtx = ctx
	}

	slog.Info("Connecting to Zigbee2MQTT", "url", safeWebSocketURL(c.cfg.WebSocket.URL))

	dialStart := time.Now()

	conn, _, err := websocket.DefaultDialer.DialContext(spanCtx, c.cfg.WebSocket.URL, nil)
	if err != nil {
		dialDuration := time.Since(dialStart)

		if span != nil {
			span.SetAttributes(
				attribute.Float64("connect.duration_seconds", dialDuration.Seconds()),
				attribute.Bool("connect.success", false),
			)
			span.RecordError(c.safeWebSocketError(err), attribute.String("operation", "websocket_dial"))
		}

		return fmt.Errorf("failed to dial WebSocket: %s", c.safeWebSocketError(err))
	}

	dialDuration := time.Since(dialStart)
	c.conn = conn

	if span != nil {
		span.SetAttributes(
			attribute.Float64("connect.duration_seconds", dialDuration.Seconds()),
			attribute.Bool("connect.success", true),
		)
		span.AddEvent("connection_established",
			attribute.String("websocket.url", safeWebSocketURL(c.cfg.WebSocket.URL)),
		)
	}

	slog.Info("Connected to Zigbee2MQTT WebSocket")

	return nil
}

// readMessages reads and processes messages from the WebSocket
func (c *Z2MCollector) readMessages(ctx context.Context) error {
	tracer := c.app.GetTracer()
	conn := c.conn

	stopPings := c.keepAlive(conn)

	defer func() {
		stopPings()

		_ = conn.Close()

		// The bridge's state is unknown until it is republished on reconnect.
		c.metrics.BridgeState.Reset()
	}()

	var messagesRead int

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.done:
			return nil
		default:
		}

		_, message, err := conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				return fmt.Errorf("unexpected close error: %w", err)
			}

			return fmt.Errorf("read message error: %w", err)
		}

		if err := conn.SetReadDeadline(time.Now().Add(c.readTimeout)); err != nil {
			return fmt.Errorf("set read deadline: %w", err)
		}

		messagesRead++

		var readSpan *tracing.CollectorSpan

		messageCtx := ctx //nolint:contextcheck // replaced by the span context when tracing

		if tracer != nil && tracer.IsEnabled() {
			readSpan = tracer.NewCollectorSpan(ctx, "z2m-collector", "read-message")
			readSpan.SetAttributes(
				attribute.Int("message.size_bytes", len(message)),
				attribute.Int("messages.read_count", messagesRead),
			)
			messageCtx = readSpan.Context()
		}

		c.processMessage(messageCtx, message)

		if readSpan != nil {
			readSpan.End()
		}
	}
}

// keepAlive pings the server and fails reads if nothing comes back, so that a
// peer which vanished without closing is noticed. It returns a stop function.
func (c *Z2MCollector) keepAlive(conn *websocket.Conn) func() {
	extend := func(string) error {
		return conn.SetReadDeadline(time.Now().Add(c.readTimeout))
	}
	conn.SetPongHandler(extend)

	if err := extend(""); err != nil {
		slog.Warn("Failed to set read deadline", "error", err)
	}

	stop := make(chan struct{})
	interval := c.pingInterval

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				// WriteControl is safe to call alongside other writers.
				if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(interval)); err != nil {
					return
				}
			}
		}
	}()

	return func() { close(stop) }
}

// processMessage processes a single WebSocket message
func (c *Z2MCollector) processMessage(ctx context.Context, message []byte) {
	// Create span for message processing
	tracer := c.app.GetTracer()

	var (
		collectorSpan *tracing.CollectorSpan
		spanCtx       context.Context //nolint:contextcheck // Extracting context from span for child operations
	)

	if tracer != nil && tracer.IsEnabled() {
		collectorSpan = tracer.NewCollectorSpan(ctx, "z2m-collector", "process-message")

		collectorSpan.SetAttributes(
			attribute.Int("message.size_bytes", len(message)),
		)

		spanCtx = collectorSpan.Context()
		defer collectorSpan.End()
	} else {
		spanCtx = ctx
	}

	unmarshalStart := time.Now()

	var z2mMsg Z2MMessage
	if err := json.Unmarshal(message, &z2mMsg); err != nil {
		unmarshalDuration := time.Since(unmarshalStart)

		slog.Error("Failed to unmarshal message", "error", err, "message", string(message))

		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Float64("unmarshal.duration_seconds", unmarshalDuration.Seconds()),
				attribute.Bool("unmarshal.success", false),
			)
			collectorSpan.RecordError(err, attribute.String("operation", "json_unmarshal"))
		}

		return
	}

	unmarshalDuration := time.Since(unmarshalStart)

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.String("message.topic", z2mMsg.Topic),
			attribute.Int("message.payload_length", len(message)),
			attribute.Float64("unmarshal.duration_seconds", unmarshalDuration.Seconds()),
			attribute.Bool("unmarshal.success", true),
		)
		collectorSpan.AddEvent("message_unmarshaled",
			attribute.String("topic", z2mMsg.Topic),
		)
	}

	// Update message counter with tracing
	updateCounterStart := time.Now()

	c.metrics.WebSocketMessagesTotal.With(prometheus.Labels{
		"topic": z2mMsg.Topic,
	}).Inc()

	updateCounterDuration := time.Since(updateCounterStart)

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.Float64("update.counter_duration_seconds", updateCounterDuration.Seconds()),
		)
		collectorSpan.AddEvent("counter_updated")
	}

	// Process different message types
	processStart := time.Now()

	switch z2mMsg.Topic {
	case "bridge/logging":
		c.processLoggingMessage(spanCtx, z2mMsg)
	case "bridge/devices":
		c.processBridgeDevicesMessage(spanCtx, z2mMsg)
	case "bridge/state":
		c.processBridgeStateMessage(spanCtx, z2mMsg)
	case "bridge/event":
		c.processBridgeEventMessage(spanCtx, z2mMsg)
	case "bridge/health":
		c.processBridgeHealthMessage(spanCtx, z2mMsg)
	case "bridge/info":
		c.processBridgeInfoMessage(spanCtx, z2mMsg)
	default:
		// This is likely a device message
		if z2mMsg.Topic != "" && !strings.HasPrefix(z2mMsg.Topic, "bridge/") {
			// Check if this is an availability message
			if strings.HasSuffix(z2mMsg.Topic, "/availability") {
				c.processAvailabilityMessage(spanCtx, z2mMsg)
			} else {
				c.processDeviceMessage(spanCtx, z2mMsg)
			}
		}
	}

	processDuration := time.Since(processStart)

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.Float64("process.duration_seconds", processDuration.Seconds()),
		)
		collectorSpan.AddEvent("message_processed",
			attribute.String("message.topic", z2mMsg.Topic),
			attribute.Float64("process.duration_seconds", processDuration.Seconds()),
		)
	}
}

// processBridgeDevicesMessage processes bridge/devices messages. The payload is
// the complete device list, so it replaces the device info cache and removes
// the series of any device that has been removed or renamed.
func (c *Z2MCollector) processBridgeDevicesMessage(ctx context.Context, msg Z2MMessage) {
	tracer := c.app.GetTracer()

	var span *tracing.CollectorSpan

	if tracer != nil && tracer.IsEnabled() {
		span = tracer.NewCollectorSpan(ctx, "z2m-collector", "process-bridge-devices")

		span.SetAttributes(
			attribute.String("message.type", "bridge/devices"),
		)

		defer span.End()
	}

	processStart := time.Now()

	raw, err := json.Marshal(msg.Payload)
	if err != nil {
		if span != nil {
			span.RecordError(err, attribute.String("operation", "marshal_payload"))
		}

		return
	}

	var devices []BridgeDevice
	if err := json.Unmarshal(raw, &devices); err != nil {
		slog.Debug("Could not parse bridge/devices message", "error", err)

		if span != nil {
			span.RecordError(err, attribute.String("operation", "parse_devices_array"))
		}

		return
	}

	deviceInfo := make(map[string]DeviceInfo, len(devices))
	ieeeToName := make(map[string]string, len(devices))

	// Reset so a device whose labels changed (e.g. a new software_build_id)
	// does not keep its old series reporting 1 alongside the new one.
	c.metrics.DeviceInfo.Reset()

	for _, device := range devices {
		if device.FriendlyName == "" {
			continue
		}

		powerSource := device.PowerSource
		if powerSource == "" {
			powerSource = "unknown"
		}

		// Map interview state to string
		interviewState := "not_started"

		switch device.InterviewState {
		case "in_progress":
			interviewState = "in_progress"
		case "successful":
			interviewState = "successful"
		}

		if device.IEEEAddress != "" {
			ieeeToName[device.IEEEAddress] = device.FriendlyName
		}

		deviceInfo[device.FriendlyName] = DeviceInfo{
			Type:            device.Type,
			PowerSource:     powerSource,
			Manufacturer:    device.Manufacturer,
			ModelID:         device.ModelID,
			Supported:       device.Supported,
			Disabled:        device.Disabled,
			InterviewState:  device.InterviewState,
			NetworkAddress:  device.NetworkAddress,
			SoftwareBuildID: device.SoftwareBuildID,
			DateCode:        device.DateCode,
		}

		// Update device info metric (always set to 1)
		c.metrics.DeviceInfo.With(prometheus.Labels{
			"device":            device.FriendlyName,
			"type":              device.Type,
			"power_source":      powerSource,
			"manufacturer":      device.Manufacturer,
			"model_id":          device.ModelID,
			"supported":         strconv.FormatBool(device.Supported),
			"disabled":          strconv.FormatBool(device.Disabled),
			"interview_state":   interviewState,
			"software_build_id": device.SoftwareBuildID,
			"date_code":         device.DateCode,
		}).Set(1)
	}

	// Drop every series for devices that are no longer in the list. Only
	// names previously seen in bridge/devices are considered, so group
	// series (which never appear here) are left alone.
	removed := 0

	for name := range c.deviceInfo {
		if _, ok := deviceInfo[name]; !ok {
			c.metrics.DeleteDeviceSeries(name)

			removed++
		}
	}

	c.deviceInfo = deviceInfo
	c.ieeeToName = ieeeToName

	processDuration := time.Since(processStart)

	if span != nil {
		span.SetAttributes(
			attribute.Int("devices.processed", len(c.deviceInfo)),
			attribute.Int("devices.removed", removed),
			attribute.Float64("process.duration_seconds", processDuration.Seconds()),
		)
		span.AddEvent("devices_processed",
			attribute.Int("device_count", len(c.deviceInfo)),
		)
	}

	slog.Debug("Updated device info cache", "device_count", len(c.deviceInfo), "removed", removed)
}

// processBridgeStateMessage processes bridge/state messages
func (c *Z2MCollector) processBridgeStateMessage(ctx context.Context, msg Z2MMessage) {
	tracer := c.app.GetTracer()

	var span *tracing.CollectorSpan

	if tracer != nil && tracer.IsEnabled() {
		span = tracer.NewCollectorSpan(ctx, "z2m-collector", "process-bridge-state")

		span.SetAttributes(
			attribute.String("message.type", "bridge/state"),
		)

		defer span.End()
	}

	updateStart := time.Now()

	payloadMap, ok := msg.Payload.(map[string]interface{})
	if !ok {
		if span != nil {
			span.RecordError(fmt.Errorf("payload is not a map"), attribute.String("operation", "parse_payload"))
		}

		return
	}

	state, ok := payloadMap["state"].(string)
	if !ok {
		if span != nil {
			span.RecordError(fmt.Errorf("state field not found"), attribute.String("operation", "extract_state"))
		}

		return
	}

	// Update bridge state metric
	stateValue := 0.0
	if state == "online" {
		stateValue = 1.0
	}

	c.metrics.BridgeState.With(prometheus.Labels{}).Set(stateValue)

	updateDuration := time.Since(updateStart)

	if span != nil {
		span.SetAttributes(
			attribute.String("bridge.state", state),
			attribute.Float64("bridge.state_value", stateValue),
			attribute.Float64("update.duration_seconds", updateDuration.Seconds()),
		)
		span.AddEvent("bridge_state_updated",
			attribute.String("state", state),
		)
	}
}

// processBridgeEventMessage processes bridge/event messages
func (c *Z2MCollector) processBridgeEventMessage(ctx context.Context, msg Z2MMessage) {
	tracer := c.app.GetTracer()

	var span *tracing.CollectorSpan

	if tracer != nil && tracer.IsEnabled() {
		span = tracer.NewCollectorSpan(ctx, "z2m-collector", "process-bridge-event")

		span.SetAttributes(
			attribute.String("message.type", "bridge/event"),
		)

		defer span.End()
	}

	updateStart := time.Now()

	payloadMap, ok := msg.Payload.(map[string]interface{})
	if !ok {
		if span != nil {
			span.RecordError(fmt.Errorf("payload is not a map"), attribute.String("operation", "parse_payload"))
		}

		return
	}

	eventType, ok := payloadMap["type"].(string)
	if !ok {
		if span != nil {
			span.RecordError(fmt.Errorf("type field not found"), attribute.String("operation", "extract_event_type"))
		}

		return
	}

	c.metrics.BridgeEventsTotal.With(prometheus.Labels{
		"event_type": eventType,
	}).Inc()

	updateDuration := time.Since(updateStart)

	if span != nil {
		span.SetAttributes(
			attribute.String("bridge.event_type", eventType),
			attribute.Float64("update.duration_seconds", updateDuration.Seconds()),
		)
		span.AddEvent("bridge_event_processed",
			attribute.String("event_type", eventType),
		)
	}
}

// processLoggingMessage processes bridge logging messages
func (c *Z2MCollector) processLoggingMessage(ctx context.Context, msg Z2MMessage) {
	tracer := c.app.GetTracer()

	var (
		span    *tracing.CollectorSpan
		spanCtx context.Context //nolint:contextcheck // Extracting context from span for child operations
	)

	if tracer != nil && tracer.IsEnabled() {
		span = tracer.NewCollectorSpan(ctx, "z2m-collector", "process-logging")

		span.SetAttributes(
			attribute.String("message.type", "bridge/logging"),
		)

		spanCtx = span.Context()
		defer span.End()
	} else {
		spanCtx = ctx
	}

	processStart := time.Now()

	payloadMap, ok := msg.Payload.(map[string]interface{})
	if !ok {
		if span != nil {
			span.RecordError(fmt.Errorf("payload is not a map"), attribute.String("operation", "parse_payload"))
		}

		return
	}

	payload, ok := payloadMap["message"].(string)
	if !ok {
		if span != nil {
			span.RecordError(fmt.Errorf("message field not found"), attribute.String("operation", "extract_message"))
		}

		return
	}

	if span != nil {
		span.SetAttributes(
			attribute.Int("logging.message_length", len(payload)),
			attribute.Bool("logging.contains_device_data", strings.Contains(payload, "z2m:mqtt: MQTT publish:")),
		)
	}

	// Look for MQTT publish messages that contain device data
	if strings.Contains(payload, "z2m:mqtt: MQTT publish:") {
		c.extractDeviceDataFromLogging(spanCtx, payload)
	}

	processDuration := time.Since(processStart)

	if span != nil {
		span.SetAttributes(
			attribute.Float64("process.duration_seconds", processDuration.Seconds()),
		)
		span.AddEvent("logging_processed")
	}
}

// extractDeviceDataFromLogging extracts device data from logging messages
func (c *Z2MCollector) extractDeviceDataFromLogging(ctx context.Context, message string) {
	tracer := c.app.GetTracer()

	var (
		span    *tracing.CollectorSpan
		spanCtx context.Context //nolint:contextcheck // Extracting context from span for child operations
	)

	if tracer != nil && tracer.IsEnabled() {
		span = tracer.NewCollectorSpan(ctx, "z2m-collector", "extract-device-data-from-logging")

		span.SetAttributes(
			attribute.Int("logging.message_length", len(message)),
		)

		spanCtx = span.Context()
		defer span.End()
	} else {
		spanCtx = ctx
	}

	extractStart := time.Now()
	// Example: "z2m:mqtt: MQTT publish: topic 'zigbee2mqtt/Kitchen Air', payload '{\"co2\":360,\"formaldehyd\":2,\"humidity\":53.7,\"last_seen\":\"2025-08-12T15:16:05.916Z\",\"linkquality\":76,\"temperature\":25.1,\"voc\":8}'"

	// Extract topic
	topicStart := strings.Index(message, "topic '") + 7

	topicEnd := strings.Index(message[topicStart:], "'")
	if topicStart < 7 || topicEnd < 0 {
		if span != nil {
			span.RecordError(fmt.Errorf("could not extract topic"), attribute.String("operation", "extract_topic"))
		}

		return
	}

	deviceTopic := message[topicStart : topicStart+topicEnd]

	// Zigbee2MQTT also logs its bridge topics and Home Assistant discovery
	// configs; only topics directly under the base topic are device state.
	if !isDeviceStateTopic(deviceTopic) {
		if span != nil {
			span.SetAttributes(
				attribute.Bool("extract.skipped", true),
				attribute.String("extract.skip_reason", "not_device_topic"),
			)
		}

		return
	}

	deviceName := strings.TrimPrefix(deviceTopic, "zigbee2mqtt/")

	// Skip availability messages (they're handled separately)
	if strings.HasSuffix(deviceName, "/availability") {
		if span != nil {
			span.SetAttributes(
				attribute.Bool("extract.skipped", true),
				attribute.String("extract.skip_reason", "availability_message"),
			)
		}

		return
	}

	// Extract payload
	payloadStart := strings.Index(message, "payload '") + 9

	payloadEnd := strings.LastIndex(message, "'")
	if payloadStart < 9 || payloadEnd < payloadStart {
		if span != nil {
			span.RecordError(fmt.Errorf("could not extract payload"), attribute.String("operation", "extract_payload"))
		}

		return
	}

	payloadStr := message[payloadStart:payloadEnd]

	// Parse device data
	parseStart := time.Now()

	var deviceData map[string]interface{}
	if err := json.Unmarshal([]byte(payloadStr), &deviceData); err != nil {
		parseDuration := time.Since(parseStart)

		slog.Debug("Could not parse device data from logging message", "error", err)

		if span != nil {
			span.SetAttributes(
				attribute.Float64("parse.duration_seconds", parseDuration.Seconds()),
				attribute.Bool("parse.success", false),
			)
			span.RecordError(err, attribute.String("operation", "json_unmarshal"))
		}

		return
	}

	parseDuration := time.Since(parseStart)
	extractDuration := time.Since(extractStart)

	if span != nil {
		span.SetAttributes(
			attribute.String("device.name", deviceName),
			attribute.String("device.topic", deviceTopic),
			attribute.Float64("parse.duration_seconds", parseDuration.Seconds()),
			attribute.Float64("extract.duration_seconds", extractDuration.Seconds()),
			attribute.Bool("parse.success", true),
		)
		span.AddEvent("device_data_extracted",
			attribute.String("device", deviceName),
		)
	}

	c.updateDeviceMetrics(spanCtx, deviceName, deviceData)
}

// processAvailabilityMessage processes device availability messages
func (c *Z2MCollector) processAvailabilityMessage(ctx context.Context, msg Z2MMessage) {
	tracer := c.app.GetTracer()

	var span *tracing.CollectorSpan

	if tracer != nil && tracer.IsEnabled() {
		span = tracer.NewCollectorSpan(ctx, "z2m-collector", "process-availability")

		span.SetAttributes(
			attribute.String("message.type", "availability"),
		)

		defer span.End()
	}

	updateStart := time.Now()
	// Extract device name from availability topic (remove zigbee2mqtt/ prefix and /availability suffix)
	deviceName := strings.TrimPrefix(msg.Topic, "zigbee2mqtt/")
	deviceName = strings.TrimSuffix(deviceName, "/availability")

	// Handle availability payload - try different payload formats
	availabilityValue := 0.0
	availabilityStatus := "offline"

	// Try string payload first (e.g., "online" or "offline")
	if availability, ok := msg.Payload.(string); ok {
		availabilityStatus = availability
		if availability == "online" {
			availabilityValue = 1.0
		}
	} else if payloadMap, ok := msg.Payload.(map[string]interface{}); ok {
		// Try map payload with "state" field
		if state, ok := payloadMap["state"].(string); ok {
			availabilityStatus = state
			if state == "online" {
				availabilityValue = 1.0
			}
		}
	}

	// Update the metric
	c.metrics.DeviceAvailability.With(prometheus.Labels{
		"device": deviceName,
	}).Set(availabilityValue)

	updateDuration := time.Since(updateStart)

	if span != nil {
		span.SetAttributes(
			attribute.String("device.name", deviceName),
			attribute.String("device.availability", availabilityStatus),
			attribute.Float64("device.availability_value", availabilityValue),
			attribute.Float64("update.duration_seconds", updateDuration.Seconds()),
		)
		span.AddEvent("availability_updated",
			attribute.String("device", deviceName),
			attribute.String("status", availabilityStatus),
		)
	}
}

// processDeviceMessage processes direct device messages
func (c *Z2MCollector) processDeviceMessage(ctx context.Context, msg Z2MMessage) {
	tracer := c.app.GetTracer()

	var (
		span    *tracing.CollectorSpan
		spanCtx context.Context //nolint:contextcheck // Extracting context from span for child operations
	)

	if tracer != nil && tracer.IsEnabled() {
		span = tracer.NewCollectorSpan(ctx, "z2m-collector", "process-device-message")

		span.SetAttributes(
			attribute.String("message.type", "device"),
		)

		spanCtx = span.Context()
		defer span.End()
	} else {
		spanCtx = ctx
	}

	processStart := time.Now()

	deviceName := strings.TrimPrefix(msg.Topic, "zigbee2mqtt/")

	if span != nil {
		span.SetAttributes(
			attribute.String("device.name", deviceName),
		)
	}

	// Handle payload as map
	if payloadMap, ok := msg.Payload.(map[string]interface{}); ok {
		if span != nil {
			span.SetAttributes(
				attribute.Int("device.payload_fields", len(payloadMap)),
			)
		}

		c.updateDeviceMetrics(spanCtx, deviceName, payloadMap)
	} else {
		if span != nil {
			span.RecordError(fmt.Errorf("payload is not a map"), attribute.String("operation", "parse_payload"))
		}
	}

	processDuration := time.Since(processStart)

	if span != nil {
		span.SetAttributes(
			attribute.Float64("process.duration_seconds", processDuration.Seconds()),
		)
		span.AddEvent("device_message_processed",
			attribute.String("device", deviceName),
		)
	}
}

// setFirmwareVersions sets the current/available firmware version info metrics
// from a device's "update" object. Zigbee2MQTT reports the OTA file versions
// as integers in installed_version and latest_version. Any previous version
// series for the device is removed first so an upgrade does not leave the old
// version reporting 1. It reports whether anything was set.
func (c *Z2MCollector) setFirmwareVersions(device string, update map[string]interface{}) bool {
	set := false

	for _, v := range []struct {
		field  string
		metric *prometheus.GaugeVec
	}{
		{"installed_version", c.metrics.DeviceCurrentFirmware},
		{"latest_version", c.metrics.DeviceAvailableFirmware},
	} {
		version, ok := update[v.field].(float64)
		if !ok {
			continue
		}

		v.metric.DeletePartialMatch(prometheus.Labels{"device": device})
		v.metric.With(prometheus.Labels{
			"device":           device,
			"firmware_version": fmt.Sprintf("%.0f", version),
		}).Set(1)

		set = true
	}

	return set
}

// setOTAProgress exports progress and remaining time while a device is
// updating, and removes them otherwise so a finished or aborted update does
// not leave a stale value behind.
func (c *Z2MCollector) setOTAProgress(device, otaState string, update map[string]interface{}) {
	labels := prometheus.Labels{"device": device}

	if otaState != "updating" {
		c.metrics.DeviceOTAProgress.Delete(labels)
		c.metrics.DeviceOTARemaining.Delete(labels)

		return
	}

	if progress, ok := update["progress"].(float64); ok {
		c.metrics.DeviceOTAProgress.With(labels).Set(progress)
	}

	if remaining, ok := update["remaining"].(float64); ok {
		c.metrics.DeviceOTARemaining.With(labels).Set(remaining)
	}
}

func (c *Z2MCollector) setOTAState(device string, idle, available, scheduled, updating float64) {
	c.metrics.DeviceOTAState.With(prometheus.Labels{"device": device, "state": "idle"}).Set(idle)
	c.metrics.DeviceOTAState.With(prometheus.Labels{"device": device, "state": "available"}).Set(available)
	c.metrics.DeviceOTAState.With(prometheus.Labels{"device": device, "state": "scheduled"}).Set(scheduled)
	c.metrics.DeviceOTAState.With(prometheus.Labels{"device": device, "state": "updating"}).Set(updating)
}

func (c *Z2MCollector) updateDeviceMetrics(ctx context.Context, deviceName string, data map[string]interface{}) {
	tracer := c.app.GetTracer()

	var span *tracing.CollectorSpan

	if tracer != nil && tracer.IsEnabled() {
		span = tracer.NewCollectorSpan(ctx, "z2m-collector", "update-device-metrics")

		span.SetAttributes(
			attribute.String("device.name", deviceName),
			attribute.Int("device.data_fields", len(data)),
		)

		defer span.End()
	}

	updateStart := time.Now()

	var metricsUpdated int
	// Increment seen count
	c.metrics.DeviceSeenCount.With(prometheus.Labels{
		"device": deviceName,
	}).Inc()

	metricsUpdated++

	// Update last seen timestamp
	if lastSeen, ok := data["last_seen"].(string); ok {
		if timestamp, err := parseISOTimestamp(lastSeen); err == nil {
			c.metrics.DeviceLastSeen.With(prometheus.Labels{
				"device": deviceName,
			}).Set(float64(timestamp))

			metricsUpdated++

			if span != nil {
				span.SetAttributes(
					attribute.Int64("device.last_seen_timestamp", timestamp),
				)
			}
		} else if span != nil {
			span.RecordError(err, attribute.String("operation", "parse_timestamp"))
		}
	}

	// Update link quality
	if linkQuality, ok := data["linkquality"].(float64); ok {
		c.metrics.DeviceLinkQuality.With(prometheus.Labels{
			"device": deviceName,
		}).Set(linkQuality)

		metricsUpdated++

		if span != nil {
			span.SetAttributes(
				attribute.Float64("device.link_quality", linkQuality),
			)
		}
	}

	// Update device state
	if state, ok := data["state"].(string); ok {
		stateValue := 0.0
		if state == "ON" {
			stateValue = 1.0
		}

		c.metrics.DeviceState.With(prometheus.Labels{
			"device": deviceName,
		}).Set(stateValue)

		metricsUpdated++

		if span != nil {
			span.SetAttributes(
				attribute.String("device.state", state),
				attribute.Float64("device.state_value", stateValue),
			)
		}
	}

	// Update battery level - check multiple possible field names
	batteryField := ""
	batteryValue := 0.0

	if battery, ok := data["battery"].(float64); ok {
		batteryValue = battery
		batteryField = "battery"

		c.metrics.DeviceBattery.With(prometheus.Labels{
			"device": deviceName,
		}).Set(battery)

		metricsUpdated++
	} else if battery, ok := data["battery_level"].(float64); ok {
		batteryValue = battery
		batteryField = "battery_level"

		c.metrics.DeviceBattery.With(prometheus.Labels{
			"device": deviceName,
		}).Set(battery)

		metricsUpdated++
	} else if battery, ok := data["battery_percentage"].(float64); ok {
		batteryValue = battery
		batteryField = "battery_percentage"

		c.metrics.DeviceBattery.With(prometheus.Labels{
			"device": deviceName,
		}).Set(battery)

		metricsUpdated++
	} else if battery, ok := data["battery_voltage"].(float64); ok {
		// Convert voltage to percentage (typical range: 2.5V-3.3V for Li-ion)
		// This is a reasonable approximation - actual conversion depends on battery chemistry
		batteryPercent := ((battery - 2.5) / 0.8) * 100
		if batteryPercent > 100 {
			batteryPercent = 100
		} else if batteryPercent < 0 {
			batteryPercent = 0
		}

		batteryValue = batteryPercent
		batteryField = "battery_voltage"

		c.metrics.DeviceBattery.With(prometheus.Labels{
			"device": deviceName,
		}).Set(batteryPercent)

		metricsUpdated++
	}

	// Update OTA state from the "update" object published on device state topics.
	// Z2M publishes update.state as idle|available|scheduled|updating — each maps
	// to its own gauge so callers can alert on available-only without noise from
	// in-progress updates.
	// When state is "idle" but latest_version > installed_version, treat as available
	// to match Z2M UI behaviour (which uses version comparison, not state field).
	if updateData, ok := data["update"].(map[string]interface{}); ok {
		if otaState, ok := updateData["state"].(string); ok {
			idle, available, scheduled, updating := 0.0, 0.0, 0.0, 0.0

			switch otaState {
			case "available":
				available = 1.0
			case "scheduled":
				scheduled = 1.0
			case "updating":
				updating = 1.0
			default:
				installedVersion, hasInstalled := updateData["installed_version"].(float64)

				latestVersion, hasLatest := updateData["latest_version"].(float64)
				if hasInstalled && hasLatest && latestVersion > installedVersion {
					available = 1.0
				} else {
					idle = 1.0
				}
			}

			c.setOTAState(deviceName, idle, available, scheduled, updating)
			c.setOTAProgress(deviceName, otaState, updateData)

			metricsUpdated += 4

			if span != nil {
				span.SetAttributes(
					attribute.String("device.ota_state", otaState),
				)
			}
		}

		if c.setFirmwareVersions(deviceName, updateData) {
			metricsUpdated += 2
		}
	}

	updateDuration := time.Since(updateStart)

	if span != nil {
		span.SetAttributes(
			attribute.Int("metrics.updated_count", metricsUpdated),
			attribute.Float64("metrics.update_duration_seconds", updateDuration.Seconds()),
		)

		if batteryField != "" {
			span.SetAttributes(
				attribute.String("device.battery_field", batteryField),
				attribute.Float64("device.battery_value", batteryValue),
			)
		}

		span.AddEvent("device_metrics_updated",
			attribute.String("device", deviceName),
			attribute.Int("metrics_count", metricsUpdated),
		)
	}
}

// isDeviceStateTopic reports whether an MQTT topic logged by Zigbee2MQTT is a
// device (or group) state topic, as opposed to a bridge topic or a Home
// Assistant discovery config published under another prefix.
func isDeviceStateTopic(topic string) bool {
	name, ok := strings.CutPrefix(topic, "zigbee2mqtt/")

	return ok && name != "" && !strings.HasPrefix(name, "bridge/")
}

// parseISOTimestamp parses an ISO timestamp to Unix timestamp
func parseISOTimestamp(isoTime string) (int64, error) {
	// Remove 'Z' and parse as RFC3339
	isoTime = strings.Replace(isoTime, "Z", "+00:00", 1)

	t, err := time.Parse(time.RFC3339, isoTime)
	if err != nil {
		return 0, err
	}

	return t.Unix(), nil
}

// Stop stops the collector
func (c *Z2MCollector) Stop() {
	close(c.done)

	if c.conn != nil {
		if err := c.conn.Close(); err != nil {
			slog.Error("Failed to close WebSocket connection", "error", err)
		}
	}
}

// min returns the minimum of two time.Duration values
func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}

	return b
}
