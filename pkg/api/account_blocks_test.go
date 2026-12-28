package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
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
	if got := codes(anas); got != [3]int{401, 401, 401} {
		t.Errorf("old session and tokens after the unblock: %v", got)
	}
	if got := codes(enter(ana)); got != in {
		t.Errorf("signed in again: %v", got)
	}
	target := ana + " (" + ana + ")"
	if got := clusterAudits(t, s, "account.block"); len(got) != 1 || got[0] != "admin token|"+target+"|abuse" {
		t.Errorf("audit of the block: %q", got)
	}
	if got := clusterAudits(t, s, "account.unblock"); len(got) != 1 || got[0] != "admin token|"+target+"|had been blocked for: abuse" {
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

// What a session grants outlives it, so a replica that still remembers a
// session the block ended grants nothing with it, not even after the block
// is lifted.
func TestAnEndedSessionMakesNoCredential(t *testing.T) {
	s, cr := newTestServer(t, nil, nil)
	other, _ := newTestServerOn(t, s.store, cr, nil, s.kube)
	const ana = "ana@example.test"
	if _, err := s.store.PutMembership(t.Context(), store.DefaultWorkspace, ana, store.WorkspaceRoleOwner); err != nil {
		t.Fatal(err)
	}
	for what, grant := range map[string]func(sid, csrf string) (made bool, detail string){
		"an API token": func(sid, csrf string) (bool, string) {
			rec := doCookie(t, other, "POST", "/api/tokens", `{"name":"late","platformRole":"platform-admin"}`, sid, csrf)
			return rec.Code != http.StatusUnauthorized, rec.Body.String()
		},
		"a CLI sign-in": func(sid, csrf string) (bool, string) {
			_, user := startDevice(t, other)
			rec := activate(t, other, sid, map[string]string{"csrf": csrf, "code": user, "decision": "allow"})
			return rec.Code != http.StatusFound, rec.Body.String()
		},
		"an answer to an extension's form": func(sid, _ string) (bool, string) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/oauth/authorize", nil)
			c.Request.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
			_, _, ok := (&host{s: other}).Session(c)
			return ok, "a session"
		},
	} {
		sid, csrf := signIn(t, other, ext.Identity{Email: ana, Provider: "local"})
		if rec := doCookie(t, other, "GET", "/api/projects", "", sid, csrf); rec.Code != http.StatusOK {
			t.Fatalf("before: %d %s", rec.Code, rec.Body)
		}
		if _, _, err := s.deps().BlockAccount(t.Context(), store.AccountBlock{Account: fixtureAccount(ana), Reason: "x"}); err != nil {
			t.Fatal(err)
		}
		if err := s.deps().UnblockAccount(t.Context(), fixtureAccount(ana), ""); err != nil {
			t.Fatal(err)
		}
		if made, detail := grant(sid, csrf); made {
			t.Errorf("%s: %s", what, detail)
		}
	}
	if list, err := s.store.ListTokens(t.Context(), store.DefaultWorkspace, ""); err != nil || len(list) != 0 {
		t.Errorf("tokens: %+v %v", list, err)
	}
}

