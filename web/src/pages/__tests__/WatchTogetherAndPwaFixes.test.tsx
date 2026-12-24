import fs from 'node:fs'
import path from 'node:path'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, ApiError, saveAuth } from '../../api/client'
import type { BaseItemDto, Party } from '../../api/types'
import { OfflineTranscodeModal } from '../../components/media/OfflineTranscodeModal'
import { IdentifyModal } from '../../components/media/IdentifyModal'
import { WatchTogetherDrawer } from '../../components/WatchTogetherDrawer'
import { AudioPlayerProvider } from '../../context/AudioPlayerContext'
import { AuthProvider, useAuth } from '../../context/AuthContext'
import { WebSocketContext, type PlaystateCommand } from '../../context/WebSocketContext'
import { I18nProvider } from '../../i18n/I18nContext'
import { StreamMkvRemuxer } from '../../player/streamMkvRemuxer'
import * as wasmRemuxerMod from '../../player/wasmRemuxer'
import { CollectionsPage } from '../CollectionsPage'
import { ItemDetailPage } from '../ItemDetailPage'
import { PlayerPage } from '../PlayerPage'
import { SearchPage } from '../SearchPage'

function jsonRes(data: unknown, status = 200) {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: new Headers({ 'content-type': 'application/json' }),
    json: async () => data,
    text: async () => JSON.stringify(data),
  } as Response
}

function createTestQueryClient() {
  return new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
}

