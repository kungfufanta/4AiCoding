// platform_r1_test.go — R1 acceptance criteria (issue #88,
// PLATFORM_RLS_PLAN §7 R1):
//
//  1. Boot criterion: after an upgrade, the bootstrap admin still
//     reaches Admin LLM — the boot sequence (EnsureBootstrap +
//     EnsurePlatformOrg) makes them the platform owner, and
//     requirePlatform reads that membership.
//  2. /api/me exposes platform_role so the SPA can show the Nền tảng
//     menu.
//  3. /api/platform/staff is owner-only: the owner adds, re-roles and
//     removes staff; a platform admin (and any outsider) is refused —
//     plan §8 case 3 at the API level.
package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/tastyeffectco/sandboxd/portal/internal/passwordauth"
)

// r1Suffix keeps usernames/emails unique across test runs (one shared
// test database).
func r1Suffix() string { return fmt.Sprintf("%d", time.Now().UnixNano()) }

// setupR1 boots the stack the way main.go does: bootstrap admin, then
// the platform org with the admin as owner. Returns the server and
// the admin's session cookies.
func setupR1(t *testing.T) (*Server, string, []*http.Cookie) {
	t.Helper()
	srv := setupBFF(t)
	sfx := r1Suffix()
	username := "r1-boot-admin-" + sfx
	adminID, err := passwordauth.EnsureBootstrap(context.Background(), srv.Pool, discardLogger(),
		username, "correct-horse-1", username+"@example.test")
	if err != nil {
		t.Fatalf("EnsureBootstrap: %v", err)
	}
	ensureBootPlatform(t, testDBURL(), adminID)
	srv.PlatformAdminEnabled = true
	srv.BootstrapAdminID = adminID
	cookies := loginA2Admin(t, srv, "password:"+username)
	return srv, adminID, cookies
}

func testDBURL() string { return os.Getenv("PORTAL_TEST_DATABASE_URL") }

