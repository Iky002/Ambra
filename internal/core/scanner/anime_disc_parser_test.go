package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestVideoExtensionsAndProviderTags(t *testing.T) {
	for _, ext := range []string{".m4v", ".mpg", ".mpeg", ".rmvb", ".flv", ".wmv", ".iso"} {
		if !IsVideoFile("movie" + ext) {
			t.Errorf("IsVideoFile(movie%s) = false, want true", ext)
		}
		if !IsVideoFile("MOVIE" + ext) {
			t.Errorf("IsVideoFile(MOVIE%s) = false, want true", ext)
		}
	}

	m1 := ParseMovieName("肖申克的救赎 (1994) [douban-1292052].mkv")
	if m1.Title != "肖申克的救赎" || m1.Year != 1994 || m1.ProviderIDs["Douban"] != "1292052" {
		t.Fatalf("unexpected Douban parse: %+v", m1)
	}

	m2 := ParseMovieName("葬送的芙莉莲 {bangumi-400602}.mkv")
	if m2.Title != "葬送的芙莉莲" || m2.ProviderIDs["Bangumi"] != "400602" {
		t.Fatalf("unexpected Bangumi parse: %+v", m2)
	}

	m3 := ParseMovieName("Frieren (bgm=400602) [tmdb-209867].mkv")
	if m3.Title != "Frieren" || m3.ProviderIDs["Bangumi"] != "400602" || m3.ProviderIDs["tmdb"] != "209867" {
		t.Fatalf("unexpected bgm+tmdb parse: %+v", m3)
	}
}

func TestMovieStackingTagStripping(t *testing.T) {
	cases := []struct {
		input     string
		wantTitle string
		wantYear  int
	}{
		{"Inception.2010.CD1.mkv", "Inception", 2010},
		{"Inception.CD2.mkv", "Inception", 0},
		{"The.Lord.of.the.Rings.Part1.2001.1080p.mkv", "The Lord of the Rings", 2001},
		{"The.Lord.of.the.Rings.Part2.mkv", "The Lord of the Rings", 0},
		{"Avatar.Disc1.BluRay.mkv", "Avatar", 0},
		{"Avatar.Disc2.mkv", "Avatar", 0},
		{"Dune.Part.Two.2024.2160p.mkv", "Dune Part Two", 2024},
	}
	for _, tc := range cases {
		got := ParseMovieName(tc.input)
		if got.Title != tc.wantTitle || got.Year != tc.wantYear {
			t.Errorf("ParseMovieName(%q) = {Title:%q Year:%d}, want {Title:%q Year:%d}",
				tc.input, got.Title, got.Year, tc.wantTitle, tc.wantYear)
		}
	}
}

func TestParseEpisodePath_AnimeChineseMultiEpisodeAndSpecials(t *testing.T) {
	cases := []struct {
		name       string
		path       string
		forceTV    bool
		wantIsEp   bool
		wantSeason int
		wantEp     int
		wantEpEnd  int
	}{
		{
			name:       "4-digit anime episode",
			path:       "/tv/One Piece/Season 01/One.Piece.S01E1050.1080p.mkv",
			wantIsEp:   true,
			wantSeason: 1,
			wantEp:     1050,
		},
		{
			name:       "Multi-episode S01E01-E02",
			path:       "/tv/Show/Season 01/Show.S01E01-E02.Pilot.mkv",
			wantIsEp:   true,
			wantSeason: 1,
			wantEp:     1,
			wantEpEnd:  2,
		},
		{
			name:       "Multi-episode S01E01-02",
			path:       "/tv/Show/Season 01/Show.S01E01-02.mkv",
			wantIsEp:   true,
			wantSeason: 1,
			wantEp:     1,
			wantEpEnd:  2,
		},
		{
			name:       "Multi-episode S01E01E02",
			path:       "/tv/Show/Season 01/Show.S01E01E02.mkv",
			wantIsEp:   true,
			wantSeason: 1,
			wantEp:     1,
			wantEpEnd:  2,
		},
		{
			name:       "Chinese episode 第01集",
			path:       "/tv/三体/第01集.mkv",
			wantIsEp:   true,
			wantSeason: 1,
			wantEp:     1,
		},
		{
			name:       "Chinese episode 第1话",
			path:       "/tv/鬼灭之刃/第1话 残酷.mkv",
			wantIsEp:   true,
			wantSeason: 1,
			wantEp:     1,
		},
		{
			name:       "Chinese traditional 第01話 with range",
			path:       "/tv/進擊的巨人/第01-02話.mkv",
			wantIsEp:   true,
			wantSeason: 1,
			wantEp:     1,
			wantEpEnd:  2,
		},
		{
			name:       "Explicit EP01",
			path:       "/tv/Frieren/Frieren EP01 1080p.mkv",
			wantIsEp:   true,
			wantSeason: 1,
			wantEp:     1,
		},
		{
			name:       "Explicit E1050",
			path:       "/tv/Detective Conan/E1050-1051.mkv",
			wantIsEp:   true,
			wantSeason: 1,
			wantEp:     1050,
			wantEpEnd:  1051,
		},
		{
			name:       "Fansub dash episode",
			path:       "/tv/Frieren/[SubGroup] Frieren - 01 [1080p].mkv",
			wantIsEp:   true,
			wantSeason: 1,
			wantEp:     1,
		},
		{
			name:       "Fansub bracket episode",
			path:       "/tv/Frieren/[SubGroup][Frieren][05][1080p].mkv",
			wantIsEp:   true,
			wantSeason: 1,
			wantEp:     5,
		},
		{
			name:       "Fansub fullwidth bracket episode",
			path:       "/tv/葬送的芙莉莲/【字幕组】葬送的芙莉莲【12】.mkv",
			wantIsEp:   true,
			wantSeason: 1,
			wantEp:     12,
		},
		{
			name:       "Special SP01",
			path:       "/tv/Frieren/Season 01/Frieren SP01.mkv",
			wantIsEp:   true,
			wantSeason: 0,
			wantEp:     1,
		},
		{
			name:       "Special OVA02",
			path:       "/tv/Steins Gate/Steins Gate OVA02.mkv",
			wantIsEp:   true,
			wantSeason: 0,
			wantEp:     2,
		},
		{
			name:       "Special OAD03",
			path:       "/tv/Attack on Titan/OAD03.mkv",
			wantIsEp:   true,
			wantSeason: 0,
			wantEp:     3,
		},
		{
			name:     "Year in brackets is not fansub episode",
			path:     "/movies/[2024] Dune.mkv",
			wantIsEp: false,
		},
		{
			name:     "Resolution in brackets is not fansub episode",
			path:     "/movies/Inception [1080].mkv",
			wantIsEp: false,
		},
		{
			name:     "Year after dash is not fansub episode",
			path:     "/movies/Movie - 2023.mkv",
			wantIsEp: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseEpisodePath("/tv", tc.path, tc.forceTV)
			if got.IsEpisode != tc.wantIsEp {
				t.Fatalf("IsEpisode = %v, want %v (got=%+v)", got.IsEpisode, tc.wantIsEp, got)
			}
			if !tc.wantIsEp {
				return
			}
			if got.SeasonNumber != tc.wantSeason || got.EpisodeNumber != tc.wantEp || got.EpisodeEndNumber != tc.wantEpEnd {
				t.Errorf("got S%02dE%d (end=%d), want S%02dE%d (end=%d)",
					got.SeasonNumber, got.EpisodeNumber, got.EpisodeEndNumber,
					tc.wantSeason, tc.wantEp, tc.wantEpEnd)
			}
		})
	}
}

