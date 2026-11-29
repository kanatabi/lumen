package finance

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
)

// The contribution engine. Membership is resolved through plan → workspace
// → member on every query; a link's two workspaces are both checked on write.

const linkColumns = `
	l.id, l.purpose, l.source_plan_id, sp.workspace_id, l.target_plan_id,
	l.target_workspace_id, l.source_account_id, l.target_account_id,
	l.amount_minor, l.currency, l.cadence, l.mode, l.anonymous, l.auto_confirm,
	l.starts_on, l.ends_on, l.status, l.created_by, l.version, l.created_at, l.updated_at,
	sp.name, sw.name, tp.name, tw.name, sa.name, ta.name`

const linkFrom = `
	  FROM finance_plan_links l
	  JOIN finance_plans sp ON sp.id = l.source_plan_id
	  JOIN finance_workspaces sw ON sw.id = sp.workspace_id
	  JOIN finance_workspaces tw ON tw.id = l.target_workspace_id
	  LEFT JOIN finance_plans tp ON tp.id = l.target_plan_id
	  LEFT JOIN finance_accounts sa ON sa.id = l.source_account_id
	  LEFT JOIN finance_accounts ta ON ta.id = l.target_account_id`

func linkRow(row pgx.Row) (PlanLink, error) {
	var l PlanLink
	err := row.Scan(&l.ID, &l.Purpose, &l.SourcePlanID, &l.SourceWorkspaceID, &l.TargetPlanID,
		&l.TargetWorkspaceID, &l.SourceAccountID, &l.TargetAccountID, &l.AmountMinor,
		&l.Currency, &l.Cadence, &l.Mode, &l.Anonymous, &l.AutoConfirm, &l.StartsOn,
		&l.EndsOn, &l.Status, &l.CreatedBy, &l.Version, &l.CreatedAt, &l.UpdatedAt,
		&l.SourcePlanName, &l.SourceWorkspaceName, &l.TargetPlanName, &l.TargetWorkspaceName,
		&l.SourceAccountName, &l.TargetAccountName)
	if errors.Is(err, pgx.ErrNoRows) {
		return PlanLink{}, ErrNotFound
	}
	return l, err
}

