package finance

import (
	"fmt"
	"strings"
	"time"

	"github.com/kanatabi/lumen/internal/scopes"
)

// Workspace is one membership-scoped money space. Role is the CALLER's role
// in it; Permissions is the scope∩role projection the UI renders. A
// one-member workspace is private by fact, not by a `kind` column.
type Workspace struct {
	ID              string
	Name            string
	DefaultCurrency string
	Timezone        string
	Role            string
	Version         int
	CreatedAt       time.Time
	ArchivedAt      *time.Time
	Permissions     Permissions
}

// Permissions is the effective action set: the caller's estate scopes
// intersected with their workspace role. `finance:read` implies every read;
// writes are granular; workspaceManage additionally requires the admin role.
type Permissions struct {
	Read              bool
	WorkspaceRead     bool
	PlanRead          bool
	ExpenseRead       bool
	AnalysisRead      bool
	ContributionRead  bool
	PlanWrite         bool
	BudgetWrite       bool
	ExpenseWrite      bool
	ContributionWrite bool
	WorkspaceManage   bool
}

// EffectivePermissions projects the caller's scopes and workspace role.
// `Read` means "can see workspace data at all" — the broad read or any
// granular read. A writer without a read scope can still write but cannot
// browse, which is why grants normally bundle both.
func EffectivePermissions(principal Principal, role string) Permissions {
	broad := principal.HasScope(scopes.FinanceRead)
	anyRead := broad ||
		principal.HasScope(scopes.FinanceWorkspaceRead) ||
		principal.HasScope(scopes.FinancePlanRead) ||
		principal.HasScope(scopes.FinanceExpenseRead) ||
		principal.HasScope(scopes.FinanceAnalysisRead) ||
		principal.HasScope(scopes.FinanceContributionRead)
	return Permissions{
		Read:              anyRead,
		WorkspaceRead:     broad || principal.HasScope(scopes.FinanceWorkspaceRead),
		PlanRead:          broad || principal.HasScope(scopes.FinancePlanRead),
		ExpenseRead:       broad || principal.HasScope(scopes.FinanceExpenseRead),
		AnalysisRead:      broad || principal.HasScope(scopes.FinanceAnalysisRead),
		ContributionRead:  broad || principal.HasScope(scopes.FinanceContributionRead),
		PlanWrite:         principal.HasScope(scopes.FinancePlanWrite),
		BudgetWrite:       principal.HasScope(scopes.FinanceBudgetWrite),
		ExpenseWrite:      principal.HasScope(scopes.FinanceExpenseWrite),
		ContributionWrite: principal.HasScope(scopes.FinanceContributionWrite),
		WorkspaceManage:   role == "admin" && principal.HasScope(scopes.FinanceWorkspaceManage),
	}
}

// Member is one workspace roster row; Username/Name are hydrated through the
// identity door and are empty if the account vanished mid-read (the service
// repairs that case on the next listing).
type Member struct {
	UserID    string
	Username  string
	Name      string
	Role      string
	InvitedBy *string
	JoinedAt  time.Time
}

// Invite is a pending workspace invitation. WorkspaceName and InviterName
// are hydrated read-only labels; InviteeID is the caller's id in the inbox.
type Invite struct {
	ID            string
	WorkspaceID   string
	WorkspaceName string
	InviterID     string
	InviterName   string
	InviteeID     string
	Role          string
	ExpiresAt     time.Time
	CreatedAt     time.Time
}

// WorkspacePatch is a PATCH's three-way presence: nil leaves the field.
type WorkspacePatch struct {
	Name            *string
	DefaultCurrency *string
	Timezone        *string
}

// ErrVersionConflict is the optimistic-concurrency 409: the caller edited a
// stale copy. Current is the version the row carries now.
type ErrVersionConflict struct{ Current int }

func (e ErrVersionConflict) Error() string {
	return fmt.Sprintf("version conflict (current %d)", e.Current)
}

// The workspace limits come from the wire contract, not the database: the
// DB's CHECKs are the last word, the service produces 400s first.
const (
	maxWorkspaceNameRunes = 80
	inviteTTL             = 7 * 24 * time.Hour
)

func normalizeWorkspaceName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("%w: workspace name is required", ErrInvalid)
	}
	if len([]rune(name)) > maxWorkspaceNameRunes {
		return "", fmt.Errorf("%w: workspace name must be at most %d characters", ErrInvalid, maxWorkspaceNameRunes)
	}
	return name, nil
}

// normalizeCurrency keeps the MVP honest: the schema supports any ISO-4217
// code, but only IDR is exposed until the FX milestone.
func normalizeCurrency(raw, fallback string) (string, error) {
	currency := strings.ToUpper(strings.TrimSpace(raw))
	if currency == "" {
		currency = fallback
	}
	if currency != DefaultCurrency {
		return "", fmt.Errorf("%w: only %s is supported in MVP", ErrInvalid, DefaultCurrency)
	}
	return currency, nil
}

func normalizeTimezone(raw, fallback string) (string, error) {
	timezone := strings.TrimSpace(raw)
	if timezone == "" {
		timezone = fallback
	}
	if _, err := time.LoadLocation(timezone); err != nil {
		return "", fmt.Errorf("%w: unknown timezone %q", ErrInvalid, timezone)
	}
	return timezone, nil
}
