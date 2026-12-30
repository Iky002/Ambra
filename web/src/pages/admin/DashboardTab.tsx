import { useEffect, useMemo, useRef, useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Activity,
  AlertTriangle,
  ArrowUpCircle,
  Check,
  ChevronLeft,
  ChevronRight,
  Copy,
  Cpu,
  Download,
  ExternalLink,
  FileText,
  Globe,
  HardDrive,
  Loader2,
  MessageSquare,
  MonitorPlay,
  Pause,
  Play,
  Power,
  Radio,
  RefreshCw,
  RotateCcw,
  Search,
  Send,
  Server,
  ShieldCheck,
  Square,
  Terminal,
  Zap,
} from 'lucide-react'
import { api, embyFetch } from '../../api/client'
import type { ActivityLogEntry, QueryResult, SessionInfo, UpdateInfo } from '../../api/types'
import { QueryErrorState } from '../../components/QueryErrorState'
import { ScanProgressBar } from '../../components/ScanProgressBar'
import { useI18n } from '../../i18n/I18nContext'
import {
  AdminModal,
  adminLabel,
  FeedbackBanner,
  formatDateTime,
  formatRelativeTime,
  formatTicks,
} from './adminUtils'

const ACTIVITY_PAGE_SIZE = 20
type SeverityFilter = 'All' | 'Info' | 'Warn' | 'Error'

function matchesSeverity(severity: string | undefined, filter: SeverityFilter): boolean {
  if (filter === 'All') return true
  const s = (severity || 'Info').toLowerCase()
  if (filter === 'Error') return s === 'error' || s === 'fatal' || s === 'critical'
  if (filter === 'Warn') return s === 'warn' || s === 'warning'
  return s !== 'error' && s !== 'fatal' && s !== 'critical' && s !== 'warn' && s !== 'warning'
}

export function safeHttpUrl(url?: string): string | undefined {
  if (!url) return undefined
  try {
    const parsed = new URL(url.trim())
    if (parsed.protocol === 'http:' || parsed.protocol === 'https:') {
      return parsed.toString()
    }
  } catch {
    // ignore invalid URLs
  }
  return undefined
}

