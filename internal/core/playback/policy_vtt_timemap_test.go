package playback

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestAuditWave1_H03_EnableMediaPlaybackAndVTTTimeMap(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "pb_wave1.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	engine := New(repo, plugins.NewRegistry(), config.Default(tmp))
	engine.SetUserRepo(userRepo)
	ctx := context.Background()

	moviePath := filepath.Join(tmp, "sample.mp4")
	_ = os.WriteFile(moviePath, []byte("MP4"), 0o644)
	itemID := guid.New()
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID:        itemID,
		LibraryID: "lib1",
		Type:      "Movie",
		Name:      "Sample",
		Container: "mp4",
		Path:      moviePath,
	})
	_ = repo.ReplaceMediaSourcesAndStreams(ctx, itemID, []sqlite.MediaSourceRecord{{
		ID:        guid.New(),
		ItemID:    itemID,
		Name:      "Sample",
		Path:      moviePath,
		Protocol:  "File",
		Container: "mp4",
	}})

	disabledPol := sqlite.DefaultUserPolicy(false)
	disabledPol.EnableMediaPlayback = false
	blockedUser := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "blocked",
		Policy: disabledPol,
		Config: sqlite.DefaultUserConfig(),
	}
	adminPol := sqlite.DefaultUserPolicy(true)
	adminPol.EnableMediaPlayback = false
	adminUser := &sqlite.UserRecord{
		ID:      guid.New(),
		Name:    "admin",
		IsAdmin: true,
		Policy:  adminPol,
		Config:  sqlite.DefaultUserConfig(),
	}
	okUser := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "viewer",
		Policy: sqlite.DefaultUserPolicy(false),
		Config: sqlite.DefaultUserConfig(),
	}
	for _, u := range []*sqlite.UserRecord{blockedUser, adminUser, okUser} {
		if err := userRepo.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}

	// 1. H-03: Non-admin with EnableMediaPlayback=false is denied with ErrPlaybackForbidden.
	if _, _, err := engine.Decide(ctx, itemID, PlaybackInfoRequest{UserID: blockedUser.ID}); !errors.Is(err, ErrPlaybackForbidden) {
		t.Fatalf("expected ErrPlaybackForbidden when EnableMediaPlayback=false, got %v", err)
	}
	if _, _, err := engine.Decide(ctx, itemID, PlaybackInfoRequest{UserID: adminUser.ID}); err != nil {
		t.Fatalf("expected admin user to bypass EnableMediaPlayback=false, got %v", err)
	}
	if _, _, err := engine.Decide(ctx, itemID, PlaybackInfoRequest{UserID: okUser.ID}); err != nil {
		t.Fatalf("expected EnableMediaPlayback=true user to succeed, got %v", err)
	}

	// 2. 3.1-7: ServeSubtitleWithVTTTimeMap injects X-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000 when requested.
	srtPath := filepath.Join(tmp, "sub.srt")
	_ = os.WriteFile(srtPath, []byte("1\n00:00:01,000 --> 00:00:03,000\nHello HLS\n"), 0o644)

	_, withMap, err := ServeSubtitleWithVTTTimeMap(srtPath, "vtt", 0, true)
	if err != nil {
		t.Fatalf("ServeSubtitleWithVTTTimeMap(true): %v", err)
	}
	if !strings.Contains(string(withMap), "X-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000") {
		t.Fatalf("expected X-TIMESTAMP-MAP header in VTT output, got:\n%s", string(withMap))
	}

	_, withoutMap, err := ServeSubtitleWithVTTTimeMap(srtPath, "vtt", 0, false)
	if err != nil {
		t.Fatalf("ServeSubtitleWithVTTTimeMap(false): %v", err)
	}
	if strings.Contains(string(withoutMap), "X-TIMESTAMP-MAP") {
		t.Fatalf("did not expect X-TIMESTAMP-MAP when addVttTimeMap=false, got:\n%s", string(withoutMap))
	}
}

