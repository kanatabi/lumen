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
	created    bool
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
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fake := &fakeFinance{created: true}
			handler := New(nil)
			handler.EnableFinance(fake)
			response := httptest.NewRecorder()
			request := httptest.NewRequest(testCase.method, testCase.path, strings.NewReader(testCase.body))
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
