import { useCallback, useEffect, useRef, useState } from 'react'
import {
  Airplay,
  Cast,
  ChevronDown,
  ChevronUp,
  Loader2,
  Pause,
  Play,
  Plus,
  RefreshCw,
  RotateCcw,
  RotateCw,
  Square,
  Trash2,
  Tv,
  Volume2,
  X,
} from 'lucide-react'
import { api, ApiError, resolveApiUrl } from '../api/client'
import type { CastDevice, CastPlaybackStatus } from '../api/types'
import { useAuth } from '../context/AuthContext'
import { useI18n } from '../i18n/I18nContext'

export interface CastButtonProps {
  itemId?: string
  itemName?: string
  currentPositionTicks?: number
  videoElement?: HTMLVideoElement | null
  compact?: boolean
  className?: string
}

interface WebkitAirplayVideo extends HTMLVideoElement {
  webkitShowPlaybackTargetPicker?: () => void
}

interface ChromeCastMediaInfo {
  metadata?: { title?: string }
}

interface ChromeCastLoadRequest {
  autoplay?: boolean
  currentTime?: number
}

interface ChromeCastSession {
  loadMedia?: (
    request: ChromeCastLoadRequest,
    onSuccess: (media: unknown) => void,
    onError: (err: unknown) => void,
  ) => void
}

interface ChromeCastWindow extends Window {
  chrome?: {
    cast?: {
      isAvailable?: boolean
      requestSession?: (
        onSuccess: (session: ChromeCastSession) => void,
        onError: (err: unknown) => void,
      ) => void
      media?: {
        MediaInfo?: new (contentId: string, contentType: string) => ChromeCastMediaInfo
        LoadRequest?: new (mediaInfo: ChromeCastMediaInfo) => ChromeCastLoadRequest
        GenericMediaMetadata?: new () => { title?: string }
      }
    }
  }
}

function formatCastTime(seconds?: number): string {
  if (typeof seconds !== 'number' || !Number.isFinite(seconds) || seconds < 0) return '00:00'
  const total = Math.floor(seconds)
  const hrs = Math.floor(total / 3600)
  const mins = Math.floor((total % 3600) / 60)
  const secs = total % 60
  if (hrs > 0) {
    return `${hrs}:${String(mins).padStart(2, '0')}:${String(secs).padStart(2, '0')}`
  }
  return `${String(mins).padStart(2, '0')}:${String(secs).padStart(2, '0')}`
}

