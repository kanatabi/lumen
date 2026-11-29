package finance

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const expenseColumns = `e.id, e.workspace_id, e.plan_id, e.period_id, e.account_id,
	e.primary_category_id, e.description, e.total_minor, e.currency, e.occurred_on,
	e.client_id, e.created_by, e.deleted_at, e.version, e.created_at, e.updated_at,
	p.name, c.name, a.name,
	(SELECT count(*) FROM finance_expense_items i WHERE i.expense_id = e.id)`

func expenseRow(row pgx.Row) (Expense, error) {
	var e Expense
	err := row.Scan(&e.ID, &e.WorkspaceID, &e.PlanID, &e.PeriodID, &e.AccountID,
		&e.PrimaryCategoryID, &e.Description, &e.TotalMinor, &e.Currency,
		&e.OccurredOn, &e.ClientID, &e.CreatedBy, &e.DeletedAt, &e.Version,
		&e.CreatedAt, &e.UpdatedAt, &e.PlanName, &e.PrimaryCategory, &e.AccountName,
		&e.ItemCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return Expense{}, ErrNotFound
	}
	return e, err
}

const expenseFrom = `
	FROM finance_expenses e
	JOIN finance_plans p ON p.id = e.plan_id
	JOIN finance_categories c ON c.id = e.primary_category_id
	JOIN finance_accounts a ON a.id = e.account_id
	JOIN finance_workspaces w ON w.id = e.workspace_id AND w.archived_at IS NULL
	JOIN finance_workspace_members m ON m.workspace_id = w.id AND m.user_id = $2::uuid`

