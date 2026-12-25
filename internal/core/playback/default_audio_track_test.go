package playback

import (
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
)

func TestPlayDefaultAudioTrackSelection(t *testing.T) {
	streams := []dto.MediaStream{
		{Type: "Video", Index: 0, Codec: "h264"},
		{Type: "Audio", Index: 1, Codec: "aac", Language: "jpn", Title: "Japanese"},
		{Type: "Audio", Index: 2, Codec: "aac", Language: "eng", Title: "English", IsDefault: true},
		{Type: "Audio", Index: 3, Codec: "aac", Language: "chi", Title: "Chinese"},
	}

	// 1. AudioLanguagePreference="auto": PlayDefaultAudioTrack=true picks IsDefault (2), false matches ServerDefaultLang (3)
	resAutoDefault := SelectDefaultTracks(TrackSelectionInput{
		Streams: streams,
		UserConfig: &dto.UserConfiguration{
			PlayDefaultAudioTrack:   true,
			AudioLanguagePreference: "auto",
		},
		ServerDefaultLang: "zh-CN",
	})
	if resAutoDefault.AudioStreamIndex == nil || *resAutoDefault.AudioStreamIndex != 2 {
		t.Fatalf("expected PlayDefaultAudioTrack=true + auto to pick IsDefault track 2, got %v", resAutoDefault.AudioStreamIndex)
	}

	resAutoLang := SelectDefaultTracks(TrackSelectionInput{
		Streams: streams,
		UserConfig: &dto.UserConfiguration{
			PlayDefaultAudioTrack:   false,
			AudioLanguagePreference: "auto",
		},
		ServerDefaultLang: "zh-CN",
	})
	if resAutoLang.AudioStreamIndex == nil || *resAutoLang.AudioStreamIndex != 3 {
		t.Fatalf("expected PlayDefaultAudioTrack=false + auto to match ServerDefaultLang track 3, got %v", resAutoLang.AudioStreamIndex)
	}

	// 2. Empty AudioLanguagePreference: PlayDefaultAudioTrack=true picks IsDefault (2), false falls back to first stream (1)
	resEmptyTrue := SelectDefaultTracks(TrackSelectionInput{
		Streams:    streams,
		UserConfig: &dto.UserConfiguration{PlayDefaultAudioTrack: true},
	})
	if resEmptyTrue.AudioStreamIndex == nil || *resEmptyTrue.AudioStreamIndex != 2 {
		t.Fatalf("expected PlayDefaultAudioTrack=true to pick IsDefault track 2, got %v", resEmptyTrue.AudioStreamIndex)
	}

	resEmptyFalse := SelectDefaultTracks(TrackSelectionInput{
		Streams:    streams,
		UserConfig: &dto.UserConfiguration{PlayDefaultAudioTrack: false},
	})
	if resEmptyFalse.AudioStreamIndex == nil || *resEmptyFalse.AudioStreamIndex != 1 {
		t.Fatalf("expected PlayDefaultAudioTrack=false to fall back to first audio track 1, got %v", resEmptyFalse.AudioStreamIndex)
	}

	// 3. Multiple tracks of the same explicitly preferred language: PlayDefaultAudioTrack breaks tie in favor of IsDefault
	dupLangStreams := []dto.MediaStream{
		{Type: "Audio", Index: 1, Codec: "aac", Language: "jpn", Title: "Japanese Commentary"},
		{Type: "Audio", Index: 2, Codec: "aac", Language: "jpn", Title: "Japanese Main", IsDefault: true},
	}
	resTieTrue := SelectDefaultTracks(TrackSelectionInput{
		Streams: dupLangStreams,
		UserConfig: &dto.UserConfiguration{
			PlayDefaultAudioTrack:   true,
			AudioLanguagePreference: "jpn",
		},
	})
	if resTieTrue.AudioStreamIndex == nil || *resTieTrue.AudioStreamIndex != 2 {
		t.Fatalf("expected PlayDefaultAudioTrack=true to prefer IsDefault jpn track 2, got %v", resTieTrue.AudioStreamIndex)
	}
	resTieFalse := SelectDefaultTracks(TrackSelectionInput{
		Streams: dupLangStreams,
		UserConfig: &dto.UserConfiguration{
			PlayDefaultAudioTrack:   false,
			AudioLanguagePreference: "jpn",
		},
	})
	if resTieFalse.AudioStreamIndex == nil || *resTieFalse.AudioStreamIndex != 1 {
		t.Fatalf("expected PlayDefaultAudioTrack=false to pick first jpn track 1, got %v", resTieFalse.AudioStreamIndex)
	}
}
