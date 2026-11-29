package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kanatabi/lumen/internal/adminsvc"
	"github.com/kanatabi/lumen/internal/finance"
	"github.com/kanatabi/lumen/internal/identity"
	"github.com/kanatabi/lumen/internal/role"
	"github.com/kanatabi/lumen/internal/throttle"
)

type fakeFinance struct {
	workspace  finance.Workspace
	workspaces []finance.Workspace
	members    []finance.Member
	invites    []finance.Invite
	invite     finance.Invite
	periods    []finance.Period
	created    bool
	replayed   bool
	err        error
}

func (f *fakeFinance) Meta() finance.Meta {
	return finance.Meta{App: "finance", APIVersion: finance.APIVersion, DefaultCurrency: finance.DefaultCurrency}
}

func (f *fakeFinance) ws() finance.Workspace {
	if f.workspace.ID != "" {
		return f.workspace
	}
	return finance.Workspace{ID: "ws-1", Name: "Home", DefaultCurrency: "IDR",
		Timezone: "Asia/Jakarta", Role: "admin", Version: 1}
}

func (f *fakeFinance) ListWorkspaces(context.Context, finance.Principal) ([]finance.Workspace, error) {
	if f.err != nil {
		return nil, f.err
	}
	return append(f.workspaces, f.ws()), nil
}

func (f *fakeFinance) GetWorkspace(context.Context, finance.Principal, string) (finance.Workspace, error) {
	return f.ws(), f.err
}

func (f *fakeFinance) CreateWorkspace(_ context.Context, _ finance.Principal, name, _, _ string) (finance.Workspace, error) {
	if f.err != nil {
		return finance.Workspace{}, f.err
	}
	w := f.ws()
	w.Name = name
	return w, nil
}

func (f *fakeFinance) UpdateWorkspace(_ context.Context, _ finance.Principal, _ string, patch finance.WorkspacePatch, _ int) (finance.Workspace, error) {
	if f.err != nil {
		return finance.Workspace{}, f.err
	}
	w := f.ws()
	if patch.Name != nil {
		w.Name = *patch.Name
	}
	w.Version++
	return w, nil
}

func (f *fakeFinance) ArchiveWorkspace(context.Context, finance.Principal, string) error {
	return f.err
}

func (f *fakeFinance) ListMembers(context.Context, finance.Principal, string) ([]finance.Member, error) {
	if f.err != nil {
		return nil, f.err
	}
	if len(f.members) > 0 {
		return f.members, nil
	}
	return []finance.Member{{UserID: "u-1", Username: "alice", Name: "Alice", Role: "admin"}}, nil
}

func (f *fakeFinance) SearchInvitees(context.Context, finance.Principal, string, string, int) ([]identity.Person, error) {
	if f.err != nil {
		return nil, f.err
	}
	return []identity.Person{{ID: "u-2", Username: "bob", Name: "Bob"}}, nil
}

func (f *fakeFinance) CreateInvite(_ context.Context, _ finance.Principal, workspaceID, username, role string) (finance.Invite, bool, error) {
	if f.err != nil {
		return finance.Invite{}, false, f.err
	}
	inv := f.invite
	if inv.ID == "" {
		inv = finance.Invite{ID: "i-1", WorkspaceID: workspaceID, WorkspaceName: "Home",
			InviterID: "u-1", InviterName: "Alice", InviteeID: "u-2", Role: role}
	}
	if username != "" {
		inv.InviteeID = "u-" + username
	}
	return inv, f.created, nil
}

func (f *fakeFinance) ListInvites(context.Context, finance.Principal) ([]finance.Invite, error) {
	return f.invites, f.err
}

func (f *fakeFinance) AcceptInvite(context.Context, finance.Principal, string) (finance.Invite, error) {
	return f.invite, f.err
}

func (f *fakeFinance) DeclineInvite(context.Context, finance.Principal, string) error {
	return f.err
}

func (f *fakeFinance) RevokeInvite(context.Context, finance.Principal, string, string) error {
	return f.err
}

func (f *fakeFinance) SetMemberRole(_ context.Context, _ finance.Principal, _, targetID, role string) (finance.Member, error) {
	if f.err != nil {
		return finance.Member{}, f.err
	}
	return finance.Member{UserID: targetID, Username: "bob", Name: "Bob", Role: role}, nil
}

func (f *fakeFinance) RemoveMember(context.Context, finance.Principal, string, string) error {
	return f.err
}

func (f *fakeFinance) ListPlans(context.Context, finance.Principal, string) ([]finance.Plan, error) {
	if f.err != nil {
		return nil, f.err
	}
	return []finance.Plan{{ID: "p-1", WorkspaceID: "ws-1", Name: "Family", ScheduleType: "recurring",
		Recurrence: "monthly", Currency: "IDR", BudgetCopyMode: "none", Status: "active", Version: 1}}, nil
}

