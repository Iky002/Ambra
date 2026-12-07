package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ambra-media/ambra/internal/pkg/guid"
)

// MediaRequest status constants.
const (
	RequestStatusPending    = "pending"
	RequestStatusApproved   = "approved"
	RequestStatusProcessing = "processing"
	RequestStatusAvailable  = "available"
	RequestStatusDeclined   = "declined"
	RequestStatusFailed     = "failed"
)

// MediaRequest represents a user's request for a movie or TV series.
type MediaRequest struct {
	ID              string `json:"id"`
	UserID          string `json:"user_id"`
	Username        string `json:"username"`
	MediaType       string `json:"media_type"`
	Title           string `json:"title"`
	OriginalTitle   string `json:"original_title"`
	Year            int    `json:"year"`
	TMDBID          string `json:"tmdb_id"`
	TVDBID          string `json:"tvdb_id"`
	IMDbID          string `json:"imdb_id"`
	DoubanID        string `json:"douban_id"`
	PosterURL       string `json:"poster_url"`
	Overview        string `json:"overview"`
	Note            string `json:"note"`
	Status          string `json:"status"`
	DispatchTarget  string `json:"dispatch_target"`
	DispatchError   string `json:"dispatch_error"`
	ReviewedBy      string `json:"reviewed_by"`
	ReviewedAt      int64  `json:"reviewed_at"`
	AvailableItemID string `json:"available_item_id"`
	CreatedAt       int64  `json:"created_at"`
	UpdatedAt       int64  `json:"updated_at"`
}

// MediaRequestFilter controls filtering and pagination for ListMediaRequests.
type MediaRequestFilter struct {
	Status    string
	Statuses  []string
	UserID    string
	MediaType string
	Limit     int
	Offset    int
}

// MediaRequestSummary aggregates request counts by status.
type MediaRequestSummary struct {
	Pending    int `json:"pending"`
	Approved   int `json:"approved"`
	Processing int `json:"processing"`
	Available  int `json:"available"`
	Declined   int `json:"declined"`
	Failed     int `json:"failed"`
	Total      int `json:"total"`
}

var (
	mediaRequestsSchemaMu sync.Mutex
	mediaRequestsReadyDBs = make(map[*sql.DB]bool)
)

// EnsureMediaRequestsSchema applies migration 009_media_requests.sql if not yet applied on this Store.
func (s *Store) EnsureMediaRequestsSchema(ctx context.Context) error {
	if s == nil || s.Writer == nil {
		return errors.New("sqlite store is not initialized")
	}
	mediaRequestsSchemaMu.Lock()
	if mediaRequestsReadyDBs[s.Writer] {
		mediaRequestsSchemaMu.Unlock()
		return nil
	}
	defer mediaRequestsSchemaMu.Unlock()

	sqlBytes, err := migrationsFS.ReadFile("migrations/009_media_requests.sql")
	if err != nil {
		return fmt.Errorf("read migration 009: %w", err)
	}
	tx, err := s.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, string(sqlBytes)); err != nil {
		return fmt.Errorf("apply migration 009 media_requests: %w", err)
	}
	_, _ = tx.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (9, ?)`, time.Now().Unix())
	if err := tx.Commit(); err != nil {
		return err
	}
	mediaRequestsReadyDBs[s.Writer] = true
	return nil
}

// CreateMediaRequest inserts a new media request row.
func (s *Store) CreateMediaRequest(ctx context.Context, req *MediaRequest) error {
	if req == nil {
		return errors.New("media request is nil")
	}
	if err := s.EnsureMediaRequestsSchema(ctx); err != nil {
		return err
	}
	now := time.Now().Unix()
	if strings.TrimSpace(req.ID) == "" {
		req.ID = guid.New()
	} else {
		req.ID = guid.Normalize(req.ID)
	}
	req.UserID = guid.Normalize(req.UserID)
	req.MediaType = strings.ToLower(strings.TrimSpace(req.MediaType))
	if req.Status == "" {
		req.Status = RequestStatusPending
	}
	if req.CreatedAt == 0 {
		req.CreatedAt = now
	}
	if req.UpdatedAt == 0 {
		req.UpdatedAt = req.CreatedAt
	}

	_, err := s.Writer.ExecContext(ctx, `
		INSERT INTO media_requests (
			id, user_id, username, media_type, title, original_title, year,
			tmdb_id, tvdb_id, imdb_id, douban_id, poster_url, overview, note,
			status, dispatch_target, dispatch_error, reviewed_by, reviewed_at,
			available_item_id, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		req.ID, req.UserID, req.Username, req.MediaType, req.Title, req.OriginalTitle, req.Year,
		req.TMDBID, req.TVDBID, req.IMDbID, req.DoubanID, req.PosterURL, req.Overview, req.Note,
		req.Status, req.DispatchTarget, req.DispatchError, req.ReviewedBy, req.ReviewedAt,
		req.AvailableItemID, req.CreatedAt, req.UpdatedAt,
	)
	return err
}

