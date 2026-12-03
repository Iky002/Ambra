package playback

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestDecodeSubtitleToUTF8AndServeLocalCJK(t *testing.T) {
	if got := DecodeSubtitleToUTF8(nil, ""); got != nil {
		t.Fatalf("expected nil for empty input, got %v", got)
	}

	tmp := t.TempDir()

	// 1. GB18030 .srt -> passthrough and VTT conversion
	chsSRT := "1\r\n00:00:01,000 --> 00:00:04,000\r\n你好世界，欢迎观看简体中文字幕。\r\n\r\n"
	gbBytes, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte(chsSRT))
	if err != nil {
		t.Fatalf("encode GB18030: %v", err)
	}
	gbPath := filepath.Join(tmp, "movie.chs.srt")
	if err := os.WriteFile(gbPath, gbBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	ct, outSRT, err := ServeSubtitle(gbPath, "srt", 0)
	if err != nil || !strings.Contains(ct, "charset=utf-8") {
		t.Fatalf("ServeSubtitle GB18030 passthrough failed: ct=%q err=%v", ct, err)
	}
	if !utf8.Valid(outSRT) || !strings.Contains(string(outSRT), "你好世界，欢迎观看简体中文字幕。") {
		t.Fatalf("expected clean UTF-8 Simplified Chinese, got %q", string(outSRT))
	}
	_, outVTT, err := ServeSubtitleWithVTTTimeMap(gbPath, "vtt", 0, true)
	if err != nil || !strings.Contains(string(outVTT), "你好世界，欢迎观看简体中文字幕。") || !strings.Contains(string(outVTT), "X-TIMESTAMP-MAP") {
		t.Fatalf("ServeSubtitleWithVTTTimeMap GB18030->VTT failed: err=%v out=%q", err, string(outVTT))
	}

	// 2. Big5 .srt (with CHT filename hint and without hint)
	chtSRT := "1\r\n00:00:02,000 --> 00:00:05,000\r\n歡迎觀看繁體中文字幕，謝謝大家！\r\n\r\n"
	big5Bytes, err := traditionalchinese.Big5.NewEncoder().Bytes([]byte(chtSRT))
	if err != nil {
		t.Fatalf("encode Big5: %v", err)
	}
	big5Path := filepath.Join(tmp, "movie.cht.srt")
	if err := os.WriteFile(big5Path, big5Bytes, 0o644); err != nil {
		t.Fatal(err)
	}
	_, outBig5, err := ServeSubtitle(big5Path, "srt", 0)
	if err != nil || !strings.Contains(string(outBig5), "歡迎觀看繁體中文字幕") {
		t.Fatalf("ServeSubtitle Big5 failed: err=%v out=%q", err, string(outBig5))
	}
	// Also test heuristic Big5 without langHint
	decodedBig5NoHint := DecodeSubtitleToUTF8(big5Bytes, "")
	if !utf8.Valid(decodedBig5NoHint) || !strings.Contains(string(decodedBig5NoHint), "歡迎觀看繁體中文字幕") {
		t.Fatalf("DecodeSubtitleToUTF8 Big5 without hint failed: %q", string(decodedBig5NoHint))
	}

	// 3. UTF-16LE with BOM, UTF-16BE with BOM, BOM-less UTF-16LE, BOM-less UTF-16BE
	utf16LEBOM, err := unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewEncoder().Bytes([]byte(chsSRT))
	if err != nil {
		t.Fatal(err)
	}
	utf16BEBOM, err := unicode.UTF16(unicode.BigEndian, unicode.UseBOM).NewEncoder().Bytes([]byte(chsSRT))
	if err != nil {
		t.Fatal(err)
	}
	utf16LENoBOM, err := unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM).NewEncoder().Bytes([]byte(chsSRT))
	if err != nil {
		t.Fatal(err)
	}
	utf16BENoBOM, err := unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM).NewEncoder().Bytes([]byte(chsSRT))
	if err != nil {
		t.Fatal(err)
	}
	for name, payload := range map[string][]byte{
		"utf16le_bom":   utf16LEBOM,
		"utf16be_bom":   utf16BEBOM,
		"utf16le_nobom": utf16LENoBOM,
		"utf16be_nobom": utf16BENoBOM,
	} {
		p := filepath.Join(tmp, name+".srt")
		if err := os.WriteFile(p, payload, 0o644); err != nil {
			t.Fatal(err)
		}
		_, out, err := ServeSubtitle(p, "vtt", 0)
		if err != nil || !strings.Contains(string(out), "你好世界") {
			t.Fatalf("%s decode failed: err=%v out=%q", name, err, string(out))
		}
	}

	// 4. UTF-8 BOM stripped on plain .sub and invalid UTF-8 with BOM fallback
	utf8BOMSub := append([]byte{0xEF, 0xBB, 0xBF}, []byte("{10}{50}Hello\n")...)
	subPath := filepath.Join(tmp, "movie.sub")
	if err := os.WriteFile(subPath, utf8BOMSub, 0o644); err != nil {
		t.Fatal(err)
	}
	_, outSub, err := ServeSubtitle(subPath, "sub", 0)
	if err != nil || string(outSub) != "{10}{50}Hello\n" {
		t.Fatalf("expected UTF-8 BOM stripped on .sub, got %q err=%v", string(outSub), err)
	}
	// UTF-8 BOM prefix followed by GB18030 bytes
	bomPlusGB := append([]byte{0xEF, 0xBB, 0xBF}, gbBytes...)
	if got := string(DecodeSubtitleToUTF8(bomPlusGB, "zh-CN")); !strings.Contains(got, "你好世界") {
		t.Fatalf("expected BOM+GB18030 decoded, got %q", got)
	}

	// 5. Binary PGS (.sup) must remain untouched
	pgsBytes := []byte{0x50, 0x47, 0x00, 0xFF, 0xFE, 0x80, 0x00, 0x01}
	pgsPath := filepath.Join(tmp, "movie.sup")
	if err := os.WriteFile(pgsPath, pgsBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	_, outPGS, err := ServeSubtitle(pgsPath, "sup", 0)
	if err != nil || string(outPGS) != string(pgsBytes) {
		t.Fatalf("expected binary PGS untouched, got %x err=%v", outPGS, err)
	}
}

