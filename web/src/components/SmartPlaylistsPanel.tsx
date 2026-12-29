import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  ArrowLeft,
  Loader2,
  Pencil,
  Play,
  Plus,
  Sparkles,
  Trash2,
} from 'lucide-react'
import { useNavigate } from 'react-router-dom'
import { api } from '../api/client'
import type { BaseItemDto, SmartPlaylist, SmartPlaylistRule } from '../api/types'
import { useAudioPlayer } from '../context/AudioPlayerContext'
import { useI18n } from '../i18n/I18nContext'
import { AdminModal, FeedbackBanner } from '../pages/admin/adminUtils'
import { MediaCard } from './MediaCard'

const MEDIA_TYPE_OPTIONS = ['Audio', 'Movie', 'Episode', 'MusicVideo'] as const
const SORT_BY_OPTIONS = [
  { value: 'DateCreated', labelKey: 'smartPlaylists.sortDateCreated' },
  { value: 'CommunityRating', labelKey: 'smartPlaylists.sortRating' },
  { value: 'PremiereDate', labelKey: 'smartPlaylists.sortYear' },
  { value: 'SortName', labelKey: 'smartPlaylists.sortName' },
  { value: 'Random', labelKey: 'smartPlaylists.sortRandom' },
] as const

const SORT_ORDER_OPTIONS = [
  { value: 'Descending', labelKey: 'smartPlaylists.sortDesc' },
  { value: 'Ascending', labelKey: 'smartPlaylists.sortAsc' },
] as const

interface SmartPlaylistFormState {
  Id?: string
  Name: string
  Description: string
  MediaTypes: string[]
  GenresText: string
  MinRating: string
  YearFrom: string
  YearTo: string
  UnplayedOnly: boolean
  FavoritesOnly: boolean
  AddedWithinDays: string
  SortBy: string
  SortOrder: 'Descending' | 'Ascending'
  Limit: string
}

const INITIAL_FORM: SmartPlaylistFormState = {
  Id: undefined,
  Name: '',
  Description: '',
  MediaTypes: ['Audio'],
  GenresText: '',
  MinRating: '',
  YearFrom: '',
  YearTo: '',
  UnplayedOnly: false,
  FavoritesOnly: false,
  AddedWithinDays: '',
  SortBy: 'DateCreated',
  SortOrder: 'Descending',
  Limit: '50',
}

interface SmartPlaylistsPanelProps {
  externalCreateOpen?: boolean
  onExternalCreateClose?: () => void
}

