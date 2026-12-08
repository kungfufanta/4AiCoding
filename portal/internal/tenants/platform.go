// Platform org (RLS plan §4.1, §7 R1): exactly one org has
// kind = 'platform' — Devhub Solutions. Its members are the platform
// staff; their roles reuse the four org roles (owner/admin/billing/
// member) with platform-wide meaning. EnsurePlatformOrg is the boot
// hook that seeds the org and assigns the bootstrap admin as owner.
package tenants

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrPlatformSlugTaken means the PORTAL_PLATFORM_ORG_SLUG is already
// used by a customer org. The operator picks another slug; the
// existing org is never adopted (kind is immutable, plan §5.1).
var ErrPlatformSlugTaken = errors.New("platform org slug is used by a customer org")

// KindPlatform and KindCustomer are the orgs.kind values (0013).
const (
	KindPlatform = "platform"
	KindCustomer = "customer"
)

// OrgKind returns the kind of orgID ('platform' or 'customer'),
// ErrNotFound when the org row is missing. Runs under RLS: a caller
// sees the org only when a policy lets them (member or platform staff
// in platform mode).
func OrgKind(ctx context.Context, tx pgx.Tx, orgID string) (string, error) {
	var kind string
	err := tx.QueryRow(ctx,
		`SELECT kind FROM orgs WHERE id = $1::uuid`, orgID).Scan(&kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("load org kind: %w", err)
	}
	return kind, nil
}

// PlatformOrg returns the single org with kind = 'platform'
// (ErrNotFound before EnsurePlatformOrg has run). Callers run inside
// db.WithPlatform: app_platform_can('read') makes the row visible to
// staff through the orgs_select membership branch.
func PlatformOrg(ctx context.Context, tx pgx.Tx) (Org, error) {
	var o Org
	err := tx.QueryRow(ctx, `
                SELECT id::text, slug, name, plan_id FROM orgs
                WHERE kind = 'platform'
                ORDER BY created_at, id
                LIMIT 1`).
		Scan(&o.ID, &o.Slug, &o.Name, &o.PlanID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Org{}, ErrNotFound
	}
	if err != nil {
		return Org{}, fmt.Errorf("load platform org: %w", err)
	}
	return o, nil
}

// UserByEmail loads the user row by directory email (users carries no
// org and no RLS). Used by /api/platform/staff to resolve the target
// account of a staff assignment.
func UserByEmail(ctx context.Context, tx pgx.Tx, email string) (User, error) {
	u := User{}
	err := tx.QueryRow(ctx, `
                SELECT id::text, oidc_sub, email::text, name, created_at
                FROM users WHERE email = $1`, email).
		Scan(&u.ID, &u.OIDCSub, &u.Email, &u.Name, &u.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, fmt.Errorf("load user by email: %w", err)
	}
	return u, nil
}

// ListOrgMembers returns the members of one org, filtered explicitly
// by org_id so it is correct in platform mode too (app.org_id empty):
// RLS lets staff see every membership and the WHERE narrows to the
// org being managed.
func ListOrgMembers(ctx context.Context, tx pgx.Tx, orgID string) ([]Member, error) {
	rows, err := tx.Query(ctx, `
                SELECT m.org_id::text, m.user_id::text, m.role, u.email::text, u.name
                FROM memberships m JOIN users u ON u.id = m.user_id
                WHERE m.org_id = $1::uuid
                ORDER BY m.created_at, m.user_id`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list org members: %w", err)
	}
	defer rows.Close()
	var out []Member
	for rows.Next() {
		var m Member
		if err := rows.Scan(&m.OrgID, &m.UserID, &m.Role, &m.Email, &m.Name); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// AddOrgMember inserts a membership row directly (platform staff
// management). RLS allows it only in platform mode with the platform
// owner calling (memberships_insert policy, 0013).
func AddOrgMember(ctx context.Context, tx pgx.Tx, orgID, userID, role string) error {
	if !MembershipRoleValid(role) {
		return fmt.Errorf("invalid role %q", role)
	}
	_, err := tx.Exec(ctx, `
                INSERT INTO memberships (org_id, user_id, role)
                VALUES ($1::uuid, $2::uuid, $3)`,
		orgID, userID, role)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return fmt.Errorf("%w: already a member", ErrConflict)
		}
		return fmt.Errorf("add org member: %w", err)
	}
	return nil
}