func TestPickForcedSubtitleDoesNotFallbackToWrongLanguage(t *testing.T) {
	streams := []dto.MediaStream{
		{Type: "Video", Index: 0, Codec: "h264"},
		{Type: "Audio", Index: 1, Codec: "aac", Language: "chi", IsDefault: true},
		{Type: "Subtitle", Index: 2, Codec: "srt", Language: "eng", Title: "English Forced", IsForced: true},
		{Type: "Subtitle", Index: 3, Codec: "srt", Language: "jpn", Title: "Japanese Forced", IsForced: true},
	}

	// OnlyForced with targetLang zh-CN should return nil (NOT fall back to eng forced[0])
	resOnlyForced := SelectDefaultTracks(TrackSelectionInput{
		Streams:           streams,
		UserConfig:        &dto.UserConfiguration{SubtitleMode: "OnlyForced", SubtitleLanguagePreference: "zh-CN"},
		ServerDefaultLang: "zh-CN",
	})
	if resOnlyForced.SubtitleStreamIndex != nil {
		t.Fatalf("expected nil forced subtitle when no zh-CN forced exists, got %d", *resOnlyForced.SubtitleStreamIndex)
	}

	// Smart mode with matching Chinese audio + no Chinese forced subtitle -> nil
	resSmart := SelectDefaultTracks(TrackSelectionInput{
		Streams: streams,
		UserConfig: &dto.UserConfiguration{
			AudioLanguagePreference:    "zh-CN",
			SubtitleLanguagePreference: "zh-CN",
			SubtitleMode:               "Smart",
		},
		ServerDefaultLang: "zh-CN",
	})
	if resSmart.SubtitleStreamIndex != nil {
		t.Fatalf("expected nil in Smart mode when no matching forced subtitle exists, got %d", *resSmart.SubtitleStreamIndex)
	}

	// OnlyForced with matching jpn target -> returns 3
	resMatch := SelectDefaultTracks(TrackSelectionInput{
		Streams:           streams,
		UserConfig:        &dto.UserConfiguration{SubtitleMode: "OnlyForced", SubtitleLanguagePreference: "jpn"},
		ServerDefaultLang: "zh-CN",
	})
	if resMatch.SubtitleStreamIndex == nil || *resMatch.SubtitleStreamIndex != 3 {
		t.Fatalf("expected jpn forced subtitle 3, got %v", resMatch.SubtitleStreamIndex)
	}

	// Direct call with empty targetLang still returns forced[0]
	if got := pickForcedSubtitle(streams[2:], ""); got == nil || *got != 2 {
		t.Fatalf("expected forced[0] (2) when targetLang is empty, got %v", got)
	}
}

