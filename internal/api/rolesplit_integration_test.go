// rolesplit_integration_test.go — the role split END-TO-END against real
// Postgres (LUMEN_INTEGRATION=1, per the existing battery gate):
//
//  1. fresh cms database ⇒ ZERO users table (the ruling made a test);
//     fresh admin database ⇒ no content tables either way.
//  2. the admin plane serves the mint + verify door: claim (TOFU),
//     login, verify (wire shape asserted EXACTLY — the mellon contract),
//     revoke, verify 401.
//  3. a cms router INTROSPECTS that live admin plane: desk 200 while the
//     token lives, desk 401 after logout once the (shortened) cache
//     window rolls, mint-shaped routes ABSENT from the cms router (404
//     chi-default = honest nonexistence), and an admin plane DOWN turns
//     desk requests into 503 — fail closed, observed not asserted.
package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kanatabi/lumen/internal/adminsvc"
	"github.com/kanatabi/lumen/internal/api"
	"github.com/kanatabi/lumen/internal/api/admin"
	"github.com/kanatabi/lumen/internal/api/public"
	"github.com/kanatabi/lumen/internal/authz"
	"github.com/kanatabi/lumen/internal/role"
	"github.com/kanatabi/lumen/internal/scopes"
	"github.com/kanatabi/lumen/internal/service"
	"github.com/kanatabi/lumen/internal/store"
	"github.com/kanatabi/lumen/internal/tasks"
	"github.com/kanatabi/lumen/internal/throttle"
)

func integrationDB(t *testing.T) (base string) {
	t.Helper()
	if os.Getenv("LUMEN_INTEGRATION") == "" {
		t.Skip("LUMEN_INTEGRATION unset")
	}
	base = os.Getenv("LUMEN_DB_URL")
	if base == "" {
		base = "postgres://lumen:lumen-dev@localhost:5433/lumen?sslmode=disable"
	}
	return base
}

// freshSchema gives a test an isolated, empty schema in the dev cluster
// (same trick as the wizard battery) and a pool bound to it.
func freshSchema(t *testing.T, base, tag string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	maint, err := store.NewPool(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(maint.Close)
	schema := fmt.Sprintf("rolesplit_%s_%d", tag, time.Now().UnixNano()%1_000_000_000)
	if _, err := maint.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = maint.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	})
	dsn := base
	if strings.Contains(dsn, "?") {
		dsn += "&search_path=" + schema
	} else {
		dsn += "?search_path=" + schema
	}
	pool, err := store.NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := maint.Exec(ctx, `GRANT ALL ON SCHEMA `+schema+` TO CURRENT_USER`); err != nil {
		t.Log("grant skipped: ", err)
	}
	return pool
}

