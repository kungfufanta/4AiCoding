// Platform API surface (RLS plan §6, §6.1, §7 R1): routes that act in
// "platform mode" (app.org_id empty) and are gated by the caller's
// role in the platform org — read by app_platform_role(), not by the
// bootstrap-admin comparison R0 used.
//
// Role ladder (plan §3.1): owner > admin > billing > member. The
// ladder levels used by requirePlatform mirror the SQL helper
// app_platform_can(need): read (any staff), billing (owner/admin/
// billing), admin (owner/admin), owner.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/tastyeffectco/sandboxd/portal/internal/db"
	"github.com/tastyeffectco/sandboxd/portal/internal/tenants"
)

// Ladder levels accepted by requirePlatform. Keep in sync with
// app_platform_can (migration 0013).
const (
	PlatformNeedRead    = "read"
	PlatformNeedBilling = "billing"
	PlatformNeedAdmin   = "admin"
	PlatformNeedOwner   = "owner"
)

// platformRoleSatisfies reports whether role meets the ladder level.
// role is "" when the caller is not a platform staff member.
func platformRoleSatisfies(role, need string) bool {
	switch need {
	case PlatformNeedRead:
		return role != ""
	case PlatformNeedBilling:
		return role == tenants.RoleOwner || role == tenants.RoleAdmin || role == tenants.RoleBilling
	case PlatformNeedAdmin:
		return role == tenants.RoleOwner || role == tenants.RoleAdmin
	case PlatformNeedOwner:
		return role == tenants.RoleOwner
	}
	return false
}

// platformRole returns the caller's role in the platform org, "" when
// they are not staff (or the platform org does not exist yet). The
// query runs in db.WithPlatform — the SQL helper reads membership of
// app.user_id in the platform org, so this is data-backed, not a GUC
// the app could set on its own (RLS plan §0.3).
func (s *Server) platformRole(ctx context.Context) (string, error) {
	var role string
	err := db.WithPlatform(ctx, s.Pool, func(tx db.Tx) error {
		return tx.QueryRow(ctx, `SELECT COALESCE(app_platform_role(), '')`).Scan(&role)
	})
	if err != nil {
		return "", err
	}
	return role, nil
}

// requirePlatform gates the /api/platform/* and /api/admin/llm/*
// routes at ladder level need. It replaces requirePlatformAdmin
// (R0): the bootstrap admin still passes because EnsurePlatformOrg
// made them the platform owner at boot.
func (s *Server) requirePlatform(w http.ResponseWriter, r *http.Request, need string) bool {
	if !s.PlatformAdminEnabled {
		writeErr(w, http.StatusForbidden, "forbidden", "platform endpoints are not enabled")
		return false
	}
	role, err := s.platformRole(r.Context())
	if err != nil {
		s.Log.Error("load platform role failed", slog.Any("error", err))
		writeErr(w, http.StatusInternalServerError, "internal", "could not load platform role")
		return false
	}
	if !platformRoleSatisfies(role, need) {
		writeErr(w, http.StatusForbidden, "forbidden", "platform "+need+" role required")
		return false
	}
	return true
}

// handleListPlatformStaff — GET /api/platform/staff: members of the
// platform org. Owner-only (plan §6.1: staff management is owner).
func (s *Server) handleListPlatformStaff(w http.ResponseWriter, r *http.Request) {
	if !s.requirePlatform(w, r, PlatformNeedOwner) {
		return
	}
	var (
		org     tenants.Org
		members []tenants.Member
	)
	err := db.WithPlatform(r.Context(), s.Pool, func(tx db.Tx) error {
		o, err := tenants.PlatformOrg(r.Context(), tx)
		if err != nil {
			return err
		}
		org = o
		members, err = tenants.ListOrgMembers(r.Context(), tx, org.ID)
		return err
	})
	if errors.Is(err, tenants.ErrNotFound) {
		writeErr(w, http.StatusServiceUnavailable, "platform_org_missing",
			"platform org is not provisioned; restart the portal with PORTAL_ADMIN_PASSWORD set")
		return
	}
	if err != nil {
		s.Log.Error("list platform staff failed", slog.Any("error", err))
		writeErr(w, http.StatusInternalServerError, "internal", "could not list platform staff")
		return
	}
	if members == nil {
		members = []tenants.Member{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"org": org, "staff": members})
}

// handleAddPlatformStaff — POST /api/platform/staff {email, role}:
// add an existing account to the platform org. Owner-only. Roles
// assignable here are admin/member/billing; the owner seat belongs to
// the bootstrap admin (EnsurePlatformOrg converges it back anyway).
func (s *Server) handleAddPlatformStaff(w http.ResponseWriter, r *http.Request) {
	if !s.requirePlatform(w, r, PlatformNeedOwner) {
		return
	}
	var body struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Email == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "body must be {\"email\": \"...\", \"role\": \"...\"}")
		return
	}
	if body.Role == "" {
		body.Role = tenants.RoleMember
	}
	if !tenants.InviteRoleValid(body.Role) {
		writeErr(w, http.StatusBadRequest, "bad_request", "role must be admin, member or billing")
		return
	}
	var member tenants.Member
	err := db.WithPlatform(r.Context(), s.Pool, func(tx db.Tx) error {
		org, err := tenants.PlatformOrg(r.Context(), tx)
		if err != nil {
			return err
		}
		u, err := tenants.UserByEmail(r.Context(), tx, body.Email)
		if err != nil {
			return err
		}
		if err := tenants.AddOrgMember(r.Context(), tx, org.ID, u.ID, body.Role); err != nil {
			return err
		}
		member = tenants.Member{OrgID: org.ID, UserID: u.ID, Role: body.Role, Email: u.Email, Name: u.Name}
		return s.auditPlatform(r.Context(), tx, org.ID, "staff.add", u.ID,
			map[string]string{"email": body.Email, "role": body.Role})
	})
	if errors.Is(err, tenants.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "user_not_found",
			"no account with that email; the user must sign in once first")
		return
	}
	if errors.Is(err, tenants.ErrConflict) {
		writeErr(w, http.StatusConflict, "conflict", "already a platform staff member")
		return
	}
	if err != nil {
		s.Log.Error("add platform staff failed", slog.Any("error", err))
		writeErr(w, http.StatusInternalServerError, "internal", "could not add platform staff")
		return
	}
	writeJSON(w, http.StatusCreated, member)
}

