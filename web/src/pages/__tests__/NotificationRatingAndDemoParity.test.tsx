import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { MemoryRouter, Route, Routes, useLocation } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  api,
  downloadAuthenticatedFile,
  openAuthenticatedFileInNewTab,
  saveAuth,
  triggerNativeDownload,
} from '../../api/client'
import type { ItemFilters2Response, RemoteSearchItemType } from '../../api/types'
import {
  NotificationBell,
  resolveSafeExternalUrl,
  resolveSafeInternalUrl,
} from '../../components/NotificationBell'
import { AudioPlayerProvider } from '../../context/AudioPlayerContext'
import { AuthProvider } from '../../context/AuthContext'
import { setDemoModeOverride } from '../../demo/demoMode'
import { demoFetch, resetDemoStore } from '../../demo/mockServer'
import { I18nProvider } from '../../i18n/I18nContext'
import { ItemDetailPage } from '../ItemDetailPage'

function LocationProbe() {
  const loc = useLocation()
  return <div data-testid="loc-probe">{loc.pathname}</div>
}

function createQc() {
  return new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
}

function seedNormalAuth() {
  saveAuth({
    accessToken: 'tok-domain4',
    userId: 'user-domain4',
    serverId: 'srv-domain4',
    userName: 'tester',
    isAdmin: true,
    deviceId: 'dev-domain4',
  })
}

