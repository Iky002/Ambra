package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestEmbyPrefixPreservesDynamicSegmentCase(t *testing.T) {
	r := chi.NewRouter()
	r.Use(EmbyPrefixAndCase)

	r.Get("/Plugins/SecurityInfo", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("static:SecurityInfo"))
	})
	r.Get("/Plugins/RegistrationRecords/{Name}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("reg:" + chi.URLParam(r, "Name")))
	})
	r.Get("/Plugins/{Id}/Configuration", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("plugin:" + chi.URLParam(r, "Id")))
	})
	r.Post("/Auth/Keys/{Key}/Delete", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("key:" + chi.URLParam(r, "Key")))
	})
	r.Get("/Genres/{Name}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("genre:" + chi.URLParam(r, "Name")))
	})
	r.Get("/Studios/{Name}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("studio:" + chi.URLParam(r, "Name")))
	})
	r.Get("/Persons/{Name}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("person:" + chi.URLParam(r, "Name")))
	})
	r.Get("/DisplayPreferences/{Id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("dp:" + chi.URLParam(r, "Id")))
	})

	cases := []struct {
		method string
		path   string
		want   string
	}{
		// Static /Plugins subroutes still canonicalize
		{http.MethodGet, "/emby/plugins/securityinfo", "static:SecurityInfo"},
		{http.MethodGet, "/emby/plugins/registrationrecords/movies", "reg:movies"},
		// Dynamic segments whose lowercase matches canonicalSegments must preserve original casing
		{http.MethodGet, "/emby/plugins/movies/configuration", "plugin:movies"},
		{http.MethodGet, "/emby/plugins/search/configuration", "plugin:search"},
		{http.MethodPost, "/emby/auth/keys/users/delete", "key:users"},
		{http.MethodGet, "/emby/genres/movies", "genre:movies"},
		{http.MethodGet, "/emby/studios/search", "studio:search"},
		{http.MethodGet, "/emby/persons/admin", "person:admin"},
		{http.MethodGet, "/emby/displaypreferences/usersettings", "dp:usersettings"},
	}

	for _, tc := range cases {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusOK || rec.Body.String() != tc.want {
			t.Errorf("%s %s: got status=%d body=%q, want 200 %q", tc.method, tc.path, rec.Code, rec.Body.String(), tc.want)
		}
	}
}

