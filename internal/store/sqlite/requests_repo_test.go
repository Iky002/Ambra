package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
)

func openTestRequestsStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "requests.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestMediaRequestsCRUDAndJSONTags(t *testing.T) {
	ctx := context.Background()
	st := openTestRequestsStore(t)

	if err := st.CreateMediaRequest(ctx, nil); err == nil {
		t.Fatal("expected error for nil request")
	}

	req := &MediaRequest{
		UserID:        "user-1",
		Username:      "alice",
		MediaType:     "Movie",
		Title:         "Inception",
		OriginalTitle: "Inception",
		Year:          2010,
		TMDBID:        "27205",
		IMDbID:        "tt1375666",
		DoubanID:      "3541415",
		PosterURL:     "https://img.example/inception.jpg",
		Overview:      "Dream within a dream",
		Note:          "4K please",
	}
	if err := st.CreateMediaRequest(ctx, req); err != nil {
		t.Fatalf("CreateMediaRequest failed: %v", err)
	}
	if req.ID == "" || req.Status != RequestStatusPending || req.MediaType != "movie" {
		t.Fatalf("unexpected created request: %+v", req)
	}

	// Verify exact snake_case JSON tags
	rawJSON, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal MediaRequest: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(rawJSON, &m); err != nil {
		t.Fatalf("unmarshal MediaRequest: %v", err)
	}
	wantKeys := []string{
		"id", "user_id", "username", "media_type", "title", "original_title",
		"year", "tmdb_id", "tvdb_id", "imdb_id", "douban_id", "poster_url",
		"overview", "note", "status", "dispatch_target", "dispatch_error",
		"reviewed_by", "reviewed_at", "available_item_id", "created_at", "updated_at",
	}
	for _, k := range wantKeys {
		if _, ok := m[k]; !ok {
			t.Fatalf("missing expected JSON key %q in %s", k, string(rawJSON))
		}
	}

	got, err := st.GetMediaRequest(ctx, req.ID)
	if err != nil {
		t.Fatalf("GetMediaRequest failed: %v", err)
	}
	if got.Title != "Inception" || got.TMDBID != "27205" || got.Note != "4K please" {
		t.Fatalf("unexpected fetched request: %+v", got)
	}

	// Not found checks
	if _, err := st.GetMediaRequest(ctx, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for empty id, got %v", err)
	}
	if _, err := st.GetMediaRequest(ctx, "nonexistent"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing id, got %v", err)
	}

	// Update
	got.Status = RequestStatusProcessing
	got.DispatchTarget = "radarr"
	got.ReviewedBy = "admin"
	got.ReviewedAt = 1700000000
	if err := st.UpdateMediaRequest(ctx, got); err != nil {
		t.Fatalf("UpdateMediaRequest failed: %v", err)
	}
	updated, err := st.GetMediaRequest(ctx, req.ID)
	if err != nil {
		t.Fatalf("GetMediaRequest after update: %v", err)
	}
	if updated.Status != RequestStatusProcessing || updated.DispatchTarget != "radarr" || updated.ReviewedBy != "admin" {
		t.Fatalf("unexpected updated request: %+v", updated)
	}

	if err := st.UpdateMediaRequest(ctx, nil); err == nil {
		t.Fatal("expected error for nil update")
	}
	if err := st.UpdateMediaRequest(ctx, &MediaRequest{ID: ""}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for empty update id, got %v", err)
	}
	if err := st.UpdateMediaRequest(ctx, &MediaRequest{ID: "missing-id"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown update id, got %v", err)
	}

	// Delete
	if err := st.DeleteMediaRequest(ctx, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for empty delete id, got %v", err)
	}
	if err := st.DeleteMediaRequest(ctx, "missing-id"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown delete id, got %v", err)
	}
	if err := st.DeleteMediaRequest(ctx, req.ID); err != nil {
		t.Fatalf("DeleteMediaRequest failed: %v", err)
	}
	if _, err := st.GetMediaRequest(ctx, req.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestMediaRequestsListDuplicatesCountsAndPurge(t *testing.T) {
	ctx := context.Background()
	st := openTestRequestsStore(t)

	fixtures := []*MediaRequest{
		{ID: "r1", UserID: "u1", Username: "alice", MediaType: "movie", Title: "Dune", Year: 2021, TMDBID: "438631", Status: RequestStatusPending, CreatedAt: 100},
		{ID: "r2", UserID: "u1", Username: "alice", MediaType: "tv", Title: "Severance", Year: 2022, TVDBID: "371980", Status: RequestStatusApproved, CreatedAt: 200},
		{ID: "r3", UserID: "u2", Username: "bob", MediaType: "movie", Title: "Arrival", Year: 2016, IMDbID: "tt2543164", Status: RequestStatusProcessing, CreatedAt: 300},
		{ID: "r4", UserID: "u2", Username: "bob", MediaType: "tv", Title: "Dark", Year: 2017, DoubanID: "26761416", Status: RequestStatusAvailable, CreatedAt: 400},
		{ID: "r5", UserID: "u2", Username: "bob", MediaType: "movie", Title: "Tenet", Year: 2020, Status: RequestStatusDeclined, CreatedAt: 500},
		{ID: "r6", UserID: "u2", Username: "bob", MediaType: "movie", Title: "Interstellar", Year: 2014, Status: RequestStatusFailed, CreatedAt: 600},
	}
	for _, f := range fixtures {
		if err := st.CreateMediaRequest(ctx, f); err != nil {
			t.Fatalf("seed %s: %v", f.ID, err)
		}
	}

	// List all with pagination
	items, total, err := st.ListMediaRequests(ctx, MediaRequestFilter{Limit: 2, Offset: 1})
	if err != nil {
		t.Fatalf("ListMediaRequests failed: %v", err)
	}
	if total != 6 || len(items) != 2 || items[0].ID != "r5" || items[1].ID != "r4" {
		t.Fatalf("unexpected paged list: total=%d items=%+v", total, items)
	}

	// Filter by user, media_type, statuses
	items, total, err = st.ListMediaRequests(ctx, MediaRequestFilter{
		UserID:    "u1",
		MediaType: "tv",
		Statuses:  []string{RequestStatusPending, RequestStatusApproved},
	})
	if err != nil || total != 1 || len(items) != 1 || items[0].ID != "r2" {
		t.Fatalf("unexpected filtered list: total=%d len=%d err=%v", total, len(items), err)
	}

	// Filter by single status
	items, total, err = st.ListMediaRequests(ctx, MediaRequestFilter{Status: RequestStatusPending})
	if err != nil || total != 1 || items[0].ID != "r1" {
		t.Fatalf("unexpected status filter: total=%d err=%v", total, err)
	}

	// Duplicate detection
	if dup, err := st.FindActiveDuplicateRequest(ctx, "movie", "438631", "", "", "", "", 0); err != nil || dup == nil || dup.ID != "r1" {
		t.Fatalf("expected duplicate by tmdb_id, got dup=%+v err=%v", dup, err)
	}
	if dup, err := st.FindActiveDuplicateRequest(ctx, "tv", "", "371980", "", "", "", 0); err != nil || dup == nil || dup.ID != "r2" {
		t.Fatalf("expected duplicate by tvdb_id, got dup=%+v err=%v", dup, err)
	}
	if dup, err := st.FindActiveDuplicateRequest(ctx, "movie", "", "", "TT2543164", "", "", 0); err != nil || dup == nil || dup.ID != "r3" {
		t.Fatalf("expected duplicate by imdb_id, got dup=%+v err=%v", dup, err)
	}
	if dup, err := st.FindActiveDuplicateRequest(ctx, "movie", "", "", "", "", "  dune ", 2021); err != nil || dup == nil || dup.ID != "r1" {
		t.Fatalf("expected duplicate by title+year, got dup=%+v err=%v", dup, err)
	}
	// Declined / Available should NOT count as active duplicates
	if dup, err := st.FindActiveDuplicateRequest(ctx, "tv", "", "", "", "26761416", "Dark", 2017); err != nil || dup != nil {
		t.Fatalf("expected no active duplicate for available item, got dup=%+v err=%v", dup, err)
	}
	if dup, err := st.FindActiveDuplicateRequest(ctx, "movie", "", "", "", "", "Tenet", 2020); err != nil || dup != nil {
		t.Fatalf("expected no active duplicate for declined item, got dup=%+v err=%v", dup, err)
	}
	if dup, err := st.FindActiveDuplicateRequest(ctx, "movie", "", "", "", "", "", 0); err != nil || dup != nil {
		t.Fatalf("expected nil for empty criteria, got dup=%+v err=%v", dup, err)
	}

	// Counts
	allSummary, err := st.CountMediaRequestsByStatus(ctx, "")
	if err != nil {
		t.Fatalf("CountMediaRequestsByStatus all failed: %v", err)
	}
	if allSummary.Total != 6 || allSummary.Pending != 1 || allSummary.Approved != 1 ||
		allSummary.Processing != 1 || allSummary.Available != 1 || allSummary.Declined != 1 || allSummary.Failed != 1 {
		t.Fatalf("unexpected all summary: %+v", allSummary)
	}

	u1Summary, err := st.CountMediaRequestsByStatus(ctx, "u1")
	if err != nil || u1Summary.Total != 2 || u1Summary.Pending != 1 || u1Summary.Approved != 1 {
		t.Fatalf("unexpected u1 summary: %+v err=%v", u1Summary, err)
	}

	// Purge user
	if n, err := st.PurgeMediaRequestsByUser(ctx, ""); err != nil || n != 0 {
		t.Fatalf("expected 0 purged for empty userID, got n=%d err=%v", n, err)
	}
	purged, err := st.PurgeMediaRequestsByUser(ctx, "u1")
	if err != nil || purged != 2 {
		t.Fatalf("expected 2 purged for u1, got %d err=%v", purged, err)
	}
	u1After, err := st.CountMediaRequestsByStatus(ctx, "u1")
	if err != nil || u1After.Total != 0 {
		t.Fatalf("expected 0 remaining for u1, got %+v err=%v", u1After, err)
	}
}

func TestMediaRequestsConditionalUpdateAndAtomicDelete(t *testing.T) {
	st := openTestRequestsStore(t)
	ctx := context.Background()

	req := &MediaRequest{
		UserID:    "user-a",
		Username:  "alice",
		MediaType: "movie",
		Title:     "Arrival",
		Year:      2016,
		Status:    RequestStatusPending,
	}
	if err := st.CreateMediaRequest(ctx, req); err != nil {
		t.Fatalf("create request: %v", err)
	}

	// Nil / empty edge cases for UpdateMediaRequestIfStatus.
	if _, err := st.UpdateMediaRequestIfStatus(ctx, nil, []string{RequestStatusPending}); err == nil {
		t.Fatal("expected error for nil request")
	}
	if ok, err := st.UpdateMediaRequestIfStatus(ctx, &MediaRequest{ID: ""}, []string{RequestStatusPending}); err != nil || ok {
		t.Fatalf("expected (false, nil) for empty ID, got (%v, %v)", ok, err)
	}
	if ok, err := st.UpdateMediaRequestIfStatus(ctx, req, nil); err != nil || ok {
		t.Fatalf("expected (false, nil) for empty allowedStatuses, got (%v, %v)", ok, err)
	}

	// Wrong allowed status -> false, row untouched.
	reqCopy := *req
	reqCopy.Status = RequestStatusAvailable
	ok, err := st.UpdateMediaRequestIfStatus(ctx, &reqCopy, []string{RequestStatusApproved, RequestStatusProcessing})
	if err != nil || ok {
		t.Fatalf("expected conditional update to fail for non-matching status, got ok=%v err=%v", ok, err)
	}

	// Matching allowed status -> true.
	ok, err = st.UpdateMediaRequestIfStatus(ctx, &reqCopy, []string{RequestStatusPending, RequestStatusApproved})
	if err != nil || !ok {
		t.Fatalf("expected conditional update to succeed, got ok=%v err=%v", ok, err)
	}

	// Second identical update should now return false (already available).
	ok, err = st.UpdateMediaRequestIfStatus(ctx, &reqCopy, []string{RequestStatusPending, RequestStatusApproved})
	if err != nil || ok {
		t.Fatalf("expected second conditional update to return false, got ok=%v err=%v", ok, err)
	}

	// DeletePendingMediaRequest: empty args -> false.
	if del, err := st.DeletePendingMediaRequest(ctx, "", "user-a"); err != nil || del {
		t.Fatalf("expected (false, nil) for empty id, got (%v, %v)", del, err)
	}
	// Non-pending request -> false.
	if del, err := st.DeletePendingMediaRequest(ctx, req.ID, "user-a"); err != nil || del {
		t.Fatalf("expected (false, nil) for non-pending request, got (%v, %v)", del, err)
	}

	// Pending request: wrong user -> false; right user -> true.
	req2 := &MediaRequest{
		UserID:    "user-a",
		Username:  "alice",
		MediaType: "tv",
		Title:     "Severance",
		Year:      2022,
		Status:    RequestStatusPending,
	}
	if err := st.CreateMediaRequest(ctx, req2); err != nil {
		t.Fatalf("create req2: %v", err)
	}
	if del, err := st.DeletePendingMediaRequest(ctx, req2.ID, "user-b"); err != nil || del {
		t.Fatalf("expected false for wrong user, got (%v, %v)", del, err)
	}
	if del, err := st.DeletePendingMediaRequest(ctx, req2.ID, "user-a"); err != nil || !del {
		t.Fatalf("expected true for owner of pending request, got (%v, %v)", del, err)
	}
	if _, err := st.GetMediaRequest(ctx, req2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after atomic delete, got %v", err)
	}
}

