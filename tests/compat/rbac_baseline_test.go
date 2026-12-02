package compat_test

import (
	"net/http"
	"strings"
	"testing"
)

func isIntentionalAnonymousReadRoute(method, tmpl string) bool {
	if method != http.MethodGet && method != http.MethodHead {
		return false
	}
	// Image GET/HEAD routes remain accessible without Authorization headers for browser <img> tags,
	// guarded by per-image unguessable ?tag= validation (returning 404 when missing/mismatched).
	if strings.Contains(tmpl, "/Images/") {
		return true
	}
	// Static localization dictionaries and client registration status probes.
	if strings.HasPrefix(tmpl, "/Localization/") || strings.HasPrefix(tmpl, "/Registrations/") {
		return true
	}
	return false
}

func isScopedSelfServiceRoute(method, tmpl string) bool {
	if method != http.MethodGet {
		return false
	}
	// Handler-scoped endpoints that restrict non-admin callers to their own user/device records,
	// or return read-only static external provider metadata descriptors.
	switch tmpl {
	case "/Users", "/Devices", "/Items/{Id}/ExternalIdInfos", "/Items/Intros":
		return true
	default:
		return false
	}
}

func isHardenedAuthRequiredRoute(method, tmpl string) bool {
	if tmpl == "/Items/{Id}/File" || tmpl == "/Videos/{Id}/index.bif" {
		return true
	}
	if strings.HasPrefix(tmpl, "/Videos/{Id}/{MediaSourceId}/Subtitles/") ||
		strings.HasPrefix(tmpl, "/Videos/{Id}/hls1/") {
		return true
	}
	if method == http.MethodPost && tmpl == "/Webhooks/Test" {
		return true
	}
	return false
}

func isHardenedAdminOnlyRoute(method, tmpl string) bool {
	if method == http.MethodGet && tmpl == "/Providers/Subtitles/Subtitles/{Id}" {
		return true
	}
	if method == http.MethodPost && tmpl == "/Webhooks/Test" {
		return true
	}
	if tmpl == "/Devices/CameraUploads" {
		return true
	}
	if tmpl == "/Items/{Id}/RemoteSearch/Subtitles/{Language}" || tmpl == "/Items/{Id}/RemoteSearch/Subtitles/{SubtitleId}" {
		return true
	}
	return false
}

func TestRBACBaselineEnforcement(t *testing.T) {
	srv, cfg, adminToken, adminID := newCompatTestServer(t)
	defer srv.Close()

	create := sendCompatRequest(srv.Handler, http.MethodPost, "/Users/New", adminToken, []byte(`{"Name":"rbac-reader","Password":"rbac-test-password","IsAdministrator":false}`))
	if create.Code != http.StatusOK {
		t.Fatalf("create user failed: %d %s", create.Code, create.Body.String())
	}
	readerToken, _ := loginUser(t, srv.Handler, "rbac-reader", "rbac-test-password", "rbac-baseline-device")

	for _, rt := range loadBaselineRoutes(t) {
		for _, v := range strings.Split(rt.Verbs, ",") {
			method := strings.TrimSpace(strings.ToUpper(v))
			if method == "" {
				continue
			}
			path := materializePath(rt.Path, adminID, "nonexistent-item-id", "src-0", cfg.ServerID)
			if !strings.HasPrefix(path, "/") {
				path = "/" + path
			}
			embyPath := "/emby" + path

			requiresAuth := (rt.AuthRequired || isHardenedAuthRequiredRoute(method, rt.Path)) &&
				!isIntentionalAnonymousReadRoute(method, rt.Path)
			if requiresAuth {
				for _, targetPath := range []string{path, embyPath} {
					w := sendCompatRequest(srv.Handler, method, targetPath, "", nil)
					if w.Code != http.StatusUnauthorized {
						t.Errorf("ANON %s %s (tmpl=%s roles=%q): expected 401, got %d (%s)", method, targetPath, rt.Path, rt.Roles, w.Code, strings.TrimSpace(w.Body.String()))
					}
				}
			}

			requiresAdmin := (strings.Contains(strings.ToLower(rt.Roles), "admin") && !isScopedSelfServiceRoute(method, rt.Path)) ||
				isHardenedAdminOnlyRoute(method, rt.Path)
			if requiresAdmin {
				for _, targetPath := range []string{path, embyPath} {
					w := sendCompatRequest(srv.Handler, method, targetPath, readerToken, nil)
					if w.Code != http.StatusForbidden {
						t.Errorf("NON-ADMIN %s %s (tmpl=%s roles=%q): expected 403, got %d (%s)", method, targetPath, rt.Path, rt.Roles, w.Code, strings.TrimSpace(w.Body.String()))
					}
				}
			}
		}
	}
}
