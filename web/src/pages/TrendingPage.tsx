import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  ArrowDownWideNarrow,
  ArrowRight,
  ArrowUpNarrowWide,
  CheckCircle2,
  Clock,
  Compass,
  ExternalLink,
  Film,
  Flame,
  LayoutGrid,
  Loader2,
  PlusCircle,
  RefreshCw,
  Search,
  Sparkles,
  Star,
  Tv,
} from 'lucide-react'
import { Link } from 'react-router-dom'
import { api } from '../api/client'
import type {
  BaseItemDto,
  DiscoverEntry,
  MediaRequestCreatePayload,
  RankingChartStatus,
} from '../api/types'
import { MediaCard } from '../components/MediaCard'
import { QueryErrorState } from '../components/QueryErrorState'
import { useAuth } from '../context/AuthContext'
import { useI18n } from '../i18n/I18nContext'
import {
  AdminModal,
  adminLabel,
  FeedbackBanner,
  formatDateTime,
  formatRelativeTime,
} from './admin/adminUtils'

type TrendingViewMode = 'overview' | 'tmdb' | 'douban_movie' | 'douban_tv' | 'discover'
type TmdbSubTypeFilter = 'Movie,Series' | 'Movie' | 'Series'

const VIEW_TABS: Array<{ value: TrendingViewMode; labelKey: string; zhFallback?: string; enFallback?: string }> = [
  { value: 'overview', labelKey: 'trending.viewOverview' },
  { value: 'tmdb', labelKey: 'trending.chartTmdb' },
  { value: 'douban_movie', labelKey: 'trending.chartDoubanMovie' },
  { value: 'douban_tv', labelKey: 'trending.chartDoubanTv' },
  { value: 'discover', labelKey: 'discover.tabTitle', zhFallback: '全网发现', enFallback: 'Discover' },
]

const TMDB_TYPE_PILLS: Array<{ value: TmdbSubTypeFilter; labelKey: string }> = [
  { value: 'Movie,Series', labelKey: 'common.all' },
  { value: 'Movie', labelKey: 'search.typeMovie' },
  { value: 'Series', labelKey: 'search.typeSeries' },
]

const SORT_OPTIONS = [
  { value: 'CommunityRating', labelKey: 'trending.sortRating' },
  { value: 'DateCreated', labelKey: 'trending.sortDateCreated' },
  { value: 'PremiereDate', labelKey: 'trending.sortPremiereDate' },
  { value: 'SortName', labelKey: 'trending.sortName' },
]

type AccentTheme = 'orange' | 'emerald' | 'sky'

const ACCENT_STYLES: Record<
  AccentTheme,
  {
    sectionBorder: string
    sectionBg: string
    iconWrap: string
    badge: string
    countText: string
    focusBtn: string
    spinner: string
  }
> = {
  orange: {
    sectionBorder: 'border-orange-500/25',
    sectionBg: 'bg-gradient-to-br from-orange-950/30 via-amber-950/15 to-zinc-950/90',
    iconWrap: 'bg-orange-500/15 text-orange-400 ring-1 ring-orange-400/30',
    badge: 'border-orange-400/35 bg-orange-500/15 text-orange-200',
    countText: 'text-amber-300',
    focusBtn: 'border-orange-400/30 bg-orange-500/10 text-orange-200 hover:bg-orange-500/20',
    spinner: 'text-amber-400',
  },
  emerald: {
    sectionBorder: 'border-emerald-500/25',
    sectionBg: 'bg-gradient-to-br from-emerald-950/30 via-teal-950/15 to-zinc-950/90',
    iconWrap: 'bg-emerald-500/15 text-emerald-400 ring-1 ring-emerald-400/30',
    badge: 'border-emerald-400/35 bg-emerald-500/15 text-emerald-200',
    countText: 'text-emerald-300',
    focusBtn: 'border-emerald-400/30 bg-emerald-500/10 text-emerald-200 hover:bg-emerald-500/20',
    spinner: 'text-emerald-400',
  },
  sky: {
    sectionBorder: 'border-sky-500/25',
    sectionBg: 'bg-gradient-to-br from-sky-950/30 via-cyan-950/15 to-zinc-950/90',
    iconWrap: 'bg-sky-500/15 text-sky-400 ring-1 ring-sky-400/30',
    badge: 'border-sky-400/35 bg-sky-500/15 text-sky-200',
    countText: 'text-sky-300',
    focusBtn: 'border-sky-400/30 bg-sky-500/10 text-sky-200 hover:bg-sky-500/20',
    spinner: 'text-sky-400',
  },
}

