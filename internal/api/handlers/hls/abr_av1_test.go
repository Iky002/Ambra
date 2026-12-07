package hls_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestHandleMasterPlaylist_ABRMultiVariantAndAV1(t *testing.T) {
	mux, mgr, itemID, mediaPath := setupHLSTest(t)

	// 1. abr=true with VideoCodec=h264 -> multi-variant ladder (1080p, 720p, 480p) with distinct PlaySessionId and audio bitrate
	req := httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/master.m3u8?abr=true&VideoCodec=h264&AudioCodec=aac&PlaySessionId=ps-abr-1", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("abr=true status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Count(body, "#EXT-X-STREAM-INF:") != 3 {
		t.Fatalf("expected 3 ABR variants for 1080p source, got:\n%s", body)
	}
	if !strings.Contains(body, "RESOLUTION=1920x1080") ||
		!strings.Contains(body, "RESOLUTION=1280x720") ||
		!strings.Contains(body, "RESOLUTION=854x480") {
		t.Fatalf("missing expected ABR resolutions:\n%s", body)
	}
	if !strings.Contains(body, "BANDWIDTH=8192000") ||
		!strings.Contains(body, "BANDWIDTH=4192000") ||
		!strings.Contains(body, "BANDWIDTH=1692000") {
		t.Fatalf("expected BANDWIDTH to include 192kbps audio bitrate:\n%s", body)
	}
	if !strings.Contains(body, "PlaySessionId=ps-abr-1-abr-1080p-8000000") ||
		!strings.Contains(body, "PlaySessionId=ps-abr-1-abr-720p-4000000") ||
		!strings.Contains(body, "PlaySessionId=ps-abr-1-abr-480p-1500000") {
		t.Fatalf("expected isolated PlaySessionId per ABR rung:\n%s", body)
	}
	if !strings.Contains(body, "MaxWidth=1280") ||
		!strings.Contains(body, "MaxHeight=720") ||
		!strings.Contains(body, "VideoBitRate=4000000") {
		t.Fatalf("expected variant URI with MaxWidth/MaxHeight/VideoBitRate:\n%s", body)
	}

	// Follow one emitted variant URI to verify lazy main.m3u8 generation works cleanly.
	var variantURI string
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "main.m3u8?") && strings.Contains(line, "MaxHeight=720") {
			variantURI = line
			break
		}
	}
	if variantURI == "" {
		t.Fatalf("could not find 720p variant URI in ABR master playlist:\n%s", body)
	}
	reqMedia := httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/"+variantURI, nil)
	recMedia := httptest.NewRecorder()
	mux.ServeHTTP(recMedia, reqMedia)
	if recMedia.Code != http.StatusOK {
		t.Fatalf("variant main.m3u8 status = %d, want 200; body=%s", recMedia.Code, recMedia.Body.String())
	}
	if !strings.Contains(recMedia.Body.String(), "#EXT-X-ENDLIST") {
		t.Fatalf("expected valid VOD media playlist from variant URI, got:\n%s", recMedia.Body.String())
	}

	// 2a. EnableAdaptiveBitrate=true with VideoCodec=av1 when EnableAV1Encoding is false (default) -> downgraded to h264, never advertises av01
	reqAV1Disabled := httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/master.m3u8?EnableAdaptiveBitrate=true&VideoCodec=av1&AudioCodec=aac&MaxStreamingBitrate=5000000", nil)
	recAV1Disabled := httptest.NewRecorder()
	mux.ServeHTTP(recAV1Disabled, reqAV1Disabled)
	if recAV1Disabled.Code != http.StatusOK {
		t.Fatalf("EnableAdaptiveBitrate AV1 disabled status = %d, want 200", recAV1Disabled.Code)
	}
	bodyAV1Disabled := recAV1Disabled.Body.String()
	if strings.Contains(bodyAV1Disabled, "av01") || !strings.Contains(bodyAV1Disabled, `CODECS="avc1.640028,mp4a.40.2"`) {
		t.Fatalf("expected AV1 downgraded to H.264 when EnableAV1Encoding=false, got:\n%s", bodyAV1Disabled)
	}

	// 2b. Enable EnableAV1Encoding in SQLite store and reload -> master.m3u8 advertises av01 and promotes to fMP4 (EXT-X-VERSION:7)
	st, err := sqlite.Open(filepath.Join(filepath.Dir(mediaPath), "ambra.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()
	if _, err := st.Writer.Exec(`INSERT OR REPLACE INTO server_config(key, value_json, updated_at) VALUES ('encoding_ffmpeg_options', '{"EnableAV1Encoding":true}', 1)`); err != nil {
		t.Fatalf("enable AV1 in server_config: %v", err)
	}
	mgr.SetStore(st)
	mgr.ReloadEncodingOptions(context.Background())

	reqAV1 := httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/master.m3u8?EnableAdaptiveBitrate=true&VideoCodec=av1&AudioCodec=aac&MaxStreamingBitrate=5000000", nil)
	recAV1 := httptest.NewRecorder()
	mux.ServeHTTP(recAV1, reqAV1)
	if recAV1.Code != http.StatusOK {
		t.Fatalf("EnableAdaptiveBitrate AV1 status = %d, want 200", recAV1.Code)
	}
	bodyAV1 := recAV1.Body.String()
	if strings.Count(bodyAV1, "#EXT-X-STREAM-INF:") != 2 {
		t.Fatalf("expected 2 clamped ABR variants (720p, 480p) under 5Mbps, got:\n%s", bodyAV1)
	}
	if !strings.Contains(bodyAV1, `CODECS="av01.0.08M.08,mp4a.40.2"`) {
		t.Fatalf("expected AV1 CODECS attribute in ABR master playlist, got:\n%s", bodyAV1)
	}
	if !strings.Contains(bodyAV1, "#EXT-X-VERSION:7") {
		t.Fatalf("expected AV1 master playlist promoted to fMP4 (EXT-X-VERSION:7), got:\n%s", bodyAV1)
	}

	// 2c. Media playlist for AV1 with ts/empty container promotes to m4s + EXT-X-MAP
	reqAV1Media := httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/main.m3u8?VideoCodec=av1&SegmentContainer=ts", nil)
	recAV1Media := httptest.NewRecorder()
	mux.ServeHTTP(recAV1Media, reqAV1Media)
	if recAV1Media.Code != http.StatusOK {
		t.Fatalf("AV1 main.m3u8 status = %d, want 200", recAV1Media.Code)
	}
	bodyAV1Media := recAV1Media.Body.String()
	if !strings.Contains(bodyAV1Media, "#EXT-X-VERSION:7") ||
		!strings.Contains(bodyAV1Media, `#EXT-X-MAP:URI="hls1/main/init.mp4`) ||
		!strings.Contains(bodyAV1Media, "hls1/main/0.m4s") {
		t.Fatalf("expected AV1 media playlist promoted to fMP4 m4s, got:\n%s", bodyAV1Media)
	}

	// 3. abr=true with VideoCodec=copy -> MUST NOT emit ABR ladder (single variant DirectStream)
	reqCopy := httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/master.m3u8?abr=true&VideoCodec=copy&AudioCodec=aac", nil)
	recCopy := httptest.NewRecorder()
	mux.ServeHTTP(recCopy, reqCopy)
	if recCopy.Code != http.StatusOK {
		t.Fatalf("abr=true copy status = %d, want 200", recCopy.Code)
	}
	if strings.Count(recCopy.Body.String(), "#EXT-X-STREAM-INF:") != 1 {
		t.Fatalf("expected single-variant master playlist when VideoCodec=copy, got:\n%s", recCopy.Body.String())
	}

	// 4. Default (no abr query) -> single variant
	reqDef := httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/master.m3u8?VideoCodec=h264&AudioCodec=aac", nil)
	recDef := httptest.NewRecorder()
	mux.ServeHTTP(recDef, reqDef)
	if recDef.Code != http.StatusOK {
		t.Fatalf("default master status = %d, want 200", recDef.Code)
	}
	if strings.Count(recDef.Body.String(), "#EXT-X-STREAM-INF:") != 1 {
		t.Fatalf("expected single-variant master playlist without abr=true, got:\n%s", recDef.Body.String())
	}
}
