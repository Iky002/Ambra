package cast

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/api/middleware"
	corecast "github.com/ambra-media/ambra/internal/core/cast"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	defaultDiscoverTimeout = 2 * time.Second
	castStreamTokenTTL     = 6 * time.Hour
	activeOwnerTTL         = 4 * time.Hour
)

// AuthFuncs decouples route registration from the concrete middleware package.
type AuthFuncs struct {
	RequireAuth   func(http.Handler) http.Handler
	RequireAdmin  func(http.Handler) http.Handler
	UserIDFromCtx func(context.Context) string
}

// StreamURLBuilder builds the direct stream URL delivered to a DLNA MediaRenderer.
type StreamURLBuilder func(r *http.Request, item *sqlite.ItemRecord, token string) string

// Handler exposes HTTP endpoints for DLNA PlayTo device discovery and playback control.
type Handler struct {
	mgr            *corecast.Manager
	repo           *sqlite.LibraryRepo
	users          *sqlite.UserRepo
	auth           AuthFuncs
	BuildStreamURL   StreamURLBuilder
	nowFn            func() time.Time
	resolveLANHostFn func(rendererHost string) string

	secretMu     sync.Mutex
	streamSecret []byte

	ownerMu       sync.RWMutex
	activeOwners  map[string]string    // deviceID -> userID
	activeOwnerAt map[string]time.Time // deviceID -> ownership timestamp
}

// New constructs a DLNA PlayTo HTTP handler.
func New(mgr *corecast.Manager, repo *sqlite.LibraryRepo, users *sqlite.UserRepo) *Handler {
	if mgr == nil {
		mgr = corecast.NewManager()
	}
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	return &Handler{
		mgr:           mgr,
		repo:          repo,
		users:         users,
		streamSecret:  secret,
		activeOwners:  make(map[string]string),
		activeOwnerAt: make(map[string]time.Time),
	}
}

// RegisterRoutes registers all authenticated /Cast/* routes and the HMAC-verified /Cast/Stream/{Id} route on mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux, auth AuthFuncs) {
	h.auth = auth
	wrapAuth := auth.RequireAuth
	if wrapAuth == nil {
		wrapAuth = passthrough
	}
	wrapAdmin := auth.RequireAdmin
	if wrapAdmin == nil {
		wrapAdmin = wrapAuth
	}

	mux.Handle("GET /Cast/Devices", wrapAuth(http.HandlerFunc(h.handleListDevices)))
	mux.Handle("POST /Cast/Discover", wrapAuth(http.HandlerFunc(h.handleDiscover)))
	mux.Handle("POST /Cast/Devices/Manual", wrapAdmin(http.HandlerFunc(h.handleAddManualDevice)))
	mux.Handle("DELETE /Cast/Devices/{Id}", wrapAdmin(http.HandlerFunc(h.handleDeleteDevice)))
	mux.Handle("POST /Cast/Play", wrapAuth(http.HandlerFunc(h.handlePlay)))
	mux.Handle("POST /Cast/Control", wrapAuth(http.HandlerFunc(h.handleControl)))
	mux.Handle("GET /Cast/Devices/{Id}/Status", wrapAuth(http.HandlerFunc(h.handleDeviceStatus)))
	// Unauthenticated endpoint verified via short-lived item-scoped HMAC token (exp + sig) for DLNA renderers.
	mux.HandleFunc("GET /Cast/Stream/{Id}", h.handleCastStream)
}

func passthrough(next http.Handler) http.Handler {
	return next
}

func (h *Handler) setActiveOwner(deviceID, userID string) {
	h.ownerMu.Lock()
	if h.activeOwners == nil {
		h.activeOwners = make(map[string]string)
	}
	if h.activeOwnerAt == nil {
		h.activeOwnerAt = make(map[string]time.Time)
	}
	h.activeOwners[deviceID] = userID
	h.activeOwnerAt[deviceID] = h.nowUTC()
	h.ownerMu.Unlock()
}

func (h *Handler) clearActiveOwner(deviceID string) {
	h.ownerMu.Lock()
	delete(h.activeOwners, deviceID)
	delete(h.activeOwnerAt, deviceID)
	h.ownerMu.Unlock()
}

