import { useEffect, useMemo, useRef, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import {
  AlertCircle,
  ArrowDown,
  ArrowUp,
  Bookmark,
  FileText,
  Gauge,
  ListMusic,
  Loader2,
  Moon,
  Music,
  Pause,
  Play,
  Plus,
  Repeat,
  Repeat1,
  RotateCw,
  Shuffle,
  SkipBack,
  SkipForward,
  SlidersHorizontal,
  Trash2,
  Volume2,
  VolumeX,
  X,
} from 'lucide-react'
import { Link } from 'react-router-dom'
import { api, getFallbackImageUrl, getImageUrl } from '../api/client'
import type { AudioLyricsResponse, BaseItemDto } from '../api/types'
import {
  AUDIO_PLAYBACK_RATES,
  useAudioPlayer,
  type CrossfadeDuration,
  type SleepTimerMode,
} from '../context/AudioPlayerContext'
import { useI18n } from '../i18n/I18nContext'
import { CastButton } from './CastButton'

export interface ParsedLyricLine {
  timeSec: number | null
  text: string
}

export function formatAudioTime(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds < 0) return '00:00'
  const total = Math.floor(seconds)
  const mins = Math.floor(total / 60)
  const secs = total % 60
  return `${String(mins).padStart(2, '0')}:${String(secs).padStart(2, '0')}`
}

export function parseLrcText(raw: string): ParsedLyricLine[] {
  const leadingMetaLines: ParsedLyricLine[] = []
  const timedAndTrailingLines: Array<{
    line: ParsedLyricLine
    order: number
    anchorTime: number | null
  }> = []
  const timeTagRegex = /\[(\d{1,3}):(\d{2})(?:[.:](\d{1,3}))?\]/g
  const offsetRegex = /^\[offset:\s*([+-]?\d+)\s*\]$/i
  let offsetMs = 0
  let seenTimedLine = false
  let lastTimedSec: number | null = null
  let orderCounter = 0

  for (const rawLine of raw.split(/\r?\n/)) {
    const trimmed = rawLine.trim()
    if (!trimmed) continue

    const offsetMatch = trimmed.match(offsetRegex)
    if (offsetMatch) {
      const parsed = Number(offsetMatch[1])
      if (Number.isFinite(parsed)) {
        offsetMs = parsed
      }
      continue
    }

    const matches = Array.from(trimmed.matchAll(timeTagRegex))
    const text = trimmed.replace(timeTagRegex, '').trim()

    if (matches.length > 0) {
      seenTimedLine = true
      for (const m of matches) {
        const min = Number(m[1])
        const sec = Number(m[2])
        const msRaw = m[3] || '0'
        const frac = Number(msRaw) / Math.pow(10, msRaw.length)
        // LRC 标准：[offset:+ms] 使歌词提前显示（时间戳减去 offsetMs/1000）
        const adjustedSec = Math.max(0, min * 60 + sec + frac - offsetMs / 1000)
        lastTimedSec = adjustedSec
        timedAndTrailingLines.push({
          line: { timeSec: adjustedSec, text },
          order: orderCounter++,
          anchorTime: adjustedSec,
        })
      }
    } else if (!/^\[[a-zA-Z]+:.*\]$/.test(trimmed)) {
      if (!seenTimedLine) {
        leadingMetaLines.push({ timeSec: null, text: trimmed })
      } else {
        timedAndTrailingLines.push({
          line: { timeSec: null, text: trimmed },
          order: orderCounter++,
          anchorTime: lastTimedSec,
        })
      }
    }
  }

  timedAndTrailingLines.sort((a, b) => {
    if (a.anchorTime == null && b.anchorTime == null) return a.order - b.order
    if (a.anchorTime == null) return 1
    if (b.anchorTime == null) return -1
    if (a.anchorTime !== b.anchorTime) return a.anchorTime - b.anchorTime
    return a.order - b.order
  })

  return [...leadingMetaLines, ...timedAndTrailingLines.map((item) => item.line)]
}

export function normalizeLyricsResponse(
  data: AudioLyricsResponse | string | undefined,
): ParsedLyricLine[] {
  if (!data) return []
  if (typeof data === 'string') {
    return parseLrcText(data)
  }
  if (data.RawLrc) {
    return parseLrcText(data.RawLrc)
  }
  if (Array.isArray(data.Lyrics) && data.Lyrics.length > 0) {
    return data.Lyrics.filter(
      (line) => line != null && (Boolean(line.Text?.trim()) || line.Start != null),
    ).map((line) => ({
      // Emby/Jellyfin 的 Start 字段始终为 100ns ticks（10_000_000 = 1 秒）
      timeSec:
        typeof line.Start === 'number' && Number.isFinite(line.Start)
          ? line.Start / 10_000_000
          : null,
      text: (line.Text || '').trim(),
    }))
  }
  return []
}

function getTrackArtwork(track: BaseItemDto): { primary: string; fallback: string | null } {
  if (track.ImageTags?.Primary) {
    return {
      primary: getImageUrl(track.Id, 'Primary', { maxWidth: 160, tag: track.ImageTags.Primary }),
      fallback: getFallbackImageUrl(track.Id, 'Primary'),
    }
  }
  if (track.AlbumId) {
    return {
      primary: getImageUrl(track.AlbumId, 'Primary', {
        maxWidth: 160,
        tag: track.AlbumPrimaryImageTag,
      }),
      fallback: getFallbackImageUrl(track.AlbumId, 'Primary'),
    }
  }
  return { primary: '', fallback: null }
}

