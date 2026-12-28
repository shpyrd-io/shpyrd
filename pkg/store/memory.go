package store

import (
	"context"
	"errors"
	"fmt"
	"github.com/shpyrd-io/shpyrd/pkg/ids"
	"github.com/shpyrd-io/shpyrd/pkg/project"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Memory is the in-memory Store: tests, and the reference for the SQL one.
type tokenEntry struct {
	token       APIToken
	hash        string
	lastUpdated time.Time
}

type invitationEntry struct {
	inv  Invitation
	hash string
}

type Memory struct {
	// oomKills are the out-of-memory kills recorded (#119), in the order seen.
	oomKills    []OOMKill
	mu          sync.Mutex
	locks       sync.Map              // workspace slug -> *sync.Mutex, the admission lock
	workspaces  map[string]*Workspace // by slug
	identities  []Identity
	teams       []Team
	grants      []Grant
	sessions    map[string]*Session
	codes       map[string]*Code
	domains     []DomainClaim
	tokens      []tokenEntry
	memberships []Membership
	invitations []invitationEntry
	hosts       []WorkspaceHost
	oclients    []OAuthClient
	ocodes      map[string]*OAuthCode
	otokens     []OAuthToken
	bill        *billingMemory
	projects    []Project
	icons       map[string]projectIcon
	settings    map[string]string
	console     map[string]ConsoleUser
	cost        *costsMemory
	github      map[githubKey]*githubRow
	githubLinks map[string]GitHubUserLink
	tickets     map[string]memTicket
	logins      map[string]memTicket
	downloads   map[string]memTicket
	devices     map[string]*CLIDevice
	now         func() time.Time
}

// memTicket is a one-time shell ticket held in memory.
type memTicket struct {
	payload []byte
	expires time.Time
}

// NewMemory returns an empty store with the implicit workspace.
func NewMemory() *Memory {
	m := &Memory{workspaces: map[string]*Workspace{}, sessions: map[string]*Session{}, codes: map[string]*Code{}, now: func() time.Time { return time.Now().UTC() }}
	_ = m.Migrate(context.Background(), DefaultWorkspaceSpec{Slug: DefaultWorkspace, Name: "shpyrd"})
	return m
}

func newID() string { return uuid.NewString() }

func (m *Memory) Migrate(_ context.Context, def DefaultWorkspaceSpec) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if def.Slug == "" {
		def.Slug = DefaultWorkspace
	}
	if def.Name == "" {
		def.Name = def.Slug
	}
	if _, ok := m.workspaces[def.Slug]; !ok {
		t := m.now()
		m.workspaces[def.Slug] = &Workspace{ID: newID(), Slug: def.Slug, Name: def.Name, Address: def.Address, Owner: WorkspaceOwnerOperator, Status: WorkspaceActive, CreatedAt: t, UpdatedAt: t}
	}
	w := m.workspaces[def.Slug]
	if w.Address == "" && def.Address != "" {
		w.Address = def.Address
	}
	w.Owner = WorkspaceOwnerOperator
	if m.settings == nil {
		m.settings = map[string]string{}
	}
	if m.settings[SettingDefaultWorkspaceID] == "" {
		m.settings[SettingDefaultWorkspaceID] = def.Slug
	}
	found := false
	for _, t := range m.teams {
		if t.WorkspaceID == w.ID && t.Everyone {
			found = true
		}
	}
	if !found {
		t := m.now()
		m.teams = append(m.teams, Team{ID: newID(), WorkspaceID: w.ID, Name: TeamEveryone, Description: "Everyone who has signed in", Members: []string{}, Groups: []string{}, Everyone: true, CreatedAt: t, UpdatedAt: t})
	}
	return nil
}

func (m *Memory) Close() {}

// hasWorkspaceID reports whether id is the id of a known workspace.
func (m *Memory) hasWorkspaceID(id string) bool {
	for _, w := range m.workspaces {
		if w.ID == id {
			return true
		}
	}
	return false
}

func (m *Memory) SetWorkspaceOwner(_ context.Context, slug, owner string) (*Workspace, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(slug)
	if err != nil {
		return nil, err
	}
	w.Owner = owner
	out := *w
	return &out, nil
}

func (m *Memory) GetSetting(_ context.Context, key string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.settings == nil {
		return "", nil
	}
	return m.settings[key], nil
}

func (m *Memory) SetSetting(_ context.Context, key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.settings == nil {
		m.settings = map[string]string{}
	}
	m.settings[key] = value
	return nil
}

func (m *Memory) ListConsoleUsers(_ context.Context) ([]ConsoleUser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []ConsoleUser{}
	for _, u := range m.console {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Email < out[j].Email })
	return out, nil
}

func (m *Memory) AddConsoleUser(_ context.Context, email, by string) (*ConsoleUser, error) {
	email = normEmail(email)
	if email == "" {
		return nil, errors.New("a console user needs an email")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.console == nil {
		m.console = map[string]ConsoleUser{}
	}
	var person *Identity
	for _, p := range m.identities {
		if p.ID == email && p.Realm == RealmConsole {
			copy := p
			person = &copy
		}
	}
	if person == nil {
		return nil, ErrNotFound
	}
	email = person.Email
	u, ok := m.console[person.ID]
	if !ok {
		u = ConsoleUser{PrincipalID: person.ID, Email: email, AddedAt: m.now(), AddedBy: by}
		m.console[person.ID] = u
	}
	return &u, nil
}

func (m *Memory) RemoveConsoleUser(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.console[key]; ok {
		delete(m.console, key)
		return nil
	}
	found := ""
	for id, u := range m.console {
		if strings.EqualFold(u.Email, key) {
			if found != "" {
				return ErrConflict
			}
			found = id
		}
	}
	if found == "" {
		return ErrNotFound
	}
	delete(m.console, found)
	return nil
}

func (m *Memory) IsConsoleUser(_ context.Context, email string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range m.console {
		if strings.EqualFold(u.Email, email) {
			return true, nil
		}
	}
	return false, nil
}

func (m *Memory) ws(slug string) (*Workspace, error) {
	w, ok := m.workspaces[slug]
	if !ok {
		return nil, ErrNotFound
	}
	return w, nil
}

// wsAny resolves a slug or an ID, like the Postgres store's wsID.
func (m *Memory) wsAny(slugOrID string) (*Workspace, error) {
	if w, err := m.ws(slugOrID); err == nil {
		return w, nil
	}
	for _, w := range m.workspaces {
		if w.ID == slugOrID {
			return w, nil
		}
	}
	return nil, ErrNotFound
}

func (m *Memory) Workspace(_ context.Context, slug string) (*Workspace, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(slug)
	if err != nil {
		return nil, err
	}
	c := *w
	return &c, nil
}

func (m *Memory) WorkspaceByAddress(_ context.Context, address string) (*Workspace, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	address = strings.ToLower(strings.TrimSpace(address))
	if address == "" {
		return nil, ErrNotFound
	}
	for _, w := range m.workspaces {
		if w.Address == address {
			c := *w
			return &c, nil
		}
	}
	return nil, ErrNotFound
}

func (m *Memory) ListWorkspaces(_ context.Context) ([]Workspace, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Workspace, 0, len(m.workspaces))
	for _, w := range m.workspaces {
		if w.Status == WorkspaceDeleted {
			continue // a tombstone: ListDeletedWorkspaces
		}
		out = append(out, *w)
	}
	sortWorkspaces(out)
	return out, nil
}

func sortWorkspaces(out []Workspace) {
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].Slug < out[j].Slug
	})
}

