package compatmedia

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

type stubDynamicPlugin struct {
	manifest plugins.Manifest
}

func (p *stubDynamicPlugin) Manifest() plugins.Manifest   { return p.manifest }
func (p *stubDynamicPlugin) Configure(map[string]any) error { return nil }

func TestUpdateItemFullMetadataEditorFields(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	lib, err := env.repo.CreateLibrary(ctx, "TV", "tvshows", []string{env.tmpDir})
	if err != nil {
		t.Fatal(err)
	}
	ep := &sqlite.ItemRecord{
		ID:        guid.New(),
		LibraryID: lib.ID,
		ParentID:  lib.ID,
		Type:      "Episode",
		MediaType: "Video",
		Name:      "Old Episode Title",
	}
	if err := env.repo.UpsertItem(ctx, ep); err != nil {
		t.Fatal(err)
	}

	payload := `{
		"Name": "Pilot Updated",
		"PremiereDate": "2024-09-29",
		"IndexNumber": 3,
		"ParentIndexNumber": 2,
		"Status": "Continuing",
		"Studios": [{"Name": "Madhouse"}],
		"People": [
			{"Name": "Atsumi Tanezaki", "Role": "Frieren", "Type": "Actor"},
			{"Name": "Keiichiro Saito", "Type": "Director"}
		],
		"Chapters": [
			{"StartPositionTicks": 0, "Name": "Intro", "MarkerType": "IntroStart"},
			{"StartPositionTicks": 900000000, "Name": "Main", "MarkerType": "IntroEnd"}
		]
	}`

	rec := doReq(env.router, http.MethodPost, "/Items/"+ep.ID, payload)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("POST /Items/{Id} expected 204, got %d %s", rec.Code, rec.Body.String())
	}

	updated, err := env.repo.GetItemRecordByID(ctx, ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Name != "Pilot Updated" {
		t.Errorf("Name = %q, want Pilot Updated", updated.Name)
	}
	if updated.PremiereDate == nil || *updated.PremiereDate <= 0 {
		t.Errorf("expected PremiereDate to be set, got %v", updated.PremiereDate)
	}
	if updated.IndexNumber == nil || *updated.IndexNumber != 3 {
		t.Errorf("IndexNumber = %v, want 3", updated.IndexNumber)
	}
	if updated.ParentIndexNumber == nil || *updated.ParentIndexNumber != 2 {
		t.Errorf("ParentIndexNumber = %v, want 2", updated.ParentIndexNumber)
	}
	if updated.Extra.Status != "Continuing" {
		t.Errorf("Status = %q, want Continuing", updated.Extra.Status)
	}
	if len(updated.Extra.Chapters) != 2 || updated.Extra.Chapters[0].MarkerType != "IntroStart" || updated.Extra.Chapters[1].MarkerType != "IntroEnd" {
		t.Errorf("unexpected Chapters: %+v", updated.Extra.Chapters)
	}

	people, err := env.repo.GetPeopleByItemID(ctx, ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(people) != 2 || people[0].Name != "Atsumi Tanezaki" || people[0].Role != "Frieren" || people[1].Type != "Director" {
		t.Errorf("unexpected People: %+v", people)
	}

	_, studios, _, err := env.repo.GetTaxonomiesByItemID(ctx, ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(studios) != 1 || studios[0] != "Madhouse" {
		t.Errorf("unexpected Studios: %+v", studios)
	}

	// Clearing Status with null/empty clears Extra.Status
	recClear := doReq(env.router, http.MethodPost, "/Items/"+ep.ID, `{"Status": ""}`)
	if recClear.Code != http.StatusNoContent {
		t.Fatalf("clear Status expected 204, got %d", recClear.Code)
	}
	afterClear, _ := env.repo.GetItemRecordByID(ctx, ep.ID)
	if afterClear.Extra.Status != "" {
		t.Errorf("expected cleared Status, got %q", afterClear.Extra.Status)
	}
}

func TestLibrariesAvailableOptionsDynamicPlugins(t *testing.T) {
	env := newTestEnv(t)

	// Register metadata, image, subtitle, disabled, and local_nfo plugins
	env.reg.Register(&stubDynamicPlugin{manifest: plugins.Manifest{
		ID: "douban", Name: "Douban", Version: "1.0.0", Enabled: true,
		Kinds: []plugins.Kind{plugins.KindMetadata},
	}})
	env.reg.Register(&stubDynamicPlugin{manifest: plugins.Manifest{
		ID: "bangumi", Name: "Bangumi", Version: "1.0.0", Enabled: true,
		Kinds: []plugins.Kind{plugins.KindMetadata},
	}})
	env.reg.Register(&stubDynamicPlugin{manifest: plugins.Manifest{
		ID: "fanart", Name: "Fanart", Version: "1.0.0", Enabled: true,
		Kinds: []plugins.Kind{plugins.KindImage},
	}})
	env.reg.Register(&stubDynamicPlugin{manifest: plugins.Manifest{
		ID: "assrt", Name: "Assrt", Version: "1.0.0", Enabled: true,
		Kinds: []plugins.Kind{plugins.KindSubtitle},
	}})
	env.reg.Register(&stubDynamicPlugin{manifest: plugins.Manifest{
		ID: "zimuku", Name: "Zimuku", Version: "1.0.0", Enabled: true,
		Kinds: []plugins.Kind{plugins.KindSubtitle},
	}})
	env.reg.Register(&stubDynamicPlugin{manifest: plugins.Manifest{
		ID: "local_nfo", Name: "Local NFO", Version: "1.0.0", Enabled: true,
		Kinds: []plugins.Kind{plugins.KindMetadata},
	}})
	env.reg.Register(&stubDynamicPlugin{manifest: plugins.Manifest{
		ID: "disabled_sub", Name: "DisabledSub", Version: "1.0.0", Enabled: false,
		Kinds: []plugins.Kind{plugins.KindSubtitle},
	}})

	rec := doReq(env.router, http.MethodGet, "/Libraries/AvailableOptions", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /Libraries/AvailableOptions status=%d body=%s", rec.Code, rec.Body.String())
	}

	var resp struct {
		SubtitleFetchers []struct {
			Name string `json:"Name"`
		} `json:"SubtitleFetchers"`
		TypeOptions []struct {
			Type                string   `json:"Type"`
			SupportedImageTypes []string `json:"SupportedImageTypes"`
			MetadataFetchers    []struct {
				Name string `json:"Name"`
			} `json:"MetadataFetchers"`
			ImageFetchers []struct {
				Name string `json:"Name"`
			} `json:"ImageFetchers"`
		} `json:"TypeOptions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}

	hasName := func(list []struct {
		Name string `json:"Name"`
	}, want string) bool {
		for _, item := range list {
			if item.Name == want {
				return true
			}
		}
		return false
	}

	if !hasName(resp.SubtitleFetchers, "Assrt") || !hasName(resp.SubtitleFetchers, "Zimuku") {
		t.Errorf("expected Assrt and Zimuku in SubtitleFetchers, got %+v", resp.SubtitleFetchers)
	}
	if hasName(resp.SubtitleFetchers, "DisabledSub") {
		t.Errorf("disabled plugin must not appear in SubtitleFetchers: %+v", resp.SubtitleFetchers)
	}
	if len(resp.TypeOptions) < 2 {
		t.Fatalf("expected Movie and Series TypeOptions, got %+v", resp.TypeOptions)
	}
	movieOpts := resp.TypeOptions[0]
	if !hasName(movieOpts.MetadataFetchers, "Douban") || !hasName(movieOpts.MetadataFetchers, "Bangumi") {
		t.Errorf("expected Douban and Bangumi in MetadataFetchers, got %+v", movieOpts.MetadataFetchers)
	}
	if hasName(movieOpts.MetadataFetchers, "Local NFO") {
		t.Errorf("local_nfo must not appear in online MetadataFetchers: %+v", movieOpts.MetadataFetchers)
	}
	if !hasName(movieOpts.ImageFetchers, "Fanart") || !hasName(movieOpts.ImageFetchers, "Douban") {
		t.Errorf("expected Fanart and Douban in ImageFetchers, got %+v", movieOpts.ImageFetchers)
	}
}

func TestAllArtworkTypesUploadAndDelete(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	lib, _ := env.repo.CreateLibrary(ctx, "Movies", "movies", []string{env.tmpDir})
	item := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "Artwork Movie",
	}
	if err := env.repo.UpsertItem(ctx, item); err != nil {
		t.Fatal(err)
	}

	pngBytes := makePNGBytes(t)
	b64 := base64.StdEncoding.EncodeToString(pngBytes)

	for _, imgType := range []string{"Logo", "Thumb", "Banner", "Art", "Disc"} {
		req := httptest.NewRequest(http.MethodPost, "/Items/"+item.ID+"/Images/"+imgType, bytes.NewBufferString(b64))
		req.Header.Set("Content-Type", "image/png")
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("POST /Items/{Id}/Images/%s expected 204, got %d %s", imgType, rec.Code, rec.Body.String())
		}

		delRec := doReq(env.router, http.MethodDelete, "/Items/"+item.ID+"/Images/"+imgType, "")
		if delRec.Code != http.StatusNoContent {
			t.Fatalf("DELETE /Items/{Id}/Images/%s expected 204, got %d %s", imgType, delRec.Code, delRec.Body.String())
		}
	}
}
