package compatmedia

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/core/imaging"
	"github.com/ambra-media/ambra/internal/core/scanner"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/plugins/tmdb"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

type fakeEpisodeGroupProvider struct {
	groups      []tmdb.EpisodeGroupSummary
	fetchErr    error
	metaQueries []plugins.MediaQuery
}

func (f *fakeEpisodeGroupProvider) Manifest() plugins.Manifest {
	return plugins.Manifest{
		ID:       "test.tmdb.eg",
		Name:     "FakeTMDB",
		Version:  "1.0.0",
		Enabled:  true,
		Priority: 10,
		Kinds:    []plugins.Kind{plugins.KindMetadata},
	}
}
func (f *fakeEpisodeGroupProvider) Configure(map[string]any) error { return nil }
func (f *fakeEpisodeGroupProvider) FetchEpisodeGroups(_ context.Context, tmdbID, lang string) ([]tmdb.EpisodeGroupSummary, error) {
	if f.fetchErr != nil {
		return nil, f.fetchErr
	}
	return f.groups, nil
}
func (f *fakeEpisodeGroupProvider) FetchMetadata(_ context.Context, q plugins.MediaQuery) (*plugins.MetadataResult, error) {
	f.metaQueries = append(f.metaQueries, q)
	switch q.ItemType {
	case "Season":
		return &plugins.MetadataResult{Name: "Arc Season " + q.ProviderIDs["TmdbEpisodeGroup"]}, nil
	case "Episode":
		return &plugins.MetadataResult{Name: "Arc Ep " + q.ProviderIDs["TmdbEpisodeGroup"]}, nil
	default:
		return nil, nil
	}
}