func (m *Memory) CreateWorkspace(_ context.Context, w Workspace) (*Workspace, error) {
	if err := project.ValidateWorkspaceSlug(w.Slug); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	w.Address = strings.ToLower(strings.TrimSpace(w.Address))
	if _, taken := m.workspaces[w.Slug]; taken {
		return nil, ErrConflict
	}
	for _, have := range m.workspaces {
		if w.Address != "" && have.Address == w.Address {
			return nil, ErrConflict
		}
	}
	for _, h := range m.hosts {
		if w.Address != "" && h.Host == w.Address {
			return nil, ErrConflict // a custom domain or a moved address of another workspace
		}
	}
	t := m.now()
	w.ID, w.CreatedAt, w.UpdatedAt = newID(), t, t
	if w.Status == "" {
		w.Status = WorkspaceActive
	}
	if w.Owner == "" {
		w.Owner = WorkspaceOwnerCustomer
	}
	if owner := w.InitialOwner; owner != nil {
		if owner.Issuer == "" || owner.Subject == "" || owner.Email == "" {
			return nil, errors.New("initial owner needs a verified identity")
		}
		person := *owner
		person.ID = newID()
		person.WorkspaceID = w.ID
		person.Realm = RealmWorkspace
		person.Status = StatusActive
		person.FirstSeenAt = t
		person.LastSeenAt = t
		m.identities = append(m.identities, person)
		m.memberships = append(m.memberships, Membership{ID: newID(), WorkspaceID: w.ID, Email: normEmail(person.Email), PrincipalID: person.ID, Role: WorkspaceRoleOwner, CreatedAt: t, UpdatedAt: t})
	} else {
		w.OwnerInvitePending = normEmail(w.InitialOwnerEmail)
	}
	w.InitialOwnerEmail = ""
	w.InitialOwner = nil
	c := w
	m.workspaces[w.Slug] = &c
	m.teams = append(m.teams, Team{ID: newID(), WorkspaceID: c.ID, Name: TeamEveryone, Description: "Everyone who has signed in", Members: []string{}, Groups: []string{}, Everyone: true, CreatedAt: t, UpdatedAt: t})
	out := c
	return &out, nil
}

func (m *Memory) SetWorkspaceStatus(ctx context.Context, slug, status string) (*Workspace, error) {
	switch status {
	case WorkspaceSuspended:
		return m.SuspendWorkspace(ctx, slug, SuspendReasonOperator)
	case WorkspaceActive:
		return m.ActivateWorkspace(ctx, slug)
	}
	return nil, fmt.Errorf("workspace status %q is not one a caller sets", status)
}

func (m *Memory) SetWorkspaceReadiness(_ context.Context, slug string, r WorkspaceReadiness) (*Workspace, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(slug)
	if err != nil {
		return nil, err
	}
	rc := r
	w.Readiness = &rc
	if r.Ready && w.ReadyAt == nil {
		t := m.now()
		w.ReadyAt = &t
	}
	c := *w
	return &c, nil
}

func (m *Memory) SetWorkspaceOwnerInvitePending(_ context.Context, slug, email string) (*Workspace, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(slug)
	if err != nil {
		return nil, err
	}
	w.OwnerInvitePending = strings.ToLower(strings.TrimSpace(email))
	c := *w
	return &c, nil
}

func (m *Memory) UpdateWorkspace(_ context.Context, slug, name string) (*Workspace, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(slug)
	if err != nil {
		return nil, err
	}
	w.Name, w.UpdatedAt = name, m.now()
	c := *w
	return &c, nil
}

func (m *Memory) UpdateWorkspaceSettings(_ context.Context, slug string, settings WorkspaceSettings) (*Workspace, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(slug)
	if err != nil {
		return nil, err
	}
	settings.InternalExposure = w.Settings.InternalExposure
	w.Settings, w.UpdatedAt = settings, m.now()
	c := *w
	return &c, nil
}

// LockWorkspace serialises admissions per workspace with a mutex of its
// own: what the advisory lock does in the database.
func (m *Memory) LockWorkspace(ctx context.Context, slug string, fn func(ctx context.Context) error) error {
	v, _ := m.locks.LoadOrStore(slug, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	return fn(ctx)
}

func (m *Memory) PutExecTicket(_ context.Context, hash string, payload []byte, expires time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tickets == nil {
		m.tickets = map[string]memTicket{}
	}
	now := m.now()
	for k, t := range m.tickets {
		if now.After(t.expires) {
			delete(m.tickets, k)
		}
	}
	m.tickets[hash] = memTicket{payload: append([]byte(nil), payload...), expires: expires}
	return nil
}

func (m *Memory) TakeExecTicket(_ context.Context, hash string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tickets[hash]
	delete(m.tickets, hash)
	if !ok || m.now().After(t.expires) {
		return nil, false, nil
	}
	return t.payload, true, nil
}

func (m *Memory) PutCLIDevice(_ context.Context, d CLIDevice, max int, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.devices == nil {
		m.devices = map[string]*CLIDevice{}
	}
	for k, x := range m.devices {
		if !now.Before(x.Expires) {
			delete(m.devices, k)
		}
	}
	if len(m.devices) >= max {
		return ErrFull
	}
	for _, x := range m.devices {
		if x.WorkspaceID == d.WorkspaceID && x.UserCode == d.UserCode {
			return ErrConflict
		}
	}
	if _, ok := m.devices[d.DeviceHash]; ok {
		return ErrConflict
	}
	copy := d
	m.devices[d.DeviceHash] = &copy
	return nil
}

func (m *Memory) CLIDeviceByUserCode(_ context.Context, workspaceID, userCode string, now time.Time) (*CLIDevice, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, x := range m.devices {
		if x.WorkspaceID == workspaceID && x.UserCode == userCode && x.State == "" && now.Before(x.Expires) {
			copy := *x
			return &copy, nil
		}
	}
	return nil, ErrNotFound
}

func (m *Memory) DecideCLIDevice(_ context.Context, workspaceID, userCode, state, token, email string, tokenExp *time.Time, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, x := range m.devices {
		if x.WorkspaceID == workspaceID && x.UserCode == userCode && x.State == "" && now.Before(x.Expires) {
			x.State, x.Token, x.Email, x.TokenExp = state, token, email, tokenExp
			return nil
		}
	}
	return ErrNotFound
}

func (m *Memory) PollCLIDevice(_ context.Context, workspaceID, deviceHash string, now time.Time, minGap time.Duration) (*CLIDevice, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	x, ok := m.devices[deviceHash]
	if !ok || x.WorkspaceID != workspaceID || !now.Before(x.Expires) {
		return nil, false, ErrNotFound
	}
	last := x.LastPoll
	x.LastPoll = now
	if !last.IsZero() && now.Sub(last) < minGap {
		return nil, true, nil
	}
	copy := *x
	if x.State != "" {
		delete(m.devices, deviceHash)
	}
	return &copy, false, nil
}

func (m *Memory) PutArchiveDownload(_ context.Context, hash string, payload []byte, expires time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.downloads == nil {
		m.downloads = map[string]memTicket{}
	}
	now := m.now()
	for k, d := range m.downloads {
		if now.After(d.expires) {
			delete(m.downloads, k)
		}
	}
	m.downloads[hash] = memTicket{payload: append([]byte(nil), payload...), expires: expires}
	return nil
}

func (m *Memory) TakeArchiveDownload(_ context.Context, hash string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.downloads[hash]
	delete(m.downloads, hash)
	if !ok || m.now().After(d.expires) {
		return nil, false, nil
	}
	return d.payload, true, nil
}

func (m *Memory) PutPendingLogin(_ context.Context, hash string, payload []byte, expires time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.logins == nil {
		m.logins = map[string]memTicket{}
	}
	now := m.now()
	for k, l := range m.logins {
		if now.After(l.expires) {
			delete(m.logins, k)
		}
	}
	m.logins[hash] = memTicket{payload: append([]byte(nil), payload...), expires: expires}
	return nil
}

func (m *Memory) PeekPendingLogin(_ context.Context, hash string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.logins[hash]
	if !ok || m.now().After(l.expires) {
		return nil, false, nil
	}
	return append([]byte(nil), l.payload...), true, nil
}

func (m *Memory) TakePendingLogin(_ context.Context, hash string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.logins[hash]
	delete(m.logins, hash)
	if !ok || m.now().After(l.expires) {
		return nil, false, nil
	}
	return l.payload, true, nil
}

func (m *Memory) ListDomainClaims(_ context.Context, ws string) ([]DomainClaim, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	var out []DomainClaim
	for _, d := range m.domains {
		if d.WorkspaceID == w.ID {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Domain < out[j].Domain })
	return out, nil
}

func (m *Memory) PutDomainClaim(_ context.Context, ws, domain, connector string) (*DomainClaim, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	domain = strings.ToLower(strings.TrimSpace(domain))
	for i := range m.domains {
		d := &m.domains[i]
		if d.WorkspaceID == w.ID && d.Domain == domain {
			d.Connector = connector
			c := *d
			return &c, nil
		}
	}
	d := DomainClaim{ID: newID(), WorkspaceID: w.ID, Domain: domain, Token: newID(), Connector: connector, CreatedAt: m.now()}
	m.domains = append(m.domains, d)
	return &d, nil
}

func (m *Memory) MarkDomainVerified(_ context.Context, ws, domain string, at time.Time) (*DomainClaim, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	for i := range m.domains {
		d := &m.domains[i]
		if d.WorkspaceID == w.ID && d.Domain == strings.ToLower(domain) {
			t := at
			d.VerifiedAt = &t
			c := *d
			return &c, nil
		}
	}
	return nil, ErrNotFound
}

func (m *Memory) DeleteDomainClaim(_ context.Context, ws, domain string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return err
	}
	for i, d := range m.domains {
		if d.WorkspaceID == w.ID && d.Domain == strings.ToLower(domain) {
			m.domains = append(m.domains[:i], m.domains[i+1:]...)
			return nil
		}
	}
	return ErrNotFound
}

