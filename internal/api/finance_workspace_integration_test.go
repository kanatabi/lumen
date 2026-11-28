// finance_workspace_integration_test.go — the M1 workspace/member/invite
// lifecycle against real Postgres. The HTTP layer is covered by the handler
// tests; this proves the store + service invariants: membership is the
// authorization key, the last admin cannot leave, invites expire once, and
// identity hydration/repair never leaks a deleted account as a ghost admin.
package api_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/kanatabi/lumen/internal/finance"
	"github.com/kanatabi/lumen/internal/identity"
	"github.com/kanatabi/lumen/internal/role"
	"github.com/kanatabi/lumen/internal/scopes"
	"github.com/kanatabi/lumen/internal/store"
)

type financeDirectory struct {
	byName map[string]identity.Person
	byID   map[string]identity.Person
	err    error
}

func newFinanceDirectory() *financeDirectory {
	people := []identity.Person{
		{ID: "11111111-1111-1111-1111-111111111111", Username: "alice", Name: "Alice"},
		{ID: "22222222-2222-2222-2222-222222222222", Username: "bob", Name: "Bob"},
		{ID: "33333333-3333-3333-3333-333333333333", Username: "carol", Name: "Carol"},
	}
	d := &financeDirectory{
		byName: make(map[string]identity.Person, len(people)),
		byID:   make(map[string]identity.Person, len(people)),
	}
	for _, p := range people {
		d.byName[p.Username] = p
		d.byID[p.ID] = p
	}
	return d
}

func (d *financeDirectory) IDByUsername(_ context.Context, username string) (string, error) {
	if d.err != nil {
		return "", d.err
	}
	p, ok := d.byName[username]
	if !ok {
		return "", identity.ErrNotFound
	}
	return p.ID, nil
}

func (d *financeDirectory) PeopleByIDs(_ context.Context, ids []string) (map[string]identity.Person, error) {
	if d.err != nil {
		return nil, d.err
	}
	out := make(map[string]identity.Person, len(ids))
	for _, id := range ids {
		if p, ok := d.byID[id]; ok {
			out[id] = p
		}
	}
	return out, nil
}

func (d *financeDirectory) SearchPeople(context.Context, string, int) ([]identity.Person, error) {
	return nil, d.err
}