// CreateExpense writes the basket, items, ledger entry and balance in one
// transaction. `client_id` replays the existing expense.
func (s *Store) CreateExpense(ctx context.Context, workspaceID, userID string, input ExpenseInput, items []ExpenseItemInput, periodID string) (Expense, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Expense{}, false, err
	}
	defer tx.Rollback(ctx)
	if err := requireWorkspaceMemberNoLock(ctx, tx, workspaceID, userID); err != nil {
		return Expense{}, false, err
	}
	description, err := normalizeExpenseDescription(input.Description)
	if err != nil {
		return Expense{}, false, err
	}
	occurred, err := parsePlanDate(input.OccurredOn)
	if err != nil {
		return Expense{}, false, err
	}
	account, err := accountRow(tx.QueryRow(ctx, `
		SELECT `+accountColumns+`
		  FROM finance_accounts a
		 WHERE a.id = $1::uuid AND a.workspace_id = $2::uuid AND a.archived_at IS NULL
		   FOR UPDATE OF a`, input.AccountID, workspaceID))
	if err != nil {
		return Expense{}, false, err
	}
	if input.ClientID != "" {
		if existing, err := s.expenseByClient(ctx, tx, workspaceID, userID, input.ClientID); err == nil {
			return existing, true, nil
		}
	}
	// Validate every item category against the plan and compute the total.
	var total int64
	normalized := make([]ExpenseItemInput, len(items))
	for i, item := range items {
		name, err := normalizeExpenseItemName(item.Name)
		if err != nil {
			return Expense{}, false, err
		}
		item.Quantity = quantizeQuantity(item.Quantity)
		amount, err := lineTotal(item.Quantity, item.UnitPriceMinor)
		if err != nil {
			return Expense{}, false, err
		}
		var ok bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM finance_categories
				 WHERE id = $1::uuid AND plan_id = $2::uuid AND archived_at IS NULL
			)`, item.CategoryID, input.PlanID).Scan(&ok); err != nil {
			return Expense{}, false, err
		}
		if !ok {
			return Expense{}, false, fmt.Errorf("%w: item category does not belong to this plan", ErrInvalid)
		}
		if err := validateExpenseSubItemTx(ctx, tx, input.PlanID, periodID, item.CategoryID, item.SubItemID, "", false); err != nil {
			return Expense{}, false, err
		}
		if strings.TrimSpace(item.SubItemID) != "" {
			canonical, _ := canonicalUUID(item.SubItemID)
			item.SubItemID = canonical
		}
		normalized[i] = item
		normalized[i].Name = name
		total += amount
	}
	primary := normalized[0].CategoryID
	var expenseID string
	err = tx.QueryRow(ctx, `
		INSERT INTO finance_expenses
		       (workspace_id, plan_id, period_id, account_id, primary_category_id,
		        description, total_minor, currency, occurred_on, client_id, created_by)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, $7, $8, $9,
		        NULLIF($10, '')::uuid, $11::uuid)
		RETURNING id`,
		workspaceID, input.PlanID, periodID, account.ID, primary, description, total,
		account.Currency, occurred, input.ClientID, userID).Scan(&expenseID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && input.ClientID != "" {
			_ = tx.Rollback(ctx)
			if existing, lookupErr := s.expenseByClientPool(ctx, workspaceID, userID, input.ClientID); lookupErr == nil {
				return existing, true, nil
			}
		}
		return Expense{}, false, mapWriteError(err)
	}
	for i, item := range normalized {
		if _, err := tx.Exec(ctx, `
			INSERT INTO finance_expense_items
			       (expense_id, category_id, sub_item_id, name, barcode, quantity,
			        unit_price_minor, amount_minor, sort_order)
			VALUES ($1::uuid, $2::uuid, $9::uuid, $3, NULLIF($4, ''), $5::numeric, $6, $7, $8)`,
			expenseID, item.CategoryID, item.Name, item.Barcode,
			fmt.Sprintf("%.3f", item.Quantity), item.UnitPriceMinor,
			mustLineTotal(item), i, nullableUUID(item.SubItemID)); err != nil {
			return Expense{}, false, mapWriteError(err)
		}
	}
	if total > 0 {
		if _, err := s.PostExpenseEntry(ctx, tx, workspaceID, account.ID, total, occurred,
			description, &expenseID, &input.PlanID, &userID); err != nil {
			return Expense{}, false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return Expense{}, false, err
	}
	expense, err := s.GetExpense(ctx, workspaceID, userID, expenseID)
	if err != nil {
		return Expense{}, false, err
	}
	return expense, false, nil
}

func mustLineTotal(item ExpenseItemInput) int64 {
	total, _ := lineTotal(quantizeQuantity(item.Quantity), item.UnitPriceMinor)
	return total
}

// GetExpenseByID resolves an expense through the caller's membership, no
// workspace id required (the route is /expenses/{id}).
func (s *Store) GetExpenseByID(ctx context.Context, userID, expenseID string) (Expense, error) {
	e, err := expenseRow(s.pool.QueryRow(ctx, `
		SELECT `+expenseColumns+`
		  FROM finance_expenses e
		  JOIN finance_plans p ON p.id = e.plan_id
		  JOIN finance_categories c ON c.id = e.primary_category_id
		  JOIN finance_accounts a ON a.id = e.account_id
		  JOIN finance_workspace_members m ON m.workspace_id = e.workspace_id AND m.user_id = $2::uuid
		 WHERE e.id = $1::uuid AND e.deleted_at IS NULL`, expenseID, userID))
	if err != nil {
		return Expense{}, err
	}
	items, err := s.expenseItems(ctx, expenseID)
	if err != nil {
		return Expense{}, err
	}
	e.Items = items
	return e, nil
}

// GetExpense returns the basket plus items.
func (s *Store) GetExpense(ctx context.Context, workspaceID, userID, expenseID string) (Expense, error) {
	e, err := expenseRow(s.pool.QueryRow(ctx, `
		SELECT `+expenseColumns+expenseFrom+`
		 WHERE e.id = $1::uuid AND e.workspace_id = $3::uuid AND e.deleted_at IS NULL`,
		expenseID, userID, workspaceID))
	if err != nil {
		return Expense{}, err
	}
	items, err := s.expenseItems(ctx, expenseID)
	if err != nil {
		return Expense{}, err
	}
	e.Items = items
	return e, nil
}

func (s *Store) expenseItems(ctx context.Context, expenseID string) ([]ExpenseItem, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT i.id, i.expense_id, i.category_id, i.name, i.barcode,
		       i.quantity::float8, i.unit_price_minor, i.amount_minor, i.sort_order,
		       c.name, i.sub_item_id, si.name
		  FROM finance_expense_items i
		  JOIN finance_categories c ON c.id = i.category_id
		  LEFT JOIN finance_category_items si ON si.id = i.sub_item_id
		 WHERE i.expense_id = $1::uuid
		 ORDER BY i.sort_order, i.id`, expenseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ExpenseItem{}
	for rows.Next() {
		var item ExpenseItem
		if err := rows.Scan(&item.ID, &item.ExpenseID, &item.CategoryID, &item.Name,
			&item.Barcode, &item.Quantity, &item.UnitPriceMinor, &item.AmountMinor,
			&item.SortOrder, &item.CategoryName, &item.SubItemID, &item.SubItemName); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// ListExpenses returns a keyset page newest-first.
func (s *Store) ListExpenses(ctx context.Context, workspaceID, userID, planID, periodID, categoryID, accountID, query, from, to, cursor string, limit int) ([]Expense, string, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	cursorDate, cursorID, err := decodeLedgerCursor(cursor)
	if err != nil {
		return nil, "", err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+expenseColumns+expenseFrom+`
		 WHERE e.workspace_id = $1::uuid AND e.deleted_at IS NULL
		   AND ($3::uuid IS NULL OR e.plan_id = $3::uuid)
		   AND ($4::uuid IS NULL OR e.period_id = $4::uuid)
		   AND ($5::uuid IS NULL OR e.primary_category_id = $5::uuid
		        OR EXISTS (SELECT 1 FROM finance_expense_items i
		                    WHERE i.expense_id = e.id AND i.category_id = $5::uuid))
		   AND ($6::uuid IS NULL OR e.account_id = $6::uuid)
		   AND ($7 = '' OR e.description ILIKE '%' || $7 || '%')
		   AND ($8::date IS NULL OR e.occurred_on >= $8::date)
		   AND ($9::date IS NULL OR e.occurred_on <= $9::date)
		   AND ($10::date IS NULL OR (e.occurred_on, e.id) < ($10::date, $11::uuid))
		 ORDER BY e.occurred_on DESC, e.id DESC
		 LIMIT $12`,
		workspaceID, userID, nullableUUID(planID), nullableUUID(periodID),
		nullableUUID(categoryID), nullableUUID(accountID), strings.TrimSpace(query),
		nullableDate(from), nullableDate(to), cursorDate, cursorID, limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := []Expense{}
	for rows.Next() {
		e, err := expenseRow(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[len(out)-1]
		next = encodeLedgerCursor(last.OccurredOn, last.ID)
	}
	return out, next, nil
}

// UpdateExpense adjusts header/items/ledger/balance in one transaction.
func (s *Store) UpdateExpense(ctx context.Context, workspaceID, userID, expenseID, periodID string, expectedVersion int, items []ExpenseItemInput, occurredOn time.Time, description string, account Account) (Expense, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Expense{}, err
	}
	defer tx.Rollback(ctx)
	current, err := expenseRow(tx.QueryRow(ctx, `
		SELECT `+expenseColumns+expenseFrom+`
		 WHERE e.id = $1::uuid AND e.workspace_id = $3::uuid AND e.deleted_at IS NULL
		   FOR UPDATE OF e`, expenseID, userID, workspaceID))
	if err != nil {
		return Expense{}, err
	}
	if current.Version != expectedVersion {
		return Expense{}, ErrVersionConflict{Current: current.Version}
	}
	var total int64
	normalized := make([]ExpenseItemInput, len(items))
	for i, item := range items {
		name, err := normalizeExpenseItemName(item.Name)
		if err != nil {
			return Expense{}, err
		}
		item.Quantity = quantizeQuantity(item.Quantity)
		amount, err := lineTotal(item.Quantity, item.UnitPriceMinor)
		if err != nil {
			return Expense{}, err
		}
		var ok bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM finance_categories
				 WHERE id = $1::uuid AND plan_id = $2::uuid
				   AND (archived_at IS NULL OR EXISTS (
				       SELECT 1 FROM finance_expense_items old
				        WHERE old.expense_id = $3::uuid AND old.category_id = $1::uuid))
			)`, item.CategoryID, current.PlanID, expenseID).Scan(&ok); err != nil {
			return Expense{}, err
		}
		if !ok {
			return Expense{}, fmt.Errorf("%w: item category does not belong to this plan", ErrInvalid)
		}
		if err := validateExpenseSubItemTx(ctx, tx, current.PlanID, periodID, item.CategoryID,
			item.SubItemID, expenseID, item.AllowHistoricalSubItem); err != nil {
			return Expense{}, err
		}
		if strings.TrimSpace(item.SubItemID) != "" {
			canonical, err := canonicalUUID(item.SubItemID)
			if err != nil {
				return Expense{}, err
			}
			item.SubItemID = canonical
		}
		normalized[i] = item
		normalized[i].Name = name
		total += amount
	}
	var oldAmount int64
	hasLedger := true
	err = tx.QueryRow(ctx, `
		SELECT amount_minor FROM finance_ledger_entries
		 WHERE expense_id = $1::uuid AND kind = 'expense' AND deleted_at IS NULL
		   FOR UPDATE`, expenseID).Scan(&oldAmount)
	if errors.Is(err, pgx.ErrNoRows) {
		hasLedger = false
	} else if err != nil {
		return Expense{}, err
	}
	switch {
	case hasLedger && total == 0:
		if _, err := tx.Exec(ctx, `
			UPDATE finance_ledger_entries
			   SET deleted_at = now(), updated_at = now()
			 WHERE expense_id = $1::uuid AND kind = 'expense' AND deleted_at IS NULL`,
			expenseID); err != nil {
			return Expense{}, err
		}
		if err := applyBalance(ctx, tx, current.AccountID, -oldAmount); err != nil {
			return Expense{}, err
		}
	case hasLedger:
		if err := adjustExpenseLedger(ctx, tx, workspaceID, expenseID, current.AccountID,
			account.ID, oldAmount, total, occurredOn, description); err != nil {
			return Expense{}, err
		}
	case total > 0:
		if _, err := s.PostExpenseEntry(ctx, tx, workspaceID, account.ID, total, occurredOn,
			description, &expenseID, &current.PlanID, &userID); err != nil {
			return Expense{}, err
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM finance_expense_items WHERE expense_id = $1::uuid`, expenseID); err != nil {
		return Expense{}, err
	}
	for i, item := range normalized {
		if _, err := tx.Exec(ctx, `
			INSERT INTO finance_expense_items
			       (expense_id, category_id, sub_item_id, name, barcode, quantity,
			        unit_price_minor, amount_minor, sort_order)
			VALUES ($1::uuid, $2::uuid, $9::uuid, $3, NULLIF($4, ''), $5::numeric, $6, $7, $8)`,
			expenseID, item.CategoryID, item.Name, item.Barcode,
			fmt.Sprintf("%.3f", item.Quantity), item.UnitPriceMinor, mustLineTotal(item), i,
			nullableUUID(item.SubItemID)); err != nil {
			return Expense{}, mapWriteError(err)
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE finance_expenses
		   SET account_id = $2::uuid, primary_category_id = $3::uuid,
		       description = $4, total_minor = $5, occurred_on = $6,
		       period_id = $7::uuid, version = version + 1, updated_at = now()
		 WHERE id = $1::uuid AND version = $8`,
		expenseID, account.ID, normalized[0].CategoryID, description, total,
		occurredOn, periodID, expectedVersion); err != nil {
		return Expense{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Expense{}, err
	}
	return s.GetExpense(ctx, workspaceID, userID, expenseID)
}

// DeleteExpense soft-deletes and reverses the ledger/balance.
func (s *Store) DeleteExpense(ctx context.Context, workspaceID, userID, expenseID string, expectedVersion int) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	current, err := expenseRow(tx.QueryRow(ctx, `
		SELECT `+expenseColumns+expenseFrom+`
		 WHERE e.id = $1::uuid AND e.workspace_id = $3::uuid AND e.deleted_at IS NULL
		   FOR UPDATE OF e`, expenseID, userID, workspaceID))
	if err != nil {
		return err
	}
	if current.Version != expectedVersion {
		return ErrVersionConflict{Current: current.Version}
	}
	var ledgerAmount int64
	hasLedger := true
	err = tx.QueryRow(ctx, `
		SELECT amount_minor FROM finance_ledger_entries
		 WHERE expense_id = $1::uuid AND kind = 'expense' AND deleted_at IS NULL
		   FOR UPDATE`, expenseID).Scan(&ledgerAmount)
	if errors.Is(err, pgx.ErrNoRows) {
		hasLedger = false
	} else if err != nil {
		return err
	}
	if hasLedger {
		if _, err := tx.Exec(ctx, `
			UPDATE finance_ledger_entries
			   SET deleted_at = now(), updated_at = now()
			 WHERE expense_id = $1::uuid AND kind = 'expense' AND deleted_at IS NULL`,
			expenseID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE finance_accounts
			   SET balance_minor = balance_minor + $2, updated_at = now()
			 WHERE id = $1::uuid`, current.AccountID, -ledgerAmount); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE finance_expenses
		   SET deleted_at = now(), version = version + 1, updated_at = now()
		 WHERE id = $1::uuid`, expenseID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// adjustExpenseLedger moves the expense entry to a (possibly new) account
// and adjusts both balances.
func adjustExpenseLedger(ctx context.Context, tx pgx.Tx, workspaceID, expenseID, oldAccountID, newAccountID string, oldSigned, newTotal int64, occurredOn time.Time, description string) error {
	newSigned := -newTotal
	if _, err := lockAccountsAllow(ctx, tx, workspaceID, oldAccountID, oldAccountID, newAccountID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE finance_ledger_entries
		   SET account_id = $2::uuid, amount_minor = $3, occurred_on = $4,
		       description = $5, counter_account_id = NULL, updated_at = now()
		 WHERE expense_id = $1::uuid AND kind = 'expense' AND deleted_at IS NULL`,
		expenseID, newAccountID, newSigned, occurredOn, description); err != nil {
		return err
	}
	if oldAccountID == newAccountID {
		return applyBalance(ctx, tx, oldAccountID, newSigned-oldSigned)
	}
	if err := applyBalance(ctx, tx, oldAccountID, -oldSigned); err != nil {
		return err
	}
	if err := applyBalance(ctx, tx, newAccountID, newSigned); err != nil {
		return err
	}
	return nil
}

func (s *Store) expenseByClient(ctx context.Context, tx pgx.Tx, workspaceID, userID, clientID string) (Expense, error) {
	e, err := expenseRow(tx.QueryRow(ctx, `
		SELECT `+expenseColumns+`
		  FROM finance_expenses e
		  JOIN finance_plans p ON p.id = e.plan_id
		  JOIN finance_categories c ON c.id = e.primary_category_id
		  JOIN finance_accounts a ON a.id = e.account_id
		  JOIN finance_workspace_members m ON m.workspace_id = e.workspace_id AND m.user_id = $3::uuid
		 WHERE e.workspace_id = $1::uuid AND e.client_id = $2::uuid AND e.deleted_at IS NULL
		 LIMIT 1`, workspaceID, clientID, userID))
	if err != nil {
		return Expense{}, err
	}
	items, err := expenseItemsTx(ctx, tx, e.ID)
	if err != nil {
		return Expense{}, err
	}
	e.Items = items
	e.ItemCount = len(items)
	return e, nil
}

func (s *Store) expenseByClientPool(ctx context.Context, workspaceID, userID, clientID string) (Expense, error) {
	e, err := expenseRow(s.pool.QueryRow(ctx, `
		SELECT `+expenseColumns+`
		  FROM finance_expenses e
		  JOIN finance_plans p ON p.id = e.plan_id
		  JOIN finance_categories c ON c.id = e.primary_category_id
		  JOIN finance_accounts a ON a.id = e.account_id
		  JOIN finance_workspace_members m ON m.workspace_id = e.workspace_id AND m.user_id = $3::uuid
		 WHERE e.workspace_id = $1::uuid AND e.client_id = $2::uuid AND e.deleted_at IS NULL
		 LIMIT 1`, workspaceID, clientID, userID))
	if err != nil {
		return Expense{}, err
	}
	items, err := s.expenseItems(ctx, e.ID)
	if err != nil {
		return Expense{}, err
	}
	e.Items = items
	e.ItemCount = len(items)
	return e, nil
}

func expenseItemsTx(ctx context.Context, tx pgx.Tx, expenseID string) ([]ExpenseItem, error) {
	rows, err := tx.Query(ctx, `
		SELECT i.id, i.expense_id, i.category_id, i.name, i.barcode,
		       i.quantity::float8, i.unit_price_minor, i.amount_minor, i.sort_order,
		       c.name, i.sub_item_id, si.name
		  FROM finance_expense_items i
		  JOIN finance_categories c ON c.id = i.category_id
		  LEFT JOIN finance_category_items si ON si.id = i.sub_item_id
		 WHERE i.expense_id = $1::uuid
		 ORDER BY i.sort_order, i.id`, expenseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ExpenseItem{}
	for rows.Next() {
		var item ExpenseItem
		if err := rows.Scan(&item.ID, &item.ExpenseID, &item.CategoryID, &item.Name,
			&item.Barcode, &item.Quantity, &item.UnitPriceMinor, &item.AmountMinor,
			&item.SortOrder, &item.CategoryName, &item.SubItemID, &item.SubItemName); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// PeriodForDate resolves the plan period containing a calendar date.
func (s *Store) PeriodForDate(ctx context.Context, planID string, date time.Time) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `
		SELECT id FROM finance_plan_periods
		 WHERE plan_id = $1::uuid AND starts_on <= $2 AND ends_on >= $2
		 ORDER BY starts_on DESC LIMIT 1`, planID, date).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrInvalid
	}
	return id, err
}

// GetAccountIncludingArchived resolves an account even after archive: a
// metadata-only expense edit must not resurrect a live-account requirement.
func (s *Store) GetAccountIncludingArchived(ctx context.Context, accountID, userID string) (Account, error) {
	return accountRow(s.pool.QueryRow(ctx, `
		SELECT `+accountColumns+`
		  FROM finance_accounts a
		  JOIN finance_workspace_members m ON m.workspace_id = a.workspace_id AND m.user_id = $2::uuid
		 WHERE a.id = $1::uuid`, accountID, userID))
}

// validateExpenseSubItemTx enforces the confirmed sub-item rule: an item
// category with period allocations must carry one; a supplied sub-item must
// belong to the item category and have a budget allocation in this expense
// period. The catalog/category joins are deliberately redundant with the
// explicit predicates: a malformed pair can never validate across categories.
//
// allowHistorical is set only by a metadata-only update: the item carries its
// existing link through even when that allocation has since been deleted, so
// the historical detail survives a description/account/date edit without
// reopening the link for new item writes.
func validateExpenseSubItemTx(ctx context.Context, tx pgx.Tx, planID, periodID, categoryID, subItemID, existingExpenseID string, allowHistorical bool) error {
	if strings.TrimSpace(subItemID) == "" {
		var allocated bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM finance_budget_subitems
				 WHERE period_id = $1::uuid AND category_id = $2::uuid
			)`, periodID, categoryID).Scan(&allocated); err != nil {
			return err
		}
		if allocated {
			// Metadata-only edits preserve history: an old free-text item is
			// allowed to stay free-text even after the category gains
			// allocations. New/replaced items remain strict.
			if allowHistorical && existingExpenseID != "" {
				var historical bool
				if err := tx.QueryRow(ctx, `
					SELECT EXISTS (
						SELECT 1 FROM finance_expense_items
						 WHERE expense_id = $1::uuid AND category_id = $2::uuid
						   AND sub_item_id IS NULL
					)`, existingExpenseID, categoryID).Scan(&historical); err != nil {
					return err
				}
				if historical {
					return nil
				}
			}
			return fmt.Errorf("%w: item sub-item is required when the category has period allocations", ErrInvalid)
		}
		return nil
	}
	canonical, err := canonicalUUID(subItemID)
	if err != nil {
		return fmt.Errorf("%w: item sub-item must be a UUID", ErrInvalid)
	}
	var ok bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			  FROM finance_category_items ci
			  JOIN finance_categories c ON c.id = ci.category_id
			  JOIN finance_budget_subitems bs
			    ON bs.category_item_id = ci.id AND bs.period_id = $4::uuid
			   AND bs.category_id = $2::uuid AND bs.category_id = ci.category_id
			 WHERE ci.id = $1::uuid AND ci.category_id = $2::uuid
			   AND c.plan_id = $3::uuid AND ci.archived_at IS NULL
		)`, canonical, categoryID, planID, periodID).Scan(&ok); err != nil {
		return err
	}
	if ok {
		return nil
	}
	if allowHistorical && existingExpenseID != "" {
		var historical bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM finance_expense_items
				 WHERE expense_id = $1::uuid AND category_id = $2::uuid
				   AND sub_item_id = $3::uuid
			)`, existingExpenseID, categoryID, canonical).Scan(&historical); err != nil {
			return err
		}
		if historical {
			return nil
		}
	}
	return fmt.Errorf("%w: item sub-item is not allocated to this category in this period", ErrInvalid)
}
