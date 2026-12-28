package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shpyrd-io/shpyrd/pkg/ids"
)

// The same behaviour for every implementation. Postgres runs when
// SHPYRD_TEST_DATABASE_URL points at an empty database (CI provides one).
func implementations(t *testing.T) map[string]func(t *testing.T) Store {
	impls := map[string]func(t *testing.T) Store{
		"memory": func(t *testing.T) Store { return NewMemory() },
	}
	if url := os.Getenv("SHPYRD_TEST_DATABASE_URL"); url != "" {
		impls["postgres"] = func(t *testing.T) Store {
			ctx := context.Background()
			p, err := Open(ctx, url)
			if err != nil {
				t.Fatal(err)
			}
			dropAll(t, p) // a clean slate per test
			if err := p.Migrate(ctx, DefaultWorkspaceSpec{Slug: DefaultWorkspace, Name: "test platform", Address: "example.test"}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(p.Close)
			return p
		}
	}
	return impls
}

// dropAll empties the test database: every table the migrations create,
// dependents first.
func dropAll(t *testing.T, p *Postgres) {
	t.Helper()
	ctx := context.Background()
	for _, table := range []string{"account_blocks", "oom_kills", "archive_downloads", "cli_devices", "pending_logins", "exec_tickets", "github_user_links", "github_installations", "cost_export_chunks", "cost_exports", "cost_daily", "cost_collections", "cost_drains", "cost_lines", "console_users", "settings", "project_icons", "projects", "sleep_events", "cogs_buckets", "invoice_lines", "usage_hourly", "usage_buckets", "workspace_plans", "plans", "oauth_tokens", "oauth_codes", "oauth_clients", "workspace_hosts", "invitations", "memberships", "api_tokens", "domain_claims", "edge_codes", "sessions", "grants", "teams", "identities", "workspaces", "schema_migrations"} {
		if _, err := p.pool.Exec(ctx, "DROP TABLE IF EXISTS "+table); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStoreConformance(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			if err := s.Migrate(ctx, DefaultWorkspaceSpec{Name: "ignored on second run"}); err != nil {
				t.Fatal(err)
			}

			// The implicit workspace exists and can be renamed.
			w, err := s.Workspace(ctx, DefaultWorkspace)
			if err != nil || w.Slug != DefaultWorkspace || w.Name == "" {
				t.Fatalf("workspace: %+v %v", w, err)
			}
			if _, err := s.Workspace(ctx, "nope"); !errors.Is(err, ErrNotFound) {
				t.Errorf("unknown workspace: %v", err)
			}
			if w, err := s.UpdateWorkspace(ctx, DefaultWorkspace, "Acme"); err != nil || w.Name != "Acme" {
				t.Errorf("rename: %+v %v", w, err)
			}
			if w, err := s.UpdateWorkspaceSettings(ctx, DefaultWorkspace, WorkspaceSettings{JoinPolicy: JoinListed}); err != nil || w.Settings.JoinPolicy != JoinListed {
				t.Errorf("settings: %+v %v", w, err)
			}
			if w, _ := s.Workspace(ctx, DefaultWorkspace); w.Settings.JoinPolicy != JoinListed {
				t.Errorf("settings not persisted: %+v", w)
			}
			// Domain claims: created with a token, verified later, connector updatable.
			claim, err := s.PutDomainClaim(ctx, DefaultWorkspace, "Acme.com", "google")
			if err != nil || claim.Domain != "acme.com" || claim.Token == "" || claim.VerifiedAt != nil {
				t.Fatalf("claim: %+v %v", claim, err)
			}
			again, _ := s.PutDomainClaim(ctx, DefaultWorkspace, "acme.com", "okta")
			if again.Token != claim.Token || again.Connector != "okta" {
				t.Errorf("claim update: %+v", again)
			}
			if v, err := s.MarkDomainVerified(ctx, DefaultWorkspace, "acme.com", time.Now()); err != nil || v.VerifiedAt == nil {
				t.Errorf("verify: %+v %v", v, err)
			}
			if claims, _ := s.ListDomainClaims(ctx, DefaultWorkspace); len(claims) != 1 || claims[0].VerifiedAt == nil {
				t.Errorf("claims = %+v", claims)
			}
			if err := s.DeleteDomainClaim(ctx, DefaultWorkspace, "nope.com"); !errors.Is(err, ErrNotFound) {
				t.Errorf("delete unknown claim: %v", err)
			}

			for _, email := range []string{"ops@example.test", "dev@example.test", "fin@example.test", "owner@example.test"} {
				if _, err := s.TouchIdentity(ctx, DefaultWorkspace, Identity{Email: email, Issuer: "https://idp.test", Subject: email}); err != nil {
					t.Fatal(err)
				}
			}
			// Teams: create, update in place, normalised emails.
			team, created, err := s.PutTeam(ctx, DefaultWorkspace, Team{Name: "platform", Description: "ops", Members: []string{" Ops@Example.test ", "ops@example.test", "dev@example.test"}, Groups: []string{"g1", "g1"}, PlatformRole: "platform-admin"})
			if err != nil || !created || team.ID == "" || len(team.Members) != 2 || team.Members[0] != "ops@example.test" || len(team.Groups) != 1 {
				t.Fatalf("put team: %+v created=%v %v", team, created, err)
			}
			team2, created, err := s.PutTeam(ctx, DefaultWorkspace, Team{Name: "platform", Members: []string{"ops@example.test"}})
			if err != nil || created || team2.ID != team.ID || len(team2.Members) != 1 || team2.PlatformRole != "" {
				t.Fatalf("update team: %+v created=%v %v", team2, created, err)
			}
			if _, _, err := s.PutTeam(ctx, DefaultWorkspace, Team{Name: "finance", Members: []string{"fin@example.test"}}); err != nil {
				t.Fatal(err)
			}
			teams, err := s.ListTeams(ctx, DefaultWorkspace)
			if err != nil || len(teams) != 3 || teams[0].Name != "everyone" || !teams[0].Everyone || teams[1].Name != "finance" {
				t.Fatalf("list teams: %+v %v", teams, err)
			}
			// The built-in team is neither editable nor deletable, but grantable.
			if _, _, err := s.PutTeam(ctx, DefaultWorkspace, Team{Name: TeamEveryone, Members: []string{"x@example.test"}}); !errors.Is(err, ErrBuiltIn) {
				t.Errorf("put everyone: %v", err)
			}
			if err := s.DeleteTeam(ctx, DefaultWorkspace, TeamEveryone); !errors.Is(err, ErrBuiltIn) {
				t.Errorf("delete everyone: %v", err)
			}
			if _, err := s.AddGrant(ctx, DefaultWorkspace, Grant{Project: "intranet", Role: "user", Team: TeamEveryone}); err != nil {
				t.Errorf("grant everyone: %v", err)
			}
			_ = s.DeleteProjectGrants(ctx, DefaultWorkspace, "intranet")
			if _, err := s.GetTeam(ctx, DefaultWorkspace, "nope"); !errors.Is(err, ErrNotFound) {
				t.Errorf("get unknown team: %v", err)
			}

			// Grants: by user and by team, conflicts, unknown team.
			g1, err := s.AddGrant(ctx, DefaultWorkspace, Grant{Project: "shop", Role: "developer", User: "Dev@Example.test"})
			if err != nil || g1.User != "dev@example.test" || g1.ID == "" {
				t.Fatalf("add grant: %+v %v", g1, err)
			}
			if _, err := s.AddGrant(ctx, DefaultWorkspace, Grant{Project: "shop", Role: "developer", User: "dev@example.test"}); !errors.Is(err, ErrConflict) {
				t.Errorf("duplicate grant: %v", err)
			}
			if _, err := s.AddGrant(ctx, DefaultWorkspace, Grant{Project: "shop", Role: "admin", Team: "nope"}); !errors.Is(err, ErrNotFound) {
				t.Errorf("unknown team grant: %v", err)
			}
			g2, err := s.AddGrant(ctx, DefaultWorkspace, Grant{Project: "shop", Role: "admin", Team: "platform"})
			if err != nil || g2.Team != "platform" {
				t.Fatalf("team grant: %+v %v", g2, err)
			}
			if _, err := s.AddGrant(ctx, DefaultWorkspace, Grant{Project: "blog", Role: "viewer", Team: "finance"}); err != nil {
				t.Fatal(err)
			}
			all, _ := s.ListGrants(ctx, DefaultWorkspace)
			shop, _ := s.ListProjectGrants(ctx, DefaultWorkspace, "shop")
			if len(all) != 3 || len(shop) != 2 || all[0].Project != "blog" {
				t.Errorf("grants: all=%d shop=%d first=%s", len(all), len(shop), all[0].Project)
			}

			// Deleting a team removes its grants; deleting a grant by id.
			if err := s.DeleteTeam(ctx, DefaultWorkspace, "finance"); err != nil {
				t.Fatal(err)
			}
			all, _ = s.ListGrants(ctx, DefaultWorkspace)
			if len(all) != 2 {
				t.Errorf("grants after team delete = %d", len(all))
			}
			if err := s.DeleteGrant(ctx, DefaultWorkspace, g1.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteGrant(ctx, DefaultWorkspace, g1.ID); !errors.Is(err, ErrNotFound) {
				t.Errorf("delete twice: %v", err)
			}
			if err := s.DeleteTeam(ctx, DefaultWorkspace, "nope"); !errors.Is(err, ErrNotFound) {
				t.Errorf("delete unknown team: %v", err)
			}
			if err := s.DeleteProjectGrants(ctx, DefaultWorkspace, "shop"); err != nil {
				t.Fatal(err)
			}
			if all, _ = s.ListGrants(ctx, DefaultWorkspace); len(all) != 0 {
				t.Errorf("grants after project delete = %d", len(all))
			}

			// Identities: first sight creates, later sights update.
			id1, err := s.TouchIdentity(ctx, DefaultWorkspace, Identity{Email: "Maria@Example.test", Name: "Maria", Provider: "google", Groups: []string{"finance"}})
			if err != nil || id1.Email != "maria@example.test" || id1.Realm != "workspace" || len(id1.Groups) != 1 {
				t.Fatalf("touch: %+v %v", id1, err)
			}
			time.Sleep(5 * time.Millisecond)
			id2, err := s.TouchIdentity(ctx, DefaultWorkspace, Identity{Email: "maria@example.test", Provider: "okta"})
			if err != nil || id2.ID != id1.ID || id2.Name != "Maria" || id2.Provider != "okta" || len(id2.Groups) != 1 || !id2.LastSeenAt.After(id1.FirstSeenAt) {
				t.Fatalf("touch again: %+v %v", id2, err)
			}
			ids, _ := s.ListIdentities(ctx, DefaultWorkspace)
			if len(ids) != 5 || ids[0].Status != StatusActive {
				t.Errorf("identities = %+v", ids)
			}
			if sus, err := s.SetIdentityStatus(ctx, DefaultWorkspace, "maria@example.test", StatusSuspended); err != nil || sus.Status != StatusSuspended {
				t.Errorf("suspend: %v %+v", err, sus)
			}
			if _, err := s.SetIdentityStatus(ctx, DefaultWorkspace, "nobody@example.test", StatusSuspended); !errors.Is(err, ErrNotFound) {
				t.Errorf("suspend unknown: %v", err)
			}
			if _, err := s.SetIdentityStatus(ctx, DefaultWorkspace, "maria@example.test", StatusActive); err != nil {
				t.Fatal(err)
			}

			// Export / import round trip into a fresh store.
			if _, _, err := s.PutTeam(ctx, DefaultWorkspace, Team{Name: "finance", Members: []string{"fin@example.test"}}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.AddGrant(ctx, DefaultWorkspace, Grant{Project: "blog", Role: "user", Team: "finance"}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.PutMembership(ctx, DefaultWorkspace, "Owner@example.test", WorkspaceRoleOwner); err != nil {
				t.Fatal(err)
			}
			dump, err := s.Export(ctx, DefaultWorkspace)
			if err != nil || dump.Version != DumpVersion || len(dump.Teams) != 3 || len(dump.Grants) != 1 || len(dump.Identities) != 5 || len(dump.Domains) != 1 || len(dump.Memberships) != 1 {
				t.Fatalf("export: %+v %v", dump, err)
			}
			fresh := NewMemory()
			res, err := fresh.Import(ctx, DefaultWorkspace, dump, false)
			if err != nil || res.Teams != 2 || res.Grants != 1 || res.Identities != 5 || res.Memberships != 1 {
				t.Fatalf("import: %+v %v", res, err)
			}
			if claims, _ := fresh.ListDomainClaims(ctx, DefaultWorkspace); len(claims) != 1 || claims[0].VerifiedAt == nil {
				t.Errorf("imported claims = %+v", claims)
			}
			if roles, _ := fresh.ListMemberships(ctx, DefaultWorkspace); len(roles) != 1 || roles[0].Email != "owner@example.test" || roles[0].Role != WorkspaceRoleOwner {
				t.Errorf("imported memberships = %+v", roles)
			}
			res, err = fresh.Import(ctx, DefaultWorkspace, dump, false)
			if err != nil || res.Teams != 0 || res.Memberships != 0 || res.Skipped != 4 {
				t.Errorf("import again without overwrite: %+v %v", res, err)
			}
			if err := s.DeleteIdentity(ctx, DefaultWorkspace, "maria@example.test"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMembershipsAndInvitations(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			ws := DefaultWorkspace

			for _, email := range []string{"ada@example.test", "bob@example.test"} {
				if _, err := s.TouchIdentity(ctx, ws, Identity{Email: email, Issuer: "https://idp.test", Subject: email}); err != nil {
					t.Fatal(err)
				}
			}
			// Roles: administrative email lookup resolves to an existing principal.
			if _, err := s.PutMembership(ctx, ws, "ada@example.test", "king"); err == nil {
				t.Error("an unknown role was accepted")
			}
			if _, err := s.PutMembership(ctx, "nope", "ada@example.test", WorkspaceRoleOwner); !errors.Is(err, ErrNotFound) {
				t.Errorf("unknown workspace: %v", err)
			}
			mb, err := s.PutMembership(ctx, ws, " Ada@Example.test ", WorkspaceRoleOwner)
			if err != nil || mb.Email != "ada@example.test" || mb.Role != WorkspaceRoleOwner || mb.ID == "" {
				t.Fatalf("put: %+v %v", mb, err)
			}
			again, err := s.PutMembership(ctx, ws, "ada@example.test", WorkspaceRoleMember)
			if err != nil || again.ID != mb.ID || again.Role != WorkspaceRoleMember {
				t.Fatalf("update: %+v %v", again, err)
			}
			if _, err := s.PutMembership(ctx, ws, "bob@example.test", WorkspaceRoleAdmin); err != nil {
				t.Fatal(err)
			}
			roles, err := s.ListMemberships(ctx, ws)
			if err != nil || len(roles) != 2 || roles[0].Email != "ada@example.test" || roles[1].Role != WorkspaceRoleAdmin {
				t.Fatalf("list: %+v %v", roles, err)
			}
			if err := s.DeleteMembership(ctx, ws, "ADA@example.test"); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteMembership(ctx, ws, "ada@example.test"); !errors.Is(err, ErrNotFound) {
				t.Errorf("delete again: %v", err)
			}
			if roles, _ := s.ListMemberships(ctx, ws); len(roles) != 1 {
				t.Errorf("after delete: %+v", roles)
			}

			// Across workspaces, by bound external identity only.
			if got, err := s.MembershipsOf(ctx, "https://idp.test", "", "bob@example.test"); err != nil || len(got) != 1 || got[0].Role != WorkspaceRoleAdmin || got[0].Email != "bob@example.test" {
				t.Errorf("memberships of bob: %+v %v", got, err)
			}
			for _, key := range [][3]string{{"https://idp.test", "", "ada@example.test"}, {"https://idp.test", "other", "bob@example.test"}, {"https://other.test", "", "bob@example.test"}, {"", "", ""}} {
				if got, err := s.MembershipsOf(ctx, key[0], key[1], key[2]); err != nil || len(got) != 0 {
					t.Errorf("memberships of %v: %+v %v", key, got, err)
				}
			}
			if _, err := s.TouchIdentity(ctx, ws, Identity{Email: "carol@example.test", Issuer: "https://idp.test", Subject: "carol"}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.PutMembership(ctx, ws, "carol@example.test", WorkspaceRoleMember); err != nil {
				t.Fatal(err)
			}
			if _, err := s.SetIdentityStatus(ctx, ws, "carol@example.test", StatusSuspended); err != nil {
				t.Fatal(err)
			}
			if got, _ := s.MembershipsOf(ctx, "https://idp.test", "", "carol"); len(got) != 0 {
				t.Errorf("a suspended person holds memberships: %+v", got)
			}
			if err := s.DeleteMembership(ctx, ws, "carol@example.test"); err != nil {
				t.Fatal(err)
			}

			// Invitations: one per email, replaced by a re-invite, found by
			// the token's hash, team optional and checked.
			if _, err := s.CreateInvitation(ctx, ws, Invitation{Email: "eve@example.test", Role: WorkspaceRoleMember, Team: "ghosts"}, "h1"); !errors.Is(err, ErrNotFound) {
				t.Errorf("unknown team: %v", err)
			}
			if _, _, err := s.PutTeam(ctx, ws, Team{Name: "dev"}); err != nil {
				t.Fatal(err)
			}
			inv, err := s.CreateInvitation(ctx, ws, Invitation{Email: "Eve@example.test", Role: WorkspaceRoleMember, Team: "dev", InvitedBy: "bob@example.test"}, "h1")
			if err != nil || inv.Email != "eve@example.test" || inv.Team != "dev" || inv.ID == "" || inv.ExpiresAt.IsZero() || inv.Expired(time.Now()) {
				t.Fatalf("create: %+v %v", inv, err)
			}
			if got, err := s.InvitationByToken(ctx, "h1"); err != nil || got.ID != inv.ID || got.InvitedBy != "bob@example.test" {
				t.Fatalf("by token: %+v %v", got, err)
			}
			if _, err := s.InvitationByToken(ctx, "nope"); !errors.Is(err, ErrNotFound) {
				t.Errorf("unknown token: %v", err)
			}
			replaced, err := s.CreateInvitation(ctx, ws, Invitation{Email: "eve@example.test", Role: WorkspaceRoleAdmin, ExpiresAt: time.Now().Add(-time.Hour)}, "h2")
			if err != nil || replaced.ID == inv.ID || replaced.Role != WorkspaceRoleAdmin || !replaced.Expired(time.Now()) {
				t.Fatalf("re-invite: %+v %v", replaced, err)
			}
			if _, err := s.InvitationByToken(ctx, "h1"); !errors.Is(err, ErrNotFound) {
				t.Errorf("old token still works: %v", err)
			}
			if _, err := s.CreateInvitation(ctx, ws, Invitation{Email: "fin@example.test", Role: WorkspaceRoleMember, Team: "dev"}, "h3"); err != nil {
				t.Fatal(err)
			}
			list, err := s.ListInvitations(ctx, ws)
			if err != nil || len(list) != 2 || list[0].Email != "eve@example.test" || list[1].Team != "dev" {
				t.Fatalf("list: %+v %v", list, err)
			}
			// Deleting the team leaves the invitation, without the team.
			if err := s.DeleteTeam(ctx, ws, "dev"); err != nil {
				t.Fatal(err)
			}
			if list, _ := s.ListInvitations(ctx, ws); len(list) != 2 || list[1].Team != "" {
				t.Errorf("after team delete: %+v", list)
			}
			if err := s.DeleteInvitation(ctx, ws, replaced.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteInvitation(ctx, ws, replaced.ID); !errors.Is(err, ErrNotFound) {
				t.Errorf("delete again: %v", err)
			}
			if list, _ := s.ListInvitations(ctx, ws); len(list) != 1 {
				t.Errorf("after delete: %+v", list)
			}
		})
	}
}

// Workspace hosts (RFC-0033 names): custom domains and moved addresses,
// unique across the platform, one primary at most; the address changes.
func TestWorkspaceHosts(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			acme, err := s.CreateWorkspace(ctx, Workspace{Slug: "acme", Name: "Acme", Address: "acme.shpyrd.test"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.CreateWorkspace(ctx, Workspace{Slug: "beta", Name: "Beta", Address: "beta.shpyrd.test"}); err != nil {
				t.Fatal(err)
			}
			h, err := s.PutWorkspaceHost(ctx, "acme", WorkspaceHost{Host: "Intranet.Acme.com.", Kind: HostCustom})
			if err != nil || h.Host != "intranet.acme.com" || h.Token == "" || h.VerifiedAt != nil || h.Primary || h.WorkspaceID != acme.ID {
				t.Fatalf("put: %+v %v", h, err)
			}
			if _, err := s.PutWorkspaceHost(ctx, "acme", WorkspaceHost{Host: "x", Kind: "weird"}); err == nil {
				t.Error("bad kind accepted")
			}
			// Another workspace's address, or a host of another workspace, is taken.
			if _, err := s.PutWorkspaceHost(ctx, "acme", WorkspaceHost{Host: "beta.shpyrd.test", Kind: HostCustom}); !errors.Is(err, ErrConflict) {
				t.Errorf("another address: %v", err)
			}
			if _, err := s.PutWorkspaceHost(ctx, "beta", WorkspaceHost{Host: "intranet.acme.com", Kind: HostCustom}); !errors.Is(err, ErrConflict) {
				t.Errorf("another's host: %v", err)
			}
			if _, err := s.PutWorkspaceHost(ctx, "acme", WorkspaceHost{Host: "acme.shpyrd.test", Kind: HostCustom}); !errors.Is(err, ErrConflict) {
				t.Errorf("own address as host: %v", err)
			}
			// Verify and make primary; the token stays; a second primary clears the first.
			now := time.Now().Truncate(time.Second)
			v, err := s.PutWorkspaceHost(ctx, "acme", WorkspaceHost{Host: "intranet.acme.com", Kind: HostCustom, Primary: true, VerifiedAt: &now})
			if err != nil || v.ID != h.ID || v.Token != h.Token || v.VerifiedAt == nil || !v.Primary {
				t.Fatalf("update: %+v %v", v, err)
			}
			if _, err := s.PutWorkspaceHost(ctx, "acme", WorkspaceHost{Host: "apps.acme.com", Kind: HostCustom, Primary: true, VerifiedAt: &now}); err != nil {
				t.Fatal(err)
			}
			list, _ := s.ListWorkspaceHosts(ctx, "acme")
			if len(list) != 2 || list[0].Host != "apps.acme.com" || !list[0].Primary || list[1].Primary {
				t.Errorf("list: %+v", list)
			}
			w, rec, err := s.WorkspaceByHost(ctx, "INTRANET.acme.com")
			if err != nil || w.Slug != "acme" || rec.Host != "intranet.acme.com" {
				t.Errorf("by host: %+v %+v %v", w, rec, err)
			}
			if _, _, err := s.WorkspaceByHost(ctx, "nobody.example"); !errors.Is(err, ErrNotFound) {
				t.Errorf("unknown host: %v", err)
			}
			// The address changes; the old one may become a moved host; taken ones are refused.
			if _, err := s.UpdateWorkspaceAddress(ctx, "acme", "beta.shpyrd.test"); !errors.Is(err, ErrConflict) {
				t.Errorf("address of another: %v", err)
			}
			if _, err := s.UpdateWorkspaceAddress(ctx, "acme", "apps.acme.com"); !errors.Is(err, ErrConflict) {
				t.Errorf("address equal to a host: %v", err)
			}
			moved, err := s.UpdateWorkspaceAddress(ctx, "acme", "Acme-Corp.shpyrd.test")
			if err != nil || moved.Address != "acme-corp.shpyrd.test" {
				t.Fatalf("move: %+v %v", moved, err)
			}
			exp := now.Add(30 * 24 * time.Hour)
			if _, err := s.PutWorkspaceHost(ctx, "acme", WorkspaceHost{Host: "acme.shpyrd.test", Kind: HostMoved, ExpiresAt: &exp}); err != nil {
				t.Fatalf("moved host: %v", err)
			}
			if _, err := s.CreateWorkspace(ctx, Workspace{Slug: "gamma", Name: "G", Address: "acme.shpyrd.test"}); err == nil {
				t.Error("a moved host must not become another workspace's address")
			}
			// Export carries the hosts; import restores custom ones, skips moved.
			dump, _ := s.Export(ctx, "acme")
			if len(dump.Hosts) != 3 || dump.Version != DumpVersion {
				t.Errorf("export hosts: %+v", dump.Hosts)
			}
			fresh := NewMemory()
			if _, err := fresh.CreateWorkspace(ctx, Workspace{Slug: "acme", Name: "Acme", Address: "acme-corp.shpyrd.test"}); err != nil {
				t.Fatal(err)
			}
			res, err := fresh.Import(ctx, "acme", dump, false)
			if err != nil || res.Hosts != 2 {
				t.Errorf("import hosts: %+v %v", res, err)
			}
			if err := s.DeleteWorkspaceHost(ctx, "acme", "apps.acme.com"); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteWorkspaceHost(ctx, "acme", "apps.acme.com"); !errors.Is(err, ErrNotFound) {
				t.Errorf("delete again: %v", err)
			}
		})
	}
}

// The OAuth 2.1 server's records (RFC-0032): clients, one-use codes,
// refresh tokens that rotate and expire.
func TestOAuthRecords(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			ws := DefaultWorkspace
			w, _ := s.Workspace(ctx, ws)
			c, err := s.CreateOAuthClient(ctx, ws, OAuthClient{ClientID: "cl_1", Name: "Claude", RedirectURIs: []string{"https://claude.ai/cb"}})
			if err != nil || c.ID == "" || c.WorkspaceID != w.ID {
				t.Fatalf("client: %+v %v", c, err)
			}
			if _, err := s.CreateOAuthClient(ctx, ws, OAuthClient{ClientID: "cl_1"}); !errors.Is(err, ErrConflict) {
				t.Errorf("duplicate client: %v", err)
			}
			if got, err := s.OAuthClientByID(ctx, "cl_1"); err != nil || got.Name != "Claude" || len(got.RedirectURIs) != 1 {
				t.Errorf("by id: %+v %v", got, err)
			}
			if _, err := s.OAuthClientByID(ctx, "nope"); !errors.Is(err, ErrNotFound) {
				t.Errorf("unknown client: %v", err)
			}
			// Codes: taken once.
			if err := s.PutOAuthCode(ctx, OAuthCode{Hash: "h1", WorkspaceID: w.ID, ClientID: "cl_1", Email: "Ada@x.test", RedirectURI: "https://claude.ai/cb", CodeChallenge: "ch", Scope: "projects:read", ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
				t.Fatal(err)
			}
			code, err := s.TakeOAuthCode(ctx, "h1")
			if err != nil || code.Email != "ada@x.test" || code.ClientID != "cl_1" || code.CodeChallenge != "ch" {
				t.Fatalf("take: %+v %v", code, err)
			}
			if _, err := s.TakeOAuthCode(ctx, "h1"); !errors.Is(err, ErrNotFound) {
				t.Errorf("code twice: %v", err)
			}
			_ = s.PutOAuthCode(ctx, OAuthCode{Hash: "h2", WorkspaceID: w.ID, ClientID: "cl_1", Email: "a@x.test", RedirectURI: "r", CodeChallenge: "c", ExpiresAt: time.Now().Add(-time.Second)})
			if _, err := s.TakeOAuthCode(ctx, "h2"); !errors.Is(err, ErrNotFound) {
				t.Errorf("expired code: %v", err)
			}
			// Refresh tokens: found by hash while live, rotated, listed per person, deleted.
			tok, err := s.CreateOAuthToken(ctx, ws, OAuthToken{ClientID: "cl_1", Email: "Ada@x.test", Subject: "principal-ada", Scope: "projects:read", Hash: "r1", ExpiresAt: time.Now().Add(time.Hour)})
			if err != nil || tok.ID == "" || tok.Email != "ada@x.test" {
				t.Fatalf("token: %+v %v", tok, err)
			}
			if got, err := s.OAuthTokenByHash(ctx, "r1"); err != nil || got.ID != tok.ID || got.ClientName != "Claude" {
				t.Errorf("by hash: %+v %v", got, err)
			}
			// A connection is found by its id, in its own workspace, while it is live.
			if got, err := s.OAuthTokenByID(ctx, ws, tok.ID); err != nil || got.ID != tok.ID || got.Subject != "principal-ada" || got.ClientName != "Claude" {
				t.Errorf("by id: %+v %v", got, err)
			}
			if _, err := s.OAuthTokenByID(ctx, ws, "no-such-connection"); !errors.Is(err, ErrNotFound) {
				t.Errorf("unknown id: %v", err)
			}
			if err := s.RotateOAuthToken(ctx, tok.ID, "r2", time.Now().Add(2*time.Hour)); err != nil {
				t.Fatal(err)
			}
			if _, err := s.OAuthTokenByHash(ctx, "r1"); !errors.Is(err, ErrNotFound) {
				t.Errorf("old hash after rotation: %v", err)
			}
			if got, err := s.OAuthTokenByHash(ctx, "r2"); err != nil || got.LastUsedAt == nil {
				t.Errorf("rotated: %+v %v", got, err)
			}
			if got, err := s.OAuthTokenByID(ctx, ws, tok.ID); err != nil || got.ID != tok.ID {
				t.Errorf("by id after rotation: %+v %v", got, err)
			}
			expired, err := s.CreateOAuthToken(ctx, ws, OAuthToken{ClientID: "cl_1", Email: "bob@x.test", Hash: "r3", ExpiresAt: time.Now().Add(-time.Minute)})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.OAuthTokenByID(ctx, ws, expired.ID); !errors.Is(err, ErrNotFound) {
				t.Errorf("expired id: %v", err)
			}
			if _, err := s.OAuthTokenByHash(ctx, "r3"); !errors.Is(err, ErrNotFound) {
				t.Errorf("expired token: %v", err)
			}
			if list, _ := s.ListOAuthTokens(ctx, ws, "principal-ada"); len(list) != 1 || list[0].ClientName != "Claude" {
				t.Errorf("list: %+v", list)
			}
			if all, _ := s.ListOAuthTokens(ctx, ws, ""); len(all) != 2 {
				t.Errorf("list all: %+v", all)
			}
			if err := s.DeleteOAuthToken(ctx, ws, tok.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.OAuthTokenByID(ctx, ws, tok.ID); !errors.Is(err, ErrNotFound) {
				t.Errorf("deleted id: %v", err)
			}
			if err := s.DeleteOAuthToken(ctx, ws, tok.ID); !errors.Is(err, ErrNotFound) {
				t.Errorf("delete twice: %v", err)
			}
		})
	}
}

// A workspace holds a bounded number of clients: at the limit, the oldest
// unused ones past the cutoff make room, and the ones with a refresh token
// or an unexpired code never do.
func TestOAuthClientLimit(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			ws := DefaultWorkspace
			w, _ := s.Workspace(ctx, ws)
			if _, err := s.CreateWorkspace(ctx, Workspace{Slug: "other", Name: "Other", Address: "other.shpyrd.test"}); err != nil {
				t.Fatal(err)
			}
			past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
			reg := func(slug, id string, max int, cutoff time.Time) error {
				_, err := s.RegisterOAuthClient(ctx, slug, OAuthClient{ClientID: id, Name: id, RedirectURIs: []string{"https://x.test/cb"}}, max, cutoff)
				return err
			}
			has := func(id string) bool { _, err := s.OAuthClientByID(ctx, id); return err == nil }
			for _, id := range []string{"used", "waiting", "old1", "old2"} {
				if err := reg(ws, id, 4, past); err != nil {
					t.Fatalf("register %s: %v", id, err)
				}
			}
			if _, err := s.CreateOAuthToken(ctx, ws, OAuthToken{ClientID: "used", Email: "a@x.test", Hash: "h-used", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
				t.Fatal(err)
			}
			if err := s.PutOAuthCode(ctx, OAuthCode{Hash: "c-waiting", WorkspaceID: w.ID, ClientID: "waiting", Email: "a@x.test", RedirectURI: "r", CodeChallenge: "c", ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
				t.Fatal(err)
			}
			// At the limit and nothing older than the cutoff: refused, nothing stored or removed.
			if err := reg(ws, "new1", 4, past); !errors.Is(err, ErrFull) {
				t.Fatalf("at the limit: %v, want ErrFull", err)
			}
			if has("new1") || !has("old1") || !has("old2") {
				t.Errorf("a refused registration changed the clients")
			}
			// Another workspace is not at its limit.
			if err := reg("other", "elsewhere", 4, past); err != nil {
				t.Errorf("another workspace: %v", err)
			}
			// Past the cutoff: the oldest unused makes room, one at a time.
			if err := reg(ws, "new1", 4, future); err != nil {
				t.Fatalf("after the cutoff: %v", err)
			}
			if has("old1") || !has("old2") || !has("new1") {
				t.Errorf("old1 should be removed alone: old1=%v old2=%v new1=%v", has("old1"), has("old2"), has("new1"))
			}
			if err := reg(ws, "new2", 4, future); err != nil {
				t.Fatal(err)
			}
			// Only the connected and the waiting clients, and the new ones, are left: nothing else can go.
			if err := reg(ws, "new3", 3, future); err != nil {
				t.Fatalf("lower limit: %v", err)
			}
			if !has("used") || !has("waiting") {
				t.Fatalf("a client with a token or a code waiting was removed")
			}
			if err := reg(ws, "new4", 2, future); !errors.Is(err, ErrFull) {
				t.Errorf("only protected clients can be removed: %v, want ErrFull", err)
			}
			if !has("used") || !has("waiting") {
				t.Errorf("a refused registration removed a protected client")
			}
			// An expired code protects nothing.
			if err := s.PutOAuthCode(ctx, OAuthCode{Hash: "c-gone", WorkspaceID: w.ID, ClientID: "new3", Email: "a@x.test", RedirectURI: "r", CodeChallenge: "c", ExpiresAt: time.Now().Add(-time.Minute)}); err != nil {
				t.Fatal(err)
			}
			if err := reg(ws, "new5", 4, future); err != nil {
				t.Fatal(err)
			}
			if err := reg(ws, "new5", 99, future); !errors.Is(err, ErrConflict) {
				t.Errorf("a client id taken: %v, want ErrConflict", err)
			}
		})
	}
}

func TestUsageStore(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			// Usage buckets: write + query (dedup on conflict). The metering
			// loop writes with the workspace slug (off the namespace label);
			// the store resolves it to the id.
			now := time.Now().UTC().Truncate(5 * time.Minute)
			qty := 300.0
			buckets := []UsageBucket{
				{WorkspaceID: DefaultWorkspace, Project: "shop", Component: "web", Metric: MetricCPUUsed, PeriodStart: now, PeriodEnd: now.Add(5 * time.Minute), Quantity: &qty, Unit: UnitCoreSeconds, Quality: QualityComplete, Revision: 1, Source: "prom_v1"},
				{WorkspaceID: "no-such-workspace", Project: "ghost", Component: "web", Metric: MetricCPUUsed, PeriodStart: now, PeriodEnd: now.Add(5 * time.Minute), Quantity: &qty, Unit: UnitCoreSeconds, Quality: QualityComplete, Revision: 1, Source: "prom_v1"},
			}
			ws, _ := s.Workspace(ctx, DefaultWorkspace)
			if err := s.WriteBuckets(ctx, buckets); err != nil {
				t.Fatal(err)
			}
			// Writing by id is accepted too, and is idempotent.
			buckets[0].WorkspaceID = ws.ID
			if err := s.WriteBuckets(ctx, buckets[:1]); err != nil {
				t.Fatal(err)
			}
			got, err := s.QueryBuckets(ctx, DefaultWorkspace, "", now.Add(-time.Minute), now.Add(10*time.Minute))
			if err != nil || len(got) != 1 || *got[0].Quantity != 300.0 || got[0].WorkspaceID != ws.ID {
				t.Errorf("query buckets: %+v %v", got, err)
			}

			// Rollup: an old hour with 12 complete buckets and one with 3
			// buckets (one missing) folds into usage_hourly; recent rows stay.
			old := now.Add(-72 * time.Hour).Truncate(time.Hour)
			var olds []UsageBucket
			for i := 0; i < 12; i++ {
				q := 60.0
				olds = append(olds, UsageBucket{WorkspaceID: DefaultWorkspace, Project: "shop", Component: "web", Metric: MetricCPUUsed,
					PeriodStart: old.Add(time.Duration(i) * 5 * time.Minute), PeriodEnd: old.Add(time.Duration(i+1) * 5 * time.Minute),
					Quantity: &q, Unit: UnitCoreSeconds, Quality: QualityComplete, Revision: 1, Source: "prom_v1"})
			}
			gap := old.Add(time.Hour)
			for i := 0; i < 3; i++ {
				var q *float64
				if i != 1 {
					v := 10.0
					q = &v
				}
				qual := QualityComplete
				if q == nil {
					qual = QualityMissing
				}
				olds = append(olds, UsageBucket{WorkspaceID: DefaultWorkspace, Project: "shop", Component: "web", Metric: MetricMemoryUsed,
					PeriodStart: gap.Add(time.Duration(i) * 5 * time.Minute), PeriodEnd: gap.Add(time.Duration(i+1) * 5 * time.Minute),
					Quantity: q, Unit: UnitGiBSeconds, Quality: qual, Revision: 1, Source: "prom_v1"})
			}
			// Two disks of one component in the same hour are two rows,
			// kept apart by the disk (shpyrd-cloud#70).
			for _, disk := range []string{"pv-1", "pv-2"} {
				q := 300.0
				olds = append(olds, UsageBucket{WorkspaceID: DefaultWorkspace, Project: "shop", Component: "postgres/db", Resource: disk, Metric: MetricStorage,
					PeriodStart: old, PeriodEnd: old.Add(5 * time.Minute), Quantity: &q, Unit: UnitGiBSeconds, Quality: QualityComplete, Revision: 1, Source: "prom_v1"})
			}
			if err := s.WriteBuckets(ctx, olds); err != nil {
				t.Fatal(err)
			}
			n, err := s.RollupHourly(ctx, now.Add(-48*time.Hour))
			if err != nil || n != 4 {
				t.Fatalf("rollup: hours=%d err=%v", n, err)
			}
			if n, err := s.RollupHourly(ctx, now.Add(-48*time.Hour)); err != nil || n != 0 {
				t.Errorf("rollup is not idempotent: hours=%d err=%v", n, err)
			}
			hourly, err := s.QueryBuckets(ctx, DefaultWorkspace, "shop", old.Add(-time.Minute), gap.Add(2*time.Hour))
			if err != nil || len(hourly) != 4 {
				t.Fatalf("hourly rows: %+v %v", hourly, err)
			}
			disks := map[string]float64{}
			for _, h := range hourly {
				switch h.Metric {
				case MetricStorage:
					if h.Quantity != nil {
						disks[h.Resource] = *h.Quantity
					}
				case MetricCPUUsed:
					if h.Quantity == nil || *h.Quantity != 720 || h.Quality != QualityComplete || !h.PeriodEnd.Equal(old.Add(time.Hour)) {
						t.Errorf("cpu hour: %+v", h)
					}
				case MetricMemoryUsed:
					if h.Quantity != nil || h.Quality != QualityMissing {
						t.Errorf("memory hour with a gap: %+v", h)
					}
				}
			}
			if disks["pv-1"] != 300 || disks["pv-2"] != 300 {
				t.Errorf("storage hours per disk: %v", disks)
			}
			// The recent bucket is untouched.
			if recent, _ := s.QueryBuckets(ctx, DefaultWorkspace, "", now.Add(-time.Minute), now.Add(10*time.Minute)); len(recent) != 1 {
				t.Errorf("recent buckets after rollup: %+v", recent)
			}
			// Sleep events.
			dur := 42
			ev := SleepEvent{WorkspaceID: ws.ID, Project: "shop", Component: "web", Event: "wake", At: now, DurationSeconds: &dur}
			if err := s.WriteSleepEvent(ctx, ev); err != nil {
				t.Fatal(err)
			}
			evs, _ := s.QuerySleepEvents(ctx, DefaultWorkspace, "shop", now.Add(-time.Minute), now.Add(time.Minute))
			if len(evs) != 1 || *evs[0].DurationSeconds != 42 {
				t.Errorf("sleep events: %+v", evs)
			}
		})
	}
}

func TestSessionsAndCodes(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			now := time.Now().UTC().Truncate(time.Millisecond)
			sess := Session{ID: "sid-1", Identity: json.RawMessage(`{"email":"maria@acme.test"}`), CSRF: "c1", CreatedAt: now, LastSeenAt: now}
			if err := s.PutSession(ctx, DefaultWorkspace, sess); err != nil {
				t.Fatal(err)
			}
			got, err := s.GetSession(ctx, "sid-1")
			if err != nil || got.CSRF != "c1" || got.WorkspaceID == "" || got.Realm != RealmWorkspace || !strings.Contains(string(got.Identity), "maria") {
				t.Fatalf("get: %v %+v", err, got)
			}
			// A console session has no workspace (RFC-0080).
			if err := s.PutSession(ctx, "", Session{ID: "sid-console", Identity: json.RawMessage(`{"email":"op@shpyrd.test"}`), CSRF: "c2", CreatedAt: now, LastSeenAt: now}); err != nil {
				t.Fatal(err)
			}
			if got, err := s.GetSession(ctx, "sid-console"); err != nil || got.Realm != RealmConsole || got.WorkspaceID != "" {
				t.Fatalf("console session: %v %+v", err, got)
			}
			if err := s.TouchSession(ctx, "sid-1", now.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			got, _ = s.GetSession(ctx, "sid-1")
			if !got.LastSeenAt.After(now) {
				t.Errorf("touch did not move last_seen: %v", got.LastSeenAt)
			}
			if err := s.TouchSession(ctx, "nope", now); !errors.Is(err, ErrNotFound) {
				t.Errorf("touch unknown: %v", err)
			}
			if n, _ := s.CountSessions(ctx, DefaultWorkspace); n != 1 {
				t.Errorf("count = %d", n)
			}
			// Purge by idle time and by age.
			_ = s.PutSession(ctx, DefaultWorkspace, Session{ID: "old", Identity: json.RawMessage(`{}`), CSRF: "c", CreatedAt: now.Add(-48 * time.Hour), LastSeenAt: now.Add(-2 * time.Hour)})
			n, err := s.PurgeSessions(ctx, now.Add(-24*time.Hour), now.Add(-12*time.Hour))
			if err != nil || n != 1 {
				t.Errorf("purge = %d %v", n, err)
			}
			if err := s.DeleteSession(ctx, "sid-1"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.GetSession(ctx, "sid-1"); !errors.Is(err, ErrNotFound) {
				t.Errorf("deleted session: %v", err)
			}

			// Codes: once, and not after expiry.
			if err := s.PutCode(ctx, Code{Code: "k1", Host: "app.acme.test", Claims: json.RawMessage(`{"sid":"sid-1"}`), ExpiresAt: now.Add(time.Minute)}); err != nil {
				t.Fatal(err)
			}
			c, err := s.TakeCode(ctx, "k1")
			if err != nil || c.Host != "app.acme.test" || !strings.Contains(string(c.Claims), "sid-1") {
				t.Fatalf("take: %v %+v", err, c)
			}
			if _, err := s.TakeCode(ctx, "k1"); !errors.Is(err, ErrNotFound) {
				t.Errorf("second take: %v", err)
			}
			_ = s.PutCode(ctx, Code{Code: "k2", Host: "h", Claims: json.RawMessage(`{}`), ExpiresAt: now.Add(-time.Second)})
			if _, err := s.TakeCode(ctx, "k2"); !errors.Is(err, ErrNotFound) {
				t.Errorf("expired take: %v", err)
			}
		})
	}
}