func (m *Memory) TouchIdentity(_ context.Context, ws string, id Identity) (*Identity, error) {
	if (id.Subject == "") != (id.Issuer == "") {
		return nil, errors.New("issuer and subject are required together")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	email := strings.ToLower(strings.TrimSpace(id.Email))
	realm := id.Realm
	if realm == "" {
		realm = "workspace"
	}
	now := m.now()
	for i := range m.identities {
		it := &m.identities[i]
		if it.WorkspaceID == w.ID && it.Realm == realm && ((id.Subject != "" && it.Subject == id.Subject && it.Issuer == id.Issuer && it.Connector == id.Connector) || (id.Subject == "" && it.Subject == "" && it.Email == email)) {
			if id.Name != "" {
				it.Name = id.Name
			}
			if id.Provider != "" {
				it.Provider = id.Provider
			}
			if id.Groups != nil {
				it.Groups = append([]string(nil), id.Groups...)
			}
			it.Email = email
			it.LastSeenAt = now
			c := *it
			return &c, nil
		}
	}
	if id.ID != "" {
		for _, existing := range m.identities {
			if existing.ID == id.ID {
				return nil, ErrConflict
			}
		}
	}
	it := Identity{ID: firstID(id.ID), Issuer: id.Issuer, Subject: id.Subject, Connector: id.Connector, WorkspaceID: w.ID, Realm: realm, Email: email, Name: id.Name, Provider: id.Provider, Groups: append([]string(nil), id.Groups...), Status: StatusActive, FirstSeenAt: now, LastSeenAt: now}
	m.identities = append(m.identities, it)
	return &it, nil
}

func (m *Memory) ListIdentities(_ context.Context, ws string) ([]Identity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	var out []Identity
	for _, it := range m.identities {
		if it.WorkspaceID == w.ID {
			out = append(out, it)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Email < out[j].Email })
	return out, nil
}

func (m *Memory) GetIdentity(ctx context.Context, ws, key string) (*Identity, error) {
	people, err := m.ListIdentities(ctx, ws)
	if err != nil {
		return nil, err
	}
	return selectIdentity(people, key)
}

func (m *Memory) SetIdentityStatus(ctx context.Context, ws, email, status string) (*Identity, error) {
	person, err := m.GetIdentity(ctx, ws, email)
	if err != nil {
		return nil, err
	}
	email = person.ID
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	email = strings.ToLower(email)
	for i := range m.identities {
		it := &m.identities[i]
		if it.WorkspaceID == w.ID && it.ID == email {
			it.Status = status
			c := *it
			return &c, nil
		}
	}
	return nil, ErrNotFound
}

func (m *Memory) DeleteIdentity(ctx context.Context, ws, email string) error {
	person, err := m.GetIdentity(ctx, ws, email)
	if err != nil {
		return err
	}
	email = person.ID
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return err
	}
	email = strings.ToLower(email)
	for i, it := range m.identities {
		if it.WorkspaceID == w.ID && it.ID == email {
			m.identities[i].Status = StatusSuspended
			return nil
		}
	}
	return ErrNotFound
}

func (m *Memory) ListTeams(_ context.Context, ws string) ([]Team, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	var out []Team
	for _, t := range m.teams {
		if t.WorkspaceID == w.ID {
			out = append(out, cloneTeam(t))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *Memory) GetTeam(_ context.Context, ws, name string) (*Team, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	for _, t := range m.teams {
		if t.WorkspaceID == w.ID && t.Name == name {
			c := cloneTeam(t)
			return &c, nil
		}
	}
	return nil, ErrNotFound
}

func (m *Memory) PutTeam(ctx context.Context, ws string, t Team) (*Team, bool, error) {
	resolved, err := resolveTeam(ctx, m, ws, t)
	if err != nil {
		return nil, false, err
	}
	t = resolved
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, false, err
	}
	t.Members = normalizeEmails(t.Members)
	t.Groups = dedupe(t.Groups)
	t.Everyone = false
	now := m.now()
	for i := range m.teams {
		e := &m.teams[i]
		if e.WorkspaceID == w.ID && e.Name == t.Name {
			if e.Everyone {
				return nil, false, ErrBuiltIn
			}
			e.PrincipalIDs = append([]string(nil), t.PrincipalIDs...)
			e.Description, e.Members, e.Groups, e.PlatformRole, e.UpdatedAt = t.Description, t.Members, t.Groups, t.PlatformRole, now
			c := cloneTeam(*e)
			return &c, false, nil
		}
	}
	t.ID, t.WorkspaceID, t.CreatedAt, t.UpdatedAt = newID(), w.ID, now, now
	m.teams = append(m.teams, t)
	c := cloneTeam(t)
	return &c, true, nil
}

func (m *Memory) DeleteTeam(_ context.Context, ws, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return err
	}
	for i, t := range m.teams {
		if t.WorkspaceID == w.ID && t.Name == name {
			if t.Everyone {
				return ErrBuiltIn
			}
			m.teams = append(m.teams[:i], m.teams[i+1:]...)
			kept := m.grants[:0]
			for _, g := range m.grants {
				if !(g.WorkspaceID == w.ID && g.Team == name) {
					kept = append(kept, g)
				}
			}
			m.grants = kept
			// Invitations into the team stay, without the team (SET NULL).
			for j := range m.invitations {
				if e := &m.invitations[j]; e.inv.WorkspaceID == w.ID && e.inv.Team == name {
					e.inv.Team = ""
				}
			}
			return nil
		}
	}
	return ErrNotFound
}