// A person their workspace suspended does not finish a CLI sign-in with the
// session they had, and an extension opens no session for a blocked account.
func TestASuspendedPersonSignsNoCLIIn(t *testing.T) {
	s, _ := newTestServer(t, nil, nil)
	const ana = "ana@example.test"
	for _, email := range []string{ana, "bia@example.test"} {
		if _, err := s.store.PutMembership(t.Context(), store.DefaultWorkspace, email, store.WorkspaceRoleOwner); err != nil {
			t.Fatal(err)
		}
	}
	sid, csrf := signIn(t, s, ext.Identity{Email: ana, Provider: "local"})
	bsid, bcsrf := signIn(t, s, ext.Identity{Email: "bia@example.test", Provider: "local"})
	_, user := startDevice(t, s)
	if rec := doCookie(t, s, "PATCH", "/api/workspace/people/"+ana, `{"status":"suspended"}`, bsid, bcsrf); rec.Code >= 300 {
		t.Fatalf("suspend: %d %s", rec.Code, rec.Body)
	}
	if rec := activate(t, s, sid, map[string]string{"csrf": csrf, "code": user, "decision": "allow"}); rec.Code == http.StatusOK {
		t.Errorf("CLI sign-in: %d %s", rec.Code, rec.Body)
	}
	if list, err := s.store.ListTokens(t.Context(), store.DefaultWorkspace, ""); err != nil || len(list) != 0 {
		t.Errorf("tokens: %+v %v", list, err)
	}

	who := ext.Identity{Issuer: "https://fixtures.test", ExternalSubject: ana, Subject: ana, Email: ana, Provider: "local"}
	if _, _, err := (&host{s: s}).OpenSession(t.Context(), store.RealmWorkspace, store.DefaultWorkspace, who); err != nil {
		t.Errorf("a session before the block: %v", err)
	}
	if _, _, err := s.deps().BlockAccount(t.Context(), store.AccountBlock{Account: fixtureAccount(ana), Reason: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (&host{s: s}).OpenSession(t.Context(), store.RealmWorkspace, store.DefaultWorkspace, who); err != errAccountBlocked {
		t.Errorf("a session for a blocked account: %v", err)
	}
}

// A restore says who had made the block, and the audit trail who restored it.
func TestARestoredBlockKeepsItsAuthor(t *testing.T) {
	s, _ := newTestServer(t, nil, nil)
	rec := do(t, s, "POST", "/api/cluster/account-blocks", `{"issuer":"https://idp.test","subject":"u","reason":"abuse","blockedBy":"op@example.test"}`, true)
	var b store.AccountBlock
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil || rec.Code != http.StatusCreated || b.BlockedBy != "op@example.test" {
		t.Errorf("block: %d %s", rec.Code, rec.Body)
	}
	if got := clusterAudits(t, s, "account.block"); len(got) != 1 || got[0] != "admin token|u|abuse" {
		t.Errorf("audit: %q", got)
	}
}

// An account known by several addresses is shown by the one asked for,
// which the block then records.
func TestAnAccountIsShownByTheAddressAskedFor(t *testing.T) {
	s, _ := newTestServer(t, nil, nil)
	if _, err := s.store.CreateWorkspace(t.Context(), store.Workspace{Slug: "acme", Name: "Acme"}); err != nil {
		t.Fatal(err)
	}
	for ws, email := range map[string]string{store.DefaultWorkspace: "zana@example.test", "acme": "ana.old@example.test"} {
		if _, err := s.store.TouchIdentity(t.Context(), ws, store.Identity{Realm: store.RealmWorkspace, Email: email, Name: email, Issuer: "https://idp.test", Subject: "u1"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{"zana@example.test", "ana.old@example.test"} {
		var found []AccountView
		rec := do(t, s, "GET", "/api/cluster/accounts?q="+strings.ToUpper(q), "", true)
		if err := json.Unmarshal(rec.Body.Bytes(), &found); err != nil || len(found) != 1 || found[0].Email != q || found[0].Name != q || len(found[0].Workspaces) != 2 {
			t.Errorf("%s: %s", q, rec.Body)
		}
	}
}

// What an extension blocks is a service's, whatever it says; a restore keeps
// whose each block was.
func TestWhoseABlockIs(t *testing.T) {
	s, _ := newTestServer(t, nil, nil)
	b, _, err := s.deps().BlockAccount(t.Context(), store.AccountBlock{Account: fixtureAccount("ana@example.test"), Reason: strings.Repeat("é", 400), BlockedBy: "idp"})
	if err != nil || !b.Service || len(b.Reason) != maxBlockReason {
		t.Fatalf("by an extension: %+v %v", b, err)
	}
	post := func(subject, more string) (out store.AccountBlock) {
		t.Helper()
		rec := do(t, s, "POST", "/api/cluster/account-blocks", `{"issuer":"https://fixtures.test","subject":"`+subject+`","reason":"x"`+more+`}`, true)
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		return out
	}
	if got := post("ana@example.test", ""); got.Service || got.BlockedBy != "admin token" {
		t.Errorf("taken over: %+v", got)
	}
	if got := post("bia@example.test", `,"blockedBy":"idp","service":true`); !got.Service || got.BlockedBy != "idp" {
		t.Errorf("restored: %+v", got)
	}
	if got := post("caio@example.test", `,"service":true`); got.Service {
		t.Errorf("a person's block says it is a service's: %+v", got)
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

// failingBlocks is a store that does not answer what a block is read from.
type failingBlocks struct{ store.Store }

func (failingBlocks) AccountBlocked(context.Context, store.Account) (bool, error) {
	return false, errors.New("unavailable")
}

func (failingBlocks) ListIdentities(context.Context, string) ([]store.Identity, error) {
	return nil, errors.New("unavailable")
}

// Nobody signs in while the store cannot say whether they are blocked.
func TestAnUnreadableBlockAdmitsNobody(t *testing.T) {
	s, _ := newTestServer(t, nil, nil)
	s.store = failingBlocks{s.store}
	if err := s.admitAccount(t.Context(), ext.Identity{Issuer: "https://fixtures.test", ExternalSubject: "ana@example.test"}); err == nil || strings.Contains(err.Error(), "unavailable") {
		t.Errorf("admitted, or told the store's error: %v", err)
	}
}

// What stays open follows the person: the owner of the token it was opened
// with, and through a store that does not answer for a while.
func TestWhatStaysOpenFollowsThePerson(t *testing.T) {
	s, cr := newTestServer(t, nil, nil)
	s.accessCheck, s.authz.TTL = 5*time.Millisecond, time.Nanosecond
	const ana = "ana@example.test"
	if _, err := s.store.PutMembership(t.Context(), store.DefaultWorkspace, ana, store.WorkspaceRoleOwner); err != nil {
		t.Fatal(err)
	}
	owner, err := principalFixtureIdentity(s, t.Context(), store.RealmWorkspace, store.DefaultWorkspace, ext.Identity{Email: ana, Provider: "local"})
	if err != nil {
		t.Fatal(err)
	}
	open := func() (context.Context, func() bool) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", "/", nil)
		ext.SetIdentity(c, ext.Identity{Subject: "token:1", Provider: "api-token"})
		c.Set(tokenOwnerKey, owner)
		ctx, ended, stop := s.whileAdmitted(c, t.Context())
		t.Cleanup(stop)
		return ctx, ended
	}

	good := s.authz.Store
	s.authz.Store = failingBlocks{good}
	ctx, ended := open()
	select {
	case <-ctx.Done():
		t.Fatalf("a store that does not answer ended it (%v)", ended())
	case <-time.After(60 * time.Millisecond):
	}

	s2, _ := newTestServerOn(t, good, cr, nil, s.kube)
	s2.accessCheck, s2.authz.TTL = s.accessCheck, s.authz.TTL
	s = s2
	ctx, ended = open()
	if _, _, err := s.deps().BlockAccount(t.Context(), store.AccountBlock{Account: fixtureAccount(ana)}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
		if !ended() {
			t.Errorf("ended by something else: %v", context.Cause(ctx))
		}
	case <-time.After(5 * time.Second):
		t.Error("what the blocked person's token opened is still open")
	}
}

// An operator does not lock themselves out.
func TestNobodyBlocksThemselves(t *testing.T) {
	s, _ := newTestServer(t, nil, nil)
	for who, want := range map[string]int{"op@example.test": http.StatusBadRequest, "ana@example.test": http.StatusCreated} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest("POST", "/api/cluster/account-blocks", strings.NewReader(`{"issuer":"https://fixtures.test","subject":"`+who+`","reason":"x"}`))
		ext.SetIdentity(c, ext.Identity{Issuer: "https://fixtures.test", ExternalSubject: "op@example.test", Subject: "p1", Email: "op@example.test", Provider: "local"})
		s.blockAccount(c)
		if rec.Code != want {
			t.Errorf("%s: %d %s", who, rec.Code, rec.Body)
		}
	}
}

// A person's block stays when an extension asks to lift it, one it took over
// from an extension included, and the asking changes nothing.
func TestAnExtensionLeavesAPersonsBlock(t *testing.T) {
	for what, extensionFirst := range map[string]bool{"made by a person": false, "taken over by a person": true} {
		t.Run(what, func(t *testing.T) {
			s, _ := newTestServer(t, nil, nil)
			ctx := t.Context()
			const ana = "ana@example.test"
			if _, err := s.store.PutMembership(ctx, store.DefaultWorkspace, ana, store.WorkspaceRoleOwner); err != nil {
				t.Fatal(err)
			}
			sid, csrf := signIn(t, s, ext.Identity{Email: ana, Provider: "local"})
			person, err := s.store.GetIdentity(ctx, store.DefaultWorkspace, ana)
			if err != nil {
				t.Fatal(err)
			}
			values := map[string]string{}
			for _, kind := range []string{store.TokenKindToken, store.TokenKindSession} {
				value, _, hash, err := GenerateToken()
				if err != nil {
					t.Fatal(err)
				}
				tok := store.APIToken{Name: kind, Kind: kind, OwnerEmail: ana, PrincipalID: person.ID, PlatformRole: shpyrdv1.RolePlatformAdmin}
				if _, err := s.store.CreateToken(ctx, store.DefaultWorkspace, tok, hash); err != nil {
					t.Fatal(err)
				}
				values[kind] = value
			}
			codes := func() [3]int {
				return [3]int{
					doCookie(t, s, "GET", "/api/projects", "", sid, csrf).Code,
					bearer(t, s, "GET", "/api/projects", values[store.TokenKindToken]).Code,
					bearer(t, s, "GET", "/api/projects", values[store.TokenKindSession]).Code,
				}
			}
			if got := codes(); got != [3]int{200, 200, 200} {
				t.Fatalf("before: %v", got)
			}
			if extensionFirst {
				if _, _, err := s.deps().BlockAccount(ctx, store.AccountBlock{Account: fixtureAccount(ana), Reason: "left"}); err != nil {
					t.Fatal(err)
				}
			}
			rec := do(t, s, "POST", "/api/cluster/account-blocks", `{"issuer":"https://fixtures.test","subject":"`+ana+`","reason":"abuse"}`, true)
			if rec.Code >= 300 {
				t.Fatalf("block: %d %s", rec.Code, rec.Body)
			}
			before, err := s.store.ListAccountBlocks(ctx)
			if err != nil || len(before) != 1 || before[0].Service || before[0].Reason != "abuse" || before[0].BlockedBy != "admin token" {
				t.Fatalf("blocks: %+v %v", before, err)
			}

			if err := s.deps().UnblockAccount(ctx, fixtureAccount(ana), "back"); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("lift by an extension: %v", err)
			}
			if after, err := s.store.ListAccountBlocks(ctx); err != nil || len(after) != 1 || after[0] != before[0] {
				t.Errorf("blocks: %+v %v", after, err)
			}
			if blocked, err := s.store.AccountBlocked(ctx, fixtureAccount(ana)); err != nil || !blocked {
				t.Errorf("blocked: %v %v", blocked, err)
			}
			who := ext.Identity{Issuer: "https://fixtures.test", ExternalSubject: ana, Email: ana, EmailVerified: true, Provider: "local"}
			if err := s.admitSignIn(ctx, store.DefaultWorkspace, who); err != errAccountBlocked {
				t.Errorf("sign-in: %v", err)
			}
			for i, code := range codes() {
				if code != http.StatusUnauthorized && code != http.StatusForbidden {
					t.Errorf("way %d in: %d", i, code)
				}
			}
			if got := clusterAudits(t, s, "account.unblock"); len(got) != 0 {
				t.Errorf("audit: %q", got)
			}
		})
	}
}

// An extension lifts a block that is a service's: one an extension made, or one
// restored as such.
func TestAnExtensionLiftsAServicesBlock(t *testing.T) {
	const ana = "ana@example.test"
	for what, block := range map[string]func(t *testing.T, s *Server){
		"made by an extension": func(t *testing.T, s *Server) {
			if _, _, err := s.deps().BlockAccount(t.Context(), store.AccountBlock{Account: fixtureAccount(ana), Reason: "left"}); err != nil {
				t.Fatal(err)
			}
		},
		"restored": func(t *testing.T, s *Server) {
			rec := do(t, s, "POST", "/api/cluster/account-blocks", `{"issuer":"https://fixtures.test","subject":"`+ana+`","reason":"left","blockedBy":"idp","service":true}`, true)
			if rec.Code != http.StatusCreated {
				t.Fatalf("restore: %d %s", rec.Code, rec.Body)
			}
		},
	} {
		t.Run(what, func(t *testing.T) {
			s, _ := newTestServer(t, nil, nil)
			block(t, s)
			if err := s.deps().UnblockAccount(t.Context(), fixtureAccount(ana), "back"); err != nil {
				t.Fatal(err)
			}
			if list, err := s.store.ListAccountBlocks(t.Context()); err != nil || len(list) != 0 {
				t.Errorf("blocks: %+v %v", list, err)
			}
			who := ext.Identity{Issuer: "https://fixtures.test", ExternalSubject: ana, Email: ana, EmailVerified: true, Provider: "local"}
			if err := s.admitSignIn(t.Context(), store.DefaultWorkspace, who); err != nil {
				t.Errorf("sign-in: %v", err)
			}
			if got := clusterAudits(t, s, "account.unblock"); len(got) != 1 || got[0] != "the platform|"+ana+"|back" {
				t.Errorf("audit: %q", got)
			}
			if err := s.deps().UnblockAccount(t.Context(), fixtureAccount(ana), "back"); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("lift twice: %v", err)
			}
		})
	}
}

// An administrator lifts either kind of block.
func TestAnAdministratorLiftsEitherBlock(t *testing.T) {
	const ana = "ana@example.test"
	for what, extension := range map[string]bool{"a person's": false, "an extension's": true} {
		t.Run(what, func(t *testing.T) {
			s, _ := newTestServer(t, nil, nil)
			if extension {
				if _, _, err := s.deps().BlockAccount(t.Context(), store.AccountBlock{Account: fixtureAccount(ana), Reason: "abuse"}); err != nil {
					t.Fatal(err)
				}
			} else if rec := do(t, s, "POST", "/api/cluster/account-blocks", `{"issuer":"https://fixtures.test","subject":"`+ana+`","reason":"abuse"}`, true); rec.Code != http.StatusCreated {
				t.Fatalf("block: %d %s", rec.Code, rec.Body)
			}
			list, err := s.store.ListAccountBlocks(t.Context())
			if err != nil || len(list) != 1 || list[0].Service != extension {
				t.Fatalf("blocks: %+v %v", list, err)
			}
			path := "/api/cluster/account-blocks/" + list[0].ID
			if rec := do(t, s, "DELETE", "/api/cluster/account-blocks/unknown", "", true); rec.Code != http.StatusNotFound {
				t.Errorf("unknown: %d %s", rec.Code, rec.Body)
			}
			if rec := do(t, s, "DELETE", path, "", true); rec.Code != http.StatusNoContent {
				t.Fatalf("unblock: %d %s", rec.Code, rec.Body)
			}
			if rec := do(t, s, "DELETE", path, "", true); rec.Code != http.StatusNotFound {
				t.Errorf("unblock twice: %d %s", rec.Code, rec.Body)
			}
			if got := clusterAudits(t, s, "account.unblock"); len(got) != 1 || got[0] != "admin token|"+ana+"|had been blocked for: abuse" {
				t.Errorf("audit: %q", got)
			}
		})
	}
}
