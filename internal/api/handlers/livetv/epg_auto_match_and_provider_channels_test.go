package livetv

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestNormalizeEPGChannelNameAndAlias(t *testing.T) {
	cases := []struct {
		raw       string
		wantNorm  string
		wantAlias string
	}{
		{"CCTV-1 (720p)", "cctv1", "cctv1"},
		{"CCTV-1 HD (1080p)", "cctv1", "cctv1"},
		{"CCTV1", "cctv1", "cctv1"},
		{"CCTV-01 综合高清", "cctv01综合", "cctv1"},
		{"CCTV-5 (720p)", "cctv5", "cctv5"},
		{"CCTV-5+ (1080p)", "cctv5+", "cctv5+"},
		{"CCTV-5+ 体育赛事", "cctv5+体育赛事", "cctv5+"},
		{"CCTV-10 (720p)", "cctv10", "cctv10"},
		{"CCTV-10 科教", "cctv10科教", "cctv10"},
		{"CCTV-4K (2160p)", "cctv4k", ""},
		{"Anhui TV (1080p)", "anhuitv", ""},
		{"凤凰中文（高清）", "凤凰中文", ""},
		{"湖南卫视高清", "湖南卫视", ""},
	}
	for _, tc := range cases {
		gotNorm := normalizeEPGChannelName(tc.raw)
		if gotNorm != tc.wantNorm {
			t.Errorf("normalizeEPGChannelName(%q) = %q, want %q", tc.raw, gotNorm, tc.wantNorm)
		}
		gotAlias := epgChannelAliasKey(gotNorm)
		if gotAlias != tc.wantAlias {
			t.Errorf("epgChannelAliasKey(%q) = %q, want %q", gotNorm, gotAlias, tc.wantAlias)
		}
	}
}

