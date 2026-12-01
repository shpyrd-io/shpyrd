package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/authz"
	"github.com/shpyrd-io/shpyrd/pkg/edge"
	"github.com/shpyrd-io/shpyrd/pkg/ext"
	"github.com/shpyrd-io/shpyrd/pkg/pages"
	"github.com/shpyrd-io/shpyrd/pkg/project"
	"github.com/shpyrd-io/shpyrd/pkg/store"
	"github.com/shpyrd-io/shpyrd/pkg/tenancy"
)

// The edge (RFC-0033): ingress-nginx asks /edge/auth about every request to
// an app whose access is not public. The caller is known by a cookie set on
// the app's own host — never the dashboard's session cookie, which the app
// would otherwise receive — or by a platform token. The answer is yes with
// the identity in headers and a signed JWT, "sign in" (401, nginx redirects
// to /.shpyrd/signin), or no (403, nginx shows /.shpyrd's denied page).
//
// Signing in on an app host: /.shpyrd/signin sends the browser to the
// dashboard host's /.shpyrd/start, which has the session (or asks for one),
// mints a one-time code and sends the browser back to the app host's
// /.shpyrd/callback, which sets the app-host cookie bound to that project.

const (
	edgeCookieSecure   = "__Host-shpyrd_edge"
	edgeCookieInsecure = "shpyrd_edge"
	edgePathPrefix     = "/.shpyrd/"
)

// edgeCookieName depends on HTTPS: the __Host- prefix needs Secure.
func (s *Server) edgeCookieName() string {
	if s.platformHTTPS() {
		return edgeCookieSecure
	}
	return edgeCookieInsecure
}

// hostOnly strips a port.
func hostOnly(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	if host, _, err := net.SplitHostPort(h); err == nil {
		return host
	}
	return h
}

// appAddress validates the app parameter of the start route: a hostname,
// optionally followed by ":" and a decimal port. It returns the address in
// lower case, or false for anything else (user information, a path, a
// query, a fragment, a backslash, whitespace, an empty or non-numeric port).
func appAddress(v string) (string, bool) {
	host, port, hasPort := strings.Cut(strings.ToLower(v), ":")
	if host == "" || len(host) > 253 {
		return "", false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return "", false
			}
		}
	}
	if hasPort {
		if port == "" || len(port) > 5 {
			return "", false
		}
		for _, r := range port {
			if r < '0' || r > '9' {
				return "", false
			}
		}
		if n, _ := strconv.Atoi(port); n > 65535 {
			return "", false
		}
	}
	return strings.ToLower(v), true
}

// dashboardHost is the host (with port) of the platform's dashboard URL:
// where the implicit workspace answers.
func (s *Server) dashboardHost() string {
	if u, err := url.Parse(s.opts.Public.DashboardURL); err == nil && u.Host != "" {
		return u.Host
	}
	return "shpyrd." + s.opts.Public.Domain
}

// withPort appends the platform's HTTPS port when it is not the default.
func (s *Server) withPort(host string) string {
	if p := s.opts.Public.HTTPSPort; p != "" && p != "443" {
		return host + ":" + p
	}
	return host
}

// Names of a workspace (RFC-0033 phase 6). The implicit workspace answers
// at the platform's names (shpyrd.<domain>, <app>.<domain>); an explicit
// one at its address (<address>, <app>.<address>).

// dashboardHostOf is the host (with port) of a workspace's dashboard: its
// primary domain (a verified custom domain made primary, else the
// address).
func (s *Server) dashboardHostOf(ws *store.Workspace) string {
	if ws != nil && ws.Address != "" {
		return s.withPort(s.primaryDomainOf(context.Background(), ws))
	}
	return s.dashboardHost()
}

// dashboardURLOf is the URL of a workspace's dashboard.
func (s *Server) dashboardURLOf(ws *store.Workspace) string {
	if ws != nil && ws.Address != "" {
		return "https://" + s.dashboardHostOf(ws)
	}
	if s.opts.Public.DashboardURL != "" {
		return strings.TrimSuffix(s.opts.Public.DashboardURL, "/")
	}
	return "https://" + s.dashboardHost()
}

// appsDomainOf is the domain a workspace's apps live one label under, as
// their URLs show it (the primary domain).
func (s *Server) appsDomainOf(ws *store.Workspace) string {
	if ws != nil && ws.Address != "" {
		return s.primaryDomainOf(context.Background(), ws)
	}
	return s.opts.Public.Domain
}

// appHostsIn are the hosts an app answers at because of its workspace, the
// one its URL shows first (tenancy.Layout.AppHosts): <label>-<slug>.<apps
// domain> in the shared layout, <slug>.<domain> otherwise.
func (s *Server) appHostsIn(ctx context.Context, ws *store.Workspace, slug string) []string {
	if ws == nil || ws.Address == "" {
		return []string{slug + "." + s.opts.Public.Domain}
	}
	hosts := s.opts.Layout.AppHosts(ws.Address, s.hostsOf(ctx, ws), s.opts.Public.Domain, slug)
	if len(hosts) == 0 {
		return []string{slug + "." + s.opts.Public.Domain}
	}
	return hosts
}

