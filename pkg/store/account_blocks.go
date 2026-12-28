package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Account is a person as their identity provider vouches for them, whatever
// workspaces they are in.
type Account struct {
	Issuer    string `json:"issuer"`
	Connector string `json:"connector,omitempty"`
	Subject   string `json:"subject"`
}

// Valid says the account names someone.
func (a Account) Valid() bool { return a.Issuer != "" && a.Subject != "" }

// AccountOf is the account behind an identity.
func AccountOf(id Identity) Account {
	return Account{Issuer: id.Issuer, Connector: id.Connector, Subject: id.Subject}
}

// AccountBlock is an account blocked across the platform.
type AccountBlock struct {
	ID string `json:"id"`
	Account
	// Email is the address last seen, to recognise the account by; it
	// decides nothing.
	Email     string `json:"email,omitempty"`
	Reason    string `json:"reason,omitempty"`
	BlockedBy string `json:"blockedBy,omitempty"`
	// Service says a service of the platform made the block, on what it
	// heard from the identity provider; it may lift it by itself.
	Service   bool      `json:"service,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// AccountBlocks is the platform-wide block of a person. While an account is
// blocked, every identity it has reads as suspended (Identity.Blocked), in
// every workspace and at the console, those made later included; its own
// status in each workspace is kept underneath.
type AccountBlocks interface {
	// BlockAccount blocks an account and ends what it has open: sessions,
	// API tokens, CLI credentials and OAuth connections, for good. On an
	// account already blocked it ends them again, keeps the first block and
	// reports false; a person's block takes the place of a service's, which
	// the service could lift.
	BlockAccount(ctx context.Context, b AccountBlock) (*AccountBlock, bool, error)
	// UnblockAccount lifts a block; ErrNotFound when there is none. What
	// the block ended does not come back. service says a service of the
	// platform asks: it lifts a service's block, whichever service made it,
	// since a block does not record which one, and a person's block stays,
	// answered as if there were none.
	UnblockAccount(ctx context.Context, a Account, service bool) (*AccountBlock, error)
	// AccountBlocked says whether an account is blocked.
	AccountBlocked(ctx context.Context, a Account) (bool, error)
	// ListAccountBlocks lists the blocks, newest first.
	ListAccountBlocks(ctx context.Context) ([]AccountBlock, error)
	// FindIdentities lists the identities, in every workspace and at the
	// console, of the accounts with this subject, or with this email in any
	// of them.
	FindIdentities(ctx context.Context, key string) ([]Identity, error)
}

// identityStatus and identityBlocked are an identity's status as readers
// see it: a blocked account's is suspended everywhere.
const (
	identityBlocked = `EXISTS (SELECT 1 FROM account_blocks b WHERE b.subject = identities.subject AND b.issuer = identities.issuer AND b.connector = identities.connector)`
	identityColumns = `id, workspace_id, realm, email, name, provider, groups, CASE WHEN ` + identityBlocked + ` THEN 'suspended' ELSE status END, first_seen_at, last_seen_at, issuer, subject, connector, ` + identityBlocked
)

func scanIdentity(row pgx.Row) (*Identity, error) {
	var out Identity
	var groups []byte
	if err := row.Scan(&out.ID, &out.WorkspaceID, &out.Realm, &out.Email, &out.Name, &out.Provider, &groups, &out.Status, &out.FirstSeenAt, &out.LastSeenAt, &out.Issuer, &out.Subject, &out.Connector, &out.Blocked); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	_ = json.Unmarshal(groups, &out.Groups)
	return &out, nil
}

func (p *Postgres) identities(ctx context.Context, where string, args ...any) ([]Identity, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+identityColumns+` FROM identities WHERE `+where+` ORDER BY email`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Identity
	for rows.Next() {
		it, err := scanIdentity(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *it)
	}
	return out, rows.Err()
}

const accountBlockColumns = `id, issuer, connector, subject, email, reason, blocked_by, service, created_at`

func scanAccountBlock(row pgx.Row) (*AccountBlock, error) {
	var b AccountBlock
	if err := row.Scan(&b.ID, &b.Issuer, &b.Connector, &b.Subject, &b.Email, &b.Reason, &b.BlockedBy, &b.Service, &b.CreatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &b, nil
}

// endAccess deletes what an account has open, within tx.
func endAccess(ctx context.Context, tx pgx.Tx, a Account) error {
	const ids = `(SELECT id::text FROM identities WHERE issuer = $1 AND connector = $2 AND subject = $3)`
	for _, q := range []string{
		`DELETE FROM sessions WHERE identity->>'subject' IN ` + ids,
		`DELETE FROM api_tokens WHERE principal_id IN ` + ids,
		`DELETE FROM oauth_tokens WHERE subject IN ` + ids,
		`DELETE FROM oauth_codes WHERE subject IN ` + ids,
	} {
		if _, err := tx.Exec(ctx, q, a.Issuer, a.Connector, a.Subject); err != nil {
			return err
		}
	}
	return nil
}

func (p *Postgres) BlockAccount(ctx context.Context, b AccountBlock) (*AccountBlock, bool, error) {
	if !b.Valid() {
		return nil, false, errors.New("an account needs its issuer and subject")
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `INSERT INTO account_blocks (id, issuer, connector, subject, email, reason, blocked_by, service) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
 ON CONFLICT (issuer, connector, subject) DO UPDATE SET email = CASE WHEN EXCLUDED.email <> '' THEN EXCLUDED.email ELSE account_blocks.email END,
 reason = EXCLUDED.reason, blocked_by = EXCLUDED.blocked_by, service = false, created_at = now()
 WHERE account_blocks.service AND NOT EXCLUDED.service`, newID(), b.Issuer, b.Connector, b.Subject, normEmail(b.Email), b.Reason, b.BlockedBy, b.Service)
	if err != nil {
		return nil, false, err
	}
	if err := endAccess(ctx, tx, b.Account); err != nil {
		return nil, false, err
	}
	out, err := scanAccountBlock(tx.QueryRow(ctx, `SELECT `+accountBlockColumns+` FROM account_blocks WHERE issuer = $1 AND connector = $2 AND subject = $3`, b.Issuer, b.Connector, b.Subject))
	if err != nil {
		return nil, false, err
	}
	return out, tag.RowsAffected() == 1, tx.Commit(ctx)
}

func (p *Postgres) UnblockAccount(ctx context.Context, a Account, service bool) (*AccountBlock, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	out, err := scanAccountBlock(tx.QueryRow(ctx, `DELETE FROM account_blocks WHERE issuer = $1 AND connector = $2 AND subject = $3 AND (service OR NOT $4) RETURNING `+accountBlockColumns, a.Issuer, a.Connector, a.Subject, service))
	if err != nil {
		return nil, err
	}
	// A sign-in that was under way when the block was made may have opened
	// a session after it: it does not come alive now.
	if err := endAccess(ctx, tx, a); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

func (p *Postgres) AccountBlocked(ctx context.Context, a Account) (bool, error) {
	if !a.Valid() {
		return false, nil
	}
	var blocked bool
	err := p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM account_blocks WHERE issuer = $1 AND connector = $2 AND subject = $3)`, a.Issuer, a.Connector, a.Subject).Scan(&blocked)
	return blocked, err
}