func (h *Handler) clearActiveOwnerIfMatch(deviceID, expectedOwner string) {
	h.ownerMu.Lock()
	if cur, ok := h.activeOwners[deviceID]; ok && cur == expectedOwner {
		delete(h.activeOwners, deviceID)
		delete(h.activeOwnerAt, deviceID)
	}
	h.ownerMu.Unlock()
}

// PurgeUser clears any active DLNA cast device ownership entries belonging to userID.
func (h *Handler) PurgeUser(userID string) {
	norm := guid.Normalize(userID)
	if h == nil || norm == "" {
		return
	}
	h.ownerMu.Lock()
	for devID, owner := range h.activeOwners {
		if guid.Normalize(owner) == norm {
			delete(h.activeOwners, devID)
			delete(h.activeOwnerAt, devID)
		}
	}
	h.ownerMu.Unlock()
}

func isIdleCastState(state string) bool {
	switch strings.ToUpper(strings.TrimSpace(state)) {
	case "", "STOPPED", "NO_MEDIA_PRESENT", "UNKNOWN":
		return true
	default:
		return false
	}
}

func (h *Handler) callerIdentity(r *http.Request) (userID string, isAdmin bool) {
	ctx := r.Context()
	if ac, ok := middleware.AuthFromContext(ctx); ok && ac != nil {
		isAdmin = ac.IsAdmin()
		if ac.User != nil {
			userID = strings.TrimSpace(ac.User.ID)
			if ac.User.IsAdmin || ac.User.Policy.IsAdministrator {
				isAdmin = true
			}
		}
	}
	if userID == "" && h.auth.UserIDFromCtx != nil {
		userID = strings.TrimSpace(h.auth.UserIDFromCtx(ctx))
	}
	if userID != "" && !isAdmin && h.users != nil {
		if u, err := h.users.GetUserByID(ctx, userID); err == nil && u != nil && (u.IsAdmin || u.Policy.IsAdministrator) {
			isAdmin = true
		}
	}
	return userID, isAdmin
}

func (h *Handler) canControlDevice(r *http.Request, deviceID string) bool {
	return h.canControlDeviceWithProbe(r, deviceID, false)
}

func (h *Handler) canControlDeviceWithProbe(r *http.Request, deviceID string, probeIdle bool) bool {
	h.ownerMu.RLock()
	owner := h.activeOwners[deviceID]
	ownerAt := h.activeOwnerAt[deviceID]
	h.ownerMu.RUnlock()
	if owner == "" {
		return true
	}
	if !ownerAt.IsZero() && h.nowUTC().Sub(ownerAt) > activeOwnerTTL {
		h.clearActiveOwnerIfMatch(deviceID, owner)
		return true
	}
	uid, isAdmin := h.callerIdentity(r)
	if isAdmin {
		return true
	}
	if uid != "" && guid.Normalize(uid) == guid.Normalize(owner) {
		return true
	}
	if probeIdle && h.mgr != nil {
		st, err := h.mgr.GetStatus(r.Context(), deviceID)
		if err != nil || isIdleCastState(st.State) {
			h.clearActiveOwnerIfMatch(deviceID, owner)
			return true
		}
	}
	return false
}

func (h *Handler) handleListDevices(w http.ResponseWriter, _ *http.Request) {
	httpx.JSON(w, http.StatusOK, map[string]any{
		"devices": h.mgr.Devices(),
	})
}

func (h *Handler) handleDiscover(w http.ResponseWriter, r *http.Request) {
	devices, err := h.mgr.Discover(r.Context(), defaultDiscoverTimeout)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"devices": devices,
	})
}

func (h *Handler) handleAddManualDevice(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DescriptionURL string `json:"description_url"`
	}
	if err := httpx.DecodeJSONLimit(r, &body, 0); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	descURL := strings.TrimSpace(body.DescriptionURL)
	if descURL == "" {
		httpx.Error(w, http.StatusBadRequest, "description_url is required")
		return
	}

	dev, err := h.mgr.AddManualDevice(r.Context(), descURL)
	if err != nil {
		if errors.Is(err, corecast.ErrInvalidDeviceURL) || errors.Is(err, corecast.ErrUnsupportedMedia) {
			httpx.Error(w, http.StatusBadRequest, err.Error())
			return
		}
		httpx.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{
		"device": dev,
	})
}

