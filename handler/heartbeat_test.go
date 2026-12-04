package handler

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	v2 "github.com/m-lab/locate/api/v2"
	"github.com/m-lab/locate/auth/jwtverifier"
	"github.com/m-lab/locate/clientgeo"
	"github.com/m-lab/locate/connection/testdata"
	"github.com/m-lab/locate/heartbeat"
	"github.com/m-lab/locate/heartbeat/heartbeattest"
	"github.com/m-lab/locate/metrics"
	prom "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/model"
)

func TestClient_HeartbeatHandlers(t *testing.T) {
	tests := []struct {
		name           string
		handler        func(*Client, http.ResponseWriter, *http.Request)
		method         string
		url            string
		headers        map[string]string
		wantStatusCode int
	}{
		{
			name:           "heartbeat_missing_upgrade_header",
			handler:        (*Client).Heartbeat,
			method:         http.MethodGet,
			url:            "/v2/heartbeat",
			wantStatusCode: http.StatusBadRequest,
		},
		{
			name:           "heartbeat_jwt_missing_header",
			handler:        (*Client).HeartbeatJWT,
			method:         http.MethodGet,
			url:            "/v2/platform/heartbeat-jwt",
			wantStatusCode: http.StatusUnauthorized,
		},
		{
			name:    "heartbeat_jwt_invalid_header",
			handler: (*Client).HeartbeatJWT,
			method:  http.MethodGet,
			url:     "/v2/platform/heartbeat-jwt",
			headers: map[string]string{
				"X-Endpoint-API-UserInfo": "invalid-base64!",
			},
			wantStatusCode: http.StatusUnauthorized,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rw := httptest.NewRecorder()
			req := httptest.NewRequest(tt.method, tt.url, nil)

			for key, value := range tt.headers {
				req.Header.Set(key, value)
			}

			c := fakeClient(nil)
			tt.handler(c, rw, req)

			if rw.Code != tt.wantStatusCode {
				t.Errorf("%s wrong status code; got %d, want %d", tt.name, rw.Code, tt.wantStatusCode)
			}
		})
	}
}