// handleSetPlatformStaffRole — PATCH /api/platform/staff/{userID}
// {role}: change a staff member's role. Owner-only. The owner row and
// the caller's own row are protected (same rules as the org surface).
func (s *Server) handleSetPlatformStaffRole(w http.ResponseWriter, r *http.Request) {
	if !s.requirePlatform(w, r, PlatformNeedOwner) {
		return
	}
	targetID := r.PathValue("userID")
	if targetID == db.UserID(r.Context()) {
		writeErr(w, http.StatusForbidden, "forbidden", "you cannot change your own role")
		return
	}
	var body struct {
		Role string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "body must be {\"role\": \"...\"}")
		return
	}
	if !tenants.MembershipRoleValid(body.Role) {
		writeErr(w, http.StatusBadRequest, "bad_request", "unknown role")
		return
	}
	var targetRole string
	err := db.WithPlatform(r.Context(), s.Pool, func(tx db.Tx) error {
		org, err := tenants.PlatformOrg(r.Context(), tx)
		if err != nil {
			return err
		}
		targetRole, err = tenants.MembershipRole(r.Context(), tx, org.ID, targetID)
		if err != nil {
			return err
		}
		if targetRole == tenants.RoleOwner {
			return errOwnerSeat
		}
		if err := tenants.SetMemberRole(r.Context(), tx, org.ID, targetID, body.Role); err != nil {
			return err
		}
		return s.auditPlatform(r.Context(), tx, org.ID, "staff.role", targetID,
			map[string]string{"role": body.Role})
	})
	if errors.Is(err, errOwnerSeat) {
		writeErr(w, http.StatusForbidden, "forbidden", "the platform owner seat cannot be changed")
		return
	}
	if errors.Is(err, tenants.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", "staff member not found")
		return
	}
	if err != nil {
		s.Log.Error("set platform staff role failed", slog.Any("error", err))
		writeErr(w, http.StatusInternalServerError, "internal", "could not change staff role")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"user_id": targetID, "role": body.Role})
}

// handleRemovePlatformStaff — DELETE /api/platform/staff/{userID}:
// remove a staff member from the platform org. Owner-only; the owner
// row is protected so the platform org always keeps its owner.
func (s *Server) handleRemovePlatformStaff(w http.ResponseWriter, r *http.Request) {
	if !s.requirePlatform(w, r, PlatformNeedOwner) {
		return
	}
	targetID := r.PathValue("userID")
	if targetID == db.UserID(r.Context()) {
		writeErr(w, http.StatusForbidden, "forbidden", "you cannot remove yourself")
		return
	}
	var removed bool
	err := db.WithPlatform(r.Context(), s.Pool, func(tx db.Tx) error {
		org, err := tenants.PlatformOrg(r.Context(), tx)
		if err != nil {
			return err
		}
		role, err := tenants.MembershipRole(r.Context(), tx, org.ID, targetID)
		if err != nil {
			return err
		}
		if role == tenants.RoleOwner {
			return errOwnerSeat
		}
		if err := tenants.RemoveOrgMember(r.Context(), tx, org.ID, targetID); err != nil {
			return err
		}
		removed = true
		return s.auditPlatform(r.Context(), tx, org.ID, "staff.remove", targetID, nil)
	})
	if errors.Is(err, errOwnerSeat) {
		writeErr(w, http.StatusForbidden, "forbidden", "the platform owner seat cannot be removed")
		return
	}
	if errors.Is(err, tenants.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", "staff member not found")
		return
	}
	if err != nil {
		s.Log.Error("remove platform staff failed", slog.Any("error", err))
		writeErr(w, http.StatusInternalServerError, "internal", "could not remove platform staff")
		return
	}
	if !removed {
		writeErr(w, http.StatusNotFound, "not_found", "staff member not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// errOwnerSeat marks an attempt to re-role or remove the platform
// owner seat; the handler answers 403 (RLS would allow it — the seat
// is protected in Go, like the org surface protects owner rows).
var errOwnerSeat = errors.New("the platform owner seat cannot be changed")

// auditPlatform records an audit event for a platform action. The
// event carries the platform org as its org_id (plan §5.6, actions
// without a single target org log under the platform org). It runs in
// the same transaction as the mutation; audit_events RLS lets the
// caller write because the org context is pinned to the platform org
// via WithOrgID (a fresh transaction, not the platform-mode tx).
func (s *Server) auditPlatform(ctx context.Context, tx db.Tx, orgID, action, target string, meta map[string]string) error {
	return tenants.AuditIn(ctx, tx, orgID, "user", db.UserID(ctx), action, target, meta)
}