func (h *Handler) handleDeleteDevice(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("Id"))
	if id == "" {
		httpx.Error(w, http.StatusBadRequest, "device id is required")
		return
	}
	if !h.mgr.RemoveDevice(id) {
		httpx.Error(w, http.StatusNotFound, "device not found")
		return
	}
	h.clearActiveOwner(id)
	httpx.NoContent(w)
}

func isPlayableCastItemType(itemType string) bool {
	switch strings.ToLower(strings.TrimSpace(itemType)) {
	case "movie", "episode", "video", "musicvideo", "audio", "audiobook", "recording":
		return true
	default:
		return false
	}
}

func (h *Handler) handlePlay(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DeviceID           string `json:"device_id"`
		ItemID             string `json:"item_id"`
		StartPositionTicks int64  `json:"start_position_ticks"`
	}
	if err := httpx.DecodeJSONLimit(r, &body, 0); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	deviceID := strings.TrimSpace(body.DeviceID)
	itemID := strings.TrimSpace(body.ItemID)
	if deviceID == "" || itemID == "" {
		httpx.Error(w, http.StatusBadRequest, "device_id and item_id are required")
		return
	}
	if _, ok := h.mgr.GetDevice(deviceID); !ok {
		httpx.Error(w, http.StatusNotFound, "device not found")
		return
	}
	if !h.canControlDeviceWithProbe(r, deviceID, true) {
		httpx.Error(w, http.StatusForbidden, "device is currently controlled by another user")
		return
	}
	if h.repo == nil {
		httpx.Error(w, http.StatusInternalServerError, "library repository is not configured")
		return
	}

	item, err := h.repo.GetItemRecordByID(r.Context(), itemID)
	if err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			httpx.Error(w, http.StatusNotFound, "item not found")
			return
		}
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}

	if !h.canUserAccessItem(r, item) {
		httpx.Error(w, http.StatusForbidden, "access to item denied by user policy")
		return
	}
	if strings.EqualFold(strings.TrimSpace(item.Type), "TvChannel") {
		httpx.Error(w, http.StatusBadRequest, "live TV channels cannot be cast via DLNA")
		return
	}
	if !isPlayableCastItemType(item.Type) {
		httpx.Error(w, http.StatusBadRequest, "item type is not playable via DLNA cast")
		return
	}
	mediaPath := strings.TrimSpace(item.Path)
	if mediaPath == "" {
		if sources, sErr := h.repo.GetMediaSourcesByItemID(r.Context(), item.ID); sErr == nil && len(sources) > 0 {
			mediaPath = strings.TrimSpace(sources[0].Path)
		}
	}
	if item.IsStrm || isCastHTTPURL(mediaPath) || strings.EqualFold(filepath.Ext(mediaPath), ".strm") {
		httpx.Error(w, http.StatusBadRequest, "remote and .strm items cannot be cast via DLNA")
		return
	}

	token := h.extractToken(r)
	streamURL := h.buildStreamURLForDevice(r, deviceID, item, token)
	meta := corecast.MediaMetadata{
		Title:       item.Name,
		Artist:      strings.Join(item.Extra.Artists, ", "),
		Album:       item.Extra.Album,
		ContentType: inferContentType(item),
		MediaType:   item.MediaType,
	}

	if err := h.mgr.SetAVTransportURI(r.Context(), deviceID, streamURL, meta); err != nil {
		httpx.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	if err := h.mgr.Play(r.Context(), deviceID); err != nil {
		httpx.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	if uid, _ := h.callerIdentity(r); uid != "" {
		h.setActiveOwner(deviceID, uid)
	}
	if body.StartPositionTicks > 0 {
		posSec := float64(body.StartPositionTicks) / 1e7
		if err := h.mgr.Seek(r.Context(), deviceID, posSec); err != nil {
			httpx.Error(w, http.StatusBadGateway, err.Error())
			return
		}
	}

	httpx.JSON(w, http.StatusOK, map[string]any{
		"status":    "playing",
		"device_id": deviceID,
		"item_id":   item.ID,
	})
}

func (h *Handler) handleControl(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DeviceID        string  `json:"device_id"`
		Command         string  `json:"command"`
		PositionSeconds float64 `json:"position_seconds"`
		Volume          int     `json:"volume"`
	}
	if err := httpx.DecodeJSONLimit(r, &body, 0); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	deviceID := strings.TrimSpace(body.DeviceID)
	cmd := strings.ToLower(strings.TrimSpace(body.Command))
	if deviceID == "" || cmd == "" {
		httpx.Error(w, http.StatusBadRequest, "device_id and command are required")
		return
	}
	if _, ok := h.mgr.GetDevice(deviceID); !ok {
		httpx.Error(w, http.StatusNotFound, "device not found")
		return
	}
	if !h.canControlDevice(r, deviceID) {
		httpx.Error(w, http.StatusForbidden, "device is currently controlled by another user")
		return
	}

	var err error
	switch cmd {
	case "play":
		err = h.mgr.Play(r.Context(), deviceID)
	case "pause":
		err = h.mgr.Pause(r.Context(), deviceID)
	case "stop":
		err = h.mgr.Stop(r.Context(), deviceID)
	case "seek":
		err = h.mgr.Seek(r.Context(), deviceID, body.PositionSeconds)
	case "volume":
		err = h.mgr.SetVolume(r.Context(), deviceID, body.Volume)
	default:
		httpx.Error(w, http.StatusBadRequest, fmt.Sprintf("unsupported command %q", body.Command))
		return
	}
	if err != nil {
		if errors.Is(err, corecast.ErrNoVolumeControl) {
			httpx.Error(w, http.StatusBadRequest, err.Error())
			return
		}
		httpx.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	if cmd == "stop" {
		h.clearActiveOwner(deviceID)
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"status": "ok",
	})
}

