package api_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/kanatabi/lumen/internal/finance"
	"github.com/kanatabi/lumen/internal/role"
	"github.com/kanatabi/lumen/internal/scopes"
	"github.com/kanatabi/lumen/internal/store"
)

func TestFinancePlanPeriodBudgetLifecycle(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financebudget")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	const (
		aliceID = "11111111-1111-1111-1111-111111111111"
		bobID   = "22222222-2222-2222-2222-222222222222"
	)
	directory := newFinanceDirectory()
	svc := finance.NewService(finance.NewStore(pool), directory)
	alice := finance.Principal{ID: aliceID,
		Scopes: []string{scopes.FinanceRead, scopes.FinanceWorkspaceManage, scopes.FinancePlanWrite, scopes.FinanceBudgetWrite}}
	bob := finance.Principal{ID: bobID,
		Scopes: []string{scopes.FinanceRead, scopes.FinancePlanWrite, scopes.FinanceBudgetWrite}}

	ws, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	invite, _, err := svc.CreateInvite(ctx, alice, ws.ID, "bob", "member")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AcceptInvite(ctx, bob, invite.ID); err != nil {
		t.Fatal(err)
	}

	plan, err := svc.CreatePlan(ctx, alice, ws.ID, finance.PlanInput{
		Name: "Family Monthly", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: "2027-01-25",
		BudgetCopyMode: finance.CopyRecurringOnly,
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan.StartsOn.Format("2006-01-02") != "2027-01-25" {
		t.Fatalf("plan start = %s", plan.StartsOn)
	}
	periods, err := svc.ListPeriods(ctx, alice, plan.ID)
	if err != nil || len(periods) != 1 {
		t.Fatalf("initial periods = %d, %v (want the upcoming first period)", len(periods), err)
	}

	groceries, err := svc.CreateCategory(ctx, alice, plan.ID, finance.CategoryInput{Name: "Groceries", Recurring: true})
	if err != nil {
		t.Fatal(err)
	}
	transport, err := svc.CreateCategory(ctx, alice, plan.ID, finance.CategoryInput{Name: "Transport", Recurring: false})
	if err != nil {
		t.Fatal(err)
	}

	// Planned income + two lines in January; no whole-budget PUT.
	january := periods[0]
	if _, err := svc.UpdatePlannedIncome(ctx, alice, january.ID, 1_000_000, january.Version); err != nil {
		t.Fatal(err)
	}
	januaryBudget, err := svc.GetBudget(ctx, alice, january.ID)
	if err != nil {
		t.Fatal(err)
	}
	january = januaryBudget.Period
	if _, err := svc.CreateBudgetLine(ctx, alice, january.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &groceries.ID, AmountMinor: 400_000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateBudgetLine(ctx, alice, january.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &transport.ID, AmountMinor: 100_000,
	}); err != nil {
		t.Fatal(err)
	}
	budget, err := svc.GetBudget(ctx, alice, january.ID)
	if err != nil {
		t.Fatal(err)
	}
	if budget.PlannedIncome != 1_000_000 || budget.Allocated != 500_000 || budget.Unallocated != 500_000 {
		t.Fatalf("budget arithmetic = %+v", budget)
	}

	// Generate the next periods AFTER January is filled: the copy sees the
	// planned income and the recurring category, never an empty source.
	if created, err := svc.EnsurePeriods(ctx, alice, plan.ID, "2027-03-31"); err != nil || created != 2 {
		t.Fatalf("ensure through March = %d, %v (want 2 new)", created, err)
	}
	periods, err = svc.ListPeriods(ctx, alice, plan.ID)
	if err != nil || len(periods) != 3 {
		t.Fatalf("periods after ensure = %d, %v", len(periods), err)
	}
	if got := periods[2].StartsOn.Format("2006-01-02"); got != "2027-03-25" {
		t.Fatalf("third period = %s", got)
	}

	// A new period copies planned income and only the recurring category.
	february := periods[1]
	feb, err := svc.GetBudget(ctx, alice, february.ID)
	if err != nil {
		t.Fatal(err)
	}
	if feb.PlannedIncome != 1_000_000 {
		t.Fatalf("copied income = %d", feb.PlannedIncome)
	}
	if len(feb.Lines) != 1 || feb.Lines[0].Category == nil || feb.Lines[0].Category.Name != "Groceries" {
		t.Fatalf("recurring_only copy = %+v", feb.Lines)
	}

	// A cross-plan category is rejected.
	other, err := svc.CreatePlan(ctx, alice, ws.ID, finance.PlanInput{
		Name: "Vacation 2027", ScheduleType: finance.ScheduleFixed,
		StartsOn: "2027-01-01", EndsOn: "2027-01-31", BudgetCopyMode: finance.CopyNone,
	})
	if err != nil {
		t.Fatal(err)
	}
	otherPeriods, err := svc.ListPeriods(ctx, alice, other.ID)
	if err != nil || len(otherPeriods) != 1 {
		t.Fatalf("fixed periods = %+v, %v", otherPeriods, err)
	}
	otherCategory, err := svc.CreateCategory(ctx, alice, other.ID, finance.CategoryInput{Name: "Travel", Recurring: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateBudgetLine(ctx, alice, january.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &otherCategory.ID, AmountMinor: 10_000,
	}); !errors.Is(err, finance.ErrInvalid) {
		t.Fatalf("cross-plan category = %v, want ErrInvalid", err)
	}

	// Manual copy merges missing lines only; an existing line is untouched.
	march := periods[2]
	if _, err := svc.CreateBudgetLine(ctx, alice, march.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &transport.ID, AmountMinor: 120_000,
	}); err != nil {
		t.Fatal(err)
	}
	aprilStart := time.Date(2027, time.April, 25, 0, 0, 0, 0, time.UTC)
	if _, err := svc.EnsurePeriods(ctx, alice, plan.ID, aprilStart.Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	periods, err = svc.ListPeriods(ctx, alice, plan.ID)
	if err != nil || len(periods) != 4 {
		t.Fatalf("April ensure = %d, %v", len(periods), err)
	}
	april := periods[3]
	created, skipped, err := svc.CopyLastPeriod(ctx, alice, april.ID)
	if err != nil || created != 1 || skipped != 1 {
		t.Fatalf("manual copy = created %d skipped %d, %v", created, skipped, err)
	}

	// Different lines edit independently; the same line conflicts.
	janBudget, err := svc.GetBudget(ctx, alice, january.ID)
	if err != nil {
		t.Fatal(err)
	}
	var groceriesLine, transportLine finance.BudgetLine
	for _, line := range janBudget.Lines {
		if line.CategoryID != nil && *line.CategoryID == groceries.ID {
			groceriesLine = line
		}
		if line.CategoryID != nil && *line.CategoryID == transport.ID {
			transportLine = line
		}
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = svc.UpdateBudgetLine(ctx, bob, groceriesLine.ID, 450_000, nil, groceriesLine.Version)
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = svc.UpdateBudgetLine(ctx, alice, transportLine.ID, 150_000, nil, transportLine.Version)
	}()
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("different-line edits = %v / %v, want both to succeed", errs[0], errs[1])
	}

	// Re-read the groceries line and race two writes on the SAME version.
	janBudget, err = svc.GetBudget(ctx, alice, january.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range janBudget.Lines {
		if line.CategoryID != nil && *line.CategoryID == groceries.ID {
			groceriesLine = line
		}
	}
	wg.Add(2)
	errs = make([]error, 2)
	go func() {
		defer wg.Done()
		_, errs[0] = svc.UpdateBudgetLine(ctx, alice, groceriesLine.ID, 460_000, nil, groceriesLine.Version)
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = svc.UpdateBudgetLine(ctx, bob, groceriesLine.ID, 470_000, nil, groceriesLine.Version)
	}()
	wg.Wait()
	var conflicts int
	for _, err := range errs {
		var conflict finance.ErrVersionConflict
		if errors.As(err, &conflict) {
			conflicts++
		}
	}
	if conflicts != 1 {
		t.Fatalf("same-line race = %v / %v, want exactly one conflict", errs[0], errs[1])
	}

	// The tick ensures the lookahead for active recurring plans.
	if _, err := svc.Tick(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestFinanceCopyModesAndEnsureRace covers the copy matrix, the manual merge,
// duplicate/conflict cases, debt/card line accounts, and concurrent period
// generation.
func TestFinanceCopyModesAndEnsureRace(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financecopy")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	const aliceID = "11111111-1111-1111-1111-111111111111"
	directory := newFinanceDirectory()
	svc := finance.NewService(finance.NewStore(pool), directory)
	alice := finance.Principal{ID: aliceID,
		Scopes: []string{scopes.FinanceRead, scopes.FinanceWorkspaceManage, scopes.FinancePlanWrite, scopes.FinanceBudgetWrite}}
	ws, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}

	for _, mode := range []string{finance.CopyNone, finance.CopyAll, finance.CopyRecurringOnly} {
		t.Run(mode, func(t *testing.T) {
			plan, err := svc.CreatePlan(ctx, alice, ws.ID, finance.PlanInput{
				Name: "Plan " + mode, ScheduleType: finance.ScheduleRecurring,
				Recurrence: finance.RecurMonthly, StartsOn: "2027-01-10", BudgetCopyMode: mode,
			})
			if err != nil {
				t.Fatal(err)
			}
			recurring, err := svc.CreateCategory(ctx, alice, plan.ID, finance.CategoryInput{Name: "Rent", Recurring: true})
			if err != nil {
				t.Fatal(err)
			}
			oneOff, err := svc.CreateCategory(ctx, alice, plan.ID, finance.CategoryInput{Name: "Gift", Recurring: false})
			if err != nil {
				t.Fatal(err)
			}
			periods, err := svc.ListPeriods(ctx, alice, plan.ID)
			if err != nil || len(periods) != 1 {
				t.Fatalf("january = %d, %v", len(periods), err)
			}
			jan := periods[0]
			if _, err := svc.UpdatePlannedIncome(ctx, alice, jan.ID, 1000, jan.Version); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.CreateBudgetLine(ctx, alice, jan.ID, finance.BudgetLineInput{
				Kind: finance.LineExpense, CategoryID: &recurring.ID, AmountMinor: 100,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.CreateBudgetLine(ctx, alice, jan.ID, finance.BudgetLineInput{
				Kind: finance.LineExpense, CategoryID: &oneOff.ID, AmountMinor: 50,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.EnsurePeriods(ctx, alice, plan.ID, "2027-02-28"); err != nil {
				t.Fatal(err)
			}
			periods, err = svc.ListPeriods(ctx, alice, plan.ID)
			if err != nil || len(periods) != 2 {
				t.Fatalf("february = %d, %v", len(periods), err)
			}
			feb, err := svc.GetBudget(ctx, alice, periods[1].ID)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case finance.CopyNone:
				if feb.PlannedIncome != 0 || len(feb.Lines) != 0 {
					t.Fatalf("none copied something: %+v", feb)
				}
			case finance.CopyAll:
				if feb.PlannedIncome != 1000 || len(feb.Lines) != 2 {
					t.Fatalf("all copy = %d, %d lines", feb.PlannedIncome, len(feb.Lines))
				}
			case finance.CopyRecurringOnly:
				if feb.PlannedIncome != 1000 || len(feb.Lines) != 1 ||
					feb.Lines[0].Category == nil || feb.Lines[0].Category.Name != "Rent" {
					t.Fatalf("recurring_only copy = %+v", feb)
				}
			}
		})
	}

	// Manual copy merges missing lines and copies zero income; the second
	// run is a no-op and the period version moved on the first.
	manual, err := svc.CreatePlan(ctx, alice, ws.ID, finance.PlanInput{
		Name: "Manual", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: "2027-01-10", BudgetCopyMode: finance.CopyNone,
	})
	if err != nil {
		t.Fatal(err)
	}
	cat, err := svc.CreateCategory(ctx, alice, manual.ID, finance.CategoryInput{Name: "Food", Recurring: true})
	if err != nil {
		t.Fatal(err)
	}
	periods, _ := svc.ListPeriods(ctx, alice, manual.ID)
	jan := periods[0]
	if _, err := svc.UpdatePlannedIncome(ctx, alice, jan.ID, 700, jan.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateBudgetLine(ctx, alice, jan.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &cat.ID, AmountMinor: 200,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.EnsurePeriods(ctx, alice, manual.ID, "2027-02-28"); err != nil {
		t.Fatal(err)
	}
	periods, _ = svc.ListPeriods(ctx, alice, manual.ID)
	feb := periods[1]
	before, _ := svc.GetBudget(ctx, alice, feb.ID)
	created, skipped, err := svc.CopyLastPeriod(ctx, alice, feb.ID)
	if err != nil || created != 1 || skipped != 0 {
		t.Fatalf("manual copy = %d/%d, %v", created, skipped, err)
	}
	after, _ := svc.GetBudget(ctx, alice, feb.ID)
	if after.PlannedIncome != 700 || len(after.Lines) != 1 {
		t.Fatalf("manual copy result = %+v", after)
	}
	if after.Period.Version != before.Period.Version+1 {
		t.Fatalf("copy version = %d → %d, want +1", before.Period.Version, after.Period.Version)
	}
	created, skipped, err = svc.CopyLastPeriod(ctx, alice, feb.ID)
	if err != nil || created != 0 || skipped != 1 {
		t.Fatalf("second copy = %d/%d, %v", created, skipped, err)
	}

	// Duplicate line and stale planned-income conflict.
	if _, err := svc.CreateBudgetLine(ctx, alice, jan.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &cat.ID, AmountMinor: 10,
	}); !errors.Is(err, finance.ErrConflict) {
		t.Fatalf("duplicate line = %v, want ErrConflict", err)
	}
	current, _ := svc.GetBudget(ctx, alice, jan.ID)
	if _, err := svc.UpdatePlannedIncome(ctx, alice, jan.ID, 800, current.Period.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdatePlannedIncome(ctx, alice, jan.ID, 900, current.Period.Version); !errors.As(err, new(finance.ErrVersionConflict)) {
		t.Fatalf("stale income = %v, want ErrVersionConflict", err)
	}

	// Debt/card lines: card_reserve is card-only; debt_payment allows a loan.
	if _, err := pool.Exec(ctx, `
		INSERT INTO finance_accounts (id, workspace_id, name, type, currency)
		VALUES ('aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa', $1::uuid, 'Card', 'credit_card', 'IDR'),
		       ('bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb', $1::uuid, 'Loan', 'loan', 'IDR')`, ws.ID); err != nil {
		t.Fatal(err)
	}
	cardID := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	loanID := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	if _, err := svc.CreateBudgetLine(ctx, alice, jan.ID, finance.BudgetLineInput{
		Kind: finance.LineCardReserve, AccountID: &cardID, AmountMinor: 100,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateBudgetLine(ctx, alice, jan.ID, finance.BudgetLineInput{
		Kind: finance.LineCardReserve, AccountID: &loanID, AmountMinor: 100,
	}); !errors.Is(err, finance.ErrInvalid) {
		t.Fatalf("loan card_reserve = %v, want ErrInvalid", err)
	}
	if _, err := svc.CreateBudgetLine(ctx, alice, jan.ID, finance.BudgetLineInput{
		Kind: finance.LineDebtPayment, AccountID: &loanID, AmountMinor: 100,
	}); err != nil {
		t.Fatal(err)
	}

	// Concurrent generation is idempotent: one plan row lock, one winner per
	// missing period.
	race, err := svc.CreatePlan(ctx, alice, ws.ID, finance.PlanInput{
		Name: "Race", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: "2027-01-10", BudgetCopyMode: finance.CopyNone,
	})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make([]int, 2)
	errs := make([]error, 2)
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func(index int) {
			defer wg.Done()
			results[index], errs[index] = svc.EnsurePeriods(ctx, alice, race.ID, "2027-03-31")
		}(i)
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("concurrent ensure = %v / %v", errs[0], errs[1])
	}
	if results[0]+results[1] != 2 {
		t.Fatalf("concurrent created = %d + %d, want 2 total", results[0], results[1])
	}
	racePeriods, _ := svc.ListPeriods(ctx, alice, race.ID)
	if len(racePeriods) != 3 {
		t.Fatalf("race periods = %d, want 3", len(racePeriods))
	}
	if _, err := svc.Tick(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestFinanceLazyPeriodAndTick proves the read-path ensure, the daily tick's
// 7-day lookahead/idempotency, and the five-year through bound.
func TestFinanceLazyPeriodAndTick(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financelazy")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	const aliceID = "11111111-1111-1111-1111-111111111111"
	directory := newFinanceDirectory()
	svc := finance.NewService(finance.NewStore(pool), directory)
	alice := finance.Principal{ID: aliceID,
		Scopes: []string{scopes.FinanceRead, scopes.FinanceWorkspaceManage, scopes.FinancePlanWrite, scopes.FinanceBudgetWrite}}
	ws, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	today := finance.TodayIn("Asia/Jakarta", time.Now())
	start := today.AddDate(0, 0, -14)

	plan, err := svc.CreatePlan(ctx, alice, ws.ID, finance.PlanInput{
		Name: "Weekly", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurWeekly, StartsOn: start.Format("2006-01-02"),
		BudgetCopyMode: finance.CopyNone,
	})
	if err != nil {
		t.Fatal(err)
	}
	periods, err := svc.ListPeriods(ctx, alice, plan.ID)
	if err != nil || len(periods) != 3 {
		t.Fatalf("initial weekly periods = %d, %v", len(periods), err)
	}

	// Simulate a missed tick: remove every period, then open the plan. The
	// lazy read path must recreate the set.
	if _, err := pool.Exec(ctx,
		`DELETE FROM finance_plan_periods WHERE plan_id = $1::uuid`, plan.ID); err != nil {
		t.Fatal(err)
	}
	periods, err = svc.ListPeriods(ctx, alice, plan.ID)
	if err != nil || len(periods) != 3 {
		t.Fatalf("lazy list read = %d periods, %v", len(periods), err)
	}

	// GetPlan is the other lazy read.
	if _, err := pool.Exec(ctx,
		`DELETE FROM finance_plan_periods WHERE plan_id = $1::uuid`, plan.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetPlan(ctx, alice, plan.ID); err != nil {
		t.Fatal(err)
	}
	periods, err = svc.ListPeriods(ctx, alice, plan.ID)
	if err != nil || len(periods) != 3 {
		t.Fatalf("lazy plan read = %d periods, %v", len(periods), err)
	}

	// A fixed plan's single period is recreated by a list read.
	fixed, err := svc.CreatePlan(ctx, alice, ws.ID, finance.PlanInput{
		Name: "Fixed", ScheduleType: finance.ScheduleFixed,
		StartsOn: "2027-01-01", EndsOn: "2027-01-31", BudgetCopyMode: finance.CopyNone,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`DELETE FROM finance_plan_periods WHERE plan_id = $1::uuid`, fixed.ID); err != nil {
		t.Fatal(err)
	}
	fixedPeriods, err := svc.ListPeriods(ctx, alice, fixed.ID)
	if err != nil || len(fixedPeriods) != 1 {
		t.Fatalf("fixed lazy read = %d periods, %v", len(fixedPeriods), err)
	}

	// A budget read also fills a missing current period.
	if _, err := pool.Exec(ctx,
		`DELETE FROM finance_plan_periods WHERE id = $1::uuid`, periods[2].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetBudget(ctx, alice, periods[0].ID); err != nil {
		t.Fatal(err)
	}
	periods, err = svc.ListPeriods(ctx, alice, plan.ID)
	if err != nil || len(periods) != 3 {
		t.Fatalf("lazy budget read = %d periods, %v", len(periods), err)
	}

	// The plan LIST carries the current period for the live weekly plan and
	// null for the future fixed plan (it is a pure read).
	listed, err := svc.ListPlans(ctx, alice, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range listed {
		switch row.ID {
		case plan.ID:
			if row.CurrentPeriodID == nil || *row.CurrentPeriodID != periods[2].ID {
				t.Fatalf("weekly currentPeriodId = %v, want %s", row.CurrentPeriodID, periods[2].ID)
			}
		case fixed.ID:
			if row.CurrentPeriodID != nil {
				t.Fatalf("future fixed currentPeriodId = %v, want null", *row.CurrentPeriodID)
			}
		}
	}

	// The daily tick creates next week's envelope once, and is idempotent.
	created, err := svc.Tick(ctx)
	if err != nil || created != 1 {
		t.Fatalf("tick created = %d, %v (want 1)", created, err)
	}
	created, err = svc.Tick(ctx)
	if err != nil || created != 0 {
		t.Fatalf("second tick created = %d, %v (want 0)", created, err)
	}
	periods, err = svc.ListPeriods(ctx, alice, plan.ID)
	if err != nil || len(periods) != 4 {
		t.Fatalf("tick periods = %d, %v (want 4)", len(periods), err)
	}

	// through beyond five years is rejected before the store loop.
	far := today.AddDate(6, 0, 0).Format("2006-01-02")
	if _, err := svc.EnsurePeriods(ctx, alice, plan.ID, far); !errors.Is(err, finance.ErrInvalid) {
		t.Fatalf("far through = %v, want ErrInvalid", err)
	}
}

// TestFinanceTickUsesWorkspaceZone proves the tick computes its lookahead in
// each plan's own timezone, not the server's.
func TestFinanceTickUsesWorkspaceZone(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financetick")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	const aliceID = "11111111-1111-1111-1111-111111111111"
	directory := newFinanceDirectory()
	svc := finance.NewService(finance.NewStore(pool), directory)
	alice := finance.Principal{ID: aliceID,
		Scopes: []string{scopes.FinanceRead, scopes.FinanceWorkspaceManage, scopes.FinancePlanWrite, scopes.FinanceBudgetWrite}}
	tokyo, err := svc.CreateWorkspace(ctx, alice, "Tokyo", "", "Asia/Tokyo")
	if err != nil {
		t.Fatal(err)
	}
	start := finance.TodayIn("Asia/Tokyo", time.Now()).AddDate(0, 0, -7)
	tokyoPlan, err := svc.CreatePlan(ctx, alice, tokyo.ID, finance.PlanInput{
		Name: "Tokyo Weekly", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurWeekly, StartsOn: start.Format("2006-01-02"),
		BudgetCopyMode: finance.CopyNone,
	})
	if err != nil {
		t.Fatal(err)
	}
	created, err := svc.Tick(ctx)
	if err != nil || created != 1 {
		t.Fatalf("Tokyo tick created = %d, %v (want 1)", created, err)
	}
	periods, err := svc.ListPeriods(ctx, alice, tokyoPlan.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantStart := finance.TodayIn("Asia/Tokyo", time.Now()).AddDate(0, 0, 7).Format("2006-01-02")
	found := false
	for _, period := range periods {
		if period.StartsOn.Format("2006-01-02") == wantStart {
			found = true
		}
	}
	if !found {
		t.Fatalf("Tokyo tick did not create %s (periods %+v)", wantStart, periods)
	}
	created, err = svc.Tick(ctx)
	if err != nil || created != 0 {
		t.Fatalf("Tokyo second tick = %d, %v (want 0)", created, err)
	}
}

// TestFinanceEnsureCapIsDefenceInDepth drives the store's 5,000-period cap
// directly (the API's five-year bound makes it unreachable through the
// service). The transaction rolls back; no partial periods remain.
func TestFinanceEnsureCapIsDefenceInDepth(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financecap")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	var workspaceID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO finance_workspaces (name) VALUES ('Legacy') RETURNING id`).Scan(&workspaceID); err != nil {
		t.Fatal(err)
	}
	var planID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO finance_plans (workspace_id, name, schedule_type, recurrence, starts_on, currency)
		VALUES ($1::uuid, 'Legacy weekly', 'recurring', 'weekly', '1900-01-01', 'IDR')
		RETURNING id`, workspaceID).Scan(&planID); err != nil {
		t.Fatal(err)
	}
	through := time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC)
	if _, err := finance.NewStore(pool).EnsurePeriods(ctx, planID, through); !errors.Is(err, finance.ErrInvalid) {
		t.Fatalf("cap = %v, want ErrInvalid", err)
	}
	var periods int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM finance_plan_periods WHERE plan_id = $1::uuid`, planID).Scan(&periods); err != nil {
		t.Fatal(err)
	}
	if periods != 0 {
		t.Fatalf("cap left %d partial periods, want 0 (rollback)", periods)
	}
}
