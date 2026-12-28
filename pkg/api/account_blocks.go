package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/shpyrd-io/shpyrd/pkg/ext"
	"github.com/shpyrd-io/shpyrd/pkg/store"
)

// An operator blocks a person across the platform (shpyrd-spec-010): the
// account their identity provider vouches for, in every workspace and at
// the console, however they come in.

// accessCheckEvery is how often what stays open (a terminal, a log that is
// followed) asks again whether its person still has access.
const accessCheckEvery = 10 * time.Second

// errAccessEnded is what an open terminal is told when its person was
// suspended, removed or blocked.
var errAccessEnded = errors.New("your access is suspended")

var errAccountBlocked = errors.New("this account is blocked; contact the platform's operator")

// admitAccount refuses the sign-in of a blocked account, at every door.
func (s *Server) admitAccount(ctx context.Context, id ext.Identity) error {
	blocked, err := s.store.AccountBlocked(ctx, store.Account{Issuer: id.Issuer, Connector: id.FederatedConnector, Subject: id.ExternalSubject})
	if err != nil {
		return errors.New("could not verify your account; try again")
	}
	if blocked {
		return errAccountBlocked
	}
	return nil
}

// suspendedNow says the person has no access to the request's workspace:
// asked before a credential is made for them, where a session alone would
// do otherwise.
func (s *Server) suspendedNow(c *gin.Context, subject string) (bool, error) {
	snap, err := s.authz.SnapshotFor(c.Request.Context(), s.workspace(c))
	if err != nil {
		return false, err
	}
	return snap.Suspended[subject], nil
}

// whileAdmitted is a context that ends when the person behind the request
// loses their access to the workspace. ended says that was why.
func (s *Server) whileAdmitted(c *gin.Context, parent context.Context) (ctx context.Context, ended func() bool, stop func()) {
	ctx, cancel := context.WithCancelCause(parent)
	ended = func() bool { return errors.Is(context.Cause(ctx), errAccessEnded) }
	stop = func() { cancel(context.Canceled) }
	who, ok := ext.IdentityFrom(c)
	if v, found := c.Get(tokenOwnerKey); found {
		who, ok = v.(ext.Identity)
	}
	if !ok || s.store == nil || who.Subject == "" {
		return ctx, ended, stop
	}
	ws, every := s.workspace(c), s.accessCheck
	go func() {
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				// A store that does not answer ends nothing: the next
				// look decides.
				if snap, err := s.authz.SnapshotFor(ctx, ws); err == nil && snap.Suspended[who.Subject] {
					cancel(errAccessEnded)
					return
				}
			}
		}
	}()
	return ctx, ended, stop
}

// AccountView is an account and where it is.
type AccountView struct {
	store.Account
	Email   string `json:"email,omitempty"`
	Name    string `json:"name,omitempty"`
	Blocked bool   `json:"blocked"`
	// Console says the account is known at the console.
	Console    bool               `json:"console,omitempty"`
	Workspaces []AccountWorkspace `json:"workspaces"`
}

// AccountWorkspace is a workspace an account is known in.
type AccountWorkspace struct {
	Slug string `json:"slug"`
	Name string `json:"name,omitempty"`
	Role string `json:"role,omitempty"`
	// OnlyOwner says nobody else owns it: the one kind of workspace a
	// block leaves without anybody in charge.
	OnlyOwner bool   `json:"onlyOwner,omitempty"`
	Status    string `json:"status,omitempty"`
}

// findAccounts is GET /api/cluster/accounts?q=<email or subject>: whom a
// block would be about, and the workspaces they are in.
func (s *Server) findAccounts(c *gin.Context) {
	q := strings.TrimSpace(c.Query("q"))
	if q == "" {
		abort(c, http.StatusBadRequest, errors.New("give q: an email or the account's subject"))
		return
	}
	ctx := c.Request.Context()
	people, err := s.store.FindIdentities(ctx, q)
	if err != nil {
		abort(c, http.StatusBadGateway, err)
		return
	}
	all, err := s.store.ListWorkspaces(ctx)
	if err != nil {
		abort(c, http.StatusBadGateway, err)
		return
	}
	byID := map[string]*store.Workspace{}
	for i := range all {
		byID[all[i].ID] = &all[i]
	}
	out, at := []*AccountView{}, map[store.Account]*AccountView{}
	for _, p := range people {
		account := store.AccountOf(p)
		if !account.Valid() {
			continue // never signed in: there is no account to block
		}
		v := at[account]
		if v == nil {
			v = &AccountView{Account: account, Email: p.Email, Name: p.Name, Blocked: p.Blocked, Workspaces: []AccountWorkspace{}}
			at[account] = v
			out = append(out, v)
		} else if strings.EqualFold(p.Email, q) {
			// Known by several addresses: shown, and blocked, by the one
			// asked for.
			v.Email, v.Name = p.Email, p.Name
		}
		if p.Realm != store.RealmWorkspace {
			v.Console = true
			continue
		}
		w := byID[p.WorkspaceID]
		if w == nil {
			continue
		}
		members, err := s.store.ListMemberships(ctx, w.Slug)
		if err != nil {
			abort(c, http.StatusBadGateway, err)
			return
		}
		entry, owners := AccountWorkspace{Slug: w.Slug, Name: w.Name, Status: w.Status}, 0
		for _, m := range members {
			if m.Role == store.WorkspaceRoleOwner {
				owners++
			}
			if m.PrincipalID == p.ID {
				entry.Role = m.Role
			}
		}
		entry.OnlyOwner = entry.Role == store.WorkspaceRoleOwner && owners == 1
		v.Workspaces = append(v.Workspaces, entry)
	}
	c.JSON(http.StatusOK, out)
}

