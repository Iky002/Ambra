import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  CheckCircle2,
  ChevronLeft,
  ChevronRight,
  Clock,
  ExternalLink,
  Film,
  Inbox,
  Loader2,
  Plus,
  RefreshCw,
  Trash2,
  Tv,
  XCircle,
} from 'lucide-react'
import { Link } from 'react-router-dom'
import { api } from '../api/client'
import type { MediaRequest, MediaRequestCreatePayload, MediaRequestStatus } from '../api/types'
import { QueryErrorState } from '../components/QueryErrorState'
import { useI18n } from '../i18n/I18nContext'
import { AdminModal, adminLabel, FeedbackBanner } from './admin/adminUtils'

const PAGE_SIZE = 50
type StatusFilter = 'all' | MediaRequestStatus

const STATUS_PILLS: Array<{
  value: StatusFilter
  key: string
  zh: string
  en: string
}> = [
  { value: 'all', key: 'requests.status.all', zh: '全部', en: 'All' },
  { value: 'pending', key: 'requests.status.pending', zh: '待审核', en: 'Pending' },
  { value: 'approved', key: 'requests.status.approved', zh: '已批准', en: 'Approved' },
  { value: 'processing', key: 'requests.status.processing', zh: '下载中', en: 'Processing' },
  { value: 'available', key: 'requests.status.available', zh: '已入库', en: 'Available' },
  { value: 'declined', key: 'requests.status.declined', zh: '已拒绝', en: 'Declined' },
  { value: 'failed', key: 'requests.status.failed', zh: '下发失败', en: 'Failed' },
]

function getStatusBadgeClass(status: MediaRequestStatus): string {
  switch (status) {
    case 'pending':
      return 'border-amber-500/35 bg-amber-500/15 text-amber-300'
    case 'approved':
      return 'border-sky-500/35 bg-sky-500/15 text-sky-300'
    case 'processing':
      return 'border-indigo-500/35 bg-indigo-500/15 text-indigo-300'
    case 'available':
      return 'border-emerald-500/35 bg-emerald-500/15 text-emerald-300'
    case 'declined':
      return 'border-zinc-600/50 bg-zinc-800/80 text-zinc-400'
    case 'failed':
      return 'border-red-500/35 bg-red-500/15 text-red-300'
  }
}

