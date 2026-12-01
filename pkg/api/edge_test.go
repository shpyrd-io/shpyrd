package api

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/edge"
	"github.com/shpyrd-io/shpyrd/pkg/ext"
	"github.com/shpyrd-io/shpyrd/pkg/store"
)

// edgeRequest is what ingress-nginx sends to /edge/auth, with a cookie
// and/or an Authorization header.
func edgeRequest(t *testing.T, s *Server, project, mode, cookie, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", "/edge/auth?project="+project+"&mode="+mode, nil)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,*/*;q=0.8") // a browser
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: s.edgeCookieName(), Value: cookie})
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestEdgeAuthDecisions(t *testing.T) {
	expenses := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "expenses", Namespace: "app-expenses"}, Spec: shpyrdv1.AppSpec{Access: shpyrdv1.AccessAuthenticated}}
	s, cr := newTestServer(t, nil, []client.Object{expenses})
	s.authz.TTL = 1
	ctx := context.Background()
	if _, _, err := s.store.PutTeam(ctx, store.DefaultWorkspace, store.Team{Name: "finance", Members: []string{"joao@acme.test"}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.PutTeam(ctx, store.DefaultWorkspace, store.Team{Name: "platform", Members: []string{"ops@acme.test"}, PlatformRole: shpyrdv1.RolePlatformAdmin}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.AddGrant(ctx, store.DefaultWorkspace, store.Grant{Project: "expenses", Role: shpyrdv1.RoleUser, Team: "finance"}); err != nil {
		t.Fatal(err)
	}
	joao := ext.Identity{Subject: "u-joao", Email: "joao@acme.test", Name: "João", Provider: "google"}
	pedro := ext.Identity{Subject: "u-pedro", Email: "pedro@acme.test", Provider: "google"}
	joaoSID, _ := signIn(t, s, joao)
	pedroSID, _ := signIn(t, s, pedro)
	cookieFor := func(sid, project string, preview *edge.Preview) string {
		v, err := s.edgeKeys.SignCookie(edge.CookieClaims{SessionID: sid, Project: project, Preview: preview})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	// Anonymous: sign in, please; identified mode lets them through unnamed.
	if rec := edgeRequest(t, s, "expenses", "authenticated", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous = %d", rec.Code)
	}
	// An anonymous API client (nothing asks for HTML): 403 from the auth
	// subrequest, so nginx serves our error page instead of a sign-in
	// redirect the client cannot follow; the page answers 401 with JSON.
	apiReq := httptest.NewRequest("GET", "/edge/auth?project=expenses&mode=authenticated", nil)
	apiReq.Header.Set("Accept", "*/*")
	apiRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(apiRec, apiReq)
	if apiRec.Code != http.StatusForbidden || apiRec.Header().Get("WWW-Authenticate") == "" {
		t.Errorf("anonymous API client at the auth subrequest = %d %q", apiRec.Code, apiRec.Header().Get("WWW-Authenticate"))
	}
	errReq := httptest.NewRequest("GET", "/reports", nil)
	errReq.Host = "expenses.example.test"
	errReq.Header.Set("X-Code", "403")
	errReq.Header.Set("X-Format", "*/*")
	errRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(errRec, errReq)
	if errRec.Code != http.StatusUnauthorized || !strings.Contains(errRec.Body.String(), `"error"`) || !strings.Contains(errRec.Header().Get("Content-Type"), "json") {
		t.Errorf("anonymous API client at the error page = %d %s", errRec.Code, errRec.Body.String())
	}
	if rec := edgeRequest(t, s, "expenses", "identified", "", ""); rec.Code != http.StatusOK || rec.Header().Get("X-Shpyrd-User") != "" {
		t.Errorf("anonymous identified = %d %q", rec.Code, rec.Header().Get("X-Shpyrd-User"))
	}

	// João, in Finance with the user role: in, with headers and a JWT.
	rec := edgeRequest(t, s, "expenses", "authenticated", cookieFor(joaoSID, "expenses", nil), "")
	if rec.Code != http.StatusOK || rec.Header().Get("X-Shpyrd-User") != "joao@acme.test" || rec.Header().Get("X-Shpyrd-Teams") != "everyone,finance" || rec.Header().Get("X-Shpyrd-Roles") != "user" {
		t.Fatalf("joao = %d %v", rec.Code, rec.Header())
	}
	var claims edge.Claims
	tok := strings.TrimPrefix(rec.Header().Get("Authorization"), "Bearer ")
	if err := s.edgeKeys.Verify(tok, "JWT", &claims); err != nil || claims.Audience != "expenses" || claims.Email != "joao@acme.test" || claims.Teams[1] != "finance" || claims.Preview {
		t.Errorf("jwt: %v %+v", err, claims)
	}
	if ws, err := s.store.Workspace(ctx, store.DefaultWorkspace); err != nil || claims.WorkspaceID != ws.ID || claims.WorkspaceURL != s.dashboardURLOf(ws) || claims.WorkspaceURL == "" {
		t.Errorf("wsid = %q, ws_url = %q: the app has no way back to its workspace (%v)", claims.WorkspaceID, claims.WorkspaceURL, err)
	}
	// A cookie for another project does not open this one.
	if rec := edgeRequest(t, s, "expenses", "authenticated", cookieFor(joaoSID, "crm", nil), ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("foreign cookie = %d", rec.Code)
	}
	// Pedro is signed in but holds no role: refused, not asked to sign in.
	if rec := edgeRequest(t, s, "expenses", "authenticated", cookieFor(pedroSID, "expenses", nil), ""); rec.Code != http.StatusForbidden {
		t.Errorf("pedro = %d", rec.Code)
	}
	// ... unless the app only identifies.
	if rec := edgeRequest(t, s, "expenses", "identified", cookieFor(pedroSID, "expenses", nil), ""); rec.Code != http.StatusOK || rec.Header().Get("X-Shpyrd-User") != "pedro@acme.test" || rec.Header().Get("X-Shpyrd-Roles") != "" {
		t.Errorf("pedro identified = %d %v", rec.Code, rec.Header())
	}
	// Suspending João switches him off at once; reactivating brings him back.
	if _, err := s.store.TouchIdentity(ctx, store.DefaultWorkspace, store.Identity{Email: "joao@acme.test", Provider: "google"}); err != nil {
		t.Fatal(err)
	}
	req0 := httptest.NewRequest("PATCH", "/api/workspace/people/joao@acme.test", strings.NewReader(`{"status":"suspended"}`))
	req0.Header.Set("Content-Type", "application/json")
	req0.Header.Set("Authorization", "Bearer "+testToken)
	rec0 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec0, req0)
	if rec0.Code != http.StatusOK || !strings.Contains(rec0.Body.String(), `"status":"suspended"`) {
		t.Fatalf("suspend = %d %s", rec0.Code, rec0.Body.String())
	}
	if rec := edgeRequest(t, s, "expenses", "authenticated", cookieFor(joaoSID, "expenses", nil), ""); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "suspended") {
		t.Errorf("suspended joao = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doCookie(t, s, "GET", "/api/me", "", joaoSID, ""); !strings.Contains(rec.Body.String(), `"suspended":true`) {
		t.Errorf("me while suspended = %s", rec.Body.String())
	}
	req0 = httptest.NewRequest("PATCH", "/api/workspace/people/joao@acme.test", strings.NewReader(`{"status":"active"}`))
	req0.Header.Set("Content-Type", "application/json")
	req0.Header.Set("Authorization", "Bearer "+testToken)
	rec0 = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec0, req0)
	if rec := edgeRequest(t, s, "expenses", "authenticated", cookieFor(joaoSID, "expenses", nil), ""); rec.Code != http.StatusOK {
		t.Errorf("reactivated joao = %d", rec.Code)
	}
	// The everyone team opens the app to every signed-in person.
	if _, err := s.store.AddGrant(ctx, store.DefaultWorkspace, store.Grant{Project: "expenses", Role: shpyrdv1.RoleUser, Team: store.TeamEveryone}); err != nil {
		t.Fatal(err)
	}
	s.authz.Invalidate()
	if rec := edgeRequest(t, s, "expenses", "authenticated", cookieFor(pedroSID, "expenses", nil), ""); rec.Code != http.StatusOK || rec.Header().Get("X-Shpyrd-Teams") != "everyone" {
		t.Errorf("pedro via everyone = %d %v", rec.Code, rec.Header())
	}
	if err := s.store.DeleteProjectGrants(ctx, store.DefaultWorkspace, "expenses"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.AddGrant(ctx, store.DefaultWorkspace, store.Grant{Project: "expenses", Role: shpyrdv1.RoleUser, Team: "finance"}); err != nil {
		t.Fatal(err)
	}
	s.authz.Invalidate()

	// Signing out ends it.
	s.rp.sessions.delete(ctx, pedroSID)
	if rec := edgeRequest(t, s, "expenses", "authenticated", cookieFor(pedroSID, "expenses", nil), ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("signed out = %d", rec.Code)
	}
	// The admin token opens everything as the operator.
	rec = edgeRequest(t, s, "expenses", "authenticated", "", testToken)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Shpyrd-Roles") != "admin,platform-admin" {
		t.Errorf("token = %d %v", rec.Code, rec.Header())
	}
	if rec := edgeRequest(t, s, "expenses", "authenticated", "", "wrong"); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong token = %d", rec.Code)
	}

	// Open as: Pedro (a developer) previews what Finance sees.
	if _, err := s.store.AddGrant(ctx, store.DefaultWorkspace, store.Grant{Project: "expenses", Role: shpyrdv1.RoleDeveloper, User: "pedro@acme.test"}); err != nil {
		t.Fatal(err)
	}
	rec = edgeRequest(t, s, "expenses", "authenticated", cookieFor(pedroSID, "expenses", &edge.Preview{Teams: []string{"finance"}}), "")
	if rec.Code != http.StatusUnauthorized { // his session is gone
		t.Fatalf("preview without session = %d", rec.Code)
	}
	pedroSID, pedroCSRF := signIn(t, s, pedro)
	rec = edgeRequest(t, s, "expenses", "authenticated", cookieFor(pedroSID, "expenses", &edge.Preview{Teams: []string{"finance"}}), "")
	if rec.Code != http.StatusOK || rec.Header().Get("X-Shpyrd-Teams") != "finance" || rec.Header().Get("X-Shpyrd-Roles") != "user" {
		t.Fatalf("preview = %d %v", rec.Code, rec.Header())
	}
	claims = edge.Claims{}
	_ = s.edgeKeys.Verify(strings.TrimPrefix(rec.Header().Get("Authorization"), "Bearer "), "JWT", &claims)
	if !claims.Preview || claims.Actor == nil || claims.Actor.Email != "pedro@acme.test" {
		t.Errorf("preview claims = %+v", claims)
	}
	// Open as a team without access: refused like a real member would be.
	if rec := edgeRequest(t, s, "expenses", "authenticated", cookieFor(pedroSID, "expenses", &edge.Preview{Teams: []string{"platform"}}), ""); rec.Code != http.StatusForbidden {
		t.Errorf("preview no access = %d", rec.Code)
	}

	// A project redirect must mint the preview on the custom host, or the
	// cookie would be lost as soon as the platform URL redirects.
	current := &shpyrdv1.App{}
	if err := cr.Get(ctx, client.ObjectKeyFromObject(expenses), current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Domains = []string{"expenses.acme.com"}
	current.Spec.RedirectTo = "expenses.acme.com"
	if err := cr.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	current.Status.URL = "https://expenses.acme.com"
	if err := cr.Status().Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	s.forgetHosts()
	// The preview API mints a callback link for the app host.
	req := httptest.NewRequest("POST", "/api/projects/expenses/preview", strings.NewReader(`{"teams":["finance"]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(csrfHeader, pedroCSRF)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: pedroSID})
	prec := httptest.NewRecorder()
	s.Handler().ServeHTTP(prec, req)
	var out struct{ URL string }
	if err := json.Unmarshal(prec.Body.Bytes(), &out); err != nil || prec.Code != http.StatusOK || !strings.HasPrefix(out.URL, "https://expenses.acme.com/.shpyrd/callback?code=") {
		t.Fatalf("preview api = %d %s", prec.Code, prec.Body.String())
	}
	// Redeeming it on the app host sets the app's cookie and lands on rd.
	u, _ := url.Parse(out.URL)
	creq := httptest.NewRequest("GET", u.RequestURI(), nil)
	creq.Host = "expenses.acme.com"
	crec := httptest.NewRecorder()
	s.Handler().ServeHTTP(crec, creq)
	if crec.Code != http.StatusFound || crec.Header().Get("Location") != "/" {
		t.Fatalf("callback = %d %s", crec.Code, crec.Header().Get("Location"))
	}
	var set *http.Cookie
	for _, ck := range crec.Result().Cookies() {
		if ck.Name == s.edgeCookieName() {
			set = ck
		}
	}
	if set == nil || !set.HttpOnly {
		t.Fatalf("no edge cookie set: %v", crec.Result().Cookies())
	}
	if rec := edgeRequest(t, s, "expenses", "authenticated", set.Value, ""); rec.Code != http.StatusOK || rec.Header().Get("X-Shpyrd-Teams") != "finance" {
		t.Errorf("cookie from callback = %d %v", rec.Code, rec.Header())
	}
	// A code is single use.
	crec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(crec2, creq)
	if crec2.Code != http.StatusBadRequest {
		t.Errorf("second redeem = %d", crec2.Code)
	}
}

// Returning from either kind of preview replaces the app cookie without
// ending the workspace session or carrying preview roles into normal access.
func TestEdgePreviewReturnsToOwnIdentity(t *testing.T) {
	for _, preview := range []*edge.Preview{{Teams: []string{"finance"}}, {Anonymous: true}} {
		t.Run(fmt.Sprintf("anonymous=%t", preview.Anonymous), func(t *testing.T) {
			app := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "expenses", Namespace: "app-expenses"}, Spec: shpyrdv1.AppSpec{Access: shpyrdv1.AccessAuthenticated}}
			s, _ := newTestServer(t, nil, []client.Object{app})
			s.opts.Public.DashboardURL = "https://shpyrd.example.test"
			if _, err := s.store.AddGrant(context.Background(), store.DefaultWorkspace, store.Grant{Project: "expenses", Role: shpyrdv1.RoleDeveloper, User: "owner@acme.test"}); err != nil {
				t.Fatal(err)
			}
			sid, _ := signIn(t, s, ext.Identity{Subject: "owner", Email: "owner@acme.test", Provider: "local"})
			raw, err := s.edgeKeys.SignCookie(edge.CookieClaims{SessionID: sid, Project: "expenses", Preview: preview})
			if err != nil {
				t.Fatal(err)
			}
			cookie := &http.Cookie{Name: s.edgeCookieName(), Value: raw}
			request := func(target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
				req := httptest.NewRequest("GET", target, nil)
				req.Header.Set("Accept", "text/html")
				for _, ck := range cookies {
					req.AddCookie(ck)
				}
				rec := httptest.NewRecorder()
				s.Handler().ServeHTTP(rec, req)
				return rec
			}
			signin := request("https://expenses.example.test/.shpyrd/signin?rd=%2Freports", cookie)
			start := request(signin.Header().Get("Location"), &http.Cookie{Name: sessionCookie, Value: sid})
			callback := request(start.Header().Get("Location"), cookie)
			for _, rec := range []*httptest.ResponseRecorder{signin, start, callback} {
				if rec.Code != http.StatusFound || rec.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("sign-in redirect = %d %v", rec.Code, rec.Header())
				}
			}
			if callback.Header().Get("Location") != "/reports" {
				t.Fatal("lost the return path")
			}
			var restored *http.Cookie
			for _, ck := range callback.Result().Cookies() {
				if ck.Name == cookie.Name {
					restored = ck
				}
			}
			if restored == nil || restored.Path != "/" || !restored.HttpOnly {
				t.Fatal("app cookie was not replaced")
			}
			claims, err := s.edgeKeys.VerifyCookie(restored.Value, "expenses")
			if err != nil || claims.Preview != nil || claims.SessionID != sid {
				t.Fatalf("restored cookie = %+v, %v", claims, err)
			}
			rec := edgeRequest(t, s, "expenses", "authenticated", restored.Value, "")
			var identity edge.Claims
			if err := s.edgeKeys.Verify(strings.TrimPrefix(rec.Header().Get("Authorization"), "Bearer "), "JWT", &identity); err != nil || rec.Code != http.StatusOK || identity.Preview || identity.Actor != nil || identity.Email != "owner@acme.test" {
				t.Fatalf("restored identity = %+v, status %d, %v", identity, rec.Code, err)
			}
		})
	}
}

func TestEdgeSigninAndStart(t *testing.T) {
	expenses := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "expenses", Namespace: "app-expenses"}, Spec: shpyrdv1.AppSpec{Access: shpyrdv1.AccessAuthenticated}}
	s, _ := newTestServer(t, nil, []client.Object{expenses})
	s.opts.Public.DashboardURL = "https://shpyrd.example.test"

	// /.shpyrd/signin on the app host bounces to the dashboard host's start.
	req := httptest.NewRequest("GET", "/.shpyrd/signin?rd=%2Freports%3Fq%3D1", nil)
	req.Host = "expenses.example.test"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusFound || loc.Host != "shpyrd.example.test" || loc.Path != "/.shpyrd/start" || loc.Query().Get("app") != "expenses.example.test" || loc.Query().Get("rd") != "/reports?q=1" {
		t.Fatalf("signin = %d %s", rec.Code, rec.Header().Get("Location"))
	}
	// Unknown host: no bounce.
	req = httptest.NewRequest("GET", "/.shpyrd/signin?rd=/", nil)
	req.Host = "nope.example.test"
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown host = %d", rec.Code)
	}

	// start without a session: to the login page, coming back here.
	req = httptest.NewRequest("GET", loc.RequestURI(), nil)
	req.Host = "shpyrd.example.test"
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || !strings.HasPrefix(rec.Header().Get("Location"), "/?next=%2F.shpyrd%2Fstart") {
		t.Fatalf("start anonymous = %d %s", rec.Code, rec.Header().Get("Location"))
	}
	// start with a session: a code for the app host.
	sid, _ := signIn(t, s, ext.Identity{Subject: "u1", Email: "maria@acme.test", Provider: "local"})
	req = httptest.NewRequest("GET", loc.RequestURI(), nil)
	req.Host = "shpyrd.example.test"
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	cb, _ := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusFound || cb.Host != "expenses.example.test" || cb.Path != "/.shpyrd/callback" || cb.Query().Get("code") == "" || cb.Query().Get("rd") != "/reports?q=1" {
		t.Fatalf("start = %d %s", rec.Code, rec.Header().Get("Location"))
	}
	// The code redeems on the app host only.
	req = httptest.NewRequest("GET", cb.RequestURI(), nil)
	req.Host = "expenses.example.test"
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/reports?q=1" || len(rec.Result().Cookies()) == 0 {
		t.Fatalf("callback = %d %s cookies=%d", rec.Code, rec.Header().Get("Location"), len(rec.Result().Cookies()))
	}

	// Signing out of the app ends the workspace session behind it: the app
	// cookie goes, the dashboard's session is gone too (a new visit asks to
	// sign in), and the browser lands on the dashboard.
	var appCookie string
	for _, ck := range rec.Result().Cookies() {
		if ck.Name == s.edgeCookieName() {
			appCookie = ck.Value
		}
	}
	req = httptest.NewRequest("GET", "/.shpyrd/logout", nil)
	req.Host = "expenses.example.test"
	req.AddCookie(&http.Cookie{Name: s.edgeCookieName(), Value: appCookie})
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://shpyrd.example.test" {
		t.Fatalf("logout = %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if ws, err := s.store.Workspace(context.Background(), store.DefaultWorkspace); err != nil {
		t.Fatal(err)
	} else if _, ok := s.rp.sessions.getIn(sid, store.RealmWorkspace, ws.ID); ok {
		t.Error("the dashboard session must be gone after signing out of an app")
	}
	if rec := doCookie(t, s, "GET", "/api/me", "", sid, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("dashboard after app sign-out = %d, want 401", rec.Code)
	}
	if rec := edgeRequest(t, s, "expenses", "authenticated", appCookie, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("app after sign-out = %d, want 401", rec.Code)
	}
	// Sign in again for what follows.
	sid, _ = signIn(t, s, ext.Identity{Subject: "u1", Email: "maria@acme.test", Provider: "local"})

	// JWKS is public.
	rec = do(t, s, "GET", "/.well-known/jwks.json", "", false)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"crv":"Ed25519"`) {
		t.Errorf("jwks = %d %s", rec.Code, rec.Body.String())
	}

	// The denied page, as nginx's error backend delivers it to a browser.
	req = httptest.NewRequest("GET", "/reports", nil)
	req.Host = "expenses.example.test"
	req.Header.Set("X-Code", "403")
	req.Header.Set("X-Format", "text/html,application/xhtml+xml")
	req.Header.Set("X-Ingress-Name", "expenses")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "is available to") {
		t.Errorf("denied page = %d %s", rec.Code, rec.Body.String()[:min(len(rec.Body.String()), 200)])
	}
	// nginx's own 503, while no pod of the app is ready, becomes the
	// service-unavailable page, whose one script its policy allows.
	req = httptest.NewRequest("GET", "/reports", nil)
	req.Host = "expenses.example.test"
	req.Header.Set("X-Code", "503")
	req.Header.Set("X-Format", "text/html")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "Service unavailable") || !strings.Contains(rec.Body.String(), "<script>") {
		t.Errorf("unavailable page = %d %s", rec.Code, rec.Body.String()[:min(len(rec.Body.String()), 200)])
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'sha256-") {
		t.Errorf("unavailable page policy = %q: its script would not run", csp)
	}
	if !strings.Contains(rec.Body.String(), `<meta http-equiv="refresh" content="5">`) {
		t.Error("unavailable page must open the app again by itself")
	}
	// The launcher lists what the caller may open: in bootstrap mode Maria
	// is a platform admin, so everything.
	rec = doCookie(t, s, "GET", "/api/launcher", "", sid, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"slug":"expenses"`) || !strings.Contains(rec.Body.String(), `"role":"admin"`) {
		t.Errorf("launcher = %d %s", rec.Code, rec.Body.String())
	}
	// Once roles are enforced, a stranger sees only public apps.
	if _, _, err := s.store.PutTeam(context.Background(), store.DefaultWorkspace, store.Team{Name: "platform", Members: []string{"ops@acme.test"}, PlatformRole: shpyrdv1.RolePlatformAdmin}); err != nil {
		t.Fatal(err)
	}
	s.authz.Invalidate()
	rec = doCookie(t, s, "GET", "/api/launcher", "", sid, "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("launcher enforced = %d %s", rec.Code, rec.Body.String())
	}
}

// A personal API token opens an app the way its owner would, within the
// token's roles (RFC-0031 at the edge, RFC-0033 "Machines"); a bearer that
// is none of ours is anonymous: an authenticated app asks to sign in, an
// identified app receives the bearer untouched for its own API clients.
func TestEdgeAcceptsPersonalTokens(t *testing.T) {
	expenses := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "expenses", Namespace: "app-expenses"}, Spec: shpyrdv1.AppSpec{Access: shpyrdv1.AccessAuthenticated}}
	s, _ := newTestServer(t, nil, []client.Object{expenses})
	s.authz.TTL = 1
	ctx := context.Background()
	if _, _, err := s.store.PutTeam(ctx, store.DefaultWorkspace, store.Team{Name: "finance", Members: []string{"joao@acme.test"}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.PutTeam(ctx, store.DefaultWorkspace, store.Team{Name: "platform", Members: []string{"ops@acme.test"}, PlatformRole: shpyrdv1.RolePlatformAdmin}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.AddGrant(ctx, store.DefaultWorkspace, store.Grant{Project: "expenses", Role: shpyrdv1.RoleUser, Team: "finance"}); err != nil {
		t.Fatal(err)
	}
	for _, email := range []string{"joao@acme.test", "pedro@acme.test"} {
		if _, err := s.store.TouchIdentity(ctx, store.DefaultWorkspace, store.Identity{Email: email, Name: strings.Title(strings.Split(email, "@")[0]), Provider: "google"}); err != nil {
			t.Fatal(err)
		}
	}
	s.authz.Invalidate()
	mint := func(email, csrfHeaderName string, body string) string {
		sid, csrf := signIn(t, s, ext.Identity{Email: email, Provider: "google"})
		req := httptest.NewRequest("POST", "/api/tokens", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(csrfHeaderName, csrf)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("mint token for %s = %d %s", email, rec.Code, rec.Body.String())
		}
		var created TokenCreateView
		_ = json.Unmarshal(rec.Body.Bytes(), &created)
		return created.Token
	}
	joaoTok := mint("joao@acme.test", csrfHeader, `{"name":"script","projectRoles":{"expenses":"user"}}`)
	pedroTok := mint("pedro@acme.test", csrfHeader, `{"name":"script"}`)

	// João's token: in, as João, team finance, role user; the app learns
	// the person, not the token's label.
	rec := edgeRequest(t, s, "expenses", "authenticated", "", joaoTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("joao's token = %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Shpyrd-User") != "joao@acme.test" || rec.Header().Get("X-Shpyrd-Teams") != "everyone,finance" || rec.Header().Get("X-Shpyrd-Roles") != "user" || rec.Header().Get("X-Shpyrd-Name") != "Joao" {
		t.Errorf("headers = user %q teams %q roles %q name %q", rec.Header().Get("X-Shpyrd-User"), rec.Header().Get("X-Shpyrd-Teams"), rec.Header().Get("X-Shpyrd-Roles"), rec.Header().Get("X-Shpyrd-Name"))
	}
	var claims edge.Claims
	if err := s.edgeKeys.Verify(strings.TrimPrefix(rec.Header().Get("Authorization"), "Bearer "), "JWT", &claims); err != nil || claims.Email != "joao@acme.test" || claims.Provider != "api-token" || claims.Audience != "expenses" {
		t.Errorf("jwt = %+v %v", claims, err)
	}
	// Pedro's token: he has no role on expenses, and neither does his token.
	if rec := edgeRequest(t, s, "expenses", "authenticated", "", pedroTok); rec.Code != http.StatusForbidden {
		t.Errorf("pedro's token = %d, want 403", rec.Code)
	}
	// A revoked or unknown shp_ token is refused, not anonymous.
	if rec := edgeRequest(t, s, "expenses", "identified", "", "shp_zzzz_0000000000000000000000000000000000000000000000000000000000000000"); rec.Code != http.StatusUnauthorized {
		t.Errorf("unknown shp_ token = %d, want 401", rec.Code)
	}
	// Someone else's bearer: anonymous. The closed app asks to sign in; the
	// identified app receives the bearer as sent, with no identity headers.
	if rec := edgeRequest(t, s, "expenses", "authenticated", "", "eyJhbGciOiJSUzI1NiJ9.someone-elses.token"); rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "sign in") {
		t.Errorf("foreign bearer on a closed app = %d %s", rec.Code, rec.Body.String())
	}
	rec = edgeRequest(t, s, "expenses", "identified", "", "eyJhbGciOiJSUzI1NiJ9.someone-elses.token")
	if rec.Code != http.StatusOK || rec.Header().Get("Authorization") != "Bearer eyJhbGciOiJSUzI1NiJ9.someone-elses.token" || rec.Header().Get("X-Shpyrd-User") != "" {
		t.Errorf("foreign bearer on an identified app = %d auth %q user %q", rec.Code, rec.Header().Get("Authorization"), rec.Header().Get("X-Shpyrd-User"))
	}
}

// Edge decisions are counted per project and reason, not logged per
// request (RFC-0033 "Audit").
func TestEdgeDenialsCounted(t *testing.T) {
	expenses := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "expenses", Namespace: "app-expenses"}, Spec: shpyrdv1.AppSpec{Access: shpyrdv1.AccessAuthenticated}}
	s, _ := newTestServer(t, nil, []client.Object{expenses})
	s.authz.TTL = 1
	ctx := context.Background()
	if _, _, err := s.store.PutTeam(ctx, store.DefaultWorkspace, store.Team{Name: "platform", Members: []string{"ops@acme.test"}, PlatformRole: shpyrdv1.RolePlatformAdmin}); err != nil {
		t.Fatal(err)
	}
	pedroSID, _ := signIn(t, s, ext.Identity{Subject: "u-pedro", Email: "pedro@acme.test", Provider: "google"})
	cookie, _ := s.edgeKeys.SignCookie(edge.CookieClaims{SessionID: pedroSID, Project: "expenses"})
	before := testutil.ToFloat64(edgeDenials.WithLabelValues("default", "expenses", denialNoRole))
	anonBefore := testutil.ToFloat64(edgeDenials.WithLabelValues("default", "expenses", denialAnonymous))
	edgeRequest(t, s, "expenses", "authenticated", cookie, "")
	edgeRequest(t, s, "expenses", "authenticated", cookie, "")
	edgeRequest(t, s, "expenses", "authenticated", "", "")
	if got := testutil.ToFloat64(edgeDenials.WithLabelValues("default", "expenses", denialNoRole)); got != before+2 {
		t.Errorf("no_role denials = %v, want %v", got, before+2)
	}
	if got := testutil.ToFloat64(edgeDenials.WithLabelValues("default", "expenses", denialAnonymous)); got != anonBefore+1 {
		t.Errorf("anonymous denials = %v, want %v", got, anonBefore+1)
	}
}

// A reader opens the app and is told so, but the edge refuses anything
// that would change things (RFC-0033): the app needs no permission code.
func TestEdgeReaderIsReadOnly(t *testing.T) {
	reports := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "reports", Namespace: "app-reports"}, Spec: shpyrdv1.AppSpec{Access: shpyrdv1.AccessAuthenticated}}
	s, _ := newTestServer(t, nil, []client.Object{reports})
	s.authz.TTL = 1
	ctx := context.Background()
	if _, err := s.store.AddGrant(ctx, store.DefaultWorkspace, store.Grant{Project: "reports", Role: shpyrdv1.RoleReader, User: "ana@acme.test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.AddGrant(ctx, store.DefaultWorkspace, store.Grant{Project: "reports", Role: shpyrdv1.RoleUser, User: "bob@acme.test"}); err != nil {
		t.Fatal(err)
	}
	anaSID, _ := signIn(t, s, ext.Identity{Subject: "u-ana", Email: "ana@acme.test", Provider: "google"})
	bobSID, _ := signIn(t, s, ext.Identity{Subject: "u-bob", Email: "bob@acme.test", Provider: "google"})
	cookie := func(sid string) string {
		v, err := s.edgeKeys.SignCookie(edge.CookieClaims{SessionID: sid, Project: "reports"})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	ask := func(sid, method string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/edge/auth?project=reports&mode=authenticated", nil)
		req.Header.Set("Accept", "text/html")
		req.Header.Set("X-Original-Method", method)
		req.AddCookie(&http.Cookie{Name: s.edgeCookieName(), Value: cookie(sid)})
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	for _, m := range []string{"GET", "HEAD", "OPTIONS"} {
		if rec := ask(anaSID, m); rec.Code != http.StatusOK || rec.Header().Get("X-Shpyrd-Roles") != "reader" {
			t.Errorf("reader %s = %d roles %q", m, rec.Code, rec.Header().Get("X-Shpyrd-Roles"))
		}
	}
	for _, m := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		if rec := ask(anaSID, m); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "read-only") {
			t.Errorf("reader %s = %d %s", m, rec.Code, rec.Body.String())
		}
	}
	// A user changes things; a reader who is also a user is a user.
	if rec := ask(bobSID, "POST"); rec.Code != http.StatusOK || rec.Header().Get("X-Shpyrd-Roles") != "user" {
		t.Errorf("user POST = %d roles %q", rec.Code, rec.Header().Get("X-Shpyrd-Roles"))
	}
	if _, err := s.store.AddGrant(ctx, store.DefaultWorkspace, store.Grant{Project: "reports", Role: shpyrdv1.RoleUser, User: "ana@acme.test"}); err != nil {
		t.Fatal(err)
	}
	if rec := ask(anaSID, "POST"); rec.Code != http.StatusOK || rec.Header().Get("X-Shpyrd-Roles") != "user" {
		t.Errorf("reader+user POST = %d roles %q", rec.Code, rec.Header().Get("X-Shpyrd-Roles"))
	}
	// The denied page explains read-only to a reader (rather than naming teams).
	if err := s.store.DeleteProjectGrants(ctx, store.DefaultWorkspace, "reports"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.AddGrant(ctx, store.DefaultWorkspace, store.Grant{Project: "reports", Role: shpyrdv1.RoleReader, User: "ana@acme.test"}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/save", nil)
	req.Host = "reports.example.test"
	req.Header.Set("X-Code", "403")
	req.Header.Set("X-Format", "text/html,application/xhtml+xml")
	req.Header.Set("X-Ingress-Name", "reports")
	req.AddCookie(&http.Cookie{Name: s.edgeCookieName(), Value: cookie(anaSID)})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "read-only") {
		t.Errorf("denied page for a reader: %d %s", rec.Code, rec.Body.String()[:min(200, len(rec.Body.String()))])
	}
}

// edgeGet sends a GET to the handler with the given host and optional
// session cookie.
func edgeGet(s *Server, host, uri, session string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", uri, nil)
	req.Host = host
	if session != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: session})
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// The app parameter of start names the host the code is sent to, so it must
// be a hostname with an optional port, in any case.
func TestEdgeStartAppHostCase(t *testing.T) {
	expenses := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "expenses", Namespace: "app-expenses"}, Spec: shpyrdv1.AppSpec{Access: shpyrdv1.AccessAuthenticated}}
	s, _ := newTestServer(t, nil, []client.Object{expenses})
	s.opts.Public.DashboardURL = "https://shpyrd.example.test"
	sid, _ := signIn(t, s, ext.Identity{Subject: "u1", Email: "maria@acme.test", Provider: "local"})

	for _, app := range []string{"expenses.example.test", "EXPENSES.Example.Test"} {
		rec := edgeGet(s, "shpyrd.example.test", "/.shpyrd/start?"+url.Values{"app": {app}, "rd": {"/reports?q=1"}}.Encode(), sid)
		cb, err := url.Parse(rec.Header().Get("Location"))
		if err != nil || rec.Code != http.StatusFound || cb.Scheme != "https" || cb.Host != "expenses.example.test" || cb.User != nil || cb.Path != "/.shpyrd/callback" || cb.Query().Get("code") == "" || cb.Query().Get("rd") != "/reports?q=1" {
			t.Fatalf("start app=%q = %d %s", app, rec.Code, rec.Header().Get("Location"))
		}
		rec = edgeGet(s, cb.Host, cb.RequestURI(), "")
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/reports?q=1" || len(rec.Result().Cookies()) == 0 {
			t.Fatalf("callback app=%q = %d %s cookies=%d", app, rec.Code, rec.Header().Get("Location"), len(rec.Result().Cookies()))
		}
	}
}

// Anything that is not a hostname with an optional port is refused, with or
// without a session, and nothing is redirected.
func TestEdgeStartRefusesOtherAppValues(t *testing.T) {
	expenses := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "expenses", Namespace: "app-expenses"}, Spec: shpyrdv1.AppSpec{Access: shpyrdv1.AccessAuthenticated}}
	s, _ := newTestServer(t, nil, []client.Object{expenses})
	s.opts.Public.DashboardURL = "https://shpyrd.example.test"
	sid, _ := signIn(t, s, ext.Identity{Subject: "u1", Email: "maria@acme.test", Provider: "local"})

	host := "expenses.example.test"
	for _, app := range []string{
		host + ":80@other.test",
		host + ":@other.test",
		"user@" + host,
		host + ":443/path",
		host + "/path",
		host + ":443?x=1",
		host + ":443#x",
		host + ":abc",
		host + ":80:80",
		host + `\other.test`,
		host + ":",
		host + ":99999",
		host + ":+80",
		"https://" + host,
		"[::1]:443",
		" " + host,
		host + " ",
		"",
	} {
		for _, session := range []string{"", sid} {
			rec := edgeGet(s, "shpyrd.example.test", "/.shpyrd/start?"+url.Values{"app": {app}, "rd": {"/"}}.Encode(), session)
			if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" || !strings.Contains(rec.Body.String(), "Unknown app") || strings.Contains(rec.Body.String(), "code=") {
				t.Errorf("app=%q session=%v = %d location=%q", app, session != "", rec.Code, rec.Header().Get("Location"))
			}
		}
	}
}

// With a platform port that is not the default, the whole sign-in works on
// the app's host with that port.
func TestEdgeSigninKeepsThePlatformsPort(t *testing.T) {
	expenses := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "expenses", Namespace: "app-expenses"}, Spec: shpyrdv1.AppSpec{Access: shpyrdv1.AccessAuthenticated}}
	s, _ := newTestServer(t, nil, []client.Object{expenses})
	s.opts.Public.DashboardURL = "https://shpyrd.example.test:8443"
	s.opts.Public.HTTPSPort = "8443"
	sid, _ := signIn(t, s, ext.Identity{Subject: "u1", Email: "maria@acme.test", Provider: "local"})

	rec := edgeGet(s, "expenses.example.test:8443", "/.shpyrd/signin?rd=/reports", "")
	start, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || rec.Code != http.StatusFound || start.Path != "/.shpyrd/start" || start.Query().Get("app") != "expenses.example.test:8443" {
		t.Fatalf("signin = %d %s", rec.Code, rec.Header().Get("Location"))
	}
	rec = edgeGet(s, start.Host, start.RequestURI(), sid)
	cb, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || rec.Code != http.StatusFound || cb.Scheme != "https" || cb.User != nil || cb.Host != "expenses.example.test:8443" || cb.Path != "/.shpyrd/callback" {
		t.Fatalf("start = %d %s", rec.Code, rec.Header().Get("Location"))
	}
	rec = edgeGet(s, cb.Host, cb.RequestURI(), "")
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/reports" || len(rec.Result().Cookies()) == 0 {
		t.Fatalf("callback = %d %s cookies=%d", rec.Code, rec.Header().Get("Location"), len(rec.Result().Cookies()))
	}
}

// Without a session, start goes to the login page and comes back with the
// same app and rd; an unknown app is refused.
func TestEdgeStartAnonymousRoundTrip(t *testing.T) {
	expenses := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "expenses", Namespace: "app-expenses"}, Spec: shpyrdv1.AppSpec{Access: shpyrdv1.AccessAuthenticated}}
	s, _ := newTestServer(t, nil, []client.Object{expenses})
	s.opts.Public.DashboardURL = "https://shpyrd.example.test"
	sid, _ := signIn(t, s, ext.Identity{Subject: "u1", Email: "maria@acme.test", Provider: "local"})

	rec := edgeGet(s, "shpyrd.example.test", "/.shpyrd/start?app=expenses.example.test&rd=/reports%3Fq%3D1", "")
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || rec.Code != http.StatusFound || loc.Path != "/" {
		t.Fatalf("anonymous = %d %s", rec.Code, rec.Header().Get("Location"))
	}
	next, err := url.Parse(loc.Query().Get("next"))
	if err != nil || next.Path != "/.shpyrd/start" || next.Query().Get("app") != "expenses.example.test" || next.Query().Get("rd") != "/reports?q=1" {
		t.Fatalf("next = %q", loc.Query().Get("next"))
	}
	rec = edgeGet(s, "shpyrd.example.test", loc.Query().Get("next"), sid)
	cb, _ := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusFound || cb.Host != "expenses.example.test" || cb.Path != "/.shpyrd/callback" || cb.Query().Get("rd") != "/reports?q=1" {
		t.Fatalf("after login = %d %s", rec.Code, rec.Header().Get("Location"))
	}
	rec = edgeGet(s, "shpyrd.example.test", "/.shpyrd/start?app=nope.example.test&rd=/", sid)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Unknown app") {
		t.Errorf("unknown app = %d", rec.Code)
	}
}
