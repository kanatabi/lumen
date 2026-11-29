package finance

import (
	"context"
	"errors"
	"math"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
)

// The analysis store is read-only: it composes the existing budget, expense,
// ledger and account truths into the formulas in Tech Spec §5.8. No new table
// and no materialized view in MVP.

func (s *Store) PlanAnalysis(ctx context.Context, plan Plan, period Period, userID string, today time.Time) (PlanAnalysis, error) {
	budget, err := s.GetBudget(ctx, period.ID, userID)
	if err != nil {
		return PlanAnalysis{}, err
	}
	out := PlanAnalysis{
		PlanID: plan.ID, PlanName: plan.Name, WorkspaceID: plan.WorkspaceID,
		Currency: plan.Currency, Period: period,
		Accrual: AccrualAnalysis{
			PlannedIncome: period.PlannedIncomeMinor,
			Allocated:     budget.Allocated, Unallocated: budget.Unallocated,
			PlannedSavings: budget.PlannedSavingsMinor,
			Funded:         budget.FundedMinor, SavingsExpected: budget.SavingsExpectedMinor,
		},
	}
	for _, line := range budget.Lines {
		if line.Kind == LineExpense {
			out.Accrual.ExpenseBudget += line.AmountMinor
		} else {
			out.Accrual.DebtCommitments += line.AmountMinor
		}
	}
	out.Accrual.Spent, err = s.spentByCategory(ctx, period.ID, &out.Categories)
	if err != nil {
		return PlanAnalysis{}, err
	}
	applyBudgetToCategories(&out, budget.Lines)
	out.Accrual.BudgetRemaining = out.Accrual.ExpenseBudget - out.Accrual.Spent
	out.Savings = savingsAnalysis(out.Accrual.Funded, out.Accrual.SavingsExpected)
	// The selected plan's period is the ONLY debt window for plan analysis:
	// one resolved payment map feeds both cash and the loan rows, so
	// Cash.LoanDue and Loans[].Payment can never disagree.
	payments := debtPaymentsByAccount(budget.Lines)
	out.Cash, err = s.workspaceCash(ctx, plan.WorkspaceID, payments)
	if err != nil {
		return PlanAnalysis{}, err
	}
	out.Income, err = s.workspaceIncome(ctx, plan.WorkspaceID, period.StartsOn, period.EndsOn)
	if err != nil {
		return PlanAnalysis{}, err
	}
	out.Pace = paceAnalysis(period, today, out.Accrual.ExpenseBudget, out.Accrual.Spent)
	out.Previous, err = s.previousComparison(ctx, plan.ID, period, userID)
	if err != nil {
		return PlanAnalysis{}, err
	}
	out.Loans, err = s.loanAnalysis(ctx, plan.WorkspaceID, payments)
	if err != nil {
		return PlanAnalysis{}, err
	}
	return out, nil
}

// debtPaymentsByAccount collapses a period's debt_payment lines into the
// presence map the cash and schedule walks consume: the map key IS the
// contract. A key with 0 means "nothing due"; an absent key means the full
// outstanding balance is due.
func debtPaymentsByAccount(lines []BudgetLine) map[string]int64 {
	out := map[string]int64{}
	for _, line := range lines {
		if line.Kind == LineDebtPayment && line.AccountID != nil {
			out[*line.AccountID] += line.AmountMinor
		}
	}
	return out
}

