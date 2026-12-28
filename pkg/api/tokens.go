package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/authz"
	"github.com/shpyrd-io/shpyrd/pkg/ext"
	"github.com/shpyrd-io/shpyrd/pkg/store"
)

// Per-user API tokens (RFC-0031): shp_<id>_<random> bearer credentials
// with scoped roles, expiry and a last-used time. The random part is shown
// once and not stored; only its SHA-256 hash is kept.

const tokenPrefix = "shp_"

// GenerateToken mints a token value and returns (value, id, hash).
func GenerateToken() (value, id, hash string, err error) {
	rawID := make([]byte, 8)
	rawRand := make([]byte, 24)
	if _, err = rand.Read(rawID); err != nil {
		return
	}
	if _, err = rand.Read(rawRand); err != nil {
		return
	}
	id = hex.EncodeToString(rawID)
	randHex := hex.EncodeToString(rawRand)
	value = tokenPrefix + id + "_" + randHex
	sum := sha256.Sum256([]byte(randHex))
	hash = hex.EncodeToString(sum[:])
	return
}

// ParseToken extracts (id, randHex) from shp_<id>_<rand>.
func ParseToken(tok string) (id, randHex string, ok bool) {
	if !strings.HasPrefix(tok, tokenPrefix) {
		return
	}
	parts := strings.SplitN(strings.TrimPrefix(tok, tokenPrefix), "_", 2)
	if len(parts) != 2 || len(parts[0]) != 16 || len(parts[1]) != 48 {
		return
	}
	return parts[0], parts[1], true
}

// TokenHash computes the stored hash from the random part.
func TokenHash(randHex string) string {
	sum := sha256.Sum256([]byte(randHex))
	return hex.EncodeToString(sum[:])
}

// ---- token middleware ---------------------------------------------------------

// bearerOf is the token a request carries: X-Shpyrd-Token, else the
// Authorization bearer.
func bearerOf(c *gin.Context) string {
	tok := c.GetHeader("X-Shpyrd-Token")
	if h := c.GetHeader("Authorization"); tok == "" && len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		tok = strings.TrimSpace(h[7:])
	}
	return tok
}

// IsAPIToken says a bearer is one of ours (shp_...), whatever its validity.
func IsAPIToken(tok string) bool { return strings.HasPrefix(tok, tokenPrefix) }

// tokenCaller is what an shp_ token resolves to: the identity requests are
// made as, the roles the token holds (the intersection of its grants with
// its owner's current roles), and the owner, whose teams the edge reports.
type tokenCaller struct {
	identity ext.Identity
	roles    authz.Roles
	owner    ext.Identity
	// signIn is true for the CLI's own credential (a sign-in, not a token
	// made for a purpose).
	signIn bool
}

// identifyWithToken tries an shp_... token; returns true when it was accepted.
func (s *Server) identifyWithToken(c *gin.Context) bool {
	tc, ok := s.resolveAPIToken(c, bearerOf(c))
	if !ok {
		return false
	}
	ext.SetIdentity(c, tc.identity)
	c.Set("shpyrd.roles", tc.roles)
	// The person the token acts for: its GitHub link is theirs (RFC-0054).
	c.Set(tokenOwnerKey, tc.owner)
	if tc.signIn {
		c.Set(signInTokenKey, true)
	}
	return true
}

