package api_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/kanatabi/lumen/internal/finance"
	"github.com/kanatabi/lumen/internal/role"
	"github.com/kanatabi/lumen/internal/scopes"
	"github.com/kanatabi/lumen/internal/store"
)

func TestFinanceExpenseBasketLifecycle(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financeexpense")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	const aliceID = "11111111-1111-1111-1111-111111111111"
	svc := finance.NewService(finance.NewStore(pool), newFinanceDirectory())
	alice := finance.Principal{ID: aliceID,
		Scopes: []string{scopes.FinanceRead, scopes.FinanceWorkspaceManage, scopes.FinanceExpenseWrite, scopes.FinancePlanWrite}}
	ws, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := svc.CreatePlan(ctx, alice, ws.ID, finance.PlanInput{
		Name: "Family Monthly", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: "2026-01-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	groceries, err := svc.CreateCategory(ctx, alice, plan.ID, finance.CategoryInput{Name: "Groceries", Recurring: true})
	if err != nil {
		t.Fatal(err)
	}
	household, err := svc.CreateCategory(ctx, alice, plan.ID, finance.CategoryInput{Name: "Household", Recurring: false})
	if err != nil {
		t.Fatal(err)
	}
	bank, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Bank", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}

	clientID := "aaaaaaaa-0000-0000-0000-000000000030"
	input := finance.ExpenseInput{
		PlanID: plan.ID, AccountID: bank.ID, Description: "Market run", OccurredOn: "2026-11-29",
		ClientID: clientID,
		Items: []finance.ExpenseItemInput{
			{CategoryID: groceries.ID, Name: "Rice", Quantity: 2, UnitPriceMinor: 1_000},
			{CategoryID: household.ID, Name: "Soap", Quantity: 1, UnitPriceMinor: 500},
		},
	}
	expense, replayed, err := svc.CreateExpense(ctx, alice, input)
	if err != nil {
		t.Fatal(err)
	}
	if replayed || expense.TotalMinor != 2_500 || len(expense.Items) != 2 {
		t.Fatalf("created = %+v, replayed %v", expense, replayed)
	}
	if expense.PrimaryCategoryID != groceries.ID || expense.PeriodID == "" {
		t.Fatalf("primary/period = %s / %s", expense.PrimaryCategoryID, expense.PeriodID)
	}
	bank, _ = svc.GetAccount(ctx, alice, bank.ID)
	if bank.BalanceMinor != 997_500 {
		t.Fatalf("bank after basket = %d", bank.BalanceMinor)
	}
	// Idempotent replay.
	replay, replayed, err := svc.CreateExpense(ctx, alice, input)
	if err != nil || !replayed || replay.ID != expense.ID || len(replay.Items) != 2 {
		t.Fatalf("expense replay = %+v %v %v", replay, replayed, err)
	}
	bank, _ = svc.GetAccount(ctx, alice, bank.ID)
	if bank.BalanceMinor != 997_500 {
		t.Fatalf("replay double-posted: %d", bank.BalanceMinor)
	}

	// A category from another plan is rejected before any write.
	other, _ := svc.CreatePlan(ctx, alice, ws.ID, finance.PlanInput{
		Name: "Trip", ScheduleType: finance.ScheduleFixed,
		StartsOn: "2027-01-01", EndsOn: "2027-01-31",
	})
	otherCategory, _ := svc.CreateCategory(ctx, alice, other.ID, finance.CategoryInput{Name: "Travel"})
	if _, _, err := svc.CreateExpense(ctx, alice, finance.ExpenseInput{
		PlanID: plan.ID, AccountID: bank.ID, Description: "bad", OccurredOn: "2026-11-29",
		Items: []finance.ExpenseItemInput{{CategoryID: otherCategory.ID, Name: "x", Quantity: 1}},
	}); !errors.Is(err, finance.ErrInvalid) {
		t.Fatalf("cross-plan item = %v, want ErrInvalid", err)
	}

	// List by plan/period/category.
	rows, _, err := svc.ListExpenses(ctx, alice, ws.ID, plan.ID, "", "", "", "", "", "", "", 10)
	if err != nil || len(rows) != 1 || rows[0].ItemCount != 2 {
		t.Fatalf("plan list = %+v, %v", rows, err)
	}
	periodRows, _, err := svc.ListPeriodExpenses(ctx, alice, expense.PeriodID, "", "", 10)
	if err != nil || len(periodRows) != 1 {
		t.Fatalf("period list = %+v, %v", periodRows, err)
	}
	catRows, _, err := svc.ListExpenses(ctx, alice, ws.ID, "", "", household.ID, "", "", "", "", "", 10)
	if err != nil || len(catRows) != 1 {
		t.Fatalf("category list = %+v, %v", catRows, err)
	}

	// Update items/description; total and ledger move atomically.
	updatedItems := []finance.ExpenseItemInput{
		{CategoryID: groceries.ID, Name: "Rice", Quantity: 3, UnitPriceMinor: 1_000},
		{CategoryID: household.ID, Name: "Soap", Quantity: 1, UnitPriceMinor: 500},
	}
	desc := "Market run (edited)"
	updated, err := svc.UpdateExpense(ctx, alice, expense.ID, finance.ExpensePatch{
		Description: &desc, Items: &updatedItems,
	}, expense.Version)
	if err != nil {
		t.Fatal(err)
	}
	if updated.TotalMinor != 3_500 || updated.Version != expense.Version+1 {
		t.Fatalf("updated = %+v", updated)
	}
	bank, _ = svc.GetAccount(ctx, alice, bank.ID)
	if bank.BalanceMinor != 996_500 {
		t.Fatalf("bank after update = %d", bank.BalanceMinor)
	}
	// Stale version conflicts.
	if _, err := svc.UpdateExpense(ctx, alice, expense.ID, finance.ExpensePatch{Description: &desc}, expense.Version); !errors.As(err, new(finance.ErrVersionConflict)) {
		t.Fatalf("stale update = %v, want ErrVersionConflict", err)
	}

	// Delete reverses the ledger and hides the row.
	if err := svc.DeleteExpense(ctx, alice, expense.ID, updated.Version); err != nil {
		t.Fatal(err)
	}
	bank, _ = svc.GetAccount(ctx, alice, bank.ID)
	if bank.BalanceMinor != 1_000_000 {
		t.Fatalf("bank after delete = %d", bank.BalanceMinor)
	}
	if _, err := svc.GetExpense(ctx, alice, expense.ID); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("deleted get = %v", err)
	}
	rows, _, _ = svc.ListExpenses(ctx, alice, ws.ID, "", "", "", "", "", "", "", "", 10)
	if len(rows) != 0 {
		t.Fatalf("deleted expense still listed: %+v", rows)
	}

	// An individual expense is a one-item basket; pagination uses the cursor.
	day := "2026-11-28"
	for i := 0; i < 3; i++ {
		if _, _, err := svc.CreateExpense(ctx, alice, finance.ExpenseInput{
			PlanID: plan.ID, AccountID: bank.ID, Description: "one", OccurredOn: day,
			Items: []finance.ExpenseItemInput{{CategoryID: groceries.ID, Name: "Item", Quantity: 1, UnitPriceMinor: 100}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	first, next, err := svc.ListExpenses(ctx, alice, ws.ID, plan.ID, "", "", "", "", "", "", "", 2)
	if err != nil || len(first) != 2 || next == "" {
		t.Fatalf("page 1 = %d, cursor %q, %v", len(first), next, err)
	}
	second, _, err := svc.ListExpenses(ctx, alice, ws.ID, plan.ID, "", "", "", "", "", "", next, 2)
	if err != nil || len(second) != 1 {
		t.Fatalf("page 2 = %d, %v", len(second), err)
	}
}

// TestFinanceExpenseEdges covers zero totals, future/omitted dates, archived
// category edits and concurrent replay.
func TestFinanceExpenseEdges(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financeexpedge")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	const aliceID = "11111111-1111-1111-1111-111111111111"
	svc := finance.NewService(finance.NewStore(pool), newFinanceDirectory())
	alice := finance.Principal{ID: aliceID,
		Scopes: []string{scopes.FinanceRead, scopes.FinanceWorkspaceManage, scopes.FinanceExpenseWrite, scopes.FinancePlanWrite}}
	ws, _ := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	plan, err := svc.CreatePlan(ctx, alice, ws.ID, finance.PlanInput{
		Name: "Family", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: "2026-01-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	cat, _ := svc.CreateCategory(ctx, alice, plan.ID, finance.CategoryInput{Name: "Free", Recurring: true})
	bank, _ := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Bank", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000,
	})
	freeItem := []finance.ExpenseItemInput{{CategoryID: cat.ID, Name: "Sample", Quantity: 1, UnitPriceMinor: 0}}
	free, _, err := svc.CreateExpense(ctx, alice, finance.ExpenseInput{
		PlanID: plan.ID, AccountID: bank.ID, Description: "Free", OccurredOn: "2026-06-01", Items: freeItem,
	})
	if err != nil || free.TotalMinor != 0 {
		t.Fatalf("free create = %+v, %v", free, err)
	}
	bank, _ = svc.GetAccount(ctx, alice, bank.ID)
	if bank.BalanceMinor != 1_000 {
		t.Fatalf("free create moved balance: %d", bank.BalanceMinor)
	}
	// Update to a positive total creates the ledger; back to zero removes it.
	paidItems := []finance.ExpenseItemInput{{CategoryID: cat.ID, Name: "Sample", Quantity: 1, UnitPriceMinor: 100}}
	paid, err := svc.UpdateExpense(ctx, alice, free.ID, finance.ExpensePatch{Items: &paidItems}, free.Version)
	if err != nil {
		t.Fatal(err)
	}
	bank, _ = svc.GetAccount(ctx, alice, bank.ID)
	if bank.BalanceMinor != 900 {
		t.Fatalf("paid update balance = %d", bank.BalanceMinor)
	}
	back, err := svc.UpdateExpense(ctx, alice, free.ID, finance.ExpensePatch{Items: &freeItem}, paid.Version)
	if err != nil {
		t.Fatal(err)
	}
	bank, _ = svc.GetAccount(ctx, alice, bank.ID)
	if bank.BalanceMinor != 1_000 {
		t.Fatalf("zero update balance = %d", bank.BalanceMinor)
	}
	if err := svc.DeleteExpense(ctx, alice, free.ID, back.Version); err != nil {
		t.Fatal(err)
	}

	// Omitted date defaults to the workspace today (Asia/Jakarta).
	defaulted, _, err := svc.CreateExpense(ctx, alice, finance.ExpenseInput{
		PlanID: plan.ID, AccountID: bank.ID, Description: "No date", Items: freeItem,
	})
	if err != nil || defaulted.OccurredOn.IsZero() {
		t.Fatalf("omitted date = %+v, %v", defaulted, err)
	}
	// A future date inside the plan generates the future period.
	future, _, err := svc.CreateExpense(ctx, alice, finance.ExpenseInput{
		PlanID: plan.ID, AccountID: bank.ID, Description: "Future", OccurredOn: "2027-06-01",
		Items: []finance.ExpenseItemInput{{CategoryID: cat.ID, Name: "Future", Quantity: 1, UnitPriceMinor: 1}},
	})
	if err != nil || future.OccurredOn.Format("2006-01-02") != "2027-06-01" {
		t.Fatalf("future expense = %+v, %v", future, err)
	}
	// An archived category still allows a metadata-only edit of an old basket.
	if err := svc.ArchiveCategory(ctx, alice, cat.ID); err != nil {
		t.Fatal(err)
	}
	desc := "Old basket edited"
	if _, err := svc.UpdateExpense(ctx, alice, future.ID, finance.ExpensePatch{Description: &desc}, future.Version); err != nil {
		t.Fatalf("archived category metadata edit = %v", err)
	}
	liveCat, _ := svc.CreateCategory(ctx, alice, plan.ID, finance.CategoryInput{Name: "Live", Recurring: true})
	// An archived account still allows a metadata-only edit (no account/total
	// move), the same as an archived category.
	oldBank, _ := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Old bank", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 500,
	})
	oldExpense, _, err := svc.CreateExpense(ctx, alice, finance.ExpenseInput{
		PlanID: plan.ID, AccountID: oldBank.ID, Description: "Old", OccurredOn: "2026-06-03",
		Items: []finance.ExpenseItemInput{{CategoryID: liveCat.ID, Name: "Old", Quantity: 1, UnitPriceMinor: 25}},
	})
	if err != nil {
		t.Fatal(err)
	}
	archive := true
	if _, err := svc.UpdateAccount(ctx, alice, oldBank.ID, finance.AccountPatch{Archived: &archive}, oldBank.Version); err != nil {
		t.Fatal(err)
	}
	oldDesc := "Old account edited"
	if _, err := svc.UpdateExpense(ctx, alice, oldExpense.ID, finance.ExpensePatch{Description: &oldDesc}, oldExpense.Version); err != nil {
		t.Fatalf("archived account metadata edit = %v", err)
	}

	// Concurrent duplicate create posts once and returns the same basket.
	clientID := "aaaaaaaa-0000-0000-0000-000000000040"
	bank2, _ := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Bank2", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000,
	})
	bankBefore, _ := svc.GetAccount(ctx, alice, bank.ID)
	bank2Before, _ := svc.GetAccount(ctx, alice, bank2.ID)
	inputs := []finance.ExpenseInput{
		{PlanID: plan.ID, AccountID: bank.ID, Description: "Duplicate", OccurredOn: "2026-06-02",
			ClientID: clientID,
			Items:    []finance.ExpenseItemInput{{CategoryID: liveCat.ID, Name: "x", Quantity: 1, UnitPriceMinor: 10}}},
		{PlanID: plan.ID, AccountID: bank2.ID, Description: "Duplicate", OccurredOn: "2026-06-02",
			ClientID: clientID,
			Items:    []finance.ExpenseItemInput{{CategoryID: liveCat.ID, Name: "x", Quantity: 1, UnitPriceMinor: 10}}},
	}
	results := make([]bool, 2)
	ids := make([]string, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func(index int) {
			defer wg.Done()
			expense, replayed, err := svc.CreateExpense(ctx, alice, inputs[index])
			results[index] = replayed
			ids[index] = expense.ID
			errs[index] = err
		}(i)
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || ids[0] != ids[1] || results[0] == results[1] {
		t.Fatalf("concurrent create = %v / %v ids %s/%s flags %v/%v", errs[0], errs[1], ids[0], ids[1], results[0], results[1])
	}
	bank, _ = svc.GetAccount(ctx, alice, bank.ID)
	bank2, _ = svc.GetAccount(ctx, alice, bank2.ID)
	if got, want := bank.BalanceMinor+bank2.BalanceMinor, bankBefore.BalanceMinor+bank2Before.BalanceMinor-10; got != want {
		t.Fatalf("concurrent debit = %d + %d = %d, want %d", bank.BalanceMinor, bank2.BalanceMinor, got, want)
	}
}
