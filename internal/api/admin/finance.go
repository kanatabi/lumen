// finance.go — the finance application's transport. The module owns every
// rule; this file owns the wire grammar and the scope matrix. The API is
// versioned in the PATH (`/admin/finance/v1`): the future standalone service
// and the mobile app pin one string.
//
// The mount rides the CMS plane only. Finance tables live in the env's
// database (migration 0020); the admin control plane holds identity and the
// scope catalog and never mounts these routes.
//
// M1 surface: workspaces, members, invites and roles. Plan/period/expense
// routes join in their milestones. Every workspace-shaped request resolves
// the caller's membership in the store; a non-member sees 404, never a
// hidden row.
package admin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kanatabi/lumen/internal/finance"
	"github.com/kanatabi/lumen/internal/httpx"
	"github.com/kanatabi/lumen/internal/identity"
	"github.com/kanatabi/lumen/internal/scopes"
)

const (
	// financeBodyMax bounds every finance request body (the largest is a
	// workspace patch; 64 KiB is generous and finite).
	financeBodyMax = 64 << 10

	// FinanceRouteCount is the number of routes mountFinance registers. The
	// composition root logs it; finance_test.go walks the mount and keeps
	// this number honest.
	FinanceRouteCount = 60
)

// financeService is the module surface this package needs. It is an
// interface so handler tests prove the wire and the scope gates without a
// database, and so the composition root stays the only place the real
// Service is named.
type financeService interface {
	Meta() finance.Meta

	ListWorkspaces(ctx context.Context, principal finance.Principal) ([]finance.Workspace, error)
	GetWorkspace(ctx context.Context, principal finance.Principal, workspaceID string) (finance.Workspace, error)
	CreateWorkspace(ctx context.Context, principal finance.Principal, name, currency, timezone string) (finance.Workspace, error)
	UpdateWorkspace(ctx context.Context, principal finance.Principal, workspaceID string, patch finance.WorkspacePatch, expectedVersion int) (finance.Workspace, error)
	ArchiveWorkspace(ctx context.Context, principal finance.Principal, workspaceID string) error

	ListMembers(ctx context.Context, principal finance.Principal, workspaceID string) ([]finance.Member, error)
	SearchInvitees(ctx context.Context, principal finance.Principal, workspaceID, query string, limit int) ([]identity.Person, error)
	CreateInvite(ctx context.Context, principal finance.Principal, workspaceID, username, role string) (finance.Invite, bool, error)
	ListInvites(ctx context.Context, principal finance.Principal) ([]finance.Invite, error)
	AcceptInvite(ctx context.Context, principal finance.Principal, inviteID string) (finance.Invite, error)
	DeclineInvite(ctx context.Context, principal finance.Principal, inviteID string) error
	RevokeInvite(ctx context.Context, principal finance.Principal, workspaceID, inviteID string) error
	SetMemberRole(ctx context.Context, principal finance.Principal, workspaceID, targetID, role string) (finance.Member, error)
	RemoveMember(ctx context.Context, principal finance.Principal, workspaceID, targetID string) error

	ListPlans(ctx context.Context, principal finance.Principal, workspaceID string) ([]finance.Plan, error)
	CreatePlan(ctx context.Context, principal finance.Principal, workspaceID string, input finance.PlanInput) (finance.Plan, error)
	GetPlan(ctx context.Context, principal finance.Principal, planID string) (finance.Plan, error)
	UpdatePlan(ctx context.Context, principal finance.Principal, planID string, patch finance.PlanPatch, expectedVersion int) (finance.Plan, error)
	ArchivePlan(ctx context.Context, principal finance.Principal, planID string) error
	ListPeriods(ctx context.Context, principal finance.Principal, planID string) ([]finance.Period, error)
	EnsurePeriods(ctx context.Context, principal finance.Principal, planID, through string) (int, error)
	GetBudget(ctx context.Context, principal finance.Principal, periodID string) (finance.Budget, error)
	UpdatePlannedIncome(ctx context.Context, principal finance.Principal, periodID string, amount int64, expectedVersion int) (finance.Period, error)
	ListCategories(ctx context.Context, principal finance.Principal, planID string) ([]finance.Category, error)
	CreateCategory(ctx context.Context, principal finance.Principal, planID string, input finance.CategoryInput) (finance.Category, error)
	UpdateCategory(ctx context.Context, principal finance.Principal, categoryID string, input finance.CategoryInput, expectedVersion int) (finance.Category, error)
	ArchiveCategory(ctx context.Context, principal finance.Principal, categoryID string) error
	CreateBudgetLine(ctx context.Context, principal finance.Principal, periodID string, input finance.BudgetLineInput) (finance.BudgetLine, error)
	UpdateBudgetLine(ctx context.Context, principal finance.Principal, lineID string, amount int64, recurring *bool, expectedVersion int) (finance.BudgetLine, error)
	DeleteBudgetLine(ctx context.Context, principal finance.Principal, lineID string, expectedVersion int) error
	CreateBudgetSubItem(ctx context.Context, principal finance.Principal, periodID, lineID string, input finance.BudgetSubItemInput) (finance.BudgetSubItem, error)
	UpdateBudgetSubItem(ctx context.Context, principal finance.Principal, id string, amount int64, expectedVersion int) (finance.BudgetSubItem, error)
	DeleteBudgetSubItem(ctx context.Context, principal finance.Principal, id string, expectedVersion int) error
	CopyLastPeriod(ctx context.Context, principal finance.Principal, periodID string) (int, int, error)

	ListAccounts(ctx context.Context, principal finance.Principal, workspaceID string) ([]finance.Account, error)
	GetAccount(ctx context.Context, principal finance.Principal, accountID string) (finance.Account, error)
	CreateAccount(ctx context.Context, principal finance.Principal, workspaceID string, input finance.AccountInput) (finance.Account, error)
	UpdateAccount(ctx context.Context, principal finance.Principal, accountID string, patch finance.AccountPatch, expectedVersion int) (finance.Account, error)
	PostIncome(ctx context.Context, principal finance.Principal, workspaceID, accountID string, amount int64, occurredOn, description, clientID string) (finance.LedgerEntry, bool, error)
	PostTransfer(ctx context.Context, principal finance.Principal, workspaceID, fromID, toID string, amount int64, occurredOn, description, clientID string) (finance.TransferResult, bool, error)
	PostDebtPayment(ctx context.Context, principal finance.Principal, workspaceID, sourceID, liabilityID string, principalMinor, interestMinor int64, occurredOn, description, clientID string) (finance.TransferResult, bool, error)
	ListLedger(ctx context.Context, principal finance.Principal, workspaceID, accountID, kind, from, to, cursor string, limit int) (finance.LedgerPage, error)

	ListExpenses(ctx context.Context, principal finance.Principal, workspaceID, planID, periodID, categoryID, accountID, query, from, to, cursor string, limit int) ([]finance.Expense, string, error)
	ListPeriodExpenses(ctx context.Context, principal finance.Principal, periodID, query, cursor string, limit int) ([]finance.Expense, string, error)
	GetExpense(ctx context.Context, principal finance.Principal, expenseID string) (finance.Expense, error)
	CreateExpense(ctx context.Context, principal finance.Principal, input finance.ExpenseInput) (finance.Expense, bool, error)
	UpdateExpense(ctx context.Context, principal finance.Principal, expenseID string, patch finance.ExpensePatch, expectedVersion int) (finance.Expense, error)
	DeleteExpense(ctx context.Context, principal finance.Principal, expenseID string, expectedVersion int) error

	ListLinks(ctx context.Context, principal finance.Principal, planID string) ([]finance.PlanLink, error)
	CreateLink(ctx context.Context, principal finance.Principal, planID string, input finance.LinkInput) (finance.PlanLink, error)
	UpdateLink(ctx context.Context, principal finance.Principal, linkID string, patch finance.LinkPatch, expectedVersion int) (finance.PlanLink, error)
	Unlink(ctx context.Context, principal finance.Principal, linkID string) (finance.PlanLink, error)
	ListContributions(ctx context.Context, principal finance.Principal, workspaceID, planID, linkID, status, periodID, from, to, role, cursor string, limit int) (finance.ContributionPage, error)
	ConfirmContribution(ctx context.Context, principal finance.Principal, contributionID string) (finance.Contribution, error)
	SkipContribution(ctx context.Context, principal finance.Principal, contributionID string) (finance.Contribution, error)
	WorkspaceOverview(ctx context.Context, principal finance.Principal, workspaceID string) (finance.WorkspaceOverview, error)
	PlanAnalysis(ctx context.Context, principal finance.Principal, planID, periodID string) (finance.PlanAnalysis, error)
	WorkspaceAnalysis(ctx context.Context, principal finance.Principal, workspaceID string) (finance.WorkspaceAnalysis, error)
}

// EnableFinance mounts the finance application on the cms plane. A nil
// service leaves the routes absent (honest absence).
func (h *Handler) EnableFinance(svc financeService) { h.finance = svc }