// appPublicHostIn is an app's default address in its workspace, with the
// platform's port.
func (s *Server) appPublicHostIn(ws *store.Workspace, slug string) string {
	return s.withPort(s.appHostsIn(context.Background(), ws, slug)[0])
}

// AppHostView is how a workspace's app addresses are written, for the
// dashboard: Prefix + the app's slug + Suffix.
type AppHostView struct {
	Prefix string `json:"prefix"`
	Suffix string `json:"suffix"`
}

// appHostView reads the pattern off a slug no name can contain.
func (s *Server) appHostView(ctx context.Context, ws *store.Workspace) *AppHostView {
	const mark = "\x00"
	host := s.appHostsIn(ctx, ws, mark)[0]
	prefix, suffix, ok := strings.Cut(host, mark)
	if !ok {
		return nil
	}
	return &AppHostView{Prefix: prefix, Suffix: suffix}
}

// dashboardURLFor is the dashboard URL of the request's workspace; the
// platform's when the host resolves to none (error pages for unknown hosts).
func (s *Server) dashboardURLFor(c *gin.Context) string {
	ws, err := s.tenant(c)
	if err != nil {
		return s.opts.Public.DashboardURL
	}
	return s.dashboardURLOf(ws)
}

// appByHost finds the app an incoming host belongs to: its default address
// or one of its custom domains. In the shared layout the host says it all,
// <label>-<slug>.<apps domain>, and two lookups find the app; every other
// host goes through an index of every app, cached briefly.
func (s *Server) appByHost(c *gin.Context, host string) (*shpyrdv1.App, error) {
	host = hostOnly(host)
	if label, slug, ok := s.opts.Layout.ParseAppHost(host); ok {
		ws, err := s.store.WorkspaceByAddress(c.Request.Context(), s.opts.Layout.Address(label))
		if err == nil {
			if app, err := s.findApp(c.Request.Context(), ws.Slug, slug); err == nil {
				return app, nil
			}
			return nil, errors.New("no app at this address")
		}
		if !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		// No workspace has the label: an address from before the layout
		// may carry a hyphen, which the index knows.
	}
	s.hostCache.mu.Lock()
	if s.hostCache.apps != nil && time.Since(s.hostCache.at) < 15*time.Second {
		app := s.hostCache.apps[host]
		s.hostCache.mu.Unlock()
		if app == nil {
			return nil, errors.New("no app at this address")
		}
		return app, nil
	}
	s.hostCache.mu.Unlock()
	var list shpyrdv1.AppList
	if err := s.apps.List(c.Request.Context(), &list); err != nil {
		return nil, err
	}
	// Each app answers at its workspace's hosts (appHostsIn: the shared
	// name, or one label under the primary domain, the address and verified
	// custom domains) and at its own custom domains.
	workspaces := map[string]*store.Workspace{store.DefaultWorkspace: nil}
	complete := true
	if all, err := s.store.ListWorkspaces(c.Request.Context()); err == nil {
		for i := range all {
			workspaces[all[i].Slug] = &all[i]
		}
	} else {
		complete = false // the workspaces are not known: not remembered
	}
	index := map[string]*shpyrdv1.App{}
	// Custom domains an app lists in its spec. They are claims: they never
	// replace a host that belongs to a workspace, and a host another
	// workspace owns (HostOwner) is not served for this app.
	custom := map[string]*shpyrdv1.App{}
	for i := range list.Items {
		app := &list.Items[i]
		ws, ok := workspaces[workspaceOf(app)]
		if !ok {
			continue // an app of a workspace this server does not know
		}
		for _, h := range s.appHostsIn(c.Request.Context(), ws, project.SlugOf(app)) {
			index[h] = app
		}
		if ws != nil && ws.Address != "" {
			// As before the layout, one label under the address too, for an
			// app link that still uses it.
			if _, shared := s.opts.Layout.Label(ws.Address); !shared {
				for _, d := range s.appsDomainsOf(c.Request.Context(), ws) {
					index[strings.ToLower(project.SlugOf(app)+"."+d)] = app
				}
			}
		}
		for _, d := range app.Spec.Domains {
			h := hostOnly(d)
			if _, claimed := custom[h]; claimed {
				continue
			}
			owner, err := tenancy.HostOwner(c.Request.Context(), s.store, s.opts.Layout, h)
			if errors.Is(err, tenancy.ErrInvalidHost) {
				continue // not a name that can be served
			}
			if err != nil {
				complete = false // not known: left out, and not remembered
				continue
			}
			// An app whose workspace has no record is the default
			// workspace's: it serves a host nobody owns, or one the default
			// workspace owns. Whoever else owns the host, it is not served.
			if owner != nil && (ws == nil && owner.Slug != store.DefaultWorkspace || ws != nil && owner.ID != ws.ID) {
				continue
			}
			custom[h] = app
		}
	}
	for h, app := range custom {
		if _, own := index[h]; !own {
			index[h] = app
		}
	}
	if complete {
		s.hostCache.mu.Lock()
		s.hostCache.apps, s.hostCache.at = index, time.Now()
		s.hostCache.mu.Unlock()
	}
	if app := index[host]; app != nil {
		return app, nil
	}
	return nil, errors.New("no app at this address")
}

