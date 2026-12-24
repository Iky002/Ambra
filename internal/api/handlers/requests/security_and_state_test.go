package requests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/core/rankings"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func seedRequestLibrary(t *testing.T, st *sqlite.Store, id, name, ctype string) string {
	t.Helper()
	norm := guid.Normalize(id)
	_, err := st.Writer.ExecContext(context.Background(),
		`INSERT OR IGNORE INTO libraries (id, name, collection_type, paths_json, options_json, created_at) VALUES (?, ?, ?, '["/media"]', '{}', ?)`,
		norm, name, ctype, time.Now().Unix(),
	)
	if err != nil {
		t.Fatalf("seed library: %v", err)
	}
	return norm
}

func seedScopedMovie(t *testing.T, st *sqlite.Store, id, libID, name string, year int, rating string, tmdbID string) string {
	t.Helper()
	norm := guid.Normalize(id)
	extra, _ := json.Marshal(sqlite.ItemExtra{
		ProviderIDs: map[string]string{"Tmdb": tmdbID},
	})
	now := time.Now().Unix()
	_, err := st.Writer.ExecContext(context.Background(), `
		INSERT INTO items (
			id, library_id, type, media_type, name, original_title, sort_name,
			production_year, official_rating, parental_rating_value, etag, extra_json, date_created, date_modified
		) VALUES (?, ?, 'Movie', 'Video', ?, ?, ?, ?, ?, ?, 'etag', ?, ?, ?)`,
		norm, libID, name, name, name, year, rating, sqlite.ParseParentalRatingValue(rating), string(extra), now, now,
	)
	if err != nil {
		t.Fatalf("seed movie %s: %v", name, err)
	}
	return norm
}

func seedRankingSnap(t *testing.T, st *sqlite.Store, key string, snap rankings.ChartSnapshot) {
	t.Helper()
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snap: %v", err)
	}
	_, err = st.Writer.ExecContext(context.Background(),
		`INSERT OR REPLACE INTO server_config (key, value_json, updated_at) VALUES (?, ?, ?)`,
		key, string(raw), time.Now().Unix(),
	)
	if err != nil {
		t.Fatalf("write snap %s: %v", key, err)
	}
}

