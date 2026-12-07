import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '../../api/client'
import type { BaseItemDto } from '../../api/types'
import { AudioPlayerProvider, useAudioPlayer } from '../../context/AudioPlayerContext'
import { AuthProvider } from '../../context/AuthContext'
import { WebSocketProvider } from '../../context/WebSocketContext'
import { I18nProvider } from '../../i18n/I18nContext'
import { AudioPlayerBar } from '../AudioPlayerBar'

const TRACKS: BaseItemDto[] = [
  {
    Id: 'track-1',
    Name: 'Cornfield Chase',
    Type: 'Audio',
    MediaType: 'Audio',
    Artists: ['Hans Zimmer'],
    RunTimeTicks: 126_000_000_0,
  },
  {
    Id: 'track-2',
    Name: 'Stay',
    Type: 'Audio',
    MediaType: 'Audio',
    Artists: ['Hans Zimmer'],
    RunTimeTicks: 240_000_000_0,
  },
]

function QueueTrigger() {
  const { playQueue, seek, normalizeVolume, crossfadeSeconds, currentTime } = useAudioPlayer()
  return (
    <div>
      <button type="button" data-testid="start-queue-btn" onClick={() => playQueue(TRACKS, 0)}>
        Start
      </button>
      <button type="button" data-testid="seek-10-btn" onClick={() => seek(10)}>
        Seek10
      </button>
      <span data-testid="ctx-normalize">{String(normalizeVolume)}</span>
      <span data-testid="ctx-crossfade">{String(crossfadeSeconds)}</span>
      <span data-testid="ctx-time">{String(currentTime)}</span>
    </div>
  )
}

function renderAudioBar() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  return render(
    <QueryClientProvider client={qc}>
      <I18nProvider>
        <AuthProvider>
          <WebSocketProvider>
            <AudioPlayerProvider>
              <MemoryRouter>
                <QueueTrigger />
                <AudioPlayerBar />
              </MemoryRouter>
            </AudioPlayerProvider>
          </WebSocketProvider>
        </AuthProvider>
      </I18nProvider>
    </QueryClientProvider>,
  )
}

