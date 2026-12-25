package rankings

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestFetcherPopulatesPosterURLAcrossCharts(t *testing.T) {
	// 1. TMDB Trending poster_path -> full w500 URL.
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/trending/movie/week":
			_, _ = w.Write([]byte(`{"results":[{"id":693134,"title":"Dune 2","release_date":"2024-02-27","vote_average":8.2,"poster_path":"/dune2.jpg"}]}`))
		case "/trending/tv/week":
			_, _ = w.Write([]byte(`{"results":[{"id":95396,"name":"Severance","first_air_date":"2022-02-18","vote_average":8.4,"poster_path":"severance.jpg"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdbSrv.Close()

	// 2. Douban Trending cover / pic.normal / pic.large + non-http rejection.
	doubanTrendSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"subjects":[
			{"id":"1","title":"Cover Movie","rate":"8.5","cover":"https://img.douban.com/cover1.jpg"},
			{"id":"2","title":"Pic Normal Movie","rate":"8.1","cover":"javascript:alert(1)","pic":{"normal":"https://img.douban.com/normal2.jpg","large":"https://img.douban.com/large2.jpg"}},
			{"id":"3","title":"Pic Large Movie","rate":"7.9","pic":{"large":"https://img.douban.com/large3.jpg"}}
		]}`))
	}))
	defer doubanTrendSrv.Close()

	// 3. Douban Top 250 HTML <img src="...">.
	doubanHTMLSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("start") != "" {
			_, _ = w.Write([]byte(`<html></html>`))
			return
		}
		_, _ = w.Write([]byte(`
			<div class="item">
				<div class="pic"><em class="">1</em><a href="https://movie.douban.com/subject/1292052/"><img src="https://img1.doubanio.com/view/photo/s_ratio_poster/public/p480747492.jpg" /></a></div>
				<div class="info"><span class="title">肖申克的救赎</span><span class="title"> / The Shawshank Redemption</span><div class="bd">1994 / USA</div><span class="rating_num">9.7</span></div>
			</div>
		`))
	}))
	defer doubanHTMLSrv.Close()

	// 4. IMDb Mirror JSON image / poster / poster_url / poster_path.
	imdbMirrorSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"imdb_id":"tt0111161","title":"Shawshank","year":1994,"rating":9.3,"poster_url":"https://m.media-amazon.com/shawshank.jpg"},
			{"imdb_id":"tt0068646","title":"Godfather","year":1972,"rating":9.2,"poster":"https://m.media-amazon.com/godfather.jpg"},
			{"imdb_id":"tt0468569","title":"Dark Knight","year":2008,"rating":9.0,"image":{"url":"https://m.media-amazon.com/tdk.jpg"}},
			{"imdb_id":"tt0108052","title":"Schindler","year":1993,"rating":9.0,"poster_path":"/schindler.jpg"}
		]`))
	}))
	defer imdbMirrorSrv.Close()

	f := NewFetcher(Options{
		HTTPClient:             tmdbSrv.Client(),
		TMDBAPIKey:             "test-key",
		TMDBTrendingBaseURL:    tmdbSrv.URL,
		DoubanTrendingMovieURL: doubanTrendSrv.URL,
		DoubanURL:              doubanHTMLSrv.URL,
		IMDbURL:                "http://127.0.0.1:1/fail",
		IMDbMirrorURLs:         []string{imdbMirrorSrv.URL},
	})

	ctx := context.Background()
	tmdbSnap, err := f.FetchTMDBTrending(ctx)
	if err != nil {
		t.Fatalf("FetchTMDBTrending: %v", err)
	}
	if len(tmdbSnap.Entries) != 2 {
		t.Fatalf("expected 2 TMDB entries, got %d", len(tmdbSnap.Entries))
	}
	if tmdbSnap.Entries[0].PosterURL != "https://image.tmdb.org/t/p/w500/dune2.jpg" {
		t.Fatalf("unexpected TMDB movie PosterURL: %q", tmdbSnap.Entries[0].PosterURL)
	}
	if tmdbSnap.Entries[1].PosterURL != "https://image.tmdb.org/t/p/w500/severance.jpg" {
		t.Fatalf("unexpected TMDB tv PosterURL: %q", tmdbSnap.Entries[1].PosterURL)
	}

	doubanTrendSnap, err := f.FetchDoubanTrendingMovie(ctx)
	if err != nil {
		t.Fatalf("FetchDoubanTrendingMovie: %v", err)
	}
	if len(doubanTrendSnap.Entries) != 3 {
		t.Fatalf("expected 3 Douban trending entries, got %d", len(doubanTrendSnap.Entries))
	}
	if doubanTrendSnap.Entries[0].PosterURL != "https://img.douban.com/cover1.jpg" {
		t.Fatalf("unexpected cover PosterURL: %q", doubanTrendSnap.Entries[0].PosterURL)
	}
	if doubanTrendSnap.Entries[1].PosterURL != "https://img.douban.com/normal2.jpg" {
		t.Fatalf("unexpected pic.normal PosterURL: %q", doubanTrendSnap.Entries[1].PosterURL)
	}
	if doubanTrendSnap.Entries[2].PosterURL != "https://img.douban.com/large3.jpg" {
		t.Fatalf("unexpected pic.large PosterURL: %q", doubanTrendSnap.Entries[2].PosterURL)
	}

	doubanHTMLSnap, err := f.FetchDoubanTop250(ctx)
	if err != nil {
		t.Fatalf("FetchDoubanTop250: %v", err)
	}
	if len(doubanHTMLSnap.Entries) != 1 || doubanHTMLSnap.Entries[0].PosterURL != "https://img1.doubanio.com/view/photo/s_ratio_poster/public/p480747492.jpg" {
		t.Fatalf("unexpected Douban HTML PosterURL: %+v", doubanHTMLSnap.Entries)
	}

	imdbSnap, err := f.FetchIMDbTop250(ctx)
	if err != nil {
		t.Fatalf("FetchIMDbTop250: %v", err)
	}
	if len(imdbSnap.Entries) != 4 {
		t.Fatalf("expected 4 IMDb mirror entries, got %d", len(imdbSnap.Entries))
	}
	wantIMDb := []string{
		"https://m.media-amazon.com/shawshank.jpg",
		"https://m.media-amazon.com/godfather.jpg",
		"https://m.media-amazon.com/tdk.jpg",
		"https://image.tmdb.org/t/p/w500/schindler.jpg",
	}
	for i, want := range wantIMDb {
		if imdbSnap.Entries[i].PosterURL != want {
			t.Errorf("IMDb mirror[%d].PosterURL = %q, want %q", i, imdbSnap.Entries[i].PosterURL, want)
		}
	}

	// 5. IMDb HTML LD+JSON image field (string and array).
	ldHTML := []byte(`<html><script type="application/ld+json">{
		"@type":"ItemList",
		"itemListElement":[
			{"position":1,"item":{"url":"/title/tt0111161/","name":"Shawshank","image":"https://m.media-amazon.com/ld1.jpg"}},
			{"position":2,"item":{"url":"/title/tt0068646/","name":"Godfather","image":["https://m.media-amazon.com/ld2.jpg"]}}
		]
	}</script></html>`)
	ldEntries, err := parseIMDbTop250HTML(ldHTML)
	if err != nil || len(ldEntries) != 2 {
		t.Fatalf("parseIMDbTop250HTML: entries=%+v err=%v", ldEntries, err)
	}
	if ldEntries[0].PosterURL != "https://m.media-amazon.com/ld1.jpg" || ldEntries[1].PosterURL != "https://m.media-amazon.com/ld2.jpg" {
		t.Fatalf("unexpected LD+JSON PosterURLs: %+v", ldEntries)
	}

	// 6. tmdbPosterURL preserves full http(s) URLs and rejects empty.
	if got := tmdbPosterURL("https://cdn.example/p.jpg"); got != "https://cdn.example/p.jpg" {
		t.Fatalf("tmdbPosterURL full URL = %q", got)
	}
	if got := tmdbPosterURL(""); got != "" {
		t.Fatalf("tmdbPosterURL empty = %q", got)
	}
}

func TestServiceSyncAsyncTracksLifecycleAndClose(t *testing.T) {
	var nilSvc *Service
	nilSvc.SyncAsync(context.Background())

	started := make(chan struct{}, 1)
	svc := New(nil, nil, Options{
		TMDBTrendingFetcher: func(ctx context.Context) ([]ChartEntry, string, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return nil, "", ctx.Err()
		},
		DoubanURL:              "http://127.0.0.1:1/fail",
		IMDbURL:                "http://127.0.0.1:1/fail",
		DoubanTrendingMovieURL: "http://127.0.0.1:1/fail",
		DoubanTrendingTVURL:    "http://127.0.0.1:1/fail",
	})

	svc.SyncAsync(context.Background())
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SyncAsync to start")
	}

	// Close cancels the running SyncAsync context and waits for clean exit.
	svc.Close()

	// Post-close SyncAsync is a safe no-op.
	svc.SyncAsync(context.Background())
}
