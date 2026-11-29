// finance_household_integration_test.go — the M8 household smoke against real
// Postgres. One family walks the whole loop the finance surfaces compose:
// workspace membership, a recurring plan, a budget, actual money movement, a
// plan-funding envelope and the analysis read model. The M6 suites own the
// formula edge cases; this file proves the happy path a household actually
// walks, and that a plain member sees the same coherent picture.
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

func TestFinanceHouseholdSmoke(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financehousehold")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}

	const (
		aliceID = "11111111-1111-1111-1111-111111111111"
		bobID   = "22222222-2222-2222-2222-222222222222"
	)
	svc := finance.NewService(finance.NewStore(pool), newFinanceDirectory())
	alice := finance.Principal{ID: aliceID, Username: "alice", Scopes: []string{
		scopes.FinanceRead, scopes.FinanceWorkspaceManage, scopes.FinancePlanWrite,
		scopes.FinanceBudgetWrite, scopes.FinanceExpenseWrite,
		scopes.FinanceContributionWrite, scopes.FinanceAnalysisRead,
	}}
	bob := finance.Principal{ID: bobID, Username: "bob", Scopes: []string{
		scopes.FinanceRead, scopes.FinanceAnalysisRead,
	}}

	today := finance.TodayIn("Asia/Jakarta", time.Now())
	todayText := today.Format("2006-01-02")
	monthStart := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)

	// 1. Alice creates the household; Bob joins as a plain member.
	workspace, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	invite, created, err := svc.CreateInvite(ctx, alice, workspace.ID, "bob", "member")
	if err != nil || !created {
		t.Fatalf("invite bob: created=%v err=%v", created, err)
	}
	if _, err := svc.AcceptInvite(ctx, bob, invite.ID); err != nil {
		t.Fatal(err)
	}
	joined, err := svc.GetWorkspace(ctx, bob, workspace.ID)
	if err != nil || joined.Role != "member" {
		t.Fatalf("bob workspace = %+v, %v", joined, err)
	}

	// 2. The recurring household plan, a fixed savings target in the same
	// workspace, the budget category, and the two money accounts.
	plan, err := svc.CreatePlan(ctx, alice, workspace.ID, finance.PlanInput{
		Name: "Family Monthly", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: monthStart.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	target, err := svc.CreatePlan(ctx, alice, workspace.ID, finance.PlanInput{
		Name: "Family Vacation", ScheduleType: finance.ScheduleFixed,
		StartsOn: monthStart.Format("2006-01-02"),
		EndsOn:   monthStart.AddDate(1, 0, -1).Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	category, err := svc.CreateCategory(ctx, alice, plan.ID, finance.CategoryInput{
		Name: "Groceries", Recurring: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	bank, err := svc.CreateAccount(ctx, alice, workspace.ID, finance.AccountInput{
		Name: "Bank", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	card, err := svc.CreateAccount(ctx, alice, workspace.ID, finance.AccountInput{
		Name: "Credit Card", Type: finance.AccountCreditCard, Currency: "IDR", OpeningBalanceMinor: -100_000,
	})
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

	// 3. Plan the month: 2M income, 500k groceries, 100k card commitment.
	current, err = svc.UpdatePlannedIncome(ctx, alice, current.ID, 2_000_000, current.Version)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateBudgetLine(ctx, alice, current.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &category.ID, AmountMinor: 500_000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateBudgetLine(ctx, alice, current.ID, finance.BudgetLineInput{
		Kind: finance.LineDebtPayment, AccountID: &card.ID, AmountMinor: 100_000,
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Actual money: 1M income, a 250k grocery basket, and a 50k card
	// principal payment out of the bank account.
	if _, _, err := svc.PostIncome(ctx, alice, workspace.ID, bank.ID, 1_000_000,
		todayText, "Salary", ""); err != nil {
		t.Fatal(err)
	}
	expense, _, err := svc.CreateExpense(ctx, alice, finance.ExpenseInput{
		PlanID: plan.ID, AccountID: bank.ID, Description: "Weekly market",
		OccurredOn: todayText,
		Items: []finance.ExpenseItemInput{{
			CategoryID: category.ID, Name: "Groceries", Quantity: 1, UnitPriceMinor: 250_000,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if expense.TotalMinor != 250_000 {
		t.Fatalf("expense total = %d, want 250000", expense.TotalMinor)
	}
	if _, _, err := svc.PostDebtPayment(ctx, alice, workspace.ID, bank.ID, card.ID,
		50_000, 0, todayText, "Card principal", ""); err != nil {
		t.Fatal(err)
	}
	bank, err = svc.GetAccount(ctx, alice, bank.ID)
	if err != nil {
		t.Fatal(err)
	}
	card, err = svc.GetAccount(ctx, alice, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	// 1M opening + 1M income - 250k groceries - 50k card principal.
	if bank.BalanceMinor != 1_700_000 {
		t.Fatalf("bank balance = %d, want 1700000", bank.BalanceMinor)
	}
	// -100k opening + 50k principal = 50k still owed.
	if card.BalanceMinor != -50_000 {
		t.Fatalf("card balance = %d, want -50000", card.BalanceMinor)
	}

	// 5. Fund the vacation target from the household plan with a 100k
	// envelope contribution; envelope mode deliberately moves no money.
	link, err := svc.CreateLink(ctx, alice, plan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: target.ID,
		AmountMinor: 100_000, Cadence: finance.CadenceOneOff, Mode: finance.LinkEnvelope,
		StartsOn: todayText,
	})
	if err != nil {
		t.Fatal(err)
	}
	page, err := svc.ListContributions(ctx, alice, workspace.ID, plan.ID, link.ID,
		"", "", "", "", "", "", 0)
	if err != nil || len(page.Contributions) != 1 {
		t.Fatalf("planned contributions = %+v, %v", page.Contributions, err)
	}
	planned := page.Contributions[0]
	if planned.Status != finance.ContributionPlanned || planned.AmountMinor != 100_000 {
		t.Fatalf("planned contribution = %+v", planned)
	}
	confirmed, err := svc.ConfirmContribution(ctx, alice, planned.ID)
	if err != nil {
		t.Fatal(err)
	}
	if confirmed.Status != finance.ContributionConfirmed ||
		confirmed.SourceEntryID != nil || confirmed.TargetEntryID != nil {
		t.Fatalf("envelope confirmation = %+v", confirmed)
	}
	targetPeriods, err := svc.ListPeriods(ctx, alice, target.ID)
	if err != nil || len(targetPeriods) != 1 {
		t.Fatalf("target periods = %+v, %v", targetPeriods, err)
	}
	targetBudget, err := svc.GetBudget(ctx, alice, targetPeriods[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if targetBudget.FundedMinor != 100_000 || targetBudget.SavingsExpectedMinor != 100_000 {
		t.Fatalf("target budget funded = %d expected = %d",
			targetBudget.FundedMinor, targetBudget.SavingsExpectedMinor)
	}

	// 6. The read model tells one coherent story.
	analysis, err := svc.PlanAnalysis(ctx, alice, plan.ID, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	accrual := analysis.Accrual
	if accrual.PlannedIncome != 2_000_000 || accrual.ExpenseBudget != 500_000 ||
		accrual.DebtCommitments != 100_000 || accrual.Spent != 250_000 ||
		accrual.BudgetRemaining != 250_000 || accrual.PlannedSavings != 100_000 ||
		accrual.Allocated != 700_000 || accrual.Unallocated != 1_300_000 {
		t.Fatalf("accrual = %+v", accrual)
	}
	cash := analysis.Cash
	if cash.CashAvailable != 1_700_000 || cash.CardDue != 50_000 ||
		cash.LoanDue != 0 || cash.DebtDue != 50_000 || cash.CashAfterDebt != 1_650_000 {
		t.Fatalf("cash = %+v", cash)
	}
	if cash.DebtDue != cash.CardDue+cash.LoanDue ||
		cash.CashAfterDebt != cash.CashAvailable-cash.DebtDue {
		t.Fatalf("cash is not coherent: %+v", cash)
	}
	if analysis.Income.Earned != 1_000_000 || analysis.Income.MemberContributions != 0 {
		t.Fatalf("income = %+v", analysis.Income)
	}
	if analysis.Savings.Funded != 0 || analysis.Savings.Expected != 0 {
		t.Fatalf("source savings = %+v", analysis.Savings)
	}
	if len(analysis.Categories) != 1 {
		t.Fatalf("categories = %+v", analysis.Categories)
	}
	groceries := analysis.Categories[0]
	if groceries.Name != "Groceries" || groceries.BudgetMinor != 500_000 ||
		groceries.SpentMinor != 250_000 || groceries.Remaining != 250_000 ||
		groceries.Unbudgeted {
		t.Fatalf("groceries = %+v", groceries)
	}
	if groceries.SpentMinor != accrual.Spent {
		t.Fatalf("category spend %d, total spent %d", groceries.SpentMinor, accrual.Spent)
	}

	// The target plan sees the confirmation as 100k funded of 100k expected.
	targetAnalysis, err := svc.PlanAnalysis(ctx, alice, target.ID, targetPeriods[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if targetAnalysis.Savings.Funded != 100_000 || targetAnalysis.Savings.Expected != 100_000 ||
		targetAnalysis.Savings.ProgressPercent != 100 {
		t.Fatalf("target savings = %+v", targetAnalysis.Savings)
	}

	workspaceAnalysis, err := svc.WorkspaceAnalysis(ctx, alice, workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if workspaceAnalysis.WorkspaceName != "Family" ||
		workspaceAnalysis.Month != monthStart.Format("2006-01") {
		t.Fatalf("workspace analysis = %+v", workspaceAnalysis)
	}
	if workspaceAnalysis.Cash != cash {
		t.Fatalf("workspace cash = %+v, plan cash = %+v", workspaceAnalysis.Cash, cash)
	}
	if workspaceAnalysis.Income.Earned != 1_000_000 ||
		workspaceAnalysis.WorkspaceExpected != 0 || workspaceAnalysis.WorkspaceActual != 0 {
		t.Fatalf("workspace income = %+v", workspaceAnalysis)
	}
	if workspaceAnalysis.Savings.Funded != 100_000 ||
		workspaceAnalysis.Savings.Expected != 100_000 ||
		workspaceAnalysis.Savings.ProgressPercent != 100 {
		t.Fatalf("workspace savings = %+v", workspaceAnalysis.Savings)
	}
	if len(workspaceAnalysis.Plans) != 2 {
		t.Fatalf("workspace plans = %+v", workspaceAnalysis.Plans)
	}
	var sourceRow, targetRow *finance.WorkspacePlanAnalysis
	for i := range workspaceAnalysis.Plans {
		switch workspaceAnalysis.Plans[i].PlanID {
		case plan.ID:
			sourceRow = &workspaceAnalysis.Plans[i]
		case target.ID:
			targetRow = &workspaceAnalysis.Plans[i]
		}
	}
	if sourceRow == nil || targetRow == nil {
		t.Fatalf("workspace plan rows = %+v", workspaceAnalysis.Plans)
	}
	if sourceRow.PlannedIncome != 2_000_000 || sourceRow.ExpenseBudget != 500_000 ||
		sourceRow.DebtCommitments != 100_000 || sourceRow.Spent != 250_000 ||
		sourceRow.BudgetRemaining != 250_000 || sourceRow.Allocated != 700_000 ||
		sourceRow.Unallocated != 1_300_000 || sourceRow.PlannedSavings != 100_000 ||
		sourceRow.Funded != 0 || sourceRow.SavingsExpected != 0 {
		t.Fatalf("source workspace row = %+v", sourceRow)
	}
	if targetRow.Funded != 100_000 || targetRow.SavingsExpected != 100_000 {
		t.Fatalf("target workspace row = %+v", targetRow)
	}

	// Bob, a plain member, reads the same household and the same numbers.
	bobWorkspace, err := svc.WorkspaceAnalysis(ctx, bob, workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bobWorkspace.Cash.CashAvailable != 1_700_000 ||
		bobWorkspace.Cash.CardDue != 50_000 || len(bobWorkspace.Plans) != 2 {
		t.Fatalf("bob workspace analysis = %+v", bobWorkspace)
	}
	bobAnalysis, err := svc.PlanAnalysis(ctx, bob, plan.ID, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bobAnalysis.Accrual.Spent != 250_000 || bobAnalysis.Cash.CashAfterDebt != 1_650_000 {
		t.Fatalf("bob plan analysis = %+v", bobAnalysis)
	}
}
