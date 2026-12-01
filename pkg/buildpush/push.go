package buildpush

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/shpyrd-io/shpyrd/pkg/registry"
)

// Kind says which side of a push failed.
type Kind string

const (
	// KindOutput: reading or verifying the build's output failed.
	KindOutput Kind = "build output"
	// KindRegistry: talking to the registry failed.
	KindRegistry Kind = "registry"
	// KindConfig: the arguments, the credential file or the trust bundle
	// are not usable.
	KindConfig Kind = "configuration"
)

// Error is a failure of a push, with the side it happened on.
type Error struct {
	Kind Kind
	Err  error
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %v", e.Kind, e.Err) }
func (e *Error) Unwrap() error { return e.Err }

func fail(k Kind, err error) error { return &Error{Kind: k, Err: err} }

// Options say what to push and where. Every field that names the
// destination comes from the caller of the command.
type Options struct {
	// Layout is the directory holding the build's OCI image layout.
	Layout string
	// Repository is host[:port]/name, without a tag or a digest.
	Repository string
	// Tag is the tag the image is pushed under.
	Tag string
	// DockerConfig is the path of a docker config file holding the
	// credential for the registry's host; empty means anonymous.
	DockerConfig string
	// Insecure allows plain HTTP to the registry. The default is TLS.
	Insecure bool
	// TrustBundle is the path of a PEM file of certificate authorities the
	// registry's certificate may chain to, besides the system's; the
	// command sets it from the buildtrust.EnvVar variable.
	TrustBundle string
}

var tagPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

// Push uploads the image of the layout to Repository:Tag and returns
// "<repository>@<digest>", the digest being the one the registry serves for
// the tag afterwards.
func Push(ctx context.Context, o Options) (string, error) {
	if !tagPattern.MatchString(o.Tag) {
		return "", fail(KindConfig, errors.New("invalid tag"))
	}
	repo, err := remote.NewRepository(o.Repository)
	if err != nil {
		return "", fail(KindConfig, fmt.Errorf("invalid repository: %w", err))
	}
	if repo.Reference.Reference != "" {
		return "", fail(KindConfig, errors.New("invalid repository: it must not name a tag or a digest"))
	}
	host, name := repo.Reference.Registry, repo.Reference.Repository

	lay, err := openLayout(o.Layout)
	if err != nil {
		return "", fail(KindOutput, err)
	}
	defer lay.close()
	img, err := lay.readImage()
	if err != nil {
		return "", fail(KindOutput, err)
	}

	var cred auth.Credential
	if o.DockerConfig != "" {
		data, err := os.ReadFile(o.DockerConfig)
		if err != nil {
			return "", fail(KindConfig, fmt.Errorf("docker config: %w", err))
		}
		c := registry.FromDockerConfig(host, data)
		cred = auth.Credential{Username: c.Username, Password: c.Password}
	}
	transport, err := newTransport(host, name, o.TrustBundle, o.Insecure)
	if err != nil {
		return "", fail(KindConfig, err)
	}
	repo.PlainHTTP = o.Insecure
	repo.Client = &auth.Client{
		Client:     &http.Client{Transport: transport},
		Cache:      auth.NewCache(),
		Credential: auth.StaticCredential(host, cred),
	}

	err = oras.CopyGraph(ctx, layoutSource{lay}, repo, img.root, oras.CopyGraphOptions{
		Concurrency:      1,
		MaxMetadataBytes: MaxMetadataBytes,
		FindSuccessors: func(_ context.Context, _ content.Fetcher, d ocispec.Descriptor) ([]ocispec.Descriptor, error) {
			return img.successors[d.Digest], nil
		},
	})
	if err != nil {
		return "", classify(err)
	}
	if err := repo.Tag(ctx, img.root, o.Tag); err != nil {
		return "", classify(err)
	}
	d, err := repo.Resolve(ctx, o.Tag)
	if err != nil {
		return "", fail(KindRegistry, err)
	}
	return o.Repository + "@" + d.Digest.String(), nil
}

// classify says whether an error of the copy came from the output (a blob
// that does not verify) or the registry.
func classify(err error) error {
	var oe *outputError
	if errors.As(err, &oe) {
		return fail(KindOutput, oe.err)
	}
	return fail(KindRegistry, err)
}

type outputError struct{ err error }

func (e *outputError) Error() string { return e.err.Error() }
func (e *outputError) Unwrap() error { return e.err }

// layoutSource serves the blobs of a layout to the copy, verifying each as
// it is read.
type layoutSource struct{ l *layout }

func (s layoutSource) Exists(_ context.Context, d ocispec.Descriptor) (bool, error) {
	f, err := s.l.openBlob(d)
	if err != nil {
		return false, nil
	}
	_ = f.Close()
	return true, nil
}

func (s layoutSource) Fetch(_ context.Context, d ocispec.Descriptor) (io.ReadCloser, error) {
	f, err := s.l.openBlob(d)
	if err != nil {
		return nil, &outputError{err}
	}
	return &verifyReader{f: f, d: d, h: d.Digest.Algorithm().Hash()}, nil
}

// verifyReader fails the read that reaches the end of a blob whose size or
// digest is not the declared one, and any read past the declared size.
type verifyReader struct {
	f *os.File
	d ocispec.Descriptor
	h interface {
		io.Writer
		Sum(b []byte) []byte
	}
	n int64
}

func (v *verifyReader) Read(p []byte) (int, error) {
	if v.n > v.d.Size {
		return 0, &outputError{fmt.Errorf("blob %s: larger than the declared size", v.d.Digest)}
	}
	if max := v.d.Size + 1 - v.n; int64(len(p)) > max {
		p = p[:max]
	}
	n, err := v.f.Read(p)
	v.n += int64(n)
	_, _ = v.h.Write(p[:n])
	if v.n > v.d.Size {
		return n, &outputError{fmt.Errorf("blob %s: larger than the declared size", v.d.Digest)}
	}
	if errors.Is(err, io.EOF) {
		got := digest.NewDigestFromBytes(v.d.Digest.Algorithm(), v.h.Sum(nil))
		if cerr := checkRead(v.d, v.n, got); cerr != nil {
			return n, &outputError{cerr}
		}
	}
	return n, err
}

func (v *verifyReader) Close() error { return v.f.Close() }

// newTransport builds the HTTP transport for one destination. It trusts the
// system's authorities plus those in bundle. It refuses any request to
// another host or to a repository other than name, except the token request
// to the service the destination registry names in its own challenge.
func newTransport(host, name, bundle string, insecure bool) (http.RoundTripper, error) {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.ResponseHeaderTimeout = 2 * time.Minute
	if bundle != "" {
		pem, err := os.ReadFile(bundle)
		if err != nil {
			return nil, fmt.Errorf("trust bundle: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("trust bundle: no certificates")
		}
		base.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return guard{base: base, host: host, name: name, prefix: "/v2/" + name + "/", insecure: insecure, realms: &realmSet{}}, nil
}

// realmSet holds the token service addresses the destination registry named
// in its own authentication challenges.
type realmSet struct {
	mu sync.Mutex
	m  map[string]bool
}

func (s *realmSet) add(realm string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]bool{}
	}
	s.m[realm] = true
}

func (s *realmSet) has(realm string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[realm]
}

// guard lets a request through only if it is for the destination host and,
// under /v2/, for the destination repository; or if it is a token request
// to the service the destination registry itself named, for the scope of
// the destination repository.
type guard struct {
	base         http.RoundTripper
	host, prefix string
	name         string
	insecure     bool
	realms       *realmSet
}

func (g guard) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.EqualFold(r.URL.Host, g.host) {
		if !g.tokenRequestAllowed(r) {
			return nil, errors.New("request outside the destination repository refused")
		}
		return g.base.RoundTrip(r)
	}
	p := r.URL.Path
	okPath := !strings.HasPrefix(p, "/v2/") || p == "/v2/" || strings.HasPrefix(p, g.prefix)
	if strings.Contains(p, "/../") || strings.HasSuffix(p, "/..") {
		okPath = false
	}
	if !okPath {
		return nil, errors.New("request outside the destination repository refused")
	}
	resp, err := g.base.RoundTrip(r)
	if err == nil && resp.StatusCode == http.StatusUnauthorized && g.realms != nil {
		for _, h := range resp.Header.Values("WWW-Authenticate") {
			if realm, ok := bearerRealm(h); ok {
				g.realms.add(realm)
			}
		}
	}
	return resp, err
}