// resolveAPIToken looks an shp_ token up in the request's workspace. The
// API and the edge use the same resolution (RFC-0031, RFC-0033), so a token
// opens an app exactly as it calls the API: as its owner, within its roles.
func (s *Server) resolveAPIToken(c *gin.Context, tok string) (*tokenCaller, bool) {
	if !IsAPIToken(tok) {
		return nil, false
	}
	_, randHex, ok := ParseToken(tok)
	if !ok {
		return nil, false
	}
	hash := TokenHash(randHex)
	apiTok, err := s.store.LookupToken(c.Request.Context(), hash)
	if err != nil || apiTok == nil {
		return nil, false
	}
	// Intersect with the owner's current roles so a demoted owner cannot
	// keep power through an old token, and a suspended owner's tokens stop
	// with them. The owner is resolved as the person the workspace knows
	// (email, provider and last groups claim); a token whose owner the
	// workspace has never seen carries nothing.
	snap, err := s.authz.SnapshotFor(c.Request.Context(), s.workspace(c))
	if err != nil {
		return nil, false
	}
	owner, ownerRoles, ok := s.tokenOwnerRoles(c, snap, apiTok)
	if !ok {
		return nil, false
	}
	if apiTok.Kind == store.TokenKindSession {
		// The CLI's own credential (RFC-0052): the person, with the roles
		// they hold now, as a dashboard session would be. What it can do
		// follows their grants, up and down, for as long as it lasts.
		return &tokenCaller{identity: owner, roles: ownerRoles, owner: owner, signIn: true}, true
	}
	// Token roles are the intersection: token cannot exceed what the owner has.
	platform := minPlatformRole(apiTok.PlatformRole, ownerRoles.Platform)
	// A token with the owner's full platform role acts in the workspace as
	// the owner does (an owner's token names owners); a narrower one does
	// not, and one whose owner is a member may create projects like them.
	workspace := ""
	if platform == ownerRoles.Platform && (platform == v1alpha1.RolePlatformAdmin || ownerRoles.Workspace == store.WorkspaceRoleMember) {
		workspace = ownerRoles.Workspace
	}
	projects := map[string]string{}
	for proj, role := range apiTok.ProjectRoles {
		// The owner's effective role: a workspace owner or admin administers
		// every project without a grant on it (issue #31).
		ownerRole := ownerRoles.ProjectRole(proj)
		if authz.RankRole(role) <= authz.RankRole(ownerRole) {
			projects[proj] = role
		} else {
			projects[proj] = ownerRole
		}
	}
	return &tokenCaller{
		identity: ext.Identity{
			Subject:  "token:" + apiTok.ID,
			Email:    apiTok.OwnerEmail,
			Name:     apiTok.Name,
			Provider: "api-token",
		},
		roles: authz.Roles{Workspace: workspace, Platform: platform, Projects: projects, Enforced: ownerRoles.Enforced},
		owner: owner,
	}, true
}

// tokenOwnerRoles resolves the token's owner and the roles they hold right
// now. Admin-token holders (owner email empty) are platform admins by
// definition; everyone else must be an active person of the workspace.
func (s *Server) tokenOwnerRoles(c *gin.Context, snap *authz.Snapshot, t *store.APIToken) (ext.Identity, authz.Roles, bool) {
	ctx := c.Request.Context()
	// A token only works at the workspace it was created in.
	ws, err := s.store.Workspace(ctx, s.workspace(c))
	if err != nil || ws.ID != t.WorkspaceID {
		return ext.Identity{}, authz.Roles{}, false
	}
	if t.OwnerEmail == "" && t.PrincipalID == "" {
		admin := ext.Identity{Subject: "admin-token", Provider: "token"}
		return admin, snap.RolesFor(admin), true
	}
	person, err := s.store.GetIdentity(ctx, ws.Slug, t.PrincipalID)
	if err != nil || person == nil || person.ID != t.PrincipalID || person.Subject == "" || person.Status == store.StatusSuspended {
		return ext.Identity{}, authz.Roles{}, false
	}
	owner := ext.Identity{
		Subject: person.ID,
		Issuer:  person.Issuer, ExternalSubject: person.Subject, FederatedConnector: person.Connector,
		Email:    person.Email,
		Name:     person.Name,
		Provider: person.Provider,
		Groups:   person.Groups,
	}
	// The owner's roles as this door resolves them (RFC-0080): in an
	// operator workspace a platform admin owns it without a membership,
	// which the workspace's snapshot alone would not show.
	roles, err := s.rolesAt(c, owner)
	if err != nil {
		return ext.Identity{}, authz.Roles{}, false
	}
	if roles.Suspended {
		return ext.Identity{}, authz.Roles{}, false
	}
	return owner, roles, true
}

func minPlatformRole(a, b string) string {
	if authz.PlatformRank(a) < authz.PlatformRank(b) {
		return a
	}
	return b
}

// ---- API handlers ------------------------------------------------------------

// TokenView is a token as returned by the API (no secret).
type TokenView struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	OwnerEmail string `json:"ownerEmail,omitempty"`
	// Kind is "session" for a credential `shpyrd login` minted in the
	// browser (RFC-0052); empty for an API token with roles of its own.
	Kind         string            `json:"kind,omitempty"`
	PlatformRole string            `json:"platformRole,omitempty"`
	ProjectRoles map[string]string `json:"projectRoles,omitempty"`
	CreatedAt    time.Time         `json:"createdAt"`
	ExpiresAt    *time.Time        `json:"expiresAt,omitempty"`
	LastUsedAt   *time.Time        `json:"lastUsedAt,omitempty"`
}

// TokenCreateView is the create response: the value is shown once.
type TokenCreateView struct {
	TokenView
	Token string `json:"token"`
}