func TestEpisodeGroups_API(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	mediaRoot := filepath.Join(tmp, "media")
	_ = os.MkdirAll(mediaRoot, 0o755)

	cfg, err := config.Load(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	authSvc := auth.NewService(userRepo, cfg)

	_, _ = authSvc.CreateUser(ctx, "admin", "admin123", true)
	_, _ = authSvc.CreateUser(ctx, "viewer", "viewer123", false)
	adminLogin, _ := authSvc.AuthenticateByName(ctx, "admin", "admin123", "", auth.ClientInfo{DeviceID: "d-adm"})
	viewerLogin, _ := authSvc.AuthenticateByName(ctx, "viewer", "viewer123", "", auth.ClientInfo{DeviceID: "d-view"})

	tvLib, _ := repo.CreateLibrary(ctx, "Shows", "tvshows", []string{mediaRoot})
	s1Idx := 1
	e1Idx := 1
	series := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: tvLib.ID, ParentID: tvLib.ID,
		Type: "Series", Name: "One Piece",
		Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"Tmdb": "37854"}},
	}
	seriesNoTMDB := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: tvLib.ID, ParentID: tvLib.ID,
		Type: "Series", Name: "Unmatched Show",
	}
	movie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: tvLib.ID, ParentID: tvLib.ID,
		Type: "Movie", Name: "Some Movie",
	}
	season := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: tvLib.ID, ParentID: series.ID, SeriesID: series.ID,
		Type: "Season", Name: "Season 1", IndexNumber: &s1Idx,
	}
	ep := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: tvLib.ID, ParentID: season.ID, SeriesID: series.ID, SeasonID: season.ID,
		Type: "Episode", MediaType: "Video", Name: "Ep 1",
		ParentIndexNumber: &s1Idx, IndexNumber: &e1Idx,
	}
	for _, it := range []*sqlite.ItemRecord{series, seriesNoTMDB, movie, season, ep} {
		if err := repo.UpsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}

	prov := &fakeEpisodeGroupProvider{
		groups: []tmdb.EpisodeGroupSummary{
			{
				ID:           "5acf93e60e0a26346d0000ce",
				Name:         "Story Arcs",
				Type:         5,
				TypeName:     "Story arc",
				EpisodeCount: 1000,
				GroupCount:   32,
				Network:      "Fuji TV",
			},
		},
	}
	reg := plugins.NewRegistry()
	reg.Register(prov)
	img := imaging.New(repo).WithCacheDir(cfg.ImageCacheDir())
	sc := scanner.New(repo, reg, eventbus.New(), cfg)
	h := New(repo, sc, img, reg, store, cfg)
	h.SetUserRepo(userRepo)

	authMW := middleware.NewAuth(authSvc, nil)
	router := middleware.EmbyPrefixAndCase(h.BuildRouter(AuthFuncs{
		RequireAuth:  authMW.RequireAuth,
		RequireAdmin: authMW.RequireAdmin,
	}))

	doReq := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("X-Emby-Token", token)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		return rr
	}

	// 1. Non-admin forbidden
	if rr := doReq(http.MethodGet, "/Items/"+series.ID+"/EpisodeGroups", viewerLogin.AccessToken, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("viewer GET EpisodeGroups = %d, want 403", rr.Code)
	}
	if rr := doReq(http.MethodPost, "/Items/"+series.ID+"/EpisodeGroup", viewerLogin.AccessToken, `{"group_id":"abc"}`); rr.Code != http.StatusForbidden {
		t.Fatalf("viewer POST EpisodeGroup = %d, want 403", rr.Code)
	}

	// 2. 404 & 400 on GET
	if rr := doReq(http.MethodGet, "/Items/nonexistent/EpisodeGroups", adminLogin.AccessToken, ""); rr.Code != http.StatusNotFound {
		t.Fatalf("GET nonexistent = %d, want 404", rr.Code)
	}
	if rr := doReq(http.MethodGet, "/Items/"+movie.ID+"/EpisodeGroups", adminLogin.AccessToken, ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("GET movie = %d, want 400", rr.Code)
	}

	// 3. Series without TMDB ID returns empty groups
	rr := doReq(http.MethodGet, "/Items/"+seriesNoTMDB.ID+"/EpisodeGroups", adminLogin.AccessToken, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET no tmdb = %d, want 200", rr.Code)
	}
	var noTMDBResp struct {
		TMDBID         string                     `json:"tmdb_id"`
		CurrentGroupID string                     `json:"current_group_id"`
		Groups         []tmdb.EpisodeGroupSummary `json:"groups"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &noTMDBResp); err != nil {
		t.Fatal(err)
	}
	if noTMDBResp.TMDBID != "" || len(noTMDBResp.Groups) != 0 {
		t.Fatalf("unexpected noTMDBResp: %+v", noTMDBResp)
	}

	// 4. Case-insensitive + /emby prefix GET EpisodeGroups
	rr = doReq(http.MethodGet, "/emby/items/"+series.ID+"/episodegroups", adminLogin.AccessToken, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /emby/items/.../episodegroups = %d, body=%s", rr.Code, rr.Body.String())
	}
	var listResp struct {
		TMDBID         string                     `json:"tmdb_id"`
		CurrentGroupID string                     `json:"current_group_id"`
		Groups         []tmdb.EpisodeGroupSummary `json:"groups"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if listResp.TMDBID != "37854" || listResp.CurrentGroupID != "" || len(listResp.Groups) != 1 || listResp.Groups[0].ID != "5acf93e60e0a26346d0000ce" {
		t.Fatalf("unexpected listResp: %+v", listResp)
	}

	// 5. Upstream TMDB error returns 502
	prov.fetchErr = errors.New("tmdb unavailable")
	if rr := doReq(http.MethodGet, "/Items/"+series.ID+"/EpisodeGroups", adminLogin.AccessToken, ""); rr.Code != http.StatusBadGateway {
		t.Fatalf("GET on upstream err = %d, want 502", rr.Code)
	}
	prov.fetchErr = nil

	// 6. POST validation errors
	if rr := doReq(http.MethodPost, "/Items/"+series.ID+"/EpisodeGroup", adminLogin.AccessToken, `{invalid`); rr.Code != http.StatusBadRequest {
		t.Fatalf("POST invalid json = %d, want 400", rr.Code)
	}
	if rr := doReq(http.MethodPost, "/Items/"+series.ID+"/EpisodeGroup", adminLogin.AccessToken, `{"group_id":"bad/id!"}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("POST invalid group_id = %d, want 400", rr.Code)
	}
	if rr := doReq(http.MethodPost, "/Items/nonexistent/EpisodeGroup", adminLogin.AccessToken, `{"group_id":"abc"}`); rr.Code != http.StatusNotFound {
		t.Fatalf("POST nonexistent = %d, want 404", rr.Code)
	}
	if rr := doReq(http.MethodPost, "/Items/"+movie.ID+"/EpisodeGroup", adminLogin.AccessToken, `{"group_id":"abc"}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("POST movie = %d, want 400", rr.Code)
	}

	// 7. POST set group_id with refresh_children=true (also via /emby lowercase path)
	rr = doReq(http.MethodPost, "/emby/items/"+series.ID+"/episodegroup", adminLogin.AccessToken, `{"group_id":"5acf93e60e0a26346d0000ce","refresh_children":true}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST EpisodeGroup = %d, body=%s", rr.Code, rr.Body.String())
	}
	var setResp struct {
		SeriesID       string `json:"series_id"`
		GroupID        string `json:"group_id"`
		RefreshedCount int    `json:"refreshed_count"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &setResp); err != nil {
		t.Fatal(err)
	}
	if setResp.SeriesID != series.ID || setResp.GroupID != "5acf93e60e0a26346d0000ce" || setResp.RefreshedCount != 2 {
		t.Fatalf("unexpected setResp: %+v", setResp)
	}
	if len(prov.metaQueries) != 2 {
		t.Fatalf("expected 2 metadata refresh queries (Season + Episode), got %d", len(prov.metaQueries))
	}

	// Verify GET now reports current_group_id
	rr = doReq(http.MethodGet, "/Items/"+series.ID+"/EpisodeGroups", adminLogin.AccessToken, "")
	if err := json.Unmarshal(rr.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if listResp.CurrentGroupID != "5acf93e60e0a26346d0000ce" {
		t.Fatalf("current_group_id = %q, want 5acf93e60e0a26346d0000ce", listResp.CurrentGroupID)
	}

	// Verify refreshed season & episode names updated in DB
	updatedSeason, _ := repo.GetItemRecordByID(ctx, season.ID)
	updatedEp, _ := repo.GetItemRecordByID(ctx, ep.ID)
	if updatedSeason.Name != "Arc Season 5acf93e60e0a26346d0000ce" || updatedEp.Name != "Arc Ep 5acf93e60e0a26346d0000ce" {
		t.Fatalf("unexpected refreshed names: season=%q ep=%q", updatedSeason.Name, updatedEp.Name)
	}

	// 8. POST reset group_id to ""
	rr = doReq(http.MethodPost, "/Items/"+series.ID+"/EpisodeGroup", adminLogin.AccessToken, `{"group_id":"","refresh_children":false}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST reset EpisodeGroup = %d", rr.Code)
	}
	updatedSeries, _ := repo.GetItemRecordByID(ctx, series.ID)
	if got := lookupProviderID(updatedSeries.Extra.ProviderIDs, "tmdbepisodegroup"); got != "" {
		t.Fatalf("expected TmdbEpisodeGroup removed, got %q", got)
	}
}