func TestDiscoverAndCreateRespectLibraryAndParentalPolicy(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	libPublic := seedRequestLibrary(t, env.store, "lib-pub", "Public Movies", "movies")
	libAdult := seedRequestLibrary(t, env.store, "lib-adult", "Restricted Movies", "movies")

	// Movie A in restricted library; Movie B in public library but R-rated; Movie C in public library PG-rated.
	seedScopedMovie(t, env.store, "mov-restricted-lib", libAdult, "Secret Vault Film", 2024, "PG", "9001")
	seedScopedMovie(t, env.store, "mov-r-rated", libPublic, "Violent Film", 2024, "R", "9002")
	seedScopedMovie(t, env.store, "mov-pg-rated", libPublic, "Family Film", 2024, "PG", "9003")

	maxPG := sqlite.ParseParentalRatingValue("PG")
	kidPolicy := sqlite.DefaultUserPolicy(false)
	kidPolicy.EnableAllFolders = false
	kidPolicy.EnabledFolders = []string{libPublic}
	kidPolicy.MaxParentalRating = &maxPG

	kidUser := &sqlite.UserRecord{
		ID:      guid.Normalize("kid-1"),
		Name:    "kid",
		IsAdmin: false,
		Policy:  kidPolicy,
	}
	if err := env.users.CreateUser(ctx, kidUser); err != nil {
		t.Fatalf("create kid user: %v", err)
	}

	// Seed trending entries matching all 3 movies.
	seedRankingSnap(t, env.store, rankings.ConfigKeyTMDBTrending, rankings.ChartSnapshot{
		Chart: rankings.ChartTMDBTrending,
		Entries: []rankings.ChartEntry{
			{Rank: 1, Title: "Secret Vault Film", Year: 2024, MediaType: "movie", TMDBID: "9001"},
			{Rank: 2, Title: "Violent Film", Year: 2024, MediaType: "movie", TMDBID: "9002"},
			{Rank: 3, Title: "Family Film", Year: 2024, MediaType: "movie", TMDBID: "9003"},
		},
	})
	if err := env.rankingsSvc.LoadCache(ctx); err != nil {
		t.Fatalf("LoadCache: %v", err)
	}

	// Kid user calling /Discover must only see Family Film as in_library.
	rr := env.doReq(t, http.MethodGet, "/Discover?source=tmdb", nil, kidUser)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var disc struct {
		Entries []DiscoverEntry `json:"entries"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &disc); err != nil {
		t.Fatalf("decode discover: %v", err)
	}
	byTMDB := map[string]DiscoverEntry{}
	for _, e := range disc.Entries {
		byTMDB[e.TMDBID] = e
	}
	if byTMDB["9001"].InLibrary {
		t.Fatal("restricted library item leaked in_library to kid user")
	}
	if byTMDB["9002"].InLibrary {
		t.Fatal("R-rated item leaked in_library to kid user")
	}
	if !byTMDB["9003"].InLibrary {
		t.Fatal("expected PG item in allowed library to be in_library for kid user")
	}

	// Kid user creating a request for restricted-library or R-rated item must NOT get 409 "already in library" oracle.
	rr = env.doReq(t, http.MethodPost, "/Requests", map[string]any{
		"media_type": "movie", "title": "Secret Vault Film", "year": 2024, "tmdb_id": "9001",
	}, kidUser)
	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201 for restricted-library item request by kid, got %d: %s", rr.Code, rr.Body.String())
	}
	rr = env.doReq(t, http.MethodPost, "/Requests", map[string]any{
		"media_type": "movie", "title": "Violent Film", "year": 2024, "tmdb_id": "9002",
	}, kidUser)
	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201 for R-rated item request by kid, got %d: %s", rr.Code, rr.Body.String())
	}
	// PG item in allowed library DOES return 409 already in library.
	rr = env.doReq(t, http.MethodPost, "/Requests", map[string]any{
		"media_type": "movie", "title": "Family Film", "year": 2024, "tmdb_id": "9003",
	}, kidUser)
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 for accessible PG item, got %d", rr.Code)
	}

	// SyncAvailable MUST enforce each requester's library & parental policy:
	// kid's requests for restricted-library and R-rated items MUST NOT be marked available or notified.
	notifsBefore := len(env.notifier.userNotifs)
	updated, err := env.handler.SyncAvailable(ctx)
	if err != nil || updated != 0 {
		t.Fatalf("expected policy-scoped SyncAvailable to skip kid's 2 inaccessible requests, got updated=%d err=%v", updated, err)
	}
	if len(env.notifier.userNotifs) != notifsBefore {
		t.Fatalf("expected no notifications sent to kid for inaccessible items, got %d new notifs", len(env.notifier.userNotifs)-notifsBefore)
	}

	// An admin request for the restricted-library film IS marked available by SyncAvailable.
	adminReq := &sqlite.MediaRequest{
		ID:        guid.New(),
		UserID:    env.adminUser.ID,
		Username:  env.adminUser.Name,
		MediaType: "movie",
		Title:     "Secret Vault Film",
		Year:      2024,
		TMDBID:    "9001",
		Status:    sqlite.RequestStatusPending,
		CreatedAt: time.Now().Unix(),
		UpdatedAt: time.Now().Unix(),
	}
	if err := env.store.CreateMediaRequest(ctx, adminReq); err != nil {
		t.Fatalf("CreateMediaRequest admin: %v", err)
	}
	updated, err = env.handler.SyncAvailable(ctx)
	if err != nil || updated != 1 {
		t.Fatalf("expected SyncAvailable to update admin's accessible request only, got updated=%d err=%v", updated, err)
	}
}

func TestDiscoverDoubanAggregateAndCrossUserPrivacy(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	seedRankingSnap(t, env.store, rankings.ConfigKeyTMDBTrending, rankings.ChartSnapshot{
		Chart: rankings.ChartTMDBTrending,
		Entries: []rankings.ChartEntry{
			{Rank: 1, Title: "TMDB Exclusive", Year: 2024, MediaType: "movie", TMDBID: "111"},
		},
	})
	seedRankingSnap(t, env.store, rankings.ConfigKeyDoubanTrendingMovie, rankings.ChartSnapshot{
		Chart: rankings.ChartDoubanTrendingMovie,
		Entries: []rankings.ChartEntry{
			{Rank: 1, Title: "Douban Film", Year: 2024, MediaType: "movie", DoubanID: "db-m-1"},
		},
	})
	seedRankingSnap(t, env.store, rankings.ConfigKeyDoubanTrendingTV, rankings.ChartSnapshot{
		Chart: rankings.ChartDoubanTrendingTV,
		Entries: []rankings.ChartEntry{
			{Rank: 1, Title: "Douban Drama", Year: 2024, MediaType: "tv", DoubanID: "db-t-1"},
		},
	})
	if err := env.rankingsSvc.LoadCache(ctx); err != nil {
		t.Fatalf("LoadCache: %v", err)
	}

	// Other user creates a declined request for Douban Film and an active request for Douban Drama.
	otherReq := &sqlite.MediaRequest{
		UserID:    env.otherUser.ID,
		Username:  env.otherUser.Name,
		MediaType: "movie",
		Title:     "Douban Film",
		Year:      2024,
		DoubanID:  "db-m-1",
		Status:    sqlite.RequestStatusDeclined,
	}
	if err := env.store.CreateMediaRequest(ctx, otherReq); err != nil {
		t.Fatalf("create otherReq: %v", err)
	}
	otherActive := &sqlite.MediaRequest{
		UserID:    env.otherUser.ID,
		Username:  env.otherUser.Name,
		MediaType: "tv",
		Title:     "Douban Drama",
		Year:      2024,
		DoubanID:  "db-t-1",
		Status:    sqlite.RequestStatusPending,
	}
	if err := env.store.CreateMediaRequest(ctx, otherActive); err != nil {
		t.Fatalf("create otherActive: %v", err)
	}

	// GET /Discover?source=douban aggregates DoubanMovie + DoubanTV (excludes TMDB).
	rr := env.doReq(t, http.MethodGet, "/Discover?source=douban", nil, env.regularUser)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for source=douban, got %d: %s", rr.Code, rr.Body.String())
	}
	var disc struct {
		Source  string          `json:"source"`
		Entries []DiscoverEntry `json:"entries"`
		Total   int             `json:"total"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &disc); err != nil {
		t.Fatalf("decode discover: %v", err)
	}
	if disc.Source != "douban" || disc.Total != 2 {
		t.Fatalf("expected source=douban total=2, got source=%q total=%d", disc.Source, disc.Total)
	}
	// Non-admin regularUser must NOT see otherUser's request_id or status.
	for _, e := range disc.Entries {
		if e.RequestID != "" || e.RequestStatus != "" {
			t.Fatalf("non-admin saw another user's request on /Discover: %+v", e)
		}
	}

	// Admin DOES see all requests on /Discover?source=douban.
	rr = env.doReq(t, http.MethodGet, "/Discover?source=douban", nil, env.adminUser)
	_ = json.Unmarshal(rr.Body.Bytes(), &disc)
	if disc.Entries[0].RequestID != otherReq.ID || disc.Entries[1].RequestID != otherActive.ID {
		t.Fatalf("expected admin to see request IDs on /Discover, got %+v", disc.Entries)
	}

	// Non-admin duplicate POST /Requests against otherUser's active request -> 409 WITHOUT request_id.
	rr = env.doReq(t, http.MethodPost, "/Requests", map[string]any{
		"media_type": "tv", "title": "Douban Drama", "year": 2024, "douban_id": "db-t-1",
	}, env.regularUser)
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", rr.Code)
	}
	var conflict map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &conflict)
	if _, leaked := conflict["request_id"]; leaked {
		t.Fatalf("expected request_id omitted for non-admin cross-user duplicate, got %+v", conflict)
	}

	// Owner duplicate POST /Requests -> 409 WITH request_id.
	rr = env.doReq(t, http.MethodPost, "/Requests", map[string]any{
		"media_type": "tv", "title": "Douban Drama", "year": 2024, "douban_id": "db-t-1",
	}, env.otherUser)
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 for owner duplicate, got %d", rr.Code)
	}
	conflict = map[string]any{}
	_ = json.Unmarshal(rr.Body.Bytes(), &conflict)
	if conflict["request_id"] != otherActive.ID {
		t.Fatalf("expected owner to receive request_id=%s, got %+v", otherActive.ID, conflict)
	}
}

