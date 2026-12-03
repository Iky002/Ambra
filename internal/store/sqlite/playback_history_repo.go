package sqlite

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

// PlaybackHistoryRecord represents a single completed playback session persisted for reporting.
type PlaybackHistoryRecord struct {
	ID              string `json:"Id"`
	UserID          string `json:"UserId"`
	UserName        string `json:"UserName"`
	ItemID          string `json:"ItemId"`
	ItemName        string `json:"ItemName"`
	ItemType        string `json:"ItemType"`
	PlayMethod      string `json:"PlayMethod"`
	ClientName      string `json:"ClientName"`
	DeviceName      string `json:"DeviceName"`
	RemoteIP        string `json:"RemoteIp"`
	DurationSeconds int64  `json:"DurationSeconds"`
	StartedAt       int64  `json:"StartedAt"`
	EndedAt         int64  `json:"EndedAt"`
}

// DailyPlaybackStat aggregates plays and watch duration for a single UTC calendar day.
type DailyPlaybackStat struct {
	Date            string `json:"Date"`
	Plays           int    `json:"Plays"`
	DurationSeconds int64  `json:"DurationSeconds"`
}

// UserPlaybackStat aggregates plays and watch duration for a user.
type UserPlaybackStat struct {
	UserId          string `json:"UserId"`
	UserName        string `json:"UserName"`
	Plays           int    `json:"Plays"`
	DurationSeconds int64  `json:"DurationSeconds"`
}

// ItemPlaybackStat aggregates plays and watch duration for a media item.
type ItemPlaybackStat struct {
	ItemId          string `json:"ItemId"`
	ItemName        string `json:"ItemName"`
	ItemType        string `json:"ItemType"`
	Plays           int    `json:"Plays"`
	DurationSeconds int64  `json:"DurationSeconds"`
}

// PlaybackReport summarizes playback history over a rolling window of days.
type PlaybackReport struct {
	Days                 int                 `json:"Days"`
	TotalPlays           int                 `json:"TotalPlays"`
	TotalDurationSeconds int64               `json:"TotalDurationSeconds"`
	Daily                []DailyPlaybackStat `json:"Daily"`
	TopUsers             []UserPlaybackStat  `json:"TopUsers"`
	TopItems             []ItemPlaybackStat  `json:"TopItems"`
	PlayMethods          map[string]int      `json:"PlayMethods"`
	Clients              map[string]int      `json:"Clients"`
}

// PlaybackHistoryRepo manages playback_history persistence and aggregated reporting queries.
type PlaybackHistoryRepo struct {
	store *Store
}

// NewPlaybackHistoryRepo creates a PlaybackHistoryRepo backed by store.
func NewPlaybackHistoryRepo(store *Store) *PlaybackHistoryRepo {
	return &PlaybackHistoryRepo{store: store}
}

