// finance.go — the finance application's transport (M0 skeleton). The
// module owns every rule; this file owns the wire grammar and the scope
// matrix. The API root is versioned in the PATH (`/admin/finance/v1`): the
// future standalone service and the mobile app pin one string, and the
// portal can confirm the mounted version before it offers the UI.
//
// The mount rides the CMS plane only. Finance tables live in the env's
// database (migration 0020); the admin control plane holds identity and
// the scope catalog and never mounts these routes.
package admin

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/kanatabi/lumen/internal/finance"
	"github.com/kanatabi/lumen/internal/httpx"
)

// FinanceRouteCount is the number of routes mountFinance registers. The
// composition root logs it; finance_test.go walks the mount and keeps the
// number honest.
const FinanceRouteCount = 1

// financeService is the module surface this package needs. It is an
// interface so handler tests can prove the wire and the scope gate without
// a database, and so the composition root stays the only place the real
// Service is named.
type financeService interface {
	Meta() finance.Meta
}

// EnableFinance mounts the finance application on the cms plane. A nil
// service leaves the routes absent (honest absence): a deployment that did
// not configure finance must not advertise an empty shell.
func (h *Handler) EnableFinance(svc financeService) { h.finance = svc }

// mountFinance registers the module's routes and its own scope door. The
// gate lives HERE (not in Mount) so the real 200/403 matrix is exercised by
// calling this function in tests — a forgotten gate cannot hide behind a
// hand-built router.
func (h *Handler) mountFinance(r chi.Router) {
	// ANY finance scope opens the app shell; finer verb gates land on the
	// routes as the milestones add them.
	r.Use(h.requireAnyScope(finance.AllScopes()...))
	r.Get("/finance/v1", h.financeMeta)
}

// financeMeta answers the API root: app, version, default currency. It is
// the portal's mount probe and the M0 boot test's wire witness.
func (h *Handler) financeMeta(w http.ResponseWriter, _ *http.Request) {
	meta := h.finance.Meta()
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"app":             meta.App,
		"apiVersion":      meta.APIVersion,
		"defaultCurrency": meta.DefaultCurrency,
	})
}
