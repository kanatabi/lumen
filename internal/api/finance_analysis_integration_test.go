package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kanatabi/lumen/internal/adminsvc"
	"github.com/kanatabi/lumen/internal/api/admin"
	"github.com/kanatabi/lumen/internal/authz"
	"github.com/kanatabi/lumen/internal/finance"
	"github.com/kanatabi/lumen/internal/role"
	"github.com/kanatabi/lumen/internal/scopes"
	"github.com/kanatabi/lumen/internal/store"
	"github.com/kanatabi/lumen/internal/throttle"
)

func analysisScopes() []string {
	return []string{
		scopes.FinanceRead, scopes.FinanceWorkspaceManage, scopes.FinancePlanWrite,
		scopes.FinanceBudgetWrite, scopes.FinanceExpenseWrite, scopes.FinanceContributionWrite,
		scopes.FinanceAnalysisRead,
	}
}

func analysisPrincipal(id string) finance.Principal {
	return finance.Principal{ID: id, Scopes: analysisScopes()}
}

// analysisIntrospector maps test bearer tokens to identities so the REAL CMS
// router can mount the finance handlers without a session plane.
type analysisIntrospector map[string]authz.Identity

func (m analysisIntrospector) Verify(_ context.Context, authorization string) (authz.Identity, error) {
	identity, ok := m[strings.TrimPrefix(authorization, "Bearer ")]
	if !ok {
		return authz.Identity{}, authz.ErrInvalid
	}
	return identity, nil
}

