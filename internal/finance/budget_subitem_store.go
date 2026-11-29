package finance

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Budget sub-items are period allocations under an expense category. The
// parent finance_budget_lines.amount_minor is kept equal to their sum in the
// same transaction; there is no residual/second source of truth.

func normalizeSubItemName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("%w: sub-item name is required", ErrInvalid)
	}
	if len([]rune(name)) > 80 {
		return "", fmt.Errorf("%w: sub-item name must be at most 80 characters", ErrInvalid)
	}
	return name, nil
}

func (s *Store) CreateBudgetSubItem(ctx context.Context, periodID, lineID, userID, name string, amount int64, sortOrder int) (BudgetSubItem, error) {
	if amount < 0 {
		return BudgetSubItem{}, fmt.Errorf("%w: sub-item amount cannot be negative", ErrInvalid)
	}
	normalized, err := normalizeSubItemName(name)
	if err != nil {
		return BudgetSubItem{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return BudgetSubItem{}, err
	}
	defer tx.Rollback(ctx)
	if err := requireBudgetLineMember(ctx, tx, lineID, userID); err != nil {
		return BudgetSubItem{}, err
	}
	var linePeriod, kind, categoryID string
	err = tx.QueryRow(ctx, `
		SELECT period_id, kind, category_id
		  FROM finance_budget_lines WHERE id = $1::uuid`, lineID).
		Scan(&linePeriod, &kind, &categoryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return BudgetSubItem{}, ErrNotFound
	}
	if err != nil {
		return BudgetSubItem{}, err
	}
	if linePeriod != periodID || kind != LineExpense {
		return BudgetSubItem{}, fmt.Errorf("%w: sub-items belong to an expense line in this period", ErrInvalid)
	}
	var itemID, storedName string
	err = tx.QueryRow(ctx, `
		INSERT INTO finance_category_items (category_id, name, sort_order)
		VALUES ($1::uuid, $2, $3)
		ON CONFLICT DO NOTHING
		RETURNING id, name`, categoryID, normalized, sortOrder).Scan(&itemID, &storedName)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `
			SELECT id, name FROM finance_category_items
			 WHERE category_id = $1::uuid AND lower(btrim(name)) = lower(btrim($2))
			   AND archived_at IS NULL LIMIT 1`, categoryID, normalized).Scan(&itemID, &storedName)
	}
	if err != nil {
		return BudgetSubItem{}, mapWriteError(err)
	}
	var item BudgetSubItem
	err = tx.QueryRow(ctx, `
		INSERT INTO finance_budget_subitems
		       (period_id, category_id, category_item_id, amount_minor, sort_order)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5)
		RETURNING id, period_id, category_id, category_item_id, amount_minor, sort_order, version`,
		periodID, categoryID, itemID, amount, sortOrder).
		Scan(&item.ID, &item.PeriodID, &item.CategoryID, &item.CategoryItemID,
			&item.AmountMinor, &item.SortOrder, &item.Version)
	if err != nil {
		return BudgetSubItem{}, mapWriteError(err)
	}
	if err := syncBudgetLineTotalTx(ctx, tx, lineID); err != nil {
		return BudgetSubItem{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return BudgetSubItem{}, err
	}
	// The stored catalog casing wins over the caller's spelling on reuse.
	item.Name = storedName
	return item, nil
}