// CreateLink inserts one commitment after the service's cross-workspace
// validation and generates its first planned contributions in the SAME
// transaction: a generation failure can never strand an active link with no
// rows. The source/target plan rows and both workspace rows are locked first
// (plans and workspaces each in UUID order), then both memberships are
// re-checked and active/unarchived re-read IN the transaction. An archive
// that races the insert therefore either wins (this create sees the archived
// row and fails) or loses (its pause sweep sees the new link and pauses it).
// The caller (the service) has already ensured the source/target periods.
func (s *Store) CreateLink(ctx context.Context, userID string, input LinkInput, currency string) (PlanLink, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PlanLink{}, err
	}
	defer tx.Rollback(ctx)

	planIDs := []string{input.SourcePlanID}
	if input.TargetPlanID != "" {
		planIDs = append(planIDs, input.TargetPlanID)
	}
	lockedPlans, err := lockPlanRowsTx(ctx, tx, planIDs...)
	if err != nil {
		return PlanLink{}, err
	}
	sourcePlan, ok := lockedPlans[input.SourcePlanID]
	if !ok || sourcePlan.status != "active" {
		return PlanLink{}, ErrNotFound
	}
	targetWorkspace := input.TargetWorkspace
	if input.TargetPlanID != "" {
		targetPlan, ok := lockedPlans[input.TargetPlanID]
		if !ok || targetPlan.status != "active" {
			return PlanLink{}, ErrNotFound
		}
		if targetPlan.workspaceID != targetWorkspace {
			return PlanLink{}, fmt.Errorf("%w: the target plan is not in the target workspace", ErrInvalid)
		}
	}
	if err := lockLiveWorkspacesTx(ctx, tx, sourcePlan.workspaceID, targetWorkspace); err != nil {
		return PlanLink{}, err
	}
	if err := requireWorkspaceMemberNoLock(ctx, tx, sourcePlan.workspaceID, userID); err != nil {
		return PlanLink{}, err
	}
	if targetWorkspace != sourcePlan.workspaceID {
		if err := requireWorkspaceMemberNoLock(ctx, tx, targetWorkspace, userID); err != nil {
			return PlanLink{}, err
		}
	}

	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO finance_plan_links
		       (purpose, source_plan_id, target_plan_id, target_workspace_id,
		        source_account_id, target_account_id, amount_minor, currency, cadence,
		        mode, anonymous, auto_confirm, starts_on, ends_on, created_by)
		VALUES ($1, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid, $7, $8, $9,
		        $10, $11, $12, $13, $14, $15::uuid)
		RETURNING id`,
		input.Purpose, input.SourcePlanID, nullableUUID(input.TargetPlanID), targetWorkspace,
		nullableUUID(input.SourceAccountID), nullableUUID(input.TargetAccountID),
		input.AmountMinor, currency, input.Cadence, input.Mode, input.Anonymous,
		input.AutoConfirm, input.StartsOn, nullableDate(input.EndsOn), userID).Scan(&id)
	if err != nil {
		return PlanLink{}, mapWriteError(err)
	}
	var lastEnd *time.Time
	if err := tx.QueryRow(ctx, `
		SELECT max(ends_on) FROM finance_plan_periods WHERE plan_id = $1::uuid`,
		input.SourcePlanID).Scan(&lastEnd); err != nil {
		return PlanLink{}, err
	}
	if lastEnd != nil {
		if err := generateContributionsTx(ctx, tx, input.SourcePlanID, *lastEnd); err != nil {
			return PlanLink{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return PlanLink{}, err
	}
	return s.GetLink(ctx, id, userID)
}

// lockedPlanRow is the create path's minimal plan projection.
type lockedPlanRow struct {
	workspaceID string
	status      string
}

// lockPlanRowsTx locks plan rows in UUID order and returns their workspace
// and status. The caller re-checks status UNDER the lock, so an archive that
// commits between the service's validation and this transaction is visible.
func lockPlanRowsTx(ctx context.Context, tx pgx.Tx, planIDs ...string) (map[string]lockedPlanRow, error) {
	ordered := append([]string(nil), planIDs...)
	sort.Strings(ordered)
	out := make(map[string]lockedPlanRow, len(ordered))
	for _, id := range ordered {
		if _, seen := out[id]; seen {
			continue
		}
		var row lockedPlanRow
		err := tx.QueryRow(ctx, `
			SELECT workspace_id, status FROM finance_plans
			 WHERE id = $1::uuid
			   FOR UPDATE`, id).Scan(&row.workspaceID, &row.status)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		out[id] = row
	}
	return out, nil
}

// lockLiveWorkspacesTx locks workspace rows in UUID order and refuses an
// archived one. Locking before the link insert is what makes a concurrent
// workspace/plan archive and this create serialize instead of racing.
func lockLiveWorkspacesTx(ctx context.Context, tx pgx.Tx, workspaceIDs ...string) error {
	ordered := append([]string(nil), workspaceIDs...)
	sort.Strings(ordered)
	seen := map[string]bool{}
	for _, id := range ordered {
		if seen[id] {
			continue
		}
		seen[id] = true
		var archivedAt *time.Time
		err := tx.QueryRow(ctx, `
			SELECT archived_at FROM finance_workspaces
			 WHERE id = $1::uuid
			   FOR UPDATE`, id).Scan(&archivedAt)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && archivedAt != nil) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) GetLink(ctx context.Context, linkID, userID string) (PlanLink, error) {
	return linkRow(s.pool.QueryRow(ctx, `
		SELECT `+linkColumns+linkFrom+`
		 WHERE l.id = $1::uuid
		   AND EXISTS (SELECT 1 FROM finance_workspace_members m
		                WHERE m.workspace_id = sp.workspace_id AND m.user_id = $2::uuid)`,
		linkID, userID))
}

func (s *Store) ListLinks(ctx context.Context, planID, userID string) ([]PlanLink, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+linkColumns+linkFrom+`
		 WHERE l.source_plan_id = $1::uuid
		   AND EXISTS (SELECT 1 FROM finance_workspace_members m
		                WHERE m.workspace_id = sp.workspace_id AND m.user_id = $2::uuid)
		 ORDER BY l.created_at, l.id`, planID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PlanLink{}
	for rows.Next() {
		l, err := linkRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// UpdateLink edits amount/flags/lifecycle. Pausing or completing deletes
// FUTURE planned rows only: past-due unsettled rows stay confirmable, and
// confirmed history is never touched.
func (s *Store) UpdateLink(ctx context.Context, linkID, userID string, patch LinkPatch, expectedVersion int) (PlanLink, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PlanLink{}, err
	}
	defer tx.Rollback(ctx)
	var current PlanLink
	current, err = linkRow(tx.QueryRow(ctx, `
		SELECT `+linkColumns+linkFrom+`
		 WHERE l.id = $1::uuid
		 FOR UPDATE OF l`, linkID))
	if err != nil {
		return PlanLink{}, err
	}
	if err := requireWorkspaceMemberNoLock(ctx, tx, current.SourceWorkspaceID, userID); err != nil {
		return PlanLink{}, err
	}
	if current.TargetWorkspaceID != current.SourceWorkspaceID {
		if err := requireWorkspaceMemberNoLock(ctx, tx, current.TargetWorkspaceID, userID); err != nil {
			return PlanLink{}, err
		}
	}
	if current.Version != expectedVersion {
		return PlanLink{}, ErrVersionConflict{Current: current.Version}
	}
	if current.Status == LinkUnlinked {
		return PlanLink{}, fmt.Errorf("%w: the link is unlinked", ErrConflict)
	}
	amount := current.AmountMinor
	if patch.AmountMinor != nil {
		amount = *patch.AmountMinor
	}
	anonymous := current.Anonymous
	if patch.Anonymous != nil {
		anonymous = *patch.Anonymous
	}
	auto := current.AutoConfirm
	if patch.AutoConfirm != nil {
		auto = *patch.AutoConfirm
	}
	status := current.Status
	if patch.Status != nil {
		status = *patch.Status
	}
	if status == LinkUnlinked {
		return PlanLink{}, fmt.Errorf("%w: use unlink to stop a link", ErrConflict)
	}
	// An archived plan/workspace can never become a live endpoint again: or
	// else a reactivation would let the generator emit fresh planned rows into
	// an archived target envelope.
	if status == LinkActive {
		var live bool
		if err := tx.QueryRow(ctx, `
			SELECT (sp.status = 'active' AND sw.archived_at IS NULL
			        AND tw.archived_at IS NULL
			        AND (l.target_plan_id IS NULL OR tp.status = 'active'))
			  FROM finance_plan_links l
			  JOIN finance_plans sp ON sp.id = l.source_plan_id
			  JOIN finance_workspaces sw ON sw.id = sp.workspace_id
			  JOIN finance_workspaces tw ON tw.id = l.target_workspace_id
			  LEFT JOIN finance_plans tp ON tp.id = l.target_plan_id
			 WHERE l.id = $1::uuid`, linkID).Scan(&live); err != nil {
			return PlanLink{}, notFound(err)
		}
		if !live {
			return PlanLink{}, fmt.Errorf("%w: the link's plan or workspace is archived", ErrConflict)
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE finance_plan_links
		   SET amount_minor = $2, anonymous = $3, auto_confirm = $4, status = $5,
		       version = version + 1, updated_at = now()
		 WHERE id = $1::uuid`, linkID, amount, anonymous, auto, status); err != nil {
		return PlanLink{}, mapWriteError(err)
	}
	if patch.AmountMinor != nil {
		if _, err := tx.Exec(ctx, `
			UPDATE finance_contributions
			   SET amount_minor = $2, updated_at = now()
			 WHERE link_id = $1::uuid AND status = 'planned'`, linkID, amount); err != nil {
			return PlanLink{}, err
		}
	}
	if status != LinkActive {
		if err := deleteFuturePlannedTx(ctx, tx, linkID); err != nil {
			return PlanLink{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return PlanLink{}, err
	}
	return s.GetLink(ctx, linkID, userID)
}

func (s *Store) UnlinkLink(ctx context.Context, linkID, userID string) (PlanLink, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PlanLink{}, err
	}
	defer tx.Rollback(ctx)
	var sourceWorkspace, targetWorkspace, status string
	err = tx.QueryRow(ctx, `
		SELECT sp.workspace_id, l.target_workspace_id, l.status
		  FROM finance_plan_links l
		  JOIN finance_plans sp ON sp.id = l.source_plan_id
		 WHERE l.id = $1::uuid
		   FOR UPDATE OF l`, linkID).Scan(&sourceWorkspace, &targetWorkspace, &status)
	if err != nil {
		return PlanLink{}, notFound(err)
	}
	if err := requireWorkspaceMemberNoLock(ctx, tx, sourceWorkspace, userID); err != nil {
		return PlanLink{}, err
	}
	if targetWorkspace != sourceWorkspace {
		if err := requireWorkspaceMemberNoLock(ctx, tx, targetWorkspace, userID); err != nil {
			return PlanLink{}, err
		}
	}
	if status == LinkUnlinked {
		return s.GetLink(ctx, linkID, userID)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE finance_plan_links
		   SET status = 'unlinked', version = version + 1, updated_at = now()
		 WHERE id = $1::uuid`, linkID); err != nil {
		return PlanLink{}, err
	}
	if err := deleteFuturePlannedTx(ctx, tx, linkID); err != nil {
		return PlanLink{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return PlanLink{}, err
	}
	return s.GetLink(ctx, linkID, userID)
}

// generateContributionsTx tops up planned rows for one source plan through
// the last ensured period. It runs inside EnsurePeriods' transaction, so a
// newly created period and its commitments commit together. Each link row is
// locked before its rows are inserted: pause/unlink/archive take the same
// lock first, so they cannot interleave and leave planned rows behind. The
// endpoint liveness predicates are defense in depth: even an ACTIVE link
// (manually reinserted, or left behind by an old database) can never emit a
// future row into an archived target plan or workspace.
func generateContributionsTx(ctx context.Context, tx pgx.Tx, planID string, through time.Time) error {
	rows, err := tx.Query(ctx, `
		SELECT id, target_plan_id, amount_minor, currency, cadence, starts_on, ends_on
		  FROM finance_plan_links
		 WHERE source_plan_id = $1::uuid AND status = 'active'
		   AND starts_on <= $2::date
		   AND (ends_on IS NULL OR ends_on >= starts_on)
		   AND EXISTS (SELECT 1 FROM finance_workspaces w
		                WHERE w.id = finance_plan_links.target_workspace_id
		                  AND w.archived_at IS NULL)
		   AND (target_plan_id IS NULL
		        OR EXISTS (SELECT 1 FROM finance_plans p
		                    JOIN finance_workspaces w ON w.id = p.workspace_id AND w.archived_at IS NULL
		                   WHERE p.id = finance_plan_links.target_plan_id
		                     AND p.status = 'active'))
		 ORDER BY id
		   FOR UPDATE OF finance_plan_links`, planID, through)
	if err != nil {
		return err
	}
	type link struct {
		id           string
		targetPlanID *string
		amount       int64
		currency     string
		cadence      string
		startsOn     time.Time
		endsOn       *time.Time
	}
	links := []link{}
	for rows.Next() {
		var l link
		if err := rows.Scan(&l.id, &l.targetPlanID, &l.amount, &l.currency, &l.cadence,
			&l.startsOn, &l.endsOn); err != nil {
			rows.Close()
			return err
		}
		links = append(links, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, l := range links {
		dues, err := dueDates(l.startsOn, l.cadence, l.endsOn, through)
		if err != nil {
			return err
		}
		for _, due := range dues {
			var sourcePeriod string
			err := tx.QueryRow(ctx, `
				SELECT id FROM finance_plan_periods
				 WHERE plan_id = $1::uuid AND starts_on <= $2 AND ends_on >= $2
				 ORDER BY starts_on DESC LIMIT 1`, planID, due).Scan(&sourcePeriod)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			var targetPeriod *string
			if l.targetPlanID != nil {
				var id string
				err := tx.QueryRow(ctx, `
					SELECT id FROM finance_plan_periods
					 WHERE plan_id = $1::uuid AND starts_on <= $2 AND ends_on >= $2
					 ORDER BY starts_on DESC LIMIT 1`, *l.targetPlanID, due).Scan(&id)
				if err == nil {
					targetPeriod = &id
				} else if !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO finance_contributions
				       (link_id, source_period_id, target_period_id, due_on, amount_minor, currency)
				VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6)
				ON CONFLICT (link_id, due_on) DO NOTHING`,
				l.id, sourcePeriod, targetPeriod, due, l.amount, l.currency); err != nil {
				return err
			}
		}
	}
	return nil
}

