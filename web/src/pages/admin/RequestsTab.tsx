import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  AlertTriangle,
  Check,
  CheckCircle2,
  ChevronLeft,
  ChevronRight,
  Clock,
  ExternalLink,
  Film,
  Inbox,
  Loader2,
  RefreshCw,
  Send,
  Trash2,
  Tv,
  User,
  X,
} from 'lucide-react'
import { Link } from 'react-router-dom'
import { api } from '../../api/client'
import type { MediaRequest, MediaRequestStatus } from '../../api/types'
import { QueryErrorState } from '../../components/QueryErrorState'
import { useI18n } from '../../i18n/I18nContext'
import { AdminModal, adminLabel, FeedbackBanner } from './adminUtils'

const PAGE_SIZE = 50
type StatusFilter = 'all' | MediaRequestStatus

const STATUS_FILTERS: Array<{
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

export function RequestsTab() {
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
  const [declineTarget, setDeclineTarget] = useState<MediaRequest | null>(null)
  const [declineReason, setDeclineReason] = useState('')
  const [busyId, setBusyId] = useState<string | null>(null)

  const { data, isLoading, isFetching, isError, error, refetch } = useQuery({
    queryKey: ['admin', 'mediaRequests', statusFilter, page],
    queryFn: () =>
      api.getMediaRequests({
        status: statusFilter === 'all' ? undefined : statusFilter,
        limit: PAGE_SIZE,
        offset: page * PAGE_SIZE,
      }),
  })

  const invalidateAll = async () => {
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: ['admin', 'mediaRequests'] }),
      queryClient.invalidateQueries({ queryKey: ['mediaRequests'] }),
      queryClient.invalidateQueries({ queryKey: ['discoverMedia'] }),
    ])
  }

  const syncMutation = useMutation({
    mutationFn: () => api.syncAvailableMediaRequests(),
    onSuccess: async (res) => {
      await invalidateAll()
      setFeedback({
        type: 'success',
        message: L(
          'admin.requests.syncSuccess',
          '检测完成，已自动标记 {{count}} 条已入库求片',
          'Availability sync complete: {{count}} request(s) marked available',
          { count: res.updated },
        ),
      })
    },
    onError: (err) => {
      setFeedback({
        type: 'error',
        message:
          err instanceof Error
            ? err.message
            : L('admin.requests.syncFailed', '检测已入库失败', 'Failed to sync availability'),
      })
    },
  })

  const handleApprove = async (req: MediaRequest) => {
    setBusyId(req.id)
    setFeedback(null)
    try {
      const res = await api.approveMediaRequest(req.id)
      await invalidateAll()
      setFeedback({
        type: 'success',
        message: L(
          'admin.requests.approveSuccess',
          '已批准求片「{{title}}」',
          'Approved request "{{title}}"',
          { title: res.request.title },
        ),
      })
    } catch (err) {
      setFeedback({
        type: 'error',
        message:
          err instanceof Error
            ? err.message
            : L('admin.requests.approveFailed', '批准求片失败', 'Failed to approve request'),
      })
    } finally {
      setBusyId(null)
    }
  }

  const handleConfirmDecline = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!declineTarget) return
    setBusyId(declineTarget.id)
    setFeedback(null)
    try {
      const res = await api.declineMediaRequest(declineTarget.id, declineReason.trim())
      await invalidateAll()
      setFeedback({
        type: 'success',
        message: L(
          'admin.requests.declineSuccess',
          '已拒绝求片「{{title}}」',
          'Declined request "{{title}}"',
          { title: res.request.title },
        ),
      })
      setDeclineTarget(null)
      setDeclineReason('')
    } catch (err) {
      setFeedback({
        type: 'error',
        message:
          err instanceof Error
            ? err.message
            : L('admin.requests.declineFailed', '拒绝求片失败', 'Failed to decline request'),
      })
    } finally {
      setBusyId(null)
    }
  }

  const handleMarkAvailable = async (req: MediaRequest) => {
    setBusyId(req.id)
    setFeedback(null)
    try {
      const res = await api.markMediaRequestAvailable(req.id)
      await invalidateAll()
      setFeedback({
        type: 'success',
        message: L(
          'admin.requests.markAvailableSuccess',
          '已将「{{title}}」标记为已入库',
          'Marked "{{title}}" as available',
          { title: res.request.title },
        ),
      })
    } catch (err) {
      setFeedback({
        type: 'error',
        message:
          err instanceof Error
            ? err.message
            : L(
                'admin.requests.markAvailableFailed',
                '标记已入库失败',
                'Failed to mark request as available',
              ),
      })
    } finally {
      setBusyId(null)
    }
  }

  const handleDelete = async (req: MediaRequest) => {
    setBusyId(req.id)
    setFeedback(null)
    try {
      await api.deleteMediaRequest(req.id)
      await invalidateAll()
      setFeedback({
        type: 'success',
        message: L(
          'admin.requests.deleteSuccess',
          '已删除求片记录「{{title}}」',
          'Deleted request "{{title}}"',
          { title: req.title },
        ),
      })
    } catch (err) {
      setFeedback({
        type: 'error',
        message:
          err instanceof Error
            ? err.message
            : L('admin.requests.deleteFailed', '删除求片记录失败', 'Failed to delete request'),
      })
    } finally {
      setBusyId(null)
    }
  }

  const getStatusLabel = (status: MediaRequestStatus): string => {
    const found = STATUS_FILTERS.find((s) => s.value === status)
    return found ? L(found.key, found.zh, found.en) : status
  }

  const requests = data?.requests ?? []
  const total = data?.total ?? requests.length
  const totalPages = Math.max(1, Math.ceil(total / PAGE_SIZE))
  const summary = data?.summary

  const kpiCards = [
    {
      id: 'pending',
      label: L('admin.requests.kpiPending', '待审核', 'Pending'),
      value: summary?.pending ?? 0,
      accent: 'text-amber-300 border-amber-500/25 bg-amber-500/[0.06]',
    },
    {
      id: 'processing',
      label: L('admin.requests.kpiProcessing', '下载中', 'Processing'),
      value: summary?.processing ?? 0,
      accent: 'text-indigo-300 border-indigo-500/25 bg-indigo-500/[0.06]',
    },
    {
      id: 'available',
      label: L('admin.requests.kpiAvailable', '已入库', 'Available'),
      value: summary?.available ?? 0,
      accent: 'text-emerald-300 border-emerald-500/25 bg-emerald-500/[0.06]',
    },
    {
      id: 'total',
      label: L('admin.requests.kpiTotal', '总请求数', 'Total'),
      value: summary?.total ?? 0,
      accent: 'text-zinc-100 border-white/10 bg-white/[0.03]',
    },
  ]

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div>
          <h2 className="flex items-center gap-2 text-base font-semibold text-zinc-100">
            <Inbox className="h-4 w-4 text-amber-400" />
            <span>{L('admin.requests.title', '求片审批管理', 'Media Requests')}</span>
          </h2>
          <p className="mt-1 text-xs text-zinc-400">
            {L(
              'admin.requests.subtitle',
              '审核用户提交的影视求片请求，支持联动 Sonarr / Radarr 自动下载与入库状态同步。',
              'Review user media requests, dispatch to Sonarr / Radarr, and sync library availability.',
            )}
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            onClick={() => void refetch()}
            className="inline-flex items-center gap-1.5 rounded-lg border border-white/10 bg-white/[0.04] px-3 py-1.5 text-xs font-medium text-zinc-300 transition-colors hover:border-amber-400/40 hover:text-amber-300"
          >
            <RefreshCw className={`h-3.5 w-3.5 ${isFetching ? 'animate-spin' : ''}`} />
            <span>{L('requests.refresh', '刷新', 'Refresh')}</span>
          </button>
          <button
            type="button"
            disabled={syncMutation.isPending}
            onClick={() => syncMutation.mutate()}
            className="inline-flex items-center gap-1.5 rounded-lg bg-amber-500 px-3.5 py-1.5 text-xs font-semibold text-zinc-950 transition-colors hover:bg-amber-400 disabled:opacity-60"
          >
            <CheckCircle2 className={`h-3.5 w-3.5 ${syncMutation.isPending ? 'animate-spin' : ''}`} />
            <span>{L('admin.requests.syncAvailableBtn', '检测已入库', 'Sync Availability')}</span>
          </button>
        </div>
      </div>

      {/* KPI 汇总卡片 */}
      <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
        {kpiCards.map((card) => (
          <div
            key={card.id}
            data-testid={`requests-kpi-${card.id}`}
            className={`rounded-2xl border p-4 ${card.accent}`}
          >
            <p className="text-xs text-zinc-400">{card.label}</p>
            <p className="mt-1.5 text-2xl font-bold tracking-tight">{card.value}</p>
          </div>
        ))}
      </div>

      <FeedbackBanner
        message={feedback?.message}
        type={feedback?.type}
        onClose={() => setFeedback(null)}
      />

      {/* 状态筛选胶囊 */}
      <div className="flex flex-wrap items-center gap-2">
        {STATUS_FILTERS.map((f) => {
          const active = statusFilter === f.value
          return (
            <button
              key={f.value}
              type="button"
              onClick={() => {
                setStatusFilter(f.value)
                setPage(0)
              }}
              className={`rounded-full px-3 py-1 text-xs font-medium transition-colors ${
                active
                  ? 'bg-amber-500 text-zinc-950 shadow-sm'
                  : 'border border-white/10 bg-white/[0.04] text-zinc-300 hover:bg-white/10 hover:text-white'
              }`}
            >
              {L(f.key, f.zh, f.en)}
            </button>
          )
        })}
      </div>

      {/* 请求列表 */}
      {isLoading ? (
        <div className="flex h-44 items-center justify-center rounded-2xl border border-white/8 bg-white/[0.02]">
          <Loader2 className="h-6 w-6 animate-spin text-amber-400" />
        </div>
      ) : isError ? (
        <QueryErrorState
          compact
          title={L('admin.requests.loadError', '无法加载求片列表', 'Failed to load requests')}
          error={error}
          onRetry={() => void refetch()}
        />
      ) : requests.length === 0 ? (
        <div className="rounded-2xl border border-white/8 bg-white/[0.02] py-12 text-center text-xs text-zinc-500">
          {L('admin.requests.empty', '当前筛选条件下暂无求片记录', 'No media requests match this filter')}
        </div>
      ) : (
        <div className="space-y-3">
          {requests.map((req) => {
            const isBusy = busyId === req.id
            const canApprove =
              req.status === 'pending' || req.status === 'failed' || req.status === 'declined'
            const canDecline =
              req.status === 'pending' || req.status === 'approved' || req.status === 'failed'
            const canMarkAvailable = req.status !== 'available' && req.status !== 'declined'

            return (
              <div
                key={req.id}
                data-testid={`admin-request-card-${req.id}`}
                className="flex flex-col gap-4 rounded-2xl border border-white/8 bg-white/[0.03] p-4 transition-colors hover:border-white/15 lg:flex-row lg:items-center lg:justify-between"
              >
                <div className="flex min-w-0 items-start gap-3.5">
                  <div className="flex h-12 w-12 shrink-0 items-center justify-center rounded-xl border border-white/10 bg-zinc-900/90 text-amber-400">
                    {req.media_type === 'tv' ? (
                      <Tv className="h-5 w-5" />
                    ) : (
                      <Film className="h-5 w-5" />
                    )}
                  </div>
                  <div className="min-w-0 space-y-1.5">
                    <div className="flex flex-wrap items-center gap-2">
                      <h3 className="truncate text-sm font-semibold text-zinc-100">{req.title}</h3>
                      {req.year && (
                        <span className="rounded bg-white/8 px-1.5 py-0.5 text-[11px] text-zinc-300">
                          {req.year}
                        </span>
                      )}
                      <span
                        className={`inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[11px] font-semibold ${getStatusBadgeClass(req.status)}`}
                      >
                        {req.status === 'pending' && <Clock className="h-3 w-3" />}
                        {req.status === 'available' && <CheckCircle2 className="h-3 w-3" />}
                        <span>{getStatusLabel(req.status)}</span>
                      </span>
                      {req.dispatch_target && (
                        <span className="inline-flex items-center gap-1 rounded-md border border-sky-500/30 bg-sky-500/12 px-2 py-0.5 font-mono text-[11px] font-medium text-sky-300">
                          <Send className="h-3 w-3" />
                          <span>{req.dispatch_target}</span>
                        </span>
                      )}
                    </div>

                    <div className="flex flex-wrap items-center gap-2 text-[11px] text-zinc-400">
                      <span className="inline-flex items-center gap-1 text-zinc-300">
                        <User className="h-3 w-3 text-zinc-500" />
                        {req.username}
                      </span>
                      <span>
                        {req.media_type === 'tv'
                          ? L('requests.typeTv', '剧集', 'TV Series')
                          : L('requests.typeMovie', '电影', 'Movie')}
                      </span>
                      {req.tmdb_id && <span className="font-mono">TMDB:{req.tmdb_id}</span>}
                      {req.douban_id && <span className="font-mono">Douban:{req.douban_id}</span>}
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
                      <p className="text-xs text-zinc-300">
                        {L('requests.notePrefix', '备注：', 'Note: ')}
                        {req.note}
                      </p>
                    )}

                    {req.dispatch_error && (
                      <div className="flex items-start gap-1.5 rounded-lg border border-red-500/30 bg-red-500/10 px-2.5 py-1.5 text-xs text-red-300">
                        <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-red-400" />
                        <span>{req.dispatch_error}</span>
                      </div>
                    )}
                  </div>
                </div>

                <div className="flex flex-wrap items-center justify-end gap-2 shrink-0">
                  {req.status === 'available' && req.available_item_id && (
                    <Link
                      to={`/item/${encodeURIComponent(req.available_item_id)}`}
                      className="inline-flex items-center gap-1 rounded-lg border border-emerald-500/30 bg-emerald-500/12 px-2.5 py-1.5 text-xs font-medium text-emerald-300 hover:bg-emerald-500/20"
                    >
                      <ExternalLink className="h-3.5 w-3.5" />
                      <span>{L('requests.viewInLibrary', '前往观看', 'View in Library')}</span>
                    </Link>
                  )}
                  {canApprove && (
                    <button
                      type="button"
                      disabled={isBusy}
                      onClick={() => void handleApprove(req)}
                      className="inline-flex items-center gap-1 rounded-lg border border-emerald-500/30 bg-emerald-500/15 px-3 py-1.5 text-xs font-semibold text-emerald-300 transition-colors hover:bg-emerald-500/25 disabled:opacity-50"
                    >
                      <Check className="h-3.5 w-3.5" />
                      <span>{L('admin.requests.approveBtn', '批准', 'Approve')}</span>
                    </button>
                  )}
                  {canDecline && (
                    <button
                      type="button"
                      disabled={isBusy}
                      onClick={() => {
                        setDeclineTarget(req)
                        setDeclineReason('')
                      }}
                      className="inline-flex items-center gap-1 rounded-lg border border-amber-500/30 bg-amber-500/12 px-3 py-1.5 text-xs font-medium text-amber-300 transition-colors hover:bg-amber-500/20 disabled:opacity-50"
                    >
                      <X className="h-3.5 w-3.5" />
                      <span>{L('admin.requests.declineBtn', '拒绝', 'Decline')}</span>
                    </button>
                  )}
                  {canMarkAvailable && (
                    <button
                      type="button"
                      disabled={isBusy}
                      onClick={() => void handleMarkAvailable(req)}
                      className="inline-flex items-center gap-1 rounded-lg border border-sky-500/30 bg-sky-500/12 px-3 py-1.5 text-xs font-medium text-sky-300 transition-colors hover:bg-sky-500/20 disabled:opacity-50"
                    >
                      <CheckCircle2 className="h-3.5 w-3.5" />
                      <span>
                        {L('admin.requests.markAvailableBtn', '标记已入库', 'Mark Available')}
                      </span>
                    </button>
                  )}
                  <button
                    type="button"
                    disabled={isBusy}
                    onClick={() => void handleDelete(req)}
                    className="inline-flex items-center gap-1 rounded-lg border border-red-500/25 bg-red-500/10 px-2.5 py-1.5 text-xs font-medium text-red-300 transition-colors hover:bg-red-500/20 disabled:opacity-50"
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                    <span>{L('admin.requests.deleteBtn', '删除', 'Delete')}</span>
                  </button>
                </div>
              </div>
            )
          })}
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

      {/* 拒绝求片理由弹窗 */}
      <AdminModal
        open={Boolean(declineTarget)}
        title={L('admin.requests.declineModalTitle', '拒绝求片请求', 'Decline Request')}
        subtitle={declineTarget ? declineTarget.title : undefined}
        maxWidthClass="max-w-md"
        onClose={() => {
          if (!busyId) {
            setDeclineTarget(null)
            setDeclineReason('')
          }
        }}
      >
        <form onSubmit={handleConfirmDecline} className="space-y-4">
          <div>
            <label
              htmlFor="decline-reason-input"
              className="mb-1.5 block text-xs font-medium text-zinc-400"
            >
              {L('admin.requests.declineReasonLabel', '拒绝原因（可选）', 'Reason (optional)')}
            </label>
            <textarea
              id="decline-reason-input"
              rows={3}
              value={declineReason}
              onChange={(e) => setDeclineReason(e.target.value)}
              placeholder={L(
                'admin.requests.declineReasonPlaceholder',
                '例如：暂无高清片源或暂不收录该类型影片',
                'e.g. No HD release available yet',
              )}
              className="w-full rounded-xl border border-white/10 bg-black/40 p-3 text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
            />
          </div>
          <div className="flex justify-end gap-2">
            <button
              type="button"
              onClick={() => {
                setDeclineTarget(null)
                setDeclineReason('')
              }}
              className="rounded-xl border border-white/10 px-4 py-2 text-xs font-medium text-zinc-300 hover:bg-white/5"
            >
              {t('common.cancel')}
            </button>
            <button
              type="submit"
              disabled={Boolean(busyId)}
              className="inline-flex items-center gap-1.5 rounded-xl bg-amber-500 px-4 py-2 text-xs font-semibold text-zinc-950 hover:bg-amber-400 disabled:opacity-60"
            >
              {busyId && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
              <span>{L('admin.requests.confirmDeclineBtn', '确认拒绝', 'Confirm Decline')}</span>
            </button>
          </div>
        </form>
      </AdminModal>
    </div>
  )
}
