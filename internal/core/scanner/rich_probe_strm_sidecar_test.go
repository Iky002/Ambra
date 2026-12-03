package scanner

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/pkg/ticks"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestParseFFprobeJSONRichStreamAttributes(t *testing.T) {
	// Test DOVI Profile 5, DOVI Profile 8 (DOVIWithHDR10), HDR10Plus, HDR10, HLG, SDR, BitDepth, Profile, Level, FPS, AspectRatio, Atmos
	rawJSON := `{
		"format": {"format_name": "matroska,webm", "duration": "3600.0", "bit_rate": "25000000", "size": "1000000000"},
		"streams": [
			{
				"index": 0, "codec_type": "video", "codec_name": "hevc",
				"profile": "Main 10", "level": 153, "pix_fmt": "yuv420p10le", "bits_per_raw_sample": "10",
				"avg_frame_rate": "24000/1001", "display_aspect_ratio": "16:9",
				"width": 3840, "height": 2160, "color_transfer": "smpte2084",
				"disposition": {"default": 1},
				"side_data_list": [{"side_data_type": "DOVI configuration record", "dv_profile": 8}]
			},
			{
				"index": 1, "codec_type": "video", "codec_name": "hevc",
				"profile": "Main 10", "level": 150, "pix_fmt": "yuv420p10le",
				"avg_frame_rate": "0/0", "r_frame_rate": "25/1",
				"width": 1920, "height": 1080,
				"side_data_list": [{"side_data_type": "DOVI configuration record", "dv_profile": 5}]
			},
			{
				"index": 2, "codec_type": "video", "codec_name": "hevc",
				"pix_fmt": "yuv420p12le", "avg_frame_rate": "30",
				"width": 1920, "height": 1080, "color_transfer": "smpte2084",
				"side_data_list": [{"side_data_type": "HDR Dynamic Metadata SMPTE2094-40 (HDR10+)"}]
			},
			{
				"index": 3, "codec_type": "video", "codec_name": "h264",
				"pix_fmt": "yuv420p", "width": 1280, "height": 720, "color_transfer": "arib-std-b67"
			},
			{
				"index": 4, "codec_type": "audio", "codec_name": "truehd",
				"profile": "Dolby TrueHD + Dolby Atmos", "channels": 8, "channel_layout": "7.1",
				"sample_rate": "48000", "disposition": {"default": 1},
				"tags": {"language": "eng", "title": "English Atmos"}
			}
		]
	}`

	res, err := ParseFFprobeJSON([]byte(rawJSON))
	if err != nil {
		t.Fatalf("ParseFFprobeJSON failed: %v", err)
	}
	if len(res.Streams) != 5 {
		t.Fatalf("expected 5 streams, got %d", len(res.Streams))
	}

	s0 := res.Streams[0]
	if s0.VideoRangeType != "DOVIWithHDR10" || s0.BitDepth != 10 || s0.Profile != "Main 10" ||
		s0.Level == nil || *s0.Level != 153 || s0.AspectRatio != "16:9" ||
		s0.AverageFrameRate == nil || math.Abs(*s0.AverageFrameRate-23.976) > 0.01 {
		t.Fatalf("unexpected DOVIWithHDR10 stream: %+v", s0)
	}

	s1 := res.Streams[1]
	if s1.VideoRangeType != "DOVI" || s1.BitDepth != 10 || s1.AverageFrameRate == nil || *s1.AverageFrameRate != 25 || s1.AspectRatio != "16:9" {
		t.Fatalf("unexpected DOVI P5 stream: %+v", s1)
	}

	s2 := res.Streams[2]
	if s2.VideoRangeType != "HDR10Plus" || s2.BitDepth != 12 || s2.AverageFrameRate == nil || *s2.AverageFrameRate != 30 {
		t.Fatalf("unexpected HDR10Plus stream: %+v", s2)
	}

	s3 := res.Streams[3]
	if s3.VideoRangeType != "HLG" || s3.BitDepth != 8 {
		t.Fatalf("unexpected HLG stream: %+v", s3)
	}

	s4 := res.Streams[4]
	if s4.AudioSpatialFormat != "DolbyAtmos" || s4.ChannelLayout != "7.1" || s4.AudioLayout != "atmos" {
		t.Fatalf("unexpected Atmos audio stream: %+v", s4)
	}
}

