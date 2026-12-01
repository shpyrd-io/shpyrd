package buildpush

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// fakeRegistry is an in-process registry that records every request.
type fakeRegistry struct {
	mu        sync.Mutex
	blobs     map[string][]byte // repo + "@" + digest
	manifests map[string][]byte // repo + ":" + reference
	types     map[string]string // repo + ":" + digest
	paths     []string
	auths     []string
	uploads   map[string]*bytes.Buffer
	wantAuth  string // "user:pass" required when set
}

func newFakeRegistry() *fakeRegistry {
	return &fakeRegistry{blobs: map[string][]byte{}, manifests: map[string][]byte{}, types: map[string]string{}, uploads: map[string]*bytes.Buffer{}}
}

func (f *fakeRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths = append(f.paths, r.Method+" "+r.URL.RequestURI())
	if u, p, ok := r.BasicAuth(); ok {
		f.auths = append(f.auths, u+":"+p)
	} else {
		f.auths = append(f.auths, "")
	}
	if f.wantAuth != "" {
		u, p, ok := r.BasicAuth()
		if !ok || u+":"+p != f.wantAuth {
			w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/v2/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	if rest == "" {
		return
	}
	var repo, kind, ref string
	for _, k := range []string{"/blobs/uploads/", "/blobs/", "/manifests/"} {
		if i := strings.Index(rest, k); i >= 0 {
			repo, kind, ref = rest[:i], k, rest[i+len(k):]
			break
		}
	}
	switch kind {
	case "/blobs/uploads/":
		switch r.Method {
		case http.MethodPost:
			id := fmt.Sprint(len(f.uploads) + 1)
			f.uploads[id] = &bytes.Buffer{}
			if r.URL.Query().Get("mount") != "" {
				// A registry may complete a mount; the push never asks.
				w.Header().Set("Location", "/v2/"+repo+"/blobs/uploads/"+id)
				w.WriteHeader(http.StatusCreated)
				return
			}
			w.Header().Set("Location", "/v2/"+repo+"/blobs/uploads/"+id)
			w.WriteHeader(http.StatusAccepted)
		case http.MethodPatch:
			io.Copy(f.uploads[ref], r.Body)
			w.Header().Set("Location", "/v2/"+repo+"/blobs/uploads/"+ref)
			w.WriteHeader(http.StatusAccepted)
		case http.MethodPut:
			buf := f.uploads[ref]
			io.Copy(buf, r.Body)
			d := r.URL.Query().Get("digest")
			if digest.FromBytes(buf.Bytes()).String() != d {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f.blobs[repo+"@"+d] = buf.Bytes()
			w.Header().Set("Docker-Content-Digest", d)
			w.WriteHeader(http.StatusCreated)
		}
	case "/blobs/":
		b, ok := f.blobs[repo+"@"+ref]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Docker-Content-Digest", ref)
		w.Header().Set("Content-Length", fmt.Sprint(len(b)))
		if r.Method == http.MethodGet {
			w.Write(b)
		}
	case "/manifests/":
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			d := digest.FromBytes(b).String()
			f.manifests[repo+":"+ref] = b
			f.manifests[repo+":"+d] = b
			f.types[repo+":"+d] = r.Header.Get("Content-Type")
			w.Header().Set("Docker-Content-Digest", d)
			w.WriteHeader(http.StatusCreated)
		default:
			b, ok := f.manifests[repo+":"+ref]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", f.types[repo+":"+digest.FromBytes(b).String()])
			w.Header().Set("Docker-Content-Digest", digest.FromBytes(b).String())
			w.Header().Set("Content-Length", fmt.Sprint(len(b)))
			if r.Method == http.MethodGet {
				w.Write(b)
			}
		}
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeRegistry) manifestPuts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, p := range f.paths {
		if strings.HasPrefix(p, "PUT ") && strings.Contains(p, "/manifests/") {
			n++
		}
	}
	return n
}

// layoutFixture is a layout directory written by a test.
type layoutFixture struct {
	dir      string
	manifest ocispec.Descriptor
	config   ocispec.Descriptor
	layers   []ocispec.Descriptor
}

func (l *layoutFixture) blob(t *testing.T, mt string, b []byte) ocispec.Descriptor {
	t.Helper()
	d := ocispec.Descriptor{MediaType: mt, Digest: digest.FromBytes(b), Size: int64(len(b))}
	dir := filepath.Join(l.dir, "blobs", "sha256")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, d.Digest.Encoded()), b, 0o644); err != nil {
		t.Fatal(err)
	}
	return d
}