// mountFinance registers the module's routes and its own scope door. The
// gate lives HERE (not in Mount) so the real 200/403 matrix is exercised by
// calling this function in tests — a forgotten gate cannot hide behind a
// hand-built router.
func (h *Handler) mountFinance(r chi.Router) {
	// ANY finance scope opens the app shell; each route narrows further.
	r.Use(h.requireAnyScope(finance.AllScopes()...))

	r.Get("/finance/v1", h.financeMeta)

	// Workspaces: any finance member may list/read; creating and changing a
	// workspace needs the manage scope (and, for changes, the admin role —
	// the service/store re-check it under the row lock).
	r.Get("/finance/v1/workspaces", h.financeListWorkspaces)
	r.With(h.requireScope(scopes.FinanceWorkspaceManage)).Post("/finance/v1/workspaces", h.financeCreateWorkspace)
	r.With(h.requireAnyScope(finance.ReadScopes()...)).
		Get("/finance/v1/workspaces/{id}", h.financeGetWorkspace)
	r.With(h.requireScope(scopes.FinanceWorkspaceManage)).Patch("/finance/v1/workspaces/{id}", h.financeUpdateWorkspace)
	r.With(h.requireScope(scopes.FinanceWorkspaceManage)).Post("/finance/v1/workspaces/{id}/archive", h.financeArchiveWorkspace)

	r.With(h.requireAnyScope(scopes.FinanceRead, scopes.FinanceWorkspaceRead)).
		Get("/finance/v1/workspaces/{id}/members", h.financeListMembers)
	r.With(h.requireScope(scopes.FinanceWorkspaceManage)).
		Get("/finance/v1/workspaces/{id}/people", h.financeSearchPeople)
	r.With(h.requireScope(scopes.FinanceWorkspaceManage)).
		Post("/finance/v1/workspaces/{id}/invites", h.financeCreateInvite)
	r.With(h.requireScope(scopes.FinanceWorkspaceManage)).
		Delete("/finance/v1/workspaces/{id}/invites/{iid}", h.financeRevokeInvite)
	r.With(h.requireScope(scopes.FinanceWorkspaceManage)).
		Patch("/finance/v1/workspaces/{id}/members/{uid}", h.financeSetMemberRole)
	r.With(h.requireScope(scopes.FinanceWorkspaceManage)).
		Delete("/finance/v1/workspaces/{id}/members/{uid}", h.financeRemoveMember)

	// The invite inbox is the invitee's own: any finance scope opens it.
	r.Get("/finance/v1/invites", h.financeListInvites)
	r.Post("/finance/v1/invites/{id}/accept", h.financeAcceptInvite)
	r.Post("/finance/v1/invites/{id}/decline", h.financeDeclineInvite)

	// M2: plans, periods, categories, budget lines. Reads ride any read
	// scope; plan/category writes plan.write; money writes budget.write.
	r.With(h.requireAnyScope(finance.ReadScopes()...)).
		Get("/finance/v1/workspaces/{id}/plans", h.financeListPlans)
	r.With(h.requireScope(scopes.FinancePlanWrite)).
		Post("/finance/v1/workspaces/{id}/plans", h.financeCreatePlan)
	r.With(h.requireAnyScope(finance.ReadScopes()...)).Get("/finance/v1/plans/{id}", h.financeGetPlan)
	r.With(h.requireScope(scopes.FinancePlanWrite)).
		Patch("/finance/v1/plans/{id}", h.financeUpdatePlan)
	r.With(h.requireScope(scopes.FinancePlanWrite)).
		Post("/finance/v1/plans/{id}/archive", h.financeArchivePlan)
	r.With(h.requireAnyScope(finance.ReadScopes()...)).
		Get("/finance/v1/plans/{id}/periods", h.financeListPeriods)
	r.With(h.requireScope(scopes.FinancePlanWrite)).
		Post("/finance/v1/plans/{id}/periods/ensure", h.financeEnsurePeriods)
	r.With(h.requireAnyScope(finance.ReadScopes()...)).
		Get("/finance/v1/periods/{id}", h.financeGetBudget)
	r.With(h.requireScope(scopes.FinanceBudgetWrite)).
		Patch("/finance/v1/periods/{id}", h.financeUpdatePlannedIncome)
	r.With(h.requireScope(scopes.FinanceBudgetWrite)).
		Post("/finance/v1/periods/{id}/budget-lines", h.financeCreateBudgetLine)
	r.With(h.requireScope(scopes.FinanceBudgetWrite)).
		Post("/finance/v1/periods/{id}/copy", h.financeCopyLastPeriod)
	r.With(h.requireScope(scopes.FinanceBudgetWrite)).
		Patch("/finance/v1/budget-lines/{id}", h.financeUpdateBudgetLine)
	r.With(h.requireScope(scopes.FinanceBudgetWrite)).
		Delete("/finance/v1/budget-lines/{id}", h.financeDeleteBudgetLine)
	r.With(h.requireScope(scopes.FinanceBudgetWrite)).
		Post("/finance/v1/periods/{id}/budget-lines/{lid}/subitems", h.financeCreateBudgetSubItem)
	r.With(h.requireScope(scopes.FinanceBudgetWrite)).
		Patch("/finance/v1/budget-subitems/{id}", h.financeUpdateBudgetSubItem)
	r.With(h.requireScope(scopes.FinanceBudgetWrite)).
		Delete("/finance/v1/budget-subitems/{id}", h.financeDeleteBudgetSubItem)
	r.With(h.requireAnyScope(finance.ReadScopes()...)).
		Get("/finance/v1/plans/{id}/categories", h.financeListCategories)
	r.With(h.requireScope(scopes.FinancePlanWrite)).
		Post("/finance/v1/plans/{id}/categories", h.financeCreateCategory)
	r.With(h.requireScope(scopes.FinancePlanWrite)).
		Patch("/finance/v1/categories/{id}", h.financeUpdateCategory)
	r.With(h.requireScope(scopes.FinancePlanWrite)).
		Delete("/finance/v1/categories/{id}", h.financeArchiveCategory)

	// M3: accounts + actual money movement.
	r.With(h.requireAnyScope(finance.ReadScopes()...)).
		Get("/finance/v1/workspaces/{id}/accounts", h.financeListAccounts)
	r.With(h.requireScope(scopes.FinanceWorkspaceManage)).
		Post("/finance/v1/workspaces/{id}/accounts", h.financeCreateAccount)
	r.With(h.requireAnyScope(finance.ReadScopes()...)).
		Get("/finance/v1/accounts/{id}", h.financeGetAccount)
	r.With(h.requireScope(scopes.FinanceWorkspaceManage)).
		Patch("/finance/v1/accounts/{id}", h.financeUpdateAccount)
	r.With(h.requireAnyScope(finance.ReadScopes()...)).
		Get("/finance/v1/workspaces/{id}/ledger", h.financeListLedger)
	r.With(h.requireAnyScope(finance.ReadScopes()...)).
		Get("/finance/v1/workspaces/{id}/income", h.financeListIncome)
	r.With(h.requireScope(scopes.FinanceExpenseWrite)).
		Post("/finance/v1/workspaces/{id}/income", h.financePostIncome)
	r.With(h.requireScope(scopes.FinanceExpenseWrite)).
		Post("/finance/v1/workspaces/{id}/transfers", h.financePostTransfer)
	r.With(h.requireScope(scopes.FinanceExpenseWrite)).
		Post("/finance/v1/workspaces/{id}/debt-payments", h.financePostDebtPayment)

	// M4: expenses and baskets.
	r.With(h.requireAnyScope(finance.ReadScopes()...)).
		Get("/finance/v1/workspaces/{id}/expenses", h.financeListExpenses)
	r.With(h.requireAnyScope(finance.ReadScopes()...)).
		Get("/finance/v1/periods/{id}/expenses", h.financeListPeriodExpenses)
	r.With(h.requireScope(scopes.FinanceExpenseWrite)).
		Post("/finance/v1/expenses", h.financeCreateExpense)
	r.With(h.requireAnyScope(finance.ReadScopes()...)).
		Get("/finance/v1/expenses/{id}", h.financeGetExpense)
	r.With(h.requireScope(scopes.FinanceExpenseWrite)).
		Patch("/finance/v1/expenses/{id}", h.financeUpdateExpense)
	r.With(h.requireScope(scopes.FinanceExpenseWrite)).
		Delete("/finance/v1/expenses/{id}", h.financeDeleteExpense)

	// M5: savings links and contributions.
	r.With(h.requireAnyScope(finance.ReadScopes()...)).
		Get("/finance/v1/plans/{id}/links", h.financeListLinks)
	r.With(h.requireScope(scopes.FinanceContributionWrite)).
		Post("/finance/v1/plans/{id}/links", h.financeCreateLink)
	r.With(h.requireScope(scopes.FinanceContributionWrite)).
		Patch("/finance/v1/links/{id}", h.financeUpdateLink)
	r.With(h.requireScope(scopes.FinanceContributionWrite)).
		Post("/finance/v1/links/{id}/unlink", h.financeUnlink)
	r.With(h.requireAnyScope(finance.ReadScopes()...)).
		Get("/finance/v1/workspaces/{id}/contributions", h.financeListContributions)
	r.With(h.requireScope(scopes.FinanceContributionWrite)).
		Post("/finance/v1/contributions/{id}/confirm", h.financeConfirmContribution)
	r.With(h.requireScope(scopes.FinanceContributionWrite)).
		Post("/finance/v1/contributions/{id}/skip", h.financeSkipContribution)
	r.With(h.requireAnyScope(finance.ReadScopes()...)).
		Get("/finance/v1/workspaces/{id}/overview", h.financeWorkspaceOverview)

	// M6: analysis (accrual and cash are separate read models).
	r.With(h.requireAnyScope(scopes.FinanceRead, scopes.FinanceAnalysisRead)).
		Get("/finance/v1/plans/{id}/analysis", h.financePlanAnalysis)
	r.With(h.requireAnyScope(scopes.FinanceRead, scopes.FinanceAnalysisRead)).
		Get("/finance/v1/workspaces/{id}/analysis", h.financeWorkspaceAnalysis)
}

// financeMeta answers the API root: app, version, default currency. It is
// the portal's mount probe and the boot test's wire witness.
func (h *Handler) financeMeta(w http.ResponseWriter, _ *http.Request) {
	meta := h.finance.Meta()
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"app":             meta.App,
		"apiVersion":      meta.APIVersion,
		"defaultCurrency": meta.DefaultCurrency,
	})
}

// ---- wire shapes (camelCase; mapped explicitly, never marshalled from the
// module's structs) ----

type financePermissionsWire struct {
	Read              bool `json:"read"`
	WorkspaceRead     bool `json:"workspaceRead"`
	PlanRead          bool `json:"planRead"`
	ExpenseRead       bool `json:"expenseRead"`
	AnalysisRead      bool `json:"analysisRead"`
	ContributionRead  bool `json:"contributionRead"`
	PlanWrite         bool `json:"planWrite"`
	BudgetWrite       bool `json:"budgetWrite"`
	ExpenseWrite      bool `json:"expenseWrite"`
	ContributionWrite bool `json:"contributionWrite"`
	WorkspaceManage   bool `json:"workspaceManage"`
}

type financeWorkspaceWire struct {
	ID              string                 `json:"id"`
	Name            string                 `json:"name"`
	DefaultCurrency string                 `json:"defaultCurrency"`
	Timezone        string                 `json:"timezone"`
	Role            string                 `json:"role"`
	Version         int                    `json:"version"`
	CreatedAt       time.Time              `json:"createdAt"`
	ArchivedAt      *time.Time             `json:"archivedAt"`
	Permissions     financePermissionsWire `json:"permissions"`
}

type financeMemberWire struct {
	UserID    string    `json:"userId"`
	Username  string    `json:"username"`
	Name      string    `json:"name"`
	Role      string    `json:"role"`
	InvitedBy *string   `json:"invitedBy"`
	JoinedAt  time.Time `json:"joinedAt"`
}

type financeInviteWire struct {
	ID            string    `json:"id"`
	WorkspaceID   string    `json:"workspaceId"`
	WorkspaceName string    `json:"workspaceName"`
	InviterID     string    `json:"inviterId"`
	InviterName   string    `json:"inviterName"`
	InviteeID     string    `json:"inviteeId"`
	Role          string    `json:"role"`
	ExpiresAt     time.Time `json:"expiresAt"`
	CreatedAt     time.Time `json:"createdAt"`
}

type financePersonWire struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Name     string `json:"name"`
}