func TestEmbyPrefixDynamicSegmentsV0109(t *testing.T) {
	r := chi.NewRouter()
	r.Use(EmbyPrefixAndCase)

	// Artists (static + dynamic)
	r.Get("/Artists/AlbumArtists", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("static:AlbumArtists")) })
	r.Get("/Artists/Prefixes", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("static:Prefixes")) })
	r.Get("/Artists/InstantMix", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("static:InstantMix")) })
	r.Get("/Artists/{Name}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("artist:" + chi.URLParam(r, "Name")))
	})
	r.Get("/Artists/{Name}/Images/{Type}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("artistimg:" + chi.URLParam(r, "Name") + ":" + chi.URLParam(r, "Type")))
	})

	// MusicGenres & GameGenres
	r.Get("/MusicGenres/InstantMix", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("static:MGInstantMix")) })
	r.Get("/MusicGenres/{Name}", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("mg:" + chi.URLParam(r, "Name"))) })
	r.Get("/MusicGenres/{Name}/InstantMix", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("mgmix:" + chi.URLParam(r, "Name")))
	})
	r.Get("/GameGenres/{Name}", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("gg:" + chi.URLParam(r, "Name"))) })

	// Packages & Registrations
	r.Get("/Packages/Updates", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("static:PkgUpdates")) })
	r.Get("/Packages/{Name}", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("pkg:" + chi.URLParam(r, "Name"))) })
	r.Post("/Packages/Installed/{Name}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("pkginst:" + chi.URLParam(r, "Name")))
	})
	r.Post("/Packages/Installing/{Id}/Delete", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("pkgdel:" + chi.URLParam(r, "Id")))
	})
	r.Get("/Registrations/{Name}", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("reg:" + chi.URLParam(r, "Name"))) })

	// System/Configuration & System/Logs
	r.Get("/System/Configuration/{Key}", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("cfg:" + chi.URLParam(r, "Key"))) })
	r.Get("/System/Logs/Query", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("static:LogsQuery")) })
	r.Get("/System/Logs/Log", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("static:LogsLog:" + r.URL.Query().Get("name")))
	})
	r.Get("/System/Logs/{Name}", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("log:" + chi.URLParam(r, "Name"))) })
	r.Get("/System/Logs/{Name}/Lines", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("loglines:" + chi.URLParam(r, "Name")))
	})

	// Users/{UserId}/TypedSettings/{Key}
	r.Get("/Users/{UserId}/TypedSettings/{Key}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("typed:" + chi.URLParam(r, "UserId") + ":" + chi.URLParam(r, "Key")))
	})

	cases := []struct {
		method string
		path   string
		want   string
	}{
		{http.MethodGet, "/emby/artists/albumartists", "static:AlbumArtists"},
		{http.MethodGet, "/emby/artists/prefixes", "static:Prefixes"},
		{http.MethodGet, "/emby/artists/instantmix", "static:InstantMix"},
		{http.MethodGet, "/emby/artists/movies", "artist:movies"},
		{http.MethodGet, "/emby/artists/prefixes/images/primary", "artistimg:prefixes:primary"},
		{http.MethodGet, "/emby/musicgenres/instantmix", "static:MGInstantMix"},
		{http.MethodGet, "/emby/musicgenres/movies", "mg:movies"},
		{http.MethodGet, "/emby/musicgenres/movies/instantmix", "mgmix:movies"},
		{http.MethodGet, "/emby/gamegenres/search", "gg:search"},
		{http.MethodGet, "/emby/packages/updates", "static:PkgUpdates"},
		{http.MethodGet, "/emby/packages/movies", "pkg:movies"},
		{http.MethodPost, "/emby/packages/installed/movies", "pkginst:movies"},
		{http.MethodPost, "/emby/packages/installing/users/delete", "pkgdel:users"},
		{http.MethodGet, "/emby/registrations/movies", "reg:movies"},
		{http.MethodGet, "/emby/system/configuration/branding", "cfg:branding"},
		{http.MethodGet, "/emby/system/logs/query", "static:LogsQuery"},
		{http.MethodGet, "/emby/system/logs/log?name=ambra.log", "static:LogsLog:ambra.log"},
		{http.MethodGet, "/emby/system/logs/info", "log:info"},
		{http.MethodGet, "/emby/system/logs/ambra-2026.log", "log:ambra-2026.log"},
		{http.MethodGet, "/emby/system/logs/log/lines", "loglines:log"},
		{http.MethodGet, "/emby/users/u1/typedsettings/branding", "typed:u1:branding"},
	}

	for _, tc := range cases {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusOK || rec.Body.String() != tc.want {
			t.Errorf("%s %s: got status=%d body=%q, want 200 %q", tc.method, tc.path, rec.Code, rec.Body.String(), tc.want)
		}
	}
}

