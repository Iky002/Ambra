import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  AlertCircle,
  CheckCircle2,
  Cloud,
  CornerLeftUp,
  File as FileIcon,
  Folder,
  FolderSearch,
  Loader2,
  Pencil,
  Plus,
  RefreshCw,
  Trash2,
} from 'lucide-react'
import { api } from '../../api/client'
import type {
  CloudMountBrowseEntry,
  CloudMountConfig,
  CloudMountProvider,
  CloudMountUpsertPayload,
} from '../../api/types'
import { useI18n } from '../../i18n/I18nContext'
import { AdminModal, FeedbackBanner, ToggleSwitch } from '../../pages/admin/adminUtils'

const PROVIDER_OPTIONS: Array<{ value: CloudMountProvider; label: string }> = [
  { value: 'webdav', label: 'WebDAV' },
  { value: 'alist', label: 'Alist' },
  { value: 'openlist', label: 'OpenList' },
]

interface MountFormState {
  Id?: string
  Name: string
  Provider: CloudMountProvider
  BaseURL: string
  Username: string
  Password: string
  Token: string
  HasPassword: boolean
  HasToken: boolean
  ClearPassword: boolean
  ClearToken: boolean
  RemotePath: string
  LocalStrmDir: string
  StreamURLPrefix: string
  AllowPrivateLAN: boolean
  DeleteOrphans: boolean
  ExtensionsText: string
  Enabled: boolean
}

const EMPTY_FORM: MountFormState = {
  Name: '',
  Provider: 'webdav',
  BaseURL: '',
  Username: '',
  Password: '',
  Token: '',
  HasPassword: false,
  HasToken: false,
  ClearPassword: false,
  ClearToken: false,
  RemotePath: '/',
  LocalStrmDir: '',
  StreamURLPrefix: '',
  AllowPrivateLAN: true,
  DeleteOrphans: true,
  ExtensionsText: '',
  Enabled: false,
}

function normalizeProvider(raw?: string): CloudMountProvider {
  const lower = (raw || '').toLowerCase()
  if (lower === 'alist') return 'alist'
  if (lower === 'openlist') return 'openlist'
  return 'webdav'
}

function parentRemotePath(path: string): string {
  const cleaned = path.replace(/\/+$/, '')
  if (!cleaned || cleaned === '/') return '/'
  const idx = cleaned.lastIndexOf('/')
  if (idx <= 0) return '/'
  return cleaned.slice(0, idx)
}

