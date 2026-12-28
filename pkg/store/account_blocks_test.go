package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// A blocked account reads as suspended everywhere it is known, keeps
// nothing open, and gets back its place, not its sessions, when the block
// is lifted.
func TestAccountBlock(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			if _, err := s.CreateWorkspace(ctx, Workspace{Slug: "acme", Name: "Acme"}); err != nil {
				t.Fatal(err)
			}
			account := Account{Issuer: "https://idp.test", Connector: "accounts", Subject: "ana"}
			join := func(ws, realm, email, subject, connector string) *Identity {
				t.Helper()
				p, err := s.TouchIdentity(ctx, ws, Identity{Realm: realm, Email: email, Issuer: account.Issuer, Subject: subject, Connector: connector})
				if err != nil {
					t.Fatal(err)
				}
				return p
			}
			open := func(ws string, p *Identity, key string) {
				t.Helper()
				who, _ := json.Marshal(map[string]string{"subject": p.ID})
				door := ws
				if p.Realm == RealmConsole {
					door = ""
				}
				if err := s.PutSession(ctx, door, Session{ID: "session-" + key, Identity: who, CSRF: "c"}); err != nil {
					t.Fatal(err)
				}
				if _, err := s.CreateToken(ctx, ws, APIToken{Name: key, OwnerEmail: p.Email, PrincipalID: p.ID}, "token-"+key); err != nil {
					t.Fatal(err)
				}
				if _, err := s.CreateOAuthToken(ctx, ws, OAuthToken{ClientID: "client", Email: p.Email, Subject: p.ID, Hash: "oauth-" + key, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
					t.Fatal(err)
				}
				if err := s.PutOAuthCode(ctx, OAuthCode{Hash: "code-" + key, WorkspaceID: p.WorkspaceID, ClientID: "client", Email: p.Email, Subject: p.ID, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
					t.Fatal(err)
				}
			}
			live := func(key string) (n int) {
				if _, err := s.GetSession(ctx, "session-"+key); err == nil {
					n++
				}
				if tok, err := s.LookupToken(ctx, "token-"+key); err == nil && tok != nil {
					n++
				}
				if _, err := s.OAuthTokenByHash(ctx, "oauth-"+key); err == nil {
					n++
				}
				return n
			}
			here := join(DefaultWorkspace, "", "ana@example.test", "ana", "accounts")
			there := join("acme", "", "ana@old.example.test", "ana", "accounts")
			console := join(DefaultWorkspace, RealmConsole, "ana@example.test", "ana", "accounts")
			// The same address, the same subject at another connector: other accounts.
			other := join("acme", "", "ana@example.test", "bia", "accounts")
			elsewhere := join("acme", "", "ana@example.test", "ana", "company")
			for ws, p := range map[string]*Identity{DefaultWorkspace: here, "acme": there} {
				if _, err := s.PutMembership(ctx, ws, p.ID, WorkspaceRoleOwner); err != nil {
					t.Fatal(err)
				}
			}
			open(DefaultWorkspace, here, "here")
			open("acme", there, "there")
			open(DefaultWorkspace, console, "console")
			open("acme", other, "other")
			open("acme", elsewhere, "elsewhere")

			// The four with the address, and the first account's in the
			// workspace that knows it by an older one.
			if found, err := s.FindIdentities(ctx, "ANA@example.test"); err != nil || len(found) != 5 {
				t.Errorf("found by email: %d %v", len(found), err)
			}
			if found, err := s.FindIdentities(ctx, "ana"); err != nil || len(found) != 4 {
				t.Errorf("found by subject: %d %v", len(found), err)
			}
			if _, _, err := s.BlockAccount(ctx, AccountBlock{Account: Account{Subject: "ana"}}); err == nil {
				t.Error("blocked an account without an issuer")
			}

			b, created, err := s.BlockAccount(ctx, AccountBlock{Account: account, Email: "Ana@Example.test", Reason: "abuse", BlockedBy: "op"})
			if err != nil || !created || b.ID == "" || b.Email != "ana@example.test" || b.Reason != "abuse" || b.BlockedBy != "op" || b.CreatedAt.IsZero() {
				t.Fatalf("block: %+v %v %v", b, created, err)
			}
			if again, created, err := s.BlockAccount(ctx, AccountBlock{Account: account, Reason: "other"}); err != nil || created || again.ID != b.ID || again.Reason != "abuse" {
				t.Errorf("block again: %+v %v %v", again, created, err)
			}
			status := func(ws string, p *Identity) string {
				t.Helper()
				got, err := s.GetIdentity(ctx, ws, p.ID)
				if err != nil {
					t.Fatal(err)
				}
				if got.Blocked != (got.Status == StatusSuspended) {
					t.Errorf("%s: blocked %v with status %s", p.ID, got.Blocked, got.Status)
				}
				return got.Status
			}
			if a, b, c := status(DefaultWorkspace, here), status("acme", there), status(DefaultWorkspace, console); a != StatusSuspended || b != StatusSuspended || c != StatusSuspended {
				t.Errorf("blocked: %s %s %s", a, b, c)
			}
			if a, b := status("acme", other), status("acme", elsewhere); a != StatusActive || b != StatusActive {
				t.Errorf("other accounts: %s %s", a, b)
			}
			for key, want := range map[string]int{"here": 0, "there": 0, "console": 0, "other": 3, "elsewhere": 3} {
				if n := live(key); n != want {
					t.Errorf("%s: %d open, want %d", key, n, want)
				}
			}
			if _, err := s.TakeOAuthCode(ctx, "code-here"); err == nil {
				t.Error("an authorization code outlived the block")
			}
			if _, err := s.TakeOAuthCode(ctx, "code-other"); err != nil {
				t.Errorf("someone else's code: %v", err)
			}
			if got, err := s.MembershipsOf(ctx, account.Issuer, account.Connector, account.Subject); err != nil || len(got) != 0 {
				t.Errorf("memberships while blocked: %v %v", got, err)
			}
			// Letting them in, in one workspace, does not lift it; nor does a
			// workspace they are first seen in later.
			if got, err := s.SetIdentityStatus(ctx, "acme", there.ID, StatusActive); err != nil || got.Status != StatusSuspended {
				t.Errorf("reactivated in a workspace: %+v %v", got, err)
			}
			if got := join(DefaultWorkspace, "", "new@example.test", "ana", "accounts"); got.Status != StatusSuspended || !got.Blocked {
				t.Errorf("seen again: %+v", got)
			}
			for a, want := range map[Account]bool{account: true, {Issuer: account.Issuer, Connector: "company", Subject: "ana"}: false, {}: false} {
				if got, err := s.AccountBlocked(ctx, a); err != nil || got != want {
					t.Errorf("AccountBlocked(%+v) = %v %v", a, got, err)
				}
			}
			if list, err := s.ListAccountBlocks(ctx); err != nil || len(list) != 1 || list[0].Account != account {
				t.Errorf("list: %+v %v", list, err)
			}

			// A session opened while the block was made does not come alive.
			if _, err := s.SetIdentityStatus(ctx, DefaultWorkspace, here.ID, StatusSuspended); err != nil {
				t.Fatal(err)
			}
			who, _ := json.Marshal(map[string]string{"subject": there.ID})
			if err := s.PutSession(ctx, "acme", Session{ID: "session-late", Identity: who, CSRF: "c"}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.UnblockAccount(ctx, account, false); err != nil {
				t.Fatal(err)
			}
			if _, err := s.UnblockAccount(ctx, account, false); !errors.Is(err, ErrNotFound) {
				t.Errorf("unblock twice: %v", err)
			}
			if n := live("late") + live("there"); n != 0 {
				t.Errorf("%d came back with the unblock", n)
			}
			if got, _ := s.GetIdentity(ctx, "acme", there.ID); got.Status != StatusActive || got.Blocked {
				t.Errorf("after the unblock: %+v", got)
			}
			// A suspension the workspace made is its own, and stays.
			if got, _ := s.GetIdentity(ctx, DefaultWorkspace, here.ID); got.Status != StatusSuspended || got.Blocked {
				t.Errorf("suspended by the workspace: %+v", got)
			}
			if got, err := s.MembershipsOf(ctx, account.Issuer, account.Connector, account.Subject); err != nil || len(got) != 1 {
				t.Errorf("memberships after the unblock: %v %v", got, err)
			}
		})
	}
}