type hostCache struct {
	mu   sync.Mutex
	apps map[string]*shpyrdv1.App
	at   time.Time
}

// edgeCaller is who /edge/auth found.
type edgeCaller struct {
	identity ext.Identity
	session  string
	preview  *edge.Preview
	// token is set when a personal API token identified the caller: its
	// roles are the token's (not the owner's), its teams the owner's.
	token *tokenCaller
}

// ctxForeignAuth holds a client's own Authorization header when it is not
// one of the platform's tokens: on an identified app it travels through to
// the app, which may run an API authentication of its own.
const ctxForeignAuth = "shpyrd.edge.foreignAuth"

// edgeIdentify resolves the caller of an app request: the admin token, a
// personal API token (RFC-0031: the owner, within the token's roles), or
// the app-host cookie whose dashboard session must still exist. A bearer
// that is none of ours is anonymous: an authenticated app asks it to sign
// in, an identified app receives it untouched.
func (s *Server) edgeIdentify(c *gin.Context, project string) (*edgeCaller, error) {
	if tok := bearerOf(c); tok != "" {
		if s.opts.Token != "" && !s.opts.TokenDisabled && subtle.ConstantTimeCompare([]byte(tok), []byte(s.opts.Token)) == 1 {
			return &edgeCaller{identity: ext.Identity{Subject: "admin-token", Provider: "token", Admin: true}}, nil
		}
		if IsAPIToken(tok) {
			tc, ok := s.resolveAPIToken(c, tok)
			if !ok {
				return nil, errors.New("invalid token")
			}
			return &edgeCaller{identity: tc.identity, token: tc}, nil
		}
		if c.GetHeader("X-Shpyrd-Token") == "" {
			c.Set(ctxForeignAuth, c.GetHeader("Authorization"))
		}
		return nil, nil
	}
	raw, err := c.Cookie(s.edgeCookieName())
	if err != nil || raw == "" {
		return nil, nil // anonymous
	}
	claims, err := s.edgeKeys.VerifyCookie(raw, project)
	if err != nil {
		return nil, nil // a stale or foreign cookie is just anonymous
	}
	if s.rp == nil {
		return nil, nil
	}
	sess, ok := s.rp.sessions.getIn(claims.SessionID, store.RealmWorkspace, s.workspaceID(c))
	if !ok {
		return nil, nil // signed out, or a session of another workspace
	}
	return &edgeCaller{identity: sess.Identity, session: claims.SessionID, preview: claims.Preview}, nil
}

// edgeWorkspace finds the workspace an auth subrequest is about. nginx
// calls /edge/auth at the service name, so the host says nothing; the
// Ingress annotation may name the workspace, and X-Original-URL carries
// the app host the visitor used. Neither: the implicit workspace.
func (s *Server) edgeWorkspace(c *gin.Context) (*store.Workspace, error) {
	if v, ok := c.Get(ctxWorkspace); ok {
		return v.(*store.Workspace), nil
	}
	var ws *store.Workspace
	var err error
	if slug := c.Query("workspace"); slug != "" {
		ws, err = s.store.Workspace(c.Request.Context(), slug)
	} else {
		host := c.Request.Host
		if u, perr := url.Parse(c.GetHeader("X-Original-URL")); perr == nil && u.Host != "" {
			host = u.Host
		}
		var t *tenancy.Tenant
		if t, err = s.tenancy.Resolve(c.Request.Context(), host); err == nil {
			if t.Workspace == nil {
				err = errConsoleNotWorkspace
			} else {
				ws = t.Workspace
			}
		}
	}
	if err != nil {
		return nil, err
	}
	c.Set(ctxWorkspace, ws)
	return ws, nil
}

