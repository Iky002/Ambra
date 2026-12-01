package compatext

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/handlers/livetv"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestChannelMappingOptionsReturnsRealXMLTVProviderChannels(t *testing.T) {
	tmpDir := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmpDir, "compatext.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	cfg := &config.Config{ServerID: "srv-test", DataDir: tmpDir}
	h := New(store, cfg)
	lt := livetv.New(store, cfg)
	h.SetLiveTV(lt)

	now := time.Now().UTC().Truncate(time.Hour)
	startStr := now.Format("20060102150405 +0000")
	stopStr := now.Add(time.Hour).Format("20060102150405 +0000")
	xmltvBody := `<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="51zmt-cctv1">
    <display-name>CCTV1</display-name>
  </channel>
  <channel id="51zmt-hunan">
    <display-name>湖南卫视</display-name>
  </channel>
  <programme start="` + startStr + `" stop="` + stopStr + `" channel="51zmt-cctv1"><title>新闻联播</title></programme>
</tv>`

	xmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(xmltvBody))
	}))
	defer xmlSrv.Close()
	lt.SetHTTPClient(xmlSrv.Client())

	ltMux := http.NewServeMux()
	lt.RegisterRoutes(ltMux, livetv.AuthFuncs{})

	m3uPayload := `{"Type":"m3u","M3UContent":"#EXTM3U\n#EXTINF:-1,CCTV-1 (720p)\nhttps://93.184.216.34/cctv1.m3u8\n"}`
	recT := httptest.NewRecorder()
	ltMux.ServeHTTP(recT, httptest.NewRequest(http.MethodPost, "/LiveTv/TunerHosts", strings.NewReader(m3uPayload)))
	if recT.Code != http.StatusOK {
		t.Fatalf("save tuner failed: %d %s", recT.Code, recT.Body.String())
	}

	lpPayload := `{"Id":"lp-real","Type":"xmltv","Path":"` + xmlSrv.URL + `/e.xml"}`
	recLP := httptest.NewRecorder()
	ltMux.ServeHTTP(recLP, httptest.NewRequest(http.MethodPost, "/LiveTv/ListingProviders", strings.NewReader(lpPayload)))
	if recLP.Code != http.StatusOK {
		t.Fatalf("save listing provider failed: %d %s", recLP.Code, recLP.Body.String())
	}

	router := h.BuildRouter(AuthFuncs{})

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/LiveTv/ChannelMappingOptions?ProviderId=lp-real", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("ChannelMappingOptions status=%d body=%s", w.Code, w.Body.String())
	}

	var resp struct {
		TunerChannels []struct {
			Id   string `json:"Id"`
			Name string `json:"Name"`
		} `json:"TunerChannels"`
		ProviderChannels []NameIdPair `json:"ProviderChannels"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.TunerChannels) != 1 {
		t.Fatalf("expected 1 tuner channel, got %+v", resp.TunerChannels)
	}
	tunerHexID := resp.TunerChannels[0].Id

	if len(resp.ProviderChannels) != 2 {
		t.Fatalf("expected 2 real XMLTV provider channels, got %+v", resp.ProviderChannels)
	}
	seenIDs := make(map[string]string)
	for _, pc := range resp.ProviderChannels {
		if pc.Id == tunerHexID {
			t.Fatalf("ProviderChannels must not leak internal tuner hex ID %q", tunerHexID)
		}
		seenIDs[pc.Id] = pc.Name
	}
	if seenIDs["51zmt-cctv1"] != "CCTV1" || seenIDs["51zmt-hunan"] != "湖南卫视" {
		t.Fatalf("unexpected ProviderChannels: %+v", resp.ProviderChannels)
	}
}
