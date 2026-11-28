// Package finance is the self-contained finance application (owner
// directions 2026-11-29; ADR D1-D14). It lives in the monolith first with
// the seams a future split needs: the Postgres pool, the caller's id (the
// authz principal), the scope gate in front of the routes, and the identity
// directory for member names/invite search. Nothing else is shared.
//
// The module is CMS-PLANE ONLY: its tables live in each environment's
// database (migration 0020), the admin control plane never mounts it, and
// the portal reaches it through the same-origin relay. The admin plane owns
// the scope catalog (0019) and identity; finance stores bare user UUIDs and
// resolves names through the existing identity door.
//
// Money is BIGINT minor units. Assets are positive, liabilities negative.
// Account balance_minor is a maintained Postgres projection, updated in the
// same transaction as the ledger entry — never a cache server, never
// Redis. Dates are calendar DATE values; period status is computed from
// today, not stored.
//
// M0 is the skeleton: the package, the store seam, the API metadata and the
// routes. Workspaces (M1), plans/periods (M2), the ledger (M3), expenses
// (M4), contributions (M5) and analysis (M6) add their own files.
package finance

import "errors"

// APIVersion is the wire version under /admin/finance/v1. The version is a
// path segment, not a header: the eventual standalone service and the
// mobile app can pin it without a negotiation story.
const APIVersion = "v1"

// DefaultCurrency is the MVP's only currency. The schema carries per-plan
// and per-money-row currency from day one so FX is additive, not a rewrite.
const DefaultCurrency = "IDR"

// The module's sentinel voices. The HTTP door maps them; the store never
// invents status codes.
var (
	// ErrNotFound is the ONE denial voice: an unknown id, a row in another
	// workspace, an archived/soft-deleted row and a non-member's request all
	// answer identically — existence is not a signal.
	ErrNotFound = errors.New("not found")

	// ErrInvalid marks caller input that cannot be valid (bad enum, empty
	// name, a category from another plan). The HTTP door answers 400.
	ErrInvalid = errors.New("invalid finance input")

	// ErrConflict marks a request that is well-formed but breaks an
	// invariant: last admin, duplicate member/invite, duplicate period or
	// budget line, version mismatch. The HTTP door answers 409.
	ErrConflict = errors.New("finance conflict")

	// ErrExpired backs 410 for invite acceptance: the invite existed but its
	// TTL passed. The row is consumed on the way out, so a retry is 404.
	ErrExpired = errors.New("invite expired")

	// ErrForbidden confirms the caller's membership but denies the verb
	// (a member attempting an admin-only workspace action). The HTTP door
	// answers 403; a non-member is ErrNotFound instead.
	ErrForbidden = errors.New("forbidden")

	// ErrUnavailable means a module dependency (the pool, the identity
	// directory) is not wired or not reachable. The HTTP door answers 503;
	// it is never a silent empty list.
	ErrUnavailable = errors.New("finance unavailable")
)

// Principal is the authenticated caller as finance needs them. Scopes are
// checked at the route door and, for workspace-role rules, in the service;
// the id is the only stable user key (no users table is visible here).
type Principal struct {
	ID       string
	Username string
	Scopes   []string
}

// HasScope reports one held scope.
func (p Principal) HasScope(scope string) bool {
	for _, held := range p.Scopes {
		if held == scope {
			return true
		}
	}
	return false
}