func TestCodecProfilesContainerProfilesAndTranscodeReasons(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	repo := sqlite.NewLibraryRepo(store)
	eng := New(repo, nil, config.Default(tmp))

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}

	level51 := 153.0
	fps := 23.976
	item := &sqlite.ItemRecord{
		ID:        "moviehevc10bit000000000000000001",
		LibraryID: lib.ID,
		ParentID:  lib.ID,
		Type:      "Movie",
		MediaType: "Video",
		Name:      "HEVC 10bit DOVI",
		SortName:  "hevc 10bit dovi",
		Container: "mkv",
		Path:      filepath.Join(tmp, "hevc.mkv"),
		Etag:      "etag1",
	}
	if err := repo.UpsertItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceMediaSourcesAndStreams(ctx, item.ID, []sqlite.MediaSourceRecord{{
		ID:                   "mshevc10bit000000000000000000001",
		ItemID:               item.ID,
		Name:                 "4K DOVI",
		Path:                 item.Path,
		Protocol:             "File",
		Container:            "mkv",
		Bitrate:              20_000_000,
		SupportsDirectPlay:   true,
		SupportsDirectStream: true,
		SupportsTranscoding:  true,
		Streams: []sqlite.MediaStreamRecord{
			{
				StreamIndex:      0,
				StreamType:       "Video",
				Codec:            "hevc",
				Width:            3840,
				Height:           2160,
				BitDepth:         10,
				Profile:          "Main 10",
				Level:            &level51,
				AverageFrameRate: &fps,
				AspectRatio:      "16:9",
				VideoRange:       "DolbyVision",
				VideoRangeType:   "DOVI",
				IsDefault:        true,
			},
			{
				StreamIndex:        1,
				StreamType:         "Audio",
				Codec:              "eac3",
				Channels:           6,
				AudioLayout:        "5.1",
				AudioSpatialFormat: "DolbyAtmos",
				IsDefault:          true,
			},
		},
	}}); err != nil {
		t.Fatal(err)
	}

	// 1. Video CodecProfile failing BitDepth, Level, Profile, VideoRangeType -> Full Transcode + fmp4 TranscodingProfile
	resp, details, err := eng.Decide(ctx, item.ID, PlaybackInfoRequest{
		DeviceProfile: &DeviceProfile{
			Name: "StrictPlayer",
			DirectPlayProfiles: []DirectPlayProfile{
				{Type: "Video", Container: "mkv,mp4", VideoCodec: "hevc,h264", AudioCodec: "eac3,aac"},
			},
			CodecProfiles: []CodecProfile{
				{
					Type:  "Video",
					Codec: "hevc",
					Conditions: []ProfileCondition{
						{Condition: "LessThanEqual", Property: "VideoBitDepth", Value: "8", IsRequired: true},
						{Condition: "LessThanEqual", Property: "VideoLevel", Value: "120", IsRequired: true},
						{Condition: "Equals", Property: "VideoProfile", Value: "Main", IsRequired: true},
						{Condition: "NotEquals", Property: "VideoRangeType", Value: "DOVI", IsRequired: true},
					},
				},
			},
			TranscodingProfiles: []TranscodingProfile{
				{Type: "Video", Protocol: "hls", Container: "fmp4", VideoCodec: "h264", AudioCodec: "aac"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if details[0].PlayMethod != PlayMethodTranscode {
		t.Fatalf("expected PlayMethodTranscode, got %s", details[0].PlayMethod)
	}
	ms := resp.MediaSources[0]
	if ms.TranscodingSubProtocol != "hls" || ms.TranscodingContainer != "mp4" {
		t.Fatalf("expected hls/mp4 from fmp4 TranscodingProfile, got %q/%q", ms.TranscodingSubProtocol, ms.TranscodingContainer)
	}
	reasonSet := make(map[string]bool)
	for _, r := range ms.TranscodeReasons {
		reasonSet[r] = true
	}
	for _, want := range []string{
		"VideoBitDepthNotSupported",
		"VideoLevelNotSupported",
		"VideoProfileNotSupported",
		"VideoRangeTypeNotSupported",
	} {
		if !reasonSet[want] {
			t.Fatalf("expected TranscodeReason %q in %v", want, ms.TranscodeReasons)
		}
	}

	// 2. Audio CodecProfile (AudioChannels <= 2) + ContainerProfile -> DirectStream with ts default + AudioChannelsNotSupported
	respDS, detailsDS, err := eng.Decide(ctx, item.ID, PlaybackInfoRequest{
		DeviceProfile: &DeviceProfile{
			Name: "StereoOnlyPlayer",
			DirectPlayProfiles: []DirectPlayProfile{
				{Type: "Video", Container: "mkv", VideoCodec: "hevc", AudioCodec: "eac3"},
			},
			CodecProfiles: []CodecProfile{
				{
					Type:  "VideoAudio",
					Codec: "eac3",
					Conditions: []ProfileCondition{
						{Condition: "LessThanEqual", Property: "AudioChannels", Value: "2", IsRequired: true},
					},
				},
			},
			ContainerProfiles: []ContainerProfile{
				{
					Type:      "Video",
					Container: "mkv",
					Conditions: []ProfileCondition{
						{Condition: "LessThanEqual", Property: "Width", Value: "1920", IsRequired: true},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if detailsDS[0].PlayMethod != PlayMethodDirectStream {
		t.Fatalf("expected PlayMethodDirectStream, got %s", detailsDS[0].PlayMethod)
	}
	msDS := respDS.MediaSources[0]
	if msDS.TranscodingSubProtocol != "hls" || msDS.TranscodingContainer != "ts" {
		t.Fatalf("expected default hls/ts, got %q/%q", msDS.TranscodingSubProtocol, msDS.TranscodingContainer)
	}
	joined := strings.Join(msDS.TranscodeReasons, ",")
	if !strings.Contains(joined, "AudioChannelsNotSupported") || !strings.Contains(joined, "ContainerNotSupported") {
		t.Fatalf("expected AudioChannelsNotSupported and ContainerNotSupported, got %v", msDS.TranscodeReasons)
	}

	// 3. Bitrate exceeded + GreaterThanEqual condition passing -> ContainerBitrateExceedsLimit
	respBR, detailsBR, err := eng.Decide(ctx, item.ID, PlaybackInfoRequest{
		MaxStreamingBitrate: 5_000_000,
		DeviceProfile: &DeviceProfile{
			Name: "LowBitratePlayer",
			DirectPlayProfiles: []DirectPlayProfile{
				{Type: "Video", Container: "mkv", VideoCodec: "hevc", AudioCodec: "eac3"},
			},
			CodecProfiles: []CodecProfile{
				{
					Type:  "Video",
					Codec: "hevc",
					Conditions: []ProfileCondition{
						{Condition: "GreaterThanEqual", Property: "Height", Value: "720", IsRequired: false},
						{Condition: "EqualsAny", Property: "VideoRangeType", Value: "SDR|HDR10|DOVI", IsRequired: false},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if detailsBR[0].PlayMethod != PlayMethodTranscode {
		t.Fatalf("expected PlayMethodTranscode for bitrate limit, got %s", detailsBR[0].PlayMethod)
	}
	if len(respBR.MediaSources[0].TranscodeReasons) == 0 || respBR.MediaSources[0].TranscodeReasons[0] != "ContainerBitrateExceedsLimit" {
		t.Fatalf("expected ContainerBitrateExceedsLimit, got %v", respBR.MediaSources[0].TranscodeReasons)
	}

	// 4. Audio item with unsupported codec + TranscodingProfiles
	audioItem := &sqlite.ItemRecord{
		ID:        "audioflac00000000000000000000001",
		LibraryID: lib.ID,
		ParentID:  lib.ID,
		Type:      "Audio",
		MediaType: "Audio",
		Name:      "Track",
		SortName:  "track",
		Container: "flac",
		Path:      filepath.Join(tmp, "track.flac"),
		Etag:      "etag2",
	}
	if err := repo.UpsertItem(ctx, audioItem); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceMediaSourcesAndStreams(ctx, audioItem.ID, []sqlite.MediaSourceRecord{{
		ID:                   "msaudio0000000000000000000000001",
		ItemID:               audioItem.ID,
		Name:                 "FLAC",
		Path:                 audioItem.Path,
		Protocol:             "File",
		Container:            "flac",
		SupportsDirectPlay:   true,
		SupportsDirectStream: true,
		SupportsTranscoding:  true,
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 0, StreamType: "Audio", Codec: "flac", Channels: 6, IsDefault: true},
		},
	}}); err != nil {
		t.Fatal(err)
	}
	respAudio, detAudio, err := eng.Decide(ctx, audioItem.ID, PlaybackInfoRequest{
		DeviceProfile: &DeviceProfile{
			Name: "WebAudio",
			DirectPlayProfiles: []DirectPlayProfile{
				{Type: "Audio", Container: "mp3", AudioCodec: "mp3"},
			},
			TranscodingProfiles: []TranscodingProfile{
				{Type: "Audio", Protocol: "http", Container: "mp3", AudioCodec: "mp3"},
			},
		},
	})
	if err != nil || detAudio[0].PlayMethod != PlayMethodTranscode {
		t.Fatalf("expected audio transcode, got det=%+v err=%v", detAudio, err)
	}
	if respAudio.MediaSources[0].TranscodingSubProtocol != "http" || respAudio.MediaSources[0].TranscodingContainer != "mp3" {
		t.Fatalf("expected http/mp3 from audio TranscodingProfile, got %q/%q",
			respAudio.MediaSources[0].TranscodingSubProtocol, respAudio.MediaSources[0].TranscodingContainer)
	}
	if len(respAudio.MediaSources[0].TranscodeReasons) < 2 {
		t.Fatalf("expected ContainerNotSupported & AudioCodecNotSupported, got %v", respAudio.MediaSources[0].TranscodeReasons)
	}

	// 5. Additional profile condition branches: ApplyConditions, missing IsRequired property,
	// NotEquals/Equals pipe-list, numeric Equals, VideoRange fallback, and unknown operator.
	videoOnlyRange := &dto.MediaStream{Type: "Video", Codec: "hevc", Width: 1920, Height: 1080, VideoRange: "DolbyVision"}
	audioEmpty := &dto.MediaStream{Type: "Audio", Codec: "aac", Channels: 2}
	vOK, aOK, condReasons := evaluateCodecProfiles("Video", "mkv", "hevc", "aac", videoOnlyRange, audioEmpty, []CodecProfile{
		{
			Type:            "Video",
			Codec:           "hevc",
			ApplyConditions: []ProfileCondition{{Condition: "Equals", Property: "Width", Value: "3840"}}, // does not apply
			Conditions:      []ProfileCondition{{Condition: "Equals", Property: "Height", Value: "720"}},
		},
		{
			Type:  "Video",
			Codec: "hevc",
			Conditions: []ProfileCondition{
				{Condition: "NotEquals", Property: "VideoRangeType", Value: "DOVI|DOVIWithHDR10", IsRequired: true},
				{Condition: "Equals", Property: "VideoBitDepth", Value: "8", IsRequired: true},
				{Condition: "Equals", Property: "Width", Value: "1920"},
				{Condition: "UnknownOp", Property: "Height", Value: "1080"},
			},
		},
		{
			Type:  "Audio",
			Codec: "aac",
			Conditions: []ProfileCondition{
				{Condition: "LessThanEqual", Property: "AudioChannels", Value: "2"},
				{Condition: "NotEquals", Property: "AudioChannels", Value: "6|8"},
			},
		},
	})
	if vOK || !aOK || len(condReasons) < 2 {
		t.Fatalf("expected vOK=false aOK=true with >=2 reasons, got vOK=%v aOK=%v reasons=%v", vOK, aOK, condReasons)
	}

	// Cover Config(), playMethodSortRank, and CJK scoring edge cases
	if eng.Config() == nil {
		t.Fatal("expected non-nil Engine.Config()")
	}
	var nilEng *Engine
	if nilEng.Config() != nil {
		t.Fatal("expected nil Config() on nil Engine")
	}
	if playMethodSortRank(PlayMethodDirectPlay) >= playMethodSortRank(PlayMethodDirectStream) ||
		playMethodSortRank(PlayMethodDirectStream) >= playMethodSortRank(PlayMethodTranscode) ||
		playMethodSortRank(PlayMethodTranscode) >= playMethodSortRank("") {
		t.Fatal("unexpected playMethodSortRank ordering")
	}
	if scoreDecodedCJK([]byte("字幕\uE001\u0085\xff")) >= scoreDecodedCJK([]byte("字幕世界")) {
		t.Fatal("expected PUA/C1/RuneError to score lower than clean CJK")
	}
	if countReplacementRunes([]byte("ok\xff")) != 1 {
		t.Fatal("expected 1 replacement rune")
	}
	if _, ok := detectBOMLessUTF16([]byte{0x00, 0x41}); ok {
		t.Fatal("expected short buffer not detected as UTF-16")
	}
}
