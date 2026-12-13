// admin_memberships.go implements admin-namespace organization-memberships
// endpoints (feature #234).
//
// These are the admin-console-facing counterparts to
// /v1/organizations/{org_id}/members (feature #120). They expose the same
// list / add surface plus a PATCH path that switches a member's role and a
// DELETE path that soft-deactivates (status='revoked') a membership row
// without physically deleting it.
//
//	GET    /v1/admin/organizations/{org_id}/members
//	POST   /v1/admin/organizations/{org_id}/members
//	PATCH  /v1/admin/organizations/{org_id}/members/{membership_id}
//	DELETE /v1/admin/organizations/{org_id}/members/{membership_id}
//
// All four routes are gated by:
//   - JWT auth (Server.applyAuth middleware)
//   - RBAC permission (membership.read | membership.grant | membership.revoke)
//   - X-Admin-Reason header (the same audit-reason gate the rest of the
//     /v1/admin namespace already enforces — see admin_orgs.go and
//     apps/admin-web/src/lib/api/reason.ts)
//
// Every successful write records an audit event under
// "v1.admin.membership.{create,update,deactivate}" with resource_type
// "membership", resource_id = membership.id, and the X-Admin-Reason string
// carried in metadata.
//
// The POST handler accepts either user_id (UUID) or email (case-insensitive).
// When email is supplied, the user is resolved via GetUserByEmail before the
// membership is inserted. Both fields are mutually exclusive — supplying both
// is a 400.
//
// Roles are validated against validMembershipRoles (memberships.go), which
// mirrors the memberships_role_check CHECK constraint as extended by
// migration 0042_network_operator_role.sql.
package hiam

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/accountclaim"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/authemail"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/logging"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/users"
)

// adminAddMemberRequest is the request body for
// POST /v1/admin/organizations/{org_id}/members.
//
// Exactly one of UserID / Email must be supplied. When Email is supplied, the
// user is resolved via GetUserByEmail. A new email is provisioned as an
// invited user, assigned this membership, and given a one-time password setup
// link. This keeps adding an organization member a single operator action.
type adminAddMemberRequest struct {
	UserID string `json:"user_id,omitempty"`
	Email  string `json:"email,omitempty"`
	Role   string `json:"role"`
	// FirstName and LastName are optional and used only when Email names a
	// user that does not exist yet.
	FirstName *string `json:"first_name,omitempty"`
	LastName  *string `json:"last_name,omitempty"`
}

// adminChangeMemberRoleRequest is the request body for
// PATCH /v1/admin/organizations/{org_id}/members/{membership_id}.
type adminChangeMemberRoleRequest struct {
	Role string `json:"role"`
}

// adminMemberResponse is a membership plus the member's e-mail and optional
// name: the admin console used to show only UUIDs.
type adminMemberResponse struct {
	membershipResponse
	Email     string  `json:"email"`
	FirstName *string `json:"first_name"`
	LastName  *string `json:"last_name"`
}

// HandleAdminListMembers serves GET /v1/admin/organizations/{org_id}/members.
// Requires JWT + membership.read + X-Admin-Reason.
// handleAdminListMembers is the legacy name for this operation.
//
// The handler reuses ListMembershipsByOrg (feature #120) so the admin
// console sees the same authoritative active-membership view that the
// non-admin org-members listing exposes.
func (h *Handler) HandleAdminListMembers(w http.ResponseWriter, r *http.Request) {
	if h.membershipQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	if _, ok := requireAdminReason(w, r); !ok {
		return
	}
	ctx := r.Context()

	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return
	}

	caller, ok := membershipCallerKind(w, r)
	if !ok || !h.requireMembershipAuthority(w, r, caller, orgID, "membership.read") {
		return
	}

	rows, err := h.membershipQueries.ListAdminMembersByOrg(ctx, orgID)
	if err != nil {
		h.logger.Error("admin_membership: list failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"admin_membership.list_failed", "failed to list memberships", r,
		))
		return
	}

	result := make([]adminMemberResponse, 0, len(rows))
	for _, m := range rows {
		result = append(result, adminMemberResponse{
			membershipResponse: membershipResponse{
				ID:       m.ID.String(),
				UserID:   m.UserID.String(),
				OrgID:    m.OrgID.String(),
				Role:     m.Role,
				Status:   m.Status,
				JoinedAt: m.JoinedAt.UTC().Format(time.RFC3339),
			},
			Email: m.Email, FirstName: m.FirstName, LastName: m.LastName,
		})
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"memberships": result})
}

