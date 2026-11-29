// finance_subitem_edges_integration_test.go — the M9 review's edge coverage:
// cascade delete, derived amounts, response shape, catalog case reuse, the
// free-text rule (no link required even with allocations), historical metadata
// links, copy re-derivation/
// idempotency, create/delete and copy contention, and plan targets.
package api_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kanatabi/lumen/internal/finance"
	"github.com/kanatabi/lumen/internal/role"
	"github.com/kanatabi/lumen/internal/scopes"
	"github.com/kanatabi/lumen/internal/store"
)

type subItemFixture struct {
	pool       *pgxpool.Pool
	svc        *finance.Service
	alice      finance.Principal
	ws         finance.Workspace
	plan       finance.Plan
	category   finance.Category
	period     finance.Period
	monthStart time.Time
	account    finance.Account
}

func newSubItemFixture(t *testing.T, tag string) *subItemFixture {
	t.Helper()
	ctx := context.Background()
	base := integrationDB(t)
	pool := freshSchema(t, base, tag)
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	svc := finance.NewService(finance.NewStore(pool), newFinanceDirectory())
	alice := finance.Principal{ID: "11111111-1111-1111-1111-111111111111", Scopes: []string{
		scopes.FinanceRead, scopes.FinanceWorkspaceManage, scopes.FinancePlanWrite,
		scopes.FinanceBudgetWrite, scopes.FinanceExpenseWrite, scopes.FinanceAnalysisRead,
	}}
	today := finance.TodayIn("Asia/Jakarta", time.Now())
	monthStart := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)

	ws, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := svc.CreatePlan(ctx, alice, ws.ID, finance.PlanInput{
		Name: "Family Monthly", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: monthStart.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	category, err := svc.CreateCategory(ctx, alice, plan.ID, finance.CategoryInput{Name: "Transport", Recurring: true})
	if err != nil {
		t.Fatal(err)
	}
	periods, err := svc.ListPeriods(ctx, alice, plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	var current finance.Period
	for _, period := range periods {
		if period.Status == finance.PeriodCurrent {
			current = period
		}
	}
	if current.ID == "" {
		t.Fatal("current period missing")
	}
	account, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Bank", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 10_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &subItemFixture{
		pool: pool, svc: svc, alice: alice, ws: ws, plan: plan, category: category,
		period: current, monthStart: monthStart, account: account,
	}
}

func (f *subItemFixture) nextPeriod(t *testing.T) finance.Period {
	t.Helper()
	ctx := context.Background()
	nextStart := f.monthStart.AddDate(0, 1, 0)
	if _, err := f.svc.EnsurePeriods(ctx, f.alice, f.plan.ID, nextStart.Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	periods, err := f.svc.ListPeriods(ctx, f.alice, f.plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, period := range periods {
		if period.StartsOn.Equal(nextStart) {
			return period
		}
	}
	t.Fatalf("next period missing (periods %+v)", periods)
	return finance.Period{}
}

func (f *subItemFixture) budgetLine(t *testing.T, periodID, lineID string) finance.BudgetLine {
	t.Helper()
	budget, err := f.svc.GetBudget(context.Background(), f.alice, periodID)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range budget.Lines {
		if line.ID == lineID {
			return line
		}
	}
	t.Fatalf("line %s missing from budget %s", lineID, periodID)
	return finance.BudgetLine{}
}

func (f *subItemFixture) lineForCategory(t *testing.T, periodID, categoryID string) finance.BudgetLine {
	t.Helper()
	budget, err := f.svc.GetBudget(context.Background(), f.alice, periodID)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range budget.Lines {
		if line.CategoryID != nil && *line.CategoryID == categoryID {
			return line
		}
	}
	t.Fatalf("no line for category %s in period %s", categoryID, periodID)
	return finance.BudgetLine{}
}

// TestFinanceBudgetLineDeleteCascadesAllocations proves deleting a line takes
// its period/category allocations with it, leaves the name catalog intact and
// lets a re-created line start clean; it also proves CreateBudgetLine derives
// its amount from surviving allocations.
func TestFinanceBudgetLineDeleteCascadesAllocations(t *testing.T) {
	f := newSubItemFixture(t, "subitemdelete")
	ctx := context.Background()

	line, err := f.svc.CreateBudgetLine(ctx, f.alice, f.period.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &f.category.ID, AmountMinor: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CreateBudgetSubItem(ctx, f.alice, f.period.ID, line.ID,
		finance.BudgetSubItemInput{Name: "Fuel", AmountMinor: 1_000_000}); err != nil {
		t.Fatal(err)
	}
	line = f.budgetLine(t, f.period.ID, line.ID)
	if line.AmountMinor != 1_000_000 || len(line.SubItems) != 1 {
		t.Fatalf("line after allocation = %+v", line)
	}
	if err := f.svc.DeleteBudgetLine(ctx, f.alice, line.ID, line.Version); err != nil {
		t.Fatal(err)
	}
	var lines, allocations, catalog int
	if err := f.pool.QueryRow(ctx,
		`SELECT count(*) FROM finance_budget_lines WHERE id = $1::uuid`, line.ID).Scan(&lines); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `
		SELECT count(*) FROM finance_budget_subitems
		 WHERE period_id = $1::uuid AND category_id = $2::uuid`,
		f.period.ID, f.category.ID).Scan(&allocations); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx,
		`SELECT count(*) FROM finance_category_items WHERE category_id = $1::uuid`,
		f.category.ID).Scan(&catalog); err != nil {
		t.Fatal(err)
	}
	if lines != 0 || allocations != 0 || catalog != 1 {
		t.Fatalf("after delete: lines %d, allocations %d, catalog %d (want 0/0/1)",
			lines, allocations, catalog)
	}

	recreated, err := f.svc.CreateBudgetLine(ctx, f.alice, f.period.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &f.category.ID, AmountMinor: 250_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if recreated.AmountMinor != 250_000 || len(recreated.SubItems) != 0 {
		t.Fatalf("re-created line = %+v (want a clean 250000 line)", recreated)
	}
	if err := f.svc.DeleteBudgetLine(ctx, f.alice, recreated.ID, recreated.Version); err != nil {
		t.Fatal(err)
	}

	// Defensive derive: allocations that survived a broken line (pre-cascade
	// data) win over the caller's amount at line creation.
	var catalogItemID string
	if err := f.pool.QueryRow(ctx, `
		INSERT INTO finance_category_items (category_id, name)
		VALUES ($1::uuid, 'Legacy') RETURNING id`, f.category.ID).Scan(&catalogItemID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO finance_budget_subitems (period_id, category_id, category_item_id, amount_minor)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 300000)`,
		f.period.ID, f.category.ID, catalogItemID); err != nil {
		t.Fatal(err)
	}
	derived, err := f.svc.CreateBudgetLine(ctx, f.alice, f.period.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &f.category.ID, AmountMinor: 999,
	})
	if err != nil {
		t.Fatal(err)
	}
	if derived.AmountMinor != 300_000 || len(derived.SubItems) != 1 ||
		derived.SubItems[0].Name != "Legacy" {
		t.Fatalf("derived line = %+v (want the 300000 allocation)", derived)
	}
	if err := f.svc.DeleteBudgetLine(ctx, f.alice, derived.ID, derived.Version); err != nil {
		t.Fatal(err)
	}
}

// TestFinanceBudgetLineUpdateReturnsSubItems proves a same-amount PATCH
// response carries the line's children, not an empty slice.
func TestFinanceBudgetLineUpdateReturnsSubItems(t *testing.T) {
	f := newSubItemFixture(t, "subitemlinepatch")
	ctx := context.Background()

	line, err := f.svc.CreateBudgetLine(ctx, f.alice, f.period.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &f.category.ID, AmountMinor: 1_500_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CreateBudgetSubItem(ctx, f.alice, f.period.ID, line.ID,
		finance.BudgetSubItemInput{Name: "Fuel", AmountMinor: 1_000_000}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CreateBudgetSubItem(ctx, f.alice, f.period.ID, line.ID,
		finance.BudgetSubItemInput{Name: "Parking", AmountMinor: 500_000, SortOrder: 1}); err != nil {
		t.Fatal(err)
	}
	line = f.budgetLine(t, f.period.ID, line.ID)
	updated, err := f.svc.UpdateBudgetLine(ctx, f.alice, line.ID, line.AmountMinor, nil, line.Version)
	if err != nil {
		t.Fatal(err)
	}
	if updated.AmountMinor != 1_500_000 || len(updated.SubItems) != 2 ||
		updated.SubItems[0].Name != "Fuel" || updated.SubItems[1].Name != "Parking" {
		t.Fatalf("PATCH response = %+v", updated)
	}
}

// TestFinanceBudgetSubItemCatalogNameReuse proves a caller's casing never
// rewrites the stored catalog name.
func TestFinanceBudgetSubItemCatalogNameReuse(t *testing.T) {
	f := newSubItemFixture(t, "subitemnamecase")
	ctx := context.Background()

	line, err := f.svc.CreateBudgetLine(ctx, f.alice, f.period.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &f.category.ID, AmountMinor: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	first, err := f.svc.CreateBudgetSubItem(ctx, f.alice, f.period.ID, line.ID,
		finance.BudgetSubItemInput{Name: "Fuel", AmountMinor: 1_000_000})
	if err != nil {
		t.Fatal(err)
	}

	next := f.nextPeriod(t)
	nextLine, err := f.svc.CreateBudgetLine(ctx, f.alice, next.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &f.category.ID, AmountMinor: 500_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.svc.CreateBudgetSubItem(ctx, f.alice, next.ID, nextLine.ID,
		finance.BudgetSubItemInput{Name: "fUeL", AmountMinor: 500_000})
	if err != nil {
		t.Fatal(err)
	}
	if second.CategoryItemID != first.CategoryItemID || second.Name != "Fuel" {
		t.Fatalf("reused catalog item = %+v, want id %s and name Fuel",
			second, first.CategoryItemID)
	}
}

// TestFinanceRecurringOnlyCopyCarriesSubItems proves the automatic copy's
// category filter still applies to allocations, and that the target line is
// re-derived from the copied allocations, never the (possibly poisoned)
// source amount.
func TestFinanceRecurringOnlyCopyCarriesSubItems(t *testing.T) {
	f := newSubItemFixture(t, "subitemcopyrecurring")
	ctx := context.Background()

	oneOff, err := f.svc.CreateCategory(ctx, f.alice, f.plan.ID, finance.CategoryInput{Name: "Gift"})
	if err != nil {
		t.Fatal(err)
	}
	recurringLine, err := f.svc.CreateBudgetLine(ctx, f.alice, f.period.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &f.category.ID, AmountMinor: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CreateBudgetSubItem(ctx, f.alice, f.period.ID, recurringLine.ID,
		finance.BudgetSubItemInput{Name: "Fuel", AmountMinor: 600_000}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CreateBudgetSubItem(ctx, f.alice, f.period.ID, recurringLine.ID,
		finance.BudgetSubItemInput{Name: "Parking", AmountMinor: 400_000, SortOrder: 1}); err != nil {
		t.Fatal(err)
	}
	oneOffLine, err := f.svc.CreateBudgetLine(ctx, f.alice, f.period.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &oneOff.ID, AmountMinor: 500_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CreateBudgetSubItem(ctx, f.alice, f.period.ID, oneOffLine.ID,
		finance.BudgetSubItemInput{Name: "Present", AmountMinor: 500_000}); err != nil {
		t.Fatal(err)
	}

	// Simulate a concurrent source edit that updated the line without its
	// allocations: the copy must not trust this amount.
	if _, err := f.pool.Exec(ctx,
		`UPDATE finance_budget_lines SET amount_minor = 777 WHERE id = $1::uuid`,
		recurringLine.ID); err != nil {
		t.Fatal(err)
	}
	currentPlan, err := f.svc.GetPlan(ctx, f.alice, f.plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	recurringOnly := finance.CopyRecurringOnly
	if _, err := f.svc.UpdatePlan(ctx, f.alice, f.plan.ID,
		finance.PlanPatch{BudgetCopyMode: &recurringOnly}, currentPlan.Version); err != nil {
		t.Fatal(err)
	}

	next := f.nextPeriod(t)
	nextBudget, err := f.svc.GetBudget(ctx, f.alice, next.ID)
	if err != nil {
		t.Fatal(err)
	}
	var copied finance.BudgetLine
	for _, line := range nextBudget.Lines {
		if line.CategoryID != nil && *line.CategoryID == f.category.ID {
			copied = line
		}
		if line.CategoryID != nil && *line.CategoryID == oneOff.ID {
			t.Fatalf("recurring_only copy carried the one-off line: %+v", line)
		}
	}
	if copied.ID == "" || copied.AmountMinor != 1_000_000 || len(copied.SubItems) != 2 {
		t.Fatalf("copied recurring line = %+v (want 1000000 from two allocations)", copied)
	}
	var oneOffAllocations int
	if err := f.pool.QueryRow(ctx, `
		SELECT count(*) FROM finance_budget_subitems
		 WHERE period_id = $1::uuid AND category_id = $2::uuid`,
		next.ID, oneOff.ID).Scan(&oneOffAllocations); err != nil {
		t.Fatal(err)
	}
	if oneOffAllocations != 0 {
		t.Fatalf("recurring_only copy carried %d one-off allocations", oneOffAllocations)
	}
}

// TestFinanceManualCopyIsIdempotentWithSubItems proves a second manual copy
// creates nothing, duplicates no allocation, and does not bump the line.
func TestFinanceManualCopyIsIdempotentWithSubItems(t *testing.T) {
	f := newSubItemFixture(t, "subitemcopydup")
	ctx := context.Background()

	line, err := f.svc.CreateBudgetLine(ctx, f.alice, f.period.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &f.category.ID, AmountMinor: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CreateBudgetSubItem(ctx, f.alice, f.period.ID, line.ID,
		finance.BudgetSubItemInput{Name: "Fuel", AmountMinor: 1_000_000}); err != nil {
		t.Fatal(err)
	}
	next := f.nextPeriod(t)
	created, skipped, err := f.svc.CopyLastPeriod(ctx, f.alice, next.ID)
	if err != nil || created != 1 || skipped != 0 {
		t.Fatalf("first copy = %d/%d, %v", created, skipped, err)
	}
	copied := f.lineForCategory(t, next.ID, f.category.ID)
	if copied.AmountMinor != 1_000_000 || len(copied.SubItems) != 1 {
		t.Fatalf("copied line = %+v", copied)
	}
	var before int
	if err := f.pool.QueryRow(ctx, `
		SELECT count(*) FROM finance_budget_subitems
		 WHERE period_id = $1::uuid AND category_id = $2::uuid`,
		next.ID, f.category.ID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	created, skipped, err = f.svc.CopyLastPeriod(ctx, f.alice, next.ID)
	if err != nil || created != 0 || skipped != 1 {
		t.Fatalf("second copy = %d/%d, %v (want a no-op)", created, skipped, err)
	}
	after := f.lineForCategory(t, next.ID, f.category.ID)
	var allocations int
	if err := f.pool.QueryRow(ctx, `
		SELECT count(*) FROM finance_budget_subitems
		 WHERE period_id = $1::uuid AND category_id = $2::uuid`,
		next.ID, f.category.ID).Scan(&allocations); err != nil {
		t.Fatal(err)
	}
	if allocations != before || allocations != 1 {
		t.Fatalf("duplicate copy allocations = %d, want %d", allocations, before)
	}
	if after.Version != copied.Version || after.AmountMinor != copied.AmountMinor {
		t.Fatalf("second copy moved the line: %+v → %+v", copied, after)
	}
}

// TestFinanceExpenseSubItemRules covers the free-text-always-legal rule, the
// description-only PATCH preserving the item link, and real foreign/cross-
// period catalog IDs.
func TestFinanceExpenseSubItemRules(t *testing.T) {
	f := newSubItemFixture(t, "subitemexpenserules")
	ctx := context.Background()

	line, err := f.svc.CreateBudgetLine(ctx, f.alice, f.period.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &f.category.ID, AmountMinor: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	fuel, err := f.svc.CreateBudgetSubItem(ctx, f.alice, f.period.ID, line.ID,
		finance.BudgetSubItemInput{Name: "Fuel", AmountMinor: 1_000_000})
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.svc.CreateCategory(ctx, f.alice, f.plan.ID, finance.CategoryInput{Name: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	otherLine, err := f.svc.CreateBudgetLine(ctx, f.alice, f.period.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &other.ID, AmountMinor: 100_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	otherSub, err := f.svc.CreateBudgetSubItem(ctx, f.alice, f.period.ID, otherLine.ID,
		finance.BudgetSubItemInput{Name: "Elsewhere", AmountMinor: 100_000})
	if err != nil {
		t.Fatal(err)
	}

	occurred := f.monthStart.Format("2006-01-02")
	expense, _, err := f.svc.CreateExpense(ctx, f.alice, finance.ExpenseInput{
		PlanID: f.plan.ID, AccountID: f.account.ID, Description: "Fuel fill", OccurredOn: occurred,
		Items: []finance.ExpenseItemInput{{
			CategoryID: f.category.ID, SubItemID: fuel.CategoryItemID, Name: "Fuel",
			Quantity: 1, UnitPriceMinor: 100_000,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(expense.Items) != 1 || expense.Items[0].SubItemID == nil ||
		*expense.Items[0].SubItemID != fuel.CategoryItemID ||
		expense.Items[0].SubItemName == nil || *expense.Items[0].SubItemName != "Fuel" {
		t.Fatalf("created expense items = %+v", expense.Items)
	}

	// Description-only PATCH must preserve the link (and therefore pass the
	// allocated-category rule).
	description := "Fuel fill (edited)"
	updated, err := f.svc.UpdateExpense(ctx, f.alice, expense.ID,
		finance.ExpensePatch{Description: &description}, expense.Version)
	if err != nil {
		t.Fatalf("description-only PATCH = %v", err)
	}
	if len(updated.Items) != 1 || updated.Items[0].SubItemID == nil ||
		*updated.Items[0].SubItemID != fuel.CategoryItemID ||
		updated.Items[0].SubItemName == nil || *updated.Items[0].SubItemName != "Fuel" {
		t.Fatalf("description PATCH lost the sub-item: %+v", updated.Items)
	}

	// A free-text item stays legal while the category has allocations: an
	// unplanned expense is the normal case, and it is stored without a link.
	freeText, _, err := f.svc.CreateExpense(ctx, f.alice, finance.ExpenseInput{
		PlanID: f.plan.ID, AccountID: f.account.ID, Description: "Free text", OccurredOn: occurred,
		Items: []finance.ExpenseItemInput{{
			CategoryID: f.category.ID, Name: "Unallocated", Quantity: 1, UnitPriceMinor: 1,
		}},
	})
	if err != nil {
		t.Fatalf("free-text item with allocations = %v", err)
	}
	if len(freeText.Items) != 1 || freeText.Items[0].SubItemID != nil ||
		freeText.Items[0].SubItemName != nil {
		t.Fatalf("free-text item carried a link: %+v", freeText.Items)
	}
	// An explicit item patch may replace the basket with free text too.
	stripped := []finance.ExpenseItemInput{{
		CategoryID: f.category.ID, Name: "Unallocated", Quantity: 1, UnitPriceMinor: 100_000,
	}}
	strippedExpense, err := f.svc.UpdateExpense(ctx, f.alice, expense.ID,
		finance.ExpensePatch{Items: &stripped}, updated.Version)
	if err != nil {
		t.Fatalf("item PATCH to free text = %v", err)
	}
	if len(strippedExpense.Items) != 1 || strippedExpense.Items[0].SubItemID != nil {
		t.Fatalf("free-text item PATCH kept a link: %+v", strippedExpense.Items)
	}
	// A supplied sub-item must still be allocated in this period: a well-formed
	// UUID that was never allocated is caller input, hence 400/ErrInvalid.
	unallocated := "99999999-9999-4999-8999-999999999999"
	if _, _, err := f.svc.CreateExpense(ctx, f.alice, finance.ExpenseInput{
		PlanID: f.plan.ID, AccountID: f.account.ID, Description: "Unallocated link", OccurredOn: occurred,
		Items: []finance.ExpenseItemInput{{
			CategoryID: f.category.ID, SubItemID: unallocated, Name: "Unallocated",
			Quantity: 1, UnitPriceMinor: 1,
		}},
	}); !errors.Is(err, finance.ErrInvalid) {
		t.Fatalf("unallocated explicit sub-item = %v, want ErrInvalid", err)
	}
	unallocatedItems := []finance.ExpenseItemInput{{
		CategoryID: f.category.ID, SubItemID: unallocated, Name: "Unallocated",
		Quantity: 1, UnitPriceMinor: 100_000,
	}}
	if _, err := f.svc.UpdateExpense(ctx, f.alice, expense.ID,
		finance.ExpensePatch{Items: &unallocatedItems}, strippedExpense.Version); !errors.Is(err, finance.ErrInvalid) {
		t.Fatalf("item PATCH with an unallocated sub-item = %v, want ErrInvalid", err)
	}

	// A real catalog row from another category is rejected.
	if _, _, err := f.svc.CreateExpense(ctx, f.alice, finance.ExpenseInput{
		PlanID: f.plan.ID, AccountID: f.account.ID, Description: "Foreign", OccurredOn: occurred,
		Items: []finance.ExpenseItemInput{{
			CategoryID: f.category.ID, SubItemID: otherSub.CategoryItemID, Name: "Foreign",
			Quantity: 1, UnitPriceMinor: 1,
		}},
	}); !errors.Is(err, finance.ErrInvalid) {
		t.Fatalf("foreign catalog id = %v, want ErrInvalid", err)
	}

	// A malformed id is caller input, not a missing row: 400, never 404.
	if _, _, err := f.svc.CreateExpense(ctx, f.alice, finance.ExpenseInput{
		PlanID: f.plan.ID, AccountID: f.account.ID, Description: "Malformed", OccurredOn: occurred,
		Items: []finance.ExpenseItemInput{{
			CategoryID: f.category.ID, SubItemID: "not-a-uuid", Name: "Malformed",
			Quantity: 1, UnitPriceMinor: 1,
		}},
	}); !errors.Is(err, finance.ErrInvalid) {
		t.Fatalf("malformed sub-item = %v, want ErrInvalid", err)
	}

	// The same catalog row in another period has no allocation there.
	nextOccurred := f.monthStart.AddDate(0, 1, 0).Format("2006-01-02")
	if _, _, err := f.svc.CreateExpense(ctx, f.alice, finance.ExpenseInput{
		PlanID: f.plan.ID, AccountID: f.account.ID, Description: "Cross period", OccurredOn: nextOccurred,
		Items: []finance.ExpenseItemInput{{
			CategoryID: f.category.ID, SubItemID: fuel.CategoryItemID, Name: "Fuel",
			Quantity: 1, UnitPriceMinor: 1,
		}},
	}); !errors.Is(err, finance.ErrInvalid) {
		t.Fatalf("cross-period sub-item = %v, want ErrInvalid", err)
	}
}

// TestFinancePlanTargetPatchEdges proves clearing, negative and malformed
// target patches.
func TestFinancePlanTargetPatchEdges(t *testing.T) {
	f := newSubItemFixture(t, "subitemtargets")
	ctx := context.Background()

	target := int64(30_000_000)
	targetDate := f.monthStart.AddDate(1, 0, 0).Format("2006-01-02")
	updated, err := f.svc.UpdatePlan(ctx, f.alice, f.plan.ID, finance.PlanPatch{
		TargetMinor: &target, TargetDate: &targetDate,
	}, f.plan.Version)
	if err != nil {
		t.Fatal(err)
	}
	if updated.TargetMinor == nil || *updated.TargetMinor != target ||
		updated.TargetDate == nil || updated.TargetDate.Format("2006-01-02") != targetDate {
		t.Fatalf("target set = %+v", updated)
	}

	zero, empty := int64(0), ""
	cleared, err := f.svc.UpdatePlan(ctx, f.alice, f.plan.ID, finance.PlanPatch{
		TargetMinor: &zero, TargetDate: &empty,
	}, updated.Version)
	if err != nil {
		t.Fatal(err)
	}
	if cleared.TargetMinor != nil || cleared.TargetDate != nil {
		t.Fatalf("target clear = %+v", cleared)
	}

	negative := int64(-1)
	if _, err := f.svc.UpdatePlan(ctx, f.alice, f.plan.ID,
		finance.PlanPatch{TargetMinor: &negative}, cleared.Version); !errors.Is(err, finance.ErrInvalid) {
		t.Fatalf("negative target = %v, want ErrInvalid", err)
	}
	badDate := "2027-02-30"
	if _, err := f.svc.UpdatePlan(ctx, f.alice, f.plan.ID,
		finance.PlanPatch{TargetDate: &badDate}, cleared.Version); !errors.Is(err, finance.ErrInvalid) {
		t.Fatalf("bad target date = %v, want ErrInvalid", err)
	}
}

// TestFinanceExpenseHistoricalSubItemAfterAllocationDelete proves a
// metadata-only PATCH keeps the item's historical link after its period
// allocation was removed, while an explicit items patch stays strict.
func TestFinanceExpenseHistoricalSubItemAfterAllocationDelete(t *testing.T) {
	f := newSubItemFixture(t, "subitemexpensehistory")
	ctx := context.Background()

	line, err := f.svc.CreateBudgetLine(ctx, f.alice, f.period.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &f.category.ID, AmountMinor: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	fuel, err := f.svc.CreateBudgetSubItem(ctx, f.alice, f.period.ID, line.ID,
		finance.BudgetSubItemInput{Name: "Fuel", AmountMinor: 1_000_000})
	if err != nil {
		t.Fatal(err)
	}
	occurred := f.monthStart.Format("2006-01-02")
	expense, _, err := f.svc.CreateExpense(ctx, f.alice, finance.ExpenseInput{
		PlanID: f.plan.ID, AccountID: f.account.ID, Description: "Fuel fill", OccurredOn: occurred,
		Items: []finance.ExpenseItemInput{{
			CategoryID: f.category.ID, SubItemID: fuel.CategoryItemID, Name: "Fuel",
			Quantity: 1, UnitPriceMinor: 100_000,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.DeleteBudgetSubItem(ctx, f.alice, fuel.ID, fuel.Version); err != nil {
		t.Fatal(err)
	}

	// The link is now history. A description-only PATCH must preserve it.
	description := "Fuel fill (historical link)"
	updated, err := f.svc.UpdateExpense(ctx, f.alice, expense.ID,
		finance.ExpensePatch{Description: &description}, expense.Version)
	if err != nil {
		t.Fatalf("metadata-only PATCH after allocation delete = %v", err)
	}
	if len(updated.Items) != 1 || updated.Items[0].SubItemID == nil ||
		*updated.Items[0].SubItemID != fuel.CategoryItemID ||
		updated.Items[0].SubItemName == nil || *updated.Items[0].SubItemName != "Fuel" {
		t.Fatalf("metadata PATCH lost the historical sub-item: %+v", updated.Items)
	}

	// An explicit items patch may not re-assert the vanished allocation.
	historical := []finance.ExpenseItemInput{{
		CategoryID: f.category.ID, SubItemID: fuel.CategoryItemID, Name: "Fuel",
		Quantity: 1, UnitPriceMinor: 100_000,
	}}
	if _, err := f.svc.UpdateExpense(ctx, f.alice, expense.ID,
		finance.ExpensePatch{Items: &historical}, updated.Version); !errors.Is(err, finance.ErrInvalid) {
		t.Fatalf("explicit historical link = %v, want ErrInvalid", err)
	}

	// An explicit free-text patch simply drops the link.
	freeText := []finance.ExpenseItemInput{{
		CategoryID: f.category.ID, Name: "Fuel", Quantity: 1, UnitPriceMinor: 100_000,
	}}
	cleared, err := f.svc.UpdateExpense(ctx, f.alice, expense.ID,
		finance.ExpensePatch{Items: &freeText}, updated.Version)
	if err != nil {
		t.Fatalf("explicit free-text patch = %v", err)
	}
	if cleared.Items[0].SubItemID != nil {
		t.Fatalf("explicit free-text patch kept a link: %+v", cleared.Items)
	}
}

// categoryBudgetRows reads the period/category projection and fails if any
// allocation lost its parent line. The latter is the orphan invariant the
// delete cascade must never break.
func categoryBudgetRows(t *testing.T, pool *pgxpool.Pool, periodID, categoryID string) (lineCount int, lineAmount int64, allocationCount int, allocated int64) {
	t.Helper()
	ctx := context.Background()
	if err := pool.QueryRow(ctx, `
		SELECT count(*), COALESCE(sum(amount_minor), 0)
		  FROM finance_budget_lines
		 WHERE period_id = $1::uuid AND category_id = $2::uuid`,
		periodID, categoryID).Scan(&lineCount, &lineAmount); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*), COALESCE(sum(amount_minor), 0)
		  FROM finance_budget_subitems
		 WHERE period_id = $1::uuid AND category_id = $2::uuid`,
		periodID, categoryID).Scan(&allocationCount, &allocated); err != nil {
		t.Fatal(err)
	}
	var orphans int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		  FROM finance_budget_subitems s
		 WHERE NOT EXISTS (
		       SELECT 1 FROM finance_budget_lines bl
		        WHERE bl.period_id = s.period_id AND bl.category_id = s.category_id)`,
	).Scan(&orphans); err != nil {
		t.Fatal(err)
	}
	if orphans != 0 {
		t.Fatalf("%d orphan allocation(s): a sub-item has no parent budget line", orphans)
	}
	return lineCount, lineAmount, allocationCount, allocated
}

func clearCategoryBudget(t *testing.T, pool *pgxpool.Pool, periodID, categoryID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		DELETE FROM finance_budget_subitems
		 WHERE period_id = $1::uuid AND category_id = $2::uuid`,
		periodID, categoryID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		DELETE FROM finance_budget_lines
		 WHERE period_id = $1::uuid AND category_id = $2::uuid`,
		periodID, categoryID); err != nil {
		t.Fatal(err)
	}
}

// TestFinanceBudgetLineCreateDeleteContention races a create against a
// versioned delete over the same period/category. The public invariants are
// checked after every round: a line's amount is the allocation sum when
// allocations exist, and a line re-created after the cascade uses the
// caller's amount instead of a stale derived one. Before DeleteBudgetLine
// took the period lock first, create could read the allocations while delete
// removed them and insert a stale line afterwards.
func TestFinanceBudgetLineCreateDeleteContention(t *testing.T) {
	f := newSubItemFixture(t, "subitemcreatedelete")
	ctx := context.Background()
	const rounds = 40

	for round := 0; round < rounds; round++ {
		clearCategoryBudget(t, f.pool, f.period.ID, f.category.ID)
		if _, err := f.svc.CreateBudgetLine(ctx, f.alice, f.period.ID, finance.BudgetLineInput{
			Kind: finance.LineExpense, CategoryID: &f.category.ID, AmountMinor: 250_000,
		}); err != nil {
			t.Fatalf("round %d: seed line = %v", round, err)
		}
		line := f.lineForCategory(t, f.period.ID, f.category.ID)
		if _, err := f.svc.CreateBudgetSubItem(ctx, f.alice, f.period.ID, line.ID,
			finance.BudgetSubItemInput{Name: "Fuel", AmountMinor: 1_000_000}); err != nil {
			t.Fatalf("round %d: seed allocation = %v", round, err)
		}
		line = f.lineForCategory(t, f.period.ID, f.category.ID)

		start := make(chan struct{})
		var wg sync.WaitGroup
		var createErr, deleteErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			// The caller's amount is deliberately tiny: if the line reappears
			// with the old derived 1_000_000, the amount went stale.
			_, createErr = f.svc.CreateBudgetLine(ctx, f.alice, f.period.ID, finance.BudgetLineInput{
				Kind: finance.LineExpense, CategoryID: &f.category.ID, AmountMinor: 1,
			})
		}()
		go func() {
			defer wg.Done()
			<-start
			deleteErr = f.svc.DeleteBudgetLine(ctx, f.alice, line.ID, line.Version)
		}()
		close(start)
		wg.Wait()

		if createErr != nil && !errors.Is(createErr, finance.ErrConflict) {
			t.Fatalf("round %d: create = %v", round, createErr)
		}
		if deleteErr != nil {
			t.Fatalf("round %d: delete = %v", round, deleteErr)
		}

		lines, lineAmount, allocations, allocated :=
			categoryBudgetRows(t, f.pool, f.period.ID, f.category.ID)
		switch {
		case lines > 1:
			t.Fatalf("round %d: %d lines for one category", round, lines)
		case allocations > 0 && (lines != 1 || lineAmount != allocated):
			t.Fatalf("round %d: stale derived amount: line %d, allocations sum %d",
				round, lineAmount, allocated)
		case lines == 1 && allocations == 0 && lineAmount != 1:
			t.Fatalf("round %d: re-created line amount %d, want the caller's 1", round, lineAmount)
		}
	}
}

// TestFinanceCopyBudgetSourceSnapshotRace races a manual copy against
// deleting the source's only allocation. The copy must see either the
// allocation or its removal, never a line amount that was read before the
// delete. CopyBudget takes FOR SHARE on the source lines in UUID order,
// which conflicts with the line lock every sub-item mutation needs.
func TestFinanceCopyBudgetSourceSnapshotRace(t *testing.T) {
	f := newSubItemFixture(t, "subitemcopyrace")
	ctx := context.Background()
	next := f.nextPeriod(t)
	const rounds = 25

	for round := 0; round < rounds; round++ {
		clearCategoryBudget(t, f.pool, f.period.ID, f.category.ID)
		clearCategoryBudget(t, f.pool, next.ID, f.category.ID)
		if _, err := f.svc.CreateBudgetLine(ctx, f.alice, f.period.ID, finance.BudgetLineInput{
			Kind: finance.LineExpense, CategoryID: &f.category.ID, AmountMinor: 1_000_000,
		}); err != nil {
			t.Fatalf("round %d: seed line = %v", round, err)
		}
		line := f.lineForCategory(t, f.period.ID, f.category.ID)
		allocation, err := f.svc.CreateBudgetSubItem(ctx, f.alice, f.period.ID, line.ID,
			finance.BudgetSubItemInput{Name: "Fuel", AmountMinor: 1_000_000})
		if err != nil {
			t.Fatalf("round %d: seed allocation = %v", round, err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		var copyErr, deleteErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, _, copyErr = f.svc.CopyLastPeriod(ctx, f.alice, next.ID)
		}()
		go func() {
			defer wg.Done()
			<-start
			deleteErr = f.svc.DeleteBudgetSubItem(ctx, f.alice, allocation.ID, allocation.Version)
		}()
		close(start)
		wg.Wait()
		if copyErr != nil || deleteErr != nil {
			t.Fatalf("round %d: copy = %v, delete = %v", round, copyErr, deleteErr)
		}

		lines, lineAmount, allocations, allocated :=
			categoryBudgetRows(t, f.pool, next.ID, f.category.ID)
		switch {
		case lines > 1:
			t.Fatalf("round %d: %d copied lines for one category", round, lines)
		case allocations > 1:
			t.Fatalf("round %d: %d copied allocations", round, allocations)
		case allocations > 0 && (lines != 1 || lineAmount != allocated):
			t.Fatalf("round %d: copied line %d != allocation sum %d", round, lineAmount, allocated)
		case lines == 1 && allocations == 0 && lineAmount != 0:
			t.Fatalf("round %d: copied line amount %d without allocations (stale source read)",
				round, lineAmount)
		}
	}
}

func TestFinanceExpenseHistoricalFreeTextMetadataEdit(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "finhistoryfree")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	svc := finance.NewService(finance.NewStore(pool), newFinanceDirectory())
	alice := analysisPrincipal("11111111-1111-1111-1111-111111111111")
	ws, plan, current := newAnalysisWorkspace(t, svc, alice, "Free history")
	category, err := svc.CreateCategory(ctx, alice, plan.ID, finance.CategoryInput{Name: "Transport"})
	if err != nil {
		t.Fatal(err)
	}
	line, err := svc.CreateBudgetLine(ctx, alice, current.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &category.ID, AmountMinor: 100_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	bank, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Bank", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	today := finance.TodayIn("Asia/Jakarta", time.Now()).Format("2006-01-02")
	expense, _, err := svc.CreateExpense(ctx, alice, finance.ExpenseInput{
		PlanID: plan.ID, AccountID: bank.ID, Description: "Old free text", OccurredOn: today,
		Items: []finance.ExpenseItemInput{{CategoryID: category.ID, Name: "Old item", Quantity: 1, UnitPriceMinor: 10_000}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateBudgetSubItem(ctx, alice, current.ID, line.ID,
		finance.BudgetSubItemInput{Name: "Fuel", AmountMinor: 100_000}); err != nil {
		t.Fatal(err)
	}
	desc := "Old free text edited"
	if _, err := svc.UpdateExpense(ctx, alice, expense.ID, finance.ExpensePatch{Description: &desc}, expense.Version); err != nil {
		t.Fatalf("metadata edit after allocation add = %v", err)
	}
	// Replacing the items with free text stays legal after the allocation
	// was added: an unplanned line needs no link.
	replaced, err := svc.UpdateExpense(ctx, alice, expense.ID, finance.ExpensePatch{
		Items: &[]finance.ExpenseItemInput{{CategoryID: category.ID, Name: "New free text", Quantity: 1, UnitPriceMinor: 10_000}},
	}, expense.Version+1)
	if err != nil {
		t.Fatalf("free-text item patch after allocation add = %v", err)
	}
	if len(replaced.Items) != 1 || replaced.Items[0].SubItemID != nil {
		t.Fatalf("free-text item patch kept a link: %+v", replaced.Items)
	}
}