const contributionColumns = `
	c.id, c.link_id, l.purpose, l.source_plan_id, sp.workspace_id, l.target_plan_id,
	l.target_workspace_id, c.source_period_id, c.target_period_id, c.due_on,
	c.amount_minor, c.currency, c.status, c.confirmed_at, c.source_entry_id,
	c.target_entry_id, c.created_at, c.updated_at, sp.name, sw.name, tp.name, tw.name,
	l.mode, l.cadence, l.status, l.anonymous, l.created_by`

const contributionFrom = `
	  FROM finance_contributions c
	  JOIN finance_plan_links l ON l.id = c.link_id
	  JOIN finance_plans sp ON sp.id = l.source_plan_id
	  JOIN finance_workspaces sw ON sw.id = sp.workspace_id
	  JOIN finance_workspaces tw ON tw.id = l.target_workspace_id
	  LEFT JOIN finance_plans tp ON tp.id = l.target_plan_id`

func contributionRow(row pgx.Row, sourceAccess bool) (Contribution, error) {
	var c Contribution
	err := row.Scan(&c.ID, &c.LinkID, &c.Purpose, &c.SourcePlanID, &c.SourceWorkspaceID,
		&c.TargetPlanID, &c.TargetWorkspaceID, &c.SourcePeriodID, &c.TargetPeriodID,
		&c.DueOn, &c.AmountMinor, &c.Currency, &c.Status, &c.ConfirmedAt,
		&c.SourceEntryID, &c.TargetEntryID, &c.CreatedAt, &c.UpdatedAt, &c.SourcePlanName,
		&c.SourceWorkspace, &c.TargetPlanName, &c.TargetWorkspace, &c.LinkMode,
		&c.LinkCadence, &c.LinkStatus, &c.Anonymous, &c.CreatedBy)
	c.SourceAccess = sourceAccess
	if c.Anonymous && !c.SourceAccess {
		c.CreatedBy = nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return Contribution{}, ErrNotFound
	}
	return c, err
}

