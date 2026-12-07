import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from 'react'
import { api, getAudioStreamUrl, getImageUrl, getStoredAuth } from '../api/client'
import type { BaseItemDto } from '../api/types'
import { useI18n } from '../i18n/I18nContext'
import { useAuth } from './AuthContext'
import { useWebSocket } from './WebSocketContext'

export type RepeatMode = 'off' | 'all' | 'one'
export type CrossfadeDuration = 0 | 2 | 4 | 6
export const AUDIO_PLAYBACK_RATES = [0.75, 1, 1.25, 1.5, 1.75, 2] as const
export type AudioPlaybackRate = (typeof AUDIO_PLAYBACK_RATES)[number]
export type SleepTimerMode = 'off' | 15 | 30 | 45 | 60 | 'chapter'

export interface AudioBookmark {
  id: string
  itemId: string
  positionSec: number
  label: string
  createdAt: number
}

const AUDIO_QUEUE_STORAGE_PREFIX = 'ambra_audio_queue_v1_'
const AUDIO_NORMALIZE_STORAGE_KEY = 'ambra_audio_normalize_v1'
const AUDIO_CROSSFADE_STORAGE_KEY = 'ambra_audio_crossfade_v1'
const AUDIO_PLAYBACK_RATE_STORAGE_KEY = 'ambra_audio_playback_rate'
const AUDIOBOOK_RATE_STORAGE_PREFIX = 'ambra_audiobook_rate_'
const AUDIO_BOOKMARKS_STORAGE_PREFIX = 'ambra_audio_bookmarks_v1_'

function sanitizePlaybackRate(raw: unknown): number {
  const num = Number(raw)
  if (
    Number.isFinite(num) &&
    (AUDIO_PLAYBACK_RATES as readonly number[]).includes(num)
  ) {
    return num
  }
  return 1
}

function loadStoredPlaybackRate(track?: BaseItemDto | null): number {
  if (typeof window === 'undefined') return 1
  try {
    if (track?.Type === 'AudioBook' && track.Id) {
      const perBook = window.localStorage.getItem(`${AUDIOBOOK_RATE_STORAGE_PREFIX}${track.Id}`)
      if (perBook !== null) {
        return sanitizePlaybackRate(perBook)
      }
    }
    const globalRaw = window.localStorage.getItem(AUDIO_PLAYBACK_RATE_STORAGE_KEY)
    if (globalRaw !== null) {
      return sanitizePlaybackRate(globalRaw)
    }
    return 1
  } catch {
    return 1
  }
}

function loadStoredBookmarks(itemId: string | null): AudioBookmark[] {
  if (!itemId || typeof window === 'undefined') return []
  try {
    const raw = window.localStorage.getItem(`${AUDIO_BOOKMARKS_STORAGE_PREFIX}${itemId}`)
    if (!raw) return []
    const parsed = JSON.parse(raw)
    if (!Array.isArray(parsed)) return []
    return parsed.filter(
      (b): b is AudioBookmark =>
        Boolean(
          b &&
            typeof b === 'object' &&
            typeof (b as AudioBookmark).id === 'string' &&
            typeof (b as AudioBookmark).positionSec === 'number',
        ),
    )
  } catch {
    return []
  }
}

function saveStoredBookmarks(itemId: string, list: AudioBookmark[]): void {
  if (typeof window === 'undefined') return
  try {
    const key = `${AUDIO_BOOKMARKS_STORAGE_PREFIX}${itemId}`
    if (list.length === 0) {
      window.localStorage.removeItem(key)
    } else {
      window.localStorage.setItem(key, JSON.stringify(list))
    }
  } catch {
    // ignore storage errors
  }
}

function loadStoredNormalizeVolume(): boolean {
  if (typeof window === 'undefined') return false
  try {
    return window.localStorage.getItem(AUDIO_NORMALIZE_STORAGE_KEY) === '1'
  } catch {
    return false
  }
}

function loadStoredCrossfadeSeconds(): CrossfadeDuration {
  if (typeof window === 'undefined') return 0
  try {
    const raw = Number(window.localStorage.getItem(AUDIO_CROSSFADE_STORAGE_KEY))
    if (raw === 2 || raw === 4 || raw === 6) return raw
    return 0
  } catch {
    return 0
  }
}

function getQueueStorageKey(userId: string): string {
  return `${AUDIO_QUEUE_STORAGE_PREFIX}${userId}`
}

function loadPersistedAudioQueue(userId: string | null): {
  queue: BaseItemDto[]
  currentIndex: number
} {
  if (!userId || typeof window === 'undefined') return { queue: [], currentIndex: -1 }
  try {
    const raw = window.localStorage.getItem(getQueueStorageKey(userId))
    if (!raw) return { queue: [], currentIndex: -1 }
    const parsed = JSON.parse(raw) as { queue?: unknown; currentIndex?: unknown }
    if (!Array.isArray(parsed.queue) || parsed.queue.length === 0) {
      return { queue: [], currentIndex: -1 }
    }
    const validQueue = parsed.queue.filter(
      (item): item is BaseItemDto =>
        Boolean(item && typeof item === 'object' && typeof (item as BaseItemDto).Id === 'string'),
    )
    if (validQueue.length === 0) return { queue: [], currentIndex: -1 }
    const idx =
      typeof parsed.currentIndex === 'number' &&
      parsed.currentIndex >= 0 &&
      parsed.currentIndex < validQueue.length
        ? parsed.currentIndex
        : 0
    return { queue: validQueue, currentIndex: idx }
  } catch {
    return { queue: [], currentIndex: -1 }
  }
}

export interface AudioPlayerContextValue {
  queue: BaseItemDto[]
  currentIndex: number
  currentTrack: BaseItemDto | null
  isPlaying: boolean
  currentTime: number
  duration: number
  volume: number
  muted: boolean
  repeatMode: RepeatMode
  shuffle: boolean
  normalizeVolume: boolean
  crossfadeSeconds: CrossfadeDuration
  playbackRate: number
  sleepTimerMode: SleepTimerMode
  sleepTimerRemainingSec: number | null
  bookmarks: AudioBookmark[]
  playbackError: string | null
  playTrack: (track: BaseItemDto, queue?: BaseItemDto[]) => void
  playQueue: (tracks: BaseItemDto[], startIndex?: number) => void
  playNext: (track: BaseItemDto) => void
  moveQueueItem: (fromIdx: number, toIdx: number) => void
  togglePlay: () => void
  pause: () => void
  next: () => void
  prev: () => void
  seek: (sec: number) => void
  setVolume: (vol: number) => void
  toggleMute: () => void
  cycleRepeatMode: () => void
  toggleShuffle: () => void
  setNormalizeVolume: (enabled: boolean) => void
  toggleNormalizeVolume: () => void
  setCrossfadeSeconds: (sec: CrossfadeDuration) => void
  setPlaybackRate: (rate: number) => void
  setSleepTimer: (mode: SleepTimerMode) => void
  addBookmark: (label?: string) => AudioBookmark | null
  removeBookmark: (bookmarkId: string) => void
  selectTrackAt: (index: number) => void
  removeFromQueue: (index: number) => void
  retry: () => void
  clearError: () => void
  close: (clearStorage?: boolean) => void
}

