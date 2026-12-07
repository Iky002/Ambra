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
  const { playQueue, normalizeVolume, crossfadeSeconds } = useAudioPlayer()
  return (
    <div>
      <button type="button" data-testid="start-queue-btn" onClick={() => playQueue(TRACKS, 0)}>
        Start
      </button>
      <span data-testid="ctx-normalize">{String(normalizeVolume)}</span>
      <span data-testid="ctx-crossfade">{String(crossfadeSeconds)}</span>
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
  })

  it('persists loudness normalization and crossfade duration and preloads next track', async () => {
    renderAudioBar()

    fireEvent.click(screen.getByTestId('start-queue-btn'))
    await waitFor(() => {
      expect(screen.getByTestId('audio-player-bar')).toBeTruthy()
    })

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
})
