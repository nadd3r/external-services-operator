// Package probe implements the health check that runs inside each CronJob pod.
// The exit code is the result (0 healthy, 1 unhealthy); a short explanation
// is written to the pod termination log so the operator can report it.
package probe

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const terminationLog = "/dev/termination-log"

// Options are the probe settings.
type Options struct {
	Type               string
	Address            string
	Port               int
	Path               string
	Method             string
	Host               string
	ExpectedStatus     string
	Timeout            time.Duration
	InsecureSkipVerify bool
	Headers            []string
}

type headerFlag []string

func (h *headerFlag) String() string     { return strings.Join(*h, ",") }
func (h *headerFlag) Set(v string) error { *h = append(*h, v); return nil }

// Main parses args, runs the probe and returns the process exit code.
func Main(args []string) int {
	var o Options
	var headers headerFlag
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	fs.StringVar(&o.Type, "type", "TCP", "TCP, HTTP or HTTPS")
	fs.StringVar(&o.Address, "address", "", "backend IP or hostname")
	fs.IntVar(&o.Port, "port", 0, "backend port")
	fs.StringVar(&o.Path, "path", "/", "HTTP path")
	fs.StringVar(&o.Method, "method", http.MethodGet, "HTTP method")
	fs.StringVar(&o.Host, "host", "", "Host header and TLS server name")
	fs.StringVar(&o.ExpectedStatus, "expected-status", "200-399", "healthy status codes, e.g. 200-299,301")
	fs.DurationVar(&o.Timeout, "timeout", 5*time.Second, "probe timeout")
	fs.BoolVar(&o.InsecureSkipVerify, "insecure-skip-verify", false, "skip TLS verification")
	fs.Var(&headers, "header", "extra header 'Name: value' (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	o.Headers = headers

	msg, err := Run(context.Background(), o)
	if err != nil {
		msg = err.Error()
	}
	report(msg)
	if err != nil {
		return 1
	}
	return 0
}

func report(msg string) {
	if len(msg) > 512 {
		msg = msg[:512]
	}
	fmt.Println(msg)
	_ = os.WriteFile(terminationLog, []byte(msg), 0o644)
}

// Run performs one probe. It returns a success message or an error.
func Run(ctx context.Context, o Options) (string, error) {
	if o.Address == "" || o.Port <= 0 || o.Port > 65535 {
		return "", errors.New("address and a valid port are required")
	}
	target := net.JoinHostPort(o.Address, strconv.Itoa(o.Port))
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()

	start := time.Now()
	switch strings.ToUpper(o.Type) {
	case "TCP":
		var d net.Dialer
		conn, err := d.DialContext(ctx, "tcp", target)
		if err != nil {
			return "", fmt.Errorf("TCP connect to %s failed: %w", target, err)
		}
		_ = conn.Close()
		return fmt.Sprintf("TCP connect to %s succeeded in %s", target, time.Since(start).Round(time.Millisecond)), nil
	case "HTTP", "HTTPS":
		return httpProbe(ctx, o, target, start)
	default:
		return "", fmt.Errorf("unknown probe type %q", o.Type)
	}
}

func httpProbe(ctx context.Context, o Options, target string, start time.Time) (string, error) {
	ok, err := ParseStatusSet(o.ExpectedStatus)
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(o.Type)
	path := o.Path
	if path == "" {
		path = "/"
	}
	req, err := http.NewRequestWithContext(ctx, o.Method, scheme+"://"+target+path, nil)
	if err != nil {
		return "", err
	}
	serverName := o.Address
	if o.Host != "" {
		req.Host = o.Host
		serverName = o.Host
	}
	for _, h := range o.Headers {
		k, v, found := strings.Cut(h, ":")
		if !found {
			return "", fmt.Errorf("invalid header %q", h)
		}
		req.Header.Set(strings.TrimSpace(k), strings.TrimSpace(v))
	}
	req.Header.Set("User-Agent", "external-services-probe/1")

	tr := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
		TLSClientConfig: &tls.Config{
			ServerName:         serverName,
			InsecureSkipVerify: o.InsecureSkipVerify, //nolint:gosec // explicitly requested by the user
			MinVersion:         tls.VersionTLS12,
		},
	}
	client := &http.Client{
		Transport: tr,
		// Report redirects as-is so they are judged by ExpectedStatus.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("%s %s failed: %w", o.Method, req.URL.Redacted(), err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if !ok(resp.StatusCode) {
		return "", fmt.Errorf("%s %s returned HTTP %d (expected %s)", o.Method, req.URL.Redacted(), resp.StatusCode, o.ExpectedStatus)
	}
	return fmt.Sprintf("%s %s returned HTTP %d in %s", o.Method, req.URL.Redacted(), resp.StatusCode, time.Since(start).Round(time.Millisecond)), nil
}

// ParseStatusSet parses "200-299,301" into a predicate.
func ParseStatusSet(s string) (func(int) bool, error) {
	if s == "" {
		s = "200-399"
	}
	type rng struct{ lo, hi int }
	var rs []rng
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		lo, hi, isRange := strings.Cut(part, "-")
		l, err := strconv.Atoi(lo)
		if err != nil {
			return nil, fmt.Errorf("invalid status %q", part)
		}
		h := l
		if isRange {
			if h, err = strconv.Atoi(hi); err != nil || h < l {
				return nil, fmt.Errorf("invalid status range %q", part)
			}
		}
		rs = append(rs, rng{l, h})
	}
	return func(code int) bool {
		for _, r := range rs {
			if code >= r.lo && code <= r.hi {
				return true
			}
		}
		return false
	}, nil
}