func TestRequestStateMachineGuardsAndPersistBeforeDispatch(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Verify auto-approve persists request to DB BEFORE calling dispatchIfEnabled.
	var seenInDBDuringDispatch bool
	radarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		list, _, err := env.store.ListMediaRequests(context.Background(), sqlite.MediaRequestFilter{Status: sqlite.RequestStatusApproved})
		if err == nil && len(list) == 1 && list[0].Title == "Persist First" {
			seenInDBDuringDispatch = true
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":1}`))
	}))
	defer radarrSrv.Close()
	if err := env.arrPlugin.Configure(map[string]any{
		"Enabled":      true,
		"AutoApprove":  true,
		"RadarrUrl":    radarrSrv.URL,
		"RadarrApiKey": "radarr-k",
	}); err != nil {
		t.Fatalf("configure arr: %v", err)
	}

	rr := env.doReq(t, http.MethodPost, "/Requests", map[string]any{
		"media_type": "movie", "title": "Persist First", "year": 2024, "tmdb_id": "777",
	}, env.regularUser)
	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rr.Code, rr.Body.String())
	}
	if !seenInDBDuringDispatch {
		t.Fatal("expected request to be persisted in DB before dispatchIfEnabled called Radarr")
	}

	// Disable arr for state-machine guard checks.
	_ = env.arrPlugin.Configure(map[string]any{"Enabled": false, "AutoApprove": false})

	makeReq := func(status string) string {
		r := &sqlite.MediaRequest{
			UserID:    env.regularUser.ID,
			Username:  env.regularUser.Name,
			MediaType: "movie",
			Title:     "SM-" + status + "-" + guid.New()[:6],
			Year:      2024,
			Status:    status,
		}
		if err := env.store.CreateMediaRequest(ctx, r); err != nil {
			t.Fatalf("create %s: %v", status, err)
		}
		return r.ID
	}

	// /Approve rejected from approved, processing, available.
	for _, st := range []string{sqlite.RequestStatusApproved, sqlite.RequestStatusProcessing, sqlite.RequestStatusAvailable} {
		id := makeReq(st)
		rr := env.doReq(t, http.MethodPost, "/Requests/"+id+"/Approve", nil, env.adminUser)
		if rr.Code != http.StatusConflict {
			t.Fatalf("expected 409 approving %s request, got %d", st, rr.Code)
		}
	}
	// /Approve allowed from failed and declined.
	for _, st := range []string{sqlite.RequestStatusFailed, sqlite.RequestStatusDeclined} {
		id := makeReq(st)
		rr := env.doReq(t, http.MethodPost, "/Requests/"+id+"/Approve", nil, env.adminUser)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 approving %s request, got %d: %s", st, rr.Code, rr.Body.String())
		}
	}

	// /Decline rejected from processing, available, declined.
	for _, st := range []string{sqlite.RequestStatusProcessing, sqlite.RequestStatusAvailable, sqlite.RequestStatusDeclined} {
		id := makeReq(st)
		rr := env.doReq(t, http.MethodPost, "/Requests/"+id+"/Decline", map[string]any{"reason": "no"}, env.adminUser)
		if rr.Code != http.StatusConflict {
			t.Fatalf("expected 409 declining %s request, got %d", st, rr.Code)
		}
	}
	// /Decline allowed from approved and failed.
	for _, st := range []string{sqlite.RequestStatusApproved, sqlite.RequestStatusFailed} {
		id := makeReq(st)
		rr := env.doReq(t, http.MethodPost, "/Requests/"+id+"/Decline", map[string]any{"reason": "nope"}, env.adminUser)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 declining %s request, got %d", st, rr.Code)
		}
	}

	// /Available rejected from available and declined.
	for _, st := range []string{sqlite.RequestStatusAvailable, sqlite.RequestStatusDeclined} {
		id := makeReq(st)
		rr := env.doReq(t, http.MethodPost, "/Requests/"+id+"/Available", nil, env.adminUser)
		if rr.Code != http.StatusConflict {
			t.Fatalf("expected 409 marking available from %s, got %d", st, rr.Code)
		}
	}
	// /Available allowed from failed.
	failedID := makeReq(sqlite.RequestStatusFailed)
	rr = env.doReq(t, http.MethodPost, "/Requests/"+failedID+"/Available", nil, env.adminUser)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 marking available from failed, got %d", rr.Code)
	}
}