func sanitizeCurrentURI(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil {
		if idx := strings.IndexByte(s, '?'); idx >= 0 {
			return s[:idx]
		}
		return s
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func (h *Handler) handleDeviceStatus(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("Id"))
	if id == "" {
		httpx.Error(w, http.StatusBadRequest, "device id is required")
		return
	}
	if _, ok := h.mgr.GetDevice(id); !ok {
		httpx.Error(w, http.StatusNotFound, "device not found")
		return
	}
	if !h.canControlDevice(r, id) {
		httpx.Error(w, http.StatusForbidden, "device is currently controlled by another user")
		return
	}
	status, err := h.mgr.GetStatus(r.Context(), id)
	if err != nil {
		if errors.Is(err, corecast.ErrDeviceNotFound) {
			httpx.Error(w, http.StatusNotFound, "device not found")
			return
		}
		httpx.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	status.CurrentURI = sanitizeCurrentURI(status.CurrentURI)
	httpx.JSON(w, http.StatusOK, status)
}

func (h *Handler) canUserAccessItem(r *http.Request, item *sqlite.ItemRecord) bool {
	if item == nil {
		return false
	}
	ctx := r.Context()

	var user *sqlite.UserRecord
	if ac, ok := middleware.AuthFromContext(ctx); ok && ac != nil {
		if ac.IsAdmin() {
			return true
		}
		user = ac.User
	}

	if user == nil && h.auth.UserIDFromCtx != nil && h.users != nil {
		if uid := strings.TrimSpace(h.auth.UserIDFromCtx(ctx)); uid != "" {
			if u, err := h.users.GetUserByID(ctx, uid); err == nil && u != nil {
				user = u
			}
		}
	}

	if user != nil && h.users != nil {
		if fresh, err := h.users.GetUserByID(ctx, user.ID); err == nil && fresh != nil {
			user = fresh
		}
	}

	if user == nil {
		// If no auth middleware/user repo is configured in unit tests with passthrough, allow only when users repo is nil.
		return h.users == nil
	}
	if user.IsAdmin || user.Policy.IsAdministrator {
		return true
	}
	if !user.Policy.EnableMediaPlayback {
		return false
	}
	if item.LibraryID != "" && !h.repo.CanUserAccessLibrary(ctx, user.Policy, item.LibraryID) {
		return false
	}
	blocked, err := h.repo.IsItemBlockedByPolicy(ctx, item, user.Policy)
	return err == nil && !blocked
}

func (h *Handler) extractToken(r *http.Request) string {
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && ac.Token != "" {
		return ac.Token
	}
	info := middleware.ExtractClientInfo(r)
	return info.Token
}

func (h *Handler) nowUTC() time.Time {
	if h != nil && h.nowFn != nil {
		return h.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (h *Handler) signingSecret() []byte {
	h.secretMu.Lock()
	defer h.secretMu.Unlock()
	if len(h.streamSecret) == 0 {
		secret := make([]byte, 32)
		_, _ = rand.Read(secret)
		h.streamSecret = secret
	}
	return h.streamSecret
}

func (h *Handler) signStreamToken(itemID string, exp int64) string {
	mac := hmac.New(sha256.New, h.signingSecret())
	_, _ = fmt.Fprintf(mac, "cast-stream:%s:%d", itemID, exp)
	return hex.EncodeToString(mac.Sum(nil))
}

func (h *Handler) verifyStreamToken(itemID, expStr, sig string) bool {
	itemID = strings.TrimSpace(itemID)
	expStr = strings.TrimSpace(expStr)
	sig = strings.TrimSpace(sig)
	if itemID == "" || expStr == "" || sig == "" {
		return false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || exp <= 0 {
		return false
	}
	if h.nowUTC().Unix() > exp {
		return false
	}
	gotMAC, err := hex.DecodeString(sig)
	if err != nil || len(gotMAC) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, h.signingSecret())
	_, _ = fmt.Fprintf(mac, "cast-stream:%s:%d", itemID, exp)
	return hmac.Equal(gotMAC, mac.Sum(nil))
}

func parseRemoteAddr(raw string) (netip.Addr, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Addr{}, false
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	s = strings.Trim(s, "[]")
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.WithZone("").Unmap(), true
}

func (h *Handler) buildStreamURL(r *http.Request, item *sqlite.ItemRecord, token string) string {
	return h.buildStreamURLForDevice(r, "", item, token)
}

func (h *Handler) buildStreamURLForDevice(r *http.Request, deviceID string, item *sqlite.ItemRecord, token string) string {
	if h.BuildStreamURL != nil {
		return h.BuildStreamURL(r, item, token)
	}
	trustedProxy := false
	if addr, ok := parseRemoteAddr(r.RemoteAddr); ok && netutil.IsTrustedProxyIP(addr) {
		trustedProxy = true
	}

	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	} else if trustedProxy {
		proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))
		if idx := strings.IndexByte(proto, ','); idx >= 0 {
			proto = strings.TrimSpace(proto[:idx])
		}
		if strings.EqualFold(proto, "https") {
			scheme = "https"
		}
	}

	host := strings.TrimSpace(r.Host)
	if trustedProxy {
		if xfHost := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xfHost != "" {
			if idx := strings.IndexByte(xfHost, ','); idx >= 0 {
				xfHost = strings.TrimSpace(xfHost[:idx])
			}
			if xfHost != "" && !strings.ContainsAny(xfHost, " /\\@\r\n\t?#") {
				host = xfHost
			}
		}
	}

	rendererHost := h.rendererHostForDevice(deviceID)
	if host == "" {
		if rendererHost != "" && !isLoopbackHost(rendererHost) {
			if lanIP := h.resolveLANIPv4(rendererHost); lanIP != "" {
				host = net.JoinHostPort(lanIP, "8096")
			}
		}
		if host == "" {
			host = "localhost:8096"
		}
	} else {
		hostname, port := splitHostOptionalPort(host)
		if isLoopbackHost(hostname) {
			if lanIP := h.resolveLANIPv4(rendererHost); lanIP != "" {
				if port != "" {
					host = net.JoinHostPort(lanIP, port)
				} else {
					host = lanIP
				}
			}
		}
	}

	exp := h.nowUTC().Add(castStreamTokenTTL).Unix()
	sig := h.signStreamToken(item.ID, exp)
	q := url.Values{}
	q.Set("exp", strconv.FormatInt(exp, 10))
	q.Set("sig", sig)
	return fmt.Sprintf("%s://%s/Cast/Stream/%s?%s", scheme, host, url.PathEscape(item.ID), q.Encode())
}

func (h *Handler) rendererHostForDevice(deviceID string) string {
	if h == nil || h.mgr == nil || strings.TrimSpace(deviceID) == "" {
		return ""
	}
	dev, ok := h.mgr.GetDevice(deviceID)
	if !ok {
		return ""
	}
	if host, _ := splitHostOptionalPort(dev.Host); host != "" {
		return host
	}
	for _, raw := range []string{dev.AVTransportURL, dev.DescriptionURL} {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			return u.Hostname()
		}
	}
	return ""
}

