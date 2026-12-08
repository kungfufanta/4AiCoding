// Package tenants holds the repository queries for the tenant model
// (PORTAL_PLAN 3.4): users, orgs, memberships, invites, projects and
// audit events. Every function takes a pgx.Tx so callers run inside
// one of the scoped transactions from internal/db — the queries are
// allowed to "forget" WHERE org_id because Row Level Security does
// the final check (that property is asserted by rls_test.go).
package tenants

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Role names inside an org (PORTAL_PLAN 3.1). These are Portal roles
// and are unrelated to sandboxd's admin/operator/viewer.
const (
	RoleOwner   = "owner"
	RoleAdmin   = "admin"
	RoleMember  = "member"
	RoleBilling = "billing"
)

// MembershipRoleValid reports whether role is one of the four roles.
func MembershipRoleValid(role string) bool {
	switch role {
	case RoleOwner, RoleAdmin, RoleMember, RoleBilling:
		return true
	}
	return false
}

// InviteRoleValid reports whether role may be granted via an invite
// (owner is never granted through an invite).
func InviteRoleValid(role string) bool {
	switch role {
	case RoleAdmin, RoleMember, RoleBilling:
		return true
	}
	return false
}

// User is a row of users (the global directory; no org scope).
type User struct {
	ID        string    `json:"id"`
	OIDCSub   string    `json:"-"`
	Email     string    `json:"email"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

// Org is a row of orgs.
type Org struct {
	ID     string `json:"id"`
	Slug   string `json:"slug"`
	Name   string `json:"name"`
	PlanID string `json:"plan_id"`
}

// Member is a membership row joined with the user's display fields.
type Member struct {
	OrgID  string `json:"org_id"`
	UserID string `json:"user_id"`
	Role   string `json:"role"`
	Email  string `json:"email"`
	Name   string `json:"name"`
}

// Project is a row of projects.
type Project struct {
	ID    string `json:"id"`
	OrgID string `json:"org_id"`
	Slug  string `json:"slug"`
	Name  string `json:"name"`
}

// Invite is a row of invites (TokenHash never leaves the server; the
// plaintext token is returned once by CreateInvite).
type Invite struct {
	ID       string    `json:"id"`
	OrgID    string    `json:"org_id"`
	Email    string    `json:"email"`
	Role     string    `json:"role"`
	Expires  time.Time `json:"expires_at"`
	Accepted bool      `json:"accepted"`
}

// ErrConflict marks unique-violation style rejections.
var ErrConflict = errors.New("conflict")

// ErrEmailInUse means another sign-in identity (a different OIDC
// subject) already owns this email. Accounts are not linked
// automatically: that would let whoever controls the email at a
// second provider take over the first account.
var ErrEmailInUse = errors.New("email already used by another sign-in")

// ErrInviteEmailMismatch means the invite was sent to a different
// email than the signed-in user's.
var ErrInviteEmailMismatch = errors.New("invite was sent to a different email")

// ErrNotFound marks missing rows (callers answer 404 to avoid
// revealing existence, PORTAL_PLAN 5).
var ErrNotFound = errors.New("not found")

// UpsertUser inserts or updates the user identified by the OIDC
// subject and reports whether the row was just created (first login
// triggers personal-org creation, plan 3.1).
func UpsertUser(ctx context.Context, tx pgx.Tx, sub, email, name string) (User, bool, error) {
	u := User{OIDCSub: sub, Email: email, Name: name}
	var created bool
	err := tx.QueryRow(ctx, `
                INSERT INTO users (oidc_sub, email, name)
                VALUES ($1, $2, $3)
                ON CONFLICT (oidc_sub) DO UPDATE
                    SET email = EXCLUDED.email,
                        name  = EXCLUDED.name
                RETURNING id::text, email::text, name, created_at, (xmax = 0)`,
		sub, email, name).Scan(&u.ID, &u.Email, &u.Name, &u.CreatedAt, &created)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "users_email_key" {
			return User{}, false, ErrEmailInUse
		}
		return User{}, false, fmt.Errorf("upsert user: %w", err)
	}
	return u, created, nil
}

// UserByID loads the user row (users carry no org; no RLS).
func UserByID(ctx context.Context, tx pgx.Tx, userID string) (User, error) {
	u := User{}
	err := tx.QueryRow(ctx, `
                SELECT id::text, oidc_sub, email::text, name, created_at
                FROM users WHERE id = $1`, userID).
		Scan(&u.ID, &u.OIDCSub, &u.Email, &u.Name, &u.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, fmt.Errorf("load user: %w", err)
	}
	return u, nil
}

// CreateOrg inserts the org with a caller-generated id (the RLS
// context is pinned to the same id inside BootstrapTx) and makes
// ownerUserID the owner. The slug is baseSlug, or baseSlug plus a
// short random suffix when it is taken.
//
// A SELECT cannot tell whether a slug is free: RLS hides every org
// the caller is not in, so the check would always say "free" and the
// INSERT would then fail on orgs_slug_key. Instead the INSERT itself
// probes the unique index with ON CONFLICT (slug) DO NOTHING, which
// sees every row and leaves the transaction usable on a clash.
func CreateOrg(ctx context.Context, tx pgx.Tx, orgID, baseSlug, name, ownerUserID string) (Org, error) {
	o := Org{}
	for i := 0; ; i++ {
		if i == 8 {
			return Org{}, fmt.Errorf("%w: could not derive a free slug", ErrConflict)
		}
		candidate := baseSlug
		if i > 0 {
			candidate = baseSlug + "-" + randomSuffix()
		}
		err := tx.QueryRow(ctx, `
                INSERT INTO orgs (id, slug, name) VALUES ($1, $2, $3)
                ON CONFLICT (slug) DO NOTHING
                RETURNING id::text, slug, name, plan_id`,
			orgID, candidate, name).Scan(&o.ID, &o.Slug, &o.Name, &o.PlanID)
		if errors.Is(err, pgx.ErrNoRows) {
			continue // slug taken by an org we cannot see
		}
		if err != nil {
			return Org{}, fmt.Errorf("insert org: %w", err)
		}
		break
	}
	if _, err := tx.Exec(ctx, `
                INSERT INTO memberships (org_id, user_id, role) VALUES ($1, $2, $3)`,
		orgID, ownerUserID, RoleOwner); err != nil {
		return Org{}, fmt.Errorf("insert owner membership: %w", err)
	}
	return o, nil
}

// CountMyMemberships reports how many orgs userID belongs to. The
// caller must have app.user_id pinned to userID (memberships RLS).
func CountMyMemberships(ctx context.Context, tx pgx.Tx, userID string) (int, error) {
	var n int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM memberships WHERE user_id = $1`, userID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count memberships: %w", err)
	}
	return n, nil
}

