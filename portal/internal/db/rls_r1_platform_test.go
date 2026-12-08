// rls_r1_platform_test.go — R1 acceptance criteria (PLATFORM_RLS_PLAN
// §7 R1 + §8): with migration 0013, platform roles come from the
// membership in the single platform org (kind='platform'), and the
// platform mode (app.org_id empty) is the only way to exercise them.
//
// Required matrix cases (plan §8):
//
//	case 2  staff acting inside a customer org (app.org_id set) is
//	        limited like any other user: org B stays invisible
//	case 3  platform admin cannot add staff — only the owner
//	case 4  nobody can change orgs.kind, ever
//
// Plus the positive paths those cases imply: platform staff read
// everything in platform mode, the owner manages staff, and the
// owner/admin still write platform model connections (the R0 temp
// shortcut — password_logins — no longer grants anything).
package db

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tastyeffectco/sandboxd/portal/internal/tenants"
)

var (
	platformOnce sync.Once
	platformErr  error
	platformID   string
	platformOwn  string
)

// platformOrg lazily provisions THE platform org (unique index
// orgs_one_platform) with its own owner user, once for the whole test
// binary. EnsurePlatformOrg runs on an owner pool (no SET ROLE) — the
// portal_app pool could never insert kind='platform' (orgs_insert
// refuses it). Later EnsurePlatformOrg calls converge more owners onto
// the org — that is the boot-time behaviour and harmless for the matrix.
func platformOrg(t *testing.T, pool *pgxpool.Pool) (orgID, ownerID string) {
	t.Helper()
	platformOnce.Do(func() {
		ctx := context.Background()
		owner, err := platformUser(t, pool, "r1-owner")
		if err != nil {
			platformErr = err
			return
		}
		ownerPool, err := Open(ctx, slog.Default(), testURL(t), "")
		if err != nil {
			platformErr = err
			return
		}
		defer ownerPool.Close()
		id, err := tenants.EnsurePlatformOrg(ctx, ownerPool, slog.Default(),
			"r1-platform-"+strings.ToLower(fmt.Sprint(time.Now().UnixNano())),
			"R1 Platform Org", owner)
		if err != nil {
			platformErr = err
			return
		}
		platformID, platformOwn = id, owner
	})
	if platformErr != nil {
		t.Fatalf("ensure platform org: %v", platformErr)
	}
	return platformID, platformOwn
}

// platformUser creates a user row (users has no RLS) and returns the id.
func platformUser(t *testing.T, pool *pgxpool.Pool, tag string) (string, error) {
	t.Helper()
	ctx := context.Background()
	var id string
	err := pool.QueryRow(ctx, `
                INSERT INTO users (oidc_sub, email, name)
                VALUES ($1, $2, $3)
                ON CONFLICT (oidc_sub) DO UPDATE SET name = EXCLUDED.name
                RETURNING id::text`,
		"r1-sub-"+tag, "r1-"+tag+"@example.test", "R1 "+tag).Scan(&id)
	return id, err
}

// emailFor builds a unique invite email per call: the suite shares one
// database and one platform org, and invites carry UNIQUE (org_id, email).
var emailNonce = time.Now().UnixNano()

func emailFor(tag string) string {
	emailNonce++
	return fmt.Sprintf("%s-%d@example.test", tag, emailNonce)
}