func (s *Server) listAccountBlocks(c *gin.Context) {
	list, err := s.store.ListAccountBlocks(c.Request.Context())
	if err != nil {
		abort(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, list)
}

// maxBlockReason bounds a block's reason, whoever makes it.
const maxBlockReason = 500

// blockAccount is POST /api/cluster/account-blocks {issuer, connector,
// subject, email?, reason, blockedBy?, service?}. It suspends no workspace. A
// restore of a backup says in blockedBy and service who had made the block;
// the audit trail has who asks now.
func (s *Server) blockAccount(c *gin.Context) {
	var req struct {
		store.Account
		Email     string `json:"email"`
		Reason    string `json:"reason"`
		BlockedBy string `json:"blockedBy"`
		Service   bool   `json:"service"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		abort(c, http.StatusBadRequest, err)
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if !req.Valid() || len(req.Issuer) > 512 || len(req.Subject) > 512 || len(req.Connector) > 512 || len(req.BlockedBy) > 512 {
		abort(c, http.StatusBadRequest, errors.New("name the account: its issuer, connector and subject"))
		return
	}
	if req.Reason == "" || len(req.Reason) > maxBlockReason {
		abort(c, http.StatusBadRequest, fmt.Errorf("give the reason, in %d characters at most", maxBlockReason))
		return
	}
	me, _ := ext.IdentityFrom(c)
	if (store.Account{Issuer: me.Issuer, Connector: me.FederatedConnector, Subject: me.ExternalSubject}) == req.Account {
		abort(c, http.StatusBadRequest, errors.New("you cannot block yourself"))
		return
	}
	b, created, err := s.applyAccountBlock(c, store.AccountBlock{Account: req.Account, Email: req.Email, Reason: req.Reason, BlockedBy: firstNonEmpty(req.BlockedBy, actorName(me)), Service: req.Service && req.BlockedBy != ""})
	if err != nil {
		abort(c, http.StatusBadGateway, err)
		return
	}
	code := http.StatusOK
	if created {
		code = http.StatusCreated
	}
	c.JSON(code, b)
}

// unblockAccount is DELETE /api/cluster/account-blocks/:id.
func (s *Server) unblockAccount(c *gin.Context) {
	list, err := s.store.ListAccountBlocks(c.Request.Context())
	if err != nil {
		abort(c, http.StatusBadGateway, err)
		return
	}
	for _, b := range list {
		if b.ID == c.Param("id") {
			if err := s.liftAccountBlock(c, b.Account, "", false); err != nil {
				storeErr(c, err, "block")
				return
			}
			c.Status(http.StatusNoContent)
			return
		}
	}
	storeErr(c, store.ErrNotFound, "block")
}

func (s *Server) applyAccountBlock(c *gin.Context, b store.AccountBlock) (*store.AccountBlock, bool, error) {
	out, created, err := s.store.BlockAccount(c.Request.Context(), b)
	if err != nil {
		return nil, false, err
	}
	s.accessChanged()
	if created {
		s.audit(c, "", "account.block", accountTarget(*out), out.Reason)
	}
	return out, created, nil
}

func (s *Server) liftAccountBlock(c *gin.Context, a store.Account, why string, service bool) error {
	b, err := s.store.UnblockAccount(c.Request.Context(), a, service)
	if err != nil {
		return err
	}
	s.accessChanged()
	if why == "" {
		why = "had been blocked for: " + b.Reason
	}
	s.audit(c, "", "account.unblock", accountTarget(*b), why)
	return nil
}

// accessChanged follows a block or its end: roles are read again, and so is
// every session, since the store deleted some.
func (s *Server) accessChanged() {
	s.membershipChanged()
	if s.rp != nil {
		s.rp.sessions.recheck("")
	}
}

// accountTarget names an account in the audit trail: the address it was
// last seen with, and the subject, which does not change.
func accountTarget(b store.AccountBlock) string {
	if b.Email == "" {
		return b.Subject
	}
	return b.Email + " (" + b.Subject + ")"
}

// blockAccountHook and unblockAccountHook are ext.Deps.BlockAccount and
// UnblockAccount: an extension that hears it from the identity provider.
func (s *Server) blockAccountHook(ctx context.Context, b store.AccountBlock) (*store.AccountBlock, bool, error) {
	b.Service = true
	if len(b.Reason) > maxBlockReason {
		b.Reason = strings.ToValidUTF8(b.Reason[:maxBlockReason], "")
	}
	return s.applyAccountBlock(s.platformContext(ctx, "/api/cluster/account-blocks"), b)
}

func (s *Server) unblockAccountHook(ctx context.Context, a store.Account, why string) error {
	return s.liftAccountBlock(s.platformContext(ctx, "/api/cluster/account-blocks"), a, why, true)
}