func (s *Store) GetContribution(ctx context.Context, contributionID, userID string) (Contribution, error) {
	var sourceAccess bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM finance_workspace_members m
		                WHERE m.workspace_id = sp.workspace_id AND m.user_id = $2::uuid)
		  FROM finance_contributions c
		  JOIN finance_plan_links l ON l.id = c.link_id
		  JOIN finance_plans sp ON sp.id = l.source_plan_id
		 WHERE c.id = $1::uuid`, contributionID, userID).Scan(&sourceAccess)
	if err != nil {
		return Contribution{}, notFound(err)
	}
	// The row itself is gated on LIVE membership in either side: a row that
	// becomes reachable later (another workspace's link, a re-created member)
	// must never leak to a non-member through a direct id.
	return contributionRow(s.pool.QueryRow(ctx, `
		SELECT `+contributionColumns+contributionFrom+`
		 WHERE c.id = $1::uuid
		   AND EXISTS (
		       SELECT 1 FROM finance_workspace_members m
		         JOIN finance_workspaces w ON w.id = m.workspace_id AND w.archived_at IS NULL
		        WHERE m.user_id = $2::uuid
		          AND (m.workspace_id = sp.workspace_id OR m.workspace_id = l.target_workspace_id))`,
		contributionID, userID), sourceAccess)
}

func (s *Store) ListContributions(ctx context.Context, workspaceID, userID, planID, linkID, status, periodID, from, to, role, cursor string, limit int) (ContributionPage, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	page := ContributionPage{Contributions: []Contribution{}}
	cursorDate, cursorID, err := decodeLedgerCursor(cursor)
	if err != nil {
		return page, err
	}
	if role == "" {
		role = "all"
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+contributionColumns+`,
		       EXISTS (SELECT 1 FROM finance_workspace_members m2
		                WHERE m2.workspace_id = sp.workspace_id AND m2.user_id = $2::uuid)
		  FROM finance_contributions c
		  JOIN finance_plan_links l ON l.id = c.link_id
		  JOIN finance_plans sp ON sp.id = l.source_plan_id
		  JOIN finance_workspaces sw ON sw.id = sp.workspace_id
		  JOIN finance_workspaces tw ON tw.id = l.target_workspace_id
		  LEFT JOIN finance_plans tp ON tp.id = l.target_plan_id
		  JOIN finance_workspace_members m ON m.workspace_id = $1::uuid AND m.user_id = $2::uuid
		  JOIN finance_workspaces w ON w.id = m.workspace_id AND w.archived_at IS NULL
		 WHERE (sp.workspace_id = $1::uuid OR l.target_workspace_id = $1::uuid)
		   AND ($3::uuid IS NULL OR l.source_plan_id = $3::uuid OR l.target_plan_id = $3::uuid)
		   AND ($4::uuid IS NULL OR l.id = $4::uuid)
		   AND ($5 = '' OR c.status = $5)
		   AND ($6::uuid IS NULL OR c.source_period_id = $6::uuid OR c.target_period_id = $6::uuid)
		   AND ($7::date IS NULL OR c.due_on >= $7::date)
		   AND ($8::date IS NULL OR c.due_on <= $8::date)
		   AND ($9 = 'all'
		        OR ($9 = 'source' AND sp.workspace_id = $1::uuid)
		        OR ($9 = 'target' AND l.target_workspace_id = $1::uuid))
		   AND ($10::date IS NULL OR (c.due_on, c.id) < ($10::date, $11::uuid))
		 ORDER BY c.due_on DESC, c.id DESC
		 LIMIT $12`,
		workspaceID, userID, nullableUUID(planID), nullableUUID(linkID), status,
		nullableUUID(periodID), nullableDate(from), nullableDate(to), role,
		cursorDate, cursorID, limit+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		var sourceAccess bool
		row := rows
		c, err := scanContributionWithAccess(row, &sourceAccess)
		if err != nil {
			return page, err
		}
		page.Contributions = append(page.Contributions, c)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if len(page.Contributions) > limit {
		page.Contributions = page.Contributions[:limit]
		last := page.Contributions[len(page.Contributions)-1]
		page.NextCursor = encodeLedgerCursor(last.DueOn, last.ID)
	}
	return page, nil
}

// scanContributionWithAccess is the list variant: the source-access flag is
// the final select column.
func scanContributionWithAccess(row pgx.Rows, sourceAccess *bool) (Contribution, error) {
	var c Contribution
	err := row.Scan(&c.ID, &c.LinkID, &c.Purpose, &c.SourcePlanID, &c.SourceWorkspaceID,
		&c.TargetPlanID, &c.TargetWorkspaceID, &c.SourcePeriodID, &c.TargetPeriodID,
		&c.DueOn, &c.AmountMinor, &c.Currency, &c.Status, &c.ConfirmedAt,
		&c.SourceEntryID, &c.TargetEntryID, &c.CreatedAt, &c.UpdatedAt, &c.SourcePlanName,
		&c.SourceWorkspace, &c.TargetPlanName, &c.TargetWorkspace, &c.LinkMode,
		&c.LinkCadence, &c.LinkStatus, &c.Anonymous, &c.CreatedBy, sourceAccess)
	c.SourceAccess = *sourceAccess
	if c.Anonymous && !c.SourceAccess {
		c.CreatedBy = nil
	}
	return c, err
}

// ConfirmContribution writes the transfer pair (or envelope) and marks the
// contribution confirmed. Lost target access pauses the link and denies.
func (s *Store) ConfirmContribution(ctx context.Context, contributionID, userID string) (Contribution, error) {
	if err := s.confirmContribution(ctx, contributionID, userID, false); err != nil {
		return Contribution{}, err
	}
	return s.GetContribution(ctx, contributionID, userID)
}

// confirmContribution settles one row. Membership in BOTH workspaces is
// resolved from an UNLOCKED preflight BEFORE any row lock is taken, so a
// non-member never makes a writer wait; when the preflight passes, the link
// and contribution rows are locked in that order and the full state is
// re-read. A past-due planned row stays confirmable after pause/unlink; a
// future one does not. An archived target plan pauses an active link and
// refuses settlement even for a past-due row: no money may enter an archived
// envelope. In auto-confirm mode a link whose creator lost source access is
// paused and its future planned rows cancelled instead of leaving them due
// forever.
func (s *Store) confirmContribution(ctx context.Context, contributionID, actorID string, autoConfirm bool) error {
	access, err := s.contributionAccess(ctx, contributionID)
	if err != nil {
		return err
	}
	sourceMember, err := s.workspaceMemberLive(ctx, access.SourceWorkspaceID, actorID)
	if err != nil {
		return err
	}
	if !sourceMember {
		if autoConfirm {
			if pauseErr := s.pauseStandaloneLink(ctx, access.LinkID); pauseErr != nil {
				return pauseErr
			}
		}
		return ErrNotFound
	}
	if access.TargetWorkspaceID != access.SourceWorkspaceID {
		targetMember, err := s.workspaceMemberLive(ctx, access.TargetWorkspaceID, actorID)
		if err != nil {
			return err
		}
		if !targetMember {
			// A planned row that can never be settled pauses the link; a
			// settled row only answers 404 (a stale member must not be able
			// to pause history).
			if access.Status == ContributionPlanned && access.LinkStatus == LinkActive {
				if pauseErr := s.pauseStandaloneLink(ctx, access.LinkID); pauseErr != nil {
					return pauseErr
				}
			}
			return ErrNotFound
		}
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	locked, err := lockContribution(ctx, tx, contributionID)
	if err != nil {
		return err
	}
	c := locked.Contribution
	// Re-check under the locks: a membership removed between the preflight
	// and this point must still answer 404, never settle.
	if sourceErr := requireWorkspaceMemberNoLock(ctx, tx, c.SourceWorkspaceID, actorID); sourceErr != nil {
		if autoConfirm {
			if pauseErr := pauseLinkTx(ctx, tx, c.LinkID); pauseErr != nil {
				return pauseErr
			}
			if commitErr := tx.Commit(ctx); commitErr != nil {
				return commitErr
			}
		}
		return ErrNotFound
	}
	if c.TargetWorkspaceID != c.SourceWorkspaceID {
		if err := requireWorkspaceMemberNoLock(ctx, tx, c.TargetWorkspaceID, actorID); err != nil {
			// A planned row that can never be settled pauses the link; a
			// settled row only answers 404 (a stale member must not be able
			// to pause history).
			if c.Status == ContributionPlanned && c.LinkStatus == LinkActive {
				if pauseErr := pauseLinkTx(ctx, tx, c.LinkID); pauseErr != nil {
					return pauseErr
				}
				if commitErr := tx.Commit(ctx); commitErr != nil {
					return commitErr
				}
			}
			return ErrNotFound
		}
	}
	if c.Status != ContributionPlanned {
		return fmt.Errorf("%w: the contribution is already settled", ErrConflict)
	}
	// Defense in depth for a target plan archived before this confirm ever
	// started: pause the still-active link (future rows only) and refuse.
	if c.TargetPlanID != nil && locked.TargetPlanStatus != "active" {
		if c.LinkStatus == LinkActive {
			if err := pauseLinkTx(ctx, tx, c.LinkID); err != nil {
				return err
			}
			if err := tx.Commit(ctx); err != nil {
				return err
			}
		}
		return fmt.Errorf("%w: the target plan is archived", ErrConflict)
	}
	if c.LinkStatus != LinkActive {
		if autoConfirm {
			return fmt.Errorf("%w: the link is not active", ErrConflict)
		}
		var localToday time.Time
		if err := tx.QueryRow(ctx, `
			SELECT (now() AT TIME ZONE w.timezone)::date
			  FROM finance_workspaces w WHERE w.id = $1::uuid`,
			c.SourceWorkspaceID).Scan(&localToday); err != nil {
			return err
		}
		if c.DueOn.After(localToday) {
			return fmt.Errorf("%w: the link is not active", ErrConflict)
		}
	}

	var sourceEntry, targetEntry *string
	if c.LinkMode == LinkTransfer {
		if locked.SourceAccountID == nil || locked.TargetAccountID == nil {
			return fmt.Errorf("%w: transfer accounts are missing", ErrInvalid)
		}
		entries, err := confirmTransferTx(ctx, tx, c, *locked.SourceAccountID, *locked.TargetAccountID, actorID)
		if err != nil {
			return err
		}
		sourceEntry = &entries[0]
		targetEntry = &entries[1]
	}
	targetPeriod := c.TargetPeriodID
	if targetPeriod == nil && c.TargetPlanID != nil {
		var id string
		err := tx.QueryRow(ctx, `
			SELECT id FROM finance_plan_periods
			 WHERE plan_id = $1::uuid AND starts_on <= $2 AND ends_on >= $2
			 ORDER BY starts_on DESC LIMIT 1`, *c.TargetPlanID, c.DueOn).Scan(&id)
		if err == nil {
			targetPeriod = &id
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE finance_contributions
		   SET status = 'confirmed', confirmed_at = now(), source_entry_id = $2::uuid,
		       target_entry_id = $3::uuid, target_period_id = $4::uuid, updated_at = now()
		 WHERE id = $1::uuid`, contributionID, sourceEntry, targetEntry, targetPeriod); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// contributionAccess is the unlocked preflight: the workspaces and lifecycle
