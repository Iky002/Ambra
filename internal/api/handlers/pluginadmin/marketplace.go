package pluginadmin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins/marketplace"
)

// SetMarketplaceClient overrides the marketplace client (e.g. for tests using httptest).
func (h *Handler) SetMarketplaceClient(c *marketplace.Client) {
	h.mu.Lock()
	h.marketplaceClient = c
	h.mu.Unlock()
}

// SetOnMarketplaceInstalled registers an optional callback invoked after a marketplace plugin
// is installed on disk so the server can hot-reload external HTTP/WASM loaders.
func (h *Handler) SetOnMarketplaceInstalled(fn func(pluginDir string) error) {
	h.mu.Lock()
	h.onMarketplaceInstalled = fn
	h.mu.Unlock()
}

func (h *Handler) getMarketplaceClient() *marketplace.Client {
	h.mu.RLock()
	c := h.marketplaceClient
	h.mu.RUnlock()
	if c != nil {
		return c
	}
	return marketplace.NewClient(marketplace.Options{})
}

func (h *Handler) registerMarketplaceRoutes(handleAdmin func(pattern string, fn http.HandlerFunc)) {
	handleAdmin("GET /Plugins/Marketplace/Repositories", h.handleListMarketplaceRepos)
	handleAdmin("POST /Plugins/Marketplace/Repositories", h.handleAddMarketplaceRepo)
	handleAdmin("DELETE /Plugins/Marketplace/Repositories/{Id}", h.handleDeleteMarketplaceRepo)
	handleAdmin("GET /Plugins/Marketplace/Catalog", h.handleGetMarketplaceCatalog)
	handleAdmin("POST /Plugins/Marketplace/Install", h.handleInstallMarketplacePlugin)
}

func (h *Handler) loadMarketplaceRepos(ctx context.Context) ([]marketplace.Repository, error) {
	if h.store != nil {
		var raw string
		err := h.store.Reader.QueryRowContext(ctx,
			`SELECT value_json FROM server_config WHERE key = ?`,
			marketplace.ConfigKeyRepos,
		).Scan(&raw)
		if err == nil {
			var repos []marketplace.Repository
			if uErr := json.Unmarshal([]byte(raw), &repos); uErr == nil {
				if repos == nil {
					repos = []marketplace.Repository{}
				}
				return repos, nil
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]marketplace.Repository, len(h.marketplaceRepos))
	copy(out, h.marketplaceRepos)
	return out, nil
}

func (h *Handler) saveMarketplaceRepos(ctx context.Context, repos []marketplace.Repository) error {
	if repos == nil {
		repos = []marketplace.Repository{}
	}
	if h.store != nil {
		raw, err := json.Marshal(repos)
		if err != nil {
			return err
		}
		_, err = h.store.Writer.ExecContext(ctx, `
			INSERT INTO server_config (key, value_json, updated_at)
			VALUES (?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET
				value_json = excluded.value_json,
				updated_at = excluded.updated_at`,
			marketplace.ConfigKeyRepos, string(raw), time.Now().UTC().Unix(),
		)
		if err != nil {
			return err
		}
	}
	h.mu.Lock()
	h.marketplaceRepos = append([]marketplace.Repository(nil), repos...)
	h.mu.Unlock()
	return nil
}

func (h *Handler) handleListMarketplaceRepos(w http.ResponseWriter, r *http.Request) {
	h.cfgMu.RLock()
	repos, err := h.loadMarketplaceRepos(r.Context())
	h.cfgMu.RUnlock()
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"repositories": repos,
	})
}