func TestFinanceWorkspaceLifecycle(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financeworkspace")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}

	const (
		aliceID = "11111111-1111-1111-1111-111111111111"
		bobID   = "22222222-2222-2222-2222-222222222222"
		carolID = "33333333-3333-3333-3333-333333333333"
	)
	directory := newFinanceDirectory()
	svc := finance.NewService(finance.NewStore(pool), directory)
	alice := finance.Principal{ID: aliceID, Username: "alice",
		Scopes: []string{scopes.FinanceRead, scopes.FinanceWorkspaceManage}}
	bob := finance.Principal{ID: bobID, Username: "bob",
		Scopes: []string{scopes.FinanceRead, scopes.FinanceWorkspaceManage}}
	bobReadOnly := finance.Principal{ID: bobID, Username: "bob",
		Scopes: []string{scopes.FinanceRead}}
	carol := finance.Principal{ID: carolID, Username: "carol",
		Scopes: []string{scopes.FinanceRead}}
	carolManage := finance.Principal{ID: carolID, Username: "carol",
		Scopes: []string{scopes.FinanceRead, scopes.FinanceWorkspaceManage}}

	// Creation needs the manage scope and makes the creator the first admin.
	_, err := svc.CreateWorkspace(ctx, finance.Principal{ID: carolID, Scopes: []string{scopes.FinanceRead}},
		"Nope", "", "")
	if !errors.Is(err, finance.ErrForbidden) {
		t.Fatalf("create without manage = %v, want ErrForbidden", err)
	}
	workspace, err := svc.CreateWorkspace(ctx, alice, "  Family  ", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if workspace.Name != "Family" || workspace.Role != "admin" || !workspace.Permissions.WorkspaceManage {
		t.Fatalf("created workspace = %+v", workspace)
	}

	// Bob is not a member until he accepts.
	if list, err := svc.ListWorkspaces(ctx, bob); err != nil || len(list) != 0 {
		t.Fatalf("bob before invite: %v %v", list, err)
	}
	invite, created, err := svc.CreateInvite(ctx, alice, workspace.ID, "@bob", "")
	if err != nil || !created {
		t.Fatalf("invite bob: created=%v err=%v", created, err)
	}
	inviteAgain, created, err := svc.CreateInvite(ctx, alice, workspace.ID, "bob", "member")
	if err != nil || created || inviteAgain.ID != invite.ID {
		t.Fatalf("re-invite must upsert the same row: created=%v id=%s err=%v", created, inviteAgain.ID, err)
	}

	inbox, err := svc.ListInvites(ctx, bob)
	if err != nil || len(inbox) != 1 || inbox[0].WorkspaceName != "Family" || inbox[0].InviterName != "Alice" {
		t.Fatalf("bob inbox = %+v, %v", inbox, err)
	}
	if _, err := svc.AcceptInvite(ctx, bob, invite.ID); err != nil {
		t.Fatal(err)
	}
	// A second accept is a plain 404 (the row is consumed).
	if _, err := svc.AcceptInvite(ctx, bob, invite.ID); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("second accept = %v, want ErrNotFound", err)
	}
	// Bob is a member now, but not an admin: the manage verb is forbidden.
	// The role check runs before the username lookup, so an unknown handle
	// cannot turn a 403 into a 400 (or probe the directory).
	if _, _, err := svc.CreateInvite(ctx, bob, workspace.ID, "nobody", "member"); !errors.Is(err, finance.ErrForbidden) {
		t.Fatalf("non-admin invite = %v, want ErrForbidden", err)
	}
	// A manage-scoped NON-member gets the one 404 before the identity door.
	if _, _, err := svc.CreateInvite(ctx, carolManage, workspace.ID, "nobody", "member"); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("non-member invite = %v, want ErrNotFound", err)
	}
	if _, err := svc.GetWorkspace(ctx, carolManage, workspace.ID); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("non-member get = %v, want ErrNotFound", err)
	}
	if _, err := svc.UpdateWorkspace(ctx, carolManage, workspace.ID,
		finance.WorkspacePatch{}, 1); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("non-member update = %v, want ErrNotFound", err)
	}
	if err := svc.ArchiveWorkspace(ctx, carolManage, workspace.ID); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("non-member archive = %v, want ErrNotFound", err)
	}
	if _, err := svc.SetMemberRole(ctx, carolManage, workspace.ID, aliceID, "member"); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("non-member role = %v, want ErrNotFound", err)
	}
	if err := svc.RemoveMember(ctx, carolManage, workspace.ID, aliceID); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("non-member remove = %v, want ErrNotFound", err)
	}
	if err := svc.RevokeInvite(ctx, carolManage, workspace.ID, "00000000-0000-0000-0000-000000000000"); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("non-member revoke = %v, want ErrNotFound", err)
	}

	members, err := svc.ListMembers(ctx, alice, workspace.ID)
	if err != nil || len(members) != 2 {
		t.Fatalf("members = %+v, %v", members, err)
	}
	names := map[string]string{}
	for _, m := range members {
		names[m.UserID] = m.Name
	}
	if names[aliceID] != "Alice" || names[bobID] != "Bob" {
		t.Fatalf("hydrated names = %+v", names)
	}
	if _, err := svc.ListMembers(ctx, carol, workspace.ID); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("non-member roster = %v, want ErrNotFound", err)
	}

	// Promote Bob, then Alice may step down; the last admin cannot leave.
	if _, err := svc.SetMemberRole(ctx, alice, workspace.ID, bobID, "admin"); err != nil {
		t.Fatal(err)
	}
	// An admin WITHOUT the manage scope is still refused (scope ∩ role).
	if _, err := svc.SetMemberRole(ctx, bobReadOnly, workspace.ID, aliceID, "member"); !errors.Is(err, finance.ErrForbidden) {
		t.Fatalf("scope-less admin = %v, want ErrForbidden", err)
	}
	// An admin WITH the manage scope but an unknown handle gets the 400 copy.
	if _, _, err := svc.CreateInvite(ctx, bob, workspace.ID, "nobody", "member"); !errors.Is(err, finance.ErrInvalid) {
		t.Fatalf("unknown invitee = %v, want ErrInvalid", err)
	}
	if _, err := svc.SetMemberRole(ctx, alice, workspace.ID, aliceID, "member"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetMemberRole(ctx, bob, workspace.ID, bobID, "member"); !errors.Is(err, finance.ErrConflict) {
		t.Fatalf("last-admin demotion = %v, want ErrConflict", err)
	}
	if err := svc.RemoveMember(ctx, bob, workspace.ID, bobID); !errors.Is(err, finance.ErrConflict) {
		t.Fatalf("last-admin removal = %v, want ErrConflict", err)
	}
	if err := svc.RemoveMember(ctx, bob, workspace.ID, aliceID); err != nil {
		t.Fatal(err)
	}

	// Versioned update: the second write on version 1 must 409 with the
	// current version, never overwrite blindly.
	current, err := svc.GetWorkspace(ctx, bob, workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	name := "Family Home"
	updated, err := svc.UpdateWorkspace(ctx, bob, workspace.ID,
		finance.WorkspacePatch{Name: &name}, current.Version)
	if err != nil || updated.Version != current.Version+1 {
		t.Fatalf("update = %+v, %v", updated, err)
	}
	_, err = svc.UpdateWorkspace(ctx, bob, workspace.ID,
		finance.WorkspacePatch{Name: &name}, current.Version)
	var conflict finance.ErrVersionConflict
	if !errors.As(err, &conflict) || conflict.Current != updated.Version {
		t.Fatalf("stale update = %v, want ErrVersionConflict{Current:%d}", err, updated.Version)
	}

	// The identity directory is a hard dependency for hydration: an outage
	// is an error, never a roster of blanks.
	pending, _, err := svc.CreateInvite(ctx, bob, workspace.ID, "carol", "member")
	if err != nil {
		t.Fatal(err)
	}
	directory.err = identity.ErrUnavailable
	if _, err := svc.ListMembers(ctx, bob, workspace.ID); !errors.Is(err, identity.ErrUnavailable) {
		t.Fatalf("roster directory outage = %v, want ErrUnavailable", err)
	}
	if _, err := svc.ListInvites(ctx, carol); !errors.Is(err, identity.ErrUnavailable) {
		t.Fatalf("inbox directory outage = %v, want ErrUnavailable", err)
	}
	directory.err = nil
	// Revoke is admin-only and removes the pending row from the inbox.
	if err := svc.RevokeInvite(ctx, bob, workspace.ID, pending.ID); err != nil {
		t.Fatal(err)
	}
	if inbox, err := svc.ListInvites(ctx, carol); err != nil || len(inbox) != 0 {
		t.Fatalf("revoked invite still in inbox: %+v, %v", inbox, err)
	}
	// Decline consumes the invitee's own row; a second decline is 404.
	toDecline, _, err := svc.CreateInvite(ctx, bob, workspace.ID, "carol", "member")
	if err != nil {
		t.Fatal(err)
	}
	carolManage2 := finance.Principal{ID: carolID, Scopes: []string{scopes.FinanceRead}}
	if err := svc.DeclineInvite(ctx, carolManage2, toDecline.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeclineInvite(ctx, carolManage2, toDecline.ID); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("second decline = %v, want ErrNotFound", err)
	}

	// Invites expire once: the row is consumed, the retry is 404.
	expired, _, err := svc.CreateInvite(ctx, bob, workspace.ID, "carol", "member")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE finance_workspace_invites SET expires_at = now() - interval '1 minute' WHERE id = $1`,
		expired.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AcceptInvite(ctx, carol, expired.ID); !errors.Is(err, finance.ErrExpired) {
		t.Fatalf("expired accept = %v, want ErrExpired", err)
	}
	if _, err := svc.AcceptInvite(ctx, carol, expired.ID); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("expired retry = %v, want ErrNotFound", err)
	}

	// Archive hides the workspace from every live read.
	if err := svc.ArchiveWorkspace(ctx, bob, workspace.ID); err != nil {
		t.Fatal(err)
	}
	if list, err := svc.ListWorkspaces(ctx, bob); err != nil || len(list) != 0 {
		t.Fatalf("archived list = %+v, %v", list, err)
	}
	if _, err := svc.GetWorkspace(ctx, bob, workspace.ID); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("archived get = %v, want ErrNotFound", err)
	}
}

// TestFinanceWorkspaceRepair proves the app-plane lifecycle hook: a deleted
// admin's bare UUIDs are cleaned on the next roster read, the earliest
// remaining member is promoted, and their pending invites disappear.
func TestFinanceWorkspaceRepair(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financerepair")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	const (
		aliceID = "11111111-1111-1111-1111-111111111111"
		bobID   = "22222222-2222-2222-2222-222222222222"
		carolID = "33333333-3333-3333-3333-333333333333"
	)
	directory := newFinanceDirectory()
	svc := finance.NewService(finance.NewStore(pool), directory)
	alice := finance.Principal{ID: aliceID, Username: "alice",
		Scopes: []string{scopes.FinanceRead, scopes.FinanceWorkspaceManage}}
	bob := finance.Principal{ID: bobID, Username: "bob",
		Scopes: []string{scopes.FinanceRead, scopes.FinanceWorkspaceManage}}

	ws, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	invite, _, err := svc.CreateInvite(ctx, alice, ws.ID, "bob", "member")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AcceptInvite(ctx, bob, invite.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.CreateInvite(ctx, alice, ws.ID, "carol", "member"); err != nil {
		t.Fatal(err)
	}

	// Alice's account is deleted in the control plane: the directory no
	// longer knows her, but the finance rows still carry her UUID.
	delete(directory.byName, "alice")
	delete(directory.byID, aliceID)

	members, err := svc.ListMembers(ctx, bob, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(members) != 1 || members[0].UserID != bobID || members[0].Role != "admin" {
		t.Fatalf("repair left %+v, want Bob as the sole promoted admin", members)
	}
	if inbox, err := svc.ListInvites(ctx, finance.Principal{ID: carolID, Scopes: []string{scopes.FinanceRead}}); err != nil || len(inbox) != 0 {
		t.Fatalf("deleted inviter's invite survived: %+v, %v", inbox, err)
	}

	// A memberless workspace has no one left to manage it: the repair
	// archives it instead of leaving an unreachable row.
	orphan, err := svc.CreateWorkspace(ctx, alice, "Orphan", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := finance.NewStore(pool).RepairMissingMembers(ctx, orphan.ID, []string{aliceID}); err != nil {
		t.Fatal(err)
	}
	var archived bool
	if err := pool.QueryRow(ctx,
		`SELECT archived_at IS NOT NULL FROM finance_workspaces WHERE id = $1::uuid`, orphan.ID).Scan(&archived); err != nil {
		t.Fatal(err)
	}
	if !archived {
		t.Fatal("a memberless workspace was not archived")
	}

	// A wholesale empty directory answer is a fault, never a blank roster
	// (and must not trigger the destructive repair).
	saved := directory.byID
	directory.byID = map[string]identity.Person{}
	if _, err := svc.ListMembers(ctx, bob, ws.ID); !errors.Is(err, identity.ErrUnavailable) {
		t.Fatalf("empty directory answer = %v, want ErrUnavailable", err)
	}
	directory.byID = saved
}

// TestFinanceLastAdminRace runs two concurrent removals against the same
// workspace; the workspace row lock must leave exactly one admin, never zero.
func TestFinanceLastAdminRace(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financerace")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	const (
		aliceID = "11111111-1111-1111-1111-111111111111"
		bobID   = "22222222-2222-2222-2222-222222222222"
	)
	directory := newFinanceDirectory()
	svc := finance.NewService(finance.NewStore(pool), directory)
	alice := finance.Principal{ID: aliceID, Scopes: []string{scopes.FinanceRead, scopes.FinanceWorkspaceManage}}
	bob := finance.Principal{ID: bobID, Scopes: []string{scopes.FinanceRead, scopes.FinanceWorkspaceManage}}

	ws, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	invite, _, err := svc.CreateInvite(ctx, alice, ws.ID, "bob", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AcceptInvite(ctx, bob, invite.ID); err != nil {
		t.Fatal(err)
	}

	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		errs[0] = svc.RemoveMember(ctx, alice, ws.ID, bobID)
	}()
	go func() {
		defer wg.Done()
		errs[1] = svc.RemoveMember(ctx, bob, ws.ID, aliceID)
	}()
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("concurrent removals = %v / %v, want exactly one winner", errs[0], errs[1])
	}

	var members, admins int
	if err := pool.QueryRow(ctx, `
		SELECT count(*), count(*) FILTER (WHERE role = 'admin')
		  FROM finance_workspace_members WHERE workspace_id = $1::uuid`, ws.ID).
		Scan(&members, &admins); err != nil {
		t.Fatal(err)
	}
	if members != 1 || admins != 1 {
		t.Fatalf("after the race: %d members, %d admins (want 1/1)", members, admins)
	}
}
