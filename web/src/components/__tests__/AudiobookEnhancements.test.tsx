import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '../../api/client'
import type { BaseItemDto } from '../../api/types'
import { AudioPlayerProvider, useAudioPlayer } from '../../context/AudioPlayerContext'
import { AuthProvider } from '../../context/AuthContext'
import { WebSocketProvider } from '../../context/WebSocketContext'
import { I18nProvider } from '../../i18n/I18nContext'
import { AudioPlayerBar } from '../AudioPlayerBar'

const AUDIOBOOK: BaseItemDto = {
  Id: 'audiobook-1',
  Name: 'Dune Audiobook',
  Type: 'AudioBook',
  MediaType: 'Audio',
  Artists: ['Frank Herbert'],
  RunTimeTicks: 3600 * 10_000_000,
  Chapters: [
    { Name: 'Chapter 1: Caladan', StartPositionTicks: 0 },
    { Name: 'Chapter 2: Arrakis', StartPositionTicks: 600 * 10_000_000 },
    { Name: 'Chapter 3: Sandworm', StartPositionTicks: 1800 * 10_000_000 },
  ],
}

function AudiobookHarness() {
  const {
    playTrack,
    playbackRate,
    sleepTimerMode,
    sleepTimerRemainingSec,
    bookmarks,
    currentTime,
    isPlaying,
  } = useAudioPlayer()

  return (
    <div>
      <button type="button" data-testid="start-audiobook" onClick={() => playTrack(AUDIOBOOK)}>
        Play Audiobook
      </button>
      <span data-testid="ctx-rate">{playbackRate}</span>
      <span data-testid="ctx-sleep-mode">{String(sleepTimerMode)}</span>
      <span data-testid="ctx-sleep-rem">{String(sleepTimerRemainingSec)}</span>
      <span data-testid="ctx-bookmarks-count">{bookmarks.length}</span>
      <span data-testid="ctx-current-time">{currentTime}</span>
      <span data-testid="ctx-is-playing">{String(isPlaying)}</span>
    </div>
  )
}

function renderAudiobookBar() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  return render(
    <QueryClientProvider client={qc}>
      <I18nProvider initialLocale="en-US">
        <AuthProvider>
          <WebSocketProvider>
            <AudioPlayerProvider>
              <MemoryRouter>
                <AudiobookHarness />
                <AudioPlayerBar />
              </MemoryRouter>
            </AudioPlayerProvider>
          </WebSocketProvider>
        </AuthProvider>
      </I18nProvider>
    </QueryClientProvider>,
  )
}

