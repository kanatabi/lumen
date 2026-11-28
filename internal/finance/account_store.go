package finance

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

func accountRow(row pgx.Row) (Account, error) {
	var a Account
	err := row.Scan(&a.ID, &a.WorkspaceID, &a.Name, &a.Type, &a.Currency,
		&a.OpeningBalanceMinor, &a.BalanceMinor, &a.CreditLimitMinor,
		&a.StatementDay, &a.DueDay, &a.InterestRateBPS, &a.ArchivedAt,
		&a.Version, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Account{}, ErrNotFound
	}
	return a, err
}

const accountColumns = `a.id, a.workspace_id, a.name, a.type, a.currency,
	a.opening_balance_minor, a.balance_minor, a.credit_limit_minor,
	a.statement_day, a.due_day, a.interest_rate_bps, a.archived_at,
	a.version, a.created_at`

const accountColumnsBare = `id, workspace_id, name, type, currency,
	opening_balance_minor, balance_minor, credit_limit_minor,
	statement_day, due_day, interest_rate_bps, archived_at,
	version, created_at`

// ListAccounts returns the workspace's live accounts.
func (s *Store) ListAccounts(ctx context.Context, workspaceID, userID string) ([]Account, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+accountColumns+`
		  FROM finance_accounts a
		  JOIN finance_workspaces w ON w.id = a.workspace_id AND w.archived_at IS NULL
		  JOIN finance_workspace_members m ON m.workspace_id = w.id AND m.user_id = $2::uuid
		 WHERE a.workspace_id = $1::uuid AND a.archived_at IS NULL
		 ORDER BY a.created_at, a.id`, workspaceID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Account{}
	for rows.Next() {
		a, err := accountRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetAccount resolves one live account through the caller's membership.
func (s *Store) GetAccount(ctx context.Context, accountID, userID string) (Account, error) {
	return accountRow(s.pool.QueryRow(ctx, `
		SELECT `+accountColumns+`
		  FROM finance_accounts a
		  JOIN finance_workspaces w ON w.id = a.workspace_id AND w.archived_at IS NULL
		  JOIN finance_workspace_members m ON m.workspace_id = w.id AND m.user_id = $2::uuid
		 WHERE a.id = $1::uuid AND a.archived_at IS NULL`, accountID, userID))
}

// CreateAccount inserts an account with its opening projection. No ledger row
// is written for the opening balance.
func (s *Store) CreateAccount(ctx context.Context, workspaceID, userID string, input AccountInput) (Account, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Account{}, err
	}
	defer tx.Rollback(ctx)
	if _, _, err := requireWorkspaceMember(ctx, tx, workspaceID, userID); err != nil {
		return Account{}, err
	}
	a, err := accountRow(tx.QueryRow(ctx, `
		INSERT INTO finance_accounts
		       (workspace_id, name, type, currency, opening_balance_minor, balance_minor,
		        credit_limit_minor, statement_day, due_day, interest_rate_bps)
		VALUES ($1::uuid, $2, $3, $4, $5, $5, $6, $7, $8, $9)
		RETURNING `+accountColumnsBare,
		workspaceID, input.Name, input.Type, input.Currency, input.OpeningBalanceMinor,
		input.CreditLimitMinor, input.StatementDay, input.DueDay, input.InterestRateBPS))
	if err != nil {
		return Account{}, mapWriteError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Account{}, err
	}
	return a, nil
}

// UpdateAccount applies a validated snapshot with optimistic concurrency.
// Opening balance changes are refused once the account has ledger history.
func (s *Store) UpdateAccount(ctx context.Context, accountID, userID string, input AccountInput, archived bool, expectedVersion int) (Account, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Account{}, err
	}
	defer tx.Rollback(ctx)
	current, err := accountRow(tx.QueryRow(ctx, `
		SELECT `+accountColumns+`
		  FROM finance_accounts a
		  JOIN finance_workspaces w ON w.id = a.workspace_id AND w.archived_at IS NULL
		  JOIN finance_workspace_members m ON m.workspace_id = w.id AND m.user_id = $2::uuid
		 WHERE a.id = $1::uuid
		   FOR UPDATE OF a`, accountID, userID))
	if err != nil {
		return Account{}, err
	}
	if current.Version != expectedVersion {
		return Account{}, ErrVersionConflict{Current: current.Version}
	}
	if input.OpeningBalanceMinor != current.OpeningBalanceMinor {
		var entries int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM finance_ledger_entries
			 WHERE account_id = $1::uuid AND deleted_at IS NULL`, accountID).Scan(&entries); err != nil {
			return Account{}, err
		}
		if entries > 0 {
			return Account{}, ErrConflict
		}
	}
	// Opening + ledger sum is the source of truth after an allowed opening
	// change (there are no entries, so the sum is zero).
	var balance int64
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(sum(amount_minor), 0)
		  FROM finance_ledger_entries
		 WHERE account_id = $1::uuid AND deleted_at IS NULL`, accountID).Scan(&balance); err != nil {
		return Account{}, err
	}
	balance += input.OpeningBalanceMinor
	a, err := accountRow(tx.QueryRow(ctx, `
		UPDATE finance_accounts
		   SET name = $2, opening_balance_minor = $3, balance_minor = $4,
		       credit_limit_minor = $5, statement_day = $6, due_day = $7,
		       interest_rate_bps = $8,
		       archived_at = CASE WHEN $9::boolean THEN now() ELSE NULL END,
		       version = version + 1, updated_at = now()
		 WHERE id = $1::uuid AND version = $10
		 RETURNING `+accountColumnsBare,
		accountID, input.Name, input.OpeningBalanceMinor, balance,
		input.CreditLimitMinor, input.StatementDay, input.DueDay, input.InterestRateBPS,
		archived, expectedVersion))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Account{}, ErrVersionConflict{Current: current.Version}
		}
		return Account{}, mapWriteError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Account{}, err
	}
	return a, nil
}
