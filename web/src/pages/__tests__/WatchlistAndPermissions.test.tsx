import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '../../api/client'
import { MediaCard } from '../../components/MediaCard'
import { resolveRemoteSearchItemType } from '../../components/media/IdentifyModal'
import { OfflineTranscodeModal } from '../../components/media/OfflineTranscodeModal'
import { AudioPlayerProvider } from '../../context/AudioPlayerContext'
import { I18nProvider } from '../../i18n/I18nContext'
import { FavoritesPage } from '../FavoritesPage'
import { LibraryPage } from '../LibraryPage'
import { SearchPage } from '../SearchPage'

vi.mock('../../context/AuthContext', () => ({
  useAuth: () => ({
    auth: { userId: 'u-1', accessToken: 'tok-1', serverId: 'srv-1' },
    user: {
      Id: 'u-1',
      Name: 'Member',
      ServerId: 'srv-1',
      Policy: {
        IsAdministrator: false,
        EnableVideoPlaybackTranscoding: false,
        EnableContentDownloading: true,
        EnableSyncTranscoding: true,
      },
    },
    isAdmin: false,
  }),
}))

describe('Watchlist, Offline Transcode & IdentifyModal', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })

  it('switches between Favorites and Watchlist tabs in FavoritesPage and includes Book, AudioBook, Photo', async () => {
    const getItemsSpy = vi.spyOn(api, 'getItems').mockResolvedValue({
      Items: [{ Id: 'fav-1', Name: 'Favorite Movie', Type: 'Movie' }],
      TotalRecordCount: 1,
    })
    const getWatchlistSpy = vi.spyOn(api, 'getWatchlist').mockResolvedValue({
      Items: [{ Id: 'wl-1', Name: 'Watchlist Show', Type: 'Series' }],
      TotalRecordCount: 1,
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <I18nProvider>
          <MemoryRouter>
            <FavoritesPage />
          </MemoryRouter>
        </I18nProvider>
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(getItemsSpy).toHaveBeenCalledWith(
        'u-1',
        expect.objectContaining({
          filters: 'IsFavorite',
          includeItemTypes: expect.stringContaining('Book'),
        }),
      )
      expect(getItemsSpy).toHaveBeenCalledWith(
        'u-1',
        expect.objectContaining({
          includeItemTypes: expect.stringContaining('AudioBook'),
        }),
      )
      expect(getItemsSpy).toHaveBeenCalledWith(
        'u-1',
        expect.objectContaining({
          includeItemTypes: expect.stringContaining('Photo'),
        }),
      )
      expect(screen.getByText('Favorite Movie')).toBeInTheDocument()
    })

    fireEvent.click(screen.getByRole('button', { name: /想看片单|Watchlist/i }))

    await waitFor(() => {
      expect(getWatchlistSpy).toHaveBeenCalledWith(0, 48)
      expect(screen.getByText('Watchlist Show')).toBeInTheDocument()
    })
  })

  it('creates an offline transcode sync job with selected quality preset', async () => {
    vi.spyOn(api, 'getSyncJobs').mockResolvedValue({
      Items: [
        {
          Id: 'job-1',
          TargetId: 'web-offline',
          Name: 'Dune (720p)',
          Status: 'ReadyToTransfer',
          Progress: 100,
          ItemCount: 1,
          RequestedItemIds: ['m-1'],
          DateCreated: new Date().toISOString(),
        },
      ],
      TotalRecordCount: 1,
    })
    vi.spyOn(api, 'getSyncJobItems').mockResolvedValue({
      Items: [
        {
          Id: 'ji-1',
          JobId: 'job-1',
          ItemId: 'm-1',
          ItemName: 'Dune',
          TargetId: 'web-offline',
          Status: 'ReadyToTransfer',
          Progress: 100,
        },
      ],
      TotalRecordCount: 1,
    })
    const createJobSpy = vi.spyOn(api, 'createSyncJob').mockResolvedValue({
      Job: {
        Id: 'job-2',
        TargetId: 'web-offline',
        Name: 'Dune (720p)',
        Status: 'Queued',
        Progress: 0,
        ItemCount: 1,
        RequestedItemIds: ['m-1'],
        DateCreated: new Date().toISOString(),
      },
      JobItems: [],
    })

    render(
      <I18nProvider>
        <OfflineTranscodeModal
          open
          item={{ Id: 'm-1', Name: 'Dune', Type: 'Movie' }}
          onClose={vi.fn()}
        />
      </I18nProvider>,
    )

    fireEvent.click(screen.getByRole('button', { name: /720p/i }))
    fireEvent.click(screen.getByRole('button', { name: /开始离线转码|Start Offline Transcode/i }))

    await waitFor(() => {
      expect(createJobSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          ItemIds: ['m-1'],
          Quality: 'Medium',
          Bitrate: 4_000_000,
        }),
      )
    })

    const downloadLink = await screen.findByRole('link', { name: /下载文件|Download/i })
    expect(downloadLink.getAttribute('href')).toContain('/emby/Sync/JobItems/ji-1/File')
  })

  it('supports Season and Episode in IdentifyModal remote search type resolution', () => {
    expect(resolveRemoteSearchItemType('Season')).toBe('Season')
    expect(resolveRemoteSearchItemType('Episode')).toBe('Episode')
    expect(resolveRemoteSearchItemType('Movie')).toBe('Movie')
    expect(resolveRemoteSearchItemType('UnknownType')).toBe('Movie')
  })

  it('LibraryPage queries Book,AudioBook for books libraries and SearchPage includes Book,AudioBook in all filter', async () => {
    vi.spyOn(api, 'getItem').mockResolvedValue({
      Id: 'lib-books',
      Name: 'Books & Audiobooks',
      Type: 'CollectionFolder',
      CollectionType: 'books',
    })
    vi.spyOn(api, 'getGenres').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getYears').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getTags').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getItemFilters2').mockResolvedValue({ Genres: [], Tags: [], Years: [], Codecs: [] })
    const getItemsSpy = vi.spyOn(api, 'getItems').mockResolvedValue({
      Items: [{ Id: 'bk-1', Name: 'Dune', Type: 'Book' }],
      TotalRecordCount: 1,
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const { unmount } = render(
      <QueryClientProvider client={qc}>
        <I18nProvider initialLocale="en-US">
          <AudioPlayerProvider>
            <MemoryRouter initialEntries={['/library/lib-books']}>
              <Routes>
                <Route path="/library/:id" element={<LibraryPage />} />
              </Routes>
            </MemoryRouter>
          </AudioPlayerProvider>
        </I18nProvider>
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(getItemsSpy).toHaveBeenCalledWith(
        'u-1',
        expect.objectContaining({
          parentId: 'lib-books',
          includeItemTypes: 'Book,AudioBook',
        }),
      )
    })
    unmount()

    // SearchPage all filter includes Book and AudioBook
    getItemsSpy.mockClear()
    vi.spyOn(api, 'getLiveTvChannels').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <I18nProvider initialLocale="en-US">
          <AudioPlayerProvider>
            <MemoryRouter initialEntries={['/search?q=dune']}>
              <Routes>
                <Route path="/search" element={<SearchPage />} />
              </Routes>
            </MemoryRouter>
          </AudioPlayerProvider>
        </I18nProvider>
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(getItemsSpy).toHaveBeenCalledWith(
        'u-1',
        expect.objectContaining({
          searchTerm: 'dune',
          includeItemTypes: expect.stringMatching(/AudioBook.*Book|Book.*AudioBook/),
        }),
      )
    })
  })

  it('MediaCard quick-plays AudioBook via AudioPlayer and navigates Book cards cleanly to /item/:id without video Play button', async () => {
    const playSpy = vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'load').mockImplementation(() => undefined)

    render(
      <I18nProvider initialLocale="en-US">
        <AudioPlayerProvider>
          <MemoryRouter>
            <MediaCard item={{ Id: 'ab-card', Name: 'Dune AudioBook', Type: 'AudioBook' }} />
            <MediaCard item={{ Id: 'bk-card', Name: 'Dune Novel', Type: 'Book' }} />
          </MemoryRouter>
        </AudioPlayerProvider>
      </I18nProvider>,
    )

    // AudioBook card has quick-play button that invokes AudioPlayer
    const abPlayBtn = screen.getByRole('button', { name: /Dune AudioBook/i })
    fireEvent.click(abPlayBtn)
    await waitFor(() => {
      expect(playSpy).toHaveBeenCalled()
    })

    // Book card links to /item/bk-card and has no video quick-play button
    const bookLinks = screen.getAllByRole('link', { name: /Dune Novel/i })
    expect(bookLinks[0]).toHaveAttribute('href', '/item/bk-card')
    expect(screen.queryByRole('button', { name: /Dune Novel/i })).toBeNull()
  })
})
