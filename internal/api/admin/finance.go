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
	FinanceRouteCount = 15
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
