package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
)

func TestRichMediaStreamMetaAndDTOHydrationAndMinDateLastSaved(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := Open(filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	repo := NewLibraryRepo(store)
	userRepo := NewUserRepo(store)

	admin := &UserRecord{
		ID:      "adminuser00000000000000000000001",
		Name:    "admin",
		IsAdmin: true,
		Policy:  dto.UserPolicy{IsAdministrator: true},
	}
	if err := userRepo.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	restricted := &UserRecord{
		ID:      "vieweruser0000000000000000000002",
		Name:    "viewer",
		IsAdmin: false,
		Policy: dto.UserPolicy{
			EnableContentDownloading: false,
			EnableContentDeletion:    false,
		},
	}
	if err := userRepo.CreateUser(ctx, restricted); err != nil {
		t.Fatal(err)
	}

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}

	level := 153.0
	fps := 23.976
	movie := &ItemRecord{
		ID:           "movie000000000000000000000000001",
		LibraryID:    lib.ID,
		ParentID:     lib.ID,
		Type:         "Movie",
		MediaType:    "Video",
		Name:         "Rich Movie",
		SortName:     "rich movie",
		Container:    "mkv",
		Path:         filepath.Join(tmp, "rich.mkv"),
		Etag:         "etag1",
		DateCreated:  1700000100,
		DateModified: 1700000500,
		Extra: ItemExtra{
			Status:      "Ended",
			AlbumArtist: "Composer One",
			Artists:     []string{"Artist A", "Artist B"},
			Chapters: []ChapterRecord{
				{StartPositionTicks: 0, Name: "Opening", MarkerType: "IntroStart"},
				{StartPositionTicks: 900_000_000, Name: "Main", MarkerType: "IntroEnd"},
				{StartPositionTicks: 12_000_000_000, Name: "Credits", MarkerType: "CreditsStart"},
			},
		},
	}
	if err := repo.UpsertItem(ctx, movie); err != nil {
		t.Fatal(err)
	}

	olderAudio := &ItemRecord{
		ID:           "audio000000000000000000000000002",
		LibraryID:    lib.ID,
		ParentID:     lib.ID,
		Type:         "Audio",
		MediaType:    "Audio",
		Name:         "Older Track",
		SortName:     "older track",
		Container:    "flac",
		Path:         filepath.Join(tmp, "track.flac"),
		Etag:         "etag2",
		DateCreated:  1700000000,
		DateModified: 1700000100,
	}
	if err := repo.UpsertItem(ctx, olderAudio); err != nil {
		t.Fatal(err)
	}

	ms := MediaSourceRecord{
		ID:                   "msrich00000000000000000000000001",
		ItemID:               movie.ID,
		Name:                 "4K DOVI Atmos",
		Path:                 movie.Path,
		Protocol:             "File",
		Container:            "mkv",
		SupportsDirectPlay:   true,
		SupportsDirectStream: true,
		SupportsTranscoding:  true,
		ExtraJSON:            `{"file_mtime":1700000500}`,
		Streams: []MediaStreamRecord{
			{
				StreamIndex:      0,
				StreamType:       "Video",
				Codec:            "hevc",
				Width:            3840,
				Height:           2160,
				VideoRange:       "DolbyVision",
				VideoRangeType:   "DOVIWithHDR10",
				BitDepth:         10,
				Profile:          "Main 10",
				Level:            &level,
				AverageFrameRate: &fps,
				AspectRatio:      "16:9",
				IsDefault:        true,
			},
			{
				StreamIndex:        1,
				StreamType:         "Audio",
				Codec:              "truehd",
				Channels:           8,
				AudioLayout:        "7.1",
				AudioSpatialFormat: "DolbyAtmos",
				IsDefault:          true,
			},
		},
	}
	if err := repo.UpsertMediaSourceAndStreams(ctx, movie.ID, ms); err != nil {
		t.Fatal(err)
	}

	// Verify GetMediaSourcesByItemID roundtrip preserves all stream technical metadata
	loadedSrcs, err := repo.GetMediaSourcesByItemID(ctx, movie.ID)
	if err != nil || len(loadedSrcs) != 1 || len(loadedSrcs[0].Streams) != 2 {
		t.Fatalf("GetMediaSourcesByItemID unexpected result: %+v err=%v", loadedSrcs, err)
	}
	vSt := loadedSrcs[0].Streams[0]
	if vSt.VideoRangeType != "DOVIWithHDR10" || vSt.BitDepth != 10 || vSt.Profile != "Main 10" ||
		vSt.Level == nil || *vSt.Level != 153 || vSt.AverageFrameRate == nil || *vSt.AverageFrameRate != 23.976 || vSt.AspectRatio != "16:9" {
		t.Fatalf("video stream tech meta not preserved: %+v", vSt)
	}
	aSt := loadedSrcs[0].Streams[1]
	if aSt.AudioSpatialFormat != "DolbyAtmos" || aSt.AudioLayout != "7.1" {
		t.Fatalf("audio stream tech meta not preserved: %+v", aSt)
	}

	// Verify QueryItems with MinDateLastSaved & MediaTypes + full DTO hydration for admin
	cutoff := int64(1700000400)
	items, total, err := repo.QueryItems(ctx, ItemFilter{
		ServerID:         "srv1",
		UserID:           admin.ID,
		LibraryID:        lib.ID,
		MinDateLastSaved: &cutoff,
		MediaTypes:       []string{"Video"},
		Fields:           []string{"MediaSources", "Chapters"},
	})
	if err != nil || total != 1 || len(items) != 1 {
		t.Fatalf("QueryItems(MinDateLastSaved+MediaTypes) got total=%d len=%d err=%v", total, len(items), err)
	}
	got := items[0]
	if got.Id != movie.ID || got.Status != "Ended" || !got.CanDownload || !got.CanDelete {
		t.Fatalf("unexpected admin hydrated DTO flags/status: %+v", got)
	}
	if len(got.ArtistItems) != 2 || got.ArtistItems[0].Name != "Artist A" || got.ArtistItems[0].Id == "" {
		t.Fatalf("unexpected ArtistItems: %+v", got.ArtistItems)
	}
	if len(got.AlbumArtists) != 1 || got.AlbumArtists[0].Name != "Composer One" || got.AlbumArtists[0].Id == "" {
		t.Fatalf("unexpected AlbumArtists: %+v", got.AlbumArtists)
	}
	if len(got.Chapters) != 3 || got.Chapters[0].MarkerType != "IntroStart" || got.Chapters[1].MarkerType != "IntroEnd" || got.Chapters[2].MarkerType != "CreditsStart" {
		t.Fatalf("unexpected ChapterInfo markers: %+v", got.Chapters)
	}
	if len(got.MediaStreams) != 2 || got.MediaStreams[0].VideoRangeType != "DOVIWithHDR10" ||
		got.MediaStreams[0].BitDepth != 10 || got.MediaStreams[1].AudioSpatialFormat != "DolbyAtmos" ||
		got.MediaStreams[1].ChannelLayout != "7.1" {
		t.Fatalf("unexpected hydrated MediaStreams: %+v", got.MediaStreams)
	}

	// Verify restricted viewer gets CanDownload=false, CanDelete=false
	restrictedItems, _, err := repo.QueryItems(ctx, ItemFilter{
		ServerID:  "srv1",
		UserID:    restricted.ID,
		LibraryID: lib.ID,
		IDs:       []string{movie.ID},
	})
	if err != nil || len(restrictedItems) != 1 {
		t.Fatalf("QueryItems(restricted) failed: len=%d err=%v", len(restrictedItems), err)
	}
	if restrictedItems[0].CanDownload || restrictedItems[0].CanDelete {
		t.Fatalf("expected CanDownload=false and CanDelete=false for restricted user, got %+v", restrictedItems[0])
	}

	// Verify inferVideoRangeType fallback when VideoRangeType is omitted on MediaStreamRecord
	fallbackDTO := MediaSourceRecordsToDTO([]MediaSourceRecord{{
		ID: "ms2",
		Streams: []MediaStreamRecord{
			{StreamIndex: 0, StreamType: "Video", Codec: "hevc", VideoRange: "DolbyVision"},
			{StreamIndex: 1, StreamType: "Audio", Codec: "eac3", AudioLayout: "atmos"},
		},
	}})
	if fallbackDTO[0].MediaStreams[0].VideoRangeType != "DOVI" || fallbackDTO[0].MediaStreams[1].AudioSpatialFormat != "DolbyAtmos" {
		t.Fatalf("expected fallback VideoRangeType=DOVI and AudioSpatialFormat=DolbyAtmos, got %+v", fallbackDTO[0].MediaStreams)
	}
	var _ dto.MediaStream = fallbackDTO[0].MediaStreams[0]
}