func (f *fakeFinance) CreatePlan(_ context.Context, _ finance.Principal, _ string, input finance.PlanInput) (finance.Plan, error) {
	if f.err != nil {
		return finance.Plan{}, f.err
	}
	return finance.Plan{ID: "p-1", WorkspaceID: "ws-1", Name: input.Name, ScheduleType: input.ScheduleType,
		Recurrence: input.Recurrence, Currency: "IDR", BudgetCopyMode: input.BudgetCopyMode,
		Status: "active", Version: 1}, nil
}

func (f *fakeFinance) GetPlan(context.Context, finance.Principal, string) (finance.Plan, error) {
	if f.err != nil {
		return finance.Plan{}, f.err
	}
	return finance.Plan{ID: "p-1", WorkspaceID: "ws-1", Name: "Family", ScheduleType: "recurring",
		Recurrence: "monthly", Currency: "IDR", BudgetCopyMode: "none", Status: "active", Version: 1}, nil
}

func (f *fakeFinance) UpdatePlan(_ context.Context, _ finance.Principal, _ string, patch finance.PlanPatch, _ int) (finance.Plan, error) {
	if f.err != nil {
		return finance.Plan{}, f.err
	}
	plan := finance.Plan{ID: "p-1", WorkspaceID: "ws-1", Name: "Family", ScheduleType: "recurring",
		Recurrence: "monthly", Currency: "IDR", BudgetCopyMode: "none", Status: "active", Version: 2}
	if patch.Name != nil {
		plan.Name = *patch.Name
	}
	return plan, nil
}

func (f *fakeFinance) ArchivePlan(context.Context, finance.Principal, string) error {
	return f.err
}

func (f *fakeFinance) ListPeriods(context.Context, finance.Principal, string) ([]finance.Period, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.periods != nil {
		return f.periods, nil
	}
	return []finance.Period{{ID: "per-1", PlanID: "p-1", PlannedIncomeMinor: 100, Version: 1, Status: "current"}}, nil
}

func (f *fakeFinance) EnsurePeriods(context.Context, finance.Principal, string, string) (int, error) {
	return 1, f.err
}

func (f *fakeFinance) GetBudget(context.Context, finance.Principal, string) (finance.Budget, error) {
	if f.err != nil {
		return finance.Budget{}, f.err
	}
	return finance.Budget{Period: finance.Period{ID: "per-1", PlanID: "p-1", Version: 1, Status: "current"},
		PlannedIncome: 100, Allocated: 40, Unallocated: 60}, nil
}

func (f *fakeFinance) UpdatePlannedIncome(context.Context, finance.Principal, string, int64, int) (finance.Period, error) {
	if f.err != nil {
		return finance.Period{}, f.err
	}
	return finance.Period{ID: "per-1", PlanID: "p-1", PlannedIncomeMinor: 100, Version: 2, Status: "current"}, nil
}

func (f *fakeFinance) ListCategories(context.Context, finance.Principal, string) ([]finance.Category, error) {
	if f.err != nil {
		return nil, f.err
	}
	return []finance.Category{{ID: "c-1", PlanID: "p-1", Name: "Groceries", Recurring: true, Version: 1}}, nil
}

func (f *fakeFinance) CreateCategory(_ context.Context, _ finance.Principal, _ string, input finance.CategoryInput) (finance.Category, error) {
	if f.err != nil {
		return finance.Category{}, f.err
	}
	return finance.Category{ID: "c-1", PlanID: "p-1", Name: input.Name, Recurring: input.Recurring, Version: 1}, nil
}

func (f *fakeFinance) UpdateCategory(_ context.Context, _ finance.Principal, _ string, input finance.CategoryInput, _ int) (finance.Category, error) {
	if f.err != nil {
		return finance.Category{}, f.err
	}
	return finance.Category{ID: "c-1", PlanID: "p-1", Name: input.Name, Recurring: input.Recurring, Version: 2}, nil
}

func (f *fakeFinance) ArchiveCategory(context.Context, finance.Principal, string) error {
	return f.err
}

func (f *fakeFinance) CreateBudgetLine(_ context.Context, _ finance.Principal, _ string, input finance.BudgetLineInput) (finance.BudgetLine, error) {
	if f.err != nil {
		return finance.BudgetLine{}, f.err
	}
	return finance.BudgetLine{ID: "bl-1", PeriodID: "per-1", Kind: input.Kind,
		CategoryID: input.CategoryID, AccountID: input.AccountID, AmountMinor: input.AmountMinor, Version: 1}, nil
}

