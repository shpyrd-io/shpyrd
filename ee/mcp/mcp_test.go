//go:build !foss

package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/ee/licensing"
	"github.com/shpyrd-io/shpyrd/pkg/api"
	"github.com/shpyrd-io/shpyrd/pkg/authz"
	"github.com/shpyrd-io/shpyrd/pkg/ext"
	"github.com/shpyrd-io/shpyrd/pkg/kube"
	"github.com/shpyrd-io/shpyrd/pkg/store"
)

const testToken = "test-admin-token"

// hostGrab is an extension that keeps the Host it is given, for the test
// to open sessions with.
type hostGrab struct {
	h      api.Host
	issuer string
}

func (*hostGrab) Name() string                          { return "host-grab" }
func (*hostGrab) Description() string                   { return "" }
func (*hostGrab) Components() []ext.ComponentRef        { return nil }
func (*hostGrab) Register(ctrl.Manager, ext.Deps) error { return nil }
func (g *hostGrab) Routes(_ ext.Router, d ext.Deps) error {
	return d.Auth.AddOIDC(context.Background(), ext.OIDCProvider{ID: "local", Issuer: g.issuer, ClientID: "test"})
}
func (*hostGrab) CLI(ext.CLIGlobals) []*cobra.Command { return nil }
func (*hostGrab) Types() []ext.ResourceType           { return nil }
func (g *hostGrab) MountRoot(h api.Host) error        { g.h = h; return nil }

type testServer struct {
	*api.Server
	store store.Store
	host  api.Host
	kube  *kubefake.Clientset
}

func newTestServer(t *testing.T, objs []client.Object) *testServer {
	t.Helper()
	scheme, err := kube.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	cr := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(&shpyrdv1.App{}).Build()
	cs := kubefake.NewSimpleClientset()
	k := &kube.Client{Kube: cs, Namespace: "shpyrd-system"}
	st := store.NewMemory()
	var issuer *httptest.Server
	issuer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"issuer": issuer.URL, "authorization_endpoint": issuer.URL + "/authorize", "token_endpoint": issuer.URL + "/token", "jwks_uri": issuer.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
	}))
	t.Cleanup(issuer.Close)
	grab := &hostGrab{issuer: issuer.URL}
	s, err := api.NewWithoutHelm(k, api.Options{Token: testToken, Apps: cr, Store: st, Public: api.PublicConfig{Domain: "example.test"}, Extensions: []ext.Extension{New(), grab}})
	if err != nil {
		t.Fatal(err)
	}
	if grab.h == nil {
		t.Fatal("the server did not mount the root extensions")
	}
	return &testServer{Server: s, store: st, host: grab.h, kube: cs}
}