// A peeked code stays: a gate's pass is read on every request until it is
// taken or expires (RFC-0083).
func TestAPeekedCodeStaysUntilItIsTaken(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			now := time.Now().UTC().Truncate(time.Millisecond)
			if err := s.PutCode(ctx, Code{Code: "p1", Host: "gate.acme.test", Claims: json.RawMessage(`{"sid":"sid-1"}`), ExpiresAt: now.Add(time.Hour)}); err != nil {
				t.Fatal(err)
			}
			first, err := s.PeekCode(ctx, "p1")
			if err != nil || first.Host != "gate.acme.test" || !strings.Contains(string(first.Claims), "sid-1") {
				t.Fatalf("first peek: %v %+v", err, first)
			}
			second, err := s.PeekCode(ctx, "p1")
			if err != nil || string(second.Claims) != string(first.Claims) {
				t.Fatalf("second peek: %v %+v", err, second)
			}
			if _, err := s.TakeCode(ctx, "p1"); err != nil {
				t.Fatalf("take after peeks: %v", err)
			}
			if _, err := s.PeekCode(ctx, "p1"); !errors.Is(err, ErrNotFound) {
				t.Errorf("peek after take: %v", err)
			}
			_ = s.PutCode(ctx, Code{Code: "p2", Host: "h", Claims: json.RawMessage(`{}`), ExpiresAt: now.Add(-time.Second)})
			if _, err := s.PeekCode(ctx, "p2"); !errors.Is(err, ErrNotFound) {
				t.Errorf("expired peek: %v", err)
			}
			if _, err := s.PeekCode(ctx, "nope"); !errors.Is(err, ErrNotFound) {
				t.Errorf("unknown peek: %v", err)
			}
		})
	}
}