function getTrackArtist(track: BaseItemDto, unknownArtistLabel: string): string {
  if (track.Artists && track.Artists.length > 0) {
    return track.Artists.join(' / ')
  }
  return track.AlbumArtist || unknownArtistLabel
}

export function AudioPlayerBar() {
  const { t } = useI18n()
  const {
    queue,
    currentIndex,
    currentTrack,
    isPlaying,
    currentTime,
    duration,
    volume,
    muted,
    repeatMode,
    shuffle,
    normalizeVolume,
    crossfadeSeconds,
    playbackRate,
    sleepTimerMode,
    sleepTimerRemainingSec,
    bookmarks,
    playbackError,
    togglePlay,
    next,
    prev,
    seek,
    setVolume,
    toggleMute,
    cycleRepeatMode,
    toggleShuffle,
    toggleNormalizeVolume,
    setCrossfadeSeconds,
    setPlaybackRate,
    setSleepTimer,
    addBookmark,
    removeBookmark,
    selectTrackAt,
    removeFromQueue,
    moveQueueItem,
    retry,
    clearError,
    close,
  } = useAudioPlayer()

  const [queueOpen, setQueueOpen] = useState(false)
  const [lyricsOpen, setLyricsOpen] = useState(false)
  const [settingsOpen, setSettingsOpen] = useState(false)
  const [speedOpen, setSpeedOpen] = useState(false)
  const [sleepOpen, setSleepOpen] = useState(false)
  const [chaptersOpen, setChaptersOpen] = useState(false)
  const [bookmarkLabel, setBookmarkLabel] = useState('')
  const [coverFailed, setCoverFailed] = useState(false)
  const activeLyricRef = useRef<HTMLButtonElement | null>(null)

  const closeAllPanels = () => {
    setQueueOpen(false)
    setLyricsOpen(false)
    setSettingsOpen(false)
    setSpeedOpen(false)
    setSleepOpen(false)
    setChaptersOpen(false)
  }

  useEffect(() => {
    setCoverFailed(false)
  }, [currentTrack?.Id])

  const { data: lyricsData, isLoading: lyricsLoading } = useQuery({
    queryKey: ['audioLyrics', currentTrack?.Id],
    queryFn: () => api.getAudioLyrics(currentTrack!.Id),
    enabled: Boolean(currentTrack?.Id),
    staleTime: 300_000,
    retry: false,
  })

  const parsedLyrics = useMemo(() => normalizeLyricsResponse(lyricsData), [lyricsData])

  const activeLyricTimeSec = useMemo(() => {
    if (parsedLyrics.length === 0) return null
    let matchedTime: number | null = null
    for (let i = 0; i < parsedLyrics.length; i++) {
      const lineTime = parsedLyrics[i].timeSec
      if (lineTime != null && lineTime <= currentTime + 0.15) {
        matchedTime = lineTime
      }
    }
    return matchedTime
  }, [parsedLyrics, currentTime])

  const activeLyricIndex = useMemo(() => {
    if (activeLyricTimeSec == null) return -1
    return parsedLyrics.findIndex(
      (line) => line.timeSec != null && Math.abs(line.timeSec - activeLyricTimeSec) < 0.005,
    )
  }, [parsedLyrics, activeLyricTimeSec])

  // 当前歌词行变化时平滑滚动至居中
  useEffect(() => {
    if (!lyricsOpen || activeLyricIndex < 0) return
    const el = activeLyricRef.current
    if (el && typeof el.scrollIntoView === 'function') {
      el.scrollIntoView({ behavior: 'smooth', block: 'center' })
    }
  }, [activeLyricIndex, lyricsOpen])

  if (!currentTrack) {
    return null
  }

  const unknownArtistLabel = t('audioBar.unknownArtist')
  const art = getTrackArtwork(currentTrack)
  const artistName = getTrackArtist(currentTrack, unknownArtistLabel)
  const effectiveDuration =
    duration > 0 ? duration : currentTrack.RunTimeTicks ? currentTrack.RunTimeTicks / 10_000_000 : 0
  const repeatLabel =
    repeatMode === 'one'
      ? t('audioBar.repeatOne')
      : repeatMode === 'all'
        ? t('audioBar.repeatAll')
        : t('audioBar.repeatOff')

  return (
    <div
      data-testid="audio-player-bar"
      className="fixed inset-x-0 bottom-0 z-40 border-t border-white/10 bg-[var(--ambra-bg-surface)]/95 shadow-2xl shadow-black/50 backdrop-blur-2xl"
    >
      {/* LRC 歌词同步滚动抽屉 */}
      {lyricsOpen && (
        <div
          data-testid="lyrics-drawer"
          className="border-b border-white/10 bg-[var(--ambra-bg-canvas)]/98 px-4 py-4 shadow-2xl backdrop-blur-2xl lg:px-8"
        >
          <div className="mx-auto max-w-3xl">
            <div className="mb-3 flex items-center justify-between border-b border-white/8 pb-2.5">
              <div className="min-w-0">
                <h3 className="truncate text-sm font-semibold text-zinc-100">
                  {t('audioBar.syncedLyricsTitle', { name: currentTrack.Name })}
                </h3>
                <p className="truncate text-xs text-zinc-400">
                  {artistName}
                  {currentTrack.Album ? ` · ${currentTrack.Album}` : ''}
                </p>
              </div>
              <button
                type="button"
                onClick={() => setLyricsOpen(false)}
                aria-label={t('audioBar.collapseLyrics')}
                className="rounded-lg p-1.5 text-zinc-400 transition-colors hover:bg-white/10 hover:text-zinc-100"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            <div className="max-h-56 space-y-1.5 overflow-y-auto px-2 py-2 text-center">
              {lyricsLoading ? (
                <div className="flex items-center justify-center gap-2 py-8 text-xs text-zinc-400">
                  <Loader2 className="h-4 w-4 animate-spin text-amber-400" />
                  <span>{t('audioBar.loadingLyrics')}</span>
                </div>
              ) : parsedLyrics.length === 0 ? (
                <p className="py-8 text-xs text-zinc-500">{t('audioBar.noLyrics')}</p>
              ) : (
                parsedLyrics.map((line, idx) => {
                  const isActive =
                    activeLyricTimeSec != null &&
                    line.timeSec != null &&
                    Math.abs(line.timeSec - activeLyricTimeSec) < 0.005
                  const isScrollAnchor = idx === activeLyricIndex
                  return (
                    <button
                      key={`${idx}-${line.timeSec ?? 'plain'}`}
                      ref={isScrollAnchor ? activeLyricRef : null}
                      type="button"
                      aria-current={isActive ? 'true' : undefined}
                      disabled={line.timeSec == null}
                      onClick={() => {
                        if (line.timeSec != null) {
                          seek(line.timeSec)
                        }
                      }}
                      className={`block w-full rounded-xl px-3 py-1.5 text-center transition-all ${
                        isActive
                          ? 'bg-amber-500/15 text-base font-semibold text-amber-300'
                          : 'text-sm text-zinc-400 hover:bg-white/[0.04] hover:text-zinc-200'
                      } ${line.timeSec != null ? 'cursor-pointer' : 'cursor-default'}`}
                    >
                      {line.text || '···'}
                    </button>
                  )
                })
              )}
            </div>
          </div>
        </div>
      )}

      {/* 播放队列弹层 */}
      {queueOpen && (
        <div
          data-testid="queue-popover"
          className="fixed bottom-24 right-4 z-50 w-80 max-w-[calc(100vw-2rem)] overflow-hidden rounded-2xl border border-white/12 bg-[var(--ambra-bg-panel)]/98 shadow-2xl backdrop-blur-2xl sm:w-96"
        >
          <div className="flex items-center justify-between border-b border-white/8 px-4 py-3">
            <div className="flex items-center gap-2">
              <ListMusic className="h-4 w-4 text-amber-400" />
              <span className="text-sm font-semibold text-zinc-100">
                {t('audioBar.queueCount', { count: queue.length })}
              </span>
            </div>
            <button
              type="button"
              onClick={() => setQueueOpen(false)}
              aria-label={t('audioBar.closeQueue')}
              className="rounded-lg p-1 text-zinc-400 hover:bg-white/10 hover:text-zinc-100"
            >
              <X className="h-4 w-4" />
            </button>
          </div>
          <div className="max-h-72 divide-y divide-white/5 overflow-y-auto p-1.5">
            {queue.map((track, idx) => {
              const isCurrent = idx === currentIndex
              return (
                <div
                  key={`${track.Id}-${idx}`}
                  className={`group flex items-center gap-2.5 rounded-xl px-2.5 py-2 transition-colors ${
                    isCurrent
                      ? 'bg-amber-500/15 text-amber-300'
                      : 'text-zinc-300 hover:bg-white/[0.05]'
                  }`}
                >
                  <button
                    type="button"
                    onClick={() => selectTrackAt(idx)}
                    className="flex min-w-0 flex-1 items-center gap-2.5 text-left"
                  >
                    <span className="w-5 shrink-0 text-center text-xs text-zinc-500">
                      {isCurrent ? '▶' : idx + 1}
                    </span>
                    <div className="min-w-0 flex-1">
                      <p className="truncate text-xs font-medium">{track.Name}</p>
                      <p className="truncate text-[11px] text-zinc-500">
                        {getTrackArtist(track, unknownArtistLabel)}
                      </p>
                    </div>
                  </button>
                  {track.RunTimeTicks ? (
                    <span className="shrink-0 text-[11px] text-zinc-500">
                      {formatAudioTime(track.RunTimeTicks / 10_000_000)}
                    </span>
                  ) : null}
                  <div className="flex items-center gap-0.5">
                    <button
                      type="button"
                      disabled={idx === 0}
                      onClick={() => moveQueueItem(idx, idx - 1)}
                      aria-label={t('audioBar.moveUp', { name: track.Name })}
                      className="rounded-md p-1 text-zinc-500 transition-colors hover:bg-white/10 hover:text-zinc-200 disabled:opacity-25"
                    >
                      <ArrowUp className="h-3 w-3" />
                    </button>
                    <button
                      type="button"
                      disabled={idx === queue.length - 1}
                      onClick={() => moveQueueItem(idx, idx + 1)}
                      aria-label={t('audioBar.moveDown', { name: track.Name })}
                      className="rounded-md p-1 text-zinc-500 transition-colors hover:bg-white/10 hover:text-zinc-200 disabled:opacity-25"
                    >
                      <ArrowDown className="h-3 w-3" />
                    </button>
                    <button
                      type="button"
                      onClick={() => removeFromQueue(idx)}
                      aria-label={t('audioBar.removeFromQueue', { name: track.Name })}
                      className="rounded-md p-1 text-zinc-500 opacity-70 transition-opacity hover:bg-red-500/15 hover:text-red-400 sm:opacity-0 sm:group-hover:opacity-100"
                    >
                      <Trash2 className="h-3.5 w-3.5" />
                    </button>
                  </div>
                </div>
              )
            })}
          </div>
        </div>
      )}

      {/* 音频高级设置弹层（响度均衡与无缝/淡入淡出） */}
      {settingsOpen && (
        <div
          data-testid="audio-settings-popover"
          className="fixed bottom-24 right-4 z-50 w-72 max-w-[calc(100vw-2rem)] overflow-hidden rounded-2xl border border-white/12 bg-[var(--ambra-bg-panel)]/98 p-4 shadow-2xl backdrop-blur-2xl"
        >
          <div className="mb-3 flex items-center justify-between border-b border-white/8 pb-2">
            <div className="flex items-center gap-2">
              <SlidersHorizontal className="h-4 w-4 text-amber-400" />
              <span className="text-sm font-semibold text-zinc-100">
                {t('audioBar.audioSettingsTitle')}
              </span>
            </div>
            <button
              type="button"
              onClick={() => setSettingsOpen(false)}
              aria-label={t('common.close')}
              className="rounded-lg p-1 text-zinc-400 hover:bg-white/10 hover:text-zinc-100"
            >
              <X className="h-4 w-4" />
            </button>
          </div>

          <div className="space-y-4">
            <div className="flex items-center justify-between gap-3">
              <div className="min-w-0">
                <p className="text-xs font-medium text-zinc-100">
                  {t('audioBar.normalizeVolumeLabel')}
                </p>
                <p className="mt-0.5 text-[11px] text-zinc-400">
                  {t('audioBar.normalizeVolumeDesc')}
                </p>
              </div>
              <button
                type="button"
                role="switch"
                aria-checked={normalizeVolume}
                data-testid="audio-normalize-toggle"
                onClick={toggleNormalizeVolume}
                className={`relative inline-flex h-5 w-9 shrink-0 items-center rounded-full transition-colors ${
                  normalizeVolume ? 'bg-amber-500' : 'bg-zinc-700'
                }`}
              >
                <span
                  className={`inline-block h-3.5 w-3.5 rounded-full bg-white transition-transform ${
                    normalizeVolume ? 'translate-x-4.5' : 'translate-x-1'
                  }`}
                />
              </button>
            </div>

            <div>
              <p className="text-xs font-medium text-zinc-100">{t('audioBar.crossfadeLabel')}</p>
              <p className="mt-0.5 text-[11px] text-zinc-400">{t('audioBar.crossfadeDesc')}</p>
              <div className="mt-2 grid grid-cols-4 gap-1.5">
                {([0, 2, 4, 6] as CrossfadeDuration[]).map((sec) => {
                  const active = crossfadeSeconds === sec
                  return (
                    <button
                      key={sec}
                      type="button"
                      data-testid={`audio-crossfade-${sec}`}
                      aria-pressed={active}
                      onClick={() => setCrossfadeSeconds(sec)}
                      className={`rounded-lg px-2 py-1.5 text-xs font-medium transition-colors ${
                        active
                          ? 'bg-amber-500 text-zinc-950'
                          : 'border border-white/10 bg-white/[0.04] text-zinc-300 hover:bg-white/10'
                      }`}
                    >
                      {sec === 0 ? t('audioBar.gaplessShort') : `${sec}s`}
                    </button>
                  )
                })}
              </div>
            </div>
          </div>
        </div>
      )}

      {/* 倍速选择弹层 */}
      {speedOpen && (
        <div
          data-testid="audio-speed-popover"
          className="fixed bottom-24 right-4 z-50 w-56 max-w-[calc(100vw-2rem)] overflow-hidden rounded-2xl border border-white/12 bg-[var(--ambra-bg-panel)]/98 p-3 shadow-2xl backdrop-blur-2xl"
        >
          <div className="mb-2.5 flex items-center justify-between border-b border-white/8 pb-2">
            <div className="flex items-center gap-2">
              <Gauge className="h-4 w-4 text-amber-400" />
              <span className="text-xs font-semibold text-zinc-100">
                {t('audioBar.playbackSpeed')}
              </span>
            </div>
            <button
              type="button"
              onClick={() => setSpeedOpen(false)}
              aria-label={t('common.close')}
              className="rounded-lg p-1 text-zinc-400 hover:bg-white/10 hover:text-zinc-100"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          </div>
          <div className="grid grid-cols-3 gap-1.5">
            {AUDIO_PLAYBACK_RATES.map((rate) => {
              const active = playbackRate === rate
              return (
                <button
                  key={rate}
                  type="button"
                  data-testid={`audio-speed-option-${rate}`}
                  aria-pressed={active}
                  onClick={() => {
                    setPlaybackRate(rate)
                    setSpeedOpen(false)
                  }}
                  className={`rounded-lg px-2 py-1.5 text-xs font-medium transition-colors ${
                    active
                      ? 'bg-amber-500 font-semibold text-zinc-950'
                      : 'border border-white/10 bg-white/[0.04] text-zinc-200 hover:bg-white/10'
                  }`}
                >
                  {rate}x
                </button>
              )
            })}
          </div>
        </div>
      )}

      {/* 睡眠定时弹层 */}
      {sleepOpen && (
        <div
          data-testid="audio-sleep-timer-popover"
          className="fixed bottom-24 right-4 z-50 w-64 max-w-[calc(100vw-2rem)] overflow-hidden rounded-2xl border border-white/12 bg-[var(--ambra-bg-panel)]/98 p-3 shadow-2xl backdrop-blur-2xl"
        >
          <div className="mb-2.5 flex items-center justify-between border-b border-white/8 pb-2">
            <div className="flex items-center gap-2">
              <Moon className="h-4 w-4 text-amber-400" />
              <span className="text-xs font-semibold text-zinc-100">
                {t('audioBar.sleepTimer')}
              </span>
            </div>
            <button
              type="button"
              onClick={() => setSleepOpen(false)}
              aria-label={t('common.close')}
              className="rounded-lg p-1 text-zinc-400 hover:bg-white/10 hover:text-zinc-100"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          </div>
          <div className="space-y-1">
            {(
              [
                { value: 'off' as SleepTimerMode, label: t('audioBar.sleepOff') },
                { value: 15 as SleepTimerMode, label: t('audioBar.sleepMinutes', { min: 15 }) },
                { value: 30 as SleepTimerMode, label: t('audioBar.sleepMinutes', { min: 30 }) },
                { value: 45 as SleepTimerMode, label: t('audioBar.sleepMinutes', { min: 45 }) },
                { value: 60 as SleepTimerMode, label: t('audioBar.sleepMinutes', { min: 60 }) },
              ] as Array<{ value: SleepTimerMode; label: string }>
            )
              .concat(
                (currentTrack.Chapters?.length ?? 0) > 0
                  ? [{ value: 'chapter' as SleepTimerMode, label: t('audioBar.sleepEndOfChapter') }]
                  : [],
              )
              .map((opt) => {
                const active = sleepTimerMode === opt.value
                return (
                  <button
                    key={String(opt.value)}
                    type="button"
                    data-testid={`audio-sleep-option-${opt.value}`}
                    aria-pressed={active}
                    onClick={() => {
                      setSleepTimer(opt.value)
                      setSleepOpen(false)
                    }}
                    className={`flex w-full items-center justify-between rounded-xl px-3 py-1.5 text-left text-xs transition-colors ${
                      active
                        ? 'bg-amber-500/20 font-semibold text-amber-300'
                        : 'text-zinc-200 hover:bg-white/8'
                    }`}
                  >
                    <span>{opt.label}</span>
                    {active && sleepTimerRemainingSec !== null && (
                      <span className="font-mono text-[11px] text-amber-300">
                        {formatAudioTime(sleepTimerRemainingSec)}
                      </span>
                    )}
                  </button>
                )
              })}
          </div>
        </div>
      )}

      {/* 章节与书签弹层 */}
      {chaptersOpen && (
        <div
          data-testid="audio-chapters-popover"
          className="fixed bottom-24 right-4 z-50 w-80 max-w-[calc(100vw-2rem)] overflow-hidden rounded-2xl border border-white/12 bg-[var(--ambra-bg-panel)]/98 shadow-2xl backdrop-blur-2xl sm:w-96"
        >
          <div className="flex items-center justify-between border-b border-white/8 px-4 py-3">
            <div className="flex items-center gap-2">
              <Bookmark className="h-4 w-4 text-amber-400" />
              <span className="text-sm font-semibold text-zinc-100">
                {t('audioBar.chaptersAndBookmarks')}
              </span>
            </div>
            <button
              type="button"
              onClick={() => setChaptersOpen(false)}
              aria-label={t('common.close')}
              className="rounded-lg p-1 text-zinc-400 hover:bg-white/10 hover:text-zinc-100"
            >
              <X className="h-4 w-4" />
            </button>
          </div>

          <div className="max-h-80 space-y-3 overflow-y-auto p-3">
            {/* Chapters list */}
            {currentTrack.Chapters && currentTrack.Chapters.length > 0 && (
              <div className="space-y-1">
                <p className="px-1 text-[11px] font-semibold uppercase tracking-wider text-zinc-400">
                  {t('audioBar.chaptersCount', { count: currentTrack.Chapters.length })}
                </p>
                {currentTrack.Chapters.map((ch, idx) => {
                  const startSec = ch.StartPositionTicks / 10_000_000
                  const nextCh = currentTrack.Chapters?.[idx + 1]
                  const nextSec = nextCh ? nextCh.StartPositionTicks / 10_000_000 : Infinity
                  const isActive = currentTime >= startSec - 0.25 && currentTime < nextSec
                  return (
                    <button
                      key={`${ch.StartPositionTicks}-${idx}`}
                      type="button"
                      data-testid={`audio-chapter-item-${idx}`}
                      onClick={() => seek(startSec)}
                      className={`flex w-full items-center justify-between gap-2 rounded-xl px-2.5 py-2 text-left text-xs transition-colors ${
                        isActive
                          ? 'bg-amber-500/20 font-semibold text-amber-300'
                          : 'text-zinc-200 hover:bg-white/8'
                      }`}
                    >
                      <span className="truncate">
                        {ch.Name || t('audioBar.chapterFallback', { index: idx + 1 })}
                      </span>
                      <span className="shrink-0 font-mono text-[11px] text-zinc-400">
                        {formatAudioTime(startSec)}
                      </span>
                    </button>
                  )
                })}
              </div>
            )}

            {/* Bookmarks section */}
            <div className="space-y-2 border-t border-white/8 pt-2.5">
              <p className="px-1 text-[11px] font-semibold uppercase tracking-wider text-zinc-400">
                {t('audioBar.bookmarksCount', { count: bookmarks.length })}
              </p>

              <form
                onSubmit={(e) => {
                  e.preventDefault()
                  addBookmark(bookmarkLabel)
                  setBookmarkLabel('')
                }}
                className="flex items-center gap-1.5"
              >
                <input
                  type="text"
                  data-testid="audio-bookmark-label-input"
                  value={bookmarkLabel}
                  onChange={(e) => setBookmarkLabel(e.target.value)}
                  placeholder={t('audioBar.bookmarkPlaceholder')}
                  className="min-w-0 flex-1 rounded-lg border border-white/15 bg-black/40 px-2.5 py-1.5 text-xs text-zinc-100 placeholder-zinc-500 focus:border-amber-400/60 focus:outline-none"
                />
                <button
                  type="submit"
                  data-testid="audio-add-bookmark-btn"
                  className="inline-flex shrink-0 items-center gap-1 rounded-lg bg-amber-500 px-2.5 py-1.5 text-xs font-semibold text-zinc-950 hover:bg-amber-400"
                >
                  <Plus className="h-3.5 w-3.5" />
                  <span>{t('audioBar.addBookmark')}</span>
                </button>
              </form>

              {bookmarks.length === 0 ? (
                <p className="py-2 text-center text-xs text-zinc-500">
                  {t('audioBar.noBookmarks')}
                </p>
              ) : (
                <div className="space-y-1">
                  {bookmarks.map((bm) => (
                    <div
                      key={bm.id}
                      data-testid={`audio-bookmark-item-${bm.id}`}
                      className="flex items-center gap-2 rounded-xl border border-white/8 bg-white/[0.03] px-2.5 py-1.5"
                    >
                      <button
                        type="button"
                        onClick={() => seek(bm.positionSec)}
                        className="flex min-w-0 flex-1 items-center justify-between gap-2 text-left text-xs text-zinc-200 hover:text-amber-300"
                      >
                        <span className="truncate">{bm.label}</span>
                        <span className="shrink-0 font-mono text-[11px] text-amber-400">
                          {formatAudioTime(bm.positionSec)}
                        </span>
                      </button>
                      <button
                        type="button"
                        data-testid={`audio-bookmark-delete-${bm.id}`}
                        onClick={() => removeBookmark(bm.id)}
                        aria-label={t('audioBar.deleteBookmark')}
                        className="rounded-md p-1 text-zinc-500 hover:bg-red-500/15 hover:text-red-400"
                      >
                        <Trash2 className="h-3.5 w-3.5" />
                      </button>
                    </div>
                  ))}
                </div>
              )}
            </div>
          </div>
        </div>
      )}

      {/* 音频播放错误提示条 */}
      {playbackError && (
        <div
          data-testid="audio-playback-error"
          role="alert"
          className="flex items-center justify-between gap-3 border-b border-red-500/25 bg-red-500/12 px-4 py-1.5 text-xs text-red-200 lg:px-6"
        >
          <div className="flex min-w-0 items-center gap-2">
            <AlertCircle className="h-3.5 w-3.5 shrink-0 text-red-400" />
            <span className="truncate">{playbackError}</span>
          </div>
          <div className="flex shrink-0 items-center gap-1.5">
            <button
              type="button"
              onClick={retry}
              className="inline-flex items-center gap-1 rounded-md bg-red-500/20 px-2 py-0.5 text-[11px] font-medium text-red-100 transition-colors hover:bg-red-500/35"
            >
              <RotateCw className="h-3 w-3" />
              <span>{t('audioBar.retry')}</span>
            </button>
            <button
              type="button"
              onClick={clearError}
              aria-label={t('audioBar.dismissError')}
              className="rounded-md p-0.5 text-red-300 transition-colors hover:bg-red-500/20 hover:text-red-100"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          </div>
        </div>
      )}

      {/* 底部主控制栏 */}
      <div className="mx-auto flex max-w-screen-2xl flex-wrap items-center justify-between gap-3 px-4 py-2.5 lg:flex-nowrap lg:px-6">
        {/* 左侧：封面与曲目信息 */}
        <div className="flex min-w-0 items-center gap-3 lg:w-72">
          <div className="flex h-11 w-11 shrink-0 items-center justify-center overflow-hidden rounded-xl bg-zinc-900 ring-1 ring-white/10">
            {art.primary && !coverFailed ? (
              <img
                src={art.primary}
                alt={currentTrack.Name}
                onError={(e) => {
                  const el = e.currentTarget
                  if (art.fallback && !el.dataset.fallbackApplied && el.src !== art.fallback) {
                    el.dataset.fallbackApplied = '1'
                    el.src = art.fallback
                    return
                  }
                  setCoverFailed(true)
                }}
                className="h-full w-full object-cover"
              />
            ) : (
              <Music className="h-5 w-5 text-amber-400/80" />
            )}
          </div>
          <div className="min-w-0">
            <Link
              to={`/item/${currentTrack.AlbumId || currentTrack.Id}`}
              className="block truncate text-sm font-semibold text-zinc-100 transition-colors hover:text-amber-300"
              title={currentTrack.Name}
            >
              {currentTrack.Name}
            </Link>
            <p className="truncate text-xs text-zinc-400">
              {artistName}
              {currentTrack.Album ? ` · ${currentTrack.Album}` : ''}
            </p>
          </div>
        </div>

        {/* 中央：播控按钮与可拖动进度条 */}
        <div className="flex w-full flex-col items-center gap-1.5 lg:max-w-xl lg:flex-1">
          <div className="flex items-center gap-2">
            <button
              type="button"
              onClick={toggleShuffle}
              aria-label={t('audioBar.shuffle')}
              title={shuffle ? t('audioBar.shuffleEnabled') : t('audioBar.enableShuffle')}
              className={`rounded-lg p-1.5 transition-colors ${
                shuffle
                  ? 'bg-amber-500/15 text-amber-400'
                  : 'text-zinc-400 hover:bg-white/8 hover:text-zinc-100'
              }`}
            >
              <Shuffle className="h-3.5 w-3.5" />
            </button>
            <button
              type="button"
              onClick={prev}
              aria-label={t('audioBar.prevTrack')}
              title={t('audioBar.prevTrack')}
              className="rounded-lg p-1.5 text-zinc-300 transition-colors hover:bg-white/8 hover:text-white"
            >
              <SkipBack className="h-4 w-4" />
            </button>
            <button
              type="button"
              onClick={togglePlay}
              aria-label={isPlaying ? t('audioBar.pause') : t('audioBar.play')}
              title={isPlaying ? t('audioBar.pause') : t('audioBar.play')}
              className="flex h-9 w-9 items-center justify-center rounded-full bg-amber-500 text-zinc-950 shadow-md shadow-amber-500/30 transition-transform hover:bg-amber-400 active:scale-95"
            >
              {isPlaying ? (
                <Pause className="h-4 w-4 fill-current" />
              ) : (
                <Play className="ml-0.5 h-4 w-4 fill-current" />
              )}
            </button>
            <button
              type="button"
              onClick={next}
              aria-label={t('audioBar.nextTrack')}
              title={t('audioBar.nextTrack')}
              className="rounded-lg p-1.5 text-zinc-300 transition-colors hover:bg-white/8 hover:text-white"
            >
              <SkipForward className="h-4 w-4" />
            </button>
            <button
              type="button"
              onClick={cycleRepeatMode}
              aria-label={t('audioBar.repeatModeAria', { mode: repeatLabel })}
              title={repeatLabel}
              className={`rounded-lg p-1.5 transition-colors ${
                repeatMode !== 'off'
                  ? 'bg-amber-500/15 text-amber-400'
                  : 'text-zinc-400 hover:bg-white/8 hover:text-zinc-100'
              }`}
            >
              {repeatMode === 'one' ? (
                <Repeat1 className="h-3.5 w-3.5" />
              ) : (
                <Repeat className="h-3.5 w-3.5" />
              )}
            </button>
          </div>

          <div className="flex w-full items-center gap-2.5 text-[11px] tabular-nums text-zinc-400">
            <span className="w-10 text-right">{formatAudioTime(currentTime)}</span>
            <input
              type="range"
              aria-label={t('audioBar.seekProgress')}
              min={0}
              max={effectiveDuration > 0 ? effectiveDuration : 100}
              step={0.5}
              value={Math.min(currentTime, effectiveDuration > 0 ? effectiveDuration : 100)}
              onChange={(e) => seek(Number(e.target.value))}
              className="h-1 flex-1 cursor-pointer accent-amber-500"
            />
            <span className="w-10">{formatAudioTime(effectiveDuration)}</span>
          </div>
        </div>

        {/* 右侧：倍速、定时、章节/书签、投屏、歌词、播放队列、设置、音量与关闭 */}
        <div className="flex w-full flex-wrap items-center justify-end gap-1 lg:w-auto">
          <button
            type="button"
            data-testid="audio-speed-btn"
            onClick={() => {
              const nextOpen = !speedOpen
              closeAllPanels()
              setSpeedOpen(nextOpen)
            }}
            aria-label={t('audioBar.playbackSpeed')}
            title={t('audioBar.playbackSpeed')}
            className={`inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-lg px-2 py-1.5 font-mono text-xs font-medium transition-colors ${
              speedOpen || playbackRate !== 1
                ? 'bg-amber-500/20 text-amber-300 ring-1 ring-amber-400/40'
                : 'text-zinc-300 hover:bg-white/8 hover:text-white'
            }`}
          >
            <span>{playbackRate}x</span>
          </button>

          <button
            type="button"
            data-testid="audio-sleep-timer-btn"
            onClick={() => {
              const nextOpen = !sleepOpen
              closeAllPanels()
              setSleepOpen(nextOpen)
            }}
            aria-label={t('audioBar.sleepTimer')}
            title={t('audioBar.sleepTimer')}
            className={`inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-lg px-2 py-1.5 text-xs font-medium transition-colors ${
              sleepOpen || sleepTimerMode !== 'off'
                ? 'bg-amber-500/20 text-amber-300 ring-1 ring-amber-400/40'
                : 'text-zinc-300 hover:bg-white/8 hover:text-white'
            }`}
          >
            <Moon className="h-3.5 w-3.5 shrink-0" />
            {sleepTimerMode !== 'off' && sleepTimerRemainingSec !== null && (
              <span
                data-testid="audio-sleep-timer-badge"
                className="font-mono text-[11px] tabular-nums"
              >
                {formatAudioTime(sleepTimerRemainingSec)}
              </span>
            )}
          </button>

          <button
            type="button"
            data-testid="audio-chapters-btn"
            onClick={() => {
              const nextOpen = !chaptersOpen
              closeAllPanels()
              setChaptersOpen(nextOpen)
            }}
            aria-label={t('audioBar.chaptersAndBookmarks')}
            title={t('audioBar.chaptersAndBookmarks')}
            className={`inline-flex items-center gap-1 rounded-lg p-1.5 text-xs font-medium transition-colors ${
              chaptersOpen || bookmarks.length > 0
                ? 'bg-amber-500/20 text-amber-300 ring-1 ring-amber-400/40'
                : 'text-zinc-300 hover:bg-white/8 hover:text-white'
            }`}
          >
            <Bookmark className="h-3.5 w-3.5" />
          </button>

          <CastButton
            itemId={currentTrack.Id}
            itemName={currentTrack.Name}
            currentPositionTicks={Math.floor(currentTime * 10_000_000)}
            compact
          />

          <button
            type="button"
            onClick={() => {
              const nextOpen = !lyricsOpen
              closeAllPanels()
              setLyricsOpen(nextOpen)
            }}
            aria-label={t('audioBar.syncedLyrics')}
            title={t('audioBar.syncedLyrics')}
            className={`inline-flex items-center gap-1 rounded-lg px-2 py-1.5 text-xs font-medium transition-colors ${
              lyricsOpen
                ? 'bg-amber-500/20 text-amber-300 ring-1 ring-amber-400/40'
                : 'text-zinc-300 hover:bg-white/8 hover:text-white'
            }`}
          >
            <FileText className="h-3.5 w-3.5" />
            <span className="hidden sm:inline">{t('audioBar.lyricsShort')}</span>
          </button>

          <button
            type="button"
            onClick={() => {
              const nextOpen = !queueOpen
              closeAllPanels()
              setQueueOpen(nextOpen)
            }}
            aria-label={t('audioBar.queue')}
            title={t('audioBar.queue')}
            className={`inline-flex items-center gap-1 rounded-lg px-2 py-1.5 text-xs font-medium transition-colors ${
              queueOpen
                ? 'bg-amber-500/20 text-amber-300 ring-1 ring-amber-400/40'
                : 'text-zinc-300 hover:bg-white/8 hover:text-white'
            }`}
          >
            <ListMusic className="h-3.5 w-3.5" />
            <span className="hidden sm:inline">{queue.length}</span>
          </button>

          <button
            type="button"
            data-testid="audio-settings-btn"
            onClick={() => {
              const nextOpen = !settingsOpen
              closeAllPanels()
              setSettingsOpen(nextOpen)
            }}
            aria-label={t('audioBar.audioSettingsTitle')}
            title={t('audioBar.audioSettingsTitle')}
            className={`inline-flex items-center gap-1 rounded-lg p-1.5 text-xs font-medium transition-colors ${
              settingsOpen || normalizeVolume || crossfadeSeconds > 0
                ? 'bg-amber-500/20 text-amber-300 ring-1 ring-amber-400/40'
                : 'text-zinc-300 hover:bg-white/8 hover:text-white'
            }`}
          >
            <SlidersHorizontal className="h-3.5 w-3.5" />
          </button>

          <div className="hidden items-center gap-1.5 sm:flex">
            <button
              type="button"
              onClick={toggleMute}
              aria-label={muted || volume === 0 ? t('audioBar.unmute') : t('audioBar.mute')}
              title={muted || volume === 0 ? t('audioBar.unmute') : t('audioBar.mute')}
              className="rounded-lg p-1.5 text-zinc-400 transition-colors hover:bg-white/8 hover:text-zinc-100"
            >
              {muted || volume === 0 ? (
                <VolumeX className="h-4 w-4" />
              ) : (
                <Volume2 className="h-4 w-4" />
              )}
            </button>
            <input
              type="range"
              aria-label={t('audioBar.volume')}
              min={0}
              max={1}
              step={0.05}
              value={muted ? 0 : volume}
              onChange={(e) => setVolume(Number(e.target.value))}
              className="h-1 w-20 cursor-pointer accent-amber-500"
            />
          </div>

          <button
            type="button"
            onClick={() => close()}
            aria-label={t('audioBar.closePlayerAria')}
            title={t('audioBar.closePlayerTitle')}
            className="rounded-lg p-1.5 text-zinc-400 transition-colors hover:bg-red-500/15 hover:text-red-400"
          >
            <X className="h-4 w-4" />
          </button>
        </div>
      </div>
    </div>
  )
}
