package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ambra-media/ambra/internal/pkg/guid"
)

// SimklConfig is private account data. It must never be included in user DTOs.
type SimklConfig struct {
	ClientID         string
	ClientSecret     string
	AccessToken      string
	RefreshToken     string
	TokenExpiresAt   int64
	ScrobblePlayback bool
	SyncWatched      bool
}

// WeTrakrConfig is private account data. It must never be included in user DTOs.
type WeTrakrConfig struct {
	ClientID         string
	AccessToken      string
	RefreshToken     string
	TokenExpiresAt   int64
	ScrobblePlayback bool
	SyncWatched      bool
}

func (r *UserRepo) GetUserSimklConfig(ctx context.Context, userID string) (*SimklConfig, error) {
	uid := guid.Normalize(userID)
	if uid == "" {
		return nil, nil
	}
	var c SimklConfig
	err := r.store.Reader.QueryRowContext(ctx, `
		SELECT s.client_id, s.client_secret, s.access_token, s.refresh_token, s.token_expires_at,
		       s.scrobble_playback, s.sync_watched
		FROM user_simkl s JOIN users u ON u.id = s.user_id
		WHERE s.user_id = ? AND u.is_disabled = 0`,
		uid,
	).Scan(&c.ClientID, &c.ClientSecret, &c.AccessToken, &c.RefreshToken, &c.TokenExpiresAt, &c.ScrobblePlayback, &c.SyncWatched)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &c, err
}

func (r *UserRepo) SaveUserSimklConfig(ctx context.Context, userID string, c SimklConfig) error {
	uid := guid.Normalize(userID)
	if uid == "" {
		return errors.New("user id is required")
	}
	_, err := r.store.Writer.ExecContext(ctx, `
		INSERT INTO user_simkl (user_id, client_id, client_secret, access_token, refresh_token, token_expires_at, scrobble_playback, sync_watched, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id) DO UPDATE SET
			client_id = excluded.client_id,
			client_secret = excluded.client_secret,
			access_token = excluded.access_token,
			refresh_token = excluded.refresh_token,
			token_expires_at = excluded.token_expires_at,
			scrobble_playback = excluded.scrobble_playback,
			sync_watched = excluded.sync_watched,
			updated_at = excluded.updated_at`,
		uid, c.ClientID, c.ClientSecret, c.AccessToken, c.RefreshToken, c.TokenExpiresAt, c.ScrobblePlayback, c.SyncWatched, time.Now().Unix())
	return err
}

func (r *UserRepo) DeleteUserSimklConfig(ctx context.Context, userID string) error {
	uid := guid.Normalize(userID)
	if uid == "" {
		return nil
	}
	_, err := r.store.Writer.ExecContext(ctx, `DELETE FROM user_simkl WHERE user_id = ?`, uid)
	return err
}

// UpdateUserSimklTokens atomically updates only the OAuth token columns when the
// binding still belongs to the same (user_id, client_id, refresh_token). It never
// resurrects a deleted binding or overwrites concurrent preference updates.
func (r *UserRepo) UpdateUserSimklTokens(ctx context.Context, userID, clientID, expectedRefreshToken, newAccessToken, newRefreshToken string, tokenExpiresAt int64) (bool, error) {
	uid := guid.Normalize(userID)
	if uid == "" || clientID == "" || expectedRefreshToken == "" || newAccessToken == "" {
		return false, nil
	}
	res, err := r.store.Writer.ExecContext(ctx, `
		UPDATE user_simkl
		SET access_token = ?, refresh_token = ?, token_expires_at = ?, updated_at = ?
		WHERE user_id = ? AND client_id = ? AND refresh_token = ?`,
		newAccessToken, newRefreshToken, tokenExpiresAt, time.Now().Unix(),
		uid, clientID, expectedRefreshToken,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (r *UserRepo) GetUserWeTrakrConfig(ctx context.Context, userID string) (*WeTrakrConfig, error) {
	uid := guid.Normalize(userID)
	if uid == "" {
		return nil, nil
	}
	var c WeTrakrConfig
	err := r.store.Reader.QueryRowContext(ctx, `
		SELECT w.client_id, w.access_token, w.refresh_token, w.token_expires_at,
		       w.scrobble_playback, w.sync_watched
		FROM user_wetrakr w JOIN users u ON u.id = w.user_id
		WHERE w.user_id = ? AND u.is_disabled = 0`,
		uid,
	).Scan(&c.ClientID, &c.AccessToken, &c.RefreshToken, &c.TokenExpiresAt, &c.ScrobblePlayback, &c.SyncWatched)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &c, err
}

func (r *UserRepo) SaveUserWeTrakrConfig(ctx context.Context, userID string, c WeTrakrConfig) error {
	uid := guid.Normalize(userID)
	if uid == "" {
		return errors.New("user id is required")
	}
	_, err := r.store.Writer.ExecContext(ctx, `
		INSERT INTO user_wetrakr (user_id, client_id, access_token, refresh_token, token_expires_at, scrobble_playback, sync_watched, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id) DO UPDATE SET
			client_id = excluded.client_id,
			access_token = excluded.access_token,
			refresh_token = excluded.refresh_token,
			token_expires_at = excluded.token_expires_at,
			scrobble_playback = excluded.scrobble_playback,
			sync_watched = excluded.sync_watched,
			updated_at = excluded.updated_at`,
		uid, c.ClientID, c.AccessToken, c.RefreshToken, c.TokenExpiresAt, c.ScrobblePlayback, c.SyncWatched, time.Now().Unix())
	return err
}

func (r *UserRepo) DeleteUserWeTrakrConfig(ctx context.Context, userID string) error {
	uid := guid.Normalize(userID)
	if uid == "" {
		return nil
	}
	_, err := r.store.Writer.ExecContext(ctx, `DELETE FROM user_wetrakr WHERE user_id = ?`, uid)
	return err
}

// UpdateUserWeTrakrTokens atomically updates only the OAuth token columns when the
// binding still belongs to the same (user_id, client_id, refresh_token). It never
// resurrects a deleted binding or overwrites concurrent preference updates.
func (r *UserRepo) UpdateUserWeTrakrTokens(ctx context.Context, userID, clientID, expectedRefreshToken, newAccessToken, newRefreshToken string, tokenExpiresAt int64) (bool, error) {
	uid := guid.Normalize(userID)
	if uid == "" || clientID == "" || expectedRefreshToken == "" || newAccessToken == "" {
		return false, nil
	}
	res, err := r.store.Writer.ExecContext(ctx, `
		UPDATE user_wetrakr
		SET access_token = ?, refresh_token = ?, token_expires_at = ?, updated_at = ?
		WHERE user_id = ? AND client_id = ? AND refresh_token = ?`,
		newAccessToken, newRefreshToken, tokenExpiresAt, time.Now().Unix(),
		uid, clientID, expectedRefreshToken,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