func TestTokens(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			tok, err := s.CreateToken(ctx, DefaultWorkspace, APIToken{
				Name: "ci", OwnerEmail: "joao@acme.test", PrincipalID: "principal-joao", ProjectRoles: map[string]string{"shop": "developer"},
			}, "hash-1")
			if err != nil || tok.ID == "" || tok.WorkspaceID == "" || tok.CreatedAt.IsZero() {
				t.Fatalf("create: %+v %v", tok, err)
			}
			if _, err := s.CreateToken(ctx, DefaultWorkspace, APIToken{Name: "ci", OwnerEmail: "Joao@acme.test", PrincipalID: "principal-joao"}, "hash-2"); !errors.Is(err, ErrConflict) {
				t.Errorf("duplicate name for the same owner: %v", err)
			}
			// Names are per person: someone else may also call theirs "ci".
			if _, err := s.CreateToken(ctx, DefaultWorkspace, APIToken{Name: "ci", OwnerEmail: "ana@acme.test", PrincipalID: "principal-ana"}, "hash-3"); err != nil {
				t.Errorf("same name, other owner: %v", err)
			}
			// Lookup by hash works, records first use, and misses on unknown hashes.
			got, err := s.LookupToken(ctx, "hash-1")
			if err != nil || got == nil || got.ID != tok.ID || got.ProjectRoles["shop"] != "developer" {
				t.Fatalf("lookup: %+v %v", got, err)
			}
			if got.LastUsedAt == nil {
				t.Errorf("first use did not record last_used_at")
			}
			// The write must be visible to a pure read, not only on the returned struct.
			if listed, _ := s.ListTokens(ctx, DefaultWorkspace, "principal-joao"); len(listed) != 1 || listed[0].LastUsedAt == nil {
				t.Errorf("last_used_at not persisted: %+v", listed)
			}
			if miss, err := s.LookupToken(ctx, "nope"); err != nil || miss != nil {
				t.Errorf("unknown hash: %+v %v", miss, err)
			}
			// Expired tokens are invisible to lookup but still listed.
			past := time.Now().Add(-time.Hour)
			if _, err := s.CreateToken(ctx, DefaultWorkspace, APIToken{Name: "old", OwnerEmail: "joao@acme.test", PrincipalID: "principal-joao", ExpiresAt: &past}, "hash-old"); err != nil {
				t.Fatal(err)
			}
			if exp, _ := s.LookupToken(ctx, "hash-old"); exp != nil {
				t.Errorf("expired token accepted: %+v", exp)
			}
			mine, err := s.ListTokens(ctx, DefaultWorkspace, "principal-joao")
			if err != nil || len(mine) != 2 {
				t.Fatalf("list mine: %d %v", len(mine), err)
			}
			if all, err := s.ListTokens(ctx, DefaultWorkspace, ""); err != nil || len(all) != 3 {
				t.Errorf("list all: %d %v", len(all), err)
			}
			if none, err := s.ListTokens(ctx, DefaultWorkspace, "other@acme.test"); err != nil || len(none) != 0 {
				t.Errorf("list other: %d %v", len(none), err)
			}
			if err := s.DeleteToken(ctx, DefaultWorkspace, tok.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteToken(ctx, DefaultWorkspace, tok.ID); !errors.Is(err, ErrNotFound) {
				t.Errorf("delete twice: %v", err)
			}
			if gone, _ := s.LookupToken(ctx, "hash-1"); gone != nil {
				t.Errorf("revoked token accepted: %+v", gone)
			}
		})
	}
}

