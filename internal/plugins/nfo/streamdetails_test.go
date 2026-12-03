package nfo

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseNFOStreamDetails(t *testing.T) {
	xmlContent := "\xef\xbb\xbf<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" +
		"<movie>\n" +
		"  <title>Dune</title>\n" +
		"  <fileinfo>\n" +
		"    <streamdetails>\n" +
		"      <video>\n" +
		"        <codec>hevc</codec>\n" +
		"        <width>3840</width>\n" +
		"        <height>2160</height>\n" +
		"        <aspect>16:9</aspect>\n" +
		"        <durationinseconds>9300</durationinseconds>\n" +
		"        <hdrtype>dolbyvision</hdrtype>\n" +
		"        <bitdepth>10</bitdepth>\n" +
		"      </video>\n" +
		"      <video></video>\n" +
		"      <audio>\n" +
		"        <codec>eac3</codec>\n" +
		"        <language>eng</language>\n" +
		"        <channels>6</channels>\n" +
		"      </audio>\n" +
		"      <audio></audio>\n" +
		"      <subtitle>\n" +
		"        <language>chi</language>\n" +
		"        <codec>srt</codec>\n" +
		"      </subtitle>\n" +
		"      <subtitle></subtitle>\n" +
		"    </streamdetails>\n" +
		"  </fileinfo>\n" +
		"</movie>\n"

	tmp := t.TempDir()
	nfoPath := filepath.Join(tmp, "Dune.nfo")
	if err := os.WriteFile(nfoPath, []byte(xmlContent), 0o644); err != nil {
		t.Fatal(err)
	}

	sd, err := ParseNFOStreamDetails(nfoPath)
	if err != nil || sd == nil {
		t.Fatalf("ParseNFOStreamDetails failed: sd=%+v err=%v", sd, err)
	}
	if len(sd.Videos) != 1 || sd.Videos[0].Codec != "hevc" || sd.Videos[0].Width != 3840 || sd.Videos[0].Height != 2160 ||
		sd.Videos[0].Aspect != "16:9" || sd.Videos[0].DurationInSeconds != 9300 || sd.Videos[0].HDRType != "dolbyvision" || sd.Videos[0].BitDepth != 10 {
		t.Fatalf("unexpected video streamdetails: %+v", sd.Videos)
	}
	if len(sd.Audios) != 1 || sd.Audios[0].Codec != "eac3" || sd.Audios[0].Language != "eng" || sd.Audios[0].Channels != 6 {
		t.Fatalf("unexpected audio streamdetails: %+v", sd.Audios)
	}
	if len(sd.Subtitles) != 1 || sd.Subtitles[0].Language != "chi" || sd.Subtitles[0].Codec != "srt" {
		t.Fatalf("unexpected subtitle streamdetails: %+v", sd.Subtitles)
	}

	// Missing <fileinfo> returns (nil, nil)
	noFI, err := ParseNFOStreamDetailsBytes([]byte(`<movie><title>Plain</title></movie>`))
	if err != nil || noFI != nil {
		t.Fatalf("expected (nil, nil) when no fileinfo, got %+v err=%v", noFI, err)
	}

	// Empty <streamdetails> returns (nil, nil)
	emptySD, err := ParseNFOStreamDetailsBytes([]byte(`<movie><fileinfo><streamdetails></streamdetails></fileinfo></movie>`))
	if err != nil || emptySD != nil {
		t.Fatalf("expected (nil, nil) for empty streamdetails, got %+v err=%v", emptySD, err)
	}

	// Invalid XML returns error
	if _, err := ParseNFOStreamDetailsBytes([]byte(`<movie><broken`)); err == nil {
		t.Fatal("expected error for malformed XML")
	}

	// Non-existent file returns error
	if _, err := ParseNFOStreamDetails(filepath.Join(tmp, "missing.nfo")); err == nil {
		t.Fatal("expected error for missing NFO file")
	}
}