// edgeAuth is GET /edge/auth?project=<slug>&mode=<authenticated|identified>
// [&workspace=<slug>].
func (s *Server) edgeAuth(c *gin.Context) {
	if gate := c.Query("gate"); gate != "" {
		s.gateAuth(c, gate)
		return
	}
	slug := c.Query("project")
	if !project.ValidSlug(slug) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "project is required"})
		return
	}
	ws, err := s.edgeWorkspace(c)
	if err != nil {
		countDenial("", slug, denialWorkspace)
		c.JSON(http.StatusForbidden, gin.H{"error": "no workspace answers at this address"})
		return
	}
	if ws.Off() {
		countDenial(ws.Slug, slug, denialWorkspace)
		status, err := offError(ws)
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	if c.Query("realm") == realmService {
		// A project calling at an internal name (#311): the caller is a
		// pod, not a person.
		s.serviceAuth(c, ws, slug)
		return
	}
	mode := c.DefaultQuery("mode", shpyrdv1.AccessAuthenticated)
	caller, err := s.edgeIdentify(c, slug)
	if err != nil {
		countDenial(ws.Slug, slug, denialToken)
		c.Header("WWW-Authenticate", `Bearer realm="shpyrd"`)
		c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	}
	// Nothing from the client survives; every header below is set by us.
	for _, h := range []string{"X-Shpyrd-User", "X-Shpyrd-Email", "X-Shpyrd-Name", "X-Shpyrd-Teams", "X-Shpyrd-Roles", "X-Shpyrd-Workspace", "X-Shpyrd-Operator", "Authorization"} {
		c.Header(h, "")
	}
	if caller == nil || (caller.preview != nil && caller.preview.Anonymous) {
		if mode == shpyrdv1.AccessIdentified {
			// The app is public and may authenticate its own API clients:
			// a bearer that is not ours reaches it as sent.
			if fa, ok := c.Get(ctxForeignAuth); ok && caller == nil {
				c.Header("Authorization", fa.(string))
			}
			c.Status(http.StatusOK)
			return
		}
		if caller != nil { // an anonymous preview of a closed app
			countDenial(ws.Slug, slug, denialBadPreview)
			c.JSON(http.StatusForbidden, gin.H{"error": "anonymous visitors are asked to sign in", "preview": true})
			return
		}
		countDenial(ws.Slug, slug, denialAnonymous)
		if apiClient(c) {
			// nginx redirects every 401 to the sign-in page; an API client
			// cannot follow it. 403 hands the request to our error page,
			// which answers 401 with a JSON body.
			c.Header("WWW-Authenticate", `Bearer realm="shpyrd"`)
			c.JSON(http.StatusForbidden, gin.H{"error": "sign in to open this app"})
			return
		}
		c.JSON(http.StatusUnauthorized, gin.H{"error": "sign in to open this app"})
		return
	}
	snap, err := s.authz.SnapshotFor(c.Request.Context(), s.workspace(c))
	if err != nil {
		abort(c, http.StatusBadGateway, err)
		return
	}
	roles := snap.RolesFor(caller.identity)
	teams := snap.TeamNames(caller.identity)
	if caller.token != nil {
		// A personal token: the token's roles, the owner's teams.
		roles = caller.token.roles
		teams = snap.TeamNames(caller.token.owner)
	}
	if roles.Suspended {
		countDenial(ws.Slug, slug, denialSuspended)
		c.JSON(http.StatusForbidden, gin.H{"error": "your access is suspended"})
		return
	}
	// RFC-0076: resolve the slug to the stable grant key (base36 ID).
	// findApp is cached on the request context; cheap for a hot path.
	grantKey := slug // fallback for legacy apps
	if a, err := s.findApp(c.Request.Context(), ws.Slug, slug); err == nil {
		grantKey = projectGrantKey(a)
	}
	projectRole := roles.ProjectRole(grantKey)
	name := caller.identity.Name
	if caller.token != nil {
		name = firstNonEmpty(caller.token.owner.Name, name) // the person, not the token's label
	}
	subject := caller.identity.Subject
	if caller.token != nil && caller.token.owner.Email != "" {
		subject = caller.token.owner.Subject // the person the token acts as
	}
	claims := edge.Claims{
		Issuer: s.dashboardURLOf(ws), Subject: subject, Audience: slug,
		Email: caller.identity.Email, Name: name, Workspace: ws.Slug, Project: slug,
		WorkspaceID: ws.ID, WorkspaceURL: s.dashboardURLOf(ws),
		Realm: "workspace", Provider: caller.identity.Provider,
	}
	if caller.identity.Provider == "token" {
		claims.Realm = "operator"
	}
	if caller.preview != nil {
		// Open as: the app sees the chosen teams and what they may do.
		teams = caller.preview.Teams
		projectRole = snap.RoleForTeams(grantKey, teams)
		claims.Preview = true
		claims.Actor = &edge.Actor{Subject: caller.identity.Subject, Email: caller.identity.Email}
		if projectRole == "" && mode != shpyrdv1.AccessIdentified {
			countDenial(ws.Slug, slug, denialPreview)
			c.JSON(http.StatusForbidden, gin.H{"error": "these teams may not open this app", "preview": true})
			return
		}
	} else if !roles.Can(authz.ProjectOpen, grantKey) && mode != shpyrdv1.AccessIdentified {
		countDenial(ws.Slug, slug, denialNoRole)
		c.JSON(http.StatusForbidden, gin.H{"error": "you may not open this app"})
		return
	}
	// A reader looks and does not touch: the edge refuses the methods that
	// change things, so the app needs no permission code to have viewers.
	if authz.ReadOnly(projectRole) && !safeMethod(originalMethod(c)) {
		countDenial(ws.Slug, slug, denialReadOnly)
		c.JSON(http.StatusForbidden, gin.H{"error": "your access to this app is read-only", "readOnly": true})
		return
	}
	countAdmission(ws.Slug, slug)
	var roleList []string
	if projectRole != "" {
		roleList = append(roleList, projectRole)
	}
	if caller.preview == nil && roles.Platform != "" {
		roleList = append(roleList, roles.Platform)
	}
	if roleList == nil {
		roleList = []string{}
	}
	if teams == nil {
		teams = []string{}
	}
	claims.Roles, claims.Teams = roleList, teams
	now := time.Now()
	claims.IssuedAt, claims.ExpiresAt = now.Unix(), now.Add(edge.TokenTTL).Unix()
	jwt, err := s.edgeKeys.Sign("JWT", claims)
	if err != nil {
		abort(c, http.StatusInternalServerError, err)
		return
	}
	user := firstNonEmpty(caller.identity.Email, caller.identity.Subject)
	c.Header("X-Shpyrd-User", user)
	c.Header("X-Shpyrd-Email", caller.identity.Email)
	c.Header("X-Shpyrd-Name", name)
	c.Header("X-Shpyrd-Teams", strings.Join(teams, ","))
	c.Header("X-Shpyrd-Roles", strings.Join(roleList, ","))
	c.Header("Authorization", "Bearer "+jwt)
	c.Status(http.StatusOK)
}