func financeWorkspaceOut(w finance.Workspace) financeWorkspaceWire {
	return financeWorkspaceWire{
		ID: w.ID, Name: w.Name, DefaultCurrency: w.DefaultCurrency,
		Timezone: w.Timezone, Role: w.Role, Version: w.Version,
		CreatedAt: w.CreatedAt, ArchivedAt: w.ArchivedAt,
		Permissions: financePermissionsWire{
			Read: w.Permissions.Read, WorkspaceRead: w.Permissions.WorkspaceRead,
			PlanRead: w.Permissions.PlanRead, ExpenseRead: w.Permissions.ExpenseRead,
			AnalysisRead:     w.Permissions.AnalysisRead,
			ContributionRead: w.Permissions.ContributionRead,
			PlanWrite:        w.Permissions.PlanWrite, BudgetWrite: w.Permissions.BudgetWrite,
			ExpenseWrite:      w.Permissions.ExpenseWrite,
			ContributionWrite: w.Permissions.ContributionWrite,
			WorkspaceManage:   w.Permissions.WorkspaceManage,
		},
	}
}

func financeMemberOut(m finance.Member) financeMemberWire {
	return financeMemberWire{
		UserID: m.UserID, Username: m.Username, Name: m.Name, Role: m.Role,
		InvitedBy: m.InvitedBy, JoinedAt: m.JoinedAt,
	}
}

func financeInviteOut(i finance.Invite) financeInviteWire {
	return financeInviteWire{
		ID: i.ID, WorkspaceID: i.WorkspaceID, WorkspaceName: i.WorkspaceName,
		InviterID: i.InviterID, InviterName: i.InviterName, InviteeID: i.InviteeID,
		Role: i.Role, ExpiresAt: i.ExpiresAt, CreatedAt: i.CreatedAt,
	}
}

// ---- handlers ----

func (h *Handler) financeListWorkspaces(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	list, err := h.finance.ListWorkspaces(r.Context(), principal)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	out := make([]financeWorkspaceWire, len(list))
	for i, workspace := range list {
		out[i] = financeWorkspaceOut(workspace)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"workspaces": out})
}

func (h *Handler) financeCreateWorkspace(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		Name            string `json:"name"`
		DefaultCurrency string `json:"defaultCurrency"`
		Timezone        string `json:"timezone"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	workspace, err := h.finance.CreateWorkspace(r.Context(), principal, body.Name, body.DefaultCurrency, body.Timezone)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"workspace": financeWorkspaceOut(workspace)})
}

func (h *Handler) financeGetWorkspace(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	workspace, err := h.finance.GetWorkspace(r.Context(), principal, chi.URLParam(r, "id"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"workspace": financeWorkspaceOut(workspace)})
}

func (h *Handler) financeUpdateWorkspace(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		Name            *string `json:"name"`
		DefaultCurrency *string `json:"defaultCurrency"`
		Timezone        *string `json:"timezone"`
		ExpectedVersion int     `json:"expectedVersion"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	expected, ok := financeExpectedVersion(w, r, body.ExpectedVersion)
	if !ok {
		return
	}
	workspace, err := h.finance.UpdateWorkspace(r.Context(), principal, chi.URLParam(r, "id"),
		finance.WorkspacePatch{Name: body.Name, DefaultCurrency: body.DefaultCurrency, Timezone: body.Timezone},
		expected)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"workspace": financeWorkspaceOut(workspace)})
}

func (h *Handler) financeArchiveWorkspace(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.finance.ArchiveWorkspace(r.Context(), principal, chi.URLParam(r, "id")); err != nil {
		h.financeFail(w, r, err)
		return
	}
	financeNoContent(w)
}

func (h *Handler) financeListMembers(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	members, err := h.finance.ListMembers(r.Context(), principal, chi.URLParam(r, "id"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	out := make([]financeMemberWire, len(members))
	for i, member := range members {
		out[i] = financeMemberOut(member)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"members": out})
}

// financeSearchPeople is the invite typeahead: workspace admins only, via
// the identity door; email is a match key and never a response field.
func (h *Handler) financeSearchPeople(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	people, err := h.finance.SearchInvitees(r.Context(), principal,
		chi.URLParam(r, "id"), r.URL.Query().Get("q"), limit)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	out := make([]financePersonWire, len(people))
	for i, person := range people {
		out[i] = financePersonWire{ID: person.ID, Username: person.Username, Name: person.Name}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"people": out})
}

func (h *Handler) financeCreateInvite(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		Username string `json:"username"`
		Role     string `json:"role"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	invite, created, err := h.finance.CreateInvite(r.Context(), principal,
		chi.URLParam(r, "id"), body.Username, body.Role)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	httpx.WriteJSON(w, status, map[string]any{"invite": financeInviteOut(invite)})
}

func (h *Handler) financeRevokeInvite(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.finance.RevokeInvite(r.Context(), principal,
		chi.URLParam(r, "id"), chi.URLParam(r, "iid")); err != nil {
		h.financeFail(w, r, err)
		return
	}
	financeNoContent(w)
}

func (h *Handler) financeListInvites(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	invites, err := h.finance.ListInvites(r.Context(), principal)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	out := make([]financeInviteWire, len(invites))
	for i, invite := range invites {
		out[i] = financeInviteOut(invite)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"invites": out})
}

func (h *Handler) financeAcceptInvite(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	invite, err := h.finance.AcceptInvite(r.Context(), principal, chi.URLParam(r, "id"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"invite": financeInviteOut(invite)})
}

func (h *Handler) financeDeclineInvite(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.finance.DeclineInvite(r.Context(), principal, chi.URLParam(r, "id")); err != nil {
		h.financeFail(w, r, err)
		return
	}
	financeNoContent(w)
}

func (h *Handler) financeSetMemberRole(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		Role string `json:"role"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	member, err := h.finance.SetMemberRole(r.Context(), principal,
		chi.URLParam(r, "id"), chi.URLParam(r, "uid"), body.Role)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"member": financeMemberOut(member)})
}

func (h *Handler) financeRemoveMember(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.finance.RemoveMember(r.Context(), principal,
		chi.URLParam(r, "id"), chi.URLParam(r, "uid")); err != nil {
		h.financeFail(w, r, err)
		return
	}
	financeNoContent(w)
}

// financeNoContent answers 204 with the private-cache header (a bodyless
// success must carry the contract too).
func financeNoContent(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// ---- request helpers ----

func financePrincipal(w http.ResponseWriter, r *http.Request) (finance.Principal, bool) {
	p, ok := principalFrom(r.Context())
	if !ok {
		httpx.WriteErr(w, http.StatusUnauthorized, "unauthorized")
		return finance.Principal{}, false
	}
	return finance.Principal{ID: p.ID, Username: p.Username, Scopes: p.Scopes}, true
}

func decodeFinanceBody(w http.ResponseWriter, r *http.Request, target any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, financeBodyMax)).Decode(target); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	return true
}

// financeExpectedVersion reads If-Match first (the wire contract), then the
// body's expectedVersion. A missing/zero value is 428: the caller must state
// the version it read, or the update would be a blind overwrite.
func financeExpectedVersion(w http.ResponseWriter, r *http.Request, bodyVersion int) (int, bool) {
	if raw := strings.TrimSpace(r.Header.Get("If-Match")); raw != "" {
		raw = strings.Trim(raw, `"`)
		version, err := strconv.Atoi(raw)
		if err != nil || version <= 0 {
			httpx.WriteErr(w, http.StatusBadRequest, "If-Match must carry a positive version")
			return 0, false
		}
		return version, true
	}
	if bodyVersion <= 0 {
		httpx.WriteErr(w, http.StatusPreconditionRequired, "If-Match (or expectedVersion) is required")
		return 0, false
	}
	return bodyVersion, true
}

// financeFail maps the module's sentinels to the one status table the FE
// relies on. A version conflict carries the current version so the UI can
// refetch exactly that row.
func (h *Handler) financeFail(w http.ResponseWriter, r *http.Request, err error) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "22P02" {
		// A malformed UUID in a path is a not-found id, never a 500.
		httpx.WriteErr(w, http.StatusNotFound, "not found")
		return
	}
	if errors.As(err, &pgErr) && (pgErr.Code == "40P01" || pgErr.Code == "40001") {
		// Deadlock/serialization exhaustion: the caller may retry safely.
		httpx.WriteErr(w, http.StatusConflict, "conflict — retry")
		return
	}
	var duplicate finance.ErrDuplicateBudgetLine
	if errors.As(err, &duplicate) {
		httpx.WriteJSON(w, http.StatusConflict, map[string]any{
			"error":       "duplicate budget line",
			"currentLine": financeBudgetLineOut(duplicate.Line),
		})
		return
	}
	var versionConflict finance.ErrVersionConflict
	switch {
	case errors.As(err, &versionConflict):
		httpx.WriteJSON(w, http.StatusConflict, map[string]any{
			"error":          "version conflict — reload and retry",
			"currentVersion": versionConflict.Current,
		})
	case errors.Is(err, finance.ErrInvalid):
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, finance.ErrNotFound):
		httpx.WriteErr(w, http.StatusNotFound, "not found")
	case errors.Is(err, finance.ErrConflict):
		// Strip the sentinel prefix: the UI renders this copy verbatim.
		httpx.WriteErr(w, http.StatusConflict,
			strings.TrimPrefix(err.Error(), finance.ErrConflict.Error()+": "))
	case errors.Is(err, finance.ErrExpired):
		httpx.WriteErr(w, http.StatusGone, "this invite expired — ask to be re-invited")
	case errors.Is(err, finance.ErrForbidden):
		httpx.WriteErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, finance.ErrUnavailable), errors.Is(err, identity.ErrUnavailable):
		httpx.WriteErr(w, http.StatusServiceUnavailable, "finance storage or identity directory unavailable")
	default:
		httpx.Fail(w, r, err)
	}
}

// ---- M2 wire shapes ----

type financePlanWire struct {
	ID              string    `json:"id"`
	WorkspaceID     string    `json:"workspaceId"`
	Name            string    `json:"name"`
	ScheduleType    string    `json:"scheduleType"`
	Recurrence      *string   `json:"recurrence"`
	StartsOn        string    `json:"startsOn"`
	EndsOn          *string   `json:"endsOn"`
	Currency        string    `json:"currency"`
	BudgetCopyMode  string    `json:"budgetCopyMode"`
	Status          string    `json:"status"`
	Version         int       `json:"version"`
	CreatedAt       time.Time `json:"createdAt"`
	CurrentPeriodID *string   `json:"currentPeriodId"`
	TargetMinor     *int64    `json:"targetMinor"`
	TargetDate      *string   `json:"targetDate"`
}

