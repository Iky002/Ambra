import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { useState } from 'react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { ApiError, api } from '../../api/client'
import type { BaseItemDto, TotpStatus } from '../../api/types'
import { AudioPlayerProvider, useAudioPlayer } from '../../context/AudioPlayerContext'
import { setDemoModeOverride } from '../../demo/demoMode'
import { demoFetch, resetDemoStore } from '../../demo/mockServer'
import { I18nProvider } from '../../i18n/I18nContext'
import { InviteRegisterPage } from '../InviteRegisterPage'
import { LibraryPage } from '../LibraryPage'
import { LiveTvPage } from '../LiveTvPage'
import { LoginPage } from '../LoginPage'
import { PlayerPage } from '../PlayerPage'
import { DashboardTab, safeHttpUrl } from '../admin/DashboardTab'
import { UsersTab } from '../admin/UsersTab'

let mockAuthState: {
  auth: {
    accessToken: string
    userId: string
    serverId: string
    userName: string
    isAdmin: boolean
    deviceId: string
  } | null
  user: {
    Id: string
    Name: string
    ServerId: string
    Policy?: { IsAdministrator?: boolean }
  } | null
  isAdmin: boolean
} = {
  auth: {
    accessToken: 'tok-admin',
    userId: 'user-admin',
    serverId: 'srv-1',
    userName: 'admin',
    isAdmin: true,
    deviceId: 'dev-1',
  },
  user: {
    Id: 'user-admin',
    Name: 'admin',
    ServerId: 'srv-1',
    Policy: { IsAdministrator: true },
  },
  isAdmin: true,
}

const mockLogin = vi.fn()
const mockApplyAuthResult = vi.fn()
const mockPauseAudio = vi.fn()

vi.mock('../../context/AuthContext', () => ({
  useOptionalAuth: () => mockAuthState,
  useAuth: () => ({
    ...mockAuthState,
    userLoading: false,
    login: mockLogin,
    applyAuthResult: mockApplyAuthResult,
    logout: vi.fn(),
    refreshUser: vi.fn(),
    switchDemoRole: vi.fn(),
  }),
}))

vi.mock('../../context/WebSocketContext', () => ({
  useWebSocket: () => ({
    connected: false,
    subscribePlaystate: () => () => undefined,
    subscribeLibraryChanged: () => () => undefined,
  }),
}))

function renderWithProviders(ui: React.ReactElement, initialEntries = ['/']) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  return render(
    <I18nProvider>
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={initialEntries}>{ui}</MemoryRouter>
      </QueryClientProvider>
    </I18nProvider>,
  )
}