// an authorization decision needs, with no row locks and no wire disclosure.
type contributionAccess struct {
	LinkID            string
	SourceWorkspaceID string
	TargetWorkspaceID string
	Status            string
	LinkStatus        string
}

func (s *Store) contributionAccess(ctx context.Context, contributionID string) (contributionAccess, error) {
	var access contributionAccess
	err := s.pool.QueryRow(ctx, `
		SELECT c.link_id, sp.workspace_id, l.target_workspace_id, c.status, l.status
		  FROM finance_contributions c
		  JOIN finance_plan_links l ON l.id = c.link_id
		  JOIN finance_plans sp ON sp.id = l.source_plan_id
		 WHERE c.id = $1::uuid`, contributionID).
		Scan(&access.LinkID, &access.SourceWorkspaceID, &access.TargetWorkspaceID,
			&access.Status, &access.LinkStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return contributionAccess{}, ErrNotFound
	}
	return access, err
}

// workspaceMemberLive answers the preflight membership question without a
// lock: a live workspace the caller belongs to.
func (s *Store) workspaceMemberLive(ctx context.Context, workspaceID, userID string) (bool, error) {
	var member bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			  FROM finance_workspace_members m
			  JOIN finance_workspaces w ON w.id = m.workspace_id AND w.archived_at IS NULL
			 WHERE m.workspace_id = $1::uuid AND m.user_id = $2::uuid)`,
		workspaceID, userID).Scan(&member)
	return member, err
}

// lockedContribution is the write-path projection: the scanned row plus the
// account ids and target-plan status the settle decision needs.
type lockedContribution struct {
	Contribution
	SourceAccountID  *string
	TargetAccountID  *string
	TargetPlanStatus string
}

// lockContribution enforces the estate's link → contribution lock order: the
// contribution's link is read without a lock, the link row is locked first,
// then the contribution row, and the full state is re-read. Every
// pause/unlink/archive path also takes the link before touching
// contributions, so a concurrent pause can never delete the row between the
// two locks.
func lockContribution(ctx context.Context, tx pgx.Tx, contributionID string) (lockedContribution, error) {
	var linkID string
	err := tx.QueryRow(ctx,
		`SELECT link_id FROM finance_contributions WHERE id = $1::uuid`, contributionID).Scan(&linkID)
	if errors.Is(err, pgx.ErrNoRows) {
		return lockedContribution{}, ErrNotFound
	}
	if err != nil {
		return lockedContribution{}, err
	}
	var lockedLink string
	if err := tx.QueryRow(ctx,
		`SELECT id FROM finance_plan_links WHERE id = $1::uuid FOR UPDATE`, linkID).Scan(&lockedLink); err != nil {
		return lockedContribution{}, notFound(err)
	}
	var locked lockedContribution
	err = tx.QueryRow(ctx, `
		SELECT c.id, c.link_id, l.purpose, l.source_plan_id, sp.workspace_id,
		       l.target_plan_id, l.target_workspace_id, c.source_period_id, c.target_period_id,
		       c.due_on, c.amount_minor, c.currency, c.status, c.confirmed_at,
		       c.source_entry_id, c.target_entry_id, c.created_at, c.updated_at,
		       sp.name, sw.name, tp.name, tw.name, l.mode, l.cadence, l.status,
		       l.anonymous, l.source_account_id, l.target_account_id,
		       COALESCE(tp.status, '')
		  FROM finance_contributions c
		  JOIN finance_plan_links l ON l.id = c.link_id
		  JOIN finance_plans sp ON sp.id = l.source_plan_id
		  JOIN finance_workspaces sw ON sw.id = sp.workspace_id
		  JOIN finance_workspaces tw ON tw.id = l.target_workspace_id
		  LEFT JOIN finance_plans tp ON tp.id = l.target_plan_id
		 WHERE c.id = $1::uuid
		   FOR UPDATE OF c`, contributionID).
		Scan(&locked.ID, &locked.LinkID, &locked.Purpose, &locked.SourcePlanID,
			&locked.SourceWorkspaceID, &locked.TargetPlanID, &locked.TargetWorkspaceID,
			&locked.SourcePeriodID, &locked.TargetPeriodID, &locked.DueOn,
			&locked.AmountMinor, &locked.Currency, &locked.Status, &locked.ConfirmedAt,
			&locked.SourceEntryID, &locked.TargetEntryID, &locked.CreatedAt, &locked.UpdatedAt,
			&locked.SourcePlanName, &locked.SourceWorkspace, &locked.TargetPlanName,
			&locked.TargetWorkspace, &locked.LinkMode, &locked.LinkCadence,
			&locked.LinkStatus, &locked.Anonymous, &locked.SourceAccountID,
			&locked.TargetAccountID, &locked.TargetPlanStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return lockedContribution{}, ErrNotFound
	}
	return locked, err
}

// confirmTransferTx locks both accounts across the two workspaces in UUID
// order and writes the paired contribution ledger entries.
func confirmTransferTx(ctx context.Context, tx pgx.Tx, c Contribution, sourceAccountID, targetAccountID, actorID string) ([2]string, error) {
	var out [2]string
	sourceID, err := canonicalUUID(sourceAccountID)
	if err != nil {
		return out, err
	}
	targetID, err := canonicalUUID(targetAccountID)
	if err != nil {
		return out, err
	}
	lockOrder := []struct {
		id        string
		workspace string
		side      string
	}{{sourceID, c.SourceWorkspaceID, "source"}, {targetID, c.TargetWorkspaceID, "target"}}
	sort.Slice(lockOrder, func(i, j int) bool { return lockOrder[i].id < lockOrder[j].id })
	lockedAccounts := map[string]Account{}
	for _, item := range lockOrder {
		a, err := accountRow(tx.QueryRow(ctx, `
			SELECT `+accountColumns+`
			  FROM finance_accounts a
			 WHERE a.id = $1::uuid AND a.workspace_id = $2::uuid AND a.archived_at IS NULL
			   FOR UPDATE OF a`, item.id, item.workspace))
		if err != nil {
			return out, err
		}
		lockedAccounts[item.id] = a
	}
	source := lockedAccounts[sourceID]
	target := lockedAccounts[targetID]
	if liabilityAccount(source.Type) || liabilityAccount(target.Type) {
		return out, fmt.Errorf("%w: contributions move between asset accounts", ErrInvalid)
	}
	if source.Currency != c.Currency || target.Currency != c.Currency {
		return out, fmt.Errorf("%w: MVP contributions require the same currency", ErrInvalid)
	}
	transferID := newUUID()
	description := "Contribution"
	if c.Purpose == LinkPlanFunding {
		description = "Plan funding"
	}
	sourceEntry, err := insertLedger(ctx, tx, LedgerEntry{
		WorkspaceID: c.SourceWorkspaceID, AccountID: sourceID, Kind: LedgerTransfer,
		AmountMinor: -c.AmountMinor, Currency: c.Currency, OccurredOn: c.DueOn,
		Description: description, PlanID: &c.SourcePlanID,
		ContributionID: &c.ID, TransferID: &transferID, CounterAccountID: &targetID,
		CreatedBy: stringPtr(actorID),
	})
	if err != nil {
		return out, err
	}
	var targetPlan *string
	if c.Purpose == LinkPlanFunding {
		targetPlan = c.TargetPlanID
	}
	// An anonymous link must not leak the confirming member through the TARGET
	// workspace's ledger: the target entry carries no creator. The source
	// workspace keeps the actor (it already knows who they are).
	var targetCreatedBy *string
	if !c.Anonymous {
		targetCreatedBy = stringPtr(actorID)
	}
	targetEntry, err := insertLedger(ctx, tx, LedgerEntry{
		WorkspaceID: c.TargetWorkspaceID, AccountID: targetID, Kind: LedgerTransfer,
		AmountMinor: c.AmountMinor, Currency: c.Currency, OccurredOn: c.DueOn,
		Description: description, PlanID: targetPlan,
		ContributionID: &c.ID, TransferID: &transferID, CounterAccountID: &sourceID,
		CreatedBy: targetCreatedBy,
	})
	if err != nil {
		return out, err
	}
	if err := applyBalance(ctx, tx, sourceID, -c.AmountMinor); err != nil {
		return out, err
	}
	if err := applyBalance(ctx, tx, targetID, c.AmountMinor); err != nil {
		return out, err
	}
	out[0], out[1] = sourceEntry.ID, targetEntry.ID
	return out, nil
}

func (s *Store) SkipContribution(ctx context.Context, contributionID, userID string) (Contribution, error) {
	access, err := s.contributionAccess(ctx, contributionID)
	if err != nil {
		return Contribution{}, err
	}
	sourceMember, err := s.workspaceMemberLive(ctx, access.SourceWorkspaceID, userID)
	if err != nil {
		return Contribution{}, err
	}
	if !sourceMember {
		return Contribution{}, ErrNotFound
	}
	if access.TargetWorkspaceID != access.SourceWorkspaceID {
		targetMember, err := s.workspaceMemberLive(ctx, access.TargetWorkspaceID, userID)
		if err != nil {
			return Contribution{}, err
		}
		if !targetMember {
			return Contribution{}, ErrNotFound
		}
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Contribution{}, err
	}
	defer tx.Rollback(ctx)
	// Same link → contribution order as confirm (see lockContribution).
	locked, err := lockContribution(ctx, tx, contributionID)
	if err != nil {
		return Contribution{}, err
	}
	c := locked.Contribution
	// Re-check under the locks: a membership removed between the preflight
	// and this point still answers 404.
	if err := requireWorkspaceMemberNoLock(ctx, tx, c.SourceWorkspaceID, userID); err != nil {
		return Contribution{}, ErrNotFound
	}
	if c.TargetWorkspaceID != c.SourceWorkspaceID {
		if err := requireWorkspaceMemberNoLock(ctx, tx, c.TargetWorkspaceID, userID); err != nil {
			return Contribution{}, ErrNotFound
		}
	}
	if c.Status != ContributionPlanned {
		return Contribution{}, fmt.Errorf("%w: the contribution is already settled", ErrConflict)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE finance_contributions
		   SET status = 'skipped', updated_at = now()
		 WHERE id = $1::uuid AND status = 'planned'`, contributionID); err != nil {
		return Contribution{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Contribution{}, err
	}
	return s.GetContribution(ctx, contributionID, userID)
}