func TestClient_handleHeartbeats(t *testing.T) {
	wantErr := errors.New("connection error")
	trackerErr := errors.New("tracker error")
	otherOrg := "foo"
	reg, health := testdata.FakeRegistration, testdata.FakeHealth
	tests := []struct {
		name    string
		msgs    []any
		org     *string
		tracker *fakeTracker
		// wantClose is true if the handler must close the connection before
		// reading all the messages.
		wantClose           bool
		wantCalls           []string
		wantRegistrationErr float64
		wantHealthErr       float64
	}{
		{
			name:    "read-err",
			tracker: &fakeTracker{},
		},
		{
			name:      "success",
			msgs:      []any{reg, health, health},
			tracker:   &fakeTracker{},
			wantCalls: []string{"register", "prometheus", "health", "health"},
		},
		{
			name:      "health-before-registration-closes",
			msgs:      []any{health, reg},
			tracker:   &fakeTracker{},
			wantClose: true,
		},
		{
			name:      "organization-validation-err-closes",
			msgs:      []any{reg, health},
			org:       &otherOrg,
			tracker:   &fakeTracker{},
			wantClose: true,
		},
		{
			name:                "registration-err-is-retried",
			msgs:                []any{reg, health, health},
			tracker:             &fakeTracker{registerErrs: []error{trackerErr}},
			wantCalls:           []string{"register", "register", "prometheus", "health", "health"},
			wantRegistrationErr: 1,
		},
		{
			name:                "registration-err-is-retried-until-success",
			msgs:                []any{reg, health, health},
			tracker:             &fakeTracker{registerErrs: []error{trackerErr, trackerErr}},
			wantCalls:           []string{"register", "register", "register", "prometheus", "health"},
			wantRegistrationErr: 2,
		},
		{
			name:          "health-err-registers-again-and-retries",
			msgs:          []any{reg, health, health},
			tracker:       &fakeTracker{healthErrs: []error{trackerErr}},
			wantCalls:     []string{"register", "prometheus", "health", "register", "health", "health"},
			wantHealthErr: 1,
		},
		{
			name:          "health-retry-err-keeps-connection-open",
			msgs:          []any{reg, health, health},
			tracker:       &fakeTracker{healthErrs: []error{trackerErr, trackerErr}},
			wantCalls:     []string{"register", "prometheus", "health", "register", "health", "health"},
			wantHealthErr: 2,
		},
		{
			name: "registration-retry-err-keeps-connection-open",
			msgs: []any{reg, health, health},
			tracker: &fakeTracker{
				registerErrs: []error{nil, trackerErr},
				healthErrs:   []error{trackerErr},
			},
			wantCalls:           []string{"register", "prometheus", "health", "register", "register", "health"},
			wantRegistrationErr: 1,
			wantHealthErr:       1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fakeClient(tt.tracker)
			c.PrometheusClient = &fakePromClient{queryResult: model.Vector{}}
			experiment := testdata.FakeRegistration.Registration.Experiment
			conns := metricValue(metrics.CurrentHeartbeatConnections.WithLabelValues(experiment))
			registrationErrs := metricValue(metrics.HeartbeatUpdateErrorsTotal.WithLabelValues("registration"))
			healthErrs := metricValue(metrics.HeartbeatUpdateErrorsTotal.WithLabelValues("health"))

			ws := &fakeConn{msgs: tt.msgs, err: wantErr}
			err := c.handleHeartbeats(ws, tt.org)
			if err == nil || errors.Is(err, wantErr) == tt.wantClose {
				t.Errorf("Client.handleHeartbeats() error = %v, wantClose %v", err, tt.wantClose)
			}
			if !reflect.DeepEqual(tt.tracker.calls, tt.wantCalls) {
				t.Errorf("Client.handleHeartbeats() tracker calls = %v, want %v", tt.tracker.calls, tt.wantCalls)
			}

			got := metricValue(metrics.CurrentHeartbeatConnections.WithLabelValues(experiment))
			if got != conns {
				t.Errorf("Client.handleHeartbeats() connections gauge = %v, want %v", got, conns)
			}
			got = metricValue(metrics.HeartbeatUpdateErrorsTotal.WithLabelValues("registration")) - registrationErrs
			if got != tt.wantRegistrationErr {
				t.Errorf("Client.handleHeartbeats() registration errors = %v, want %v", got, tt.wantRegistrationErr)
			}
			got = metricValue(metrics.HeartbeatUpdateErrorsTotal.WithLabelValues("health")) - healthErrs
			if got != tt.wantHealthErr {
				t.Errorf("Client.handleHeartbeats() health errors = %v, want %v", got, tt.wantHealthErr)
			}
		})
	}
}

func TestClient_extractJWTClaims(t *testing.T) {
	tests := []struct {
		name          string
		headerValue   string
		wantErr       bool
		wantOrgClaim  string
		errorContains string
	}{
		{
			name:          "missing_header",
			headerValue:   "",
			wantErr:       true,
			errorContains: "request must be processed through Cloud Endpoints",
		},
		{
			name:          "invalid_base64",
			headerValue:   "invalid-base64!",
			wantErr:       true,
			errorContains: "failed to decode X-Endpoint-API-UserInfo header",
		},
		{
			name:          "invalid_json",
			headerValue:   base64.StdEncoding.EncodeToString([]byte("not-json")),
			wantErr:       true,
			errorContains: "failed to parse X-Endpoint-API-UserInfo JSON",
		},
		{
			name:          "missing_claims_field",
			headerValue:   base64.StdEncoding.EncodeToString([]byte(`{"id":"user123","issuer":"test"}`)),
			wantErr:       true,
			errorContains: "claims field not found in X-Endpoint-API-UserInfo",
		},
		{
			name:          "invalid_claims_type",
			headerValue:   base64.StdEncoding.EncodeToString([]byte(`{"claims":123}`)),
			wantErr:       true,
			errorContains: "claims field is not a string",
		},
		{
			name:          "invalid_claims_json",
			headerValue:   base64.StdEncoding.EncodeToString([]byte(`{"claims":"invalid-json"}`)),
			wantErr:       true,
			errorContains: "failed to parse claims JSON string",
		},
		{
			name:         "valid_espv1_format",
			headerValue:  createValidESPv1Header("mlab-sandbox"),
			wantErr:      false,
			wantOrgClaim: "mlab-sandbox",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/test", nil)
			if tt.headerValue != "" {
				req.Header.Set("X-Endpoint-API-UserInfo", tt.headerValue)
			}

			c := fakeClient(nil)
			claims, err := c.extractJWTClaims(req)

			if tt.wantErr {
				if err == nil {
					t.Errorf("extractJWTClaims() expected error but got none")
					return
				}
				if tt.errorContains != "" && !contains(err.Error(), tt.errorContains) {
					t.Errorf("extractJWTClaims() error = %v, want error containing %q", err, tt.errorContains)
				}
				return
			}

			if err != nil {
				t.Errorf("extractJWTClaims() unexpected error = %v", err)
				return
			}

			if tt.wantOrgClaim != "" {
				orgClaim, ok := claims["org"]
				if !ok {
					t.Errorf("extractJWTClaims() missing org claim in result")
					return
				}
				if orgClaim != tt.wantOrgClaim {
					t.Errorf("extractJWTClaims() org claim = %v, want %v", orgClaim, tt.wantOrgClaim)
				}
			}
		})
	}
}