// TestR1Case2StaffInCustomerOrgSeesOnlyTheirOrg — a platform staff
// member with app.org_id = customer org A cannot read org B: platform
// mode requires an empty app.org_id (app_platform_can), so inside a
// customer org a staff member is just a user of that org.
func TestR1Case2StaffInCustomerOrgSeesOnlyTheirOrg(t *testing.T) {
	ctx := context.Background()
	pool := appPool(t)
	orgA, orgB, userA, _ := setupTwoOrgs(t, pool)
	orgP, ownerP := platformOrg(t, pool)

	adminEmail := emailFor("r1-admin")
	adminP := addMember(t, ctx, pool, orgP, ownerP, adminEmail, tenants.RoleAdmin)

	// The staff member is also an ordinary member of org A.
	memberEmail := emailFor("r2-staff")
	addMember(t, ctx, pool, orgA, userA, memberEmail, tenants.RoleMember)

	// Inside org A (app.org_id set): org B is invisible to the staff
	// member, and so are org B's memberships.
	ctxStaffInA := WithOrgID(WithUserID(ctx, adminP), orgA)
	var orgRows, memberRows int
	if err := WithOrg(ctxStaffInA, pool, orgA, func(tx Tx) error {
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM orgs WHERE id = $1::uuid`, orgB).Scan(&orgRows); err != nil {
			return err
		}
		return tx.QueryRow(ctx,
			`SELECT count(*) FROM memberships WHERE org_id = $1::uuid`, orgB).Scan(&memberRows)
	}); err != nil {
		t.Fatalf("case 2: staff reads inside org A: %v", err)
	}
	if orgRows != 0 {
		t.Errorf("case 2: staff in org A saw org B row (%d), want 0", orgRows)
	}
	if memberRows != 0 {
		t.Errorf("case 2: staff in org A saw org B memberships (%d), want 0", memberRows)
	}

	// Sanity (positive): the same staff member in PLATFORM mode (empty
	// app.org_id) sees both customer orgs through app_platform_can('read').
	var orgBVisible bool
	if err := WithPlatform(WithUserID(ctx, adminP), pool, func(tx Tx) error {
		return tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM orgs WHERE id = $1::uuid)`, orgB).Scan(&orgBVisible)
	}); err != nil {
		t.Fatalf("case 2 sanity: staff reads in platform mode: %v", err)
	}
	if !orgBVisible {
		t.Errorf("case 2 sanity: platform admin in platform mode cannot see org B, want visible")
	}
}

// TestR1Case3PlatformAdminCannotAddStaff — adding staff to the
// platform org is owner-only (plan §3.1/§5.2): a platform admin hits
// 42501 on INSERT, the owner succeeds.
func TestR1Case3PlatformAdminCannotAddStaff(t *testing.T) {
	ctx := context.Background()
	pool := appPool(t)
	orgP, ownerP := platformOrg(t, pool)

	adminEmail := emailFor("r3-admin")
	adminP := addMember(t, ctx, pool, orgP, ownerP, adminEmail, tenants.RoleAdmin)

	// A candidate user to be added as staff.
	candidate, err := platformUser(t, pool, "r3-cand")
	if err != nil {
		t.Fatalf("create candidate: %v", err)
	}

	// Case 3: the platform admin INSERTs a staff membership → 42501.
	err = WithPlatform(WithUserID(ctx, adminP), pool, func(tx Tx) error {
		_, e := tx.Exec(ctx, `
                        INSERT INTO memberships (org_id, user_id, role)
                        VALUES ($1::uuid, $2::uuid, 'member')`, orgP, candidate)
		return e
	})
	if !isInsufficientPrivilege(err) {
		t.Errorf("case 3: platform admin adds staff = %v, want 42501", err)
	}

	// Positive control: the platform owner does the same INSERT → 1 row.
	err = WithPlatform(WithUserID(ctx, ownerP), pool, func(tx Tx) error {
		_, e := tx.Exec(ctx, `
                        INSERT INTO memberships (org_id, user_id, role)
                        VALUES ($1::uuid, $2::uuid, 'member')`, orgP, candidate)
		return e
	})
	if err != nil {
		t.Fatalf("case 3 positive: platform owner adds staff = %v, want success", err)
	}

	// The admin cannot remove staff either — the row is invisible to
	// DELETE (0 rows, no raise); the owner removes it successfully.
	var removed int64
	err = WithPlatform(WithUserID(ctx, adminP), pool, func(tx Tx) error {
		tag, e := tx.Exec(ctx, `DELETE FROM memberships WHERE org_id = $1::uuid AND user_id = $2::uuid`,
			orgP, candidate)
		removed = tag.RowsAffected()
		return e
	})
	if err != nil {
		t.Errorf("case 3: platform admin removes staff = %v, want nil", err)
	}
	if removed != 0 {
		t.Errorf("case 3: platform admin removes staff affected %d rows, want 0 (P(owner) false)", removed)
	}
	err = WithPlatform(WithUserID(ctx, ownerP), pool, func(tx Tx) error {
		_, e := tx.Exec(ctx, `DELETE FROM memberships WHERE org_id = $1::uuid AND user_id = $2::uuid`,
			orgP, candidate)
		return e
	})
	if err != nil {
		t.Errorf("case 3 positive: platform owner removes staff = %v, want success", err)
	}
}

