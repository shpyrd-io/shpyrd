package registrygate

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Where the pod gives the gate what it needs (deploy/components/registry).
const (
	envListen   = "SHPYRD_REGISTRY_GATE_LISTEN"
	envUpstream = "SHPYRD_REGISTRY_GATE_UPSTREAM"
	envTLS      = "SHPYRD_REGISTRY_GATE_TLS_DIR"
	envKeys     = "SHPYRD_REGISTRY_GATE_KEYS_DIR"
	envPlatform = "SHPYRD_REGISTRY_GATE_CREDENTIAL_DIR"
	envHost     = "SHPYRD_REGISTRY_GATE_HOST"
)

// Main serves the gate until the process is told to stop: `shpyrd-server
// registry-gate`.
func Main() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return Serve(ctx, os.Getenv, slog.New(slog.NewJSONHandler(os.Stdout, nil)))
}

// Serve runs the gate as env configures it until ctx ends, and lets the
// requests under way finish.
func Serve(ctx context.Context, env func(string) string, logger *slog.Logger) error {
	upstream, err := url.Parse(env(envUpstream))
	if err != nil || upstream.Scheme != "https" || upstream.Host == "" {
		return fmt.Errorf("%s is not an https address", envUpstream)
	}
	for _, name := range []string{envListen, envTLS, envKeys, envPlatform, envHost} {
		if env(name) == "" {
			return fmt.Errorf("%s is not set", name)
		}
	}
	pair := &fresh[tls.Certificate]{dir: env(envTLS), read: readPair}
	keys := &fresh[[][]byte]{dir: env(envKeys), read: readKeys}
	platform := &fresh[[2]string]{dir: env(envPlatform), read: func(dir string) ([2]string, error) { return readPlatform(dir, env(envHost)) }}
	// What is missing now is missing for good: say so at the start.
	if _, err := pair.get(); err != nil {
		return fmt.Errorf("the registry's certificate: %w", err)
	}
	if _, err := keys.get(); err != nil {
		return err
	}
	if _, err := platform.get(); err != nil {
		return err
	}
	ca, err := os.ReadFile(filepath.Join(env(envTLS), "ca.crt"))
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return errors.New("the registry's certificate comes without its authority (ca.crt)")
	}
	gate := &Gate{
		Upstream: upstream,
		Transport: &http.Transport{
			TLSClientConfig:       &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			MaxIdleConnsPerHost:   64,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			DisableCompression:    true,
			ExpectContinueTimeout: time.Second,
		},
		Keys: keys.get,
		Platform: func() (string, string, error) {
			c, err := platform.get()
			return c[0], c[1], err
		},
		Logger: logger,
	}
	srv := &http.Server{
		Addr:    env(envListen),
		Handler: gate,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			c, err := pair.get()
			return &c, err
		}},
		// No limit on a whole request: a layer takes as long as it takes.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelDebug),
	}
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServeTLS("", "") }()
	logger.Info("registry gate listening", "addr", srv.Addr)
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	ending, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if err := srv.Shutdown(ending); err != nil {
		return srv.Close()
	}
	return nil
}

// freshFor is how long what was read from a mounted Secret is used before
// the files are looked at again.
const freshFor = 10 * time.Second

// fresh reads a mounted Secret again when it may have changed, and keeps
// what it last read when it cannot: a Secret is replaced under the reader.
type fresh[T any] struct {
	dir  string
	read func(dir string) (T, error)

	mu    sync.Mutex
	at    time.Time
	known bool
	value T
}

func (f *fresh[T]) get() (T, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.known && time.Since(f.at) < freshFor {
		return f.value, nil
	}
	v, err := f.read(f.dir)
	if err != nil {
		if f.known {
			f.at = time.Now()
			return f.value, nil
		}
		return v, err
	}
	f.value, f.known, f.at = v, true, time.Now()
	return v, nil
}

func readPair(dir string) (tls.Certificate, error) {
	return tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
}

// readKeys reads every key of the Secret: during a change of key there is
// more than one.
func readKeys(dir string) ([][]byte, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out [][]byte
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue // how the kubelet swaps the files
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		if len(b) >= MinKey {
			out = append(out, b)
		}
	}
	if len(out) == 0 {
		return nil, errKey
	}
	return out, nil
}

// readPlatform reads the platform's credential for the registry's host.
func readPlatform(dir, host string) ([2]string, error) {
	b, err := os.ReadFile(filepath.Join(dir, ".dockerconfigjson"))
	if err != nil {
		return [2]string{}, err
	}
	var cfg struct {
		Auths map[string]struct {
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"auths"`
	}
	if json.Unmarshal(b, &cfg) != nil || cfg.Auths[host].Username == "" {
		return [2]string{}, errors.New("the platform's registry credential cannot be read")
	}
	return [2]string{cfg.Auths[host].Username, cfg.Auths[host].Password}, nil
}
