package registrygate

import (
	"encoding/json"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"

	"github.com/shpyrd-io/shpyrd/pkg/imagescope"
)

// ReadyPath answers whether the registry behind the gate does; it is not a
// path of the registry's API.
const ReadyPath = "/-/ready"

// Gate judges every request to the registry.
type Gate struct {
	// Upstream is the registry, on an address only its pod reaches.
	Upstream *url.URL
	// Transport reaches Upstream.
	Transport http.RoundTripper
	// Keys are the signing keys a project's credential may be made with.
	Keys func() ([][]byte, error)
	// Platform is the credential the registry knows.
	Platform func() (user, password string, err error)
	Logger   *slog.Logger
}

// route is what the end of a request's path asks of a repository.
var route = regexp.MustCompile(`^((?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*)/(?:tags/list|manifests/[A-Za-z0-9_][A-Za-z0-9._:+-]*|referrers/[A-Za-z0-9._:+-]+|blobs/[A-Za-z0-9._+-]+:[A-Fa-f0-9]+|blobs/uploads/?|blobs/uploads/[A-Za-z0-9_.=-]+)$`)

// within says the request's path is of the repository or of one under it.
func within(path, repository string) bool {
	rest, ok := strings.CutPrefix(path, "/v2/"+repository)
	return ok && route.MatchString(rest)
}

func reads(method string) bool { return method == http.MethodGet || method == http.MethodHead }

// allows is the table of shpyrd-spec-012.
func allows(rec imagescope.Record, method, path string) bool {
	if path == "/v2/" || path == "/v2" {
		return reads(method)
	}
	if within(path, rec.Image) || within(path, rec.Cache) {
		switch method {
		case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			return true
		}
		return false
	}
	return reads(method) && readsShared(path)
}

func readsShared(path string) bool {
	for _, repo := range imagescope.SharedRepositories {
		if within(path, repo) {
			return true
		}
	}
	return false
}

// mayTakeFrom says the project may read the repository an upload asks to
// take a layer from.
func mayTakeFrom(rec imagescope.Record, repository string) bool {
	return allows(rec, http.MethodGet, "/v2/"+repository+"/tags/list")
}

func (g *Gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == ReadyPath {
		g.ready(w, r)
		return
	}
	user, password, ok := r.BasicAuth()
	if !ok || !IsProject(user) {
		// The platform's own, or none: the registry judges it.
		g.forward(w, r, func(*http.Request) {})
		return
	}
	keys, err := g.Keys()
	if err != nil {
		g.fail(w, "read the signing keys", err)
		return
	}
	rec, ok := verify(keys, user, password)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Basic realm="shpyrd"`)
		refuse(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
		return
	}
	if !allows(rec, r.Method, r.URL.Path) {
		g.Logger.Info("refused", "project", rec.Image, "method", r.Method, "path", r.URL.Path)
		refuse(w, http.StatusForbidden, "DENIED", "this credential reaches only the project's own repositories")
		return
	}
	platformUser, platformPassword, err := g.Platform()
	if err != nil {
		g.fail(w, "read the platform's credential", err)
		return
	}
	g.forward(w, r, func(out *http.Request) {
		// What was judged is what the registry reads: the path without
		// another spelling, and the parameters of the address alone, since
		// the registry also takes them from a form.
		out.URL.RawPath = ""
		if t, _, err := mime.ParseMediaType(out.Header.Get("Content-Type")); err != nil || t == "application/x-www-form-urlencoded" || strings.HasPrefix(t, "multipart/") {
			out.Header.Del("Content-Type")
		}
		q := out.URL.Query()
		if q.Has("from") || q.Has("mount") {
			if from := q["from"]; len(from) != 1 || !mayTakeFrom(rec, from[0]) {
				q.Del("from")
				q.Del("mount")
			}
		}
		out.URL.RawQuery = q.Encode()
		out.SetBasicAuth(platformUser, platformPassword)
	})
}

// forward hands the request to the registry, changed by judged.
func (g *Gate) forward(w http.ResponseWriter, r *http.Request, judged func(out *http.Request)) {
	p := &httputil.ReverseProxy{
		Transport:     g.Transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = g.Upstream.Scheme, g.Upstream.Host
			// The registry writes the addresses of uploads with the host it
			// was asked by. ReverseProxy has taken out the headers that say
			// another (Forwarded, X-Forwarded-*).
			pr.Out.Host = pr.In.Host
			judged(pr.Out)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				g.Logger.Warn("the registry did not answer", "method", r.Method, "path", r.URL.Path, "err", err.Error())
			}
			refuse(w, http.StatusBadGateway, "UNAVAILABLE", "the registry does not answer")
		},
		ErrorLog: slog.NewLogLogger(g.Logger.Handler(), slog.LevelDebug),
	}
	p.ServeHTTP(w, r)
}

// ready asks the registry for its first page: an answer, even a refusal,
// says it serves.
func (g *Gate) ready(w http.ResponseWriter, r *http.Request) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, g.Upstream.JoinPath("/v2/").String(), nil)
	if err == nil {
		var resp *http.Response
		if resp, err = g.Transport.RoundTrip(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode < http.StatusInternalServerError {
				w.WriteHeader(http.StatusOK)
				return
			}
		}
	}
	w.WriteHeader(http.StatusServiceUnavailable)
}

func (g *Gate) fail(w http.ResponseWriter, what string, err error) {
	g.Logger.Error("could not "+what, "err", err.Error())
	refuse(w, http.StatusServiceUnavailable, "UNAVAILABLE", "the registry cannot judge this request now")
}

// refuse answers in the form the registry's clients read.
func refuse(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]string{{"code": code, "message": message}}})
}
