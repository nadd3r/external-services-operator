package probe

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func hostPort(t *testing.T, addr string) (string, int) {
	t.Helper()
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(p)
	return h, n
}

func TestHTTPProbe(t *testing.T) {
	status := http.StatusOK
	var gotHost, gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotHeader = r.Host, r.Header.Get("X-Check")
		w.WriteHeader(status)
	}))
	defer srv.Close()
	h, p := hostPort(t, srv.Listener.Addr().String())
	o := Options{Type: "HTTP", Address: h, Port: p, Path: "/healthz", Method: "GET", Host: "api.example.com",
		ExpectedStatus: "200-299", Timeout: 2 * time.Second, Headers: []string{"X-Check: yes"}}

	if _, err := Run(context.Background(), o); err != nil {
		t.Fatalf("expected healthy: %v", err)
	}
	if gotHost != "api.example.com" || gotHeader != "yes" {
		t.Errorf("host/header not sent: %q %q", gotHost, gotHeader)
	}
	status = http.StatusServiceUnavailable
	if _, err := Run(context.Background(), o); err == nil {
		t.Fatal("503 should be unhealthy")
	}
	status = http.StatusFound // redirects are not followed
	if _, err := Run(context.Background(), o); err == nil {
		t.Fatal("302 outside 200-299 should be unhealthy")
	}
}

func TestHTTPSProbe(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()
	h, p := hostPort(t, srv.Listener.Addr().String())
	o := Options{Type: "HTTPS", Address: h, Port: p, Path: "/", Method: "GET", Timeout: 2 * time.Second}
	if _, err := Run(context.Background(), o); err == nil {
		t.Fatal("self-signed cert should fail verification")
	}
	o.InsecureSkipVerify = true
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatalf("insecure should pass: %v", err)
	}
}

func TestTCPProbe(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h, p := hostPort(t, l.Addr().String())
	o := Options{Type: "TCP", Address: h, Port: p, Timeout: time.Second}
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatalf("open port should pass: %v", err)
	}
	_ = l.Close()
	if _, err := Run(context.Background(), o); err == nil {
		t.Fatal("closed port should fail")
	}
}

func TestStatusSet(t *testing.T) {
	ok, err := ParseStatusSet("200-299,301,404")
	if err != nil {
		t.Fatal(err)
	}
	for code, want := range map[int]bool{200: true, 299: true, 300: false, 301: true, 404: true, 500: false} {
		if ok(code) != want {
			t.Errorf("%d: got %v", code, !want)
		}
	}
	if _, err := ParseStatusSet("299-200"); err == nil {
		t.Error("reversed range should error")
	}
}