// ListMyOrgs returns the orgs the user belongs to — the /api/me org
// switcher. The membership JOIN (not RLS alone) is intentional: since
// 0013 a platform staff member in platform mode would otherwise see
// every customer org through app_platform_can('read'), which must not
// leak into the workspace switcher. Platform-wide listing belongs to
// the /api/platform/* surface (RLS plan §6.1), not to /api/me.
func ListMyOrgs(ctx context.Context, tx pgx.Tx) ([]Org, error) {
	rows, err := tx.Query(ctx, `
                SELECT o.id::text, o.slug, o.name, o.plan_id
                FROM orgs o
                JOIN memberships m ON m.org_id = o.id
                    AND m.user_id = NULLIF(current_setting('app.user_id', true), '')::uuid
                ORDER BY o.created_at, o.id`)
	if err != nil {
		return nil, fmt.Errorf("list orgs: %w", err)
	}
	defer rows.Close()
	var out []Org
	for rows.Next() {
		var o Org
		if err := rows.Scan(&o.ID, &o.Slug, &o.Name, &o.PlanID); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// MembershipRole returns the caller's role in orgID, ErrNotFound
// when not a member (handlers map that to 404).
func MembershipRole(ctx context.Context, tx pgx.Tx, orgID, userID string) (string, error) {
	var role string
	err := tx.QueryRow(ctx, `
                SELECT role FROM memberships WHERE org_id = $1 AND user_id = $2`,
		orgID, userID).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("load membership: %w", err)
	}
	return role, nil
}

// ListMembers returns the org's members (app.org_id context). The
// WHERE org_id is explicit on purpose: memberships_select also has a
// user_id = ME arm, so since R1 a user who belongs to two orgs (e.g.
// the bootstrap admin: personal org + platform org) would otherwise
// see their *other* org's row on this org's Members page.
func ListMembers(ctx context.Context, tx pgx.Tx) ([]Member, error) {
	rows, err := tx.Query(ctx, `
                SELECT m.org_id::text, m.user_id::text, m.role, u.email::text, u.name
                FROM memberships m JOIN users u ON u.id = m.user_id
                WHERE m.org_id = NULLIF(current_setting('app.org_id', true), '')::uuid
                ORDER BY m.created_at, m.user_id`)
	if err != nil {
		return nil, fmt.Errorf("list members: %w", err)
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

// SetMemberRole changes a member's role; only admins/owners may call
// it (checked by the handler), and the owner row is protected here.
func SetMemberRole(ctx context.Context, tx pgx.Tx, orgID, userID, role string) error {
	ct, err := tx.Exec(ctx, `
                UPDATE memberships SET role = $3
                WHERE org_id = $1 AND user_id = $2 AND role <> 'owner'`,
		orgID, userID, role)
	if err != nil {
		return fmt.Errorf("update membership: %w", err)
	}
	if ct.RowsAffected() == 0 {
		// Either the member is gone or the row was the owner's.
		var isOwner bool
		err := tx.QueryRow(ctx, `
                        SELECT EXISTS (SELECT 1 FROM memberships
                                       WHERE org_id = $1 AND user_id = $2 AND role = 'owner')`,
			orgID, userID).Scan(&isOwner)
		if err == nil && isOwner {
			return errors.New("the owner role cannot be changed")
		}
		return ErrNotFound
	}
	return nil
}

// CreateInvite stores an invite and returns the plaintext token —
// shown once on the dashboard, only its sha256 is persisted
// (PORTAL_PLAN 1 #5).
func CreateInvite(ctx context.Context, tx pgx.Tx, orgID, email, role, createdBy string, ttl time.Duration) (Invite, string, error) {
	token := randomToken()
	inv := Invite{OrgID: orgID, Email: email, Role: role, Expires: time.Now().Add(ttl)}
	err := tx.QueryRow(ctx, `
                INSERT INTO invites (org_id, email, role, token_hash, expires_at, created_by)
                VALUES ($1, $2, $3, $4, $5, $6)
                RETURNING id::text, accepted_at IS NOT NULL`,
		orgID, email, role, HashToken(token), inv.Expires, createdBy).
		Scan(&inv.ID, &inv.Accepted)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return Invite{}, "", fmt.Errorf("%w: email already invited", ErrConflict)
		}
		return Invite{}, "", fmt.Errorf("insert invite: %w", err)
	}
	return inv, token, nil
}

// AcceptInvite exchanges the plaintext token for a membership in
// orgID. The work is done by the SECURITY DEFINER SQL function
// accept_invite(org, token_hash, user, email, OUT role, OUT error)
// (migration 0012): it locks the invite row, checks the email match
// (CITEXT, case insensitive), marks it accepted, and inserts the
// membership. RLS on memberships does not apply inside the DEFINER,
// so this is the only path that creates a membership from an
// invite — the memberships INSERT policy only allows the first
// owner of a brand new org (BootstrapTx).
//
// The token alone is not enough: the invite must also have been
// sent to userEmail, so a forwarded or leaked link cannot be used
// by someone else.
//
// The DEFINER returns errors via OUT parameters instead of raising
// exceptions: raising would abort the surrounding transaction, so
// even after the Go layer caught ErrNotFound the WithOrg callback
// would fail to commit. OUT (o_role, o_error) keeps the transaction
// usable; this function maps o_error to the existing sentinel
// errors.
//
// Error codes (o_error):
//
//	not_found      -> ErrNotFound (token wrong, expired, or already used)
//	email_mismatch -> ErrInviteEmailMismatch (sent to a different email)
//	already_member -> ErrConflict (already a member)
func AcceptInvite(ctx context.Context, tx pgx.Tx, orgID, token, userID, userEmail string) (string, error) {
	var role, errCode *string
	err := tx.QueryRow(ctx, `
		SELECT o_role, o_error FROM accept_invite(
			$1::uuid, $2, $3::uuid, $4::citext
		)`, orgID, HashToken(token), userID, userEmail).Scan(&role, &errCode)
	if err != nil {
		return "", fmt.Errorf("accept invite: %w", err)
	}
	if errCode != nil && *errCode != "" {
		switch *errCode {
		case "not_found":
			return "", ErrNotFound
		case "email_mismatch":
			return "", ErrInviteEmailMismatch
		case "already_member":
			return "", fmt.Errorf("%w: already a member", ErrConflict)
		default:
			return "", fmt.Errorf("accept invite: unknown error %q", *errCode)
		}
	}
	if role == nil {
		return "", fmt.Errorf("accept invite: function returned no role")
	}
	return *role, nil
}

// CreateProject inserts a project into the current org context.
func CreateProject(ctx context.Context, tx pgx.Tx, slug, name string) (Project, error) {
	p := Project{Slug: slug, Name: name}
	err := tx.QueryRow(ctx, `
                INSERT INTO projects (org_id, slug, name)
                VALUES (current_setting('app.org_id')::uuid, $1, $2)
                RETURNING id::text, org_id::text`,
		slug, name).Scan(&p.ID, &p.OrgID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return Project{}, fmt.Errorf("%w: slug already used", ErrConflict)
		}
		return Project{}, fmt.Errorf("insert project: %w", err)
	}
	return p, nil
}

