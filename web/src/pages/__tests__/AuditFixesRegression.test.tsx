import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  api,
  ApiError,
  downloadAuthenticatedFile,
  openAuthenticatedFileInNewTab,
  saveAuth,
  triggerNativeDownload,
} from '../../api/client'
import type { BookManifest, Party, ScanProgressSnapshot } from '../../api/types'
import { CastButton } from '../../components/CastButton'
import { OfflineTranscodeModal } from '../../components/media/OfflineTranscodeModal'
import { PhotoShareModal } from '../../components/PhotoShareModal'
import { ScanProgressBar } from '../../components/ScanProgressBar'
import { TwoFactorSettings } from '../../components/TwoFactorSettings'
import { WatchTogetherDrawer } from '../../components/WatchTogetherDrawer'
import { AudioPlayerProvider } from '../../context/AudioPlayerContext'
import { AuthProvider } from '../../context/AuthContext'
import { WebSocketContext } from '../../context/WebSocketContext'
import { I18nProvider } from '../../i18n/I18nContext'
import { BookReaderPage } from '../BookReaderPage'
import { ItemDetailPage } from '../ItemDetailPage'
import { PlayerPage } from '../PlayerPage'

function createQc() {
  return new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
}

function seedAuth(overrides: Partial<{ isAdmin: boolean; canDownload: boolean }> = {}) {
  const isAdmin = overrides.isAdmin ?? true
  const canDownload = overrides.canDownload ?? true
  saveAuth({
    accessToken: 'audit-secret-token',
    userId: 'user-audit-1',
    serverId: 'srv-1',
    userName: 'tester',
    isAdmin,
    deviceId: 'dev-audit-1',
  })
  vi.spyOn(api, 'getUser').mockResolvedValue({
    Id: 'user-audit-1',
    Name: 'tester',
    ServerId: 'srv-1',
    Policy: {
      IsAdministrator: isAdmin,
      EnableContentDownloading: canDownload,
      EnableVideoPlaybackTranscoding: true,
    },
  })
}