type financePeriodWire struct {
	ID                 string `json:"id"`
	PlanID             string `json:"planId"`
	StartsOn           string `json:"startsOn"`
	EndsOn             string `json:"endsOn"`
	PlannedIncomeMinor int64  `json:"plannedIncomeMinor"`
	Version            int    `json:"version"`
	Status             string `json:"status"`
}

type financeCategoryWire struct {
	ID        string `json:"id"`
	PlanID    string `json:"planId"`
	Name      string `json:"name"`
	Icon      string `json:"icon"`
	Color     string `json:"color"`
	Recurring bool   `json:"recurring"`
	SortOrder int    `json:"sortOrder"`
	Version   int    `json:"version"`
}

type financeBudgetLineWire struct {
	ID          string                     `json:"id"`
	PeriodID    string                     `json:"periodId"`
	Kind        string                     `json:"kind"`
	CategoryID  *string                    `json:"categoryId"`
	AccountID   *string                    `json:"accountId"`
	AmountMinor int64                      `json:"amountMinor"`
	Recurring   bool                       `json:"recurring"`
	Version     int                        `json:"version"`
	Category    *financeCategoryWire       `json:"category,omitempty"`
	SubItems    []financeBudgetSubItemWire `json:"subItems"`
}

type financeBudgetWire struct {
	Period               financePeriodWire       `json:"period"`
	Lines                []financeBudgetLineWire `json:"lines"`
	PlannedIncomeMinor   int64                   `json:"plannedIncomeMinor"`
	AllocatedMinor       int64                   `json:"allocatedMinor"`
	UnallocatedMinor     int64                   `json:"unallocatedMinor"`
	SpentMinor           int64                   `json:"spentMinor"`
	PlannedSavingsMinor  int64                   `json:"plannedSavingsMinor"`
	FundedMinor          int64                   `json:"fundedMinor"`
	SavingsExpectedMinor int64                   `json:"savingsExpectedMinor"`
}

type financeBudgetSubItemWire struct {
	ID             string `json:"id"`
	PeriodID       string `json:"periodId"`
	CategoryID     string `json:"categoryId"`
	CategoryItemID string `json:"categoryItemId"`
	Name           string `json:"name"`
	AmountMinor    int64  `json:"amountMinor"`
	SortOrder      int    `json:"sortOrder"`
	Version        int    `json:"version"`
}

func financeBudgetSubItemOut(item finance.BudgetSubItem) financeBudgetSubItemWire {
	return financeBudgetSubItemWire{
		ID: item.ID, PeriodID: item.PeriodID, CategoryID: item.CategoryID,
		CategoryItemID: item.CategoryItemID, Name: item.Name,
		AmountMinor: item.AmountMinor, SortOrder: item.SortOrder, Version: item.Version,
	}
}

func financeDatePtr(value *time.Time) *string {
	if value == nil {
		return nil
	}
	formatted := planDate(*value)
	return &formatted
}

func planDate(t time.Time) string { return t.Format("2006-01-02") }

func financePlanOut(p finance.Plan) financePlanWire {
	var ends *string
	if p.EndsOn != nil {
		value := planDate(*p.EndsOn)
		ends = &value
	}
	var recurrence *string
	if p.Recurrence != "" {
		value := p.Recurrence
		recurrence = &value
	}
	return financePlanWire{
		ID: p.ID, WorkspaceID: p.WorkspaceID, Name: p.Name, ScheduleType: p.ScheduleType,
		Recurrence: recurrence, StartsOn: planDate(p.StartsOn), EndsOn: ends,
		Currency: p.Currency, BudgetCopyMode: p.BudgetCopyMode, Status: p.Status,
		Version: p.Version, CreatedAt: p.CreatedAt, CurrentPeriodID: p.CurrentPeriodID,
		TargetMinor: p.TargetMinor, TargetDate: financeDatePtr(p.TargetDate),
	}
}

func financePeriodOut(p finance.Period) financePeriodWire {
	return financePeriodWire{
		ID: p.ID, PlanID: p.PlanID, StartsOn: planDate(p.StartsOn), EndsOn: planDate(p.EndsOn),
		PlannedIncomeMinor: p.PlannedIncomeMinor, Version: p.Version, Status: p.Status,
	}
}

func financeCategoryOut(c finance.Category) financeCategoryWire {
	return financeCategoryWire{
		ID: c.ID, PlanID: c.PlanID, Name: c.Name, Icon: c.Icon, Color: c.Color,
		Recurring: c.Recurring, SortOrder: c.SortOrder, Version: c.Version,
	}
}

func financeBudgetLineOut(l finance.BudgetLine) financeBudgetLineWire {
	out := financeBudgetLineWire{
		ID: l.ID, PeriodID: l.PeriodID, Kind: l.Kind, CategoryID: l.CategoryID,
		AccountID: l.AccountID, AmountMinor: l.AmountMinor, Recurring: l.Recurring, Version: l.Version,
	}
	if l.Category != nil {
		category := financeCategoryOut(*l.Category)
		out.Category = &category
	}
	out.SubItems = make([]financeBudgetSubItemWire, len(l.SubItems))
	for i, item := range l.SubItems {
		out.SubItems[i] = financeBudgetSubItemOut(item)
	}
	return out
}

func financeBudgetOut(b finance.Budget) financeBudgetWire {
	lines := make([]financeBudgetLineWire, len(b.Lines))
	for i, line := range b.Lines {
		lines[i] = financeBudgetLineOut(line)
	}
	return financeBudgetWire{
		Period: financePeriodOut(b.Period), Lines: lines,
		PlannedIncomeMinor: b.PlannedIncome, AllocatedMinor: b.Allocated,
		UnallocatedMinor: b.Unallocated, SpentMinor: b.SpentMinor,
		PlannedSavingsMinor: b.PlannedSavingsMinor, FundedMinor: b.FundedMinor,
		SavingsExpectedMinor: b.SavingsExpectedMinor,
	}
}

// ---- M2 handlers ----

func (h *Handler) financeListPlans(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	plans, err := h.finance.ListPlans(r.Context(), principal, chi.URLParam(r, "id"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	out := make([]financePlanWire, len(plans))
	for i, plan := range plans {
		// The store's LATERAL join already resolved currentPeriodId; the
		// list stays a pure read (opening a plan runs the lazy ensure).
		out[i] = financePlanOut(plan)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"plans": out})
}

func (h *Handler) financeCreatePlan(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		Name           string `json:"name"`
		ScheduleType   string `json:"scheduleType"`
		Recurrence     string `json:"recurrence"`
		StartsOn       string `json:"startsOn"`
		EndsOn         string `json:"endsOn"`
		BudgetCopyMode string `json:"budgetCopyMode"`
		TargetMinor    *int64 `json:"targetMinor"`
		TargetDate     string `json:"targetDate"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	plan, err := h.finance.CreatePlan(r.Context(), principal, chi.URLParam(r, "id"),
		finance.PlanInput{Name: body.Name, ScheduleType: body.ScheduleType, Recurrence: body.Recurrence,
			StartsOn: body.StartsOn, EndsOn: body.EndsOn, BudgetCopyMode: body.BudgetCopyMode,
			TargetMinor: body.TargetMinor, TargetDate: body.TargetDate})
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	planWire := financePlanOut(plan)
	response := map[string]any{"plan": planWire}
	if periods, err := h.finance.ListPeriods(r.Context(), principal, plan.ID); err == nil && len(periods) > 0 {
		// `period` is the current envelope when one exists, otherwise the
		// first generated (upcoming) one. currentPeriodId is set ONLY when a
		// current period actually exists.
		payload := periods[0]
		for _, period := range periods {
			if period.Status == finance.PeriodCurrent {
				payload = period
				id := period.ID
				planWire.CurrentPeriodID = &id
				break
			}
		}
		response["period"] = financePeriodOut(payload)
		response["plan"] = planWire
	}
	httpx.WriteJSON(w, http.StatusCreated, response)
}

func (h *Handler) financeGetPlan(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	plan, err := h.finance.GetPlan(r.Context(), principal, chi.URLParam(r, "id"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"plan": financePlanOut(plan)})
}

func (h *Handler) financeUpdatePlan(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		Name            *string `json:"name"`
		Currency        *string `json:"currency"`
		BudgetCopyMode  *string `json:"budgetCopyMode"`
		TargetMinor     *int64  `json:"targetMinor"`
		TargetDate      *string `json:"targetDate"`
		ExpectedVersion int     `json:"expectedVersion"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	expected, ok := financeExpectedVersion(w, r, body.ExpectedVersion)
	if !ok {
		return
	}
	plan, err := h.finance.UpdatePlan(r.Context(), principal, chi.URLParam(r, "id"),
		finance.PlanPatch{Name: body.Name, Currency: body.Currency,
			BudgetCopyMode: body.BudgetCopyMode, TargetMinor: body.TargetMinor,
			TargetDate: body.TargetDate}, expected)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"plan": financePlanOut(plan)})
}

func (h *Handler) financeArchivePlan(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.finance.ArchivePlan(r.Context(), principal, chi.URLParam(r, "id")); err != nil {
		h.financeFail(w, r, err)
		return
	}
	financeNoContent(w)
}

func (h *Handler) financeListPeriods(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	periods, err := h.finance.ListPeriods(r.Context(), principal, chi.URLParam(r, "id"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	out := make([]financePeriodWire, len(periods))
	for i, period := range periods {
		out[i] = financePeriodOut(period)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"periods": out})
}

func (h *Handler) financeEnsurePeriods(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		Through string `json:"through"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, financeBodyMax)).Decode(&body); err != nil &&
		!errors.Is(err, io.EOF) {
		httpx.WriteErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	created, err := h.finance.EnsurePeriods(r.Context(), principal, chi.URLParam(r, "id"), body.Through)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"created": created})
}

func (h *Handler) financeGetBudget(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	budget, err := h.finance.GetBudget(r.Context(), principal, chi.URLParam(r, "id"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"budget": financeBudgetOut(budget)})
}

func (h *Handler) financeUpdatePlannedIncome(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		PlannedIncomeMinor int64 `json:"plannedIncomeMinor"`
		ExpectedVersion    int   `json:"expectedVersion"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	expected, ok := financeExpectedVersion(w, r, body.ExpectedVersion)
	if !ok {
		return
	}
	period, err := h.finance.UpdatePlannedIncome(r.Context(), principal, chi.URLParam(r, "id"),
		body.PlannedIncomeMinor, expected)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"period": financePeriodOut(period)})
}