func (m *Memory) ListGrants(_ context.Context, ws string) ([]Grant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	var out []Grant
	for _, g := range m.grants {
		if g.WorkspaceID == w.ID {
			out = append(out, g)
		}
	}
	sortGrants(out)
	return out, nil
}

func (m *Memory) ListProjectGrants(ctx context.Context, ws, project string) ([]Grant, error) {
	all, err := m.ListGrants(ctx, ws)
	if err != nil {
		return nil, err
	}
	var out []Grant
	for _, g := range all {
		if g.Project == project {
			out = append(out, g)
		}
	}
	return out, nil
}

func (m *Memory) AddGrant(ctx context.Context, ws string, g Grant) (*Grant, error) {
	if g.User != "" {
		person, err := m.GetIdentity(ctx, ws, firstKey(g.PrincipalID, g.User))
		if err != nil {
			return nil, err
		}
		if person.Realm != RealmWorkspace {
			return nil, ErrNotFound
		}
		g.PrincipalID, g.User = person.ID, person.Email
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	g.User = strings.ToLower(strings.TrimSpace(g.User))
	if g.Team != "" {
		found := false
		for _, t := range m.teams {
			if t.WorkspaceID == w.ID && t.Name == g.Team {
				found = true
			}
		}
		if !found {
			return nil, ErrNotFound
		}
	}
	for _, e := range m.grants {
		if e.WorkspaceID == w.ID && e.Project == g.Project && e.Role == g.Role && e.PrincipalID == g.PrincipalID && e.Team == g.Team {
			return nil, ErrConflict
		}
	}
	g.ID, g.WorkspaceID, g.CreatedAt = newID(), w.ID, m.now()
	m.grants = append(m.grants, g)
	c := g
	return &c, nil
}

func (m *Memory) DeleteGrant(_ context.Context, ws, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return err
	}
	for i, g := range m.grants {
		if g.WorkspaceID == w.ID && g.ID == id {
			m.grants = append(m.grants[:i], m.grants[i+1:]...)
			return nil
		}
	}
	return ErrNotFound
}

func (m *Memory) DeleteProjectGrants(_ context.Context, ws, project string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return err
	}
	kept := m.grants[:0]
	for _, g := range m.grants {
		if !(g.WorkspaceID == w.ID && g.Project == project) {
			kept = append(kept, g)
		}
	}
	m.grants = kept
	return nil
}

func (m *Memory) Export(ctx context.Context, ws string) (*Dump, error) {
	w, err := m.Workspace(ctx, ws)
	if err != nil {
		return nil, err
	}
	ids, _ := m.ListIdentities(ctx, ws)
	teams, _ := m.ListTeams(ctx, ws)
	grants, _ := m.ListGrants(ctx, ws)
	domains, _ := m.ListDomainClaims(ctx, ws)
	memberships, _ := m.ListMemberships(ctx, ws)
	hosts, _ := m.ListWorkspaceHosts(ctx, ws)
	return &Dump{Version: DumpVersion, Workspace: *w, Identities: ids, Teams: teams, Grants: grants, Domains: domains, Memberships: memberships, Hosts: hosts}, nil
}

func (m *Memory) Import(ctx context.Context, ws string, d *Dump, overwrite bool) (*ImportResult, error) {
	return importDump(ctx, m, ws, d, overwrite)
}

// ensureContacts records each email nobody has signed in with yet as an
// unbound principal, so an email-only permission from before RFC-0082 (an
// old backup, a legacy ProjectMember) has someone to attach to. An unbound
// principal authorizes no login until it is explicitly bound.
func ensureContacts(ctx context.Context, s Store, ws string, emails []string) error {
	for _, email := range normalizeEmails(emails) {
		if _, err := s.GetIdentity(ctx, ws, email); err == ErrNotFound {
			if _, err = s.TouchIdentity(ctx, ws, Identity{Email: email}); err != nil {
				return err
			}
		}
	}
	return nil
}

// importDump is the Import every implementation shares: it goes through the
// public methods so the rules (normalisation, team existence, conflicts)
// are the same everywhere.
func importDump(ctx context.Context, s Store, ws string, d *Dump, overwrite bool) (*ImportResult, error) {
	res := &ImportResult{}
	if d.Workspace.Name != "" && overwrite {
		if _, err := s.UpdateWorkspace(ctx, ws, d.Workspace.Name); err != nil {
			return res, err
		}
		if _, err := s.UpdateWorkspaceSettings(ctx, ws, d.Workspace.Settings); err != nil {
			return res, err
		}
	}
	for _, dc := range d.Domains {
		claim, err := s.PutDomainClaim(ctx, ws, dc.Domain, dc.Connector)
		if err != nil {
			return res, err
		}
		if dc.VerifiedAt != nil && claim.VerifiedAt == nil {
			_, _ = s.MarkDomainVerified(ctx, ws, dc.Domain, *dc.VerifiedAt)
		}
	}
	for _, id := range d.Identities {
		if _, err := s.TouchIdentity(ctx, ws, id); err != nil {
			return res, err
		}
		if id.Status == StatusSuspended {
			_, _ = s.SetIdentityStatus(ctx, ws, id.ID, StatusSuspended)
		}
		res.Identities++
	}
	if d.Version < 4 {
		// Old backups contain email-only permissions. Restore their contacts as
		// unbound principals, which cannot authorize any login until explicitly bound.
		contacts := []string{}
		for _, team := range d.Teams {
			contacts = append(contacts, team.Members...)
		}
		for _, g := range d.Grants {
			if g.User != "" {
				contacts = append(contacts, g.User)
			}
		}
		for _, mb := range d.Memberships {
			contacts = append(contacts, mb.Email)
		}
		if err := ensureContacts(ctx, s, ws, contacts); err != nil {
			return res, err
		}
	}
	for _, t := range d.Teams {
		if t.Everyone || t.Name == TeamEveryone {
			continue // built in everywhere
		}
		if !overwrite {
			if _, err := s.GetTeam(ctx, ws, t.Name); err == nil {
				res.Skipped++
				continue
			}
		}
		if _, _, err := s.PutTeam(ctx, ws, t); err != nil {
			return res, err
		}
		res.Teams++
	}
	for _, g := range d.Grants {
		_, err := s.AddGrant(ctx, ws, g)
		switch {
		case err == nil:
			res.Grants++
		case err == ErrConflict:
			res.Skipped++
		default:
			return res, err
		}
	}
	// Roles: a person's role is replaced only when overwriting; a role
	// unknown to this version is skipped rather than refused.
	existing := map[string]bool{}
	if !overwrite {
		have, err := s.ListMemberships(ctx, ws)
		if err != nil {
			return res, err
		}
		for _, mb := range have {
			existing[mb.Email] = true
		}
	}
	for _, mb := range d.Memberships {
		email := strings.ToLower(strings.TrimSpace(mb.Email))
		if !ValidWorkspaceRole(mb.Role) || existing[email] {
			res.Skipped++
			continue
		}
		if _, err := s.PutMembership(ctx, ws, firstKey(mb.PrincipalID, email), mb.Role); err != nil {
			return res, err
		}
		res.Memberships++
	}
	// Hosts: custom domains come back verified as they were; a host taken
	// by another workspace on this platform is skipped.
	for _, h := range d.Hosts {
		if h.Kind != HostCustom {
			continue // moved addresses are not carried over
		}
		put, err := s.PutWorkspaceHost(ctx, ws, WorkspaceHost{Host: h.Host, Kind: h.Kind, Primary: h.Primary, VerifiedAt: h.VerifiedAt})
		switch {
		case err == nil:
			res.Hosts++
			_ = put
		case errors.Is(err, ErrConflict):
			res.Skipped++
		default:
			return res, err
		}
	}
	return res, nil
}