// RemoveOrgMember deletes a membership row (platform staff
// management). RLS allows it only in platform mode with the platform
// owner calling.
func RemoveOrgMember(ctx context.Context, tx pgx.Tx, orgID, userID string) error {
	ct, err := tx.Exec(ctx, `
                DELETE FROM memberships WHERE org_id = $1::uuid AND user_id = $2::uuid`,
		orgID, userID)
	if err != nil {
		return fmt.Errorf("remove org member: %w", err)
	}
	if ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// EnsurePlatformOrg makes sure exactly one org with kind = 'platform'
// exists (slug from config, default devhub / Devhub Solutions) and
// that ownerUserID owns it. It runs at boot on the admin pool — the
// login user is the table owner, so RLS does not apply (the same way
// migrations run); this is the only path that can create the platform
// org, because orgs_insert refuses kind='platform' from portal_app.
//
// Converging and idempotent (mirrors passwordauth.EnsureBootstrap):
//   - no platform org, slug free      -> create org + owner membership
//   - no platform org, slug is taken  -> ErrPlatformSlugTaken (fail fast;
//     the operator sets another PORTAL_PLATFORM_ORG_SLUG)
//   - platform org already exists     -> keep it (slug ignored), converge
//     the owner membership to 'owner'
//   - two pods racing on first boot   -> unique index orgs_one_platform
//     picks one winner; the loser re-reads and converges
func EnsurePlatformOrg(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger,
	slug, name, ownerUserID string) (string, error) {
	if slug == "" {
		return "", errors.New("platform org slug is empty")
	}
	if ownerUserID == "" {
		return "", errors.New("platform org owner is empty")
	}
	orgID := ""
	apply := func(tx pgx.Tx) error {
		// A platform org from an earlier boot wins; its kind is
		// immutable so the configured slug cannot be applied to it.
		err := tx.QueryRow(ctx,
			`SELECT id::text FROM orgs WHERE kind = 'platform' LIMIT 1`).Scan(&orgID)
		if err == nil {
			return convergeOwner(ctx, tx, orgID, ownerUserID)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read platform org: %w", err)
		}
		// No platform org yet: claim the slug. A customer org holding
		// it is an operator error, not something to adopt.
		var kind string
		err = tx.QueryRow(ctx,
			`SELECT kind FROM orgs WHERE slug = $1`, slug).Scan(&kind)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read org by slug: %w", err)
		}
		if err == nil {
			return fmt.Errorf("%w: slug %q is a %s org; set PORTAL_PLATFORM_ORG_SLUG",
				ErrPlatformSlugTaken, slug, kind)
		}
		// Create. On the (theoretical) race with another boot, the
		// orgs_one_platform unique index rejects the second row.
		id, err := uuid.NewRandom()
		if err != nil {
			return fmt.Errorf("generate org id: %w", err)
		}
		err = tx.QueryRow(ctx, `
                        INSERT INTO orgs (id, slug, name, kind)
                        VALUES ($1::uuid, $2, $3, 'platform')
                        RETURNING id::text`, id, slug, name).Scan(&orgID)
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				// Lost the race; the winner owns the slug or the kind.
				return errRaceLost
			}
			return fmt.Errorf("insert platform org: %w", err)
		}
		return convergeOwner(ctx, tx, orgID, ownerUserID)
	}
	// Owner-login transaction: no RLS GUCs are set on purpose — this
	// runs before the serving pool exists and must see/insert rows
	// regardless of RLS (like the migrations themselves).
	runOnce := func() error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin: %w", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := apply(tx); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	err := runOnce()
	if errors.Is(err, errRaceLost) {
		// Another boot created the platform org first: apply re-reads
		// it at the top and converges the owner membership.
		err = runOnce()
	}
	if err != nil {
		return "", err
	}
	log.Info("platform org ensured", "org_id", orgID, "slug", slug)
	return orgID, nil
}

// errRaceLost marks the unique-index loss in EnsurePlatformOrg; it is
// mapped to a re-read-and-converge retry, never returned to callers.
var errRaceLost = errors.New("platform org created concurrently")

// AuditIn records an audit event pinned to orgID explicitly — the
// platform-mode counterpart of Audit, which reads app.org_id (empty
// in platform mode, so the uuid cast would fail). RLS plan §5.6: the
// INSERT must be allowed for the caller; staff actions target the
// platform org and the handler pins it (orgs_select membership branch
// makes the org visible, audit_tenant policy the insert).
func AuditIn(ctx context.Context, tx pgx.Tx, orgID, actorType, actorID, action, target string, metadata map[string]string) error {
	if metadata == nil {
		metadata = map[string]string{}
	}
	meta, err := json.Marshal(metadata)
	if err != nil {
		return fmt.Errorf("marshal audit metadata: %w", err)
	}
	_, err = tx.Exec(ctx, `
                INSERT INTO audit_events (org_id, actor_type, actor_id, action, target, metadata)
                VALUES ($1::uuid, $2, $3, $4, $5, $6::jsonb)`,
		orgID, actorType, actorID, action, target, string(meta))
	if err != nil {
		return fmt.Errorf("insert audit event: %w", err)
	}
	return nil
}

// convergeOwner pins ownerUserID as the org's owner, creating or
// promoting the membership (boot-time convergence: whatever the role
// was, the configured owner ends up 'owner').
func convergeOwner(ctx context.Context, tx pgx.Tx, orgID, ownerUserID string) error {
	_, err := tx.Exec(ctx, `
                INSERT INTO memberships (org_id, user_id, role)
                VALUES ($1::uuid, $2::uuid, 'owner')
                ON CONFLICT (org_id, user_id) DO UPDATE SET role = 'owner'`,
		orgID, ownerUserID)
	if err != nil {
		return fmt.Errorf("ensure platform owner membership: %w", err)
	}
	return nil
}