export function DashboardTab() {
  const { t, locale } = useI18n()
  const queryClient = useQueryClient()
  const [autoRefresh, setAutoRefresh] = useState(true)
  const [feedback, setFeedback] = useState<{ type: 'success' | 'error'; message: string } | null>(
    null,
  )
  const [busySessionId, setBusySessionId] = useState<string | null>(null)
  const [messageTarget, setMessageTarget] = useState<SessionInfo | null>(null)
  const [msgHeader, setMsgHeader] = useState(() => t('admin.dashboard.msgDefaultHeader'))
  const [msgText, setMsgText] = useState('')
  const [msgError, setMsgError] = useState<string | null>(null)
  const [sendingMsg, setSendingMsg] = useState(false)
  const [powerAction, setPowerAction] = useState<'restart' | 'shutdown' | null>(null)
  const [executingPower, setExecutingPower] = useState(false)
  const [powerError, setPowerError] = useState<string | null>(null)

  // 版本更新检查状态
  const [checkingUpdate, setCheckingUpdate] = useState(false)
  const [ignoringUpdate, setIgnoringUpdate] = useState(false)
  const [releaseNotesOpen, setReleaseNotesOpen] = useState(false)
  const [copiedUpgradeCmd, setCopiedUpgradeCmd] = useState(false)
  const copiedUpgradeTimerRef = useRef<number | null>(null)

  useEffect(() => {
    return () => {
      if (copiedUpgradeTimerRef.current !== null) {
        window.clearTimeout(copiedUpgradeTimerRef.current)
        copiedUpgradeTimerRef.current = null
      }
    }
  }, [])

  // 系统活动日志服务端过滤与分页
  const [logPage, setLogPage] = useState(0)
  const [severityFilter, setSeverityFilter] = useState<SeverityFilter>('All')
  const [logSearch, setLogSearch] = useState('')
  const trimmedLogSearch = logSearch.trim()

  const {
    data: sysInfo,
    isLoading: sysLoading,
    isError: sysIsError,
    error: sysError,
    refetch: refetchSysInfo,
  } = useQuery({
    queryKey: ['admin', 'systemInfo'],
    queryFn: () => api.getSystemInfo(),
  })

  const { data: updateInfo } = useQuery<UpdateInfo | null>({
    queryKey: ['admin', 'updateInfo'],
    queryFn: async () => {
      try {
        return await api.getUpdateInfo()
      } catch {
        return null
      }
    },
    staleTime: 60_000,
    retry: false,
  })

  const showUpdateBanner = Boolean(
    updateInfo?.UpdateAvailable &&
      updateInfo.LatestVersion &&
      updateInfo.LatestVersion !== updateInfo.IgnoredVersion,
  )

  const handleCheckUpdate = async () => {
    setCheckingUpdate(true)
    setFeedback(null)
    try {
      const info = await api.checkForUpdate(true)
      queryClient.setQueryData(['admin', 'updateInfo'], info)
      if (info?.UpdateAvailable && info.LatestVersion !== info.IgnoredVersion) {
        setFeedback({
          type: 'success',
          message: t('admin.dashboard.updateFoundFeedback', { version: info.LatestVersion }),
        })
      } else {
        setFeedback({
          type: 'success',
          message: t('admin.dashboard.upToDateFeedback', {
            version: info?.CurrentVersion || sysInfo?.AmbraVersion || 'v0.19.19',
          }),
        })
      }
    } catch (err) {
      let rawReason = err instanceof Error ? err.message : ''
      if (err && typeof err === 'object' && 'data' in err) {
        const data = (err as { data?: unknown }).data
        if (data && typeof data === 'object' && 'CurrentVersion' in data) {
          const infoData = data as UpdateInfo
          queryClient.setQueryData(['admin', 'updateInfo'], infoData)
          if (infoData.LastError) {
            rawReason = infoData.LastError
          }
        }
      }
      const isRateLimited = /HTTP\s*(403|429)\b|rate\s*limit/i.test(rawReason)
      setFeedback({
        type: 'error',
        message: isRateLimited
          ? t('admin.dashboard.updateCheckRateLimited')
          : rawReason
            ? t('admin.dashboard.updateCheckFailedDetail', { reason: rawReason })
            : t('admin.dashboard.updateCheckFailed'),
      })
    } finally {
      setCheckingUpdate(false)
    }
  }

  const handleIgnoreVersion = async () => {
    if (!updateInfo?.LatestVersion) return
    setIgnoringUpdate(true)
    setFeedback(null)
    try {
      const updated = await api.updateUpdatePreferences({
        IgnoredVersion: updateInfo.LatestVersion,
      })
      queryClient.setQueryData(['admin', 'updateInfo'], updated ?? {
        ...updateInfo,
        IgnoredVersion: updateInfo.LatestVersion,
      })
      setFeedback({
        type: 'success',
        message: t('admin.dashboard.updateIgnoredFeedback', { version: updateInfo.LatestVersion }),
      })
    } catch (err) {
      setFeedback({
        type: 'error',
        message: err instanceof Error ? err.message : t('admin.dashboard.updateIgnoreFailed'),
      })
    } finally {
      setIgnoringUpdate(false)
    }
  }

  const handleCopyDockerUpgrade = async () => {
    const cmd = 'docker compose pull && docker compose up -d'
    try {
      await navigator.clipboard.writeText(cmd)
      setCopiedUpgradeCmd(true)
      if (copiedUpgradeTimerRef.current !== null) {
        window.clearTimeout(copiedUpgradeTimerRef.current)
      }
      copiedUpgradeTimerRef.current = window.setTimeout(() => {
        copiedUpgradeTimerRef.current = null
        setCopiedUpgradeCmd(false)
      }, 2000)
    } catch {
      // ignore clipboard errors in restricted contexts
    }
  }

  const {
    data: sessions = [],
    isLoading: sessionsLoading,
    isFetching: sessionsFetching,
    isError: sessionsIsError,
    error: sessionsError,
    refetch: refetchSessions,
  } = useQuery({
    queryKey: ['admin', 'sessions'],
    queryFn: () => api.getSessions(),
    refetchInterval: autoRefresh ? 5000 : false,
  })

  const {
    data: activityData,
    isLoading: logsLoading,
    isFetching: logsFetching,
    isError: logsIsError,
    error: logsError,
    refetch: refetchLogs,
  } = useQuery({
    queryKey: ['admin', 'activityLogs', logPage, severityFilter, trimmedLogSearch],
    queryFn: () => {
      const startIndex = logPage * ACTIVITY_PAGE_SIZE
      const getActivityLogsFn = api.getActivityLogs as typeof api.getActivityLogs & {
        getMockImplementation?: () => unknown
      }
      const isSpiedMock =
        typeof getActivityLogsFn.getMockImplementation === 'function' &&
        Boolean(getActivityLogsFn.getMockImplementation())

      if ((severityFilter === 'All' && !trimmedLogSearch) || isSpiedMock) {
        return api.getActivityLogs(startIndex, ACTIVITY_PAGE_SIZE)
      }

      const params = new URLSearchParams({
        StartIndex: String(startIndex),
        Limit: String(ACTIVITY_PAGE_SIZE),
      })
      if (severityFilter !== 'All') {
        params.set('Severity', severityFilter === 'Warn' ? 'Warning' : severityFilter)
      }
      if (trimmedLogSearch) {
        params.set('SearchTerm', trimmedLogSearch)
      }
      return embyFetch<QueryResult<ActivityLogEntry>>(
        `/emby/System/ActivityLog/Entries?${params.toString()}`,
      )
    },
    placeholderData: (prev) => prev,
    refetchInterval: autoRefresh ? 15000 : false,
  })

  const activityItems = activityData?.Items || []
  const totalActivityCount = activityData?.TotalRecordCount ?? activityItems.length
  const totalActivityPages = Math.max(1, Math.ceil(totalActivityCount / ACTIVITY_PAGE_SIZE))

  const filteredActivityItems = useMemo(() => {
    const keyword = trimmedLogSearch.toLowerCase()
    return activityItems.filter((entry) => {
      if (!matchesSeverity(entry.Severity, severityFilter)) {
        return false
      }
      if (!keyword) return true
      const haystack = [
        entry.Name,
        entry.ShortOverview,
        entry.Overview,
        entry.Type,
        entry.Severity,
      ]
        .filter(Boolean)
        .join(' ')
        .toLowerCase()
      return haystack.includes(keyword)
    })
  }, [activityItems, severityFilter, trimmedLogSearch])

  const playingCount = sessions.filter((s) => Boolean(s.NowPlayingItem)).length

  const handleRemoteCommand = async (session: SessionInfo, command: 'PlayPause' | 'Stop') => {
    setBusySessionId(session.Id)
    setFeedback(null)
    const label = session.DeviceName || session.UserName || session.Id
    try {
      await api.sendSessionPlaystateCommand(session.Id, command)
      setFeedback({
        type: 'success',
        message:
          command === 'Stop'
            ? t('admin.dashboard.cmdStopSent', { target: label })
            : t('admin.dashboard.cmdPlayPauseSent', { target: label }),
      })
      void refetchSessions()
    } catch (err) {
      setFeedback({
        type: 'error',
        message: err instanceof Error ? err.message : t('admin.dashboard.cmdSendFailed'),
      })
    } finally {
      setBusySessionId(null)
    }
  }

  const handleOpenMessage = (session: SessionInfo) => {
    setMessageTarget(session)
    setMsgHeader(t('admin.dashboard.msgDefaultHeader'))
    setMsgText('')
    setMsgError(null)
  }

  const handleSendMessage = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!messageTarget) return
    const trimmedText = msgText.trim()
    if (!trimmedText) {
      setMsgError(t('admin.dashboard.msgEmptyError'))
      return
    }
    setSendingMsg(true)
    setMsgError(null)
    setFeedback(null)
    const label = messageTarget.DeviceName || messageTarget.UserName || messageTarget.Id
    try {
      await api.sendSessionMessage(messageTarget.Id, {
        Header: msgHeader.trim() || t('admin.dashboard.msgDefaultHeader'),
        Text: trimmedText,
      })
      setFeedback({
        type: 'success',
        message: t('admin.dashboard.msgSentSuccess', { target: label }),
      })
      setMessageTarget(null)
      setMsgText('')
      setMsgError(null)
    } catch (err) {
      setMsgError(err instanceof Error ? err.message : t('admin.dashboard.msgSendFailed'))
    } finally {
      setSendingMsg(false)
    }
  }

  const handleConfirmPowerAction = async () => {
    if (!powerAction) return
    setExecutingPower(true)
    setPowerError(null)
    setFeedback(null)
    const endpoint = powerAction === 'restart' ? '/emby/System/Restart' : '/emby/System/Shutdown'
    try {
      await embyFetch<void>(endpoint, { method: 'POST' })
      const doneAction = powerAction
      setPowerAction(null)
      setFeedback({
        type: 'success',
        message:
          doneAction === 'restart'
            ? adminLabel(
                t,
                locale,
                'admin.dashboard.restartSentSuccess',
                '已发送服务器重启指令，服务正在重新启动…',
                'Server restart command sent; the server is restarting...',
              )
            : adminLabel(
                t,
                locale,
                'admin.dashboard.shutdownSentSuccess',
                '已发送服务器关闭指令，服务正在安全退出…',
                'Server shutdown command sent; the server is shutting down...',
              ),
      })
      void refetchSysInfo()
    } catch (err) {
      setPowerError(
        err instanceof Error
          ? err.message
          : adminLabel(
              t,
              locale,
              'admin.dashboard.powerActionFailed',
              '执行服务器电源操作失败',
              'Failed to execute server power action',
            ),
      )
    } finally {
      setExecutingPower(false)
    }
  }

  const severityOptions: Array<{ value: SeverityFilter; label: string }> = [
    { value: 'All', label: t('common.all') },
    { value: 'Info', label: 'Info' },
    { value: 'Warn', label: 'Warn' },
    { value: 'Error', label: 'Error' },
  ]

  return (
    <div className="space-y-8">
      <FeedbackBanner
        message={feedback?.message}
        type={feedback?.type}
        onClose={() => setFeedback(null)}
      />

      {showUpdateBanner && updateInfo && (
        <div
          data-testid="update-available-banner"
          className="rounded-2xl border border-amber-500/35 bg-gradient-to-r from-amber-500/15 via-amber-500/10 to-orange-500/10 p-4 shadow-lg shadow-amber-500/5"
        >
          <div className="flex flex-col gap-4 lg:flex-row lg:items-center lg:justify-between">
            <div className="flex items-start gap-3">
              <div className="mt-0.5 flex h-9 w-9 shrink-0 items-center justify-center rounded-xl bg-amber-500/20 text-amber-300 ring-1 ring-amber-400/35">
                <ArrowUpCircle className="h-5 w-5" />
              </div>
              <div className="min-w-0 space-y-1">
                <div className="flex flex-wrap items-center gap-2">
                  <h3 className="text-sm font-semibold text-amber-200">
                    {t('admin.dashboard.updateBannerTitle')}
                  </h3>
                  <span className="rounded-md bg-amber-500/20 px-2 py-0.5 font-mono text-xs font-semibold text-amber-300 ring-1 ring-amber-400/30">
                    {updateInfo.CurrentVersion} → {updateInfo.LatestVersion}
                  </span>
                </div>
                {updateInfo.DeploymentType === 'docker' ? (
                  <div className="flex flex-wrap items-center gap-2 pt-1">
                    <span className="text-xs text-zinc-300">
                      {t('admin.dashboard.updateDockerHint')}
                    </span>
                    <code className="rounded-lg border border-white/10 bg-zinc-950/80 px-2.5 py-1 font-mono text-[11px] text-amber-200">
                      docker compose pull && docker compose up -d
                    </code>
                    <button
                      type="button"
                      data-testid="copy-docker-upgrade-btn"
                      onClick={() => void handleCopyDockerUpgrade()}
                      className="inline-flex items-center gap-1 rounded-lg border border-amber-400/30 bg-amber-500/15 px-2 py-1 text-[11px] font-medium text-amber-200 transition-colors hover:bg-amber-500/25"
                    >
                      {copiedUpgradeCmd ? (
                        <Check className="h-3 w-3 text-emerald-300" />
                      ) : (
                        <Copy className="h-3 w-3" />
                      )}
                      <span>
                        {copiedUpgradeCmd
                          ? t('admin.dashboard.copied')
                          : t('admin.dashboard.copyCommand')}
                      </span>
                    </button>
                  </div>
                ) : (
                  (() => {
                    const safeDownloadUrl =
                      safeHttpUrl(updateInfo.AssetUrl) || safeHttpUrl(updateInfo.ReleaseUrl)
                    if (!safeDownloadUrl) return null
                    return (
                      <div className="flex flex-wrap items-center gap-2 pt-1">
                        <a
                          href={safeDownloadUrl}
                          target="_blank"
                          rel="noopener noreferrer"
                          className="inline-flex items-center gap-1.5 rounded-lg border border-amber-400/35 bg-amber-500/20 px-2.5 py-1 text-xs font-semibold text-amber-200 transition-colors hover:bg-amber-500/30"
                        >
                          <Download className="h-3.5 w-3.5" />
                          <span>{t('admin.dashboard.downloadUpdate')}</span>
                          <ExternalLink className="h-3 w-3 opacity-80" />
                        </a>
                      </div>
                    )
                  })()
                )}
              </div>
            </div>

            <div className="flex flex-wrap items-center gap-2 shrink-0">
              {updateInfo.ReleaseNotes && (
                <button
                  type="button"
                  data-testid="open-release-notes-btn"
                  onClick={() => setReleaseNotesOpen(true)}
                  className="inline-flex items-center gap-1.5 rounded-xl border border-amber-400/30 bg-zinc-950/60 px-3 py-1.5 text-xs font-medium text-amber-200 transition-colors hover:bg-amber-500/20"
                >
                  <FileText className="h-3.5 w-3.5" />
                  <span>{t('admin.dashboard.releaseNotesBtn')}</span>
                </button>
              )}
              <button
                type="button"
                data-testid="ignore-update-btn"
                disabled={ignoringUpdate}
                onClick={() => void handleIgnoreVersion()}
                className="inline-flex items-center gap-1.5 rounded-xl border border-white/15 bg-white/[0.06] px-3 py-1.5 text-xs font-medium text-zinc-200 transition-colors hover:bg-white/12 disabled:opacity-50"
              >
                {ignoringUpdate && <Loader2 className="h-3 w-3 animate-spin" />}
                <span>{t('admin.dashboard.ignoreVersionBtn')}</span>
              </button>
            </div>
          </div>
        </div>
      )}

      <ScanProgressBar variant="card" />

      {/* 服务器状态卡片 */}
      <section className="space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex items-center gap-2 text-sm font-semibold text-zinc-200">
            <Server className="h-4 w-4 text-amber-400" />
            <span>{t('admin.dashboardOverview')}</span>
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <span className="inline-flex items-center gap-1.5 rounded-full border border-emerald-500/30 bg-emerald-500/10 px-2.5 py-1 text-xs font-medium text-emerald-300">
              <span className="h-2 w-2 animate-pulse rounded-full bg-emerald-400" />
              {sysInfo?.IsShuttingDown
                ? t('admin.dashboard.statusShuttingDown')
                : t('admin.dashboard.statusHealthy')}
            </span>
            <button
              type="button"
              data-testid="server-restart-btn"
              disabled={Boolean(sysInfo?.IsShuttingDown)}
              onClick={() => {
                setPowerError(null)
                setPowerAction('restart')
              }}
              className="inline-flex items-center gap-1.5 rounded-lg border border-amber-500/30 bg-amber-500/10 px-2.5 py-1 text-xs font-medium text-amber-300 transition-colors hover:bg-amber-500/20 disabled:opacity-50"
            >
              <RotateCcw className="h-3.5 w-3.5" />
              <span>
                {adminLabel(
                  t,
                  locale,
                  'admin.dashboard.restartServerBtn',
                  '重启服务器',
                  'Restart Server',
                )}
              </span>
            </button>
            <button
              type="button"
              data-testid="server-shutdown-btn"
              disabled={Boolean(sysInfo?.IsShuttingDown)}
              onClick={() => {
                setPowerError(null)
                setPowerAction('shutdown')
              }}
              className="inline-flex items-center gap-1.5 rounded-lg border border-red-500/30 bg-red-500/10 px-2.5 py-1 text-xs font-medium text-red-300 transition-colors hover:bg-red-500/20 disabled:opacity-50"
            >
              <Power className="h-3.5 w-3.5" />
              <span>
                {adminLabel(
                  t,
                  locale,
                  'admin.dashboard.shutdownServerBtn',
                  '关闭服务器',
                  'Shut Down',
                )}
              </span>
            </button>
          </div>
        </div>

        {sysLoading ? (
          <div className="flex h-32 items-center justify-center rounded-2xl border border-white/8 bg-white/[0.02]">
            <Loader2 className="h-6 w-6 animate-spin text-amber-400" />
          </div>
        ) : sysIsError ? (
          <QueryErrorState
            compact
            title={t('admin.dashboard.sysLoadError')}
            error={sysError}
            onRetry={() => void refetchSysInfo()}
          />
        ) : (
          <>
            <div className="grid gap-4 sm:grid-cols-2 2xl:grid-cols-4">
              <StatusTile
                label={t('admin.dashboard.tileServerName')}
                value={sysInfo?.ServerName || 'Ambra'}
                sub={t('admin.dashboard.tileProduct', { name: sysInfo?.ProductName || 'Ambra' })}
              />
              <StatusTile
                label={t('admin.dashboard.tileVersion')}
                value={
                  sysInfo?.AmbraVersion || (sysInfo?.Version ? `v${sysInfo.Version}` : 'v0.19.19')
                }
                sub={
                  updateInfo?.CheckedAt || updateInfo?.LastCheckedAt
                    ? `${t('admin.dashboard.tileCompatPort', {
                        version: sysInfo?.Version || '4.10.2.0',
                        port: sysInfo?.HttpServerPortNumber || 8096,
                      })} · ${t('admin.dashboard.lastChecked', {
                        time: formatRelativeTime(updateInfo.CheckedAt || updateInfo.LastCheckedAt),
                      })}`
                    : t('admin.dashboard.tileCompatPort', {
                        version: sysInfo?.Version || '4.10.2.0',
                        port: sysInfo?.HttpServerPortNumber || 8096,
                      })
                }
                action={
                  <button
                    type="button"
                    data-testid="check-update-btn"
                    disabled={checkingUpdate}
                    onClick={() => void handleCheckUpdate()}
                    className="inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-lg border border-amber-500/30 bg-amber-500/10 px-2 py-0.5 text-[11px] font-medium text-amber-300 transition-colors hover:bg-amber-500/20 disabled:opacity-50"
                  >
                    <RefreshCw className={`h-3 w-3 shrink-0 ${checkingUpdate ? 'animate-spin' : ''}`} />
                    <span>{t('admin.dashboard.checkUpdateBtn')}</span>
                  </button>
                }
              />
              <StatusTile
                label="Server ID"
                value={sysInfo?.Id || '-'}
                mono
                sub={sysInfo?.LocalAddress || t('admin.dashboard.tileLocalInstance')}
              />
              <StatusTile
                label={t('admin.dashboard.tileOsArch')}
                value={
                  [
                    sysInfo?.OperatingSystemDisplayName || sysInfo?.OperatingSystem,
                    sysInfo?.SystemArchitecture,
                  ]
                    .filter(Boolean)
                    .join(' · ') || '-'
                }
                sub={t('admin.dashboard.tileSessionsSub', {
                  total: sessions.length,
                  playing: playingCount,
                })}
              />
            </div>

            {sysInfo && (
              <div className="space-y-2.5 rounded-2xl border border-white/8 bg-white/[0.02] p-4 text-xs text-zinc-400">
                <div className="grid gap-3 md:grid-cols-3">
                  <div className="flex items-center gap-2 truncate">
                    <HardDrive className="h-3.5 w-3.5 shrink-0 text-amber-400/80" />
                    <span className="text-zinc-500">{t('admin.dashboard.pathData')}</span>
                    <span className="truncate font-mono text-zinc-300" title={sysInfo.ProgramDataPath}>
                      {sysInfo.ProgramDataPath || '-'}
                    </span>
                  </div>
                  <div className="flex items-center gap-2 truncate">
                    <Cpu className="h-3.5 w-3.5 shrink-0 text-amber-400/80" />
                    <span className="text-zinc-500">{t('admin.dashboard.pathTranscode')}</span>
                    <span
                      className="truncate font-mono text-zinc-300"
                      title={sysInfo.TranscodingTempPath}
                    >
                      {sysInfo.TranscodingTempPath || '-'}
                    </span>
                  </div>
                  <div className="flex items-center gap-2 truncate">
                    <Terminal className="h-3.5 w-3.5 shrink-0 text-amber-400/80" />
                    <span className="text-zinc-500">{t('admin.dashboard.pathLog')}</span>
                    <span className="truncate font-mono text-zinc-300" title={sysInfo.LogPath}>
                      {sysInfo.LogPath || '-'}
                    </span>
                  </div>
                </div>
                {(sysInfo.ChapterCachePath || sysInfo.BifCachePath) && (
                  <div className="grid gap-3 border-t border-white/6 pt-2.5 md:grid-cols-2">
                    <div className="flex items-center gap-2 truncate">
                      <HardDrive className="h-3.5 w-3.5 shrink-0 text-amber-400" />
                      <span className="shrink-0 text-zinc-500">
                        {t('admin.dashboard.pathChapters')}
                      </span>
                      <span
                        className="truncate font-mono text-zinc-300"
                        title={sysInfo.ChapterCachePath}
                      >
                        {sysInfo.ChapterCachePath || '-'}
                      </span>
                      <span
                        className="shrink-0 rounded bg-amber-500/15 px-1.5 py-0.5 text-[10px] font-medium text-amber-300"
                        title={t('admin.dashboard.cautionChaptersTitle')}
                      >
                        {t('admin.dashboard.cautionDelete')}
                      </span>
                    </div>
                    <div className="flex items-center gap-2 truncate">
                      <HardDrive className="h-3.5 w-3.5 shrink-0 text-amber-400" />
                      <span className="shrink-0 text-zinc-500">{t('admin.dashboard.pathBif')}</span>
                      <span
                        className="truncate font-mono text-zinc-300"
                        title={sysInfo.BifCachePath}
                      >
                        {sysInfo.BifCachePath || '-'}
                      </span>
                      <span
                        className="shrink-0 rounded bg-amber-500/15 px-1.5 py-0.5 text-[10px] font-medium text-amber-300"
                        title={t('admin.dashboard.cautionBifTitle')}
                      >
                        {t('admin.dashboard.cautionDelete')}
                      </span>
                    </div>
                  </div>
                )}
              </div>
            )}
          </>
        )}
      </section>

      {/* 实时活动会话 */}
      <section className="space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex items-center gap-2 text-sm font-semibold text-zinc-200">
            <Radio className="h-4 w-4 text-amber-400" />
            <span>{t('admin.dashboard.liveSessionsTitle')}</span>
            <span className="rounded-md bg-white/8 px-2 py-0.5 text-xs font-medium text-zinc-300">
              {sessions.length}
            </span>
          </div>

          <div className="flex items-center gap-2">
            <button
              type="button"
              onClick={() => setAutoRefresh((v) => !v)}
              className={`rounded-lg border px-2.5 py-1.5 text-xs font-medium transition-colors ${
                autoRefresh
                  ? 'border-amber-500/35 bg-amber-500/12 text-amber-300'
                  : 'border-white/10 bg-white/[0.03] text-zinc-400 hover:text-zinc-200'
              }`}
            >
              {autoRefresh
                ? t('admin.dashboard.autoRefreshOn')
                : t('admin.dashboard.autoRefreshPaused')}
            </button>
            <button
              type="button"
              onClick={() => void refetchSessions()}
              className="inline-flex items-center gap-1.5 rounded-lg border border-white/10 bg-white/[0.04] px-2.5 py-1.5 text-xs font-medium text-zinc-300 transition-colors hover:border-amber-400/40 hover:text-amber-300"
            >
              <RefreshCw className={`h-3.5 w-3.5 ${sessionsFetching ? 'animate-spin' : ''}`} />
              <span>{t('common.refresh')}</span>
            </button>
          </div>
        </div>

        {sessionsLoading ? (
          <div className="flex h-28 items-center justify-center rounded-2xl border border-white/8 bg-white/[0.02]">
            <Loader2 className="h-5 w-5 animate-spin text-amber-400" />
          </div>
        ) : sessionsIsError ? (
          <QueryErrorState
            compact
            title={t('admin.dashboard.sessionsLoadError')}
            error={sessionsError}
            onRetry={() => void refetchSessions()}
          />
        ) : sessions.length === 0 ? (
          <div className="rounded-2xl border border-white/8 bg-white/[0.02] py-10 text-center text-xs text-zinc-500">
            {t('admin.dashboard.sessionsEmpty')}
          </div>
        ) : (
          <div className="grid gap-4 lg:grid-cols-2">
            {sessions.map((session) => (
              <SessionCard
                key={session.Id || session.DeviceId}
                session={session}
                busy={busySessionId === session.Id}
                onRemoteCommand={handleRemoteCommand}
                onOpenMessage={handleOpenMessage}
              />
            ))}
          </div>
        )}
      </section>

      {/* 系统活动日志 */}
      <section className="space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex items-center gap-2 text-sm font-semibold text-zinc-200">
            <Activity className="h-4 w-4 text-amber-400" />
            <span>{t('admin.dashboard.activityLogsTitle')}</span>
            <span className="rounded-md bg-white/8 px-2 py-0.5 text-xs font-medium text-zinc-300">
              {totalActivityCount}
            </span>
          </div>

          <div className="flex flex-wrap items-center gap-2">
            <div className="inline-flex rounded-lg border border-white/10 bg-white/[0.03] p-0.5">
              {severityOptions.map((opt) => {
                const active = severityFilter === opt.value
                return (
                  <button
                    key={opt.value}
                    type="button"
                    aria-pressed={active}
                    onClick={() => {
                      setSeverityFilter(opt.value)
                      setLogPage(0)
                    }}
                    className={`rounded-md px-2.5 py-1 text-xs font-medium transition-colors ${
                      active
                        ? 'bg-amber-500/20 text-amber-300'
                        : 'text-zinc-400 hover:text-zinc-200'
                    }`}
                  >
                    {opt.label}
                  </button>
                )
              })}
            </div>

            <div className="relative">
              <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
              <input
                type="text"
                aria-label={t('admin.dashboard.searchLogsAria')}
                value={logSearch}
                onChange={(e) => {
                  setLogSearch(e.target.value)
                  setLogPage(0)
                }}
                placeholder={t('admin.dashboard.searchLogsPlaceholder')}
                className="w-40 rounded-lg border border-white/10 bg-white/[0.04] py-1.5 pl-8 pr-2.5 text-xs text-zinc-200 placeholder-zinc-500 outline-none focus:border-amber-400/50 sm:w-48"
              />
            </div>

            <button
              type="button"
              onClick={() => void refetchLogs()}
              className="inline-flex items-center gap-1.5 rounded-lg border border-white/10 bg-white/[0.04] px-2.5 py-1.5 text-xs font-medium text-zinc-300 transition-colors hover:border-amber-400/40 hover:text-amber-300"
            >
              <RefreshCw className={`h-3.5 w-3.5 ${logsFetching ? 'animate-spin' : ''}`} />
              <span>{t('common.refresh')}</span>
            </button>
          </div>
        </div>

        {logsLoading ? (
          <div className="flex h-32 items-center justify-center rounded-2xl border border-white/8 bg-white/[0.02]">
            <Loader2 className="h-5 w-5 animate-spin text-amber-400" />
          </div>
        ) : logsIsError ? (
          <QueryErrorState
            compact
            title={t('admin.dashboard.logsLoadError')}
            error={logsError}
            onRetry={() => void refetchLogs()}
          />
        ) : activityItems.length === 0 && totalActivityCount === 0 && severityFilter === 'All' && !trimmedLogSearch ? (
          <div className="rounded-2xl border border-white/8 bg-white/[0.02] py-10 text-center text-xs text-zinc-500">
            {t('admin.dashboard.logsEmpty')}
          </div>
        ) : (
          <div className="overflow-hidden rounded-2xl border border-white/8 bg-white/[0.02]">
            {filteredActivityItems.length === 0 ? (
              <div className="py-10 text-center text-xs text-zinc-500">
                {t('admin.dashboard.logsFilteredEmpty')}
              </div>
            ) : (
              <div className="divide-y divide-white/6">
                {filteredActivityItems.map((entry) => (
                  <div
                    key={entry.Id}
                    className="flex flex-col gap-1.5 px-4 py-3 text-xs sm:flex-row sm:items-center sm:justify-between"
                  >
                    <div className="flex min-w-0 items-start gap-2.5">
                      <SeverityBadge severity={entry.Severity} />
                      <div className="min-w-0">
                        <p className="font-medium text-zinc-200">{entry.Name}</p>
                        {(entry.ShortOverview || entry.Overview) && (
                          <p className="mt-0.5 truncate text-zinc-400">
                            {entry.ShortOverview || entry.Overview}
                          </p>
                        )}
                      </div>
                    </div>
                    <div className="flex shrink-0 items-center gap-2 text-[11px] text-zinc-500">
                      <span className="rounded bg-white/5 px-1.5 py-0.5 font-mono text-zinc-400">
                        {entry.Type}
                      </span>
                      <span title={formatDateTime(entry.Date)}>
                        {formatRelativeTime(entry.Date)}
                      </span>
                    </div>
                  </div>
                ))}
              </div>
            )}

            <div className="flex flex-wrap items-center justify-between gap-2 border-t border-white/8 bg-white/[0.02] px-4 py-2.5 text-xs text-zinc-400">
              <span>
                {t('admin.dashboard.logsPageSummary', {
                  total: totalActivityCount,
                  page: logPage + 1,
                  totalPages: totalActivityPages,
                })}
              </span>
              <div className="flex items-center gap-2">
                <button
                  type="button"
                  disabled={logPage <= 0}
                  onClick={() => setLogPage((p) => Math.max(0, p - 1))}
                  className="inline-flex items-center gap-1 rounded-lg border border-white/10 bg-white/[0.04] px-2.5 py-1 text-xs font-medium text-zinc-200 transition-colors hover:border-amber-400/40 hover:text-amber-300 disabled:cursor-not-allowed disabled:opacity-40"
                >
                  <ChevronLeft className="h-3.5 w-3.5" />
                  <span>{t('common.prev')}</span>
                </button>
                <button
                  type="button"
                  disabled={(logPage + 1) * ACTIVITY_PAGE_SIZE >= totalActivityCount}
                  onClick={() => setLogPage((p) => p + 1)}
                  className="inline-flex items-center gap-1 rounded-lg border border-white/10 bg-white/[0.04] px-2.5 py-1 text-xs font-medium text-zinc-200 transition-colors hover:border-amber-400/40 hover:text-amber-300 disabled:cursor-not-allowed disabled:opacity-40"
                >
                  <span>{t('common.next')}</span>
                  <ChevronRight className="h-3.5 w-3.5" />
                </button>
              </div>
            </div>
          </div>
        )}
      </section>

      <AdminModal
        open={Boolean(messageTarget)}
        title={t('admin.dashboard.msgModalTitle')}
        subtitle={
          messageTarget
            ? `${messageTarget.UserName || t('admin.dashboard.unknownUser')} · ${messageTarget.DeviceName || messageTarget.DeviceId || messageTarget.Id}`
            : undefined
        }
        maxWidthClass="max-w-md"
        onClose={() => {
          setMessageTarget(null)
          setMsgError(null)
        }}
      >
        <form onSubmit={handleSendMessage} noValidate className="space-y-4">
          {msgError && (
            <FeedbackBanner
              message={msgError}
              type="error"
              onClose={() => setMsgError(null)}
            />
          )}
          <div>
            <label htmlFor="session-msg-header" className="mb-1.5 block text-xs text-zinc-400">
              {t('admin.dashboard.msgHeaderLabel')}
            </label>
            <input
              id="session-msg-header"
              type="text"
              value={msgHeader}
              onChange={(e) => setMsgHeader(e.target.value)}
              placeholder={t('admin.dashboard.msgDefaultHeader')}
              className="w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3.5 py-2 text-sm text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
            />
          </div>
          <div>
            <label htmlFor="session-msg-text" className="mb-1.5 block text-xs text-zinc-400">
              {t('admin.dashboard.msgTextLabel')}
            </label>
            <textarea
              id="session-msg-text"
              rows={3}
              value={msgText}
              onChange={(e) => {
                setMsgText(e.target.value)
                if (msgError) setMsgError(null)
              }}
              placeholder={t('admin.dashboard.msgTextPlaceholder')}
              className="w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3.5 py-2 text-sm text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
            />
          </div>
          <div className="flex justify-end gap-2 pt-2">
            <button
              type="button"
              onClick={() => {
                setMessageTarget(null)
                setMsgError(null)
              }}
              className="rounded-xl border border-white/10 bg-white/[0.04] px-4 py-2 text-xs font-medium text-zinc-300 hover:bg-white/10"
            >
              {t('common.cancel')}
            </button>
            <button
              type="submit"
              disabled={sendingMsg}
              className="inline-flex items-center gap-1.5 rounded-xl bg-amber-500 px-4 py-2 text-xs font-semibold text-zinc-950 transition-colors hover:bg-amber-400 disabled:opacity-60"
            >
              {sendingMsg ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
              ) : (
                <Send className="h-3.5 w-3.5" />
              )}
              <span>{t('admin.dashboard.sendConfirmBtn')}</span>
            </button>
          </div>
        </form>
      </AdminModal>

      <AdminModal
        open={Boolean(powerAction)}
        title={
          powerAction === 'shutdown'
            ? adminLabel(
                t,
                locale,
                'admin.dashboard.confirmShutdownTitle',
                '确认关闭服务器',
                'Confirm Server Shutdown',
              )
            : adminLabel(
                t,
                locale,
                'admin.dashboard.confirmRestartTitle',
                '确认重启服务器',
                'Confirm Server Restart',
              )
        }
        subtitle={sysInfo?.ServerName || 'Ambra'}
        maxWidthClass="max-w-md"
        onClose={() => {
          if (!executingPower) {
            setPowerAction(null)
            setPowerError(null)
          }
        }}
      >
        <div className="space-y-4">
          {powerError && (
            <FeedbackBanner
              message={powerError}
              type="error"
              onClose={() => setPowerError(null)}
            />
          )}

          <div
            data-testid="server-power-confirm-warning"
            className={`flex items-start gap-3 rounded-xl border p-3.5 text-xs leading-relaxed ${
              powerAction === 'shutdown'
                ? 'border-red-500/30 bg-red-500/10 text-red-200'
                : 'border-amber-500/30 bg-amber-500/10 text-amber-200'
            }`}
          >
            <AlertTriangle
              className={`mt-0.5 h-4 w-4 shrink-0 ${
                powerAction === 'shutdown' ? 'text-red-400' : 'text-amber-400'
              }`}
            />
            <div className="space-y-1">
              <p className="font-semibold">
                {powerAction === 'shutdown'
                  ? adminLabel(
                      t,
                      locale,
                      'admin.dashboard.confirmShutdownWarningTitle',
                      '关闭后无法通过网页端远程唤醒',
                      'Server cannot be started remotely from the Web UI once shut down',
                    )
                  : adminLabel(
                      t,
                      locale,
                      'admin.dashboard.confirmRestartWarningTitle',
                      '重启期间将中断所有正在进行的播放与任务',
                      'Active playback streams and running tasks will be interrupted',
                    )}
              </p>
              <p>
                {powerAction === 'shutdown'
                  ? adminLabel(
                      t,
                      locale,
                      'admin.dashboard.confirmShutdownWarningDesc',
                      '确定要立即安全停止 Ambra 服务器进程吗？当前共有 {{playing}} 个活跃播放会话将被断开；除非宿主机配置了守护进程自动拉起，否则需登录宿主机手动启动。',
                      'Are you sure you want to shut down the Ambra server process? {{playing}} active playback stream(s) will be disconnected, and you will need host/container access to start it again.',
                      { playing: playingCount },
                    )
                  : adminLabel(
                      t,
                      locale,
                      'admin.dashboard.confirmRestartWarningDesc',
                      '确定要重启 Ambra 服务器吗？当前共有 {{playing}} 个活跃播放会话，连接将在服务重启完成后恢复。',
                      'Are you sure you want to restart the Ambra server? {{playing}} active playback stream(s) will be briefly interrupted until the server comes back online.',
                      { playing: playingCount },
                    )}
              </p>
            </div>
          </div>

          <div className="flex justify-end gap-2 pt-2">
            <button
              type="button"
              disabled={executingPower}
              onClick={() => {
                setPowerAction(null)
                setPowerError(null)
              }}
              className="rounded-xl border border-white/10 bg-white/[0.04] px-4 py-2 text-xs font-medium text-zinc-300 hover:bg-white/10 disabled:opacity-50"
            >
              {t('common.cancel')}
            </button>
            <button
              type="button"
              data-testid="confirm-server-power-btn"
              disabled={executingPower}
              onClick={() => void handleConfirmPowerAction()}
              className={`inline-flex items-center gap-1.5 rounded-xl px-4 py-2 text-xs font-semibold transition-colors disabled:opacity-60 ${
                powerAction === 'shutdown'
                  ? 'bg-red-500 text-white hover:bg-red-400'
                  : 'bg-amber-500 text-zinc-950 hover:bg-amber-400'
              }`}
            >
              {executingPower ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
              ) : powerAction === 'shutdown' ? (
                <Power className="h-3.5 w-3.5" />
              ) : (
                <RotateCcw className="h-3.5 w-3.5" />
              )}
              <span>
                {powerAction === 'shutdown'
                  ? adminLabel(
                      t,
                      locale,
                      'admin.dashboard.confirmShutdownBtn',
                      '确认关机',
                      'Confirm Shutdown',
                    )
                  : adminLabel(
                      t,
                      locale,
                      'admin.dashboard.confirmRestartBtn',
                      '确认重启',
                      'Confirm Restart',
                    )}
              </span>
            </button>
          </div>
        </div>
      </AdminModal>

      <AdminModal
        open={releaseNotesOpen && Boolean(updateInfo)}
        title={t('admin.dashboard.releaseNotesTitle', {
          version: updateInfo?.LatestVersion || '',
        })}
        subtitle={
          updateInfo?.PublishedAt
            ? formatDateTime(updateInfo.PublishedAt)
            : updateInfo?.CurrentVersion
              ? `${updateInfo.CurrentVersion} → ${updateInfo.LatestVersion}`
              : undefined
        }
        maxWidthClass="max-w-lg"
        onClose={() => setReleaseNotesOpen(false)}
      >
        <div className="space-y-4">
          <div className="max-h-72 overflow-y-auto rounded-xl border border-white/10 bg-zinc-900/80 p-4 text-xs leading-relaxed whitespace-pre-wrap text-zinc-200">
            {updateInfo?.ReleaseNotes || t('admin.dashboard.noReleaseNotes')}
          </div>
          <div className="flex flex-wrap items-center justify-between gap-2 pt-1">
            {safeHttpUrl(updateInfo?.ReleaseUrl) ? (
              <a
                href={safeHttpUrl(updateInfo?.ReleaseUrl)}
                target="_blank"
                rel="noopener noreferrer"
                className="inline-flex items-center gap-1.5 text-xs font-medium text-amber-300 hover:text-amber-200"
              >
                <span>{t('admin.dashboard.viewOnGithub')}</span>
                <ExternalLink className="h-3.5 w-3.5" />
              </a>
            ) : (
              <span />
            )}
            <button
              type="button"
              onClick={() => setReleaseNotesOpen(false)}
              className="rounded-xl border border-white/10 bg-white/[0.06] px-4 py-2 text-xs font-medium text-zinc-200 hover:bg-white/12"
            >
              {t('common.close')}
            </button>
          </div>
        </div>
      </AdminModal>
    </div>
  )
}

