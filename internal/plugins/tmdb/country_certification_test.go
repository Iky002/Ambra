package tmdb

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ambra-media/ambra/internal/plugins"
)

func TestTMDBCountryCodeCertificationPreference(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/movie/101":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           101,
				"title":        "Rating Movie",
				"release_date": "2024-05-01",
				"release_dates": map[string]any{
					"results": []map[string]any{
						{"iso_3166_1": "US", "release_dates": []map[string]any{{"certification": "PG-13"}}},
						{"iso_3166_1": "CN", "release_dates": []map[string]any{{"certification": "12+"}}},
						{"iso_3166_1": "GB", "release_dates": []map[string]any{{"certification": "12A"}}},
					},
				},
			})
		case "/tv/202":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             202,
				"name":           "Rating Series",
				"first_air_date": "2024-01-10",
				"content_ratings": map[string]any{
					"results": []map[string]any{
						{"iso_3166_1": "US", "rating": "TV-14"},
						{"iso_3166_1": "DE", "rating": "16"},
						{"iso_3166_1": "CN", "rating": "14+"},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New("test-key", "zh-CN")
	p.SetHTTPClient(srv.Client())
	if err := p.Configure(map[string]any{
		"api_key":      "test-key",
		"base_url":     srv.URL,
		"country_code": " gb ",
	}); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if got := p.DefaultConfig()["country_code"]; got != "GB" {
		t.Fatalf("expected DefaultConfig country_code=GB, got %v", got)
	}

	movieRes, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{
		ItemType:    "Movie",
		ProviderIDs: map[string]string{"tmdb": "101"},
	})
	if err != nil || movieRes == nil {
		t.Fatalf("FetchMetadata movie: res=%+v err=%v", movieRes, err)
	}
	if movieRes.OfficialRating != "12A" {
		t.Fatalf("expected GB certification 12A, got %q", movieRes.OfficialRating)
	}

	// Switch to DE via CountryCode alias and verify Series content_ratings preference.
	if err := p.Configure(map[string]any{"CountryCode": "de"}); err != nil {
		t.Fatalf("Configure DE: %v", err)
	}
	seriesRes, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{
		ItemType:    "Series",
		ProviderIDs: map[string]string{"tmdb": "202"},
	})
	if err != nil || seriesRes == nil {
		t.Fatalf("FetchMetadata series: res=%+v err=%v", seriesRes, err)
	}
	if seriesRes.OfficialRating != "16" {
		t.Fatalf("expected DE content rating 16, got %q", seriesRes.OfficialRating)
	}

	// Country not present in TMDB response falls back to US, then CN.
	if err := p.Configure(map[string]any{"country_code": "JP"}); err != nil {
		t.Fatalf("Configure JP: %v", err)
	}
	fallbackRes, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{
		ItemType:    "Movie",
		ProviderIDs: map[string]string{"tmdb": "101"},
	})
	if err != nil || fallbackRes == nil || fallbackRes.OfficialRating != "PG-13" {
		t.Fatalf("expected US fallback PG-13 when JP absent, got %+v err=%v", fallbackRes, err)
	}

	// CN fallback when neither preferred country nor US is present.
	cnOnlyMovie := []tmdbReleaseDateCountry{
		{ISO31661: "FR", ReleaseDates: []struct {
			Certification string `json:"certification"`
			Type          int    `json:"type"`
		}{{Certification: "U"}}},
		{ISO31661: "CN", ReleaseDates: []struct {
			Certification string `json:"certification"`
			Type          int    `json:"type"`
		}{{Certification: "12+"}}},
	}
	if got := extractMovieCertification(cnOnlyMovie, "en-US", "JP"); got != "12+" {
		t.Fatalf("expected CN fallback 12+, got %q", got)
	}

	// Invalid country_code clears normalized code.
	if err := p.Configure(map[string]any{"country_code": "123"}); err != nil {
		t.Fatalf("Configure invalid: %v", err)
	}
	if _, exists := p.DefaultConfig()["country_code"]; exists {
		t.Fatalf("expected invalid country_code to be cleared, got %+v", p.DefaultConfig())
	}
	if got := normalizeCountryCode("USA"); got != "" {
		t.Fatalf("expected 3-letter country code to normalize empty, got %q", got)
	}
}