// originalMethod is the method of the request nginx is asking about: the
// auth subrequest is always a GET, the original method travels in a header.
func originalMethod(c *gin.Context) string {
	if m := c.GetHeader("X-Original-Method"); m != "" {
		return strings.ToUpper(m)
	}
	return c.Request.Method
}

// safeMethod says the method reads and never changes (RFC 9110 §9.2.1).
func safeMethod(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodOptions, "TRACE":
		return true
	}
	return false
}

// jwks publishes the verification key (GET /.well-known/jwks.json).
func (s *Server) jwks(c *gin.Context) {
	c.Header("Cache-Control", "public, max-age=300")
	c.JSON(http.StatusOK, s.edgeKeys.JWKS())
}

// edgeSignin is GET /.shpyrd/signin?rd=<uri> on an app host: off to the
// dashboard host, which knows the session.
func (s *Server) edgeSignin(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	app, err := s.appByHost(c, c.Request.Host)
	if err != nil || workspaceOf(app) != s.workspace(c) {
		s.edgePage(c, http.StatusNotFound, "No app here", "There is no app at this address.", nil)
		return
	}
	// The app's workspace's dashboard signs its visitors in.
	ws, _ := s.tenant(c)
	q := url.Values{"app": {c.Request.Host}, "rd": {safeNext(c.Query("rd"))}}
	c.Redirect(http.StatusFound, "https://"+s.dashboardHostOf(ws)+edgePathPrefix+"start?"+q.Encode())
}

// edgeStart is GET /.shpyrd/start?app=<host>&rd=<uri> on the dashboard host.
func (s *Server) edgeStart(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	appHost, valid := appAddress(c.Query("app"))
	var app *shpyrdv1.App
	var err error
	if valid {
		app, err = s.appByHost(c, appHost)
	}
	if !valid || err != nil || workspaceOf(app) != s.workspace(c) {
		// Unknown, or an app of another workspace: its own dashboard signs
		// people in, not this one.
		s.edgePage(c, http.StatusBadRequest, "Unknown app", "That address does not belong to an app of this workspace.", nil)
		return
	}
	rd := safeNext(c.Query("rd"))
	ok, _ := s.sessionAuth(c)
	if !ok {
		// The dashboard's login page brings the browser back here.
		self := edgePathPrefix + "start?" + url.Values{"app": {appHost}, "rd": {rd}}.Encode()
		c.Redirect(http.StatusFound, "/?next="+url.QueryEscape(self))
		return
	}
	sid, _ := c.Cookie(sessionCookie)
	code, err := s.edgeCodes.Mint(c.Request.Context(), appHost, edge.CookieClaims{SessionID: sid, Project: project.SlugOf(app)})
	if err != nil {
		abort(c, http.StatusInternalServerError, err)
		return
	}
	c.Redirect(http.StatusFound, "https://"+appHost+edgePathPrefix+"callback?"+url.Values{"code": {code}, "rd": {rd}}.Encode())
}