// HandleAdminAddMember serves POST /v1/admin/organizations/{org_id}/members.
// Requires JWT + membership.grant + X-Admin-Reason.
// handleAdminAddMember is the legacy name for this operation.
func (h *Handler) HandleAdminAddMember(w http.ResponseWriter, r *http.Request) {
	if h.membershipQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	reason, ok := requireAdminReason(w, r)
	if !ok {
		return
	}
	ctx := r.Context()

	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"admin_membership.invalid_body",
			"cannot read request body: "+err.Error(), r,
		))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"admin_membership.empty_body", "request body is required", r,
		))
		return
	}

	var req adminAddMemberRequest
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"admin_membership.invalid_json",
			"request body is not valid JSON", r,
		))
		return
	}

	req.UserID = strings.TrimSpace(req.UserID)
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	req.Role = strings.TrimSpace(req.Role)

	if req.UserID == "" && req.Email == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"admin_membership.missing_user",
			"either user_id or email is required", r,
			map[string]any{"fields": []string{"user_id", "email"}},
		))
		return
	}
	if req.UserID != "" && req.Email != "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"admin_membership.ambiguous_user",
			"user_id and email are mutually exclusive — supply exactly one", r,
			map[string]any{"fields": []string{"user_id", "email"}},
		))
		return
	}
	if req.Role == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"admin_membership.invalid_role", "role is required", r,
			map[string]any{"field": "role", "allowed": MembershipRoleList()},
		))
		return
	}
	if !validMembershipRoles[req.Role] {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"admin_membership.invalid_role",
			"role must be one of: organizer, agent, platform_operator, external_ticketing_operator, platform_superadmin, network_operator, org_admin",
			r,
			map[string]any{"field": "role", "allowed": MembershipRoleList()},
		))
		return
	}

	var userID uuid.UUID
	invited := false
	var invitationExpiresAt time.Time
	var invitationToken string
	var invitedEmail string
	if req.UserID != "" {
		parsed, err := uuid.Parse(req.UserID)
		if err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
				"admin_membership.invalid_user_id",
				"user_id must be a valid UUID", r,
				map[string]any{"field": "user_id"},
			))
			return
		}
		userID = parsed
	}

	caller, ok := membershipCallerKind(w, r)
	if !ok || !checkMembershipRole(w, r, caller, req.Role, true, "admin_membership") ||
		!h.requireMembershipAuthority(w, r, caller, orgID, "membership.grant") {
		return
	}

	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	q := gen.New(tx)

	if req.Email != "" {
		email, normalizeErr := users.NormalizeEmail(req.Email)
		if normalizeErr != nil || !strings.Contains(email, "@") {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
				"admin_membership.invalid_email", "email address is invalid", r,
				map[string]any{"field": "email"},
			))
			return
		}
		row, lookupErr := q.GetUserByEmail(ctx, email)
		if lookupErr == nil {
			userID = row.ID
		} else if !errors.Is(lookupErr, pgx.ErrNoRows) {
			h.logger.Error("admin_membership: GetUserByEmail failed", slog.String("error", lookupErr.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"admin_membership.user_lookup_failed", "failed to resolve user by email", r,
			))
			return
		} else {
			tempPassword, tokenErr := users.GenerateVerificationToken()
			if tokenErr != nil {
				httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.token_generation_failed", "failed to generate invitation secret", r))
				return
			}
			hash, hashErr := users.HashPassword(tempPassword)
			if hashErr != nil {
				httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.password_hash_failed", "failed to hash invitation secret", r))
				return
			}
			created, createErr := q.InsertUser(ctx, email, hash, "en")
			if createErr != nil {
				h.logger.Error("admin_membership: create invited user failed", slog.String("error", createErr.Error()))
				httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("admin_membership.invite_failed", "failed to create invited user", r))
				return
			}
			firstName, firstOK := cleanUserName(req.FirstName)
			lastName, lastOK := cleanUserName(req.LastName)
			if !firstOK || !lastOK {
				httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelope("admin_user.name_too_long", "a name may be at most 100 characters", r))
				return
			}
			if firstName != nil || lastName != nil {
				if nameErr := q.SetUserName(ctx, created.ID, firstName, lastName); nameErr != nil {
					h.logger.Error("admin_membership: set invited user name failed", slog.String("error", nameErr.Error()))
					httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("admin_membership.invite_failed", "failed to create invited user", r))
					return
				}
			}
			userID = created.ID
			invited = true
			invitedEmail = created.Email
			invitationToken, tokenErr = users.GenerateVerificationToken()
			if tokenErr != nil {
				httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.token_generation_failed", "failed to generate invitation token", r))
				return
			}
			invitationExpiresAt = time.Now().UTC().Add(passwordResetTokenTTL)
			// Stored as SHA-256(token) like every password_reset_tokens row;
			// the confirm endpoint hashes the raw token before the lookup.
			if tokenErr = q.InsertPasswordResetToken(ctx, users.TokenHash(invitationToken), userID, invitationExpiresAt); tokenErr != nil {
				h.logger.Error("admin_membership: save invitation token failed", slog.String("error", tokenErr.Error()))
				httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.token_insert_failed", "failed to save invitation token", r))
				return
			}
		}
	}

	// An existing account that accountclaim selects (unconfirmed address, no
	// membership anywhere, no Telegram link) is decided before the membership
	// is written. An unknown user_id is left to the insert below (422).
	resetEligible := false
	var resetEmail string
	if !invited {
		existing, lookupErr := q.GetUserByID(ctx, userID)
		if lookupErr == nil {
			resetEmail = existing.Email
			resetEligible, lookupErr = accountclaim.NeedsReset(ctx, tx, userID, existing.EmailVerifiedAt)
		} else if errors.Is(lookupErr, pgx.ErrNoRows) {
			lookupErr = nil
		}
		if lookupErr != nil {
			h.logger.Error("admin_membership: load member account failed", slog.String("error", lookupErr.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"admin_membership.insert_failed", "failed to add member", r,
			))
			return
		}
	}

	m, err := q.InsertMembership(ctx, userID, orgID, req.Role)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			switch pgErr.Code {
			case pgUniqueViolation:
				httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
					"admin_membership.duplicate",
					"user already holds that role in this organization", r,
				))
				return
			case pgForeignKeyViolation:
				httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelope(
					"admin_membership.invalid_reference",
					"user_id or org_id does not exist", r,
				))
				return
			}
		}
		h.logger.Error("admin_membership: insert failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"admin_membership.insert_failed", "failed to add member", r,
		))
		return
	}
	// Such an account gets a fresh secret with its new membership and the
	// set-your-password letter, like an invited one (accountclaim).
	accountReset := false
	if resetEligible {
		if err := accountclaim.ResetCredentials(ctx, tx, userID); err != nil {
			h.logger.Error("admin_membership: reset unconfirmed account failed", slog.String("error", err.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"admin_membership.invite_failed", "failed to prepare the member account", r,
			))
			return
		}
		invited, accountReset = true, true
		invitedEmail = resetEmail
		invitationExpiresAt = time.Now().UTC().Add(passwordResetTokenTTL)
	}
	var invitationJobID string
	if invited {
		// Queue the invitation email in the SAME transaction as the invited
		// user, its token and the membership — the self-service reset delivery
		// path (auth.password_reset_email, sent by arena-worker with the link
		// built from APP_PUBLIC_URL).
		var orgName string
		if err := tx.QueryRow(ctx, `SELECT name FROM organizations WHERE id = $1`, orgID).Scan(&orgName); err != nil {
			h.logger.Error("admin_membership: load organization name failed", slog.String("error", err.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"admin_membership.invite_failed", "failed to queue the invitation email", r,
			))
			return
		}
		if accountReset {
			invitationJobID, err = accountclaim.QueueSetupLetter(ctx, tx, accountclaim.SetupLetter{
				UserID: userID, Email: invitedEmail, OrgName: orgName, ExpiresAt: invitationExpiresAt,
			})
		} else {
			invitationJobID, err = enqueuePasswordSetupEmail(ctx, tx, authemail.PasswordResetEmailPayload{
				UserID:    userID.String(),
				Email:     invitedEmail,
				Token:     invitationToken,
				ExpiresAt: invitationExpiresAt,
				Purpose:   authemail.PurposeOrgInvitation,
				OrgName:   orgName,
			})
		}
		if err != nil {
			h.logger.Error("admin_membership: enqueue invitation email failed",
				slog.String("user_id", userID.String()),
				slog.String("error", err.Error()),
			)
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"admin_membership.invite_failed", "failed to queue the invitation email", r,
			))
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		h.logger.Error("admin_membership: commit failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "failed to save membership", r))
		return
	}

	action := "v1.admin.membership.create"
	if invited {
		action = "v1.admin.membership.invite"
	}
	h.writeAdminMembershipAudit(r, action, m.ID.String(), reason, map[string]any{
		"org_id":        m.OrgID.String(),
		"user_id":       m.UserID.String(),
		"role":          m.Role,
		"invited":       invited,
		"account_reset": accountReset,
	})
	if invited {
		// Identifiers only — never the token or the link.
		h.logger.Info("admin_membership: invitation email job enqueued",
			slog.String("user_id", userID.String()),
			slog.String("org_id", orgID.String()),
			slog.String("job_id", invitationJobID),
			slog.String("expires_at", invitationExpiresAt.Format(time.RFC3339)),
		)
	}

	response := map[string]any{
		"membership": membershipResponse{
			ID:       m.ID.String(),
			UserID:   m.UserID.String(),
			OrgID:    m.OrgID.String(),
			Role:     m.Role,
			Status:   m.Status,
			JoinedAt: m.JoinedAt.UTC().Format(time.RFC3339),
		},
	}
	if invited {
		response["invitation"] = map[string]any{
			"issued": true, "expires_at": invitationExpiresAt.Format(time.RFC3339), "delivery": "email",
		}
	}
	httputil.WriteJSON(w, http.StatusCreated, response)
}