func splitHostOptionalPort(raw string) (string, string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ""
	}
	if host, port, err := net.SplitHostPort(s); err == nil {
		return host, port
	}
	return strings.Trim(s, "[]"), ""
}

func isLoopbackHost(hostname string) bool {
	s := strings.ToLower(strings.TrimSpace(strings.Trim(hostname, "[]")))
	if s == "" {
		return false
	}
	if s == "localhost" || strings.HasSuffix(s, ".localhost") {
		return true
	}
	addr, err := netip.ParseAddr(s)
	return err == nil && addr.WithZone("").Unmap().IsLoopback()
}

func (h *Handler) resolveLANIPv4(rendererHost string) string {
	if h != nil && h.resolveLANHostFn != nil {
		return strings.TrimSpace(h.resolveLANHostFn(rendererHost))
	}
	return resolveLANIPv4ForRenderer(rendererHost)
}

func resolveLANIPv4ForRenderer(rendererHost string) string {
	host, _ := splitHostOptionalPort(rendererHost)
	if host != "" && !isLoopbackHost(host) {
		if conn, err := net.DialTimeout("udp", net.JoinHostPort(host, "80"), 500*time.Millisecond); err == nil {
			defer conn.Close()
			if udpAddr, ok := conn.LocalAddr().(*net.UDPAddr); ok && udpAddr.IP != nil {
				if ip4 := udpAddr.IP.To4(); ip4 != nil && !ip4.IsLoopback() && !ip4.IsUnspecified() {
					return ip4.String()
				}
			}
		}
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	rendererIP := net.ParseIP(host)
	var privateFallback string
	var anyFallback string
	for _, addr := range addrs {
		ipNet, ok := addr.(*net.IPNet)
		if !ok || ipNet == nil || ipNet.IP == nil {
			continue
		}
		ip4 := ipNet.IP.To4()
		if ip4 == nil || ip4.IsLoopback() || ip4.IsUnspecified() || ip4.IsLinkLocalUnicast() {
			continue
		}
		if rendererIP != nil && ipNet.Contains(rendererIP) {
			return ip4.String()
		}
		if privateFallback == "" && ip4.IsPrivate() {
			privateFallback = ip4.String()
		}
		if anyFallback == "" {
			anyFallback = ip4.String()
		}
	}
	if privateFallback != "" {
		return privateFallback
	}
	return anyFallback
}

func isCastHTTPURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func isCastPathWithinDir(rootDir, targetFile string) bool {
	if rootDir == "" || targetFile == "" {
		return false
	}
	cleanRoot := filepath.Clean(rootDir)
	cleanTarget := filepath.Clean(targetFile)
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func (h *Handler) isPathWithinRegisteredLibraries(ctx context.Context, realTarget string) bool {
	if h == nil || h.repo == nil || realTarget == "" {
		return false
	}
	libs, err := h.repo.ListLibraries(ctx)
	if err != nil || len(libs) == 0 {
		return false
	}
	cleanTarget := filepath.Clean(realTarget)
	for _, lib := range libs {
		for _, rawRoot := range lib.Paths {
			rawRoot = strings.TrimSpace(rawRoot)
			if rawRoot == "" {
				continue
			}
			realRoot, err := filepath.EvalSymlinks(rawRoot)
			if err != nil {
				realRoot, err = filepath.Abs(rawRoot)
				if err != nil {
					continue
				}
			}
			if isCastPathWithinDir(realRoot, cleanTarget) {
				return true
			}
		}
	}
	return false
}

func (h *Handler) handleCastStream(w http.ResponseWriter, r *http.Request) {
	itemID := strings.TrimSpace(r.PathValue("Id"))
	q := r.URL.Query()
	if !h.verifyStreamToken(itemID, q.Get("exp"), q.Get("sig")) {
		httpx.Error(w, http.StatusForbidden, "invalid or expired cast stream token")
		return
	}
	if h.repo == nil {
		httpx.Error(w, http.StatusInternalServerError, "library repository is not configured")
		return
	}

	item, err := h.repo.GetItemRecordByID(r.Context(), itemID)
	if err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			httpx.Error(w, http.StatusNotFound, "item not found")
			return
		}
		httpx.Error(w, http.StatusInternalServerError, "failed to load item")
		return
	}
	if !isPlayableCastItemType(item.Type) {
		httpx.Error(w, http.StatusBadRequest, "item type is not playable via DLNA cast")
		return
	}

	mediaPath := strings.TrimSpace(item.Path)
	if mediaPath == "" {
		if sources, sErr := h.repo.GetMediaSourcesByItemID(r.Context(), item.ID); sErr == nil && len(sources) > 0 {
			mediaPath = strings.TrimSpace(sources[0].Path)
		}
	}
	if mediaPath == "" {
		httpx.Error(w, http.StatusNotFound, "media file not found")
		return
	}
	if isCastHTTPURL(mediaPath) || strings.EqualFold(filepath.Ext(mediaPath), ".strm") {
		httpx.Error(w, http.StatusForbidden, "invalid media file path")
		return
	}

	realPath, err := filepath.EvalSymlinks(mediaPath)
	if err != nil {
		if os.IsNotExist(err) {
			httpx.Error(w, http.StatusNotFound, "media file missing on disk")
			return
		}
		httpx.Error(w, http.StatusForbidden, "media file path is not accessible")
		return
	}
	realPath = filepath.Clean(realPath)
	if strings.EqualFold(filepath.Ext(realPath), ".strm") {
		httpx.Error(w, http.StatusForbidden, "invalid media file path")
		return
	}
	if !h.isPathWithinRegisteredLibraries(r.Context(), realPath) {
		httpx.Error(w, http.StatusForbidden, "media file path is outside registered libraries")
		return
	}

	preStat, err := os.Stat(realPath)
	if err != nil {
		if os.IsNotExist(err) {
			httpx.Error(w, http.StatusNotFound, "media file missing on disk")
			return
		}
		httpx.Error(w, http.StatusForbidden, "media file is not accessible")
		return
	}
	if preStat.IsDir() {
		httpx.Error(w, http.StatusNotFound, "media file missing on disk")
		return
	}
	if !preStat.Mode().IsRegular() {
		httpx.Error(w, http.StatusForbidden, "media file is not a regular file")
		return
	}

	f, err := os.Open(realPath)
	if err != nil {
		if os.IsNotExist(err) {
			httpx.Error(w, http.StatusNotFound, "media file missing on disk")
			return
		}
		httpx.Error(w, http.StatusForbidden, "failed to open media file")
		return
	}
	defer f.Close()

	stat, err := f.Stat()
	if err != nil || stat.IsDir() || !stat.Mode().IsRegular() {
		httpx.Error(w, http.StatusForbidden, "media file is not a regular file")
		return
	}

	w.Header().Set("Content-Type", inferContentType(item))
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, stat.Name(), stat.ModTime(), f)
}

func inferContentType(item *sqlite.ItemRecord) string {
	c := strings.ToLower(strings.TrimSpace(item.Container))
	switch c {
	case "mp4", "m4v":
		return "video/mp4"
	case "mkv":
		return "video/x-matroska"
	case "webm":
		return "video/webm"
	case "ts", "m2ts":
		return "video/mp2t"
	case "mp3":
		return "audio/mpeg"
	case "flac":
		return "audio/flac"
	case "m4a", "aac":
		return "audio/mp4"
	case "ogg", "opus":
		return "audio/ogg"
	case "wav":
		return "audio/wav"
	}
	if strings.EqualFold(item.MediaType, "Audio") || strings.EqualFold(item.Type, "Audio") {
		return "audio/mpeg"
	}
	return "video/mp4"
}
