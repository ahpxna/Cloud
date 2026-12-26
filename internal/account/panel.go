package account

import (
	"context"
	"errors"
	"net/http"

	"family-photo-cloud/internal/auth"

	"github.com/jackc/pgx/v5"
)

// ErrLastAdmin protects the only account that can open the admin panel.
var ErrLastAdmin = errors.New("the last admin cannot be changed")

// CheckPassword verifies the signed-in person's password for a sensitive
// action, under the same limits as signing in. It writes the refusal itself.
func (api *API) CheckPassword(w http.ResponseWriter, r *http.Request, principal auth.Principal, password string) bool {
	users, ok := api.repository.(interface {
		MFAUserByID(ctx context.Context, userID string) (User, error)
	})
	if !ok {
		accountProblem(w, http.StatusServiceUnavailable, "authentication_unavailable", "authentication is temporarily unavailable")
		return false
	}
	user, err := users.MFAUserByID(r.Context(), principal.UserID)
	if err != nil {
		accountProblem(w, http.StatusServiceUnavailable, "authentication_unavailable", "authentication is temporarily unavailable")
		return false
	}
	_, valid := api.verifyLoginPassword(w, r, user.Email, password)
	return valid
}

// Email finds an account's address for the operator actions, which use it.
func (r *AdminRepository) Email(ctx context.Context, userID string) (string, error) {
	var email string
	err := r.pool.QueryRow(ctx, `SELECT email FROM users WHERE id::text = $1`, userID).Scan(&email)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrAccountNotFound
	}
	return email, err
}

// SetRole makes an account an admin or a member.
func (r *AdminRepository) SetRole(ctx context.Context, email, role string) error {
	if role != "member" && role != "admin" {
		return errors.New("role must be member or admin")
	}
	return r.withAccount(ctx, email, func(tx pgx.Tx, userID, _ string) error {
		if role == "member" {
			if err := otherAdminTx(ctx, tx, userID); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE users SET role = $2, updated_at = now() WHERE id = $1::uuid`, userID, role)
		return err
	})
}

// DisableUnlessLastAdmin is Disable for the admin panel, which would lock
// everyone out of itself by disabling the last admin.
func (r *AdminRepository) DisableUnlessLastAdmin(ctx context.Context, email string) error {
	return r.withAccount(ctx, email, func(tx pgx.Tx, userID, state string) error {
		if state == "deleting" {
			return errors.New("account is being deleted")
		}
		if err := otherAdminTx(ctx, tx, userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET state = 'disabled', updated_at = now() WHERE id = $1::uuid`, userID); err != nil {
			return err
		}
		_, err := revokeAccountSessionsTx(ctx, tx, userID)
		return err
	})
}

// otherAdminTx fails when userID is the only active admin. Admin changes take
// turns, so two admins cannot remove each other at the same moment.
func otherAdminTx(ctx context.Context, tx pgx.Tx, userID string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7042026082403)`); err != nil {
		return err
	}
	var last bool
	if err := tx.QueryRow(ctx, `
        SELECT EXISTS (SELECT 1 FROM users WHERE id = $1::uuid AND role = 'admin' AND state = 'active')
           AND NOT EXISTS (SELECT 1 FROM users WHERE id <> $1::uuid AND role = 'admin' AND state = 'active')`,
		userID).Scan(&last); err != nil {
		return err
	}
	if last {
		return ErrLastAdmin
	}
	return nil
}

// SetQuota limits how many bytes a person may store; nil removes the limit.
func (r *AdminRepository) SetQuota(ctx context.Context, email string, bytes *int64) error {
	return r.withAccount(ctx, email, func(tx pgx.Tx, userID, _ string) error {
		_, err := tx.Exec(ctx, `UPDATE users SET quota_bytes = $2, updated_at = now() WHERE id = $1::uuid`, userID, bytes)
		return err
	})
}

// RevokeUploadKeys stops every iPhone shortcut of an account.
func (r *AdminRepository) RevokeUploadKeys(ctx context.Context, email string) error {
	return r.withAccount(ctx, email, func(tx pgx.Tx, userID, _ string) error {
		_, err := tx.Exec(ctx, `
            UPDATE device_upload_keys SET revoked_at = now()
            WHERE user_id = $1::uuid AND revoked_at IS NULL`, userID)
		return err
	})
}