func (l *layoutFixture) writeIndex(t *testing.T, manifests ...ocispec.Descriptor) {
	t.Helper()
	write := func(name string, v any) {
		b, _ := json.Marshal(v)
		if err := os.WriteFile(filepath.Join(l.dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("oci-layout", ocispec.ImageLayout{Version: ocispec.ImageLayoutVersion})
	idx := ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: manifests}
	idx.SchemaVersion = 2
	write("index.json", idx)
}

func newLayout(t *testing.T) *layoutFixture {
	t.Helper()
	l := &layoutFixture{dir: t.TempDir()}
	l.config = l.blob(t, ocispec.MediaTypeImageConfig, []byte(`{"architecture":"amd64","os":"linux"}`))
	l.layers = []ocispec.Descriptor{l.blob(t, ocispec.MediaTypeImageLayerGzip, []byte("layer one")), l.blob(t, ocispec.MediaTypeImageLayerGzip, []byte("layer two"))}
	l.setManifest(t, l.config, l.layers)
	l.writeIndex(t, l.manifest)
	return l
}

func (l *layoutFixture) setManifest(t *testing.T, config ocispec.Descriptor, layers []ocispec.Descriptor) {
	t.Helper()
	m := ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: config, Layers: layers}
	m.SchemaVersion = 2
	b, _ := json.Marshal(m)
	l.manifest = l.blob(t, ocispec.MediaTypeImageManifest, b)
}

func (l *layoutFixture) corrupt(t *testing.T, d ocispec.Descriptor, b []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(l.dir, "blobs", "sha256", d.Digest.Encoded()), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func tlsRegistry(t *testing.T, f *fakeRegistry) (host, caFile string) {
	t.Helper()
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	caFile = filepath.Join(t.TempDir(), "ca.crt")
	pem := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caFile, pem, 0o644); err != nil {
		t.Fatal(err)
	}
	return strings.TrimPrefix(srv.URL, "https://"), caFile
}

func plainRegistry(t *testing.T, f *fakeRegistry) string {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

func dockerConfig(t *testing.T, host, user, pass string) string {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"auths": map[string]any{host: map[string]string{"username": user, "password": pass}}})
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPushUploadsToTheCallersRepositoryAndTag(t *testing.T) {
	f := newFakeRegistry()
	host := plainRegistry(t, f)
	l := newLayout(t)
	// Annotations in the output do not choose the destination.
	l.writeIndex(t, withAnnotations(l.manifest, map[string]string{
		ocispec.AnnotationRefName:  "other.example/elsewhere:evil",
		"io.containerd.image.name": "other.example/elsewhere:evil",
	}))

	ref, err := Push(context.Background(), Options{Layout: l.dir, Repository: host + "/team/app", Tag: "v1", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	want := host + "/team/app@" + l.manifest.Digest.String()
	if ref != want {
		t.Fatalf("ref = %q, want %q", ref, want)
	}
	if got := f.manifests["team/app:v1"]; digest.FromBytes(got) != l.manifest.Digest {
		t.Fatalf("tag v1 serves %s, want %s", digest.FromBytes(got), l.manifest.Digest)
	}
	for _, d := range append([]ocispec.Descriptor{l.config}, l.layers...) {
		if _, ok := f.blobs["team/app@"+d.Digest.String()]; !ok {
			t.Errorf("blob %s was not uploaded", d.Digest)
		}
	}
}

func withAnnotations(d ocispec.Descriptor, a map[string]string) ocispec.Descriptor {
	d.Annotations = a
	return d
}

func TestPushPrintsTheDigestTheRegistryServes(t *testing.T) {
	f := newFakeRegistry()
	host := plainRegistry(t, f)
	l := newLayout(t)
	ref, err := Push(context.Background(), Options{Layout: l.dir, Repository: host + "/app", Tag: "latest", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	served := digest.FromBytes(f.manifests["app:latest"])
	if !strings.HasSuffix(ref, "@"+served.String()) || !strings.HasPrefix(ref, host+"/app@sha256:") {
		t.Fatalf("ref = %q, registry serves %s", ref, served)
	}
}

func TestPushAuthenticatesFromDockerConfig(t *testing.T) {
	f := newFakeRegistry()
	f.wantAuth = "builder:s3cret"
	host, ca := tlsRegistry(t, f)
	l := newLayout(t)
	cfg := dockerConfig(t, host, "builder", "s3cret")
	if _, err := Push(context.Background(), Options{Layout: l.dir, Repository: host + "/app", Tag: "v1", DockerConfig: cfg, TrustBundle: ca}); err != nil {
		t.Fatal(err)
	}
	// The credential for another host is not used.
	other := dockerConfig(t, "registry.example", "builder", "s3cret")
	_, err := Push(context.Background(), Options{Layout: l.dir, Repository: host + "/app", Tag: "v2", DockerConfig: other, TrustBundle: ca})
	if err == nil || !strings.Contains(err.Error(), "registry") {
		t.Fatalf("push without a credential for the host: err = %v", err)
	}
}

func TestPushTrustsTheBundleCA(t *testing.T) {
	f := newFakeRegistry()
	host, ca := tlsRegistry(t, f)
	l := newLayout(t)
	if _, err := Push(context.Background(), Options{Layout: l.dir, Repository: host + "/app", Tag: "v1", TrustBundle: ca}); err != nil {
		t.Fatalf("with the bundle: %v", err)
	}
	_, err := Push(context.Background(), Options{Layout: l.dir, Repository: host + "/app", Tag: "v2"})
	if err == nil {
		t.Fatal("a certificate from an unknown authority was accepted")
	}
	if e := new(Error); !asError(err, &e) || e.Kind != KindRegistry {
		t.Fatalf("err = %v, want a registry error", err)
	}
}

func asError(err error, target **Error) bool {
	e, ok := err.(*Error)
	if ok {
		*target = e
	}
	return ok
}

func TestPushUsesPlainHTTPOnlyWhenInsecure(t *testing.T) {
	f := newFakeRegistry()
	host := plainRegistry(t, f)
	l := newLayout(t)
	_, err := Push(context.Background(), Options{Layout: l.dir, Repository: host + "/app", Tag: "v1"})
	if err == nil {
		t.Fatal("a plain-HTTP registry was used without the insecure setting")
	}
	if len(f.paths) != 0 && f.manifestPuts() != 0 {
		t.Fatalf("requests were served over plain HTTP: %v", f.paths)
	}
	if _, err := Push(context.Background(), Options{Layout: l.dir, Repository: host + "/app", Tag: "v1", Insecure: true}); err != nil {
		t.Fatalf("insecure: %v", err)
	}
}

func TestPushRefusesBadOutput(t *testing.T) {
	cases := map[string]func(t *testing.T, l *layoutFixture){
		"symlinked blob": func(t *testing.T, l *layoutFixture) {
			p := filepath.Join(l.dir, "blobs", "sha256", l.layers[0].Digest.Encoded())
			target := filepath.Join(t.TempDir(), "x")
			os.WriteFile(target, []byte("layer one"), 0o644)
			os.Remove(p)
			if err := os.Symlink(target, p); err != nil {
				t.Skip(err)
			}
		},
		"symlinked blobs directory": func(t *testing.T, l *layoutFixture) {
			outside := t.TempDir()
			os.Rename(filepath.Join(l.dir, "blobs", "sha256"), filepath.Join(outside, "sha256"))
			os.RemoveAll(filepath.Join(l.dir, "blobs"))
			if err := os.Symlink(outside, filepath.Join(l.dir, "blobs")); err != nil {
				t.Skip(err)
			}
		},
		"symlinked index": func(t *testing.T, l *layoutFixture) {
			b, _ := os.ReadFile(filepath.Join(l.dir, "index.json"))
			target := filepath.Join(t.TempDir(), "index.json")
			os.WriteFile(target, b, 0o644)
			os.Remove(filepath.Join(l.dir, "index.json"))
			if err := os.Symlink(target, filepath.Join(l.dir, "index.json")); err != nil {
				t.Skip(err)
			}
		},
		"path leaving the layout": func(t *testing.T, l *layoutFixture) {
			m := ocispec.Manifest{Config: l.config, Layers: []ocispec.Descriptor{{MediaType: ocispec.MediaTypeImageLayer, Digest: "sha256:../../../etc/passwd", Size: 1}}}
			m.SchemaVersion = 2
			m.MediaType = ocispec.MediaTypeImageManifest
			b, _ := json.Marshal(m)
			l.manifest = l.blob(t, ocispec.MediaTypeImageManifest, b)
			l.writeIndex(t, l.manifest)
		},
		"blob with another content": func(t *testing.T, l *layoutFixture) {
			l.corrupt(t, l.layers[1], []byte("layer 2!!"))
		},
		"blob larger than declared": func(t *testing.T, l *layoutFixture) {
			l.corrupt(t, l.layers[1], []byte("layer two and more"))
		},
		"blob smaller than declared": func(t *testing.T, l *layoutFixture) {
			l.corrupt(t, l.layers[1], []byte("layer"))
		},
		"manifest with another content": func(t *testing.T, l *layoutFixture) {
			l.corrupt(t, l.manifest, bytes.Repeat([]byte(" "), int(l.manifest.Size)))
		},
		"config larger than the bound": func(t *testing.T, l *layoutFixture) {
			big := l.blob(t, ocispec.MediaTypeImageConfig, bytes.Repeat([]byte(" "), MaxMetadataBytes+1))
			l.setManifest(t, big, l.layers)
			l.writeIndex(t, l.manifest)
		},
		"manifest larger than the bound": func(t *testing.T, l *layoutFixture) {
			big := bytes.Repeat([]byte(" "), MaxMetadataBytes+1)
			l.manifest = l.blob(t, ocispec.MediaTypeImageManifest, big)
			l.writeIndex(t, l.manifest)
		},
		"index larger than the bound": func(t *testing.T, l *layoutFixture) {
			big := bytes.Repeat([]byte(" "), MaxMetadataBytes+1)
			os.WriteFile(filepath.Join(l.dir, "index.json"), big, 0o644)
		},
		"no image": func(t *testing.T, l *layoutFixture) { l.writeIndex(t) },
		"two images": func(t *testing.T, l *layoutFixture) {
			l.writeIndex(t, l.manifest, l.manifest)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeRegistry()
			host := plainRegistry(t, f)
			l := newLayout(t)
			mutate(t, l)
			_, err := Push(context.Background(), Options{Layout: l.dir, Repository: host + "/app", Tag: "v1", Insecure: true})
			if err == nil {
				t.Fatal("push succeeded")
			}
			if e := new(Error); !asError(err, &e) || e.Kind != KindOutput {
				t.Fatalf("err = %v, want a build output error", err)
			}
			if n := f.manifestPuts(); n != 0 {
				t.Fatalf("%d manifests uploaded", n)
			}
			if len(f.paths) != 0 {
				t.Fatalf("the registry was contacted: %v", f.paths)
			}
		})
	}
}

func TestPushMissingLayoutIsAnOutputError(t *testing.T) {
	_, err := Push(context.Background(), Options{Layout: filepath.Join(t.TempDir(), "none"), Repository: "registry.example/app", Tag: "v1"})
	if e := new(Error); !asError(err, &e) || e.Kind != KindOutput {
		t.Fatalf("err = %v, want a build output error", err)
	}
}

func TestUploadReaderVerifiesWhatItReads(t *testing.T) {
	// A blob that changes between the check and the upload fails the read
	// that feeds the upload.
	l := newLayout(t)
	lay, err := openLayout(l.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lay.close()
	l.corrupt(t, l.layers[0], []byte("layer ONE"))
	r, err := layoutSource{lay}.Fetch(context.Background(), l.layers[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r); err == nil {
		t.Fatal("changed blob read without error")
	}
}

func TestPushSendsRequestsOnlyToTheDestinationRepository(t *testing.T) {
	f := newFakeRegistry()
	host := plainRegistry(t, f)
	l := newLayout(t)
	// A descriptor naming URLs and a foreign repository changes nothing.
	l.layers[0].URLs = []string{"http://" + host + "/v2/elsewhere/blobs/x", "https://other.example/blob"}
	l.setManifest(t, l.config, l.layers)
	l.writeIndex(t, l.manifest)
	if _, err := Push(context.Background(), Options{Layout: l.dir, Repository: host + "/team/app", Tag: "v1", Insecure: true}); err != nil {
		t.Fatal(err)
	}
	if len(f.paths) == 0 {
		t.Fatal("no requests recorded")
	}
	for _, p := range f.paths {
		_, uri, _ := strings.Cut(p, " ")
		if uri != "/v2/" && !strings.HasPrefix(uri, "/v2/team/app/") {
			t.Errorf("request outside the destination repository: %s", p)
		}
		if strings.Contains(uri, "mount=") || strings.Contains(uri, "from=") {
			t.Errorf("cross-repository mount requested: %s", p)
		}
	}
}

func TestGuardRefusesOtherHostsAndRepositories(t *testing.T) {
	g := guard{base: http.DefaultTransport, host: "registry.example", prefix: "/v2/team/app/"}
	for _, u := range []string{
		"https://other.example/v2/team/app/blobs/x",
		"https://registry.example/v2/team/other/blobs/x",
		"https://registry.example/v2/team/app/../other/blobs/x",
		"https://registry.example/v2/team/application/blobs/x",
	} {
		req, _ := http.NewRequest(http.MethodGet, u, nil)
		if _, err := g.RoundTrip(req); err == nil || !strings.Contains(err.Error(), "refused") {
			t.Errorf("%s: err = %v, want a refusal", u, err)
		}
	}
}

func TestPushErrorsSayWhichSideFailed(t *testing.T) {
	l := newLayout(t)
	// The registry fails.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	_, err := Push(context.Background(), Options{Layout: l.dir, Repository: host + "/app", Tag: "v1", Insecure: true})
	if err == nil || !strings.HasPrefix(err.Error(), "registry: ") {
		t.Fatalf("err = %v, want a message starting with %q", err, "registry: ")
	}
	// The output fails.
	l.corrupt(t, l.layers[0], []byte("nope"))
	_, err = Push(context.Background(), Options{Layout: l.dir, Repository: host + "/app", Tag: "v1", Insecure: true})
	if err == nil || !strings.HasPrefix(err.Error(), "build output: ") {
		t.Fatalf("err = %v, want a message starting with %q", err, "build output: ")
	}
}

func TestPushValidatesTheDestination(t *testing.T) {
	l := newLayout(t)
	for _, o := range []Options{
		{Repository: "registry.example/app", Tag: "bad tag"},
		{Repository: "registry.example/app", Tag: "../x"},
		{Repository: "registry.example/app:other", Tag: "v1"},
		{Repository: "registry.example/app@sha256:" + strings.Repeat("a", 64), Tag: "v1"},
		{Repository: "not a repository", Tag: "v1"},
	} {
		o.Layout = l.dir
		_, err := Push(context.Background(), o)
		if e := new(Error); !asError(err, &e) || e.Kind != KindConfig {
			t.Errorf("%+v: err = %v, want a configuration error", o, err)
		}
	}
}

func TestMainWritesTheReport(t *testing.T) {
	f := newFakeRegistry()
	host := plainRegistry(t, f)
	l := newLayout(t)
	dir := t.TempDir()
	rev := filepath.Join(dir, "revision")
	log := filepath.Join(dir, "termination-log")
	os.WriteFile(rev, []byte("0123abc\n"), 0o644)
	var out, errOut bytes.Buffer
	err := Main([]string{"--layout", l.dir, "--repository", host + "/app", "--tag", "v1", "--insecure", "--revision-file", rev, "--termination-log", log}, &out, &errOut)
	if err != nil {
		t.Fatal(err)
	}
	want := host + "/app@" + l.manifest.Digest.String()
	if strings.TrimSpace(out.String()) != want {
		t.Fatalf("stdout = %q, want %q", out.String(), want)
	}
	b, _ := os.ReadFile(log)
	var rep Report
	if err := json.Unmarshal(b, &rep); err != nil || rep.Image != want || rep.Revision != "0123abc" {
		t.Fatalf("report = %s (%v)", b, err)
	}
}

func TestMainWritesNoReportOnFailure(t *testing.T) {
	l := newLayout(t)
	l.corrupt(t, l.layers[0], []byte("nope"))
	dir := t.TempDir()
	rev := filepath.Join(dir, "revision")
	log := filepath.Join(dir, "termination-log")
	os.WriteFile(rev, []byte("0123abc"), 0o644)
	err := Main([]string{"--layout", l.dir, "--repository", "registry.example/app", "--tag", "v1", "--revision-file", rev, "--termination-log", log}, io.Discard, io.Discard)
	if err == nil {
		t.Fatal("no error")
	}
	if _, err := os.Stat(log); err == nil {
		t.Fatal("a report was written for a failed push")
	}
}

func TestMainUsage(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"--layout", "x", "--repository", "r/a"},
		{"--layout", "x", "--repository", "r/a", "--tag", "v", "--termination-log", "/tmp/x"},
		{"--layout", "x", "--repository", "r/a", "--tag", "v", "extra"},
	} {
		err := Main(args, io.Discard, io.Discard)
		if _, ok := err.(*UsageError); !ok {
			t.Errorf("%v: err = %v, want a usage error", args, err)
		}
	}
}

// A revision label never fails a push: a plain label is reported as it is,
// encoded as JSON, and one that is not (too long, control characters,
// invalid UTF-8) is reported as none.
func TestMainReportsTheRevisionLabelOrNone(t *testing.T) {
	for _, tc := range []struct{ name, file, want string }{
		{"a commit", "0123abc", "0123abc"},
		{"an archive label", "restored archive", "restored archive"},
		{"a plus sign", "v1.2+hotfix", "v1.2+hotfix"},
		{"a colon and a space", "fix: thing", "fix: thing"},
		{"a non-ASCII word", "versão açaí 日本", "versão açaí 日本"},
		{"quotes and markup", `a","image":"x <b>&`, `a","image":"x <b>&`},
		{"empty", "", ""},
		{"a trailing newline", "v2\n", "v2"},
		{"too long", strings.Repeat("a", 257), ""},
		{"the longest", strings.Repeat("a", 256), strings.Repeat("a", 256)},
		{"a control character", "a\x00b", ""},
		{"a line break inside", "a\nb", ""},
		{"invalid UTF-8", "a\xffb", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeRegistry()
			host := plainRegistry(t, f)
			l := newLayout(t)
			dir := t.TempDir()
			rev, log := filepath.Join(dir, "revision"), filepath.Join(dir, "termination-log")
			os.WriteFile(rev, []byte(tc.file), 0o644)
			err := Main([]string{"--layout", l.dir, "--repository", host + "/app", "--tag", "v1", "--insecure", "--revision-file", rev, "--termination-log", log}, io.Discard, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := os.ReadFile(log)
			var rep Report
			if err := json.Unmarshal(b, &rep); err != nil || rep.Revision != tc.want || !strings.HasPrefix(rep.Image, host+"/app@sha256:") {
				t.Errorf("report %s (%v), want revision %q", b, err, tc.want)
			}
			if !ValidRevision(rep.Revision) {
				t.Errorf("the report carries a revision the controller refuses: %q", rep.Revision)
			}
		})
	}
}

func TestPushUploadsAnImageIndexWithItsManifests(t *testing.T) {
	f := newFakeRegistry()
	host := plainRegistry(t, f)
	l := newLayout(t)
	child := l.manifest
	ix := ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{child}}
	ix.SchemaVersion = 2
	b, _ := json.Marshal(ix)
	root := l.blob(t, ocispec.MediaTypeImageIndex, b)
	l.writeIndex(t, root)
	ref, err := Push(context.Background(), Options{Layout: l.dir, Repository: host + "/app", Tag: "v1", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	if ref != host+"/app@"+root.Digest.String() {
		t.Fatalf("ref = %q", ref)
	}
	if _, ok := f.manifests["app:"+child.Digest.String()]; !ok {
		t.Fatal("the index's manifest was not uploaded")
	}
}

// The registry may name a token service in its challenge, on another host:
// the push asks it for a token, for the destination repository's scope
// only, and sends every other request to the destination.
func TestPushGetsATokenFromTheServiceTheRegistryNames(t *testing.T) {
	var tokenMu sync.Mutex
	var tokenRequests []string
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenMu.Lock()
		tokenRequests = append(tokenRequests, r.Method+" "+r.URL.RequestURI())
		tokenMu.Unlock()
		w.Write([]byte(`{"token":"granted"}`))
	}))
	defer tokens.Close()

	f := newFakeRegistry()
	var registryPaths []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		registryPaths = append(registryPaths, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer granted" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+tokens.URL+`/token",service="registry.test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.ServeHTTP(w, r)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	l := newLayout(t)
	if _, err := Push(context.Background(), Options{Layout: l.dir, Repository: host + "/team/app", Tag: "v1", Insecure: true}); err != nil {
		t.Fatal(err)
	}
	if len(tokenRequests) == 0 {
		t.Fatal("no token requested")
	}
	for _, q := range tokenRequests {
		if !strings.HasPrefix(q, "GET /token?") || !strings.Contains(q, "scope=repository%3Ateam%2Fapp%3Apull%2Cpush") && !strings.Contains(q, "scope=repository%3Ateam%2Fapp%3Apush%2Cpull") && !strings.Contains(q, "scope=repository%3Ateam%2Fapp%3Apull") {
			t.Errorf("token request: %s", q)
		}
	}
	for _, p := range registryPaths {
		_, uri, _ := strings.Cut(p, " ")
		if uri != "/v2/" && !strings.HasPrefix(uri, "/v2/team/app/") {
			t.Errorf("request outside the destination repository: %s", p)
		}
	}
}

// A token service the registry did not name, a scope for another
// repository, a service over plain HTTP without --insecure, and anything but
// a read of a token are refused.
func TestGuardAllowsOnlyTheNamedTokenService(t *testing.T) {
	newGuard := func(insecure bool) guard {
		g := guard{base: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: http.NoBody, Header: http.Header{}}, nil
		}), host: "registry.example", name: "team/app", prefix: "/v2/team/app/", insecure: insecure, realms: &realmSet{}}
		g.realms.add("https://auth.example/token")
		g.realms.add("http://auth.example/plain")
		return g
	}
	for _, tc := range []struct {
		name, method, url string
		insecure, ok      bool
	}{
		{"the named service", "GET", "https://auth.example/token?service=r&scope=repository:team/app:pull,push", false, true},
		{"the named service, read only", "GET", "https://auth.example/token?service=r&scope=repository:team/app:pull", false, true},
		{"no scope", "GET", "https://auth.example/token?service=r", false, true},
		{"another repository's scope", "GET", "https://auth.example/token?scope=repository:team/other:pull", false, false},
		{"a longer repository's scope", "GET", "https://auth.example/token?scope=repository:team/app2:pull", false, false},
		{"a second scope", "GET", "https://auth.example/token?scope=repository:team/app:pull&scope=repository:x/y:pull", false, false},
		{"another action", "GET", "https://auth.example/token?scope=repository:team/app:delete", false, false},
		{"another parameter", "GET", "https://auth.example/token?next=https://elsewhere.example", false, false},
		{"a service that was not named", "GET", "https://elsewhere.example/token?service=r", false, false},
		{"another path on the named host", "GET", "https://auth.example/other", false, false},
		{"a post", "POST", "https://auth.example/token", false, false},
		{"plain HTTP without --insecure", "GET", "http://auth.example/plain", false, false},
		{"plain HTTP with --insecure", "GET", "http://auth.example/plain", true, true},
		{"an address with a credential", "GET", "https://u:p@auth.example/token", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(tc.method, tc.url, nil)
			_, err := newGuard(tc.insecure).RoundTrip(req)
			if (err == nil) != tc.ok {
				t.Errorf("err = %v, want allowed = %v", err, tc.ok)
			}
		})
	}
	// A challenge is believed only from the destination host.
	g := newGuard(false)
	g.realms = &realmSet{}
	g.base = roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 401, Body: http.NoBody, Header: http.Header{"Www-Authenticate": {`Bearer realm="https://auth.example/token"`}}}, nil
	})
	req, _ := http.NewRequest("GET", "https://registry.example/v2/", nil)
	if _, err := g.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	req, _ = http.NewRequest("GET", "https://auth.example/token?service=r", nil)
	if _, err := g.RoundTrip(req); err != nil {
		t.Errorf("the realm the registry named: %v", err)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAnIndexWithNoImageIsRefused(t *testing.T) {
	l := newLayout(t)
	ix := ocispec.Index{MediaType: ocispec.MediaTypeImageIndex}
	ix.SchemaVersion = 2
	b, _ := json.Marshal(ix)
	root := l.blob(t, ocispec.MediaTypeImageIndex, b)
	l.writeIndex(t, root)
	_, err := Push(context.Background(), Options{Layout: l.dir, Repository: "registry.example/app", Tag: "v1"})
	if err == nil || !strings.HasPrefix(err.Error(), "build output: ") {
		t.Fatalf("err = %v", err)
	}
}
