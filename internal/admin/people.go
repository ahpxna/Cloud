package admin

import (
	"crypto/rand"
	"errors"
	"math/big"
	"net/http"
	"strings"

	"family-photo-cloud/internal/account"

	"github.com/jackc/pgx/v5/pgconn"
)

type usage struct {
	name  string
	files int64
	bytes int64
	keys  int64
	quota *int64
}

func (api *API) people(_ http.ResponseWriter, r request) (any, error) {
	accounts, err := api.People.ListUsers(r.Context())
	if err != nil {
		return nil, err
	}
	rows, err := api.Pool.Query(r.Context(), `
        SELECT person.id::text, COALESCE(person.display_name, ''), person.quota_bytes,
               count(asset.id), COALESCE(sum(asset.byte_size), 0),
               (SELECT count(*) FROM device_upload_keys AS key WHERE key.user_id = person.id AND key.revoked_at IS NULL)
        FROM users AS person LEFT JOIN assets AS asset ON asset.owner_id = person.id AND asset.deleted_at IS NULL
        GROUP BY person.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	used := map[string]usage{}
	for rows.Next() {
		var id string
		var u usage
		if err := rows.Scan(&id, &u.name, &u.quota, &u.files, &u.bytes, &u.keys); err != nil {
			return nil, err
		}
		used[id] = u
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	people := []map[string]any{}
	for _, person := range accounts {
		u := used[person.ID]
		people = append(people, map[string]any{
			"id": person.ID, "email": person.Email, "name": u.name, "role": person.Role, "state": person.State,
			"mfa": person.MFAEnabled, "devices": person.ActiveDevices, "upload_keys": u.keys,
			"photos": u.files, "bytes": u.bytes, "quota_bytes": u.quota,
			"created_at": person.CreatedAt, "me": person.ID == r.who.UserID,
		})
	}
	return map[string]any{"people": people}, nil
}

// newPassword is easy to read out and type: no letters that look alike.
func newPassword() (string, error) {
	const letters = "abcdefghjkmnpqrstuvwxyz23456789"
	var password strings.Builder
	for i := range 20 {
		if i > 0 && i%5 == 0 {
			password.WriteByte('-')
		}
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(letters))))
		if err != nil {
			return "", err
		}
		password.WriteByte(letters[n.Int64()])
	}
	return password.String(), nil
}

func (api *API) createPerson(_ http.ResponseWriter, r request) (any, error) {
	var body struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if err := r.decode(&body); err != nil {
		return nil, err
	}
	body.Email = strings.TrimSpace(body.Email)
	if !strings.Contains(body.Email, "@") || (body.Role != "member" && body.Role != "admin") {
		return nil, refuse(http.StatusBadRequest, "email_invalid", "enter a valid email address")
	}
	password, err := newPassword()
	if err != nil {
		return nil, err
	}
	hash, err := account.HashPassword(password)
	if err != nil {
		return nil, err
	}
	id, err := api.People.CreateUser(r.Context(), body.Email, hash, body.Role)
	var database *pgconn.PgError
	if errors.As(err, &database) && database.Code == "23505" {
		return nil, refuse(http.StatusConflict, "email_taken", "this email already has an account")
	}
	if err != nil {
		return nil, err
	}
	api.record(r.Context(), r.who, "person.create", map[string]any{"person": id, "role": body.Role})
	return map[string]any{"id": id, "password": password}, nil
}

func personProblem(err error) error {
	switch {
	case errors.Is(err, account.ErrLastAdmin):
		return refuse(http.StatusConflict, "last_admin", "this is the only admin")
	case errors.Is(err, account.ErrAccountNotFound):
		return refuse(http.StatusNotFound, "not_found", "there is no such account")
	}
	return err
}

func (api *API) setRole(_ http.ResponseWriter, r request) (any, error) {
	var body struct {
		Role string `json:"role"`
	}
	if err := r.decode(&body); err != nil {
		return nil, err
	}
	if body.Role != "member" && body.Role != "admin" {
		return nil, refuse(http.StatusBadRequest, "invalid_request", "unknown role")
	}
	return nil, api.changePerson(r, "person.role", map[string]any{"role": body.Role}, func(email string) error {
		return api.People.SetRole(r.Context(), email, body.Role)
	})
}

func (api *API) setQuota(_ http.ResponseWriter, r request) (any, error) {
	var body struct {
		Bytes *int64 `json:"bytes"`
	}
	if err := r.decode(&body); err != nil {
		return nil, err
	}
	if body.Bytes != nil && *body.Bytes < 0 {
		return nil, refuse(http.StatusBadRequest, "invalid_request", "invalid limit")
	}
	return nil, api.changePerson(r, "person.quota", map[string]any{"bytes": body.Bytes}, func(email string) error {
		return api.People.SetQuota(r.Context(), email, body.Bytes)
	})
}

func (api *API) personAction(_ http.ResponseWriter, r request) (any, error) {
	ctx := r.Context()
	var answer any
	actions := map[string]func(email string) error{
		"disable": func(email string) error { return api.People.DisableUnlessLastAdmin(ctx, email) },
		"enable":  func(email string) error { return api.People.Enable(ctx, email) },
		"sign-out": func(email string) error {
			_, err := api.People.RevokeSessions(ctx, email)
			return err
		},
		"remove-keys": func(email string) error { return api.People.RevokeUploadKeys(ctx, email) },
		"reset-mfa": func(email string) error {
			_, err := api.People.ResetMFA(ctx, email)
			return err
		},
		"reset-password": func(email string) error {
			password, err := newPassword()
			if err != nil {
				return err
			}
			hash, err := account.HashPassword(password)
			if err != nil {
				return err
			}
			if _, err := api.People.ResetPassword(ctx, email, hash); err != nil {
				return err
			}
			answer = map[string]any{"password": password}
			return nil
		},
	}
	name := r.PathValue("action")
	action, ok := actions[name]
	if !ok {
		return nil, refuse(http.StatusNotFound, "not_found", "unknown action")
	}
	err := api.changePerson(r, "person."+name, nil, action)
	return answer, err
}

func (api *API) changePerson(r request, name string, detail map[string]any, change func(email string) error) error {
	id := r.PathValue("id")
	email, err := api.People.Email(r.Context(), id)
	if err != nil {
		return personProblem(err)
	}
	if err := change(email); err != nil {
		return personProblem(err)
	}
	if detail == nil {
		detail = map[string]any{}
	}
	detail["person"] = id
	api.record(r.Context(), r.who, name, detail)
	return nil
}