// HandleAdminChangeMemberRole serves
// PATCH /v1/admin/organizations/{org_id}/members/{membership_id}.
// Requires JWT + membership.grant + X-Admin-Reason.
// handleAdminChangeMemberRole is the legacy name for this operation.
func (h *Handler) HandleAdminChangeMemberRole(w http.ResponseWriter, r *http.Request) {
	if h.membershipQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	reason, ok := requireAdminReason(w, r)
	if !ok {
		return
	}
	ctx := r.Context()

	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return
	}
	membershipID, ok := httputil.UUIDPathParam(w, r, "membership_id")
	if !ok {
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"admin_membership.invalid_body",
			"cannot read request body: "+err.Error(), r,
		))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"admin_membership.empty_body", "request body is required", r,
		))
		return
	}

	var req adminChangeMemberRoleRequest
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"admin_membership.invalid_json",
			"request body is not valid JSON", r,
		))
		return
	}
	req.Role = strings.TrimSpace(req.Role)
	if req.Role == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"admin_membership.invalid_role", "role is required", r,
			map[string]any{"field": "role", "allowed": MembershipRoleList()},
		))
		return
	}
	if !validMembershipRoles[req.Role] {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"admin_membership.invalid_role",
			"role must be one of: organizer, agent, platform_operator, external_ticketing_operator, platform_superadmin, network_operator, org_admin",
			r,
			map[string]any{"field": "role", "allowed": MembershipRoleList()},
		))
		return
	}

	caller, ok := membershipCallerKind(w, r)
	if !ok || !checkMembershipRole(w, r, caller, req.Role, true, "admin_membership") ||
		!h.requireMembershipAuthority(w, r, caller, orgID, "membership.grant") ||
		!h.requireOwnerManagedRow(w, r, caller, membershipID, orgID) {
		return
	}

	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	q := gen.New(tx)

	updateFailed := func(err error) {
		h.logger.Error("admin_membership: change role failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"admin_membership.update_failed", "failed to change member role", r,
		))
	}
	// Changing an owner to another role takes an owner away: serialise it with
	// every other owner removal and count the rest under the lock (U-4). The
	// lock is the first statement, so the role read below is the current one.
	if err := q.LockOrgOwners(ctx, orgID); err != nil {
		updateFailed(err)
		return
	}
	current, curErr := q.GetMembershipByID(ctx, membershipID, orgID)
	if curErr != nil && !errors.Is(curErr, pgx.ErrNoRows) {
		updateFailed(curErr)
		return
	}
	if curErr == nil && current.Status == "active" && current.Role == ownerRole && req.Role != ownerRole {
		last, err := lastOwnerAfterRemoval(ctx, q, orgID, current.UserID)
		if err != nil {
			updateFailed(err)
			return
		}
		if last {
			writeLastOwnerRefused(w, r)
			return
		}
	}

	updated, err := q.ChangeMembershipRole(ctx, membershipID, orgID, req.Role)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
				"admin_membership.not_found",
				"no active membership matches this id within the organization", r,
			))
			return
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
			httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
				"admin_membership.duplicate",
				"user already holds the requested role in this organization", r,
			))
			return
		}
		updateFailed(err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		updateFailed(err)
		return
	}

	h.writeAdminMembershipAudit(r, "v1.admin.membership.update", updated.ID.String(), reason, map[string]any{
		"org_id":   updated.OrgID.String(),
		"user_id":  updated.UserID.String(),
		"new_role": updated.Role,
	})

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"membership": membershipResponse{
			ID:       updated.ID.String(),
			UserID:   updated.UserID.String(),
			OrgID:    updated.OrgID.String(),
			Role:     updated.Role,
			Status:   updated.Status,
			JoinedAt: updated.JoinedAt.UTC().Format(time.RFC3339),
		},
	})
}