describe('Web UI & Demo Review Findings Fixes', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    localStorage.clear()
    sessionStorage.clear()
    localStorage.setItem('ambra_locale_v1', 'en-US')
    setDemoModeOverride(false)
    resetDemoStore()
    mockLogin.mockReset()
    mockApplyAuthResult.mockReset()
    mockPauseAudio.mockReset()
    mockAuthState = {
      auth: {
        accessToken: 'tok-admin',
        userId: 'user-admin',
        serverId: 'srv-1',
        userName: 'admin',
        isAdmin: true,
        deviceId: 'dev-1',
      },
      user: {
        Id: 'user-admin',
        Name: 'admin',
        ServerId: 'srv-1',
        Policy: { IsAdministrator: true },
      },
      isAdmin: true,
    }
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'load').mockImplementation(() => undefined)
  })

  afterEach(() => {
    setDemoModeOverride(null)
    window.history.replaceState(null, '', '/')
    vi.restoreAllMocks()
  })

  it('Fix #1: UsersTab builds HashRouter invite URLs preserving /web/ base path and encoding code', async () => {
    window.history.replaceState(null, '', '/web/?foo=1#/admin')
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText },
    })

    vi.spyOn(api, 'getUsers').mockResolvedValue([
      { Id: 'user-admin', Name: 'admin', ServerId: 'srv-1', Policy: { IsAdministrator: true } },
    ])
    vi.spyOn(api, 'getInvites').mockResolvedValue([
      { Code: 'INV+A/B', MaxUses: 3, UsedCount: 0, Note: 'Friends' },
    ])
    vi.spyOn(api, 'getVirtualFolders').mockResolvedValue([])
    vi.spyOn(api, 'getParentalRatings').mockResolvedValue([])

    renderWithProviders(<UsersTab />)

    const expectedUrl = `${window.location.origin}/web/#/invite/INV%2BA%2FB`
    const row = await screen.findByTestId('invite-row-INV+A/B')
    expect(row).toHaveTextContent(expectedUrl)

    fireEvent.click(screen.getByTestId('copy-invite-INV+A/B'))
    await waitFor(() => {
      expect(writeText).toHaveBeenCalledWith(expectedUrl)
    })
  })

  it('Fix #2: safeHttpUrl blocks non-http(s) URLs and DashboardTab sanitizes AssetUrl/ReleaseUrl', async () => {
    expect(safeHttpUrl('https://github.com/Iky002/Ambra/releases')).toBe(
      'https://github.com/Iky002/Ambra/releases',
    )
    expect(safeHttpUrl('http://example.com/file.tar.gz')).toBe('http://example.com/file.tar.gz')
    expect(safeHttpUrl('javascript:alert(1)')).toBeUndefined()
    expect(safeHttpUrl('data:text/html,<script>alert(1)</script>')).toBeUndefined()
    expect(safeHttpUrl('not-a-url')).toBeUndefined()

    vi.spyOn(api, 'getSystemInfo').mockResolvedValue({
      Id: 'srv-1',
      ServerName: 'Ambra',
      Version: '4.10.2.0',
      AmbraVersion: 'v0.16.0',
    })
    vi.spyOn(api, 'getUpdateInfo').mockResolvedValue({
      CurrentVersion: 'v0.16.0',
      LatestVersion: 'v0.16.1',
      UpdateAvailable: true,
      DeploymentType: 'binary',
      AssetUrl: 'javascript:alert(1)',
      ReleaseUrl: 'javascript:void(0)',
      ReleaseNotes: 'Security fix',
    })
    vi.spyOn(api, 'getSessions').mockResolvedValue([])
    vi.spyOn(api, 'getActivityLogs').mockResolvedValue({ Items: [], TotalRecordCount: 0 })

    renderWithProviders(<DashboardTab />)

    const banner = await screen.findByTestId('update-available-banner')
    expect(banner.querySelector('a')).toBeNull()

    fireEvent.click(screen.getByTestId('open-release-notes-btn'))
    await screen.findByText('Security fix')
    expect(document.querySelector('a[href^="javascript:"]')).toBeNull()
  })

  it('Fix #3: AudioPlayerContext preserves target queue on account switch and restores on null -> user login', async () => {
    const userATrack: BaseItemDto = { Id: 'track-a', Name: 'Track A', Type: 'Audio' }
    const userBTrack: BaseItemDto = { Id: 'track-b', Name: 'Track B', Type: 'Audio' }

    localStorage.setItem(
      'ambra_audio_queue_v1_user-a',
      JSON.stringify({ queue: [userATrack], currentIndex: 0 }),
    )
    localStorage.setItem(
      'ambra_audio_queue_v1_user-b',
      JSON.stringify({ queue: [userBTrack], currentIndex: 0 }),
    )

    // Start logged out (null)
    mockAuthState = { auth: null, user: null, isAdmin: false }

    function Harness({ onSwitch }: { onSwitch: (uid: string | null) => void }) {
      const { queue, currentTrack } = useAudioPlayer()
      return (
        <div>
          <div data-testid="audio-track">{`${queue.length}:${currentTrack?.Id ?? 'none'}`}</div>
          <button type="button" onClick={() => onSwitch('user-a')}>
            login-a
          </button>
          <button type="button" onClick={() => onSwitch('user-b')}>
            switch-b
          </button>
        </div>
      )
    }

    function Wrapper() {
      const [, setTick] = useState(0)
      return (
        <AudioPlayerProvider>
          <Harness
            onSwitch={(uid) => {
              mockAuthState = uid
                ? {
                    auth: {
                      accessToken: `tok-${uid}`,
                      userId: uid,
                      serverId: 'srv-1',
                      userName: uid,
                      isAdmin: false,
                      deviceId: 'dev-1',
                    },
                    user: { Id: uid, Name: uid, ServerId: 'srv-1' },
                    isAdmin: false,
                  }
                : { auth: null, user: null, isAdmin: false }
              setTick((n) => n + 1)
            }}
          />
        </AudioPlayerProvider>
      )
    }

    renderWithProviders(<Wrapper />)
    expect(screen.getByTestId('audio-track')).toHaveTextContent('0:none')

    // Transition null -> user-a restores user-a's persisted queue
    fireEvent.click(screen.getByText('login-a'))
    await waitFor(() => {
      expect(screen.getByTestId('audio-track')).toHaveTextContent('1:track-a')
    })

    // Transition user-a -> user-b preserves user-b's storage and restores track-b (not track-a)
    fireEvent.click(screen.getByText('switch-b'))
    await waitFor(() => {
      expect(screen.getByTestId('audio-track')).toHaveTextContent('1:track-b')
    })
    const storedB = JSON.parse(localStorage.getItem('ambra_audio_queue_v1_user-b') || '{}')
    expect(storedB.queue?.[0]?.Id).toBe('track-b')
  })

  it('Fix #4: PlayerPage suppresses video click/dblclick after double-tap seek, ignores button touches, and clears HUD on touchcancel', async () => {
    vi.spyOn(api, 'getItem').mockResolvedValue({
      Id: 'movie-1',
      Name: 'Gesture Test Movie',
      Type: 'Movie',
      RunTimeTicks: 3600 * 10_000_000,
    })
    vi.spyOn(api, 'getPlaybackInfo').mockResolvedValue({
      MediaSources: [
        {
          Id: 'src-1',
          Container: 'mp4',
          SupportsDirectPlay: true,
          MediaStreams: [],
        },
      ],
      PlaySessionId: 'ps-1',
    })
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      new Response(JSON.stringify({ Items: [] }), {
        status: 200,
        headers: { 'content-type': 'application/json' },
      }),
    )
    vi.spyOn(api, 'reportPlaybackStart').mockResolvedValue(undefined)
    vi.spyOn(api, 'reportPlaybackProgress').mockResolvedValue(undefined)
    vi.spyOn(api, 'reportPlaybackStopped').mockResolvedValue(undefined)

    const { container } = renderWithProviders(
      <Routes>
        <Route path="/play/:id" element={<PlayerPage />} />
      </Routes>,
      ['/play/movie-1'],
    )

    const video = (await waitFor(() => {
      const v = container.querySelector('video')
      expect(v).toBeTruthy()
      return v
    })) as HTMLVideoElement

    const playerRoot = video.parentElement as HTMLDivElement
    vi.spyOn(playerRoot, 'getBoundingClientRect').mockReturnValue({
      left: 0,
      top: 0,
      width: 900,
      height: 500,
      right: 900,
      bottom: 500,
      x: 0,
      y: 0,
      toJSON: () => ({}),
    })

    // Double-tap right side triggers +10s seek ripple
    fireEvent.touchEnd(playerRoot, { changedTouches: [{ clientX: 800, clientY: 250 }] })
    fireEvent.touchEnd(playerRoot, { changedTouches: [{ clientX: 800, clientY: 250 }] })
    expect(screen.getByTestId('double-tap-seek-ripple')).toHaveTextContent('+10s')

    // Synthetic click & dblclick right after double-tap must be suppressed
    const playSpy = vi.spyOn(video, 'play')
    const pauseSpy = vi.spyOn(video, 'pause')
    const reqFs = vi.fn().mockResolvedValue(undefined)
    playerRoot.requestFullscreen = reqFs
    playSpy.mockClear()
    pauseSpy.mockClear()

    fireEvent.click(video)
    fireEvent.doubleClick(video)
    expect(playSpy).not.toHaveBeenCalled()
    expect(pauseSpy).not.toHaveBeenCalled()
    expect(reqFs).not.toHaveBeenCalled()

    // Vertical drag on left side shows gesture HUD; touchcancel clears it
    fireEvent.touchStart(playerRoot, { touches: [{ clientX: 100, clientY: 300 }] })
    fireEvent.touchMove(playerRoot, { touches: [{ clientX: 100, clientY: 220 }] })
    expect(screen.getByTestId('touch-gesture-hud')).toBeInTheDocument()

    fireEvent.touchCancel(playerRoot)
    expect(screen.queryByTestId('touch-gesture-hud')).not.toBeInTheDocument()

    // Touching an interactive button does NOT start gesture tracking
    const anyBtn = playerRoot.querySelector('button') as HTMLButtonElement
    expect(anyBtn).toBeTruthy()
    fireEvent.touchStart(anyBtn, { touches: [{ clientX: 100, clientY: 300 }] })
    fireEvent.touchMove(anyBtn, { touches: [{ clientX: 100, clientY: 200 }] })
    expect(screen.queryByTestId('touch-gesture-hud')).not.toBeInTheDocument()
  })

  it('Fix #5: LoginPage strips oidc_code from window.location.search, handles Demo OIDC in-app, and resets TOTP on username change', async () => {
    vi.spyOn(api, 'getSetupStatus').mockResolvedValue({
      completed: true,
      server_name: 'Ambra',
      default_language: 'en-US',
      has_users: true,
      has_tmdb_key: false,
    })
    vi.spyOn(api, 'getPublicSystemInfo').mockResolvedValue({
      Id: 'srv-1',
      ServerName: 'Ambra',
      Version: '4.10.2.0',
    })
    vi.spyOn(api, 'getPublicUsers').mockResolvedValue([
      { Id: 'u1', Name: 'alice', ServerId: 'srv-1' },
      { Id: 'u2', Name: 'bob', ServerId: 'srv-1' },
    ])
    vi.spyOn(api, 'getQuickConnectEnabled').mockResolvedValue(false)
    vi.spyOn(api, 'getOidcPublicStatus').mockResolvedValue({
      Enabled: true,
      ProviderName: 'DemoSSO',
    })

    // 1. OIDC callback strips oidc_code from window.location.search
    window.history.replaceState(null, '', '/web/?oidc_code=cb-secret&keep=1#/login')
    const exchangeSpy = vi.spyOn(api, 'exchangeOidcCode').mockResolvedValue({
      User: { Id: 'u1', Name: 'alice', ServerId: 'srv-1' },
      AccessToken: 'tok-oidc',
      ServerId: 'srv-1',
    })

    const { unmount } = renderWithProviders(<LoginPage />, ['/login'])
    await waitFor(() => {
      expect(exchangeSpy).toHaveBeenCalledWith('cb-secret')
    })
    expect(window.location.search).toBe('?keep=1')
    unmount()

    // 2. Demo mode OIDC button triggers in-app exchangeOidcCode('demo-oidc-code') & TOTP resets on username change
    window.history.replaceState(null, '', '/')
    setDemoModeOverride(true)
    exchangeSpy.mockClear()
    mockLogin.mockRejectedValueOnce(new Error('two-factor authentication code required'))

    renderWithProviders(<LoginPage />, ['/login'])

    const oidcBtn = await screen.findByTestId('oidc-login-btn')
    expect(oidcBtn.tagName).toBe('BUTTON')
    fireEvent.click(oidcBtn)
    await waitFor(() => {
      expect(exchangeSpy).toHaveBeenCalledWith('demo-oidc-code')
    })

    // Trigger TOTP step for alice
    const userInput = document.querySelector('input[autocomplete="username"]') as HTMLInputElement
    const submitBtn = document.querySelector('button[type="submit"]') as HTMLButtonElement
    fireEvent.change(userInput, { target: { value: 'alice' } })
    fireEvent.click(submitBtn)
    const totpInput = await screen.findByTestId('login-totp-input')
    fireEvent.change(totpInput, { target: { value: '123456' } })

    // Switching username via public user avatar resets totpRequired & totpCode
    fireEvent.click(screen.getByText('bob'))
    expect(screen.queryByTestId('login-totp-input')).not.toBeInTheDocument()
  })

  it('Fix #6 & #9: Demo 2FA enforces TotpCode on login, uses RemainingRecoveryCodes, and returns 400 on wrong Disable password', async () => {
    const authRes = await demoFetch<{ AccessToken: string; User: { Id: string } }>(
      '/emby/Users/AuthenticateByName',
      { method: 'POST', body: JSON.stringify({ Username: 'admin', Pw: '' }) },
      false,
    )
    const headers = { Authorization: `MediaBrowser Token="${authRes.AccessToken}"` }
    const uid = authRes.User.Id

    await demoFetch(`/emby/Users/${uid}/2FA/Setup`, { method: 'POST', headers })
    const verified = await demoFetch<{ Enabled: boolean; RecoveryCodes: string[] }>(
      `/emby/Users/${uid}/2FA/Verify`,
      { method: 'POST', headers, body: JSON.stringify({ Code: '123456' }) },
    )
    expect(verified.Enabled).toBe(true)

    const status = await demoFetch<TotpStatus>(`/emby/Users/${uid}/2FA/Status`, { headers })
    expect(status.Enabled).toBe(true)
    expect(status.RemainingRecoveryCodes).toBe(4)

    // Missing TotpCode -> 401
    await expect(
      demoFetch(
        '/emby/Users/AuthenticateByName',
        { method: 'POST', body: JSON.stringify({ Username: 'admin', Pw: '' }) },
        false,
      ),
    ).rejects.toMatchObject({ status: 401, message: 'two-factor authentication code required' })

    // Invalid TotpCode -> 401
    await expect(
      demoFetch(
        '/emby/Users/AuthenticateByName',
        {
          method: 'POST',
          body: JSON.stringify({ Username: 'admin', Pw: '', TotpCode: 'bad-code' }),
        },
        false,
      ),
    ).rejects.toMatchObject({ status: 401 })

    // Valid 6-digit code succeeds
    const login6 = await demoFetch<{ AccessToken: string }>(
      '/emby/Users/AuthenticateByName',
      {
        method: 'POST',
        body: JSON.stringify({ Username: 'admin', Pw: '', TotpCode: '654321' }),
      },
      false,
    )
    expect(login6.AccessToken).toBeTruthy()

    // Valid recovery code succeeds and decrements RemainingRecoveryCodes
    const recCode = verified.RecoveryCodes[0]
    await demoFetch(
      '/emby/Users/AuthenticateByName',
      {
        method: 'POST',
        body: JSON.stringify({ Username: 'admin', Pw: '', TotpCode: recCode }),
      },
      false,
    )
    const statusAfter = await demoFetch<TotpStatus>(`/emby/Users/${uid}/2FA/Status`, { headers })
    expect(statusAfter.RemainingRecoveryCodes).toBe(3)

    // Wrong CurrentPw on Disable -> 400 (not 401)
    let disableErr: unknown
    try {
      await demoFetch(`/emby/Users/${uid}/2FA/Disable`, {
        method: 'POST',
        headers,
        body: JSON.stringify({ CurrentPw: 'wrong-password' }),
      })
    } catch (err) {
      disableErr = err
    }
    expect(disableErr).toBeInstanceOf(ApiError)
    expect((disableErr as ApiError).status).toBe(400)
  })

  it('Fix #7: LibraryPage opens PhotoLightboxModal in List view and Virtualized Grid (>120 items)', async () => {
    const manyPhotos: BaseItemDto[] = Array.from({ length: 125 }, (_, idx) => ({
      Id: `photo-${idx + 1}`,
      Name: `Photo ${idx + 1}`,
      Type: 'Photo',
    }))

    vi.spyOn(api, 'getUserViews').mockResolvedValue({
      Items: [{ Id: 'lib-photos', Name: 'Photos', Type: 'CollectionFolder', CollectionType: 'homevideos' }],
      TotalRecordCount: 1,
    })
    vi.spyOn(api, 'getItems').mockResolvedValue({
      Items: manyPhotos,
      TotalRecordCount: manyPhotos.length,
    })
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      new Response(JSON.stringify({ Genres: [], Years: [], Studios: [], Tags: [] }), {
        status: 200,
        headers: { 'content-type': 'application/json' },
      }),
    )

    renderWithProviders(
      <Routes>
        <Route path="/library/:id" element={<LibraryPage />} />
      </Routes>,
      ['/library/lib-photos?pageSize=200'],
    )

    // Virtualized Grid (>120 items) opens lightbox on photo click
    expect(await screen.findByTestId('library-virtual-scroll')).toBeInTheDocument()
    const firstCard = await screen.findByTestId('photo-card-photo-1')
    fireEvent.click(firstCard)
    expect(await screen.findByTestId('photo-lightbox-modal')).toBeInTheDocument()
    fireEvent.click(screen.getByTestId('lightbox-close-btn'))
    expect(screen.queryByTestId('photo-lightbox-modal')).not.toBeInTheDocument()

    // Switch to List view and click a photo row -> opens lightbox
    const listBtn = screen.getByRole('button', { name: /List/i })
    fireEvent.click(listBtn)
    expect(await screen.findByTestId('library-list-view')).toBeInTheDocument()
    fireEvent.click(screen.getByText('Photo 1'))
    expect(await screen.findByTestId('photo-lightbox-modal')).toBeInTheDocument()
  })

  it('Fix #8: LiveTvPage EPG Grid channel selection calls handleSelectChannel and switches to channels tab', async () => {
    vi.spyOn(api, 'getLiveTvChannels').mockResolvedValue({
      Items: [
        { Id: 'ch-1', Name: 'Channel One', Number: '1' },
        { Id: 'ch-2', Name: 'Channel Two', Number: '2' },
      ],
      TotalRecordCount: 2,
    })
    vi.spyOn(api, 'getLiveTvPrograms').mockResolvedValue({
      Items: [
        {
          Id: 'prog-2',
          ChannelId: 'ch-2',
          Name: 'Evening News',
          StartDate: new Date(Date.now() - 10 * 60_000).toISOString(),
          EndDate: new Date(Date.now() + 50 * 60_000).toISOString(),
        },
      ],
      TotalRecordCount: 1,
    })
    vi.spyOn(api, 'getLiveTvTimers').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getLiveTvRecordings').mockResolvedValue({ Items: [], TotalRecordCount: 0 })

    renderWithProviders(<LiveTvPage />, ['/livetv'])

    await screen.findAllByText('Channel One')
    // Switch to EPG Guide tab
    const guideTab = screen.getByRole('tab', { name: /Guide Grid/i })
    fireEvent.click(guideTab)
    expect(await screen.findByTestId('epg-guide-grid')).toBeInTheDocument()

    // Click Channel Two in EPG Grid
    const chBtn = screen.getByRole('button', { name: /Channel Two/i })
    await act(async () => {
      fireEvent.click(chBtn)
    })

    // Switches back to channels tab (epg-guide-grid unmounts)
    await waitFor(() => {
      expect(screen.queryByTestId('epg-guide-grid')).not.toBeInTheDocument()
    })
  })

  it('Fix #10: InviteRegisterPage enforces password min-length (>= 6) client-side before submitting', async () => {
    vi.spyOn(api, 'previewInvite').mockResolvedValue({
      Code: 'INV-SHORT',
      Valid: true,
      ServerName: 'Ambra Home',
    })
    const registerSpy = vi.spyOn(api, 'registerWithInvite').mockResolvedValue({
      Id: 'u-new',
      Name: 'carol',
      ServerId: 'srv-1',
    })

    renderWithProviders(
      <Routes>
        <Route path="/invite/:code" element={<InviteRegisterPage />} />
      </Routes>,
      ['/invite/INV-SHORT'],
    )

    expect(await screen.findByTestId('invite-register-form')).toBeInTheDocument()
    fireEvent.change(screen.getByTestId('invite-username-input'), { target: { value: 'carol' } })
    fireEvent.change(screen.getByTestId('invite-password-input'), { target: { value: '12345' } })
    fireEvent.change(screen.getByTestId('invite-confirm-password-input'), {
      target: { value: '12345' },
    })
    fireEvent.click(screen.getByTestId('invite-submit-btn'))

    expect(await screen.findByText(/at least 6 characters/i)).toBeInTheDocument()
    expect(registerSpy).not.toHaveBeenCalled()
  })
})