export function RequestsPage() {
  const { t, locale, formatDateTime } = useI18n()
  const queryClient = useQueryClient()
  const L = (
    key: string,
    zh: string,
    en: string,
    vars?: Record<string, string | number>,
  ) => adminLabel(t, locale, key, zh, en, vars)

  const [statusFilter, setStatusFilter] = useState<StatusFilter>('all')
  const [page, setPage] = useState(0)
  const [feedback, setFeedback] = useState<{ type: 'success' | 'error'; message: string } | null>(
    null,
  )

  const [createOpen, setCreateOpen] = useState(false)
  const [mediaType, setMediaType] = useState<'movie' | 'tv'>('movie')
  const [title, setTitle] = useState('')
  const [originalTitle, setOriginalTitle] = useState('')
  const [year, setYear] = useState('')
  const [tmdbId, setTmdbId] = useState('')
  const [imdbId, setImdbId] = useState('')
  const [doubanId, setDoubanId] = useState('')
  const [note, setNote] = useState('')
  const [formError, setFormError] = useState<string | null>(null)

  const { data, isLoading, isFetching, isError, error, refetch } = useQuery({
    queryKey: ['mediaRequests', 'mine', statusFilter, page],
    queryFn: () =>
      api.getMediaRequests({
        mine: true,
        status: statusFilter === 'all' ? undefined : statusFilter,
        limit: PAGE_SIZE,
        offset: page * PAGE_SIZE,
      }),
  })

  const createMutation = useMutation({
    mutationFn: (payload: MediaRequestCreatePayload) => api.createMediaRequest(payload),
    onSuccess: async (res) => {
      await queryClient.invalidateQueries({ queryKey: ['mediaRequests'] })
      await queryClient.invalidateQueries({ queryKey: ['discoverMedia'] })
      setFeedback({
        type: 'success',
        message: L(
          'requests.createSuccess',
          '已提交求片请求「{{title}}」',
          'Submitted request for "{{title}}"',
          { title: res.request.title },
        ),
      })
      setCreateOpen(false)
      setTitle('')
      setOriginalTitle('')
      setYear('')
      setTmdbId('')
      setImdbId('')
      setDoubanId('')
      setNote('')
      setFormError(null)
    },
    onError: (err) => {
      setFormError(
        err instanceof Error
          ? err.message
          : L('requests.createFailed', '提交求片失败', 'Failed to submit request'),
      )
    },
  })

  const cancelMutation = useMutation({
    mutationFn: (id: string) => api.deleteMediaRequest(id),
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: ['mediaRequests'] })
      await queryClient.invalidateQueries({ queryKey: ['discoverMedia'] })
      setFeedback({
        type: 'success',
        message: L('requests.cancelSuccess', '已取消该求片请求', 'Request cancelled'),
      })
    },
    onError: (err) => {
      setFeedback({
        type: 'error',
        message:
          err instanceof Error
            ? err.message
            : L('requests.cancelFailed', '取消求片失败', 'Failed to cancel request'),
      })
    },
  })

  const handleSubmitCreate = (e: React.FormEvent) => {
    e.preventDefault()
    const trimmedTitle = title.trim()
    if (!trimmedTitle) {
      setFormError(L('requests.titleRequired', '请输入片名', 'Please enter a title'))
      return
    }
    const parsedYear = year.trim() ? Number(year.trim()) : undefined
    if (
      parsedYear !== undefined &&
      (!Number.isInteger(parsedYear) || parsedYear < 1888 || parsedYear > 2100)
    ) {
      setFormError(L('requests.invalidYear', '请输入有效年份', 'Please enter a valid year'))
      return
    }
    setFormError(null)
    createMutation.mutate({
      media_type: mediaType,
      title: trimmedTitle,
      original_title: originalTitle.trim() || undefined,
      year: parsedYear,
      tmdb_id: tmdbId.trim() || undefined,
      imdb_id: imdbId.trim() || undefined,
      douban_id: doubanId.trim() || undefined,
      note: note.trim() || undefined,
    })
  }

  const getStatusLabel = (status: MediaRequestStatus): string => {
    const found = STATUS_PILLS.find((p) => p.value === status)
    return found ? L(found.key, found.zh, found.en) : status
  }

  const requests: MediaRequest[] = data?.requests ?? []
  const total = data?.total ?? requests.length
  const totalPages = Math.max(1, Math.ceil(total / PAGE_SIZE))
  const summary = data?.summary

  return (
    <div className="space-y-6 px-4 pt-6 pb-10 lg:px-8">
      <div className="flex flex-col gap-4 sm:flex-row sm:items-center sm:justify-between">
        <div>
          <h1 className="flex items-center gap-2.5 text-2xl font-bold tracking-tight text-white">
            <Inbox className="h-6 w-6 text-amber-400" />
            <span>{L('requests.title', '我的求片', 'My Requests')}</span>
          </h1>
          <p className="mt-1 text-xs text-zinc-400 sm:text-sm">
            {L(
              'requests.subtitle',
              '追踪已提交的影视求片进度，或在片库缺失时手动提交新的求片请求。',
              'Track the status of your media requests or submit a new request for missing titles.',
            )}
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-2.5">
          <button
            type="button"
            onClick={() => void refetch()}
            className="inline-flex items-center gap-1.5 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 py-2 text-xs font-medium text-zinc-300 transition-colors hover:border-amber-400/40 hover:text-amber-300"
          >
            <RefreshCw className={`h-3.5 w-3.5 ${isFetching ? 'animate-spin' : ''}`} />
            <span>{L('requests.refresh', '刷新', 'Refresh')}</span>
          </button>
          <button
            type="button"
            onClick={() => {
              setFormError(null)
              setCreateOpen(true)
            }}
            className="inline-flex items-center gap-1.5 rounded-xl bg-amber-500 px-4 py-2 text-xs font-semibold text-zinc-950 shadow-lg shadow-amber-500/20 transition-colors hover:bg-amber-400"
          >
            <Plus className="h-4 w-4" />
            <span>{L('requests.newRequestBtn', '手动求片', 'New Request')}</span>
          </button>
        </div>
      </div>

      <FeedbackBanner
        message={feedback?.message}
        type={feedback?.type}
        onClose={() => setFeedback(null)}
      />

      {/* 状态筛选胶囊 */}
      <div className="flex flex-wrap items-center gap-2">
        {STATUS_PILLS.map((pill) => {
          const active = statusFilter === pill.value
          const count =
            pill.value === 'all'
              ? summary?.total
              : summary?.[pill.value]
          return (
            <button
              key={pill.value}
              type="button"
              onClick={() => {
                setStatusFilter(pill.value)
                setPage(0)
              }}
              className={`inline-flex items-center gap-1.5 rounded-full px-3.5 py-1.5 text-xs font-medium transition-colors ${
                active
                  ? 'bg-amber-500 text-zinc-950 shadow-sm'
                  : 'border border-white/10 bg-white/[0.04] text-zinc-300 hover:bg-white/10 hover:text-white'
              }`}
            >
              <span>{L(pill.key, pill.zh, pill.en)}</span>
              {typeof count === 'number' && (
                <span
                  className={`rounded-full px-1.5 py-0.5 text-[10px] font-semibold ${
                    active ? 'bg-black/20 text-zinc-950' : 'bg-white/10 text-zinc-300'
                  }`}
                >
                  {count}
                </span>
              )}
            </button>
          )
        })}
      </div>

      {/* 列表内容 */}
      {isLoading ? (
        <div className="flex h-48 items-center justify-center rounded-2xl border border-white/8 bg-white/[0.02]">
          <Loader2 className="h-6 w-6 animate-spin text-amber-400" />
        </div>
      ) : isError ? (
        <QueryErrorState
          compact
          title={L('requests.loadError', '无法加载求片列表', 'Failed to load requests')}
          error={error}
          onRetry={() => void refetch()}
        />
      ) : requests.length === 0 ? (
        <div className="rounded-2xl border border-dashed border-white/12 bg-white/[0.02] px-6 py-16 text-center">
          <Inbox className="mx-auto h-10 w-10 text-zinc-600" />
          <p className="mt-3 text-sm font-medium text-zinc-300">
            {L('requests.emptyTitle', '暂无求片记录', 'No requests yet')}
          </p>
          <p className="mt-1 text-xs text-zinc-500">
            {L(
              'requests.emptyDesc',
              '点击右上角「手动求片」或前往全网发现页挑选想看的影视作品。',
              'Click "New Request" above or browse Discover to request movies and shows.',
            )}
          </p>
        </div>
      ) : (
        <div className="grid gap-4 md:grid-cols-2">
          {requests.map((req) => (
            <div
              key={req.id}
              className="flex gap-4 rounded-2xl border border-white/8 bg-white/[0.03] p-4 transition-colors hover:border-white/15"
            >
              <div className="relative h-28 w-20 shrink-0 overflow-hidden rounded-xl border border-white/10 bg-zinc-900">
                {req.poster_url ? (
                  <img
                    src={req.poster_url}
                    alt={req.title}
                    className="h-full w-full object-cover"
                  />
                ) : (
                  <div className="flex h-full w-full items-center justify-center text-zinc-600">
                    {req.media_type === 'tv' ? (
                      <Tv className="h-7 w-7" />
                    ) : (
                      <Film className="h-7 w-7" />
                    )}
                  </div>
                )}
              </div>

              <div className="flex min-w-0 flex-1 flex-col justify-between gap-2">
                <div>
                  <div className="flex flex-wrap items-start justify-between gap-2">
                    <div className="min-w-0">
                      <h3 className="truncate text-sm font-semibold text-zinc-100">{req.title}</h3>
                      {(req.original_title || req.year) && (
                        <p className="mt-0.5 truncate text-xs text-zinc-400">
                          {[req.original_title, req.year].filter(Boolean).join(' · ')}
                        </p>
                      )}
                    </div>
                    <span
                      className={`inline-flex shrink-0 items-center gap-1 rounded-full border px-2.5 py-0.5 text-[11px] font-semibold ${getStatusBadgeClass(req.status)}`}
                    >
                      {req.status === 'available' && <CheckCircle2 className="h-3 w-3" />}
                      {req.status === 'pending' && <Clock className="h-3 w-3" />}
                      {(req.status === 'declined' || req.status === 'failed') && (
                        <XCircle className="h-3 w-3" />
                      )}
                      <span>{getStatusLabel(req.status)}</span>
                    </span>
                  </div>

                  <div className="mt-2 flex flex-wrap items-center gap-1.5 text-[11px] text-zinc-400">
                    <span className="rounded bg-white/8 px-1.5 py-0.5 text-zinc-300">
                      {req.media_type === 'tv'
                        ? L('requests.typeTv', '剧集', 'TV Series')
                        : L('requests.typeMovie', '电影', 'Movie')}
                    </span>
                    {req.tmdb_id && (
                      <span className="rounded bg-white/[0.05] px-1.5 py-0.5 font-mono text-zinc-400">
                        TMDB:{req.tmdb_id}
                      </span>
                    )}
                    {req.douban_id && (
                      <span className="rounded bg-white/[0.05] px-1.5 py-0.5 font-mono text-zinc-400">
                        Douban:{req.douban_id}
                      </span>
                    )}
                    <span>
                      {formatDateTime(req.created_at * 1000, {
                        year: 'numeric',
                        month: '2-digit',
                        day: '2-digit',
                        hour: '2-digit',
                        minute: '2-digit',
                      })}
                    </span>
                  </div>

                  {req.note && (
                    <p className="mt-2 line-clamp-2 text-xs text-zinc-300">
                      {L('requests.notePrefix', '备注：', 'Note: ')}
                      {req.note}
                    </p>
                  )}

                  {req.dispatch_error && (
                    <p className="mt-1.5 rounded-lg border border-red-500/25 bg-red-500/10 px-2.5 py-1 text-[11px] text-red-300">
                      {req.dispatch_error}
                    </p>
                  )}
                </div>

                <div className="flex flex-wrap items-center justify-end gap-2 pt-1">
                  {req.status === 'available' && req.available_item_id && (
                    <Link
                      to={`/item/${encodeURIComponent(req.available_item_id)}`}
                      className="inline-flex items-center gap-1.5 rounded-lg border border-emerald-500/35 bg-emerald-500/15 px-3 py-1.5 text-xs font-semibold text-emerald-300 transition-colors hover:bg-emerald-500/25"
                    >
                      <ExternalLink className="h-3.5 w-3.5" />
                      <span>{L('requests.viewInLibrary', '前往观看', 'View in Library')}</span>
                    </Link>
                  )}
                  {req.status === 'pending' && (
                    <button
                      type="button"
                      disabled={cancelMutation.isPending}
                      onClick={() => cancelMutation.mutate(req.id)}
                      className="inline-flex items-center gap-1.5 rounded-lg border border-red-500/25 bg-red-500/10 px-3 py-1.5 text-xs font-medium text-red-300 transition-colors hover:bg-red-500/20 disabled:opacity-50"
                    >
                      <Trash2 className="h-3.5 w-3.5" />
                      <span>{L('requests.cancelBtn', '取消请求', 'Cancel Request')}</span>
                    </button>
                  )}
                </div>
              </div>
            </div>
          ))}
        </div>
      )}

      {total > PAGE_SIZE && (
        <div
          data-testid="requests-pagination"
          className="flex flex-wrap items-center justify-between gap-3 rounded-2xl border border-white/8 bg-white/[0.02] px-4 py-3 text-xs text-zinc-400"
        >
          <span>
            {L('requests.paginationSummary', '第 {{page}} / {{totalPages}} 页（共 {{total}} 条）', 'Page {{page}} of {{totalPages}} ({{total}} total)', {
              page: page + 1,
              totalPages,
              total,
            })}
          </span>
          <div className="flex shrink-0 items-center gap-2">
            <button
              type="button"
              data-testid="requests-prev-page"
              disabled={page <= 0 || isFetching}
              onClick={() => setPage((p) => Math.max(0, p - 1))}
              className="inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-lg border border-white/10 bg-white/[0.04] px-3 py-1.5 text-xs font-medium text-zinc-200 transition-colors hover:bg-white/10 disabled:opacity-40"
            >
              <ChevronLeft className="h-3.5 w-3.5 shrink-0" />
              <span>{L('requests.prevPage', '上一页', 'Prev')}</span>
            </button>
            <button
              type="button"
              data-testid="requests-next-page"
              disabled={page + 1 >= totalPages || isFetching}
              onClick={() => setPage((p) => Math.min(totalPages - 1, p + 1))}
              className="inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-lg border border-white/10 bg-white/[0.04] px-3 py-1.5 text-xs font-medium text-zinc-200 transition-colors hover:bg-white/10 disabled:opacity-40"
            >
              <span>{L('requests.nextPage', '下一页', 'Next')}</span>
              <ChevronRight className="h-3.5 w-3.5 shrink-0" />
            </button>
          </div>
        </div>
      )}

      {/* 手动求片弹窗 */}
      <AdminModal
        open={createOpen}
        title={L('requests.createModalTitle', '手动求片', 'New Media Request')}
        subtitle={L(
          'requests.createModalSubtitle',
          '填写影片或剧集信息，管理员审批通过后将尽快入库。',
          'Provide movie or TV series details for administrator review.',
        )}
        onClose={() => {
          if (!createMutation.isPending) {
            setCreateOpen(false)
            setFormError(null)
          }
        }}
      >
        <form onSubmit={handleSubmitCreate} className="space-y-4">
          <FeedbackBanner
            message={formError ?? undefined}
            type="error"
            onClose={() => setFormError(null)}
          />

          <div className="grid grid-cols-2 gap-2">
            <button
              type="button"
              onClick={() => setMediaType('movie')}
              className={`flex items-center justify-center gap-2 rounded-xl border px-3 py-2 text-xs font-semibold transition-colors ${
                mediaType === 'movie'
                  ? 'border-amber-400/50 bg-amber-500/15 text-amber-300'
                  : 'border-white/10 bg-white/[0.03] text-zinc-400 hover:text-zinc-200'
              }`}
            >
              <Film className="h-4 w-4" />
              <span>{L('requests.typeMovie', '电影', 'Movie')}</span>
            </button>
            <button
              type="button"
              onClick={() => setMediaType('tv')}
              className={`flex items-center justify-center gap-2 rounded-xl border px-3 py-2 text-xs font-semibold transition-colors ${
                mediaType === 'tv'
                  ? 'border-amber-400/50 bg-amber-500/15 text-amber-300'
                  : 'border-white/10 bg-white/[0.03] text-zinc-400 hover:text-zinc-200'
              }`}
            >
              <Tv className="h-4 w-4" />
              <span>{L('requests.typeTv', '剧集', 'TV Series')}</span>
            </button>
          </div>

          <div>
            <label
              htmlFor="req-title-input"
              className="mb-1.5 block text-xs font-medium text-zinc-400"
            >
              {L('requests.fieldTitle', '片名 *', 'Title *')}
            </label>
            <input
              id="req-title-input"
              type="text"
              required
              value={title}
              onChange={(e) => setTitle(e.target.value)}
              placeholder={L('requests.fieldTitlePlaceholder', '例如：沙丘2', 'e.g. Dune: Part Two')}
              className="w-full rounded-xl border border-white/10 bg-black/40 px-3.5 py-2 text-sm text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
            />
          </div>

          <div className="grid gap-3 sm:grid-cols-2">
            <div>
              <label
                htmlFor="req-original-title-input"
                className="mb-1.5 block text-xs font-medium text-zinc-400"
              >
                {L('requests.fieldOriginalTitle', '原名（可选）', 'Original Title (optional)')}
              </label>
              <input
                id="req-original-title-input"
                type="text"
                value={originalTitle}
                onChange={(e) => setOriginalTitle(e.target.value)}
                placeholder="Dune: Part Two"
                className="w-full rounded-xl border border-white/10 bg-black/40 px-3.5 py-2 text-sm text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
              />
            </div>
            <div>
              <label
                htmlFor="req-year-input"
                className="mb-1.5 block text-xs font-medium text-zinc-400"
              >
                {L('requests.fieldYear', '年份（可选）', 'Year (optional)')}
              </label>
              <input
                id="req-year-input"
                type="number"
                min={1888}
                max={2100}
                value={year}
                onChange={(e) => setYear(e.target.value)}
                placeholder="2024"
                className="w-full rounded-xl border border-white/10 bg-black/40 px-3.5 py-2 text-sm text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
              />
            </div>
          </div>

          <div className="grid gap-3 sm:grid-cols-3">
            <div>
              <label
                htmlFor="req-tmdb-input"
                className="mb-1.5 block text-xs font-medium text-zinc-400"
              >
                TMDB ID
              </label>
              <input
                id="req-tmdb-input"
                type="text"
                value={tmdbId}
                onChange={(e) => setTmdbId(e.target.value)}
                placeholder="693134"
                className="w-full rounded-xl border border-white/10 bg-black/40 px-3 py-2 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
              />
            </div>
            <div>
              <label
                htmlFor="req-imdb-input"
                className="mb-1.5 block text-xs font-medium text-zinc-400"
              >
                IMDb ID
              </label>
              <input
                id="req-imdb-input"
                type="text"
                value={imdbId}
                onChange={(e) => setImdbId(e.target.value)}
                placeholder="tt15239678"
                className="w-full rounded-xl border border-white/10 bg-black/40 px-3 py-2 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
              />
            </div>
            <div>
              <label
                htmlFor="req-douban-input"
                className="mb-1.5 block text-xs font-medium text-zinc-400"
              >
                Douban ID
              </label>
              <input
                id="req-douban-input"
                type="text"
                value={doubanId}
                onChange={(e) => setDoubanId(e.target.value)}
                placeholder="36154853"
                className="w-full rounded-xl border border-white/10 bg-black/40 px-3 py-2 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
              />
            </div>
          </div>

          <div>
            <label
              htmlFor="req-note-input"
              className="mb-1.5 block text-xs font-medium text-zinc-400"
            >
              {L('requests.fieldNote', '备注（画质/字幕等需求）', 'Note (quality, subtitles, etc.)')}
            </label>
            <textarea
              id="req-note-input"
              rows={3}
              value={note}
              onChange={(e) => setNote(e.target.value)}
              placeholder={L(
                'requests.fieldNotePlaceholder',
                '例如：希望有 4K HDR 或双语字幕版本',
                'e.g. Prefer 4K HDR or bilingual subtitles',
              )}
              className="w-full rounded-xl border border-white/10 bg-black/40 p-3 text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
            />
          </div>

          <div className="flex justify-end gap-2 pt-2">
            <button
              type="button"
              disabled={createMutation.isPending}
              onClick={() => setCreateOpen(false)}
              className="rounded-xl border border-white/10 px-4 py-2 text-xs font-medium text-zinc-300 hover:bg-white/5"
            >
              {t('common.cancel')}
            </button>
            <button
              type="submit"
              disabled={createMutation.isPending}
              className="inline-flex items-center gap-2 rounded-xl bg-amber-500 px-4 py-2 text-xs font-semibold text-zinc-950 hover:bg-amber-400 disabled:opacity-60"
            >
              {createMutation.isPending && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
              <span>{L('requests.submitBtn', '提交求片', 'Submit Request')}</span>
            </button>
          </div>
        </form>
      </AdminModal>
    </div>
  )
}