export function CloudMountsPanel() {
  const { t, formatDateTime } = useI18n()
  const queryClient = useQueryClient()

  const [feedback, setFeedback] = useState<{ type: 'success' | 'error'; message: string } | null>(
    null,
  )
  const [modalOpen, setModalOpen] = useState(false)
  const [form, setForm] = useState<MountFormState>(EMPTY_FORM)
  const [modalError, setModalError] = useState<string | null>(null)
  const [deleteTarget, setDeleteTarget] = useState<CloudMountConfig | null>(null)
  const [syncingId, setSyncingId] = useState<string | null>(null)

  // Remote folder browser state
  const [browseOpen, setBrowseOpen] = useState(false)
  const [browsePath, setBrowsePath] = useState('/')
  const [browseEntries, setBrowseEntries] = useState<CloudMountBrowseEntry[]>([])
  const [browseLoading, setBrowseLoading] = useState(false)
  const [browseError, setBrowseError] = useState<string | null>(null)

  const { data: rawMounts, isLoading } = useQuery({
    queryKey: ['admin', 'cloudMounts'],
    queryFn: () => api.getCloudMounts(),
    retry: false,
  })

  const mounts: CloudMountConfig[] = Array.isArray(rawMounts) ? rawMounts : []

  const saveMutation = useMutation({
    mutationFn: async (state: MountFormState) => {
      const parsedExtensions = state.ExtensionsText.split(/[,\n\s]+/)
        .map((ext) => ext.trim())
        .filter(Boolean)
      const payload: CloudMountUpsertPayload = {
        id: state.Id,
        name: state.Name.trim(),
        provider: state.Provider,
        base_url: state.BaseURL.trim(),
        username: state.Username.trim(),
        remote_path: state.RemotePath.trim() || '/',
        local_strm_dir: state.LocalStrmDir.trim(),
        stream_url_prefix: state.StreamURLPrefix.trim(),
        allow_private_lan: state.AllowPrivateLAN,
        delete_orphans: state.DeleteOrphans,
        extensions: parsedExtensions,
        enabled: state.Enabled,
      }
      if (state.Password.trim()) {
        payload.password = state.Password.trim()
      } else if (state.ClearPassword) {
        payload.clear_password = true
      }
      if (state.Token.trim()) {
        payload.token = state.Token.trim()
      } else if (state.ClearToken) {
        payload.clear_token = true
      }
      return api.saveCloudMount(payload)
    },
    onSuccess: async (saved) => {
      setModalOpen(false)
      setModalError(null)
      setBrowseOpen(false)
      await queryClient.invalidateQueries({ queryKey: ['admin', 'cloudMounts'] })
      setFeedback({
        type: 'success',
        message: t('cloudMounts.savedSuccess', { name: saved?.name || form.Name }),
      })
    },
    onError: (err) => {
      setModalError(err instanceof Error ? err.message : t('cloudMounts.saveFailed'))
    },
  })

  const deleteMutation = useMutation({
    mutationFn: (id: string) => api.deleteCloudMount(id),
    onSuccess: async () => {
      const name = deleteTarget?.name || ''
      setDeleteTarget(null)
      await queryClient.invalidateQueries({ queryKey: ['admin', 'cloudMounts'] })
      setFeedback({
        type: 'success',
        message: t('cloudMounts.deletedSuccess', { name }),
      })
    },
    onError: (err) => {
      setDeleteTarget(null)
      setFeedback({
        type: 'error',
        message: err instanceof Error ? err.message : t('cloudMounts.deleteFailed'),
      })
    },
  })

  const handleSync = async (mount: CloudMountConfig) => {
    setSyncingId(mount.id)
    setFeedback(null)
    try {
      const res = await api.syncCloudMount(mount.id)
      await queryClient.invalidateQueries({ queryKey: ['admin', 'cloudMounts'] })
      setFeedback({
        type: 'success',
        message: t('cloudMounts.syncSuccess', {
          name: mount.name,
          created: res?.created ?? 0,
          updated: res?.updated ?? 0,
          removed: res?.removed ?? 0,
        }),
      })
    } catch (err) {
      setFeedback({
        type: 'error',
        message: err instanceof Error ? err.message : t('cloudMounts.syncFailed'),
      })
    } finally {
      setSyncingId(null)
    }
  }

  const openCreateModal = () => {
    setForm(EMPTY_FORM)
    setModalError(null)
    setBrowseOpen(false)
    setBrowseEntries([])
    setBrowseError(null)
    setModalOpen(true)
  }

  const openEditModal = (mount: CloudMountConfig) => {
    setForm({
      Id: mount.id,
      Name: mount.name || '',
      Provider: normalizeProvider(mount.provider),
      BaseURL: mount.base_url || '',
      Username: mount.username || '',
      Password: '',
      Token: '',
      HasPassword: mount.password === '********' || Boolean(mount.password),
      HasToken: mount.token === '********' || Boolean(mount.token),
      ClearPassword: false,
      ClearToken: false,
      RemotePath: mount.remote_path || '/',
      LocalStrmDir: mount.local_strm_dir || '',
      StreamURLPrefix: mount.stream_url_prefix || '',
      AllowPrivateLAN: mount.allow_private_lan ?? true,
      DeleteOrphans: mount.delete_orphans ?? true,
      ExtensionsText: Array.isArray(mount.extensions) ? mount.extensions.join(', ') : '',
      Enabled: Boolean(mount.enabled),
    })
    setModalError(null)
    setBrowseOpen(false)
    setBrowseEntries([])
    setBrowseError(null)
    setModalOpen(true)
  }

  const handleBrowse = async (targetPath?: string) => {
    const nextPath = targetPath ?? (form.RemotePath.trim() || '/')
    if (!form.BaseURL.trim()) {
      setBrowseError(t('cloudMounts.errBaseUrlRequired'))
      setBrowseOpen(true)
      return
    }
    setBrowseOpen(true)
    setBrowsePath(nextPath)
    setBrowseLoading(true)
    setBrowseError(null)
    try {
      const entries = await api.browseCloudMount({
        mount_id: form.Id,
        provider: form.Provider,
        base_url: form.BaseURL.trim(),
        username: form.Username.trim() || undefined,
        password: form.Password.trim() || undefined,
        token: form.Token.trim() || undefined,
        allow_private_lan: form.AllowPrivateLAN,
        path: nextPath,
      })
      setBrowseEntries(Array.isArray(entries) ? entries : [])
    } catch (err) {
      setBrowseEntries([])
      setBrowseError(err instanceof Error ? err.message : t('cloudMounts.browseFailed'))
    } finally {
      setBrowseLoading(false)
    }
  }

  const handleSubmit = (e: React.FormEvent) => {
    e.preventDefault()
    if (!form.Name.trim() || !form.BaseURL.trim() || !form.LocalStrmDir.trim()) {
      setModalError(t('cloudMounts.errRequiredFields'))
      return
    }
    setModalError(null)
    saveMutation.mutate(form)
  }

  return (
    <section
      data-testid="cloud-mounts-panel"
      className="mt-8 space-y-4 rounded-2xl border border-white/8 bg-[var(--ambra-bg-surface)]/90 p-5"
    >
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex items-start gap-3">
          <div className="flex h-10 w-10 shrink-0 items-center justify-center rounded-xl bg-sky-500/15 text-sky-300 ring-1 ring-sky-500/25">
            <Cloud className="h-5 w-5" />
          </div>
          <div>
            <h3 className="text-base font-semibold text-zinc-100">{t('cloudMounts.title')}</h3>
            <p className="mt-0.5 text-xs text-zinc-400">{t('cloudMounts.subtitle')}</p>
          </div>
        </div>

        <button
          type="button"
          data-testid="cloud-mounts-add-btn"
          onClick={openCreateModal}
          className="inline-flex items-center gap-1.5 rounded-xl bg-amber-500 px-3.5 py-2 text-xs font-semibold text-zinc-950 transition-colors hover:bg-amber-400"
        >
          <Plus className="h-3.5 w-3.5" />
          <span>{t('cloudMounts.addMount')}</span>
        </button>
      </div>

      <FeedbackBanner
        message={feedback?.message}
        type={feedback?.type}
        onClose={() => setFeedback(null)}
      />

      {isLoading ? (
        <div className="flex items-center justify-center py-8 text-xs text-zinc-400">
          <Loader2 className="mr-2 h-4 w-4 animate-spin text-amber-400" />
          <span>{t('common.loading')}</span>
        </div>
      ) : mounts.length === 0 ? (
        <div
          data-testid="cloud-mounts-empty"
          className="rounded-xl border border-dashed border-white/10 bg-white/[0.02] px-4 py-8 text-center text-xs text-zinc-400"
        >
          {t('cloudMounts.empty')}
        </div>
      ) : (
        <div className="grid gap-3 md:grid-cols-2">
          {mounts.map((mount) => {
            const isSyncing = syncingId === mount.id
            const hasCreds = Boolean(
              mount.password === '********' ||
                mount.password ||
                mount.token === '********' ||
                mount.token,
            )
            return (
              <div
                key={mount.id}
                data-testid={`cloud-mount-card-${mount.id}`}
                className="flex flex-col justify-between gap-3 rounded-xl border border-white/8 bg-white/[0.02] p-4"
              >
                <div className="space-y-2">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex min-w-0 items-center gap-2">
                      <span className="truncate text-sm font-semibold text-zinc-100">
                        {mount.name}
                      </span>
                      <span className="rounded-md bg-sky-500/15 px-2 py-0.5 text-[10px] font-semibold uppercase tracking-wider text-sky-300">
                        {mount.provider}
                      </span>
                    </div>
                    <span
                      className={`rounded-full px-2 py-0.5 text-[10px] font-semibold ${
                        mount.enabled
                          ? 'bg-emerald-500/15 text-emerald-300'
                          : 'bg-zinc-700/60 text-zinc-400'
                      }`}
                    >
                      {mount.enabled ? t('cloudMounts.statusEnabled') : t('cloudMounts.statusDisabled')}
                    </span>
                  </div>

                  <div className="space-y-1 text-xs text-zinc-400">
                    <p className="truncate font-mono text-[11px] text-zinc-300">{mount.base_url}</p>
                    <p className="truncate font-mono text-[11px]">
                      {mount.remote_path || '/'} → {mount.local_strm_dir}
                    </p>
                    {hasCreds && (
                      <p className="text-[11px] text-zinc-500">
                        {t('cloudMounts.credentialsMasked')}
                      </p>
                    )}
                  </div>

                  {/* Last sync stats */}
                  <div className="rounded-lg border border-white/6 bg-black/25 px-3 py-2 text-[11px] text-zinc-400">
                    {mount.last_sync_at || mount.last_error ? (
                      <div className="space-y-1">
                        <div className="flex items-center justify-between gap-2">
                          <span className="inline-flex items-center gap-1 text-zinc-300">
                            {mount.last_error ? (
                              <AlertCircle className="h-3.5 w-3.5 text-red-400" />
                            ) : (
                              <CheckCircle2 className="h-3.5 w-3.5 text-emerald-400" />
                            )}
                            <span>
                              {mount.last_sync_at ? formatDateTime(mount.last_sync_at) : t('cloudMounts.neverSynced')}
                            </span>
                          </span>
                          <span className="font-mono text-zinc-300">
                            +{mount.last_sync_stats?.created ?? 0} / ~{mount.last_sync_stats?.updated ?? 0} / -
                            {mount.last_sync_stats?.removed ?? 0}
                          </span>
                        </div>
                        {mount.last_error && (
                          <p className="truncate text-red-300">{mount.last_error}</p>
                        )}
                      </div>
                    ) : (
                      <span>{t('cloudMounts.neverSynced')}</span>
                    )}
                  </div>
                </div>

                <div className="flex flex-wrap items-center justify-between gap-2 border-t border-white/6 pt-2.5">
                  <div className="flex items-center gap-2">
                    <button
                      type="button"
                      data-testid={`cloud-mount-sync-${mount.id}`}
                      disabled={isSyncing}
                      onClick={() => void handleSync(mount)}
                      className="inline-flex items-center gap-1.5 rounded-lg border border-amber-500/30 bg-amber-500/15 px-3 py-1.5 text-xs font-medium text-amber-200 transition-colors hover:bg-amber-500/25 disabled:opacity-50"
                    >
                      <RefreshCw className={`h-3.5 w-3.5 ${isSyncing ? 'animate-spin' : ''}`} />
                      <span>{t('cloudMounts.syncNow')}</span>
                    </button>
                    <button
                      type="button"
                      data-testid={`cloud-mount-edit-${mount.id}`}
                      onClick={() => openEditModal(mount)}
                      className="inline-flex items-center gap-1 rounded-lg border border-white/10 bg-white/[0.04] px-2.5 py-1.5 text-xs font-medium text-zinc-200 transition-colors hover:bg-white/10"
                    >
                      <Pencil className="h-3.5 w-3.5" />
                      <span>{t('common.edit')}</span>
                    </button>
                  </div>

                  <button
                    type="button"
                    data-testid={`cloud-mount-delete-${mount.id}`}
                    onClick={() => setDeleteTarget(mount)}
                    className="inline-flex items-center gap-1 rounded-lg border border-red-500/20 bg-red-500/10 px-2.5 py-1.5 text-xs font-medium text-red-300 transition-colors hover:bg-red-500/20"
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                    <span>{t('common.delete')}</span>
                  </button>
                </div>
              </div>
            )
          })}
        </div>
      )}

      {/* Create / Edit Cloud Mount Modal */}
      <AdminModal
        open={modalOpen}
        title={form.Id ? t('cloudMounts.editModalTitle') : t('cloudMounts.addModalTitle')}
        subtitle={t('cloudMounts.modalSubtitle')}
        maxWidthClass="max-w-2xl"
        onClose={() => {
          setModalOpen(false)
          setModalError(null)
          setBrowseOpen(false)
        }}
      >
        <form onSubmit={handleSubmit} className="space-y-4">
          <FeedbackBanner
            message={modalError ?? undefined}
            type="error"
            onClose={() => setModalError(null)}
          />

          <div className="grid gap-3 sm:grid-cols-2">
            <div>
              <label
                htmlFor="cloud-mount-name"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('cloudMounts.nameLabel')}
              </label>
              <input
                id="cloud-mount-name"
                type="text"
                value={form.Name}
                onChange={(e) => setForm((f) => ({ ...f, Name: e.target.value }))}
                placeholder={t('cloudMounts.namePlaceholder')}
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
              />
            </div>

            <div>
              <label
                htmlFor="cloud-mount-provider"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('cloudMounts.providerLabel')}
              </label>
              <select
                id="cloud-mount-provider"
                value={form.Provider}
                onChange={(e) =>
                  setForm((f) => ({ ...f, Provider: normalizeProvider(e.target.value) }))
                }
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
              >
                {PROVIDER_OPTIONS.map((opt) => (
                  <option key={opt.value} value={opt.value}>
                    {opt.label}
                  </option>
                ))}
              </select>
            </div>
          </div>

          <div>
            <label
              htmlFor="cloud-mount-url"
              className="mb-1 block text-xs font-medium text-zinc-300"
            >
              {t('cloudMounts.baseUrlLabel')}
            </label>
            <input
              id="cloud-mount-url"
              type="url"
              value={form.BaseURL}
              onChange={(e) => setForm((f) => ({ ...f, BaseURL: e.target.value }))}
              placeholder="https://alist.example.com"
              className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
            />
          </div>

          <div className="grid gap-3 sm:grid-cols-2">
            <div>
              <label
                htmlFor="cloud-mount-user"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('cloudMounts.usernameLabel')}
              </label>
              <input
                id="cloud-mount-user"
                type="text"
                value={form.Username}
                onChange={(e) => setForm((f) => ({ ...f, Username: e.target.value }))}
                autoComplete="off"
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
              />
            </div>

            <div>
              <label
                htmlFor="cloud-mount-pass"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('cloudMounts.passwordLabel')}
              </label>
              <input
                id="cloud-mount-pass"
                type="password"
                value={form.Password}
                disabled={form.ClearPassword}
                onChange={(e) =>
                  setForm((f) => ({
                    ...f,
                    Password: e.target.value,
                    ClearPassword: e.target.value ? false : f.ClearPassword,
                  }))
                }
                placeholder={
                  form.HasPassword ? t('cloudMounts.secretConfiguredPlaceholder') : '••••••••'
                }
                autoComplete="new-password"
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60 disabled:opacity-50"
              />
              {form.Id && form.HasPassword && (
                <label className="mt-1.5 inline-flex cursor-pointer items-center gap-1.5 text-[11px] text-zinc-400">
                  <input
                    id="cloud-mount-clear-password"
                    data-testid="cloud-mount-clear-password"
                    type="checkbox"
                    checked={form.ClearPassword}
                    onChange={(e) =>
                      setForm((f) => ({
                        ...f,
                        ClearPassword: e.target.checked,
                        Password: e.target.checked ? '' : f.Password,
                      }))
                    }
                    className="h-3.5 w-3.5 accent-amber-500"
                  />
                  <span>{t('cloudMounts.clearPasswordLabel')}</span>
                </label>
              )}
            </div>
          </div>

          {form.Provider !== 'webdav' && (
            <div>
              <label
                htmlFor="cloud-mount-token"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('cloudMounts.tokenLabel')}
              </label>
              <input
                id="cloud-mount-token"
                type="password"
                value={form.Token}
                disabled={form.ClearToken}
                onChange={(e) =>
                  setForm((f) => ({
                    ...f,
                    Token: e.target.value,
                    ClearToken: e.target.value ? false : f.ClearToken,
                  }))
                }
                placeholder={
                  form.HasToken ? t('cloudMounts.secretConfiguredPlaceholder') : '••••••••'
                }
                autoComplete="new-password"
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60 disabled:opacity-50"
              />
              {form.Id && form.HasToken && (
                <label className="mt-1.5 inline-flex cursor-pointer items-center gap-1.5 text-[11px] text-zinc-400">
                  <input
                    id="cloud-mount-clear-token"
                    data-testid="cloud-mount-clear-token"
                    type="checkbox"
                    checked={form.ClearToken}
                    onChange={(e) =>
                      setForm((f) => ({
                        ...f,
                        ClearToken: e.target.checked,
                        Token: e.target.checked ? '' : f.Token,
                      }))
                    }
                    className="h-3.5 w-3.5 accent-amber-500"
                  />
                  <span>{t('cloudMounts.clearTokenLabel')}</span>
                </label>
              )}
            </div>
          )}

          <div className="grid gap-3 sm:grid-cols-2">
            <div>
              <label
                htmlFor="cloud-mount-remote-path"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('cloudMounts.remotePathLabel')}
              </label>
              <div className="flex gap-2">
                <input
                  id="cloud-mount-remote-path"
                  type="text"
                  value={form.RemotePath}
                  onChange={(e) => setForm((f) => ({ ...f, RemotePath: e.target.value }))}
                  placeholder="/Movies"
                  className="min-w-0 flex-1 rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
                />
                <button
                  type="button"
                  data-testid="cloud-mount-browse-btn"
                  onClick={() => void handleBrowse(form.RemotePath || '/')}
                  className="inline-flex shrink-0 items-center gap-1 rounded-xl border border-white/12 bg-white/[0.06] px-3 py-2 text-xs font-medium text-zinc-200 hover:bg-white/12"
                >
                  <FolderSearch className="h-3.5 w-3.5 text-amber-400" />
                  <span>{t('cloudMounts.browseBtn')}</span>
                </button>
              </div>
            </div>

            <div>
              <label
                htmlFor="cloud-mount-local-dir"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('cloudMounts.localStrmDirLabel')}
              </label>
              <input
                id="cloud-mount-local-dir"
                type="text"
                value={form.LocalStrmDir}
                onChange={(e) => setForm((f) => ({ ...f, LocalStrmDir: e.target.value }))}
                placeholder="/media/strm/movies"
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
              />
            </div>
          </div>

          <div className="grid gap-3 sm:grid-cols-2">
            <div>
              <label
                htmlFor="cloud-mount-stream-url-prefix"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('cloudMounts.streamUrlPrefixLabel')}
              </label>
              <input
                id="cloud-mount-stream-url-prefix"
                type="url"
                value={form.StreamURLPrefix}
                onChange={(e) => setForm((f) => ({ ...f, StreamURLPrefix: e.target.value }))}
                placeholder={t('cloudMounts.streamUrlPrefixPlaceholder')}
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
              />
            </div>

            <div>
              <label
                htmlFor="cloud-mount-extensions"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('cloudMounts.extensionsLabel')}
              </label>
              <input
                id="cloud-mount-extensions"
                type="text"
                value={form.ExtensionsText}
                onChange={(e) => setForm((f) => ({ ...f, ExtensionsText: e.target.value }))}
                placeholder=".mkv, .mp4, .ts"
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
              />
            </div>
          </div>

          {/* Inline Remote Folder Browser */}
          {browseOpen && (
            <div
              data-testid="cloud-mount-browser"
              className="space-y-2 rounded-xl border border-white/10 bg-black/35 p-3"
            >
              <div className="flex flex-wrap items-center justify-between gap-2 text-xs">
                <div className="flex min-w-0 items-center gap-2">
                  <button
                    type="button"
                    disabled={browseLoading || browsePath === '/'}
                    onClick={() => void handleBrowse(parentRemotePath(browsePath))}
                    className="inline-flex items-center gap-1 rounded-lg border border-white/10 bg-white/[0.04] px-2 py-1 text-zinc-300 hover:bg-white/10 disabled:opacity-40"
                  >
                    <CornerLeftUp className="h-3 w-3" />
                    <span>..</span>
                  </button>
                  <span className="truncate font-mono text-zinc-300">{browsePath}</span>
                </div>
                <button
                  type="button"
                  data-testid="cloud-mount-use-path-btn"
                  onClick={() => {
                    setForm((f) => ({ ...f, RemotePath: browsePath }))
                    setBrowseOpen(false)
                  }}
                  className="rounded-lg bg-amber-500/20 px-2.5 py-1 text-[11px] font-semibold text-amber-300 hover:bg-amber-500/30"
                >
                  {t('cloudMounts.useCurrentPath')}
                </button>
              </div>

              {browseLoading ? (
                <div className="flex items-center justify-center py-4 text-xs text-zinc-400">
                  <Loader2 className="mr-2 h-3.5 w-3.5 animate-spin text-amber-400" />
                  <span>{t('common.loading')}</span>
                </div>
              ) : browseError ? (
                <p className="text-xs text-red-300">{browseError}</p>
              ) : browseEntries.length === 0 ? (
                <p className="py-3 text-center text-xs text-zinc-500">
                  {t('cloudMounts.emptyRemoteDir')}
                </p>
              ) : (
                <div className="max-h-44 divide-y divide-white/5 overflow-y-auto rounded-lg border border-white/8 bg-[var(--ambra-bg-panel)]">
                  {browseEntries.map((entry) => (
                    <button
                      key={entry.path}
                      type="button"
                      disabled={!entry.is_dir}
                      onClick={() => {
                        if (entry.is_dir) {
                          void handleBrowse(entry.path)
                        }
                      }}
                      className="flex w-full items-center gap-2 px-3 py-1.5 text-left text-xs text-zinc-200 transition-colors hover:bg-white/[0.06] disabled:cursor-default disabled:text-zinc-500"
                    >
                      {entry.is_dir ? (
                        <Folder className="h-3.5 w-3.5 shrink-0 text-amber-400" />
                      ) : (
                        <FileIcon className="h-3.5 w-3.5 shrink-0 text-zinc-500" />
                      )}
                      <span className="truncate">{entry.name}</span>
                    </button>
                  ))}
                </div>
              )}
            </div>
          )}

          <div className="space-y-3">
            <ToggleSwitch
              checked={form.Enabled}
              onChange={(v) => setForm((f) => ({ ...f, Enabled: v }))}
              label={t('cloudMounts.enableMountLabel')}
              description={t('cloudMounts.enableMountDesc')}
            />
            <ToggleSwitch
              checked={form.AllowPrivateLAN}
              onChange={(v) => setForm((f) => ({ ...f, AllowPrivateLAN: v }))}
              label={t('cloudMounts.allowPrivateLanLabel')}
              description={t('cloudMounts.allowPrivateLanDesc')}
            />
            <ToggleSwitch
              checked={form.DeleteOrphans}
              onChange={(v) => setForm((f) => ({ ...f, DeleteOrphans: v }))}
              label={t('cloudMounts.deleteOrphansLabel')}
              description={t('cloudMounts.deleteOrphansDesc')}
            />
          </div>

          <div className="flex justify-end gap-2 border-t border-white/8 pt-3">
            <button
              type="button"
              onClick={() => {
                setModalOpen(false)
                setModalError(null)
              }}
              className="rounded-xl border border-white/10 px-4 py-2 text-xs font-medium text-zinc-300 hover:bg-white/5"
            >
              {t('common.cancel')}
            </button>
            <button
              type="submit"
              data-testid="cloud-mount-save-btn"
              disabled={saveMutation.isPending}
              className="inline-flex items-center gap-1.5 rounded-xl bg-amber-500 px-4 py-2 text-xs font-semibold text-zinc-950 hover:bg-amber-400 disabled:opacity-60"
            >
              {saveMutation.isPending && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
              <span>{t('common.save')}</span>
            </button>
          </div>
        </form>
      </AdminModal>

      {/* Delete Confirm Modal */}
      <AdminModal
        open={Boolean(deleteTarget)}
        title={t('cloudMounts.deleteModalTitle')}
        maxWidthClass="max-w-md"
        onClose={() => setDeleteTarget(null)}
      >
        <div className="space-y-4">
          <p className="text-sm text-zinc-300">
            {t('cloudMounts.deleteConfirmPrompt', { name: deleteTarget?.name || '' })}
          </p>
          <div className="flex justify-end gap-2">
            <button
              type="button"
              onClick={() => setDeleteTarget(null)}
              className="rounded-xl border border-white/10 px-4 py-2 text-xs font-medium text-zinc-300 hover:bg-white/5"
            >
              {t('common.cancel')}
            </button>
            <button
              type="button"
              data-testid="cloud-mount-confirm-delete-btn"
              disabled={deleteMutation.isPending}
              onClick={() => deleteTarget && deleteMutation.mutate(deleteTarget.id)}
              className="inline-flex items-center gap-1.5 rounded-xl bg-red-500 px-4 py-2 text-xs font-semibold text-white hover:bg-red-400 disabled:opacity-60"
            >
              {deleteMutation.isPending && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
              <span>{t('common.delete')}</span>
            </button>
          </div>
        </div>
      </AdminModal>
    </section>
  )
}