describe('v0.17.0 Web UI & PWA Review Fixes', () => {
  beforeEach(() => {
    localStorage.clear()
    sessionStorage.clear()
    vi.restoreAllMocks()
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('Fix #1: PlayerPage ignores self-echo party commands and reconciles play/pause on party Seek', async () => {
    saveAuth({
      accessToken: 'tok-wt',
      userId: 'aaaa-bbbb-cccc',
      serverId: 'srv-1',
      userName: 'Alice',
      isAdmin: true,
      deviceId: 'dev-1',
    })

    const party: Party = {
      Id: 'party-sync-1',
      Name: 'Sync Room',
      HostUserId: 'aaaa-bbbb-cccc',
      Members: ['aaaa-bbbb-cccc', 'dddd-eeee-ffff'],
      IsPublic: true,
      State: {
        ItemId: 'movie-wt-1',
        PositionTicks: 0,
        IsPaused: false,
        PlaybackRate: 1,
        UpdatedAt: new Date().toISOString(),
      },
      DateCreated: new Date().toISOString(),
    }

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url === '/emby/Users/aaaa-bbbb-cccc') {
        return jsonRes({
          Id: 'aaaa-bbbb-cccc',
          Name: 'Alice',
          ServerId: 'srv-1',
          Policy: { IsAdministrator: true, EnableVideoPlaybackTranscoding: true },
        })
      }
      if (url === '/emby/Users/aaaa-bbbb-cccc/Items/movie-wt-1') {
        return jsonRes({
          Id: 'movie-wt-1',
          Name: 'Watch Together Movie',
          Type: 'Movie',
          RunTimeTicks: 3_600 * 10_000_000,
          UserData: { Played: false, PlaybackPositionTicks: 0 },
        })
      }
      if (url.startsWith('/emby/Items/movie-wt-1/PlaybackInfo')) {
        return jsonRes({
          PlaySessionId: 'sess-wt-1',
          MediaSources: [
            {
              Id: 'src-1',
              Container: 'mp4',
              SupportsDirectPlay: true,
              DirectStreamUrl: '/emby/Videos/movie-wt-1/stream?Static=true&MediaSourceId=src-1',
              MediaStreams: [{ Type: 'Video', Index: 0, Codec: 'h264' }],
            },
          ],
        })
      }
      if (url.includes('/emby/Parties/Messages')) {
        return jsonRes({ Items: [], TotalRecordCount: 0 })
      }
      if (url.includes('/emby/Parties')) {
        return jsonRes(party)
      }
      return jsonRes({})
    })

    const playSpy = vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined)
    const pauseSpy = vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => undefined)

    let emitPlaystate: ((cmd: PlaystateCommand) => void) | null = null
    const subscribePlaystate = (cb: (cmd: PlaystateCommand) => void) => {
      emitPlaystate = cb
      return () => {
        emitPlaystate = null
      }
    }

    const qc = createTestQueryClient()
    render(
      <QueryClientProvider client={qc}>
        <I18nProvider>
          <AuthProvider>
            <WebSocketContext.Provider value={{ connected: true, subscribePlaystate }}>
              <AudioPlayerProvider>
                <MemoryRouter initialEntries={['/play/movie-wt-1?party=create']}>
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
      expect(document.querySelector('video')).toBeTruthy()
      expect(emitPlaystate).toBeTruthy()
    })

    // Wait for party join to populate activeParty
    await waitFor(() => {
      expect(screen.getByText('Sync Room')).toBeInTheDocument()
    })

    const video = document.querySelector('video') as HTMLVideoElement
    playSpy.mockClear()
    pauseSpy.mockClear()

    // 1. Self-echo command (ControllingUserId matches normalized userId without dashes / uppercase) must be ignored
    Object.defineProperty(video, 'paused', { configurable: true, value: false })
    act(() => {
      emitPlaystate?.({
        Command: 'Pause',
        PartyId: 'party-sync-1',
        ItemId: 'movie-wt-1',
        ControllingUserId: 'AAAABBBBCCCC',
      })
    })
    expect(pauseSpy).not.toHaveBeenCalled()

    // 2. Peer Seek with IsPaused === false while video is paused -> calls play() and seeks
    Object.defineProperty(video, 'paused', { configurable: true, value: true })
    act(() => {
      emitPlaystate?.({
        Command: 'Seek',
        PartyId: 'party-sync-1',
        ItemId: 'movie-wt-1',
        ControllingUserId: 'dddd-eeee-ffff',
        SeekPositionTicks: 60 * 10_000_000,
        IsPaused: false,
      })
    })
    expect(playSpy).toHaveBeenCalledTimes(1)
    expect(video.currentTime).toBe(60)

    // 3. Peer Seek with IsPaused === true while video is playing -> calls pause()
    Object.defineProperty(video, 'paused', { configurable: true, value: false })
    act(() => {
      emitPlaystate?.({
        Command: 'Seek',
        PartyId: 'party-sync-1',
        ItemId: 'movie-wt-1',
        ControllingUserId: 'dddd-eeee-ffff',
        SeekPositionTicks: 90 * 10_000_000,
        IsPaused: true,
      })
    })
    expect(pauseSpy).toHaveBeenCalledTimes(1)
    expect(video.currentTime).toBe(90)
  })

  it('Fix #2: CollectionsPage visibility toggle updates and invalidates ["item", userId, target.Id]', async () => {
    saveAuth({
      accessToken: 'tok-col',
      userId: 'u-1',
      serverId: 'srv-1',
      userName: 'Owner',
      isAdmin: true,
      deviceId: 'dev-1',
    })

    let isPublicState = false
    vi.spyOn(api, 'getUser').mockResolvedValue({
      Id: 'u-1',
      Name: 'Owner',
      ServerId: 'srv-1',
      Policy: { IsAdministrator: true },
    })
    vi.spyOn(api, 'getItems').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getItem').mockImplementation(async () => ({
      Id: 'pl-1',
      Name: 'My Playlist',
      Type: 'Playlist',
      ParentId: 'u-1',
      IsPublic: isPublicState,
    }))
    vi.spyOn(api, 'getPlaylistItems').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    const visSpy = vi.spyOn(api, 'setPlaylistVisibility').mockImplementation(async (_id, next) => {
      isPublicState = next
      return { IsPublic: next }
    })

    const qc = createTestQueryClient()
    const invalidateSpy = vi.spyOn(qc, 'invalidateQueries')

    render(
      <QueryClientProvider client={qc}>
        <I18nProvider>
          <AuthProvider>
            <AudioPlayerProvider>
              <MemoryRouter initialEntries={['/collections/pl-1']}>
                <Routes>
                  <Route path="/collections/:id" element={<CollectionsPage />} />
                </Routes>
              </MemoryRouter>
            </AudioPlayerProvider>
          </AuthProvider>
        </I18nProvider>
      </QueryClientProvider>,
    )

    const toggleBtn = await screen.findByTestId('playlist-visibility-toggle')
    fireEvent.click(toggleBtn)

    await waitFor(() => {
      expect(visSpy).toHaveBeenCalledWith('pl-1', true)
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['collections', 'u-1'] })
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['item', 'u-1', 'pl-1'] })
    })

    const cached = qc.getQueryData<BaseItemDto>(['item', 'u-1', 'pl-1'])
    expect(cached?.IsPublic).toBe(true)
  })

  it('Fix #3: WatchTogetherDrawer exits cleanly on 404 and sets UserName on optimistic fallback', async () => {
    const activeParty: Party = {
      Id: 'party-404',
      Name: 'Expiring Room',
      HostUserId: 'host-1',
      Members: ['host-1', 'user-2'],
      IsPublic: true,
      State: {
        ItemId: 'movie-1',
        PositionTicks: 0,
        IsPaused: false,
        PlaybackRate: 1,
        UpdatedAt: new Date().toISOString(),
      },
      Messages: [
        {
          Id: 'm-1',
          PartyId: 'party-404',
          UserId: 'host-1',
          UserName: 'Host',
          Text: 'Old message',
          SentAt: new Date().toISOString(),
        },
      ],
      DateCreated: new Date().toISOString(),
    }

    vi.spyOn(api, 'getParty').mockRejectedValueOnce(new ApiError(404, 'Not Found'))
    vi.spyOn(api, 'getPartyMessages').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    const onPartyChange = vi.fn()

    const { unmount } = render(
      <I18nProvider>
        <WatchTogetherDrawer
          open
          onClose={vi.fn()}
          itemId="movie-1"
          itemName="Movie"
          currentUserId="user-2"
          currentUserName="Bob"
          activeParty={activeParty}
          onPartyChange={onPartyChange}
        />
      </I18nProvider>,
    )

    await waitFor(() => {
      expect(onPartyChange).toHaveBeenCalledWith(null)
    })
    unmount()

    // Now test optimistic fallback when postPartyMessage resolves void
    const getPartySpy = vi.spyOn(api, 'getParty').mockResolvedValue(activeParty)
    vi.spyOn(api, 'postPartyMessage').mockResolvedValue(undefined)

    render(
      <I18nProvider>
        <WatchTogetherDrawer
          open
          onClose={vi.fn()}
          itemId="movie-1"
          itemName="Movie"
          currentUserId="user-2"
          currentUserName="Bob"
          activeParty={activeParty}
          onPartyChange={vi.fn()}
        />
      </I18nProvider>,
    )

    await waitFor(() => {
      expect(getPartySpy).toHaveBeenCalledWith('party-404')
    })

    const chatInput = screen.getByPlaceholderText(/发送聊天消息|Type a message/i)
    fireEvent.change(chatInput, { target: { value: 'Hi from Bob' } })
    fireEvent.submit(chatInput.closest('form')!)

    await waitFor(() => {
      expect(screen.getByText('Hi from Bob')).toBeInTheDocument()
      expect(screen.getByText('Bob')).toBeInTheDocument()
    })
  })

  it('Fix #4: ItemDetailPage allows Identify on Season/Episode and IdentifyModal sends ItemId/IndexNumber/ParentIndexNumber', async () => {
    saveAuth({
      accessToken: 'tok-id',
      userId: 'u-admin',
      serverId: 'srv-1',
      userName: 'Admin',
      isAdmin: true,
      deviceId: 'dev-1',
    })

    vi.spyOn(api, 'getUser').mockResolvedValue({
      Id: 'u-admin',
      Name: 'Admin',
      ServerId: 'srv-1',
      Policy: { IsAdministrator: true },
    })
    vi.spyOn(api, 'getSimilarItems').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getEpisodes').mockResolvedValue({ Items: [], TotalRecordCount: 0 })

    const seasonItem: BaseItemDto = {
      Id: 'season-2',
      Name: 'Season 2',
      Type: 'Season',
      SeriesId: 'series-1',
      IndexNumber: 2,
    }
    vi.spyOn(api, 'getItem').mockResolvedValue(seasonItem)

    const qc = createTestQueryClient()
    const { unmount } = render(
      <QueryClientProvider client={qc}>
        <I18nProvider>
          <AuthProvider>
            <AudioPlayerProvider>
              <MemoryRouter initialEntries={['/item/season-2']}>
                <Routes>
                  <Route path="/item/:id" element={<ItemDetailPage />} />
                </Routes>
              </MemoryRouter>
            </AudioPlayerProvider>
          </AuthProvider>
        </I18nProvider>
      </QueryClientProvider>,
    )

    await screen.findByText('Season 2')
    expect(screen.getByRole('button', { name: /识别|Identify/i })).toBeInTheDocument()
    unmount()

    // IdentifyModal sends ItemId, IndexNumber, and ParentIndexNumber in remoteSearch payload
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue(jsonRes([]))
    const epItem: BaseItemDto = {
      Id: 'ep-s2e5',
      Name: 'Episode 5',
      Type: 'Episode',
      IndexNumber: 5,
      ParentIndexNumber: 2,
    }

    render(
      <QueryClientProvider client={createTestQueryClient()}>
        <I18nProvider>
          <IdentifyModal open item={epItem} onClose={vi.fn()} />
        </I18nProvider>
      </QueryClientProvider>,
    )

    fireEvent.click(screen.getByRole('button', { name: /搜索候选匹配|Search/i }))

    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalled()
    })

    const [url, init] = fetchSpy.mock.calls[0]
    expect(String(url)).toContain('/emby/Items/RemoteSearch/Episode')
    const parsedBody = JSON.parse(String(init?.body))
    expect(parsedBody).toMatchObject({
      ItemId: 'ep-s2e5',
      SearchInfo: {
        Name: 'Episode 5',
        IndexNumber: 5,
        ParentIndexNumber: 2,
      },
    })
  })

  it('Fix #5: PWA manifest uses relative ./ paths and sw.js uses network-first for navigation & Response.error() fallback', () => {
    const manifestPath = path.resolve(__dirname, '../../../public/manifest.webmanifest')
    const swPath = path.resolve(__dirname, '../../../public/sw.js')

    const manifest = JSON.parse(fs.readFileSync(manifestPath, 'utf-8'))
    expect(manifest.start_url).toBe('./')
    expect(manifest.scope).toBe('./')
    expect(manifest.icons[0].src).toBe('./favicon.svg')

    const swSource = fs.readFileSync(swPath, 'utf-8')
    expect(swSource).toContain("request.mode === 'navigate'")
    expect(swSource).toContain("url.pathname.includes('/assets/')")
    expect(swSource).toContain('cached || Response.error()')
    expect(swSource).toContain("request.headers.has('Authorization')")
    expect(swSource).toContain("request.headers.has('X-Emby-Token')")
    expect(swSource).toContain("request.headers.has('X-MediaBrowser-Token')")
    expect(swSource).toContain("api_key")
    expect(swSource).toContain("'/embywebsocket'")
    expect(swSource).toContain("'/Requests'")
    expect(swSource).toContain("'/Discover'")
    expect(swSource).toContain("'/Cast'")
    expect(swSource).toContain("'/Books'")
    expect(swSource).toContain("no-store")
    expect(swSource).toContain("private")
    expect(swSource).toContain('STATIC_ASSET_RE')
  })

  it('Fix #6: SearchPage queries Live TV channels and filters by Name or Number with /livetv?channel= link', async () => {
    saveAuth({
      accessToken: 'tok-search',
      userId: 'u-1',
      serverId: 'srv-1',
      userName: 'Tester',
      isAdmin: false,
      deviceId: 'dev-1',
    })

    vi.spyOn(api, 'getUser').mockResolvedValue({
      Id: 'u-1',
      Name: 'Tester',
      ServerId: 'srv-1',
      Policy: { IsAdministrator: false, EnableLiveTvAccess: true },
    })
    vi.spyOn(api, 'getItems').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    const liveTvSpy = vi.spyOn(api, 'getLiveTvChannels').mockResolvedValue({
      Items: [
        { Id: 'ch-cctv5', Name: 'CCTV-5 体育', Number: '505' },
        { Id: 'ch-bbc', Name: 'BBC World', Number: '101' },
      ],
      TotalRecordCount: 2,
    })

    render(
      <QueryClientProvider client={createTestQueryClient()}>
        <I18nProvider>
          <AuthProvider>
            <AudioPlayerProvider>
              <MemoryRouter initialEntries={['/search?q=505']}>
                <Routes>
                  <Route path="/search" element={<SearchPage />} />
                </Routes>
              </MemoryRouter>
            </AudioPlayerProvider>
          </AuthProvider>
        </I18nProvider>
      </QueryClientProvider>,
    )

    const channelLink = await screen.findByRole('link', { name: /CCTV-5 体育/i })
    expect(channelLink).toHaveAttribute('href', '/livetv?channel=ch-cctv5')
    expect(screen.queryByText('BBC World')).not.toBeInTheDocument()
    expect(liveTvSpy).toHaveBeenCalled()
  })

  it('Fix #7: OfflineTranscodeModal excludes unrelated jobs & non-ready items; PlayerPage enforces explicit EnableVideoPlaybackTranscoding', async () => {
    vi.spyOn(api, 'getSyncJobs').mockResolvedValue({
      Items: [
        {
          Id: 'job-folder-unrelated',
          Name: 'Library Sync (no RequestedItemIds)',
          Status: 'Completed',
          Progress: 100,
          RequestedItemIds: [],
        },
        {
          Id: 'job-target',
          Name: 'Target Movie (1080p)',
          Status: 'Completed',
          Progress: 100,
          RequestedItemIds: ['movie-99'],
        },
      ],
      TotalRecordCount: 2,
    })
    vi.spyOn(api, 'getSyncJobItems').mockResolvedValue({
      Items: [
        { Id: 'ji-queued', JobId: 'job-target', ItemId: 'movie-99', Status: 'Queued' },
        { Id: 'ji-ready', JobId: 'job-target', ItemId: 'movie-99', Status: 'ReadyToTransfer' },
      ],
      TotalRecordCount: 2,
    })

    const { unmount } = render(
      <I18nProvider>
        <OfflineTranscodeModal
          open
          item={{ Id: 'movie-99', Name: 'Target Movie', Type: 'Movie' }}
          onClose={vi.fn()}
        />
      </I18nProvider>,
    )

    await screen.findByText('Target Movie (1080p)')
    expect(screen.queryByText('Library Sync (no RequestedItemIds)')).not.toBeInTheDocument()

    // Only ji-ready should produce a download link, not ji-queued despite parent job.Status === 'Completed'
    const downloadLinks = screen.getAllByRole('link')
    expect(downloadLinks).toHaveLength(1)
    expect(downloadLinks[0].getAttribute('href')).toContain('ji-ready')
    unmount()

    // PlayerPage canServerTranscode must be false when non-admin user lacks EnableVideoPlaybackTranscoding: true
    saveAuth({
      accessToken: 'tok-user',
      userId: 'u-normal',
      serverId: 'srv-1',
      userName: 'Viewer',
      isAdmin: false,
      deviceId: 'dev-1',
    })

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url === '/emby/Users/u-normal') {
        return jsonRes({
          Id: 'u-normal',
          Name: 'Viewer',
          ServerId: 'srv-1',
          Policy: { IsAdministrator: false },
        })
      }
      if (url === '/emby/Users/u-normal/Items/movie-tc-1') {
        return jsonRes({
          Id: 'movie-tc-1',
          Name: 'Transcode Policy Test',
          Type: 'Movie',
          RunTimeTicks: 3_600 * 10_000_000,
          UserData: { Played: false, PlaybackPositionTicks: 0 },
        })
      }
      if (url.startsWith('/emby/Items/movie-tc-1/PlaybackInfo')) {
        return jsonRes({
          PlaySessionId: 'sess-tc-1',
          MediaSources: [
            {
              Id: 'src-1',
              Container: 'mp4',
              SupportsDirectPlay: true,
              DirectStreamUrl: '/emby/Videos/movie-tc-1/stream?Static=true&MediaSourceId=src-1',
              MediaStreams: [{ Type: 'Video', Index: 0, Codec: 'h264' }],
            },
          ],
        })
      }
      return jsonRes({})
    })

    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => undefined)

    render(
      <QueryClientProvider client={createTestQueryClient()}>
        <I18nProvider>
          <AuthProvider>
            <WebSocketContext.Provider
              value={{ connected: false, subscribePlaystate: () => () => undefined }}
            >
              <AudioPlayerProvider>
                <MemoryRouter initialEntries={['/play/movie-tc-1']}>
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

    const qualityBtn = await screen.findByTitle(/画质|Quality/i)
    fireEvent.click(qualityBtn)

    await waitFor(() => {
      const btn720 = screen.getByRole('button', { name: /720p/i })
      expect(btn720).toBeDisabled()
    })
  })

  it('AuthContext logout clears ambra-* caches while preserving non-ambra caches', async () => {
    saveAuth({
      accessToken: 'tok-logout',
      userId: 'u-logout',
      serverId: 'srv-1',
      userName: 'LogoutUser',
      isAdmin: false,
      deviceId: 'dev-1',
    })
    vi.spyOn(api, 'getUser').mockResolvedValue({
      Id: 'u-logout',
      Name: 'LogoutUser',
      ServerId: 'srv-1',
      Policy: { IsAdministrator: false },
    })
    vi.spyOn(api, 'logout').mockResolvedValue(undefined)

    const deletedKeys: string[] = []
    const origCaches = globalThis.caches
    Object.defineProperty(globalThis, 'caches', {
      configurable: true,
      value: {
        keys: vi.fn().mockResolvedValue(['ambra-shell-v2', 'ambra-legacy', 'other-app-v1']),
        delete: vi.fn(async (key: string) => {
          deletedKeys.push(key)
          return true
        }),
      },
    })

    function LogoutHarness() {
      const { logout } = useAuth()
      return (
        <button type="button" data-testid="do-logout" onClick={logout}>
          Logout
        </button>
      )
    }

    try {
      render(
        <QueryClientProvider client={createTestQueryClient()}>
          <I18nProvider>
            <AuthProvider>
              <LogoutHarness />
            </AuthProvider>
          </I18nProvider>
        </QueryClientProvider>,
      )

      fireEvent.click(screen.getByTestId('do-logout'))
      await waitFor(() => {
        expect(deletedKeys).toEqual(['ambra-shell-v2', 'ambra-legacy'])
      })
    } finally {
      Object.defineProperty(globalThis, 'caches', {
        configurable: true,
        value: origCaches,
      })
    }
  })

  it('PlayerPage gates Hybrid Video-Only MSE on EnableAudioPlaybackTranscoding and hides WASM Switch-to-HLS button without EnableVideoPlaybackTranscoding', async () => {
    saveAuth({
      accessToken: 'tok-no-tc',
      userId: 'u-no-tc',
      serverId: 'srv-1',
      userName: 'NoTranscodeUser',
      isAdmin: false,
      deviceId: 'dev-1',
    })

    vi.spyOn(api, 'getUser').mockResolvedValue({
      Id: 'u-no-tc',
      Name: 'NoTranscodeUser',
      ServerId: 'srv-1',
      Policy: {
        IsAdministrator: false,
        EnableVideoPlaybackTranscoding: false,
        EnableAudioPlaybackTranscoding: false,
      },
    })
    vi.spyOn(api, 'getItem').mockResolvedValue({
      Id: 'movie-mkv-big',
      Name: 'Big Dolby MKV',
      Type: 'Movie',
      RunTimeTicks: 9000 * 10_000_000,
    })
    vi.spyOn(api, 'getPlaybackInfo').mockResolvedValue({
      PlaySessionId: 'ps-no-audio-tc',
      MediaSources: [
        {
          Id: 'ms-big',
          Name: 'Big AC3 MKV',
          Container: 'mkv',
          Size: 10 * 1024 * 1024 * 1024, // 10 GB > 150 MB -> eligible for hybrid MSE if audio transcode allowed
          RunTimeTicks: 9000 * 10_000_000,
          SupportsDirectPlay: false,
          DefaultAudioStreamIndex: 1,
          MediaStreams: [
            { Index: 0, Type: 'Video', Codec: 'h264', Width: 1920, Height: 1080 },
            { Index: 1, Type: 'Audio', Codec: 'ac3', Channels: 6, Language: 'eng' },
          ],
        },
      ],
    })
    vi.spyOn(api, 'reportPlaying').mockResolvedValue(undefined)
    vi.spyOn(api, 'reportProgress').mockResolvedValue(undefined)
    vi.spyOn(api, 'reportStopped').mockResolvedValue(undefined)
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(new Response('', { status: 404 }))
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => undefined)

    const origMS = globalThis.MediaSource
    // @ts-expect-error mock MediaSource
    globalThis.MediaSource = {
      isTypeSupported: vi.fn((mime: string) => mime.includes('avc1')),
    }
    const attachSpy = vi.spyOn(StreamMkvRemuxer.prototype, 'attach')

    try {
      const { unmount } = render(
        <QueryClientProvider client={createTestQueryClient()}>
          <I18nProvider initialLocale="en-US">
            <AuthProvider>
              <WebSocketContext.Provider
                value={{ connected: false, subscribePlaystate: () => () => undefined }}
              >
                <AudioPlayerProvider>
                  <MemoryRouter initialEntries={['/play/movie-mkv-big']}>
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

      // Wait for user & playbackInfo to settle; Hybrid Video-Only MSE must NOT attach because EnableAudioPlaybackTranscoding is false
      await waitFor(() => {
        expect(api.getPlaybackInfo).toHaveBeenCalled()
      })
      await act(async () => {
        await new Promise((r) => setTimeout(r, 50))
      })
      expect(attachSpy).not.toHaveBeenCalled()
      unmount()

      // Small MKV triggers WASM remux overlay; Switch to Server HLS button must NOT render when canServerTranscode is false
      vi.spyOn(api, 'getItem').mockResolvedValue({
        Id: 'movie-mkv-small',
        Name: 'Small AC3 MKV',
        Type: 'Movie',
        RunTimeTicks: 300 * 10_000_000,
      })
      vi.spyOn(api, 'getPlaybackInfo').mockResolvedValue({
        PlaySessionId: 'ps-wasm-1',
        MediaSources: [
          {
            Id: 'ms-small',
            Name: 'Small AC3 MKV',
            Container: 'mkv',
            Size: 20 * 1024 * 1024, // 20 MB <= 150 MB -> WASM strategy
            RunTimeTicks: 300 * 10_000_000,
            SupportsDirectPlay: false,
            DefaultAudioStreamIndex: 1,
            MediaStreams: [
              { Index: 0, Type: 'Video', Codec: 'h264', Width: 1280, Height: 720 },
              { Index: 1, Type: 'Audio', Codec: 'ac3', Channels: 2, Language: 'eng' },
            ],
          },
        ],
      })
      vi.spyOn(wasmRemuxerMod, 'canUseWasmRemux').mockReturnValue(true)
      vi.spyOn(wasmRemuxerMod.WasmRemuxer.prototype, 'remuxToMP4').mockImplementation(
        async (_url, _headers, opts) => {
          opts?.onProgress?.('remux', 40, 'Remuxing...')
          // Keep promise pending so WASM overlay remains visible for assertion
          return new Promise(() => undefined)
        },
      )

      render(
        <QueryClientProvider client={createTestQueryClient()}>
          <I18nProvider initialLocale="en-US">
            <AuthProvider>
              <WebSocketContext.Provider
                value={{ connected: false, subscribePlaystate: () => () => undefined }}
              >
                <AudioPlayerProvider>
                  <MemoryRouter initialEntries={['/play/movie-mkv-small']}>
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

      await screen.findByText('Remuxing...')
      expect(screen.queryByRole('button', { name: /Switch to Server HLS|切换服务端 HLS/i })).toBeNull()
    } finally {
      globalThis.MediaSource = origMS
    }
  })
})