// edgeCallback is GET /.shpyrd/callback?code=&rd= on an app host: the code
// becomes the app-host cookie.
func (s *Server) edgeCallback(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	app, err := s.appByHost(c, c.Request.Host)
	if err != nil {
		s.edgePage(c, http.StatusNotFound, "No app here", "There is no app at this address.", nil)
		return
	}
	claims, err := s.edgeCodes.Redeem(c.Request.Context(), c.Query("code"), c.Request.Host)
	if err != nil || claims.Project != project.SlugOf(app) || workspaceOf(app) != s.workspace(c) {
		s.edgePage(c, http.StatusBadRequest, "Sign-in link expired", "Open the app again to sign in.", nil)
		return
	}
	value, err := s.edgeKeys.SignCookie(*claims)
	if err != nil {
		abort(c, http.StatusInternalServerError, err)
		return
	}
	http.SetCookie(c.Writer, &http.Cookie{
		Name: s.edgeCookieName(), Value: value, Path: "/", HttpOnly: true, Secure: s.platformHTTPS(),
		SameSite: http.SameSiteLaxMode, MaxAge: int(edge.CookieTTL.Seconds()),
	})
	c.Redirect(http.StatusFound, safeNext(c.Query("rd")))
}

// edgeLogout is GET /.shpyrd/logout on an app host: forget this app's
// cookie and go to the dashboard, where signing out ends the session.
// edgeLogout is /.shpyrd/logout on an app host: signing out of an app
// signs the person out of the workspace. The dashboard session behind the
// app cookie is ended (every app and the dashboard check it on each
// request, so all of them close), the app cookie goes, and the browser
// lands on the identity provider's sign-out when it has one, else on the
// dashboard's sign-in page.
func (s *Server) edgeLogout(c *gin.Context) {
	redirect := s.dashboardURLFor(c)
	app, appErr := s.appByHost(c, c.Request.Host)
	if raw, err := c.Cookie(s.edgeCookieName()); err == nil && raw != "" && s.rp != nil && appErr == nil {
		if claims, err := s.edgeKeys.VerifyCookie(raw, project.SlugOf(app)); err == nil && claims.SessionID != "" {
			if sess, ok := s.rp.sessions.getIn(claims.SessionID, store.RealmWorkspace, s.workspaceID(c)); ok {
				if u := s.rp.endSessionURL(sess); u != "" {
					redirect = u
				}
				s.rp.sessions.delete(c.Request.Context(), claims.SessionID)
			}
		}
	}
	http.SetCookie(c.Writer, &http.Cookie{Name: s.edgeCookieName(), Value: "", Path: "/", HttpOnly: true, Secure: s.platformHTTPS(), SameSite: http.SameSiteLaxMode, MaxAge: -1})
	c.Redirect(http.StatusFound, redirect)
}

// edgeDenied renders the page nginx shows for a 403 from /edge/auth: the
// custom-http-errors backend forwards the original request with X-Code.
func (s *Server) edgeDenied(c *gin.Context) {
	app, err := s.appByHost(c, c.Request.Host)
	name := "This app"
	if err == nil {
		name = project.DisplayName(app)
	}
	// The page names the teams the app is for (those holding the user
	// role), never people, and not the teams that operate it.
	var teams []string
	if app != nil {
		if grants, err := s.store.ListProjectGrants(c.Request.Context(), s.workspace(c), project.SlugOf(app)); err == nil {
			seen := map[string]bool{}
			for _, g := range grants {
				if g.Team != "" && g.Role == shpyrdv1.RoleUser && !seen[g.Team] {
					seen[g.Team] = true
					teams = append(teams, g.Team)
				}
			}
			sort.Strings(teams)
		}
	}
	if app != nil {
		caller, err := s.edgeIdentify(c, project.SlugOf(app))
		// An API client that is not signed in: the answer is 401 with a
		// JSON body, not a sign-in page it cannot follow (RFC-0033). The
		// auth subrequest answered 403 to keep nginx from redirecting.
		if err == nil && caller == nil && apiClient(c) {
			c.Header("WWW-Authenticate", `Bearer realm="shpyrd"`)
			c.JSON(http.StatusUnauthorized, gin.H{"error": "sign in to open this app: send a personal API token as a bearer, or open it in a browser"})
			return
		}
		// A suspended person gets the reason, not the team list; so does a
		// reader, whose only refusal is a request that would change things.
		if err == nil && caller != nil {
			roles, rerr := s.authz.RolesIn(c.Request.Context(), s.workspace(c), caller.identity)
			if caller.token != nil {
				roles, rerr = caller.token.roles, nil
			}
			if rerr == nil && roles.Suspended {
				s.edgePage(c, http.StatusForbidden, "Your access is suspended", "An administrator switched your access off. Ask them to reactivate it.", map[string]string{"Sign in as someone else": edgePathPrefix + "logout"})
				return
			}
			if rerr == nil && authz.ReadOnly(roles.ProjectRole(projectGrantKey(app))) {
				if wantsJSON(c) {
					c.JSON(http.StatusForbidden, gin.H{"error": "your access to " + name + " is read-only", "readOnly": true})
					return
				}
				s.edgePage(c, http.StatusForbidden, "Your access to "+name+" is read-only", "You may look at everything, but that action would change something. Ask a project admin for the user role if you need it.", map[string]string{"Back": "javascript:history.back()", "Your apps": s.dashboardURLFor(c)})
				return
			}
		}
	}
	msg := name + " is available to its team"
	if len(teams) > 0 {
		msg = fmt.Sprintf("%s is available to the %s team", name, joinAnd(teams))
		if len(teams) > 1 {
			msg = fmt.Sprintf("%s is available to the %s teams", name, joinAnd(teams))
		}
	}
	if wantsJSON(c) {
		c.JSON(http.StatusForbidden, gin.H{"error": msg, "teams": teams})
		return
	}
	links := map[string]string{"Sign in as someone else": edgePathPrefix + "logout", "Your apps": s.dashboardURLFor(c)}
	s.edgePage(c, http.StatusForbidden, msg, "Ask a project admin to grant your team access, or sign in with an account that has it.", links)
}

