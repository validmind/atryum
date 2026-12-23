package store

import (
	"context"
	"database/sql"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/google/uuid"
)

// APIKey is a first-party credential that acts as one agent. Only the SHA-256
// of the token is stored (KeyHash); KeyPrefix is a short display handle.
type APIKey struct {
	ID         string
	AgentID    string
	CreatedBy  string // user id; empty when issued without a user (no-auth mode)
	Name       string
	KeyHash    string
	KeyPrefix  string
	CreatedAt  time.Time
	ExpiresAt  *time.Time
	LastUsedAt *time.Time
	RevokedAt  *time.Time
	RevokedBy  string
}

// Active reports whether the key itself is usable at time now (ignores the
// creator's disabled state, which ResolveActive checks via the users join).
func (k APIKey) Active(now time.Time) bool {
	if k.RevokedAt != nil {
		return false
	}
	if k.ExpiresAt != nil && !now.Before(*k.ExpiresAt) {
		return false
	}
	return true
}

// APIKeysRepo manages the api_keys table.
type APIKeysRepo struct {
	db *sql.DB
	sb sq.StatementBuilderType
}

func NewAPIKeysRepo(db *sql.DB) *APIKeysRepo {
	return NewAPIKeysRepoWithDialect(db, DialectSQLite)
}

func NewAPIKeysRepoWithDialect(db *sql.DB, dialect Dialect) *APIKeysRepo {
	return &APIKeysRepo{db: db, sb: statementBuilderForDialect(dialect)}
}

var apiKeyColumns = []string{
	"id", "agent_id", "created_by", "name", "key_hash", "key_prefix",
	"created_at", "expires_at", "last_used_at", "revoked_at", "revoked_by",
}

// Create persists a new key row. The caller has already generated the token
// and computed KeyHash/KeyPrefix (see internal/auth AgentKey helpers).
func (r *APIKeysRepo) Create(ctx context.Context, key APIKey) (APIKey, error) {
	if key.ID == "" {
		key.ID = uuid.NewString()
	}
	if key.CreatedAt.IsZero() {
		key.CreatedAt = time.Now().UTC()
	}
	query, args, err := r.sb.Insert("api_keys").
		Columns(apiKeyColumns...).
		Values(key.ID, key.AgentID, emptyToNil(key.CreatedBy), key.Name, key.KeyHash, key.KeyPrefix,
			key.CreatedAt, nullableTime(key.ExpiresAt), nil, nil, nil).
		ToSql()
	if err != nil {
		return APIKey{}, err
	}
	if _, err := r.db.ExecContext(ctx, query, args...); err != nil {
		return APIKey{}, err
	}
	return r.Get(ctx, key.ID)
}

func (r *APIKeysRepo) Get(ctx context.Context, id string) (APIKey, error) {
	query, args, err := r.sb.Select(apiKeyColumns...).From("api_keys").Where(sq.Eq{"id": id}).ToSql()
	if err != nil {
		return APIKey{}, err
	}
	return scanAPIKey(r.db.QueryRowContext(ctx, query, args...))
}

// ResolveActive looks up a key by token hash and returns it only if it is
// currently valid: not revoked, not expired, its creator (when set) is not
// disabled, and — for a creator who signs in to Atryum — its creator may still
// issue keys for the agent: an admin, or a member of the agent. That last
// check is what stops a key an admin issued on an agent they don't belong to
// once they are demoted to member, however the demotion happened (PATCH
// /users, an IdP login) and even if a cascade that revokes keys failed
// part-way.
//
// The role and membership check applies only to users Atryum's own login
// provisioned (UpsertLogin, which always sets last_login_at). An embedder that
// writes users rows itself (Agent Authority writes its people there with no
// role and no last_login_at, and manages membership on its side) is not
// subject to it, and agent_members is not read for its keys at all: an
// embedder's database role may have no privileges on that table, and
// PostgreSQL checks table privileges for every table a statement names, so the
// membership lookup is a separate statement run only when it applies. A
// creator with no users row is likewise unchanged.
//
// Any miss returns sql.ErrNoRows so callers cannot distinguish "unknown",
// "revoked" and "creator disabled" (deliberately, to avoid leaking state to
// unauthenticated callers).
func (r *APIKeysRepo) ResolveActive(ctx context.Context, keyHash string, now time.Time) (APIKey, error) {
	cols := make([]string, 0, len(apiKeyColumns)+1)
	for _, c := range apiKeyColumns {
		cols = append(cols, "k."+c)
	}
	// needsMembership: the creator signed in to Atryum and is not an admin.
	cols = append(cols, "CASE WHEN u.last_login_at IS NOT NULL AND u.role <> '"+UserRoleAdmin+"' THEN 1 ELSE 0 END")
	query, args, err := r.sb.Select(cols...).
		From("api_keys k").
		LeftJoin("users u ON u.id = k.created_by").
		Where(sq.Eq{"k.key_hash": keyHash}).
		Where("k.revoked_at IS NULL").
		Where("u.disabled_at IS NULL").
		ToSql()
	if err != nil {
		return APIKey{}, err
	}
	var needsMembership int
	key, err := scanAPIKeyWith(r.db.QueryRowContext(ctx, query, args...), &needsMembership)
	if err != nil {
		return APIKey{}, err
	}
	if !key.Active(now) {
		return APIKey{}, sql.ErrNoRows
	}
	if needsMembership == 1 {
		member, err := r.isAgentMember(ctx, key.AgentID, key.CreatedBy)
		if err != nil {
			return APIKey{}, err
		}
		if !member {
			return APIKey{}, sql.ErrNoRows
		}
	}
	return key, nil
}

