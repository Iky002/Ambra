package cloudsync

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/ambra-media/ambra/internal/api/httpx"
	corecloud "github.com/ambra-media/ambra/internal/core/cloudsync"
)

// AuthFuncs decouples route registration from the concrete middleware package.
type AuthFuncs struct {
	RequireAuth   func(http.Handler) http.Handler
	RequireAdmin  func(http.Handler) http.Handler
	UserIDFromCtx func(context.Context) string
}

// Handler serves admin-only cloud mount configuration, browsing, and .strm sync endpoints.
type Handler struct {
	svc  *corecloud.Service
	auth AuthFuncs
}

// New constructs a cloudsync HTTP handler.
func New(svc *corecloud.Service) *Handler {
	return &Handler{svc: svc}
}

// RegisterRoutes mounts all admin-only cloud mount routes onto mux.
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

	handleAdmin := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, wrapAdmin(fn))
	}

	handleAdmin("GET /api/admin/cloud-mounts", h.handleListMounts)
	handleAdmin("POST /api/admin/cloud-mounts", h.handleUpsertMount)
	handleAdmin("DELETE /api/admin/cloud-mounts/{Id}", h.handleDeleteMount)
	handleAdmin("POST /api/admin/cloud-mounts/{Id}/sync", h.handleSyncMount)
	handleAdmin("POST /api/admin/cloud-mounts/browse", h.handleBrowseMount)
}

func (h *Handler) handleListMounts(w http.ResponseWriter, r *http.Request) {
	mounts, err := h.svc.ListMounts(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if mounts == nil {
		mounts = []corecloud.MountConfig{}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"mounts": mounts,
	})
}

type upsertMountRequest struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	Provider        string    `json:"provider"`
	Enabled         bool      `json:"enabled"`
	BaseURL         string    `json:"base_url"`
	RemotePath      string    `json:"remote_path"`
	Username        string    `json:"username"`
	Password        string    `json:"password"`
	Token           string    `json:"token"`
	ClearPassword   bool      `json:"clear_password,omitempty"`
	ClearToken      bool      `json:"clear_token,omitempty"`
	LocalStrmDir    string    `json:"local_strm_dir"`
	StreamURLPrefix *string   `json:"stream_url_prefix"`
	AllowPrivateLAN *bool     `json:"allow_private_lan"`
	Extensions      *[]string `json:"extensions"`
	DeleteOrphans   *bool     `json:"delete_orphans"`
}

func (h *Handler) handleUpsertMount(w http.ResponseWriter, r *http.Request) {
	var req upsertMountRequest
	if err := httpx.DecodeJSONLimit(r, &req, 0); err != nil {
		if errors.Is(err, httpx.ErrBodyTooLarge) {
			httpx.Error(w, http.StatusRequestEntityTooLarge, err.Error())
			return
		}
		httpx.Error(w, http.StatusBadRequest, "invalid cloud mount payload")
		return
	}

	allowPrivateLAN := true
	deleteOrphans := true
	var streamURLPrefix string
	var extensions []string

	if id := strings.TrimSpace(req.ID); id != "" {
		existing, err := h.svc.GetMount(r.Context(), id)
		if err == nil {
			allowPrivateLAN = existing.AllowPrivateLAN
			deleteOrphans = existing.DeleteOrphans
			streamURLPrefix = existing.StreamURLPrefix
			extensions = existing.Extensions
		} else if !errors.Is(err, corecloud.ErrMountNotFound) {
			writeServiceError(w, err)
			return
		}
	}

	if req.AllowPrivateLAN != nil {
		allowPrivateLAN = *req.AllowPrivateLAN
	}
	if req.DeleteOrphans != nil {
		deleteOrphans = *req.DeleteOrphans
	}
	if req.StreamURLPrefix != nil {
		streamURLPrefix = *req.StreamURLPrefix
	}
	if req.Extensions != nil {
		extensions = *req.Extensions
	}

	cfg := corecloud.MountConfig{
		ID:              req.ID,
		Name:            req.Name,
		Provider:        req.Provider,
		Enabled:         req.Enabled,
		BaseURL:         req.BaseURL,
		RemotePath:      req.RemotePath,
		Username:        req.Username,
		Password:        req.Password,
		Token:           req.Token,
		ClearPassword:   req.ClearPassword,
		ClearToken:      req.ClearToken,
		LocalStrmDir:    req.LocalStrmDir,
		StreamURLPrefix: streamURLPrefix,
		AllowPrivateLAN: allowPrivateLAN,
		Extensions:      extensions,
		DeleteOrphans:   deleteOrphans,
	}

	saved, err := h.svc.UpsertMount(r.Context(), cfg)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, saved)
}

func (h *Handler) handleDeleteMount(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("Id"))
	if id == "" {
		httpx.Error(w, http.StatusBadRequest, "mount id is required")
		return
	}
	if err := h.svc.DeleteMount(r.Context(), id); err != nil {
		writeServiceError(w, err)
		return
	}
	httpx.NoContent(w)
}

func (h *Handler) handleSyncMount(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("Id"))
	if id == "" {
		httpx.Error(w, http.StatusBadRequest, "mount id is required")
		return
	}
	stats, err := h.svc.SyncMount(r.Context(), id)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, stats)
}

func (h *Handler) handleBrowseMount(w http.ResponseWriter, r *http.Request) {
	var req corecloud.BrowseRequest
	if err := httpx.DecodeJSONLimit(r, &req, 0); err != nil {
		if errors.Is(err, httpx.ErrBodyTooLarge) {
			httpx.Error(w, http.StatusRequestEntityTooLarge, err.Error())
			return
		}
		httpx.Error(w, http.StatusBadRequest, "invalid browse payload")
		return
	}
	entries, err := h.svc.BrowseMount(r.Context(), req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if entries == nil {
		entries = []corecloud.RemoteEntry{}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"entries": entries,
	})
}

func writeServiceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, corecloud.ErrMountNotFound):
		httpx.Error(w, http.StatusNotFound, err.Error())
	case errors.Is(err, corecloud.ErrInvalidConfig):
		httpx.Error(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, corecloud.ErrSyncInProgress):
		httpx.Error(w, http.StatusConflict, err.Error())
	default:
		httpx.Error(w, http.StatusBadGateway, err.Error())
	}
}

func passthrough(next http.Handler) http.Handler { return next }