// foreignHost says whether a request arrived for a host that is neither
// its workspace's dashboard nor a local one (port-forwards, tests, health
// checks): an app host, or a host nobody claims.
func (s *Server) foreignHost(c *gin.Context) bool {
	h := hostOnly(c.Request.Host)
	if h == "" || h == "localhost" || net.ParseIP(h) != nil || !strings.Contains(h, ".") {
		return false
	}
	t, err := s.door(c)
	if err != nil {
		return true
	}
	if t.Workspace == nil {
		return false // the console host (RFC-0080)
	}
	return h != hostOnly(s.dashboardHostOf(t.Workspace))
}

func wantsJSON(c *gin.Context) bool {
	accept := acceptOf(c)
	return strings.Contains(accept, "application/json") && !strings.Contains(accept, "text/html")
}

// apiClient says the request did not come from a browser: nothing in its
// Accept asks for HTML (curl says */*, SDKs say application/json), so a
// sign-in redirect would be lost on it.
func apiClient(c *gin.Context) bool {
	return !strings.Contains(acceptOf(c), "text/html")
}

// acceptOf is the client's Accept header: on the error backend path
// ingress-nginx hands it over as X-Format.
func acceptOf(c *gin.Context) string {
	if f := c.GetHeader("X-Format"); f != "" && c.GetHeader("X-Code") != "" {
		return f
	}
	return c.GetHeader("Accept")
}

func joinAnd(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

// edgePage is the page the edge serves on app hosts, where no
// application answers the person: what it shows over the words follows
// the status. Not allowed is a lock; not answering, a rocket and a
// spinner; unavailable, the shipyard at work; anything else, the mark.
func (s *Server) edgePage(c *gin.Context, status int, title, text string, links map[string]string) {
	kind := pages.Nothing
	switch status {
	case http.StatusForbidden:
		kind = pages.NoAccess
	case http.StatusBadGateway:
		kind = pages.Waking
	case http.StatusServiceUnavailable:
		kind = pages.ServiceUnavailable
	}
	c.Header("Cache-Control", "no-store")
	if hash := pages.ScriptHash(kind); hash != "" {
		c.Header("Content-Security-Policy", basePolicy+"; script-src "+hash)
	}
	page := pages.Page{Title: title, Text: text, Links: pages.Links(links)}
	if status == http.StatusServiceUnavailable {
		// The app is starting or being replaced: the page opens it again
		// by itself instead of leaving the person to retry.
		page.Refresh = 5
	}
	c.Data(status, "text/html; charset=utf-8", []byte(pages.HTML(kind, page)))
}

// customError handles what ingress-nginx sends to its default backend:
// custom-http-errors of an app's Ingress (the edge's 403 and nginx's 503
// become our pages; the app's own 403 and 503 never come here),
// and requests for hosts no Ingress serves (a "no app here" page instead of
// the dashboard, which lives on its own host only).
func (s *Server) customError(c *gin.Context) bool {
	code := c.GetHeader("X-Code")
	if code != "" && s.gateErrorPage(c) {
		return true
	}
	if code == "" {
		if s.foreignHost(c) {
			// A suspended workspace's apps have no Ingress: their hosts
			// land here and say why (RFC-0033).
			if ws, err := s.tenant(c); err == nil && ws.Off() {
				status, title, text := OffPage(ws)
				links := map[string]string{"Dashboard": s.dashboardURLFor(c)}
				if ws.Gone() {
					links = nil
				}
				s.edgePage(c, status, title, text+" Its apps are not available.", links)
				return true
			}
			s.edgePage(c, http.StatusNotFound, "No app here", "There is no app at this address.", nil)
			return true
		}
		return false
	}
	switch code {
	case "403":
		s.edgeDenied(c)
	case "401":
		c.Redirect(http.StatusFound, edgePathPrefix+"signin?rd="+url.QueryEscape(c.GetHeader("X-Original-URI")))
	case "503":
		// Nothing behind the Ingress answers: the app is starting, or a
		// new version is taking the old one's place.
		s.edgePage(c, http.StatusServiceUnavailable, "Service unavailable", "This is not available right now. Try again in a few moments.", nil)
	default:
		s.edgePage(c, http.StatusBadGateway, "The app is not answering", "Try again in a moment. Its logs and status are in the dashboard.", map[string]string{"Dashboard": s.dashboardURLFor(c)})
	}
	return true
}

// ---- preview and launcher ---------------------------------------------------

// previewRequest is POST /api/projects/:slug/preview: "Open as".
type previewRequest struct {
	Teams     []string `json:"teams"`
	Anonymous bool     `json:"anonymous"`
}

func (s *Server) previewApp(c *gin.Context) {
	var req previewRequest
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			abort(c, http.StatusBadRequest, err)
			return
		}
	}
	app, ok := s.loadApp(c)
	if !ok {
		return
	}
	if app.EffectiveAccess() == shpyrdv1.AccessPublic {
		abort(c, http.StatusBadRequest, errors.New("a public app looks the same to everyone; nothing to preview"))
		return
	}
	sid, _ := c.Cookie(sessionCookie)
	if sid == "" {
		abort(c, http.StatusBadRequest, errors.New("previews need a browser session: open the dashboard signed in"))
		return
	}
	teams := compact(req.Teams)
	for _, t := range teams {
		if _, err := s.store.GetTeam(c.Request.Context(), s.workspace(c), t); err != nil {
			abort(c, http.StatusNotFound, fmt.Errorf("team %q not found", t))
			return
		}
	}
	ws, _ := s.tenant(c)
	host := s.appPublicHostIn(ws, project.SlugOf(app))
	// Use the controller's active project redirect target so the preview cookie
	// is minted for the host that will actually serve the app.
	if app.Spec.RedirectTo != "" {
		if u, err := url.Parse(app.Status.URL); err == nil && u.Scheme == "https" && u.Hostname() == app.Spec.RedirectTo {
			for _, d := range app.Spec.Domains {
				if d == u.Hostname() {
					host = s.withPort(d)
					break
				}
			}
		}
	}
	code, err := s.edgeCodes.Mint(c.Request.Context(), host, edge.CookieClaims{SessionID: sid, Project: project.SlugOf(app), Preview: &edge.Preview{Teams: teams, Anonymous: req.Anonymous}})
	if err != nil {
		abort(c, http.StatusInternalServerError, err)
		return
	}
	what := "anonymous"
	if !req.Anonymous {
		what = "teams " + strings.Join(teams, ", ")
		if len(teams) == 0 {
			what = "a member of no team"
		}
	}
	s.audit(c, project.SlugOf(app), "project.preview", project.SlugOf(app), "opened as "+what)
	c.JSON(http.StatusOK, gin.H{"url": "https://" + host + edgePathPrefix + "callback?" + url.Values{"code": {code}, "rd": {"/"}}.Encode()})
}