func TestRequestConcurrencyCreateAndSyncAvailable(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Concurrent duplicate POST /Requests: exactly 1 succeeds (201), rest get 409.
	const workers = 6
	codes := make(chan int, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rr := env.doReq(t, http.MethodPost, "/Requests", map[string]any{
				"media_type": "movie", "title": "Concurrent Movie", "year": 2024, "tmdb_id": "55555",
			}, env.regularUser)
			codes <- rr.Code
		}()
	}
	wg.Wait()
	close(codes)

	created := 0
	conflicts := 0
	for c := range codes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflicts++
		default:
			t.Fatalf("unexpected status code %d in concurrent create", c)
		}
	}
	if created != 1 || conflicts != workers-1 {
		t.Fatalf("expected 1 created and %d conflicts, got created=%d conflicts=%d", workers-1, created, conflicts)
	}

	// Now seed the movie in the library and run concurrent SyncAvailable calls.
	lib := seedRequestLibrary(t, env.store, "lib-sync", "Movies", "movies")
	seedScopedMovie(t, env.store, "mov-conc", lib, "Concurrent Movie", 2024, "PG", "55555")

	var totalUpdated int
	var mu sync.Mutex
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := env.handler.SyncAvailable(ctx)
			if err != nil {
				t.Errorf("SyncAvailable error: %v", err)
				return
			}
			mu.Lock()
			totalUpdated += n
			mu.Unlock()
		}()
	}
	wg.Wait()
	if totalUpdated != 1 {
		t.Fatalf("expected exactly 1 total update across concurrent SyncAvailable calls, got %d", totalUpdated)
	}
	if len(env.notifier.userNotifs) != 1 {
		t.Fatalf("expected exactly 1 user notification, got %d", len(env.notifier.userNotifs))
	}
}