func (h *Handler) financeCreateBudgetLine(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		Kind        string  `json:"kind"`
		CategoryID  *string `json:"categoryId"`
		AccountID   *string `json:"accountId"`
		AmountMinor int64   `json:"amountMinor"`
		Recurring   *bool   `json:"recurring"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	line, err := h.finance.CreateBudgetLine(r.Context(), principal, chi.URLParam(r, "id"),
		finance.BudgetLineInput{Kind: body.Kind, CategoryID: body.CategoryID, AccountID: body.AccountID,
			AmountMinor: body.AmountMinor, Recurring: body.Recurring})
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"line": financeBudgetLineOut(line)})
}

func (h *Handler) financeUpdateBudgetLine(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		AmountMinor     int64 `json:"amountMinor"`
		Recurring       *bool `json:"recurring"`
		ExpectedVersion int   `json:"expectedVersion"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	expected, ok := financeExpectedVersion(w, r, body.ExpectedVersion)
	if !ok {
		return
	}
	line, err := h.finance.UpdateBudgetLine(r.Context(), principal, chi.URLParam(r, "id"),
		body.AmountMinor, body.Recurring, expected)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"line": financeBudgetLineOut(line)})
}

func (h *Handler) financeDeleteBudgetLine(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	expected, ok := financeExpectedVersion(w, r, 0)
	if !ok {
		return
	}
	if err := h.finance.DeleteBudgetLine(r.Context(), principal, chi.URLParam(r, "id"), expected); err != nil {
		h.financeFail(w, r, err)
		return
	}
	financeNoContent(w)
}

func (h *Handler) financeCreateBudgetSubItem(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		Name        string `json:"name"`
		AmountMinor int64  `json:"amountMinor"`
		SortOrder   int    `json:"sortOrder"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	item, err := h.finance.CreateBudgetSubItem(r.Context(), principal, chi.URLParam(r, "id"),
		chi.URLParam(r, "lid"), finance.BudgetSubItemInput{
			Name: body.Name, AmountMinor: body.AmountMinor, SortOrder: body.SortOrder,
		})
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"subItem": financeBudgetSubItemOut(item)})
}

func (h *Handler) financeUpdateBudgetSubItem(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		AmountMinor     int64 `json:"amountMinor"`
		ExpectedVersion int   `json:"expectedVersion"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	expected, ok := financeExpectedVersion(w, r, body.ExpectedVersion)
	if !ok {
		return
	}
	item, err := h.finance.UpdateBudgetSubItem(r.Context(), principal, chi.URLParam(r, "id"),
		body.AmountMinor, expected)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"subItem": financeBudgetSubItemOut(item)})
}

func (h *Handler) financeDeleteBudgetSubItem(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	expected, ok := financeExpectedVersion(w, r, 0)
	if !ok {
		return
	}
	if err := h.finance.DeleteBudgetSubItem(r.Context(), principal, chi.URLParam(r, "id"), expected); err != nil {
		h.financeFail(w, r, err)
		return
	}
	financeNoContent(w)
}

func (h *Handler) financeCopyLastPeriod(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	created, skipped, err := h.finance.CopyLastPeriod(r.Context(), principal, chi.URLParam(r, "id"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"created": created, "skipped": skipped})
}

func (h *Handler) financeListCategories(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	categories, err := h.finance.ListCategories(r.Context(), principal, chi.URLParam(r, "id"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	out := make([]financeCategoryWire, len(categories))
	for i, category := range categories {
		out[i] = financeCategoryOut(category)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"categories": out})
}

func (h *Handler) financeCreateCategory(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		Name      string `json:"name"`
		Icon      string `json:"icon"`
		Color     string `json:"color"`
		Recurring bool   `json:"recurring"`
		SortOrder int    `json:"sortOrder"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	category, err := h.finance.CreateCategory(r.Context(), principal, chi.URLParam(r, "id"),
		finance.CategoryInput{Name: body.Name, Icon: body.Icon, Color: body.Color,
			Recurring: body.Recurring, SortOrder: body.SortOrder})
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"category": financeCategoryOut(category)})
}

func (h *Handler) financeUpdateCategory(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		Name            string `json:"name"`
		Icon            string `json:"icon"`
		Color           string `json:"color"`
		Recurring       bool   `json:"recurring"`
		SortOrder       int    `json:"sortOrder"`
		ExpectedVersion int    `json:"expectedVersion"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	expected, ok := financeExpectedVersion(w, r, body.ExpectedVersion)
	if !ok {
		return
	}
	category, err := h.finance.UpdateCategory(r.Context(), principal, chi.URLParam(r, "id"),
		finance.CategoryInput{Name: body.Name, Icon: body.Icon, Color: body.Color,
			Recurring: body.Recurring, SortOrder: body.SortOrder}, expected)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"category": financeCategoryOut(category)})
}

func (h *Handler) financeArchiveCategory(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.finance.ArchiveCategory(r.Context(), principal, chi.URLParam(r, "id")); err != nil {
		h.financeFail(w, r, err)
		return
	}
	financeNoContent(w)
}

// ---- M3 wire shapes ----

type financeAccountWire struct {
	ID                  string     `json:"id"`
	WorkspaceID         string     `json:"workspaceId"`
	Name                string     `json:"name"`
	Type                string     `json:"type"`
	Currency            string     `json:"currency"`
	OpeningBalanceMinor int64      `json:"openingBalanceMinor"`
	BalanceMinor        int64      `json:"balanceMinor"`
	CreditLimitMinor    *int64     `json:"creditLimitMinor"`
	StatementDay        *int       `json:"statementDay"`
	DueDay              *int       `json:"dueDay"`
	InterestRateBPS     *int       `json:"interestRateBps"`
	ArchivedAt          *time.Time `json:"archivedAt"`
	Version             int        `json:"version"`
	CreatedAt           time.Time  `json:"createdAt"`
}

type financeLedgerWire struct {
	ID               string    `json:"id"`
	WorkspaceID      string    `json:"workspaceId"`
	AccountID        string    `json:"accountId"`
	Kind             string    `json:"kind"`
	AmountMinor      int64     `json:"amountMinor"`
	Currency         string    `json:"currency"`
	OccurredOn       string    `json:"occurredOn"`
	Description      string    `json:"description"`
	ExpenseID        *string   `json:"expenseId"`
	PlanID           *string   `json:"planId"`
	ContributionID   *string   `json:"contributionId"`
	TransferID       *string   `json:"transferId"`
	CounterAccountID *string   `json:"counterAccountId"`
	ClientID         *string   `json:"clientId"`
	CreatedBy        *string   `json:"createdBy"`
	CreatedAt        time.Time `json:"createdAt"`
}

func financeAccountOut(a finance.Account) financeAccountWire {
	return financeAccountWire{
		ID: a.ID, WorkspaceID: a.WorkspaceID, Name: a.Name, Type: a.Type,
		Currency: a.Currency, OpeningBalanceMinor: a.OpeningBalanceMinor,
		BalanceMinor: a.BalanceMinor, CreditLimitMinor: a.CreditLimitMinor,
		StatementDay: a.StatementDay, DueDay: a.DueDay,
		InterestRateBPS: a.InterestRateBPS, ArchivedAt: a.ArchivedAt,
		Version: a.Version, CreatedAt: a.CreatedAt,
	}
}

func financeLedgerOut(e finance.LedgerEntry) financeLedgerWire {
	return financeLedgerWire{
		ID: e.ID, WorkspaceID: e.WorkspaceID, AccountID: e.AccountID, Kind: e.Kind,
		AmountMinor: e.AmountMinor, Currency: e.Currency, OccurredOn: planDate(e.OccurredOn),
		Description: e.Description, ExpenseID: e.ExpenseID, PlanID: e.PlanID,
		ContributionID: e.ContributionID, TransferID: e.TransferID,
		CounterAccountID: e.CounterAccountID, ClientID: e.ClientID,
		CreatedBy: e.CreatedBy, CreatedAt: e.CreatedAt,
	}
}

func (h *Handler) financeListAccounts(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	accounts, err := h.finance.ListAccounts(r.Context(), principal, chi.URLParam(r, "id"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	out := make([]financeAccountWire, len(accounts))
	for i, account := range accounts {
		out[i] = financeAccountOut(account)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"accounts": out})
}

func (h *Handler) financeCreateAccount(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		Name                string `json:"name"`
		Type                string `json:"type"`
		Currency            string `json:"currency"`
		OpeningBalanceMinor int64  `json:"openingBalanceMinor"`
		CreditLimitMinor    *int64 `json:"creditLimitMinor"`
		StatementDay        *int   `json:"statementDay"`
		DueDay              *int   `json:"dueDay"`
		InterestRateBPS     *int   `json:"interestRateBps"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	account, err := h.finance.CreateAccount(r.Context(), principal, chi.URLParam(r, "id"),
		finance.AccountInput{Name: body.Name, Type: body.Type, Currency: body.Currency,
			OpeningBalanceMinor: body.OpeningBalanceMinor, CreditLimitMinor: body.CreditLimitMinor,
			StatementDay: body.StatementDay, DueDay: body.DueDay, InterestRateBPS: body.InterestRateBPS})
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"account": financeAccountOut(account)})
}

func (h *Handler) financeGetAccount(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	account, err := h.finance.GetAccount(r.Context(), principal, chi.URLParam(r, "id"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"account": financeAccountOut(account)})
}

func (h *Handler) financeUpdateAccount(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		Name                *string `json:"name"`
		OpeningBalanceMinor *int64  `json:"openingBalanceMinor"`
		CreditLimitMinor    *int64  `json:"creditLimitMinor"`
		StatementDay        *int    `json:"statementDay"`
		DueDay              *int    `json:"dueDay"`
		InterestRateBPS     *int    `json:"interestRateBps"`
		Archived            *bool   `json:"archived"`
		ExpectedVersion     int     `json:"expectedVersion"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	expected, ok := financeExpectedVersion(w, r, body.ExpectedVersion)
	if !ok {
		return
	}
	account, err := h.finance.UpdateAccount(r.Context(), principal, chi.URLParam(r, "id"),
		finance.AccountPatch{Name: body.Name, OpeningBalanceMinor: body.OpeningBalanceMinor,
			CreditLimitMinor: body.CreditLimitMinor, StatementDay: body.StatementDay,
			DueDay: body.DueDay, InterestRateBPS: body.InterestRateBPS, Archived: body.Archived},
		expected)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"account": financeAccountOut(account)})
}

func (h *Handler) financeListLedger(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	page, err := h.finance.ListLedger(r.Context(), principal, chi.URLParam(r, "id"),
		r.URL.Query().Get("account"), r.URL.Query().Get("kind"),
		r.URL.Query().Get("from"), r.URL.Query().Get("to"),
		r.URL.Query().Get("cursor"), limit)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	out := make([]financeLedgerWire, len(page.Entries))
	for i, entry := range page.Entries {
		out[i] = financeLedgerOut(entry)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"entries": out, "nextCursor": page.NextCursor})
}