// HandleAdminDeactivateMember serves
// DELETE /v1/admin/organizations/{org_id}/members/{membership_id}.
// Soft-removes the membership (status='revoked'). Requires JWT +
// membership.revoke + X-Admin-Reason.
// handleAdminDeactivateMember is the legacy name for this operation.
func (h *Handler) HandleAdminDeactivateMember(w http.ResponseWriter, r *http.Request) {
	if h.membershipQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	reason, ok := requireAdminReason(w, r)
	if !ok {
		return
	}
	ctx := r.Context()

	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return
	}
	membershipID, ok := httputil.UUIDPathParam(w, r, "membership_id")
	if !ok {
		return
	}

	caller, ok := membershipCallerKind(w, r)
	if !ok || !h.requireMembershipAuthority(w, r, caller, orgID, "membership.revoke") ||
		!h.requireOwnerManagedRow(w, r, caller, membershipID, orgID) {
		return
	}

	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	q := gen.New(tx)

	deleteFailed := func(err error) {
		h.logger.Error("admin_membership: deactivate failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"admin_membership.delete_failed", "failed to deactivate member", r,
		))
	}
	// First statement: the owner lock (U-4). Taking it for every row is cheap
	// and spares a read of the role before the lock.
	if err := q.LockOrgOwners(ctx, orgID); err != nil {
		deleteFailed(err)
		return
	}
	deactivated, err := q.DeactivateMembership(ctx, membershipID, orgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
				"admin_membership.not_found",
				"no active membership matches this id within the organization", r,
			))
			return
		}
		deleteFailed(err)
		return
	}
	if deactivated.Role == ownerRole {
		last, err := lastOwnerAfterRemoval(ctx, q, orgID, deactivated.UserID)
		if err != nil {
			deleteFailed(err)
			return
		}
		if last {
			writeLastOwnerRefused(w, r) // the deferred rollback restores the row
			return
		}
	}
	// A removed member keeps no pending bot invitation code (unless another
	// active membership in this organization remains).
	if _, err := q.RevokePendingBotInvitationsOfFormerMember(ctx, deactivated.UserID, orgID); err != nil {
		deleteFailed(err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		deleteFailed(err)
		return
	}

	h.writeAdminMembershipAudit(r, "v1.admin.membership.deactivate", deactivated.ID.String(), reason, map[string]any{
		"org_id":  deactivated.OrgID.String(),
		"user_id": deactivated.UserID.String(),
		"role":    deactivated.Role,
	})

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"membership": membershipResponse{
			ID:       deactivated.ID.String(),
			UserID:   deactivated.UserID.String(),
			OrgID:    deactivated.OrgID.String(),
			Role:     deactivated.Role,
			Status:   deactivated.Status,
			JoinedAt: deactivated.JoinedAt.UTC().Format(time.RFC3339),
		},
		"deactivated": true,
	})
}

// writeAdminMembershipAudit emits a single audit event for an admin-membership
// write. The current revisions of the spec do not require atomic in-tx audit
// for membership writes; this fire-and-forget helper logs failures but does
// not abort the response. If a future revision requires atomicity, switch to
// the WriteTx pattern used by HandleAdminArchiveOrg.
func (h *Handler) writeAdminMembershipAudit(r *http.Request, action, resourceID, reason string, extra map[string]any) {
	if h.audit == nil {
		return
	}
	actor, _ := auth.ActorFromContext(r.Context())
	metadata := map[string]any{"reason": reason}
	for k, v := range extra {
		metadata[k] = v
	}
	ev := audit.Event{
		OccurredAt:   time.Now().UTC(),
		ActorType:    "user",
		ActorID:      actor.ID,
		Action:       action,
		ResourceType: "membership",
		ResourceID:   resourceID,
		RequestID:    logging.RequestID(r.Context()),
		TraceID:      logging.TraceID(r.Context()),
		IP:           httputil.ExtractClientIP(r),
		Metadata:     metadata,
	}
	if err := h.audit.Write(r.Context(), ev); err != nil {
		h.logger.Warn("admin_membership: audit write failed",
			slog.String("action", action),
			slog.Any("error", err),
		)
	}
}