func TestEmbyPrefixDynamicSubtitlesWebhooksPartiesAndTasks(t *testing.T) {
	r := chi.NewRouter()
	r.Use(EmbyPrefixAndCase)

	// Items RemoteSearch Subtitles & Apply
	r.Get("/Items/{Id}/RemoteSearch/Subtitles/{Language}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("subsearch:" + chi.URLParam(r, "Id") + ":" + chi.URLParam(r, "Language")))
	})
	r.Post("/Items/{Id}/RemoteSearch/Subtitles/{SubtitleId}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("subdl:" + chi.URLParam(r, "Id") + ":" + chi.URLParam(r, "SubtitleId")))
	})
	r.Post("/Items/RemoteSearch/Apply/{Id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("apply:" + chi.URLParam(r, "Id")))
	})

	// Webhooks static + dynamic
	r.Post("/Webhooks/Test", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("static:WebhooksTest")) })
	r.Get("/Webhooks/Sample", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("static:WebhooksSample")) })
	r.Delete("/Webhooks/{Id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("whdel:" + chi.URLParam(r, "Id")))
	})

	// Parties static + dynamic
	r.Get("/Parties/Info", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("static:PartiesInfo")) })
	r.Get("/Parties/Messages", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("static:PartiesMessages")) })
	r.Post("/Parties/Leave", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("static:PartiesLeave")) })
	r.Get("/Parties/{Id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("party:" + chi.URLParam(r, "Id")))
	})
	r.Post("/Parties/{Id}/Join", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("partyjoin:" + chi.URLParam(r, "Id")))
	})

	// ScheduledTasks static + dynamic
	r.Get("/ScheduledTasks/{Id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("task:" + chi.URLParam(r, "Id")))
	})
	r.Post("/ScheduledTasks/{Id}/Triggers", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("triggers:" + chi.URLParam(r, "Id")))
	})
	r.Post("/ScheduledTasks/Running/{Id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("run:" + chi.URLParam(r, "Id")))
	})
	r.Post("/ScheduledTasks/Running/{Id}/Delete", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("stop:" + chi.URLParam(r, "Id")))
	})

	cases := []struct {
		method string
		path   string
		want   string
	}{
		{http.MethodGet, "/emby/items/movies/remotesearch/subtitles/full", "subsearch:movies:full"},
		{http.MethodPost, "/emby/items/movies/remotesearch/subtitles/download", "subdl:movies:download"},
		{http.MethodPost, "/emby/items/item1/remotesearch/subtitles/opensub%2Ffull", "subdl:item1:opensub%2Ffull"},
		{http.MethodPost, "/emby/items/remotesearch/apply/movies", "apply:movies"},
		{http.MethodPost, "/emby/webhooks/test", "static:WebhooksTest"},
		{http.MethodGet, "/emby/webhooks/sample", "static:WebhooksSample"},
		{http.MethodDelete, "/emby/webhooks/movies", "whdel:movies"},
		{http.MethodDelete, "/emby/webhooks/sync", "whdel:sync"},
		{http.MethodGet, "/emby/parties/info", "static:PartiesInfo"},
		{http.MethodGet, "/emby/parties/messages", "static:PartiesMessages"},
		{http.MethodPost, "/emby/parties/leave", "static:PartiesLeave"},
		{http.MethodGet, "/emby/parties/movies", "party:movies"},
		{http.MethodPost, "/emby/parties/info/join", "partyjoin:info"},
		{http.MethodGet, "/emby/scheduledtasks/sync", "task:sync"},
		{http.MethodPost, "/emby/scheduledtasks/sync/triggers", "triggers:sync"},
		{http.MethodPost, "/emby/scheduledtasks/running/sync", "run:sync"},
		{http.MethodPost, "/emby/scheduledtasks/running/sync/delete", "stop:sync"},
	}

	for _, tc := range cases {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusOK || rec.Body.String() != tc.want {
			t.Errorf("%s %s: got status=%d body=%q, want 200 %q", tc.method, tc.path, rec.Code, rec.Body.String(), tc.want)
		}
	}
}

func TestEmbyPrefixPreservesBooksResourcePathCase(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /Books/{Id}/Resource/{Path...}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.PathValue("Id") + "|" + r.PathValue("Path")))
	})
	handler := EmbyPrefixAndCase(mux)

	cases := []struct {
		reqPath string
		want    string
	}{
		{"/Books/abc123/Resource/OEBPS/images/cover.jpg", "abc123|OEBPS/images/cover.jpg"},
		{"/emby/Books/movies/Resource/OEBPS/images/media/css/style.css", "movies|OEBPS/images/media/css/style.css"},
		{"/Books/users/Resource/images/Thumb/page1.png", "users|images/Thumb/page1.png"},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.reqPath, nil))
		if rec.Code != http.StatusOK || rec.Body.String() != tc.want {
			t.Errorf("GET %s: got status=%d body=%q, want 200 %q", tc.reqPath, rec.Code, rec.Body.String(), tc.want)
		}
	}
}