func TestGetIdentity(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			if _, err := s.TouchIdentity(ctx, DefaultWorkspace, Identity{Email: "Maria@acme.test", Name: "Maria", Provider: "google", Groups: []string{"eng"}}); err != nil {
				t.Fatal(err)
			}
			got, err := s.GetIdentity(ctx, DefaultWorkspace, "maria@acme.test")
			if err != nil || got.Provider != "google" || len(got.Groups) != 1 || got.Groups[0] != "eng" {
				t.Fatalf("get: %+v %v", got, err)
			}
			if _, err := s.GetIdentity(ctx, DefaultWorkspace, "nobody@acme.test"); !errors.Is(err, ErrNotFound) {
				t.Errorf("unknown: %v", err)
			}
		})
	}
}

func TestWorkspaces(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			// The default workspace is the operator's, with an address of its
			// own (RFC-0080); Migrate gave it the one the installer derived.
			def, _ := s.Workspace(ctx, DefaultWorkspace)
			if def == nil || !def.OwnedByOperator() || def.Status != WorkspaceActive {
				t.Fatalf("default workspace: %+v", def)
			}
			if DefaultWorkspaceSlug(ctx, s) != DefaultWorkspace {
				t.Errorf("default slug setting = %q", DefaultWorkspaceSlug(ctx, s))
			}
			acme, err := s.CreateWorkspace(ctx, Workspace{Slug: "acme", Name: "Acme", Address: "Acme.shpyrd.app"})
			if err != nil || acme.ID == "" || acme.Address != "acme.shpyrd.app" || acme.Status != WorkspaceActive || acme.OwnedByOperator() {
				t.Fatalf("create: %+v %v", acme, err)
			}
			// Slug and address are unique.
			if _, err := s.CreateWorkspace(ctx, Workspace{Slug: "acme", Name: "Other", Address: "other.shpyrd.app"}); !errors.Is(err, ErrConflict) {
				t.Errorf("duplicate slug: %v", err)
			}
			if _, err := s.CreateWorkspace(ctx, Workspace{Slug: "other", Name: "Other", Address: "acme.shpyrd.app"}); !errors.Is(err, ErrConflict) {
				t.Errorf("duplicate address: %v", err)
			}
			// Several workspaces may have no address.
			if _, err := s.CreateWorkspace(ctx, Workspace{Slug: "beta", Name: "Beta"}); err != nil {
				t.Errorf("second address-less workspace: %v", err)
			}
			// A new workspace has its built-in team.
			teams, _ := s.ListTeams(ctx, "acme")
			if len(teams) != 1 || !teams[0].Everyone {
				t.Errorf("acme teams: %+v", teams)
			}
			// By address, case-insensitive; never the empty address.
			if got, err := s.WorkspaceByAddress(ctx, "ACME.shpyrd.app"); err != nil || got.Slug != "acme" {
				t.Errorf("by address: %+v %v", got, err)
			}
			if _, err := s.WorkspaceByAddress(ctx, ""); !errors.Is(err, ErrNotFound) {
				t.Errorf("empty address: %v", err)
			}
			if _, err := s.WorkspaceByAddress(ctx, "nobody.shpyrd.app"); !errors.Is(err, ErrNotFound) {
				t.Errorf("unknown address: %v", err)
			}
			all, err := s.ListWorkspaces(ctx)
			if err != nil || len(all) != 3 || all[0].Slug != DefaultWorkspace {
				t.Errorf("list: %d %v %+v", len(all), err, all)
			}
			if w, err := s.SetWorkspaceStatus(ctx, "acme", WorkspaceSuspended); err != nil || w.Status != WorkspaceSuspended {
				t.Errorf("suspend: %+v %v", w, err)
			}
			if _, err := s.SetWorkspaceStatus(ctx, "nope", WorkspaceSuspended); !errors.Is(err, ErrNotFound) {
				t.Errorf("suspend unknown: %v", err)
			}
			// Readiness: the controller's last look; ReadyAt is set once,
			// the first time the door answers, and kept afterwards.
			if w, _ := s.Workspace(ctx, "acme"); w.Readiness != nil || w.ReadyAt != nil {
				t.Errorf("fresh workspace has readiness: %+v", w)
			}
			notYet := WorkspaceReadiness{Ready: false, CheckedAt: time.Now(), Checks: []ReadinessCheck{{Name: "certificate", OK: false, Detail: "issuing"}}}
			if w, err := s.SetWorkspaceReadiness(ctx, "acme", notYet); err != nil || w.Readiness == nil || w.Readiness.Ready || w.ReadyAt != nil || len(w.Readiness.Checks) != 1 {
				t.Errorf("readiness not yet: %+v %v", w, err)
			}
			ready := WorkspaceReadiness{Ready: true, CheckedAt: time.Now(), Checks: []ReadinessCheck{{Name: "certificate", OK: true}}}
			w, err := s.SetWorkspaceReadiness(ctx, "acme", ready)
			if err != nil || !w.Readiness.Ready || w.ReadyAt == nil {
				t.Fatalf("readiness ready: %+v %v", w, err)
			}
			first := *w.ReadyAt
			if w, _ = s.SetWorkspaceReadiness(ctx, "acme", notYet); w.Readiness.Ready || w.ReadyAt == nil || !w.ReadyAt.Equal(first) {
				t.Errorf("ready_at must be kept once set: %+v", w)
			}
			if _, err := s.SetWorkspaceReadiness(ctx, "nope", ready); !errors.Is(err, ErrNotFound) {
				t.Errorf("readiness of unknown: %v", err)
			}
			// A first owner's invitation may wait for readiness.
			if w, err := s.SetWorkspaceOwnerInvitePending(ctx, "acme", " Ana@Acme.test "); err != nil || w.OwnerInvitePending != "ana@acme.test" {
				t.Errorf("pending invite: %+v %v", w, err)
			}
			if w, err := s.SetWorkspaceOwnerInvitePending(ctx, "acme", ""); err != nil || w.OwnerInvitePending != "" {
				t.Errorf("pending invite cleared: %+v %v", w, err)
			}
			// Objects of one workspace are invisible from another.
			if _, err := s.TouchIdentity(ctx, "acme", Identity{Email: "ana@acme.test"}); err != nil {
				t.Fatal(err)
			}
			if people, _ := s.ListIdentities(ctx, DefaultWorkspace); len(people) != 0 {
				t.Errorf("acme's person leaked into default: %+v", people)
			}
		})
	}
}

