package api

import (
	"net/http"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/ext"
	"github.com/shpyrd-io/shpyrd/pkg/store"
)

// A removed person's open session opens nothing, on the routes that ask
// for no role too.
func TestARemovedPersonsSessionOpensNothing(t *testing.T) {
	s, _ := newTestServer(t, nil, nil)
	s.authz.TTL = 1
	ctx := t.Context()
	for _, email := range []string{"ana@example.test", "bia@example.test"} {
		if _, err := s.store.TouchIdentity(ctx, store.DefaultWorkspace, store.Identity{Email: email, Provider: "local"}); err != nil {
			t.Fatal(err)
		}
	}
	sid, csrf := signIn(t, s, ext.Identity{Email: "ana@example.test", Provider: "local"})
	other, otherCSRF := signIn(t, s, ext.Identity{Email: "bia@example.test", Provider: "local"})

	if rec := do(t, s, "DELETE", "/api/workspace/people/ana@example.test", "", true); rec.Code != http.StatusNoContent {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body.String())
	}
	for _, r := range []struct{ method, path, body string }{
		{"POST", "/api/tokens", `{"name":"late"}`},
		{"POST", "/api/sources", "x"},
		{"GET", "/api/tokens", ""},
		{"GET", "/api/workspace", ""},
		{"GET", "/api/projects", ""},
		{"GET", "/api/launcher", ""},
		{"GET", "/api/links", ""},
	} {
		if rec := doCookie(t, s, r.method, r.path, r.body, sid, csrf); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "suspended") {
			t.Errorf("%s %s after the removal = %d %s, want 403", r.method, r.path, rec.Code, rec.Body.String())
		}
		if rec := doCookie(t, s, r.method, r.path, r.body, other, otherCSRF); rec.Code == http.StatusForbidden || rec.Code == http.StatusUnauthorized {
			t.Errorf("%s %s by someone else = %d %s", r.method, r.path, rec.Code, rec.Body.String())
		}
	}

	// It still tells them why, and signs out.
	if rec := doCookie(t, s, "GET", "/api/me", "", sid, csrf); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"suspended":true`) {
		t.Errorf("me after the removal = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doCookie(t, s, "POST", "/api/auth/logout", "", sid, csrf); rec.Code >= 400 {
		t.Errorf("sign out after the removal = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doCookie(t, s, "GET", "/api/me", "", sid, csrf); rec.Code != http.StatusUnauthorized {
		t.Errorf("me after signing out = %d, want 401", rec.Code)
	}
}

// Asking for a token on a project one has no role on answers the same
// whether the project exists or not, and names it as the caller did.
func TestATokenRefusalDoesNotTellWhichProjectsExist(t *testing.T) {
	shop := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: "app-shop"}}
	s, _ := newTestServer(t, nil, []client.Object{shop})
	s.authz.TTL = 1
	ctx := t.Context()
	p, err := s.store.UpsertProject(ctx, store.Project{ID: "7b1f3c52-6d0e-4f0a-9a51-0c6b8f4e2d10", WorkspaceID: store.DefaultWorkspace, Slug: "shop", Name: "shop", Namespace: "app-shop"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.TouchIdentity(ctx, store.DefaultWorkspace, store.Identity{Email: "ana@example.test", Provider: "local"}); err != nil {
		t.Fatal(err)
	}
	// With a role given to someone, roles count: ana has none.
	if _, _, err := s.store.PutTeam(ctx, store.DefaultWorkspace, store.Team{Name: "ops", Members: []string{"ops@example.test"}, PlatformRole: shpyrdv1.RolePlatformAdmin}); err != nil {
		t.Fatal(err)
	}
	s.authz.Invalidate()
	sid, csrf := signIn(t, s, ext.Identity{Email: "ana@example.test", Provider: "local"})
	ask := func(slug string) string {
		rec := doCookie(t, s, "POST", "/api/tokens", `{"name":"ci","projectRoles":{"`+slug+`":"developer"}}`, sid, csrf)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s, want 400", slug, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	real, none := ask("shop"), ask("nope")
	if strings.Contains(real, p.Short()) {
		t.Errorf("the refusal gives the project's id away: %s", real)
	}
	if strings.ReplaceAll(real, "shop", "nope") != none {
		t.Errorf("the refusals differ:\n%s\n%s", real, none)
	}
}