func TestPerFieldValidationAndTitleYearMatching(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	badPayloads := []map[string]any{
		{"media_type": "movie", "title": strings.Repeat("a", 301)},
		{"media_type": "movie", "title": "OK", "original_title": strings.Repeat("b", 301)},
		{"media_type": "movie", "title": "OK", "note": strings.Repeat("c", 1001)},
		{"media_type": "movie", "title": "OK", "overview": strings.Repeat("d", 4001)},
		{"media_type": "movie", "title": "OK", "tmdb_id": strings.Repeat("1", 65)},
		{"media_type": "movie", "title": "OK", "poster_url": "javascript:alert(1)"},
		{"media_type": "movie", "title": "OK", "poster_url": "//evil.example/a.jpg"},
		{"media_type": "movie", "title": "OK", "poster_url": "https://img.example.com/" + strings.Repeat("x", 2040)},
		{"media_type": "movie", "title": "OK", "year": 1887},
		{"media_type": "movie", "title": "OK", "year": 2101},
		{"media_type": "movie", "title": "OK", "year": -5},
	}
	for i, payload := range badPayloads {
		rr := env.doReq(t, http.MethodPost, "/Requests", payload, env.regularUser)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("case %d: expected 400, got %d: %s", i, rr.Code, rr.Body.String())
		}
	}

	// Valid relative poster_url and valid year boundary.
	rr := env.doReq(t, http.MethodPost, "/Requests", map[string]any{
		"media_type": "movie", "title": "Valid Poster", "year": 1888, "poster_url": "/Items/123/Images/Primary",
	}, env.regularUser)
	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201 for valid relative poster_url, got %d: %s", rr.Code, rr.Body.String())
	}
	var createdResp struct {
		Request sqlite.MediaRequest `json:"request"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &createdResp)

	// Decline with oversized reason -> 400.
	rr = env.doReq(t, http.MethodPost, "/Requests/"+createdResp.Request.ID+"/Decline", map[string]any{
		"reason": strings.Repeat("r", 1001),
	}, env.adminUser)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for >1000 char decline reason, got %d", rr.Code)
	}

	// Title/year matching: Dune (1984) must NOT match Dune (2021), while year-0 matches any year.
	lib := seedRequestLibrary(t, env.store, "lib-match", "Movies", "movies")
	dune1984 := seedScopedMovie(t, env.store, "dune-1984", lib, "Dune", 1984, "PG-13", "")
	unknownYear := seedScopedMovie(t, env.store, "unknown-yr", lib, "Mystery Title", 0, "PG", "")

	libIdx, err := env.handler.buildLibraryIndex(ctx)
	if err != nil {
		t.Fatalf("buildLibraryIndex: %v", err)
	}
	if got := libIdx.match("movie", "", "", "", "", "Dune", "", 2021); got != "" {
		t.Fatalf("Dune (2021) falsely matched library item %q", got)
	}
	if got := libIdx.match("movie", "", "", "", "", "Dune", "", 1984); got != dune1984 {
		t.Fatalf("Dune (1984) expected %q, got %q", dune1984, got)
	}
	if got := libIdx.match("movie", "", "", "", "", "Dune", "", 0); got != dune1984 {
		t.Fatalf("Dune (0) expected %q, got %q", dune1984, got)
	}
	if got := libIdx.match("movie", "", "", "", "", "Mystery Title", "", 2025); got != unknownYear {
		t.Fatalf("year-0 library item expected %q for query year 2025, got %q", unknownYear, got)
	}

	// Same for requestsIndex.
	r1984 := &sqlite.MediaRequest{UserID: env.regularUser.ID, MediaType: "movie", Title: "Dune", Year: 1984, Status: sqlite.RequestStatusPending}
	rZero := &sqlite.MediaRequest{UserID: env.regularUser.ID, MediaType: "movie", Title: "Mystery Req", Year: 0, Status: sqlite.RequestStatusPending}
	_ = env.store.CreateMediaRequest(ctx, r1984)
	_ = env.store.CreateMediaRequest(ctx, rZero)

	reqIdx, err := env.handler.buildRequestsIndex(ctx, "")
	if err != nil {
		t.Fatalf("buildRequestsIndex: %v", err)
	}
	if got := reqIdx.match("movie", "", "", "", "Dune", "", 2021); got != nil {
		t.Fatalf("Dune (2021) falsely matched request %+v", got)
	}
	if got := reqIdx.match("movie", "", "", "", "Dune", "", 1984); got == nil || got.ID != r1984.ID {
		t.Fatalf("Dune (1984) expected %s, got %+v", r1984.ID, got)
	}
	if got := reqIdx.match("movie", "", "", "", "Dune", "", 0); got == nil || got.ID != r1984.ID {
		t.Fatalf("Dune (0) expected %s, got %+v", r1984.ID, got)
	}
	if got := reqIdx.match("movie", "", "", "", "Mystery Req", "", 2025); got == nil || got.ID != rZero.ID {
		t.Fatalf("year-0 request expected %s for query year 2025, got %+v", rZero.ID, got)
	}

	// Verify resolveCallerPolicy fail-closed fallback when caller has no DB user and no policy.
	pol := env.handler.resolveCallerPolicy(ctx, callerInfo{userID: "nonexistent", isAdmin: false})
	if pol == nil || pol.EnableAllFolders {
		t.Fatalf("expected fail-closed policy, got %+v", pol)
	}
	adminPol := env.handler.resolveCallerPolicy(ctx, callerInfo{userID: "a", isAdmin: false, policy: &dto.UserPolicy{IsAdministrator: true}})
	if adminPol != nil {
		t.Fatalf("expected nil policy for administrator policy, got %+v", adminPol)
	}
}

func TestBuildLibraryIndexForPolicyFailsClosedOnListLibrariesError(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Drop libraries table so items query succeeds while h.repo.ListLibraries fails.
	if _, err := env.store.Writer.ExecContext(ctx, `DROP TABLE libraries`); err != nil {
		t.Fatalf("drop libraries table: %v", err)
	}

	pol := &dto.UserPolicy{
		IsAdministrator:    false,
		EnableAllFolders:   true,
		EnableLiveTvAccess: false,
	}
	idx, err := env.handler.buildLibraryIndexForPolicy(ctx, pol)
	if err == nil || idx != nil {
		t.Fatalf("expected buildLibraryIndexForPolicy to fail closed when ListLibraries fails, got idx=%v err=%v", idx, err)
	}
}

