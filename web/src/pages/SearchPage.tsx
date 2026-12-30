import { useEffect, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  CheckCircle2,
  Clock,
  Compass,
  ExternalLink,
  Film,
  Loader2,
  PlusCircle,
  Search,
  Star,
  Tv,
} from 'lucide-react'
import { Link, useSearchParams } from 'react-router-dom'
import { api } from '../api/client'
import type {
  BaseItemDto,
  DiscoverEntry,
  LiveTvChannelInfo,
  MediaRequestCreatePayload,
} from '../api/types'
import { MediaCard } from '../components/MediaCard'
import { QueryErrorState } from '../components/QueryErrorState'
import { useAuth } from '../context/AuthContext'
import { useI18n } from '../i18n/I18nContext'
import { AdminModal, adminLabel, FeedbackBanner } from './admin/adminUtils'

type SearchScope = 'library' | 'discover'

type SearchTypeFilter =
  | 'all'
  | 'Movie'
  | 'Series'
  | 'Music'
  | 'Person'
  | 'BoxSet'
  | 'Photo'
  | 'LiveTvChannel'

const TYPE_PILLS: Array<{
  id: SearchTypeFilter
  labelKey: string
  includeItemTypes: string
}> = [
  {
    id: 'all',
    labelKey: 'common.all',
    includeItemTypes:
      'Movie,Series,Episode,BoxSet,Person,MusicArtist,MusicAlbum,Audio,AudioBook,Book,Playlist,Photo,LiveTvChannel',
  },
  { id: 'Movie', labelKey: 'search.typeMovie', includeItemTypes: 'Movie' },
  { id: 'Series', labelKey: 'search.typeSeries', includeItemTypes: 'Series,Episode' },
  { id: 'Music', labelKey: 'search.typeMusic', includeItemTypes: 'MusicAlbum,MusicArtist,Audio' },
  { id: 'Person', labelKey: 'detail.castAndCrew', includeItemTypes: 'Person' },
  { id: 'BoxSet', labelKey: 'collections.boxSets', includeItemTypes: 'BoxSet' },
  { id: 'Photo', labelKey: 'search.typePhoto', includeItemTypes: 'Photo' },
  { id: 'LiveTvChannel', labelKey: 'search.typeLiveTvChannel', includeItemTypes: 'LiveTvChannel' },
]

function resolveSearchItemLink(item: BaseItemDto): string | undefined {
  if (item.Type === 'Person') {
    return `/person/${encodeURIComponent(item.Id)}?name=${encodeURIComponent(item.Name)}`
  }
  if (item.Type === 'BoxSet' || item.Type === 'Playlist') {
    return `/collections/${encodeURIComponent(item.Id)}`
  }
  if (item.Type === 'LiveTvChannel') {
    return `/livetv?channel=${encodeURIComponent(item.Id)}`
  }
  return undefined
}