func TestBDMVAndVIDEOTSDiscDiscovery(t *testing.T) {
	tmp := t.TempDir()
	libRoot := filepath.Join(tmp, "movies")

	// 1. Blu-ray BDMV/STREAM layout with multiple .m2ts fragments
	bdStreamDir := filepath.Join(libRoot, "Inception (2010)", "BDMV", "STREAM")
	if err := os.MkdirAll(bdStreamDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bdSmall := filepath.Join(bdStreamDir, "00000.m2ts")
	bdMain := filepath.Join(bdStreamDir, "00001.m2ts")
	bdExtra := filepath.Join(bdStreamDir, "00002.m2ts")
	_ = os.WriteFile(bdSmall, make([]byte, 128), 0o644)
	_ = os.WriteFile(bdMain, make([]byte, 4096), 0o644)
	_ = os.WriteFile(bdExtra, make([]byte, 512), 0o644)

	// 2. DVD VIDEO_TS layout with menu + VTS_*.VOB files
	dvdDir := filepath.Join(libRoot, "The Matrix (1999)", "VIDEO_TS")
	if err := os.MkdirAll(dvdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dvdDir, "VIDEO_TS.VOB"), make([]byte, 8192), 0o644) // menu VOB ignored
	dvdSmall := filepath.Join(dvdDir, "VTS_01_0.VOB")
	dvdMain := filepath.Join(dvdDir, "VTS_01_1.VOB")
	_ = os.WriteFile(dvdSmall, make([]byte, 256), 0o644)
	_ = os.WriteFile(dvdMain, make([]byte, 2048), 0o644)

	// Verify ParseMoviePath directly
	bdParsed := ParseMoviePath(libRoot, bdMain)
	if bdParsed.Title != "Inception" || bdParsed.Year != 2010 {
		t.Fatalf("ParseMoviePath(BDMV) = %+v, want Inception (2010)", bdParsed)
	}
	dvdParsed := ParseMoviePath(libRoot, dvdMain)
	if dvdParsed.Title != "The Matrix" || dvdParsed.Year != 1999 {
		t.Fatalf("ParseMoviePath(VIDEO_TS) = %+v, want The Matrix (1999)", dvdParsed)
	}

	// Verify full progressive scan indexes only 2 movies (the 2 main features) and skips all fragments
	store, err := sqlite.Open(filepath.Join(tmp, "disc_scan.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	cfg := config.Default(tmp)
	cfg.FFprobePath = "/nonexistent/ffprobe"
	reg := plugins.NewRegistry()
	bus := eventbus.New()
	sc := New(repo, reg, bus, cfg)

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{libRoot})
	if err != nil {
		t.Fatal(err)
	}

	stats, err := sc.ScanLibrary(ctx, lib.ID)
	if err != nil {
		t.Fatalf("ScanLibrary: %v", err)
	}
	if stats.ItemsAdded != 2 {
		t.Fatalf("expected exactly 2 movies added (BDMV + VIDEO_TS), got %d (stats=%+v)", stats.ItemsAdded, stats)
	}

	items, err := repo.ListLibraryItemPaths(ctx, lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 indexed paths, got %d: %+v", len(items), items)
	}
	if _, ok := items[bdMain]; !ok {
		t.Errorf("expected BDMV main feature %q to be indexed", bdMain)
	}
	if _, ok := items[dvdMain]; !ok {
		t.Errorf("expected VIDEO_TS main feature %q to be indexed", dvdMain)
	}
	if _, ok := items[bdSmall]; ok {
		t.Errorf("BDMV fragment %q must not be indexed", bdSmall)
	}
	if _, ok := items[dvdSmall]; ok {
		t.Errorf("VIDEO_TS fragment %q must not be indexed", dvdSmall)
	}
}
