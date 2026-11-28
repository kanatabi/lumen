// finance_integration_test.go — the finance schema's CHECK constraints
// against real Postgres (LUMEN_INTEGRATION=1). This file is the behavioral
// witness: the constraints actually reject the illegal shapes and accept the
// legal ones the service will use:
//   - credit cards may omit the limit, but only cards may carry one;
//   - statement/due days are card-only; interest is card/loan-only;
//   - fixed plans require an end date and reject a recurrence; the copy
//     default is none;
//   - workspace contributions are transfers to an operating account.
package api_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kanatabi/lumen/internal/role"
	"github.com/kanatabi/lumen/internal/store"
)

func financeExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec failed: %v\n%s", err, sql)
	}
}

func financeCheckViolation(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	_, err := pool.Exec(context.Background(), sql, args...)
	if err == nil {
		t.Fatalf("expected a CHECK violation, statement succeeded:\n%s", sql)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("expected SQLSTATE 23514 (check_violation), got %v\n%s", err, sql)
	}
}

func TestFinanceSchemaChecks(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financeschema")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}

	const (
		workspaceID = "11111111-1111-1111-1111-111111111111"
		planID      = "22222222-2222-2222-2222-222222222222"
		sourceID    = "33333333-3333-3333-3333-333333333333"
		operatingID = "44444444-4444-4444-4444-444444444444"
		loanID      = "55555555-5555-5555-5555-555555555555"
	)
	financeExec(t, pool,
		`INSERT INTO finance_workspaces (id, name) VALUES ($1, 'Home')`, workspaceID)

	// A credit card without a limit is legal (the limit is optional); a
	// limit on a non-card is not.
	financeExec(t, pool,
		`INSERT INTO finance_accounts (workspace_id, name, type, currency)
		 VALUES ($1, 'Card without limit', 'credit_card', 'IDR')`, workspaceID)
	financeCheckViolation(t, pool,
		`INSERT INTO finance_accounts (workspace_id, name, type, currency, credit_limit_minor)
		 VALUES ($1, 'Bank with a limit', 'bank', 'IDR', 100)`, workspaceID)

	// Statement/due days are card-only; interest is card/loan-only.
	financeCheckViolation(t, pool,
		`INSERT INTO finance_accounts (workspace_id, name, type, currency, statement_day)
		 VALUES ($1, 'Bank statement', 'bank', 'IDR', 5)`, workspaceID)
	financeCheckViolation(t, pool,
		`INSERT INTO finance_accounts (workspace_id, name, type, currency, due_day)
		 VALUES ($1, 'Bank due', 'bank', 'IDR', 5)`, workspaceID)
	financeCheckViolation(t, pool,
		`INSERT INTO finance_accounts (workspace_id, name, type, currency, interest_rate_bps)
		 VALUES ($1, 'Cash interest', 'cash', 'IDR', 100)`, workspaceID)
	financeExec(t, pool,
		`INSERT INTO finance_accounts (id, workspace_id, name, type, currency, interest_rate_bps)
		 VALUES ($1, $2, 'Source bank', 'bank', 'IDR', NULL)`, sourceID, workspaceID)
	financeExec(t, pool,
		`INSERT INTO finance_accounts (id, workspace_id, name, type, currency, interest_rate_bps)
		 VALUES ($1, $2, 'Operating bank', 'bank', 'IDR', NULL)`, operatingID, workspaceID)
	financeExec(t, pool,
		`INSERT INTO finance_accounts (id, workspace_id, name, type, currency, interest_rate_bps)
		 VALUES ($1, $2, 'Loan', 'loan', 'IDR', 100)`, loanID, workspaceID)

	// Fixed plans have no recurrence and require an end date; the copy
	// default is NONE so a new plan never silently clones a budget.
	financeExec(t, pool,
		`INSERT INTO finance_plans (id, workspace_id, name, schedule_type, starts_on, ends_on, currency)
		 VALUES ($1, $2, 'Vacation', 'fixed', '2027-01-01', '2027-01-31', 'IDR')`,
		planID, workspaceID)
	var copyMode string
	if err := pool.QueryRow(ctx,
		`SELECT budget_copy_mode FROM finance_plans WHERE id = $1`, planID).Scan(&copyMode); err != nil {
		t.Fatal(err)
	}
	if copyMode != "none" {
		t.Fatalf("budget_copy_mode default = %q, want none", copyMode)
	}
	financeCheckViolation(t, pool,
		`INSERT INTO finance_plans (workspace_id, name, schedule_type, recurrence, starts_on, ends_on, currency)
		 VALUES ($1, 'Fixed with recurrence', 'fixed', 'monthly', '2027-02-01', '2027-02-28', 'IDR')`,
		workspaceID)
	financeCheckViolation(t, pool,
		`INSERT INTO finance_plans (workspace_id, name, schedule_type, starts_on, currency)
		 VALUES ($1, 'Fixed without end', 'fixed', '2027-03-01', 'IDR')`, workspaceID)
	financeCheckViolation(t, pool,
		`INSERT INTO finance_plans (workspace_id, name, schedule_type, starts_on, ends_on, currency)
		 VALUES ($1, 'Recurring without recurrence', 'recurring', '2027-04-01', '2027-04-30', 'IDR')`,
		workspaceID)

	// Workspace contributions are transfers to an operating account; the
	// envelope mode is plan-funding only.
	financeCheckViolation(t, pool,
		`INSERT INTO finance_plan_links
		   (purpose, source_plan_id, target_workspace_id, source_account_id, target_account_id,
		    amount_minor, currency, cadence, mode, starts_on)
		 VALUES ('workspace_contribution', $1, $2, $3, $4, 1000, 'IDR', 'monthly', 'envelope', '2027-01-01')`,
		planID, workspaceID, sourceID, operatingID)
	financeExec(t, pool,
		`INSERT INTO finance_plan_links
		   (purpose, source_plan_id, target_workspace_id, source_account_id, target_account_id,
		    amount_minor, currency, cadence, mode, starts_on)
		 VALUES ('workspace_contribution', $1, $2, $3, $4, 1000, 'IDR', 'monthly', 'transfer', '2027-01-01')`,
		planID, workspaceID, sourceID, operatingID)
	financeCheckViolation(t, pool,
		`INSERT INTO finance_plan_links
		   (purpose, source_plan_id, target_plan_id, target_workspace_id,
		    amount_minor, currency, cadence, mode, starts_on)
		 VALUES ('plan_funding', $1, $1, $2, 1000, 'IDR', 'monthly', 'transfer', '2027-01-01')`,
		planID, workspaceID)
}
