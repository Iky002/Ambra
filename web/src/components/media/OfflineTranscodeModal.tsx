import { useCallback, useEffect, useRef, useState } from 'react'
import { Download, HardDriveDownload, Loader2, RefreshCw, Trash2, X } from 'lucide-react'
import { api, triggerNativeDownload } from '../../api/client'
import type { BaseItemDto, SyncJob, SyncJobItem } from '../../api/types'
import { useI18n } from '../../i18n/I18nContext'

export interface OfflineTranscodeModalProps {
  open: boolean
  item: BaseItemDto | null
  onClose: () => void
}

const QUALITY_PRESETS = [
  { id: '1080p', labelKey: 'offlineSync.quality1080p', quality: 'High', bitrate: 8_000_000 },
  { id: '720p', labelKey: 'offlineSync.quality720p', quality: 'Medium', bitrate: 4_000_000 },
  { id: '480p', labelKey: 'offlineSync.quality480p', quality: 'Low', bitrate: 2_000_000 },
] as const

export function OfflineTranscodeModal({
  open,
  item,
  onClose,
}: OfflineTranscodeModalProps) {
  const { t } = useI18n()
  const [selectedPreset, setSelectedPreset] = useState<string>('1080p')
  const [jobs, setJobs] = useState<SyncJob[]>([])
  const [jobItems, setJobItems] = useState<SyncJobItem[]>([])
  const [loading, setLoading] = useState(false)
  const [creating, setCreating] = useState(false)
  const [error, setError] = useState<string | null>(null)

  const mountedRef = useRef(true)
  const requestSeqRef = useRef(0)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
    }
  }, [])

  const fetchJobs = useCallback(
    async (isCancelled?: () => boolean) => {
      const seq = ++requestSeqRef.current
      const shouldIgnore = () =>
        !mountedRef.current || seq !== requestSeqRef.current || Boolean(isCancelled?.())
      setLoading(true)
      try {
        const [jobsRes, itemsRes] = await Promise.all([
          api.getSyncJobs(),
          api.getSyncJobItems(),
        ])
        if (shouldIgnore()) return
        setJobs(jobsRes.Items ?? [])
        setJobItems(itemsRes.Items ?? [])
        setError(null)
      } catch (err) {
        if (shouldIgnore()) return
        setError(err instanceof Error ? err.message : t('offlineSync.loadFailed'))
      } finally {
        if (!shouldIgnore()) {
          setLoading(false)
        }
      }
    },
    [t],
  )

  useEffect(() => {
    if (!open || !item?.Id) return
    let cancelled = false
    const isCancelled = () => cancelled
    void fetchJobs(isCancelled)
    const timer = window.setInterval(() => {
      void fetchJobs(isCancelled)
    }, 5000)
    return () => {
      cancelled = true
      requestSeqRef.current += 1
      window.clearInterval(timer)
    }
  }, [open, item?.Id, fetchJobs])

  if (!open || !item) return null

  const handleCreateJob = async () => {
    const preset = QUALITY_PRESETS.find((p) => p.id === selectedPreset) ?? QUALITY_PRESETS[0]
    setCreating(true)
    setError(null)
    try {
      await api.createSyncJob({
        ItemIds: [item.Id],
        Quality: preset.quality,
        Bitrate: preset.bitrate,
        Name: `${item.Name} (${preset.id})`,
        TargetId: 'web-offline',
      })
      await fetchJobs()
    } catch (err) {
      setError(err instanceof Error ? err.message : t('offlineSync.createFailed'))
    } finally {
      setCreating(false)
    }
  }

  const handleDeleteJob = async (jobId: string) => {
    try {
      await api.deleteSyncJob(jobId)
      setJobs((prev) => prev.filter((j) => j.Id !== jobId))
      setJobItems((prev) => prev.filter((ji) => ji.JobId !== jobId))
    } catch (err) {
      setError(err instanceof Error ? err.message : t('offlineSync.deleteFailed'))
    }
  }

  const itemJobs = jobs.filter(
    (j) =>
      Boolean(j.RequestedItemIds?.includes(item.Id)) ||
      jobItems.some((ji) => ji.JobId === j.Id && ji.ItemId === item.Id),
  )

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/75 p-4 backdrop-blur-sm"
      role="dialog"
      aria-modal="true"
      aria-label={t('offlineSync.modalTitle')}
    >
      <div className="w-full max-w-lg rounded-2xl border border-white/10 bg-zinc-950 text-zinc-100 shadow-2xl">
        <div className="flex items-center justify-between border-b border-white/10 px-5 py-4">
          <div className="flex items-center gap-2.5">
            <HardDriveDownload className="h-5 w-5 text-amber-400" />
            <div>
              <h2 className="text-base font-semibold">{t('offlineSync.modalTitle')}</h2>
              <p className="text-xs text-zinc-400">{item.Name}</p>
            </div>
          </div>
          <button
            type="button"
            onClick={onClose}
            aria-label={t('common.close')}
            className="rounded-lg p-1.5 text-zinc-400 hover:bg-white/10 hover:text-white"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        <div className="space-y-5 p-5">
          {error && (
            <div className="rounded-xl border border-red-500/30 bg-red-500/10 px-3.5 py-2.5 text-xs text-red-200">
              {error}
            </div>
          )}

          <div className="space-y-2.5">
            <label className="text-xs font-medium text-zinc-300">
              {t('offlineSync.selectQuality')}
            </label>
            <div className="grid grid-cols-3 gap-2">
              {QUALITY_PRESETS.map((preset) => (
                <button
                  key={preset.id}
                  type="button"
                  onClick={() => setSelectedPreset(preset.id)}
                  className={`rounded-xl border px-3 py-2.5 text-center text-xs font-medium transition ${
                    selectedPreset === preset.id
                      ? 'border-amber-500 bg-amber-500/15 text-amber-300'
                      : 'border-white/10 bg-white/[0.03] text-zinc-300 hover:bg-white/[0.07]'
                  }`}
                >
                  {t(preset.labelKey)}
                </button>
              ))}
            </div>
            <button
              type="button"
              disabled={creating}
              onClick={handleCreateJob}
              className="flex w-full items-center justify-center gap-2 rounded-xl bg-amber-500 px-4 py-2.5 text-sm font-semibold text-zinc-950 transition hover:bg-amber-400 disabled:opacity-50"
            >
              {creating ? (
                <Loader2 className="h-4 w-4 animate-spin" />
              ) : (
                <HardDriveDownload className="h-4 w-4" />
              )}
              {t('offlineSync.startJob')}
            </button>
          </div>

          <div className="space-y-2.5">
            <div className="flex items-center justify-between">
              <h3 className="text-xs font-semibold uppercase tracking-wider text-zinc-400">
                {t('offlineSync.activeJobs')}
              </h3>
              <button
                type="button"
                onClick={() => void fetchJobs()}
                className="flex items-center gap-1 text-xs text-zinc-400 hover:text-white"
              >
                <RefreshCw className={`h-3 w-3 ${loading ? 'animate-spin' : ''}`} />
                {t('common.refresh')}
              </button>
            </div>

            {itemJobs.length === 0 ? (
              <p className="rounded-xl border border-white/5 bg-white/[0.02] py-5 text-center text-xs text-zinc-500">
                {t('offlineSync.noJobs')}
              </p>
            ) : (
              <div className="max-h-56 space-y-2 overflow-y-auto pr-1">
                {itemJobs.map((job) => {
                  const readyItems = jobItems.filter(
                    (ji) =>
                      ji.JobId === job.Id &&
                      (ji.Status === 'Completed' || ji.Status === 'ReadyToTransfer'),
                  )
                  const progressPct = Math.min(100, Math.max(0, Math.round(job.Progress ?? 0)))
                  return (
                    <div
                      key={job.Id}
                      className="space-y-2 rounded-xl border border-white/10 bg-white/[0.03] p-3"
                    >
                      <div className="flex items-center justify-between gap-2">
                        <div className="min-w-0">
                          <p className="truncate text-xs font-medium text-white">{job.Name}</p>
                          <p className="text-[11px] text-zinc-400">
                            {job.Status} · {progressPct}%
                          </p>
                        </div>
                        <div className="flex items-center gap-1.5">
                          {readyItems.map((ji) => {
                            const filePath = `/emby/Sync/JobItems/${encodeURIComponent(ji.Id)}/File`
                            return (
                              <a
                                key={ji.Id}
                                href={filePath}
                                download
                                onClick={(e) => {
                                  e.preventDefault()
                                  triggerNativeDownload(filePath, job.Name || ji.Id)
                                }}
                                className="inline-flex items-center gap-1 rounded-lg bg-emerald-500/20 px-2.5 py-1 text-xs font-medium text-emerald-300 hover:bg-emerald-500/30"
                              >
                                <Download className="h-3.5 w-3.5" />
                                {t('offlineSync.downloadReady')}
                              </a>
                            )
                          })}
                          <button
                            type="button"
                            onClick={() => void handleDeleteJob(job.Id)}
                            aria-label={t('common.delete')}
                            className="rounded-lg p-1.5 text-zinc-400 hover:bg-red-500/15 hover:text-red-300"
                          >
                            <Trash2 className="h-3.5 w-3.5" />
                          </button>
                        </div>
                      </div>
                      <div className="h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
                        <div
                          className="h-full rounded-full bg-amber-400 transition-all"
                          style={{ width: `${progressPct}%` }}
                        />
                      </div>
                    </div>
                  )
                })}
              </div>
            )}
          </div>
        </div>
      </div>
    </div>
  )
}
