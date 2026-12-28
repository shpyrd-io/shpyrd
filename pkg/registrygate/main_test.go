package registrygate

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func write(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, v := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// certificate makes one that signs itself, for the loopback address.
func certificate(t *testing.T) (crt, key string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, c, c, k.Public(), k)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk}))
}

// The gate as the pod runs it: from mounted files, over TLS both ways.
func TestServe(t *testing.T) {
	crt, key := certificate(t)
	pair, err := tls.X509KeyPair([]byte(crt), []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	u := &upstream{}
	registry := httptest.NewUnstartedServer(u)
	registry.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	registry.StartTLS()
	defer registry.Close()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()

	dir := t.TempDir()
	env := map[string]string{
		envListen: addr, envUpstream: registry.URL, envHost: "10.96.0.50:5000",
		envTLS:      write(t, filepath.Join(dir, "tls"), map[string]string{"tls.crt": crt, "tls.key": key, "ca.crt": crt}),
		envKeys:     write(t, filepath.Join(dir, "keys"), map[string]string{"key": string(testKey), "..data": "not a key, whatever its length may be"}),
		envPlatform: write(t, filepath.Join(dir, "platform"), map[string]string{".dockerconfigjson": `{"auths":{"10.96.0.50:5000":{"username":"shpyrd","password":"platform-secret"},"old.example.test":{"username":"x","password":"y"}}}`}),
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, func(k string) string { return env[k] }, quiet) }()

	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(crt))
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}
	defer client.CloseIdleConnections()
	get := func(path string) int {
		req, _ := http.NewRequest("GET", "https://"+addr+path, nil)
		user, password, _ := Credential(testKey, acme)
		req.SetBasicAuth(user, password)
		for range 100 {
			if resp, err := client.Do(req); err == nil {
				_ = resp.Body.Close()
				return resp.StatusCode
			}
			time.Sleep(20 * time.Millisecond)
		}
		return 0
	}
	for path, want := range map[string]int{"/v2/apps/k1/shop/tags/list": 202, "/v2/apps/k2/shop/tags/list": 403, ReadyPath: 200} {
		if got := get(path); got != want {
			t.Errorf("%s = %d, want %d", path, got, want)
		}
	}
	client.CloseIdleConnections()
	stop()
	if err := <-done; err != nil {
		t.Errorf("stopped with %v", err)
	}

	// What it cannot serve without is said at the start.
	for _, missing := range []string{envListen, envUpstream, envHost, envTLS, envKeys, envPlatform} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		err := Serve(ctx, func(k string) string {
			if k == missing {
				return ""
			}
			return env[k]
		}, quiet)
		cancel()
		if err == nil {
			t.Errorf("started without %s", missing)
		}
	}
	for name, bad := range map[string]string{envUpstream: "http://127.0.0.1:1", envKeys: write(t, filepath.Join(dir, "short"), map[string]string{"key": "short"}), envHost: "elsewhere.example.test"} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		err := Serve(ctx, func(k string) string {
			if k == name {
				return bad
			}
			return env[k]
		}, quiet)
		cancel()
		if err == nil {
			t.Errorf("started with %s=%s", name, bad)
		}
	}
}

// A Secret replaced under the gate is read again; one that cannot be read
// for a moment does not end what works.
func TestFreshFollowsTheFiles(t *testing.T) {
	dir := write(t, filepath.Join(t.TempDir(), "keys"), map[string]string{"key": string(testKey)})
	f := &fresh[[][]byte]{dir: dir, read: readKeys}
	count := func(want int) {
		t.Helper()
		f.at = time.Time{}
		if got, err := f.get(); err != nil || len(got) != want {
			t.Errorf("%d keys, %v; want %d", len(got), err, want)
		}
	}
	count(1)
	write(t, dir, map[string]string{"next": string(testKey) + "2"})
	count(2)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	count(2)
}
