package finance

import "time"

// Analysis is the M6 read model: accrual and cash are deliberately separate
// so a plan's budget remaining never gets mixed with account liquidity.

type PlanAnalysis struct {
	PlanID      string
	PlanName    string
	WorkspaceID string
	Currency    string
	Period      Period
	Accrual     AccrualAnalysis
	Cash        CashAnalysis
	Income      IncomeAnalysis
	Savings     SavingsAnalysis
	Categories  []CategoryAnalysis
	Pace        PaceAnalysis
	Previous    *PeriodComparison
	Loans       []LoanAnalysis
}

type AccrualAnalysis struct {
	PlannedIncome   int64
	ExpenseBudget   int64
	Spent           int64
	BudgetRemaining int64
	Allocated       int64
	Unallocated     int64
	PlannedSavings  int64
	Funded          int64
	SavingsExpected int64
	DebtCommitments int64
}

type CashAnalysis struct {
	CashAvailable int64
	CardDue       int64
	LoanDue       int64
	DebtDue       int64
	CashAfterDebt int64
}

type IncomeAnalysis struct {
	Earned              int64
	MemberContributions int64
}

type SavingsAnalysis struct {
	Funded          int64
	Expected        int64
	ProgressPercent int
}

type CategoryAnalysis struct {
	CategoryID  string
	Name        string
	BudgetMinor int64
	SpentMinor  int64
	Remaining   int64
	Unbudgeted  bool
}

type PaceAnalysis struct {
	DayOfPeriod   int
	DaysInPeriod  int
	ExpectedSpent int64
	Variance      int64
}

type PeriodComparison struct {
	PeriodID        string
	StartsOn        time.Time
	EndsOn          time.Time
	ExpenseBudget   int64
	Spent           int64
	BudgetRemaining int64
}

type LoanAnalysis struct {
	AccountID       string
	Name            string
	Outstanding     int64
	RateBPS         int
	Payment         int64
	MonthsRemaining *int
	// Truncated says the schedule stopped at the 600-row cap with a balance
	// still outstanding (a payment that only barely amortizes). The rows are
	// honest; the horizon is not.
	Truncated bool
	Schedule  []LoanInstallment
}

type LoanInstallment struct {
	Number    int
	Opening   int64
	Payment   int64
	Principal int64
	Interest  int64
	Closing   int64
}

type WorkspaceAnalysis struct {
	WorkspaceID       string
	WorkspaceName     string
	Currency          string
	Month             string
	Cash              CashAnalysis
	Income            IncomeAnalysis
	Savings           SavingsAnalysis
	WorkspaceExpected int64
	WorkspaceActual   int64
	Plans             []WorkspacePlanAnalysis
}

type WorkspacePlanAnalysis struct {
	PlanID          string
	Name            string
	PeriodID        string
	PeriodStartsOn  time.Time
	PeriodEndsOn    time.Time
	PlannedIncome   int64
	ExpenseBudget   int64
	DebtCommitments int64
	Spent           int64
	BudgetRemaining int64
	Allocated       int64
	Unallocated     int64
	PlannedSavings  int64
	Funded          int64
	SavingsExpected int64
}
