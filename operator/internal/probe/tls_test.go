package probe

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newCA(t *testing.T, name string) *testCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return &testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// issue returns a leaf certificate signed by the CA.
func (ca *testCA) issue(t *testing.T, cn string, usage x509.ExtKeyUsage, dns []string, ips []net.IP) (tls.Certificate, []byte, []byte) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
		DNSNames: dns, IPAddresses: ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(key)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return pair, certPEM, keyPEM
}

func writeFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// internalServer serves HTTPS with a certificate from an internal CA, for
// the name backend.corp.internal and 127.0.0.1.
func internalServer(t *testing.T, ca *testCA, clientCAs *x509.CertPool) (*httptest.Server, string, int) {
	t.Helper()
	pair, _, _ := ca.issue(t, "backend", x509.ExtKeyUsageServerAuth, []string{"backend.corp.internal"}, []net.IP{net.ParseIP("127.0.0.1")})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	if clientCAs != nil {
		srv.TLS.ClientCAs = clientCAs
		srv.TLS.ClientAuth = tls.RequireAndVerifyClientCert
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	h, p := hostPort(t, srv.Listener.Addr().String())
	return srv, h, p
}

func httpsOpts(addr string, port int) Options {
	return Options{Type: "HTTPS", Address: addr, Port: port, Path: "/", Method: "GET", ExpectedStatus: "200-399", Timeout: 3 * time.Second}
}

func TestInternalCA(t *testing.T) {
	ca := newCA(t, "Corp Root CA")
	_, addr, port := internalServer(t, ca, nil)
	dir := t.TempDir()
	o := httpsOpts(addr, port)

	// Without the CA: fails, with a hint pointing at tls.caBundle.
	_, err := Run(context.Background(), o)
	if err == nil || !strings.Contains(err.Error(), "set healthCheck.tls.caBundle") {
		t.Fatalf("want unknown-authority error with hint, got %v", err)
	}

	// With the internal CA: passes (system roots are kept as well).
	o.CAFile = writeFile(t, dir, "ca.crt", ca.pem)
	if msg, err := Run(context.Background(), o); err != nil {
		t.Fatalf("internal CA should be trusted: %v", err)
	} else {
		t.Log(msg)
	}

	// Verification still checks the name: SNI via Host must match the cert.
	o.Host = "wrong.corp.internal"
	if _, err := Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), "set healthCheck.host") {
		t.Fatalf("want hostname error with hint, got %v", err)
	}
	o.Host = "backend.corp.internal"
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatalf("matching host should pass: %v", err)
	}

	// A different CA is not enough.
	other := newCA(t, "Other CA")
	o.Host = ""
	o.CAFile, o.CASource = writeFile(t, dir, "other.crt", other.pem), `ConfigMap "wrong-ca" key "ca.crt"`
	if _, err := Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), `ConfigMap "wrong-ca"`) {
		t.Fatalf("want error naming the bundle, got %v", err)
	}
}

func TestCABundleProblems(t *testing.T) {
	ca := newCA(t, "Corp Root CA")
	_, addr, port := internalServer(t, ca, nil)
	dir := t.TempDir()
	o := httpsOpts(addr, port)
	o.CASource = `Secret "corp-ca" key "ca.crt"`

	o.CAFile = filepath.Join(dir, "missing.crt")
	if _, err := Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), `Secret "corp-ca" key "ca.crt" not found`) {
		t.Fatalf("missing required bundle: %v", err)
	}
	o.CAOptional = true // organization default not present in this namespace
	if _, err := Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), "unknown authority") {
		t.Fatalf("missing optional bundle should fall back to system roots: %v", err)
	}
	o.CAOptional = false
	o.CAFile = writeFile(t, dir, "junk.crt", []byte("not a certificate"))
	if _, err := Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), "contains no PEM certificates") {
		t.Fatalf("junk bundle: %v", err)
	}
}

func TestClientCertificate(t *testing.T) {
	serverCA := newCA(t, "Corp Server CA")
	clientCA := newCA(t, "Corp Client CA")
	pool := x509.NewCertPool()
	pool.AddCert(clientCA.cert)
	_, addr, port := internalServer(t, serverCA, pool)
	dir := t.TempDir()
	o := httpsOpts(addr, port)
	o.CAFile = writeFile(t, dir, "ca.crt", serverCA.pem)

	if _, err := Run(context.Background(), o); err == nil {
		t.Fatal("server requires a client certificate; the check should fail without one")
	}

	_, certPEM, keyPEM := clientCA.issue(t, "external-services-probe", x509.ExtKeyUsageClientAuth, nil, nil)
	o.CertFile = writeFile(t, dir, "tls.crt", certPEM)
	o.KeyFile = writeFile(t, dir, "tls.key", keyPEM)
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatalf("mTLS with client certificate should pass: %v", err)
	}

	o.CertFile, o.KeyFile = filepath.Join(dir, "nope.crt"), filepath.Join(dir, "nope.key")
	o.CertSource = `Secret "probe-client"`
	if _, err := Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), `Secret "probe-client" not found`) {
		t.Fatalf("missing client cert: %v", err)
	}
}