func tokenView(t store.APIToken) TokenView {
	return TokenView{ID: t.ID, Name: t.Name, OwnerEmail: t.OwnerEmail, Kind: t.Kind, PlatformRole: t.PlatformRole, ProjectRoles: t.ProjectRoles, CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt, LastUsedAt: t.LastUsedAt}
}

// tokenViewResolved returns tokenView with project_roles keys translated
// from base36 IDs to human-readable slugs (RFC-0076): the user always sees
// slugs; the stable ID is stored.
func (s *Server) tokenViewResolved(ctx context.Context, ws string, t store.APIToken) TokenView {
	v := tokenView(t)
	if len(t.ProjectRoles) == 0 {
		return v
	}
	prs, err := s.store.ListProjects(ctx, ws, false)
	if err != nil {
		return v
	}
	byKey := make(map[string]string, len(prs))
	for _, p := range prs {
		byKey[p.Short()] = p.Slug
		byKey[p.Slug] = p.Slug
	}
	resolved := make(map[string]string, len(t.ProjectRoles))
	for key, role := range t.ProjectRoles {
		if slug, ok := byKey[key]; ok {
			resolved[slug] = role
		} else {
			resolved[key] = role // unknown key: pass through
		}
	}
	v.ProjectRoles = resolved
	return v
}

// listTokens is GET /api/tokens: the caller's own tokens (platform admin
// sees all).
func (s *Server) listTokens(c *gin.Context) {
	roles, err := s.rolesOf(c)
	if err != nil {
		abort(c, http.StatusBadGateway, err)
		return
	}
	id, _ := ext.IdentityFrom(c)
	email := ""
	if !roles.Can(authz.ClusterAdmin, "") {
		email = id.Subject
	}
	tokens, err := s.store.ListTokens(c.Request.Context(), s.workspace(c), email)
	if err != nil {
		abort(c, http.StatusBadGateway, err)
		return
	}
	out := make([]TokenView, 0, len(tokens))
	for _, t := range tokens {
		out = append(out, s.tokenViewResolved(c.Request.Context(), s.workspace(c), t))
	}
	c.JSON(http.StatusOK, out)
}

// createToken is POST /api/tokens.
type tokenCreateRequest struct {
	Name         string            `json:"name" binding:"required"`
	PlatformRole string            `json:"platformRole,omitempty"`
	ProjectRoles map[string]string `json:"projectRoles,omitempty"`
	ExpiresIn    string            `json:"expiresIn,omitempty"` // "30d", "90d", "365d"
}

// signInTokenKey is set when the request came with the CLI's sign-in
// credential.
const signInTokenKey = "shpyrd.signInToken"

// mayCreateTokens says whether the request's caller is one that creates
// tokens: a dashboard session, the CLI's sign-in credential, or the admin
// token. A server that has no sign-in has no caller to refuse.
func mayCreateTokens(c *gin.Context) bool {
	id, ok := ext.IdentityFrom(c)
	if !ok || c.GetBool(sessionAuthKey) || c.GetBool(signInTokenKey) {
		return true
	}
	return id.Provider == "token" && id.Admin
}