func TestEmbyPrefixCastAndDLNAControlCanonicalization(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /Cast/Control", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("cast:control:" + r.URL.Path))
	})
	mux.HandleFunc("POST /Cast/Devices/Manual", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("cast:manual:" + r.URL.Path))
	})
	mux.HandleFunc("DELETE /Cast/Devices/{Id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("cast:del:" + r.PathValue("Id")))
	})
	mux.HandleFunc("GET /Cast/Devices/{Id}/Status", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("cast:status:" + r.PathValue("Id") + ":" + r.URL.Path))
	})
	mux.HandleFunc("GET /Cast/Stream/{Id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("cast:stream:" + r.PathValue("Id") + ":" + r.URL.Path))
	})
	mux.HandleFunc("POST /Dlna/{UuId}/contentdirectory/control", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("dlna:control:" + r.PathValue("UuId") + ":" + r.URL.Path))
	})
	handler := EmbyPrefixAndCase(mux)

	cases := []struct {
		method string
		path   string
		want   string
	}{
		{http.MethodPost, "/emby/Cast/Control", "cast:control:/Cast/Control"},
		{http.MethodPost, "/emby/Cast/control", "cast:control:/Cast/Control"},
		{http.MethodPost, "/Cast/Control", "cast:control:/Cast/Control"},
		{http.MethodPost, "/emby/Cast/Devices/Manual", "cast:manual:/Cast/Devices/Manual"},
		{http.MethodDelete, "/emby/Cast/Devices/default", "cast:del:default"},
		{http.MethodGet, "/emby/Cast/Devices/default/Status", "cast:status:default:/Cast/Devices/default/Status"},
		{http.MethodGet, "/emby/Cast/Devices/default/status", "cast:status:default:/Cast/Devices/default/Status"},
		{http.MethodGet, "/emby/Cast/Stream/movie", "cast:stream:movie:/Cast/Stream/movie"},
		{http.MethodPost, "/emby/Dlna/abc/contentdirectory/control", "dlna:control:abc:/Dlna/abc/contentdirectory/control"},
		{http.MethodPost, "/emby/Dlna/abc/ContentDirectory/Control", "dlna:control:abc:/Dlna/abc/contentdirectory/control"},
	}

	for _, tc := range cases {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusOK || rec.Body.String() != tc.want {
			t.Errorf("%s %s: got status=%d body=%q, want 200 %q", tc.method, tc.path, rec.Code, rec.Body.String(), tc.want)
		}
	}
}

func TestEmbyPrefixBackupsUpdates2FAAndTrending(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /BackupRestore/Backups/{Name}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("bakdel:" + r.PathValue("Name") + ":" + r.URL.Path))
	})
	mux.HandleFunc("GET /BackupRestore/Backups/{Name}/Download", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("bakdl:" + r.PathValue("Name") + ":" + r.URL.Path))
	})
	mux.HandleFunc("GET /System/UpdateInfo", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("updateinfo:" + r.URL.Path))
	})
	mux.HandleFunc("POST /System/CheckUpdate", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("checkupdate:" + r.URL.Path))
	})
	mux.HandleFunc("POST /System/UpdatePreferences", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("updateprefs:" + r.URL.Path))
	})
	mux.HandleFunc("GET /Users/{Id}/2FA/Status", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("2fa:status:" + r.PathValue("Id") + ":" + r.URL.Path))
	})
	mux.HandleFunc("POST /Users/{Id}/2FA/Setup", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("2fa:setup:" + r.PathValue("Id") + ":" + r.URL.Path))
	})
	mux.HandleFunc("POST /Users/{Id}/2FA/Verify", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("2fa:verify:" + r.PathValue("Id") + ":" + r.URL.Path))
	})
	mux.HandleFunc("POST /Users/{Id}/2FA/Disable", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("2fa:disable:" + r.PathValue("Id") + ":" + r.URL.Path))
	})
	mux.HandleFunc("GET /Rankings/Trending", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("trending:" + r.URL.Path))
	})
	handler := EmbyPrefixAndCase(mux)

	cases := []struct {
		method string
		path   string
		want   string
	}{
		// Dynamic backup names matching canonicalSegments ("default", "info", "download") preserve original casing
		{http.MethodDelete, "/emby/backuprestore/backups/default", "bakdel:default:/BackupRestore/Backups/default"},
		{http.MethodDelete, "/BACKUPRESTORE/BACKUPS/info", "bakdel:info:/BackupRestore/Backups/info"},
		{http.MethodGet, "/emby/backuprestore/backups/default/download", "bakdl:default:/BackupRestore/Backups/default/Download"},
		{http.MethodGet, "/backuprestore/backups/info/DOWNLOAD", "bakdl:info:/BackupRestore/Backups/info/Download"},
		{http.MethodGet, "/emby/BackupRestore/Backups/ambra-2026-01.zip/download", "bakdl:ambra-2026-01.zip:/BackupRestore/Backups/ambra-2026-01.zip/Download"},
		// System update endpoints (mixed case & /emby prefix)
		{http.MethodGet, "/emby/system/updateinfo", "updateinfo:/System/UpdateInfo"},
		{http.MethodPost, "/SYSTEM/CHECKUPDATE", "checkupdate:/System/CheckUpdate"},
		{http.MethodPost, "/emby/system/updatePreferences", "updateprefs:/System/UpdatePreferences"},
		// 2FA endpoints
		{http.MethodGet, "/emby/users/u1/2fa/status", "2fa:status:u1:/Users/u1/2FA/Status"},
		{http.MethodPost, "/users/u1/2fa/setup", "2fa:setup:u1:/Users/u1/2FA/Setup"},
		{http.MethodPost, "/emby/USERS/u1/2FA/VERIFY", "2fa:verify:u1:/Users/u1/2FA/Verify"},
		{http.MethodPost, "/emby/users/u1/2fa/disable", "2fa:disable:u1:/Users/u1/2FA/Disable"},
		// Trending endpoint
		{http.MethodGet, "/emby/rankings/trending", "trending:/Rankings/Trending"},
	}

	for _, tc := range cases {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusOK || rec.Body.String() != tc.want {
			t.Errorf("%s %s: got status=%d body=%q, want 200 %q", tc.method, tc.path, rec.Code, rec.Body.String(), tc.want)
		}
	}
}