func TestXMLTVAutoMatchNormalizedMultiVariantAndProviderChannelsPersistence(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Hour)
	startStr := now.Format("20060102150405 +0000")
	stopStr := now.Add(time.Hour).Format("20060102150405 +0000")

	xmltvBody := `<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="epg-1">
    <display-name>CCTV1</display-name>
    <display-name>CCTV-1 综合</display-name>
  </channel>
  <channel id="epg-5">
    <display-name>CCTV5</display-name>
  </channel>
  <channel id="epg-5plus">
    <display-name>CCTV-5+ 体育赛事</display-name>
  </channel>
  <channel id="epg-10">
    <display-name>CCTV-10 科教</display-name>
  </channel>
  <channel id="epg-4k">
    <display-name>CCTV-4K</display-name>
  </channel>
  <channel id="epg-anhui">
    <display-name>Anhui TV</display-name>
  </channel>
  <programme start="` + startStr + `" stop="` + stopStr + `" channel="epg-1"><title>新闻联播</title></programme>
  <programme start="` + startStr + `" stop="` + stopStr + `" channel="epg-5"><title>体育新闻</title></programme>
  <programme start="` + startStr + `" stop="` + stopStr + `" channel="epg-5plus"><title>乒乓球决赛</title></programme>
  <programme start="` + startStr + `" stop="` + stopStr + `" channel="epg-10"><title>探索发现</title></programme>
  <programme start="` + startStr + `" stop="` + stopStr + `" channel="epg-4k"><title>4K 纪录片</title></programme>
  <programme start="` + startStr + `" stop="` + stopStr + `" channel="epg-anhui"><title>安徽新闻</title></programme>
</tv>`

	xmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(xmltvBody))
	}))
	defer xmlSrv.Close()

	h, mux, _, _ := setupLiveTVTest(t)
	h.SetHTTPClient(xmlSrv.Client())

	m3u := `#EXTM3U
#EXTINF:-1,CCTV-1 (720p)
https://93.184.216.34/cctv1-720.m3u8
#EXTINF:-1,CCTV-1 HD (1080p)
https://93.184.216.34/cctv1-1080.m3u8
#EXTINF:-1,CCTV-5 (720p)
https://93.184.216.34/cctv5.m3u8
#EXTINF:-1,CCTV-5+ (1080p)
https://93.184.216.34/cctv5plus.m3u8
#EXTINF:-1,CCTV-10 (720p)
https://93.184.216.34/cctv10.m3u8
#EXTINF:-1,CCTV-4K (2160p)
https://93.184.216.34/cctv4k.m3u8
#EXTINF:-1,Anhui TV (1080p)
https://93.184.216.34/anhui.m3u8
`
	if rec := doJSON(t, mux, http.MethodPost, "/LiveTv/TunerHosts", map[string]any{
		"Type":       "m3u",
		"M3UContent": m3u,
	}); rec.Code != http.StatusOK {
		t.Fatalf("save tuner host failed: %d %s", rec.Code, rec.Body.String())
	}

	if rec := doJSON(t, mux, http.MethodPost, "/LiveTv/ListingProviders", map[string]any{
		"Id":   "lp-51zmt",
		"Type": "xmltv",
		"Path": xmlSrv.URL + "/e.xml",
	}); rec.Code != http.StatusOK {
		t.Fatalf("save listing provider failed: %d %s", rec.Code, rec.Body.String())
	}

	// 1. Verify persisted real XMLTV provider channels.
	provChs := h.SnapshotProviderChannels("lp-51zmt")
	if len(provChs) != 6 {
		t.Fatalf("expected 6 persisted XMLTV provider channels, got %d (%+v)", len(provChs), provChs)
	}
	foundEPG1 := false
	for _, pc := range provChs {
		if pc.Id == "epg-1" && pc.Name == "CCTV1" {
			foundEPG1 = true
		}
	}
	if !foundEPG1 {
		t.Fatalf("expected epg-1/CCTV1 in SnapshotProviderChannels, got %+v", provChs)
	}

	// 2. Verify every channel variant matched its exact expected EPG programme.
	chByName := make(map[string]string)
	for _, ch := range h.SnapshotChannels() {
		chByName[ch.Name] = ch.Id
	}
	progsByChID := make(map[string][]string)
	for _, p := range h.SnapshotPrograms() {
		if p.Source == "xmltv" {
			progsByChID[p.ChannelId] = append(progsByChID[p.ChannelId], p.Name)
		}
	}

	wantTitle := map[string]string{
		"CCTV-1 (720p)":     "新闻联播",
		"CCTV-1 HD (1080p)": "新闻联播",
		"CCTV-5 (720p)":     "体育新闻",
		"CCTV-5+ (1080p)":   "乒乓球决赛",
		"CCTV-10 (720p)":    "探索发现",
		"CCTV-4K (2160p)":   "4K 纪录片",
		"Anhui TV (1080p)":  "安徽新闻",
	}
	for chName, expectedTitle := range wantTitle {
		chID := chByName[chName]
		if chID == "" {
			t.Fatalf("missing imported channel %q", chName)
		}
		got := progsByChID[chID]
		if len(got) != 1 || got[0] != expectedTitle {
			t.Errorf("channel %q programs = %v, want [%q]", chName, got, expectedTitle)
		}
	}

	// 3. Verify manual mapping overrides auto-match for one variant while leaving the other auto-matched.
	cctv1HDID := chByName["CCTV-1 HD (1080p)"]
	cctv1SDID := chByName["CCTV-1 (720p)"]
	guide, err := h.loadXMLTVFromSource(context.Background(), xmlSrv.URL+"/e.xml")
	if err != nil {
		t.Fatalf("loadXMLTVFromSource: %v", err)
	}
	h.mu.Lock()
	h.applyXMLTVGuideWithMappingsLocked(guide, map[string][]string{
		"epg-10": {cctv1HDID},
	})
	h.mu.Unlock()

	progsByChID = make(map[string][]string)
	for _, p := range h.SnapshotPrograms() {
		if p.Source == "xmltv" {
			progsByChID[p.ChannelId] = append(progsByChID[p.ChannelId], p.Name)
		}
	}
	if got := progsByChID[cctv1HDID]; len(got) != 1 || got[0] != "探索发现" {
		t.Errorf("manually mapped CCTV-1 HD programs = %v, want [探索发现]", got)
	}
	if got := progsByChID[cctv1SDID]; len(got) != 1 || got[0] != "新闻联播" {
		t.Errorf("auto-matched CCTV-1 (720p) programs = %v, want [新闻联播]", got)
	}

	// 4. Verify DeleteListingProvider cleans up persisted ProviderChannels.
	if !h.DeleteListingProvider(context.Background(), "lp-51zmt") {
		t.Fatal("expected DeleteListingProvider to return true")
	}
	if got := h.SnapshotProviderChannels("lp-51zmt"); len(got) != 0 {
		t.Fatalf("expected ProviderChannels to be cleaned after delete, got %+v", got)
	}
}