func (h *Handler) handleAddMarketplaceRepo(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name       string   `json:"name"`
		URL        string   `json:"url"`
		Enabled    *bool    `json:"enabled,omitempty"`
		PublicKeys []string `json:"public_keys,omitempty"`
	}
	if err := httpx.DecodeJSONLimit(r, &body, 0); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	name := strings.TrimSpace(body.Name)
	rawURL := strings.TrimSpace(body.URL)
	if name == "" {
		httpx.Error(w, http.StatusBadRequest, "repository name is required")
		return
	}
	client := h.getMarketplaceClient()
	if err := client.ValidateURL(rawURL); err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}

	var publicKeys []string
	if len(body.PublicKeys) > 0 {
		seen := make(map[string]struct{}, len(body.PublicKeys))
		publicKeys = make([]string, 0, len(body.PublicKeys))
		for _, rawKey := range body.PublicKeys {
			trimmed := strings.TrimSpace(rawKey)
			if _, err := marketplace.ParseEd25519PublicKey(trimmed); err != nil {
				httpx.Error(w, http.StatusBadRequest, err.Error())
				return
			}
			if _, dup := seen[trimmed]; dup {
				continue
			}
			seen[trimmed] = struct{}{}
			publicKeys = append(publicKeys, trimmed)
		}
	}

	enabled := true
	if body.Enabled != nil {
		enabled = *body.Enabled
	}

	h.cfgMu.Lock()
	repos, err := h.loadMarketplaceRepos(r.Context())
	if err != nil {
		h.cfgMu.Unlock()
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, existing := range repos {
		if strings.EqualFold(strings.TrimSpace(existing.URL), rawURL) {
			h.cfgMu.Unlock()
			httpx.Error(w, http.StatusConflict, "repository URL already exists")
			return
		}
	}
	repo := marketplace.Repository{
		ID:         guid.New(),
		Name:       name,
		URL:        rawURL,
		Enabled:    enabled,
		PublicKeys: publicKeys,
	}
	repos = append(repos, repo)
	if err := h.saveMarketplaceRepos(r.Context(), repos); err != nil {
		h.cfgMu.Unlock()
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.cfgMu.Unlock()

	httpx.JSON(w, http.StatusCreated, map[string]any{
		"repository": repo,
	})
}

func (h *Handler) handleDeleteMarketplaceRepo(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("Id"))
	if id == "" {
		httpx.Error(w, http.StatusBadRequest, "repository id is required")
		return
	}

	h.cfgMu.Lock()
	repos, err := h.loadMarketplaceRepos(r.Context())
	if err != nil {
		h.cfgMu.Unlock()
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	found := false
	next := make([]marketplace.Repository, 0, len(repos))
	for _, repo := range repos {
		if repo.ID == id {
			found = true
			continue
		}
		next = append(next, repo)
	}
	if !found {
		h.cfgMu.Unlock()
		httpx.Error(w, http.StatusNotFound, "repository not found")
		return
	}
	if err := h.saveMarketplaceRepos(r.Context(), next); err != nil {
		h.cfgMu.Unlock()
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.cfgMu.Unlock()

	httpx.NoContent(w)
}

func (h *Handler) handleGetMarketplaceCatalog(w http.ResponseWriter, r *http.Request) {
	h.cfgMu.RLock()
	repos, err := h.loadMarketplaceRepos(r.Context())
	h.cfgMu.RUnlock()
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}

	client := h.getMarketplaceClient()
	catalog, fetchErrs := client.FetchCatalog(r.Context(), repos, h.registry)
	httpx.JSON(w, http.StatusOK, map[string]any{
		"plugins":      catalog,
		"repositories": repos,
		"errors":       fetchErrs,
	})
}

func (h *Handler) handleInstallMarketplacePlugin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PluginID          string `json:"plugin_id"`
		RepositoryID      string `json:"repository_id"`
		AcceptPermissions bool   `json:"accept_permissions"`
	}
	if err := httpx.DecodeJSONLimit(r, &body, 0); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	pluginID := strings.TrimSpace(body.PluginID)
	repoID := strings.TrimSpace(body.RepositoryID)
	if err := marketplace.ValidatePluginID(pluginID); err != nil {
		if errors.Is(err, marketplace.ErrBuiltInPlugin) {
			httpx.Error(w, http.StatusForbidden, err.Error())
			return
		}
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}

	h.mu.RLock()
	pluginsDir := h.pluginsDir
	onInstalled := h.onMarketplaceInstalled
	h.mu.RUnlock()
	if pluginsDir == "" {
		httpx.Error(w, http.StatusInternalServerError, "plugins directory is not configured")
		return
	}

	h.cfgMu.RLock()
	repos, err := h.loadMarketplaceRepos(r.Context())
	h.cfgMu.RUnlock()
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}

	var targetRepos []marketplace.Repository
	for _, repo := range repos {
		if repoID != "" {
			if repo.ID == repoID {
				if !repo.Enabled {
					httpx.Error(w, http.StatusBadRequest, "repository is disabled")
					return
				}
				targetRepos = append(targetRepos, repo)
			}
		} else if repo.Enabled {
			targetRepos = append(targetRepos, repo)
		}
	}
	if len(targetRepos) == 0 {
		httpx.Error(w, http.StatusNotFound, "repository not found")
		return
	}

	client := h.getMarketplaceClient()
	var selected *marketplace.CatalogPlugin
	for _, repo := range targetRepos {
		idx, fetchErr := client.FetchIndex(r.Context(), repo.URL)
		if fetchErr != nil {
			continue
		}
		for i := range idx.Plugins {
			if idx.Plugins[i].ID == pluginID {
				cp := idx.Plugins[i]
				cp.RepositoryID = repo.ID
				cp.RepositoryName = repo.Name
				cp.RepositoryPublicKeys = append([]string(nil), repo.PublicKeys...)
				selected = &cp
				break
			}
		}
		if selected != nil {
			break
		}
	}
	if selected == nil {
		httpx.Error(w, http.StatusNotFound, "plugin not found in marketplace catalog")
		return
	}

	h.lifecycleMu.Lock()
	defer h.lifecycleMu.Unlock()

	var verifyErr error
	var verifyFn func(installedDir string) error
	if onInstalled != nil {
		verifyFn = func(installedDir string) error {
			if err := onInstalled(installedDir); err != nil {
				verifyErr = err
				return err
			}
			return nil
		}
	}
	_, err = client.InstallWithVerify(r.Context(), *selected, pluginsDir, h.registry, body.AcceptPermissions, verifyFn)
	if err != nil {
		if verifyErr != nil {
			httpx.Error(w, http.StatusInternalServerError, verifyErr.Error())
			return
		}
		switch {
		case errors.Is(err, marketplace.ErrBuiltInPlugin):
			httpx.Error(w, http.StatusForbidden, err.Error())
		case errors.Is(err, marketplace.ErrPermissionsRequired),
			errors.Is(err, marketplace.ErrInvalidPluginID),
			errors.Is(err, marketplace.ErrInvalidSHA256),
			errors.Is(err, marketplace.ErrInvalidURL),
			errors.Is(err, marketplace.ErrChecksumMismatch),
			errors.Is(err, marketplace.ErrUnsafeArchive),
			errors.Is(err, marketplace.ErrPackageTooLarge),
			errors.Is(err, marketplace.ErrSignatureRequired),
			errors.Is(err, marketplace.ErrInvalidSignature),
			errors.Is(err, marketplace.ErrInvalidPublicKey):
			httpx.Error(w, http.StatusBadRequest, err.Error())
		default:
			httpx.Error(w, http.StatusBadGateway, err.Error())
		}
		return
	}

	if onInstalled != nil {
		h.syncFromRegistry()
		if err := h.ApplySavedConfigs(r.Context()); err != nil {
			slog.Warn("pluginadmin: reapply saved configs after marketplace install", "plugin_id", selected.ID, "err", err)
		}
	}

	selected.Installed = true
	selected.InstalledVersion = selected.Version
	selected.UpdateAvailable = false

	httpx.JSON(w, http.StatusOK, map[string]any{
		"status": "installed",
		"plugin": selected,
	})
}
