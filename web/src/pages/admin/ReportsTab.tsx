import { useMemo, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import {
  BarChart3,
  Clock,
  Cpu,
  Film,
  Loader2,
  MonitorSmartphone,
  Play,
  RefreshCw,
  Users,
  Zap,
} from 'lucide-react'
import { api } from '../../api/client'
import type { PlaybackReport } from '../../api/types'
import { QueryErrorState } from '../../components/QueryErrorState'
import { useI18n } from '../../i18n/I18nContext'

const RANGE_OPTIONS = [7, 30, 90] as const
type RangeDays = (typeof RANGE_OPTIONS)[number]

function formatWatchHours(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds <= 0) return '0.0'
  return (seconds / 3600).toFixed(1)
}

function formatWatchDuration(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds <= 0) return '0m'
  const hrs = Math.floor(seconds / 3600)
  const mins = Math.round((seconds % 3600) / 60)
  if (hrs > 0) return `${hrs}h ${mins}m`
  return `${Math.max(1, mins)}m`
}

export function ReportsTab() {
  const { t } = useI18n()
  const [days, setDays] = useState<RangeDays>(30)

  const {
    data: report,
    isLoading,
    isFetching,
    isError,
    error,
    refetch,
  } = useQuery<PlaybackReport>({
    queryKey: ['admin', 'playbackReport', days],
    queryFn: () => api.getPlaybackReport(days),
  })

  const stats = useMemo(() => {
    const normalizeBreakdown = (
      raw?: Record<string, number> | Array<{ Name: string; Count: number }>,
    ): Array<{ Name: string; Count: number }> => {
      if (!raw) return []
      if (Array.isArray(raw)) return raw.filter((item) => item.Count > 0)
      return Object.entries(raw)
        .filter(([, count]) => typeof count === 'number' && count > 0)
        .map(([Name, Count]) => ({ Name, Count }))
        .sort((a, b) => b.Count - a.Count)
    }

    const totalPlays = report?.TotalPlays ?? 0
    const totalWatchSeconds = report?.TotalDurationSeconds ?? report?.TotalWatchSeconds ?? 0
    const totalHours =
      typeof report?.TotalWatchHours === 'number'
        ? report.TotalWatchHours.toFixed(1)
        : formatWatchHours(totalWatchSeconds)

    const rawPlayMethods = normalizeBreakdown(report?.PlayMethods)
    const playMethods =
      rawPlayMethods.length > 0
        ? rawPlayMethods
        : [
            { Name: 'DirectPlay', Count: report?.DirectPlayCount ?? 0 },
            { Name: 'DirectStream', Count: report?.DirectStreamCount ?? 0 },
            { Name: 'Transcode', Count: report?.TranscodeCount ?? 0 },
          ].filter((m) => m.Count > 0)

    const directPlayCount =
      report?.DirectPlayCount ??
      playMethods.find((m) => m.Name.toLowerCase() === 'directplay')?.Count ??
      0
    const transcodeCount =
      report?.TranscodeCount ??
      playMethods.find((m) => m.Name.toLowerCase() === 'transcode')?.Count ??
      0

    const directPlayPct =
      typeof report?.DirectPlayPercent === 'number'
        ? Math.round(report.DirectPlayPercent)
        : totalPlays > 0
          ? Math.round((directPlayCount / totalPlays) * 100)
          : 0
    const transcodePct =
      typeof report?.TranscodePercent === 'number'
        ? Math.round(report.TranscodePercent)
        : totalPlays > 0
          ? Math.round((transcodeCount / totalPlays) * 100)
          : 0

    const clients = normalizeBreakdown(report?.Clients)
    const dailyPlays = report?.Daily ?? report?.DailyPlays ?? []
    const maxDailyPlays = Math.max(1, ...dailyPlays.map((d) => d.Plays))

    return {
      totalPlays,
      totalHours,
      directPlayPct,
      transcodePct,
      playMethods,
      clients,
      dailyPlays,
      maxDailyPlays,
      topUsers: report?.TopUsers ?? [],
      topItems: report?.TopItems ?? [],
    }
  }, [report])

  return (
    <div className="space-y-6" data-testid="admin-reports-tab">
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div>
          <h2 className="flex items-center gap-2 text-base font-semibold text-zinc-100">
            <BarChart3 className="h-4 w-4 text-amber-400" />
            <span>{t('admin.reports.title')}</span>
          </h2>
          <p className="mt-1 text-xs text-zinc-400">{t('admin.reports.subtitle')}</p>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <div
            className="inline-flex rounded-xl border border-white/10 bg-white/[0.03] p-1"
            role="group"
            aria-label={t('admin.reports.rangeLabel')}
          >
            {RANGE_OPTIONS.map((opt) => {
              const active = days === opt
              return (
                <button
                  key={opt}
                  type="button"
                  data-testid={`reports-range-${opt}`}
                  onClick={() => setDays(opt)}
                  className={`rounded-lg px-3 py-1.5 text-xs font-medium transition-colors ${
                    active
                      ? 'bg-amber-500 text-zinc-950 font-semibold'
                      : 'text-zinc-300 hover:bg-white/[0.06] hover:text-zinc-100'
                  }`}
                >
                  {t('admin.reports.daysOption', { days: opt })}
                </button>
              )
            })}
          </div>
          <button
            type="button"
            onClick={() => void refetch()}
            className="inline-flex items-center gap-1.5 rounded-xl border border-white/10 bg-white/[0.04] px-3 py-2 text-xs font-medium text-zinc-300 transition-colors hover:border-amber-400/40 hover:text-amber-300"
          >
            <RefreshCw className={`h-3.5 w-3.5 ${isFetching ? 'animate-spin' : ''}`} />
            <span>{t('common.refresh')}</span>
          </button>
        </div>
      </div>

      {isLoading ? (
        <div className="flex h-48 items-center justify-center rounded-2xl border border-white/8 bg-white/[0.02]">
          <Loader2 className="h-6 w-6 animate-spin text-amber-400" />
        </div>
      ) : isError ? (
        <QueryErrorState
          compact
          title={t('admin.reports.loadError')}
          error={error}
          onRetry={() => void refetch()}
        />
      ) : (
        <>
          {/* KPI Summary Cards */}
          <div className="grid gap-4 sm:grid-cols-2 xl:grid-cols-4">
            <KpiCard
              icon={<Play className="h-4 w-4 text-amber-400" />}
              label={t('admin.reports.kpiTotalPlays')}
              value={String(stats.totalPlays)}
              testId="kpi-total-plays"
            />
            <KpiCard
              icon={<Clock className="h-4 w-4 text-sky-400" />}
              label={t('admin.reports.kpiWatchHours')}
              value={`${stats.totalHours}h`}
              testId="kpi-watch-hours"
            />
            <KpiCard
              icon={<Zap className="h-4 w-4 text-emerald-400" />}
              label={t('admin.reports.kpiDirectPlay')}
              value={`${stats.directPlayPct}%`}
              testId="kpi-direct-play"
            />
            <KpiCard
              icon={<Cpu className="h-4 w-4 text-violet-400" />}
              label={t('admin.reports.kpiTranscode')}
              value={`${stats.transcodePct}%`}
              testId="kpi-transcode"
            />
          </div>

          {/* Daily Plays SVG Bar Chart */}
          <section className="rounded-2xl border border-white/8 bg-white/[0.02] p-5">
            <div className="mb-4 flex items-center justify-between gap-2">
              <h3 className="text-sm font-semibold text-zinc-100">
                {t('admin.reports.dailyPlaysTitle')}
              </h3>
              <span className="text-xs text-zinc-500">
                {t('admin.reports.daysOption', { days })}
              </span>
            </div>

            {stats.dailyPlays.length === 0 ? (
              <div className="flex h-40 items-center justify-center text-xs text-zinc-500">
                {t('admin.reports.noData')}
              </div>
            ) : (
              <div className="w-full overflow-x-auto">
                <svg
                  data-testid="daily-plays-chart"
                  viewBox={`0 0 ${Math.max(560, stats.dailyPlays.length * 24)} 190`}
                  className="h-48 w-full min-w-[420px]"
                  role="img"
                  aria-label={t('admin.reports.dailyPlaysTitle')}
                >
                  {[0, 0.25, 0.5, 0.75, 1].map((ratio) => {
                    const y = 150 - ratio * 130
                    return (
                      <line
                        key={ratio}
                        x1={0}
                        y1={y}
                        x2={Math.max(560, stats.dailyPlays.length * 24)}
                        y2={y}
                        stroke="rgba(255,255,255,0.06)"
                        strokeDasharray="3 3"
                      />
                    )
                  })}
                  {stats.dailyPlays.map((pt, idx) => {
                    const totalWidth = Math.max(560, stats.dailyPlays.length * 24)
                    const slotW = totalWidth / stats.dailyPlays.length
                    const barW = Math.max(6, Math.min(20, slotW * 0.62))
                    const barH = Math.max(2, (pt.Plays / stats.maxDailyPlays) * 130)
                    const x = idx * slotW + (slotW - barW) / 2
                    const y = 150 - barH
                    const showLabel =
                      stats.dailyPlays.length <= 10 ||
                      idx === 0 ||
                      idx === stats.dailyPlays.length - 1 ||
                      idx % Math.ceil(stats.dailyPlays.length / 7) === 0
                    const shortDate = pt.Date.length >= 10 ? pt.Date.slice(5, 10) : pt.Date
                    return (
                      <g key={pt.Date}>
                        <rect
                          x={x}
                          y={y}
                          width={barW}
                          height={barH}
                          rx={4}
                          fill="url(#amberBarGrad)"
                        >
                          <title>{`${pt.Date}: ${pt.Plays}`}</title>
                        </rect>
                        {showLabel && (
                          <text
                            x={x + barW / 2}
                            y={172}
                            textAnchor="middle"
                            fill="rgba(161,161,170,0.85)"
                            fontSize="10"
                          >
                            {shortDate}
                          </text>
                        )}
                      </g>
                    )
                  })}
                  <defs>
                    <linearGradient id="amberBarGrad" x1="0" y1="0" x2="0" y2="1">
                      <stop offset="0%" stopColor="#fbbf24" />
                      <stop offset="100%" stopColor="#d97706" />
                    </linearGradient>
                  </defs>
                </svg>
              </div>
            )}
          </section>

          {/* Top Users & Top Items Tables */}
          <div className="grid gap-6 lg:grid-cols-2">
            <section className="rounded-2xl border border-white/8 bg-white/[0.02] p-5">
              <h3 className="mb-3 flex items-center gap-2 text-sm font-semibold text-zinc-100">
                <Users className="h-4 w-4 text-amber-400" />
                <span>{t('admin.reports.topUsersTitle')}</span>
              </h3>
              {stats.topUsers.length === 0 ? (
                <p className="py-8 text-center text-xs text-zinc-500">{t('admin.reports.noData')}</p>
              ) : (
                <div className="overflow-x-auto">
                  <table className="w-full text-left text-xs">
                    <thead>
                      <tr className="border-b border-white/8 text-[11px] text-zinc-500">
                        <th className="pb-2 font-medium">{t('admin.reports.colUser')}</th>
                        <th className="pb-2 text-right font-medium">{t('admin.reports.colPlays')}</th>
                        <th className="pb-2 text-right font-medium">{t('admin.reports.colWatchTime')}</th>
                      </tr>
                    </thead>
                    <tbody className="divide-y divide-white/6">
                      {stats.topUsers.map((u) => (
                        <tr key={u.UserId} className="text-zinc-200">
                          <td className="py-2.5 font-medium">{u.UserName}</td>
                          <td className="py-2.5 text-right font-mono text-amber-300">{u.Plays}</td>
                          <td className="py-2.5 text-right font-mono text-zinc-400">
                            {formatWatchDuration(u.DurationSeconds ?? u.WatchSeconds ?? 0)}
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </section>

            <section className="rounded-2xl border border-white/8 bg-white/[0.02] p-5">
              <h3 className="mb-3 flex items-center gap-2 text-sm font-semibold text-zinc-100">
                <Film className="h-4 w-4 text-amber-400" />
                <span>{t('admin.reports.topItemsTitle')}</span>
              </h3>
              {stats.topItems.length === 0 ? (
                <p className="py-8 text-center text-xs text-zinc-500">{t('admin.reports.noData')}</p>
              ) : (
                <div className="overflow-x-auto">
                  <table className="w-full text-left text-xs">
                    <thead>
                      <tr className="border-b border-white/8 text-[11px] text-zinc-500">
                        <th className="pb-2 font-medium">{t('admin.reports.colItem')}</th>
                        <th className="pb-2 text-right font-medium">{t('admin.reports.colPlays')}</th>
                        <th className="pb-2 text-right font-medium">{t('admin.reports.colWatchTime')}</th>
                      </tr>
                    </thead>
                    <tbody className="divide-y divide-white/6">
                      {stats.topItems.map((it) => (
                        <tr key={it.ItemId} className="text-zinc-200">
                          <td className="max-w-[220px] truncate py-2.5 font-medium" title={it.ItemName}>
                            {it.ItemName}
                          </td>
                          <td className="py-2.5 text-right font-mono text-amber-300">{it.Plays}</td>
                          <td className="py-2.5 text-right font-mono text-zinc-400">
                            {formatWatchDuration(it.DurationSeconds ?? it.WatchSeconds ?? 0)}
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </section>
          </div>

          {/* PlayMethod & Client Breakdown Bars */}
          <div className="grid gap-6 lg:grid-cols-2">
            <BreakdownCard
              title={t('admin.reports.playMethodBreakdown')}
              icon={<Zap className="h-4 w-4 text-amber-400" />}
              items={stats.playMethods}
              emptyText={t('admin.reports.noData')}
            />
            <BreakdownCard
              title={t('admin.reports.clientBreakdown')}
              icon={<MonitorSmartphone className="h-4 w-4 text-amber-400" />}
              items={stats.clients}
              emptyText={t('admin.reports.noData')}
            />
          </div>
        </>
      )}
    </div>
  )
}

function KpiCard({
  icon,
  label,
  value,
  testId,
}: {
  icon: React.ReactNode
  label: string
  value: string
  testId: string
}) {
  return (
    <div
      data-testid={testId}
      className="rounded-2xl border border-white/8 bg-white/[0.03] p-4"
    >
      <div className="flex items-center justify-between gap-2">
        <span className="text-xs text-zinc-400">{label}</span>
        <span className="flex h-8 w-8 items-center justify-center rounded-xl bg-white/[0.05]">
          {icon}
        </span>
      </div>
      <p className="mt-2 font-mono text-2xl font-bold tracking-tight text-zinc-100">{value}</p>
    </div>
  )
}

function BreakdownCard({
  title,
  icon,
  items,
  emptyText,
}: {
  title: string
  icon: React.ReactNode
  items: Array<{ Name: string; Count: number }>
  emptyText: string
}) {
  const total = items.reduce((acc, item) => acc + item.Count, 0)
  return (
    <section className="rounded-2xl border border-white/8 bg-white/[0.02] p-5">
      <h3 className="mb-4 flex items-center gap-2 text-sm font-semibold text-zinc-100">
        {icon}
        <span>{title}</span>
      </h3>
      {items.length === 0 || total === 0 ? (
        <p className="py-6 text-center text-xs text-zinc-500">{emptyText}</p>
      ) : (
        <div className="space-y-3">
          {items.map((item) => {
            const pct = Math.round((item.Count / total) * 100)
            return (
              <div key={item.Name} className="space-y-1">
                <div className="flex items-center justify-between text-xs">
                  <span className="font-medium text-zinc-200">{item.Name}</span>
                  <span className="font-mono text-zinc-400">
                    {item.Count} ({pct}%)
                  </span>
                </div>
                <div className="h-2 w-full overflow-hidden rounded-full bg-white/10">
                  <div
                    className="h-full rounded-full bg-gradient-to-r from-amber-500 to-orange-400"
                    style={{ width: `${pct}%` }}
                  />
                </div>
              </div>
            )
          })}
        </div>
      )}
    </section>
  )
}