interface TrendingSectionProps {
  title: string
  subtitle: string
  accent: AccentTheme
  icon: React.ReactNode
  chart?: RankingChartStatus
  defaultSourceLabel: string
  items: BaseItemDto[]
  total: number
  isLoading: boolean
  isError?: boolean
  error?: unknown
  onRetry?: () => void
  isAdmin: boolean
  fallbackNotice?: boolean
  onViewAll?: () => void
  headerExtra?: React.ReactNode
}

function TrendingSection({
  title,
  subtitle,
  accent,
  icon,
  chart,
  defaultSourceLabel,
  items,
  total,
  isLoading,
  isError,
  error,
  onRetry,
  isAdmin,
  fallbackNotice,
  onViewAll,
  headerExtra,
}: TrendingSectionProps) {
  const { t } = useI18n()
  const styles = ACCENT_STYLES[accent]

  return (
    <section
      aria-label={title}
      className={`rounded-3xl border ${styles.sectionBorder} ${styles.sectionBg} p-5 shadow-xl shadow-black/25 sm:p-6`}
    >
      <div className="mb-5 flex flex-col gap-3 sm:flex-row sm:items-start sm:justify-between">
        <div className="space-y-1.5">
          <div className="flex flex-wrap items-center gap-2.5">
            <span
              className={`inline-flex h-8 w-8 items-center justify-center rounded-xl ${styles.iconWrap}`}
            >
              {icon}
            </span>
            <h2 className="text-lg font-bold tracking-tight text-white sm:text-xl">{title}</h2>
            <span
              className={`inline-flex items-center rounded-full border px-2.5 py-0.5 text-[11px] font-semibold ${styles.badge}`}
            >
              {chart?.source || defaultSourceLabel}
            </span>
            {fallbackNotice && (
              <span className="rounded-full border border-white/10 bg-white/[0.06] px-2 py-0.5 text-[11px] text-zinc-300">
                {t('trending.compatLegacyTag')}
              </span>
            )}
          </div>
          <p className="text-xs text-zinc-400">{subtitle}</p>
          <div className="flex flex-wrap items-center gap-2.5 pt-0.5 text-xs text-zinc-400">
            <span className="inline-flex items-center gap-1 rounded-lg bg-white/[0.06] px-2.5 py-1 text-zinc-200">
              {t('trending.inLibrary')} <strong className={styles.countText}>{total}</strong>{' '}
              {t('trending.itemsUnit')}
            </span>
            {chart && (
              <>
                <span className="rounded-lg bg-white/[0.04] px-2.5 py-1">
                  {t('trending.cacheLabel')}
                  <span className="text-zinc-200">{chart.count}</span> {t('trending.entriesUnit')}
                </span>
                <span
                  className="rounded-lg bg-white/[0.04] px-2.5 py-1"
                  title={formatDateTime(chart.updated_at)}
                >
                  {t('trending.lastUpdatedLabel')}
                  <span className="text-zinc-200">{formatRelativeTime(chart.updated_at)}</span>
                </span>
              </>
            )}
          </div>
        </div>

        <div className="flex flex-wrap items-center gap-2.5">
          {headerExtra}
          {onViewAll && (
            <button
              type="button"
              onClick={onViewAll}
              className={`inline-flex shrink-0 items-center gap-1.5 rounded-xl border px-3.5 py-2 text-xs font-semibold transition-colors ${styles.focusBtn}`}
            >
              <span>{t('trending.viewSectionAll')}</span>
              <ArrowRight className="h-3.5 w-3.5" />
            </button>
          )}
        </div>
      </div>

      {isLoading ? (
        <div className="flex h-44 items-center justify-center">
          <Loader2 className={`h-6 w-6 animate-spin ${styles.spinner}`} />
        </div>
      ) : isError ? (
        <QueryErrorState
          compact
          title={t('trending.loadSectionFailed', { title })}
          error={error}
          onRetry={onRetry}
        />
      ) : items.length === 0 ? (
        <div className="rounded-2xl border border-dashed border-white/12 bg-black/20 px-6 py-10 text-center">
          <p className="text-sm font-medium text-zinc-300">{t('trending.emptySectionTitle')}</p>
          <p className="mx-auto mt-1.5 max-w-md text-xs text-zinc-400">
            {isAdmin ? t('trending.emptySectionAdminHint') : t('trending.emptySectionUserHint')}
          </p>
        </div>
      ) : (
        <div className="grid grid-cols-2 gap-4 sm:grid-cols-3 md:grid-cols-4 lg:grid-cols-5 xl:grid-cols-6 2xl:grid-cols-7">
          {items.map((item) => (
            <MediaCard key={item.Id} item={item} />
          ))}
        </div>
      )}
    </section>
  )
}

