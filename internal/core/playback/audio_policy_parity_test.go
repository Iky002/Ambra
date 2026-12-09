package playback

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestAudioTranscodingPolicyParityAndCopyCodec(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "pb_audio_policy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	eng := New(repo, plugins.NewRegistry(), config.Default(tmp))
	eng.SetUserRepo(userRepo)

	// Default non-admin user: EnablePlaybackRemuxing=true, EnableAudioPlaybackTranscoding=false, EnableVideoPlaybackTranscoding=false
	defaultUser := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "viewer",
		Policy: sqlite.DefaultUserPolicy(false),
		Config: sqlite.DefaultUserConfig(),
	}
	videoOnlyPol := sqlite.DefaultUserPolicy(false)
	videoOnlyPol.EnableVideoPlaybackTranscoding = true
	videoOnlyPol.EnableAudioPlaybackTranscoding = false
	videoOnlyUser := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "video-only",
		Policy: videoOnlyPol,
		Config: sqlite.DefaultUserConfig(),
	}
	fullTCPol := sqlite.DefaultUserPolicy(false)
	fullTCPol.EnableVideoPlaybackTranscoding = true
	fullTCPol.EnableAudioPlaybackTranscoding = true
	fullTCUser := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "full-tc",
		Policy: fullTCPol,
		Config: sqlite.DefaultUserConfig(),
	}
	adminUser := &sqlite.UserRecord{
		ID:      guid.New(),
		Name:    "admin",
		IsAdmin: true,
		Policy:  sqlite.DefaultUserPolicy(true),
		Config:  sqlite.DefaultUserConfig(),
	}
	for _, u := range []*sqlite.UserRecord{defaultUser, videoOnlyUser, fullTCUser, adminUser} {
		if err := userRepo.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}

	addVideoItem := func(name, container, vCodec, aCodec string, aChannels int) string {
		t.Helper()
		id := guid.New()
		msID := guid.New()
		_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
			ID: id, LibraryID: "lib1", Type: "Movie", MediaType: "Video",
			Name: name, Container: container, Path: filepath.Join(tmp, name+"."+container),
		})
		_ = repo.ReplaceMediaSourcesAndStreams(ctx, id, []sqlite.MediaSourceRecord{{
			ID: msID, ItemID: id, Name: name, Path: filepath.Join(tmp, name+"."+container),
			Protocol: "File", Container: container, Bitrate: 5_000_000,
			Streams: []sqlite.MediaStreamRecord{
				{MediaSourceID: msID, ItemID: id, StreamIndex: 0, StreamType: "Video", Codec: vCodec, Width: 1920, Height: 1080},
				{MediaSourceID: msID, ItemID: id, StreamIndex: 1, StreamType: "Audio", Codec: aCodec, Channels: aChannels, IsDefault: true},
			},
		}})
		return id
	}

	mkvH264AAC := addVideoItem("mkv-aac", "mkv", "h264", "aac", 2)
	mkvH264AAC51 := addVideoItem("mkv-aac51", "mkv", "h264", "aac", 6)
	mkvH264MP3 := addVideoItem("mkv-mp3", "mkv", "h264", "mp3", 2)
	mkvH264AC3 := addVideoItem("mkv-ac3", "mkv", "h264", "ac3", 6)
	mkvH264DTS := addVideoItem("mkv-dts", "mkv", "h264", "dts", 6)
	mkvHEVCAAC := addVideoItem("mkv-hevc-aac", "mkv", "hevc", "aac", 2)
	mkvHEVCDTS := addVideoItem("mkv-hevc-dts", "mkv", "hevc", "dts", 6)

	browserProfile := &DeviceProfile{
		Name: "Generic Browser",
		DirectPlayProfiles: []DirectPlayProfile{
			{Type: "Video", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac,mp3"},
		},
	}
	browserStereoProfile := &DeviceProfile{
		Name: "Stereo Browser",
		DirectPlayProfiles: []DirectPlayProfile{
			{Type: "Video", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac"},
		},
		CodecProfiles: []CodecProfile{
			{
				Type:  "VideoAudio",
				Codec: "aac",
				Conditions: []ProfileCondition{
					{Condition: "LessThanEqual", Property: "AudioChannels", Value: "2"},
				},
			},
		},
	}
	appleTVProfile := &DeviceProfile{
		Name: "Apple TV",
		DirectPlayProfiles: []DirectPlayProfile{
			{Type: "Video", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac,ac3,eac3"},
		},
		TranscodingProfiles: []TranscodingProfile{
			{Type: "Video", Container: "ts", VideoCodec: "h264", AudioCodec: "aac,ac3,eac3", Protocol: "hls"},
		},
	}

	// 1. Default non-admin user (EnableAudioPlaybackTranscoding=false) playing MKV H.264+AAC -> DirectStream with AudioCodec=copy
	resp, det, err := eng.Decide(ctx, mkvH264AAC, PlaybackInfoRequest{
		UserID:        defaultUser.ID,
		DeviceProfile: browserProfile,
	})
	if err != nil {
		t.Fatal(err)
	}
	if det[0].PlayMethod != PlayMethodDirectStream || !resp.MediaSources[0].SupportsDirectStream {
		t.Fatalf("expected DirectStream for MKV H.264+AAC, got %+v", det[0])
	}
	if !strings.Contains(resp.MediaSources[0].TranscodingUrl, "VideoCodec=copy&AudioCodec=copy") {
		t.Fatalf("expected VideoCodec=copy&AudioCodec=copy, got %q", resp.MediaSources[0].TranscodingUrl)
	}

	// 2. MKV H.264+MP3 on browser supporting mp3 -> DirectStream with AudioCodec=copy
	respMP3, detMP3, err := eng.Decide(ctx, mkvH264MP3, PlaybackInfoRequest{
		UserID:        defaultUser.ID,
		DeviceProfile: browserProfile,
	})
	if err != nil || detMP3[0].PlayMethod != PlayMethodDirectStream || !strings.Contains(respMP3.MediaSources[0].TranscodingUrl, "AudioCodec=copy") {
		t.Fatalf("expected DirectStream AudioCodec=copy for mp3, got det=%+v url=%q err=%v", detMP3, respMP3.MediaSources[0].TranscodingUrl, err)
	}

	// 3. MKV H.264+AC3 on Apple TV profile supporting ac3 -> DirectStream with AudioCodec=copy even with EnableAudioPlaybackTranscoding=false
	respATV, detATV, err := eng.Decide(ctx, mkvH264AC3, PlaybackInfoRequest{
		UserID:        defaultUser.ID,
		DeviceProfile: appleTVProfile,
	})
	if err != nil || detATV[0].PlayMethod != PlayMethodDirectStream || !strings.Contains(respATV.MediaSources[0].TranscodingUrl, "AudioCodec=copy") {
		t.Fatalf("expected DirectStream AudioCodec=copy for Apple TV AC3, got det=%+v url=%q err=%v", detATV, respATV.MediaSources[0].TranscodingUrl, err)
	}

	// 4. MKV H.264+AC3 and H.264+DTS on AAC-only browser:
	//    - EnableAudioPlaybackTranscoding=false -> MUST NOT offer Tier 4 DirectStream!
	//    - EnableAudioPlaybackTranscoding=true -> offers Tier 4 DirectStream with AudioCodec=aac
	for _, id := range []string{mkvH264AC3, mkvH264DTS} {
		respNoAudio, detNoAudio, err := eng.Decide(ctx, id, PlaybackInfoRequest{
			UserID:        defaultUser.ID,
			DeviceProfile: browserProfile,
		})
		if err != nil {
			t.Fatal(err)
		}
		if detNoAudio[0].PlayMethod != "" || respNoAudio.MediaSources[0].SupportsDirectStream || respNoAudio.MediaSources[0].TranscodingUrl != "" {
			t.Fatalf("expected no DirectStream/Transcode when audio requires transcoding and EnableAudioPlaybackTranscoding=false, got det=%+v ms=%+v", detNoAudio[0], respNoAudio.MediaSources[0])
		}

		respWithAudio, detWithAudio, err := eng.Decide(ctx, id, PlaybackInfoRequest{
			UserID:        fullTCUser.ID,
			DeviceProfile: browserProfile,
		})
		if err != nil || detWithAudio[0].PlayMethod != PlayMethodDirectStream || !strings.Contains(respWithAudio.MediaSources[0].TranscodingUrl, "AudioCodec=aac") {
			t.Fatalf("expected DirectStream with AudioCodec=aac when audio transcoding enabled, got det=%+v url=%q err=%v", detWithAudio, respWithAudio.MediaSources[0].TranscodingUrl, err)
		}
	}

	// 5. MKV H.264+AAC 5.1 on stereo-only CodecProfile (AudioChannels <= 2): requires audio downmix transcode
	resp51NoAudio, det51NoAudio, err := eng.Decide(ctx, mkvH264AAC51, PlaybackInfoRequest{
		UserID:        defaultUser.ID,
		DeviceProfile: browserStereoProfile,
	})
	if err != nil {
		t.Fatal(err)
	}
	if det51NoAudio[0].PlayMethod != "" || resp51NoAudio.MediaSources[0].SupportsDirectStream {
		t.Fatalf("expected AAC 5.1 downmix blocked when EnableAudioPlaybackTranscoding=false, got det=%+v ms=%+v", det51NoAudio[0], resp51NoAudio.MediaSources[0])
	}
	resp51Admin, det51Admin, err := eng.Decide(ctx, mkvH264AAC51, PlaybackInfoRequest{
		UserID:        adminUser.ID,
		DeviceProfile: browserStereoProfile,
	})
	if err != nil || det51Admin[0].PlayMethod != PlayMethodDirectStream || !strings.Contains(resp51Admin.MediaSources[0].TranscodingUrl, "AudioCodec=aac") {
		t.Fatalf("expected admin AAC 5.1 downmix DirectStream with AudioCodec=aac, got det=%+v url=%q err=%v", det51Admin, resp51Admin.MediaSources[0].TranscodingUrl, err)
	}

	// 6. Tier 5 Transcode: HEVC+AAC with EnableVideoPlaybackTranscoding=true, EnableAudioPlaybackTranscoding=false -> VideoCodec=h264&AudioCodec=copy
	respHevcAAC, detHevcAAC, err := eng.Decide(ctx, mkvHEVCAAC, PlaybackInfoRequest{
		UserID:        videoOnlyUser.ID,
		DeviceProfile: browserProfile,
	})
	if err != nil || detHevcAAC[0].PlayMethod != PlayMethodTranscode {
		t.Fatalf("expected Tier 5 Transcode for HEVC+AAC with video-only user, got det=%+v err=%v", detHevcAAC, err)
	}
	if !strings.Contains(respHevcAAC.MediaSources[0].TranscodingUrl, "VideoCodec=h264&AudioCodec=copy") {
		t.Fatalf("expected VideoCodec=h264&AudioCodec=copy for HEVC+AAC, got %q", respHevcAAC.MediaSources[0].TranscodingUrl)
	}

	// 7. Tier 5 Transcode: HEVC+DTS with EnableVideoPlaybackTranscoding=true, EnableAudioPlaybackTranscoding=false -> blocked
	respHevcDTS, detHevcDTS, err := eng.Decide(ctx, mkvHEVCDTS, PlaybackInfoRequest{
		UserID:        videoOnlyUser.ID,
		DeviceProfile: browserProfile,
	})
	if err != nil {
		t.Fatal(err)
	}
	if detHevcDTS[0].PlayMethod != "" || respHevcDTS.MediaSources[0].SupportsTranscoding || respHevcDTS.MediaSources[0].TranscodingUrl != "" {
		t.Fatalf("expected HEVC+DTS blocked when EnableAudioPlaybackTranscoding=false, got det=%+v ms=%+v", detHevcDTS[0], respHevcDTS.MediaSources[0])
	}

	// 8. Audio item (FLAC) on MP3-only profile when EnableAudioPlaybackTranscoding=false -> blocked
	flacID := guid.New()
	flacMS := guid.New()
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: flacID, LibraryID: "lib1", Type: "Audio", MediaType: "Audio",
		Name: "Lossless", Container: "flac", Path: filepath.Join(tmp, "a.flac"),
	})
	_ = repo.ReplaceMediaSourcesAndStreams(ctx, flacID, []sqlite.MediaSourceRecord{{
		ID: flacMS, ItemID: flacID, Name: "Lossless", Path: filepath.Join(tmp, "a.flac"),
		Protocol: "File", Container: "flac",
		Streams: []sqlite.MediaStreamRecord{
			{MediaSourceID: flacMS, ItemID: flacID, StreamIndex: 0, StreamType: "Audio", Codec: "flac"},
		},
	}})
	mp3OnlyProfile := &DeviceProfile{
		Name: "MP3 Player",
		DirectPlayProfiles: []DirectPlayProfile{
			{Type: "Audio", Container: "mp3", AudioCodec: "mp3"},
		},
	}
	respFlac, detFlac, err := eng.Decide(ctx, flacID, PlaybackInfoRequest{
		UserID:        defaultUser.ID,
		DeviceProfile: mp3OnlyProfile,
	})
	if err != nil {
		t.Fatal(err)
	}
	if detFlac[0].PlayMethod != "" || respFlac.MediaSources[0].SupportsTranscoding || respFlac.MediaSources[0].TranscodingUrl != "" {
		t.Fatalf("expected FLAC audio transcode disabled for default user, got det=%+v ms=%+v", detFlac[0], respFlac.MediaSources[0])
	}
}