func TestClassifyChapterMarkersMultilingual(t *testing.T) {
	chapters := []sqlite.ChapterRecord{
		{StartPositionTicks: 0, Name: "Prologue"},
		{StartPositionTicks: ticks.FromSeconds(60), Name: "Opening Theme"},
		{StartPositionTicks: ticks.FromSeconds(150), Name: "Part A"},
		{StartPositionTicks: ticks.FromSeconds(1200), Name: "片尾曲"},
	}
	ClassifyChapterMarkers(chapters)
	if chapters[0].MarkerType != "" {
		t.Fatalf("expected empty marker for Prologue, got %q", chapters[0].MarkerType)
	}
	if chapters[1].MarkerType != "IntroStart" {
		t.Fatalf("expected IntroStart for Opening Theme, got %q", chapters[1].MarkerType)
	}
	if chapters[2].MarkerType != "IntroEnd" {
		t.Fatalf("expected IntroEnd for chapter following intro, got %q", chapters[2].MarkerType)
	}
	if chapters[3].MarkerType != "CreditsStart" {
		t.Fatalf("expected CreditsStart for 片尾曲, got %q", chapters[3].MarkerType)
	}

	// Japanese & Chinese intro/credits
	jpChapters := []sqlite.ChapterRecord{
		{StartPositionTicks: 0, Name: "オープニング"},
		{StartPositionTicks: ticks.FromSeconds(90), Name: "本編"},
		{StartPositionTicks: ticks.FromSeconds(1300), Name: "エンディング"},
	}
	ClassifyChapterMarkers(jpChapters)
	if jpChapters[0].MarkerType != "IntroStart" || jpChapters[1].MarkerType != "IntroEnd" || jpChapters[2].MarkerType != "CreditsStart" {
		t.Fatalf("unexpected JP chapter markers: %+v", jpChapters)
	}
	ClassifyChapterMarkers(nil)
}

