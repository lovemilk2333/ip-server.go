package ipserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestHTTPAPIEndToEnd(t *testing.T) {
	var upstreamRequests atomic.Int32
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamRequests.Add(1)
		if got, want := r.URL.Path, "/geo/1.1.1.1"; got != want {
			http.Error(w, fmt.Sprintf("path = %s, want %s", got, want), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"country_code": "us", "region_code": "CA", "city": "Oakland", "latitude": 37.8, "longitude": -122.3, "asn": 64512, "organization": "Example Networks"})
	}))
	defer upstreamServer.Close()

	configSource := fmt.Sprintf("server:\n  cache-ttl: 1m\n  cache-size: 4\nupstream:\n  providers: local\n  timeout: 2\n  definitions:\n    local:\n      url: %s/geo/{addr}\n      result-mapping:\n        country_code: ISOCode\n        region_code: RegionCode\n        latitude: Lat\n        longitude: Lon\n        organization: ORG\n", upstreamServer.URL)
	config, err := ParseConfig([]byte(configSource))
	if err != nil {
		t.Fatalf("ParseConfig() error = %v", err)
	}
	handler, err := NewHTTPHandler(config)
	if err != nil {
		t.Fatalf("NewHTTPHandler() error = %v", err)
	}
	apiServer := httptest.NewServer(handler)
	defer apiServer.Close()

	response, err := http.Get(apiServer.URL + "/ipinfo/1.1.1.1")
	if err != nil {
		t.Fatalf("GET first lookup: %v", err)
	}
	var body map[string]any
	err = json.NewDecoder(response.Body).Decode(&body)
	response.Body.Close()
	if err != nil {
		t.Fatalf("decode first response: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("first status = %d, body = %v", response.StatusCode, body)
	}
	for key, want := range map[string]any{
		"status": true, "code": float64(0), "isocode": "US", "region": "CA", "region_code": "XX",
		"city": "Oakland", "lat": 37.8, "lon": -122.3,
		"org": "Example Networks", "query": "1.1.1.1", "as": "AS64512",
	} {
		if body[key] != want {
			t.Errorf("response[%q] = %#v, want %#v", key, body[key], want)
		}
	}

	response, err = http.Get(apiServer.URL + "/ipinfo/1.1.1.1")
	if err != nil {
		t.Fatalf("GET cached lookup: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("cached status = %d", response.StatusCode)
	}
	if got := upstreamRequests.Load(); got != 1 {
		t.Fatalf("upstream requests = %d, want 1 after two identical lookups", got)
	}
}

func TestHTTPAPIInvalidAddressesAndUpstreamFailure(t *testing.T) {
	t.Run("invalid target", func(t *testing.T) {
		config, err := NewConfig()
		if err != nil {
			t.Fatal(err)
		}
		config.Upstream.API = &handlerTestAPI{}
		config.Upstream.TimeoutExpr = "2"
		handler, err := NewHTTPHandler(config)
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/ipinfo/not-an-ip", nil)
		request.RemoteAddr = "127.0.0.1:1234"
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "invalid IP address") {
			t.Fatalf("status/body = %d/%s, want 400 invalid IP address", response.Code, response.Body.String())
		}
	})

	t.Run("upstream failure", func(t *testing.T) {
		upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		}))
		defer upstreamServer.Close()
		configSource := fmt.Sprintf("upstream:\n  providers: local\n  timeout: 2\n  definitions:\n    local:\n      url: %s/{addr}\n", upstreamServer.URL)
		config, err := ParseConfig([]byte(configSource))
		if err != nil {
			t.Fatal(err)
		}
		handler, err := NewHTTPHandler(config)
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/ipinfo/1.1.1.2", nil)
		request.RemoteAddr = "127.0.0.1:1234"
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, body = %s, want 502", response.Code, response.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode error response: %v", err)
		}
		if body["status"] != false || body["code"] != float64(http.StatusBadGateway) || body["error"] != "geolocation lookup failed" {
			t.Fatalf("error body = %#v", body)
		}
	})
}

func TestHTTPAPIDebugLogsRawUpstreamResponse(t *testing.T) {
	const rawBody = "<!doctype html><html><title>upstream blocked</title></html>"
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(rawBody))
	}))
	defer upstreamServer.Close()

	configSource := fmt.Sprintf("log:\n  level: debug\nupstream:\n  providers: local\n  definitions:\n    local:\n      url: %s/{addr}\n", upstreamServer.URL)
	config, err := ParseConfig([]byte(configSource))
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	oldLogger := logger
	SetLogger(slog.New(&contextHandler{Handler: slog.NewTextHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})}))
	t.Cleanup(func() { SetLogger(oldLogger) })

	handler, err := NewHTTPHandler(config)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/ipinfo/1.1.1.1", nil)
	request.RemoteAddr = "127.0.0.1:1234"
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body=%s", response.Code, response.Body.String())
	}
	if got := output.String(); !strings.Contains(got, rawBody) {
		t.Fatalf("debug log %q does not contain raw upstream response %q", got, rawBody)
	}
}