func hasTable(t *testing.T, pool *pgxpool.Pool, name string) bool {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = $1`, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

// assertSeedScopes proves the wire carries EXACTLY the seeded catalog —
// derived from scopes.Seed so a new feature scope cannot stale a golden.
func assertSeedScopes(t *testing.T, got []any) {
	t.Helper()
	want := make(map[string]bool, len(scopes.Seed))
	for _, seed := range scopes.Seed {
		want[seed.Scope] = true
	}
	for _, raw := range got {
		name, ok := raw.(string)
		if !ok || !want[name] {
			t.Fatalf("unexpected scope %v (catalog %v)", raw, want)
		}
		delete(want, name)
	}
	if len(want) != 0 {
		t.Fatalf("missing seeded scopes %v", want)
	}
}

func TestMigrateForRole_FreshDatabases(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()

	t.Run("cms subset yields ZERO users table", func(t *testing.T) {
		pool := freshSchema(t, base, "cms")
		n, err := store.MigrateForRole(ctx, pool, role.CMS)
		if err != nil {
			t.Fatal(err)
		}
		if want := store.MigrationCountForRole(role.CMS); n != want {
			t.Fatalf("cms subset size = %d, want %d (derived from the classification map)", n, want)
		}
		if hasTable(t, pool, "users") {
			t.Fatal("RULING VIOLATION: a fresh cms database grew a users table")
		}
		for _, want := range []string{"posts", "photos", "tags", "collections", "media_assets"} {
			if !hasTable(t, pool, want) {
				t.Fatalf("cms database missing %s", want)
			}
		}
		// tasks moved to the cms plane (2026-11-29): its tables ride this DB
		// via 0018; notifications stay admin-owned (0015).
		for _, want := range []string{
			"task_projects", "task_project_members", "task_project_invites",
			"task_tasks", "task_subtasks", "task_comments", "task_activity",
		} {
			if !hasTable(t, pool, want) {
				t.Fatalf("cms database missing the tasks table %s (0018_tasks_cms.sql)", want)
			}
		}
		if hasTable(t, pool, "notifications") {
			t.Fatal("cms database grew the admin-owned notifications table")
		}
		// finance (2026-11-29): the whole app schema rides 0020 in this DB.
		for _, want := range []string{
			"finance_workspaces", "finance_workspace_members",
			"finance_workspace_invites", "finance_accounts", "finance_plans",
			"finance_plan_periods", "finance_categories", "finance_budget_lines",
			"finance_expenses", "finance_expense_items", "finance_ledger_entries",
			"finance_plan_links", "finance_contributions",
		} {
			if !hasTable(t, pool, want) {
				t.Fatalf("cms database missing the finance table %s (0020_finance_cms.sql)", want)
			}
		}
	})

	t.Run("admin subset yields credentials only", func(t *testing.T) {
		adminPool := freshSchema(t, base, "admin")
		n, err := store.MigrateForRole(ctx, adminPool, role.Admin)
		if err != nil {
			t.Fatal(err)
		}
		if want := store.MigrationCountForRole(role.Admin); n != want {
			t.Fatalf("admin subset size = %d, want %d (derived from the classification map)", n, want)
		}
		if !hasTable(t, adminPool, "users") {
			t.Fatal("admin database lost the users table")
		}
		for _, forbidden := range []string{"posts", "photos", "tags", "collections", "media_assets", "river_job"} {
			if hasTable(t, adminPool, forbidden) {
				t.Fatalf("admin database grew %s", forbidden)
			}
		}
		for _, want := range []string{
			"task_projects", "task_project_members", "task_project_invites",
			"task_tasks", "task_subtasks", "task_comments", "task_activity",
			"notifications",
		} {
			if !hasTable(t, adminPool, want) {
				t.Fatalf("admin database missing %s", want)
			}
		}
		// finance (2026-11-29): the catalog seed is admin-only; the app
		// schema is cms-only. Admin holds the scopes, never the tables.
		var scopesSeeded int
		if err := adminPool.QueryRow(ctx,
			`SELECT count(*) FROM scopes WHERE scope LIKE 'finance:%'`).Scan(&scopesSeeded); err != nil {
			t.Fatal(err)
		}
		if scopesSeeded != 11 {
			t.Fatalf("admin catalog carries %d finance scopes, want 11", scopesSeeded)
		}
		for _, forbidden := range []string{"finance_workspaces", "finance_expenses", "finance_ledger_entries"} {
			if hasTable(t, adminPool, forbidden) {
				t.Fatalf("admin database grew the cms-owned finance table %s", forbidden)
			}
		}
	})
}

// TestCMSTaskSchemaRepairsDeletedAccounts proves the REAL cms schema has no
// users FKs and that the lazy C4 repair still works: a deleted account's
// membership/invites/assignments are cleaned and a successor admin is
// promoted, with no database cascade to help.
func TestCMSTaskSchemaRepairsDeletedAccounts(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "cmsrepair")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	if hasTable(t, pool, "users") {
		t.Fatal("cms schema must not own a users table")
	}

	const (
		projectID = "11111111-1111-1111-1111-111111111111"
		missingID = "22222222-2222-2222-2222-222222222222"
		memberID  = "33333333-3333-3333-3333-333333333333"
		taskID    = "44444444-4444-4444-4444-444444444444"
	)
	if _, err := pool.Exec(ctx,
		`INSERT INTO task_projects (id, creator_id, name) VALUES ($1, $2, 'Repair')`,
		projectID, missingID); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO task_project_members (project_id, user_id, role)
		 VALUES ($1, $2, 'admin'), ($1, $3, 'member')`,
		projectID, missingID, memberID); err != nil {
		t.Fatalf("seed members: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO task_tasks (id, project_id, created_by, assigned_to, title)
		 VALUES ($1, $2, $3, $3, 'Fix')`,
		taskID, projectID, missingID); err != nil {
		t.Fatalf("seed task: %v", err)
	}

	if err := tasks.NewStore(pool).RepairMissingUsers(ctx, []string{missingID}); err != nil {
		t.Fatalf("repair: %v", err)
	}

	var members int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM task_project_members WHERE user_id = $1`, missingID).Scan(&members); err != nil {
		t.Fatal(err)
	}
	if members != 0 {
		t.Fatal("deleted member survived the repair")
	}
	var role string
	if err := pool.QueryRow(ctx,
		`SELECT role FROM task_project_members WHERE user_id = $1`, memberID).Scan(&role); err != nil {
		t.Fatal(err)
	}
	if role != "admin" {
		t.Fatalf("successor role = %q, want admin", role)
	}
	var assigned, creator *string
	if err := pool.QueryRow(ctx,
		`SELECT assigned_to::text, creator_id::text FROM task_tasks t
		  JOIN task_projects p ON p.id = t.project_id WHERE t.id = $1`, taskID).
		Scan(&assigned, &creator); err != nil {
		t.Fatal(err)
	}
	if assigned != nil || creator != nil {
		t.Fatalf("deleted account refs survived: assigned=%v creator=%v", assigned, creator)
	}
}