export function CastButton({
  itemId,
  itemName,
  currentPositionTicks = 0,
  videoElement,
  compact = false,
  className = '',
}: CastButtonProps) {
  const { isAdmin } = useAuth()
  const { t } = useI18n()
  const containerRef = useRef<HTMLDivElement>(null)

  const [open, setOpen] = useState(false)
  const [devices, setDevices] = useState<CastDevice[]>([])
  const [loadingDevices, setLoadingDevices] = useState(false)
  const [scanning, setScanning] = useState(false)
  const [manualOpen, setManualOpen] = useState(false)
  const [manualUrl, setManualUrl] = useState('')
  const [addingManual, setAddingManual] = useState(false)
  const [activeDevice, setActiveDevice] = useState<CastDevice | null>(null)
  const [activeItemId, setActiveItemId] = useState<string | null>(null)
  const [activeItemName, setActiveItemName] = useState<string | null>(null)
  const [castStatus, setCastStatus] = useState<CastPlaybackStatus | null>(null)
  const [castVolume, setCastVolume] = useState<number>(80)
  const [busyDeviceId, setBusyDeviceId] = useState<string | null>(null)
  const [errorMsg, setErrorMsg] = useState<string | null>(null)
  const [chromecastMsg, setChromecastMsg] = useState<string | null>(null)

  const clearActiveCast = useCallback(() => {
    setActiveDevice(null)
    setActiveItemId(null)
    setActiveItemName(null)
    setCastStatus(null)
  }, [])

  const airplaySupported = Boolean(
    videoElement &&
      typeof (videoElement as WebkitAirplayVideo).webkitShowPlaybackTargetPicker === 'function',
  )

  const chromeCastApi =
    typeof window !== 'undefined' ? (window as ChromeCastWindow).chrome?.cast : undefined
  const chromeCastAvailable = Boolean(chromeCastApi?.isAvailable)
  const chromecastSupported = chromeCastAvailable

  const loadDevices = useCallback(async () => {
    setLoadingDevices(true)
    setErrorMsg(null)
    try {
      const list = await api.getCastDevices()
      setDevices(Array.isArray(list) ? list : [])
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : t('cast.loadFailed'))
    } finally {
      setLoadingDevices(false)
    }
  }, [t])

  // Load devices when popover opens
  useEffect(() => {
    if (!open) return
    void loadDevices()
  }, [open, loadDevices])

  // Close on outside click or Escape
  useEffect(() => {
    if (!open) return
    const handlePointerDown = (e: MouseEvent) => {
      if (containerRef.current && !containerRef.current.contains(e.target as Node)) {
        setOpen(false)
      }
    }
    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        setOpen(false)
      }
    }
    document.addEventListener('mousedown', handlePointerDown)
    document.addEventListener('keydown', handleKeyDown)
    return () => {
      document.removeEventListener('mousedown', handlePointerDown)
      document.removeEventListener('keydown', handleKeyDown)
    }
  }, [open])

  // Poll DLNA device status while actively casting
  useEffect(() => {
    if (!activeDevice) {
      setCastStatus(null)
      return
    }
    let cancelled = false
    const poll = async () => {
      try {
        const status = await api.getCastDeviceStatus(activeDevice.id)
        if (!cancelled) {
          setCastStatus(status)
        }
      } catch (err) {
        if (cancelled) return
        const status =
          err instanceof ApiError
            ? err.status
            : typeof err === 'object' && err !== null && 'status' in err
              ? Number((err as { status?: unknown }).status)
              : undefined
        if (status === 404 || status === 403) {
          clearActiveCast()
        }
      }
    }
    void poll()
    const timer = window.setInterval(() => {
      void poll()
    }, 3000)
    return () => {
      cancelled = true
      window.clearInterval(timer)
    }
  }, [activeDevice, clearActiveCast])

  const handleDiscover = async () => {
    setScanning(true)
    setErrorMsg(null)
    try {
      const found = await api.discoverCastDevices()
      setDevices(Array.isArray(found) ? found : [])
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : t('cast.scanFailed'))
    } finally {
      setScanning(false)
    }
  }

  const handleAddManual = async (e: React.FormEvent) => {
    e.preventDefault()
    const trimmed = manualUrl.trim()
    if (!trimmed) return
    setAddingManual(true)
    setErrorMsg(null)
    try {
      const res = await api.addManualCastDevice(trimmed)
      if (res?.device) {
        setDevices((prev) => {
          const filtered = prev.filter((d) => d.id !== res.device.id)
          return [...filtered, res.device]
        })
      } else {
        await loadDevices()
      }
      setManualUrl('')
      setManualOpen(false)
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : t('cast.addManualFailed'))
    } finally {
      setAddingManual(false)
    }
  }

  const handleDeleteDevice = async (deviceId: string) => {
    setErrorMsg(null)
    try {
      await api.deleteCastDevice(deviceId)
      setDevices((prev) => prev.filter((d) => d.id !== deviceId))
      if (activeDevice?.id === deviceId) {
        clearActiveCast()
      }
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : t('cast.deleteFailed'))
    }
  }

  const handleCastToDevice = async (device: CastDevice) => {
    if (!itemId) return
    setBusyDeviceId(device.id)
    setErrorMsg(null)
    try {
      await api.castPlayItem(device.id, itemId, currentPositionTicks)
      setActiveDevice(device)
      setActiveItemId(itemId)
      setActiveItemName(itemName ?? null)
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : t('cast.playFailed'))
    } finally {
      setBusyDeviceId(null)
    }
  }

  const handleControl = async (
    command: 'play' | 'pause' | 'stop' | 'seek' | 'volume',
    extra?: { position_seconds?: number; volume?: number },
  ) => {
    if (!activeDevice) return
    setErrorMsg(null)
    try {
      await api.castControl({
        device_id: activeDevice.id,
        command,
        ...extra,
      })
      if (command === 'stop') {
        clearActiveCast()
      } else {
        const status = await api.getCastDeviceStatus(activeDevice.id).catch(() => null)
        if (status) setCastStatus(status)
      }
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : t('cast.controlFailed'))
    }
  }

  const handleAirplay = () => {
    const picker = (videoElement as WebkitAirplayVideo | null | undefined)
      ?.webkitShowPlaybackTargetPicker
    if (typeof picker === 'function') {
      picker.call(videoElement)
    }
  }

  const handleChromecast = () => {
    setChromecastMsg(null)
    setErrorMsg(null)
    if (chromeCastApi?.isAvailable && typeof chromeCastApi.requestSession === 'function') {
      try {
        chromeCastApi.requestSession(
          (session) => {
            const mediaApi = chromeCastApi.media
            if (
              session &&
              typeof session.loadMedia === 'function' &&
              mediaApi?.MediaInfo &&
              mediaApi?.LoadRequest &&
              itemId
            ) {
              const rawSrc =
                videoElement?.currentSrc && /^https?:\/\//i.test(videoElement.currentSrc)
                  ? videoElement.currentSrc
                  : resolveApiUrl(`/emby/Videos/${encodeURIComponent(itemId)}/stream?Static=true`)
              let mediaUrl = rawSrc
              try {
                mediaUrl = new URL(rawSrc, window.location.origin).toString()
              } catch {
                // keep rawSrc
              }
              const contentType = /\.m3u8(\?|$)/i.test(mediaUrl)
                ? 'application/x-mpegurl'
                : 'video/mp4'
              try {
                const mediaInfo = new mediaApi.MediaInfo(mediaUrl, contentType)
                if (itemName) {
                  if (mediaApi.GenericMediaMetadata) {
                    const metadata = new mediaApi.GenericMediaMetadata()
                    metadata.title = itemName
                    mediaInfo.metadata = metadata
                  } else {
                    mediaInfo.metadata = { title: itemName }
                  }
                }
                const request = new mediaApi.LoadRequest(mediaInfo)
                request.autoplay = true
                if (currentPositionTicks > 0) {
                  request.currentTime = Math.floor(currentPositionTicks / 10_000_000)
                }
                session.loadMedia(
                  request,
                  () => {
                    setChromecastMsg(t('cast.chromecastConnected'))
                  },
                  (err) => {
                    const rawDesc =
                      err instanceof Error
                        ? err.message
                        : typeof err === 'object' &&
                            err !== null &&
                            'description' in err &&
                            typeof (err as { description?: unknown }).description === 'string'
                          ? (err as { description: string }).description
                          : ''
                    setErrorMsg(rawDesc.trim() || t('cast.playFailed'))
                  },
                )
              } catch (err) {
                setErrorMsg((err instanceof Error && err.message.trim()) || t('cast.playFailed'))
              }
              return
            }
            setChromecastMsg(t('cast.chromecastConnected'))
          },
          () => {
            setChromecastMsg(t('cast.chromecastCancelled'))
          },
        )
      } catch {
        setChromecastMsg(t('cast.chromecastUnavailable'))
      }
    } else {
      setChromecastMsg(t('cast.chromecastUnavailable'))
    }
  }

  const isPausedState = castStatus?.state === 'PAUSED_PLAYBACK' || castStatus?.state === 'STOPPED'
  const currentPosSec =
    castStatus?.position_seconds ??
    (activeItemId === itemId ? Math.floor(currentPositionTicks / 10_000_000) : 0)

  return (
    <div ref={containerRef} className={`relative ${className}`}>
      <button
        type="button"
        data-testid="cast-button"
        onClick={() => setOpen((v) => !v)}
        aria-label={t('cast.title')}
        aria-expanded={open}
        title={activeDevice ? t('cast.castingTo', { name: activeDevice.name }) : t('cast.title')}
        className={`relative inline-flex items-center justify-center gap-1.5 transition-colors ${
          compact ? 'rounded-lg p-1.5 text-xs' : 'rounded-xl p-2 text-xs font-medium'
        } ${
          activeDevice
            ? 'bg-amber-500 text-zinc-950 shadow-sm shadow-amber-500/30 hover:bg-amber-400'
            : open
              ? 'bg-amber-500/20 text-amber-300 ring-1 ring-amber-400/40'
              : compact
                ? 'text-zinc-300 hover:bg-white/8 hover:text-white'
                : 'bg-white/10 text-zinc-200 hover:bg-white/20'
        }`}
      >
        <Cast className={compact ? 'h-3.5 w-3.5' : 'h-4 w-4'} />
        {activeDevice && (
          <span
            data-testid="cast-active-indicator"
            className="h-1.5 w-1.5 rounded-full bg-zinc-950"
          />
        )}
      </button>

      {open && (
        <div
          data-testid="cast-popover"
          className="absolute bottom-12 right-0 z-50 w-80 max-w-[calc(100vw-2rem)] overflow-hidden rounded-2xl border border-white/15 bg-[#11111a]/98 text-zinc-100 shadow-2xl backdrop-blur-2xl"
        >
          {/* Header */}
          <div className="flex items-center justify-between border-b border-white/10 px-4 py-3">
            <div className="flex items-center gap-2">
              <Cast className="h-4 w-4 text-amber-400" />
              <span className="text-sm font-semibold">{t('cast.title')}</span>
            </div>
            <button
              type="button"
              onClick={() => setOpen(false)}
              aria-label={t('common.close')}
              className="rounded-lg p-1 text-zinc-400 hover:bg-white/10 hover:text-zinc-100"
            >
              <X className="h-4 w-4" />
            </button>
          </div>

          <div className="max-h-[70vh] space-y-3 overflow-y-auto p-3">
            {errorMsg && (
              <div
                role="alert"
                data-testid="cast-error"
                className="rounded-xl border border-red-500/30 bg-red-500/15 px-3 py-2 text-xs text-red-200"
              >
                {errorMsg}
              </div>
            )}

            {/* Active DLNA Remote Control Strip */}
            {activeDevice && (
              <div
                data-testid="cast-remote-strip"
                className="space-y-2.5 rounded-xl border border-amber-400/30 bg-amber-500/10 p-3"
              >
                <div className="flex items-start justify-between gap-2">
                  <div className="min-w-0">
                    <p className="truncate text-xs font-semibold text-amber-300">
                      {t('cast.castingTo', { name: activeDevice.name })}
                    </p>
                    {(activeItemName || activeItemId) && (
                      <p data-testid="cast-active-item-name" className="truncate text-[11px] text-zinc-300">
                        {activeItemName || activeItemId}
                      </p>
                    )}
                  </div>
                  <span className="shrink-0 rounded-md bg-black/30 px-1.5 py-0.5 font-mono text-[10px] text-zinc-300">
                    {castStatus?.state || 'PLAYING'}
                  </span>
                </div>

                {castStatus && (
                  <div className="flex items-center justify-between font-mono text-[11px] text-zinc-400">
                    <span>{formatCastTime(castStatus.position_seconds)}</span>
                    <span>{formatCastTime(castStatus.duration_seconds)}</span>
                  </div>
                )}

                <div className="flex items-center justify-center gap-1.5">
                  <button
                    type="button"
                    data-testid="cast-seek-back"
                    onClick={() =>
                      void handleControl('seek', {
                        position_seconds: Math.max(0, Math.floor(currentPosSec - 15)),
                      })
                    }
                    title={t('cast.seekBack15')}
                    aria-label={t('cast.seekBack15')}
                    className="inline-flex items-center gap-0.5 rounded-lg bg-white/10 px-2 py-1.5 text-[11px] text-zinc-200 hover:bg-white/20"
                  >
                    <RotateCcw className="h-3.5 w-3.5" />
                    <span>15s</span>
                  </button>

                  {isPausedState ? (
                    <button
                      type="button"
                      data-testid="cast-ctrl-play"
                      onClick={() => void handleControl('play')}
                      aria-label={t('cast.play')}
                      className="flex h-8 w-8 items-center justify-center rounded-full bg-amber-500 text-zinc-950 hover:bg-amber-400"
                    >
                      <Play className="ml-0.5 h-4 w-4 fill-current" />
                    </button>
                  ) : (
                    <button
                      type="button"
                      data-testid="cast-ctrl-pause"
                      onClick={() => void handleControl('pause')}
                      aria-label={t('cast.pause')}
                      className="flex h-8 w-8 items-center justify-center rounded-full bg-amber-500 text-zinc-950 hover:bg-amber-400"
                    >
                      <Pause className="h-4 w-4 fill-current" />
                    </button>
                  )}

                  <button
                    type="button"
                    data-testid="cast-ctrl-stop"
                    onClick={() => void handleControl('stop')}
                    aria-label={t('cast.stop')}
                    title={t('cast.stop')}
                    className="flex h-8 w-8 items-center justify-center rounded-lg bg-red-500/20 text-red-300 hover:bg-red-500/35"
                  >
                    <Square className="h-3.5 w-3.5 fill-current" />
                  </button>

                  <button
                    type="button"
                    data-testid="cast-seek-forward"
                    onClick={() =>
                      void handleControl('seek', {
                        position_seconds: Math.max(0, Math.floor(currentPosSec + 15)),
                      })
                    }
                    title={t('cast.seekForward15')}
                    aria-label={t('cast.seekForward15')}
                    className="inline-flex items-center gap-0.5 rounded-lg bg-white/10 px-2 py-1.5 text-[11px] text-zinc-200 hover:bg-white/20"
                  >
                    <span>15s</span>
                    <RotateCw className="h-3.5 w-3.5" />
                  </button>
                </div>

                {/* Volume slider */}
                <div className="flex items-center gap-2 pt-0.5">
                  <Volume2 className="h-3.5 w-3.5 shrink-0 text-zinc-400" />
                  <input
                    type="range"
                    data-testid="cast-volume-slider"
                    aria-label={t('cast.volume')}
                    min={0}
                    max={100}
                    step={5}
                    value={castVolume}
                    onChange={(e) => {
                      const vol = Number(e.target.value)
                      setCastVolume(vol)
                      void handleControl('volume', { volume: vol })
                    }}
                    className="h-1 flex-1 cursor-pointer accent-amber-500"
                  />
                  <span className="w-7 text-right font-mono text-[10px] text-zinc-400">
                    {castVolume}%
                  </span>
                </div>
              </div>
            )}

            {/* DLNA PlayTo Section */}
            <div className="space-y-2">
              <div className="flex items-center justify-between">
                <span className="text-[11px] font-semibold uppercase tracking-wider text-zinc-400">
                  {t('cast.dlnaSection')}
                </span>
                <button
                  type="button"
                  data-testid="cast-scan-btn"
                  disabled={scanning}
                  onClick={() => void handleDiscover()}
                  className="inline-flex items-center gap-1 rounded-lg bg-white/8 px-2 py-1 text-[11px] font-medium text-zinc-200 transition-colors hover:bg-white/15 disabled:opacity-50"
                >
                  <RefreshCw className={`h-3 w-3 ${scanning ? 'animate-spin' : ''}`} />
                  <span>{scanning ? t('cast.scanning') : t('cast.scanLan')}</span>
                </button>
              </div>

              {loadingDevices ? (
                <div className="flex items-center justify-center gap-2 py-4 text-xs text-zinc-400">
                  <Loader2 className="h-4 w-4 animate-spin text-amber-400" />
                  <span>{t('cast.loadingDevices')}</span>
                </div>
              ) : devices.length === 0 ? (
                <p
                  data-testid="cast-empty-devices"
                  className="rounded-xl border border-white/8 bg-white/[0.02] px-3 py-3 text-center text-xs text-zinc-400"
                >
                  {t('cast.noDevices')}
                </p>
              ) : (
                <div className="space-y-1">
                  {devices.map((device) => {
                    const isCurrent = activeDevice?.id === device.id
                    const isBusy = busyDeviceId === device.id
                    return (
                      <div
                        key={device.id}
                        className={`flex items-center gap-2 rounded-xl border px-2.5 py-2 transition-colors ${
                          isCurrent
                            ? 'border-amber-400/40 bg-amber-500/15'
                            : 'border-white/8 bg-white/[0.03] hover:bg-white/[0.07]'
                        }`}
                      >
                        <button
                          type="button"
                          data-testid={`cast-device-${device.id}`}
                          disabled={!itemId || isBusy}
                          onClick={() => void handleCastToDevice(device)}
                          className="flex min-w-0 flex-1 items-center gap-2.5 text-left disabled:cursor-not-allowed disabled:opacity-60"
                        >
                          {isBusy ? (
                            <Loader2 className="h-4 w-4 shrink-0 animate-spin text-amber-400" />
                          ) : (
                            <Tv
                              className={`h-4 w-4 shrink-0 ${
                                isCurrent ? 'text-amber-400' : 'text-zinc-400'
                              }`}
                            />
                          )}
                          <div className="min-w-0 flex-1">
                            <p className="truncate text-xs font-medium text-zinc-100">
                              {device.name}
                            </p>
                            <p className="truncate text-[10px] text-zinc-400">
                              {[device.manufacturer, device.model, device.host]
                                .filter(Boolean)
                                .join(' · ')}
                            </p>
                          </div>
                        </button>
                        {isAdmin && device.manual && (
                          <button
                            type="button"
                            onClick={() => void handleDeleteDevice(device.id)}
                            aria-label={t('cast.removeDevice')}
                            className="rounded-md p-1 text-zinc-500 hover:bg-red-500/15 hover:text-red-400"
                          >
                            <Trash2 className="h-3.5 w-3.5" />
                          </button>
                        )}
                      </div>
                    )
                  })}
                </div>
              )}

              {/* Collapsible Add Manual URL Form (Admin-only) */}
              {isAdmin && (
                <div className="pt-1">
                  <button
                    type="button"
                    data-testid="cast-manual-toggle"
                    onClick={() => setManualOpen((v) => !v)}
                    className="flex w-full items-center justify-between rounded-lg px-2 py-1.5 text-xs text-zinc-400 transition-colors hover:bg-white/5 hover:text-zinc-200"
                  >
                    <span className="inline-flex items-center gap-1.5">
                      <Plus className="h-3.5 w-3.5" />
                      <span>{t('cast.addManualUrl')}</span>
                    </span>
                    {manualOpen ? (
                      <ChevronUp className="h-3.5 w-3.5" />
                    ) : (
                      <ChevronDown className="h-3.5 w-3.5" />
                    )}
                  </button>

                  {manualOpen && (
                    <form
                      onSubmit={(e) => void handleAddManual(e)}
                      className="mt-1.5 flex items-center gap-1.5"
                    >
                      <input
                        type="url"
                        data-testid="cast-manual-url-input"
                        value={manualUrl}
                        onChange={(e) => setManualUrl(e.target.value)}
                        placeholder="http://192.168.1.50:49152/description.xml"
                        required
                        className="min-w-0 flex-1 rounded-lg border border-white/15 bg-black/40 px-2.5 py-1.5 text-xs text-zinc-100 placeholder-zinc-500 focus:border-amber-400/60 focus:outline-none"
                      />
                      <button
                        type="submit"
                        data-testid="cast-manual-submit"
                        disabled={addingManual || !manualUrl.trim()}
                        className="shrink-0 rounded-lg bg-amber-500 px-2.5 py-1.5 text-xs font-semibold text-zinc-950 hover:bg-amber-400 disabled:opacity-50"
                      >
                        {addingManual ? (
                          <Loader2 className="h-3.5 w-3.5 animate-spin" />
                        ) : (
                          t('cast.addBtn')
                        )}
                      </button>
                    </form>
                  )}
                </div>
              )}
            </div>

            {/* AirPlay (Safari native) */}
            {airplaySupported && (
              <div className="border-t border-white/10 pt-2.5">
                <button
                  type="button"
                  data-testid="cast-airplay-btn"
                  onClick={handleAirplay}
                  className="flex w-full items-center gap-2.5 rounded-xl border border-white/10 bg-white/[0.04] px-3 py-2 text-left text-xs font-medium text-zinc-100 transition-colors hover:bg-white/10"
                >
                  <Airplay className="h-4 w-4 text-sky-400" />
                  <span>{t('cast.airplay')}</span>
                </button>
              </div>
            )}

            {/* Chromecast */}
            <div className="border-t border-white/10 pt-2.5">
              <button
                type="button"
                data-testid="cast-chromecast-btn"
                onClick={handleChromecast}
                className="flex w-full items-center justify-between gap-2 rounded-xl border border-white/10 bg-white/[0.04] px-3 py-2 text-left text-xs font-medium text-zinc-100 transition-colors hover:bg-white/10"
              >
                <span className="inline-flex items-center gap-2.5">
                  <Cast className="h-4 w-4 text-emerald-400" />
                  <span>{t('cast.chromecast')}</span>
                </span>
                {!chromecastSupported && (
                  <span className="text-[10px] text-zinc-500">{t('cast.unavailableShort')}</span>
                )}
              </button>
              {chromecastMsg && (
                <p
                  data-testid="cast-chromecast-hint"
                  className="mt-1.5 px-1 text-[11px] text-zinc-400"
                >
                  {chromecastMsg}
                </p>
              )}
            </div>
          </div>
        </div>
      )}
    </div>
  )
}