// deleteFuturePlannedTx cancels a link's planned rows strictly after the
// SOURCE workspace's local today. Past-due unsettled rows survive pause and
// unlink so the user can still confirm or skip them.
func deleteFuturePlannedTx(ctx context.Context, tx pgx.Tx, linkID string) error {
	_, err := tx.Exec(ctx, `
		DELETE FROM finance_contributions
		 WHERE link_id = $1::uuid AND status = 'planned'
		   AND due_on > (
		       SELECT (now() AT TIME ZONE w.timezone)::date
		         FROM finance_plan_links l
		         JOIN finance_plans p ON p.id = l.source_plan_id
		         JOIN finance_workspaces w ON w.id = p.workspace_id
		        WHERE l.id = $1::uuid)`, linkID)
	return err
}

// pauseLinkTx pauses an ACTIVE link, bumps its version (a stale CAS version
// must not reactivate it) and cancels only its future planned rows.
func pauseLinkTx(ctx context.Context, tx pgx.Tx, linkID string) error {
	if _, err := tx.Exec(ctx, `
		UPDATE finance_plan_links
		   SET status = 'paused', version = version + 1, updated_at = now()
		 WHERE id = $1::uuid AND status = 'active'`, linkID); err != nil {
		return err
	}
	return deleteFuturePlannedTx(ctx, tx, linkID)
}