func (f *fakeFinance) UpdateBudgetLine(_ context.Context, _ finance.Principal, _ string, amount int64, _ *bool, _ int) (finance.BudgetLine, error) {
	if f.err != nil {
		return finance.BudgetLine{}, f.err
	}
	return finance.BudgetLine{ID: "bl-1", PeriodID: "per-1", Kind: "expense", AmountMinor: amount, Version: 2}, nil
}

func (f *fakeFinance) DeleteBudgetLine(context.Context, finance.Principal, string, int) error {
	return f.err
}

func (f *fakeFinance) CreateBudgetSubItem(context.Context, finance.Principal, string, string, finance.BudgetSubItemInput) (finance.BudgetSubItem, error) {
	return finance.BudgetSubItem{}, f.err
}

func (f *fakeFinance) UpdateBudgetSubItem(context.Context, finance.Principal, string, int64, int) (finance.BudgetSubItem, error) {
	return finance.BudgetSubItem{}, f.err
}

func (f *fakeFinance) DeleteBudgetSubItem(context.Context, finance.Principal, string, int) error {
	return f.err
}

func (f *fakeFinance) CopyLastPeriod(context.Context, finance.Principal, string) (int, int, error) {
	return 1, 1, f.err
}

func (f *fakeFinance) ListAccounts(context.Context, finance.Principal, string) ([]finance.Account, error) {
	if f.err != nil {
		return nil, f.err
	}
	return []finance.Account{{ID: "a-1", WorkspaceID: "ws-1", Name: "Bank", Type: "bank",
		Currency: "IDR", OpeningBalanceMinor: 1000, BalanceMinor: 1000, Version: 1}}, nil
}

func (f *fakeFinance) GetAccount(context.Context, finance.Principal, string) (finance.Account, error) {
	if f.err != nil {
		return finance.Account{}, f.err
	}
	return finance.Account{ID: "a-1", WorkspaceID: "ws-1", Name: "Bank", Type: "bank",
		Currency: "IDR", OpeningBalanceMinor: 1000, BalanceMinor: 1000, Version: 1}, nil
}

func (f *fakeFinance) CreateAccount(_ context.Context, _ finance.Principal, _ string, input finance.AccountInput) (finance.Account, error) {
	if f.err != nil {
		return finance.Account{}, f.err
	}
	return finance.Account{ID: "a-1", WorkspaceID: "ws-1", Name: input.Name, Type: input.Type,
		Currency: "IDR", OpeningBalanceMinor: input.OpeningBalanceMinor,
		BalanceMinor: input.OpeningBalanceMinor, Version: 1}, nil
}

func (f *fakeFinance) UpdateAccount(_ context.Context, _ finance.Principal, _ string, patch finance.AccountPatch, _ int) (finance.Account, error) {
	if f.err != nil {
		return finance.Account{}, f.err
	}
	name := "Bank"
	if patch.Name != nil {
		name = *patch.Name
	}
	return finance.Account{ID: "a-1", WorkspaceID: "ws-1", Name: name, Type: "bank",
		Currency: "IDR", OpeningBalanceMinor: 1000, BalanceMinor: 1000, Version: 2}, nil
}

func (f *fakeFinance) PostIncome(context.Context, finance.Principal, string, string, int64, string, string, string) (finance.LedgerEntry, bool, error) {
	if f.err != nil {
		return finance.LedgerEntry{}, false, f.err
	}
	return finance.LedgerEntry{ID: "l-1", WorkspaceID: "ws-1", AccountID: "a-1", Kind: "income",
		AmountMinor: 100, Currency: "IDR"}, f.replayed, nil
}

func (f *fakeFinance) PostTransfer(context.Context, finance.Principal, string, string, string, int64, string, string, string) (finance.TransferResult, bool, error) {
	if f.err != nil {
		return finance.TransferResult{}, false, f.err
	}
	return finance.TransferResult{Out: []finance.LedgerEntry{
		{ID: "l-1", WorkspaceID: "ws-1", AccountID: "a-1", Kind: "transfer", AmountMinor: -100, Currency: "IDR"},
		{ID: "l-2", WorkspaceID: "ws-1", AccountID: "a-2", Kind: "transfer", AmountMinor: 100, Currency: "IDR"},
	}}, f.replayed, nil
}

func (f *fakeFinance) PostDebtPayment(context.Context, finance.Principal, string, string, string, int64, int64, string, string, string) (finance.TransferResult, bool, error) {
	if f.err != nil {
		return finance.TransferResult{}, false, f.err
	}
	return finance.TransferResult{Out: []finance.LedgerEntry{
		{ID: "l-1", WorkspaceID: "ws-1", AccountID: "a-1", Kind: "transfer", AmountMinor: -100, Currency: "IDR"},
	}}, f.replayed, nil
}