func (r *APIKeysRepo) isAgentMember(ctx context.Context, agentID, userID string) (bool, error) {
	query, args, err := r.sb.Select("1").From("agent_members").
		Where(sq.Eq{"agent_id": agentID, "user_id": userID}).
		Limit(1).ToSql()
	if err != nil {
		return false, err
	}
	var one int
	switch err := r.db.QueryRowContext(ctx, query, args...).Scan(&one); err {
	case nil:
		return true, nil
	case sql.ErrNoRows:
		return false, nil
	default:
		return false, err
	}
}

// TouchLastUsed records a use of the key. Callers throttle this (the runtime
// middleware only writes when the previous value is older than a minute).
func (r *APIKeysRepo) TouchLastUsed(ctx context.Context, id string, at time.Time) error {
	query, args, err := r.sb.Update("api_keys").Set("last_used_at", at.UTC()).Where(sq.Eq{"id": id}).ToSql()
	if err != nil {
		return err
	}
	_, err = r.db.ExecContext(ctx, query, args...)
	return err
}

// ListByAgent returns every key (active and revoked) for an agent, newest first.
func (r *APIKeysRepo) ListByAgent(ctx context.Context, agentID string) ([]APIKey, error) {
	query, args, err := r.sb.Select(apiKeyColumns...).From("api_keys").
		Where(sq.Eq{"agent_id": agentID}).
		OrderBy("created_at DESC", "id ASC").ToSql()
	if err != nil {
		return nil, err
	}
	return r.list(ctx, query, args...)
}

// ListByCreator returns every key a user created, newest first.
func (r *APIKeysRepo) ListByCreator(ctx context.Context, userID string) ([]APIKey, error) {
	query, args, err := r.sb.Select(apiKeyColumns...).From("api_keys").
		Where(sq.Eq{"created_by": userID}).
		OrderBy("created_at DESC", "id ASC").ToSql()
	if err != nil {
		return nil, err
	}
	return r.list(ctx, query, args...)
}

// Revoke marks a key revoked. Revoking an already-revoked key is a no-op that
// still returns nil; an unknown id returns sql.ErrNoRows.
func (r *APIKeysRepo) Revoke(ctx context.Context, id, revokedBy string) error {
	if _, err := r.Get(ctx, id); err != nil {
		return err
	}
	query, args, err := r.sb.Update("api_keys").
		Set("revoked_at", time.Now().UTC()).
		Set("revoked_by", emptyToNil(revokedBy)).
		Where(sq.Eq{"id": id}).
		Where("revoked_at IS NULL").
		ToSql()
	if err != nil {
		return err
	}
	_, err = r.db.ExecContext(ctx, query, args...)
	return err
}

// RevokeByCreator revokes every active key a user created (cascade when the
// user is disabled). Returns the number of keys revoked.
func (r *APIKeysRepo) RevokeByCreator(ctx context.Context, userID, revokedBy string) (int64, error) {
	query, args, err := r.sb.Update("api_keys").
		Set("revoked_at", time.Now().UTC()).
		Set("revoked_by", emptyToNil(revokedBy)).
		Where(sq.Eq{"created_by": userID}).
		Where("revoked_at IS NULL").
		ToSql()
	if err != nil {
		return 0, err
	}
	res, err := r.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// RevokeByCreatorForAgent revokes a user's active keys on one agent (cascade
// when the user is removed from that agent).
func (r *APIKeysRepo) RevokeByCreatorForAgent(ctx context.Context, userID, agentID, revokedBy string) (int64, error) {
	query, args, err := r.sb.Update("api_keys").
		Set("revoked_at", time.Now().UTC()).
		Set("revoked_by", emptyToNil(revokedBy)).
		Where(sq.Eq{"created_by": userID, "agent_id": agentID}).
		Where("revoked_at IS NULL").
		ToSql()
	if err != nil {
		return 0, err
	}
	res, err := r.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func (r *APIKeysRepo) list(ctx context.Context, query string, args ...any) ([]APIKey, error) {
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIKey
	for rows.Next() {
		k, err := scanAPIKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func scanAPIKey(row interface{ Scan(dest ...any) error }) (APIKey, error) {
	return scanAPIKeyWith(row)
}

// scanAPIKeyWith scans the apiKeyColumns, then any extra columns into extra.
func scanAPIKeyWith(row interface{ Scan(dest ...any) error }, extra ...any) (APIKey, error) {
	var k APIKey
	var createdBy, revokedBy sql.NullString
	var expires, lastUsed, revoked sql.NullTime
	dest := append([]any{&k.ID, &k.AgentID, &createdBy, &k.Name, &k.KeyHash, &k.KeyPrefix,
		&k.CreatedAt, &expires, &lastUsed, &revoked, &revokedBy}, extra...)
	if err := row.Scan(dest...); err != nil {
		return APIKey{}, err
	}
	k.CreatedBy = createdBy.String
	k.RevokedBy = revokedBy.String
	if expires.Valid {
		t := expires.Time
		k.ExpiresAt = &t
	}
	if lastUsed.Valid {
		t := lastUsed.Time
		k.LastUsedAt = &t
	}
	if revoked.Valid {
		t := revoked.Time
		k.RevokedAt = &t
	}
	return k, nil
}

func nullableTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC()
}
