package homeAssistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"halsecur/version"
)

// HealthResponse represents the payload returned by the /health endpoint.
type HealthResponse struct {
	Status   string         `json:"status"`
	Healthy  bool           `json:"healthy"`
	Time     time.Time      `json:"time"`
	Uptime   string         `json:"uptime"`
	Version  string         `json:"version,omitempty"`
	MQTT     MQTTHealth     `json:"mqtt"`
	Gateway  GatewayHealth  `json:"gateway"`
}

// MQTTHealth represents the health status of the MQTT connection.
type MQTTHealth struct {
	Connected bool   `json:"connected"`
	Server    string `json:"server"`
	ClientID  string `json:"client_id"`
	Error     string `json:"error,omitempty"`
}

// GatewayHealth represents the health status of the BiSecur gateway.
type GatewayHealth struct {
	Healthy               bool       `json:"healthy"`
	Host                  string     `json:"host"`
	DoorStatusSupported   bool       `json:"door_status_supported"`
	LastSuccessfulContact *time.Time `json:"last_successful_contact,omitempty"`
	LastError             string     `json:"last_error,omitempty"`
	LastErrorTime         *time.Time `json:"last_error_time,omitempty"`
}

// RecordGatewaySuccess marks the gateway communication as successful.
func (ha *HomeAssistanceMqttClient) RecordGatewaySuccess() {
	ha.healthMu.Lock()
	defer ha.healthMu.Unlock()
	now := time.Now()
	ha.lastGatewaySuccess = &now
	ha.lastGatewayError = ""
	ha.lastGatewayErrorTime = nil
}

// RecordGatewayError records an error communicating with the gateway.
func (ha *HomeAssistanceMqttClient) RecordGatewayError(err error) {
	if err == nil {
		return
	}
	ha.healthMu.Lock()
	defer ha.healthMu.Unlock()
	now := time.Now()
	ha.lastGatewayError = err.Error()
	ha.lastGatewayErrorTime = &now
}

// CheckHealth evaluates the health of the MQTT client and the gateway connection.
func (ha *HomeAssistanceMqttClient) CheckHealth() (bool, HealthResponse) {
	ha.healthMu.RLock()
	defer ha.healthMu.RUnlock()

	now := time.Now()
	uptime := now.Sub(ha.startTime).Round(time.Second).String()

	// Check MQTT health
	mqttConnected := ha.mqttClient != nil && ha.mqttClient.IsConnected()
	mqttErr := ""
	if !mqttConnected {
		mqttErr = "not connected to MQTT broker"
	}

	mqttHealth := MQTTHealth{
		Connected: mqttConnected,
		Server:    fmt.Sprintf("%s:%d", ha.mqttServerName, ha.mqttServerPort),
		ClientID:  ha.mqttClientId,
		Error:     mqttErr,
	}

	// Check Gateway health
	gatewayHealthy := true
	if ha.lastGatewayError != "" {
		gatewayHealthy = false
	} else if ha.doorStatusSupported {
		// If periodic status check is enabled, check whether we have recent contact
		gracePeriod := 2 * ha.mqttTelePeriod
		if gracePeriod < 30*time.Second {
			gracePeriod = 30 * time.Second
		}
		if ha.lastGatewaySuccess == nil {
			if now.Sub(ha.startTime) > gracePeriod {
				gatewayHealthy = false
			}
		} else if now.Sub(*ha.lastGatewaySuccess) > 3*ha.mqttTelePeriod && now.Sub(*ha.lastGatewaySuccess) > 45*time.Second {
			gatewayHealthy = false
		}
	}

	gatewayHealth := GatewayHealth{
		Healthy:               gatewayHealthy,
		Host:                  fmt.Sprintf("%s:%d", ha.host, ha.port),
		DoorStatusSupported:   ha.doorStatusSupported,
		LastSuccessfulContact: ha.lastGatewaySuccess,
		LastError:             ha.lastGatewayError,
		LastErrorTime:         ha.lastGatewayErrorTime,
	}

	overallHealthy := mqttConnected && gatewayHealthy
	status := "ok"
	if !overallHealthy {
		status = "unhealthy"
	}

	resp := HealthResponse{
		Status:   status,
		Healthy:  overallHealthy,
		Time:     now.UTC(),
		Uptime:   uptime,
		Version:  version.Version,
		MQTT:     mqttHealth,
		Gateway:  gatewayHealth,
	}

	return overallHealthy, resp
}

// HealthHandler handles HTTP requests to /health.
func (ha *HomeAssistanceMqttClient) HealthHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	healthy, resp := ha.CheckHealth()

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if healthy {
		w.WriteHeader(http.StatusOK)
	} else {
		w.WriteHeader(http.StatusServiceUnavailable)
	}

	if r.Method == http.MethodHead {
		return
	}

	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(resp)
}

// StartRestServer starts the HTTP REST interface listening on healthServerAddr.
func (ha *HomeAssistanceMqttClient) StartRestServer() error {
	trimmedAddr := strings.TrimSpace(ha.healthServerAddr)
	if trimmedAddr == "" || strings.EqualFold(trimmedAddr, "disabled") || strings.EqualFold(trimmedAddr, "none") {
		ha.log.Info("REST health check interface is disabled")
		return nil
	}

	addr := trimmedAddr
	if !strings.Contains(addr, ":") {
		addr = ":" + addr
	}

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to start REST server on %s: %w", addr, err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/health", ha.HealthHandler)
	mux.HandleFunc("/healthz", ha.HealthHandler)

	ha.httpServer = &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	ha.log.Infof("REST health check server listening on %s (endpoints: /health, /healthz)", addr)

	go func() {
		if err := ha.httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			ha.log.Errorf("REST server error: %v", err)
		}
	}()

	return nil
}

// StopRestServer gracefully shuts down the REST server.
func (ha *HomeAssistanceMqttClient) StopRestServer() {
	if ha.httpServer != nil {
		ha.log.Debugf("Shutting down REST server...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := ha.httpServer.Shutdown(shutdownCtx); err != nil {
			ha.log.Errorf("Error shutting down REST server: %v", err)
		} else {
			ha.log.Infof("REST server stopped")
		}
	}
}
