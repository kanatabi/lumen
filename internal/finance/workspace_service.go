package finance

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kanatabi/lumen/internal/identity"
	"github.com/kanatabi/lumen/internal/scopes"
)

// The workspace service: validation, identity hydration, role/scope
// projection and the last-admin rules live here; the store owns SQL.

func (s *Service) storeReady() error {
	if s == nil || s.store == nil || s.store.pool == nil {
		return ErrUnavailable
	}
	return nil
}

// requireManageScope is the service-side half of the admin door: the route
// already requires finance:workspace.manage, but direct service callers
// (tests, a future worker) must not bypass the estate grant. The workspace
// role is checked separately, under the row lock.
func (s *Service) requireManageScope(principal Principal) error {
	if !principal.HasScope(scopes.FinanceWorkspaceManage) {
		return ErrForbidden
	}
	return nil
}

// ListWorkspaces returns the caller's live memberships with the effective
// permissions of each role.
func (s *Service) ListWorkspaces(ctx context.Context, principal Principal) ([]Workspace, error) {
	if err := s.storeReady(); err != nil {
		return nil, err
	}
	list, err := s.store.ListWorkspaces(ctx, principal.ID)
	if err != nil {
		return nil, err
	}
	for i := range list {
		list[i].Permissions = EffectivePermissions(principal, list[i].Role)
	}
	return list, nil
}

// GetWorkspace resolves one membership.
func (s *Service) GetWorkspace(ctx context.Context, principal Principal, workspaceID string) (Workspace, error) {
	if err := s.storeReady(); err != nil {
		return Workspace{}, err
	}
	w, err := s.store.GetWorkspace(ctx, workspaceID, principal.ID)
	if err != nil {
		return Workspace{}, err
	}
	w.Permissions = EffectivePermissions(principal, w.Role)
	return w, nil
}

// CreateWorkspace requires the workspace-manage scope (there is no existing
// workspace role to intersect with) and makes the creator its first admin.
func (s *Service) CreateWorkspace(ctx context.Context, principal Principal, name, currency, timezone string) (Workspace, error) {
	if err := s.storeReady(); err != nil {
		return Workspace{}, err
	}
	if err := s.requireManageScope(principal); err != nil {
		return Workspace{}, err
	}
	name, err := normalizeWorkspaceName(name)
	if err != nil {
		return Workspace{}, err
	}
	currency, err = normalizeCurrency(currency, DefaultCurrency)
	if err != nil {
		return Workspace{}, err
	}
	timezone, err = normalizeTimezone(timezone, "Asia/Jakarta")
	if err != nil {
		return Workspace{}, err
	}
	w, err := s.store.CreateWorkspace(ctx, name, currency, timezone, principal.ID)
	if err != nil {
		return Workspace{}, err
	}
	w.Permissions = EffectivePermissions(principal, w.Role)
	return w, nil
}

// UpdateWorkspace applies a validated PATCH with optimistic concurrency.
// The store re-checks the admin role under the workspace lock.
func (s *Service) UpdateWorkspace(ctx context.Context, principal Principal, workspaceID string, patch WorkspacePatch, expectedVersion int) (Workspace, error) {
	if err := s.storeReady(); err != nil {
		return Workspace{}, err
	}
	if err := s.requireManageScope(principal); err != nil {
		return Workspace{}, err
	}
	if expectedVersion <= 0 {
		return Workspace{}, fmt.Errorf("%w: expectedVersion (or If-Match) is required", ErrInvalid)
	}
	current, err := s.store.GetWorkspace(ctx, workspaceID, principal.ID)
	if err != nil {
		return Workspace{}, err
	}
	if current.Role != "admin" {
		return Workspace{}, ErrForbidden
	}
	name, currency, timezone := current.Name, current.DefaultCurrency, current.Timezone
	if patch.Name != nil {
		name, err = normalizeWorkspaceName(*patch.Name)
		if err != nil {
			return Workspace{}, err
		}
	}
	if patch.DefaultCurrency != nil {
		currency, err = normalizeCurrency(*patch.DefaultCurrency, current.DefaultCurrency)
		if err != nil {
			return Workspace{}, err
		}
	}
	if patch.Timezone != nil {
		timezone, err = normalizeTimezone(*patch.Timezone, current.Timezone)
		if err != nil {
			return Workspace{}, err
		}
	}
	w, err := s.store.UpdateWorkspace(ctx, workspaceID, principal.ID, name, currency, timezone, expectedVersion)
	if err != nil {
		return Workspace{}, err
	}
	w.Permissions = EffectivePermissions(principal, w.Role)
	return w, nil
}

// ArchiveWorkspace hides the workspace from every live read.
func (s *Service) ArchiveWorkspace(ctx context.Context, principal Principal, workspaceID string) error {
	if err := s.storeReady(); err != nil {
		return err
	}
	if err := s.requireManageScope(principal); err != nil {
		return err
	}
	return s.store.ArchiveWorkspace(ctx, workspaceID, principal.ID)
}