// A database migrated by the runner shpyrd had before v0.9.11 (a
// schema_migrations table of file names) is bridged: golang-migrate takes
// over at the version those files reached, the uuid migration runs, the
// rows survive with their ids, and a second Migrate is a no-op.
func TestMigrateBridgesLegacyRunner(t *testing.T) {
	url := os.Getenv("SHPYRD_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("SHPYRD_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	p, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	dropAll(t, p)
	// The world before: the six files applied by hand, recorded by name.
	if _, err := p.pool.Exec(ctx, `CREATE TABLE schema_migrations (name TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"000001_init", "000002_sessions", "000003_everyone_status", "000004_domains_settings", "000005_tokens", "000006_workspace_address"} {
		sql, err := migrationFiles.ReadFile("migrations/" + f + ".up.sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		legacyName := "0" + strings.TrimPrefix(strings.Split(f, "_")[0], "000") + "_" + strings.SplitN(f, "_", 2)[1] + ".sql"
		if _, err := p.pool.Exec(ctx, `INSERT INTO schema_migrations (name) VALUES ($1)`, legacyName); err != nil {
			t.Fatal(err)
		}
	}
	wsID, teamID := newID(), newID()
	if _, err := p.pool.Exec(ctx, `INSERT INTO workspaces (id, slug, name) VALUES ($1, 'acme', 'Acme')`, wsID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.pool.Exec(ctx, `INSERT INTO teams (id, workspace_id, name, members) VALUES ($1, $2, 'ops', '["ana@acme.test"]')`, teamID, wsID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.pool.Exec(ctx, `INSERT INTO grants (id, workspace_id, project, role, team_id) VALUES ($1, $2, 'shop', 'user', $3)`, newID(), wsID, teamID); err != nil {
		t.Fatal(err)
	}

	if err := p.Migrate(ctx, DefaultWorkspaceSpec{Name: "platform"}); err != nil {
		t.Fatalf("bridge + migrate: %v", err)
	}
	version, dirty, err := p.SchemaVersion()
	if err != nil || dirty || version < 7 {
		t.Fatalf("schema version = %d dirty=%v err=%v, want >= 7", version, dirty, err)
	}
	var typ string
	if err := p.pool.QueryRow(ctx, `SELECT data_type FROM information_schema.columns WHERE table_name = 'workspaces' AND column_name = 'id'`).Scan(&typ); err != nil || typ != "uuid" {
		t.Errorf("workspaces.id type = %q %v, want uuid", typ, err)
	}
	if err := p.pool.QueryRow(ctx, `SELECT data_type FROM information_schema.columns WHERE table_name = 'grants' AND column_name = 'team_id'`).Scan(&typ); err != nil || typ != "uuid" {
		t.Errorf("grants.team_id type = %q %v, want uuid", typ, err)
	}
	ws, err := p.Workspace(ctx, "acme")
	if err != nil || ws.ID != wsID {
		t.Fatalf("acme after the bridge: %+v %v (want id %s)", ws, err, wsID)
	}
	grants, err := p.ListGrants(ctx, "acme")
	if err != nil || len(grants) != 1 || grants[0].Team != "ops" {
		t.Errorf("grants after the bridge: %+v %v", grants, err)
	}
	// The default workspace was seeded; a second run changes nothing.
	if _, err := p.Workspace(ctx, DefaultWorkspace); err != nil {
		t.Errorf("default workspace: %v", err)
	}
	if err := p.Migrate(ctx, DefaultWorkspaceSpec{Name: "platform"}); err != nil {
		t.Errorf("second migrate: %v", err)
	}
	if _, err := p.TouchIdentity(ctx, "acme", Identity{Email: "joao@acme.test", Issuer: "https://idp.test", Subject: "joao"}); err != nil {
		t.Fatal(err)
	}
	// The store keeps working on uuid columns: ids in, ids out.
	if _, _, err := p.PutTeam(ctx, "acme", Team{Name: "finance", Members: []string{"joao@acme.test"}}); err != nil {
		t.Errorf("put team on uuid columns: %v", err)
	}
	if _, err := p.AddGrant(ctx, "acme", Grant{Project: "shop", Role: "user", Team: "finance"}); err != nil {
		t.Errorf("grant with a uuid team id: %v", err)
	}
	if _, err := p.AddGrant(ctx, "acme", Grant{Project: "shop", Role: "user", Team: "finance"}); !errors.Is(err, ErrConflict) {
		t.Errorf("the grants uniqueness index must still hold: %v", err)
	}
}

// RFC-0076: projects live in the store keyed by ID; the ledger is re-keyed
// from legacy slugs once, rows already under the ID winning.
func TestProjectsStore(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			ws, err := s.Workspace(ctx, DefaultWorkspace)
			if err != nil {
				t.Fatal(err)
			}
			const id = "0b1e6c7a-9d6e-4c2f-8a1b-2f3e4d5c6b7a"
			pr, err := s.UpsertProject(ctx, Project{ID: id, WorkspaceID: DefaultWorkspace, Slug: "shop", Name: "Shop", Namespace: "app-shop"})
			if err != nil || pr.WorkspaceID != ws.ID || pr.Short() != ids.Short(id) || pr.CreatedAt.IsZero() {
				t.Fatalf("upsert: %+v %v", pr, err)
			}
			// Same ID again: rename in place, namespace kept when omitted.
			pr, err = s.UpsertProject(ctx, Project{ID: id, WorkspaceID: ws.ID, Slug: "store", Name: "The Store"})
			if err != nil || pr.Slug != "store" || pr.Name != "The Store" || pr.Namespace != "app-shop" {
				t.Fatalf("rename: %+v %v", pr, err)
			}
			// Another live project cannot take the slug.
			const other = "7f0d9e2c-1111-4222-8333-444455556666"
			if _, err := s.UpsertProject(ctx, Project{ID: other, WorkspaceID: DefaultWorkspace, Slug: "store"}); !errors.Is(err, ErrConflict) {
				t.Fatalf("slug conflict: %v", err)
			}
			if _, err := s.UpsertProject(ctx, Project{ID: other, WorkspaceID: DefaultWorkspace, Slug: "blog", Namespace: "p-" + ids.Short(other)}); err != nil {
				t.Fatal(err)
			}
			got, err := s.ProjectBySlug(ctx, DefaultWorkspace, "store")
			if err != nil || got.ID != id {
				t.Fatalf("by slug: %+v %v", got, err)
			}
			list, err := s.ListProjects(ctx, DefaultWorkspace, false)
			if err != nil || len(list) != 2 || list[0].ID != id {
				t.Fatalf("list: %+v %v", list, err)
			}
			if err := s.DeleteProject(ctx, other); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteProject(ctx, other); !errors.Is(err, ErrNotFound) {
				t.Fatalf("second delete: %v", err)
			}
			if list, _ = s.ListProjects(ctx, DefaultWorkspace, false); len(list) != 1 {
				t.Fatalf("live after delete: %+v", list)
			}
			if list, _ = s.ListProjects(ctx, DefaultWorkspace, true); len(list) != 2 || list[1].DeletedAt == nil {
				t.Fatalf("with deleted: %+v", list)
			}
			// The slug of a deleted project is free again.
			if _, err := s.UpsertProject(ctx, Project{ID: "9a9a9a9a-0000-4000-8000-000000000009", WorkspaceID: DefaultWorkspace, Slug: "blog"}); err != nil {
				t.Fatalf("slug reuse after delete: %v", err)
			}

			// Ledger rekey: three legacy rows, one of them colliding with a
			// row already keyed by the ID.
			t0 := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
			row := func(project string, start time.Time, qty float64) UsageBucket {
				return UsageBucket{WorkspaceID: DefaultWorkspace, Project: project, Component: "web", Metric: MetricCPUUsed,
					PeriodStart: start, PeriodEnd: start.Add(5 * time.Minute), Quantity: &qty, Unit: UnitCoreSeconds, Quality: QualityComplete, Revision: 1}
			}
			short := ids.Short(id)
			if err := s.WriteBuckets(ctx, []UsageBucket{row("shop", t0, 1), row("shop", t0.Add(5*time.Minute), 2), row("shop", t0.Add(10*time.Minute), 3), row(short, t0.Add(10*time.Minute), 30)}); err != nil {
				t.Fatal(err)
			}
			if err := s.WriteSleepEvent(ctx, SleepEvent{WorkspaceID: DefaultWorkspace, Project: "shop", Component: "web", Event: "sleep", At: t0}); err != nil {
				t.Fatal(err)
			}
			moved, err := s.RekeyProject(ctx, DefaultWorkspace, "shop", id)
			if err != nil || moved != 4 {
				t.Fatalf("rekey moved %d, err %v", moved, err)
			}
			buckets, err := s.QueryBuckets(ctx, DefaultWorkspace, short, t0, t0.Add(time.Hour))
			if err != nil || len(buckets) != 3 {
				t.Fatalf("buckets under the id: %d %v", len(buckets), err)
			}
			for _, b := range buckets {
				if b.PeriodStart.Equal(t0.Add(10*time.Minute)) && (b.Quantity == nil || *b.Quantity != 30) {
					t.Errorf("the row already keyed by the id must win, got quantity %v", b.Quantity)
				}
			}
			if left, _ := s.QueryBuckets(ctx, DefaultWorkspace, "shop", t0, t0.Add(time.Hour)); len(left) != 0 {
				t.Errorf("legacy rows left: %d", len(left))
			}
			ev, _ := s.QuerySleepEvents(ctx, DefaultWorkspace, short, t0.Add(-time.Minute), t0.Add(time.Hour))
			if len(ev) != 1 {
				t.Errorf("sleep events after rekey: %+v", ev)
			}
			// Rekeying again moves nothing.
			if moved, err := s.RekeyProject(ctx, DefaultWorkspace, "shop", id); err != nil || moved != 0 {
				t.Errorf("second rekey: %d %v", moved, err)
			}
		})
	}
}

// The image a project sent for its card: by the project's ID, replaced in
// place, removed by an empty one.
func TestProjectIcons(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			const id = "0b1e6c7a-9d6e-4c2f-8a1b-2f3e4d5c6b7a"
			if _, _, err := s.ProjectIcon(ctx, id); !errors.Is(err, ErrNotFound) {
				t.Fatalf("none yet: %v", err)
			}
			if err := s.SetProjectIcon(ctx, id, []byte("<svg/>"), "image/svg+xml"); err != nil {
				t.Fatal(err)
			}
			if err := s.SetProjectIcon(ctx, id, []byte("PNG"), "image/png"); err != nil {
				t.Fatal(err)
			}
			data, typ, err := s.ProjectIcon(ctx, id)
			if err != nil || string(data) != "PNG" || typ != "image/png" {
				t.Fatalf("replaced: %q %q %v", data, typ, err)
			}
			if err := s.SetProjectIcon(ctx, id, nil, ""); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.ProjectIcon(ctx, id); !errors.Is(err, ErrNotFound) {
				t.Fatalf("removed: %v", err)
			}
		})
	}
}

// The console's own users: an email list, case-insensitive, added once.
func TestConsoleUsers(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			if list, err := s.ListConsoleUsers(ctx); err != nil || len(list) != 0 {
				t.Fatalf("fresh: %v %v", list, err)
			}
			ana, err := s.TouchIdentity(ctx, DefaultWorkspace, Identity{Realm: RealmConsole, Email: "ana@example.test", Issuer: "https://idp.test", Subject: "ana"})
			if err != nil {
				t.Fatal(err)
			}
			bob, err := s.TouchIdentity(ctx, DefaultWorkspace, Identity{Realm: RealmConsole, Email: "bob@example.test", Issuer: "https://idp.test", Subject: "bob"})
			if err != nil {
				t.Fatal(err)
			}
			u, err := s.AddConsoleUser(ctx, ana.ID, "ops@example.test")
			if err != nil || u.Email != "ana@example.test" || u.AddedBy != "ops@example.test" || u.AddedAt.IsZero() {
				t.Fatalf("add: %+v %v", u, err)
			}
			if again, err := s.AddConsoleUser(ctx, ana.ID, "someone else"); err != nil || again.AddedBy != "ops@example.test" {
				t.Fatalf("add again keeps the first: %+v %v", again, err)
			}
			if _, err := s.AddConsoleUser(ctx, bob.ID, ""); err != nil {
				t.Fatal(err)
			}
			if ok, err := s.IsConsoleUser(ctx, "ANA@example.test"); err != nil || !ok {
				t.Fatalf("is ana: %v %v", ok, err)
			}
			list, err := s.ListConsoleUsers(ctx)
			if err != nil || len(list) != 2 || list[0].Email != "ana@example.test" || list[1].Email != "bob@example.test" {
				t.Fatalf("list: %+v %v", list, err)
			}
			if err := s.RemoveConsoleUser(ctx, "Ana@example.test"); err != nil {
				t.Fatal(err)
			}
			if err := s.RemoveConsoleUser(ctx, "ana@example.test"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("remove twice: %v", err)
			}
			if ok, _ := s.IsConsoleUser(ctx, "ana@example.test"); ok {
				t.Fatal("still on the list")
			}
			if _, err := s.AddConsoleUser(ctx, " ", ""); err == nil {
				t.Fatal("an empty email was added")
			}
		})
	}
}

// Migration 000021 copies the owners and admins of the operator's default
// workspace, the console's admins until then, onto the console's list.
func TestConsoleUsersMigrationCopiesTheConsoleAdmins(t *testing.T) {
	url := os.Getenv("SHPYRD_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("SHPYRD_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	p, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	dropAll(t, p)
	if err := p.Migrate(ctx, DefaultWorkspaceSpec{Slug: DefaultWorkspace, Name: "test platform", Address: "example.test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.CreateWorkspace(ctx, Workspace{Slug: "internal", Name: "Internal", Address: "internal.example.test", Owner: WorkspaceOwnerOperator}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.CreateWorkspace(ctx, Workspace{Slug: "acme", Name: "Acme", Address: "acme.example.test"}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct{ ws, email, role string }{
		{"internal", "Owner@Example.test", WorkspaceRoleOwner},
		{"internal", "admin@example.test", WorkspaceRoleAdmin},
		{"internal", "member@example.test", WorkspaceRoleMember},
		{DefaultWorkspace, "default-owner@example.test", WorkspaceRoleOwner},
		{"acme", "customer@acme.test", WorkspaceRoleOwner},
	} {
		if _, err := p.TouchIdentity(ctx, m.ws, Identity{Email: m.email, Issuer: "https://idp.test", Subject: m.email}); err != nil {
			t.Fatal(err)
		}
		if _, err := p.PutMembership(ctx, m.ws, m.email, m.role); err != nil {
			t.Fatal(err)
		}
	}
	// The operator had made "internal" the default workspace.
	if err := p.SetSetting(ctx, SettingDefaultWorkspaceID, "internal"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.pool.Exec(ctx, `DELETE FROM console_users`); err != nil {
		t.Fatal(err)
	}
	// Replay this historical migration against its own table shape.
	if _, err := p.pool.Exec(ctx, "DROP TABLE console_users"); err != nil {
		t.Fatal(err)
	}
	sql, err := migrationFiles.ReadFile("migrations/000021_console_users.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.pool.Exec(ctx, string(sql)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.pool.Exec(ctx, "ALTER TABLE console_users ADD COLUMN principal_id text NOT NULL DEFAULT ''"); err != nil {
		t.Fatal(err)
	}
	list, err := p.ListConsoleUsers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, u := range list {
		got = append(got, u.Email+"/"+u.AddedBy)
	}
	if strings.Join(got, ",") != "admin@example.test/migration,owner@example.test/migration" {
		t.Fatalf("console users after the migration: %v", got)
	}
}

// Migration 000022: billing leaves. A workspace that followed a plan keeps
// the ceilings and sleep defaults of the plan's version in force as its
// own; one with its own keeps them; the budget state goes; the billing
// tables are dropped.
func TestBillingLeavesMigrationKeepsWhatPlansGave(t *testing.T) {
	url := os.Getenv("SHPYRD_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("SHPYRD_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	p, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	dropAll(t, p)
	if err := p.Migrate(ctx, DefaultWorkspaceSpec{Slug: DefaultWorkspace, Name: "test platform", Address: "example.test"}); err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"follows", "own", "none"} {
		if _, err := p.CreateWorkspace(ctx, Workspace{Slug: slug, Name: slug, Address: slug + ".example.test"}); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	// The billing tables as they were, with what the migration reads.
	exec(`CREATE TABLE plans (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), name TEXT NOT NULL, effective_from TIMESTAMPTZ NOT NULL, limits JSONB, sleep_after TEXT NOT NULL DEFAULT '', sleep_resuming TEXT NOT NULL DEFAULT '', postgres_sleep_after TEXT NOT NULL DEFAULT '')`)
	exec(`CREATE TABLE workspace_plans (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), workspace_id uuid NOT NULL, plan_id uuid NOT NULL, ends_at TIMESTAMPTZ)`)
	exec(`CREATE TABLE invoice_lines (id uuid PRIMARY KEY)`)
	exec(`CREATE TABLE cogs_buckets (workspace_id uuid)`)
	exec(`INSERT INTO plans (name, effective_from, limits, sleep_after, sleep_resuming, postgres_sleep_after) VALUES
		('free', now() - interval '30 days', '{"projects":4,"memory":"256Mi"}', '10m0s', 'page', '10m0s'),
		('free', now() - interval '1 day', '{"projects":2,"memory":"512Mi","cpu":"2"}', '15m0s', 'page', '5m0s'),
		('free', now() + interval '30 days', '{"projects":9}', '1h0m0s', 'wait', '')`)
	for _, slug := range []string{"follows", "own"} {
		exec(`INSERT INTO workspace_plans (workspace_id, plan_id) SELECT w.id, (SELECT id FROM plans ORDER BY effective_from LIMIT 1) FROM workspaces w WHERE w.slug = $1`, slug)
	}
	exec(`UPDATE workspaces SET settings = settings || '{"limits":{"projects":7},"budget":{"pausedMonth":"2026-09"}}' WHERE slug = 'own'`)

	sql, err := migrationFiles.ReadFile("migrations/000022_billing_leaves.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	exec(string(sql))

	follows, _ := p.Workspace(ctx, "follows")
	if l := follows.Settings.Limits; l == nil || l.Projects != 2 || l.Memory != "512Mi" || l.CPU != "2" {
		t.Errorf("follows: limits %+v, want the version in force", l)
	}
	if sl := follows.Settings.Sleep; sl == nil || *sl != (SleepDefaults{AppsAfter: "15m0s", AppsResuming: "page", DatabasesAfter: "5m0s"}) {
		t.Errorf("follows: sleep %+v", sl)
	}
	own, _ := p.Workspace(ctx, "own")
	if l := own.Settings.Limits; l == nil || l.Projects != 7 || l.Memory != "" {
		t.Errorf("own: limits %+v, want its own kept", l)
	}
	var budget bool
	if err := p.pool.QueryRow(ctx, `SELECT settings ? 'budget' FROM workspaces WHERE slug = 'own'`).Scan(&budget); err != nil || budget {
		t.Errorf("own: the budget state stays (%v)", err)
	}
	none, _ := p.Workspace(ctx, "none")
	if none.Settings.Limits != nil || none.Settings.Sleep != nil {
		t.Errorf("none: %+v %+v, want nothing", none.Settings.Limits, none.Settings.Sleep)
	}
	for _, table := range []string{"plans", "workspace_plans", "invoice_lines", "cogs_buckets"} {
		var exists bool
		if err := p.pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil || exists {
			t.Errorf("table %s still there (%v)", table, err)
		}
	}
}

// Cost lines are keyed by what they are about: a re-read with the same
// numbers changes nothing, new numbers move changed_at, and a drain reads
// what changed after its cursor, in order.
func TestCostLines(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			h := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
			f := func(v float64) *float64 { return &v }
			lines := []CostLine{
				{Kind: CostEstimated, Source: "opencost", Start: h, End: h.Add(time.Hour), Project: "p1", Process: "web", Metric: "cpu", Quantity: f(0.5), Unit: "core-hours", Cost: f(0.01), Currency: "USD", Resource: "ocid1.instance.a", ResourceType: "node"},
				{Kind: CostReal, Source: "oci", Start: h, End: h.Add(24 * time.Hour), Service: "Compute", SKU: "E5", Resource: "ocid1.instance.a", Cost: f(18.85), Currency: "BRL", Tags: map[string]string{"orcl-containerengine.NodePool": "ocid1.nodepool.x"}},
			}
			if n, err := s.UpsertCostLines(ctx, lines); err != nil || n != 2 {
				t.Fatalf("first write: %d %v", n, err)
			}
			got, err := s.QueryCostLines(ctx, CostQuery{From: h, To: h.Add(time.Hour)})
			if err != nil || len(got) != 2 {
				t.Fatalf("query: %d %v", len(got), err)
			}
			for _, l := range got {
				if l.ID != CostLineID(l) || l.ChangedAt.IsZero() {
					t.Errorf("line %+v", l)
				}
				if l.Kind == CostReal && (l.Tags["orcl-containerengine.NodePool"] != "ocid1.nodepool.x" || *l.Cost != 18.85) {
					t.Errorf("real line %+v", l)
				}
			}
			if only, _ := s.QueryCostLines(ctx, CostQuery{From: h, To: h.Add(time.Hour), Kind: CostReal}); len(only) != 1 {
				t.Errorf("by kind: %d", len(only))
			}
			all, _ := s.CostLinesChangedSince(ctx, time.Time{}, "", 10)
			if len(all) != 2 {
				t.Fatalf("changed since the start: %d", len(all))
			}
			cursorAt, cursorID := all[1].ChangedAt, all[1].ID
			// The same numbers again: nothing changed, nothing to send.
			if n, err := s.UpsertCostLines(ctx, lines); err != nil || n != 0 {
				t.Fatalf("same again: %d %v", n, err)
			}
			if after, _ := s.CostLinesChangedSince(ctx, cursorAt, cursorID, 10); len(after) != 0 {
				t.Fatalf("unchanged lines came back: %+v", after)
			}
			// The bill settles: the real line changes, and only it is new.
			lines[1].Cost = f(19.10)
			if n, err := s.UpsertCostLines(ctx, lines); err != nil || n != 1 {
				t.Fatalf("revised: %d %v", n, err)
			}
			after, _ := s.CostLinesChangedSince(ctx, cursorAt, cursorID, 10)
			if len(after) != 1 || after[0].Kind != CostReal || *after[0].Cost != 19.10 {
				t.Fatalf("after the revision: %+v", after)
			}
			if first, _ := s.CostLinesChangedSince(ctx, time.Time{}, "", 1); len(first) != 1 {
				t.Errorf("limit: %d", len(first))
			}
		})
	}
}

// A cost drain records how far it got: lines sent move its cursor; a
// failure counts and says why, and leaves the cursor where it was.
func TestCostDrains(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			d, err := s.CreateCostDrain(ctx, CostDrain{Name: "finance", URL: "https://finance.example.test/costs", Headers: []string{"Authorization"}})
			if err != nil || d.ID == "" {
				t.Fatalf("create: %+v %v", d, err)
			}
			if _, err := s.CreateCostDrain(ctx, CostDrain{Name: "finance", URL: "https://x.test"}); !errors.Is(err, ErrConflict) {
				t.Errorf("same name: %v", err)
			}
			at := time.Date(2026, 10, 4, 13, 0, 0, 0, time.UTC)
			if err := s.RecordCostDelivery(ctx, d.ID, CostDelivery{At: at, Sent: 2, CursorAt: &at, CursorID: "cl_b"}); err != nil {
				t.Fatal(err)
			}
			if err := s.RecordCostDelivery(ctx, d.ID, CostDelivery{At: at, Err: "503 from the receiver"}); err != nil {
				t.Fatal(err)
			}
			list, _ := s.ListCostDrains(ctx)
			if len(list) != 1 {
				t.Fatalf("list: %+v", list)
			}
			got := list[0]
			if got.Sent != 2 || got.Errors != 1 || got.Message != "503 from the receiver" || got.CursorAt == nil || !got.CursorAt.Equal(at) || got.CursorID != "cl_b" || len(got.Headers) != 1 || got.LastDeliveryAt == nil {
				t.Errorf("drain: %+v", got)
			}
			if err := s.DeleteCostDrain(ctx, "finance"); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteCostDrain(ctx, "finance"); !errors.Is(err, ErrNotFound) {
				t.Errorf("delete twice: %v", err)
			}
		})
	}
}

// The open-source platform sees one workspace, the default one: another
// added to the database by hand is not listed, found by slug, address or
// host, and no workspace can be created through it.
func TestOneWorkspaceShowsOnlyTheDefault(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			st := open(t)
			if _, err := st.CreateWorkspace(ctx, Workspace{Slug: "byhand", Name: "By hand", Address: "byhand.example.test"}); err != nil {
				t.Fatal(err)
			}
			one := OneWorkspace(st)
			all, err := one.ListWorkspaces(ctx)
			if err != nil || len(all) != 1 || all[0].Slug != DefaultWorkspace {
				t.Fatalf("list = %+v %v", all, err)
			}
			if _, err := one.Workspace(ctx, "byhand"); !errors.Is(err, ErrNotFound) {
				t.Errorf("by slug: %v", err)
			}
			if _, err := one.WorkspaceByAddress(ctx, "byhand.example.test"); !errors.Is(err, ErrNotFound) {
				t.Errorf("by address: %v", err)
			}
			if _, err := one.Workspace(ctx, DefaultWorkspace); err != nil {
				t.Errorf("the default one: %v", err)
			}
			if _, err := one.CreateWorkspace(ctx, Workspace{Slug: "another", Name: "Another"}); !errors.Is(err, ErrOneWorkspace) {
				t.Errorf("create: %v", err)
			}
		})
	}
}

// The admission lock serialises what is judged against a workspace's
// ceilings: the second holder enters only once the first has left.
func TestLockWorkspaceSerialises(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			st := open(t)
			ctx := context.Background()
			entered := make(chan struct{})
			release := make(chan struct{})
			done := make(chan error, 2)
			go func() {
				done <- st.LockWorkspace(ctx, "acme", func(context.Context) error {
					close(entered)
					<-release
					return nil
				})
			}()
			<-entered
			second := make(chan struct{})
			go func() {
				done <- st.LockWorkspace(ctx, "acme", func(context.Context) error {
					close(second)
					return nil
				})
			}()
			select {
			case <-second:
				t.Fatal("the second holder entered while the first held the lock")
			case <-time.After(200 * time.Millisecond):
			}
			close(release)
			<-second
			for i := 0; i < 2; i++ {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			// Another workspace's lock is another lock.
			other := make(chan struct{})
			go func() {
				_ = st.LockWorkspace(ctx, "other", func(context.Context) error { close(other); return nil })
			}()
			select {
			case <-other:
			case <-time.After(2 * time.Second):
				t.Fatal("another workspace waited on acme's lock")
			}
		})
	}
}

// A sign-in in flight is read by the shared callback, taken once by the
// callback that completes it, and gone when it expires, whichever replica
// of the server asks.
func TestPendingLogins(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			st := open(t)
			ctx := context.Background()
			payload := []byte(`{"host":"acme.shpyrd.cloud"}`)
			if err := st.PutPendingLogin(ctx, "live", payload, time.Now().Add(10*time.Minute)); err != nil {
				t.Fatal(err)
			}
			if err := st.PutPendingLogin(ctx, "stale", payload, time.Now().Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ { // a peek takes nothing
				if got, ok, err := st.PeekPendingLogin(ctx, "live"); err != nil || !ok || !strings.Contains(string(got), "acme.shpyrd.cloud") {
					t.Fatalf("peek %d = %s %v %v", i, got, ok, err)
				}
			}
			if got, ok, err := st.TakePendingLogin(ctx, "live"); err != nil || !ok || !strings.Contains(string(got), "acme.shpyrd.cloud") {
				t.Fatalf("take = %s %v %v", got, ok, err)
			}
			for _, hash := range []string{"live", "stale", "never"} {
				if _, ok, err := st.TakePendingLogin(ctx, hash); err != nil || ok {
					t.Errorf("take %s = %v %v, want gone", hash, ok, err)
				}
				if _, ok, err := st.PeekPendingLogin(ctx, hash); err != nil || ok {
					t.Errorf("peek %s = %v %v, want gone", hash, ok, err)
				}
			}
		})
	}
}

// A `shpyrd login` code: unique while it waits in its workspace, capped,
// answered once, polled at its pace, and taken by the poll that reads the
// answer, whichever replica of the server asks.
func TestCLIDevices(t *testing.T) {
	for name, open := range implementations(t) {
		t.Run(name, func(t *testing.T) {
			st := open(t)
			ctx := context.Background()
			now := time.Now().UTC().Truncate(time.Microsecond)
			put := func(hash, ws, user string) error {
				return st.PutCLIDevice(ctx, CLIDevice{DeviceHash: hash, WorkspaceID: ws, UserCode: user, Name: "laptop", Expires: now.Add(10 * time.Minute)}, 3, now)
			}
			if err := put("d1", "ws1", "AAAA-BBBB"); err != nil {
				t.Fatal(err)
			}
			if err := put("d2", "ws1", "AAAA-BBBB"); !errors.Is(err, ErrConflict) {
				t.Errorf("a user code waiting twice in a workspace: %v", err)
			}
			if err := put("d2", "ws2", "AAAA-BBBB"); err != nil {
				t.Errorf("the same user code in another workspace: %v", err)
			}
			if err := put("d3", "ws1", "CCCC-DDDD"); err != nil {
				t.Fatal(err)
			}
			if err := put("d4", "ws1", "FFFF-GGGG"); !errors.Is(err, ErrFull) {
				t.Errorf("past the cap: %v", err)
			}

			d, err := st.CLIDeviceByUserCode(ctx, "ws1", "AAAA-BBBB", now)
			if err != nil || d.DeviceHash != "d1" || d.Name != "laptop" {
				t.Fatalf("lookup = %+v %v", d, err)
			}
			if _, err := st.CLIDeviceByUserCode(ctx, "ws2", "CCCC-DDDD", now); !errors.Is(err, ErrNotFound) {
				t.Errorf("a code of ws1 found at ws2: %v", err)
			}
			// Waiting: polled at its pace.
			if d, slow, err := st.PollCLIDevice(ctx, "ws1", "d1", now, 4*time.Second); err != nil || slow || d.State != "" {
				t.Fatalf("first poll = %+v %v %v", d, slow, err)
			}
			if _, slow, err := st.PollCLIDevice(ctx, "ws1", "d1", now.Add(time.Second), 4*time.Second); err != nil || !slow {
				t.Errorf("fast poll = %v %v", slow, err)
			}
			if _, _, err := st.PollCLIDevice(ctx, "ws2", "d1", now.Add(time.Minute), 4*time.Second); !errors.Is(err, ErrNotFound) {
				t.Errorf("polled from another workspace: %v", err)
			}
			// Answered once.
			exp := now.Add(720 * time.Hour)
			if err := st.DecideCLIDevice(ctx, "ws1", "AAAA-BBBB", "approved", "shp_secret", "dev@example.test", &exp, now); err != nil {
				t.Fatal(err)
			}
			if err := st.DecideCLIDevice(ctx, "ws1", "AAAA-BBBB", "denied", "", "", nil, now); !errors.Is(err, ErrNotFound) {
				t.Errorf("answered twice: %v", err)
			}
			if _, err := st.CLIDeviceByUserCode(ctx, "ws1", "AAAA-BBBB", now); !errors.Is(err, ErrNotFound) {
				t.Errorf("an answered code still waits: %v", err)
			}
			// Taken by the poll that reads the answer.
			later := now.Add(time.Minute)
			d, slow, err := st.PollCLIDevice(ctx, "ws1", "d1", later, 4*time.Second)
			if err != nil || slow || d.State != "approved" || d.Token != "shp_secret" || d.Email != "dev@example.test" || d.TokenExp == nil || !d.TokenExp.Equal(exp) {
				t.Fatalf("answered poll = %+v %v %v", d, slow, err)
			}
			if _, _, err := st.PollCLIDevice(ctx, "ws1", "d1", later.Add(time.Minute), 4*time.Second); !errors.Is(err, ErrNotFound) {
				t.Errorf("the answer was handed out twice: %v", err)
			}
			// Expired codes are gone and make room.
			gone := now.Add(11 * time.Minute)
			if _, err := st.CLIDeviceByUserCode(ctx, "ws1", "CCCC-DDDD", gone); !errors.Is(err, ErrNotFound) {
				t.Errorf("an expired code still waits: %v", err)
			}
			if err := st.PutCLIDevice(ctx, CLIDevice{DeviceHash: "d5", WorkspaceID: "ws1", UserCode: "CCCC-DDDD", Expires: gone.Add(10 * time.Minute)}, 3, gone); err != nil {
				t.Errorf("an expired code's user code drawn again: %v", err)
			}
		})
	}
}