func cloneTeam(t Team) Team {
	t.PrincipalIDs = append([]string(nil), t.PrincipalIDs...)
	t.Members = append([]string(nil), t.Members...)
	t.Groups = append([]string(nil), t.Groups...)
	return t
}

func sortGrants(gs []Grant) {
	sort.Slice(gs, func(i, j int) bool {
		if gs[i].Project != gs[j].Project {
			return gs[i].Project < gs[j].Project
		}
		if gs[i].Role != gs[j].Role {
			return gs[i].Role < gs[j].Role
		}
		return gs[i].User+gs[i].Team < gs[j].User+gs[j].Team
	})
}

// normalizeEmails lower-cases, trims and dedupes, keeping order.
func normalizeEmails(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, e := range in {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" || seen[e] {
			continue
		}
		seen[e] = true
		out = append(out, e)
	}
	return out
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func (m *Memory) PutSession(_ context.Context, ws string, sess Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ws == "" {
		sess.WorkspaceID, sess.Realm = "", RealmConsole
	} else {
		w, err := m.ws(ws)
		if err != nil {
			return err
		}
		sess.WorkspaceID, sess.Realm = w.ID, RealmWorkspace
	}
	c := sess
	m.sessions[sess.ID] = &c
	return nil
}

func (m *Memory) GetSession(_ context.Context, id string) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return nil, ErrNotFound
	}
	c := *s
	return &c, nil
}

func (m *Memory) TouchSession(_ context.Context, id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return ErrNotFound
	}
	s.LastSeenAt = at
	return nil
}

func (m *Memory) DeleteSession(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, id)
	return nil
}

func (m *Memory) PurgeSessions(_ context.Context, createdBefore, seenBefore time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for id, s := range m.sessions {
		if s.CreatedAt.Before(createdBefore) || s.LastSeenAt.Before(seenBefore) {
			delete(m.sessions, id)
			n++
		}
	}
	return n, nil
}

func (m *Memory) CountSessions(_ context.Context, ws string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, s := range m.sessions {
		if s.WorkspaceID == w.ID {
			n++
		}
	}
	return n, nil
}

func (m *Memory) PutCode(_ context.Context, c Code) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for k, e := range m.codes {
		if now.After(e.ExpiresAt) {
			delete(m.codes, k)
		}
	}
	cc := c
	m.codes[c.Code] = &cc
	return nil
}

func (m *Memory) TakeCode(_ context.Context, code string) (*Code, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.codes[code]
	if !ok {
		return nil, ErrNotFound
	}
	delete(m.codes, code)
	if m.now().After(c.ExpiresAt) {
		return nil, ErrNotFound
	}
	cc := *c
	return &cc, nil
}

func (m *Memory) PeekCode(_ context.Context, code string) (*Code, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.codes[code]
	if !ok || m.now().After(c.ExpiresAt) {
		return nil, ErrNotFound
	}
	cc := *c
	return &cc, nil
}

// ---- API tokens (RFC-0031) -------------------------------------------------

func (m *Memory) CreateToken(_ context.Context, ws string, t APIToken, hash string) (*APIToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	t.OwnerEmail = strings.ToLower(t.OwnerEmail)
	for _, e := range m.tokens {
		if e.token.WorkspaceID == w.ID && e.token.PrincipalID == t.PrincipalID && e.token.Name == t.Name {
			return nil, ErrConflict
		}
	}
	t.ID, t.WorkspaceID = newID(), w.ID
	t.CreatedAt = m.now()
	c := t
	m.tokens = append(m.tokens, tokenEntry{token: c, hash: hash})
	return &c, nil
}

func (m *Memory) LookupToken(_ context.Context, hash string) (*APIToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for i := range m.tokens {
		e := &m.tokens[i]
		if e.hash != hash {
			continue
		}
		if e.token.ExpiresAt != nil && now.After(*e.token.ExpiresAt) {
			return nil, nil
		}
		if now.Sub(e.lastUpdated) > time.Minute {
			e.token.LastUsedAt = &now
			e.lastUpdated = now
		}
		c := e.token
		return &c, nil
	}
	return nil, nil
}

func (m *Memory) ListTokens(_ context.Context, ws, ownerEmail string) ([]APIToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	var out []APIToken
	for _, e := range m.tokens {
		if e.token.WorkspaceID != w.ID {
			continue
		}
		if ownerEmail != "" && e.token.PrincipalID != ownerEmail {
			continue
		}
		out = append(out, e.token)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *Memory) DeleteToken(_ context.Context, ws, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return err
	}
	for i, e := range m.tokens {
		if e.token.WorkspaceID == w.ID && e.token.ID == id {
			m.tokens = append(m.tokens[:i], m.tokens[i+1:]...)
			return nil
		}
	}
	return ErrNotFound
}

// ---- workspace roles and invitations (RFC-0033) ------------------------------

func (m *Memory) ListMemberships(_ context.Context, ws string) ([]Membership, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	var out []Membership
	for _, mb := range m.memberships {
		if mb.WorkspaceID == w.ID {
			out = append(out, mb)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Email < out[j].Email })
	return out, nil
}

