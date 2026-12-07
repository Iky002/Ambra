package hls_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandleMasterPlaylist_ABRMultiVariantAndAV1(t *testing.T) {
	mux, _, itemID, _ := setupHLSTest(t)

	// 1. abr=true with VideoCodec=h264 -> multi-variant ladder (1080p, 720p, 480p)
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

	// 2. EnableAdaptiveBitrate=true with VideoCodec=av1 and MaxStreamingBitrate=5000000 -> clamped to 720p/480p with av01 codec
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