func do(t *testing.T, s *testServer, method, path, body string, auth bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth {
		req.Header.Set("Authorization", "Bearer "+testToken)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func doCookie(t *testing.T, s *testServer, method, path, body, sid, csrf string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.AddCookie(&http.Cookie{Name: "shpyrd_session", Value: sid})
	if csrf != "" {
		req.Header.Set("X-Shpyrd-CSRF", csrf)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func signIn(t *testing.T, s *testServer, id ext.Identity) (string, string) {
	t.Helper()
	person, err := s.store.GetIdentity(context.Background(), store.DefaultWorkspace, id.Email)
	if err != nil {
		t.Fatal(err)
	}
	id.Subject = person.ID
	sid, csrf, err := s.host.OpenSession(context.Background(), store.RealmWorkspace, store.DefaultWorkspace, id)
	if err != nil {
		t.Fatal(err)
	}
	return sid, csrf
}

// The OAuth 2.1 server and the MCP endpoint (RFC-0032): an MCP client
// registers itself, the person consents, PKCE codes become tokens, tools
// answer within the person's roles and the token's scope, refresh tokens
// rotate, and connections are listed and revoked.
func TestOAuthAndMCP(t *testing.T) {
	shop := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: "app-shop"}, Status: shpyrdv1.AppStatus{Phase: shpyrdv1.PhaseRunning, URL: "https://shop.example.test"}}
	secret := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "vault", Namespace: "app-vault"}}
	licensing.Unlock()
	t.Cleanup(licensing.ResetForTest)
	s := newTestServer(t, []client.Object{shop, secret})
	ctx := t.Context()
	_ = ctx
	form := func(path string, v url.Values, cookie, csrf string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", path, strings.NewReader(v.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: "shpyrd_session", Value: cookie})
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}

	// Discovery.
	rec := do(t, s, "GET", "/.well-known/oauth-authorization-server", "", false)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"registration_endpoint":"https://shpyrd.example.test/oauth/register"`) || !strings.Contains(rec.Body.String(), `"code_challenge_methods_supported":["S256"]`) {
		t.Fatalf("metadata: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(t, s, "GET", "/.well-known/oauth-protected-resource/mcp", "", false); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"resource":"https://shpyrd.example.test/mcp"`) {
		t.Errorf("resource metadata: %d %s", rec.Code, rec.Body.String())
	}
	// An unauthenticated MCP call is told where to authorize.
	rec = do(t, s, "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`, false)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Header().Get("WWW-Authenticate"), `resource_metadata="https://shpyrd.example.test/.well-known/oauth-protected-resource"`) {
		t.Fatalf("mcp anonymous: %d %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}

	// Registration: bad redirect URIs are refused; a public client is made.
	if rec := do(t, s, "POST", "/oauth/register", `{"client_name":"Evil","redirect_uris":["http://evil.example/cb"]}`, false); rec.Code != http.StatusBadRequest {
		t.Errorf("http redirect: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(t, s, "POST", "/oauth/register", `{"client_name":"Claude","redirect_uris":["https://claude.ai/api/mcp/auth_callback","http://localhost:6274/callback"],"token_endpoint_auth_method":"none","grant_types":["authorization_code","refresh_token"]}`, false)
	if rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), "client_secret") {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	var reg struct {
		ClientID string `json:"client_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &reg)

	// The person: a developer on shop, nothing on vault.
	ada := ext.Identity{Subject: "u1", Email: "ada@example.test", Name: "Ada", Provider: "local"}
	if _, err := s.store.TouchIdentity(ctx, store.DefaultWorkspace, store.Identity{Issuer: "https://fixtures.test", Subject: "ada", Email: ada.Email, Name: ada.Name, Provider: "local"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.AddGrant(ctx, store.DefaultWorkspace, store.Grant{Project: "shop", Role: shpyrdv1.RoleDeveloper, User: ada.Email}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.TouchIdentity(ctx, store.DefaultWorkspace, store.Identity{Issuer: "https://fixtures.test", Subject: "owner", Email: "owner@example.test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.PutMembership(ctx, store.DefaultWorkspace, "owner@example.test", store.WorkspaceRoleOwner); err != nil {
		t.Fatal(err)
	}
	sid, csrf := signIn(t, s, ada)

	// PKCE.
	verifier := strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	authz := url.Values{"response_type": {"code"}, "client_id": {reg.ClientID}, "redirect_uri": {"https://claude.ai/api/mcp/auth_callback"}, "state": {"xyz"}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}, "scope": {"projects:read"}}
	// Signed out: to the sign-in page, and back.
	rec = do(t, s, "GET", "/oauth/authorize?"+authz.Encode(), "", false)
	if rec.Code != http.StatusFound || !strings.HasPrefix(rec.Header().Get("Location"), "/?next=%2Foauth%2Fauthorize") {
		t.Fatalf("authorize signed out: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	// Signed in: the consent page names the client and the scope.
	rec = doCookie(t, s, "GET", "/oauth/authorize?"+authz.Encode(), "", sid, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Allow Claude") || !strings.Contains(rec.Body.String(), "See your projects") || !strings.Contains(rec.Body.String(), `name="csrf" value="`+csrf+`"`) {
		t.Fatalf("consent page: %d %s", rec.Code, rec.Body.String()[:min(300, len(rec.Body.String()))])
	}
	if body := rec.Body.String(); !strings.Contains(body, `aria-label="Claude"`) || !strings.Contains(body, ">claude.ai</strong> will act as") {
		t.Errorf("the consent page does not show Claude's mark and where the answer goes")
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self' https://claude.ai") {
		t.Errorf("consent page must allow the redirect in form-action: %q", csp)
	}
	// Without PKCE the client is told at its redirect URI.
	noPKCE := url.Values{}
	for k, v := range authz {
		noPKCE[k] = v
	}
	noPKCE.Del("code_challenge")
	if rec := doCookie(t, s, "GET", "/oauth/authorize?"+noPKCE.Encode(), "", sid, ""); rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "error=invalid_request") {
		t.Errorf("no pkce: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	// Deny.
	decision := url.Values{}
	for k, v := range authz {
		decision[k] = v
	}
	decision.Set("csrf", csrf)
	decision.Set("decision", "deny")
	if rec := form("/oauth/authorize", decision, sid, csrf); rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "error=access_denied") || !strings.Contains(rec.Header().Get("Location"), "state=xyz") {
		t.Errorf("deny: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	// Wrong CSRF.
	decision.Set("decision", "allow")
	decision.Set("csrf", "nope")
	if rec := form("/oauth/authorize", decision, sid, csrf); rec.Code != http.StatusForbidden {
		t.Errorf("bad csrf: %d", rec.Code)
	}
	// Allow: a code at the redirect URI.
	decision.Set("csrf", csrf)
	rec = form("/oauth/authorize", decision, sid, csrf)
	if rec.Code != http.StatusFound {
		t.Fatalf("allow: %d %s", rec.Code, rec.Body.String())
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	code := loc.Query().Get("code")
	if loc.Host != "claude.ai" || code == "" || loc.Query().Get("state") != "xyz" {
		t.Fatalf("redirect: %s", loc)
	}
	// Exchange: wrong verifier, then right.
	if rec := form("/oauth/token", url.Values{"grant_type": {"authorization_code"}, "client_id": {reg.ClientID}, "code": {code}, "code_verifier": {"wrong"}, "redirect_uri": {"https://claude.ai/api/mcp/auth_callback"}}, "", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("wrong verifier: %d %s", rec.Code, rec.Body.String())
	}
	// The code was consumed by the failed attempt: get another.
	rec = form("/oauth/authorize", decision, sid, csrf)
	loc, _ = url.Parse(rec.Header().Get("Location"))
	code = loc.Query().Get("code")
	rec = form("/oauth/token", url.Values{"grant_type": {"authorization_code"}, "client_id": {reg.ClientID}, "code": {code}, "code_verifier": {verifier}, "redirect_uri": {"https://claude.ai/api/mcp/auth_callback"}}, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("token: %d %s", rec.Code, rec.Body.String())
	}
	var tokens struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Type    string `json:"token_type"`
		Scope   string `json:"scope"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &tokens)
	if tokens.Type != "Bearer" || tokens.Access == "" || tokens.Refresh == "" || tokens.Scope != "projects:read" {
		t.Fatalf("tokens: %+v", tokens)
	}
	if rec := form("/oauth/token", url.Values{"grant_type": {"authorization_code"}, "client_id": {reg.ClientID}, "code": {code}, "code_verifier": {verifier}}, "", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("code reuse: %d", rec.Code)
	}

	// The access token is for the MCP endpoint only: the API refuses it on
	// every route, in either header, and the handler does not run.
	bearer := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+tokens.Access)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	person, err := s.store.GetIdentity(ctx, store.DefaultWorkspace, ada.Email)
	if err != nil {
		t.Fatal(err)
	}
	mint := func(workspace, audience, scope string, expires int64) string {
		tok, err := s.host.Sign(oauthTokenType, oauthClaims{Issuer: "https://shpyrd.example.test", Subject: person.ID, Audience: audience, Email: ada.Email, Workspace: workspace, Scope: scope, ClientID: reg.ClientID, IssuedAt: 1, ExpiresAt: expires})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	const mcpAddress = "https://shpyrd.example.test/mcp"
	writeToken := mint(store.DefaultWorkspace, mcpAddress, ScopeProjectsRead+" "+ScopeProjectsWrite, 1<<40)
	tokenCount := func() int {
		rec := doCookie(t, s, "GET", "/api/tokens", "", sid, "")
		var list []json.RawMessage
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &list) != nil {
			t.Fatalf("token list: %d %s", rec.Code, rec.Body.String())
		}
		return len(list)
	}
	tokensBefore := tokenCount()
	viaAPI := func(tok, header, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if header == "Authorization" {
			req.Header.Set(header, "Bearer "+tok)
		} else {
			req.Header.Set(header, tok)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	for _, header := range []string{"Authorization", "X-Shpyrd-Token"} {
		for _, call := range []struct{ method, path, body, tok string }{
			{"GET", "/api/me", "", tokens.Access},
			{"GET", "/api/projects", "", tokens.Access},
			{"GET", "/api/projects/shop", "", tokens.Access},
			{"GET", "/api/projects/vault", "", tokens.Access},
			{"GET", "/api/tokens", "", tokens.Access},
			{"POST", "/api/tokens", `{"name":"made-by-a-connection"}`, tokens.Access},
			{"POST", "/api/projects/shop/deploy", `{"image":"x"}`, writeToken},
		} {
			rec := viaAPI(call.tok, header, call.method, call.path, call.body)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "for the MCP endpoint only") {
				t.Errorf("%s %s with an access token in %s: %d %s", call.method, call.path, header, rec.Code, rec.Body.String())
			}
		}
	}
	if got := tokenCount(); got != tokensBefore {
		t.Errorf("the person's tokens went from %d to %d", tokensBefore, got)
	}
	// A refusal is not a failed attempt with the admin token: the admin
	// token still works from the same address, and nothing is audited as a
	// failed token.
	for i := 0; i < 40; i++ {
		if rec := viaAPI(tokens.Access, "Authorization", "GET", "/api/me", ""); rec.Code != http.StatusForbidden {
			t.Fatalf("refusal %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if rec := do(t, s, "GET", "/api/me", "", true); rec.Code != http.StatusOK {
		t.Errorf("the admin token after the refusals: %d %s", rec.Code, rec.Body.String())
	}
	events, _ := s.kube.CoreV1().Events("shpyrd-system").List(ctx, metav1.ListOptions{})
	for _, ev := range events.Items {
		if ev.Annotations["shpyrd.io/action"] == "auth.token_failed" {
			t.Errorf("a refused access token was audited as a failed token: %+v", ev.Annotations)
		}
	}
	// Nothing a client sends makes the API accept it: not the headers the
	// in-process call of the tools sets, a cookie, nor a query parameter.
	for _, h := range [][2]string{{"Accept", "application/json"}, {"X-Forwarded-For", "203.0.113.9"}} {
		req := httptest.NewRequest("GET", "/api/projects", nil)
		req.Header.Set("Authorization", "Bearer "+tokens.Access)
		req.Header.Set(h[0], h[1])
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("an access token with %s: %d %s", h[0], rec.Code, rec.Body.String())
		}
	}
	req := httptest.NewRequest("GET", "/api/projects", nil)
	req.AddCookie(&http.Cookie{Name: "access_token", Value: tokens.Access})
	cookieRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(cookieRec, req)
	if cookieRec.Code == http.StatusOK {
		t.Errorf("an access token in a cookie opened the API")
	}
	for _, q := range []string{"access_token", "token", "bearer", "shpyrd_token"} {
		rec := do(t, s, "GET", "/api/projects?"+q+"="+tokens.Access, "", false)
		if rec.Code == http.StatusOK {
			t.Errorf("an access token in the query %q: %d %s", q, rec.Code, rec.Body.String())
		}
	}
	// MCP: initialize, tools, calls.
	mcp := func(body string) *httptest.ResponseRecorder { return bearer("POST", "/mcp", body) }
	rec = mcp(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"claude","version":"1"}}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"protocolVersion":"2025-03-26"`) || !strings.Contains(rec.Body.String(), `"name":"shpyrd on shpyrd"`) {
		t.Fatalf("initialize: %d %s", rec.Code, rec.Body.String())
	}
	if rec := mcp(`{"jsonrpc":"2.0","method":"notifications/initialized"}`); rec.Code != http.StatusAccepted {
		t.Errorf("initialized notification: %d %s", rec.Code, rec.Body.String())
	}
	rec = mcp(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"get_logs"`) || !strings.Contains(rec.Body.String(), `"readOnlyHint":true`) {
		t.Fatalf("tools/list: %d %s", rec.Code, rec.Body.String())
	}
	rec = mcp(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_projects","arguments":{}}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "shop") || strings.Contains(rec.Body.String(), "vault") || !strings.Contains(rec.Body.String(), `"isError":false`) {
		t.Fatalf("list_projects: %d %s", rec.Code, rec.Body.String())
	}
	rec = mcp(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get_project","arguments":{"project":"Shop"}}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `\"phase\": \"Running\"`) {
		t.Errorf("get_project: %d %s", rec.Code, rec.Body.String())
	}
	rec = mcp(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"get_project","arguments":{"project":"vault"}}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"isError":true`) || !strings.Contains(rec.Body.String(), "no project") {
		t.Errorf("get_project on a hidden project: %d %s", rec.Code, rec.Body.String())
	}
	rec = mcp(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"get_metrics","arguments":{"project":"shop","range":"1h"}}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"isError":`) {
		t.Errorf("get_metrics: %d %s", rec.Code, rec.Body.String())
	}
	if rec := mcp(`{"jsonrpc":"2.0","id":7,"method":"nope"}`); !strings.Contains(rec.Body.String(), `"code":-32601`) {
		t.Errorf("unknown method: %s", rec.Body.String())
	}
	if rec := do(t, s, "GET", "/mcp", "", false); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /mcp: %d", rec.Code)
	}

	// The MCP endpoint takes only a token issued for this workspace's MCP
	// address, even when the platform signed another one.
	for name, tok := range map[string]string{
		"another audience":  mint(store.DefaultWorkspace, "https://shpyrd.example.test/api", ScopeProjectsRead, 1<<40),
		"no audience":       mint(store.DefaultWorkspace, "", ScopeProjectsRead, 1<<40),
		"another address":   mint(store.DefaultWorkspace, "https://other.example.test/mcp", ScopeProjectsRead, 1<<40),
		"another workspace": mint("elsewhere", mcpAddress, ScopeProjectsRead, 1<<40),
		"expired":           mint(store.DefaultWorkspace, mcpAddress, ScopeProjectsRead, 1),
	} {
		req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Bearer ") {
			t.Errorf("/mcp with a token of %s: %d %q", name, rec.Code, rec.Header().Get("WWW-Authenticate"))
		}
		if name == "expired" && !strings.Contains(rec.Body.String(), "expired") {
			t.Errorf("an expired token is not told so: %s", rec.Body.String())
		}
	}
	// A suspended person's access token is refused.
	if _, err := s.store.SetIdentityStatus(ctx, store.DefaultWorkspace, person.ID, store.StatusSuspended); err != nil {
		t.Fatal(err)
	}
	if rec := mcp(`{"jsonrpc":"2.0","id":9,"method":"tools/list"}`); rec.Code != http.StatusUnauthorized {
		t.Errorf("a suspended person's token: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := s.store.SetIdentityStatus(ctx, store.DefaultWorkspace, person.ID, store.StatusActive); err != nil {
		t.Fatal(err)
	}
	// A personal API token works on the API and at /mcp, as before.
	rec = doCookie(t, s, "POST", "/api/tokens", `{"name":"ci","projectRoles":{"shop":"viewer"}}`, sid, csrf)
	var personal struct {
		Token string `json:"token"`
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &personal) != nil || personal.Token == "" {
		t.Fatalf("personal token: %d %s", rec.Code, rec.Body.String())
	}
	for _, path := range []string{"/api/me", "/api/projects"} {
		if rec := viaAPI(personal.Token, "Authorization", "GET", path, ""); rec.Code != http.StatusOK {
			t.Errorf("a personal token on %s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	if rec := viaAPI(personal.Token, "Authorization", "POST", "/mcp", `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"list_projects","arguments":{}}}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "shop") || strings.Contains(rec.Body.String(), "vault") {
		t.Errorf("a personal token at /mcp: %d %s", rec.Code, rec.Body.String())
	}

	// Connections: Ada sees hers and revokes; refresh rotates; a revoked
	// refresh token is refused.
	rec = doCookie(t, s, "GET", "/api/workspace/connections", "", sid, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"client":"Claude"`) {
		t.Fatalf("connections: %d %s", rec.Code, rec.Body.String())
	}
	rec = form("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "client_id": {reg.ClientID}, "refresh_token": {tokens.Refresh}}, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh: %d %s", rec.Code, rec.Body.String())
	}
	var refreshed struct {
		Refresh string `json:"refresh_token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &refreshed)
	if refreshed.Refresh == "" || refreshed.Refresh == tokens.Refresh {
		t.Errorf("refresh token did not rotate")
	}
	if rec := form("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "client_id": {reg.ClientID}, "refresh_token": {tokens.Refresh}}, "", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("old refresh token: %d", rec.Code)
	}
	var conns []ConnectionView
	rec = doCookie(t, s, "GET", "/api/workspace/connections", "", sid, "")
	_ = json.Unmarshal(rec.Body.Bytes(), &conns)
	if len(conns) != 1 {
		t.Fatalf("connections = %+v", conns)
	}
	if rec := doCookie(t, s, "DELETE", "/api/workspace/connections/"+conns[0].ID, "", sid, csrf); rec.Code != http.StatusNoContent {
		t.Errorf("revoke: %d %s", rec.Code, rec.Body.String())
	}
	if rec := form("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "client_id": {reg.ClientID}, "refresh_token": {refreshed.Refresh}}, "", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("revoked refresh token: %d", rec.Code)
	}
	// The MCP name is a workspace setting, shown at initialize.
	if rec := do(t, s, "PATCH", "/api/workspace", `{"mcpName":"Acme Ops"}`, true); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"mcpName":"Acme Ops"`) {
		t.Fatalf("mcp name: %d %s", rec.Code, rec.Body.String())
	}
	rec = mcp(`{"jsonrpc":"2.0","id":8,"method":"initialize","params":{}}`)
	if !regexp.MustCompile(`"name":"Acme Ops"`).MatchString(rec.Body.String()) {
		t.Errorf("renamed server: %s", rec.Body.String())
	}
}

// A connection with the read scope sees a project as a viewer, whatever
// the person holds there.
func TestAReadConnectionIsAViewer(t *testing.T) {
	got := readOnlyRoles(authz.Roles{Projects: map[string]string{"shop": shpyrdv1.RoleDeveloper}}).Projects["shop"]
	if got != shpyrdv1.RoleViewer {
		t.Errorf("a read connection is %q on shop, want viewer", got)
	}
}

func TestAClientsMarkComesFromItsName(t *testing.T) {
	for name, want := range map[string]string{
		"Claude": "claude", "claude-code": "claude", "ChatGPT": "openai", "Codex CLI": "openai", "Gemini CLI": "gemini",
		"GitHub Copilot": "copilot", "Cursor": "cursor", "Visual Studio Code": "vscode", "VS Code": "vscode", "Warp": "warp",
		"Zed": "", "": "",
	} {
		if got := clientMark(name); got != want {
			t.Errorf("clientMark(%q) = %q, want %q", name, got, want)
		}
	}
	if initialOf(" zed") != "Z" || initialOf("") != "?" {
		t.Errorf("initialOf is wrong")
	}
}

// Without a license in force the MCP server is not there: its routes answer
// 402 and its access tokens open nothing on the API.
func TestWithoutALicenseTheMCPIsNotThere(t *testing.T) {
	t.Cleanup(licensing.ResetForTest)
	s := newTestServer(t, nil)
	for _, p := range []string{"/.well-known/oauth-authorization-server", "/oauth/register", "/mcp"} {
		method := "GET"
		if p != "/.well-known/oauth-authorization-server" {
			method = "POST"
		}
		if rec := do(t, s, method, p, `{}`, false); rec.Code != http.StatusPaymentRequired {
			t.Errorf("%s %s = %d, want 402", method, p, rec.Code)
		}
	}
	// A token issued while the license was in force stops working.
	licensing.Unlock()
	token, err := s.host.Sign(oauthTokenType, oauthClaims{Subject: "x", Email: "ada@example.test", Workspace: store.DefaultWorkspace, Scope: ScopeProjectsRead, ExpiresAt: 1 << 40})
	if err != nil {
		t.Fatal(err)
	}
	licensing.ResetForTest()
	req := httptest.NewRequest("GET", "/api/me", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("an OAuth token without a license = %d %s", rec.Code, rec.Body)
	}
}