// pauseStandaloneLink pauses one link discovered by the auto-confirm scan in
// its own transaction.
func (s *Store) pauseStandaloneLink(ctx context.Context, linkID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var lockedLink string
	err = tx.QueryRow(ctx,
		`SELECT id FROM finance_plan_links WHERE id = $1::uuid FOR UPDATE`, linkID).Scan(&lockedLink)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // the link (and its rows) vanished; nothing left to pause
	}
	if err != nil {
		return err
	}
	if err := pauseLinkTx(ctx, tx, linkID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// AutoConfirmDue claims auto-confirm links' due planned rows. The scan also
// reports whether the link is still eligible (live source/target plans and
// workspaces, creator still in the source workspace): an ineligible link is
// PAUSED and its future planned rows cancelled instead of leaving due rows
// behind forever. Each row is its own transaction; a concurrent user
// confirmation is a harmless conflict.
func (s *Store) AutoConfirmDue(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.id, c.link_id, COALESCE(l.created_by::text, ''),
		       (sp.status = 'active' AND sw.archived_at IS NULL
		        AND tw.archived_at IS NULL
		        AND (l.target_plan_id IS NULL OR tp.status = 'active')
		        AND EXISTS (SELECT 1 FROM finance_workspace_members m
		                     WHERE m.workspace_id = sp.workspace_id
		                       AND m.user_id = l.created_by)) AS eligible
		  FROM finance_contributions c
		  JOIN finance_plan_links l ON l.id = c.link_id
		  JOIN finance_plans sp ON sp.id = l.source_plan_id
		  JOIN finance_workspaces sw ON sw.id = sp.workspace_id
		  JOIN finance_workspaces tw ON tw.id = l.target_workspace_id
		  LEFT JOIN finance_plans tp ON tp.id = l.target_plan_id
		 WHERE c.status = 'planned' AND l.status = 'active' AND l.auto_confirm
		   AND c.due_on <= (now() AT TIME ZONE sw.timezone)::date
		 ORDER BY c.due_on, c.id`)
	if err != nil {
		return 0, err
	}
	type dueContribution struct {
		ID       string
		LinkID   string
		Actor    string
		Eligible bool
	}
	due := []dueContribution{}
	for rows.Next() {
		var item dueContribution
		if err := rows.Scan(&item.ID, &item.LinkID, &item.Actor, &item.Eligible); err != nil {
			rows.Close()
			return 0, err
		}
		due = append(due, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	confirmed := 0
	paused := map[string]bool{}
	for _, item := range due {
		if item.Actor == "" || !item.Eligible {
			if paused[item.LinkID] {
				continue
			}
			if err := s.pauseStandaloneLink(ctx, item.LinkID); err != nil {
				return confirmed, err
			}
			paused[item.LinkID] = true
			continue
		}
		err := s.confirmContribution(ctx, item.ID, item.Actor, true)
		if errors.Is(err, ErrConflict) || errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return confirmed, err
		}
		confirmed++
	}
	return confirmed, nil
}

// WorkspaceOverview reports the current month's workspace contributions and
// each target plan's funded/expected progress.
func (s *Store) WorkspaceOverview(ctx context.Context, workspaceID, userID string) (WorkspaceOverview, error) {
	workspace, err := s.GetWorkspace(ctx, workspaceID, userID)
	if err != nil {
		return WorkspaceOverview{}, err
	}
	now := time.Now()
	today := TodayIn(workspace.Timezone, now)
	monthStart := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	nextMonth := monthStart.AddDate(0, 1, 0)
	out := WorkspaceOverview{
		WorkspaceID: workspace.ID, WorkspaceName: workspace.Name,
		Currency: workspace.DefaultCurrency, Timezone: workspace.Timezone,
		Month: monthStart.Format("2006-01"), Plans: []PlanProgress{},
	}
	err = s.pool.QueryRow(ctx, `
		SELECT COALESCE(sum(c.amount_minor) FILTER (WHERE c.status IN ('planned','confirmed')), 0),
		       COALESCE(sum(c.amount_minor) FILTER (WHERE c.status = 'confirmed'), 0)
		  FROM finance_contributions c
		  JOIN finance_plan_links l ON l.id = c.link_id
		 WHERE l.purpose = 'workspace_contribution'
		   AND l.target_workspace_id = $1::uuid
		   AND c.due_on >= $2::date AND c.due_on < $3::date`,
		workspaceID, monthStart, nextMonth).Scan(&out.ExpectedMinor, &out.ActualMinor)
	if err != nil {
		return WorkspaceOverview{}, err
	}
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM finance_plan_links
		 WHERE purpose = 'workspace_contribution' AND target_workspace_id = $1::uuid
		   AND status = 'active'`, workspaceID).Scan(&out.ActiveLinks); err != nil {
		return WorkspaceOverview{}, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT p.id, p.name, p.currency,
		       COALESCE(sum(c.amount_minor) FILTER (WHERE c.status = 'confirmed'), 0),
		       COALESCE(sum(c.amount_minor) FILTER (WHERE c.status IN ('planned','confirmed')), 0)
		  FROM finance_plans p
		  LEFT JOIN finance_plan_links l ON l.target_plan_id = p.id
		  LEFT JOIN finance_contributions c ON c.link_id = l.id
		 WHERE p.workspace_id = $1::uuid AND p.status = 'active'
		 GROUP BY p.id, p.name, p.currency
		 ORDER BY p.created_at, p.id`, workspaceID)
	if err != nil {
		return WorkspaceOverview{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var p PlanProgress
		if err := rows.Scan(&p.PlanID, &p.Name, &p.Currency, &p.FundedMinor,
			&p.ExpectedMinor); err != nil {
			return WorkspaceOverview{}, err
		}
		out.Plans = append(out.Plans, p)
	}
	return out, rows.Err()
}