func (h *Handler) financeListIncome(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	page, err := h.finance.ListLedger(r.Context(), principal, chi.URLParam(r, "id"),
		r.URL.Query().Get("account"), finance.LedgerIncome,
		r.URL.Query().Get("from"), r.URL.Query().Get("to"),
		r.URL.Query().Get("cursor"), limit)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	out := make([]financeLedgerWire, len(page.Entries))
	for i, entry := range page.Entries {
		out[i] = financeLedgerOut(entry)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"entries": out, "nextCursor": page.NextCursor})
}

func (h *Handler) financePostIncome(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		AccountID   string `json:"accountId"`
		AmountMinor int64  `json:"amountMinor"`
		OccurredOn  string `json:"occurredOn"`
		Description string `json:"description"`
		ClientID    string `json:"clientId"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	entry, replayed, err := h.finance.PostIncome(r.Context(), principal, chi.URLParam(r, "id"),
		body.AccountID, body.AmountMinor, body.OccurredOn, body.Description, body.ClientID)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, map[string]any{"entry": financeLedgerOut(entry), "replayed": replayed})
}

func (h *Handler) financePostTransfer(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		FromAccountID string `json:"fromAccountId"`
		ToAccountID   string `json:"toAccountId"`
		AmountMinor   int64  `json:"amountMinor"`
		OccurredOn    string `json:"occurredOn"`
		Description   string `json:"description"`
		ClientID      string `json:"clientId"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	result, replayed, err := h.finance.PostTransfer(r.Context(), principal, chi.URLParam(r, "id"),
		body.FromAccountID, body.ToAccountID, body.AmountMinor, body.OccurredOn,
		body.Description, body.ClientID)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	out := make([]financeLedgerWire, len(result.Out))
	for i, entry := range result.Out {
		out[i] = financeLedgerOut(entry)
	}
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, map[string]any{"entries": out, "replayed": replayed})
}

func (h *Handler) financePostDebtPayment(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		SourceAccountID    string `json:"sourceAccountId"`
		LiabilityAccountID string `json:"liabilityAccountId"`
		PrincipalMinor     int64  `json:"principalMinor"`
		InterestMinor      int64  `json:"interestMinor"`
		OccurredOn         string `json:"occurredOn"`
		Description        string `json:"description"`
		ClientID           string `json:"clientId"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	result, replayed, err := h.finance.PostDebtPayment(r.Context(), principal, chi.URLParam(r, "id"),
		body.SourceAccountID, body.LiabilityAccountID, body.PrincipalMinor,
		body.InterestMinor, body.OccurredOn, body.Description, body.ClientID)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	out := make([]financeLedgerWire, len(result.Out))
	for i, entry := range result.Out {
		out[i] = financeLedgerOut(entry)
	}
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, map[string]any{"entries": out, "replayed": replayed})
}

// ---- M4 wire shapes ----

type financeExpenseItemWire struct {
	ID             string  `json:"id"`
	ExpenseID      string  `json:"expenseId"`
	CategoryID     string  `json:"categoryId"`
	Name           string  `json:"name"`
	Barcode        *string `json:"barcode"`
	Quantity       float64 `json:"quantity"`
	UnitPriceMinor int64   `json:"unitPriceMinor"`
	AmountMinor    int64   `json:"amountMinor"`
	SortOrder      int     `json:"sortOrder"`
	CategoryName   string  `json:"categoryName"`
	SubItemID      *string `json:"subItemId"`
	SubItemName    *string `json:"subItemName"`
}

type financeExpenseWire struct {
	ID                string                   `json:"id"`
	WorkspaceID       string                   `json:"workspaceId"`
	PlanID            string                   `json:"planId"`
	PeriodID          string                   `json:"periodId"`
	AccountID         string                   `json:"accountId"`
	PrimaryCategoryID string                   `json:"primaryCategoryId"`
	Description       string                   `json:"description"`
	TotalMinor        int64                    `json:"totalMinor"`
	ItemCount         int                      `json:"itemCount"`
	Currency          string                   `json:"currency"`
	OccurredOn        string                   `json:"occurredOn"`
	ClientID          *string                  `json:"clientId"`
	CreatedBy         *string                  `json:"createdBy"`
	Version           int                      `json:"version"`
	CreatedAt         time.Time                `json:"createdAt"`
	UpdatedAt         time.Time                `json:"updatedAt"`
	PlanName          string                   `json:"planName"`
	PrimaryCategory   string                   `json:"primaryCategory"`
	AccountName       string                   `json:"accountName"`
	Items             []financeExpenseItemWire `json:"items"`
}

func financeExpenseOut(e finance.Expense) financeExpenseWire {
	items := make([]financeExpenseItemWire, len(e.Items))
	for i, item := range e.Items {
		items[i] = financeExpenseItemWire{
			ID: item.ID, ExpenseID: item.ExpenseID, CategoryID: item.CategoryID,
			Name: item.Name, Barcode: item.Barcode, Quantity: item.Quantity,
			UnitPriceMinor: item.UnitPriceMinor, AmountMinor: item.AmountMinor,
			SortOrder: item.SortOrder, CategoryName: item.CategoryName,
			SubItemID: item.SubItemID, SubItemName: item.SubItemName,
		}
	}
	return financeExpenseWire{
		ID: e.ID, WorkspaceID: e.WorkspaceID, PlanID: e.PlanID, PeriodID: e.PeriodID,
		AccountID: e.AccountID, PrimaryCategoryID: e.PrimaryCategoryID,
		Description: e.Description, TotalMinor: e.TotalMinor, ItemCount: e.ItemCount, Currency: e.Currency,
		OccurredOn: planDate(e.OccurredOn), ClientID: e.ClientID, CreatedBy: e.CreatedBy,
		Version: e.Version, CreatedAt: e.CreatedAt, UpdatedAt: e.UpdatedAt,
		PlanName: e.PlanName, PrimaryCategory: e.PrimaryCategory, AccountName: e.AccountName,
		Items: items,
	}
}

func financeExpenseItemsIn(items []financeExpenseItemInput) []finance.ExpenseItemInput {
	out := make([]finance.ExpenseItemInput, len(items))
	for i, item := range items {
		out[i] = finance.ExpenseItemInput{CategoryID: item.CategoryID,
			SubItemID: item.SubItemID, Name: item.Name, Barcode: item.Barcode,
			Quantity: item.Quantity, UnitPriceMinor: item.UnitPriceMinor}
	}
	return out
}

type financeExpenseItemInput struct {
	CategoryID     string  `json:"categoryId"`
	SubItemID      string  `json:"subItemId"`
	Name           string  `json:"name"`
	Barcode        string  `json:"barcode"`
	Quantity       float64 `json:"quantity"`
	UnitPriceMinor int64   `json:"unitPriceMinor"`
}

func (h *Handler) financeListExpenses(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	expenses, next, err := h.finance.ListExpenses(r.Context(), principal, chi.URLParam(r, "id"),
		r.URL.Query().Get("plan"), r.URL.Query().Get("period"),
		r.URL.Query().Get("category"), r.URL.Query().Get("account"),
		r.URL.Query().Get("q"), r.URL.Query().Get("from"), r.URL.Query().Get("to"),
		r.URL.Query().Get("cursor"), limit)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	out := make([]financeExpenseWire, len(expenses))
	for i, expense := range expenses {
		out[i] = financeExpenseOut(expense)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"expenses": out, "nextCursor": next})
}

func (h *Handler) financeListPeriodExpenses(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	expenses, next, err := h.finance.ListPeriodExpenses(r.Context(), principal, chi.URLParam(r, "id"),
		r.URL.Query().Get("q"), r.URL.Query().Get("cursor"), limit)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	out := make([]financeExpenseWire, len(expenses))
	for i, expense := range expenses {
		out[i] = financeExpenseOut(expense)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"expenses": out, "nextCursor": next})
}

func (h *Handler) financeCreateExpense(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		PlanID      string                    `json:"planId"`
		AccountID   string                    `json:"accountId"`
		Description string                    `json:"description"`
		OccurredOn  string                    `json:"occurredOn"`
		ClientID    string                    `json:"clientId"`
		Items       []financeExpenseItemInput `json:"items"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	expense, replayed, err := h.finance.CreateExpense(r.Context(), principal,
		finance.ExpenseInput{PlanID: body.PlanID, AccountID: body.AccountID,
			Description: body.Description, OccurredOn: body.OccurredOn, ClientID: body.ClientID,
			Items: financeExpenseItemsIn(body.Items)})
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, map[string]any{"expense": financeExpenseOut(expense), "replayed": replayed})
}

func (h *Handler) financeGetExpense(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	expense, err := h.finance.GetExpense(r.Context(), principal, chi.URLParam(r, "id"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"expense": financeExpenseOut(expense)})
}