// TestR1Case4KindIsImmutable — nobody can flip orgs.kind through
// portal_app: not the customer-org owner, not the platform admin, not
// even the platform owner (orgs_guard raises 42501 before any policy).
func TestR1Case4KindIsImmutable(t *testing.T) {
	ctx := context.Background()
	pool := appPool(t)
	orgA, _, userA, _ := setupTwoOrgs(t, pool)
	orgP, ownerP := platformOrg(t, pool)

	// The org owner of a customer org tries kind='platform' → 42501.
	ctxA := WithOrgID(WithUserID(ctx, userA), orgA)
	err := WithOrg(ctxA, pool, orgA, func(tx Tx) error {
		_, e := tx.Exec(ctx, `UPDATE orgs SET kind = 'platform' WHERE id = $1::uuid`, orgA)
		return e
	})
	if !isInsufficientPrivilege(err) {
		t.Errorf("case 4: customer owner flips kind = %v, want 42501", err)
	}

	// The platform owner tries to demote the platform org to customer
	// (or rename another org's kind) → still 42501.
	ctxOwn := WithUserID(ctx, ownerP)
	err = WithPlatform(ctxOwn, pool, func(tx Tx) error {
		_, e := tx.Exec(ctx, `UPDATE orgs SET kind = 'customer' WHERE id = $1::uuid`, orgP)
		return e
	})
	if !isInsufficientPrivilege(err) {
		t.Errorf("case 4: platform owner flips kind = %v, want 42501", err)
	}
	err = WithPlatform(ctxOwn, pool, func(tx Tx) error {
		_, e := tx.Exec(ctx, `UPDATE orgs SET kind = 'platform' WHERE id = $1::uuid`, orgA)
		return e
	})
	if !isInsufficientPrivilege(err) {
		t.Errorf("case 4: platform owner promotes customer org = %v, want 42501", err)
	}
}

// TestR1MembersListScopedToOrg — regression for the preview e2e
// failure: memberships_select has a user_id = ME arm, so a user with
// seats in two orgs (the bootstrap admin: personal org + platform org)
// must not see their *other* org's row on an org's Members page.
// ListMembers therefore filters explicitly by app.org_id.
func TestR1MembersListScopedToOrg(t *testing.T) {
	ctx := context.Background()
	pool := appPool(t)
	orgA, _, userA, _ := setupTwoOrgs(t, pool)
	orgP, ownerP := platformOrg(t, pool)

	// userA gets a second seat in the platform org (like the bootstrap
	// admin gets from EnsurePlatformOrg).
	addMember(t, ctx, pool, orgP, ownerP, emailFor("r1-second-seat"), tenants.RoleAdmin)

	var rows int
	err := WithOrg(WithOrgID(WithUserID(ctx, userA), orgA), pool, orgA, func(tx Tx) error {
		ms, e := tenants.ListMembers(ctx, tx)
		if e != nil {
			return e
		}
		for _, m := range ms {
			if m.OrgID != orgA {
				t.Errorf("ListMembers returned a row from org %s (want only %s)", m.OrgID, orgA)
			}
		}
		rows = len(ms)
		return nil
	})
	if err != nil {
		t.Fatalf("ListMembers in org context: %v", err)
	}
	if rows != 1 {
		t.Errorf("org A members list = %d rows, want 1 (its own owner)", rows)
	}
}