// tokenRequestAllowed says r is a read of a token from the service the
// destination named, over TLS unless the push is insecure, asking for no
// scope but the destination repository's.
func (g guard) tokenRequestAllowed(r *http.Request) bool {
	if r.Method != http.MethodGet || r.URL.User != nil {
		return false
	}
	if r.URL.Scheme != "https" && !(g.insecure && r.URL.Scheme == "http") {
		return false
	}
	u := *r.URL
	u.RawQuery, u.Fragment = "", ""
	if !g.realms.has(u.String()) {
		return false
	}
	for k, vs := range r.URL.Query() {
		switch k {
		case "service", "account":
		case "scope":
			for _, v := range vs {
				if !g.scopeAllowed(v) {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

// scopeAllowed says scope is pull and push on the destination repository.
func (g guard) scopeAllowed(scope string) bool {
	rest, ok := strings.CutPrefix(scope, "repository:"+g.name+":")
	if !ok {
		return false
	}
	for _, a := range strings.Split(rest, ",") {
		if a != "pull" && a != "push" {
			return false
		}
	}
	return true
}

// bearerRealm reads the realm of a Bearer challenge, as an absolute URL
// without a query.
func bearerRealm(header string) (string, bool) {
	scheme, params, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	for _, kv := range strings.Split(params, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(kv), "=")
		if !ok || !strings.EqualFold(k, "realm") {
			continue
		}
		u, err := url.Parse(strings.Trim(v, `"`))
		if err != nil || u.Host == "" || u.User != nil {
			return "", false
		}
		u.RawQuery, u.Fragment = "", ""
		return u.String(), true
	}
	return "", false
}
