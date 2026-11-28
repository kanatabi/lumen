package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/kanatabi/lumen/internal/adminsvc"
	"github.com/kanatabi/lumen/internal/finance"
	"github.com/kanatabi/lumen/internal/role"
	"github.com/kanatabi/lumen/internal/throttle"
)

type fakeFinance struct{}

func (fakeFinance) Meta() finance.Meta {
	return finance.Meta{App: "finance", APIVersion: finance.APIVersion, DefaultCurrency: finance.DefaultCurrency}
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
	handler.EnableFinance(fakeFinance{})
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
		handler.EnableFinance(fakeFinance{})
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
	handler.EnableFinance(fakeFinance{})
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

// TestFinanceRouteAbsentOnAdminPlane proves the HTTP fact, not only the
// matrix row: the admin router (the control plane) answers 404 because the
// route was never registered there.
func TestFinanceRouteAbsentOnAdminPlane(t *testing.T) {
	handler := New(adminsvc.New(nil, nil, nil,
		"test-secret-32-bytes-aaaaaaaaaaaaaa", throttle.New(0)))
	handler.EnableFinance(fakeFinance{})
	router := chi.NewRouter()
	handler.Mount(router, role.Admin.Planes())

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest("GET", "/admin/finance/v1", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("admin plane status = %d, want 404 (finance is cms-only)", response.Code)
	}
}