func newAnalysisPlan(t *testing.T, svc *finance.Service, principal finance.Principal,
	workspaceID, name string) (finance.Plan, finance.Period) {
	t.Helper()
	ctx := context.Background()
	today := finance.TodayIn("Asia/Jakarta", time.Now())
	monthStart := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	plan, err := svc.CreatePlan(ctx, principal, workspaceID, finance.PlanInput{
		Name: name, ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: monthStart.AddDate(0, -1, 0).Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	periods, err := svc.ListPeriods(ctx, principal, plan.ID)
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
	return plan, current
}

func newAnalysisWorkspace(t *testing.T, svc *finance.Service, principal finance.Principal,
	name string) (finance.Workspace, finance.Plan, finance.Period) {
	t.Helper()
	workspace, err := svc.CreateWorkspace(context.Background(), principal, name, "", "")
	if err != nil {
		t.Fatal(err)
	}
	plan, current := newAnalysisPlan(t, svc, principal, workspace.ID, name+" Plan")
	return workspace, plan, current
}

func TestFinanceAnalysisFormulas(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financeanalysis")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	const aliceID = "11111111-1111-1111-1111-111111111111"
	svc := finance.NewService(finance.NewStore(pool), newFinanceDirectory())
	alice := analysisPrincipal(aliceID)
	today := finance.TodayIn("Asia/Jakarta", time.Now())
	monthStart := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)

	ws, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	source, err := svc.CreatePlan(ctx, alice, ws.ID, finance.PlanInput{
		Name: "Family Monthly", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: monthStart.AddDate(0, -1, 0).Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	target, err := svc.CreatePlan(ctx, alice, ws.ID, finance.PlanInput{
		Name: "Vacation", ScheduleType: finance.ScheduleFixed,
		StartsOn: monthStart.Format("2006-01-02"),
		EndsOn:   monthStart.AddDate(1, 0, -1).Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	category, err := svc.CreateCategory(ctx, alice, source.ID, finance.CategoryInput{Name: "Groceries", Recurring: true})
	if err != nil {
		t.Fatal(err)
	}
	fun, err := svc.CreateCategory(ctx, alice, source.ID, finance.CategoryInput{Name: "Fun"})
	if err != nil {
		t.Fatal(err)
	}
	bank, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Bank", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	card, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Card", Type: finance.AccountCreditCard, Currency: "IDR", OpeningBalanceMinor: -100_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	rate := 1200
	loan, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Loan", Type: finance.AccountLoan, Currency: "IDR", OpeningBalanceMinor: -600_000,
		InterestRateBPS: &rate,
	})
	if err != nil {
		t.Fatal(err)
	}
	periods, err := svc.ListPeriods(ctx, alice, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	var current, previous finance.Period
	for _, period := range periods {
		switch period.Status {
		case finance.PeriodCurrent:
			current = period
		case finance.PeriodPast:
			previous = period
		}
	}
	if current.ID == "" {
		t.Fatal("current period missing")
	}
	if previous.ID == "" {
		t.Fatal("previous period missing")
	}
	current, err = svc.UpdatePlannedIncome(ctx, alice, current.ID, 1_000_000, current.Version)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateBudgetLine(ctx, alice, current.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &category.ID, AmountMinor: 400_000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateBudgetLine(ctx, alice, current.ID, finance.BudgetLineInput{
		Kind: finance.LineDebtPayment, AccountID: &loan.ID, AmountMinor: 50_000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateBudgetLine(ctx, alice, previous.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &category.ID, AmountMinor: 300_000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.CreateExpense(ctx, alice, finance.ExpenseInput{
		PlanID: source.ID, AccountID: bank.ID, Description: "Market",
		OccurredOn: today.Format("2006-01-02"),
		Items:      []finance.ExpenseItemInput{{CategoryID: category.ID, Name: "Food", Quantity: 1, UnitPriceMinor: 250_000}},
	}); err != nil {
		t.Fatal(err)
	}
	// Mixed categories: a second, UNBUDGETED category spent in the period.
	if _, _, err := svc.CreateExpense(ctx, alice, finance.ExpenseInput{
		PlanID: source.ID, AccountID: bank.ID, Description: "Cinema",
		OccurredOn: today.Format("2006-01-02"),
		Items:      []finance.ExpenseItemInput{{CategoryID: fun.ID, Name: "Tickets", Quantity: 1, UnitPriceMinor: 60_000}},
	}); err != nil {
		t.Fatal(err)
	}
	// Previous-period spend, so the comparison is values, not just non-nil.
	if _, _, err := svc.CreateExpense(ctx, alice, finance.ExpenseInput{
		PlanID: source.ID, AccountID: bank.ID, Description: "Last month market",
		OccurredOn: monthStart.AddDate(0, -1, 9).Format("2006-01-02"),
		Items:      []finance.ExpenseItemInput{{CategoryID: category.ID, Name: "Food", Quantity: 1, UnitPriceMinor: 120_000}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.PostIncome(ctx, alice, ws.ID, bank.ID, 200_000, today.Format("2006-01-02"), "Salary", "aaaaaaaa-0000-0000-0000-000000000060"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateLink(ctx, alice, source.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: target.ID,
		AmountMinor: 100_000, Cadence: finance.CadenceOneOff, Mode: finance.LinkEnvelope,
		StartsOn: today.Format("2006-01-02"),
	}); err != nil {
		t.Fatal(err)
	}
	wallet, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Wallet", Type: finance.AccountEwallet, Currency: "IDR",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateLink(ctx, alice, source.ID, finance.LinkInput{
		Purpose: finance.LinkWorkspaceContribution, TargetWorkspace: ws.ID,
		SourceAccountID: bank.ID, TargetAccountID: wallet.ID,
		AmountMinor: 50_000, Cadence: finance.CadenceOneOff, Mode: finance.LinkTransfer,
		StartsOn: today.Format("2006-01-02"),
	}); err != nil {
		t.Fatal(err)
	}
	contributions, err := svc.ListContributions(ctx, alice, ws.ID, source.ID, "", "", "", "", "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	var workspaceContribution string
	for _, row := range contributions.Contributions {
		if row.Purpose == finance.LinkWorkspaceContribution {
			workspaceContribution = row.ID
		}
	}
	if workspaceContribution == "" {
		t.Fatal("workspace contribution missing")
	}
	if _, err := svc.ConfirmContribution(ctx, alice, workspaceContribution); err != nil {
		t.Fatal(err)
	}

	analysis, err := svc.PlanAnalysis(ctx, alice, source.ID, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	if analysis.Accrual.ExpenseBudget != 400_000 || analysis.Accrual.Spent != 310_000 ||
		analysis.Accrual.BudgetRemaining != 90_000 {
		t.Fatalf("accrual = %+v", analysis.Accrual)
	}
	if analysis.Accrual.PlannedSavings != 150_000 || analysis.Accrual.Allocated != 600_000 ||
		analysis.Accrual.Unallocated != 400_000 || analysis.Accrual.DebtCommitments != 50_000 {
		t.Fatalf("allocated = %+v", analysis.Accrual)
	}
	if analysis.Cash.CashAvailable != 770_000 || analysis.Cash.CardDue != 100_000 ||
		analysis.Cash.LoanDue != 50_000 || analysis.Cash.DebtDue != 150_000 ||
		analysis.Cash.CashAfterDebt != 620_000 {
		t.Fatalf("cash = %+v", analysis.Cash)
	}
	if analysis.Income.Earned != 200_000 || analysis.Income.MemberContributions != 50_000 {
		t.Fatalf("income = %+v", analysis.Income)
	}
	if analysis.Savings.Expected != 0 || analysis.Savings.Funded != 0 ||
		analysis.Savings.ProgressPercent != 0 {
		t.Fatalf("source savings = %+v", analysis.Savings)
	}
	targetPeriods, err := svc.ListPeriods(ctx, alice, target.ID)
	if err != nil || len(targetPeriods) == 0 {
		t.Fatalf("target periods = %+v, %v", targetPeriods, err)
	}
	targetAnalysis, err := svc.PlanAnalysis(ctx, alice, target.ID, targetPeriods[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if targetAnalysis.Savings.Expected != 100_000 || targetAnalysis.Savings.Funded != 0 {
		t.Fatalf("target savings = %+v", targetAnalysis.Savings)
	}
	if len(analysis.Categories) != 2 {
		t.Fatalf("categories = %+v", analysis.Categories)
	}
	groceries, funRow := analysis.Categories[0], analysis.Categories[1]
	if groceries.Name != "Groceries" || groceries.BudgetMinor != 400_000 ||
		groceries.SpentMinor != 250_000 || groceries.Remaining != 150_000 || groceries.Unbudgeted {
		t.Fatalf("budgeted category = %+v", groceries)
	}
	if funRow.Name != "Fun" || funRow.BudgetMinor != 0 || funRow.SpentMinor != 60_000 ||
		funRow.Remaining != -60_000 || !funRow.Unbudgeted {
		t.Fatalf("unbudgeted category = %+v", funRow)
	}
	var categorySpent int64
	for _, row := range analysis.Categories {
		categorySpent += row.SpentMinor
	}
	if categorySpent != analysis.Accrual.Spent {
		t.Fatalf("category rows sum %d, spent %d", categorySpent, analysis.Accrual.Spent)
	}
	if len(analysis.Loans) != 1 || analysis.Loans[0].Outstanding != 600_000 ||
		analysis.Loans[0].Payment != 50_000 || len(analysis.Loans[0].Schedule) == 0 {
		t.Fatalf("loans = %+v", analysis.Loans)
	}
	if analysis.Loans[0].Schedule[0].Interest != 6_000 {
		t.Fatalf("first interest = %d", analysis.Loans[0].Schedule[0].Interest)
	}
	if analysis.Pace.DaysInPeriod == 0 || analysis.Pace.DayOfPeriod == 0 {
		t.Fatalf("pace = %+v", analysis.Pace)
	}
	if analysis.Previous == nil {
		t.Fatal("previous period comparison missing")
	}
	if analysis.Previous.PeriodID != previous.ID ||
		analysis.Previous.ExpenseBudget != 300_000 ||
		analysis.Previous.Spent != 120_000 ||
		analysis.Previous.BudgetRemaining != 180_000 {
		t.Fatalf("previous = %+v", analysis.Previous)
	}
	_ = card

	workspace, err := svc.WorkspaceAnalysis(ctx, alice, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if workspace.Cash.CashAvailable != 770_000 || workspace.Income.Earned != 200_000 ||
		workspace.Income.MemberContributions != 50_000 ||
		workspace.WorkspaceActual != 50_000 ||
		workspace.Savings.Expected != 100_000 || len(workspace.Plans) != 2 {
		t.Fatalf("workspace analysis = %+v", workspace)
	}
	var sourceRow *finance.WorkspacePlanAnalysis
	for i := range workspace.Plans {
		if workspace.Plans[i].PlanID == source.ID {
			sourceRow = &workspace.Plans[i]
		}
	}
	if sourceRow == nil {
		t.Fatalf("workspace plan rows = %+v", workspace.Plans)
	}
	if sourceRow.PlannedIncome != 1_000_000 || sourceRow.ExpenseBudget != 400_000 ||
		sourceRow.DebtCommitments != 50_000 || sourceRow.Spent != 310_000 ||
		sourceRow.BudgetRemaining != 90_000 || sourceRow.Allocated != 600_000 ||
		sourceRow.Unallocated != 400_000 || sourceRow.PlannedSavings != 150_000 ||
		sourceRow.Funded != 0 || sourceRow.SavingsExpected != 0 {
		t.Fatalf("workspace plan row = %+v", sourceRow)
	}

	// The wire must be truthful about an absent previous period: the key is
	// always present and null, matching the TS `| null`.
	intro := analysisIntrospector{
		"alice": {ID: aliceID, Username: "alice", Scopes: analysisScopes()},
		"bob": {ID: "22222222-2222-2222-2222-222222222222", Username: "bob",
			Scopes: []string{scopes.FinanceRead, scopes.FinanceAnalysisRead}},
	}
	handler := admin.NewCMS(adminsvc.New(nil, nil, nil, "", throttle.New(0)), intro)
	handler.EnableFinance(svc)
	router := chi.NewRouter()
	handler.Mount(router, role.CMS.Planes())
	analysisGet := func(token, path string) (int, []byte) {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response.Code, response.Body.Bytes()
	}

	// An explicit period is honoured over the current one.
	code, body := analysisGet("alice", "/admin/finance/v1/plans/"+source.ID+"/analysis?period="+previous.ID)
	if code != http.StatusOK {
		t.Fatalf("explicit-period analysis: %d %s", code, body)
	}
	var explicit struct {
		Analysis struct {
			Period struct {
				ID string `json:"id"`
			} `json:"period"`
		} `json:"analysis"`
	}
	if err := json.Unmarshal(body, &explicit); err != nil {
		t.Fatal(err)
	}
	if explicit.Analysis.Period.ID != previous.ID {
		t.Fatalf("explicit period = %q, want %q", explicit.Analysis.Period.ID, previous.ID)
	}
	code, body = analysisGet("alice", "/admin/finance/v1/plans/"+target.ID+"/analysis")
	if code != http.StatusOK || !strings.Contains(string(body), `"previous":null`) {
		t.Fatalf("single-period previous wire: %d %s", code, body)
	}
	// Non-members see 404 on BOTH analysis routes, never a hidden row.
	if code, body := analysisGet("bob", "/admin/finance/v1/plans/"+source.ID+"/analysis"); code != http.StatusNotFound {
		t.Fatalf("non-member plan analysis: %d %s", code, body)
	}
	if code, body := analysisGet("bob", "/admin/finance/v1/workspaces/"+ws.ID+"/analysis"); code != http.StatusNotFound {
		t.Fatalf("non-member workspace analysis: %d %s", code, body)
	}

	// Zero and negative unallocated are legal (§5.8): allocated is 600k.
	updated, err := svc.UpdatePlannedIncome(ctx, alice, current.ID, 600_000, current.Version)
	if err != nil {
		t.Fatal(err)
	}
	analysis, err = svc.PlanAnalysis(ctx, alice, source.ID, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	if analysis.Accrual.Unallocated != 0 {
		t.Fatalf("zero unallocated = %+v", analysis.Accrual)
	}
	if _, err := svc.UpdatePlannedIncome(ctx, alice, current.ID, 500_000, updated.Version); err != nil {
		t.Fatal(err)
	}
	analysis, err = svc.PlanAnalysis(ctx, alice, source.ID, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	if analysis.Accrual.Unallocated != -100_000 {
		t.Fatalf("negative unallocated = %+v", analysis.Accrual)
	}
}

// TestFinanceAnalysisLoanPresence pins the presence contract: a zero debt line
// means zero due (empty schedule), an ABSENT line means the outstanding is
// due, and a payment below monthly interest shows negative amortization. The
// workspace rollup sums present lines across active plans and falls back to
// the outstanding exactly once when no plan carries a line.
func TestFinanceAnalysisLoanPresence(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "finanalysisloan")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	svc := finance.NewService(finance.NewStore(pool), newFinanceDirectory())
	alice := analysisPrincipal("11111111-1111-1111-1111-111111111111")
	ws, plan, current := newAnalysisWorkspace(t, svc, alice, "Loans")
	if _, err := svc.UpdatePlannedIncome(ctx, alice, current.ID, 10_000_000, current.Version); err != nil {
		t.Fatal(err)
	}
	rate := 1200
	loan, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Mortgage", Type: finance.AccountLoan, Currency: "IDR",
		OpeningBalanceMinor: -600_000, InterestRateBPS: &rate,
	})
	if err != nil {
		t.Fatal(err)
	}

	zero, err := svc.CreateBudgetLine(ctx, alice, current.ID, finance.BudgetLineInput{
		Kind: finance.LineDebtPayment, AccountID: &loan.ID, AmountMinor: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	analysis, err := svc.PlanAnalysis(ctx, alice, plan.ID, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	if analysis.Accrual.DebtCommitments != 0 || analysis.Cash.LoanDue != 0 ||
		analysis.Cash.DebtDue != 0 || analysis.Cash.CashAfterDebt != 0 {
		t.Fatalf("zero debt line cash/accrual = %+v / %+v", analysis.Cash, analysis.Accrual)
	}
	if len(analysis.Loans) != 1 || analysis.Loans[0].Payment != 0 ||
		analysis.Loans[0].Outstanding != 600_000 || len(analysis.Loans[0].Schedule) != 0 {
		t.Fatalf("zero debt line loan = %+v", analysis.Loans)
	}
	workspace, err := svc.WorkspaceAnalysis(ctx, alice, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if workspace.Cash.LoanDue != 0 || len(workspace.Plans) != 1 ||
		workspace.Plans[0].DebtCommitments != 0 {
		t.Fatalf("zero debt line workspace = %+v", workspace)
	}

	// 1,000 against 6,000 monthly interest: one honest negative-amortization
	// row, not Interest=payment with an unchanged balance.
	updated, err := svc.UpdateBudgetLine(ctx, alice, zero.ID, 1_000, nil, zero.Version)
	if err != nil {
		t.Fatal(err)
	}
	analysis, err = svc.PlanAnalysis(ctx, alice, plan.ID, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	if analysis.Cash.LoanDue != 1_000 || analysis.Cash.DebtDue != 1_000 {
		t.Fatalf("interest-only cash = %+v", analysis.Cash)
	}
	if len(analysis.Loans) != 1 || analysis.Loans[0].Payment != 1_000 ||
		analysis.Loans[0].Truncated || len(analysis.Loans[0].Schedule) != 1 {
		t.Fatalf("interest-only loan = %+v", analysis.Loans)
	}
	row := analysis.Loans[0].Schedule[0]
	if row.Interest != 6_000 || row.Principal != -5_000 || row.Closing != 605_000 {
		t.Fatalf("negative amortization row = %+v", row)
	}
	if analysis.Loans[0].MonthsRemaining != nil {
		t.Fatalf("interest-only months remaining = %v", *analysis.Loans[0].MonthsRemaining)
	}

	// A second active plan contributing to the same loan proves the workspace
	// rule SUMS current-period commitments instead of taking a max.
	_, secondPeriod := newAnalysisPlan(t, svc, alice, ws.ID, "Car")
	if _, err := svc.CreateBudgetLine(ctx, alice, secondPeriod.ID, finance.BudgetLineInput{
		Kind: finance.LineDebtPayment, AccountID: &loan.ID, AmountMinor: 400_000,
	}); err != nil {
		t.Fatal(err)
	}
	workspace, err = svc.WorkspaceAnalysis(ctx, alice, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if workspace.Cash.LoanDue != 401_000 || len(workspace.Plans) != 2 {
		t.Fatalf("workspace summed loan due = %+v (plans %+v)", workspace.Cash, workspace.Plans)
	}

	// Remove the first plan's line: that plan falls back to the outstanding,
	// while the workspace still resolves the OTHER plan's present 400k only.
	if err := svc.DeleteBudgetLine(ctx, alice, updated.ID, updated.Version); err != nil {
		t.Fatal(err)
	}
	analysis, err = svc.PlanAnalysis(ctx, alice, plan.ID, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	if analysis.Cash.LoanDue != 600_000 || analysis.Loans[0].Payment != 600_000 ||
		len(analysis.Loans[0].Schedule) == 0 || analysis.Loans[0].MonthsRemaining == nil {
		t.Fatalf("absent debt line loan = %+v", analysis.Loans)
	}
	workspace, err = svc.WorkspaceAnalysis(ctx, alice, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if workspace.Cash.LoanDue != 400_000 {
		t.Fatalf("workspace absent-first-plan loan due = %+v", workspace.Cash)
	}

	// A FUTURE plan's debt line is not a current-period commitment: the
	// workspace cash window must ignore it (the twin reads only the period
	// covering today).
	monthStart := time.Date(current.StartsOn.Year(), current.StartsOn.Month(), 1, 0, 0, 0, 0, time.UTC)
	future, err := svc.CreatePlan(ctx, alice, ws.ID, finance.PlanInput{
		Name: "Next Year", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: monthStart.AddDate(0, 1, 0).Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	futurePeriods, err := svc.ListPeriods(ctx, alice, future.ID)
	if err != nil || len(futurePeriods) == 0 {
		t.Fatalf("future periods = %+v, %v", futurePeriods, err)
	}
	if _, err := svc.CreateBudgetLine(ctx, alice, futurePeriods[0].ID, finance.BudgetLineInput{
		Kind: finance.LineDebtPayment, AccountID: &loan.ID, AmountMinor: 300_000,
	}); err != nil {
		t.Fatal(err)
	}
	workspace, err = svc.WorkspaceAnalysis(ctx, alice, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if workspace.Cash.LoanDue != 400_000 || len(workspace.Plans) != 3 {
		t.Fatalf("future plan leaked into current cash: %+v (plans %d)", workspace.Cash, len(workspace.Plans))
	}
}

// TestFinanceAnalysisLoanPaymentCap pins the over-commitment edge: a 600k
// debt line against a 500k loan resolves to 500k due, and the schedule pays
// off in two rows instead of pretending the extra 100k exists.
func TestFinanceAnalysisLoanPaymentCap(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "finanalysiscap")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	svc := finance.NewService(finance.NewStore(pool), newFinanceDirectory())
	alice := analysisPrincipal("11111111-1111-1111-1111-111111111111")
	ws, plan, current := newAnalysisWorkspace(t, svc, alice, "Cap")
	rate := 1200
	loan, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Car Loan", Type: finance.AccountLoan, Currency: "IDR",
		OpeningBalanceMinor: -500_000, InterestRateBPS: &rate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateBudgetLine(ctx, alice, current.ID, finance.BudgetLineInput{
		Kind: finance.LineDebtPayment, AccountID: &loan.ID, AmountMinor: 600_000,
	}); err != nil {
		t.Fatal(err)
	}

	analysis, err := svc.PlanAnalysis(ctx, alice, plan.ID, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	if analysis.Cash.LoanDue != 500_000 || analysis.Cash.DebtDue != 500_000 ||
		analysis.Cash.CashAfterDebt != -500_000 {
		t.Fatalf("capped cash = %+v", analysis.Cash)
	}
	if len(analysis.Loans) != 1 {
		t.Fatalf("capped loans = %+v", analysis.Loans)
	}
	row := analysis.Loans[0]
	if row.Outstanding != 500_000 || row.Payment != 500_000 || row.Truncated ||
		len(row.Schedule) != 2 || row.MonthsRemaining == nil || *row.MonthsRemaining != 2 {
		t.Fatalf("capped loan row = %+v", row)
	}
	if row.Schedule[0].Interest != 5_000 || row.Schedule[0].Principal != 495_000 ||
		row.Schedule[0].Closing != 5_000 {
		t.Fatalf("capped first row = %+v", row.Schedule[0])
	}
	if row.Schedule[1].Principal != 5_000 || row.Schedule[1].Closing != 0 {
		t.Fatalf("capped payoff row = %+v", row.Schedule[1])
	}

	workspace, err := svc.WorkspaceAnalysis(ctx, alice, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if workspace.Cash.LoanDue != 500_000 || workspace.Cash.DebtDue != 500_000 {
		t.Fatalf("capped workspace cash = %+v", workspace.Cash)
	}
}

// TestFinanceAnalysisOverpaidLoan pins the overpaid edge: a loan with a
// positive balance owes nothing, whether the period carries a zero line or a
// positive one. Payment and workspace loan due stay at zero and the schedule
// stays empty instead of going negative.
func TestFinanceAnalysisOverpaidLoan(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "finanalysisoverpaid")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	svc := finance.NewService(finance.NewStore(pool), newFinanceDirectory())
	alice := analysisPrincipal("11111111-1111-1111-1111-111111111111")
	ws, plan, current := newAnalysisWorkspace(t, svc, alice, "Overpaid")
	rate := 1200
	loan, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Overpaid Loan", Type: finance.AccountLoan, Currency: "IDR",
		OpeningBalanceMinor: 250_000, InterestRateBPS: &rate,
	})
	if err != nil {
		t.Fatal(err)
	}
	zero, err := svc.CreateBudgetLine(ctx, alice, current.ID, finance.BudgetLineInput{
		Kind: finance.LineDebtPayment, AccountID: &loan.ID, AmountMinor: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	assertClear := func(label string, analysis finance.PlanAnalysis) {
		t.Helper()
		if analysis.Cash.LoanDue != 0 || analysis.Cash.DebtDue != 0 || analysis.Cash.CashAfterDebt != 0 {
			t.Fatalf("%s cash = %+v", label, analysis.Cash)
		}
		if len(analysis.Loans) != 1 {
			t.Fatalf("%s loans = %+v", label, analysis.Loans)
		}
		row := analysis.Loans[0]
		if row.Payment != 0 || row.Truncated || len(row.Schedule) != 0 || row.MonthsRemaining != nil {
			t.Fatalf("%s loan row = %+v", label, row)
		}
	}
	assertWorkspaceClear := func(label string, analysis finance.WorkspaceAnalysis) {
		t.Helper()
		if analysis.Cash.LoanDue != 0 || analysis.Cash.DebtDue != 0 {
			t.Fatalf("%s workspace cash = %+v", label, analysis.Cash)
		}
	}

	analysis, err := svc.PlanAnalysis(ctx, alice, plan.ID, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertClear("zero line", analysis)
	workspace, err := svc.WorkspaceAnalysis(ctx, alice, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertWorkspaceClear("zero line", workspace)

	updated, err := svc.UpdateBudgetLine(ctx, alice, zero.ID, 50_000, nil, zero.Version)
	if err != nil {
		t.Fatal(err)
	}
	analysis, err = svc.PlanAnalysis(ctx, alice, plan.ID, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertClear("positive line", analysis)
	workspace, err = svc.WorkspaceAnalysis(ctx, alice, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertWorkspaceClear("positive line", workspace)

	if err := svc.DeleteBudgetLine(ctx, alice, zero.ID, updated.Version); err != nil {
		t.Fatal(err)
	}
	analysis, err = svc.PlanAnalysis(ctx, alice, plan.ID, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertClear("absent line", analysis)
	workspace, err = svc.WorkspaceAnalysis(ctx, alice, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertWorkspaceClear("absent line", workspace)
}

// TestFinanceAnalysisAcceptanceTenMillion walks the §5.8 example: 10M planned
// income, a 2M debt commitment and 3M of expense budget with 1M spent. Debt is
// counted once in cash-after-debt and never subtracted again from the accrual
// remaining.
func TestFinanceAnalysisAcceptanceTenMillion(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "finanalysisaccept")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	svc := finance.NewService(finance.NewStore(pool), newFinanceDirectory())
	alice := analysisPrincipal("11111111-1111-1111-1111-111111111111")
	ws, plan, current := newAnalysisWorkspace(t, svc, alice, "Acceptance")
	if _, err := svc.UpdatePlannedIncome(ctx, alice, current.ID, 10_000_000, current.Version); err != nil {
		t.Fatal(err)
	}
	category, err := svc.CreateCategory(ctx, alice, plan.ID, finance.CategoryInput{Name: "Living"})
	if err != nil {
		t.Fatal(err)
	}
	bank, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Bank", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 12_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Card", Type: finance.AccountCreditCard, Currency: "IDR", OpeningBalanceMinor: -500_000,
	}); err != nil {
		t.Fatal(err)
	}
	rate := 1200
	loan, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Loan", Type: finance.AccountLoan, Currency: "IDR", OpeningBalanceMinor: -6_000_000,
		InterestRateBPS: &rate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateBudgetLine(ctx, alice, current.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &category.ID, AmountMinor: 3_000_000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateBudgetLine(ctx, alice, current.ID, finance.BudgetLineInput{
		Kind: finance.LineDebtPayment, AccountID: &loan.ID, AmountMinor: 2_000_000,
	}); err != nil {
		t.Fatal(err)
	}
	today := finance.TodayIn("Asia/Jakarta", time.Now())
	if _, _, err := svc.CreateExpense(ctx, alice, finance.ExpenseInput{
		PlanID: plan.ID, AccountID: bank.ID, Description: "Rent",
		OccurredOn: today.Format("2006-01-02"),
		Items:      []finance.ExpenseItemInput{{CategoryID: category.ID, Name: "Rent", Quantity: 1, UnitPriceMinor: 1_000_000}},
	}); err != nil {
		t.Fatal(err)
	}
	analysis, err := svc.PlanAnalysis(ctx, alice, plan.ID, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	if analysis.Accrual.PlannedIncome != 10_000_000 || analysis.Accrual.ExpenseBudget != 3_000_000 ||
		analysis.Accrual.Spent != 1_000_000 || analysis.Accrual.BudgetRemaining != 2_000_000 ||
		analysis.Accrual.DebtCommitments != 2_000_000 || analysis.Accrual.Allocated != 5_000_000 ||
		analysis.Accrual.Unallocated != 5_000_000 {
		t.Fatalf("acceptance accrual = %+v", analysis.Accrual)
	}
	if analysis.Cash.CashAvailable != 11_000_000 || analysis.Cash.CardDue != 500_000 ||
		analysis.Cash.LoanDue != 2_000_000 || analysis.Cash.DebtDue != 2_500_000 ||
		analysis.Cash.CashAfterDebt != 8_500_000 {
		t.Fatalf("acceptance cash = %+v", analysis.Cash)
	}
	if analysis.Accrual.BudgetRemaining != analysis.Accrual.ExpenseBudget-analysis.Accrual.Spent {
		t.Fatalf("accrual remaining double-counted debt: %+v", analysis.Accrual)
	}
	if analysis.Cash.CashAfterDebt != analysis.Cash.CashAvailable-analysis.Cash.DebtDue {
		t.Fatalf("cash-after-debt does not equal cash minus debt once: %+v", analysis.Cash)
	}
	workspace, err := svc.WorkspaceAnalysis(ctx, alice, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if workspace.Cash.LoanDue != 2_000_000 || len(workspace.Plans) != 1 {
		t.Fatalf("acceptance workspace cash = %+v", workspace)
	}
	row := workspace.Plans[0]
	if row.PlannedIncome != 10_000_000 || row.ExpenseBudget != 3_000_000 ||
		row.DebtCommitments != 2_000_000 || row.Spent != 1_000_000 ||
		row.BudgetRemaining != 2_000_000 || row.Allocated != 5_000_000 ||
		row.Unallocated != 5_000_000 || row.PlannedSavings != 0 {
		t.Fatalf("acceptance workspace plan = %+v", row)
	}
}