describe('Domain 4 Audit Fixes: Notification External URLs, Filters2/Codecs, Like Loop & Demo Parity', () => {
  beforeEach(() => {
    localStorage.clear()
    sessionStorage.clear()
    resetDemoStore()
    setDemoModeOverride(false)
    vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'load').mockImplementation(() => undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined)
  })

  afterEach(() => {
    setDemoModeOverride(null)
    localStorage.clear()
    sessionStorage.clear()
    vi.restoreAllMocks()
    vi.useRealTimers()
  })

  it('#23: NotificationBell opens safe https/http external URLs with noopener,noreferrer and rejects unsafe schemes', async () => {
    expect(resolveSafeInternalUrl('/admin')).toBe('/admin')
    expect(resolveSafeInternalUrl('#/library/1')).toBe('/library/1')
    expect(resolveSafeInternalUrl('//evil.example/phish')).toBeNull()
    expect(resolveSafeExternalUrl('https://github.com/Iky002/Ambra/releases/tag/v0.20.0')).toBe(
      'https://github.com/Iky002/Ambra/releases/tag/v0.20.0',
    )
    expect(resolveSafeExternalUrl('http://example.com/info')).toBe('http://example.com/info')
    expect(resolveSafeExternalUrl('javascript:alert(1)')).toBeNull()
    expect(resolveSafeExternalUrl('data:text/html,<script>alert(1)</script>')).toBeNull()
    expect(resolveSafeExternalUrl('//evil.example/phish')).toBeNull()
    expect(resolveSafeExternalUrl('/admin')).toBeNull()

    seedNormalAuth()
    vi.spyOn(api, 'getUser').mockResolvedValue({
      Id: 'user-domain4',
      Name: 'tester',
      ServerId: 'srv-domain4',
      Policy: { IsAdministrator: true },
    })
    vi.spyOn(api, 'getNotificationsSummary').mockResolvedValue({ UnreadCount: 3 })
    vi.spyOn(api, 'getNotifications').mockResolvedValue({
      Notifications: [
        {
          Id: 'n-release',
          Date: new Date().toISOString(),
          IsRead: false,
          Name: 'SystemUpdateAvailable',
          Description: 'v0.20.0 is available',
          Url: 'https://github.com/Iky002/Ambra/releases/tag/v0.20.0',
          Level: 'Normal',
        },
        {
          Id: 'n-js',
          Date: new Date().toISOString(),
          IsRead: false,
          Name: 'XSS attempt',
          Url: 'javascript:alert(1)',
          Level: 'Warning',
        },
        {
          Id: 'n-data',
          Date: new Date().toISOString(),
          IsRead: false,
          Name: 'Data URI attempt',
          Url: 'data:text/html,<h1>evil</h1>',
          Level: 'Warning',
        },
        {
          Id: 'n-internal',
          Date: new Date().toISOString(),
          IsRead: true,
          Name: 'Internal route',
          Url: '#/admin',
          Level: 'Normal',
        },
      ],
      TotalRecordCount: 4,
    })
    const markReadSpy = vi.spyOn(api, 'markNotificationsRead').mockResolvedValue(undefined)
    const openSpy = vi.spyOn(window, 'open').mockReturnValue(null)

    render(
      <QueryClientProvider client={createQc()}>
        <I18nProvider initialLocale="en-US">
          <AuthProvider>
            <MemoryRouter initialEntries={['/']}>
              <Routes>
                <Route
                  path="*"
                  element={
                    <>
                      <NotificationBell />
                      <LocationProbe />
                    </>
                  }
                />
              </Routes>
            </MemoryRouter>
          </AuthProvider>
        </I18nProvider>
      </QueryClientProvider>,
    )

    // Click unsafe javascript: notification -> does NOT open window or navigate
    fireEvent.click(await screen.findByTestId('notification-bell-button'))
    let dropdown = await screen.findByTestId('notification-dropdown')
    fireEvent.click(await within(dropdown).findByTestId('notification-item-n-js'))
    await waitFor(() => expect(markReadSpy).toHaveBeenCalledWith('user-domain4', ['n-js']))
    expect(openSpy).not.toHaveBeenCalled()
    expect(screen.getByTestId('loc-probe').textContent).toBe('/')

    // Click unsafe data: notification -> does NOT open window or navigate
    fireEvent.click(await within(dropdown).findByTestId('notification-item-n-data'))
    await waitFor(() => expect(markReadSpy).toHaveBeenCalledWith('user-domain4', ['n-data']))
    expect(openSpy).not.toHaveBeenCalled()
    expect(screen.getByTestId('loc-probe').textContent).toBe('/')

    // Click safe https:// release link -> marks read and opens safely in new tab
    fireEvent.click(await within(dropdown).findByTestId('notification-item-n-release'))
    await waitFor(() => expect(markReadSpy).toHaveBeenCalledWith('user-domain4', ['n-release']))
    expect(openSpy).toHaveBeenCalledWith(
      'https://github.com/Iky002/Ambra/releases/tag/v0.20.0',
      '_blank',
      'noopener,noreferrer',
    )
    expect(screen.getByTestId('loc-probe').textContent).toBe('/')

    // Re-open and click safe internal route -> navigates in-app
    fireEvent.click(screen.getByTestId('notification-bell-button'))
    dropdown = await screen.findByTestId('notification-dropdown')
    fireEvent.click(await within(dropdown).findByTestId('notification-item-n-internal'))
    await waitFor(() => {
      expect(screen.getByTestId('loc-probe').textContent).toBe('/admin')
    })
  })

  it('#24: ItemFilters2Response supports NameIdPair Genres/Studios and api.getItems maps codecs to VideoCodecs', async () => {
    seedNormalAuth()
    const filtersSample: ItemFilters2Response = {
      Genres: [{ Id: 'g-1', Name: 'Sci-Fi' }, 'Action'],
      Studios: [{ Id: 's-1', Name: 'A24' }, 'Warner Bros'],
      Codecs: ['hevc', 'av1'],
      VideoTypes: ['VideoFile'],
      Tags: ['4K'],
      OfficialRatings: ['PG-13'],
      Years: [2024, 2025],
    }
    expect(filtersSample.Genres).toHaveLength(2)
    expect(filtersSample.Studios).toHaveLength(2)

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue({
      ok: true,
      status: 200,
      headers: new Headers({ 'content-type': 'application/json' }),
      json: async () => ({ Items: [], TotalRecordCount: 0 }),
    } as Response)

    await api.getItems('user-domain4', { codecs: 'hevc' })
    expect(fetchSpy).toHaveBeenCalledTimes(1)
    const calledParams = new URL(String(fetchSpy.mock.calls[0][0]), 'http://localhost').searchParams
    expect(calledParams.get('VideoCodecs')).toBe('hevc')
    expect(calledParams.has('Codecs')).toBe(false)
  })

  it('Part B #9: api.updateUserItemRating and ItemDetailPage Like button toggle UserData.Likes', async () => {
    seedNormalAuth()

    // 1. Direct API client contract (POST ?Likes=true and DELETE)
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue({
      ok: true,
      status: 200,
      headers: new Headers({ 'content-type': 'application/json' }),
      json: async () => ({
        PlaybackPositionTicks: 0,
        PlayCount: 0,
        IsFavorite: false,
        Played: false,
        Likes: true,
      }),
    } as Response)

    await api.updateUserItemRating('item-like-1', true)
    expect(String(fetchSpy.mock.calls[0][0])).toBe(
      '/emby/Users/user-domain4/Items/item-like-1/Rating?Likes=true',
    )
    expect(fetchSpy.mock.calls[0][1]?.method).toBe('POST')

    await api.updateUserItemRating('item-like-1', null)
    expect(String(fetchSpy.mock.calls[1][0])).toBe(
      '/emby/Users/user-domain4/Items/item-like-1/Rating',
    )
    expect(fetchSpy.mock.calls[1][1]?.method).toBe('DELETE')
    fetchSpy.mockRestore()

    // 2. ItemDetailPage Like button toggle + cache update
    let likedState: boolean | undefined = undefined
    vi.spyOn(api, 'getUser').mockResolvedValue({
      Id: 'user-domain4',
      Name: 'tester',
      ServerId: 'srv-domain4',
      Policy: { IsAdministrator: true },
    })
    vi.spyOn(api, 'getItem').mockImplementation(async () => ({
      Id: 'item-like-ui',
      Name: 'Interstellar',
      Type: 'Movie',
      MediaSources: [{ Id: 'ms-1', Container: 'mkv', MediaStreams: [] }],
      UserData: {
        PlaybackPositionTicks: 0,
        PlayCount: 0,
        IsFavorite: false,
        Played: false,
        ...(likedState !== undefined ? { Likes: likedState } : {}),
      },
    }))
    vi.spyOn(api, 'getSimilarItems').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    const ratingSpy = vi
      .spyOn(api, 'updateUserItemRating')
      .mockImplementation(async (_itemId, likes) => {
        likedState = likes === null ? undefined : likes
        return {
          PlaybackPositionTicks: 0,
          PlayCount: 0,
          IsFavorite: false,
          Played: false,
          ...(likedState !== undefined ? { Likes: likedState } : {}),
        }
      })

    render(
      <QueryClientProvider client={createQc()}>
        <I18nProvider initialLocale="en-US">
          <AuthProvider>
            <AudioPlayerProvider>
              <MemoryRouter initialEntries={['/item/item-like-ui']}>
                <Routes>
                  <Route path="/item/:id" element={<ItemDetailPage />} />
                </Routes>
              </MemoryRouter>
            </AudioPlayerProvider>
          </AuthProvider>
        </I18nProvider>
      </QueryClientProvider>,
    )

    const likeBtn = await screen.findByTestId('detail-like-button')
    expect(likeBtn).toHaveTextContent('Like')
    expect(likeBtn).toHaveAttribute('aria-pressed', 'false')

    fireEvent.click(likeBtn)
    await waitFor(() => {
      expect(ratingSpy).toHaveBeenCalledWith('item-like-ui', true, 'user-domain4')
      expect(screen.getByTestId('detail-like-button')).toHaveTextContent('Liked')
      expect(screen.getByTestId('detail-like-button')).toHaveAttribute('aria-pressed', 'true')
    })

    fireEvent.click(screen.getByTestId('detail-like-button'))
    await waitFor(() => {
      expect(ratingSpy).toHaveBeenCalledWith('item-like-ui', null, 'user-domain4')
      expect(screen.getByTestId('detail-like-button')).toHaveTextContent('Like')
      expect(screen.getByTestId('detail-like-button')).toHaveAttribute('aria-pressed', 'false')
    })
  })

  it('Part B #9 & #10: Demo Mode parity for IsLiked filter, all 12 RemoteSearch types, distinct UpdateInfo version, and synthetic Blob downloads', async () => {
    setDemoModeOverride(true)
    const authRes = await demoFetch<{ AccessToken: string; User: { Id: string } }>(
      '/emby/Users/AuthenticateByName',
      { method: 'POST', body: JSON.stringify({ Username: 'admin', Pw: '' }) },
      false,
    )
    saveAuth({
      accessToken: authRes.AccessToken,
      userId: authRes.User.Id,
      serverId: 'demo-srv',
      userName: 'admin',
      isAdmin: true,
      deviceId: 'dev-demo',
    })
    const headers = { Authorization: `MediaBrowser Token="${authRes.AccessToken}"` }

    // 1. UpdateInfo has distinct CurrentVersion and LatestVersion while UpdateAvailable is true
    const updateInfo = await demoFetch<{
      CurrentVersion: string
      LatestVersion: string
      UpdateAvailable: boolean
    }>('/emby/System/UpdateInfo', { headers })
    expect(updateInfo.UpdateAvailable).toBe(true)
    expect(updateInfo.CurrentVersion).not.toBe(updateInfo.LatestVersion)

    // 2. Rating POST/DELETE + IsLiked filter in demo mode
    const beforeLiked = await api.getItems(authRes.User.Id, {
      filters: 'IsLiked',
      isLiked: true,
    })
    expect(beforeLiked.Items.some((it) => it.Id === 'item-wandering-earth-2')).toBe(false)

    const rated = await api.updateUserItemRating('item-wandering-earth-2', true)
    expect(rated.Likes).toBe(true)

    const afterLiked = await api.getItems(authRes.User.Id, {
      filters: 'IsLiked',
      isLiked: true,
    })
    expect(afterLiked.Items.some((it) => it.Id === 'item-wandering-earth-2')).toBe(true)

    const unrated = await api.updateUserItemRating('item-wandering-earth-2', null)
    expect(unrated.Likes).toBeUndefined()

    const afterUnliked = await api.getItems(authRes.User.Id, {
      filters: 'IsLiked',
      isLiked: true,
    })
    expect(afterUnliked.Items.some((it) => it.Id === 'item-wandering-earth-2')).toBe(false)

    // 3. All 12 RemoteSearchItemType values succeed without 404 in demo mode
    const all12Types: RemoteSearchItemType[] = [
      'Movie',
      'Series',
      'Season',
      'Episode',
      'BoxSet',
      'MusicAlbum',
      'MusicArtist',
      'MusicVideo',
      'Person',
      'Book',
      'Game',
      'Trailer',
    ]
    for (const itemType of all12Types) {
      const results = await api.remoteSearch(itemType, { Name: `Demo ${itemType}` })
      expect(Array.isArray(results)).toBe(true)
      expect(results.length).toBeGreaterThan(0)
    }

    // 4. Demo Mode download/open helpers create synthetic local Blobs with zero network fetch calls
    vi.useFakeTimers()
    const fetchSpy = vi.spyOn(globalThis, 'fetch')
    const createUrlSpy = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:demo-synthetic-1')
    const revokeUrlSpy = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => undefined)
    const clicked: Array<{ href: string; download: string }> = []
    vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) {
      clicked.push({ href: this.getAttribute('href') || '', download: this.download })
    })

    triggerNativeDownload('/emby/Items/item-wandering-earth-2/Download', 'WanderingEarth2.mkv')
    expect(fetchSpy).not.toHaveBeenCalled()
    expect(createUrlSpy).toHaveBeenCalledTimes(1)
    expect(clicked).toContainEqual({
      href: 'blob:demo-synthetic-1',
      download: 'WanderingEarth2.mkv',
    })

    await downloadAuthenticatedFile('/emby/Books/b-demo/File?download=1', 'DemoBook.pdf')
    expect(fetchSpy).not.toHaveBeenCalled()
    expect(clicked).toContainEqual({
      href: 'blob:demo-synthetic-1',
      download: 'DemoBook.pdf',
    })

    const replaceSpy = vi.fn()
    vi.spyOn(window, 'open').mockReturnValueOnce({
      opener: window as unknown,
      location: { replace: replaceSpy },
      close: vi.fn(),
    } as unknown as Window)
    await openAuthenticatedFileInNewTab('/emby/Books/b-demo/File', '#page=2')
    expect(fetchSpy).not.toHaveBeenCalled()
    expect(replaceSpy).toHaveBeenCalledWith('blob:demo-synthetic-1#page=2')

    vi.advanceTimersByTime(60_000)
    expect(revokeUrlSpy).toHaveBeenCalledWith('blob:demo-synthetic-1')
  })
})