func (s *Store) UpdateBudgetSubItem(ctx context.Context, id, userID string, amount int64, expectedVersion int) (BudgetSubItem, error) {
	if amount < 0 {
		return BudgetSubItem{}, fmt.Errorf("%w: sub-item amount cannot be negative", ErrInvalid)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return BudgetSubItem{}, err
	}
	defer tx.Rollback(ctx)
	var lineID string
	err = tx.QueryRow(ctx, `SELECT id FROM finance_budget_lines WHERE id = (
		SELECT bl.id FROM finance_budget_lines bl
		  JOIN finance_budget_subitems s ON s.period_id = bl.period_id
		                            AND s.category_id = bl.category_id
		 WHERE s.id = $1::uuid LIMIT 1)`, id).Scan(&lineID)
	if err != nil {
		return BudgetSubItem{}, notFound(err)
	}
	if err := requireBudgetLineMember(ctx, tx, lineID, userID); err != nil {
		return BudgetSubItem{}, err
	}
	var current int
	if err := tx.QueryRow(ctx, `SELECT version FROM finance_budget_subitems WHERE id = $1::uuid FOR UPDATE`, id).Scan(&current); err != nil {
		return BudgetSubItem{}, notFound(err)
	}
	if current != expectedVersion {
		return BudgetSubItem{}, ErrVersionConflict{Current: current}
	}
	var item BudgetSubItem
	err = tx.QueryRow(ctx, `
		UPDATE finance_budget_subitems
		   SET amount_minor = $2, version = version + 1, updated_at = now()
		 WHERE id = $1::uuid AND version = $3
		 RETURNING id, period_id, category_id, category_item_id, amount_minor, sort_order, version`,
		id, amount, expectedVersion).
		Scan(&item.ID, &item.PeriodID, &item.CategoryID, &item.CategoryItemID,
			&item.AmountMinor, &item.SortOrder, &item.Version)
	if err != nil {
		return BudgetSubItem{}, mapWriteError(err)
	}
	if err := syncBudgetLineTotalTx(ctx, tx, lineID); err != nil {
		return BudgetSubItem{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return BudgetSubItem{}, err
	}
	if err := s.pool.QueryRow(ctx, `SELECT name FROM finance_category_items WHERE id = $1::uuid`, item.CategoryItemID).Scan(&item.Name); err != nil {
		return BudgetSubItem{}, err
	}
	return item, nil
}

func (s *Store) DeleteBudgetSubItem(ctx context.Context, id, userID string, expectedVersion int) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var lineID string
	err = tx.QueryRow(ctx, `SELECT id FROM finance_budget_lines WHERE id = (
		SELECT bl.id FROM finance_budget_lines bl
		  JOIN finance_budget_subitems s ON s.period_id = bl.period_id
		                            AND s.category_id = bl.category_id
		 WHERE s.id = $1::uuid LIMIT 1)`, id).Scan(&lineID)
	if err != nil {
		return notFound(err)
	}
	if err := requireBudgetLineMember(ctx, tx, lineID, userID); err != nil {
		return err
	}
	var current int
	if err := tx.QueryRow(ctx, `SELECT version FROM finance_budget_subitems WHERE id = $1::uuid FOR UPDATE`, id).Scan(&current); err != nil {
		return notFound(err)
	}
	if current != expectedVersion {
		return ErrVersionConflict{Current: current}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM finance_budget_subitems WHERE id = $1::uuid`, id); err != nil {
		return err
	}
	if err := syncBudgetLineTotalTx(ctx, tx, lineID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func syncBudgetLineTotalTx(ctx context.Context, tx pgx.Tx, lineID string) error {
	_, err := tx.Exec(ctx, `
		UPDATE finance_budget_lines bl
		   SET amount_minor = COALESCE((
		           SELECT sum(s.amount_minor) FROM finance_budget_subitems s
		            WHERE s.period_id = bl.period_id AND s.category_id = bl.category_id), 0),
		       version = bl.version + 1, updated_at = now()
		 WHERE bl.id = $1::uuid`, lineID)
	return err
}

func (s *Store) ListBudgetSubItems(ctx context.Context, periodID string) ([]BudgetSubItem, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT s.id, s.period_id, s.category_id, s.category_item_id, ci.name,
		       s.amount_minor, s.sort_order, s.version
		  FROM finance_budget_subitems s
		  JOIN finance_category_items ci ON ci.id = s.category_item_id
		 WHERE s.period_id = $1::uuid
		 ORDER BY s.sort_order, ci.name`, periodID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BudgetSubItem{}
	for rows.Next() {
		var item BudgetSubItem
		if err := rows.Scan(&item.ID, &item.PeriodID, &item.CategoryID,
			&item.CategoryItemID, &item.Name, &item.AmountMinor, &item.SortOrder,
			&item.Version); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