// LauncherApp is one tile of the launcher: an app the caller may open.
type LauncherApp struct {
	Slug        string `json:"slug"`
	DisplayName string `json:"displayName"`
	Description string `json:"description,omitempty"`
	Featured    bool   `json:"featured,omitempty"`
	URL         string `json:"url,omitempty"`
	Access      string `json:"access"`
	Phase       string `json:"phase"`
	Role        string `json:"role,omitempty"`
}

// launcher is GET /api/launcher: the apps the caller may open — by role,
// or because they are public.
func (s *Server) launcher(c *gin.Context) {
	var list shpyrdv1.AppList
	if err := s.apps.List(c.Request.Context(), &list); err != nil {
		abort(c, http.StatusBadGateway, err)
		return
	}
	roles, err := s.rolesOf(c)
	if err != nil {
		abort(c, http.StatusBadGateway, err)
		return
	}
	out := []LauncherApp{}
	ws := s.workspace(c)
	for i := range list.Items {
		a := &list.Items[i]
		if workspaceOf(a) != ws {
			continue
		}
		access := a.EffectiveAccess()
		if access == shpyrdv1.AccessAuthenticated && !roles.Can(authz.ProjectOpen, projectGrantKey(a)) {
			continue
		}
		out = append(out, LauncherApp{Slug: project.SlugOf(a), DisplayName: project.DisplayName(a), Description: project.Description(a), Featured: project.Featured(a), URL: a.Status.URL, Access: access, Phase: firstNonEmpty(a.Status.Phase, shpyrdv1.PhasePending), Role: roles.ProjectRole(a.Name)})
	}
	// Featured apps first, then by name.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Featured != out[j].Featured {
			return out[i].Featured
		}
		return strings.ToLower(out[i].DisplayName) < strings.ToLower(out[j].DisplayName)
	})
	c.JSON(http.StatusOK, out)
}

// workspaceOf is the workspace an App belongs to, from its authoritative
// label; Apps from before RFC-0033 carry none and are the implicit one.
func workspaceOf(app *shpyrdv1.App) string {
	if ws := app.Labels[shpyrdv1.LabelWorkspace]; ws != "" {
		return ws
	}
	return store.DefaultWorkspace
}
