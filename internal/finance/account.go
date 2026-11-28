package finance

import (
	"fmt"
	"strings"
	"time"
)

// Account is a workspace money container. Assets are positive; credit cards
// and loans are liabilities whose balance is negative. `balance_minor` is the
// maintained projection of opening + ledger.
type Account struct {
	ID                  string
	WorkspaceID         string
	Name                string
	Type                string
	Currency            string
	OpeningBalanceMinor int64
	BalanceMinor        int64
	CreditLimitMinor    *int64
	StatementDay        *int
	DueDay              *int
	InterestRateBPS     *int
	ArchivedAt          *time.Time
	Version             int
	CreatedAt           time.Time
}

// AccountInput is the create wire. The opening balance is signed: a card or
// loan with 1,000,000 owed is -1,000,000 (assets stay positive).
type AccountInput struct {
	Name                string
	Type                string
	Currency            string
	OpeningBalanceMinor int64
	CreditLimitMinor    *int64
	StatementDay        *int
	DueDay              *int
	InterestRateBPS     *int
}

// AccountPatch is a PATCH's presence: nil leaves the field. Archived=true
// archives; unarchive is not exposed in MVP (Archived=false is rejected).
// OpeningBalance may change only while the account has no ledger entries.
type AccountPatch struct {
	Name                *string
	OpeningBalanceMinor *int64
	CreditLimitMinor    *int64
	StatementDay        *int
	DueDay              *int
	InterestRateBPS     *int
	Archived            *bool
}

// LedgerEntry is one signed money movement. amount_minor > 0 increases the
// account balance; < 0 decreases it.
type LedgerEntry struct {
	ID               string
	WorkspaceID      string
	AccountID        string
	Kind             string
	AmountMinor      int64
	Currency         string
	OccurredOn       time.Time
	Description      string
	ExpenseID        *string
	PlanID           *string
	ContributionID   *string
	TransferID       *string
	CounterAccountID *string
	ClientID         *string
	CreatedBy        *string
	CreatedAt        time.Time
}

// LedgerPage is one keyset page.
type LedgerPage struct {
	Entries    []LedgerEntry
	NextCursor string
}

// Account constants (Tech Spec §3.4).
const (
	AccountCash       = "cash"
	AccountBank       = "bank"
	AccountEwallet    = "ewallet"
	AccountCreditCard = "credit_card"
	AccountLoan       = "loan"

	LedgerExpense     = "expense"
	LedgerIncome      = "income"
	LedgerTransfer    = "transfer"
	LedgerDebtPayment = "debt_payment"
	LedgerInterest    = "interest"
)

func validAccountType(kind string) bool {
	switch kind {
	case AccountCash, AccountBank, AccountEwallet, AccountCreditCard, AccountLoan:
		return true
	default:
		return false
	}
}

func liabilityAccount(kind string) bool {
	return kind == AccountCreditCard || kind == AccountLoan
}

func normalizeAccountName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("%w: account name is required", ErrInvalid)
	}
	if len([]rune(name)) > 60 {
		return "", fmt.Errorf("%w: account name must be at most 60 characters", ErrInvalid)
	}
	return name, nil
}

func validateAccountInput(input AccountInput) (AccountInput, error) {
	name, err := normalizeAccountName(input.Name)
	if err != nil {
		return input, err
	}
	input.Name = name
	if !validAccountType(input.Type) {
		return input, fmt.Errorf("%w: unknown account type %q", ErrInvalid, input.Type)
	}
	currency, err := normalizeCurrency(input.Currency, DefaultCurrency)
	if err != nil {
		return input, err
	}
	input.Currency = currency
	if input.CreditLimitMinor != nil && *input.CreditLimitMinor < 0 {
		return input, fmt.Errorf("%w: credit limit cannot be negative", ErrInvalid)
	}
	if input.CreditLimitMinor != nil && input.Type != AccountCreditCard {
		return input, fmt.Errorf("%w: only a credit card carries a credit limit", ErrInvalid)
	}
	if input.StatementDay != nil && (*input.StatementDay < 1 || *input.StatementDay > 28) {
		return input, fmt.Errorf("%w: statement day must be 1..28", ErrInvalid)
	}
	if input.DueDay != nil && (*input.DueDay < 1 || *input.DueDay > 28) {
		return input, fmt.Errorf("%w: due day must be 1..28", ErrInvalid)
	}
	if (input.StatementDay != nil || input.DueDay != nil) && input.Type != AccountCreditCard {
		return input, fmt.Errorf("%w: statement/due days are card-only", ErrInvalid)
	}
	if input.InterestRateBPS != nil {
		if *input.InterestRateBPS < 0 {
			return input, fmt.Errorf("%w: interest rate cannot be negative", ErrInvalid)
		}
		if input.Type != AccountCreditCard && input.Type != AccountLoan {
			return input, fmt.Errorf("%w: interest is card/loan-only", ErrInvalid)
		}
	}
	return input, nil
}

func normalizeLedgerDescription(raw string) string {
	return strings.TrimSpace(raw)
}

func validLedgerKind(kind string) bool {
	switch kind {
	case LedgerExpense, LedgerIncome, LedgerTransfer, LedgerDebtPayment, LedgerInterest:
		return true
	default:
		return false
	}
}