export function SmartPlaylistsPanel({
  externalCreateOpen = false,
  onExternalCreateClose,
}: SmartPlaylistsPanelProps) {
  const { t } = useI18n()
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const { playQueue } = useAudioPlayer()

  const [internalCreateOpen, setInternalCreateOpen] = useState(false)
  const createOpen = externalCreateOpen || internalCreateOpen

  const [form, setForm] = useState<SmartPlaylistFormState>(INITIAL_FORM)
  const [selectedPlaylist, setSelectedPlaylist] = useState<SmartPlaylist | null>(null)
  const [deleteTarget, setDeleteTarget] = useState<SmartPlaylist | null>(null)
  const [feedback, setFeedback] = useState<{ type: 'success' | 'error'; message: string } | null>(
    null,
  )

  const closeCreate = () => {
    setInternalCreateOpen(false)
    setForm(INITIAL_FORM)
    onExternalCreateClose?.()
  }

  const openCreateModal = () => {
    setForm(INITIAL_FORM)
    setInternalCreateOpen(true)
  }

  const openEditModal = (sp: SmartPlaylist) => {
    const rule = sp.Rule || {}
    setForm({
      Id: sp.Id,
      Name: sp.Name || '',
      Description: sp.Description || '',
      MediaTypes: Array.isArray(rule.MediaTypes) ? [...rule.MediaTypes] : [],
      GenresText: Array.isArray(rule.Genres) ? rule.Genres.join(', ') : '',
      MinRating:
        rule.MinRating !== undefined && rule.MinRating !== null ? String(rule.MinRating) : '',
      YearFrom:
        rule.YearFrom !== undefined && rule.YearFrom !== null ? String(rule.YearFrom) : '',
      YearTo: rule.YearTo !== undefined && rule.YearTo !== null ? String(rule.YearTo) : '',
      UnplayedOnly: Boolean(rule.UnplayedOnly),
      FavoritesOnly: Boolean(rule.FavoritesOnly),
      AddedWithinDays:
        rule.AddedWithinDays !== undefined && rule.AddedWithinDays !== null
          ? String(rule.AddedWithinDays)
          : '',
      SortBy: rule.SortBy || 'DateCreated',
      SortOrder: rule.SortOrder === 'Ascending' ? 'Ascending' : 'Descending',
      Limit: rule.Limit !== undefined && rule.Limit !== null ? String(rule.Limit) : '50',
    })
    setInternalCreateOpen(true)
  }

  const { data: rawPlaylists, isLoading } = useQuery({
    queryKey: ['smartPlaylists'],
    queryFn: () => api.getSmartPlaylists(),
    retry: false,
  })

  const playlists: SmartPlaylist[] = Array.isArray(rawPlaylists) ? rawPlaylists : []

  const { data: matchedData, isLoading: itemsLoading } = useQuery({
    queryKey: ['smartPlaylistItems', selectedPlaylist?.Id],
    queryFn: () => api.getSmartPlaylistItems(selectedPlaylist!.Id),
    enabled: Boolean(selectedPlaylist?.Id),
    retry: false,
  })

  const matchedItems: BaseItemDto[] = matchedData?.Items || []

  const saveMutation = useMutation({
    mutationFn: async (state: SmartPlaylistFormState) => {
      const trimmed = state.Name.trim()
      if (!trimmed) throw new Error(t('smartPlaylists.errNameRequired'))
      const genres = state.GenresText.split(',')
        .map((g) => g.trim())
        .filter(Boolean)
      const rule: SmartPlaylistRule = {
        MediaTypes: state.MediaTypes.length > 0 ? state.MediaTypes : undefined,
        Genres: genres.length > 0 ? genres : undefined,
        MinRating: state.MinRating ? Number(state.MinRating) : undefined,
        YearFrom: state.YearFrom ? Number(state.YearFrom) : undefined,
        YearTo: state.YearTo ? Number(state.YearTo) : undefined,
        UnplayedOnly: state.UnplayedOnly || undefined,
        FavoritesOnly: state.FavoritesOnly || undefined,
        AddedWithinDays: state.AddedWithinDays ? Number(state.AddedWithinDays) : undefined,
        SortBy: state.SortBy || 'DateCreated',
        SortOrder: state.SortOrder || 'Descending',
        Limit: state.Limit ? Math.max(1, Number(state.Limit)) : 50,
      }
      return api.saveSmartPlaylist({
        ...(state.Id ? { Id: state.Id } : {}),
        Name: trimmed,
        Description: state.Description.trim() || undefined,
        Rule: rule,
      })
    },
    onSuccess: async (saved, state) => {
      const isEdit = Boolean(state.Id)
      closeCreate()
      if (isEdit && selectedPlaylist?.Id === (saved?.Id || state.Id)) {
        setSelectedPlaylist(saved || selectedPlaylist)
      }
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ['smartPlaylists'] }),
        ...(isEdit
          ? [queryClient.invalidateQueries({ queryKey: ['smartPlaylistItems', saved?.Id || state.Id] })]
          : []),
      ])
      setFeedback({
        type: 'success',
        message: t(isEdit ? 'smartPlaylists.updatedSuccess' : 'smartPlaylists.createdSuccess', {
          name: saved?.Name || state.Name,
        }),
      })
    },
    onError: (err) => {
      setFeedback({
        type: 'error',
        message: err instanceof Error ? err.message : t('smartPlaylists.saveFailed'),
      })
    },
  })

  const deleteMutation = useMutation({
    mutationFn: (id: string) => api.deleteSmartPlaylist(id),
    onSuccess: async (_, deletedId) => {
      const name = deleteTarget?.Name || ''
      setDeleteTarget(null)
      if (selectedPlaylist?.Id === deletedId) {
        setSelectedPlaylist(null)
      }
      await queryClient.invalidateQueries({ queryKey: ['smartPlaylists'] })
      setFeedback({
        type: 'success',
        message: t('smartPlaylists.deletedSuccess', { name }),
      })
    },
    onError: (err) => {
      setDeleteTarget(null)
      setFeedback({
        type: 'error',
        message: err instanceof Error ? err.message : t('smartPlaylists.deleteFailed'),
      })
    },
  })

  const handlePlayAll = async (sp: SmartPlaylist, preloadedItems?: BaseItemDto[]) => {
    try {
      const items = preloadedItems ?? (await api.getSmartPlaylistItems(sp.Id))?.Items ?? []
      if (items.length === 0) {
        setFeedback({ type: 'error', message: t('smartPlaylists.noMatchingItems') })
        return
      }
      const audioItems = items.filter((it) => it.Type === 'Audio' || it.MediaType === 'Audio')
      if (audioItems.length > 0) {
        playQueue(audioItems, 0)
        return
      }
      navigate(`/play/${items[0].Id}`)
    } catch (err) {
      setFeedback({
        type: 'error',
        message: err instanceof Error ? err.message : t('smartPlaylists.loadFailed'),
      })
    }
  }

  const toggleMediaType = (mt: string) => {
    setForm((prev) => {
      const exists = prev.MediaTypes.includes(mt)
      return {
        ...prev,
        MediaTypes: exists ? prev.MediaTypes.filter((x) => x !== mt) : [...prev.MediaTypes, mt],
      }
    })
  }

  return (
    <div data-testid="smart-playlists-panel" className="space-y-5">
      {feedback && (
        <FeedbackBanner
          type={feedback.type}
          message={feedback.message}
          onClose={() => setFeedback(null)}
        />
      )}

      {selectedPlaylist ? (
        <div className="space-y-4">
          <div className="flex flex-wrap items-center justify-between gap-3 rounded-2xl border border-white/10 bg-[var(--ambra-bg-surface)]/90 p-4">
            <div className="flex items-center gap-3">
              <button
                type="button"
                onClick={() => setSelectedPlaylist(null)}
                className="inline-flex items-center gap-1 rounded-xl border border-white/10 bg-white/[0.04] px-3 py-1.5 text-xs text-zinc-300 hover:bg-white/10"
              >
                <ArrowLeft className="h-3.5 w-3.5" />
                <span>{t('common.back')}</span>
              </button>
              <div>
                <h2 className="flex items-center gap-2 text-base font-semibold text-zinc-100">
                  <Sparkles className="h-4 w-4 text-amber-400" />
                  <span>{selectedPlaylist.Name}</span>
                </h2>
                {selectedPlaylist.Description && (
                  <p className="text-xs text-zinc-400">{selectedPlaylist.Description}</p>
                )}
              </div>
            </div>

            <div className="flex items-center gap-2">
              <button
                type="button"
                data-testid="smart-playlist-play-all-btn"
                disabled={matchedItems.length === 0}
                onClick={() => void handlePlayAll(selectedPlaylist, matchedItems)}
                className="inline-flex items-center gap-1.5 rounded-xl bg-amber-500 px-3.5 py-2 text-xs font-semibold text-zinc-950 hover:bg-amber-400 disabled:opacity-50"
              >
                <Play className="h-3.5 w-3.5 fill-current" />
                <span>{t('smartPlaylists.playAll')}</span>
              </button>
            </div>
          </div>

          {itemsLoading ? (
            <div className="flex h-48 items-center justify-center">
              <Loader2 className="h-6 w-6 animate-spin text-amber-400" />
            </div>
          ) : matchedItems.length === 0 ? (
            <div className="rounded-2xl border border-dashed border-white/12 bg-white/[0.02] px-6 py-14 text-center text-xs text-zinc-400">
              {t('smartPlaylists.noMatchingItems')}
            </div>
          ) : (
            <div className="grid grid-cols-2 gap-4 sm:grid-cols-3 md:grid-cols-4 lg:grid-cols-5 xl:grid-cols-6">
              {matchedItems.map((item) => (
                <MediaCard key={item.Id} item={item} />
              ))}
            </div>
          )}
        </div>
      ) : isLoading ? (
        <div className="flex h-48 items-center justify-center">
          <Loader2 className="h-6 w-6 animate-spin text-amber-400" />
        </div>
      ) : playlists.length === 0 ? (
        <div
          data-testid="smart-playlists-empty"
          className="rounded-2xl border border-dashed border-white/12 bg-white/[0.02] px-6 py-16 text-center"
        >
          <div className="mx-auto mb-3 flex h-12 w-12 items-center justify-center rounded-2xl bg-amber-500/15 text-amber-400 ring-1 ring-amber-500/30">
            <Sparkles className="h-6 w-6" />
          </div>
          <h2 className="text-base font-semibold text-zinc-200">{t('smartPlaylists.emptyTitle')}</h2>
          <p className="mx-auto mt-2 max-w-md text-xs text-zinc-400">
            {t('smartPlaylists.emptyDesc')}
          </p>
          <button
            type="button"
            onClick={openCreateModal}
            className="mt-5 inline-flex items-center gap-1.5 rounded-xl bg-amber-500 px-4 py-2 text-xs font-semibold text-zinc-950 hover:bg-amber-400"
          >
            <Plus className="h-4 w-4" />
            <span>{t('smartPlaylists.createBtn')}</span>
          </button>
        </div>
      ) : (
        <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-3">
          {playlists.map((sp) => (
            <div
              key={sp.Id}
              data-testid={`smart-playlist-card-${sp.Id}`}
              className="flex flex-col justify-between gap-3 rounded-2xl border border-white/10 bg-[var(--ambra-bg-surface)]/90 p-4 transition-colors hover:border-amber-400/35"
            >
              <div className="space-y-2">
                <div className="flex items-start justify-between gap-2">
                  <button
                    type="button"
                    onClick={() => setSelectedPlaylist(sp)}
                    className="min-w-0 flex-1 text-left"
                  >
                    <h3 className="flex items-center gap-1.5 truncate text-sm font-semibold text-zinc-100 hover:text-amber-300">
                      <Sparkles className="h-3.5 w-3.5 shrink-0 text-amber-400" />
                      <span className="truncate">{sp.Name}</span>
                    </h3>
                    {sp.Description && (
                      <p className="mt-0.5 line-clamp-2 text-xs text-zinc-400">{sp.Description}</p>
                    )}
                  </button>
                  {typeof sp.ItemCount === 'number' && (
                    <span className="shrink-0 rounded-full bg-amber-500/15 px-2 py-0.5 text-[10px] font-semibold text-amber-300">
                      {sp.ItemCount}
                    </span>
                  )}
                </div>

                {/* Rule tags */}
                <div className="flex flex-wrap gap-1.5 text-[10px]">
                  {sp.Rule?.MediaTypes?.map((mt) => (
                    <span
                      key={mt}
                      className="rounded-md bg-white/[0.06] px-2 py-0.5 text-zinc-300"
                    >
                      {mt}
                    </span>
                  ))}
                  {sp.Rule?.Genres?.map((g) => (
                    <span
                      key={g}
                      className="rounded-md bg-sky-500/15 px-2 py-0.5 text-sky-300"
                    >
                      {g}
                    </span>
                  ))}
                  {sp.Rule?.MinRating ? (
                    <span className="rounded-md bg-amber-500/15 px-2 py-0.5 text-amber-300">
                      ★ ≥ {sp.Rule.MinRating}
                    </span>
                  ) : null}
                  {sp.Rule?.FavoritesOnly && (
                    <span className="rounded-md bg-pink-500/15 px-2 py-0.5 text-pink-300">
                      {t('smartPlaylists.favoritesOnly')}
                    </span>
                  )}
                  {sp.Rule?.UnplayedOnly && (
                    <span className="rounded-md bg-emerald-500/15 px-2 py-0.5 text-emerald-300">
                      {t('smartPlaylists.unplayedOnly')}
                    </span>
                  )}
                </div>
              </div>

              <div className="flex items-center justify-between gap-2 border-t border-white/8 pt-2.5">
                <div className="flex items-center gap-2">
                  <button
                    type="button"
                    data-testid={`smart-playlist-view-${sp.Id}`}
                    onClick={() => setSelectedPlaylist(sp)}
                    className="rounded-lg border border-white/10 bg-white/[0.04] px-2.5 py-1 text-xs font-medium text-zinc-200 hover:bg-white/10"
                  >
                    {t('smartPlaylists.viewItems')}
                  </button>
                  <button
                    type="button"
                    data-testid={`smart-playlist-play-${sp.Id}`}
                    onClick={() => void handlePlayAll(sp)}
                    className="inline-flex items-center gap-1 rounded-lg bg-amber-500/20 px-2.5 py-1 text-xs font-medium text-amber-300 hover:bg-amber-500/30"
                  >
                    <Play className="h-3 w-3 fill-current" />
                    <span>{t('smartPlaylists.playAll')}</span>
                  </button>
                </div>

                <div className="flex items-center gap-1">
                  <button
                    type="button"
                    data-testid={`smart-playlist-edit-${sp.Id}`}
                    onClick={() => openEditModal(sp)}
                    aria-label={t('common.edit')}
                    className="rounded-lg p-1.5 text-zinc-400 hover:bg-white/10 hover:text-amber-300"
                  >
                    <Pencil className="h-3.5 w-3.5" />
                  </button>
                  <button
                    type="button"
                    data-testid={`smart-playlist-delete-${sp.Id}`}
                    onClick={() => setDeleteTarget(sp)}
                    aria-label={t('common.delete')}
                    className="rounded-lg p-1.5 text-zinc-400 hover:bg-red-500/15 hover:text-red-400"
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </button>
                </div>
              </div>
            </div>
          ))}
        </div>
      )}

      {/* Create / Edit Smart Playlist Modal */}
      <AdminModal
        open={createOpen}
        title={form.Id ? t('smartPlaylists.editModalTitle') : t('smartPlaylists.createModalTitle')}
        subtitle={t('smartPlaylists.createModalSubtitle')}
        maxWidthClass="max-w-xl"
        onClose={closeCreate}
      >
        <form
          onSubmit={(e) => {
            e.preventDefault()
            saveMutation.mutate(form)
          }}
          className="space-y-4"
        >
          <div className="grid gap-3 sm:grid-cols-2">
            <div>
              <label
                htmlFor="smart-pl-name"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('smartPlaylists.nameLabel')}
              </label>
              <input
                id="smart-pl-name"
                type="text"
                value={form.Name}
                onChange={(e) => setForm((f) => ({ ...f, Name: e.target.value }))}
                placeholder={t('smartPlaylists.namePlaceholder')}
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
              />
            </div>

            <div>
              <label
                htmlFor="smart-pl-genres"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('smartPlaylists.genresLabel')}
              </label>
              <input
                id="smart-pl-genres"
                type="text"
                value={form.GenresText}
                onChange={(e) => setForm((f) => ({ ...f, GenresText: e.target.value }))}
                placeholder="Sci-Fi, Ambient"
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
              />
            </div>
          </div>

          <div>
            <label
              htmlFor="smart-pl-description"
              className="mb-1 block text-xs font-medium text-zinc-300"
            >
              {t('smartPlaylists.descriptionLabel')}
            </label>
            <input
              id="smart-pl-description"
              type="text"
              value={form.Description}
              onChange={(e) => setForm((f) => ({ ...f, Description: e.target.value }))}
              placeholder={t('smartPlaylists.descriptionPlaceholder')}
              className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
            />
          </div>

          <div>
            <p className="mb-1.5 text-xs font-medium text-zinc-300">
              {t('smartPlaylists.mediaTypesLabel')}
            </p>
            <div className="flex flex-wrap gap-2">
              {MEDIA_TYPE_OPTIONS.map((mt) => {
                const checked = form.MediaTypes.includes(mt)
                return (
                  <label
                    key={mt}
                    className={`inline-flex cursor-pointer items-center gap-1.5 rounded-lg border px-2.5 py-1.5 text-xs transition-colors ${
                      checked
                        ? 'border-amber-400/50 bg-amber-500/15 text-amber-200'
                        : 'border-white/10 bg-white/[0.03] text-zinc-300'
                    }`}
                  >
                    <input
                      type="checkbox"
                      checked={checked}
                      onChange={() => toggleMediaType(mt)}
                      className="h-3.5 w-3.5 accent-amber-500"
                    />
                    <span>{mt}</span>
                  </label>
                )
              })}
            </div>
          </div>

          <div className="grid gap-3 sm:grid-cols-4">
            <div>
              <label
                htmlFor="smart-pl-rating"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('smartPlaylists.minRatingLabel')}
              </label>
              <input
                id="smart-pl-rating"
                type="number"
                min={0}
                max={10}
                step={0.5}
                value={form.MinRating}
                onChange={(e) => setForm((f) => ({ ...f, MinRating: e.target.value }))}
                placeholder="7.5"
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
              />
            </div>

            <div>
              <label
                htmlFor="smart-pl-year-from"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('smartPlaylists.yearFromLabel')}
              </label>
              <input
                id="smart-pl-year-from"
                type="number"
                value={form.YearFrom}
                onChange={(e) => setForm((f) => ({ ...f, YearFrom: e.target.value }))}
                placeholder="2000"
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
              />
            </div>

            <div>
              <label
                htmlFor="smart-pl-year-to"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('smartPlaylists.yearToLabel')}
              </label>
              <input
                id="smart-pl-year-to"
                type="number"
                value={form.YearTo}
                onChange={(e) => setForm((f) => ({ ...f, YearTo: e.target.value }))}
                placeholder="2026"
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
              />
            </div>

            <div>
              <label
                htmlFor="smart-pl-days"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('smartPlaylists.addedWithinDaysLabel')}
              </label>
              <input
                id="smart-pl-days"
                type="number"
                min={1}
                value={form.AddedWithinDays}
                onChange={(e) => setForm((f) => ({ ...f, AddedWithinDays: e.target.value }))}
                placeholder="30"
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
              />
            </div>
          </div>

          <div className="grid gap-3 sm:grid-cols-3">
            <div>
              <label
                htmlFor="smart-pl-sort"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('smartPlaylists.sortByLabel')}
              </label>
              <select
                id="smart-pl-sort"
                value={form.SortBy}
                onChange={(e) => setForm((f) => ({ ...f, SortBy: e.target.value }))}
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
              >
                {SORT_BY_OPTIONS.map((opt) => (
                  <option key={opt.value} value={opt.value}>
                    {t(opt.labelKey)}
                  </option>
                ))}
              </select>
            </div>

            <div>
              <label
                htmlFor="smart-pl-sort-order"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('smartPlaylists.sortOrderLabel')}
              </label>
              <select
                id="smart-pl-sort-order"
                value={form.SortOrder}
                onChange={(e) =>
                  setForm((f) => ({
                    ...f,
                    SortOrder: e.target.value === 'Ascending' ? 'Ascending' : 'Descending',
                  }))
                }
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
              >
                {SORT_ORDER_OPTIONS.map((opt) => (
                  <option key={opt.value} value={opt.value}>
                    {t(opt.labelKey)}
                  </option>
                ))}
              </select>
            </div>

            <div>
              <label
                htmlFor="smart-pl-limit"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('smartPlaylists.limitLabel')}
              </label>
              <input
                id="smart-pl-limit"
                type="number"
                min={1}
                max={500}
                value={form.Limit}
                onChange={(e) => setForm((f) => ({ ...f, Limit: e.target.value }))}
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
              />
            </div>
          </div>

          <div className="flex flex-wrap gap-4">
            <label className="inline-flex cursor-pointer items-center gap-2 text-xs text-zinc-300">
              <input
                type="checkbox"
                checked={form.UnplayedOnly}
                onChange={(e) => setForm((f) => ({ ...f, UnplayedOnly: e.target.checked }))}
                className="h-4 w-4 accent-amber-500"
              />
              <span>{t('smartPlaylists.unplayedOnly')}</span>
            </label>
            <label className="inline-flex cursor-pointer items-center gap-2 text-xs text-zinc-300">
              <input
                type="checkbox"
                checked={form.FavoritesOnly}
                onChange={(e) => setForm((f) => ({ ...f, FavoritesOnly: e.target.checked }))}
                className="h-4 w-4 accent-amber-500"
              />
              <span>{t('smartPlaylists.favoritesOnly')}</span>
            </label>
          </div>

          <div className="flex justify-end gap-2 border-t border-white/8 pt-3">
            <button
              type="button"
              onClick={closeCreate}
              className="rounded-xl border border-white/10 px-4 py-2 text-xs font-medium text-zinc-300 hover:bg-white/5"
            >
              {t('common.cancel')}
            </button>
            <button
              type="submit"
              data-testid="smart-playlist-save-btn"
              disabled={saveMutation.isPending}
              className="inline-flex items-center gap-1.5 rounded-xl bg-amber-500 px-4 py-2 text-xs font-semibold text-zinc-950 hover:bg-amber-400 disabled:opacity-60"
            >
              {saveMutation.isPending && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
              <span>{t('common.save')}</span>
            </button>
          </div>
        </form>
      </AdminModal>

      {/* Delete Smart Playlist Confirm Modal */}
      <AdminModal
        open={Boolean(deleteTarget)}
        title={t('smartPlaylists.deleteModalTitle')}
        maxWidthClass="max-w-md"
        onClose={() => setDeleteTarget(null)}
      >
        <div className="space-y-4">
          <p className="text-sm text-zinc-300">
            {t('smartPlaylists.deleteConfirmPrompt', { name: deleteTarget?.Name || '' })}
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
              data-testid="smart-playlist-confirm-delete-btn"
              disabled={deleteMutation.isPending}
              onClick={() => deleteTarget && deleteMutation.mutate(deleteTarget.Id)}
              className="inline-flex items-center gap-1.5 rounded-xl bg-red-500 px-4 py-2 text-xs font-semibold text-white hover:bg-red-400 disabled:opacity-60"
            >
              {deleteMutation.isPending && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
              <span>{t('common.delete')}</span>
            </button>
          </div>
        </div>
      </AdminModal>
    </div>
  )
}
