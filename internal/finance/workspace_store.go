package finance

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// The workspace store: every query resolves the CALLER's membership in the
// same statement. An id from the wire is never evidence of access; a
// non-member and a nonexistent workspace answer the same ErrNotFound.

func workspaceRow(row pgx.Row) (Workspace, error) {
	var w Workspace
	err := row.Scan(&w.ID, &w.Name, &w.DefaultCurrency, &w.Timezone,
		&w.Role, &w.Version, &w.CreatedAt, &w.ArchivedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Workspace{}, ErrNotFound
	}
	return w, err
}

// ListWorkspaces returns the caller's live memberships.
func (s *Store) ListWorkspaces(ctx context.Context, userID string) ([]Workspace, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT w.id, w.name, w.default_currency, w.timezone, m.role,
		       w.version, w.created_at, w.archived_at
		  FROM finance_workspaces w
		  JOIN finance_workspace_members m ON m.workspace_id = w.id
		 WHERE m.user_id = $1::uuid AND w.archived_at IS NULL
		 ORDER BY w.created_at, w.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Workspace{}
	for rows.Next() {
		w, err := workspaceRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// GetWorkspace resolves one membership.
func (s *Store) GetWorkspace(ctx context.Context, workspaceID, userID string) (Workspace, error) {
	return workspaceRow(s.pool.QueryRow(ctx, `
		SELECT w.id, w.name, w.default_currency, w.timezone, m.role,
		       w.version, w.created_at, w.archived_at
		  FROM finance_workspaces w
		  JOIN finance_workspace_members m ON m.workspace_id = w.id
		 WHERE w.id = $1::uuid AND m.user_id = $2::uuid
		   AND w.archived_at IS NULL`, workspaceID, userID))
}

// CreateWorkspace inserts the workspace and its first admin in one
// transaction: a workspace without a member cannot exist.
func (s *Store) CreateWorkspace(ctx context.Context, name, currency, timezone, creatorID string) (Workspace, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Workspace{}, err
	}
	defer tx.Rollback(ctx)

	var w Workspace
	err = tx.QueryRow(ctx, `
		INSERT INTO finance_workspaces (name, default_currency, timezone, created_by)
		VALUES ($1, $2, $3, $4::uuid)
		RETURNING id, name, default_currency, timezone, version, created_at, archived_at`,
		name, currency, timezone, creatorID).
		Scan(&w.ID, &w.Name, &w.DefaultCurrency, &w.Timezone, &w.Version, &w.CreatedAt, &w.ArchivedAt)
	if err != nil {
		return Workspace{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO finance_workspace_members (workspace_id, user_id, role)
		VALUES ($1, $2::uuid, 'admin')`, w.ID, creatorID); err != nil {
		return Workspace{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Workspace{}, err
	}
	w.Role = "admin"
	return w, nil
}

// UpdateWorkspace applies a full validated snapshot with optimistic
// concurrency. The workspace row is locked first, so the version check and
// the admin-role check cannot race.
func (s *Store) UpdateWorkspace(ctx context.Context, workspaceID, callerID, name, currency, timezone string, expectedVersion int) (Workspace, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Workspace{}, err
	}
	defer tx.Rollback(ctx)

	if err := requireWorkspaceAdmin(ctx, tx, workspaceID, callerID); err != nil {
		return Workspace{}, err
	}
	var current int
	if err := tx.QueryRow(ctx,
		`SELECT version FROM finance_workspaces WHERE id = $1::uuid`, workspaceID).Scan(&current); err != nil {
		return Workspace{}, notFound(err)
	}
	if current != expectedVersion {
		return Workspace{}, ErrVersionConflict{Current: current}
	}
	w, err := workspaceRow(tx.QueryRow(ctx, `
		UPDATE finance_workspaces
		   SET name = $2, default_currency = $3, timezone = $4,
		       version = version + 1, updated_at = now()
		 WHERE id = $1::uuid AND version = $5
		 RETURNING id, name, default_currency, timezone, 'admin', version, created_at, archived_at`,
		workspaceID, name, currency, timezone, expectedVersion))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Workspace{}, ErrVersionConflict{Current: current}
		}
		return Workspace{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Workspace{}, err
	}
	w.Role = "admin"
	return w, nil
}

// ArchiveWorkspace is the soft removal: the row stays, every live read
// filters it, and future writes are refused by the same predicate. Links
// SOURCED or TARGETED by the workspace are paused (version bumped) and their
// future planned rows cancelled in the same transaction.
func (s *Store) ArchiveWorkspace(ctx context.Context, workspaceID, callerID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := requireWorkspaceAdmin(ctx, tx, workspaceID, callerID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE finance_workspaces
		   SET archived_at = now(), version = version + 1, updated_at = now()
		 WHERE id = $1::uuid AND archived_at IS NULL`, workspaceID); err != nil {
		return err
	}
	if err := pauseLinksTx(ctx, tx, `
		WITH candidates AS MATERIALIZED (
			SELECT l.id
			  FROM finance_plan_links l
			  JOIN finance_plans sp ON sp.id = l.source_plan_id
			 WHERE (sp.workspace_id = $1::uuid OR l.target_workspace_id = $1::uuid)
			   AND l.status = 'active'
			 ORDER BY l.id
			   FOR UPDATE OF l
		)
		UPDATE finance_plan_links l
		   SET status = 'paused', version = l.version + 1, updated_at = now()
		  FROM candidates
		 WHERE l.id = candidates.id
		 RETURNING l.id`, workspaceID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ListMembers returns the roster rows; names are the service's identity
// hydration, not the store's job.
func (s *Store) ListMembers(ctx context.Context, workspaceID, callerID string) ([]Member, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT m.user_id, m.role, m.invited_by, m.joined_at
		  FROM finance_workspace_members m
		  JOIN finance_workspace_members caller
		    ON caller.workspace_id = m.workspace_id AND caller.user_id = $2::uuid
		  JOIN finance_workspaces w ON w.id = m.workspace_id AND w.archived_at IS NULL
		 WHERE m.workspace_id = $1::uuid
		 ORDER BY m.joined_at, m.user_id`, workspaceID, callerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Member{}
	for rows.Next() {
		var m Member
		if err := rows.Scan(&m.UserID, &m.Role, &m.InvitedBy, &m.JoinedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The caller is a member, so a live roster is never empty. Zero rows
	// means the caller vanished or the workspace was archived between the
	// request and this query — the one 404, never `[]`.
	if len(out) == 0 {
		return nil, ErrNotFound
	}
	return out, nil
}

// CreateInvite upserts the one pending invitation per (workspace, invitee),
// refreshing the TTL on re-invite. The caller must be a workspace admin.
func (s *Store) CreateInvite(ctx context.Context, workspaceID, callerID, inviteeID, role string, expiresAt time.Time) (Invite, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Invite{}, false, err
	}
	defer tx.Rollback(ctx)

	if err := requireWorkspaceAdmin(ctx, tx, workspaceID, callerID); err != nil {
		return Invite{}, false, err
	}
	// Opportunistic janitor: an expired invite in this workspace can never
	// be accepted, so a new invitation sweeps it instead of letting dead
	// rows accumulate (no purge job in MVP).
	if _, err := tx.Exec(ctx, `
		DELETE FROM finance_workspace_invites
		 WHERE workspace_id = $1::uuid AND expires_at <= now()`, workspaceID); err != nil {
		return Invite{}, false, err
	}
	var already bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM finance_workspace_members
			 WHERE workspace_id = $1::uuid AND user_id = $2::uuid
		)`, workspaceID, inviteeID).Scan(&already); err != nil {
		return Invite{}, false, err
	}
	if already {
		return Invite{}, false, fmt.Errorf("%w: already a member", ErrConflict)
	}

	var inv Invite
	var created bool
	err = tx.QueryRow(ctx, `
		INSERT INTO finance_workspace_invites
		       (workspace_id, inviter_id, invitee_id, role, expires_at)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5)
		ON CONFLICT (workspace_id, invitee_id) DO UPDATE
		   SET inviter_id = EXCLUDED.inviter_id,
		       role = EXCLUDED.role,
		       expires_at = EXCLUDED.expires_at,
		       created_at = now()
		RETURNING id, workspace_id, inviter_id, invitee_id, role, expires_at, created_at,
		          (xmax = 0)`, workspaceID, callerID, inviteeID, role, expiresAt).
		Scan(&inv.ID, &inv.WorkspaceID, &inv.InviterID, &inv.InviteeID, &inv.Role, &inv.ExpiresAt, &inv.CreatedAt, &created)
	if err != nil {
		return Invite{}, false, err
	}
	if err := tx.QueryRow(ctx,
		`SELECT name FROM finance_workspaces WHERE id = $1::uuid`, workspaceID).
		Scan(&inv.WorkspaceName); err != nil {
		return Invite{}, false, err
	}
	// The accept path may have joined the invitee between the check above
	// and the upsert. Re-check under the row lock and drop the fresh invite:
	// a member never keeps a pending invitation.
	var nowMember bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM finance_workspace_members
			 WHERE workspace_id = $1::uuid AND user_id = $2::uuid
		)`, workspaceID, inviteeID).Scan(&nowMember); err != nil {
		return Invite{}, false, err
	}
	if nowMember {
		if _, err := tx.Exec(ctx,
			`DELETE FROM finance_workspace_invites WHERE id = $1::uuid`, inv.ID); err != nil {
			return Invite{}, false, err
		}
		return Invite{}, false, fmt.Errorf("%w: already a member", ErrConflict)
	}
	if err := tx.Commit(ctx); err != nil {
		return Invite{}, false, err
	}
	return inv, created, nil
}

// ListInvitesFor returns the caller's live pending inbox.
func (s *Store) ListInvitesFor(ctx context.Context, inviteeID string) ([]Invite, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT i.id, i.workspace_id, w.name, i.inviter_id, i.invitee_id,
		       i.role, i.expires_at, i.created_at
		  FROM finance_workspace_invites i
		  JOIN finance_workspaces w ON w.id = i.workspace_id AND w.archived_at IS NULL
		 WHERE i.invitee_id = $1::uuid AND i.expires_at > now()
		 ORDER BY i.created_at DESC, i.id`, inviteeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Invite{}
	for rows.Next() {
		var inv Invite
		if err := rows.Scan(&inv.ID, &inv.WorkspaceID, &inv.WorkspaceName,
			&inv.InviterID, &inv.InviteeID, &inv.Role, &inv.ExpiresAt, &inv.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

// AcceptInvite consumes the row and inserts the membership in one
// transaction. An expired invite is deleted and answered ErrExpired; a
// second accept is a plain 404.
func (s *Store) AcceptInvite(ctx context.Context, inviteID, inviteeID string) (Invite, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Invite{}, err
	}
	defer tx.Rollback(ctx)

	var inv Invite
	var expired bool
	err = tx.QueryRow(ctx, `
		SELECT i.id, i.workspace_id, w.name, i.inviter_id, i.invitee_id,
		       i.role, i.expires_at, i.created_at, i.expires_at <= now()
		  FROM finance_workspace_invites i
		  JOIN finance_workspaces w ON w.id = i.workspace_id AND w.archived_at IS NULL
		 WHERE i.id = $1::uuid AND i.invitee_id = $2::uuid
		   FOR UPDATE OF i`, inviteID, inviteeID).
		Scan(&inv.ID, &inv.WorkspaceID, &inv.WorkspaceName, &inv.InviterID,
			&inv.InviteeID, &inv.Role, &inv.ExpiresAt, &inv.CreatedAt, &expired)
	if errors.Is(err, pgx.ErrNoRows) {
		return Invite{}, ErrNotFound
	}
	if err != nil {
		return Invite{}, err
	}
	if expired {
		if _, err := tx.Exec(ctx,
			`DELETE FROM finance_workspace_invites WHERE id = $1::uuid`, inviteID); err != nil {
			return Invite{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return Invite{}, err
		}
		return Invite{}, ErrExpired
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO finance_workspace_members (workspace_id, user_id, role, invited_by)
		VALUES ($1::uuid, $2::uuid, $3, $4::uuid)
		ON CONFLICT (workspace_id, user_id) DO NOTHING`,
		inv.WorkspaceID, inviteeID, inv.Role, inv.InviterID); err != nil {
		return Invite{}, err
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM finance_workspace_invites WHERE id = $1::uuid`, inviteID); err != nil {
		return Invite{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Invite{}, err
	}
	return inv, nil
}

// DeclineInvite consumes the caller's invite. Expired is still consumed.
func (s *Store) DeclineInvite(ctx context.Context, inviteID, inviteeID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var expired bool
	err = tx.QueryRow(ctx, `
		SELECT expires_at <= now() FROM finance_workspace_invites
		 WHERE id = $1::uuid AND invitee_id = $2::uuid
		   FOR UPDATE`, inviteID, inviteeID).Scan(&expired)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM finance_workspace_invites WHERE id = $1::uuid`, inviteID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if expired {
		return ErrExpired
	}
	return nil
}

// RevokeInvite lets a workspace admin cancel a pending invitation.
func (s *Store) RevokeInvite(ctx context.Context, workspaceID, inviteID, callerID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := requireWorkspaceAdmin(ctx, tx, workspaceID, callerID); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `
		DELETE FROM finance_workspace_invites
		 WHERE id = $1::uuid AND workspace_id = $2::uuid`, inviteID, workspaceID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return tx.Commit(ctx)
}

// SetMemberRole promotes/demotes with the last-admin guard. The workspace
// row is locked first so two concurrent demotions cannot both see two admins.
func (s *Store) SetMemberRole(ctx context.Context, workspaceID, targetID, callerID, role string) (Member, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Member{}, err
	}
	defer tx.Rollback(ctx)
	if err := requireWorkspaceAdmin(ctx, tx, workspaceID, callerID); err != nil {
		return Member{}, err
	}

	var current string
	err = tx.QueryRow(ctx, `
		SELECT role FROM finance_workspace_members
		 WHERE workspace_id = $1::uuid AND user_id = $2::uuid
		   FOR UPDATE`, workspaceID, targetID).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return Member{}, ErrNotFound
	}
	if err != nil {
		return Member{}, err
	}
	if current != role {
		if current == "admin" && role == "member" {
			admins, err := countWorkspaceAdmins(ctx, tx, workspaceID)
			if err != nil {
				return Member{}, err
			}
			if admins <= 1 {
				return Member{}, fmt.Errorf("%w: the last admin cannot be demoted", ErrConflict)
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE finance_workspace_members SET role = $3
			 WHERE workspace_id = $1::uuid AND user_id = $2::uuid`,
			workspaceID, targetID, role); err != nil {
			return Member{}, err
		}
	}

	var m Member
	if err := tx.QueryRow(ctx, `
		SELECT user_id, role, invited_by, joined_at
		  FROM finance_workspace_members
		 WHERE workspace_id = $1::uuid AND user_id = $2::uuid`,
		workspaceID, targetID).Scan(&m.UserID, &m.Role, &m.InvitedBy, &m.JoinedAt); err != nil {
		return Member{}, notFound(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Member{}, err
	}
	return m, nil
}

// RemoveMember deletes a membership with the last-admin guard. The verb is
// admin-only (the service also requires finance:workspace.manage); an admin
// may remove themselves only when another admin remains.
func (s *Store) RemoveMember(ctx context.Context, workspaceID, targetID, callerID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := requireWorkspaceAdmin(ctx, tx, workspaceID, callerID); err != nil {
		return err
	}

	var targetRole string
	err = tx.QueryRow(ctx, `
		SELECT role FROM finance_workspace_members
		 WHERE workspace_id = $1::uuid AND user_id = $2::uuid
		   FOR UPDATE`, workspaceID, targetID).Scan(&targetRole)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if targetRole == "admin" {
		admins, err := countWorkspaceAdmins(ctx, tx, workspaceID)
		if err != nil {
			return err
		}
		if admins <= 1 {
			return fmt.Errorf("%w: the last admin cannot be removed", ErrConflict)
		}
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM finance_workspace_members
		 WHERE workspace_id = $1::uuid AND user_id = $2::uuid`,
		workspaceID, targetID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// RepairMissingMembers is the app-plane lifecycle hook: a deleted admin
// account leaves bare UUIDs behind. Remove the orphans, promote the earliest
// remaining member if no admin survived, and archive a workspace with no
// members left (nobody could ever manage it again).
func (s *Store) RepairMissingMembers(ctx context.Context, workspaceID string, missingIDs []string) error {
	if len(missingIDs) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var locked string
	if err := tx.QueryRow(ctx,
		`SELECT id FROM finance_workspaces WHERE id = $1::uuid FOR UPDATE`, workspaceID).
		Scan(&locked); err != nil {
		return notFound(err)
	}
	for _, id := range missingIDs {
		if _, err := tx.Exec(ctx, `
			DELETE FROM finance_workspace_members
			 WHERE workspace_id = $1::uuid AND user_id = $2::uuid`, workspaceID, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM finance_workspace_invites
			 WHERE workspace_id = $1::uuid AND (invitee_id = $2::uuid OR inviter_id = $2::uuid)`,
			workspaceID, id); err != nil {
			return err
		}
	}
	var members, admins int
	if err := tx.QueryRow(ctx,
		`SELECT count(*), count(*) FILTER (WHERE role = 'admin')
		   FROM finance_workspace_members WHERE workspace_id = $1::uuid`,
		workspaceID).Scan(&members, &admins); err != nil {
		return err
	}
	if members == 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE finance_workspaces
			   SET archived_at = now(), updated_at = now()
			 WHERE id = $1::uuid AND archived_at IS NULL`, workspaceID); err != nil {
			return err
		}
	} else if admins == 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE finance_workspace_members SET role = 'admin'
			 WHERE (workspace_id, user_id) = (
			   SELECT workspace_id, user_id FROM finance_workspace_members
			    WHERE workspace_id = $1::uuid
			    ORDER BY joined_at, user_id LIMIT 1
			 )`, workspaceID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// requireWorkspaceAdmin locks the workspace row and confirms the caller's
// admin role. Lock order: workspace first, then members/invites.
func requireWorkspaceAdmin(ctx context.Context, tx pgx.Tx, workspaceID, callerID string) error {
	var role string
	err := tx.QueryRow(ctx, `
		SELECT m.role
		  FROM finance_workspace_members m
		  JOIN finance_workspaces w ON w.id = m.workspace_id
		 WHERE w.id = $1::uuid AND m.user_id = $2::uuid AND w.archived_at IS NULL
		   FOR UPDATE OF w`, workspaceID, callerID).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if role != "admin" {
		return ErrForbidden
	}
	return nil
}

func countWorkspaceAdmins(ctx context.Context, tx pgx.Tx, workspaceID string) (int, error) {
	var admins int
	err := tx.QueryRow(ctx, `
		SELECT count(*) FROM finance_workspace_members
		 WHERE workspace_id = $1::uuid AND role = 'admin'`, workspaceID).Scan(&admins)
	return admins, err
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}