// Record inserts a playback history entry.
func (r *PlaybackHistoryRepo) Record(ctx context.Context, rec PlaybackHistoryRecord) error {
	if r == nil || r.store == nil || r.store.Writer == nil {
		return errors.New("playback history store is nil")
	}
	if strings.TrimSpace(rec.ID) == "" {
		rec.ID = uuid.NewString()
	}
	if strings.TrimSpace(rec.PlayMethod) == "" {
		rec.PlayMethod = "DirectPlay"
	}
	if rec.DurationSeconds < 0 {
		rec.DurationSeconds = 0
	}
	if rec.EndedAt <= 0 {
		rec.EndedAt = time.Now().UTC().Unix()
	}
	if rec.StartedAt <= 0 {
		rec.StartedAt = rec.EndedAt - rec.DurationSeconds
		if rec.StartedAt < 0 {
			rec.StartedAt = 0
		}
	}
	_, err := r.store.Writer.ExecContext(ctx, `
		INSERT INTO playback_history (
			id, user_id, user_name, item_id, item_name, item_type,
			play_method, client_name, device_name, remote_ip,
			duration_seconds, started_at, ended_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		rec.ID, rec.UserID, rec.UserName, rec.ItemID, rec.ItemName, rec.ItemType,
		rec.PlayMethod, rec.ClientName, rec.DeviceName, rec.RemoteIP,
		rec.DurationSeconds, rec.StartedAt, rec.EndedAt,
	)
	return err
}

// GetReport returns aggregated playback statistics for the past `days` days (clamped to 1..365, default 30).
func (r *PlaybackHistoryRepo) GetReport(ctx context.Context, days int) (*PlaybackReport, error) {
	if r == nil || r.store == nil || r.store.Reader == nil {
		return nil, errors.New("playback history store is nil")
	}
	if days <= 0 {
		days = 30
	} else if days > 365 {
		days = 365
	}

	cutoff := time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour).Unix()

	rep := &PlaybackReport{
		Days:     days,
		Daily:    make([]DailyPlaybackStat, 0),
		TopUsers: make([]UserPlaybackStat, 0),
		TopItems: make([]ItemPlaybackStat, 0),
		PlayMethods: map[string]int{
			"DirectPlay":   0,
			"DirectStream": 0,
			"Transcode":    0,
		},
		Clients: make(map[string]int),
	}

	if err := r.store.Reader.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(duration_seconds), 0) FROM playback_history WHERE started_at >= ?`,
		cutoff,
	).Scan(&rep.TotalPlays, &rep.TotalDurationSeconds); err != nil {
		return nil, err
	}

	dailyRows, err := r.store.Reader.QueryContext(ctx, `
		SELECT strftime('%Y-%m-%d', started_at, 'unixepoch') AS day,
		       COUNT(*),
		       COALESCE(SUM(duration_seconds), 0)
		FROM playback_history
		WHERE started_at >= ?
		GROUP BY day
		ORDER BY day ASC
	`, cutoff)
	if err != nil {
		return nil, err
	}
	defer dailyRows.Close()
	for dailyRows.Next() {
		var d DailyPlaybackStat
		if err := dailyRows.Scan(&d.Date, &d.Plays, &d.DurationSeconds); err != nil {
			return nil, err
		}
		rep.Daily = append(rep.Daily, d)
	}
	if err := dailyRows.Err(); err != nil {
		return nil, err
	}

	userRows, err := r.store.Reader.QueryContext(ctx, `
		SELECT user_id,
		       COALESCE(MAX(NULLIF(user_name, '')), ''),
		       COUNT(*),
		       COALESCE(SUM(duration_seconds), 0)
		FROM playback_history
		WHERE started_at >= ?
		GROUP BY user_id
		ORDER BY COUNT(*) DESC, SUM(duration_seconds) DESC
		LIMIT 10
	`, cutoff)
	if err != nil {
		return nil, err
	}
	defer userRows.Close()
	for userRows.Next() {
		var u UserPlaybackStat
		if err := userRows.Scan(&u.UserId, &u.UserName, &u.Plays, &u.DurationSeconds); err != nil {
			return nil, err
		}
		rep.TopUsers = append(rep.TopUsers, u)
	}
	if err := userRows.Err(); err != nil {
		return nil, err
	}

	itemRows, err := r.store.Reader.QueryContext(ctx, `
		SELECT item_id,
		       COALESCE(MAX(NULLIF(item_name, '')), ''),
		       COALESCE(MAX(NULLIF(item_type, '')), ''),
		       COUNT(*),
		       COALESCE(SUM(duration_seconds), 0)
		FROM playback_history
		WHERE started_at >= ?
		GROUP BY item_id
		ORDER BY COUNT(*) DESC, SUM(duration_seconds) DESC
		LIMIT 10
	`, cutoff)
	if err != nil {
		return nil, err
	}
	defer itemRows.Close()
	for itemRows.Next() {
		var it ItemPlaybackStat
		if err := itemRows.Scan(&it.ItemId, &it.ItemName, &it.ItemType, &it.Plays, &it.DurationSeconds); err != nil {
			return nil, err
		}
		rep.TopItems = append(rep.TopItems, it)
	}
	if err := itemRows.Err(); err != nil {
		return nil, err
	}

	methodRows, err := r.store.Reader.QueryContext(ctx, `
		SELECT COALESCE(NULLIF(play_method, ''), 'DirectPlay'), COUNT(*)
		FROM playback_history
		WHERE started_at >= ?
		GROUP BY COALESCE(NULLIF(play_method, ''), 'DirectPlay')
	`, cutoff)
	if err != nil {
		return nil, err
	}
	defer methodRows.Close()
	for methodRows.Next() {
		var method string
		var cnt int
		if err := methodRows.Scan(&method, &cnt); err != nil {
			return nil, err
		}
		rep.PlayMethods[method] = cnt
	}
	if err := methodRows.Err(); err != nil {
		return nil, err
	}

	clientRows, err := r.store.Reader.QueryContext(ctx, `
		SELECT COALESCE(NULLIF(client_name, ''), 'Unknown'), COUNT(*)
		FROM playback_history
		WHERE started_at >= ?
		GROUP BY COALESCE(NULLIF(client_name, ''), 'Unknown')
	`, cutoff)
	if err != nil {
		return nil, err
	}
	defer clientRows.Close()
	for clientRows.Next() {
		var client string
		var cnt int
		if err := clientRows.Scan(&client, &cnt); err != nil {
			return nil, err
		}
		rep.Clients[client] = cnt
	}
	if err := clientRows.Err(); err != nil {
		return nil, err
	}

	return rep, nil
}
