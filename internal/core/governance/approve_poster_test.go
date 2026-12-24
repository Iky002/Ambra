package governance

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func makeTestPNGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 3))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestApproveAudit_AppliesAndPersistsPosterURL(t *testing.T) {
	svc, store, repo, _, _, _ := newTestEnv(t)
	ctx := context.Background()

	pngBytes := makeTestPNGBytes(t)
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	}))
	defer imgSrv.Close()
	svc.SetHTTPClient(imgSrv.Client())

	mediaDir := t.TempDir()
	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{mediaDir})
	if err != nil {
		t.Fatal(err)
	}
	moviePath := filepath.Join(mediaDir, "mystery.mkv")
	if err := os.WriteFile(moviePath, []byte("vid"), 0o644); err != nil {
		t.Fatal(err)
	}
	movie := &sqlite.ItemRecord{
		LibraryID: lib.ID,
		Type:      "Movie",
		Name:      "Mystery",
		Path:      moviePath,
	}
	if err := repo.UpsertItem(ctx, movie); err != nil {
		t.Fatal(err)
	}

	// Initially RunLibraryAudit flags the movie as missing a poster.
	beforeReport, err := svc.RunLibraryAudit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(beforeReport.MissingPosters) != 1 {
		t.Fatalf("expected 1 missing poster before ApproveAudit, got %d", len(beforeReport.MissingPosters))
	}

	posterURL := imgSrv.URL + "/poster.png"
	queued, err := svc.EnqueueAudit(ctx, EnqueueAuditInput{
		ItemID:     movie.ID,
		ItemName:   movie.Name,
		ItemType:   "Movie",
		Path:       moviePath,
		Confidence: 0.45,
		Candidates: []ScrapeCandidate{
			{Title: "Resolved Movie", ProviderID: "12345", PosterURL: posterURL},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	approved, err := svc.ApproveAudit(ctx, queued.ID, ScrapeCandidate{
		Title:      "Resolved Movie",
		ProviderID: "12345",
		PosterURL:  posterURL,
	}, nil)
	if err != nil {
		t.Fatalf("ApproveAudit failed: %v", err)
	}
	if approved.Status != AuditStatusApproved {
		t.Fatalf("expected approved status, got %s", approved.Status)
	}

	// 1. extra_json persists poster_url
	var extraRaw string
	if err := store.Reader.QueryRowContext(ctx, `SELECT extra_json FROM items WHERE id = ?`, movie.ID).Scan(&extraRaw); err != nil {
		t.Fatal(err)
	}
	extra := decodeExtraMap(extraRaw)
	if extra["poster_url"] != posterURL {
		t.Fatalf("expected extra_json poster_url=%q, got %v", posterURL, extra["poster_url"])
	}

	// 2. item_images persists Primary image pointing to an existing non-empty local file
	var imgPath, tag string
	var width, height int
	if err := store.Reader.QueryRowContext(ctx,
		`SELECT path, tag, width, height FROM item_images WHERE item_id = ? AND image_type = 'Primary' AND image_index = 0`,
		movie.ID,
	).Scan(&imgPath, &tag, &width, &height); err != nil {
		t.Fatalf("expected Primary image row in item_images: %v", err)
	}
	if info, err := os.Stat(imgPath); err != nil || info.Size() == 0 {
		t.Fatalf("expected downloaded poster file on disk at %q, err=%v", imgPath, err)
	}
	if tag == "" || width != 2 || height != 3 {
		t.Fatalf("unexpected image metadata: tag=%q width=%d height=%d", tag, width, height)
	}

	// 3. RunLibraryAudit no longer reports missing poster for this movie
	afterReport, err := svc.RunLibraryAudit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterReport.MissingPosters) != 0 {
		t.Fatalf("expected 0 missing posters after ApproveAudit, got %+v", afterReport.MissingPosters)
	}

	// 4. Unsafe poster URL (javascript:) is ignored and not persisted
	movie2Path := filepath.Join(mediaDir, "unsafe.mkv")
	_ = os.WriteFile(movie2Path, []byte("vid"), 0o644)
	movie2 := &sqlite.ItemRecord{LibraryID: lib.ID, Type: "Movie", Name: "Unsafe", Path: movie2Path}
	if err := repo.UpsertItem(ctx, movie2); err != nil {
		t.Fatal(err)
	}
	q2, err := svc.EnqueueAudit(ctx, EnqueueAuditInput{ItemID: movie2.ID, ItemName: movie2.Name, ItemType: "Movie"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ApproveAudit(ctx, q2.ID, ScrapeCandidate{Title: "Safe Title", PosterURL: "javascript:alert(1)"}, nil); err != nil {
		t.Fatalf("ApproveAudit with unsafe poster URL should still succeed on title: %v", err)
	}
	var extra2Raw string
	_ = store.Reader.QueryRowContext(ctx, `SELECT extra_json FROM items WHERE id = ?`, movie2.ID).Scan(&extra2Raw)
	if _, has := decodeExtraMap(extra2Raw)["poster_url"]; has {
		t.Fatalf("unsafe poster_url must not be persisted in extra_json: %s", extra2Raw)
	}
}

func TestGovernance_DefaultHTTPClientCachingAndPosterURLValidation(t *testing.T) {
	svc, store, repo, _, _, _ := newTestEnv(t)
	ctx := context.Background()

	// 1. Default safe HTTP client is lazily initialized once and cached across calls.
	c1 := svc.getHTTPClient()
	c2 := svc.getHTTPClient()
	if c1 == nil || c1 != c2 {
		t.Fatalf("expected cached non-nil default HTTP client instance, got c1=%p c2=%p", c1, c2)
	}

	// Custom client override takes precedence; clearing it restores the cached default client.
	custom := &http.Client{}
	svc.SetHTTPClient(custom)
	if got := svc.getHTTPClient(); got != custom {
		t.Fatalf("expected custom HTTP client, got %p", got)
	}
	svc.SetHTTPClient(nil)
	if got := svc.getHTTPClient(); got != c1 {
		t.Fatalf("expected cached default HTTP client restored after SetHTTPClient(nil), got %p want %p", got, c1)
	}

	// 2. With default HTTP client (no SetHTTPClient override), loopback / private / metadata PosterURLs
	// must NOT be persisted in extra_json and must NOT be downloaded.
	var hitCount int
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount++
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(makeTestPNGBytes(t))
	}))
	defer imgSrv.Close()

	mediaDir := t.TempDir()
	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{mediaDir})
	if err != nil {
		t.Fatal(err)
	}
	for idx, blockedURL := range []string{
		imgSrv.URL + "/poster.png",
		"http://169.254.169.254/latest/meta-data/poster.png",
		"http://192.168.1.50/poster.png",
	} {
		moviePath := filepath.Join(mediaDir, "blocked_"+string(rune('a'+idx))+".mkv")
		if err := os.WriteFile(moviePath, []byte("vid"), 0o644); err != nil {
			t.Fatal(err)
		}
		movie := &sqlite.ItemRecord{
			LibraryID: lib.ID,
			Type:      "Movie",
			Name:      "Blocked Poster",
			Path:      moviePath,
		}
		if err := repo.UpsertItem(ctx, movie); err != nil {
			t.Fatal(err)
		}
		queued, err := svc.EnqueueAudit(ctx, EnqueueAuditInput{
			ItemID:   movie.ID,
			ItemName: movie.Name,
			ItemType: "Movie",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.ApproveAudit(ctx, queued.ID, ScrapeCandidate{
			Title:     "Approved Title",
			PosterURL: blockedURL,
		}, nil); err != nil {
			t.Fatalf("ApproveAudit(%s) should still approve title: %v", blockedURL, err)
		}
		var extraRaw string
		if err := store.Reader.QueryRowContext(ctx, `SELECT extra_json FROM items WHERE id = ?`, movie.ID).Scan(&extraRaw); err != nil {
			t.Fatal(err)
		}
		if _, has := decodeExtraMap(extraRaw)["poster_url"]; has {
			t.Fatalf("blocked poster_url %q must not be persisted in extra_json: %s", blockedURL, extraRaw)
		}
	}
	if hitCount != 0 {
		t.Fatalf("expected 0 requests to loopback httptest server with default client, got %d", hitCount)
	}
}