func (s *Server) createToken(c *gin.Context) {
	var req tokenCreateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		abort(c, http.StatusBadRequest, err)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || len(req.Name) > 80 {
		abort(c, http.StatusBadRequest, errors.New("name must be 1 to 80 characters"))
		return
	}
	// Only a person's own sign-in (the dashboard, or the CLI's sign-in
	// credential) and the admin token create tokens: an API token, or an
	// identity an extension made, does not.
	if !mayCreateTokens(c) {
		abort(c, http.StatusForbidden, fmt.Errorf("only a sign-in creates tokens: sign in to the dashboard (Workspace, API tokens) or use `shpyrd login` with the admin token"))
		return
	}
	if c.GetBool(sessionAuthKey) {
		// The token outlives the session: the store says whether it is open.
		sid := sessionIDOf(c)
		s.rp.sessions.recheck(sid)
		if _, ok := s.rp.sessions.getIn(sid, s.realmAt(c), s.workspaceID(c)); !ok {
			abort(c, http.StatusUnauthorized, errors.New("your session has ended: sign in again"))
			return
		}
	}
	// Validate roles are within the caller's own.
	caller, _err2 := s.rolesOf(c)
	if _err2 != nil {
		abort(c, http.StatusBadGateway, _err2)
		return
	}
	callerID, _ := ext.IdentityFrom(c)
	if req.PlatformRole != "" {
		if authz.PlatformRank(req.PlatformRole) > authz.PlatformRank(caller.Platform) {
			abort(c, http.StatusBadRequest, fmt.Errorf("a token cannot have platform role %q: you are %s", req.PlatformRole, roleOrNone(caller.Platform)))
			return
		}
	}
	// Translate incoming slug-keyed projectRoles to grant-key-keyed (base36 ID),
	// so the stored token uses the stable identifier (RFC-0076).
	prs, _ := s.store.ListProjects(c.Request.Context(), s.workspace(c), false)
	slugToKey := make(map[string]string, len(prs))
	for _, p := range prs {
		slugToKey[p.Slug] = p.Short()
	}
	grantKeyRoles := make(map[string]string, len(req.ProjectRoles))
	for slug, role := range req.ProjectRoles {
		key := slugToKey[slug]
		if key == "" {
			key = slug // legacy or not yet mirrored: keep as-is
		}
		// The caller's effective role, not only their grants: a workspace
		// owner or admin administers every project (issue #31). The refusal
		// names the project as the caller did, never by its id: that would
		// tell a project that exists from one that does not.
		ownerRole := caller.ProjectRole(key)
		if authz.RankRole(role) > authz.RankRole(ownerRole) {
			abort(c, http.StatusBadRequest, fmt.Errorf("a token cannot be %s on %s: you are %s there", role, slug, roleOrNone(ownerRole)))
			return
		}
		switch role {
		case v1alpha1.RoleReader, v1alpha1.RoleUser, v1alpha1.RoleViewer, v1alpha1.RoleDeveloper, v1alpha1.RoleAdmin:
		default:
			abort(c, http.StatusBadRequest, fmt.Errorf("invalid role %q", role))
			return
		}
		grantKeyRoles[key] = role
	}
	var exp *time.Time
	if req.ExpiresIn != "" {
		d, err := parseDuration(req.ExpiresIn)
		if err != nil {
			abort(c, http.StatusBadRequest, err)
			return
		}
		t := time.Now().Add(d)
		exp = &t
	}
	value, _, hash, err := GenerateToken()
	if err != nil {
		abort(c, http.StatusInternalServerError, err)
		return
	}
	tok := store.APIToken{
		Name:         req.Name,
		OwnerEmail:   callerID.Email,
		PrincipalID:  callerID.Subject,
		PlatformRole: req.PlatformRole,
		ProjectRoles: grantKeyRoles,
		ExpiresAt:    exp,
	}
	created, err := s.store.CreateToken(c.Request.Context(), s.workspace(c), tok, hash)
	if err != nil {
		storeErr(c, err, "token")
		return
	}
	s.audit(c, "", "token.create", req.Name, "")
	c.JSON(http.StatusCreated, TokenCreateView{TokenView: tokenView(*created), Token: value})
}

// roleOrNone names a role in error messages, "no one" when empty.
func roleOrNone(role string) string {
	if role == "" {
		return "not granted any role"
	}
	return role
}

// deleteToken is DELETE /api/tokens/:id.
func (s *Server) deleteToken(c *gin.Context) {
	id := c.Param("id")
	caller, _err3 := s.rolesOf(c)
	if _err3 != nil {
		return
	}
	callerID, _ := ext.IdentityFrom(c)
	// Owners may revoke their own; admins may revoke any.
	tokens, err := s.store.ListTokens(c.Request.Context(), s.workspace(c), "")
	if err != nil {
		abort(c, http.StatusBadGateway, err)
		return
	}
	var target *store.APIToken
	for i := range tokens {
		if tokens[i].ID == id {
			target = &tokens[i]
		}
	}
	if target == nil {
		abort(c, http.StatusNotFound, errors.New("token not found"))
		return
	}
	if target.PrincipalID != callerID.Subject && !caller.Can(authz.ClusterAdmin, "") {
		abort(c, http.StatusForbidden, errors.New("you may only revoke your own tokens"))
		return
	}
	if err := s.store.DeleteToken(c.Request.Context(), s.workspace(c), id); err != nil {
		storeErr(c, err, "token")
		return
	}
	s.audit(c, "", "token.revoke", target.Name, "")
	c.Status(http.StatusNoContent)
}

func parseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if strings.HasSuffix(s, "d") {
		var days int
		if _, err := fmt.Sscanf(s, "%dd", &days); err != nil || days <= 0 || days > 3650 {
			return 0, fmt.Errorf("expiresIn must be like 30d, 90d, 365d (max 3650d)")
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	return 0, fmt.Errorf("expiresIn must be like 30d, 90d, 365d")
}