func TestTier2Tier3SupportsTranscodingAndFMP4SegmentContainer(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "pb_tier23_fmp4.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	engine := New(repo, plugins.NewRegistry(), config.Default(tmp))
	engine.SetUserRepo(userRepo)
	ctx := context.Background()

	mp4Path := filepath.Join(tmp, "direct.mp4")
	mkvPath := filepath.Join(tmp, "wasm.mkv")
	_ = os.WriteFile(mp4Path, []byte("MP4"), 0o644)
	_ = os.WriteFile(mkvPath, []byte("MKV"), 0o644)

	mp4ID := guid.New()
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: mp4ID, LibraryID: "lib1", Type: "Movie", MediaType: "Video", Name: "Direct", Container: "mp4", Path: mp4Path,
	})
	_ = repo.ReplaceMediaSourcesAndStreams(ctx, mp4ID, []sqlite.MediaSourceRecord{{
		ID: guid.New(), ItemID: mp4ID, Name: "Direct", Path: mp4Path, Protocol: "File", Container: "mp4",
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 0, StreamType: "Video", Codec: "h264"},
			{StreamIndex: 1, StreamType: "Audio", Codec: "aac"},
		},
	}})

	mkvID := guid.New()
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: mkvID, LibraryID: "lib1", Type: "Movie", MediaType: "Video", Name: "WASM", Container: "mkv", Path: mkvPath,
	})
	_ = repo.ReplaceMediaSourcesAndStreams(ctx, mkvID, []sqlite.MediaSourceRecord{{
		ID: guid.New(), ItemID: mkvID, Name: "WASM", Path: mkvPath, Protocol: "File", Container: "mkv",
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 0, StreamType: "Video", Codec: "hevc"},
			{StreamIndex: 1, StreamType: "Audio", Codec: "aac"},
		},
	}})

	// Non-admin user with default policy (EnableVideoPlaybackTranscoding=false)
	noTCUser := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "no-tc",
		Policy: sqlite.DefaultUserPolicy(false),
		Config: sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, noTCUser); err != nil {
		t.Fatal(err)
	}
	adminUser := &sqlite.UserRecord{
		ID:      guid.New(),
		Name:    "admin",
		IsAdmin: true,
		Policy:  sqlite.DefaultUserPolicy(true),
		Config:  sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, adminUser); err != nil {
		t.Fatal(err)
	}

	// Tier 2 DirectPlay: non-admin with EnableVideoPlaybackTranscoding=false must get SupportsTranscoding=false
	dpProfile := &DeviceProfile{
		DirectPlayProfiles: []DirectPlayProfile{{Type: "Video", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac"}},
	}
	resp, details, err := engine.Decide(ctx, mp4ID, PlaybackInfoRequest{UserID: noTCUser.ID, DeviceProfile: dpProfile})
	if err != nil {
		t.Fatalf("Decide Tier 2: %v", err)
	}
	if details[0].PlayMethod != PlayMethodDirectPlay {
		t.Fatalf("expected DirectPlay, got %s", details[0].PlayMethod)
	}
	if resp.MediaSources[0].SupportsTranscoding {
		t.Fatal("expected Tier 2 DirectPlay SupportsTranscoding=false when EnableVideoPlaybackTranscoding=false")
	}

	// Tier 3 ClientWASM: non-admin with EnableVideoPlaybackTranscoding=false must get SupportsTranscoding=false
	wasmProfile := &DeviceProfile{
		SupportsClientWASM: true,
		DirectPlayProfiles: []DirectPlayProfile{{Type: "Video", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac"}},
	}
	respWasm, detailsWasm, err := engine.Decide(ctx, mkvID, PlaybackInfoRequest{UserID: noTCUser.ID, DeviceProfile: wasmProfile})
	if err != nil {
		t.Fatalf("Decide Tier 3: %v", err)
	}
	if detailsWasm[0].PlayMethod != PlayMethodClientWASM {
		t.Fatalf("expected ClientWASM, got %s", detailsWasm[0].PlayMethod)
	}
	if respWasm.MediaSources[0].SupportsTranscoding {
		t.Fatal("expected Tier 3 ClientWASM SupportsTranscoding=false when EnableVideoPlaybackTranscoding=false")
	}

	// Tier 4 & Tier 5 with fMP4 TranscodingProfile must append SegmentContainer=mp4 to TranscodingUrl
	fmp4Profile := &DeviceProfile{
		DirectPlayProfiles: []DirectPlayProfile{{Type: "Video", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac"}},
		TranscodingProfiles: []TranscodingProfile{{
			Type: "Video", Protocol: "hls", Container: "fmp4", VideoCodec: "h264", AudioCodec: "aac",
		}},
	}
	// Tier 5 (hevc mkv -> h264 fmp4 transcode for admin)
	respT5, detailsT5, err := engine.Decide(ctx, mkvID, PlaybackInfoRequest{UserID: adminUser.ID, DeviceProfile: fmp4Profile})
	if err != nil {
		t.Fatalf("Decide Tier 5 fmp4: %v", err)
	}
	if detailsT5[0].PlayMethod != PlayMethodTranscode {
		t.Fatalf("expected Transcode, got %s", detailsT5[0].PlayMethod)
	}
	if !strings.Contains(respT5.MediaSources[0].TranscodingUrl, "SegmentContainer=mp4") {
		t.Fatalf("expected Tier 5 TranscodingUrl to contain SegmentContainer=mp4, got %q", respT5.MediaSources[0].TranscodingUrl)
	}

	// Tier 4 DirectStream (h264 mkv -> copy fmp4 remux)
	mkvH264ID := guid.New()
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: mkvH264ID, LibraryID: "lib1", Type: "Movie", MediaType: "Video", Name: "Remux", Container: "mkv", Path: mkvPath,
	})
	_ = repo.ReplaceMediaSourcesAndStreams(ctx, mkvH264ID, []sqlite.MediaSourceRecord{{
		ID: guid.New(), ItemID: mkvH264ID, Name: "Remux", Path: mkvPath, Protocol: "File", Container: "mkv",
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 0, StreamType: "Video", Codec: "h264"},
			{StreamIndex: 1, StreamType: "Audio", Codec: "aac"},
		},
	}})
	respT4, detailsT4, err := engine.Decide(ctx, mkvH264ID, PlaybackInfoRequest{UserID: adminUser.ID, DeviceProfile: fmp4Profile})
	if err != nil {
		t.Fatalf("Decide Tier 4 fmp4: %v", err)
	}
	if detailsT4[0].PlayMethod != PlayMethodDirectStream {
		t.Fatalf("expected DirectStream, got %s", detailsT4[0].PlayMethod)
	}
	if !strings.Contains(respT4.MediaSources[0].TranscodingUrl, "SegmentContainer=mp4") {
		t.Fatalf("expected Tier 4 TranscodingUrl to contain SegmentContainer=mp4, got %q", respT4.MediaSources[0].TranscodingUrl)
	}
}