func (s *Store) spentByCategory(ctx context.Context, periodID string, categories *[]CategoryAnalysis) (int64, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.id, c.name, COALESCE(sum(i.amount_minor), 0)
		  FROM finance_expenses e
		  JOIN finance_expense_items i ON i.expense_id = e.id
		  JOIN finance_categories c ON c.id = i.category_id
		 WHERE e.period_id = $1::uuid AND e.deleted_at IS NULL
		 GROUP BY c.id, c.name
		 ORDER BY c.name`, periodID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	total := int64(0)
	out := []CategoryAnalysis{}
	for rows.Next() {
		var row CategoryAnalysis
		if err := rows.Scan(&row.CategoryID, &row.Name, &row.SpentMinor); err != nil {
			return 0, err
		}
		total += row.SpentMinor
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	*categories = out
	return total, nil
}

func applyBudgetToCategories(out *PlanAnalysis, lines []BudgetLine) {
	budget := map[string]int64{}
	names := map[string]string{}
	for _, line := range lines {
		if line.Kind != LineExpense || line.CategoryID == nil || line.Category == nil {
			continue
		}
		budget[*line.CategoryID] += line.AmountMinor
		names[*line.CategoryID] = line.Category.Name
	}
	seen := map[string]bool{}
	for i := range out.Categories {
		row := &out.Categories[i]
		seen[row.CategoryID] = true
		row.BudgetMinor = budget[row.CategoryID]
		row.Remaining = row.BudgetMinor - row.SpentMinor
		row.Unbudgeted = row.BudgetMinor == 0 && row.SpentMinor > 0
	}
	for id, amount := range budget {
		if seen[id] {
			continue
		}
		out.Categories = append(out.Categories, CategoryAnalysis{
			CategoryID: id, Name: names[id], BudgetMinor: amount,
			SpentMinor: 0, Remaining: amount,
		})
	}
	out.Categories = sortedCategories(out.Categories)
}

func savingsAnalysis(funded, expected int64) SavingsAnalysis {
	progress := 0
	if expected > 0 {
		progress = int(math.Round(float64(funded) / float64(expected) * 100))
		if progress > 100 {
			progress = 100
		}
	}
	return SavingsAnalysis{Funded: funded, Expected: expected, ProgressPercent: progress}
}

func paceAnalysis(period Period, today time.Time, budget, spent int64) PaceAnalysis {
	start := dateOnly(period.StartsOn)
	end := dateOnly(period.EndsOn)
	today = dateOnly(today)
	days := int(end.Sub(start).Hours()/24) + 1
	if days <= 0 {
		return PaceAnalysis{}
	}
	elapsed := int(today.Sub(start).Hours()/24) + 1
	if elapsed < 0 {
		elapsed = 0
	}
	if elapsed > days {
		elapsed = days
	}
	expected := int64(0)
	if budget > 0 {
		expected = int64(math.Round(float64(budget) * float64(elapsed) / float64(days)))
	}
	return PaceAnalysis{DayOfPeriod: elapsed, DaysInPeriod: days,
		ExpectedSpent: expected, Variance: spent - expected}
}

func (s *Store) previousComparison(ctx context.Context, planID string, current Period, userID string) (*PeriodComparison, error) {
	var p Period
	err := s.pool.QueryRow(ctx, `
		SELECT id, plan_id, starts_on, ends_on, planned_income_minor, version
		  FROM finance_plan_periods
		 WHERE plan_id = $1::uuid AND ends_on < $2::date
		 ORDER BY starts_on DESC LIMIT 1`, planID, current.StartsOn).
		Scan(&p.ID, &p.PlanID, &p.StartsOn, &p.EndsOn, &p.PlannedIncomeMinor, &p.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	budget, err := s.GetBudget(ctx, p.ID, userID)
	if err != nil {
		return nil, err
	}
	var spent int64
	if err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(sum(i.amount_minor), 0)
		  FROM finance_expenses e
		  JOIN finance_expense_items i ON i.expense_id = e.id
		 WHERE e.period_id = $1::uuid AND e.deleted_at IS NULL`, p.ID).Scan(&spent); err != nil {
		return nil, err
	}
	expenseBudget := int64(0)
	for _, line := range budget.Lines {
		if line.Kind == LineExpense {
			expenseBudget += line.AmountMinor
		}
	}
	return &PeriodComparison{PeriodID: p.ID, StartsOn: p.StartsOn, EndsOn: p.EndsOn,
		ExpenseBudget: expenseBudget, Spent: spent, BudgetRemaining: expenseBudget - spent}, nil
}