export function TrendingPage() {
  const { auth, isAdmin } = useAuth()
  const { locale, t } = useI18n()
  const queryClient = useQueryClient()
  const userId = auth!.userId

  const [viewMode, setViewMode] = useState<TrendingViewMode>('overview')
  const [tmdbTypeFilter, setTmdbTypeFilter] = useState<TmdbSubTypeFilter>('Movie,Series')
  const [sortBy, setSortBy] = useState('CommunityRating')
  const [sortOrder, setSortOrder] = useState<'Ascending' | 'Descending'>('Descending')
  const [feedback, setFeedback] = useState<{ type: 'success' | 'error'; message: string } | null>(
    null,
  )

  const [discoverSource, setDiscoverSource] = useState<'all' | 'tmdb' | 'douban'>('all')
  const [discoverMediaType, setDiscoverMediaType] = useState<'all' | 'movie' | 'tv'>('all')
  const [discoverQueryText, setDiscoverQueryText] = useState('')
  const [requestTarget, setRequestTarget] = useState<DiscoverEntry | null>(null)
  const [requestNote, setRequestNote] = useState('')
  const [requestError, setRequestError] = useState<string | null>(null)

  const L = (
    key: string,
    zh: string,
    en: string,
    vars?: Record<string, string | number>,
  ) => adminLabel(t, locale, key, zh, en, vars)

  const { data: rankings } = useQuery({
    queryKey: ['rankings'],
    queryFn: () => api.getRankingsSummary(),
  })

  const discoverQuery = useQuery({
    queryKey: ['discoverMedia', discoverSource, discoverMediaType, discoverQueryText.trim()],
    queryFn: () =>
      api.discoverMedia({
        source: discoverSource === 'all' ? undefined : discoverSource,
        media_type: discoverMediaType === 'all' ? undefined : discoverMediaType,
        q: discoverQueryText.trim() || undefined,
      }),
    enabled: viewMode === 'discover',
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

  const isOverview = viewMode === 'overview'
  const tmdbLimit = isOverview ? 24 : 60
  const doubanLimit = isOverview ? 24 : 60
  const activeTmdbTypes: TmdbSubTypeFilter = isOverview ? 'Movie,Series' : tmdbTypeFilter

  // 1. TMDB 热门
  const tmdbQuery = useQuery({
    queryKey: ['trendingItems', 'tmdb', userId, activeTmdbTypes, sortBy, sortOrder, tmdbLimit],
    queryFn: () =>
      api.getItems(userId, {
        tags: 'TMDB热门',
        includeItemTypes: activeTmdbTypes,
        recursive: true,
        sortBy,
        sortOrder,
        limit: tmdbLimit,
      }),
    enabled: isOverview || viewMode === 'tmdb',
    placeholderData: (prev) => prev,
  })

  // 当 TMDB热门 暂无数据时，优雅回退至旧版 Trending 标签（仅在非错误态时触发回退）
  const needTmdbFallback =
    (isOverview || viewMode === 'tmdb') &&
    !tmdbQuery.isLoading &&
    !tmdbQuery.isError &&
    (tmdbQuery.data?.Items?.length ?? 0) === 0

  const tmdbFallbackQuery = useQuery({
    queryKey: [
      'trendingItems',
      'tmdb-fallback',
      userId,
      activeTmdbTypes,
      sortBy,
      sortOrder,
      tmdbLimit,
    ],
    queryFn: () =>
      api.getItems(userId, {
        tags: 'Trending',
        includeItemTypes: activeTmdbTypes,
        recursive: true,
        sortBy,
        sortOrder,
        limit: tmdbLimit,
      }),
    enabled: needTmdbFallback,
    placeholderData: (prev) => prev,
  })

  // 2. 豆瓣热门电影
  const doubanMovieQuery = useQuery({
    queryKey: ['trendingItems', 'douban_movie', userId, sortBy, sortOrder, doubanLimit],
    queryFn: () =>
      api.getItems(userId, {
        tags: '豆瓣热门电影',
        includeItemTypes: 'Movie',
        recursive: true,
        sortBy,
        sortOrder,
        limit: doubanLimit,
      }),
    enabled: isOverview || viewMode === 'douban_movie',
    placeholderData: (prev) => prev,
  })

  // 3. 豆瓣热门剧集
  const doubanTvQuery = useQuery({
    queryKey: ['trendingItems', 'douban_tv', userId, sortBy, sortOrder, doubanLimit],
    queryFn: () =>
      api.getItems(userId, {
        tags: '豆瓣热门剧集',
        includeItemTypes: 'Series',
        recursive: true,
        sortBy,
        sortOrder,
        limit: doubanLimit,
      }),
    enabled: isOverview || viewMode === 'douban_tv',
    placeholderData: (prev) => prev,
  })

  const refreshMutation = useMutation({
    mutationFn: () => api.refreshRankings(),
    onSuccess: async (res) => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ['rankings'] }),
        queryClient.invalidateQueries({ queryKey: ['trendingItems'] }),
        queryClient.invalidateQueries({ queryKey: ['libraryItems'] }),
        queryClient.invalidateQueries({ queryKey: ['tags'] }),
      ])
      const parts: string[] = []
      if (res.tmdb_trending_count) {
        parts.push(
          t('trending.syncPartCount', {
            name: t('trending.chartTmdb'),
            count: res.tmdb_trending_count,
          }),
        )
      }
      if (res.douban_trending_movie_count) {
        parts.push(
          t('trending.syncPartCount', {
            name: t('trending.chartDoubanMovie'),
            count: res.douban_trending_movie_count,
          }),
        )
      }
      if (res.douban_trending_tv_count) {
        parts.push(
          t('trending.syncPartCount', {
            name: t('trending.chartDoubanTv'),
            count: res.douban_trending_tv_count,
          }),
        )
      }
      const summarySuffix = parts.length > 0 ? `（${parts.join(' / ')}）` : ''
      const partialErrors: string[] = []
      if (res.tmdb_trending_error)
        partialErrors.push(`${t('trending.chartTmdb')}：${res.tmdb_trending_error}`)
      if (res.douban_trending_movie_error)
        partialErrors.push(`${t('trending.chartDoubanMovie')}：${res.douban_trending_movie_error}`)
      if (res.douban_trending_tv_error)
        partialErrors.push(`${t('trending.chartDoubanTv')}：${res.douban_trending_tv_error}`)
      if (res.douban_error)
        partialErrors.push(`${t('trending.chartDoubanTop250')}：${res.douban_error}`)
      if (res.imdb_error) partialErrors.push(`IMDb Top250：${res.imdb_error}`)
      if (partialErrors.length > 0) {
        setFeedback({
          type: 'error',
          message: t('trending.syncPartialFailed', {
            errors: partialErrors.join('；'),
            summary: summarySuffix,
            matched: res.matched_items,
          }),
        })
      } else {
        setFeedback({
          type: 'success',
          message: t('trending.syncCompleted', {
            summary: summarySuffix,
            matched: res.matched_items,
            tagsAdded: res.tags_added,
          }),
        })
      }
    },
    onError: (err) => {
      setFeedback({
        type: 'error',
        message: err instanceof Error ? err.message : t('trending.syncFailed'),
      })
    },
  })

  const usingTmdbFallback =
    needTmdbFallback && (tmdbFallbackQuery.data?.Items?.length ?? 0) > 0
  const tmdbItems = usingTmdbFallback
    ? tmdbFallbackQuery.data?.Items || []
    : tmdbQuery.data?.Items || []
  const tmdbTotal = usingTmdbFallback
    ? (tmdbFallbackQuery.data?.TotalRecordCount ?? tmdbItems.length)
    : (tmdbQuery.data?.TotalRecordCount ?? tmdbItems.length)
  const tmdbLoading = tmdbQuery.isLoading || (needTmdbFallback && tmdbFallbackQuery.isLoading)
  const tmdbIsError = tmdbQuery.isError || (needTmdbFallback && tmdbFallbackQuery.isError)
  const tmdbError = tmdbQuery.error || tmdbFallbackQuery.error
  const retryTmdb = () => {
    void tmdbQuery.refetch()
    if (needTmdbFallback) void tmdbFallbackQuery.refetch()
  }

  const doubanMovieItems = doubanMovieQuery.data?.Items || []
  const doubanMovieTotal = doubanMovieQuery.data?.TotalRecordCount ?? doubanMovieItems.length

  const doubanTvItems = doubanTvQuery.data?.Items || []
  const doubanTvTotal = doubanTvQuery.data?.TotalRecordCount ?? doubanTvItems.length

  const isAnyFetching =
    tmdbQuery.isFetching ||
    tmdbFallbackQuery.isFetching ||
    doubanMovieQuery.isFetching ||
    doubanTvQuery.isFetching

  const tmdbSubFilterControl = (
    <div className="inline-flex max-w-full flex-wrap items-center gap-1 rounded-xl border border-white/10 bg-zinc-950/80 p-1">
      {TMDB_TYPE_PILLS.map((pill) => {
        const active = tmdbTypeFilter === pill.value
        return (
          <button
            key={pill.value}
            type="button"
            onClick={() => setTmdbTypeFilter(pill.value)}
            className={`shrink-0 whitespace-nowrap rounded-lg px-3 py-1 text-xs font-medium transition-all ${
              active
                ? 'bg-amber-500 text-zinc-950 shadow-sm'
                : 'text-zinc-400 hover:bg-white/[0.05] hover:text-zinc-100'
            }`}
          >
            {t(pill.labelKey)}
          </button>
        )
      })}
    </div>
  )

  return (
    <div className="space-y-6 px-4 pt-6 pb-10 lg:px-8">
      {/* 顶部三榜融合渐变头部 */}
      <section className="relative overflow-hidden rounded-3xl border border-orange-500/25 bg-gradient-to-br from-orange-950/50 via-amber-950/30 to-zinc-950/95 p-6 shadow-2xl shadow-black/40 sm:p-8">
        <div className="pointer-events-none absolute -right-12 -top-12 h-56 w-56 rounded-full bg-gradient-to-br from-amber-500/25 to-orange-600/10 blur-3xl" />

        <div className="relative z-10 flex flex-col gap-5 md:flex-row md:items-center md:justify-between">
          <div className="space-y-2">
            <div className="inline-flex items-center gap-1.5 rounded-full border border-orange-400/40 bg-orange-500/15 px-3 py-1 text-xs font-semibold text-orange-200">
              <Flame className="h-3.5 w-3.5 text-orange-400" />
              <span>{t('trending.heroBadge')}</span>
            </div>
            <h1 className="text-2xl font-bold tracking-tight text-white sm:text-3xl">
              {locale === 'zh-CN' ? '热门趋势' : t('trending.title')}
            </h1>
            <p className="max-w-2xl text-xs leading-relaxed text-zinc-300 sm:text-sm">
              {t('trending.subtitle')}
            </p>

            <div className="flex flex-wrap items-center gap-2.5 pt-1 text-xs text-zinc-400">
              <span className="inline-flex items-center gap-1.5 rounded-lg bg-white/[0.06] px-2.5 py-1 text-zinc-200">
                <Sparkles className="h-3.5 w-3.5 text-amber-400" />
                {t('trending.chartTmdb')} <strong className="text-amber-300">{tmdbTotal}</strong>{' '}
                {t('trending.itemsUnit')}
              </span>
              <span className="inline-flex items-center gap-1.5 rounded-lg bg-white/[0.06] px-2.5 py-1 text-zinc-200">
                <Film className="h-3.5 w-3.5 text-emerald-400" />
                {t('trending.chartDoubanMovie')}{' '}
                <strong className="text-emerald-300">{doubanMovieTotal}</strong>{' '}
                {t('trending.itemsUnit')}
              </span>
              <span className="inline-flex items-center gap-1.5 rounded-lg bg-white/[0.06] px-2.5 py-1 text-zinc-200">
                <Tv className="h-3.5 w-3.5 text-sky-400" />
                {t('trending.chartDoubanTv')}{' '}
                <strong className="text-sky-300">{doubanTvTotal}</strong> {t('trending.itemsUnit')}
              </span>
            </div>
          </div>

          {isAdmin && (
            <button
              type="button"
              disabled={refreshMutation.isPending}
              onClick={() => refreshMutation.mutate()}
              className="inline-flex shrink-0 items-center justify-center gap-2 rounded-xl bg-gradient-to-r from-amber-500 to-orange-500 px-5 py-2.5 text-sm font-semibold text-zinc-950 shadow-lg shadow-orange-500/25 transition-all hover:from-amber-400 hover:to-orange-400 disabled:opacity-60"
            >
              <RefreshCw
                className={`h-4 w-4 ${refreshMutation.isPending ? 'animate-spin' : ''}`}
              />
              <span>
                {refreshMutation.isPending
                  ? t('trending.syncing')
                  : locale === 'zh-CN'
                    ? '立即同步热门榜'
                    : t('trending.refreshNow')}
              </span>
            </button>
          )}
        </div>
      </section>

      <FeedbackBanner
        message={feedback?.message}
        type={feedback?.type}
        onClose={() => setFeedback(null)}
      />

      {/* 顶部视图切换与排序工具栏 */}
      <div className="flex flex-col gap-3 border-b border-white/8 pb-4 lg:flex-row lg:items-center lg:justify-between">
        <div className="inline-flex flex-wrap items-center gap-1.5 rounded-xl border border-white/10 bg-zinc-950/80 p-1">
          {VIEW_TABS.map((tab) => {
            const active = viewMode === tab.value
            const activeClass =
              tab.value === 'douban_movie'
                ? 'bg-emerald-500 text-zinc-950 shadow-sm'
                : tab.value === 'douban_tv'
                  ? 'bg-sky-500 text-zinc-950 shadow-sm'
                  : tab.value === 'discover'
                    ? 'bg-violet-500 text-white shadow-sm'
                    : 'bg-amber-500 text-zinc-950 shadow-sm'
            return (
              <button
                key={tab.value}
                type="button"
                onClick={() => setViewMode(tab.value)}
                className={`inline-flex items-center gap-1.5 rounded-lg px-3.5 py-1.5 text-xs font-medium transition-all ${
                  active
                    ? activeClass
                    : 'text-zinc-400 hover:bg-white/[0.05] hover:text-zinc-100'
                }`}
              >
                {tab.value === 'overview' && <LayoutGrid className="h-3.5 w-3.5" />}
                {tab.value === 'tmdb' && <Flame className="h-3.5 w-3.5" />}
                {tab.value === 'douban_movie' && <Film className="h-3.5 w-3.5" />}
                {tab.value === 'douban_tv' && <Tv className="h-3.5 w-3.5" />}
                {tab.value === 'discover' && <Compass className="h-3.5 w-3.5" />}
                <span>
                  {tab.zhFallback && tab.enFallback
                    ? L(tab.labelKey, tab.zhFallback, tab.enFallback)
                    : t(tab.labelKey)}
                </span>
              </button>
            )
          })}
        </div>

        {viewMode !== 'discover' && (
          <div className="flex flex-wrap items-center gap-2.5">
            {isAnyFetching && <span className="text-xs text-zinc-500">{t('trending.updating')}</span>}
            <div className="flex items-center gap-1.5 rounded-xl border border-white/10 bg-white/[0.04] px-3 py-1.5 text-xs">
              <select
                value={sortBy}
                onChange={(e) => setSortBy(e.target.value)}
                aria-label={t('trending.sortByAria')}
                className="bg-transparent text-zinc-200 outline-none"
              >
                {SORT_OPTIONS.map((opt) => (
                  <option key={opt.value} value={opt.value} className="bg-zinc-900 text-zinc-100">
                    {t('trending.sortByPrefix', { label: t(opt.labelKey) })}
                  </option>
                ))}
              </select>
            </div>

            <button
              type="button"
              onClick={() =>
                setSortOrder((prev) => (prev === 'Descending' ? 'Ascending' : 'Descending'))
              }
              className="flex items-center gap-1.5 rounded-xl border border-white/10 bg-white/[0.04] px-3 py-1.5 text-xs text-zinc-200 transition-colors hover:bg-white/10"
              title={t('trending.toggleSortOrderTitle')}
            >
              {sortOrder === 'Descending' ? (
                <>
                  <ArrowDownWideNarrow className="h-3.5 w-3.5 text-amber-400" />
                  <span>{t('trending.sortDesc')}</span>
                </>
              ) : (
                <>
                  <ArrowUpNarrowWide className="h-3.5 w-3.5 text-amber-400" />
                  <span>{t('trending.sortAsc')}</span>
                </>
              )}
            </button>
          </div>
        )}
      </div>

      {/* 三分栏总览 / 单栏聚焦视图 / 全网发现 */}
      {viewMode === 'discover' ? (
        <section
          aria-label={L('discover.tabTitle', '全网发现', 'Discover')}
          className="space-y-5 rounded-3xl border border-violet-500/25 bg-gradient-to-br from-violet-950/30 via-indigo-950/15 to-zinc-950/90 p-5 shadow-xl shadow-black/25 sm:p-6"
        >
          <div className="flex flex-col gap-3 lg:flex-row lg:items-center lg:justify-between">
            <div>
              <h2 className="flex items-center gap-2 text-lg font-bold text-white sm:text-xl">
                <Compass className="h-5 w-5 text-violet-400" />
                <span>{L('discover.tabTitle', '全网发现', 'Discover')}</span>
              </h2>
              <p className="mt-1 text-xs text-zinc-400">
                {L(
                  'discover.subtitle',
                  '浏览 TMDB 与豆瓣热门作品，实时查看是否已入库，缺失影片可一键发起求片。',
                  'Browse TMDB and Douban titles, see what is in your library, and request missing media.',
                )}
              </p>
            </div>

            <div className="flex flex-wrap items-center gap-2">
              <div className="relative">
                <Search className="pointer-events-none absolute left-3 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-400" />
                <input
                  type="text"
                  value={discoverQueryText}
                  onChange={(e) => setDiscoverQueryText(e.target.value)}
                  placeholder={L('discover.searchPlaceholder', '筛选全网片名...', 'Filter titles...')}
                  className="w-44 rounded-xl border border-white/10 bg-black/40 py-1.5 pl-8 pr-3 text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-violet-400/60 sm:w-56"
                />
              </div>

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
          </div>

          {discoverQuery.isLoading ? (
            <div className="flex h-44 items-center justify-center">
              <Loader2 className="h-6 w-6 animate-spin text-violet-400" />
            </div>
          ) : discoverQuery.isError ? (
            <QueryErrorState
              compact
              title={L('discover.loadError', '无法加载全网发现列表', 'Failed to load discover feed')}
              error={discoverQuery.error}
              onRetry={() => void discoverQuery.refetch()}
            />
          ) : (discoverQuery.data?.entries?.length ?? 0) === 0 ? (
            <div className="rounded-2xl border border-dashed border-white/12 bg-black/20 px-6 py-12 text-center text-xs text-zinc-400">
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
          )}
        </section>
      ) : isOverview ? (
        <div className="space-y-6">
          <TrendingSection
            title={t('trending.chartTmdb')}
            subtitle={t('trending.tmdbDesc')}
            accent="orange"
            icon={<Flame className="h-4 w-4" />}
            chart={rankings?.tmdb_trending}
            defaultSourceLabel={t('trending.tmdbSource')}
            items={tmdbItems}
            total={tmdbTotal}
            isLoading={tmdbLoading}
            isError={tmdbIsError}
            error={tmdbError}
            onRetry={retryTmdb}
            isAdmin={isAdmin}
            fallbackNotice={usingTmdbFallback}
            onViewAll={() => setViewMode('tmdb')}
          />

          <TrendingSection
            title={t('trending.chartDoubanMovie')}
            subtitle={t('trending.doubanMovieDesc')}
            accent="emerald"
            icon={<Film className="h-4 w-4" />}
            chart={rankings?.douban_trending_movie}
            defaultSourceLabel={t('trending.chartDoubanMovie')}
            items={doubanMovieItems}
            total={doubanMovieTotal}
            isLoading={doubanMovieQuery.isLoading}
            isError={doubanMovieQuery.isError}
            error={doubanMovieQuery.error}
            onRetry={() => void doubanMovieQuery.refetch()}
            isAdmin={isAdmin}
            onViewAll={() => setViewMode('douban_movie')}
          />

          <TrendingSection
            title={t('trending.chartDoubanTv')}
            subtitle={t('trending.doubanTvDesc')}
            accent="sky"
            icon={<Tv className="h-4 w-4" />}
            chart={rankings?.douban_trending_tv}
            defaultSourceLabel={t('trending.chartDoubanTv')}
            items={doubanTvItems}
            total={doubanTvTotal}
            isLoading={doubanTvQuery.isLoading}
            isError={doubanTvQuery.isError}
            error={doubanTvQuery.error}
            onRetry={() => void doubanTvQuery.refetch()}
            isAdmin={isAdmin}
            onViewAll={() => setViewMode('douban_tv')}
          />
        </div>
      ) : viewMode === 'tmdb' ? (
        <TrendingSection
          title={t('trending.chartTmdb')}
          subtitle={t('trending.tmdbFullDesc')}
          accent="orange"
          icon={<Flame className="h-4 w-4" />}
          chart={rankings?.tmdb_trending}
          defaultSourceLabel={t('trending.tmdbSource')}
          items={tmdbItems}
          total={tmdbTotal}
          isLoading={tmdbLoading}
          isError={tmdbIsError}
          error={tmdbError}
          onRetry={retryTmdb}
          isAdmin={isAdmin}
          fallbackNotice={usingTmdbFallback}
          headerExtra={tmdbSubFilterControl}
        />
      ) : viewMode === 'douban_movie' ? (
        <TrendingSection
          title={t('trending.chartDoubanMovie')}
          subtitle={t('trending.doubanMovieFullDesc')}
          accent="emerald"
          icon={<Film className="h-4 w-4" />}
          chart={rankings?.douban_trending_movie}
          defaultSourceLabel={t('trending.chartDoubanMovie')}
          items={doubanMovieItems}
          total={doubanMovieTotal}
          isLoading={doubanMovieQuery.isLoading}
          isError={doubanMovieQuery.isError}
          error={doubanMovieQuery.error}
          onRetry={() => void doubanMovieQuery.refetch()}
          isAdmin={isAdmin}
        />
      ) : (
        <TrendingSection
          title={t('trending.chartDoubanTv')}
          subtitle={t('trending.doubanTvFullDesc')}
          accent="sky"
          icon={<Tv className="h-4 w-4" />}
          chart={rankings?.douban_trending_tv}
          defaultSourceLabel={t('trending.chartDoubanTv')}
          items={doubanTvItems}
          total={doubanTvTotal}
          isLoading={doubanTvQuery.isLoading}
          isError={doubanTvQuery.isError}
          error={doubanTvQuery.error}
          onRetry={() => void doubanTvQuery.refetch()}
          isAdmin={isAdmin}
        />
      )}

      {/* 全网发现求片备注弹窗 */}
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
              htmlFor="discover-request-note"
              className="mb-1.5 block text-xs font-medium text-zinc-400"
            >
              {L('requests.fieldNote', '备注（画质/字幕等需求）', 'Note (quality, subtitles, etc.)')}
            </label>
            <textarea
              id="discover-request-note"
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