describe('Audit fixes regression tests', () => {
  const originalClipboardDescriptor = Object.getOwnPropertyDescriptor(navigator, 'clipboard')

  beforeEach(() => {
    vi.restoreAllMocks()
    localStorage.clear()
    localStorage.setItem('ambra_web_locale', 'en-US')
  })

  afterEach(() => {
    cleanup()
    localStorage.clear()
    delete (window as unknown as { chrome?: unknown }).chrome
    if (originalClipboardDescriptor) {
      Object.defineProperty(navigator, 'clipboard', originalClipboardDescriptor)
    } else {
      delete (navigator as unknown as { clipboard?: unknown }).clipboard
    }
    vi.useRealTimers()
  })

  it('Fix #1: BookReaderPage PDF reaches 1.0 on last page, appends #page=N to iframe src, and cleans up savedNotice timer on unmount', async () => {
    seedAuth({ isAdmin: false, canDownload: true })
    const manifest: BookManifest = {
      id: 'pdf-last',
      title: 'Clean Architecture',
      format: 'pdf',
      page_count: 20,
      chapters: [],
      progress: {
        location: 'page:19',
        page_index: 19,
        percent: 1,
      },
    }
    vi.spyOn(api, 'getBookManifest').mockResolvedValue(manifest)
    const saveProgressSpy = vi.spyOn(api, 'saveBookProgress').mockResolvedValue({
      progress: { location: 'page:19', page_index: 19, percent: 1 },
    })
    const clearTimeoutSpy = vi.spyOn(window, 'clearTimeout')

    const { unmount } = render(
      <QueryClientProvider client={createQc()}>
        <I18nProvider initialLocale="en-US">
          <AuthProvider>
            <MemoryRouter initialEntries={['/book/pdf-last']}>
              <Routes>
                <Route path="/book/:id" element={<BookReaderPage />} />
              </Routes>
            </MemoryRouter>
          </AuthProvider>
        </I18nProvider>
      </QueryClientProvider>,
    )

    const iframe = (await screen.findByTestId('pdf-viewer-iframe')) as HTMLIFrameElement
    const pageInput = screen.getByTestId('pdf-page-input') as HTMLInputElement

    // Restored from page_index: 19 -> 1-based page 20 and #page=20 in iframe src
    await waitFor(() => {
      expect(pageInput.value).toBe('20')
      expect(iframe.getAttribute('src')).toBe('/emby/Books/pdf-last/File?api_key=audit-secret-token#page=20')
    })

    // Saving on page 20 of 20 produces percent: 1 (not 19/20 = 0.95)
    fireEvent.click(screen.getByTestId('pdf-save-progress-btn'))
    await waitFor(() => {
      expect(saveProgressSpy).toHaveBeenCalledWith('pdf-last', {
        location: 'page:19',
        page_index: 19,
        percent: 1,
      })
      expect(screen.getByTestId('pdf-save-progress-btn')).toHaveTextContent(/Saved/i)
    })

    // Changing page updates iframe hash fragment
    fireEvent.change(pageInput, { target: { value: '7' } })
    expect(iframe.getAttribute('src')).toBe('/emby/Books/pdf-last/File?api_key=audit-secret-token#page=7')

    // Unmounting clears pending savedNotice timer
    clearTimeoutSpy.mockClear()
    unmount()
    expect(clearTimeoutSpy).toHaveBeenCalled()
  })

  it('Fix #2a: WatchTogetherDrawer does not overwrite parent state with stale activeParty on non-404 polling errors, and clears copy timer on unmount', async () => {
    const party: Party = {
      Id: 'party-err-1',
      Name: 'Transient Error Room',
      HostUserId: 'user-1',
      Members: ['user-1'],
      IsPublic: true,
      InviteCode: 'CODE1',
      State: {
        ItemId: 'm-1',
        PositionTicks: 100,
        IsPaused: false,
        PlaybackRate: 1,
        UpdatedAt: new Date().toISOString(),
      },
      DateCreated: new Date().toISOString(),
    }

    vi.spyOn(api, 'getParty').mockRejectedValue(new ApiError(503, 'Service Unavailable'))
    vi.spyOn(api, 'getPartyMessages').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    const onPartyChange = vi.fn()
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText },
    })
    const clearTimeoutSpy = vi.spyOn(window, 'clearTimeout')

    const { unmount } = render(
      <I18nProvider initialLocale="en-US">
        <WatchTogetherDrawer
          open
          onClose={vi.fn()}
          itemId="m-1"
          itemName="Movie"
          currentUserId="user-1"
          activeParty={party}
          onPartyChange={onPartyChange}
        />
      </I18nProvider>,
    )

    await waitFor(() => {
      expect(api.getParty).toHaveBeenCalledWith('party-err-1')
    })
    expect(onPartyChange).not.toHaveBeenCalled()

    // Copy invite code and wait for UI feedback state before unmount
    const copyBtn = screen.getByText('party-err-1:CODE1').closest('button') || screen.getByRole('button', { name: /copy|复制/i })
    fireEvent.click(copyBtn)
    await waitFor(() => {
      expect(writeText).toHaveBeenCalledWith('party-err-1:CODE1')
    })
    expect(await screen.findByText(/Copied/i)).toBeInTheDocument()

    clearTimeoutSpy.mockClear()
    unmount()
    expect(clearTimeoutSpy).toHaveBeenCalled()
  })

  it('Fix #2b: PlayerPage passes ?party=<roomId> as initialPartyId to WatchTogetherDrawer and joins target room', async () => {
    seedAuth({ isAdmin: true })
    const joinedParty: Party = {
      Id: 'room-42',
      Name: 'Deep Link Room',
      HostUserId: 'host-9',
      Members: ['host-9', 'user-audit-1'],
      IsPublic: true,
      State: {
        ItemId: 'movie-42',
        PositionTicks: 0,
        IsPaused: true,
        PlaybackRate: 1,
        UpdatedAt: new Date().toISOString(),
      },
      DateCreated: new Date().toISOString(),
    }

    vi.spyOn(api, 'getItem').mockResolvedValue({
      Id: 'movie-42',
      Name: 'Movie 42',
      Type: 'Movie',
      RunTimeTicks: 3_600 * 10_000_000,
      UserData: { Played: false, PlaybackPositionTicks: 0 },
    })
    vi.spyOn(api, 'getPlaybackInfo').mockResolvedValue({
      PlaySessionId: 'ps-42',
      MediaSources: [
        {
          Id: 'src-42',
          Container: 'mp4',
          SupportsDirectPlay: true,
          DirectStreamUrl: '/emby/Videos/movie-42/stream?Static=true&MediaSourceId=src-42',
          MediaStreams: [{ Type: 'Video', Index: 0, Codec: 'h264' }],
        },
      ],
    })
    const joinSpy = vi.spyOn(api, 'joinParty').mockResolvedValue(joinedParty)
    vi.spyOn(api, 'getParty').mockResolvedValue(joinedParty)
    vi.spyOn(api, 'getPartyMessages').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'listParties').mockResolvedValue([])

    render(
      <QueryClientProvider client={createQc()}>
        <I18nProvider initialLocale="en-US">
          <AuthProvider>
            <WebSocketContext.Provider value={{ connected: true, subscribePlaystate: () => () => undefined }}>
              <AudioPlayerProvider>
                <MemoryRouter initialEntries={['/play/movie-42?party=room-42']}>
                  <Routes>
                    <Route path="/play/:id" element={<PlayerPage />} />
                  </Routes>
                </MemoryRouter>
              </AudioPlayerProvider>
            </WebSocketContext.Provider>
          </AuthProvider>
        </I18nProvider>
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(joinSpy).toHaveBeenCalledWith('room-42', undefined)
    })
    expect(await screen.findByText('Deep Link Room')).toBeInTheDocument()
  })

  it('Fix #3: CastButton calls session.loadMedia with MediaInfo and LoadRequest on Chromecast connect and handles error callback', async () => {
    seedAuth({ isAdmin: false })
    vi.spyOn(api, 'getCastDevices').mockResolvedValue([])

    class MockMediaInfo {
      contentId: string
      contentType: string
      metadata?: { title?: string }
      constructor(contentId: string, contentType: string) {
        this.contentId = contentId
        this.contentType = contentType
      }
    }
    class MockLoadRequest {
      mediaInfo: MockMediaInfo
      autoplay?: boolean
      currentTime?: number
      constructor(mediaInfo: MockMediaInfo) {
        this.mediaInfo = mediaInfo
      }
    }
    class MockGenericMediaMetadata {
      title?: string
    }

    const loadMedia = vi.fn((_req, onSuccess) => {
      onSuccess({ mediaSessionId: 1 })
    })
    const requestSession = vi.fn((onSuccess) => {
      onSuccess({ loadMedia })
    })

    ;(window as unknown as { chrome: unknown }).chrome = {
      cast: {
        isAvailable: true,
        requestSession,
        media: {
          MediaInfo: MockMediaInfo,
          LoadRequest: MockLoadRequest,
          GenericMediaMetadata: MockGenericMediaMetadata,
        },
      },
    }

    render(
      <I18nProvider initialLocale="en-US">
        <AuthProvider>
          <CastButton
            itemId="movie-cast-1"
            itemName="Arrival"
            currentPositionTicks={450_000_000}
          />
        </AuthProvider>
      </I18nProvider>,
    )

    fireEvent.click(screen.getByTestId('cast-button'))
    await screen.findByTestId('cast-chromecast-btn')
    fireEvent.click(screen.getByTestId('cast-chromecast-btn'))

    expect(requestSession).toHaveBeenCalledTimes(1)
    expect(loadMedia).toHaveBeenCalledTimes(1)
    const reqArg = loadMedia.mock.calls[0][0] as MockLoadRequest
    expect(reqArg.autoplay).toBe(true)
    expect(reqArg.currentTime).toBe(45)
    expect(reqArg.mediaInfo.contentType).toBe('video/mp4')
    expect(reqArg.mediaInfo.contentId).toContain('/emby/Videos/movie-cast-1/stream?Static=true')
    expect(reqArg.mediaInfo.metadata?.title).toBe('Arrival')
    expect(screen.getByTestId('cast-chromecast-hint')).toBeTruthy()

    // Error callback path
    loadMedia.mockImplementationOnce((_req, _onSuccess, onError) => {
      onError({ description: 'Receiver rejected media' })
    })
    fireEvent.click(screen.getByTestId('cast-chromecast-btn'))
    expect(await screen.findByText('Receiver rejected media')).toBeInTheDocument()
  })

  it('Fix #4: ScanProgressBar does not display fake 100% completed banner after scan is cancelled', async () => {
    const now = new Date().toISOString()
    let currentSnap: ScanProgressSnapshot = {
      running: true,
      phase: 'enriching',
      library_name: 'Movies',
      total: 100,
      processed: 30,
      added: 10,
      updated: 20,
      skipped: 0,
      failed: 0,
      percentage: 30,
      updated_at: now,
    }

    vi.spyOn(api, 'getScanProgress').mockImplementation(async () => currentSnap)
    const cancelSpy = vi.spyOn(api, 'cancelScan').mockImplementation(async () => {
      currentSnap = {
        ...currentSnap,
        running: false,
        phase: 'idle',
        percentage: 0,
      }
      return { status: 'canceled' }
    })

    const qc = createQc()
    render(
      <QueryClientProvider client={qc}>
        <I18nProvider initialLocale="en-US">
          <ScanProgressBar variant="card" />
        </I18nProvider>
      </QueryClientProvider>,
    )

    expect(await screen.findByTestId('scan-progress-card')).toBeInTheDocument()
    const cancelBtn = screen.getByRole('button', { name: /cancel|取消/i })
    fireEvent.click(cancelBtn)

    await waitFor(() => {
      expect(cancelSpy).toHaveBeenCalledTimes(1)
      expect(screen.queryByTestId('scan-progress-card')).not.toBeInTheDocument()
    })
    expect(screen.queryByText(/100%/)).not.toBeInTheDocument()
  })

  it('Fix #5: OfflineTranscodeModal ignores stale polling responses after switching items or unmounting', async () => {
    let resolveFirstJobs!: (val: { Items: Array<{ Id: string; Name: string; Status: string; Progress: number; RequestedItemIds: string[] }>; TotalRecordCount: number }) => void
    const firstJobsPromise = new Promise<{ Items: Array<{ Id: string; Name: string; Status: string; Progress: number; RequestedItemIds: string[] }>; TotalRecordCount: number }>((res) => {
      resolveFirstJobs = res
    })

    const getSyncJobsSpy = vi
      .spyOn(api, 'getSyncJobs')
      .mockImplementationOnce(() => firstJobsPromise as never)
      .mockResolvedValue({
        Items: [
          {
            Id: 'job-item-2',
            Name: 'Item 2 (1080p)',
            Status: 'Completed',
            Progress: 100,
            RequestedItemIds: ['item-2'],
          },
        ],
        TotalRecordCount: 1,
      })
    vi.spyOn(api, 'getSyncJobItems').mockResolvedValue({ Items: [], TotalRecordCount: 0 })

    const { rerender, unmount } = render(
      <I18nProvider initialLocale="en-US">
        <OfflineTranscodeModal
          open
          item={{ Id: 'item-1', Name: 'Item 1', Type: 'Movie' }}
          onClose={vi.fn()}
        />
      </I18nProvider>,
    )

    // Switch item before first poll finishes
    rerender(
      <I18nProvider initialLocale="en-US">
        <OfflineTranscodeModal
          open
          item={{ Id: 'item-2', Name: 'Item 2', Type: 'Movie' }}
          onClose={vi.fn()}
        />
      </I18nProvider>,
    )

    expect(await screen.findByText('Item 2 (1080p)')).toBeInTheDocument()

    // Now resolve the stale poll from item-1; it must NOT overwrite item-2's state
    await act(async () => {
      resolveFirstJobs({
        Items: [
          {
            Id: 'job-stale',
            Name: 'Stale Job',
            Status: 'Queued',
            Progress: 10,
            RequestedItemIds: ['item-2'],
          },
        ],
        TotalRecordCount: 1,
      })
      await Promise.resolve()
    })

    expect(getSyncJobsSpy).toHaveBeenCalledTimes(2)
    expect(screen.getByText('Item 2 (1080p)')).toBeInTheDocument()
    expect(screen.queryByText('Stale Job')).not.toBeInTheDocument()
    unmount()
  })

  it('Fix #6: Authenticated download helper revokes blob URL, and large video links use triggerNativeDownload without api_key in static DOM or res.blob() OOM', async () => {
    seedAuth({ isAdmin: false, canDownload: true })

    vi.useFakeTimers()
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue({
      ok: true,
      status: 200,
      headers: new Headers({ 'content-disposition': 'attachment; filename="book.pdf"' }),
      blob: async () => new Blob(['pdf-binary-data']),
    } as Response)
    const createUrlSpy = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:auth-download-1')
    const revokeUrlSpy = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => undefined)
    const clickedAnchors: Array<{ href: string; download: string; isConnected: boolean }> = []
    const clickSpy = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) {
      clickedAnchors.push({
        href: this.getAttribute('href') || '',
        download: this.download,
        isConnected: this.isConnected,
      })
    })

    await downloadAuthenticatedFile('/emby/Books/b-1/File?download=1&api_key=should-strip', 'fallback.pdf')

    expect(fetchSpy).toHaveBeenCalledTimes(1)
    const [fetchedUrl, fetchInit] = fetchSpy.mock.calls[0]
    expect(String(fetchedUrl)).toBe('/emby/Books/b-1/File?download=1')
    expect(String(fetchedUrl)).not.toContain('api_key')
    const headers = fetchInit?.headers as Headers
    expect(headers.get('Authorization')).toContain('Token="audit-secret-token"')
    expect(createUrlSpy).toHaveBeenCalledTimes(1)
    expect(clickSpy).toHaveBeenCalledTimes(1)
    expect(revokeUrlSpy).not.toHaveBeenCalled()
    vi.advanceTimersByTime(1000)
    expect(revokeUrlSpy).toHaveBeenCalledWith('blob:auth-download-1')
    vi.useRealTimers()

    // Direct triggerNativeDownload uses detached <a> with resolved api_key and zero fetch/blob buffering
    fetchSpy.mockClear()
    clickedAnchors.length = 0
    triggerNativeDownload('/emby/Items/m-1/Download', 'Movie.mkv')
    expect(fetchSpy).not.toHaveBeenCalled()
    expect(clickedAnchors).toEqual([
      {
        href: '/emby/Items/m-1/Download?api_key=audit-secret-token',
        download: 'Movie.mkv',
        isConnected: false,
      },
    ])

    // Verify OfflineTranscodeModal download link has no api_key in static href and uses triggerNativeDownload on click
    vi.spyOn(api, 'getSyncJobs').mockResolvedValue({
      Items: [
        {
          Id: 'job-dl-1',
          Name: 'Dune (1080p)',
          Status: 'Completed',
          Progress: 100,
          RequestedItemIds: ['m-dl-1'],
        },
      ],
      TotalRecordCount: 1,
    })
    vi.spyOn(api, 'getSyncJobItems').mockResolvedValue({
      Items: [{ Id: 'ji-dl-1', JobId: 'job-dl-1', ItemId: 'm-dl-1', Status: 'Completed' }],
      TotalRecordCount: 1,
    })

    const { unmount } = render(
      <I18nProvider initialLocale="en-US">
        <OfflineTranscodeModal
          open
          item={{ Id: 'm-dl-1', Name: 'Dune', Type: 'Movie' }}
          onClose={vi.fn()}
        />
      </I18nProvider>,
    )

    const offlineLink = await screen.findByRole('link', { name: /Download/i })
    expect(offlineLink.getAttribute('href')).toBe('/emby/Sync/JobItems/ji-dl-1/File')
    expect(offlineLink.getAttribute('href')).not.toContain('api_key')
    fetchSpy.mockClear()
    clickedAnchors.length = 0
    fireEvent.click(offlineLink)
    expect(fetchSpy).not.toHaveBeenCalled()
    expect(clickedAnchors).toContainEqual({
      href: '/emby/Sync/JobItems/ji-dl-1/File?api_key=audit-secret-token',
      download: 'Dune (1080p)',
      isConnected: false,
    })
    unmount()

    // Verify ItemDetailPage download link has no api_key in static href and uses triggerNativeDownload on click
    vi.spyOn(api, 'getItem').mockResolvedValue({
      Id: 'm-detail-1',
      Name: 'Blade Runner',
      Type: 'Movie',
      MediaSources: [{ Id: 'ms-1', Container: 'mkv', MediaStreams: [] }],
      UserData: { Played: false },
    })
    vi.spyOn(api, 'getSimilarItems').mockResolvedValue({ Items: [], TotalRecordCount: 0 })

    render(
      <QueryClientProvider client={createQc()}>
        <I18nProvider initialLocale="en-US">
          <AuthProvider>
            <AudioPlayerProvider>
              <MemoryRouter initialEntries={['/item/m-detail-1']}>
                <Routes>
                  <Route path="/item/:id" element={<ItemDetailPage />} />
                </Routes>
              </MemoryRouter>
            </AudioPlayerProvider>
          </AuthProvider>
        </I18nProvider>
      </QueryClientProvider>,
    )

    const detailDownloadLink = await screen.findByRole('link', { name: /Download Original/i })
    expect(detailDownloadLink.getAttribute('href')).toBe(
      '/emby/Items/m-detail-1/Download?MediaSourceId=ms-1',
    )
    expect(detailDownloadLink.getAttribute('href')).not.toContain('api_key')
    fetchSpy.mockClear()
    clickedAnchors.length = 0
    fireEvent.click(detailDownloadLink)
    expect(fetchSpy).not.toHaveBeenCalled()
    expect(clickedAnchors).toContainEqual({
      href: '/emby/Items/m-detail-1/Download?MediaSourceId=ms-1&api_key=audit-secret-token',
      download: 'Blade Runner',
      isConnected: false,
    })
  })

  it('Fix #6b: openAuthenticatedFileInNewTab opens popup synchronously before fetch, navigates via location.replace, and cleans up on error or popup block', async () => {
    seedAuth({ isAdmin: false, canDownload: true })
    vi.useFakeTimers()

    let resolveFetch!: (res: Response) => void
    const pendingFetch = new Promise<Response>((res) => {
      resolveFetch = res
    })
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockReturnValueOnce(pendingFetch)
    const createUrlSpy = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:open-tab-1')
    const revokeUrlSpy = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => undefined)

    const replaceSpy = vi.fn()
    const closeSpy = vi.fn()
    const mockPopup = {
      opener: window as unknown,
      location: { replace: replaceSpy },
      close: closeSpy,
    }
    const openSpy = vi.spyOn(window, 'open').mockReturnValueOnce(mockPopup as unknown as Window)

    const openPromise = openAuthenticatedFileInNewTab('/emby/Books/b-9/File?api_key=strip-me', '#page=3')

    // Popup MUST be opened synchronously BEFORE fetch resolves (avoids browser popup blockers)
    expect(openSpy).toHaveBeenCalledTimes(1)
    expect(openSpy).toHaveBeenCalledWith('about:blank', '_blank')
    expect(mockPopup.opener).toBeNull()
    expect(replaceSpy).not.toHaveBeenCalled()

    resolveFetch({
      ok: true,
      status: 200,
      headers: new Headers(),
      blob: async () => new Blob(['pdf-content']),
    } as Response)

    await openPromise

    expect(fetchSpy).toHaveBeenCalledTimes(1)
    expect(String(fetchSpy.mock.calls[0][0])).toBe('/emby/Books/b-9/File')
    expect(createUrlSpy).toHaveBeenCalledTimes(1)
    expect(replaceSpy).toHaveBeenCalledWith('blob:open-tab-1#page=3')
    expect(closeSpy).not.toHaveBeenCalled()
    expect(revokeUrlSpy).not.toHaveBeenCalled()

    vi.advanceTimersByTime(60_000)
    expect(revokeUrlSpy).toHaveBeenCalledWith('blob:open-tab-1')

    // Error path: fetch fails -> closes popup without leaking objectUrl
    const errCloseSpy = vi.fn()
    openSpy.mockReturnValueOnce({
      opener: window as unknown,
      location: { replace: vi.fn() },
      close: errCloseSpy,
    } as unknown as Window)
    fetchSpy.mockResolvedValueOnce({
      ok: false,
      status: 403,
      headers: new Headers(),
    } as Response)

    await expect(openAuthenticatedFileInNewTab('/emby/Books/b-9/File')).rejects.toThrow(ApiError)
    expect(errCloseSpy).toHaveBeenCalledTimes(1)

    // Popup blocked path: window.open returns null -> throws cleanly without calling fetch or createObjectURL
    fetchSpy.mockClear()
    createUrlSpy.mockClear()
    openSpy.mockReturnValueOnce(null)
    await expect(openAuthenticatedFileInNewTab('/emby/Books/b-9/File')).rejects.toThrow(/Popup blocked/i)
    expect(fetchSpy).not.toHaveBeenCalled()
    expect(createUrlSpy).not.toHaveBeenCalled()

    vi.useRealTimers()
  })

  it('Fix #7: PhotoShareModal and TwoFactorSettings clean up copy feedback setTimeout on unmount', async () => {
    seedAuth({ isAdmin: true })
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText },
    })

    // PhotoShareModal
    vi.spyOn(api, 'getPhotoShares').mockResolvedValue([
      {
        Token: 'tok-share-1',
        Title: 'Vacation',
        HasPassword: false,
        CreatedAt: new Date().toISOString(),
      },
    ])
    const clearTimeoutSpy = vi.spyOn(window, 'clearTimeout')

    const { unmount: unmountShare } = render(
      <QueryClientProvider client={createQc()}>
        <I18nProvider initialLocale="en-US">
          <PhotoShareModal open defaultTitle="Vacation" onClose={vi.fn()} />
        </I18nProvider>
      </QueryClientProvider>,
    )

    await screen.findByTestId('photo-share-row-tok-share-1')
    const shareCopyBtn = screen.getByRole('button', { name: /^Copy$|复制/i })
    fireEvent.click(shareCopyBtn)
    await waitFor(() => {
      expect(writeText).toHaveBeenCalled()
      expect(shareCopyBtn.querySelector('.text-emerald-400')).toBeTruthy()
    })
    clearTimeoutSpy.mockClear()
    unmountShare()
    expect(clearTimeoutSpy).toHaveBeenCalled()

    // TwoFactorSettings
    vi.spyOn(api, 'get2FAStatus').mockResolvedValue({ Enabled: false, RemainingRecoveryCodes: 0 })
    vi.spyOn(api, 'setup2FA').mockResolvedValue({
      Secret: 'JBSWY3DPEHPK3PXP',
      OtpAuthUri: 'otpauth://totp/Ambra:tester?secret=JBSWY3DPEHPK3PXP',
    })

    const { unmount: unmount2fa } = render(
      <QueryClientProvider client={createQc()}>
        <I18nProvider initialLocale="en-US">
          <TwoFactorSettings userId="user-audit-1" />
        </I18nProvider>
      </QueryClientProvider>,
    )

    const enableBtn = await screen.findByRole('button', { name: /Enable 2FA|启用两步验证|开始设置/i })
    fireEvent.click(enableBtn)
    await screen.findByText('JBSWY3DPEHPK3PXP')
    const copySecretBtn = screen.getByTestId('totp-secret-value').parentElement!.querySelector('button')!
    fireEvent.click(copySecretBtn)
    await waitFor(() => {
      expect(writeText).toHaveBeenCalledWith('JBSWY3DPEHPK3PXP')
      expect(copySecretBtn.querySelector('.text-emerald-400')).toBeTruthy()
    })
    clearTimeoutSpy.mockClear()
    unmount2fa()
    expect(clearTimeoutSpy).toHaveBeenCalled()
  })
})