// workspaceCash composes asset balances with a caller-resolved debt payment
// map. The map is the whole window rule: plan analysis passes the selected
// period's lines, workspace analysis passes the sum across every active
// plan's current period. Presence is meaningful (map key with 0 = nothing
// due; absent = outstanding), and LoanDue uses exactly the value the loan
// rows report as Payment, so the two views agree by construction.
func (s *Store) workspaceCash(ctx context.Context, workspaceID string, payments map[string]int64) (CashAnalysis, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, type, balance_minor
		  FROM finance_accounts
		 WHERE workspace_id = $1::uuid AND archived_at IS NULL
		 ORDER BY created_at, id`, workspaceID)
	if err != nil {
		return CashAnalysis{}, err
	}
	defer rows.Close()
	var out CashAnalysis
	loans := []struct {
		id   string
		owed int64
	}{}
	for rows.Next() {
		var id, kind string
		var balance int64
		if err := rows.Scan(&id, &kind, &balance); err != nil {
			return CashAnalysis{}, err
		}
		switch kind {
		case AccountCash, AccountBank, AccountEwallet:
			out.CashAvailable += balance
		case AccountCreditCard:
			out.CardDue += -balance
		case AccountLoan:
			loans = append(loans, struct {
				id   string
				owed int64
			}{id, -balance})
		}
	}
	if err := rows.Err(); err != nil {
		return CashAnalysis{}, err
	}
	for _, loan := range loans {
		due := loanPayment(loan.owed, loan.owed)
		if payment, ok := payments[loan.id]; ok {
			due = loanPayment(loan.owed, payment)
		}
		out.LoanDue += due
	}
	out.DebtDue = out.CardDue + out.LoanDue
	out.CashAfterDebt = out.CashAvailable - out.DebtDue
	return out, nil
}

// currentPlanPeriods is the SQL window shared by the workspace rollup and its
// debt map: the plan's period covering `today`, or its latest one when the
// plan has not started (or has ended) so every active plan still gets a
// summary row. The debt map additionally keeps only rows whose period really
// covers today: a future plan's commitment is not due this month.
const currentPlanPeriods = `
	SELECT DISTINCT ON (per.plan_id) per.plan_id, per.id,
	       per.starts_on, per.ends_on, per.planned_income_minor
	  FROM finance_plan_periods per
	  JOIN finance_plans p ON p.id = per.plan_id
	 WHERE p.workspace_id = $1::uuid AND p.status = 'active'
	 ORDER BY per.plan_id,
	          (per.starts_on <= $2::date AND per.ends_on >= $2::date) DESC,
	          per.starts_on DESC`

// workspaceDebtPayments sums the CURRENT-period debt_payment commitments of
// every active plan by account. A plan whose window has not arrived (or has
// ended) contributes nothing; an account with no line anywhere is absent
// from the map (the cash walk then uses its outstanding balance once).
func (s *Store) workspaceDebtPayments(ctx context.Context, workspaceID string, today time.Time) (map[string]int64, error) {
	rows, err := s.pool.Query(ctx, `
		WITH periods AS (`+currentPlanPeriods+`)
		SELECT bl.account_id, sum(bl.amount_minor)
		  FROM finance_budget_lines bl
		  JOIN periods per ON per.id = bl.period_id
		 WHERE bl.kind = 'debt_payment' AND bl.account_id IS NOT NULL
		   AND per.starts_on <= $2::date AND per.ends_on >= $2::date
		 GROUP BY bl.account_id`, workspaceID, today)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var amount int64
		if err := rows.Scan(&id, &amount); err != nil {
			return nil, err
		}
		out[id] = amount
	}
	return out, rows.Err()
}

// workspacePlanSummaries is the workspace rollup's ONE light aggregate: each
// active plan's current period with its expense/debt budget, spent,
// planned+confirmed savings sourced by the period, and confirmed/expected
// contribution targets. It deliberately does not recompute cash, income,
// previous periods or loan schedules per plan (the N+1 the old rollup had).
func (s *Store) workspacePlanSummaries(ctx context.Context, workspaceID string, today time.Time) ([]WorkspacePlanAnalysis, error) {
	rows, err := s.pool.Query(ctx, `
		WITH periods AS (`+currentPlanPeriods+`)
		SELECT p.id, p.name, per.id, per.starts_on, per.ends_on, per.planned_income_minor,
		       COALESCE(lines.expense_budget, 0), COALESCE(lines.debt_commitments, 0),
		       COALESCE(lines.allocated, 0), COALESCE(spent.amount, 0),
		       COALESCE(sourced.planned_savings, 0),
		       COALESCE(targeted.funded, 0), COALESCE(targeted.expected, 0)
		  FROM finance_plans p
		  JOIN periods per ON per.plan_id = p.id
		  LEFT JOIN LATERAL (
		      SELECT sum(amount_minor) FILTER (WHERE kind = 'expense') AS expense_budget,
		             sum(amount_minor) FILTER (WHERE kind <> 'expense') AS debt_commitments,
		             sum(amount_minor) AS allocated
		        FROM finance_budget_lines
		       WHERE period_id = per.id
		  ) lines ON true
		  LEFT JOIN LATERAL (
		      SELECT sum(i.amount_minor) AS amount
		        FROM finance_expenses e
		        JOIN finance_expense_items i ON i.expense_id = e.id
		       WHERE e.period_id = per.id AND e.deleted_at IS NULL
		  ) spent ON true
		  LEFT JOIN LATERAL (
		      SELECT sum(amount_minor) FILTER (WHERE status IN ('planned', 'confirmed')) AS planned_savings
		        FROM finance_contributions
		       WHERE source_period_id = per.id
		  ) sourced ON true
		  LEFT JOIN LATERAL (
		      SELECT sum(amount_minor) FILTER (WHERE status = 'confirmed') AS funded,
		             sum(amount_minor) FILTER (WHERE status IN ('planned', 'confirmed')) AS expected
		        FROM finance_contributions
		       WHERE target_period_id = per.id
		  ) targeted ON true
		 WHERE p.workspace_id = $1::uuid AND p.status = 'active'
		 ORDER BY p.created_at, p.id`, workspaceID, today)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WorkspacePlanAnalysis{}
	for rows.Next() {
		var row WorkspacePlanAnalysis
		var allocated int64
		if err := rows.Scan(&row.PlanID, &row.Name, &row.PeriodID, &row.PeriodStartsOn,
			&row.PeriodEndsOn, &row.PlannedIncome, &row.ExpenseBudget, &row.DebtCommitments,
			&allocated, &row.Spent, &row.PlannedSavings, &row.Funded, &row.SavingsExpected); err != nil {
			return nil, err
		}
		row.BudgetRemaining = row.ExpenseBudget - row.Spent
		// Allocated mirrors GetBudget: every budget line plus savings sourced
		// by the period.
		row.Allocated = allocated + row.PlannedSavings
		row.Unallocated = row.PlannedIncome - row.Allocated
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Store) workspaceIncome(ctx context.Context, workspaceID string, from, to time.Time) (IncomeAnalysis, error) {
	var out IncomeAnalysis
	if err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(sum(amount_minor), 0)
		  FROM finance_ledger_entries
		 WHERE workspace_id = $1::uuid AND kind = 'income' AND deleted_at IS NULL
		   AND occurred_on >= $2::date AND occurred_on <= $3::date`,
		workspaceID, from, to).Scan(&out.Earned); err != nil {
		return IncomeAnalysis{}, err
	}
	if err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(sum(c.amount_minor), 0)
		  FROM finance_contributions c
		  JOIN finance_plan_links l ON l.id = c.link_id
		 WHERE c.status = 'confirmed' AND l.purpose = 'workspace_contribution'
		   AND l.target_workspace_id = $1::uuid
		   AND c.due_on >= $2::date AND c.due_on <= $3::date`,
		workspaceID, from, to).Scan(&out.MemberContributions); err != nil {
		return IncomeAnalysis{}, err
	}
	return out, nil
}

func (s *Store) loanAnalysis(ctx context.Context, workspaceID string, payments map[string]int64) ([]LoanAnalysis, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, name, balance_minor, COALESCE(interest_rate_bps, 0)
		  FROM finance_accounts
		 WHERE workspace_id = $1::uuid AND archived_at IS NULL AND type = 'loan'
		 ORDER BY created_at, id`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LoanAnalysis{}
	for rows.Next() {
		var item LoanAnalysis
		var balance int64
		if err := rows.Scan(&item.AccountID, &item.Name, &balance, &item.RateBPS); err != nil {
			return nil, err
		}
		item.Outstanding = -balance
		// Presence, not sign: a present 0 means nothing is due; only an
		// absent line falls back to the outstanding balance. An overpaid loan
		// has a negative outstanding, so both paths resolve to zero due.
		planned := item.Outstanding
		if present, ok := payments[item.AccountID]; ok {
			planned = present
		}
		item.Payment = loanPayment(item.Outstanding, planned)
		item.Schedule, item.Truncated = loanSchedule(item.Outstanding, item.Payment, item.RateBPS)
		if len(item.Schedule) > 0 && item.Schedule[len(item.Schedule)-1].Closing == 0 {
			months := len(item.Schedule)
			item.MonthsRemaining = &months
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// loanPayment resolves one debt commitment against the signed outstanding
// balance. Presence is the caller's business (an absent line passes the
// outstanding itself); this function makes the RESULT safe: an overpaid loan
// (negative outstanding) owes nothing, and a commitment above the debt is
// capped at it. Due and loan rows both call it so they agree by construction.
func loanPayment(outstanding, planned int64) int64 {
	if outstanding <= 0 || planned <= 0 {
		return 0
	}
	return min(planned, outstanding)
}

// loanSchedule derives the amortization from the resolved payment. Payment 0
// means nothing is due and yields no rows. When the payment does not cover
// the month's interest, the single row is the honest picture: the full
// interest accrues, no principal is paid, and the closing balance grows by
// the shortfall (negative amortization) instead of pretending the payment was
// interest.
func loanSchedule(outstanding, payment int64, rateBPS int) ([]LoanInstallment, bool) {
	if outstanding <= 0 || payment <= 0 {
		return []LoanInstallment{}, false
	}
	monthly := float64(rateBPS) / 10000 / 12
	schedule := []LoanInstallment{}
	opening := outstanding
	for n := 1; n <= 600 && opening > 0; n++ {
		interest := int64(math.Round(float64(opening) * monthly))
		principal := payment - interest
		if principal <= 0 {
			schedule = append(schedule, LoanInstallment{Number: n, Opening: opening,
				Payment: payment, Principal: principal, Interest: interest,
				Closing: opening + interest - payment})
			break
		}
		if principal > opening {
			principal = opening
		}
		closing := opening - principal
		schedule = append(schedule, LoanInstallment{Number: n, Opening: opening,
			Payment: principal + interest, Principal: principal, Interest: interest, Closing: closing})
		opening = closing
		if opening == 0 {
			break
		}
	}
	truncated := opening > 0 && len(schedule) == 600
	return schedule, truncated
}

// sortedCategories delivers the API's "top categories": budgeted rows first,
// then unbudgeted spending, with highest spend first INSIDE each group (name
// breaks ties). The grouping tells the UI whether a row has an envelope; the
// spend order tells it what matters most this period.
func sortedCategories(in []CategoryAnalysis) []CategoryAnalysis {
	sort.SliceStable(in, func(i, j int) bool {
		if in[i].Unbudgeted != in[j].Unbudgeted {
			return !in[i].Unbudgeted
		}
		if in[i].SpentMinor != in[j].SpentMinor {
			return in[i].SpentMinor > in[j].SpentMinor
		}
		return in[i].Name < in[j].Name
	})
	return in
}