// An account is found by any email it has, with every identity it has: the
// workspaces that know it by another email included.
// A service may lift the block it made, so a person's block takes the place
// of it, and never the other way round.
func TestAPersonsBlockTakesThePlaceOfAServices(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx, s := context.Background(), open(t)
			account := Account{Issuer: "https://idp.test", Subject: "ana"}
			block := func(b AccountBlock, wantNew bool, by, reason string, service bool) string {
				t.Helper()
				b.Account = account
				got, created, err := s.BlockAccount(ctx, b)
				if err != nil || created != wantNew || got.BlockedBy != by || got.Reason != reason || got.Service != service || got.Email != "ana@example.test" {
					t.Fatalf("block by %s: %+v %v %v", b.BlockedBy, got, created, err)
				}
				list, err := s.ListAccountBlocks(ctx)
				if err != nil || len(list) != 1 || list[0].BlockedBy != by || list[0].Service != service {
					t.Fatalf("list: %+v %v", list, err)
				}
				return got.ID
			}
			first := block(AccountBlock{Email: "ana@example.test", Reason: "left", BlockedBy: "idp", Service: true}, true, "idp", "left", true)
			block(AccountBlock{Reason: "again", BlockedBy: "idp", Service: true}, false, "idp", "left", true)
			if id := block(AccountBlock{Reason: "abuse", BlockedBy: "op"}, true, "op", "abuse", false); id != first {
				t.Errorf("the block changed its id: %s, was %s", id, first)
			}
			block(AccountBlock{Reason: "left", BlockedBy: "idp", Service: true}, false, "op", "abuse", false)
			block(AccountBlock{Reason: "other", BlockedBy: "op2"}, false, "op", "abuse", false)
		})
	}
}