const NOOP = () => undefined

const DEFAULT_AUDIO_CONTEXT: AudioPlayerContextValue = {
  queue: [],
  currentIndex: -1,
  currentTrack: null,
  isPlaying: false,
  currentTime: 0,
  duration: 0,
  volume: 0.85,
  muted: false,
  repeatMode: 'off',
  shuffle: false,
  normalizeVolume: false,
  crossfadeSeconds: 0,
  playbackRate: 1,
  sleepTimerMode: 'off',
  sleepTimerRemainingSec: null,
  bookmarks: [],
  playbackError: null,
  playTrack: NOOP,
  playQueue: NOOP,
  playNext: NOOP,
  moveQueueItem: NOOP,
  togglePlay: NOOP,
  pause: NOOP,
  next: NOOP,
  prev: NOOP,
  seek: NOOP,
  setVolume: NOOP,
  toggleMute: NOOP,
  cycleRepeatMode: NOOP,
  toggleShuffle: NOOP,
  setNormalizeVolume: NOOP,
  toggleNormalizeVolume: NOOP,
  setCrossfadeSeconds: NOOP,
  setPlaybackRate: NOOP,
  setSleepTimer: NOOP,
  addBookmark: () => null,
  removeBookmark: NOOP,
  selectTrackAt: NOOP,
  removeFromQueue: NOOP,
  retry: NOOP,
  clearError: NOOP,
  close: NOOP,
}

const AudioPlayerContext = createContext<AudioPlayerContextValue>(DEFAULT_AUDIO_CONTEXT)

function isAbortError(err: unknown): boolean {
  if (!err || typeof err !== 'object') return false
  const name = 'name' in err ? String((err as { name?: unknown }).name) : ''
  return name === 'AbortError'
}