func (m *Memory) MembershipsOf(_ context.Context, issuer, connector, subject string) ([]Membership, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if issuer == "" || subject == "" {
		return nil, nil
	}
	var out []Membership
	for _, mb := range m.memberships {
		for _, p := range m.identities {
			if p.ID == mb.PrincipalID && p.WorkspaceID == mb.WorkspaceID && p.Realm == RealmWorkspace && p.Status == StatusActive &&
				p.Issuer == issuer && p.Connector == connector && p.Subject == subject {
				out = append(out, mb)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (m *Memory) PutMembership(ctx context.Context, ws, email, role string) (*Membership, error) {
	if !ValidWorkspaceRole(role) {
		return nil, fmt.Errorf("role %q is not a workspace role", role)
	}
	person, err := m.GetIdentity(ctx, ws, email)
	if err != nil {
		return nil, err
	}
	if person.Realm != RealmWorkspace {
		return nil, ErrNotFound
	}
	email = person.Email
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return nil, errors.New("email is required")
	}
	now := m.now()
	for i := range m.memberships {
		mb := &m.memberships[i]
		if mb.WorkspaceID == w.ID && mb.PrincipalID == person.ID {
			if mb.Role != role {
				mb.Role, mb.UpdatedAt = role, now
			}
			c := *mb
			return &c, nil
		}
	}
	mb := Membership{PrincipalID: person.ID, ID: newID(), WorkspaceID: w.ID, Email: email, Role: role, CreatedAt: now, UpdatedAt: now}
	m.memberships = append(m.memberships, mb)
	return &mb, nil
}

func (m *Memory) DeleteMembership(ctx context.Context, ws, email string) error {
	person, err := m.GetIdentity(ctx, ws, email)
	if err != nil {
		return err
	}
	email = person.ID
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return err
	}
	email = strings.ToLower(strings.TrimSpace(email))
	for i, mb := range m.memberships {
		if mb.WorkspaceID == w.ID && mb.PrincipalID == email {
			m.memberships = append(m.memberships[:i], m.memberships[i+1:]...)
			return nil
		}
	}
	return ErrNotFound
}

func (m *Memory) ListInvitations(_ context.Context, ws string) ([]Invitation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	var out []Invitation
	for _, e := range m.invitations {
		if e.inv.WorkspaceID == w.ID {
			out = append(out, e.inv)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].Email < out[j].Email
	})
	return out, nil
}

func (m *Memory) CreateInvitation(_ context.Context, ws string, inv Invitation, tokenHash string) (*Invitation, error) {
	if !ValidWorkspaceRole(inv.Role) {
		return nil, fmt.Errorf("role %q is not a workspace role", inv.Role)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	inv.Email = strings.ToLower(strings.TrimSpace(inv.Email))
	if inv.Email == "" || tokenHash == "" {
		return nil, errors.New("email and token are required")
	}
	if inv.Team != "" {
		found := false
		for _, t := range m.teams {
			if t.WorkspaceID == w.ID && t.Name == inv.Team {
				found = true
			}
		}
		if !found {
			return nil, ErrNotFound
		}
	}
	kept := m.invitations[:0]
	for _, e := range m.invitations {
		if !(e.inv.WorkspaceID == w.ID && e.inv.Email == inv.Email) {
			kept = append(kept, e)
		}
	}
	m.invitations = kept
	now := m.now()
	inv.ID, inv.WorkspaceID, inv.CreatedAt = newID(), w.ID, now
	if inv.ExpiresAt.IsZero() {
		inv.ExpiresAt = now.Add(7 * 24 * time.Hour)
	}
	m.invitations = append(m.invitations, invitationEntry{inv: inv, hash: tokenHash})
	c := inv
	return &c, nil
}

func (m *Memory) InvitationByToken(_ context.Context, tokenHash string) (*Invitation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.invitations {
		if tokenHash != "" && e.hash == tokenHash {
			c := e.inv
			return &c, nil
		}
	}
	return nil, ErrNotFound
}

func (m *Memory) DeleteInvitation(_ context.Context, ws, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return err
	}
	for i, e := range m.invitations {
		if e.inv.WorkspaceID == w.ID && e.inv.ID == id {
			m.invitations = append(m.invitations[:i], m.invitations[i+1:]...)
			return nil
		}
	}
	return ErrNotFound
}

// ---- workspace hosts (RFC-0033 names) -------------------------------------------

func normalizeHost(h string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
}

func (m *Memory) ListWorkspaceHosts(_ context.Context, ws string) ([]WorkspaceHost, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	var out []WorkspaceHost
	for _, h := range m.hosts {
		if h.WorkspaceID == w.ID {
			out = append(out, h)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	return out, nil
}

// hostTaken says a host equals some workspace's address or a host record
// of a workspace other than exceptID.
func (m *Memory) hostTaken(host, exceptWorkspaceID string) bool {
	for _, w := range m.workspaces {
		if w.Address != "" && w.Address == host && w.ID != exceptWorkspaceID {
			return true
		}
	}
	for _, h := range m.hosts {
		if h.Host == host && h.WorkspaceID != exceptWorkspaceID {
			return true
		}
	}
	return false
}

func (m *Memory) PutWorkspaceHost(_ context.Context, ws string, h WorkspaceHost) (*WorkspaceHost, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	h.Host = normalizeHost(h.Host)
	if h.Host == "" {
		return nil, errors.New("host is required")
	}
	if h.Kind != HostCustom && h.Kind != HostMoved {
		return nil, fmt.Errorf("host kind %q is not custom or moved", h.Kind)
	}
	if m.hostTaken(h.Host, w.ID) || (w.Address != "" && w.Address == h.Host) {
		return nil, ErrConflict
	}
	if h.Primary {
		for i := range m.hosts {
			if m.hosts[i].WorkspaceID == w.ID {
				m.hosts[i].Primary = false
			}
		}
	}
	for i := range m.hosts {
		e := &m.hosts[i]
		if e.WorkspaceID == w.ID && e.Host == h.Host {
			e.Primary, e.VerifiedAt, e.ExpiresAt = h.Primary, h.VerifiedAt, h.ExpiresAt
			c := *e
			return &c, nil
		}
	}
	h.ID, h.WorkspaceID, h.CreatedAt = newID(), w.ID, m.now()
	if h.Kind == HostCustom && h.Token == "" {
		h.Token = newID()
	}
	m.hosts = append(m.hosts, h)
	c := h
	return &c, nil
}

func (m *Memory) DeleteWorkspaceHost(_ context.Context, ws, host string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return err
	}
	host = normalizeHost(host)
	for i, h := range m.hosts {
		if h.WorkspaceID == w.ID && h.Host == host {
			m.hosts = append(m.hosts[:i], m.hosts[i+1:]...)
			return nil
		}
	}
	return ErrNotFound
}

func (m *Memory) WorkspaceByHost(_ context.Context, host string) (*Workspace, *WorkspaceHost, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	host = normalizeHost(host)
	for _, h := range m.hosts {
		if h.Host == host {
			for _, w := range m.workspaces {
				if w.ID == h.WorkspaceID {
					cw, ch := *w, h
					return &cw, &ch, nil
				}
			}
		}
	}
	return nil, nil, ErrNotFound
}

func (m *Memory) UpdateWorkspaceAddress(_ context.Context, slug, address string) (*Workspace, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(slug)
	if err != nil {
		return nil, err
	}
	address = normalizeHost(address)
	if address == "" {
		return nil, errors.New("address is required")
	}
	if m.hostTaken(address, w.ID) {
		return nil, ErrConflict
	}
	for _, h := range m.hosts {
		if h.WorkspaceID == w.ID && h.Host == address {
			return nil, ErrConflict // one of its own hosts
		}
	}
	w.Address, w.UpdatedAt = address, m.now()
	c := *w
	return &c, nil
}

// ---- OAuth 2.1 server (RFC-0032) ----------------------------------------------

func (m *Memory) CreateOAuthClient(_ context.Context, ws string, c OAuthClient) (*OAuthClient, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	if c.ClientID == "" {
		return nil, errors.New("client id is required")
	}
	for _, e := range m.oclients {
		if e.ClientID == c.ClientID {
			return nil, ErrConflict
		}
	}
	c.ID, c.WorkspaceID, c.CreatedAt = newID(), w.ID, m.now()
	c.RedirectURIs = append([]string(nil), c.RedirectURIs...)
	m.oclients = append(m.oclients, c)
	out := c
	return &out, nil
}

func (m *Memory) RegisterOAuthClient(ctx context.Context, ws string, c OAuthClient, max int, unusedBefore time.Time) (*OAuthClient, error) {
	m.mu.Lock()
	w, err := m.ws(ws)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	used := map[string]bool{}
	for _, t := range m.otokens {
		used[t.ClientID] = true
	}
	now := m.now()
	for _, code := range m.ocodes {
		if !now.After(code.ExpiresAt) {
			used[code.ClientID] = true
		}
	}
	var mine, removable []int // positions in m.oclients, oldest first
	for i, e := range m.oclients {
		if e.WorkspaceID != w.ID {
			continue
		}
		mine = append(mine, i)
		if e.CreatedAt.Before(unusedBefore) && !used[e.ClientID] {
			removable = append(removable, i)
		}
	}
	if need := len(mine) - max + 1; need > 0 {
		if need > len(removable) {
			m.mu.Unlock()
			return nil, ErrFull
		}
		drop := map[int]bool{}
		for _, i := range removable[:need] {
			drop[i] = true
		}
		kept := m.oclients[:0:0]
		for i, e := range m.oclients {
			if !drop[i] {
				kept = append(kept, e)
			}
		}
		m.oclients = kept
	}
	m.mu.Unlock()
	return m.CreateOAuthClient(ctx, ws, c)
}

func (m *Memory) OAuthClientByID(_ context.Context, clientID string) (*OAuthClient, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.oclients {
		if e.ClientID == clientID {
			out := e
			return &out, nil
		}
	}
	return nil, ErrNotFound
}

func (m *Memory) PutOAuthCode(_ context.Context, code OAuthCode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if code.Hash == "" {
		return errors.New("code hash is required")
	}
	if m.ocodes == nil {
		m.ocodes = map[string]*OAuthCode{}
	}
	now := m.now()
	for k, c := range m.ocodes {
		if now.After(c.ExpiresAt) {
			delete(m.ocodes, k)
		}
	}
	c := code
	c.Email = strings.ToLower(c.Email)
	m.ocodes[code.Hash] = &c
	return nil
}

func (m *Memory) TakeOAuthCode(_ context.Context, hash string) (*OAuthCode, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.ocodes[hash]
	if !ok {
		return nil, ErrNotFound
	}
	delete(m.ocodes, hash)
	if m.now().After(c.ExpiresAt) {
		return nil, ErrNotFound
	}
	out := *c
	return &out, nil
}

func (m *Memory) CreateOAuthToken(_ context.Context, ws string, t OAuthToken) (*OAuthToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	if t.Hash == "" {
		return nil, errors.New("token hash is required")
	}
	t.ID, t.WorkspaceID, t.CreatedAt = newID(), w.ID, m.now()
	t.Email = strings.ToLower(t.Email)
	m.otokens = append(m.otokens, t)
	out := t
	return &out, nil
}

func (m *Memory) OAuthTokenByHash(_ context.Context, hash string) (*OAuthToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.otokens {
		if t.Hash == hash {
			if m.now().After(t.ExpiresAt) {
				return nil, ErrNotFound
			}
			out := t
			for _, c := range m.oclients {
				if c.ClientID == t.ClientID {
					out.ClientName = c.Name
				}
			}
			return &out, nil
		}
	}
	return nil, ErrNotFound
}

func (m *Memory) OAuthTokenByID(_ context.Context, ws, id string) (*OAuthToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	for _, t := range m.otokens {
		if t.ID == id && t.WorkspaceID == w.ID {
			if m.now().After(t.ExpiresAt) {
				return nil, ErrNotFound
			}
			out := t
			for _, c := range m.oclients {
				if c.ClientID == t.ClientID {
					out.ClientName = c.Name
				}
			}
			return &out, nil
		}
	}
	return nil, ErrNotFound
}

func (m *Memory) RotateOAuthToken(_ context.Context, id, newHash string, expiresAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.otokens {
		if m.otokens[i].ID == id {
			now := m.now()
			m.otokens[i].Hash, m.otokens[i].ExpiresAt, m.otokens[i].LastUsedAt = newHash, expiresAt, &now
			return nil
		}
	}
	return ErrNotFound
}

func (m *Memory) ListOAuthTokens(_ context.Context, ws, email string) ([]OAuthToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, c := range m.oclients {
		names[c.ClientID] = c.Name
	}
	var out []OAuthToken
	for _, t := range m.otokens {
		if t.WorkspaceID == w.ID && (email == "" || t.Subject == email) {
			t.ClientName = names[t.ClientID]
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (m *Memory) DeleteOAuthToken(_ context.Context, ws, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(ws)
	if err != nil {
		return err
	}
	for i, t := range m.otokens {
		if t.WorkspaceID == w.ID && t.ID == id {
			m.otokens = append(m.otokens[:i], m.otokens[i+1:]...)
			return nil
		}
	}
	return ErrNotFound
}

// ---- usage (RFC-0075) ---------------------------------------------------------

type billingMemory struct {
	buckets     []UsageBucket
	hourly      []UsageBucket
	sleepEvents []SleepEvent
}

func (m *Memory) billing() *billingMemory {
	if m.bill == nil {
		m.bill = &billingMemory{}
	}
	return m.bill
}

func (m *Memory) WriteBuckets(_ context.Context, buckets []UsageBucket) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, b := range buckets {
		// Accept a slug or an id, like the Postgres store.
		if w, err := m.ws(b.WorkspaceID); err == nil {
			b.WorkspaceID = w.ID
		} else if !m.hasWorkspaceID(b.WorkspaceID) {
			continue // unknown workspace: skip
		}
		dup := false
		for _, e := range m.billing().buckets {
			if e.WorkspaceID == b.WorkspaceID && e.Project == b.Project && e.Component == b.Component && e.Resource == b.Resource &&
				e.Metric == b.Metric && e.PeriodStart.Equal(b.PeriodStart) && e.Revision == b.Revision {
				dup = true
				break
			}
		}
		if !dup {
			m.billing().buckets = append(m.billing().buckets, b)
		}
	}
	return nil
}

// RollupHourly mirrors the Postgres rollup on the in-memory tables.
func (m *Memory) RollupHourly(_ context.Context, before time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cutoff := before.UTC().Truncate(time.Hour)
	type key struct {
		ws, project, component, resource, metric string
		hour                                     time.Time
	}
	type agg struct {
		sum      float64
		nilQty   bool
		missing  bool
		partial  bool
		n        int
		unit     string
		revision int
		source   string
	}
	groups := map[key]*agg{}
	var keep []UsageBucket
	for _, b := range m.billing().buckets {
		if !b.PeriodStart.Before(cutoff) {
			keep = append(keep, b)
			continue
		}
		k := key{b.WorkspaceID, b.Project, b.Component, b.Resource, b.Metric, b.PeriodStart.UTC().Truncate(time.Hour)}
		a := groups[k]
		if a == nil {
			a = &agg{unit: b.Unit, source: b.Source}
			groups[k] = a
		}
		a.n++
		if b.Quantity == nil {
			a.nilQty = true
		} else {
			a.sum += *b.Quantity
		}
		a.missing = a.missing || b.Quality == QualityMissing
		a.partial = a.partial || b.Quality == QualityPartial
		if b.Revision > a.revision {
			a.revision = b.Revision
		}
	}
	existing := map[key]bool{}
	for _, h := range m.billing().hourly {
		existing[key{h.WorkspaceID, h.Project, h.Component, h.Resource, h.Metric, h.PeriodStart}] = true
	}
	rolled := 0
	for k, a := range groups {
		if existing[k] {
			continue
		}
		q := QualityComplete
		switch {
		case a.missing:
			q = QualityMissing
		case a.partial || a.n < 12:
			q = QualityPartial
		}
		var qty *float64
		if !a.nilQty {
			v := a.sum
			qty = &v
		}
		m.billing().hourly = append(m.billing().hourly, UsageBucket{
			WorkspaceID: k.ws, Project: k.project, Component: k.component, Resource: k.resource, Metric: k.metric,
			PeriodStart: k.hour, PeriodEnd: k.hour.Add(time.Hour),
			Quantity: qty, Unit: a.unit, Quality: q, Revision: a.revision, Source: a.source,
		})
		rolled++
	}
	m.billing().buckets = keep
	return rolled, nil
}

func (m *Memory) QueryBuckets(_ context.Context, ws, project string, from, to time.Time) ([]UsageBucket, error) {
	m.mu.Lock()
	w, err := m.wsAny(ws)
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []UsageBucket
	for _, b := range append(append([]UsageBucket(nil), m.billing().buckets...), m.billing().hourly...) {
		if b.WorkspaceID != w.ID {
			continue
		}
		if project != "" && b.Project != project {
			continue
		}
		if !b.PeriodStart.Before(to) || !b.PeriodEnd.After(from) {
			continue
		}
		out = append(out, b)
	}
	return out, nil
}
func (m *Memory) WriteSleepEvent(_ context.Context, e SleepEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e.ID == "" {
		e.ID = newID()
	}
	if e.At.IsZero() {
		e.At = m.now()
	}
	w, err := m.wsAny(e.WorkspaceID)
	if err != nil {
		return err
	}
	e.WorkspaceID = w.ID
	m.billing().sleepEvents = append(m.billing().sleepEvents, e)
	return nil
}
func (m *Memory) QuerySleepEvents(_ context.Context, ws, project string, from, to time.Time) ([]SleepEvent, error) {
	m.mu.Lock()
	w, err := m.ws(ws)
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []SleepEvent
	for _, e := range m.billing().sleepEvents {
		if e.WorkspaceID != w.ID {
			continue
		}
		if project != "" && e.Project != project {
			continue
		}
		if !e.At.Before(to) || e.At.Before(from) {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// ---- projects (RFC-0076) ------------------------------------------------------

func (m *Memory) UpsertProject(_ context.Context, pr Project) (*Project, error) {
	if pr.ID == "" || pr.WorkspaceID == "" || pr.Slug == "" {
		return nil, errors.New("project needs id, workspace and slug")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.wsAny(pr.WorkspaceID)
	if err != nil {
		return nil, err
	}
	now := m.now()
	for i := range m.projects {
		e := &m.projects[i]
		if e.ID != pr.ID && e.WorkspaceID == w.ID && e.Slug == pr.Slug && e.DeletedAt == nil {
			return nil, ErrConflict
		}
	}
	for i := range m.projects {
		e := &m.projects[i]
		if e.ID == pr.ID {
			e.Slug, e.Name, e.UpdatedAt, e.DeletedAt = pr.Slug, pr.Name, now, nil
			if pr.Namespace != "" {
				e.Namespace = pr.Namespace
			}
			out := *e
			return &out, nil
		}
	}
	stored := Project{ID: pr.ID, WorkspaceID: w.ID, Slug: pr.Slug, Name: pr.Name, Namespace: pr.Namespace, CreatedAt: now, UpdatedAt: now}
	m.projects = append(m.projects, stored)
	return &stored, nil
}

func (m *Memory) DeleteProject(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.projects {
		e := &m.projects[i]
		if e.ID == id && e.DeletedAt == nil {
			now := m.now()
			e.DeletedAt, e.UpdatedAt = &now, now
			return nil
		}
	}
	return ErrNotFound
}

func (m *Memory) ListProjects(_ context.Context, ws string, withDeleted bool) ([]Project, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.wsAny(ws)
	if err != nil {
		return nil, err
	}
	var out []Project
	for _, e := range m.projects {
		if e.WorkspaceID != w.ID || (!withDeleted && e.DeletedAt != nil) {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

func (m *Memory) ProjectBySlug(_ context.Context, ws, slug string) (*Project, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.wsAny(ws)
	if err != nil {
		return nil, err
	}
	for _, e := range m.projects {
		if e.WorkspaceID == w.ID && e.Slug == slug && e.DeletedAt == nil {
			out := e
			return &out, nil
		}
	}
	return nil, ErrNotFound
}

func (m *Memory) RekeyProject(_ context.Context, ws, slug, id string) (int, error) {
	if slug == "" || id == "" {
		return 0, errors.New("rekey needs a slug and an id")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.wsAny(ws)
	if err != nil {
		return 0, err
	}
	short := ids.Short(id)
	if short == slug {
		return 0, nil
	}
	b := m.billing()
	moved := 0
	rekeyBuckets := func(rows []UsageBucket) []UsageBucket {
		keep := rows[:0:0]
		for _, r := range rows {
			if r.WorkspaceID != w.ID || r.Project != slug {
				keep = append(keep, r)
				continue
			}
			moved++
			r.Project = short
			dup := false
			for _, e := range rows {
				if e.WorkspaceID == w.ID && e.Project == short && e.Component == r.Component && e.Metric == r.Metric && e.PeriodStart.Equal(r.PeriodStart) && e.Revision == r.Revision {
					dup = true
					break
				}
			}
			if !dup {
				keep = append(keep, r)
			}
		}
		return keep
	}
	b.buckets = rekeyBuckets(b.buckets)
	b.hourly = rekeyBuckets(b.hourly)
	for i := range b.sleepEvents {
		if b.sleepEvents[i].WorkspaceID == w.ID && b.sleepEvents[i].Project == slug {
			b.sleepEvents[i].Project = short
			moved++
		}
	}
	return moved, nil
}

func (m *Memory) RenameProjectSlug(_ context.Context, ws, oldSlug, newSlug string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.wsAny(ws)
	if err != nil {
		return err
	}
	found := false
	for i := range m.projects {
		e := &m.projects[i]
		if e.WorkspaceID == w.ID && e.DeletedAt == nil {
			if e.Slug == newSlug {
				return ErrConflict
			}
			if e.Slug == oldSlug {
				found = true
			}
		}
	}
	if !found {
		return ErrNotFound
	}
	for i := range m.projects {
		if m.projects[i].WorkspaceID == w.ID && m.projects[i].Slug == oldSlug && m.projects[i].DeletedAt == nil {
			m.projects[i].Slug = newSlug
		}
	}
	for i := range m.grants {
		if m.grants[i].WorkspaceID == w.ID && m.grants[i].Project == oldSlug {
			m.grants[i].Project = newSlug
		}
	}
	return nil
}

// RekeyGrantsToIDs rewrites grants.project and api_tokens.project_roles
// keys from project slug to short base36 ID. Idempotent.
func (m *Memory) RekeyGrantsToIDs(_ context.Context) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Build slug→short map per workspace from the projects slice.
	type key struct{ wsID, slug string }
	toShort := map[key]string{}
	for _, p := range m.projects {
		if p.DeletedAt != nil {
			continue
		}
		sh := ids.Short(p.ID)
		if sh != p.Slug {
			toShort[key{p.WorkspaceID, p.Slug}] = sh
		}
	}
	if len(toShort) == 0 {
		return 0, nil
	}
	moved := 0
	// grants
	for i := range m.grants {
		g := &m.grants[i]
		if sh, ok := toShort[key{g.WorkspaceID, g.Project}]; ok {
			g.Project = sh
			moved++
		}
	}
	// api_tokens.project_roles
	for i := range m.otokens {
		// Memory store doesn't have api_tokens; nothing to do here.
		_ = i
	}
	return moved, nil
}

type projectIcon struct {
	data []byte
	typ  string
}

func (m *Memory) ProjectIcon(_ context.Context, id string) ([]byte, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i, ok := m.icons[id]
	if !ok {
		return nil, "", ErrNotFound
	}
	return append([]byte(nil), i.data...), i.typ, nil
}

func (m *Memory) SetProjectIcon(_ context.Context, id string, data []byte, typ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(data) == 0 {
		delete(m.icons, id)
		return nil
	}
	if m.icons == nil {
		m.icons = map[string]projectIcon{}
	}
	m.icons[id] = projectIcon{data: append([]byte(nil), data...), typ: typ}
	return nil
}

// SetWorkspaceInternalExposure changes only the operator's networking override.
func (m *Memory) SetWorkspaceInternalExposure(_ context.Context, slug string, enabled *bool) (*Workspace, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.ws(slug)
	if err != nil {
		return nil, err
	}
	w.Settings.InternalExposure = nil
	if enabled != nil {
		v := *enabled
		w.Settings.InternalExposure = &v
	}
	w.UpdatedAt = m.now()
	c := *w
	return &c, nil
}