// createValidESPv1Header creates a valid X-Endpoint-API-UserInfo header value for testing
func createValidESPv1Header(org string) string {
	// ESPv1 format: claims field is a JSON string, not an object
	claims := map[string]interface{}{
		"iss": "token-exchange",
		"sub": "user123",
		"aud": "autojoin",
		"exp": 9999999999, // Far future
		"iat": 1600000000,
		"org": org,
	}
	claimsString, _ := json.Marshal(claims)

	espData := map[string]interface{}{
		"issuer":    "token-exchange",
		"audiences": []string{"autojoin"},
		"claims":    string(claimsString), // JSON string, not object
	}

	jsonBytes, _ := json.Marshal(espData)
	return base64.StdEncoding.EncodeToString(jsonBytes)
}

// contains checks if a string contains a substring
func contains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func fakeClient(t heartbeat.StatusTracker) *Client {
	locatorv2 := fakeLocatorV2{StatusTracker: t}
	// Use ESPv1 verifier for tests (it will work with the X-Endpoint-API-UserInfo header format used in tests)
	verifier := jwtverifier.NewESPv1()
	return NewClient("mlab-sandbox", &fakeSigner{}, &locatorv2,
		clientgeo.NewAppEngineLocator(), prom.NewAPI(nil), nil, nil, nil, nil, verifier)
}

// fakeTracker records the calls made to it and returns the configured errors,
// in order, followed by nil.
type fakeTracker struct {
	heartbeattest.FakeStatusTracker
	registerErrs []error
	healthErrs   []error
	calls        []string
}

func (t *fakeTracker) RegisterInstance(rm v2.Registration) error {
	t.calls = append(t.calls, "register")
	return nextErr(&t.registerErrs)
}

func (t *fakeTracker) UpdateHealth(hostname string, hm v2.Health) error {
	t.calls = append(t.calls, "health")
	return nextErr(&t.healthErrs)
}

func (t *fakeTracker) UpdatePrometheus(hostnames, machines map[string]bool) error {
	t.calls = append(t.calls, "prometheus")
	return nil
}

// metricValue returns the current value of a gauge or counter.
func metricValue(m prometheus.Metric) float64 {
	metric := &dto.Metric{}
	m.Write(metric)
	return metric.GetGauge().GetValue() + metric.GetCounter().GetValue()
}

func nextErr(errs *[]error) error {
	if len(*errs) == 0 {
		return nil
	}
	err := (*errs)[0]
	*errs = (*errs)[1:]
	return err
}

type fakeConn struct {
	msg  any
	msgs []any
	err  error
}

// ReadMessage returns 0, the JSON encoding of a fake message, and an error.
// If msgs is not empty, its messages are returned first, one per call and
// with a nil error.
func (c *fakeConn) ReadMessage() (int, []byte, error) {
	if len(c.msgs) > 0 {
		jsonMsg, _ := json.Marshal(c.msgs[0])
		c.msgs = c.msgs[1:]
		return 0, jsonMsg, nil
	}
	jsonMsg, _ := json.Marshal(c.msg)
	return 0, jsonMsg, c.err
}

// SetReadDeadline returns nil.
func (c *fakeConn) SetReadDeadline(time.Time) error {
	return nil
}

// Close returns nil.
func (c *fakeConn) Close() error {
	return nil
}