// ListMembers hydrates names through the identity door. A missing identity
// (a deleted account) is repaired in the same request: orphan memberships
// and invites are removed, an adminless workspace promotes its earliest
// member, and a memberless workspace is archived.
func (s *Service) ListMembers(ctx context.Context, principal Principal, workspaceID string) ([]Member, error) {
	members, err := s.listMembers(ctx, principal, workspaceID)
	if err != nil {
		return nil, err
	}
	if len(members) == 0 || s.people == nil {
		return members, nil
	}
	ids := make([]string, 0, len(members))
	for _, m := range members {
		ids = append(ids, m.UserID)
	}
	people, err := s.peopleByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	missing := []string{}
	for i := range members {
		if person, ok := people[members[i].UserID]; ok {
			members[i].Username = person.Username
			members[i].Name = person.Name
		} else {
			missing = append(missing, members[i].UserID)
		}
	}
	// A wholesale empty answer is a directory fault, not "everyone was
	// deleted": refuse to return a roster of blanks (and never run the
	// destructive repair on that answer).
	if len(missing) > 0 {
		if len(people) == 0 {
			return nil, identity.ErrUnavailable
		}
		if err := s.store.RepairMissingMembers(ctx, workspaceID, missing); err != nil {
			return nil, err
		}
		return s.listMembers(ctx, principal, workspaceID)
	}
	return members, nil
}

func (s *Service) listMembers(ctx context.Context, principal Principal, workspaceID string) ([]Member, error) {
	if err := s.storeReady(); err != nil {
		return nil, err
	}
	// The roster query joins the caller's membership: zero rows is the one
	// 404 (an empty roster cannot exist while the caller is a member).
	return s.store.ListMembers(ctx, workspaceID, principal.ID)
}

// SearchInvitees is the workspace-admin typeahead: username/display-name
// prefixes or an exact email through the identity door, minus existing
// members. Email never crosses this seam.
func (s *Service) SearchInvitees(ctx context.Context, principal Principal, workspaceID, query string, limit int) ([]identity.Person, error) {
	if err := s.storeReady(); err != nil {
		return nil, err
	}
	if err := s.requireManageScope(principal); err != nil {
		return nil, err
	}
	workspace, err := s.store.GetWorkspace(ctx, workspaceID, principal.ID)
	if err != nil {
		return nil, err
	}
	if workspace.Role != "admin" {
		return nil, ErrForbidden
	}
	if s.people == nil {
		return nil, ErrUnavailable
	}
	term := strings.TrimPrefix(strings.TrimSpace(query), "@")
	if term == "" {
		return []identity.Person{}, nil
	}
	if limit <= 0 || limit > 20 {
		limit = 8
	}
	people, err := s.people.SearchPeople(ctx, term, limit)
	if err != nil {
		return nil, err
	}
	members, err := s.store.ListMembers(ctx, workspaceID, principal.ID)
	if err != nil {
		return nil, err
	}
	member := make(map[string]bool, len(members))
	for _, m := range members {
		member[m.UserID] = true
	}
	out := make([]identity.Person, 0, len(people))
	for _, person := range people {
		if member[person.ID] {
			continue
		}
		out = append(out, person)
	}
	return out, nil
}

// CreateInvite resolves the username through the identity door and upserts
// the one pending invitation. A mistyped username is a 400 (caller copy),
// not a 404 (hidden resource).
func (s *Service) CreateInvite(ctx context.Context, principal Principal, workspaceID, username, role string) (Invite, bool, error) {
	if err := s.storeReady(); err != nil {
		return Invite{}, false, err
	}
	if err := s.requireManageScope(principal); err != nil {
		return Invite{}, false, err
	}
	workspace, err := s.store.GetWorkspace(ctx, workspaceID, principal.ID)
	if err != nil {
		return Invite{}, false, err
	}
	if workspace.Role != "admin" {
		return Invite{}, false, ErrForbidden
	}
	trimmed := strings.TrimPrefix(strings.TrimSpace(username), "@")
	if trimmed == "" {
		return Invite{}, false, fmt.Errorf("%w: username is required", ErrInvalid)
	}
	role = strings.TrimSpace(role)
	if role == "" {
		role = "member"
	}
	if role != "admin" && role != "member" {
		return Invite{}, false, fmt.Errorf("%w: role must be admin or member", ErrInvalid)
	}
	if s.people == nil {
		return Invite{}, false, fmt.Errorf("%w: identity directory unavailable", ErrUnavailable)
	}
	inviteeID, err := s.people.IDByUsername(ctx, trimmed)
	if err != nil {
		if errors.Is(err, identity.ErrNotFound) {
			return Invite{}, false, fmt.Errorf("%w: unknown username %q", ErrInvalid, trimmed)
		}
		return Invite{}, false, err
	}
	inv, created, err := s.store.CreateInvite(ctx, workspaceID, principal.ID, inviteeID, role, time.Now().Add(inviteTTL))
	if err != nil {
		return Invite{}, false, err
	}
	inv = s.hydrateInvite(ctx, inv)
	return inv, created, nil
}

