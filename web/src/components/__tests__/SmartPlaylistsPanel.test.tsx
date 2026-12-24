import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, getHlsMasterUrl } from '../../api/client'
import type { BaseItemDto, SmartPlaylist } from '../../api/types'
import { I18nProvider } from '../../i18n/I18nContext'
import { SmartPlaylistsPanel } from '../SmartPlaylistsPanel'

function renderSmartPlaylists() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  return render(
    <QueryClientProvider client={qc}>
      <I18nProvider>
        <MemoryRouter>
          <SmartPlaylistsPanel />
        </MemoryRouter>
      </I18nProvider>
    </QueryClientProvider>,
  )
}

describe('SmartPlaylistsPanel & HLS ABR URL builder', () => {
  const sampleSmart: SmartPlaylist = {
    Id: 'sp-1',
    Name: 'Sci-Fi Classics',
    Description: 'Top rated sci-fi',
    Rule: {
      MediaTypes: ['Movie'],
      Genres: ['Sci-Fi'],
      MinRating: 8,
      Limit: 20,
    },
    ItemCount: 2,
    CreatedAt: 1767225600,
    UpdatedAt: 1767225600,
  }

  const sampleItems: BaseItemDto[] = [
    { Id: 'm-1', Name: 'Interstellar', Type: 'Movie', MediaType: 'Video', ProductionYear: 2014 },
    { Id: 'm-2', Name: 'Blade Runner 2049', Type: 'Movie', MediaType: 'Video', ProductionYear: 2017 },
  ]

  beforeEach(() => {
    vi.restoreAllMocks()
    localStorage.setItem('ambra_web_locale', 'en-US')
  })

  afterEach(() => {
    cleanup()
    localStorage.clear()
  })

  it('builds HLS master URL with abr=true and optional VideoCodec', () => {
    const url = getHlsMasterUrl('vid-42', {
      mediaSourceId: 'src-1',
      playSessionId: 'ps-1',
      videoCodec: 'h264',
      abr: true,
    })
    expect(url).toContain('/emby/Videos/vid-42/master.m3u8?')
    expect(url).toContain('abr=true')
    expect(url).toContain('VideoCodec=h264')
    expect(url).not.toContain('MaxStreamingBitrate')
  })

  it('lists smart playlists, views live matching items, and deletes a playlist', async () => {
    vi.spyOn(api, 'getSmartPlaylists').mockResolvedValue([sampleSmart])
    const itemsSpy = vi.spyOn(api, 'getSmartPlaylistItems').mockResolvedValue({
      Items: sampleItems,
      TotalRecordCount: 2,
    })
    const deleteSpy = vi.spyOn(api, 'deleteSmartPlaylist').mockResolvedValue(undefined)

    renderSmartPlaylists()

    await waitFor(() => {
      expect(screen.getByTestId('smart-playlist-card-sp-1')).toBeTruthy()
    })

    fireEvent.click(screen.getByTestId('smart-playlist-view-sp-1'))
    await waitFor(() => {
      expect(itemsSpy).toHaveBeenCalledWith('sp-1')
      expect(screen.getByText('Interstellar')).toBeTruthy()
      expect(screen.getByText('Blade Runner 2049')).toBeTruthy()
    })

    fireEvent.click(screen.getByRole('button', { name: /返回|Back/i }))
    await waitFor(() => {
      expect(screen.getByTestId('smart-playlist-delete-sp-1')).toBeTruthy()
    })
    fireEvent.click(screen.getByTestId('smart-playlist-delete-sp-1'))
    fireEvent.click(await screen.findByTestId('smart-playlist-confirm-delete-btn'))

    await waitFor(() => {
      expect(deleteSpy).toHaveBeenCalledWith('sp-1')
    })
  })

  it('creates a new rule-based smart playlist via modal using singular Rule', async () => {
    vi.spyOn(api, 'getSmartPlaylists').mockResolvedValue([])
    const saveSpy = vi.spyOn(api, 'saveSmartPlaylist').mockResolvedValue({
      Id: 'sp-new',
      Name: 'Chill Tracks',
      Rule: { MediaTypes: ['Audio'], Genres: ['Ambient'], MinRating: 7.5, Limit: 50 },
      CreatedAt: 1767225600,
      UpdatedAt: 1767225600,
    })

    renderSmartPlaylists()

    await waitFor(() => {
      expect(screen.getByTestId('smart-playlists-empty')).toBeTruthy()
    })

    fireEvent.click(screen.getByRole('button', { name: /新建智能播放列表|New Smart Playlist/i }))

    fireEvent.change(document.getElementById('smart-pl-name') as HTMLInputElement, {
      target: { value: 'Chill Tracks' },
    })
    fireEvent.change(document.getElementById('smart-pl-description') as HTMLInputElement, {
      target: { value: 'Late night ambient picks' },
    })
    fireEvent.change(document.getElementById('smart-pl-genres') as HTMLInputElement, {
      target: { value: 'Ambient' },
    })
    fireEvent.change(document.getElementById('smart-pl-rating') as HTMLInputElement, {
      target: { value: '7.5' },
    })

    fireEvent.click(screen.getByTestId('smart-playlist-save-btn'))

    await waitFor(() => {
      expect(saveSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          Name: 'Chill Tracks',
          Description: 'Late night ambient picks',
          Rule: expect.objectContaining({
            MediaTypes: ['Audio'],
            Genres: ['Ambient'],
            MinRating: 7.5,
            SortOrder: 'Descending',
            Limit: 50,
          }),
        }),
      )
    })
  })

  it('edits an existing smart playlist with pre-populated fields and SortOrder selector', async () => {
    const editable: SmartPlaylist = {
      ...sampleSmart,
      Rule: {
        ...sampleSmart.Rule,
        SortBy: 'CommunityRating',
        SortOrder: 'Descending',
        Limit: 25,
      },
    }
    vi.spyOn(api, 'getSmartPlaylists').mockResolvedValue([editable])
    const saveSpy = vi.spyOn(api, 'saveSmartPlaylist').mockResolvedValue({
      ...editable,
      Name: 'Sci-Fi Classics Updated',
      Rule: { ...editable.Rule, SortOrder: 'Ascending', Limit: 40 },
    })

    renderSmartPlaylists()

    await waitFor(() => {
      expect(screen.getByTestId('smart-playlist-edit-sp-1')).toBeTruthy()
    })

    fireEvent.click(screen.getByTestId('smart-playlist-edit-sp-1'))

    expect((document.getElementById('smart-pl-name') as HTMLInputElement).value).toBe(
      'Sci-Fi Classics',
    )
    expect((document.getElementById('smart-pl-description') as HTMLInputElement).value).toBe(
      'Top rated sci-fi',
    )
    expect((document.getElementById('smart-pl-genres') as HTMLInputElement).value).toBe('Sci-Fi')
    expect((document.getElementById('smart-pl-sort') as HTMLSelectElement).value).toBe(
      'CommunityRating',
    )
    expect((document.getElementById('smart-pl-sort-order') as HTMLSelectElement).value).toBe(
      'Descending',
    )
    expect((document.getElementById('smart-pl-limit') as HTMLInputElement).value).toBe('25')

    fireEvent.change(document.getElementById('smart-pl-name') as HTMLInputElement, {
      target: { value: 'Sci-Fi Classics Updated' },
    })
    fireEvent.change(document.getElementById('smart-pl-sort-order') as HTMLSelectElement, {
      target: { value: 'Ascending' },
    })
    fireEvent.change(document.getElementById('smart-pl-limit') as HTMLInputElement, {
      target: { value: '40' },
    })

    fireEvent.click(screen.getByTestId('smart-playlist-save-btn'))

    await waitFor(() => {
      expect(saveSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          Id: 'sp-1',
          Name: 'Sci-Fi Classics Updated',
          Description: 'Top rated sci-fi',
          Rule: expect.objectContaining({
            MediaTypes: ['Movie'],
            Genres: ['Sci-Fi'],
            MinRating: 8,
            SortBy: 'CommunityRating',
            SortOrder: 'Ascending',
            Limit: 40,
          }),
        }),
      )
    })
  })
})