func (h *Handler) financeUpdateExpense(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		Description     *string                    `json:"description"`
		AccountID       *string                    `json:"accountId"`
		OccurredOn      *string                    `json:"occurredOn"`
		Items           *[]financeExpenseItemInput `json:"items"`
		ExpectedVersion int                        `json:"expectedVersion"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	expected, ok := financeExpectedVersion(w, r, body.ExpectedVersion)
	if !ok {
		return
	}
	var items *[]finance.ExpenseItemInput
	if body.Items != nil {
		converted := financeExpenseItemsIn(*body.Items)
		items = &converted
	}
	expense, err := h.finance.UpdateExpense(r.Context(), principal, chi.URLParam(r, "id"),
		finance.ExpensePatch{Description: body.Description,
			AccountID: body.AccountID, OccurredOn: body.OccurredOn, Items: items}, expected)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"expense": financeExpenseOut(expense)})
}

func (h *Handler) financeDeleteExpense(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	expected, ok := financeExpectedVersion(w, r, 0)
	if !ok {
		return
	}
	if err := h.finance.DeleteExpense(r.Context(), principal, chi.URLParam(r, "id"), expected); err != nil {
		h.financeFail(w, r, err)
		return
	}
	financeNoContent(w)
}

// ---- M5 wire shapes ----

type financeLinkWire struct {
	ID                  string    `json:"id"`
	Purpose             string    `json:"purpose"`
	SourcePlanID        string    `json:"sourcePlanId"`
	SourcePlanName      string    `json:"sourcePlanName"`
	SourceWorkspaceID   string    `json:"sourceWorkspaceId"`
	SourceWorkspaceName string    `json:"sourceWorkspaceName"`
	TargetPlanID        *string   `json:"targetPlanId"`
	TargetPlanName      *string   `json:"targetPlanName"`
	TargetWorkspaceID   string    `json:"targetWorkspaceId"`
	TargetWorkspaceName string    `json:"targetWorkspaceName"`
	SourceAccountID     *string   `json:"sourceAccountId"`
	SourceAccountName   *string   `json:"sourceAccountName"`
	TargetAccountID     *string   `json:"targetAccountId"`
	TargetAccountName   *string   `json:"targetAccountName"`
	AmountMinor         int64     `json:"amountMinor"`
	Currency            string    `json:"currency"`
	Cadence             string    `json:"cadence"`
	Mode                string    `json:"mode"`
	Anonymous           bool      `json:"anonymous"`
	AutoConfirm         bool      `json:"autoConfirm"`
	StartsOn            string    `json:"startsOn"`
	EndsOn              *string   `json:"endsOn"`
	Status              string    `json:"status"`
	Version             int       `json:"version"`
	CreatedAt           time.Time `json:"createdAt"`
	UpdatedAt           time.Time `json:"updatedAt"`
}

type financeContributionWire struct {
	ID                string     `json:"id"`
	LinkID            string     `json:"linkId"`
	Purpose           string     `json:"purpose"`
	SourcePlanID      string     `json:"sourcePlanId"`
	SourcePlanName    string     `json:"sourcePlanName"`
	SourceWorkspaceID string     `json:"sourceWorkspaceId"`
	SourceWorkspace   string     `json:"sourceWorkspaceName"`
	TargetPlanID      *string    `json:"targetPlanId"`
	TargetPlanName    *string    `json:"targetPlanName"`
	TargetWorkspaceID string     `json:"targetWorkspaceId"`
	TargetWorkspace   string     `json:"targetWorkspaceName"`
	SourcePeriodID    string     `json:"sourcePeriodId"`
	TargetPeriodID    *string    `json:"targetPeriodId"`
	DueOn             string     `json:"dueOn"`
	AmountMinor       int64      `json:"amountMinor"`
	Currency          string     `json:"currency"`
	Status            string     `json:"status"`
	ConfirmedAt       *time.Time `json:"confirmedAt"`
	CreatedBy         *string    `json:"createdBy"`
	Anonymous         bool       `json:"anonymous"`
	LinkMode          string     `json:"mode"`
	LinkCadence       string     `json:"cadence"`
	LinkStatus        string     `json:"linkStatus"`
}

type financePlanProgressWire struct {
	PlanID        string `json:"planId"`
	Name          string `json:"name"`
	Currency      string `json:"currency"`
	FundedMinor   int64  `json:"fundedMinor"`
	ExpectedMinor int64  `json:"expectedMinor"`
}

type financeOverviewWire struct {
	WorkspaceID   string                    `json:"workspaceId"`
	WorkspaceName string                    `json:"workspaceName"`
	Currency      string                    `json:"currency"`
	Timezone      string                    `json:"timezone"`
	Month         string                    `json:"month"`
	ExpectedMinor int64                     `json:"expectedMinor"`
	ActualMinor   int64                     `json:"actualMinor"`
	ActiveLinks   int                       `json:"activeLinks"`
	Plans         []financePlanProgressWire `json:"plans"`
}

func financeLinkOut(l finance.PlanLink) financeLinkWire {
	var ends *string
	if l.EndsOn != nil {
		value := planDate(*l.EndsOn)
		ends = &value
	}
	return financeLinkWire{
		ID: l.ID, Purpose: l.Purpose, SourcePlanID: l.SourcePlanID,
		SourcePlanName: l.SourcePlanName, SourceWorkspaceID: l.SourceWorkspaceID,
		SourceWorkspaceName: l.SourceWorkspaceName, TargetPlanID: l.TargetPlanID,
		TargetPlanName: l.TargetPlanName, TargetWorkspaceID: l.TargetWorkspaceID,
		TargetWorkspaceName: l.TargetWorkspaceName, SourceAccountID: l.SourceAccountID,
		SourceAccountName: l.SourceAccountName, TargetAccountID: l.TargetAccountID,
		TargetAccountName: l.TargetAccountName, AmountMinor: l.AmountMinor,
		Currency: l.Currency, Cadence: l.Cadence, Mode: l.Mode, Anonymous: l.Anonymous,
		AutoConfirm: l.AutoConfirm, StartsOn: planDate(l.StartsOn), EndsOn: ends,
		Status: l.Status, Version: l.Version, CreatedAt: l.CreatedAt, UpdatedAt: l.UpdatedAt,
	}
}

func financeContributionOut(c finance.Contribution) financeContributionWire {
	createdBy := c.CreatedBy
	if c.Anonymous && !c.SourceAccess {
		createdBy = nil
	}
	return financeContributionWire{
		ID: c.ID, LinkID: c.LinkID, Purpose: c.Purpose, SourcePlanID: c.SourcePlanID,
		SourcePlanName: c.SourcePlanName, SourceWorkspaceID: c.SourceWorkspaceID,
		SourceWorkspace: c.SourceWorkspace, TargetPlanID: c.TargetPlanID,
		TargetPlanName: c.TargetPlanName, TargetWorkspaceID: c.TargetWorkspaceID,
		TargetWorkspace: c.TargetWorkspace, SourcePeriodID: c.SourcePeriodID,
		TargetPeriodID: c.TargetPeriodID, DueOn: planDate(c.DueOn),
		AmountMinor: c.AmountMinor, Currency: c.Currency, Status: c.Status,
		ConfirmedAt: c.ConfirmedAt, CreatedBy: createdBy, Anonymous: c.Anonymous,
		LinkMode: c.LinkMode, LinkCadence: c.LinkCadence, LinkStatus: c.LinkStatus,
	}
}

// ---- M5 handlers ----

func (h *Handler) financeListLinks(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	links, err := h.finance.ListLinks(r.Context(), principal, chi.URLParam(r, "id"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	out := make([]financeLinkWire, len(links))
	for i, link := range links {
		out[i] = financeLinkOut(link)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"links": out})
}

func (h *Handler) financeCreateLink(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		Purpose         string `json:"purpose"`
		TargetPlanID    string `json:"targetPlanId"`
		TargetWorkspace string `json:"targetWorkspaceId"`
		SourceAccountID string `json:"sourceAccountId"`
		TargetAccountID string `json:"targetAccountId"`
		AmountMinor     int64  `json:"amountMinor"`
		Cadence         string `json:"cadence"`
		Mode            string `json:"mode"`
		Anonymous       bool   `json:"anonymous"`
		AutoConfirm     bool   `json:"autoConfirm"`
		StartsOn        string `json:"startsOn"`
		EndsOn          string `json:"endsOn"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	link, err := h.finance.CreateLink(r.Context(), principal, chi.URLParam(r, "id"),
		finance.LinkInput{Purpose: body.Purpose, TargetPlanID: body.TargetPlanID,
			TargetWorkspace: body.TargetWorkspace, SourceAccountID: body.SourceAccountID,
			TargetAccountID: body.TargetAccountID, AmountMinor: body.AmountMinor,
			Cadence: body.Cadence, Mode: body.Mode, Anonymous: body.Anonymous,
			AutoConfirm: body.AutoConfirm, StartsOn: body.StartsOn, EndsOn: body.EndsOn})
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"link": financeLinkOut(link)})
}

func (h *Handler) financeUpdateLink(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	var body struct {
		AmountMinor     *int64  `json:"amountMinor"`
		Anonymous       *bool   `json:"anonymous"`
		AutoConfirm     *bool   `json:"autoConfirm"`
		Status          *string `json:"status"`
		ExpectedVersion int     `json:"expectedVersion"`
	}
	if !decodeFinanceBody(w, r, &body) {
		return
	}
	expected, ok := financeExpectedVersion(w, r, body.ExpectedVersion)
	if !ok {
		return
	}
	link, err := h.finance.UpdateLink(r.Context(), principal, chi.URLParam(r, "id"),
		finance.LinkPatch{AmountMinor: body.AmountMinor, Anonymous: body.Anonymous,
			AutoConfirm: body.AutoConfirm, Status: body.Status}, expected)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"link": financeLinkOut(link)})
}

func (h *Handler) financeUnlink(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	link, err := h.finance.Unlink(r.Context(), principal, chi.URLParam(r, "id"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"link": financeLinkOut(link)})
}

func (h *Handler) financeListContributions(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	page, err := h.finance.ListContributions(r.Context(), principal, chi.URLParam(r, "id"),
		r.URL.Query().Get("plan"), r.URL.Query().Get("link"),
		r.URL.Query().Get("status"), r.URL.Query().Get("period"),
		r.URL.Query().Get("from"), r.URL.Query().Get("to"),
		r.URL.Query().Get("role"), r.URL.Query().Get("cursor"), limit)
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	out := make([]financeContributionWire, len(page.Contributions))
	for i, contribution := range page.Contributions {
		out[i] = financeContributionOut(contribution)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"contributions": out, "nextCursor": page.NextCursor,
	})
}

func (h *Handler) financeConfirmContribution(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	contribution, err := h.finance.ConfirmContribution(r.Context(), principal, chi.URLParam(r, "id"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"contribution": financeContributionOut(contribution),
	})
}

func (h *Handler) financeSkipContribution(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	contribution, err := h.finance.SkipContribution(r.Context(), principal, chi.URLParam(r, "id"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"contribution": financeContributionOut(contribution),
	})
}