func TestStrmSidecarNFOAndMediaInfoAndLibraryChangedGUIDs(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	store, err := sqlite.Open(filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	repo := sqlite.NewLibraryRepo(store)
	bus := eventbus.New()
	cfg := config.Default(tmp)
	reg := plugins.NewRegistry()
	sc := New(repo, reg, bus, cfg)
	sc.SetProber(NewDisabledProber())

	var evMu sync.Mutex
	var events []map[string]any
	discoveryCh := make(chan map[string]any, 4)
	cleanupCh := make(chan map[string]any, 4)
	bus.Subscribe(eventbus.EventLibraryChanged, func(_ context.Context, ev eventbus.Event) {
		if m, ok := ev.Payload.(map[string]any); ok {
			evMu.Lock()
			events = append(events, m)
			evMu.Unlock()
			switch m["Phase"] {
			case "discovery":
				discoveryCh <- m
			case "cleanup":
				cleanupCh <- m
			}
		}
	})

	mediaDir := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. .strm with sidecar .nfo <fileinfo><streamdetails>
	strmNFO := filepath.Join(mediaDir, "Alpha (2024).strm")
	_ = os.WriteFile(strmNFO, []byte("https://cdn.example.com/alpha.mkv\n"), 0o644)
	_ = os.WriteFile(filepath.Join(mediaDir, "Alpha (2024).nfo"), []byte(`<movie>
		<title>Alpha</title>
		<fileinfo><streamdetails>
			<video><codec>hevc</codec><width>3840</width><height>2160</height><aspect>16:9</aspect><durationinseconds>7200</durationinseconds><hdrtype>HDR10</hdrtype><bitdepth>10</bitdepth></video>
			<audio><codec>eac3</codec><language>eng</language><channels>6</channels></audio>
			<subtitle><language>chi</language></subtitle>
		</streamdetails></fileinfo>
	</movie>`), 0o644)

	// 2. .strm with sidecar -mediainfo.json (MediaInfo media.track format)
	strmMI := filepath.Join(mediaDir, "Beta (2024).strm")
	_ = os.WriteFile(strmMI, []byte("https://cdn.example.com/beta.mkv\n"), 0o644)
	_ = os.WriteFile(filepath.Join(mediaDir, "Beta (2024)-mediainfo.json"), []byte(`{
		"media": {
			"track": [
				{"@type": "General", "Format": "Matroska", "Duration": "5400.5", "FileSize": "8000000000", "OverallBitRate": "12000000"},
				{"@type": "Video", "Format": "HEVC", "Width": "3840", "Height": "2160", "BitDepth": "10", "FrameRate": "23.976", "HDR_Format": "Dolby Vision", "HDR_Format_Profile": "dvhe.08"},
				{"@type": "Audio", "Format": "E-AC-3", "Format_Commercial_IfAny": "Dolby Digital Plus with Dolby Atmos", "Channels": "6", "Language": "eng", "SamplingRate": "48000"},
				{"@type": "Text", "Format": "ASS", "Language": "chi"}
			]
		}
	}`), 0o644)

	// 3. .strm with sidecar .mediainfo.json (flat MoviePilot/Symedia format)
	strmFlat := filepath.Join(mediaDir, "Gamma (2024).strm")
	_ = os.WriteFile(strmFlat, []byte("https://cdn.example.com/gamma.mp4\n"), 0o644)
	_ = os.WriteFile(filepath.Join(mediaDir, "Gamma (2024).mediainfo.json"), []byte(`{
		"duration": 6000,
		"width": 1920,
		"height": 1080,
		"video_codec": "h264",
		"audio_codec": "aac",
		"video_range": "HLG",
		"channels": 2,
		"audio_layout": "stereo"
	}`), 0o644)

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{mediaDir})
	if err != nil {
		t.Fatal(err)
	}
	stats, err := sc.ScanLibrary(ctx, lib.ID)
	if err != nil {
		t.Fatalf("ScanLibrary failed: %v", err)
	}
	if stats.ItemsAdded != 3 || len(stats.AddedItemIDs) != 3 {
		t.Fatalf("expected 3 added items and 3 AddedItemIDs, got %+v", stats)
	}

	// Verify Alpha (.nfo streamdetails)
	alphaRec, err := repo.FindItemByMediaSourcePath(ctx, lib.ID, strmNFO)
	if err != nil {
		t.Fatalf("FindItemByMediaSourcePath(Alpha): %v", err)
	}
	if alphaRec.RuntimeTicks == nil || *alphaRec.RuntimeTicks != ticks.FromSeconds(7200) {
		t.Fatalf("expected Alpha RuntimeTicks=7200s, got %v", alphaRec.RuntimeTicks)
	}
	alphaSrcs, err := repo.GetMediaSourcesByItemID(ctx, alphaRec.ID)
	if err != nil || len(alphaSrcs) == 0 || len(alphaSrcs[0].Streams) < 2 {
		t.Fatalf("unexpected Alpha media sources: %+v err=%v", alphaSrcs, err)
	}
	if alphaSrcs[0].Streams[0].Codec != "hevc" || alphaSrcs[0].Streams[0].Width != 3840 || alphaSrcs[0].Streams[0].VideoRange != "HDR10" {
		t.Fatalf("unexpected Alpha video stream: %+v", alphaSrcs[0].Streams[0])
	}

	// Verify Beta (-mediainfo.json media.track)
	betaRec, err := repo.FindItemByMediaSourcePath(ctx, lib.ID, strmMI)
	if err != nil {
		t.Fatalf("FindItemByMediaSourcePath(Beta): %v", err)
	}
	betaSrcs, err := repo.GetMediaSourcesByItemID(ctx, betaRec.ID)
	if err != nil || len(betaSrcs) == 0 || len(betaSrcs[0].Streams) < 2 {
		t.Fatalf("unexpected Beta media sources: %+v err=%v", betaSrcs, err)
	}
	if betaSrcs[0].Streams[0].VideoRangeType != "DOVIWithHDR10" || betaSrcs[0].Streams[1].AudioSpatialFormat != "DolbyAtmos" {
		t.Fatalf("unexpected Beta streams: %+v", betaSrcs[0].Streams)
	}

	// Verify Gamma (.mediainfo.json flat)
	gammaRec, err := repo.FindItemByMediaSourcePath(ctx, lib.ID, strmFlat)
	if err != nil {
		t.Fatalf("FindItemByMediaSourcePath(Gamma): %v", err)
	}
	if gammaRec.RuntimeTicks == nil || *gammaRec.RuntimeTicks != ticks.FromSeconds(6000) {
		t.Fatalf("expected Gamma RuntimeTicks=6000s, got %v", gammaRec.RuntimeTicks)
	}

	select {
	case <-discoveryCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for discovery EventLibraryChanged")
	}

	// Remove Gamma and verify LibraryChanged emits real GUID in ItemsRemoved
	if err := os.Remove(strmFlat); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ScanPath(ctx, lib.ID, strmFlat); err != nil {
		t.Fatalf("ScanPath(deleted Gamma): %v", err)
	}
	select {
	case <-cleanupCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cleanup EventLibraryChanged")
	}

	evMu.Lock()
	defer evMu.Unlock()
	foundAddedGUIDs := false
	foundRemovedGUID := false
	for _, ev := range events {
		if added, ok := ev["ItemsAdded"].([]string); ok && len(added) == 3 {
			foundAddedGUIDs = true
		}
		if removed, ok := ev["ItemsRemoved"].([]string); ok {
			for _, id := range removed {
				if id == gammaRec.ID {
					foundRemovedGUID = true
				}
			}
		}
	}
	if !foundAddedGUIDs {
		t.Fatalf("expected LibraryChanged event with 3 []string ItemsAdded GUIDs, got events=%+v", events)
	}
	if !foundRemovedGUID {
		t.Fatalf("expected LibraryChanged event with Gamma GUID %q in ItemsRemoved, got events=%+v", gammaRec.ID, events)
	}
}