export function AudioPlayerProvider({ children }: { children: ReactNode }) {
  const { auth } = useAuth()
  const { subscribePlaystate } = useWebSocket()
  const { t } = useI18n()
  const tRef = useRef(t)
  tRef.current = t
  const authUserId = auth?.userId ?? null
  const authUserIdRef = useRef<string | null>(authUserId)
  authUserIdRef.current = authUserId
  const authAccessToken = auth?.accessToken ?? null
  const authAccessTokenRef = useRef<string | null>(authAccessToken)
  authAccessTokenRef.current = authAccessToken
  const audioRef = useRef<HTMLAudioElement | null>(null)
  const preloadAudioRef = useRef<HTMLAudioElement | null>(null)
  const crossfadeActiveForRef = useRef<string | null>(null)
  const pendingHandoffTimeRef = useRef<number>(0)
  const webAudioGraphRef = useRef<{
    ctx: AudioContext
    compressor: DynamicsCompressorNode
    gain: GainNode
  } | null>(null)
  const playSeqRef = useRef<number>(0)
  const activeSessionRef = useRef<{
    itemId: string
    playSessionId: string
    lastPositionTicks: number
    userId: string | null
    accessToken: string | null
  } | null>(null)
  const initialPersisted = useMemo(() => loadPersistedAudioQueue(authUserId), []) // eslint-disable-line react-hooks/exhaustive-deps
  const suppressAutoPlayRef = useRef<boolean>(initialPersisted.queue.length > 0)
  const [queue, setQueue] = useState<BaseItemDto[]>(initialPersisted.queue)
  const [currentIndex, setCurrentIndex] = useState<number>(initialPersisted.currentIndex)
  const [isPlaying, setIsPlaying] = useState<boolean>(false)
  const [currentTime, setCurrentTime] = useState<number>(0)
  const [duration, setDuration] = useState<number>(0)
  const [volume, setVolumeState] = useState<number>(0.85)
  const [muted, setMuted] = useState<boolean>(false)
  const [repeatMode, setRepeatMode] = useState<RepeatMode>('off')
  const [shuffle, setShuffle] = useState<boolean>(false)
  const [normalizeVolume, setNormalizeVolumeState] = useState<boolean>(() =>
    loadStoredNormalizeVolume(),
  )
  const normalizeVolumeRef = useRef<boolean>(normalizeVolume)
  normalizeVolumeRef.current = normalizeVolume
  const [crossfadeSeconds, setCrossfadeSecondsState] = useState<CrossfadeDuration>(() =>
    loadStoredCrossfadeSeconds(),
  )
  const initialTrack =
    initialPersisted.currentIndex >= 0 && initialPersisted.currentIndex < initialPersisted.queue.length
      ? initialPersisted.queue[initialPersisted.currentIndex]
      : null
  const [playbackRate, setPlaybackRateState] = useState<number>(() =>
    loadStoredPlaybackRate(initialTrack),
  )
  const playbackRateRef = useRef<number>(playbackRate)
  playbackRateRef.current = playbackRate
  const [sleepTimerMode, setSleepTimerMode] = useState<SleepTimerMode>('off')
  const [sleepTimerRemainingSec, setSleepTimerRemainingSec] = useState<number | null>(null)
  const chapterEndSecRef = useRef<number | null>(null)
  const [bookmarks, setBookmarks] = useState<AudioBookmark[]>(() =>
    loadStoredBookmarks(initialTrack?.Id ?? null),
  )
  const [playbackError, setPlaybackError] = useState<string | null>(null)

  const applyWebAudioParams = useCallback(
    (
      graph: { ctx: AudioContext; compressor: DynamicsCompressorNode; gain: GainNode },
      enabled: boolean,
    ) => {
      const now = graph.ctx.currentTime ?? 0
      if (enabled) {
        graph.compressor.threshold.setValueAtTime(-18, now)
        graph.compressor.knee.setValueAtTime(12, now)
        graph.compressor.ratio.setValueAtTime(4, now)
        graph.compressor.attack.setValueAtTime(0.003, now)
        graph.compressor.release.setValueAtTime(0.25, now)
        graph.gain.gain.setValueAtTime(1.15, now)
      } else {
        graph.compressor.threshold.setValueAtTime(0, now)
        graph.compressor.knee.setValueAtTime(0, now)
        graph.compressor.ratio.setValueAtTime(1, now)
        graph.gain.gain.setValueAtTime(1, now)
      }
    },
    [],
  )

  const ensureWebAudioGraph = useCallback(
    (enabled: boolean, allowCreate = true) => {
      const audio = audioRef.current
      if (!audio || typeof window === 'undefined') return
      const AudioCtxCtor =
        window.AudioContext ||
        (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext
      if (!AudioCtxCtor) return

      if (!enabled && !webAudioGraphRef.current) {
        return
      }

      try {
        let graph = webAudioGraphRef.current
        if (!graph) {
          if (!allowCreate) return
          const ctx = new AudioCtxCtor()
          if (
            typeof ctx.createMediaElementSource !== 'function' ||
            typeof ctx.createDynamicsCompressor !== 'function' ||
            typeof ctx.createGain !== 'function'
          ) {
            return
          }
          const source = ctx.createMediaElementSource(audio)
          const compressor = ctx.createDynamicsCompressor()
          const gain = ctx.createGain()
          source.connect(compressor)
          compressor.connect(gain)
          gain.connect(ctx.destination)
          graph = { ctx, compressor, gain }
          webAudioGraphRef.current = graph
        }

        applyWebAudioParams(graph, enabled)
        if (graph.ctx.state === 'suspended') {
          void graph.ctx.resume().catch(() => undefined)
        }
      } catch {
        // Graceful fallback when Web Audio API is unavailable or restricted
      }
    },
    [applyWebAudioParams],
  )

  const setNormalizeVolume = useCallback(
    (enabled: boolean) => {
      normalizeVolumeRef.current = enabled
      setNormalizeVolumeState(enabled)
      ensureWebAudioGraph(enabled, true)
      try {
        window.localStorage.setItem(AUDIO_NORMALIZE_STORAGE_KEY, enabled ? '1' : '0')
      } catch {
        // ignore storage errors
      }
    },
    [ensureWebAudioGraph],
  )

  const toggleNormalizeVolume = useCallback(() => {
    const nextVal = !normalizeVolumeRef.current
    normalizeVolumeRef.current = nextVal
    setNormalizeVolumeState(nextVal)
    ensureWebAudioGraph(nextVal, true)
    try {
      window.localStorage.setItem(AUDIO_NORMALIZE_STORAGE_KEY, nextVal ? '1' : '0')
    } catch {
      // ignore storage errors
    }
  }, [ensureWebAudioGraph])

  const setCrossfadeSeconds = useCallback((sec: CrossfadeDuration) => {
    const valid: CrossfadeDuration = sec === 2 || sec === 4 || sec === 6 ? sec : 0
    setCrossfadeSecondsState(valid)
    try {
      window.localStorage.setItem(AUDIO_CROSSFADE_STORAGE_KEY, String(valid))
    } catch {
      // ignore storage errors
    }
  }, [])

  const clearError = useCallback(() => {
    setPlaybackError(null)
  }, [])

  const triggerAudioPlay = useCallback(
    (audio: HTMLAudioElement) => {
      if (normalizeVolumeRef.current || webAudioGraphRef.current) {
        ensureWebAudioGraph(normalizeVolumeRef.current, true)
      }
      const seq = ++playSeqRef.current
      const playPromise = audio.play()
      if (playPromise && typeof playPromise.then === 'function') {
        playPromise
          .then(() => {
            if (seq !== playSeqRef.current) return
            setIsPlaying(true)
            setPlaybackError(null)
          })
          .catch((err: unknown) => {
            if (seq !== playSeqRef.current || isAbortError(err)) return
            setIsPlaying(false)
            const msg =
              err instanceof Error && err.message
                ? tRef.current('audio.playbackFailed', { message: err.message })
                : tRef.current('audio.playbackBlockedOrFailed')
            setPlaybackError(msg)
          })
      } else {
        setIsPlaying(true)
      }
    },
    [ensureWebAudioGraph],
  )

  // 用 ref 保存最新状态供原生 <audio> ended 事件与会话上报读取
  const stateRef = useRef({
    queue,
    currentIndex,
    repeatMode,
    shuffle,
    volume,
    muted,
  })
  stateRef.current = { queue, currentIndex, repeatMode, shuffle, volume, muted }

  const cancelCrossfade = useCallback((clearPendingHandoff = true) => {
    const deck = preloadAudioRef.current
    if (deck && (!deck.paused || crossfadeActiveForRef.current !== null)) {
      deck.pause()
    }
    crossfadeActiveForRef.current = null
    if (clearPendingHandoff) {
      pendingHandoffTimeRef.current = 0
    }
    const audio = audioRef.current
    if (audio) {
      audio.volume = Math.max(0, Math.min(1, stateRef.current.volume))
    }
  }, [])

  const reportActiveStopped = useCallback(() => {
    const active = activeSessionRef.current
    if (!active) return
    const storedAuth = getStoredAuth()
    const storedUid = storedAuth?.userId
    activeSessionRef.current = null
    const isAccountSwitch = Boolean(active.userId && storedUid && storedUid !== active.userId)
    let stopOptions: { accessToken: string } | undefined
    if (isAccountSwitch) {
      if (!active.accessToken || active.accessToken === storedAuth?.accessToken) {
        return
      }
      stopOptions = { accessToken: active.accessToken }
    } else if (!storedAuth?.accessToken) {
      return
    }
    const audio = audioRef.current
    const posTicks =
      audio && Number.isFinite(audio.currentTime) && audio.currentTime > 0
        ? Math.floor(audio.currentTime * 10_000_000)
        : active.lastPositionTicks
    const payload = {
      ItemId: active.itemId,
      MediaSourceId: active.itemId,
      PlaySessionId: active.playSessionId,
      PositionTicks: posTicks,
    }
    void (stopOptions
      ? api.reportPlaybackStopped(payload, stopOptions)
      : api.reportPlaybackStopped(payload)
    )?.catch(() => undefined)
  }, [])

  const reportActiveStart = useCallback((trackId: string) => {
    const playSessionId = `audio-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 8)}`
    const storedAuth = getStoredAuth()
    const effectiveUserId = authUserIdRef.current || storedAuth?.userId || null
    const effectiveToken =
      (storedAuth?.userId && storedAuth.userId === effectiveUserId
        ? storedAuth.accessToken
        : authAccessTokenRef.current || storedAuth?.accessToken) || null
    activeSessionRef.current = {
      itemId: trackId,
      playSessionId,
      lastPositionTicks: 0,
      userId: effectiveUserId,
      accessToken: effectiveToken,
    }
    if (!storedAuth?.accessToken) return
    void api.reportPlaybackStart({
      ItemId: trackId,
      MediaSourceId: trackId,
      PlaySessionId: playSessionId,
      PositionTicks: 0,
      IsPaused: false,
      IsMuted: stateRef.current.muted,
      VolumeLevel: Math.round(stateRef.current.volume * 100),
      PlayMethod: 'DirectStream',
    })
  }, [])

  const reportActiveProgress = useCallback((eventName?: string, forcedPaused?: boolean) => {
    const active = activeSessionRef.current
    const storedAuth = getStoredAuth()
    if (!active || !storedAuth?.accessToken) return
    if (active.userId && storedAuth.userId && storedAuth.userId !== active.userId) return
    const audio = audioRef.current
    const curSec = audio && Number.isFinite(audio.currentTime) ? audio.currentTime : 0
    const posTicks = Math.max(0, Math.floor(curSec * 10_000_000))
    active.lastPositionTicks = posTicks
    void api.reportPlaybackProgress({
      ItemId: active.itemId,
      MediaSourceId: active.itemId,
      PlaySessionId: active.playSessionId,
      PositionTicks: posTicks,
      IsPaused: forcedPaused ?? Boolean(audio?.paused),
      IsMuted: audio ? audio.muted : stateRef.current.muted,
      VolumeLevel: Math.round((audio ? audio.volume : stateRef.current.volume) * 100),
      PlayMethod: 'DirectStream',
      EventName: eventName,
    })
  }, [])

  const restartSameTrack = useCallback(
    (trackId: string) => {
      const audio = audioRef.current
      if (!audio) return
      reportActiveStopped()
      audio.currentTime = 0
      setCurrentTime(0)
      setPlaybackError(null)
      reportActiveStart(trackId)
      triggerAudioPlay(audio)
    },
    [reportActiveStart, reportActiveStopped, triggerAudioPlay],
  )

  const currentTrack = currentIndex >= 0 && currentIndex < queue.length ? queue[currentIndex] : null

  const currentTrackId = currentTrack?.Id ?? null
  const currentTrackFallbackDuration = currentTrack?.RunTimeTicks
    ? currentTrack.RunTimeTicks / 10_000_000
    : 0
  const currentTrackFallbackDurationRef = useRef(currentTrackFallbackDuration)
  currentTrackFallbackDurationRef.current = currentTrackFallbackDuration

  // 切换曲目时上报上一曲停止，加载新音频流并上报开始播放
  useEffect(() => {
    const audio = audioRef.current
    if (!audio) return

    if (!currentTrackId) {
      pendingHandoffTimeRef.current = 0
      reportActiveStopped()
      playSeqRef.current++
      audio.pause()
      audio.removeAttribute('src')
      audio.load()
      setIsPlaying(false)
      setCurrentTime(0)
      setDuration(0)
      setPlaybackError(null)
      return
    }

    if (activeSessionRef.current && activeSessionRef.current.itemId !== currentTrackId) {
      reportActiveStopped()
    }

    const streamUrl = getAudioStreamUrl(currentTrackId)
    const handoffTime = pendingHandoffTimeRef.current
    audio.src = streamUrl
    if (handoffTime > 0) {
      try {
        audio.currentTime = handoffTime
      } catch {
        // Will be applied in onLoadedMetadata once metadata is ready
      }
      setCurrentTime(handoffTime)
    } else {
      audio.currentTime = 0
      setCurrentTime(0)
    }
    setDuration(currentTrackFallbackDurationRef.current)
    setPlaybackError(null)

    if (suppressAutoPlayRef.current) {
      suppressAutoPlayRef.current = false
      return
    }

    if (!activeSessionRef.current || activeSessionRef.current.itemId !== currentTrackId) {
      reportActiveStart(currentTrackId)
    }

    triggerAudioPlay(audio)
  }, [currentTrackId, reportActiveStart, reportActiveStopped, triggerAudioPlay])

  // 播放期间每 10 秒上报一次播放进度，卸载时上报停止
  useEffect(() => {
    if (!currentTrackId || !isPlaying) return
    const timer = window.setInterval(() => {
      reportActiveProgress('TimeUpdate', false)
    }, 10_000)
    return () => window.clearInterval(timer)
  }, [currentTrackId, isPlaying, reportActiveProgress])

  useEffect(() => {
    return () => {
      reportActiveStopped()
      if (webAudioGraphRef.current) {
        const graph = webAudioGraphRef.current
        webAudioGraphRef.current = null
        if (typeof graph.ctx.close === 'function') {
          void graph.ctx.close().catch(() => undefined)
        }
      }
    }
  }, [reportActiveStopped])

  // 同步音量与静音状态
  useEffect(() => {
    const audio = audioRef.current
    if (audio) {
      audio.volume = Math.max(0, Math.min(1, volume))
      audio.muted = muted
    }
    const deck = preloadAudioRef.current
    if (deck) {
      deck.muted = muted
    }
  }, [volume, muted])

  const switchToTrackIndex = useCallback(
    (targetIdx: number) => {
      const { queue: q, currentIndex: prevIdx } = stateRef.current
      if (targetIdx < 0 || targetIdx >= q.length) return
      const prevTrack = prevIdx >= 0 && prevIdx < q.length ? q[prevIdx] : null
      const nextTrack = q[targetIdx]
      setCurrentIndex(targetIdx)
      if (prevTrack && nextTrack && prevTrack.Id === nextTrack.Id) {
        restartSameTrack(nextTrack.Id)
      }
    },
    [restartSameTrack],
  )

  const advanceNext = useCallback(
    (preserveHandoff: boolean) => {
      if (!preserveHandoff) {
        cancelCrossfade(true)
      }
      const { queue: q, currentIndex: idx, repeatMode: rep, shuffle: shuf } = stateRef.current
      if (q.length === 0) return

      if (shuf && q.length > 1) {
        let randIdx = idx
        for (let i = 0; i < 6 && randIdx === idx; i++) {
          randIdx = Math.floor(Math.random() * q.length)
        }
        switchToTrackIndex(randIdx)
        return
      }

      if (idx + 1 < q.length) {
        switchToTrackIndex(idx + 1)
      } else if (rep === 'all') {
        switchToTrackIndex(0)
      } else {
        // 播放完最后一首且未开启循环：上报停止并暂停播放
        reportActiveStopped()
        const audio = audioRef.current
        if (audio) {
          audio.pause()
        }
        setIsPlaying(false)
      }
    },
    [cancelCrossfade, reportActiveStopped, switchToTrackIndex],
  )

  const next = useCallback(() => {
    advanceNext(false)
  }, [advanceNext])

  const prev = useCallback(() => {
    cancelCrossfade(true)
    const { queue: q, currentIndex: idx, repeatMode: rep } = stateRef.current
    if (q.length === 0) return
    const audio = audioRef.current
    if (audio && audio.currentTime > 3) {
      audio.currentTime = 0
      setCurrentTime(0)
      reportActiveProgress('TimeUpdate')
      return
    }
    if (idx > 0) {
      switchToTrackIndex(idx - 1)
    } else if (rep === 'all') {
      switchToTrackIndex(q.length - 1)
    } else if (audio) {
      audio.currentTime = 0
      setCurrentTime(0)
      reportActiveProgress('TimeUpdate')
    }
  }, [cancelCrossfade, reportActiveProgress, switchToTrackIndex])

  const playQueue = useCallback(
    (tracks: BaseItemDto[], startIndex = 0) => {
      if (!tracks || tracks.length === 0) return
      const clamped = Math.max(0, Math.min(tracks.length - 1, startIndex))
      const target = tracks[clamped]
      const prevTrack =
        stateRef.current.currentIndex >= 0
          ? stateRef.current.queue[stateRef.current.currentIndex]
          : null

      setQueue(tracks)
      setCurrentIndex(clamped)

      // 如果点击的是当前已在播放的同一首曲目，确保从头或恢复播放
      if (prevTrack && target && prevTrack.Id === target.Id) {
        restartSameTrack(target.Id)
      }
    },
    [restartSameTrack],
  )

  const playTrack = useCallback(
    (track: BaseItemDto, nextQueue?: BaseItemDto[]) => {
      if (nextQueue && nextQueue.length > 0) {
        const idx = nextQueue.findIndex((item) => item.Id === track.Id)
        playQueue(nextQueue, idx >= 0 ? idx : 0)
        return
      }
      playQueue([track], 0)
    },
    [playQueue],
  )

  const pause = useCallback(() => {
    cancelCrossfade(true)
    playSeqRef.current++
    const audio = audioRef.current
    if (audio) {
      audio.pause()
    }
    setIsPlaying(false)
    reportActiveProgress('Pause', true)
  }, [cancelCrossfade, reportActiveProgress])

  const retry = useCallback(() => {
    const audio = audioRef.current
    const { queue: q, currentIndex: idx } = stateRef.current
    const track = idx >= 0 && idx < q.length ? q[idx] : null
    if (!audio || !track) return

    setPlaybackError(null)
    audio.src = getAudioStreamUrl(track.Id)
    audio.load()
    triggerAudioPlay(audio)
  }, [triggerAudioPlay])

  const togglePlay = useCallback(() => {
    const audio = audioRef.current
    if (!audio || stateRef.current.currentIndex < 0) return
    if (isPlaying) {
      cancelCrossfade(true)
      playSeqRef.current++
      audio.pause()
      setIsPlaying(false)
      reportActiveProgress('Pause', true)
    } else {
      if (normalizeVolumeRef.current || webAudioGraphRef.current) {
        ensureWebAudioGraph(normalizeVolumeRef.current, true)
      }
      const noSourceState =
        typeof HTMLMediaElement !== 'undefined' ? HTMLMediaElement.NETWORK_NO_SOURCE : 3
      if (audio.error || audio.networkState === noSourceState) {
        retry()
        return
      }
      setPlaybackError(null)
      if (!activeSessionRef.current) {
        const cur = stateRef.current.queue[stateRef.current.currentIndex]
        if (cur) reportActiveStart(cur.Id)
      } else {
        reportActiveProgress('Unpause', false)
      }
      triggerAudioPlay(audio)
    }
  }, [
    cancelCrossfade,
    ensureWebAudioGraph,
    isPlaying,
    reportActiveProgress,
    reportActiveStart,
    retry,
    triggerAudioPlay,
  ])

  const seek = useCallback(
    (sec: number) => {
      cancelCrossfade(true)
      const audio = audioRef.current
      const safeSec = Math.max(0, sec)
      if (audio) {
        try {
          audio.currentTime = safeSec
        } catch {
          // 忽略未加载完媒体时的 seek 异常
        }
      }
      setCurrentTime(safeSec)
      if (activeSessionRef.current) {
        activeSessionRef.current.lastPositionTicks = Math.floor(safeSec * 10_000_000)
        reportActiveProgress('TimeUpdate')
      }
    },
    [cancelCrossfade, reportActiveProgress],
  )

  const setVolume = useCallback((vol: number) => {
    const clamped = Math.max(0, Math.min(1, vol))
    setVolumeState(clamped)
    if (clamped > 0) {
      setMuted(false)
    }
  }, [])

  const toggleMute = useCallback(() => {
    setMuted((m) => !m)
  }, [])

  const cycleRepeatMode = useCallback(() => {
    setRepeatMode((prevMode) => {
      if (prevMode === 'off') return 'all'
      if (prevMode === 'all') return 'one'
      return 'off'
    })
  }, [])

  const toggleShuffle = useCallback(() => {
    setShuffle((s) => !s)
  }, [])

  const selectTrackAt = useCallback(
    (index: number) => {
      cancelCrossfade(true)
      switchToTrackIndex(index)
    },
    [cancelCrossfade, switchToTrackIndex],
  )

  const removeFromQueue = useCallback(
    (index: number) => {
      const { queue: prevQueue, currentIndex: prevIdx } = stateRef.current
      if (index < 0 || index >= prevQueue.length) return
      const prevTrack = prevIdx >= 0 && prevIdx < prevQueue.length ? prevQueue[prevIdx] : null
      const nextQueue = prevQueue.filter((_, i) => i !== index)
      let nextIdx: number
      if (nextQueue.length === 0) {
        nextIdx = -1
      } else if (index < prevIdx) {
        nextIdx = prevIdx - 1
      } else if (index === prevIdx) {
        nextIdx = Math.min(prevIdx, nextQueue.length - 1)
      } else {
        nextIdx = prevIdx
      }
      setQueue(nextQueue)
      setCurrentIndex(nextIdx)
      if (index === prevIdx && nextIdx >= 0) {
        const nextTrack = nextQueue[nextIdx]
        if (prevTrack && nextTrack && prevTrack.Id === nextTrack.Id) {
          restartSameTrack(nextTrack.Id)
        }
      }
    },
    [restartSameTrack],
  )

  const playNext = useCallback(
    (track: BaseItemDto) => {
      if (!track || !track.Id) return
      const { queue: prevQueue, currentIndex: prevIdx } = stateRef.current
      if (prevQueue.length === 0 || prevIdx < 0) {
        suppressAutoPlayRef.current = false
        playQueue([track], 0)
        return
      }
      const insertAt = Math.min(prevQueue.length, prevIdx + 1)
      const nextQueue = [...prevQueue]
      nextQueue.splice(insertAt, 0, track)
      setQueue(nextQueue)
    },
    [playQueue],
  )

  const moveQueueItem = useCallback((fromIdx: number, toIdx: number) => {
    const { queue: prevQueue, currentIndex: prevIdx } = stateRef.current
    if (
      fromIdx === toIdx ||
      fromIdx < 0 ||
      toIdx < 0 ||
      fromIdx >= prevQueue.length ||
      toIdx >= prevQueue.length
    ) {
      return
    }
    const nextQueue = [...prevQueue]
    const [moved] = nextQueue.splice(fromIdx, 1)
    nextQueue.splice(toIdx, 0, moved)

    let nextIdx = prevIdx
    if (prevIdx === fromIdx) {
      nextIdx = toIdx
    } else if (fromIdx < prevIdx && toIdx >= prevIdx) {
      nextIdx = prevIdx - 1
    } else if (fromIdx > prevIdx && toIdx <= prevIdx) {
      nextIdx = prevIdx + 1
    }

    setQueue(nextQueue)
    setCurrentIndex(nextIdx)
  }, [])

  const close = useCallback(
    (clearStorage = true) => {
      cancelCrossfade(true)
      reportActiveStopped()
      playSeqRef.current++
      const audio = audioRef.current
      if (audio) {
        audio.pause()
        audio.removeAttribute('src')
        audio.load()
      }
      setQueue([])
      setCurrentIndex(-1)
      setIsPlaying(false)
      setCurrentTime(0)
      setDuration(0)
      setPlaybackError(null)
      setSleepTimerMode('off')
      setSleepTimerRemainingSec(null)
      chapterEndSecRef.current = null
      if (clearStorage && authUserIdRef.current && typeof window !== 'undefined') {
        try {
          window.localStorage.removeItem(getQueueStorageKey(authUserIdRef.current))
        } catch {
          // ignore storage errors
        }
      }
    },
    [cancelCrossfade, reportActiveStopped],
  )

  const prevUserIdRef = useRef<string | null>(authUserId)

  // 持久化当前用户的播放队列到 localStorage
  useEffect(() => {
    if (!authUserId || typeof window === 'undefined') return
    if (authUserId !== prevUserIdRef.current) return
    try {
      const key = getQueueStorageKey(authUserId)
      if (queue.length === 0) {
        window.localStorage.removeItem(key)
      } else {
        window.localStorage.setItem(
          key,
          JSON.stringify({ queue: queue.slice(0, 200), currentIndex }),
        )
      }
    } catch {
      // ignore quota / storage errors
    }
  }, [authUserId, queue, currentIndex])

  // 用户退出登录或切换账号时停止播放并清空队列（退出登录时清除本地缓存，切换账号时保留目标账号缓存并恢复）
  useEffect(() => {
    const prevUserId = prevUserIdRef.current
    prevUserIdRef.current = authUserId
    if (prevUserId !== authUserId) {
      if (prevUserId && typeof window !== 'undefined' && !authUserId) {
        try {
          window.localStorage.removeItem(getQueueStorageKey(prevUserId))
        } catch {
          // ignore storage errors
        }
      }
      if (!authUserId || prevUserId !== null) {
        close(false)
      }
      if (authUserId) {
        const restored = loadPersistedAudioQueue(authUserId)
        if (restored.queue.length > 0) {
          suppressAutoPlayRef.current = true
          setQueue(restored.queue)
          setCurrentIndex(restored.currentIndex)
        }
      }
    }
  }, [authUserId, close])

  // 集成浏览器 / 系统级 Media Session API
  useEffect(() => {
    if (typeof navigator === 'undefined' || !('mediaSession' in navigator) || !navigator.mediaSession) {
      return
    }
    const ms = navigator.mediaSession
    if (!currentTrack) {
      ms.metadata = null
      ms.playbackState = 'none'
      return
    }

    const artist =
      currentTrack.Artists && currentTrack.Artists.length > 0
        ? currentTrack.Artists.join(', ')
        : currentTrack.AlbumArtist || ''
    const artworkSrc = currentTrack.ImageTags?.Primary
      ? getImageUrl(currentTrack.Id, 'Primary', {
          maxWidth: 512,
          tag: currentTrack.ImageTags.Primary,
        })
      : currentTrack.AlbumId
        ? getImageUrl(currentTrack.AlbumId, 'Primary', {
            maxWidth: 512,
            tag: currentTrack.AlbumPrimaryImageTag,
          })
        : ''

    if (typeof MediaMetadata !== 'undefined') {
      try {
        ms.metadata = new MediaMetadata({
          title: currentTrack.Name || '',
          artist,
          album: currentTrack.Album || '',
          artwork: artworkSrc ? [{ src: artworkSrc, sizes: '512x512', type: 'image/jpeg' }] : [],
        })
      } catch {
        // ignore environments where MediaMetadata constructor throws
      }
    }
    ms.playbackState = isPlaying ? 'playing' : 'paused'
  }, [currentTrack, isPlaying])

  useEffect(() => {
    if (typeof navigator === 'undefined' || !('mediaSession' in navigator) || !navigator.mediaSession) {
      return
    }
    const ms = navigator.mediaSession
    const safeSet = (
      action: MediaSessionAction,
      handler: MediaSessionActionHandler | null,
    ) => {
      try {
        ms.setActionHandler(action, handler)
      } catch {
        // ignore unsupported action handlers
      }
    }
    safeSet('play', () => {
      const audio = audioRef.current
      if (audio && audio.paused) {
        triggerAudioPlay(audio)
      }
    })
    safeSet('pause', () => pause())
    safeSet('previoustrack', () => prev())
    safeSet('nexttrack', () => next())
    safeSet('seekto', (details) => {
      if (details && typeof details.seekTime === 'number' && Number.isFinite(details.seekTime)) {
        seek(details.seekTime)
      }
    })
    return () => {
      safeSet('play', null)
      safeSet('pause', null)
      safeSet('previoustrack', null)
      safeSet('nexttrack', null)
      safeSet('seekto', null)
    }
  }, [next, pause, prev, seek, triggerAudioPlay])

  const handleEnded = useCallback(() => {
    const { repeatMode: rep, queue: q, currentIndex: idx } = stateRef.current
    const curTrack = idx >= 0 && idx < q.length ? q[idx] : null
    if (rep === 'one' && curTrack) {
      pendingHandoffTimeRef.current = 0
      restartSameTrack(curTrack.Id)
      return
    }
    advanceNext(true)
  }, [advanceNext, restartSameTrack])

  // 订阅 WebSocket 远端控播指令 (Pause / Unpause / PlayPause / Stop / NextTrack / PreviousTrack / Seek)
  useEffect(() => {
    return subscribePlaystate((cmd) => {
      if (cmd.PartyId) return
      const { currentIndex: idx, queue: q } = stateRef.current
      if (idx < 0 || idx >= q.length) return
      const curTrack = q[idx]
      if (cmd.ItemId && cmd.ItemId !== curTrack?.Id) return
      const activeSessionId = activeSessionRef.current?.playSessionId
      if (cmd.PlaySessionId && cmd.PlaySessionId !== activeSessionId) {
        return
      }
      const videoRouteRe = /(^|\/)(play\/|livetv(\/|$))/
      const hashPath =
        typeof window !== 'undefined'
          ? (window.location?.hash || '').replace(/^#/, '').split(/[?#]/)[0]
          : ''
      const pathName = typeof window !== 'undefined' ? window.location?.pathname || '' : ''
      const onVideoPlayerRoute = videoRouteRe.test(pathName) || videoRouteRe.test(hashPath)
      if (onVideoPlayerRoute && (!cmd.PlaySessionId || cmd.PlaySessionId !== activeSessionId)) {
        return
      }
      switch (cmd.Command) {
        case 'Pause':
          pause()
          break
        case 'Unpause': {
          const audio = audioRef.current
          if (audio) {
            setPlaybackError(null)
            if (!activeSessionRef.current && curTrack) {
              reportActiveStart(curTrack.Id)
            }
            reportActiveProgress('Unpause', false)
            triggerAudioPlay(audio)
          }
          break
        }
        case 'PlayPause':
          togglePlay()
          break
        case 'Stop':
          close()
          break
        case 'NextTrack':
          next()
          break
        case 'PreviousTrack':
          prev()
          break
        case 'Seek': {
          const rawTicks = cmd.SeekPositionTicks
          const ticks = Number(rawTicks)
          if (
            rawTicks !== undefined &&
            rawTicks !== null &&
            rawTicks !== '' &&
            Number.isFinite(ticks) &&
            ticks >= 0
          ) {
            seek(ticks / 10_000_000)
          }
          break
        }
        default:
          break
      }
    })
  }, [
    subscribePlaystate,
    pause,
    reportActiveStart,
    reportActiveProgress,
    triggerAudioPlay,
    togglePlay,
    close,
    next,
    prev,
    seek,
  ])

  // Sync Web Audio normalization parameters only after AudioContext was lazily created on a user gesture
  useEffect(() => {
    if (webAudioGraphRef.current) {
      ensureWebAudioGraph(normalizeVolume, false)
    }
  }, [normalizeVolume, ensureWebAudioGraph])

  // Compute upcoming track for gapless preloading & crossfade deck
  const upcomingTrackId = useMemo(() => {
    if (shuffle || repeatMode === 'one' || queue.length === 0 || currentIndex < 0) return null
    if (currentIndex + 1 < queue.length) return queue[currentIndex + 1]?.Id ?? null
    if (repeatMode === 'all' && queue.length > 1) return queue[0]?.Id ?? null
    return null
  }, [queue, currentIndex, repeatMode, shuffle])

  // Preload next track into secondary deck for gapless / crossfade playback
  useEffect(() => {
    const deck = preloadAudioRef.current
    crossfadeActiveForRef.current = null
    if (!deck) return
    deck.pause()
    if (!upcomingTrackId || !currentTrackId) {
      deck.removeAttribute('src')
      return
    }
    const nextUrl = getAudioStreamUrl(upcomingTrackId)
    if (deck.getAttribute('src') !== nextUrl) {
      deck.src = nextUrl
      deck.currentTime = 0
      if (typeof deck.load === 'function') {
        deck.load()
      }
    }
  }, [upcomingTrackId, currentTrackId])

  // Sync playbackRate and bookmarks whenever current track changes
  useEffect(() => {
    const resolvedRate = loadStoredPlaybackRate(currentTrack)
    playbackRateRef.current = resolvedRate
    setPlaybackRateState(resolvedRate)
    if (audioRef.current) {
      audioRef.current.playbackRate = resolvedRate
    }
    if (preloadAudioRef.current) {
      preloadAudioRef.current.playbackRate = resolvedRate
    }
    setBookmarks(loadStoredBookmarks(currentTrack?.Id ?? null))
    if (sleepTimerMode === 'chapter') {
      setSleepTimerMode('off')
      setSleepTimerRemainingSec(null)
      chapterEndSecRef.current = null
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [currentTrack?.Id, currentTrack?.Type])

  // Keep <audio>.playbackRate in sync with playbackRate state
  useEffect(() => {
    if (audioRef.current) {
      audioRef.current.playbackRate = playbackRate
    }
    if (preloadAudioRef.current) {
      preloadAudioRef.current.playbackRate = playbackRate
    }
  }, [playbackRate])

  const setPlaybackRate = useCallback((rate: number) => {
    const valid = sanitizePlaybackRate(rate)
    playbackRateRef.current = valid
    setPlaybackRateState(valid)
    if (audioRef.current) {
      audioRef.current.playbackRate = valid
    }
    if (preloadAudioRef.current) {
      preloadAudioRef.current.playbackRate = valid
    }
    if (typeof window !== 'undefined') {
      try {
        window.localStorage.setItem(AUDIO_PLAYBACK_RATE_STORAGE_KEY, String(valid))
        const { queue: q, currentIndex: idx } = stateRef.current
        const cur = idx >= 0 && idx < q.length ? q[idx] : null
        if (cur?.Type === 'AudioBook' && cur.Id) {
          window.localStorage.setItem(`${AUDIOBOOK_RATE_STORAGE_PREFIX}${cur.Id}`, String(valid))
        }
      } catch {
        // ignore storage errors
      }
    }
  }, [])

  const setSleepTimer = useCallback((mode: SleepTimerMode) => {
    if (mode === 'off') {
      setSleepTimerMode('off')
      setSleepTimerRemainingSec(null)
      chapterEndSecRef.current = null
      return
    }
    if (mode === 'chapter') {
      const { queue: q, currentIndex: idx } = stateRef.current
      const cur = idx >= 0 && idx < q.length ? q[idx] : null
      const audio = audioRef.current
      const curSec = audio && Number.isFinite(audio.currentTime) ? audio.currentTime : 0
      const chapters = cur?.Chapters ?? []
      const nextChapter = chapters.find((ch) => ch.StartPositionTicks / 10_000_000 > curSec + 0.5)
      const fallbackEnd =
        audio && Number.isFinite(audio.duration) && audio.duration > 0
          ? audio.duration
          : cur?.RunTimeTicks
            ? cur.RunTimeTicks / 10_000_000
            : curSec
      const endSec = nextChapter ? nextChapter.StartPositionTicks / 10_000_000 : fallbackEnd
      chapterEndSecRef.current = endSec
      setSleepTimerMode('chapter')
      setSleepTimerRemainingSec(Math.max(0, Math.ceil(endSec - curSec)))
      return
    }
    chapterEndSecRef.current = null
    setSleepTimerMode(mode)
    setSleepTimerRemainingSec(mode * 60)
  }, [])

  // Countdown effect for numeric sleep timer modes (15 / 30 / 45 / 60 min)
  useEffect(() => {
    if (sleepTimerMode === 'off' || sleepTimerMode === 'chapter') return
    const timer = window.setInterval(() => {
      setSleepTimerRemainingSec((prev) => {
        if (prev === null || prev <= 0) return prev
        return prev - 1
      })
    }, 1000)
    return () => window.clearInterval(timer)
  }, [sleepTimerMode])

  // Trigger pause cleanly when numeric sleep timer reaches 0 (no side effects in state updater)
  useEffect(() => {
    if (sleepTimerMode === 'off' || sleepTimerMode === 'chapter') return
    if (sleepTimerRemainingSec === 0) {
      pause()
      setSleepTimerMode('off')
      setSleepTimerRemainingSec(null)
    }
  }, [sleepTimerMode, sleepTimerRemainingSec, pause])

  // Periodic sync for end-of-chapter sleep timer
  useEffect(() => {
    if (sleepTimerMode !== 'chapter') return
    const timer = window.setInterval(() => {
      const endSec = chapterEndSecRef.current
      if (endSec === null) return
      const audio = audioRef.current
      const curSec = audio && Number.isFinite(audio.currentTime) ? audio.currentTime : 0
      const rem = Math.max(0, Math.ceil(endSec - curSec))
      if (rem <= 0) {
        pause()
        setSleepTimerMode('off')
        setSleepTimerRemainingSec(null)
        chapterEndSecRef.current = null
      } else {
        setSleepTimerRemainingSec(rem)
      }
    }, 1000)
    return () => window.clearInterval(timer)
  }, [sleepTimerMode, pause])

  const addBookmark = useCallback((label?: string): AudioBookmark | null => {
    const { queue: q, currentIndex: idx } = stateRef.current
    const cur = idx >= 0 && idx < q.length ? q[idx] : null
    if (!cur?.Id) return null
    const audio = audioRef.current
    const posSec =
      audio && Number.isFinite(audio.currentTime) && audio.currentTime >= 0
        ? audio.currentTime
        : 0
    const trimmedLabel = (label || '').trim()
    let resolvedLabel = trimmedLabel
    if (!resolvedLabel && cur.Chapters && cur.Chapters.length > 0) {
      for (let i = cur.Chapters.length - 1; i >= 0; i--) {
        if (cur.Chapters[i].StartPositionTicks / 10_000_000 <= posSec + 0.5) {
          resolvedLabel = cur.Chapters[i].Name || ''
          break
        }
      }
    }
    if (!resolvedLabel) {
      const total = Math.floor(posSec)
      const mins = Math.floor(total / 60)
      const secs = total % 60
      resolvedLabel = `${String(mins).padStart(2, '0')}:${String(secs).padStart(2, '0')}`
    }
    const created: AudioBookmark = {
      id: `bm-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 6)}`,
      itemId: cur.Id,
      positionSec: posSec,
      label: resolvedLabel,
      createdAt: Date.now(),
    }
    setBookmarks((prev) => {
      const nextList = [...prev, created].sort((a, b) => a.positionSec - b.positionSec)
      saveStoredBookmarks(cur.Id, nextList)
      return nextList
    })
    return created
  }, [])

  const removeBookmark = useCallback((bookmarkId: string) => {
    const { queue: q, currentIndex: idx } = stateRef.current
    const cur = idx >= 0 && idx < q.length ? q[idx] : null
    if (!cur?.Id) return
    setBookmarks((prev) => {
      const nextList = prev.filter((b) => b.id !== bookmarkId)
      saveStoredBookmarks(cur.Id, nextList)
      return nextList
    })
  }, [])

  const value = useMemo<AudioPlayerContextValue>(
    () => ({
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
      playTrack,
      playQueue,
      playNext,
      moveQueueItem,
      togglePlay,
      pause,
      next,
      prev,
      seek,
      setVolume,
      toggleMute,
      cycleRepeatMode,
      toggleShuffle,
      setNormalizeVolume,
      toggleNormalizeVolume,
      setCrossfadeSeconds,
      setPlaybackRate,
      setSleepTimer,
      addBookmark,
      removeBookmark,
      selectTrackAt,
      removeFromQueue,
      retry,
      clearError,
      close,
    }),
    [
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
      playTrack,
      playQueue,
      playNext,
      moveQueueItem,
      togglePlay,
      pause,
      next,
      prev,
      seek,
      setVolume,
      toggleMute,
      cycleRepeatMode,
      toggleShuffle,
      setNormalizeVolume,
      toggleNormalizeVolume,
      setCrossfadeSeconds,
      setPlaybackRate,
      setSleepTimer,
      addBookmark,
      removeBookmark,
      selectTrackAt,
      removeFromQueue,
      retry,
      clearError,
      close,
    ],
  )

  return (
    <AudioPlayerContext.Provider value={value}>
      {children}
      <audio
        ref={audioRef}
        crossOrigin="anonymous"
        preload="metadata"
        className="hidden"
        onTimeUpdate={(e) => {
          const el = e.currentTarget
          const cur = el.currentTime || 0
          setCurrentTime(cur)
          if (activeSessionRef.current && Number.isFinite(cur) && cur >= 0) {
            activeSessionRef.current.lastPositionTicks = Math.floor(cur * 10_000_000)
          }
          if (
            sleepTimerMode === 'chapter' &&
            chapterEndSecRef.current !== null &&
            cur >= chapterEndSecRef.current
          ) {
            chapterEndSecRef.current = null
            setSleepTimerMode('off')
            setSleepTimerRemainingSec(null)
            pause()
          }
          // Smooth crossfade ramp when approaching end of track
          const trackDur = Number.isFinite(el.duration) && el.duration > 0 ? el.duration : duration
          const deck = preloadAudioRef.current
          if (
            crossfadeSeconds > 0 &&
            sleepTimerMode !== 'chapter' &&
            deck &&
            upcomingTrackId &&
            currentTrackId &&
            repeatMode !== 'one' &&
            trackDur > crossfadeSeconds + 1
          ) {
            const remaining = trackDur - cur
            if (remaining <= crossfadeSeconds && remaining > 0) {
              const progress = Math.max(0, Math.min(1, 1 - remaining / crossfadeSeconds))
              if (crossfadeActiveForRef.current !== currentTrackId) {
                crossfadeActiveForRef.current = currentTrackId
                deck.muted = muted
                deck.volume = 0
                deck.currentTime = 0
                deck.playbackRate = playbackRateRef.current
                const p = deck.play()
                if (p && typeof p.catch === 'function') {
                  p.catch(() => undefined)
                }
              }
              const baseVol = Math.max(0, Math.min(1, volume))
              el.volume = Math.max(0, Math.min(1, baseVol * (1 - progress)))
              deck.volume = Math.max(0, Math.min(1, baseVol * progress))
            } else if (remaining > crossfadeSeconds && crossfadeActiveForRef.current !== null) {
              cancelCrossfade(true)
            }
          } else if (crossfadeActiveForRef.current !== null) {
            cancelCrossfade(true)
          }
        }}
        onLoadedMetadata={(e) => {
          e.currentTarget.playbackRate = playbackRateRef.current
          const d = e.currentTarget.duration
          if (Number.isFinite(d) && d > 0) {
            setDuration(d)
          }
          if (pendingHandoffTimeRef.current > 0) {
            const rawHandoff = pendingHandoffTimeRef.current
            pendingHandoffTimeRef.current = 0
            const clampedHandoff =
              Number.isFinite(d) && d > 0 ? Math.min(rawHandoff, Math.max(0, d - 0.1)) : rawHandoff
            try {
              e.currentTarget.currentTime = clampedHandoff
            } catch {
              // ignore seek errors on unready media
            }
            setCurrentTime(clampedHandoff)
          }
        }}
        onDurationChange={(e) => {
          const d = e.currentTarget.duration
          if (Number.isFinite(d) && d > 0) {
            setDuration(d)
          }
        }}
        onPlay={(e) => {
          e.currentTarget.playbackRate = playbackRateRef.current
          setIsPlaying(true)
          setPlaybackError(null)
        }}
        onPause={() => {
          setIsPlaying(false)
          if (preloadAudioRef.current && !preloadAudioRef.current.paused) {
            preloadAudioRef.current.pause()
          }
        }}
        onError={() => {
          setIsPlaying(false)
          setPlaybackError(tRef.current('audio.streamLoadFailed'))
        }}
        onEnded={() => {
          const deck = preloadAudioRef.current
          if (sleepTimerMode === 'chapter') {
            chapterEndSecRef.current = null
            setSleepTimerMode('off')
            setSleepTimerRemainingSec(null)
            if (deck) deck.pause()
            crossfadeActiveForRef.current = null
            pause()
            return
          }
          const handoffTime =
            crossfadeActiveForRef.current === currentTrackId &&
            deck &&
            Number.isFinite(deck.currentTime) &&
            deck.currentTime > 0
              ? deck.currentTime
              : 0
          pendingHandoffTimeRef.current = handoffTime
          if (audioRef.current) {
            audioRef.current.volume = Math.max(0, Math.min(1, volume))
          }
          if (deck) {
            deck.pause()
          }
          crossfadeActiveForRef.current = null
          handleEnded()
        }}
      />
      <audio
        ref={preloadAudioRef}
        crossOrigin="anonymous"
        preload="auto"
        data-testid="audio-preload-deck"
        className="hidden"
      />
    </AudioPlayerContext.Provider>
  )
}

export function useAudioPlayer(): AudioPlayerContextValue {
  return useContext(AudioPlayerContext)
}