func TestFindIdentitiesFollowsTheAccount(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			if _, err := s.CreateWorkspace(ctx, Workspace{Slug: "acme", Name: "Acme"}); err != nil {
				t.Fatal(err)
			}
			for _, p := range []struct{ ws, email, subject, connector string }{
				{DefaultWorkspace, "new@example.test", "u1", "c"}, {"acme", "old@example.test", "u1", "c"},
				{"acme", "other@example.test", "u1", "another"}, {DefaultWorkspace, "bia@example.test", "u2", "c"},
			} {
				if _, err := s.TouchIdentity(ctx, p.ws, Identity{Realm: RealmWorkspace, Email: p.email, Issuer: "https://idp.test", Subject: p.subject, Connector: p.connector}); err != nil {
					t.Fatal(err)
				}
			}
			for key, want := range map[string]string{
				"new@example.test": "new@example.test old@example.test", "OLD@example.test": "new@example.test old@example.test",
				"bia@example.test": "bia@example.test", "u1": "new@example.test old@example.test other@example.test", "nobody": "", " ": "",
			} {
				list, err := s.FindIdentities(ctx, key)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, it := range list {
					got = append(got, it.Email)
				}
				if strings.Join(got, " ") != want {
					t.Errorf("%q finds %q, want %q", key, got, want)
				}
			}
		})
	}
}

// A service lifts a service's block and leaves a person's in place; a person
// lifts either.
func TestWhoLiftsAnAccountBlock(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx, s := context.Background(), open(t)
			account := Account{Issuer: "https://idp.test", Subject: "ana"}
			block := func(service bool) string {
				t.Helper()
				b, _, err := s.BlockAccount(ctx, AccountBlock{Account: account, Reason: "x", Service: service})
				if err != nil {
					t.Fatal(err)
				}
				return b.ID
			}
			lifts := func(byService bool, id string) {
				t.Helper()
				if b, err := s.UnblockAccount(ctx, account, byService); err != nil || b.ID != id {
					t.Errorf("lift by a service %v: %+v %v", byService, b, err)
				}
				if blocked, err := s.AccountBlocked(ctx, account); err != nil || blocked {
					t.Errorf("after the lift: %v %v", blocked, err)
				}
			}
			none := func(byService bool) {
				t.Helper()
				if b, err := s.UnblockAccount(ctx, account, byService); !errors.Is(err, ErrNotFound) {
					t.Errorf("nothing to lift by a service %v: %+v %v", byService, b, err)
				}
			}
			none(true)
			none(false)
			lifts(true, block(true))
			lifts(false, block(true))
			id := block(false)
			none(true)
			if list, err := s.ListAccountBlocks(ctx); err != nil || len(list) != 1 || list[0].ID != id || list[0].Service {
				t.Errorf("a person's block: %+v %v", list, err)
			}
			lifts(false, id)
		})
	}
}