func TestEmbyPrefixAmbraSegmentsAndContextSensitiveRules(t *testing.T) {
	mux := http.NewServeMux()
	echo := func(label string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(label + ":" + r.URL.Path))
		}
	}
	mux.HandleFunc("POST /Cast/Play", echo("cast:play"))
	mux.HandleFunc("POST /Cast/Devices/Manual", echo("cast:manual"))
	mux.HandleFunc("GET /Cast/Stream/{Id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("cast:stream:" + r.PathValue("Id") + ":" + r.URL.Path))
	})
	mux.HandleFunc("GET /Books/{Id}/Manifest", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("books:manifest:" + r.PathValue("Id") + ":" + r.URL.Path))
	})
	mux.HandleFunc("GET /Books/{Id}/Page/{Index}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("books:page:" + r.PathValue("Id") + ":" + r.PathValue("Index") + ":" + r.URL.Path))
	})
	mux.HandleFunc("GET /Books/{Id}/Resource/{Path...}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("books:res:" + r.PathValue("Id") + ":" + r.PathValue("Path")))
	})
	mux.HandleFunc("GET /Plugins/Marketplace/Repositories", echo("mp:repos"))
	mux.HandleFunc("DELETE /Plugins/Marketplace/Repositories/{Id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("mp:delrepo:" + r.PathValue("Id") + ":" + r.URL.Path))
	})
	mux.HandleFunc("GET /Plugins/Marketplace/Catalog", echo("mp:catalog"))
	mux.HandleFunc("POST /Plugins/Marketplace/Install", echo("mp:install"))
	mux.HandleFunc("POST /Plugins/{Id}/Uninstall", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("plug:uninstall:" + r.PathValue("Id") + ":" + r.URL.Path))
	})
	mux.HandleFunc("POST /Requests/{Id}/Approve", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("req:approve:" + r.PathValue("Id") + ":" + r.URL.Path))
	})
	mux.HandleFunc("POST /Requests/{Id}/Decline", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("req:decline:" + r.PathValue("Id") + ":" + r.URL.Path))
	})
	mux.HandleFunc("POST /Requests/SyncAvailable", echo("req:sync"))
	mux.HandleFunc("POST /Requests/Arr/Test", echo("req:arr"))
	mux.HandleFunc("GET /System/Info/Storage", echo("sys:storage"))
	mux.HandleFunc("GET /Users/Prefix", echo("users:prefix"))
	mux.HandleFunc("GET /System/Fonts/Fallback", echo("sys:fallback"))
	mux.HandleFunc("POST /Encoding/FullSubtitleDeliveryEncode", echo("enc:fullsub"))
	mux.HandleFunc("GET /Videos/{Id}/hls1/{PlaylistId}/init.mp4", echo("hls:init"))
	mux.HandleFunc("GET /LiveTv/Channels/{Id}/Stream", echo("livetv:stream"))
	mux.HandleFunc("GET /LiveTv/Channels/{Id}/hls/hls1/main/{Segment}", echo("livetv:hlsseg"))
	mux.HandleFunc("GET /LiveTv/LiveRecordings/{Id}/stream", echo("livetv:recstream"))
	mux.HandleFunc("GET /Dlna/{UuId}/stream/{Id}", echo("dlna:stream"))
	mux.HandleFunc("GET /Videos/{Id}/stream", echo("video:stream"))
	mux.HandleFunc("GET /Audio/{Id}/stream", echo("audio:stream"))
	mux.HandleFunc("GET /Videos/{Id}/{MediaSourceId}/Attachments/{Index}/Stream", echo("video:attstream"))

	handler := EmbyPrefixAndCase(mux)
	cases := []struct {
		method string
		path   string
		want   string
	}{
		{http.MethodPost, "/emby/cast/play", "cast:play:/Cast/Play"},
		{http.MethodPost, "/emby/CAST/DEVICES/MANUAL", "cast:manual:/Cast/Devices/Manual"},
		{http.MethodGet, "/emby/cast/stream/movies", "cast:stream:movies:/Cast/Stream/movies"},
		{http.MethodGet, "/emby/books/movies/manifest", "books:manifest:movies:/Books/movies/Manifest"},
		{http.MethodGet, "/emby/BOOKS/users/PAGE/2", "books:page:users:2:/Books/users/Page/2"},
		{http.MethodGet, "/emby/books/movies/resource/OEBPS/images/cover.jpg", "books:res:movies:OEBPS/images/cover.jpg"},
		{http.MethodGet, "/emby/plugins/marketplace/repositories", "mp:repos:/Plugins/Marketplace/Repositories"},
		{http.MethodDelete, "/emby/plugins/marketplace/repositories/default", "mp:delrepo:default:/Plugins/Marketplace/Repositories/default"},
		{http.MethodGet, "/emby/PLUGINS/MARKETPLACE/CATALOG", "mp:catalog:/Plugins/Marketplace/Catalog"},
		{http.MethodPost, "/emby/plugins/marketplace/install", "mp:install:/Plugins/Marketplace/Install"},
		{http.MethodPost, "/emby/plugins/movies/uninstall", "plug:uninstall:movies:/Plugins/movies/Uninstall"},
		{http.MethodPost, "/emby/requests/req1/approve", "req:approve:req1:/Requests/req1/Approve"},
		{http.MethodPost, "/emby/REQUESTS/req1/DECLINE", "req:decline:req1:/Requests/req1/Decline"},
		{http.MethodPost, "/emby/requests/syncavailable", "req:sync:/Requests/SyncAvailable"},
		{http.MethodPost, "/emby/requests/arr/test", "req:arr:/Requests/Arr/Test"},
		{http.MethodGet, "/emby/system/info/storage", "sys:storage:/System/Info/Storage"},
		{http.MethodGet, "/emby/users/prefix", "users:prefix:/Users/Prefix"},
		{http.MethodGet, "/emby/system/fonts/fallback", "sys:fallback:/System/Fonts/Fallback"},
		{http.MethodPost, "/emby/encoding/fullsubtitledeliveryencode", "enc:fullsub:/Encoding/FullSubtitleDeliveryEncode"},
		{http.MethodGet, "/emby/videos/v1/HLS1/p1/INIT.MP4", "hls:init:/Videos/v1/hls1/p1/init.mp4"},
		{http.MethodGet, "/emby/livetv/channels/ch1/stream", "livetv:stream:/LiveTv/Channels/ch1/Stream"},
		{http.MethodGet, "/emby/LIVETV/CHANNELS/ch1/STREAM", "livetv:stream:/LiveTv/Channels/ch1/Stream"},
		{http.MethodGet, "/emby/livetv/channels/ch1/HLS/HLS1/MAIN/seg0.ts", "livetv:hlsseg:/LiveTv/Channels/ch1/hls/hls1/main/seg0.ts"},
		{http.MethodGet, "/emby/livetv/liverecordings/rec1/STREAM", "livetv:recstream:/LiveTv/LiveRecordings/rec1/stream"},
		{http.MethodGet, "/emby/dlna/srv1/STREAM/item1", "dlna:stream:/Dlna/srv1/stream/item1"},
		{http.MethodGet, "/emby/videos/v1/STREAM", "video:stream:/Videos/v1/stream"},
		{http.MethodGet, "/emby/audio/a1/STREAM", "audio:stream:/Audio/a1/stream"},
		{http.MethodGet, "/emby/videos/v1/ms1/attachments/0/stream", "video:attstream:/Videos/v1/ms1/Attachments/0/Stream"},
	}

	for _, tc := range cases {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusOK || rec.Body.String() != tc.want {
			t.Errorf("%s %s: got status=%d body=%q, want 200 %q", tc.method, tc.path, rec.Code, rec.Body.String(), tc.want)
		}
	}
}