func (p *Postgres) ListAccountBlocks(ctx context.Context) ([]AccountBlock, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+accountBlockColumns+` FROM account_blocks ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AccountBlock{}
	for rows.Next() {
		b, err := scanAccountBlock(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

func (p *Postgres) FindIdentities(ctx context.Context, key string) ([]Identity, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, nil
	}
	return p.identities(ctx, `email = $1 OR subject = $2 OR (subject <> '' AND (issuer, connector, subject) IN (SELECT issuer, connector, subject FROM identities WHERE email = $1))`, normEmail(key), key)
}

// ---- memory --------------------------------------------------------------------

// seen is an identity as readers see it. The caller holds m.mu.
func (m *Memory) seen(it Identity) Identity {
	if _, blocked := m.blocks[AccountOf(it)]; blocked && AccountOf(it).Valid() {
		it.Blocked, it.Status = true, StatusSuspended
	}
	return it
}

// endAccess forgets what an account has open. The caller holds m.mu.
func (m *Memory) endAccess(a Account) {
	ids := map[string]bool{}
	for _, it := range m.identities {
		if AccountOf(it) == a {
			ids[it.ID] = true
		}
	}
	for sid, sess := range m.sessions {
		var who struct {
			Subject string `json:"subject"`
		}
		if json.Unmarshal(sess.Identity, &who) == nil && ids[who.Subject] {
			delete(m.sessions, sid)
		}
	}
	m.tokens = slices.DeleteFunc(m.tokens, func(t tokenEntry) bool { return ids[t.token.PrincipalID] })
	m.otokens = slices.DeleteFunc(m.otokens, func(t OAuthToken) bool { return ids[t.Subject] })
	for hash, code := range m.ocodes {
		if ids[code.Subject] {
			delete(m.ocodes, hash)
		}
	}
}

func (m *Memory) BlockAccount(_ context.Context, b AccountBlock) (*AccountBlock, bool, error) {
	if !b.Valid() {
		return nil, false, errors.New("an account needs its issuer and subject")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.endAccess(b.Account)
	have, ok := m.blocks[b.Account]
	if ok && (!have.Service || b.Service) {
		return &have, false, nil
	}
	b.ID, b.Email, b.CreatedAt = newID(), normEmail(b.Email), m.now()
	if ok {
		if b.ID = have.ID; b.Email == "" {
			b.Email = have.Email
		}
	}
	if m.blocks == nil {
		m.blocks = map[Account]AccountBlock{}
	}
	m.blocks[b.Account] = b
	return &b, true, nil
}

func (m *Memory) UnblockAccount(_ context.Context, a Account, service bool) (*AccountBlock, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.blocks[a]
	if !ok || (service && !b.Service) {
		return nil, ErrNotFound
	}
	delete(m.blocks, a)
	m.endAccess(a)
	return &b, nil
}

func (m *Memory) AccountBlocked(_ context.Context, a Account) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.blocks[a]
	return ok, nil
}

func (m *Memory) ListAccountBlocks(_ context.Context) ([]AccountBlock, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []AccountBlock{}
	for _, b := range m.blocks {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (m *Memory) FindIdentities(_ context.Context, key string) ([]Identity, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	accounts := map[Account]bool{}
	for _, it := range m.identities {
		if it.Email == normEmail(key) && it.Subject != "" {
			accounts[AccountOf(it)] = true
		}
	}
	var out []Identity
	for _, it := range m.identities {
		if it.Email == normEmail(key) || it.Subject == key || accounts[AccountOf(it)] {
			out = append(out, m.seen(it))
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Email < out[j].Email })
	return out, nil
}