// ListProjects returns the org's projects (app.org_id context).
func ListProjects(ctx context.Context, tx pgx.Tx) ([]Project, error) {
	rows, err := tx.Query(ctx, `
                SELECT id::text, org_id::text, slug, name FROM projects
                ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	defer rows.Close()
	var out []Project
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.ID, &p.OrgID, &p.Slug, &p.Name); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Audit records an audit event into the current org context
// (actorType: "user"|"system"; metadata is marshalled JSON).
func Audit(ctx context.Context, tx pgx.Tx, actorType, actorID, action, target, metadata string) error {
	_, err := tx.Exec(ctx, `
                INSERT INTO audit_events (org_id, actor_type, actor_id, action, target, metadata)
                VALUES (current_setting('app.org_id')::uuid, $1, $2, $3, $4, $5::jsonb)`,
		actorType, actorID, action, target, metadata)
	if err != nil {
		return fmt.Errorf("insert audit event: %w", err)
	}
	return nil
}

// AuditEvent is one row of the org's audit trail.
type AuditEvent struct {
	ID        string    `json:"id"`
	ActorType string    `json:"actor_type"`
	ActorID   string    `json:"actor_id"`
	Action    string    `json:"action"`
	Target    string    `json:"target"`
	Metadata  string    `json:"metadata"`
	OccuredAt time.Time `json:"occurred_at"`
}

// ListAudit returns the org's most recent audit events.
func ListAudit(ctx context.Context, tx pgx.Tx, limit int) ([]AuditEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := tx.Query(ctx, `
                SELECT id::text, actor_type, actor_id, action, target, metadata::text, occurred_at
                FROM audit_events ORDER BY occurred_at DESC, id LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list audit events: %w", err)
	}
	defer rows.Close()
	var out []AuditEvent
	for rows.Next() {
		var e AuditEvent
		if err := rows.Scan(&e.ID, &e.ActorType, &e.ActorID, &e.Action, &e.Target, &e.Metadata, &e.OccuredAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Slugify normalises a name into a URL-safe slug.
func Slugify(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if s == "" {
		return "org"
	}
	return s
}

// HashToken is the one-way form stored for invite tokens.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func randomToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("tenants: crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b)
}

func randomSuffix() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		panic("tenants: crypto/rand failed: " + err.Error())
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}