const mediaRequestColumns = `
	id, user_id, username, media_type, title, original_title, year,
	tmdb_id, tvdb_id, imdb_id, douban_id, poster_url, overview, note,
	status, dispatch_target, dispatch_error, reviewed_by, reviewed_at,
	available_item_id, created_at, updated_at`

func scanMediaRequest(scanner interface{ Scan(dest ...any) error }) (MediaRequest, error) {
	var r MediaRequest
	err := scanner.Scan(
		&r.ID, &r.UserID, &r.Username, &r.MediaType, &r.Title, &r.OriginalTitle, &r.Year,
		&r.TMDBID, &r.TVDBID, &r.IMDbID, &r.DoubanID, &r.PosterURL, &r.Overview, &r.Note,
		&r.Status, &r.DispatchTarget, &r.DispatchError, &r.ReviewedBy, &r.ReviewedAt,
		&r.AvailableItemID, &r.CreatedAt, &r.UpdatedAt,
	)
	return r, err
}

// GetMediaRequest fetches a single media request by ID.
func (s *Store) GetMediaRequest(ctx context.Context, id string) (*MediaRequest, error) {
	if err := s.EnsureMediaRequestsSchema(ctx); err != nil {
		return nil, err
	}
	normID := guid.Normalize(id)
	if normID == "" {
		return nil, ErrNotFound
	}
	row := s.Reader.QueryRowContext(ctx, `SELECT `+mediaRequestColumns+` FROM media_requests WHERE id = ?`, normID)
	req, err := scanMediaRequest(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &req, nil
}

// ListMediaRequests queries media requests with optional filtering and pagination, ordered by created_at DESC.
func (s *Store) ListMediaRequests(ctx context.Context, filter MediaRequestFilter) ([]MediaRequest, int, error) {
	if err := s.EnsureMediaRequestsSchema(ctx); err != nil {
		return nil, 0, err
	}

	var conds []string
	var args []any

	if uid := guid.Normalize(filter.UserID); uid != "" {
		conds = append(conds, "user_id = ?")
		args = append(args, uid)
	}
	if mt := strings.ToLower(strings.TrimSpace(filter.MediaType)); mt != "" {
		conds = append(conds, "media_type = ?")
		args = append(args, mt)
	}
	if st := strings.ToLower(strings.TrimSpace(filter.Status)); st != "" {
		conds = append(conds, "status = ?")
		args = append(args, st)
	} else if len(filter.Statuses) > 0 {
		placeholders := make([]string, 0, len(filter.Statuses))
		for _, st := range filter.Statuses {
			sNorm := strings.ToLower(strings.TrimSpace(st))
			if sNorm != "" {
				placeholders = append(placeholders, "?")
				args = append(args, sNorm)
			}
		}
		if len(placeholders) > 0 {
			conds = append(conds, "status IN ("+strings.Join(placeholders, ",")+")")
		}
	}

	whereSQL := ""
	if len(conds) > 0 {
		whereSQL = " WHERE " + strings.Join(conds, " AND ")
	}

	var total int
	if err := s.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM media_requests`+whereSQL, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	query := `SELECT ` + mediaRequestColumns + ` FROM media_requests` + whereSQL + ` ORDER BY created_at DESC, id DESC`
	queryArgs := append([]any(nil), args...)
	if filter.Limit > 0 {
		query += ` LIMIT ? OFFSET ?`
		offset := filter.Offset
		if offset < 0 {
			offset = 0
		}
		queryArgs = append(queryArgs, filter.Limit, offset)
	}

	rows, err := s.Reader.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	out := make([]MediaRequest, 0)
	for rows.Next() {
		req, err := scanMediaRequest(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, req)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// UpdateMediaRequest updates mutable fields of an existing media request.
func (s *Store) UpdateMediaRequest(ctx context.Context, req *MediaRequest) error {
	if req == nil {
		return errors.New("media request is nil")
	}
	if err := s.EnsureMediaRequestsSchema(ctx); err != nil {
		return err
	}
	normID := guid.Normalize(req.ID)
	if normID == "" {
		return ErrNotFound
	}
	req.ID = normID
	req.UpdatedAt = time.Now().Unix()

	res, err := s.Writer.ExecContext(ctx, `
		UPDATE media_requests
		SET title = ?, original_title = ?, year = ?,
		    tmdb_id = ?, tvdb_id = ?, imdb_id = ?, douban_id = ?,
		    poster_url = ?, overview = ?, note = ?,
		    status = ?, dispatch_target = ?, dispatch_error = ?,
		    reviewed_by = ?, reviewed_at = ?, available_item_id = ?,
		    updated_at = ?
		WHERE id = ?`,
		req.Title, req.OriginalTitle, req.Year,
		req.TMDBID, req.TVDBID, req.IMDbID, req.DoubanID,
		req.PosterURL, req.Overview, req.Note,
		req.Status, req.DispatchTarget, req.DispatchError,
		req.ReviewedBy, req.ReviewedAt, req.AvailableItemID,
		req.UpdatedAt, req.ID,
	)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateMediaRequestIfStatus atomically updates mutable fields of an existing media request
// only if its current status is in allowedStatuses. Returns (true, nil) when updated, or
// (false, nil) when no matching row was in an allowed status.
func (s *Store) UpdateMediaRequestIfStatus(ctx context.Context, req *MediaRequest, allowedStatuses []string) (bool, error) {
	if req == nil {
		return false, errors.New("media request is nil")
	}
	if err := s.EnsureMediaRequestsSchema(ctx); err != nil {
		return false, err
	}
	normID := guid.Normalize(req.ID)
	if normID == "" {
		return false, nil
	}
	placeholders := make([]string, 0, len(allowedStatuses))
	statusArgs := make([]any, 0, len(allowedStatuses))
	for _, st := range allowedStatuses {
		if norm := strings.ToLower(strings.TrimSpace(st)); norm != "" {
			placeholders = append(placeholders, "?")
			statusArgs = append(statusArgs, norm)
		}
	}
	if len(placeholders) == 0 {
		return false, nil
	}

	req.ID = normID
	req.UpdatedAt = time.Now().Unix()

	args := make([]any, 0, 18+len(statusArgs))
	args = append(args,
		req.Title, req.OriginalTitle, req.Year,
		req.TMDBID, req.TVDBID, req.IMDbID, req.DoubanID,
		req.PosterURL, req.Overview, req.Note,
		req.Status, req.DispatchTarget, req.DispatchError,
		req.ReviewedBy, req.ReviewedAt, req.AvailableItemID,
		req.UpdatedAt, req.ID,
	)
	args = append(args, statusArgs...)

	res, err := s.Writer.ExecContext(ctx, `
		UPDATE media_requests
		SET title = ?, original_title = ?, year = ?,
		    tmdb_id = ?, tvdb_id = ?, imdb_id = ?, douban_id = ?,
		    poster_url = ?, overview = ?, note = ?,
		    status = ?, dispatch_target = ?, dispatch_error = ?,
		    reviewed_by = ?, reviewed_at = ?, available_item_id = ?,
		    updated_at = ?
		WHERE id = ? AND status IN (`+strings.Join(placeholders, ",")+`)`,
		args...,
	)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// DeleteMediaRequest removes a media request by ID.
func (s *Store) DeleteMediaRequest(ctx context.Context, id string) error {
	if err := s.EnsureMediaRequestsSchema(ctx); err != nil {
		return err
	}
	normID := guid.Normalize(id)
	if normID == "" {
		return ErrNotFound
	}
	res, err := s.Writer.ExecContext(ctx, `DELETE FROM media_requests WHERE id = ?`, normID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// DeletePendingMediaRequest atomically deletes a media request only if it belongs to userID
// and is still in the 'pending' status.
func (s *Store) DeletePendingMediaRequest(ctx context.Context, id, userID string) (bool, error) {
	if err := s.EnsureMediaRequestsSchema(ctx); err != nil {
		return false, err
	}
	normID := guid.Normalize(id)
	normUID := guid.Normalize(userID)
	if normID == "" || normUID == "" {
		return false, nil
	}
	res, err := s.Writer.ExecContext(
		ctx,
		`DELETE FROM media_requests WHERE id = ? AND user_id = ? AND status = ?`,
		normID, normUID, RequestStatusPending,
	)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// FindActiveDuplicateRequest searches for an existing pending/approved/processing request
// matching the given media type and any provided external ID or normalized title+year.
func (s *Store) FindActiveDuplicateRequest(
	ctx context.Context,
	mediaType, tmdbID, tvdbID, imdbID, doubanID, title string,
	year int,
) (*MediaRequest, error) {
	if err := s.EnsureMediaRequestsSchema(ctx); err != nil {
		return nil, err
	}
	mt := strings.ToLower(strings.TrimSpace(mediaType))
	tmdbID = strings.TrimSpace(tmdbID)
	tvdbID = strings.TrimSpace(tvdbID)
	imdbID = strings.TrimSpace(imdbID)
	doubanID = strings.TrimSpace(doubanID)
	title = strings.TrimSpace(title)

	var matchConds []string
	var args []any
	args = append(args, mt)

	if tmdbID != "" {
		matchConds = append(matchConds, "tmdb_id = ?")
		args = append(args, tmdbID)
	}
	if tvdbID != "" {
		matchConds = append(matchConds, "tvdb_id = ?")
		args = append(args, tvdbID)
	}
	if imdbID != "" {
		matchConds = append(matchConds, "LOWER(imdb_id) = LOWER(?)")
		args = append(args, imdbID)
	}
	if doubanID != "" {
		matchConds = append(matchConds, "douban_id = ?")
		args = append(args, doubanID)
	}
	if title != "" {
		if year > 0 {
			matchConds = append(matchConds, "(LOWER(TRIM(title)) = LOWER(TRIM(?)) AND (year = ? OR year = 0))")
			args = append(args, title, year)
		} else {
			matchConds = append(matchConds, "LOWER(TRIM(title)) = LOWER(TRIM(?))")
			args = append(args, title)
		}
	}
	if len(matchConds) == 0 {
		return nil, nil
	}

	query := `SELECT ` + mediaRequestColumns + ` FROM media_requests
		WHERE media_type = ?
		  AND status IN ('pending', 'approved', 'processing')
		  AND (` + strings.Join(matchConds, " OR ") + `)
		ORDER BY created_at DESC
		LIMIT 1`

	row := s.Reader.QueryRowContext(ctx, query, args...)
	req, err := scanMediaRequest(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &req, nil
}

// CountMediaRequestsByStatus returns per-status counts (optionally scoped to a single userID).
func (s *Store) CountMediaRequestsByStatus(ctx context.Context, userID string) (MediaRequestSummary, error) {
	var summary MediaRequestSummary
	if err := s.EnsureMediaRequestsSchema(ctx); err != nil {
		return summary, err
	}
	var (
		rows *sql.Rows
		err  error
	)
	if uid := guid.Normalize(userID); uid != "" {
		rows, err = s.Reader.QueryContext(ctx, `SELECT status, COUNT(*) FROM media_requests WHERE user_id = ? GROUP BY status`, uid)
	} else {
		rows, err = s.Reader.QueryContext(ctx, `SELECT status, COUNT(*) FROM media_requests GROUP BY status`)
	}
	if err != nil {
		return summary, err
	}
	defer rows.Close()

	for rows.Next() {
		var status string
		var cnt int
		if err := rows.Scan(&status, &cnt); err != nil {
			return summary, err
		}
		switch strings.ToLower(strings.TrimSpace(status)) {
		case RequestStatusPending:
			summary.Pending += cnt
		case RequestStatusApproved:
			summary.Approved += cnt
		case RequestStatusProcessing:
			summary.Processing += cnt
		case RequestStatusAvailable:
			summary.Available += cnt
		case RequestStatusDeclined:
			summary.Declined += cnt
		case RequestStatusFailed:
			summary.Failed += cnt
		}
		summary.Total += cnt
	}
	return summary, rows.Err()
}

// PurgeMediaRequestsByUser deletes all media requests created by userID.
func (s *Store) PurgeMediaRequestsByUser(ctx context.Context, userID string) (int64, error) {
	if err := s.EnsureMediaRequestsSchema(ctx); err != nil {
		return 0, err
	}
	uid := guid.Normalize(userID)
	if uid == "" {
		return 0, nil
	}
	res, err := s.Writer.ExecContext(ctx, `DELETE FROM media_requests WHERE user_id = ?`, uid)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
