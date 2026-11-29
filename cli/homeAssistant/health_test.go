package homeAssistant

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/sirupsen/logrus"
)

type mockMQTTClient struct {
	mqtt.Client
	connected bool
}

func (m *mockMQTTClient) IsConnected() bool {
	return m.connected
}

func newTestClient(mqttConnected bool) *HomeAssistanceMqttClient {
	logger := logrus.New()
	logger.SetOutput(io.Discard)

	ha := &HomeAssistanceMqttClient{
		ctx:                 context.Background(),
		log:                 logger,
		mqttServerName:      "test.mqtt.local",
		mqttServerPort:      1883,
		mqttClientId:        "test-client",
		host:                "192.168.1.100",
		port:                4000,
		doorStatusSupported: true,
		mqttTelePeriod:      15 * time.Second,
		startTime:           time.Now(),
		mqttClient:          &mockMQTTClient{connected: mqttConnected},
	}
	return ha
}

func TestHealthHandler_Healthy(t *testing.T) {
	ha := newTestClient(true)
	ha.RecordGatewaySuccess()

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()

	ha.HealthHandler(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status code %d, got %d", http.StatusOK, rec.Code)
	}

	var resp HealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to parse JSON response: %v", err)
	}

	if !resp.Healthy {
		t.Errorf("expected healthy to be true, got false")
	}
	if resp.Status != "ok" {
		t.Errorf("expected status 'ok', got %q", resp.Status)
	}
	if !resp.MQTT.Connected {
		t.Errorf("expected mqtt.connected to be true, got false")
	}
	if !resp.Gateway.Healthy {
		t.Errorf("expected gateway.healthy to be true, got false")
	}
	if resp.Gateway.LastError != "" {
		t.Errorf("expected gateway.last_error to be empty, got %q", resp.Gateway.LastError)
	}
	if resp.Gateway.LastSuccessfulContact == nil {
		t.Errorf("expected last_successful_contact to be set")
	}
}

func TestHealthHandler_MQTTDisconnected(t *testing.T) {
	ha := newTestClient(false)
	ha.RecordGatewaySuccess()

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()

	ha.HealthHandler(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected status code %d, got %d", http.StatusServiceUnavailable, rec.Code)
	}

	var resp HealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to parse JSON response: %v", err)
	}

	if resp.Healthy {
		t.Errorf("expected healthy to be false, got true")
	}
	if resp.Status != "unhealthy" {
		t.Errorf("expected status 'unhealthy', got %q", resp.Status)
	}
	if resp.MQTT.Connected {
		t.Errorf("expected mqtt.connected to be false, got true")
	}
	if resp.MQTT.Error == "" {
		t.Errorf("expected mqtt.error to be non-empty")
	}
}

func TestHealthHandler_GatewayError(t *testing.T) {
	ha := newTestClient(true)
	gatewayErr := errors.New("timeout communicating with gateway")
	ha.RecordGatewayError(gatewayErr)

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()

	ha.HealthHandler(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected status code %d, got %d", http.StatusServiceUnavailable, rec.Code)
	}

	var resp HealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to parse JSON response: %v", err)
	}

	if resp.Healthy {
		t.Errorf("expected healthy to be false, got true")
	}
	if resp.Status != "unhealthy" {
		t.Errorf("expected status 'unhealthy', got %q", resp.Status)
	}
	if resp.Gateway.Healthy {
		t.Errorf("expected gateway.healthy to be false, got true")
	}
	if resp.Gateway.LastError != gatewayErr.Error() {
		t.Errorf("expected gateway.last_error %q, got %q", gatewayErr.Error(), resp.Gateway.LastError)
	}
	if resp.Gateway.LastErrorTime == nil {
		t.Errorf("expected last_error_time to be set")
	}
}

func TestHealthHandler_HeadMethod(t *testing.T) {
	ha := newTestClient(true)
	ha.RecordGatewaySuccess()

	req := httptest.NewRequest(http.MethodHead, "/health", nil)
	rec := httptest.NewRecorder()

	ha.HealthHandler(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status code %d, got %d", http.StatusOK, rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("expected empty body for HEAD request, got %d bytes", rec.Body.Len())
	}
}

func TestHealthHandler_MethodNotAllowed(t *testing.T) {
	ha := newTestClient(true)

	req := httptest.NewRequest(http.MethodPost, "/health", nil)
	rec := httptest.NewRecorder()

	ha.HealthHandler(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected status code %d, got %d", http.StatusMethodNotAllowed, rec.Code)
	}
}

func TestStartAndStopRestServer(t *testing.T) {
	ha := newTestClient(true)
	ha.RecordGatewaySuccess()
	ha.healthServerAddr = "127.0.0.1:0" // use random available port

	if err := ha.StartRestServer(); err != nil {
		t.Fatalf("failed to start REST server: %v", err)
	}
	defer ha.StopRestServer()

	// ha.httpServer.Addr may not have the port if listening on :0, so verify listener or make sure it didn't fail
	if ha.httpServer == nil {
		t.Fatalf("expected httpServer to be initialized")
	}
}

func TestStartRestServer_Disabled(t *testing.T) {
	ha := newTestClient(true)
	ha.healthServerAddr = ""

	if err := ha.StartRestServer(); err != nil {
		t.Fatalf("unexpected error when REST server disabled: %v", err)
	}
	if ha.httpServer != nil {
		t.Errorf("expected httpServer to be nil when disabled")
	}
}
