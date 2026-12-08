// R1 test wiring (PLATFORM_RLS_PLAN §7 R1): the platform gate reads
// the caller's membership in the platform org (app_platform_role), so
// every test that exercises /api/admin/llm/* or /api/platform/* must
// provision the platform org and seat its admin — exactly what
// cmd/portal main does at boot with EnsureBootstrap + EnsurePlatformOrg.
package httpapi

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tastyeffectco/sandboxd/portal/internal/db"
	"github.com/tastyeffectco/sandboxd/portal/internal/tenants"
)

// ensureBootPlatform seats adminID as the platform org's owner — the
// boot-time equivalence of EnsurePlatformOrg in main.go. It runs on an
// owner pool (no SET ROLE) like main.go's adminPool, because portal_app
// can never insert kind='platform' (orgs_insert refuses it). Safe to
// call repeatedly: EnsurePlatformOrg converges on the singleton org.
func ensureBootPlatform(t *testing.T, url string, adminID string) *pgxpool.Pool {
	t.Helper()
	ownerPool, err := db.Open(context.Background(), slog.New(slog.DiscardHandler), url, "")
	if err != nil {
		t.Fatalf("open owner pool: %v", err)
	}
	t.Cleanup(ownerPool.Close)
	if _, err := tenants.EnsurePlatformOrg(context.Background(), ownerPool, discardLogger(),
		fmt.Sprintf("r1-web-%d", time.Now().UnixNano()), "R1 Web Platform Org", adminID); err != nil {
		t.Fatalf("EnsurePlatformOrg: %v", err)
	}
	return ownerPool
}