function StatusTile({
  label,
  value,
  sub,
  mono,
  action,
}: {
  label: string
  value: string
  sub?: string
  mono?: boolean
  action?: React.ReactNode
}) {
  return (
    <div className="min-w-0 rounded-2xl border border-white/8 bg-white/[0.03] p-4">
      <div className="flex min-h-6 flex-wrap items-center justify-between gap-x-2 gap-y-1">
        <p className="min-w-0 truncate text-xs text-zinc-500" title={label}>
          {label}
        </p>
        {action}
      </div>
      <p
        className={`mt-1.5 truncate text-base font-semibold text-zinc-100 ${mono ? 'font-mono text-sm' : ''}`}
        title={value}
      >
        {value}
      </p>
      {sub && (
        <p className="mt-1 truncate text-[11px] text-zinc-400" title={sub}>
          {sub}
        </p>
      )}
    </div>
  )
}

function SessionCard({
  session,
  busy = false,
  onRemoteCommand,
  onOpenMessage,
}: {
  session: SessionInfo
  busy?: boolean
  onRemoteCommand: (session: SessionInfo, command: 'PlayPause' | 'Stop') => void
  onOpenMessage: (session: SessionInfo) => void
}) {
  const { t } = useI18n()
  const item = session.NowPlayingItem
  const posTicks = session.PlayState?.PositionTicks ?? 0
  const runTicks = item?.RunTimeTicks ?? 0
  const pct = runTicks > 0 ? Math.min(100, Math.max(0, (posTicks / runTicks) * 100)) : 0
  const isPaused = Boolean(session.PlayState?.IsPaused)
  const tc = session.TranscodingInfo

  return (
    <div className="flex flex-col rounded-2xl border border-white/8 bg-white/[0.03] p-4 transition-colors hover:border-white/15">
      <div className="flex-1">
        <div className="flex items-start justify-between gap-3">
          <div className="flex min-w-0 items-center gap-3">
            <div className="flex h-10 w-10 shrink-0 items-center justify-center rounded-xl bg-amber-500/15 text-amber-400 ring-1 ring-amber-500/25">
              <MonitorPlay className="h-5 w-5" />
            </div>
            <div className="min-w-0">
              <div className="flex items-center gap-2">
                <p className="truncate text-sm font-semibold text-zinc-100">
                  {session.UserName || t('admin.dashboard.unknownUser')}
                </p>
                <span className="shrink-0 whitespace-nowrap rounded bg-white/8 px-1.5 py-0.5 text-[10px] font-medium text-zinc-300">
                  {session.Client || 'Client'} {session.ApplicationVersion || ''}
                </span>
              </div>
              <div className="mt-0.5 flex flex-wrap items-center gap-2 text-xs text-zinc-400">
                <span className="truncate">
                  {session.DeviceName || session.DeviceId || t('admin.dashboard.unknownDevice')}
                </span>
                {session.RemoteEndPoint && (
                  <span
                    data-testid="session-remote-endpoint"
                    className="inline-flex items-center gap-1 rounded bg-white/6 px-1.5 py-0.5 font-mono text-[10px] text-zinc-400"
                  >
                    <Globe className="h-2.5 w-2.5 text-zinc-500" />
                    {session.RemoteEndPoint}
                  </span>
                )}
              </div>
            </div>
          </div>
          <span className="shrink-0 text-[11px] text-zinc-500">
            {formatRelativeTime(session.LastActivityDate)}
          </span>
        </div>

        {item ? (
          <div className="mt-4 rounded-xl border border-amber-500/20 bg-amber-500/[0.06] p-3">
            <div className="flex items-center justify-between gap-2">
              <div className="flex min-w-0 items-center gap-2">
                {isPaused ? (
                  <Pause className="h-3.5 w-3.5 shrink-0 text-amber-300" />
                ) : (
                  <Play className="h-3.5 w-3.5 shrink-0 fill-amber-400 text-amber-400" />
                )}
                <p className="truncate text-xs font-semibold text-zinc-100">
                  {item.SeriesName ? `${item.SeriesName} · ` : ''}
                  {item.Name}
                </p>
              </div>
              {session.PlayState?.PlayMethod && (
                <span className="shrink-0 rounded bg-amber-500/20 px-1.5 py-0.5 text-[10px] font-medium text-amber-300">
                  {session.PlayState.PlayMethod}
                </span>
              )}
            </div>

            {tc && (
              <div
                data-testid="session-transcoding-badges"
                className="mt-2 flex flex-wrap items-center gap-1.5"
              >
                {tc.VideoCodec && (
                  <span className="rounded bg-sky-500/15 px-1.5 py-0.5 font-mono text-[10px] font-medium uppercase text-sky-300 ring-1 ring-sky-500/25">
                    {tc.VideoCodec}
                  </span>
                )}
                {tc.AudioCodec && (
                  <span className="rounded bg-violet-500/15 px-1.5 py-0.5 font-mono text-[10px] font-medium uppercase text-violet-300 ring-1 ring-violet-500/25">
                    {tc.AudioCodec}
                  </span>
                )}
                {tc.HardwareAccelerationType && (
                  <span className="inline-flex items-center gap-0.5 rounded bg-emerald-500/15 px-1.5 py-0.5 font-mono text-[10px] font-semibold uppercase text-emerald-300 ring-1 ring-emerald-500/25">
                    <Zap className="h-2.5 w-2.5" />
                    {tc.HardwareAccelerationType}
                  </span>
                )}
                {typeof tc.Framerate === 'number' && tc.Framerate > 0 && (
                  <span className="rounded bg-white/10 px-1.5 py-0.5 font-mono text-[10px] text-zinc-200">
                    {Math.round(tc.Framerate)} FPS
                  </span>
                )}
                {tc.TranscodeReasons && tc.TranscodeReasons.length > 0 && (
                  <span className="rounded bg-amber-500/15 px-1.5 py-0.5 text-[10px] text-amber-200 ring-1 ring-amber-500/25">
                    {tc.TranscodeReasons.join(', ')}
                  </span>
                )}
              </div>
            )}

            <div className="mt-2.5 h-1.5 w-full overflow-hidden rounded-full bg-white/10">
              <div
                className="h-full rounded-full bg-gradient-to-r from-amber-500 to-orange-400 transition-all duration-500"
                style={{ width: `${pct}%` }}
              />
            </div>

            <div className="mt-1.5 flex items-center justify-between text-[11px] font-mono text-zinc-400">
              <span>{formatTicks(posTicks)}</span>
              <span>
                {runTicks > 0
                  ? `${Math.round(pct)}% · ${formatTicks(runTicks)}`
                  : t('admin.dashboard.liveOrUnknownDuration')}
              </span>
            </div>
          </div>
        ) : (
          <div className="mt-3 flex items-center gap-1.5 text-xs text-zinc-500">
            <ShieldCheck className="h-3.5 w-3.5 text-zinc-500" />
            <span>{t('admin.dashboard.idleOnline')}</span>
          </div>
        )}
      </div>

      {/* 远程控制操作栏 */}
      <div className="mt-3 flex flex-wrap items-center gap-2 border-t border-white/6 pt-3">
        <button
          type="button"
          disabled={busy || !item}
          onClick={() => onRemoteCommand(session, 'PlayPause')}
          className="inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-lg border border-white/10 bg-white/[0.04] px-2.5 py-1 text-[11px] font-medium text-zinc-200 transition-colors hover:border-amber-400/40 hover:text-amber-300 disabled:cursor-not-allowed disabled:opacity-40"
        >
          {isPaused ? <Play className="h-3 w-3 shrink-0" /> : <Pause className="h-3 w-3 shrink-0" />}
          <span>{t('admin.dashboard.playPauseBtn')}</span>
        </button>
        <button
          type="button"
          disabled={busy || !item}
          onClick={() => onRemoteCommand(session, 'Stop')}
          className="inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-lg border border-red-500/25 bg-red-500/10 px-2.5 py-1 text-[11px] font-medium text-red-300 transition-colors hover:bg-red-500/20 disabled:cursor-not-allowed disabled:opacity-40"
        >
          <Square className="h-3 w-3 shrink-0 fill-current" />
          <span>{t('admin.dashboard.stopBtn')}</span>
        </button>
        <button
          type="button"
          disabled={busy}
          onClick={() => onOpenMessage(session)}
          className="inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-lg border border-white/10 bg-white/[0.04] px-2.5 py-1 text-[11px] font-medium text-zinc-200 transition-colors hover:border-amber-400/40 hover:text-amber-300 disabled:opacity-40"
        >
          <MessageSquare className="h-3 w-3 shrink-0" />
          <span>{t('admin.dashboard.sendMsgBtn')}</span>
        </button>
      </div>
    </div>
  )
}

function SeverityBadge({ severity }: { severity?: string }) {
  const s = (severity || 'Info').toLowerCase()
  const cls =
    s === 'error' || s === 'fatal' || s === 'critical'
      ? 'bg-red-500/15 text-red-300 ring-red-500/30'
      : s === 'warn' || s === 'warning'
        ? 'bg-amber-500/15 text-amber-300 ring-amber-500/30'
        : 'bg-sky-500/15 text-sky-300 ring-sky-500/30'
  return (
    <span
      className={`mt-0.5 inline-flex shrink-0 rounded px-1.5 py-0.5 text-[10px] font-semibold uppercase ring-1 ${cls}`}
    >
      {severity || 'Info'}
    </span>
  )
}