describe('Audiobook enhancements (speed, sleep timer, chapters & bookmarks, cast)', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    localStorage.clear()
    localStorage.setItem('ambra_web_locale', 'en-US')
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'load').mockImplementation(() => undefined)
    vi.spyOn(api, 'getAudioLyrics').mockResolvedValue({ Lyrics: [] })
    vi.spyOn(api, 'getCastDevices').mockResolvedValue([])
  })

  afterEach(() => {
    vi.useRealTimers()
    cleanup()
    localStorage.clear()
  })

  it('syncs playback speed to audio.playbackRate and persists global + per-audiobook rate', async () => {
    renderAudiobookBar()

    fireEvent.click(screen.getByTestId('start-audiobook'))
    await waitFor(() => {
      expect(screen.getByTestId('audio-player-bar')).toBeTruthy()
    })

    // CastButton should be present in AudioPlayerBar
    expect(screen.getByTestId('cast-button')).toBeTruthy()

    // Open speed popover and choose 1.5x
    fireEvent.click(screen.getByTestId('audio-speed-btn'))
    expect(screen.getByTestId('audio-speed-popover')).toBeTruthy()
    fireEvent.click(screen.getByTestId('audio-speed-option-1.5'))

    expect(screen.getByTestId('ctx-rate').textContent).toBe('1.5')
    expect(localStorage.getItem('ambra_audio_playback_rate')).toBe('1.5')
    expect(localStorage.getItem('ambra_audiobook_rate_audiobook-1')).toBe('1.5')

    const audioEl = document.querySelector('audio') as HTMLAudioElement
    expect(audioEl.playbackRate).toBe(1.5)
  })

  it('runs sleep timer countdown badge and pauses playback when reaching 0', async () => {
    vi.useFakeTimers()
    renderAudiobookBar()

    fireEvent.click(screen.getByTestId('start-audiobook'))
    await act(async () => {
      await Promise.resolve()
    })
    expect(screen.getByTestId('audio-player-bar')).toBeTruthy()

    const pauseSpy = vi.spyOn(HTMLMediaElement.prototype, 'pause')

    fireEvent.click(screen.getByTestId('audio-sleep-timer-btn'))
    expect(screen.getByTestId('audio-sleep-timer-popover')).toBeTruthy()
    // End of chapter option should be visible for track with Chapters
    expect(screen.getByTestId('audio-sleep-option-chapter')).toBeTruthy()

    fireEvent.click(screen.getByTestId('audio-sleep-option-15'))
    expect(screen.getByTestId('audio-sleep-timer-badge').textContent).toBe('15:00')

    // Advance 5 seconds
    act(() => {
      vi.advanceTimersByTime(5000)
    })
    expect(screen.getByTestId('audio-sleep-timer-badge').textContent).toBe('14:55')

    // Advance remaining 895 seconds to hit 0
    act(() => {
      vi.advanceTimersByTime(895_000)
    })
    expect(pauseSpy).toHaveBeenCalled()
    expect(screen.getByTestId('ctx-sleep-mode').textContent).toBe('off')
    expect(screen.queryByTestId('audio-sleep-timer-badge')).toBeNull()
  })

  it('displays chapters with seek-to-timestamp and supports adding, jumping, and deleting bookmarks', async () => {
    renderAudiobookBar()

    fireEvent.click(screen.getByTestId('start-audiobook'))
    await waitFor(() => {
      expect(screen.getByTestId('audio-player-bar')).toBeTruthy()
    })

    fireEvent.click(screen.getByTestId('audio-chapters-btn'))
    expect(screen.getByTestId('audio-chapters-popover')).toBeTruthy()

    // Jump to Chapter 2 (600s)
    fireEvent.click(screen.getByTestId('audio-chapter-item-1'))
    expect(screen.getByTestId('ctx-current-time').textContent).toBe('600')

    // Add bookmark at current position
    fireEvent.change(screen.getByTestId('audio-bookmark-label-input'), {
      target: { value: 'Great quote' },
    })
    fireEvent.click(screen.getByTestId('audio-add-bookmark-btn'))

    expect(screen.getByTestId('ctx-bookmarks-count').textContent).toBe('1')
    expect(screen.getByText('Great quote')).toBeTruthy()
    const stored = JSON.parse(localStorage.getItem('ambra_audio_bookmarks_v1_audiobook-1') || '[]')
    expect(stored).toHaveLength(1)
    expect(stored[0].label).toBe('Great quote')

    // Delete bookmark
    fireEvent.click(screen.getByTestId(`audio-bookmark-delete-${stored[0].id}`))
    expect(screen.getByTestId('ctx-bookmarks-count').textContent).toBe('0')
    expect(localStorage.getItem('ambra_audio_bookmarks_v1_audiobook-1')).toBeNull()
  })

  it('disables crossfade when sleepTimerMode is chapter and applies playbackRate to preload deck on crossfade', async () => {
    const secondTrack: BaseItemDto = {
      ...AUDIOBOOK,
      Id: 'audiobook-2',
      Name: 'Dune Messiah',
    }

    function CrossfadeHarness() {
      const { playQueue, setCrossfadeSeconds, setPlaybackRate, setSleepTimer, pause } =
        useAudioPlayer()
      return (
        <div>
          <button
            type="button"
            data-testid="start-two-tracks"
            onClick={() => playQueue([AUDIOBOOK, secondTrack], 0)}
          >
            Start Queue
          </button>
          <button
            type="button"
            data-testid="enable-crossfade"
            onClick={() => setCrossfadeSeconds(4)}
          >
            Crossfade 4s
          </button>
          <button type="button" data-testid="set-rate-1.5" onClick={() => setPlaybackRate(1.5)}>
            Rate 1.5x
          </button>
          <button
            type="button"
            data-testid="set-chapter-sleep"
            onClick={() => setSleepTimer('chapter')}
          >
            Chapter Sleep
          </button>
          <button type="button" data-testid="clear-sleep" onClick={() => setSleepTimer('off')}>
            Clear Sleep
          </button>
          <button type="button" data-testid="pause-btn" onClick={() => pause()}>
            Pause
          </button>
        </div>
      )
    }

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <I18nProvider initialLocale="en-US">
          <AuthProvider>
            <WebSocketProvider>
              <AudioPlayerProvider>
                <MemoryRouter>
                  <CrossfadeHarness />
                </MemoryRouter>
              </AudioPlayerProvider>
            </WebSocketProvider>
          </AuthProvider>
        </I18nProvider>
      </QueryClientProvider>,
    )

    fireEvent.click(screen.getByTestId('start-two-tracks'))
    await act(async () => {
      await Promise.resolve()
    })
    fireEvent.click(screen.getByTestId('enable-crossfade'))
    fireEvent.click(screen.getByTestId('set-rate-1.5'))

    const audios = document.querySelectorAll('audio')
    const mainAudio = audios[0] as HTMLAudioElement
    const preloadDeck = screen.getByTestId('audio-preload-deck') as HTMLAudioElement
    Object.defineProperty(mainAudio, 'duration', { value: 100, configurable: true })

    // With sleepTimerMode === 'chapter', crossfade must NOT trigger near track end
    fireEvent.click(screen.getByTestId('set-chapter-sleep'))
    const deckPlaySpy = vi.fn().mockResolvedValue(undefined)
    preloadDeck.play = deckPlaySpy
    Object.defineProperty(mainAudio, 'currentTime', { value: 98, configurable: true, writable: true })
    fireEvent.timeUpdate(mainAudio)
    expect(deckPlaySpy).not.toHaveBeenCalled()

    // Clear sleep timer: crossfade should trigger and apply playbackRate = 1.5 to preload deck
    fireEvent.click(screen.getByTestId('clear-sleep'))
    preloadDeck.playbackRate = 1
    fireEvent.timeUpdate(mainAudio)
    expect(deckPlaySpy).toHaveBeenCalledTimes(1)
    expect(preloadDeck.playbackRate).toBe(1.5)

    // Pausing mid-crossfade restores main audio volume cleanly
    fireEvent.click(screen.getByTestId('pause-btn'))
    expect(mainAudio.volume).toBeCloseTo(0.85, 2)
  })
})