func (f *fakeFinance) ListLedger(context.Context, finance.Principal, string, string, string, string, string, string, int) (finance.LedgerPage, error) {
	if f.err != nil {
		return finance.LedgerPage{}, f.err
	}
	return finance.LedgerPage{Entries: []finance.LedgerEntry{
		{ID: "l-1", WorkspaceID: "ws-1", AccountID: "a-1", Kind: "income", AmountMinor: 100, Currency: "IDR"},
	}}, nil
}

func (f *fakeFinance) ListExpenses(context.Context, finance.Principal, string, string, string, string, string, string, string, string, string, int) ([]finance.Expense, string, error) {
	if f.err != nil {
		return nil, "", f.err
	}
	return []finance.Expense{{ID: "e-1", WorkspaceID: "ws-1", PlanID: "p-1", PeriodID: "per-1",
		Description: "Basket", TotalMinor: 100, Currency: "IDR", Version: 1}}, "", nil
}

func (f *fakeFinance) ListPeriodExpenses(context.Context, finance.Principal, string, string, string, int) ([]finance.Expense, string, error) {
	if f.err != nil {
		return nil, "", f.err
	}
	return []finance.Expense{{ID: "e-1", WorkspaceID: "ws-1", PlanID: "p-1", PeriodID: "per-1",
		Description: "Basket", TotalMinor: 100, Currency: "IDR", Version: 1}}, "", nil
}

func (f *fakeFinance) GetExpense(context.Context, finance.Principal, string) (finance.Expense, error) {
	if f.err != nil {
		return finance.Expense{}, f.err
	}
	return finance.Expense{ID: "e-1", WorkspaceID: "ws-1", PlanID: "p-1", PeriodID: "per-1",
		Description: "Basket", TotalMinor: 100, Currency: "IDR", Version: 1}, nil
}

func (f *fakeFinance) CreateExpense(_ context.Context, _ finance.Principal, input finance.ExpenseInput) (finance.Expense, bool, error) {
	if f.err != nil {
		return finance.Expense{}, false, f.err
	}
	var total int64
	for _, item := range input.Items {
		total += int64(item.Quantity) * item.UnitPriceMinor
	}
	return finance.Expense{ID: "e-1", WorkspaceID: "ws-1", PlanID: input.PlanID,
		Description: input.Description, TotalMinor: total, Currency: "IDR", Version: 1}, f.replayed, nil
}

func (f *fakeFinance) UpdateExpense(_ context.Context, _ finance.Principal, _ string, patch finance.ExpensePatch, _ int) (finance.Expense, error) {
	if f.err != nil {
		return finance.Expense{}, f.err
	}
	description := "Basket"
	if patch.Description != nil {
		description = *patch.Description
	}
	return finance.Expense{ID: "e-1", WorkspaceID: "ws-1", PlanID: "p-1", PeriodID: "per-1",
		Description: description, TotalMinor: 100, Currency: "IDR", Version: 2}, nil
}

func (f *fakeFinance) DeleteExpense(context.Context, finance.Principal, string, int) error {
	return f.err
}

func (f *fakeFinance) ListLinks(context.Context, finance.Principal, string) ([]finance.PlanLink, error) {
	return nil, f.err
}

func (f *fakeFinance) CreateLink(context.Context, finance.Principal, string, finance.LinkInput) (finance.PlanLink, error) {
	return finance.PlanLink{}, f.err
}

func (f *fakeFinance) UpdateLink(context.Context, finance.Principal, string, finance.LinkPatch, int) (finance.PlanLink, error) {
	return finance.PlanLink{}, f.err
}

func (f *fakeFinance) Unlink(context.Context, finance.Principal, string) (finance.PlanLink, error) {
	return finance.PlanLink{}, f.err
}

func (f *fakeFinance) ListContributions(context.Context, finance.Principal, string, string, string, string, string, string, string, string, string, int) (finance.ContributionPage, error) {
	return finance.ContributionPage{}, f.err
}

func (f *fakeFinance) ConfirmContribution(context.Context, finance.Principal, string) (finance.Contribution, error) {
	return finance.Contribution{}, f.err
}

func (f *fakeFinance) SkipContribution(context.Context, finance.Principal, string) (finance.Contribution, error) {
	return finance.Contribution{}, f.err
}

func (f *fakeFinance) WorkspaceOverview(context.Context, finance.Principal, string) (finance.WorkspaceOverview, error) {
	return finance.WorkspaceOverview{}, f.err
}

func (f *fakeFinance) PlanAnalysis(context.Context, finance.Principal, string, string) (finance.PlanAnalysis, error) {
	return finance.PlanAnalysis{}, f.err
}

func (f *fakeFinance) WorkspaceAnalysis(context.Context, finance.Principal, string) (finance.WorkspaceAnalysis, error) {
	return finance.WorkspaceAnalysis{}, f.err
}