func callJSON(t *testing.T, url, method, bearer string, body any) (int, map[string]any, string) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = strings.NewReader(string(raw))
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	out := map[string]any{}
	_ = json.Unmarshal(data, &out)
	return res.StatusCode, out, string(data)
}

func TestRoleSplit_VerifyDoorAndCMSPlane(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	secret := "rolesplit-session-secret-32-bytes!!"

	// ---- the ADMIN plane (its own database, schema-isolated) ----
	adminPool := freshSchema(t, base, "admp")
	adminPG := store.NewPG(adminPool)
	if _, err := store.MigrateForRole(ctx, adminPool, role.Admin); err != nil {
		t.Fatal(err)
	}
	adminSvc := adminsvc.New(adminPG, nil, nil, secret, throttle.New(time.Minute))
	adminMux := chi.NewRouter()
	admin.New(adminSvc).Mount(adminMux, role.PlaneAdmin)
	adminSrv := httptest.NewServer(adminMux)
	defer adminSrv.Close()

	// TOFU claim — the wizard is admin's, and it is HERE
	code, res, raw := callJSON(t, adminSrv.URL+"/admin/setup/register", http.MethodPost, "",
		map[string]string{"username": "rolesplit-owner", "password": "the-owners-choice-1"})
	if code != http.StatusCreated || res["token"] == nil {
		t.Fatalf("register: %d %s", code, raw)
	}
	token := res["token"].(string)

	// DIAGNOSTIC: whoami with the same token first — isolates mint-broken
	// from verify-broken
	code, res, raw = callJSON(t, adminSrv.URL+"/admin/session", http.MethodGet, token, nil)
	if code != http.StatusOK {
		t.Fatalf("whoami with the TOFU token: %d %s", code, raw)
	}

	// verify — THE WIRE SHAPE mellon/agents must match, asserted verbatim
	code, res, raw = callJSON(t, adminSrv.URL+"/admin/session/verify", http.MethodPost, token, nil)
	if code != http.StatusOK {
		t.Fatalf("verify live token: %d %s", code, raw)
	}
	// the spine: the verify verdict carries id + scopes (the full catalog
	// for the TOFU owner), role is GONE
	if res["username"] != "rolesplit-owner" || res["id"] == nil ||
		res["mustChange"] != false || len(res) != 4 {
		t.Fatalf("verify 200 shape drift: %s", raw)
	}
	// the catalog is DERIVED from the seed (a hardcoded total drifts the
	// moment a feature seeds its own scope — the 0014 tasks trio did).
	scopesList, ok := res["scopes"].([]any)
	if !ok || len(scopesList) != len(scopes.Seed) {
		t.Fatalf("verify scopes drift (want %d): %s", len(scopes.Seed), raw)
	}
	assertSeedScopes(t, scopesList)

	// the admin plane has NO content surface (honest absence)
	if code, _, _ := callJSON(t, adminSrv.URL+"/admin/posts", http.MethodGet, token, nil); code != http.StatusNotFound {
		t.Fatalf("admin plane served a content desk: %d", code)
	}
	if code, _, _ := callJSON(t, adminSrv.URL+"/api/posts", http.MethodGet, "", nil); code != http.StatusNotFound {
		t.Fatalf("admin plane served §1 reads: %d", code)
	}

	// ---- the CMS plane (content database, introspecting the door) ----
	cmsPool := freshSchema(t, base, "cmsp")
	cmsPG := store.NewPG(cmsPool)
	if _, err := store.MigrateForRole(ctx, cmsPool, role.CMS); err != nil {
		t.Fatal(err)
	}
	if hasTable(t, cmsPool, "users") {
		t.Fatal("cms harness database grew a users table — abort")
	}
	cmsSvc := adminsvc.New(cmsPG, nil, nil, "", throttle.New(time.Minute))
	cmsRouter := api.NewRouter(
		public.New(service.New(nil, nil), nil), // engine-less: q="" desk lists are truth-direct
		admin.NewCMS(cmsSvc, authz.NewRemote(adminSrv.URL).WithTTL(100*time.Millisecond)),
		role.CMS.Planes(),
	)
	cmsSrv := httptest.NewServer(cmsRouter)
	defer cmsSrv.Close()

	// desk answers while the session lives…
	if code, _, raw := callJSON(t, cmsSrv.URL+"/admin/posts", http.MethodGet, token, nil); code != http.StatusOK {
		t.Fatalf("cms desk with valid session: %d %s", code, raw)
	}
	// …and the mint is NOT on this plane (404 = absence, not theater)
	if code, _, _ := callJSON(t, cmsSrv.URL+"/admin/session", http.MethodPost, "", map[string]string{}); code != http.StatusNotFound {
		t.Fatalf("cms plane can MINT sessions: %d", code)
	}
	// dead token straight to the door → 401 at the desk
	if code, _, _ := callJSON(t, cmsSrv.URL+"/admin/posts", http.MethodGet, "garbage.jwt.here", nil); code != http.StatusUnauthorized {
		t.Fatalf("cms desk accepted a forged bearer: %d", code)
	}

	// revocation propagates within the cache window (TTL shortened for
	// the test; production bound is the documented 30 s)
	if code, _, _ := callJSON(t, adminSrv.URL+"/admin/session", http.MethodDelete, token, nil); code != http.StatusNoContent {
		t.Fatalf("logout at admin: %d", code)
	}
	time.Sleep(150 * time.Millisecond)
	if code, _, _ := callJSON(t, cmsSrv.URL+"/admin/posts", http.MethodGet, token, nil); code != http.StatusUnauthorized {
		t.Fatalf("REVOKED session still serves the cms desk after the cache window: %d", code)
	}

	// ---- FAIL CLOSED: take the door away, the desk must 503 ----
	gone := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	gone.Close() // refuse like a dead service: connection refused from here on
	cmsDown := api.NewRouter(
		public.New(service.New(nil, nil), nil),
		admin.NewCMS(cmsSvc, authz.NewRemote(gone.URL)),
		role.CMS.Planes(),
	)
	downSrv := httptest.NewServer(cmsDown)
	defer downSrv.Close()
	code, res, _ = callJSON(t, downSrv.URL+"/admin/posts", http.MethodGet, "Bearer anything", nil)
	if code != http.StatusServiceUnavailable || res["error"] != "admin plane unreachable" {
		t.Fatalf("admin unreachable must FAIL CLOSED: %d %v", code, res)
	}
}
