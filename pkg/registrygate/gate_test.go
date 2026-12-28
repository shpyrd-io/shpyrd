package registrygate

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/shpyrd-io/shpyrd/pkg/imagescope"
)

var (
	testKey = []byte(strings.Repeat("k", MinKey))
	acme    = imagescope.NewRecord("k1", "shop")
)

// upstream is a registry that says what it was asked.
type upstream struct {
	asked []string // method, path and parameters, form ones included
	users []string
	types []string
	hosts []string
	named []string // hosts other headers name
}

func (u *upstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	user, password, ok := r.BasicAuth()
	if !ok || user+":"+password != "shpyrd:platform-secret" {
		w.Header().Set("WWW-Authenticate", `Basic realm="shpyrd"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	u.types = append(u.types, r.Header.Get("Content-Type"))
	mount := r.FormValue("mount") + "<" + r.FormValue("from") // as the registry reads them
	u.asked = append(u.asked, r.Method+" "+r.URL.EscapedPath()+" "+mount)
	u.named = append(u.named, r.Header.Get("Forwarded")+r.Header.Get("X-Forwarded-Host")+r.Header.Get("X-Forwarded-Proto"))
	u.users, u.hosts = append(u.users, user), append(u.hosts, r.Host)
	w.WriteHeader(http.StatusAccepted)
}

func newGate(t *testing.T) (*Gate, *upstream) {
	t.Helper()
	u := &upstream{}
	srv := httptest.NewServer(u)
	t.Cleanup(srv.Close)
	at, _ := url.Parse(srv.URL)
	return &Gate{
		Upstream: at, Transport: http.DefaultTransport,
		Keys:     func() ([][]byte, error) { return [][]byte{testKey}, nil },
		Platform: func() (string, string, error) { return "shpyrd", "platform-secret", nil },
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, u
}

func ask(g *Gate, user, password, method, target string, body io.Reader, contentType string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "https://10.96.0.50:5000"+target, body)
	if user != "" {
		req.SetBasicAuth(user, password)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	return rec
}

func TestAProjectReachesItsOwnRepositories(t *testing.T) {
	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	user, password, err := Credential(testKey, acme)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/v2/", 202},
		{"HEAD", "/v2/apps/k1/shop/manifests/b1", 202},
		{"GET", "/v2/apps/k1/shop/manifests/" + digest, 202},
		{"PUT", "/v2/apps/k1/shop/manifests/latest", 202},
		{"DELETE", "/v2/apps/k1/shop/manifests/" + digest, 202},
		{"GET", "/v2/apps/k1/shop/blobs/" + digest, 202},
		{"POST", "/v2/apps/k1/shop/blobs/uploads/", 202},
		{"PATCH", "/v2/apps/k1/shop/blobs/uploads/6f2c-1?_state=abc", 202},
		{"GET", "/v2/apps/k1/shop/tags/list", 202},
		{"GET", "/v2/apps/k1/shop/referrers/" + digest, 202},
		{"PUT", "/v2/apps/k1/shop/builder/manifests/b1", 202},
		{"PUT", "/v2/build-cache/k1/shop/manifests/latest", 202},
		{"GET", "/v2/shpyrd/builder/manifests/latest", 202},
		{"HEAD", "/v2/shpyrd/builder/blobs/" + digest, 202},

		{"PUT", "/v2/shpyrd/builder/manifests/latest", 403},
		{"POST", "/v2/shpyrd/builder/blobs/uploads/", 403},
		{"GET", "/v2/_catalog", 403},
		{"GET", "/v2/apps/k1/other/manifests/b1", 403},
		{"GET", "/v2/apps/k1/shop2/manifests/b1", 403},
		{"GET", "/v2/apps/k1/shop-2/tags/list", 403},
		{"GET", "/v2/apps/k1/tags/list", 403},
		{"GET", "/v2/apps/k2/shop/blobs/" + digest, 403},
		{"POST", "/v2/", 403},
		{"OPTIONS", "/v2/apps/k1/shop/manifests/b1", 403},
		{"GET", "/v2/apps/k1/shop/../other/manifests/b1", 403},
		{"GET", "/v2/apps/k1/shop/%2e%2e/other/manifests/b1", 403},
		{"GET", "/v2/apps/k1/shop%2f..%2fother/manifests/b1", 403},
		{"GET", "/v2/apps/k1/shop//manifests/b1", 403},
		{"GET", "/v2/apps/k1/shop/manifests/b1/../../../other/manifests/b1", 403},
		{"GET", "//v2/apps/k1/shop/manifests/b1", 403},
		{"GET", "/debug/vars", 403},
		{"GET", "/", 403},
	} {
		g, u := newGate(t)
		rec := ask(g, user, password, tc.method, tc.path, nil, "")
		if rec.Code != tc.want {
			t.Errorf("%s %s = %d %s, want %d", tc.method, tc.path, rec.Code, rec.Body, tc.want)
		}
		if tc.want == 202 && (len(u.users) != 1 || u.users[0] != "shpyrd" || u.hosts[0] != "10.96.0.50:5000") {
			t.Errorf("%s %s: asked as %v at %v", tc.method, tc.path, u.users, u.hosts)
		}
		if tc.want != 202 && len(u.asked) != 0 {
			t.Errorf("%s %s reached the registry: %v", tc.method, tc.path, u.asked)
		}
		if tc.want == 403 && !strings.Contains(rec.Body.String(), `"code":"DENIED"`) {
			t.Errorf("%s %s: %s", tc.method, tc.path, rec.Body)
		}
	}
}

// The path the registry reads is the one that was judged.
func TestAnotherSpellingIsWrittenPlain(t *testing.T) {
	g, u := newGate(t)
	user, password, _ := Credential(testKey, acme)
	if rec := ask(g, user, password, "GET", "/v2/apps/k1/%73hop/manifests/b1", nil, ""); rec.Code != 202 || u.asked[0] != "GET /v2/apps/k1/shop/manifests/b1 <" {
		t.Errorf("%d %v", rec.Code, u.asked)
	}
}

func TestALayerComesOnlyFromWhatTheProjectReads(t *testing.T) {
	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	user, password, _ := Credential(testKey, acme)
	const form = "application/x-www-form-urlencoded"
	for _, tc := range []struct{ name, query, body, contentType, want string }{
		{"its cache", "?mount=" + digest + "&from=build-cache/k1/shop", "", "", digest + "<build-cache/k1/shop"},
		{"the shared builder", "?mount=" + digest + "&from=shpyrd%2Fbuilder", "", "", digest + "<shpyrd/builder"},
		{"another project", "?mount=" + digest + "&from=apps/k2/shop", "", "", "<"},
		{"no repository", "?mount=" + digest, "", "", "<"},
		{"not a repository", "?mount=" + digest + "&from=apps/k1/shop/../../k2/shop", "", "", "<"},
		{"named twice", "?mount=" + digest + "&from=apps/k1/shop&from=apps/k2/shop", "", "", "<"},
		{"in a form", "", "mount=" + digest + "&from=apps/k2/shop", form, "<"},
		{"in a form, with another in the address", "?mount=" + digest + "&from=apps/k1/shop", "from=apps/k2/shop", form + "; charset=utf-8", digest + "<apps/k1/shop"},
		{"in a form of parts", "", "--b\r\nContent-Disposition: form-data; name=\"mount\"\r\n\r\n" + digest + "\r\n--b\r\nContent-Disposition: form-data; name=\"from\"\r\n\r\napps/k2/shop\r\n--b--\r\n", "multipart/form-data; boundary=b", "<"},
	} {
		g, u := newGate(t)
		rec := ask(g, user, password, "POST", "/v2/apps/k1/shop/blobs/uploads/"+tc.query, bytes.NewBufferString(tc.body), tc.contentType)
		if rec.Code != 202 || len(u.asked) != 1 || u.asked[0] != "POST /v2/apps/k1/shop/blobs/uploads/ "+tc.want {
			t.Errorf("%s: %d %v, want %s", tc.name, rec.Code, u.asked, tc.want)
		}
	}
	// The type of a manifest is the registry's to read.
	g, u := newGate(t)
	const manifest = "application/vnd.oci.image.manifest.v1+json"
	if ask(g, user, password, "PUT", "/v2/apps/k1/shop/manifests/b1", strings.NewReader("{}"), manifest); u.types[0] != manifest {
		t.Errorf("manifest type = %v", u.types)
	}
}

func TestOnlyAGenuineCredentialIsAProjects(t *testing.T) {
	g, u := newGate(t)
	user, password, _ := Credential(testKey, acme)
	other, _, _ := Credential(testKey, imagescope.NewRecord("k2", "shop"))
	oldKey := []byte(strings.Repeat("o", MinKey))
	_, oldPassword, _ := Credential(oldKey, acme)
	short := "short"
	for what, c := range map[string][2]string{
		"another's name": {other, password}, "no password": {user, ""}, "a wrong one": {user, strings.Repeat("0", 64)},
		"another key's": {user, oldPassword}, "a short key's": {user, sign([]byte(short), user)},
		"not a record": {"project.x", sign(testKey, "project.x")}, "the bare prefix": {"project.", sign(testKey, "project.")},
	} {
		if rec := ask(g, c[0], c[1], "GET", "/v2/", nil, ""); rec.Code != 401 || rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%s: %d", what, rec.Code)
		}
	}
	if len(u.asked) != 0 {
		t.Errorf("reached the registry: %v", u.asked)
	}
	// During a change of key both are good.
	g.Keys = func() ([][]byte, error) { return [][]byte{testKey, oldKey, []byte(short)}, nil }
	if rec := ask(g, user, oldPassword, "GET", "/v2/", nil, ""); rec.Code != 202 {
		t.Errorf("the other key's credential: %d", rec.Code)
	}
	if rec := ask(g, user, sign([]byte(short), user), "GET", "/v2/", nil, ""); rec.Code != 401 {
		t.Errorf("a short key's credential: %d", rec.Code)
	}
	if _, _, err := Credential([]byte(short), acme); err == nil {
		t.Error("a credential was made with a short key")
	}
	if _, _, err := Credential(testKey, imagescope.Record{Image: "apps/k1/shop,x", Cache: "y"}); err == nil {
		t.Error("a credential was made for repositories that do not read back")
	}
}

// Anyone else's request is the registry's to judge, unchanged.
func TestOtherRequestsPassThrough(t *testing.T) {
	g, u := newGate(t)
	if rec := ask(g, "", "", "GET", "/v2/", nil, ""); rec.Code != 401 || !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Basic") {
		t.Errorf("no credential: %d %v", rec.Code, rec.Header())
	}
	if rec := ask(g, "shpyrd", "wrong", "GET", "/v2/_catalog", nil, ""); rec.Code != 401 {
		t.Errorf("a wrong platform credential: %d", rec.Code)
	}
	if rec := ask(g, "shpyrd", "platform-secret", "POST", "/v2/apps/k2/shop/blobs/uploads/?mount=x&from=apps/k1/shop", nil, ""); rec.Code != 202 || u.asked[0] != "POST /v2/apps/k2/shop/blobs/uploads/ x<apps/k1/shop" {
		t.Errorf("the platform's: %d %v", rec.Code, u.asked)
	}
}

func TestWhatTheGateCannotReadRefuses(t *testing.T) {
	user, password, _ := Credential(testKey, acme)
	g, u := newGate(t)
	g.Keys = func() ([][]byte, error) { return nil, errors.New("gone") }
	if rec := ask(g, user, password, "GET", "/v2/", nil, ""); rec.Code != 503 {
		t.Errorf("without keys: %d", rec.Code)
	}
	g, _ = newGate(t)
	g.Platform = func() (string, string, error) { return "", "", errors.New("gone") }
	if rec := ask(g, user, password, "GET", "/v2/", nil, ""); rec.Code != 503 {
		t.Errorf("without the platform's credential: %d", rec.Code)
	}
	if len(u.asked) != 0 {
		t.Errorf("reached the registry: %v", u.asked)
	}
}

func TestReadyFollowsTheRegistry(t *testing.T) {
	g, _ := newGate(t)
	if rec := ask(g, "", "", "GET", ReadyPath, nil, ""); rec.Code != 200 {
		t.Errorf("ready = %d", rec.Code)
	}
	g.Upstream = &url.URL{Scheme: "http", Host: "127.0.0.1:1"}
	if rec := ask(g, "", "", "GET", ReadyPath, nil, ""); rec.Code != 503 {
		t.Errorf("ready without a registry = %d", rec.Code)
	}
	if rec := ask(g, "shpyrd", "platform-secret", "GET", "/v2/", nil, ""); rec.Code != 502 {
		t.Errorf("without a registry = %d", rec.Code)
	}
}

// A registry that answers with a fault of its own does not serve.
func TestAFaultyRegistryIsNotReady(t *testing.T) {
	for status, want := range map[int]int{200: 200, 401: 200, 500: 503, 503: 503} {
		g, _ := newGate(t)
		g.Transport = answers(status)
		if rec := ask(g, "", "", "GET", ReadyPath, nil, ""); rec.Code != want {
			t.Errorf("the registry answers %d: ready is %d, want %d", status, rec.Code, want)
		}
	}
}

type answers int

func (a answers) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: int(a), Header: http.Header{}, Body: http.NoBody, Request: r}, nil
}

// The registry writes upload addresses with the host it is told; a caller
// does not choose it with a header.
func TestACallerDoesNotNameTheHost(t *testing.T) {
	g, u := newGate(t)
	user, password, _ := Credential(testKey, acme)
	for _, c := range [][2]string{{user, password}, {"shpyrd", "platform-secret"}} {
		req := httptest.NewRequest("POST", "https://10.96.0.50:5000/v2/apps/k1/shop/blobs/uploads/", nil)
		req.SetBasicAuth(c[0], c[1])
		req.Header.Set("Forwarded", "host=elsewhere.test;proto=http")
		req.Header.Set("X-Forwarded-Host", "elsewhere.test")
		req.Header.Set("X-Forwarded-Proto", "http")
		g.ServeHTTP(httptest.NewRecorder(), req)
	}
	for i := range u.hosts {
		if u.hosts[i] != "10.96.0.50:5000" || u.named[i] != "" {
			t.Errorf("the registry is told host %q and %q", u.hosts[i], u.named[i])
		}
	}
	if len(u.hosts) != 2 {
		t.Errorf("%d requests reached the registry", len(u.hosts))
	}
}
