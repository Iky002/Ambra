import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '../../api/client'
import type { BaseItemDto } from '../../api/types'
import { AudioPlayerProvider } from '../../context/AudioPlayerContext'
import { AuthProvider } from '../../context/AuthContext'
import { WebSocketProvider } from '../../context/WebSocketContext'
import { I18nProvider } from '../../i18n/I18nContext'
import { ItemDetailPage } from '../ItemDetailPage'

function renderItemDetail(itemId: string) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  return render(
    <QueryClientProvider client={qc}>
      <I18nProvider initialLocale="en-US">
        <AuthProvider>
          <WebSocketProvider>
            <AudioPlayerProvider>
              <MemoryRouter initialEntries={[`/item/${itemId}`]}>
                <Routes>
                  <Route path="/item/:id" element={<ItemDetailPage />} />
                  <Route path="/book/:id" element={<div data-testid="book-route-reached">Book Route</div>} />
                </Routes>
              </MemoryRouter>
            </AudioPlayerProvider>
          </WebSocketProvider>
        </AuthProvider>
      </I18nProvider>
    </QueryClientProvider>,
  )
}

describe('ItemDetailPage v0.19.0 features (Book Read Now, Missing Episodes, Missing Collection Items)', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    localStorage.clear()
    localStorage.setItem('ambra_web_locale', 'en-US')
    localStorage.setItem(
      'ambra_web_auth_v1',
      JSON.stringify({
        accessToken: 'test-token',
        userId: 'user-1',
        userName: 'Tester',
        serverId: 'srv-1',
      }),
    )
    vi.spyOn(api, 'getUser').mockResolvedValue({
      Id: 'user-1',
      Name: 'Tester',
      Policy: { IsAdministrator: true },
    })
    vi.spyOn(api, 'getSimilarItems').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
  })

  afterEach(() => {
    cleanup()
    localStorage.clear()
  })

  it('shows Read Now button for Book items and navigates to /book/:id', async () => {
    const bookItem: BaseItemDto = {
      Id: 'book-99',
      Name: 'Dune',
      Type: 'Book',
      Overview: 'Desert planet sci-fi classic.',
    }
    vi.spyOn(api, 'getItem').mockResolvedValue(bookItem)

    renderItemDetail('book-99')

    await waitFor(() => {
      expect(screen.getByTestId('item-read-book-btn')).toBeTruthy()
    })

    fireEvent.click(screen.getByTestId('item-read-book-btn'))
    await waitFor(() => {
      expect(screen.getByTestId('book-route-reached')).toBeTruthy()
    })
  })

  it('fetches and displays collapsible Missing Episodes list for Series items', async () => {
    const seriesItem: BaseItemDto = {
      Id: 'series-1',
      Name: 'Severance',
      Type: 'Series',
    }
    vi.spyOn(api, 'getItem').mockResolvedValue(seriesItem)
    vi.spyOn(api, 'getSeasons').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getNextUp').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getLocalTrailers').mockResolvedValue([])
    vi.spyOn(api, 'getSpecialFeatures').mockResolvedValue([])
    vi.spyOn(api, 'getThemeSongs').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getThemeVideos').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    const missingSpy = vi.spyOn(api, 'getMissingEpisodes').mockResolvedValue({
      Items: [
        {
          Id: 'missing-ep-3',
          Name: 'Episode 3',
          Type: 'Episode',
          ParentIndexNumber: 1,
          IndexNumber: 3,
        },
      ],
      TotalRecordCount: 1,
    })

    renderItemDetail('series-1')

    await waitFor(() => {
      expect(missingSpy).toHaveBeenCalledWith({ userId: 'user-1', seriesId: 'series-1' })
      expect(screen.getByTestId('missing-episodes-section')).toBeTruthy()
    })

    // Collapsed by default, expand on toggle click
    expect(screen.queryByTestId('missing-episodes-list')).toBeNull()
    fireEvent.click(screen.getByTestId('missing-episodes-toggle'))

    expect(screen.getByTestId('missing-episodes-list').textContent).toContain('S01E03 · Episode 3')
  })

  it('fetches and displays collapsible Missing Collection Items for BoxSet items', async () => {
    const boxSetItem: BaseItemDto = {
      Id: 'boxset-1',
      Name: 'The Dark Knight Trilogy',
      Type: 'BoxSet',
    }
    vi.spyOn(api, 'getItem').mockResolvedValue(boxSetItem)
    const missingColSpy = vi.spyOn(api, 'getCollectionMissing').mockResolvedValue({
      Items: [
        {
          Id: 'missing-movie-3',
          Name: 'The Dark Knight Rises',
          Type: 'Movie',
          ProductionYear: 2012,
        },
      ],
      TotalRecordCount: 1,
    })

    renderItemDetail('boxset-1')

    await waitFor(() => {
      expect(missingColSpy).toHaveBeenCalledWith('boxset-1', 'user-1')
      expect(screen.getByTestId('missing-collection-section')).toBeTruthy()
    })

    expect(screen.queryByTestId('missing-collection-list')).toBeNull()
    fireEvent.click(screen.getByTestId('missing-collection-toggle'))

    expect(screen.getByTestId('missing-collection-list').textContent).toContain(
      'The Dark Knight Rises',
    )

    // BoxSet pages must NOT render Play/Resume, Watch Together, Download, or Offline Transcode buttons
    expect(screen.queryByRole('button', { name: /^(Play|Resume)$/i })).toBeNull()
    expect(screen.queryByRole('button', { name: /Watch Together/i })).toBeNull()
    expect(screen.queryByRole('link', { name: /^Download$/i })).toBeNull()
    expect(screen.queryByRole('button', { name: /Offline Transcode/i })).toBeNull()
  })

  it('plays AudioBook via AudioPlayer instead of navigating to video player and hides Play/OfflineTranscode for Photo items', async () => {
    const playSpy = vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'load').mockImplementation(() => undefined)
    vi.spyOn(api, 'getAudioLyrics').mockResolvedValue({ Lyrics: [] })

    const audioBookItem: BaseItemDto = {
      Id: 'ab-1',
      Name: 'Project Hail Mary',
      Type: 'AudioBook',
      MediaType: 'Audio',
      Artists: ['Andy Weir'],
    }
    vi.spyOn(api, 'getItem').mockResolvedValue(audioBookItem)

    const { unmount } = renderItemDetail('ab-1')
    const playBtn = await screen.findByRole('button', { name: /^Play$/i })
    fireEvent.click(playBtn)

    await waitFor(() => {
      expect(playSpy).toHaveBeenCalled()
    })
    unmount()

    // Photo item must NOT render video Play button or Offline Transcode button
    const photoItem: BaseItemDto = {
      Id: 'photo-1',
      Name: 'Sunset.jpg',
      Type: 'Photo',
      MediaType: 'Photo',
    }
    vi.spyOn(api, 'getItem').mockResolvedValue(photoItem)

    renderItemDetail('photo-1')
    await screen.findByText('Sunset.jpg')
    expect(screen.queryByRole('button', { name: /^Play$/i })).toBeNull()
    expect(screen.queryByRole('button', { name: /Offline Transcode/i })).toBeNull()
  })

  it('excludes Book from offline transcode and enforces EnableVideoPlaybackTranscoding / EnableAudioPlaybackTranscoding', async () => {
    // Even admin cannot offline-transcode a Book
    vi.spyOn(api, 'getItem').mockResolvedValue({
      Id: 'book-101',
      Name: 'Neuromancer',
      Type: 'Book',
    })
    const { unmount: unmountBook } = renderItemDetail('book-101')
    await screen.findByTestId('item-read-book-btn')
    expect(screen.queryByRole('button', { name: /Offline Transcode/i })).toBeNull()
    unmountBook()

    // Non-admin with Sync+Download but EnableVideoPlaybackTranscoding=false cannot offline-transcode a Movie
    vi.spyOn(api, 'getUser').mockResolvedValue({
      Id: 'user-1',
      Name: 'Member',
      Policy: {
        IsAdministrator: false,
        EnableContentDownloading: true,
        EnableSyncTranscoding: true,
        EnableVideoPlaybackTranscoding: false,
        EnableAudioPlaybackTranscoding: true,
      },
    })
    vi.spyOn(api, 'getItem').mockResolvedValue({
      Id: 'movie-no-transcode',
      Name: 'No Video Transcode Movie',
      Type: 'Movie',
      MediaType: 'Video',
    })
    const { unmount: unmountMovie } = renderItemDetail('movie-no-transcode')
    await screen.findByText('No Video Transcode Movie')
    expect(screen.queryByRole('button', { name: /Offline Transcode/i })).toBeNull()
    unmountMovie()

    // Same user WITH EnableAudioPlaybackTranscoding=true CAN offline-transcode an AudioBook
    vi.spyOn(api, 'getItem').mockResolvedValue({
      Id: 'ab-transcode-ok',
      Name: 'AudioBook Allowed',
      Type: 'AudioBook',
      MediaType: 'Audio',
    })
    renderItemDetail('ab-transcode-ok')
    await screen.findByText('AudioBook Allowed')
    await waitFor(() => {
      expect(screen.getByRole('button', { name: /Offline Transcode/i })).toBeTruthy()
    })
  })

  it('passes active MediaSourceId when downloading a selected version of a multi-version item', async () => {
    const multiVersionMovie: BaseItemDto = {
      Id: 'movie-mv-1',
      Name: 'Blade Runner',
      Type: 'Movie',
      MediaType: 'Video',
      MediaSources: [
        { Id: 'ms-1080p', Name: '1080p Bluray', Container: 'mkv' },
        { Id: 'ms-4k-hdr', Name: '4K HDR Remux', Container: 'mkv' },
      ],
    }
    vi.spyOn(api, 'getItem').mockResolvedValue(multiVersionMovie)
    const clickedAnchors: Array<{ href: string; download: string }> = []
    vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (
      this: HTMLAnchorElement,
    ) {
      clickedAnchors.push({ href: this.getAttribute('href') || '', download: this.download })
    })

    renderItemDetail('movie-mv-1')

    await screen.findByText('Blade Runner')
    const versionSelect = (await screen.findByDisplayValue('1080p Bluray')) as HTMLSelectElement
    fireEvent.change(versionSelect, { target: { value: 'ms-4k-hdr' } })

    const downloadLink = await screen.findByRole('link', { name: /Download Original/i })
    expect(downloadLink.getAttribute('href')).toBe(
      '/emby/Items/movie-mv-1/Download?MediaSourceId=ms-4k-hdr',
    )

    fireEvent.click(downloadLink)
    expect(clickedAnchors).toContainEqual({
      href: '/emby/Items/movie-mv-1/Download?MediaSourceId=ms-4k-hdr&api_key=test-token',
      download: 'Blade Runner',
    })
  })
})
