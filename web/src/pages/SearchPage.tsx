import { useEffect, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Loader2, Search, Tv } from 'lucide-react'
import { Link, useSearchParams } from 'react-router-dom'
import { api } from '../api/client'
import type { BaseItemDto, LiveTvChannelInfo } from '../api/types'
import { MediaCard } from '../components/MediaCard'
import { QueryErrorState } from '../components/QueryErrorState'
import { useAuth } from '../context/AuthContext'
import { useI18n } from '../i18n/I18nContext'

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
      'Movie,Series,Episode,BoxSet,Person,MusicArtist,MusicAlbum,Audio,Playlist,Photo,LiveTvChannel',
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
  const { auth } = useAuth()
  const { locale, t } = useI18n()
  const [searchParams, setSearchParams] = useSearchParams()
  const urlQuery = searchParams.get('q') || ''
  const [input, setInput] = useState(urlQuery)
  const [debounced, setDebounced] = useState(urlQuery.trim())
  const [typeFilter, setTypeFilter] = useState<SearchTypeFilter>('all')

  // 同步外部 URL ?q= 变化（仅在 URL 查询与当前输入 trim 不一致时同步，保留多关键词尾随空格）
  useEffect(() => {
    setInput((prev) => (urlQuery !== prev.trim() ? urlQuery : prev))
    setDebounced(urlQuery.trim())
  }, [urlQuery])

  useEffect(() => {
    const t = window.setTimeout(() => {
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
    return () => window.clearTimeout(t)
  }, [input, urlQuery, setSearchParams])

  const activePill = TYPE_PILLS.find((p) => p.id === typeFilter) || TYPE_PILLS[0]
  const includeLiveTv = typeFilter === 'all' || typeFilter === 'LiveTvChannel'
  const isLiveTvOnly = typeFilter === 'LiveTvChannel'

  const { data, isLoading, isError, error, refetch } = useQuery({
    queryKey: ['searchItems', auth?.userId, debounced, activePill.includeItemTypes],
    queryFn: () =>
      api.getItems(auth!.userId, {
        searchTerm: debounced,
        includeItemTypes: activePill.includeItemTypes,
        limit: 48,
      }),
    enabled: debounced.length > 0 && !isLiveTvOnly,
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
    enabled: debounced.length > 0 && includeLiveTv,
    retry: false,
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
    <div className="space-y-6 px-4 pt-6 lg:px-8">
      <div className="max-w-2xl space-y-4">
        <h1 className="text-2xl font-bold text-white">{t('search.title')}</h1>
        <div className="relative">
          <Search className="pointer-events-none absolute left-4 top-1/2 h-5 w-5 -translate-y-1/2 text-amber-400" />
          <input
            type="text"
            autoFocus
            value={input}
            onChange={(e) => setInput(e.target.value)}
            placeholder={
              locale === 'zh-CN'
                ? '输入片名、原名、演职员、合集或乱序关键词...'
                : t('search.placeholder')
            }
            className="w-full rounded-2xl border border-white/12 bg-white/[0.05] py-3.5 pl-12 pr-4 text-base text-zinc-100 placeholder-zinc-500 outline-none transition-all focus:border-amber-400/60 focus:bg-white/[0.08]"
          />
        </div>

        {/* 类型筛选胶囊 */}
        <div className="flex flex-wrap items-center gap-2">
          {TYPE_PILLS.map((pill) => {
            const active = pill.id === typeFilter
            return (
              <button
                key={pill.id}
                type="button"
                onClick={() => setTypeFilter(pill.id)}
                className={`rounded-full px-3.5 py-1.5 text-xs font-medium transition-colors ${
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
      </div>

      {!debounced ? (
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
                {ch.ImageUrl ? (
                  <img
                    src={ch.ImageUrl}
                    alt={ch.Name}
                    className="max-h-full max-w-full object-contain transition-transform duration-300 group-hover:scale-105"
                  />
                ) : (
                  <Tv className="h-10 w-10 text-amber-400/70" />
                )}
                {ch.Number && (
                  <span className="absolute left-2 top-2 rounded-md bg-black/75 px-2 py-0.5 font-mono text-[11px] font-semibold text-amber-300 ring-1 ring-amber-400/30 backdrop-blur-md">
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
    </div>
  )
}