func (h *Handler) financeWorkspaceOverview(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	overview, err := h.finance.WorkspaceOverview(r.Context(), principal, chi.URLParam(r, "id"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	plans := make([]financePlanProgressWire, len(overview.Plans))
	for i, plan := range overview.Plans {
		plans[i] = financePlanProgressWire{
			PlanID: plan.PlanID, Name: plan.Name, Currency: plan.Currency,
			FundedMinor: plan.FundedMinor, ExpectedMinor: plan.ExpectedMinor,
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"overview": financeOverviewWire{
		WorkspaceID: overview.WorkspaceID, WorkspaceName: overview.WorkspaceName,
		Currency: overview.Currency, Timezone: overview.Timezone, Month: overview.Month,
		ExpectedMinor: overview.ExpectedMinor, ActualMinor: overview.ActualMinor,
		ActiveLinks: overview.ActiveLinks, Plans: plans,
	}})
}

// ---- M6 analysis wire shapes ----

type financeAccrualWire struct {
	PlannedIncome   int64 `json:"plannedIncomeMinor"`
	ExpenseBudget   int64 `json:"expenseBudgetMinor"`
	Spent           int64 `json:"spentMinor"`
	BudgetRemaining int64 `json:"budgetRemainingMinor"`
	Allocated       int64 `json:"allocatedMinor"`
	Unallocated     int64 `json:"unallocatedMinor"`
	PlannedSavings  int64 `json:"plannedSavingsMinor"`
	Funded          int64 `json:"fundedMinor"`
	SavingsExpected int64 `json:"savingsExpectedMinor"`
	DebtCommitments int64 `json:"debtCommitmentsMinor"`
}

type financeCashWire struct {
	CashAvailable int64 `json:"cashAvailableMinor"`
	CardDue       int64 `json:"cardDueMinor"`
	LoanDue       int64 `json:"loanDueMinor"`
	DebtDue       int64 `json:"debtDueMinor"`
	CashAfterDebt int64 `json:"cashAfterDebtMinor"`
}

type financeIncomeWire struct {
	Earned              int64 `json:"earnedMinor"`
	MemberContributions int64 `json:"memberContributionsMinor"`
}

type financeSavingsWire struct {
	Funded          int64 `json:"fundedMinor"`
	Expected        int64 `json:"expectedMinor"`
	ProgressPercent int   `json:"progressPercent"`
}

type financeCategoryAnalysisWire struct {
	CategoryID  string `json:"categoryId"`
	Name        string `json:"name"`
	BudgetMinor int64  `json:"budgetMinor"`
	SpentMinor  int64  `json:"spentMinor"`
	Remaining   int64  `json:"remainingMinor"`
	Unbudgeted  bool   `json:"unbudgeted"`
}

type financePaceWire struct {
	DayOfPeriod   int   `json:"dayOfPeriod"`
	DaysInPeriod  int   `json:"daysInPeriod"`
	ExpectedSpent int64 `json:"expectedSpentMinor"`
	Variance      int64 `json:"varianceMinor"`
}

type financePeriodComparisonWire struct {
	PeriodID        string `json:"periodId"`
	StartsOn        string `json:"startsOn"`
	EndsOn          string `json:"endsOn"`
	ExpenseBudget   int64  `json:"expenseBudgetMinor"`
	Spent           int64  `json:"spentMinor"`
	BudgetRemaining int64  `json:"budgetRemainingMinor"`
}

type financeLoanInstallmentWire struct {
	Number    int   `json:"number"`
	Opening   int64 `json:"openingMinor"`
	Payment   int64 `json:"paymentMinor"`
	Principal int64 `json:"principalMinor"`
	Interest  int64 `json:"interestMinor"`
	Closing   int64 `json:"closingMinor"`
}

type financeLoanAnalysisWire struct {
	AccountID       string                       `json:"accountId"`
	Name            string                       `json:"name"`
	Outstanding     int64                        `json:"outstandingMinor"`
	RateBPS         int                          `json:"rateBps"`
	Payment         int64                        `json:"paymentMinor"`
	MonthsRemaining *int                         `json:"monthsRemaining"`
	Truncated       bool                         `json:"truncated"`
	Schedule        []financeLoanInstallmentWire `json:"schedule"`
}

type financePlanAnalysisWire struct {
	PlanID      string                        `json:"planId"`
	PlanName    string                        `json:"planName"`
	WorkspaceID string                        `json:"workspaceId"`
	Currency    string                        `json:"currency"`
	Period      financePeriodWire             `json:"period"`
	Accrual     financeAccrualWire            `json:"accrual"`
	Cash        financeCashWire               `json:"cash"`
	Income      financeIncomeWire             `json:"income"`
	Savings     financeSavingsWire            `json:"savings"`
	Categories  []financeCategoryAnalysisWire `json:"categories"`
	Pace        financePaceWire               `json:"pace"`
	// No omitempty: the TS contract is `previous: X | null`, and a missing
	// key is not that shape. Always emit the key (null when there is no
	// preceding period).
	Previous *financePeriodComparisonWire `json:"previous"`
	Loans    []financeLoanAnalysisWire    `json:"loans"`
}

type financeWorkspacePlanWire struct {
	PlanID          string `json:"planId"`
	Name            string `json:"name"`
	PeriodID        string `json:"periodId"`
	PeriodStartsOn  string `json:"periodStartsOn"`
	PeriodEndsOn    string `json:"periodEndsOn"`
	PlannedIncome   int64  `json:"plannedIncomeMinor"`
	ExpenseBudget   int64  `json:"expenseBudgetMinor"`
	DebtCommitments int64  `json:"debtCommitmentsMinor"`
	Spent           int64  `json:"spentMinor"`
	BudgetRemaining int64  `json:"budgetRemainingMinor"`
	Allocated       int64  `json:"allocatedMinor"`
	Unallocated     int64  `json:"unallocatedMinor"`
	PlannedSavings  int64  `json:"plannedSavingsMinor"`
	Funded          int64  `json:"fundedMinor"`
	SavingsExpected int64  `json:"savingsExpectedMinor"`
}

type financeWorkspaceAnalysisWire struct {
	WorkspaceID       string                     `json:"workspaceId"`
	WorkspaceName     string                     `json:"workspaceName"`
	Currency          string                     `json:"currency"`
	Month             string                     `json:"month"`
	Cash              financeCashWire            `json:"cash"`
	Income            financeIncomeWire          `json:"income"`
	Savings           financeSavingsWire         `json:"savings"`
	WorkspaceExpected int64                      `json:"workspaceExpectedMinor"`
	WorkspaceActual   int64                      `json:"workspaceActualMinor"`
	Plans             []financeWorkspacePlanWire `json:"plans"`
}

func financePlanAnalysisOut(a finance.PlanAnalysis) financePlanAnalysisWire {
	categories := make([]financeCategoryAnalysisWire, len(a.Categories))
	for i, row := range a.Categories {
		categories[i] = financeCategoryAnalysisWire{
			CategoryID: row.CategoryID, Name: row.Name, BudgetMinor: row.BudgetMinor,
			SpentMinor: row.SpentMinor, Remaining: row.Remaining, Unbudgeted: row.Unbudgeted,
		}
	}
	loans := make([]financeLoanAnalysisWire, len(a.Loans))
	for i, loan := range a.Loans {
		schedule := make([]financeLoanInstallmentWire, len(loan.Schedule))
		for j, row := range loan.Schedule {
			schedule[j] = financeLoanInstallmentWire{
				Number: row.Number, Opening: row.Opening, Payment: row.Payment,
				Principal: row.Principal, Interest: row.Interest, Closing: row.Closing,
			}
		}
		loans[i] = financeLoanAnalysisWire{
			AccountID: loan.AccountID, Name: loan.Name, Outstanding: loan.Outstanding,
			RateBPS: loan.RateBPS, Payment: loan.Payment,
			MonthsRemaining: loan.MonthsRemaining, Truncated: loan.Truncated, Schedule: schedule,
		}
	}
	var previous *financePeriodComparisonWire
	if a.Previous != nil {
		previous = &financePeriodComparisonWire{
			PeriodID: a.Previous.PeriodID, StartsOn: planDate(a.Previous.StartsOn),
			EndsOn: planDate(a.Previous.EndsOn), ExpenseBudget: a.Previous.ExpenseBudget,
			Spent: a.Previous.Spent, BudgetRemaining: a.Previous.BudgetRemaining,
		}
	}
	return financePlanAnalysisWire{
		PlanID: a.PlanID, PlanName: a.PlanName, WorkspaceID: a.WorkspaceID,
		Currency: a.Currency, Period: financePeriodOut(a.Period),
		Accrual: financeAccrualWire{
			PlannedIncome: a.Accrual.PlannedIncome, ExpenseBudget: a.Accrual.ExpenseBudget,
			Spent: a.Accrual.Spent, BudgetRemaining: a.Accrual.BudgetRemaining,
			Allocated: a.Accrual.Allocated, Unallocated: a.Accrual.Unallocated,
			PlannedSavings: a.Accrual.PlannedSavings, Funded: a.Accrual.Funded,
			SavingsExpected: a.Accrual.SavingsExpected, DebtCommitments: a.Accrual.DebtCommitments,
		},
		Cash: financeCashWire{
			CashAvailable: a.Cash.CashAvailable, CardDue: a.Cash.CardDue,
			LoanDue: a.Cash.LoanDue, DebtDue: a.Cash.DebtDue, CashAfterDebt: a.Cash.CashAfterDebt,
		},
		Income: financeIncomeWire{Earned: a.Income.Earned, MemberContributions: a.Income.MemberContributions},
		Savings: financeSavingsWire{Funded: a.Savings.Funded, Expected: a.Savings.Expected,
			ProgressPercent: a.Savings.ProgressPercent},
		Categories: categories, Pace: financePaceWire{
			DayOfPeriod: a.Pace.DayOfPeriod, DaysInPeriod: a.Pace.DaysInPeriod,
			ExpectedSpent: a.Pace.ExpectedSpent, Variance: a.Pace.Variance,
		},
		Previous: previous, Loans: loans,
	}
}

func (h *Handler) financePlanAnalysis(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	analysis, err := h.finance.PlanAnalysis(r.Context(), principal, chi.URLParam(r, "id"),
		r.URL.Query().Get("period"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"analysis": financePlanAnalysisOut(analysis)})
}

func (h *Handler) financeWorkspaceAnalysis(w http.ResponseWriter, r *http.Request) {
	principal, ok := financePrincipal(w, r)
	if !ok {
		return
	}
	analysis, err := h.finance.WorkspaceAnalysis(r.Context(), principal, chi.URLParam(r, "id"))
	if err != nil {
		h.financeFail(w, r, err)
		return
	}
	plans := make([]financeWorkspacePlanWire, len(analysis.Plans))
	for i, row := range analysis.Plans {
		plans[i] = financeWorkspacePlanWire{
			PlanID: row.PlanID, Name: row.Name, PeriodID: row.PeriodID,
			PeriodStartsOn: planDate(row.PeriodStartsOn), PeriodEndsOn: planDate(row.PeriodEndsOn),
			PlannedIncome: row.PlannedIncome, ExpenseBudget: row.ExpenseBudget,
			DebtCommitments: row.DebtCommitments,
			Spent:           row.Spent, BudgetRemaining: row.BudgetRemaining,
			Allocated: row.Allocated, Unallocated: row.Unallocated,
			PlannedSavings: row.PlannedSavings, Funded: row.Funded,
			SavingsExpected: row.SavingsExpected,
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"analysis": financeWorkspaceAnalysisWire{
		WorkspaceID: analysis.WorkspaceID, WorkspaceName: analysis.WorkspaceName,
		Currency: analysis.Currency, Month: analysis.Month,
		Cash: financeCashWire{CashAvailable: analysis.Cash.CashAvailable,
			CardDue: analysis.Cash.CardDue, LoanDue: analysis.Cash.LoanDue,
			DebtDue: analysis.Cash.DebtDue, CashAfterDebt: analysis.Cash.CashAfterDebt},
		Income: financeIncomeWire{Earned: analysis.Income.Earned,
			MemberContributions: analysis.Income.MemberContributions},
		Savings: financeSavingsWire{Funded: analysis.Savings.Funded,
			Expected: analysis.Savings.Expected, ProgressPercent: analysis.Savings.ProgressPercent},
		WorkspaceExpected: analysis.WorkspaceExpected, WorkspaceActual: analysis.WorkspaceActual,
		Plans: plans,
	}})
}