// TestR1PlatformStatusGuarded — status/status_reason/plan_id are
// platform-managed (orgs_guard): a customer-org owner gets 42501, the
// platform owner (admin level) may change status. Plan §5.1/§8 L1.
func TestR1PlatformStatusGuarded(t *testing.T) {
	ctx := context.Background()
	pool := appPool(t)
	orgA, _, userA, _ := setupTwoOrgs(t, pool)
	_, ownerP := platformOrg(t, pool)

	// Customer owner cannot suspend their own org (R4 surface, but the
	// DB layer must already refuse).
	ctxA := WithOrgID(WithUserID(ctx, userA), orgA)
	err := WithOrg(ctxA, pool, orgA, func(tx Tx) error {
		_, e := tx.Exec(ctx,
			`UPDATE orgs SET status = 'suspended', status_reason = 'self' WHERE id = $1::uuid`, orgA)
		return e
	})
	if !isInsufficientPrivilege(err) {
		t.Errorf("status guard: customer owner suspends org = %v, want 42501", err)
	}

	// The platform owner may suspend and re-activate a customer org.
	err = WithPlatform(WithUserID(ctx, ownerP), pool, func(tx Tx) error {
		_, e := tx.Exec(ctx, `
                        UPDATE orgs SET status = 'suspended', status_reason = 'r1 test',
                               status_changed_at = now()
                        WHERE id = $1::uuid`, orgA)
		return e
	})
	if err != nil {
		t.Errorf("status guard positive: platform owner suspends org = %v, want success", err)
	}
	err = WithPlatform(WithUserID(ctx, ownerP), pool, func(tx Tx) error {
		_, e := tx.Exec(ctx, `
                        UPDATE orgs SET status = 'active', status_reason = '', status_changed_at = now()
                        WHERE id = $1::uuid`, orgA)
		return e
	})
	if err != nil {
		t.Errorf("status guard positive: platform owner re-activates org = %v, want success", err)
	}
}

// TestR1PlatformModelConnectionsLadder — writes to platform model
// connections (org_id NULL) follow the admin ladder (plan §5.3): the
// platform admin and owner succeed, billing and member get 42501, and
// the R0 shortcut (a password_logins row) no longer grants anything.
func TestR1PlatformModelConnectionsLadder(t *testing.T) {
	ctx := context.Background()
	pool := appPool(t)
	orgP, ownerP := platformOrg(t, pool)

	roles := map[string]string{
		"admin":   tenants.RoleAdmin,
		"billing": tenants.RoleBilling,
		"member":  tenants.RoleMember,
	}
	users := map[string]string{"owner": ownerP}
	for tag, role := range roles {
		email := emailFor("r1-" + tag)
		users[tag] = addMember(t, ctx, pool, orgP, ownerP, email, role)
	}

	tryInsert := func(userID string) error {
		return WithPlatform(WithUserID(ctx, userID), pool, func(tx Tx) error {
			_, e := tx.Exec(ctx, `
                                INSERT INTO model_connections
                                    (org_id, name, protocol, flavor, base_url, default_model,
                                     key_mode, timeout_s, max_tokens, enabled, is_default)
                                VALUES (NULL, $1, 'openai', 'generic', 'http://x.example.test', 'm',
                                        'shared', 60, 4096, true, false)`,
				"r1-ladder-"+userID[:8])
			return e
		})
	}
	for _, tag := range []string{"owner", "admin"} {
		if err := tryInsert(users[tag]); err != nil {
			t.Errorf("ladder: platform %s inserts platform connection = %v, want success", tag, err)
		}
	}
	for _, tag := range []string{"billing", "member"} {
		if err := tryInsert(users[tag]); !isInsufficientPrivilege(err) {
			t.Errorf("ladder: platform %s inserts platform connection = %v, want 42501", tag, err)
		}
	}
	// Cleanup what owner/admin inserted (same P(admin) arm).
	if err := WithPlatform(WithUserID(ctx, ownerP), pool, func(tx Tx) error {
		_, e := tx.Exec(ctx, `DELETE FROM model_connections WHERE name LIKE 'r1-ladder-%'`)
		return e
	}); err != nil {
		t.Errorf("ladder cleanup: %v", err)
	}

	// R0 shortcut is gone: a password_logins row without platform org
	// membership no longer grants platform writes.
	r0User, err := platformUser(t, pool, "r0-short")
	if err != nil {
		t.Fatalf("create r0 user: %v", err)
	}
	ensureBootstrapLogin(t, ctx, pool, r0User)
	if err := tryInsert(r0User); !isInsufficientPrivilege(err) {
		t.Errorf("r0 shortcut: password login without platform membership = %v, want 42501", err)
	}
}