export function SearchPage() {
  const { auth, user } = useAuth()
  const { locale, t } = useI18n()
  const queryClient = useQueryClient()
  const [searchParams, setSearchParams] = useSearchParams()
  const urlQuery = searchParams.get('q') || ''
  const [scope, setScope] = useState<SearchScope>('library')
  const [input, setInput] = useState(urlQuery)
  const [debounced, setDebounced] = useState(urlQuery.trim())
  const [typeFilter, setTypeFilter] = useState<SearchTypeFilter>('all')

  const [discoverSource, setDiscoverSource] = useState<'all' | 'tmdb' | 'douban'>('all')
  const [discoverMediaType, setDiscoverMediaType] = useState<'all' | 'movie' | 'tv'>('all')
  const [requestTarget, setRequestTarget] = useState<DiscoverEntry | null>(null)
  const [requestNote, setRequestNote] = useState('')
  const [requestError, setRequestError] = useState<string | null>(null)
  const [feedback, setFeedback] = useState<{ type: 'success' | 'error'; message: string } | null>(
    null,
  )

  const L = (
    key: string,
    zh: string,
    en: string,
    vars?: Record<string, string | number>,
  ) => adminLabel(t, locale, key, zh, en, vars)

  // 同步外部 URL ?q= 变化（仅在 URL 查询与当前输入 trim 不一致时同步，保留多关键词尾随空格）
  useEffect(() => {
    setInput((prev) => (urlQuery !== prev.trim() ? urlQuery : prev))
    setDebounced(urlQuery.trim())
  }, [urlQuery])

  useEffect(() => {
    const timer = window.setTimeout(() => {
      const trimmed = input.trim()
      setDebounced(trimmed)
      if (trimmed !== urlQuery) {
        if (trimmed) {
          setSearchParams({ q: trimmed }, { replace: true })
        } else {
          setSearchParams({}, { replace: true })
        }
      }
    }, 250)
    return () => window.clearTimeout(timer)
  }, [input, urlQuery, setSearchParams])

  const canAccessLiveTv = Boolean(
    user?.Policy?.IsAdministrator || user?.Policy?.EnableLiveTvAccess,
  )
  const visibleTypePills = canAccessLiveTv
    ? TYPE_PILLS
    : TYPE_PILLS.filter((p) => p.id !== 'LiveTvChannel')
  const effectiveTypeFilter: SearchTypeFilter =
    !canAccessLiveTv && typeFilter === 'LiveTvChannel' ? 'all' : typeFilter
  const activePill =
    visibleTypePills.find((p) => p.id === effectiveTypeFilter) || visibleTypePills[0]
  const effectiveIncludeItemTypes = canAccessLiveTv
    ? activePill.includeItemTypes
    : activePill.includeItemTypes
        .split(',')
        .filter((tp) => tp !== 'LiveTvChannel')
        .join(',')
  const includeLiveTv =
    canAccessLiveTv && (effectiveTypeFilter === 'all' || effectiveTypeFilter === 'LiveTvChannel')
  const isLiveTvOnly = canAccessLiveTv && effectiveTypeFilter === 'LiveTvChannel'

  const { data, isLoading, isError, error, refetch } = useQuery({
    queryKey: ['searchItems', auth?.userId, debounced, effectiveIncludeItemTypes],
    queryFn: () =>
      api.getItems(auth!.userId, {
        searchTerm: debounced,
        includeItemTypes: effectiveIncludeItemTypes,
        limit: 48,
      }),
    enabled: scope === 'library' && debounced.length > 0 && !isLiveTvOnly,
  })

  const {
    data: liveTvData,
    isLoading: liveTvLoading,
    isError: liveTvIsError,
    error: liveTvError,
    refetch: refetchLiveTv,
  } = useQuery({
    queryKey: ['searchLiveTvChannels', auth?.userId],
    queryFn: () => api.getLiveTvChannels(200),
    enabled: scope === 'library' && debounced.length > 0 && includeLiveTv,
    retry: false,
  })

  const discoverQuery = useQuery({
    queryKey: ['discoverMedia', 'search', discoverSource, discoverMediaType, debounced],
    queryFn: () =>
      api.discoverMedia({
        source: discoverSource === 'all' ? undefined : discoverSource,
        media_type: discoverMediaType === 'all' ? undefined : discoverMediaType,
        q: debounced || undefined,
      }),
    enabled: scope === 'discover',
  })

  const createRequestMutation = useMutation({
    mutationFn: (payload: MediaRequestCreatePayload) => api.createMediaRequest(payload),
    onSuccess: async (res) => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ['discoverMedia'] }),
        queryClient.invalidateQueries({ queryKey: ['mediaRequests'] }),
        queryClient.invalidateQueries({ queryKey: ['admin', 'mediaRequests'] }),
      ])
      setFeedback({
        type: 'success',
        message: L(
          'requests.createSuccess',
          '已提交求片请求「{{title}}」',
          'Submitted request for "{{title}}"',
          { title: res.request.title },
        ),
      })
      setRequestTarget(null)
      setRequestNote('')
      setRequestError(null)
    },
    onError: (err) => {
      setRequestError(
        err instanceof Error
          ? err.message
          : L('requests.createFailed', '提交求片失败', 'Failed to submit request'),
      )
    },
  })

  const items = isLiveTvOnly ? [] : data?.Items || []
  const normalizedQuery = debounced.toLowerCase()
  const existingIds = new Set(items.map((it) => it.Id))
  const matchingChannels: LiveTvChannelInfo[] =
    includeLiveTv && normalizedQuery
      ? (liveTvData?.Items || []).filter((ch) => {
          if (existingIds.has(ch.Id)) return false
          const nameMatch = ch.Name?.toLowerCase().includes(normalizedQuery)
          const numberMatch = ch.Number?.toLowerCase().includes(normalizedQuery)
          return Boolean(nameMatch || numberMatch)
        })
      : []

  const effectiveLoading = isLiveTvOnly ? liveTvLoading : isLoading
  const effectiveIsError = isLiveTvOnly ? liveTvIsError : isError
  const effectiveError = isLiveTvOnly ? liveTvError : error
  const effectiveRefetch = isLiveTvOnly ? refetchLiveTv : refetch
  const totalResults = items.length + matchingChannels.length

  return (
    <div className="space-y-6 px-4 pt-6 pb-10 lg:px-8">
      <div className="max-w-2xl space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <h1 className="text-2xl font-bold text-white">{t('search.title')}</h1>

          <div className="inline-flex max-w-full flex-wrap items-center gap-1 rounded-xl border border-white/10 bg-zinc-950/80 p-1">
            <button
              type="button"
              onClick={() => setScope('library')}
              className={`inline-flex shrink-0 items-center gap-1.5 whitespace-nowrap rounded-lg px-3 py-1.5 text-xs font-medium transition-all ${
                scope === 'library'
                  ? 'bg-amber-500 text-zinc-950 shadow-sm'
                  : 'text-zinc-400 hover:text-zinc-100'
              }`}
            >
              <Search className="h-3.5 w-3.5 shrink-0" />
              <span>{L('search.scopeLibrary', '媒体库搜索', 'Library Search')}</span>
            </button>
            <button
              type="button"
              onClick={() => setScope('discover')}
              className={`inline-flex shrink-0 items-center gap-1.5 whitespace-nowrap rounded-lg px-3 py-1.5 text-xs font-medium transition-all ${
                scope === 'discover'
                  ? 'bg-violet-500 text-white shadow-sm'
                  : 'text-zinc-400 hover:text-zinc-100'
              }`}
            >
              <Compass className="h-3.5 w-3.5 shrink-0" />
              <span>{L('discover.tabTitle', '全网发现', 'Discover')}</span>
            </button>
          </div>
        </div>

        <div className="relative">
          <Search className="pointer-events-none absolute left-4 top-1/2 h-5 w-5 -translate-y-1/2 text-amber-400" />
          <input
            type="text"
            autoFocus
            value={input}
            onChange={(e) => setInput(e.target.value)}
            placeholder={
              scope === 'discover'
                ? L('discover.searchPlaceholder', '搜索全网片名（TMDB / 豆瓣）...', 'Search TMDB & Douban titles...')
                : locale === 'zh-CN'
                  ? '输入片名、原名、演职员、合集或乱序关键词...'
                  : t('search.placeholder')
            }
            className="w-full rounded-2xl border border-white/12 bg-white/[0.05] py-3.5 pl-12 pr-4 text-base text-zinc-100 placeholder-zinc-500 outline-none transition-all focus:border-amber-400/60 focus:bg-white/[0.08]"
          />
        </div>

        {/* 类型 / 来源筛选胶囊 */}
        {scope === 'library' ? (
          <div className="flex flex-wrap items-center gap-2">
            {visibleTypePills.map((pill) => {
              const active = pill.id === effectiveTypeFilter
              return (
                <button
                  key={pill.id}
                  type="button"
                  onClick={() => setTypeFilter(pill.id)}
                  className={`shrink-0 whitespace-nowrap rounded-full px-3.5 py-1.5 text-xs font-medium transition-colors ${
                    active
                      ? 'bg-amber-500 text-zinc-950 shadow-sm'
                      : 'border border-white/10 bg-white/[0.04] text-zinc-300 hover:bg-white/10 hover:text-white'
                  }`}
                >
                  {t(pill.labelKey)}
                </button>
              )
            })}
          </div>
        ) : (
          <div className="flex flex-wrap items-center gap-2.5">
            <div className="inline-flex max-w-full flex-wrap items-center gap-1 rounded-xl border border-white/10 bg-zinc-950/80 p-1 text-xs">
              {(['all', 'tmdb', 'douban'] as const).map((src) => (
                <button
                  key={src}
                  type="button"
                  onClick={() => setDiscoverSource(src)}
                  className={`shrink-0 whitespace-nowrap rounded-lg px-2.5 py-1 font-medium transition-colors ${
                    discoverSource === src
                      ? 'bg-violet-500 text-white'
                      : 'text-zinc-400 hover:text-zinc-100'
                  }`}
                >
                  {src === 'all'
                    ? L('discover.sourceAll', '全部来源', 'All')
                    : src === 'tmdb'
                      ? 'TMDB'
                      : L('discover.sourceDouban', '豆瓣', 'Douban')}
                </button>
              ))}
            </div>

            <div className="inline-flex max-w-full flex-wrap items-center gap-1 rounded-xl border border-white/10 bg-zinc-950/80 p-1 text-xs">
              {(['all', 'movie', 'tv'] as const).map((mt) => (
                <button
                  key={mt}
                  type="button"
                  onClick={() => setDiscoverMediaType(mt)}
                  className={`shrink-0 whitespace-nowrap rounded-lg px-2.5 py-1 font-medium transition-colors ${
                    discoverMediaType === mt
                      ? 'bg-amber-500 text-zinc-950'
                      : 'text-zinc-400 hover:text-zinc-100'
                  }`}
                >
                  {mt === 'all'
                    ? t('common.all')
                    : mt === 'movie'
                      ? L('requests.typeMovie', '电影', 'Movie')
                      : L('requests.typeTv', '剧集', 'TV Series')}
                </button>
              ))}
            </div>
          </div>
        )}
      </div>

      <FeedbackBanner
        message={feedback?.message}
        type={feedback?.type}
        onClose={() => setFeedback(null)}
      />

      {scope === 'discover' ? (
        discoverQuery.isLoading ? (
          <div className="flex h-48 items-center justify-center">
            <Loader2 className="h-7 w-7 animate-spin text-violet-400" />
          </div>
        ) : discoverQuery.isError ? (
          <QueryErrorState
            compact
            title={L('discover.loadError', '无法加载全网发现列表', 'Failed to load discover feed')}
            error={discoverQuery.error}
            onRetry={() => void discoverQuery.refetch()}
          />
        ) : (discoverQuery.data?.entries?.length ?? 0) === 0 ? (
          <div className="rounded-2xl border border-white/6 bg-white/[0.02] py-16 text-center text-sm text-zinc-500">
            {L('discover.empty', '未找到匹配的全网影视条目', 'No matching titles found')}
          </div>
        ) : (
          <div className="grid grid-cols-2 gap-4 sm:grid-cols-3 md:grid-cols-4 lg:grid-cols-5 xl:grid-cols-6">
            {(discoverQuery.data?.entries ?? []).map((entry, idx) => (
              <div
                key={`${entry.source || 'src'}-${entry.tmdb_id || entry.douban_id || entry.title}-${idx}`}
                className="flex flex-col overflow-hidden rounded-2xl border border-white/10 bg-zinc-900/75 transition-all hover:border-violet-400/40"
              >
                <div className="ambra-media-surface relative aspect-[2/3] w-full overflow-hidden bg-zinc-950">
                  {entry.poster_url ? (
                    <img
                      src={entry.poster_url}
                      alt={entry.title}
                      className="h-full w-full object-cover"
                    />
                  ) : (
                    <div className="flex h-full w-full items-center justify-center text-zinc-600">
                      {entry.media_type === 'tv' ? (
                        <Tv className="h-10 w-10" />
                      ) : (
                        <Film className="h-10 w-10" />
                      )}
                    </div>
                  )}
                  {typeof entry.rating === 'number' && entry.rating > 0 && (
                    <span className="absolute right-2 top-2 inline-flex items-center gap-0.5 rounded-md bg-black/75 px-1.5 py-0.5 text-[11px] font-semibold text-amber-300 backdrop-blur-md">
                      <Star className="h-3 w-3 fill-amber-400 text-amber-400" />
                      {entry.rating.toFixed(1)}
                    </span>
                  )}
                  {entry.source && (
                    <span className="absolute left-2 top-2 rounded-md bg-black/75 px-1.5 py-0.5 text-[10px] font-semibold uppercase text-zinc-200 backdrop-blur-md">
                      {entry.source}
                    </span>
                  )}
                </div>

                <div className="flex flex-1 flex-col justify-between gap-2 p-3">
                  <div>
                    <p className="truncate text-sm font-semibold text-zinc-100" title={entry.title}>
                      {entry.title}
                    </p>
                    <p className="mt-0.5 text-[11px] text-zinc-400">
                      {[
                        entry.year,
                        entry.media_type === 'tv'
                          ? L('requests.typeTv', '剧集', 'TV Series')
                          : L('requests.typeMovie', '电影', 'Movie'),
                      ]
                        .filter(Boolean)
                        .join(' · ')}
                    </p>
                  </div>

                  <div className="pt-1">
                    {entry.in_library ? (
                      entry.library_item_id ? (
                        <Link
                          to={`/item/${encodeURIComponent(entry.library_item_id)}`}
                          className="inline-flex w-full items-center justify-center gap-1 rounded-xl border border-emerald-500/35 bg-emerald-500/15 px-2.5 py-1.5 text-xs font-semibold text-emerald-300 transition-colors hover:bg-emerald-500/25"
                        >
                          <CheckCircle2 className="h-3.5 w-3.5" />
                          <span>{L('discover.inLibrary', '已入库', 'In Library')}</span>
                          <ExternalLink className="h-3 w-3" />
                        </Link>
                      ) : (
                        <span className="inline-flex w-full items-center justify-center gap-1 rounded-xl border border-emerald-500/35 bg-emerald-500/15 px-2.5 py-1.5 text-xs font-semibold text-emerald-300">
                          <CheckCircle2 className="h-3.5 w-3.5" />
                          <span>{L('discover.inLibrary', '已入库', 'In Library')}</span>
                        </span>
                      )
                    ) : entry.request_status ? (
                      <span className="inline-flex w-full items-center justify-center gap-1 rounded-xl border border-sky-500/35 bg-sky-500/15 px-2.5 py-1.5 text-xs font-semibold text-sky-300">
                        <Clock className="h-3.5 w-3.5" />
                        <span>
                          {L('discover.requestedStatus', '已求片 ({{status}})', 'Requested ({{status}})', {
                            status: entry.request_status,
                          })}
                        </span>
                      </span>
                    ) : (
                      <button
                        type="button"
                        onClick={() => {
                          setRequestTarget(entry)
                          setRequestNote('')
                          setRequestError(null)
                        }}
                        className="inline-flex w-full items-center justify-center gap-1 rounded-xl bg-amber-500 px-2.5 py-1.5 text-xs font-semibold text-zinc-950 transition-colors hover:bg-amber-400"
                      >
                        <PlusCircle className="h-3.5 w-3.5" />
                        <span>{L('discover.requestBtn', '求片', 'Request')}</span>
                      </button>
                    )}
                  </div>
                </div>
              </div>
            ))}
          </div>
        )
      ) : !debounced ? (
        <div className="rounded-2xl border border-white/6 bg-white/[0.02] py-16 text-center text-sm text-zinc-500">
          {t('search.multiKeywordHintPrefix')}{' '}
          <kbd className="rounded bg-white/10 px-1.5 py-0.5 text-zinc-300">⌘K</kbd>{' '}
          {t('search.multiKeywordHintSuffix')}
        </div>
      ) : effectiveLoading ? (
        <div className="flex h-48 items-center justify-center">
          <Loader2 className="h-7 w-7 animate-spin text-amber-400" />
        </div>
      ) : effectiveIsError ? (
        <QueryErrorState
          compact
          title={t('search.requestFailedTitle')}
          error={effectiveError}
          onRetry={() => void effectiveRefetch()}
        />
      ) : totalResults === 0 ? (
        <div className="rounded-2xl border border-white/6 bg-white/[0.02] py-16 text-center text-sm text-zinc-500">
          {t('search.noResults')}
        </div>
      ) : (
        <div className="grid grid-cols-2 gap-4 sm:grid-cols-3 md:grid-cols-4 lg:grid-cols-5 xl:grid-cols-6">
          {matchingChannels.map((ch) => (
            <Link
              key={`livetv-${ch.Id}`}
              to={`/livetv?channel=${encodeURIComponent(ch.Id)}`}
              className="group relative flex flex-col overflow-hidden rounded-2xl border border-white/10 bg-zinc-900/70 transition-all hover:-translate-y-0.5 hover:border-amber-400/50 hover:shadow-lg hover:shadow-black/40"
            >
              <div className="relative flex aspect-[2/3] w-full items-center justify-center bg-zinc-950/80 p-4">
                {ch.LogoUrl || ch.ImageUrl ? (
                  <img
                    src={ch.LogoUrl || ch.ImageUrl}
                    alt={ch.Name}
                    className="max-h-full max-w-full object-contain transition-transform duration-300 group-hover:scale-105"
                  />
                ) : (
                  <Tv className="h-10 w-10 text-amber-400/70" />
                )}
                {ch.Number && (
                  <span className="ambra-media-surface absolute left-2 top-2 rounded-md bg-black/75 px-2 py-0.5 font-mono text-[11px] font-semibold text-amber-300 ring-1 ring-amber-400/30 backdrop-blur-md">
                    #{ch.Number}
                  </span>
                )}
              </div>
              <div className="space-y-0.5 p-3">
                <p className="truncate text-sm font-medium text-zinc-100 group-hover:text-amber-300">
                  {ch.Name}
                </p>
                <p className="truncate text-xs text-zinc-400">{t('search.typeLiveTvChannel')}</p>
              </div>
            </Link>
          ))}
          {items.map((item) => (
            <MediaCard key={item.Id} item={item} linkTo={resolveSearchItemLink(item)} />
          ))}
        </div>
      )}

      {/* 求片备注弹窗 */}
      <AdminModal
        open={Boolean(requestTarget)}
        title={L('discover.requestModalTitle', '发起求片请求', 'Request Media')}
        subtitle={
          requestTarget
            ? [requestTarget.title, requestTarget.year].filter(Boolean).join(' · ')
            : undefined
        }
        maxWidthClass="max-w-md"
        onClose={() => {
          if (!createRequestMutation.isPending) {
            setRequestTarget(null)
            setRequestNote('')
            setRequestError(null)
          }
        }}
      >
        <form
          onSubmit={(e) => {
            e.preventDefault()
            if (!requestTarget) return
            setRequestError(null)
            createRequestMutation.mutate({
              media_type: requestTarget.media_type === 'tv' ? 'tv' : 'movie',
              title: requestTarget.title,
              original_title: requestTarget.original_title,
              year: requestTarget.year,
              tmdb_id: requestTarget.tmdb_id,
              imdb_id: requestTarget.imdb_id,
              douban_id: requestTarget.douban_id,
              poster_url: requestTarget.poster_url,
              overview: requestTarget.overview,
              note: requestNote.trim() || undefined,
            })
          }}
          className="space-y-4"
        >
          <FeedbackBanner
            message={requestError ?? undefined}
            type="error"
            onClose={() => setRequestError(null)}
          />
          <div>
            <label
              htmlFor="search-discover-request-note"
              className="mb-1.5 block text-xs font-medium text-zinc-400"
            >
              {L('requests.fieldNote', '备注（画质/字幕等需求）', 'Note (quality, subtitles, etc.)')}
            </label>
            <textarea
              id="search-discover-request-note"
              rows={3}
              value={requestNote}
              onChange={(e) => setRequestNote(e.target.value)}
              placeholder={L(
                'requests.fieldNotePlaceholder',
                '例如：希望有 4K HDR 或双语字幕版本',
                'e.g. Prefer 4K HDR or bilingual subtitles',
              )}
              className="w-full rounded-xl border border-white/10 bg-black/40 p-3 text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
            />
          </div>
          <div className="flex justify-end gap-2">
            <button
              type="button"
              disabled={createRequestMutation.isPending}
              onClick={() => setRequestTarget(null)}
              className="rounded-xl border border-white/10 px-4 py-2 text-xs font-medium text-zinc-300 hover:bg-white/5"
            >
              {t('common.cancel')}
            </button>
            <button
              type="submit"
              disabled={createRequestMutation.isPending}
              className="inline-flex items-center gap-1.5 rounded-xl bg-amber-500 px-4 py-2 text-xs font-semibold text-zinc-950 hover:bg-amber-400 disabled:opacity-60"
            >
              {createRequestMutation.isPending && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
              <span>{L('requests.submitBtn', '提交求片', 'Submit Request')}</span>
            </button>
          </div>
        </form>
      </AdminModal>
    </div>
  )
}
