package compatmedia

import (
	"context"
	"encoding/json"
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
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

type recordingMetaProvider struct {
	queries              []plugins.MediaQuery
	candidateSearchCalls int
}

func (p *recordingMetaProvider) SearchCandidates(_ context.Context, _, _ string, _ int, _ string) ([]plugins.MetadataResult, error) {
	p.candidateSearchCalls++
	return []plugins.MetadataResult{{Name: "Wrong Movie Candidate"}}, nil
}

func (p *recordingMetaProvider) Manifest() plugins.Manifest {
	return plugins.Manifest{
		ID:       "test.meta.tv",
		Name:     "TestTVMeta",
		Version:  "1.0.0",
		Enabled:  true,
		Priority: 10,
		Kinds:    []plugins.Kind{plugins.KindMetadata},
	}
}

func (p *recordingMetaProvider) Configure(map[string]any) error { return nil }

func (p *recordingMetaProvider) FetchMetadata(_ context.Context, q plugins.MediaQuery) (*plugins.MetadataResult, error) {
	p.queries = append(p.queries, q)
	switch q.ItemType {
	case "Season":
		return &plugins.MetadataResult{
			Name:        "Season 2: Return",
			Overview:    "Second season overview",
			Year:        2025,
			ProviderIDs: map[string]string{"Tmdb": "s2-999"},
		}, nil
	case "Episode":
		return &plugins.MetadataResult{
			Name:        "Episode 5: Finale",
			Overview:    "Episode overview",
			Year:        2025,
			ProviderIDs: map[string]string{"Tmdb": "ep5-888"},
		}, nil
	default:
		return nil, nil
	}
}

func TestRemoteSearch_SeasonAndEpisode_ManualIdentify(t *testing.T) {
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
	s2Idx := 2
	ep5Idx := 5
	seriesRec := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: tvLib.ID, ParentID: tvLib.ID,
		Type: "Series", Name: "Frieren",
		Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"Tmdb": "209867"}},
	}
	seasonRec := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: tvLib.ID, ParentID: seriesRec.ID,
		Type: "Season", Name: "Season 2", IndexNumber: &s2Idx,
	}
	epRec := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: tvLib.ID, ParentID: seasonRec.ID,
		Type: "Episode", MediaType: "Video", Name: "Ep 5",
		ParentIndexNumber: &s2Idx, IndexNumber: &ep5Idx,
	}
	for _, it := range []*sqlite.ItemRecord{seriesRec, seasonRec, epRec} {
		if err := repo.UpsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}

	prov := &recordingMetaProvider{}
	reg := plugins.NewRegistry()
	reg.Register(prov)

	sc := scanner.New(repo, reg, eventbus.New(), cfg)
	imgSvc := imaging.New(repo).WithCacheDir(cfg.ImageCacheDir())
	h := New(repo, sc, imgSvc, reg, store, cfg)
	h.SetUserRepo(userRepo)

	authMW := middleware.NewAuth(authSvc, nil)
	router := h.BuildRouter(AuthFuncs{
		RequireAuth:  authMW.RequireAuth,
		RequireAdmin: authMW.RequireAdmin,
	})

	call := func(token, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Emby-Token", token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Non-admin must be rejected with 403.
	if code := call(viewerLogin.AccessToken, http.MethodPost, "/Items/RemoteSearch/Season", `{"SearchInfo":{"Name":"Season 2"}}`).Code; code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin Season search, got %d", code)
	}
	if code := call(viewerLogin.AccessToken, http.MethodPost, "/Items/RemoteSearch/Episode", `{"SearchInfo":{"Name":"Ep 5"}}`).Code; code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin Episode search, got %d", code)
	}

	// 1. Admin searches Season with ItemId (inherits Series ProviderIds + IndexNumber).
	wSeason := call(adminLogin.AccessToken, http.MethodPost, "/Items/RemoteSearch/Season", `{"ItemId":"`+seasonRec.ID+`","SearchInfo":{}}`)
	if wSeason.Code != http.StatusOK {
		t.Fatalf("Season remote search failed: %d %s", wSeason.Code, wSeason.Body.String())
	}
	var seasonHits []remoteSearchResult
	if err := json.Unmarshal(wSeason.Body.Bytes(), &seasonHits); err != nil || len(seasonHits) != 1 {
		t.Fatalf("expected 1 season hit, got %d err=%v body=%s", len(seasonHits), err, wSeason.Body.String())
	}
	if seasonHits[0].Name != "Season 2: Return" {
		t.Fatalf("unexpected season hit: %+v", seasonHits[0])
	}
	if len(prov.queries) != 1 || prov.queries[0].ItemType != "Season" || prov.queries[0].SeasonNumber != 2 || prov.queries[0].ProviderIDs["Tmdb"] != "209867" {
		t.Fatalf("unexpected season query passed to provider: %+v", prov.queries)
	}

	// 2. Admin searches Episode with ItemId (walks Season -> Series for ProviderIds + ParentIndexNumber/IndexNumber).
	wEp := call(adminLogin.AccessToken, http.MethodPost, "/Items/RemoteSearch/Episode", `{"ItemId":"`+epRec.ID+`","SearchInfo":{}}`)
	if wEp.Code != http.StatusOK {
		t.Fatalf("Episode remote search failed: %d %s", wEp.Code, wEp.Body.String())
	}
	var epHits []remoteSearchResult
	if err := json.Unmarshal(wEp.Body.Bytes(), &epHits); err != nil || len(epHits) != 1 {
		t.Fatalf("expected 1 episode hit, got %d err=%v body=%s", len(epHits), err, wEp.Body.String())
	}
	if epHits[0].Name != "Episode 5: Finale" {
		t.Fatalf("unexpected episode hit: %+v", epHits[0])
	}
	qEp := prov.queries[1]
	if qEp.ItemType != "Episode" || qEp.SeasonNumber != 2 || qEp.EpisodeNumber != 5 || qEp.ProviderIDs["Tmdb"] != "209867" {
		t.Fatalf("unexpected episode query passed to provider: %+v", qEp)
	}

	// 3. Explicit SeriesProviderIds + IndexNumber/ParentIndexNumber without ItemId.
	wEpExplicit := call(adminLogin.AccessToken, http.MethodPost, "/Items/RemoteSearch/Episode",
		`{"SearchInfo":{"Name":"Custom","ParentIndexNumber":3,"IndexNumber":7,"SeriesProviderIds":{"Tmdb":"555"}}}`)
	if wEpExplicit.Code != http.StatusOK {
		t.Fatalf("explicit episode search failed: %d", wEpExplicit.Code)
	}
	qExp := prov.queries[2]
	if qExp.SeasonNumber != 3 || qExp.EpisodeNumber != 7 || qExp.ProviderIDs["Tmdb"] != "555" {
		t.Fatalf("unexpected explicit episode query: %+v", qExp)
	}

	// Explicit Season IndexNumber + ProviderIds without ItemId.
	wSeasonExplicit := call(adminLogin.AccessToken, http.MethodPost, "/Items/RemoteSearch/Season",
		`{"SearchInfo":{"Name":"Season 4","IndexNumber":4,"ProviderIds":{"Tmdb":"777"}}}`)
	if wSeasonExplicit.Code != http.StatusOK {
		t.Fatalf("explicit season search failed: %d", wSeasonExplicit.Code)
	}
	if qS := prov.queries[3]; qS.ItemType != "Season" || qS.SeasonNumber != 4 || qS.ProviderIDs["Tmdb"] != "777" {
		t.Fatalf("unexpected explicit season query: %+v", qS)
	}

	// Season with own ProviderIDs and empty Name inherits Series Name, preserves own ProviderIDs, and merges missing parent Series ProviderIDs.
	unnamedSeason := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: tvLib.ID, ParentID: seriesRec.ID,
		Type: "Season", Name: "", IndexNumber: &s2Idx,
		Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"Bangumi": "4242"}},
	}
	_ = repo.UpsertItem(ctx, unnamedSeason)
	if rec := call(adminLogin.AccessToken, http.MethodPost, "/Items/RemoteSearch/Season", `{"ItemId":"`+unnamedSeason.ID+`","SearchInfo":{}}`); rec.Code != http.StatusOK {
		t.Fatalf("unnamed season search failed: %d", rec.Code)
	}
	if qU := prov.queries[4]; qU.ProviderIDs["Bangumi"] != "4242" || qU.ProviderIDs["Tmdb"] != "209867" || qU.Title != "Frieren" {
		t.Fatalf("expected own ProviderIDs preserved and parent Series ProviderIDs/Name merged, got %+v", qU)
	}

	// Explicit Season 0 (Specials) IndexNumber=0 is NOT overwritten by DB rec.IndexNumber (2), and explicit ProviderIds key is NOT overwritten by parent Series.
	if rec := call(adminLogin.AccessToken, http.MethodPost, "/Items/RemoteSearch/Season",
		`{"ItemId":"`+unnamedSeason.ID+`","SearchInfo":{"IndexNumber":0,"ProviderIds":{"Tmdb":"custom-tmdb"}}}`); rec.Code != http.StatusOK {
		t.Fatalf("season 0 search failed: %d", rec.Code)
	}
	if qS0 := prov.queries[5]; qS0.SeasonNumber != 0 || qS0.ProviderIDs["Tmdb"] != "custom-tmdb" || qS0.ProviderIDs["Bangumi"] != "4242" {
		t.Fatalf("expected Season 0 preserved and explicit Tmdb not overwritten while merging Bangumi, got %+v", qS0)
	}

	// Explicit Episode in Season 0 (ParentIndexNumber=0, IndexNumber=1) is NOT overwritten by DB rec.ParentIndexNumber (2).
	if rec := call(adminLogin.AccessToken, http.MethodPost, "/Items/RemoteSearch/Episode",
		`{"ItemId":"`+epRec.ID+`","SearchInfo":{"ParentIndexNumber":0,"IndexNumber":1}}`); rec.Code != http.StatusOK {
		t.Fatalf("episode season 0 search failed: %d", rec.Code)
	}
	if qEp0 := prov.queries[6]; qEp0.SeasonNumber != 0 || qEp0.EpisodeNumber != 1 || qEp0.ProviderIDs["Tmdb"] != "209867" {
		t.Fatalf("expected Episode Season 0 preserved and parent Series Tmdb merged, got %+v", qEp0)
	}

	// Season/Episode without ProviderIDs must NOT call movie-oriented SearchCandidates.
	if rec := call(adminLogin.AccessToken, http.MethodPost, "/Items/RemoteSearch/Season",
		`{"SearchInfo":{"Name":"Specials","IndexNumber":0}}`); rec.Code != http.StatusOK {
		t.Fatalf("season name-only search failed: %d", rec.Code)
	}
	if prov.candidateSearchCalls != 0 {
		t.Fatalf("expected SearchCandidates not called for Season/Episode, got %d calls", prov.candidateSearchCalls)
	}

	// 4. Apply Season and Episode results via /Items/RemoteSearch/Apply/{Id}.
	wApplyS := call(adminLogin.AccessToken, http.MethodPost, "/Items/RemoteSearch/Apply/"+seasonRec.ID+"?ReplaceAllImages=false",
		`{"Name":"Season 2: Return","Overview":"Second season overview","ProductionYear":2025,"ProviderIds":{"Tmdb":"s2-999"}}`)
	if wApplyS.Code != http.StatusNoContent {
		t.Fatalf("apply season expected 204, got %d %s", wApplyS.Code, wApplyS.Body.String())
	}
	updatedS, err := repo.GetItemRecordByID(ctx, seasonRec.ID)
	if err != nil || updatedS.Name != "Season 2: Return" || updatedS.Extra.ProviderIDs["Tmdb"] != "s2-999" {
		t.Fatalf("season not updated after apply: %+v err=%v", updatedS, err)
	}

	wApplyE := call(adminLogin.AccessToken, http.MethodPost, "/Items/RemoteSearch/Apply/"+epRec.ID+"?ReplaceAllImages=false",
		`{"Name":"Episode 5: Finale","Overview":"Episode overview","ProductionYear":2025,"ProviderIds":{"Tmdb":"ep5-888"}}`)
	if wApplyE.Code != http.StatusNoContent {
		t.Fatalf("apply episode expected 204, got %d %s", wApplyE.Code, wApplyE.Body.String())
	}
	updatedE, err := repo.GetItemRecordByID(ctx, epRec.ID)
	if err != nil || updatedE.Name != "Episode 5: Finale" || updatedE.Extra.ProviderIDs["Tmdb"] != "ep5-888" {
		t.Fatalf("episode not updated after apply: %+v err=%v", updatedE, err)
	}
}