// TestR1BootstrapAdminStillReachesAdminLLM — the boot criterion. Two
// consecutive boots (EnsurePlatformOrg is idempotent) leave exactly
// one platform org, the bootstrap admin as its owner, and Admin LLM
// reachable.
func TestR1BootstrapAdminStillReachesAdminLLM(t *testing.T) {
	srv, adminID, adminCookies := setupR1(t)

	// Boot again: converges, never duplicates the platform org. Count
	// via an owner pool — portal_app with no RLS GUCs sees no org rows.
	ownerPool := ensureBootPlatform(t, testDBURL(), adminID)
	var platformOrgs int
	if err := ownerPool.QueryRow(context.Background(),
		`SELECT count(*) FROM orgs WHERE kind = 'platform'`).Scan(&platformOrgs); err != nil {
		t.Fatal(err)
	}
	if platformOrgs != 1 {
		t.Fatalf("platform org count = %d, want exactly 1 (unique index orgs_one_platform)", platformOrgs)
	}

	rec := do(t, srv, http.MethodGet, "/api/admin/llm/connections", "", adminCookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/admin/llm/connections = %d: %s", rec.Code, rec.Body.String())
	}

	// /api/me carries the platform role for the SPA menu.
	rec = do(t, srv, http.MethodGet, "/api/me", "", adminCookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/me = %d: %s", rec.Code, rec.Body.String())
	}
	var me struct {
		PlatformRole string `json:"platform_role"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	if me.PlatformRole != "owner" {
		t.Errorf("/api/me platform_role = %q, want owner", me.PlatformRole)
	}
}

// TestR1PlatformStaffAPI — owner manages platform staff; admin and
// outsiders cannot (plan §8 case 3 through the API surface).
func TestR1PlatformStaffAPI(t *testing.T) {
	srv, adminID, adminCookies := setupR1(t)
	sfx := r1Suffix()

	// A second account (no platform seat yet) signs in.
	_, outsider, _ := login(t, srv, "r1-outsider-"+sfx, "r1-outsider-"+sfx+"@example.test", "Outsider")
	_, staffUser, staffCSRF := login(t, srv, "r1-staff-"+sfx, "r1-staff-"+sfx+"@example.test", "Staff")
	staffCookies := []*http.Cookie{staffUser, staffCSRF}
	staffID := userIDFromMe(t, srv, staffCookies)

	// Outsider: no platform role at all.
	if rec := do(t, srv, http.MethodGet, "/api/platform/staff", "", outsider); rec.Code != http.StatusForbidden {
		t.Fatalf("GET /api/platform/staff as outsider = %d, want 403", rec.Code)
	}
	// Outsider: /api/me shows empty platform_role.
	rec := do(t, srv, http.MethodGet, "/api/me", "", outsider)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/me as outsider = %d", rec.Code)
	}
	var me struct {
		PlatformRole string `json:"platform_role"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	if me.PlatformRole != "" {
		t.Errorf("outsider platform_role = %q, want empty", me.PlatformRole)
	}

	// Owner adds the staff account as platform admin.
	addBody := fmt.Sprintf(`{"email":"r1-staff-%s@example.test","role":"admin"}`, sfx)
	rec = do(t, srv, http.MethodPost, "/api/platform/staff", addBody, adminCookies...)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/platform/staff = %d: %s", rec.Code, rec.Body.String())
	}

	// The new platform admin now reaches Admin LLM…
	if rec := do(t, srv, http.MethodGet, "/api/admin/llm/connections", "", staffCookies...); rec.Code != http.StatusOK {
		t.Fatalf("GET /api/admin/llm/connections as staff = %d: %s", rec.Code, rec.Body.String())
	}
	// …and /api/me reports the platform role.
	rec = do(t, srv, http.MethodGet, "/api/me", "", staffCookies...)
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	if me.PlatformRole != "admin" {
		t.Errorf("staff platform_role = %q, want admin", me.PlatformRole)
	}

	// Case 3 (API level): the platform admin cannot add staff.
	rec = do(t, srv, http.MethodPost, "/api/platform/staff",
		fmt.Sprintf(`{"email":"r1-outsider-%s@example.test","role":"member"}`, sfx), staffCookies...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("POST /api/platform/staff as platform admin = %d, want 403", rec.Code)
	}

	// Owner lists staff: the org and both members come back.
	rec = do(t, srv, http.MethodGet, "/api/platform/staff", "", adminCookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/platform/staff = %d: %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Org struct {
			Slug string `json:"slug"`
		} `json:"org"`
		Staff []struct {
			UserID string `json:"user_id"`
			Role   string `json:"role"`
		} `json:"staff"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Staff) < 2 {
		t.Errorf("GET /api/platform/staff returned %d staff, want at least 2", len(list.Staff))
	}

	// Owner re-roles the staff member to billing.
	patchBody := `{"role":"billing"}`
	rec = do(t, srv, http.MethodPatch, "/api/platform/staff/"+staffID, patchBody, adminCookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/platform/staff/%s = %d: %s", staffID, rec.Code, rec.Body.String())
	}
	// Billing staff lose the whole /api/admin/llm/* surface: R1 gates
	// every platform LLM route at P(admin) (issue #88, plan §7 R1).
	if rec := do(t, srv, http.MethodGet, "/api/admin/llm/connections", "", staffCookies...); rec.Code != http.StatusForbidden {
		t.Fatalf("GET /api/admin/llm/connections as billing = %d, want 403", rec.Code)
	}
	if rec := do(t, srv, http.MethodPost, "/api/admin/llm/connections",
		`{"name":"r1-evil","protocol":"openai","flavor":"generic","base_url":"https://x.example.test/v1","default_model":"m","key_mode":"shared","timeout_s":60,"max_tokens":10,"enabled":true,"is_default":false,"api_key":"k"}`,
		staffCookies...); rec.Code != http.StatusForbidden {
		t.Fatalf("POST /api/admin/llm/connections as billing = %d, want 403", rec.Code)
	}

	// Owner cannot re-role or remove themselves / the owner seat.
	if rec := do(t, srv, http.MethodPatch, "/api/platform/staff/"+adminID, `{"role":"member"}`, adminCookies...); rec.Code != http.StatusForbidden {
		t.Errorf("PATCH own (owner) role = %d, want 403", rec.Code)
	}
	if rec := do(t, srv, http.MethodDelete, "/api/platform/staff/"+adminID, "", adminCookies...); rec.Code != http.StatusForbidden {
		t.Errorf("DELETE own (owner) seat = %d, want 403", rec.Code)
	}

	// Owner removes the staff member; the platform role disappears.
	if rec := do(t, srv, http.MethodDelete, "/api/platform/staff/"+staffID, "", adminCookies...); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /api/platform/staff/%s = %d: %s", staffID, rec.Code, rec.Body.String())
	}
	rec = do(t, srv, http.MethodGet, "/api/me", "", staffCookies...)
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	if me.PlatformRole != "" {
		t.Errorf("removed staff platform_role = %q, want empty", me.PlatformRole)
	}
	// …and Admin LLM closes again for them.
	if rec := do(t, srv, http.MethodGet, "/api/admin/llm/connections", "", staffCookies...); rec.Code != http.StatusForbidden {
		t.Errorf("GET /api/admin/llm/connections as removed staff = %d, want 403", rec.Code)
	}
}

// userIDFromMe extracts the caller's id from /api/me.
func userIDFromMe(t *testing.T, srv *Server, cookies []*http.Cookie) string {
	t.Helper()
	rec := do(t, srv, http.MethodGet, "/api/me", "", cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/me = %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.User.ID
}
