package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"regexp"
	"time"

	"github.com/zzzinho/squidward/internal/api"
)

var (
	ErrUnknownKey  = errors.New("unknown or revoked API key")
	ErrKeyNotFound = errors.New("API key not found")
	ErrInvalidName = errors.New("invalid caller name")
)

const (
	keyPrefix = "sqw_"
	// lastUsedInterval 은 읽기 요청마다 쓰기가 생기지 않게 하는 마지막 사용 시각의 갱신 간격.
	lastUsedInterval = time.Minute
)

// 이름은 로그, 화면, 세션의 안내에 그대로 표시.
var callerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)

// APIKey 는 호출자 키의 기록. 원문은 저장하지 않음. 빈 LastUsedAt, RevokedAt 은 값 없음.
type APIKey struct {
	ID     string
	Caller api.Caller
	// Hint 는 원문의 끝 4글자.
	Hint                             string
	CreatedAt, LastUsedAt, RevokedAt time.Time
}

// IssuedKey 의 Secret 은 다시 읽을 수 없는 원문. Existing 은 키나 작업이 이미 있던 이름.
type IssuedKey struct {
	APIKey
	Secret   string
	Existing bool
}

func hashKey(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// IssueKey 는 caller 의 키 하나를 추가. 기존 키는 그대로 유효.
func (s *Store) IssueKey(ctx context.Context, caller api.Caller) (IssuedKey, error) {
	if !callerName.MatchString(string(caller)) {
		return IssuedKey{}, ErrInvalidName
	}
	k := IssuedKey{APIKey: APIKey{ID: rand.Text(), Caller: caller}, Secret: keyPrefix + rand.Text()}
	k.Hint = k.Secret[len(k.Secret)-4:]
	err := s.tx(ctx, func(tx *sql.Tx, now time.Time) error {
		k.CreatedAt = now
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM keys WHERE caller = ?1) OR EXISTS (SELECT 1 FROM jobs WHERE caller = ?1)`, caller).
			Scan(&k.Existing); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO keys (id, caller, hash, hint, created_at) VALUES (?, ?, ?, ?, ?)`,
			k.ID, caller, hashKey(k.Secret), k.Hint, now.UnixNano())
		return err
	})
	if err != nil {
		return IssuedKey{}, err
	}
	return k, nil
}

// Authenticate 는 유효한 키의 주인. 없는 키와 폐기된 키는 같은 ErrUnknownKey.
// 모든 호출자 요청에서 돌기 때문에 sweep 을 거치지 않음.
func (s *Store) Authenticate(ctx context.Context, secret string) (api.Caller, error) {
	var id string
	var caller api.Caller
	var used sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT id, caller, last_used_at FROM keys WHERE hash = ? AND revoked_at IS NULL`, hashKey(secret)).
		Scan(&id, &caller, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrUnknownKey
	}
	if err != nil {
		return "", err
	}
	if now := s.opts.Now(); !used.Valid || now.Sub(fromNanos(used)) >= lastUsedInterval {
		if _, err := s.db.ExecContext(ctx, `UPDATE keys SET last_used_at = ? WHERE id = ?`, now.UnixNano(), id); err != nil {
			return "", err
		}
	}
	return caller, nil
}

// Keys 는 폐기된 것을 포함한 모든 키. 이름순, 같은 이름은 발급순.
func (s *Store) Keys(ctx context.Context) ([]APIKey, error) {
	var keys []APIKey
	err := s.tx(ctx, func(tx *sql.Tx, _ time.Time) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT id, caller, hint, created_at, last_used_at, revoked_at FROM keys ORDER BY caller, created_at, rowid`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k APIKey
			var created, used, revoked sql.NullInt64
			if err := rows.Scan(&k.ID, &k.Caller, &k.Hint, &created, &used, &revoked); err != nil {
				return err
			}
			k.CreatedAt, k.LastUsedAt, k.RevokedAt = fromNanos(created), fromNanos(used), fromNanos(revoked)
			keys = append(keys, k)
		}
		return rows.Err()
	})
	return keys, err
}

// RevokeKey 는 되돌릴 수 없는 폐기. 행은 기록으로 남고 등록된 작업은 그대로.
// 이미 폐기된 키는 ErrStateChanged.
func (s *Store) RevokeKey(ctx context.Context, id string) (api.Caller, error) {
	var caller api.Caller
	err := s.tx(ctx, func(tx *sql.Tx, now time.Time) error {
		err := tx.QueryRowContext(ctx, `UPDATE keys SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL RETURNING caller`,
			now.UnixNano(), id).Scan(&caller)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var one int
		err = tx.QueryRowContext(ctx, `SELECT 1 FROM keys WHERE id = ?`, id).Scan(&one)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrKeyNotFound
		case err != nil:
			return err
		}
		return ErrStateChanged
	})
	if err != nil {
		return "", err
	}
	return caller, nil
}
