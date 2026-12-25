package scanner

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

type stubMetaAndImageProvider struct {
	id          string
	name        string
	priority    int
	kinds       []plugins.Kind
	meta        *plugins.MetadataResult
	images      []plugins.RemoteImageHit
	imageCalls  atomic.Int32
}

func (p *stubMetaAndImageProvider) Manifest() plugins.Manifest {
	return plugins.Manifest{
		ID:       p.id,
		Name:     p.name,
		Version:  "1.0.0",
		BuiltIn:  true,
		Enabled:  true,
		Priority: p.priority,
		Kinds:    p.kinds,
	}
}

func (p *stubMetaAndImageProvider) Configure(map[string]any) error { return nil }

func (p *stubMetaAndImageProvider) FetchMetadata(_ context.Context, _ plugins.MediaQuery) (*plugins.MetadataResult, error) {
	if p.meta == nil {
		return nil, nil
	}
	cp := *p.meta
	return &cp, nil
}

func (p *stubMetaAndImageProvider) FetchImages(_ context.Context, _ plugins.MediaQuery) ([]plugins.RemoteImageHit, error) {
	p.imageCalls.Add(1)
	return append([]plugins.RemoteImageHit(nil), p.images...), nil
}

func makeLibOptsTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 12, G: 34, B: 56, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestLibraryOptionsImageFetchersAndMetadataSavers(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	mediaDir := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	moviePath := filepath.Join(mediaDir, "Arrival (2016).mkv")
	if err := os.WriteFile(moviePath, []byte("fake-video"), 0o644); err != nil {
		t.Fatal(err)
	}

	pngBytes := makeLibOptsTestPNG(t)
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	}))
	defer imgSrv.Close()

	store, err := sqlite.Open(filepath.Join(tmp, "libopts.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	repo := sqlite.NewLibraryRepo(store)
	cfg := config.Default(dataDir)

	tmdbProv := &stubMetaAndImageProvider{
		id:       "ambra.builtin.tmdb",
		name:     "TMDB Metadata Provider",
		priority: 10,
		kinds:    []plugins.Kind{plugins.KindMetadata, plugins.KindImage},
		meta: &plugins.MetadataResult{
			Name:        "Arrival",
			Year:        2016,
			Overview:    "Linguist communicates with aliens.",
			PosterURL:   imgSrv.URL + "/tmdb-poster.png",
			BackdropURL: imgSrv.URL + "/tmdb-backdrop.png",
			LogoURL:     imgSrv.URL + "/tmdb-logo.png",
			ProviderIDs: map[string]string{"tmdb": "329865"},
		},
		images: []plugins.RemoteImageHit{
			{ProviderName: "TheMovieDb", Type: "Primary", URL: imgSrv.URL + "/tmdb-img.png"},
		},
	}
	fanartProv := &stubMetaAndImageProvider{
		id:       "ambra.builtin.fanart",
		name:     "Fanart.tv",
		priority: 30,
		kinds:    []plugins.Kind{plugins.KindImage},
		images: []plugins.RemoteImageHit{
			{ProviderName: "Fanart", Type: "Primary", URL: imgSrv.URL + "/fanart-poster.png"},
			{ProviderName: "Fanart", Type: "Backdrop", URL: imgSrv.URL + "/fanart-bg.png"},
			{ProviderName: "Fanart", Type: "Logo", URL: imgSrv.URL + "/fanart-logo.png"},
		},
	}
	doubanProv := &stubMetaAndImageProvider{
		id:       "ambra.builtin.douban",
		name:     "Douban 豆瓣刮削器",
		priority: 20,
		kinds:    []plugins.Kind{plugins.KindImage},
		images: []plugins.RemoteImageHit{
			{ProviderName: "Douban", Type: "Primary", URL: imgSrv.URL + "/douban-poster.png"},
		},
	}

	reg := plugins.NewRegistry()
	reg.Register(tmdbProv)
	reg.Register(fanartProv)
	reg.Register(doubanProv)

	sc := New(repo, reg, eventbus.New(), cfg)
	sc.SetHTTPClient(imgSrv.Client())

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{mediaDir})
	if err != nil {
		t.Fatal(err)
	}
	rec := &sqlite.ItemRecord{
		ID:        guid.New(),
		LibraryID: lib.ID,
		ParentID:  lib.ID,
		Type:      "Movie",
		MediaType: "Video",
		Name:      "Arrival",
		Path:      moviePath,
	}
	if err := repo.UpsertItem(ctx, rec); err != nil {
		t.Fatal(err)
	}

	// 1. Default options (omitted ImageFetchers/MetadataSavers): TMDB poster + local NFO written.
	metaDef := sc.fetchLibraryMetadataFiltered(ctx, lib, plugins.MediaQuery{ItemType: "Movie", Title: "Arrival"}, false)
	if metaDef == nil || metaDef.PosterURL != imgSrv.URL+"/tmdb-poster.png" {
		t.Fatalf("expected default TMDB poster, got %+v", metaDef)
	}
	if fanartProv.imageCalls.Load() != 0 {
		t.Fatalf("expected 0 extra image provider calls under default config, got %d", fanartProv.imageCalls.Load())
	}

	// 2. DisabledImageFetchers=["TheMovieDb"] strips TMDB images and falls back to enabled image providers.
	libDisTMDB, err := repo.UpdateLibraryOptions(ctx, lib.ID, map[string]any{
		"TypeOptions": []map[string]any{
			{
				"Type":                  "Movie",
				"DisabledImageFetchers": []string{"TheMovieDb"},
				"ImageFetcherOrder":     []string{"Fanart.tv", "Douban"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	orderedImgProvs := sc.imageProvidersForLibrary(libDisTMDB, "Movie")
	if len(orderedImgProvs) != 2 || orderedImgProvs[0].Manifest().ID != "ambra.builtin.fanart" {
		t.Fatalf("expected Fanart first then Douban, got %+v", orderedImgProvs)
	}
	metaFanart := sc.fetchLibraryMetadataFiltered(ctx, libDisTMDB, plugins.MediaQuery{ItemType: "Movie", Title: "Arrival"}, false)
	if metaFanart == nil || metaFanart.Name != "Arrival" {
		t.Fatalf("expected TMDB metadata preserved, got %+v", metaFanart)
	}
	if metaFanart.PosterURL != imgSrv.URL+"/fanart-poster.png" || metaFanart.BackdropURL != imgSrv.URL+"/fanart-bg.png" || metaFanart.LogoURL != imgSrv.URL+"/fanart-logo.png" {
		t.Fatalf("expected Fanart artwork when TMDB image fetcher disabled, got poster=%q bg=%q logo=%q", metaFanart.PosterURL, metaFanart.BackdropURL, metaFanart.LogoURL)
	}

	// 3. Explicit empty ImageFetchers=[] disables all remote image fetching and download.
	libNoImgs, err := repo.UpdateLibraryOptions(ctx, lib.ID, map[string]any{
		"TypeOptions": []map[string]any{
			{
				"Type":          "Movie",
				"ImageFetchers": []string{},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	metaNoImg := sc.fetchLibraryMetadataFiltered(ctx, libNoImgs, plugins.MediaQuery{ItemType: "Movie", Title: "Arrival"}, false)
	if metaNoImg == nil || metaNoImg.PosterURL != "" || metaNoImg.BackdropURL != "" || metaNoImg.LogoURL != "" {
		t.Fatalf("expected all remote image URLs stripped when ImageFetchers=[], got %+v", metaNoImg)
	}
	if saved := sc.downloadAndSaveRemoteImagesForce(ctx, rec, &plugins.MetadataResult{PosterURL: imgSrv.URL + "/tmdb-poster.png"}, true); saved {
		t.Fatal("expected downloadAndSaveRemoteImagesForce to return false when ImageFetchers=[]")
	}

	// 4. MetadataSavers=[] disables local NFO writes even when SaveLocalMetadata=true.
	nfoPath := filepath.Join(mediaDir, "Arrival (2016).nfo")
	_, err = repo.UpdateLibraryOptions(ctx, lib.ID, map[string]any{
		"SaveLocalMetadata": true,
		"MetadataSavers":    []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	sc.writeLocalNFO(ctx, rec, metaDef, true)
	if _, statErr := os.Stat(nfoPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected no NFO written when MetadataSavers=[], statErr=%v", statErr)
	}

	// 5. TypeOptions MetadataSavers disabling Nfo via object form also skips NFO.
	_, err = repo.UpdateLibraryOptions(ctx, lib.ID, map[string]any{
		"MetadataSavers": nil,
		"TypeOptions": []map[string]any{
			{
				"Type": "Movie",
				"MetadataSavers": []map[string]any{
					{"Name": "Nfo", "Enabled": false},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sc.writeLocalNFO(ctx, rec, metaDef, true)
	if _, statErr := os.Stat(nfoPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected no NFO written when Nfo MetadataSaver disabled, statErr=%v", statErr)
	}

	// 6. Explicitly enabling Nfo writes local NFO.
	_, err = repo.UpdateLibraryOptions(ctx, lib.ID, map[string]any{
		"MetadataSavers": []string{"Nfo"},
		"TypeOptions":    []map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	sc.writeLocalNFO(ctx, rec, metaDef, true)
	if info, statErr := os.Stat(nfoPath); statErr != nil || info.Size() == 0 {
		t.Fatalf("expected NFO written when MetadataSavers=[Nfo], statErr=%v", statErr)
	}

	// 7. Top-level ImageFetchers object form, DisabledImageFetchers, ImageFetcherOrder with unranked provider, and DisabledMetadataSavers.
	libTopImg, err := repo.UpdateLibraryOptions(ctx, lib.ID, map[string]any{
		"TypeOptions": []map[string]any{},
		"ImageFetchers": []map[string]any{
			{"Name": "Douban", "Enabled": true},
			{"Name": "TheMovieDb", "Enabled": false},
		},
		"ImageFetcherOrder":      []string{"Douban"},
		"DisabledMetadataSavers": []string{"Nfo"},
		"MetadataSavers":         nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	topProvs := sc.imageProvidersForLibrary(libTopImg, "Movie")
	if len(topProvs) != 1 || topProvs[0].Manifest().ID != "ambra.builtin.douban" {
		t.Fatalf("expected only Douban image provider, got %+v", topProvs)
	}
	if shouldSaveLocalNFOForLibrary(libTopImg, "Movie") {
		t.Fatal("expected DisabledMetadataSavers=[Nfo] to disable local NFO")
	}

	// Ordering with one ranked and one unranked provider.
	libOrder, err := repo.UpdateLibraryOptions(ctx, lib.ID, map[string]any{
		"ImageFetchers":     nil,
		"ImageFetcherOrder": []string{"Fanart.tv"},
	})
	if err != nil {
		t.Fatal(err)
	}
	orderedAll := sc.imageProvidersForLibrary(libOrder, "Movie")
	if len(orderedAll) < 2 || orderedAll[0].Manifest().ID != "ambra.builtin.fanart" {
		t.Fatalf("expected Fanart ranked first ahead of unranked providers, got %+v", orderedAll)
	}

	// Alias normalization coverage for additional built-in providers.
	for in, want := range map[string]string{
		"Douban":  "douban",
		"Bangumi": "bangumi",
		"Fanart":  "fanart",
		"OMDb":    "omdb",
	} {
		if got := normalizeFetcherAlias(in); got != want {
			t.Fatalf("normalizeFetcherAlias(%q)=%q want %q", in, got, want)
		}
	}

	// Nil registry guard for imageProvidersForLibrary.
	if (&Scanner{}).imageProvidersForLibrary(lib, "Movie") != nil {
		t.Fatal("expected nil imageProvidersForLibrary with nil registry")
	}
	if !shouldSaveLocalNFOForLibrary(nil, "Movie") {
		t.Fatal("expected nil library to default shouldSaveLocalNFOForLibrary=true")
	}
}