// ListInvites returns the caller's pending inbox with inviter labels.
func (s *Service) ListInvites(ctx context.Context, principal Principal) ([]Invite, error) {
	if err := s.storeReady(); err != nil {
		return nil, err
	}
	invites, err := s.store.ListInvitesFor(ctx, principal.ID)
	if err != nil {
		return nil, err
	}
	return s.hydrateInvites(ctx, invites)
}

// AcceptInvite consumes the invitation and joins the workspace.
func (s *Service) AcceptInvite(ctx context.Context, principal Principal, inviteID string) (Invite, error) {
	if err := s.storeReady(); err != nil {
		return Invite{}, err
	}
	inv, err := s.store.AcceptInvite(ctx, inviteID, principal.ID)
	if err != nil {
		return Invite{}, err
	}
	return s.hydrateInvite(ctx, inv), nil
}

// DeclineInvite consumes the caller's invitation.
func (s *Service) DeclineInvite(ctx context.Context, principal Principal, inviteID string) error {
	if err := s.storeReady(); err != nil {
		return err
	}
	return s.store.DeclineInvite(ctx, inviteID, principal.ID)
}

// RevokeInvite lets a workspace admin cancel a pending invitation.
func (s *Service) RevokeInvite(ctx context.Context, principal Principal, workspaceID, inviteID string) error {
	if err := s.storeReady(); err != nil {
		return err
	}
	if err := s.requireManageScope(principal); err != nil {
		return err
	}
	return s.store.RevokeInvite(ctx, workspaceID, inviteID, principal.ID)
}

// SetMemberRole promotes/demotes with the last-admin guard.
func (s *Service) SetMemberRole(ctx context.Context, principal Principal, workspaceID, targetID, role string) (Member, error) {
	if err := s.storeReady(); err != nil {
		return Member{}, err
	}
	if err := s.requireManageScope(principal); err != nil {
		return Member{}, err
	}
	role = strings.TrimSpace(role)
	if role != "admin" && role != "member" {
		return Member{}, fmt.Errorf("%w: role must be admin or member", ErrInvalid)
	}
	m, err := s.store.SetMemberRole(ctx, workspaceID, targetID, principal.ID, role)
	if err != nil {
		return Member{}, err
	}
	return s.hydrateMember(ctx, m), nil
}

// RemoveMember deletes a membership; the last admin cannot leave.
func (s *Service) RemoveMember(ctx context.Context, principal Principal, workspaceID, targetID string) error {
	if err := s.storeReady(); err != nil {
		return err
	}
	if err := s.requireManageScope(principal); err != nil {
		return err
	}
	return s.store.RemoveMember(ctx, workspaceID, targetID, principal.ID)
}

// ---- identity hydration: roster/inbox reads are STRICT (an unreachable or
// wholesale-empty directory is 503, never a list of blanks); write responses
// hydrate labels best-effort because the mutation is already committed. ----

// maxIdentityBatch is the admin identity door's per-request cap
// (internal/api/admin/identity.go). Chunking keeps a 201-member workspace
// from turning a roster read into a 503.
const maxIdentityBatch = 200

func (s *Service) peopleByIDs(ctx context.Context, ids []string) (map[string]identity.Person, error) {
	if s.people == nil {
		return map[string]identity.Person{}, nil
	}
	out := make(map[string]identity.Person, len(ids))
	for start := 0; start < len(ids); start += maxIdentityBatch {
		end := start + maxIdentityBatch
		if end > len(ids) {
			end = len(ids)
		}
		people, err := s.people.PeopleByIDs(ctx, ids[start:end])
		if err != nil {
			return nil, err
		}
		for id, person := range people {
			out[id] = person
		}
	}
	return out, nil
}

func (s *Service) hydrateMember(ctx context.Context, m Member) Member {
	if s.people == nil {
		return m
	}
	people, err := s.people.PeopleByIDs(ctx, []string{m.UserID})
	if err != nil {
		return m
	}
	if person, ok := people[m.UserID]; ok {
		m.Username = person.Username
		m.Name = person.Name
	}
	return m
}

func (s *Service) hydrateInvite(ctx context.Context, inv Invite) Invite {
	if s.people == nil || inv.InviterID == "" {
		return inv
	}
	people, err := s.people.PeopleByIDs(ctx, []string{inv.InviterID})
	if err != nil {
		return inv
	}
	if person, ok := people[inv.InviterID]; ok {
		inv.InviterName = person.Name
		if inv.InviterName == "" {
			inv.InviterName = person.Username
		}
	}
	return inv
}

func (s *Service) hydrateInvites(ctx context.Context, invites []Invite) ([]Invite, error) {
	if s.people == nil || len(invites) == 0 {
		return invites, nil
	}
	ids := make([]string, 0, len(invites))
	for _, inv := range invites {
		ids = append(ids, inv.InviterID)
	}
	people, err := s.peopleByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i := range invites {
		if person, ok := people[invites[i].InviterID]; ok {
			invites[i].InviterName = person.Name
			if invites[i].InviterName == "" {
				invites[i].InviterName = person.Username
			}
		}
	}
	return invites, nil
}