// financeScopeRouter mounts the REAL finance group behind a principal
// injector. The scope gate is applied by mountFinance itself, so these tests
// fail if the production door is removed or weakened.
func financeScopeRouter(handler *Handler, scopeList ...string) http.Handler {
	router := chi.NewRouter()
	router.Route("/admin", func(adminRouter chi.Router) {
		adminRouter.Group(func(financeRoutes chi.Router) {
			financeRoutes.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ctx := context.WithValue(r.Context(), principalKey, adminsvc.Principal{
						ID: "user-1", Username: "alice", Scopes: scopeList,
					})
					next.ServeHTTP(w, r.WithContext(ctx))
				})
			})
			handler.mountFinance(financeRoutes)
		})
	})
	return router
}

func TestFinanceMetaWireAndMount(t *testing.T) {
	handler := New(nil)
	handler.EnableFinance(&fakeFinance{})
	router := financeScopeRouter(handler, "finance:read")

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest("GET", "/admin/finance/v1", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	var body struct {
		App             string `json:"app"`
		APIVersion      string `json:"apiVersion"`
		DefaultCurrency string `json:"defaultCurrency"`
	}
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.App != "finance" || body.APIVersion != "v1" || body.DefaultCurrency != "IDR" {
		t.Fatalf("meta body = %+v", body)
	}

	var routes []string
	if err := chi.Walk(router.(*chi.Mux), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if strings.HasPrefix(route, "/admin/finance") {
			routes = append(routes, method+" "+route)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(routes) != FinanceRouteCount {
		t.Fatalf("mount registers %d finance routes (%v), constant says %d", len(routes), routes, FinanceRouteCount)
	}
}

func TestFinanceDoorAcceptsAnyFinanceScope(t *testing.T) {
	for _, scope := range finance.AllScopes() {
		handler := New(nil)
		handler.EnableFinance(&fakeFinance{})
		response := httptest.NewRecorder()
		financeScopeRouter(handler, scope).ServeHTTP(response,
			httptest.NewRequest("GET", "/admin/finance/v1", nil))
		if response.Code != http.StatusOK {
			t.Fatalf("scope %s: status = %d, body = %s", scope, response.Code, response.Body.String())
		}
	}
}

func TestFinanceDoorRefusesNonFinanceScopes(t *testing.T) {
	handler := New(nil)
	handler.EnableFinance(&fakeFinance{})
	for _, scopesHeld := range [][]string{nil, {"content:manage"}, {"tasks:create"}} {
		response := httptest.NewRecorder()
		financeScopeRouter(handler, scopesHeld...).ServeHTTP(response,
			httptest.NewRequest("GET", "/admin/finance/v1", nil))
		if response.Code != http.StatusForbidden {
			t.Fatalf("scopes %v: status = %d, want 403", scopesHeld, response.Code)
		}
		if !strings.Contains(response.Body.String(), "finance:read") {
			t.Fatalf("refusal does not name the finance scopes: %s", response.Body.String())
		}
	}
}

// TestFinanceRouteScopeMatrix pins the per-route gates on the REAL mount:
// reads ride the workspace/broad reads, mutations ride workspace.manage.
func TestFinanceRouteScopeMatrix(t *testing.T) {
	cases := []struct {
		name   string
		method string
		path   string
		scope  string
		body   string
		want   int
	}{
		{"list workspaces", "GET", "/admin/finance/v1/workspaces", "finance:plan.read", "", http.StatusOK},
		{"workspace detail needs a read", "GET", "/admin/finance/v1/workspaces/ws-1", "finance:expense.write", "", http.StatusForbidden},
		{"workspace detail with any read", "GET", "/admin/finance/v1/workspaces/ws-1", "finance:plan.read", "", http.StatusOK},
		{"create needs manage", "POST", "/admin/finance/v1/workspaces", "finance:plan.read", `{"name":"Home"}`, http.StatusForbidden},
		{"create with manage", "POST", "/admin/finance/v1/workspaces", "finance:workspace.manage", `{"name":"Home"}`, http.StatusCreated},
		{"members need workspace read", "GET", "/admin/finance/v1/workspaces/ws-1/members", "finance:plan.read", "", http.StatusForbidden},
		{"members with workspace read", "GET", "/admin/finance/v1/workspaces/ws-1/members", "finance:workspace.read", "", http.StatusOK},
		{"members with broad read", "GET", "/admin/finance/v1/workspaces/ws-1/members", "finance:read", "", http.StatusOK},
		{"people search needs manage", "GET", "/admin/finance/v1/workspaces/ws-1/people", "finance:workspace.read", "", http.StatusForbidden},
		{"people search with manage", "GET", "/admin/finance/v1/workspaces/ws-1/people?q=bo", "finance:workspace.manage", "", http.StatusOK},
		{"patch with manage", "PATCH", "/admin/finance/v1/workspaces/ws-1", "finance:workspace.manage", `{"name":"Home 2","expectedVersion":1}`, http.StatusOK},
		{"patch without a version", "PATCH", "/admin/finance/v1/workspaces/ws-1", "finance:workspace.manage", `{"name":"Home 2"}`, http.StatusPreconditionRequired},
		{"invite with manage", "POST", "/admin/finance/v1/workspaces/ws-1/invites", "finance:workspace.manage", `{"username":"bob"}`, http.StatusCreated},
		{"invite without manage", "POST", "/admin/finance/v1/workspaces/ws-1/invites", "finance:workspace.read", `{"username":"bob"}`, http.StatusForbidden},
		{"inbox opens for a write grant", "GET", "/admin/finance/v1/invites", "finance:plan.write", "", http.StatusOK},
		{"accept opens for a write grant", "POST", "/admin/finance/v1/invites/i-1/accept", "finance:expense.write", "", http.StatusOK},
		{"remove with manage", "DELETE", "/admin/finance/v1/workspaces/ws-1/members/u-2", "finance:workspace.manage", "", http.StatusNoContent},
		{"plans need a read", "GET", "/admin/finance/v1/workspaces/ws-1/plans", "finance:plan.read", "", http.StatusOK},
		{"create plan needs plan.write", "POST", "/admin/finance/v1/workspaces/ws-1/plans", "finance:plan.read", `{"name":"Family","scheduleType":"recurring","recurrence":"monthly","startsOn":"2027-01-01"}`, http.StatusForbidden},
		{"create plan with plan.write", "POST", "/admin/finance/v1/workspaces/ws-1/plans", "finance:plan.write", `{"name":"Family","scheduleType":"recurring","recurrence":"monthly","startsOn":"2027-01-01"}`, http.StatusCreated},
		{"budget needs a read", "GET", "/admin/finance/v1/periods/per-1", "finance:plan.read", "", http.StatusOK},
		{"planned income needs budget.write", "PATCH", "/admin/finance/v1/periods/per-1", "finance:plan.write", `{"plannedIncomeMinor":100,"expectedVersion":1}`, http.StatusForbidden},
		{"create line with budget.write", "POST", "/admin/finance/v1/periods/per-1/budget-lines", "finance:budget.write", `{"kind":"expense","amountMinor":100}`, http.StatusCreated},
		{"delete line with budget.write", "DELETE", "/admin/finance/v1/budget-lines/bl-1", "finance:budget.write", "", http.StatusNoContent},
		{"create subitem with budget.write", "POST", "/admin/finance/v1/periods/per-1/budget-lines/bl-1/subitems", "finance:budget.write", `{"name":"Fuel","amountMinor":100}`, http.StatusCreated},
		{"update subitem with budget.write", "PATCH", "/admin/finance/v1/budget-subitems/si-1", "finance:budget.write", `{"amountMinor":200,"expectedVersion":1}`, http.StatusOK},
		{"delete subitem with budget.write", "DELETE", "/admin/finance/v1/budget-subitems/si-1", "finance:budget.write", "", http.StatusNoContent},
		{"accounts need a read", "GET", "/admin/finance/v1/workspaces/ws-1/accounts", "finance:read", "", http.StatusOK},
		{"account create needs manage", "POST", "/admin/finance/v1/workspaces/ws-1/accounts", "finance:read", `{"name":"Bank","type":"bank"}`, http.StatusForbidden},
		{"account create with manage", "POST", "/admin/finance/v1/workspaces/ws-1/accounts", "finance:workspace.manage", `{"name":"Bank","type":"bank"}`, http.StatusCreated},
		{"ledger needs a read", "GET", "/admin/finance/v1/workspaces/ws-1/ledger", "finance:read", "", http.StatusOK},
		{"income needs expense.write", "POST", "/admin/finance/v1/workspaces/ws-1/income", "finance:read", `{"accountId":"a-1","amountMinor":100}`, http.StatusForbidden},
		{"income with expense.write", "POST", "/admin/finance/v1/workspaces/ws-1/income", "finance:expense.write", `{"accountId":"a-1","amountMinor":100}`, http.StatusCreated},
		{"transfer with expense.write", "POST", "/admin/finance/v1/workspaces/ws-1/transfers", "finance:expense.write", `{"fromAccountId":"a-1","toAccountId":"a-2","amountMinor":100}`, http.StatusCreated},
		{"debt with expense.write", "POST", "/admin/finance/v1/workspaces/ws-1/debt-payments", "finance:expense.write", `{"sourceAccountId":"a-1","liabilityAccountId":"a-2","principalMinor":100}`, http.StatusCreated},
		{"links need a read", "GET", "/admin/finance/v1/plans/p-1/links", "finance:plan.read", "", http.StatusOK},
		{"create link needs contribution.write", "POST", "/admin/finance/v1/plans/p-1/links", "finance:plan.read", `{"purpose":"plan_funding","targetPlanId":"p-2","amountMinor":100,"cadence":"monthly","mode":"envelope","startsOn":"2027-01-01"}`, http.StatusForbidden},
		{"create link with contribution.write", "POST", "/admin/finance/v1/plans/p-1/links", "finance:contribution.write", `{"purpose":"plan_funding","targetPlanId":"p-2","amountMinor":100,"cadence":"monthly","mode":"envelope","startsOn":"2027-01-01"}`, http.StatusCreated},
		{"update link needs contribution.write", "PATCH", "/admin/finance/v1/links/l-1", "finance:read", `{"amountMinor":200,"expectedVersion":1}`, http.StatusForbidden},
		{"update link with contribution.write", "PATCH", "/admin/finance/v1/links/l-1", "finance:contribution.write", `{"amountMinor":200,"expectedVersion":1}`, http.StatusOK},
		{"update link without a version", "PATCH", "/admin/finance/v1/links/l-1", "finance:contribution.write", `{"amountMinor":200}`, http.StatusPreconditionRequired},
		{"unlink with contribution.write", "POST", "/admin/finance/v1/links/l-1/unlink", "finance:contribution.write", "", http.StatusOK},
		{"contributions need a read", "GET", "/admin/finance/v1/workspaces/ws-1/contributions", "finance:contribution.read", "", http.StatusOK},
		{"confirm needs contribution.write", "POST", "/admin/finance/v1/contributions/c-1/confirm", "finance:read", "", http.StatusForbidden},
		{"confirm with contribution.write", "POST", "/admin/finance/v1/contributions/c-1/confirm", "finance:contribution.write", "", http.StatusOK},
		{"skip with contribution.write", "POST", "/admin/finance/v1/contributions/c-1/skip", "finance:contribution.write", "", http.StatusOK},
		{"overview needs a read", "GET", "/admin/finance/v1/workspaces/ws-1/overview", "finance:read", "", http.StatusOK},
		{"plan analysis needs analysis.read", "GET", "/admin/finance/v1/plans/p-1/analysis", "finance:plan.read", "", http.StatusForbidden},
		{"plan analysis with analysis.read", "GET", "/admin/finance/v1/plans/p-1/analysis", "finance:analysis.read", "", http.StatusOK},
		{"plan analysis with broad read", "GET", "/admin/finance/v1/plans/p-1/analysis", "finance:read", "", http.StatusOK},
		{"workspace analysis with analysis.read", "GET", "/admin/finance/v1/workspaces/ws-1/analysis", "finance:analysis.read", "", http.StatusOK},
		{"workspace analysis with broad read", "GET", "/admin/finance/v1/workspaces/ws-1/analysis", "finance:read", "", http.StatusOK},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fake := &fakeFinance{created: true}
			handler := New(nil)
			handler.EnableFinance(fake)
			response := httptest.NewRecorder()
			request := httptest.NewRequest(testCase.method, testCase.path, strings.NewReader(testCase.body))
			if testCase.method == "DELETE" {
				request.Header.Set("If-Match", "1")
			}
			financeScopeRouter(handler, testCase.scope).ServeHTTP(response, request)
			if response.Code != testCase.want {
				t.Fatalf("status = %d, want %d (body %s)", response.Code, testCase.want, response.Body.String())
			}
		})
	}
}

// TestFinanceRouteAbsentOnAdminPlane proves the HTTP fact, not only the
// matrix row: the admin router (the control plane) answers 404 because the
// route was never registered there.
func TestFinanceRouteAbsentOnAdminPlane(t *testing.T) {
	handler := New(adminsvc.New(nil, nil, nil,
		"test-secret-32-bytes-aaaaaaaaaaaaaa", throttle.New(0)))
	handler.EnableFinance(&fakeFinance{})
	router := chi.NewRouter()
	handler.Mount(router, role.Admin.Planes())

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest("GET", "/admin/finance/v1", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("admin plane status = %d, want 404 (finance is cms-only)", response.Code)
	}
}

// TestFinanceFailStatusTable pins the one sentinel→status map the FE reads.
func TestFinanceFailStatusTable(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
		body string
	}{
		{"invalid", finance.ErrInvalid, http.StatusBadRequest, "invalid"},
		{"not found", finance.ErrNotFound, http.StatusNotFound, "not found"},
		{"conflict copy", fmt.Errorf("%w: the last admin cannot be removed", finance.ErrConflict), http.StatusConflict, "last admin"},
		{"expired", finance.ErrExpired, http.StatusGone, "expired"},
		{"forbidden", finance.ErrForbidden, http.StatusForbidden, "forbidden"},
		{"store unavailable", finance.ErrUnavailable, http.StatusServiceUnavailable, "unavailable"},
		{"identity unavailable", identity.ErrUnavailable, http.StatusServiceUnavailable, "unavailable"},
		{"bad uuid", &pgconn.PgError{Code: "22P02"}, http.StatusNotFound, "not found"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			New(nil).financeFail(response, httptest.NewRequest("GET", "/admin/finance/v1", nil), testCase.err)
			if response.Code != testCase.want {
				t.Fatalf("status = %d, want %d", response.Code, testCase.want)
			}
			if !strings.Contains(response.Body.String(), testCase.body) {
				t.Fatalf("body %q does not contain %q", response.Body.String(), testCase.body)
			}
			if strings.Contains(response.Body.String(), "finance conflict:") {
				t.Fatalf("sentinel prefix leaked into the UI copy: %q", response.Body.String())
			}
		})
	}

	response := httptest.NewRecorder()
	New(nil).financeFail(response, httptest.NewRequest("PATCH", "/admin/finance/v1/workspaces/x", nil),
		finance.ErrVersionConflict{Current: 7})
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"currentVersion":7`) {
		t.Fatalf("version conflict = %d %s", response.Code, response.Body.String())
	}
	if !errors.Is(finance.ErrVersionConflict{Current: 7}, finance.ErrVersionConflict{Current: 7}) {
		t.Fatal("ErrVersionConflict must remain a comparable value")
	}
}

// TestFinanceNoContentIsPrivate pins the bodyless success header.
func TestFinanceNoContentIsPrivate(t *testing.T) {
	handler := New(nil)
	handler.EnableFinance(&fakeFinance{})
	response := httptest.NewRecorder()
	request := httptest.NewRequest("POST", "/admin/finance/v1/workspaces/ws-1/archive", nil)
	financeScopeRouter(handler, "finance:workspace.manage").ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", response.Code)
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
}

// TestFinanceCreatePlanCurrentPeriodWire pins the response contract: an
// upcoming first period does NOT become currentPeriodId; a current one does.
func TestFinanceCreatePlanCurrentPeriodWire(t *testing.T) {
	cases := []struct {
		name    string
		period  finance.Period
		wantCur bool
	}{
		{"upcoming", finance.Period{ID: "per-up", PlanID: "p-1", Status: finance.PeriodUpcoming, Version: 1}, false},
		{"current", finance.Period{ID: "per-cur", PlanID: "p-1", Status: finance.PeriodCurrent, Version: 1}, true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			handler := New(nil)
			handler.EnableFinance(&fakeFinance{periods: []finance.Period{testCase.period}})
			response := httptest.NewRecorder()
			request := httptest.NewRequest("POST", "/admin/finance/v1/workspaces/ws-1/plans",
				strings.NewReader(`{"name":"Plan","scheduleType":"recurring","recurrence":"monthly","startsOn":"2027-01-01"}`))
			financeScopeRouter(handler, "finance:plan.write").ServeHTTP(response, request)
			if response.Code != http.StatusCreated {
				t.Fatalf("status = %d, body %s", response.Code, response.Body.String())
			}
			var body struct {
				Plan struct {
					CurrentPeriodID *string `json:"currentPeriodId"`
				} `json:"plan"`
				Period struct {
					ID string `json:"id"`
				} `json:"period"`
			}
			if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body.Period.ID != testCase.period.ID {
				t.Fatalf("period = %s, want %s", body.Period.ID, testCase.period.ID)
			}
			if testCase.wantCur {
				if body.Plan.CurrentPeriodID == nil || *body.Plan.CurrentPeriodID != testCase.period.ID {
					t.Fatalf("currentPeriodId = %v, want %s", body.Plan.CurrentPeriodID, testCase.period.ID)
				}
			} else if body.Plan.CurrentPeriodID != nil {
				t.Fatalf("upcoming plan currentPeriodId = %v, want null", *body.Plan.CurrentPeriodID)
			}
		})
	}
}

// TestFinanceMoneyReplayStatus pins 201 fresh vs 200 idempotent replay.
func TestFinanceMoneyReplayStatus(t *testing.T) {
	for _, replayed := range []bool{false, true} {
		handler := New(nil)
		handler.EnableFinance(&fakeFinance{replayed: replayed})
		response := httptest.NewRecorder()
		request := httptest.NewRequest("POST", "/admin/finance/v1/workspaces/ws-1/income",
			strings.NewReader(`{"accountId":"a-1","amountMinor":100,"clientId":"aaaaaaaa-0000-0000-0000-000000000001"}`))
		financeScopeRouter(handler, "finance:expense.write").ServeHTTP(response, request)
		want := http.StatusCreated
		if replayed {
			want = http.StatusOK
		}
		if response.Code != want {
			t.Fatalf("replayed=%v status = %d, want %d", replayed, response.Code, want)
		}
	}
}