describe('AudioPlayerBar normalization & crossfade/gapless settings', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    localStorage.clear()
    localStorage.setItem('ambra_web_locale', 'en-US')
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'load').mockImplementation(() => undefined)
    vi.spyOn(api, 'getAudioLyrics').mockResolvedValue({ Lyrics: [] })
  })

  afterEach(() => {
    cleanup()
    localStorage.clear()
    delete (window as unknown as { AudioContext?: unknown }).AudioContext
  })

  it('persists loudness normalization and crossfade duration, sets crossOrigin=anonymous, and preloads next track', async () => {
    renderAudioBar()

    fireEvent.click(screen.getByTestId('start-queue-btn'))
    await waitFor(() => {
      expect(screen.getByTestId('audio-player-bar')).toBeTruthy()
    })

    // Both audio elements must have crossOrigin="anonymous"
    const audioEls = Array.from(document.querySelectorAll('audio'))
    expect(audioEls).toHaveLength(2)
    for (const el of audioEls) {
      expect(el.getAttribute('crossorigin')).toBe('anonymous')
    }

    // Secondary preload deck should buffer track-2 for gapless / crossfade playback
    const preloadDeck = screen.getByTestId('audio-preload-deck') as HTMLAudioElement
    expect(preloadDeck.getAttribute('src')).toContain('track-2')

    // Open audio settings popover
    fireEvent.click(screen.getByTestId('audio-settings-btn'))
    expect(screen.getByTestId('audio-settings-popover')).toBeTruthy()

    // Toggle loudness normalization
    const normToggle = screen.getByTestId('audio-normalize-toggle')
    expect(normToggle.getAttribute('aria-checked')).toBe('false')
    fireEvent.click(normToggle)
    expect(normToggle.getAttribute('aria-checked')).toBe('true')
    expect(screen.getByTestId('ctx-normalize').textContent).toBe('true')
    expect(localStorage.getItem('ambra_audio_normalize_v1')).toBe('1')

    // Select 4s crossfade
    fireEvent.click(screen.getByTestId('audio-crossfade-4'))
    expect(screen.getByTestId('ctx-crossfade').textContent).toBe('4')
    expect(localStorage.getItem('ambra_audio_crossfade_v1')).toBe('4')
  })

  it('preserves preload deck currentTime on crossfade handoff and cancels crossfade on seek', async () => {
    localStorage.setItem('ambra_audio_crossfade_v1', '4')
    renderAudioBar()

    fireEvent.click(screen.getByTestId('start-queue-btn'))
    await waitFor(() => {
      expect(screen.getByTestId('audio-player-bar')).toBeTruthy()
    })

    const audioEls = Array.from(document.querySelectorAll('audio')) as HTMLAudioElement[]
    const primary = audioEls.find((el) => el.dataset.testid !== 'audio-preload-deck')!
    const preloadDeck = screen.getByTestId('audio-preload-deck') as HTMLAudioElement

    Object.defineProperty(primary, 'duration', { value: 120, configurable: true })
    primary.currentTime = 118
    fireEvent.timeUpdate(primary)

    // Crossfade started: primary volume ramped down, preload deck playing
    expect(primary.volume).toBeLessThan(0.85)

    // Seeking backwards cancels crossfade and restores primary volume
    fireEvent.click(screen.getByTestId('seek-10-btn'))
    expect(primary.volume).toBeCloseTo(0.85, 2)

    // Re-enter crossfade window near end of track-1
    primary.currentTime = 119
    fireEvent.timeUpdate(primary)
    preloadDeck.currentTime = 3.2

    // Track-1 ends -> handoff captures preloadDeck.currentTime (3.2s) and applies on loadedmetadata
    fireEvent.ended(primary)
    await waitFor(() => {
      expect(primary.getAttribute('src')).toContain('track-2')
    })

    Object.defineProperty(primary, 'duration', { value: 240, configurable: true })
    fireEvent.loadedMetadata(primary)

    await waitFor(() => {
      expect(primary.currentTime).toBeCloseTo(3.2, 1)
    })
  })

  it('lazily creates AudioContext on user gesture and closes it on unmount', async () => {
    localStorage.setItem('ambra_audio_normalize_v1', '1')
    const closeSpy = vi.fn().mockResolvedValue(undefined)
    const resumeSpy = vi.fn().mockResolvedValue(undefined)
    const ctorSpy = vi.fn()

    class MockAudioContext {
      state = 'suspended'
      currentTime = 0
      destination = {}
      constructor() {
        ctorSpy()
      }
      createMediaElementSource() {
        return { connect: vi.fn() }
      }
      createDynamicsCompressor() {
        return {
          threshold: { setValueAtTime: vi.fn() },
          knee: { setValueAtTime: vi.fn() },
          ratio: { setValueAtTime: vi.fn() },
          attack: { setValueAtTime: vi.fn() },
          release: { setValueAtTime: vi.fn() },
          connect: vi.fn(),
        }
      }
      createGain() {
        return {
          gain: { setValueAtTime: vi.fn() },
          connect: vi.fn(),
        }
      }
      resume = resumeSpy
      close = closeSpy
    }
    ;(window as unknown as { AudioContext: unknown }).AudioContext = MockAudioContext

    const { unmount } = renderAudioBar()

    // Must NOT eagerly create AudioContext on mount before user gesture
    expect(ctorSpy).not.toHaveBeenCalled()

    // User gesture starts playback -> lazily initializes & resumes AudioContext
    fireEvent.click(screen.getByTestId('start-queue-btn'))
    await waitFor(() => {
      expect(ctorSpy).toHaveBeenCalledTimes(1)
    })
    expect(resumeSpy).toHaveBeenCalled()

    unmount()
    expect(closeSpy).toHaveBeenCalledTimes(1)
  })
})
