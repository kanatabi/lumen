package api_test

import (
	"context"
	"testing"
	"time"

	"github.com/kanatabi/lumen/internal/finance"
	"github.com/kanatabi/lumen/internal/role"
	"github.com/kanatabi/lumen/internal/scopes"
	"github.com/kanatabi/lumen/internal/store"
)

func TestFinanceSubItemsAndTargets(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financesubitems")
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
	other, err := svc.CreateCategory(ctx, alice, plan.ID, finance.CategoryInput{Name: "Other"})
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
	line, err := svc.CreateBudgetLine(ctx, alice, current.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &category.ID, AmountMinor: 1_500_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	fuel, err := svc.CreateBudgetSubItem(ctx, alice, current.ID, line.ID,
		finance.BudgetSubItemInput{Name: "Fuel", AmountMinor: 1_000_000})
	if err != nil {
		t.Fatal(err)
	}
	parking, err := svc.CreateBudgetSubItem(ctx, alice, current.ID, line.ID,
		finance.BudgetSubItemInput{Name: "Parking", AmountMinor: 500_000})
	if err != nil {
		t.Fatal(err)
	}
	budget, err := svc.GetBudget(ctx, alice, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	var got finance.BudgetLine
	for _, candidate := range budget.Lines {
		if candidate.ID == line.ID {
			got = candidate
		}
	}
	if got.AmountMinor != 1_500_000 || len(got.SubItems) != 2 {
		t.Fatalf("line after subitems = %+v", got)
	}
	if _, err := svc.UpdateBudgetSubItem(ctx, alice, parking.ID, 400_000, parking.Version); err != nil {
		t.Fatal(err)
	}
	budget, _ = svc.GetBudget(ctx, alice, current.ID)
	var derivedLine finance.BudgetLine
	for _, candidate := range budget.Lines {
		if candidate.ID == line.ID {
			derivedLine = candidate
			if candidate.AmountMinor != 1_400_000 {
				t.Fatalf("derived total = %d", candidate.AmountMinor)
			}
		}
	}
	// A present category amount is read-only while children exist.
	if _, err := svc.UpdateBudgetLine(ctx, alice, line.ID, 1_500_000, nil, derivedLine.Version); err == nil {
		t.Fatal("derived category amount was editable")
	}

	otherLine, err := svc.CreateBudgetLine(ctx, alice, current.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &other.ID, AmountMinor: 100_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateBudgetSubItem(ctx, alice, current.ID, otherLine.ID,
		finance.BudgetSubItemInput{Name: "Elsewhere", AmountMinor: 100_000}); err != nil {
		t.Fatal(err)
	}
	bank, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Bank", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	expense, _, err := svc.CreateExpense(ctx, alice, finance.ExpenseInput{
		PlanID: plan.ID, AccountID: bank.ID, Description: "Fuel fill",
		OccurredOn: today.Format("2006-01-02"),
		Items: []finance.ExpenseItemInput{{
			CategoryID: category.ID, SubItemID: fuel.CategoryItemID, Name: "Fuel",
			Quantity: 1, UnitPriceMinor: 100_000,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(expense.Items) != 1 || expense.Items[0].SubItemName == nil ||
		*expense.Items[0].SubItemName != "Fuel" {
		t.Fatalf("expense subitem = %+v", expense.Items)
	}
	spentBudget, err := svc.GetBudget(ctx, alice, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	if spentBudget.SpentMinor != 100_000 {
		t.Fatalf("budget spent = %d, want 100000", spentBudget.SpentMinor)
	}
	if _, _, err := svc.CreateExpense(ctx, alice, finance.ExpenseInput{
		PlanID: plan.ID, AccountID: bank.ID, Description: "Wrong subitem",
		OccurredOn: today.Format("2006-01-02"),
		Items: []finance.ExpenseItemInput{{
			CategoryID: category.ID, SubItemID: otherLine.ID, Name: "Wrong",
			Quantity: 1, UnitPriceMinor: 1,
		}},
	}); err == nil {
		t.Fatal("a foreign sub-item was accepted")
	}

	if err := svc.DeleteBudgetSubItem(ctx, alice, parking.ID, parking.Version+1); err != nil {
		t.Fatal(err)
	}
	budget, _ = svc.GetBudget(ctx, alice, current.ID)
	for _, candidate := range budget.Lines {
		if candidate.ID == line.ID && candidate.AmountMinor != 1_000_000 {
			t.Fatalf("delete did not shrink total: %d", candidate.AmountMinor)
		}
	}

	// Manual copy carries the allocations into the next period.
	nextStart := monthStart.AddDate(0, 1, 0)
	if _, err := svc.EnsurePeriods(ctx, alice, plan.ID, nextStart.Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	periods, _ = svc.ListPeriods(ctx, alice, plan.ID)
	var next finance.Period
	for _, period := range periods {
		if period.StartsOn.Equal(nextStart) {
			next = period
		}
	}
	if next.ID == "" {
		t.Fatal("next period missing")
	}
	if _, _, err := svc.CopyLastPeriod(ctx, alice, next.ID); err != nil {
		t.Fatal(err)
	}
	nextBudget, _ := svc.GetBudget(ctx, alice, next.ID)
	var nextLine finance.BudgetLine
	for _, candidate := range nextBudget.Lines {
		if candidate.CategoryID != nil && *candidate.CategoryID == category.ID {
			nextLine = candidate
		}
	}
	if nextLine.ID == "" || nextLine.AmountMinor != 1_000_000 || len(nextLine.SubItems) != 1 ||
		nextLine.SubItems[0].Name != "Fuel" {
		t.Fatalf("copied subitems = %+v", nextLine)
	}

	// Plan target round-trip.
	target := int64(30_000_000)
	targetDate := monthStart.AddDate(1, 0, 0).Format("2006-01-02")
	updated, err := svc.UpdatePlan(ctx, alice, plan.ID, finance.PlanPatch{
		TargetMinor: &target, TargetDate: &targetDate,
	}, plan.Version)
	if err != nil {
		t.Fatal(err)
	}
	if updated.TargetMinor == nil || *updated.TargetMinor != target ||
		updated.TargetDate == nil || updated.TargetDate.Format("2006-01-02") != targetDate {
		t.Fatalf("plan target = %+v", updated)
	}

	// Automatic period copy carries the allocations too.
	copyAll := finance.CopyAll
	allPlan, err := svc.UpdatePlan(ctx, alice, plan.ID, finance.PlanPatch{
		BudgetCopyMode: &copyAll,
	}, updated.Version)
	if err != nil {
		t.Fatal(err)
	}
	farStart := monthStart.AddDate(0, 2, 0)
	if _, err := svc.EnsurePeriods(ctx, alice, plan.ID, farStart.Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	periods, _ = svc.ListPeriods(ctx, alice, plan.ID)
	var far finance.Period
	for _, period := range periods {
		if period.StartsOn.Equal(farStart) {
			far = period
		}
	}
	farBudget, _ := svc.GetBudget(ctx, alice, far.ID)
	var farLine finance.BudgetLine
	for _, candidate := range farBudget.Lines {
		if candidate.CategoryID != nil && *candidate.CategoryID == category.ID {
			farLine = candidate
		}
	}
	if farLine.ID == "" || farLine.AmountMinor != 1_000_000 || len(farLine.SubItems) != 1 {
		t.Fatalf("automatic copy subitems = %+v (plan %s)", farLine, allPlan.ID)
	}
}
