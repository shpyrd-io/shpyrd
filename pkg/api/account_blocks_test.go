package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/remotecommand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/audit"
	"github.com/shpyrd-io/shpyrd/pkg/ext"
	"github.com/shpyrd-io/shpyrd/pkg/store"
)

// The fixtures' account of an email.
func fixtureAccount(email string) store.Account {
	return store.Account{Issuer: "https://fixtures.test", Subject: email}
}

func bearer(t *testing.T, s *Server, method, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func clusterAudits(t *testing.T, s *Server, action string) (out []string) {
	t.Helper()
	evs, err := s.kube.Kube.CoreV1().Events("").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs.Items {
		if e.Annotations[audit.AnnotationAction] == action {
			out = append(out, e.Annotations[audit.AnnotationActor]+"|"+e.Annotations[audit.AnnotationTarget]+"|"+e.Annotations[audit.AnnotationDetail])
		}
	}
	return out
}

// A block ends a person's session, CLI credential and API token, refuses
// their next sign-in at every door, and touches nobody else. Lifting it
// lets them sign in again and brings nothing old back.
func TestABlockedAccountHasNoWayIn(t *testing.T) {
	s, _ := newTestServer(t, nil, nil)
	ctx := t.Context()
	const ana, bia = "ana@example.test", "bia@example.test"
	if _, err := s.store.CreateWorkspace(ctx, store.Workspace{Slug: "acme", Name: "Acme"}); err != nil {
		t.Fatal(err)
	}
	for _, email := range []string{ana, bia} {
		if _, err := s.store.PutMembership(ctx, store.DefaultWorkspace, email, store.WorkspaceRoleOwner); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.store.PutMembership(ctx, "acme", ana, store.WorkspaceRoleOwner); err != nil {
		t.Fatal(err)
	}
	type access struct{ sid, csrf, api, cli string }
	enter := func(email string) access {
		t.Helper()
		var a access
		a.sid, a.csrf = signIn(t, s, ext.Identity{Email: email, Provider: "local"})
		person, err := s.store.GetIdentity(ctx, store.DefaultWorkspace, email)
		if err != nil {
			t.Fatal(err)
		}
		for kind, into := range map[string]*string{store.TokenKindToken: &a.api, store.TokenKindSession: &a.cli} {
			value, _, hash, err := GenerateToken()
			if err != nil {
				t.Fatal(err)
			}
			tok := store.APIToken{Name: "of " + kind + email, Kind: kind, OwnerEmail: email, PrincipalID: person.ID, PlatformRole: shpyrdv1.RolePlatformAdmin}
			if _, err := s.store.CreateToken(ctx, store.DefaultWorkspace, tok, hash); err != nil {
				t.Fatal(err)
			}
			*into = value
		}
		return a
	}
	codes := func(a access) [3]int {
		return [3]int{
			doCookie(t, s, "GET", "/api/projects", "", a.sid, a.csrf).Code,
			bearer(t, s, "GET", "/api/projects", a.api).Code,
			bearer(t, s, "GET", "/api/projects", a.cli).Code,
		}
	}
	anas, bias := enter(ana), enter(bia)
	in := [3]int{200, 200, 200}
	if a, b := codes(anas), codes(bias); a != in || b != in {
		t.Fatalf("before: %v %v", a, b)
	}

	// Whom it is about, and where they are, before deciding.
	rec := do(t, s, "GET", "/api/cluster/accounts?q="+ana, "", true)
	var found []AccountView
	if err := json.Unmarshal(rec.Body.Bytes(), &found); err != nil || len(found) != 1 || found[0].Account != fixtureAccount(ana) || found[0].Blocked || len(found[0].Workspaces) != 2 {
		t.Fatalf("accounts: %d %s", rec.Code, rec.Body)
	}
	for _, w := range found[0].Workspaces {
		if w.Role != store.WorkspaceRoleOwner || w.OnlyOwner != (w.Slug == "acme") {
			t.Errorf("workspace: %+v", w)
		}
	}

	body := `{"issuer":"https://fixtures.test","subject":"` + ana + `","email":"` + ana + `","reason":"abuse"}`
	for what, bad := range map[string]string{"no reason": strings.Replace(body, "abuse", " ", 1), "no subject": `{"issuer":"https://fixtures.test","reason":"abuse"}`} {
		if rec := do(t, s, "POST", "/api/cluster/account-blocks", bad, true); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", what, rec.Code, rec.Body)
		}
	}
	rec = do(t, s, "POST", "/api/cluster/account-blocks", body, true)
	var b store.AccountBlock
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil || rec.Code != http.StatusCreated || b.BlockedBy != "admin token" {
		t.Fatalf("block: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, s, "POST", "/api/cluster/account-blocks", body, true); rec.Code != http.StatusOK {
		t.Errorf("block again: %d %s", rec.Code, rec.Body)
	}
	for i, code := range codes(anas) {
		if code != http.StatusUnauthorized && code != http.StatusForbidden {
			t.Errorf("way %d in after the block: %d", i, code)
		}
	}
	if got := codes(bias); got != in {
		t.Errorf("someone else after the block: %v", got)
	}
	if w, err := s.store.Workspace(ctx, "acme"); err != nil || w.Status != store.WorkspaceActive {
		t.Errorf("the workspace: %+v %v", w, err)
	}

	// No door takes them: not one they are known at, not a new one, and
	// not without an email.
	who := ext.Identity{Issuer: "https://fixtures.test", ExternalSubject: ana, Email: ana, EmailVerified: true, Provider: "local"}
	if _, err := s.store.CreateWorkspace(ctx, store.Workspace{Slug: "fresh", Name: "Fresh"}); err != nil {
		t.Fatal(err)
	}
	noEmail := who
	noEmail.Email = ""
	for what, err := range map[string]error{
		"their workspace": s.admitSignIn(ctx, store.DefaultWorkspace, who), "a new workspace": s.admitSignIn(ctx, "fresh", who),
		"the console": s.admitConsole(ctx, who), "without an email": s.admitSignIn(ctx, "fresh", noEmail),
	} {
		if err != errAccountBlocked {
			t.Errorf("sign-in at %s: %v", what, err)
		}
	}
	// A workspace's own administrators do not lift it.
	if rec := doCookie(t, s, "PATCH", "/api/workspace/people/"+ana, `{"status":"active"}`, bias.sid, bias.csrf); rec.Code != http.StatusConflict {
		t.Errorf("let back in by a workspace: %d %s", rec.Code, rec.Body)
	}

	if rec := do(t, s, "DELETE", "/api/cluster/account-blocks/"+b.ID, "", true); rec.Code != http.StatusNoContent {
		t.Fatalf("unblock: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, s, "DELETE", "/api/cluster/account-blocks/"+b.ID, "", true); rec.Code != http.StatusNotFound {
		t.Errorf("unblock twice: %d", rec.Code)
	}
	if err := s.admitSignIn(ctx, store.DefaultWorkspace, who); err != nil {
		t.Errorf("sign-in after the unblock: %v", err)
	}
	if got := codes(anas); got[1] != http.StatusUnauthorized || got[2] != http.StatusUnauthorized {
		t.Errorf("old tokens after the unblock: %v", got)
	}
	if got := codes(enter(ana)); got != in {
		t.Errorf("signed in again: %v", got)
	}
	target := ana + " (" + ana + ")"
	if got := clusterAudits(t, s, "account.block"); len(got) != 1 || got[0] != "admin token|"+target+"|abuse" {
		t.Errorf("audit of the block: %q", got)
	}
	if got := clusterAudits(t, s, "account.unblock"); len(got) != 1 || got[0] != "admin token|"+target+"|" {
		t.Errorf("audit of the unblock: %q", got)
	}
}

// A replica that did not make the block, and still remembers the session,
// refuses it as soon as it reads the workspace's people again.
func TestABlockReachesTheOtherReplicas(t *testing.T) {
	s, cr := newTestServer(t, nil, nil)
	other, _ := newTestServerOn(t, s.store, cr, nil, s.kube)
	other.authz.TTL = time.Millisecond
	if _, err := s.store.PutMembership(t.Context(), store.DefaultWorkspace, "ana@example.test", store.WorkspaceRoleOwner); err != nil {
		t.Fatal(err)
	}
	sid, csrf := signIn(t, other, ext.Identity{Email: "ana@example.test", Provider: "local"})
	if rec := doCookie(t, other, "GET", "/api/projects", "", sid, csrf); rec.Code != http.StatusOK {
		t.Fatalf("before: %d %s", rec.Code, rec.Body)
	}
	if _, _, err := s.deps().BlockAccount(t.Context(), store.AccountBlock{Account: fixtureAccount("ana@example.test"), Reason: "blocked at the identity provider"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if rec := doCookie(t, other, "GET", "/api/projects", "", sid, csrf); rec.Code != http.StatusForbidden {
		t.Errorf("at the other replica: %d %s", rec.Code, rec.Body)
	}
	if got := clusterAudits(t, s, "account.block"); len(got) != 1 || !strings.HasPrefix(got[0], "the platform|") {
		t.Errorf("audit: %q", got)
	}
}

// Only the console's administrators see or make blocks.
func TestAccountBlocksAreTheOperators(t *testing.T) {
	s, _ := newTestServer(t, nil, nil)
	if _, err := s.store.PutMembership(t.Context(), store.DefaultWorkspace, "own@example.test", store.WorkspaceRoleOwner); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.PutMembership(t.Context(), store.DefaultWorkspace, "dev@example.test", store.WorkspaceRoleMember); err != nil {
		t.Fatal(err)
	}
	sid, csrf := signIn(t, s, ext.Identity{Email: "dev@example.test", Provider: "local"})
	for _, r := range [][3]string{
		{"GET", "/api/cluster/accounts?q=own@example.test", ""}, {"GET", "/api/cluster/account-blocks", ""},
		{"POST", "/api/cluster/account-blocks", `{"issuer":"https://fixtures.test","subject":"own@example.test","reason":"x"}`},
		{"DELETE", "/api/cluster/account-blocks/x", ""},
	} {
		if rec := doCookie(t, s, r[0], r[1], r[2], sid, csrf); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s by a member: %d %s", r[0], r[1], rec.Code, rec.Body)
		}
	}
	if list, err := s.store.ListAccountBlocks(t.Context()); err != nil || len(list) != 0 {
		t.Errorf("blocks: %v %v", list, err)
	}
}

// An open terminal closes when its person is blocked, and says why.
func TestAnOpenTerminalEndsWithTheAccess(t *testing.T) {
	f := newShellFixture(t, "")
	f.s.accessCheck, f.s.authz.TTL = 5*time.Millisecond, time.Millisecond
	f.s.execStream = func(ctx context.Context, _, _, _ string, _ []string, _ io.Reader, _ io.Writer, _ <-chan remotecommand.TerminalSize) error {
		<-ctx.Done()
		return ctx.Err()
	}
	if _, err := f.s.store.PutMembership(t.Context(), store.DefaultWorkspace, "ana@example.test", store.WorkspaceRoleOwner); err != nil {
		t.Fatal(err)
	}
	id, err := principalFixtureIdentity(f.s, t.Context(), store.RealmWorkspace, store.DefaultWorkspace, ext.Identity{Email: "ana@example.test", Provider: "local"})
	if err != nil {
		t.Fatal(err)
	}
	code, err := f.s.execTickets.mint(execTicket{Workspace: store.DefaultWorkspace, Identity: id, Project: "blog", Instance: "web.1"})
	if err != nil {
		t.Fatal(err)
	}
	hers, admins := f.dialWith(t, "web.1", code), f.dial(t, "web.1")
	defer hers.Close()
	defer admins.Close()
	if m := readControl(t, hers); m["type"] != "open" {
		t.Fatalf("open: %v", m)
	}
	readControl(t, admins)
	time.Sleep(30 * time.Millisecond)
	if got := auditDetails(t, f, "shell.close"); len(got) != 0 {
		t.Fatalf("closed before the block: %q", got)
	}
	if _, _, err := f.s.deps().BlockAccount(t.Context(), store.AccountBlock{Account: fixtureAccount("ana@example.test")}); err != nil {
		t.Fatal(err)
	}
	_ = hers.SetReadDeadline(time.Now().Add(5 * time.Second))
	if m := readControl(t, hers); m["type"] != "error" || m["message"] != errAccessEnded.Error() {
		t.Errorf("told: %v", m)
	}
	waitFor(t, "the close to be audited", func() bool { return len(auditDetails(t, f, "shell.close")) > 0 })
	if got := auditDetails(t, f, "shell.close"); len(got) != 1 || !strings.Contains(got[0], "access ended") {
		t.Errorf("audit: %q", got)
	}
}

// A log that is followed ends too, whoever's token follows it.
func TestAFollowedLogEndsWithTheAccess(t *testing.T) {
	shop := &shpyrdv1.App{ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: "app-shop"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "shop-build-1-build-pod", Namespace: "app-shop", Labels: map[string]string{"kpack.io/build": "shop-build-1"}},
		Spec: corev1.PodSpec{InitContainers: []corev1.Container{{Name: "prepare"}}}, Status: corev1.PodStatus{Phase: corev1.PodPending}}
	s, _ := newTestServer(t, nil, []client.Object{shop}, pod)
	s.accessCheck, s.authz.TTL = 5*time.Millisecond, time.Millisecond
	ctx := t.Context()
	if _, err := s.store.PutMembership(ctx, store.DefaultWorkspace, "ana@example.test", store.WorkspaceRoleOwner); err != nil {
		t.Fatal(err)
	}
	person, err := principalFixtureIdentity(s, ctx, store.RealmWorkspace, store.DefaultWorkspace, ext.Identity{Email: "ana@example.test", Provider: "local"})
	if err != nil {
		t.Fatal(err)
	}
	value, _, hash, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.CreateToken(ctx, store.DefaultWorkspace, store.APIToken{Name: "ci", OwnerEmail: person.Email, PrincipalID: person.Subject, Kind: store.TokenKindSession}, hash); err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() {
		rec := bearer(t, s, "GET", "/api/projects/shop/builds/shop-build-1/logs?follow=true", value)
		done <- rec.Result().Status + " " + rec.Body.String()
	}()
	select {
	case got := <-done:
		t.Fatalf("ended before the block: %s", got)
	case <-time.After(60 * time.Millisecond):
	}
	if _, _, err := s.deps().BlockAccount(ctx, store.AccountBlock{Account: fixtureAccount("ana@example.test")}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("the log is still followed after the block")
	}
}
