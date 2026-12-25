package compatext

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestAvailableListingProvidersAdvertisesOnlyXMLTV(t *testing.T) {
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "compatext_lp.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.Default(tmp)
	h := New(st, cfg)
	router := chi.NewRouter()
	noop := func(next http.Handler) http.Handler { return next }
	h.registerLiveTVRoutes(router, noop, noop)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/LiveTv/ListingProviders/Available", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /LiveTv/ListingProviders/Available status=%d body=%s", rec.Code, rec.Body.String())
	}
	var providers []NameIdPair
	if err := json.Unmarshal(rec.Body.Bytes(), &providers); err != nil {
		t.Fatalf("decode available providers: %v", err)
	}
	if len(providers) != 1 || providers[0].Id != "xmltv" || providers[0].Name != "XMLTV" {
		t.Fatalf("expected only XMLTV provider, got %+v", providers)
	}
}
