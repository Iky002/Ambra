import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import type { ReactNode } from 'react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, clearAuth, saveAuth } from '../../api/client'
import { Layout } from '../../components/Layout'
import { AudioPlayerProvider } from '../../context/AudioPlayerContext'
import { AuthProvider } from '../../context/AuthContext'
import { setDemoModeOverride } from '../../demo/demoMode'
import { resetDemoStore } from '../../demo/mockServer'
import { I18nProvider } from '../../i18n/I18nContext'
import { UsersTab } from '../admin/UsersTab'
import { LiveTvPage } from '../LiveTvPage'
import { SearchPage } from '../SearchPage'

function createQc() {
  return new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
}

function renderWithProviders(ui: ReactNode, initialEntries = ['/']) {
  return render(
    <QueryClientProvider client={createQc()}>
      <I18nProvider initialLocale="en-US">
        <AuthProvider>
          <AudioPlayerProvider>
            <MemoryRouter initialEntries={initialEntries}>{ui}</MemoryRouter>
          </AudioPlayerProvider>
        </AuthProvider>
      </I18nProvider>
    </QueryClientProvider>,
  )
}

function seedSession(opts: {
  userId?: string
  userName?: string
  isAdmin?: boolean
  enableLiveTvAccess?: boolean
}) {
  const userId = opts.userId ?? 'u-test'
  const userName = opts.userName ?? 'member'
  const isAdmin = opts.isAdmin ?? false
  saveAuth({
    accessToken: `tok-${userId}`,
    userId,
    serverId: 'srv-1',
    userName,
    isAdmin,
    deviceId: 'dev-1',
  })
  vi.spyOn(api, 'getUser').mockResolvedValue({
    Id: userId,
    Name: userName,
    ServerId: 'srv-1',
    Policy: {
      IsAdministrator: isAdmin,
      EnableLiveTvAccess: opts.enableLiveTvAccess ?? false,
    },
  })
}

describe('Live TV EPG past-window, RBAC gating, and UsersTab admin download badge', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    setDemoModeOverride(false)
    clearAuth()
    localStorage.clear()
    localStorage.setItem('ambra_web_locale', 'en-US')
  })

  afterEach(() => {
    cleanup()
    setDemoModeOverride(null)
    clearAuth()
    localStorage.clear()
  })

  it('LiveTvPage fetches -24h past window immediately when catchup channels exist and refetches earlier window on -2h shift', async () => {
    seedSession({ userId: 'u-tv', userName: 'viewer', isAdmin: false, enableLiveTvAccess: true })
    const nowMs = Date.now()

    vi.spyOn(api, 'getLiveTvChannels').mockResolvedValue({
      Items: [
        {
          Id: 'ch-catchup',
          Name: 'News Catchup HD',
          Number: '1',
          Catchup: 'default',
          CatchupDays: 7,
        },
      ],
      TotalRecordCount: 1,
    })
    vi.spyOn(api, 'getLiveTvTimers').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getLiveTvRecordings').mockResolvedValue({ Items: [], TotalRecordCount: 0 })

    const pastProgram = {
      Id: 'prog-past-2h',
      ChannelId: 'ch-catchup',
      Name: 'Earlier Headline Bulletin',
      StartDate: new Date(nowMs - 2 * 3_600_000).toISOString(),
      EndDate: new Date(nowMs - 3_600_000).toISOString(),
    }
    const progsSpy = vi.spyOn(api, 'getLiveTvPrograms').mockImplementation(
      async (_channelIds, _limit, options) => {
        const minEnd = options?.minEndDate ? Date.parse(options.minEndDate) : Number.NaN
        const items =
          Number.isFinite(minEnd) && Date.parse(pastProgram.EndDate) >= minEnd
            ? [pastProgram]
            : []
        return { Items: items, TotalRecordCount: items.length }
      },
    )

    renderWithProviders(
      <Routes>
        <Route path="/livetv" element={<LiveTvPage />} />
      </Routes>,
      ['/livetv'],
    )

    await waitFor(() => {
      expect(progsSpy).toHaveBeenCalled()
    })

    // Initial fetch for catchup-capable channels already covers ~24h in the past
    const firstOpts = progsSpy.mock.calls[0]?.[2]
    expect(firstOpts?.minEndDate).toBeTruthy()
    expect(nowMs - Date.parse(firstOpts!.minEndDate!)).toBeGreaterThanOrEqual(23 * 3_600_000)

    // Switch to Guide Grid and shift -2h -> past catchup program is visible with catchup badge
    fireEvent.click(screen.getByRole('tab', { name: /Guide Grid/i }))
    await screen.findByTestId('epg-guide-grid')
    fireEvent.click(screen.getByRole('button', { name: '-2h' }))

    expect(await screen.findByTestId('epg-prog-block-prog-past-2h')).toBeInTheDocument()
    expect(screen.getByTestId('epg-catchup-badge-prog-past-2h')).toBeInTheDocument()
  })

  it('LiveTvPage expands minEndDate and refetches past programs when shifting -2h on non-catchup channels', async () => {
    seedSession({ userId: 'u-tv2', userName: 'viewer2', isAdmin: false, enableLiveTvAccess: true })
    const nowMs = Date.now()

    vi.spyOn(api, 'getLiveTvChannels').mockResolvedValue({
      Items: [{ Id: 'ch-plain', Name: 'Plain TV', Number: '2' }],
      TotalRecordCount: 1,
    })
    vi.spyOn(api, 'getLiveTvTimers').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getLiveTvRecordings').mockResolvedValue({ Items: [], TotalRecordCount: 0 })

    const olderProgram = {
      Id: 'prog-plain-past',
      ChannelId: 'ch-plain',
      Name: 'Morning Documentary',
      StartDate: new Date(nowMs - 2 * 3_600_000).toISOString(),
      EndDate: new Date(nowMs - 90 * 60_000).toISOString(),
    }

    const progsSpy = vi.spyOn(api, 'getLiveTvPrograms').mockImplementation(
      async (_channelIds, _limit, options) => {
        const minEnd = options?.minEndDate ? Date.parse(options.minEndDate) : Number.NaN
        const items =
          Number.isFinite(minEnd) && Date.parse(olderProgram.EndDate) >= minEnd
            ? [olderProgram]
            : []
        return { Items: items, TotalRecordCount: items.length }
      },
    )

    renderWithProviders(
      <Routes>
        <Route path="/livetv" element={<LiveTvPage />} />
      </Routes>,
      ['/livetv'],
    )

    await waitFor(() => {
      expect(progsSpy).toHaveBeenCalled()
    })

    // Switch to Guide Grid and shift -2h -> triggers refetch with minEndDate covering past window
    fireEvent.click(screen.getByRole('tab', { name: /Guide Grid/i }))
    await screen.findByTestId('epg-guide-grid')
    fireEvent.click(screen.getByRole('button', { name: '-2h' }))

    await waitFor(() => {
      const hasPastWindowCall = progsSpy.mock.calls.some((call) => {
        const minEnd = call[2]?.minEndDate ? Date.parse(call[2].minEndDate) : Number.NaN
        return Number.isFinite(minEnd) && minEnd <= nowMs - 2 * 3_600_000
      })
      expect(hasPastWindowCall).toBe(true)
    })

    expect(await screen.findByTestId('epg-prog-block-prog-plain-past')).toBeInTheDocument()
  })

  it('Demo mockServer honors MinEndDate/MaxStartDate on /emby/LiveTv/Programs', async () => {
    setDemoModeOverride(true)
    resetDemoStore()
    const authRes = await api.authenticateByName('admin', '')
    saveAuth({
      accessToken: authRes.AccessToken,
      userId: authRes.User.Id,
      serverId: authRes.ServerId,
      userName: authRes.User.Name,
      isAdmin: true,
      deviceId: 'dev-demo-epg',
    })

    const nowMs = Date.now()
    // Excluding ended programs (minEndDate = now) should filter out the past program (-2h to -30m)
    const currentOnly = await api.getLiveTvPrograms(['ch-demo-01'], 50, {
      minEndDate: new Date(nowMs).toISOString(),
      maxStartDate: new Date(nowMs + 4 * 3_600_000).toISOString(),
    })
    expect(currentOnly.Items.some((p) => p.Name === '早间要闻回顾')).toBe(false)

    // Expanding minEndDate to -3h should include the past program
    const withPast = await api.getLiveTvPrograms(['ch-demo-01'], 50, {
      minEndDate: new Date(nowMs - 3 * 3_600_000).toISOString(),
      maxStartDate: new Date(nowMs + 4 * 3_600_000).toISOString(),
    })
    expect(withPast.Items.some((p) => p.Name === '早间要闻回顾')).toBe(true)
  })

  it('Layout hides Live TV nav and SearchPage hides LiveTvChannel pill & skips getLiveTvChannels for non-admin without EnableLiveTvAccess', async () => {
    seedSession({ userId: 'u-nolive', userName: 'NoLiveUser', isAdmin: false, enableLiveTvAccess: false })
    vi.spyOn(api, 'getUserViews').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getNotifications').mockResolvedValue({
      Notifications: [],
      TotalRecordCount: 0,
      UnreadCount: 0,
    })
    const liveTvInfoSpy = vi.spyOn(api, 'getLiveTvInfo').mockResolvedValue({ IsEnabled: true })
    const getItemsSpy = vi.spyOn(api, 'getItems').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    const liveTvChannelsSpy = vi
      .spyOn(api, 'getLiveTvChannels')
      .mockResolvedValue({ Items: [{ Id: 'ch-1', Name: 'CCTV-1', Number: '1' }], TotalRecordCount: 1 })

    renderWithProviders(
      <Routes>
        <Route path="/" element={<Layout />}>
          <Route path="search" element={<SearchPage />} />
        </Route>
      </Routes>,
      ['/search?q=CCTV'],
    )

    await waitFor(() => {
      expect(getItemsSpy).toHaveBeenCalled()
    })

    // Sidebar must NOT show Live TV entry and must NOT probe /LiveTv/Info
    expect(screen.queryByRole('link', { name: /Live TV/i })).toBeNull()
    expect(liveTvInfoSpy).not.toHaveBeenCalled()

    // SearchPage must NOT show Live TV Channel pill and must NOT call /LiveTv/Channels
    expect(screen.queryByRole('button', { name: /Live TV Channel/i })).toBeNull()
    expect(liveTvChannelsSpy).not.toHaveBeenCalled()
    expect(getItemsSpy.mock.calls[0]?.[1]?.includeItemTypes).not.toContain('LiveTvChannel')
  })

  it('LiveTvPage does NOT promote ended past catchup programs as Now Playing or show Schedule Recording for an ended broadcast', async () => {
    seedSession({ userId: 'u-admin-epg', userName: 'admin', isAdmin: true, enableLiveTvAccess: true })
    const nowMs = Date.now()

    vi.spyOn(api, 'getLiveTvChannels').mockResolvedValue({
      Items: [
        {
          Id: 'ch-ended',
          Name: 'Catchup Only HD',
          Number: '8',
          Catchup: 'default',
          CatchupDays: 7,
        },
      ],
      TotalRecordCount: 1,
    })
    vi.spyOn(api, 'getLiveTvTimers').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getSeriesTimers').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getLiveTvRecordings').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getLiveTvPrograms').mockResolvedValue({
      Items: [
        {
          Id: 'prog-ended-only',
          ChannelId: 'ch-ended',
          Name: 'Finished Morning News',
          StartDate: new Date(nowMs - 3 * 3_600_000).toISOString(),
          EndDate: new Date(nowMs - 2 * 3_600_000).toISOString(),
        },
      ],
      TotalRecordCount: 1,
    })

    renderWithProviders(
      <Routes>
        <Route path="/livetv" element={<LiveTvPage />} />
      </Routes>,
      ['/livetv'],
    )

    const epgPanel = await screen.findByTestId('livetv-epg-panel')
    expect(within(epgPanel).queryByText(/Now Playing/i)).toBeNull()
    expect(within(epgPanel).queryByText('Finished Morning News')).toBeNull()
    expect(within(epgPanel).queryByRole('button', { name: /Schedule Recording/i })).toBeNull()
  })

  it('LiveTvPage renders access-denied view and blocks all Live TV API calls when direct /livetv is visited without EnableLiveTvAccess', async () => {
    seedSession({ userId: 'u-no-tv', userName: 'NoTvUser', isAdmin: false, enableLiveTvAccess: false })
    const channelsSpy = vi.spyOn(api, 'getLiveTvChannels')
    const programsSpy = vi.spyOn(api, 'getLiveTvPrograms')
    const timersSpy = vi.spyOn(api, 'getLiveTvTimers')
    const recordingsSpy = vi.spyOn(api, 'getLiveTvRecordings')
    const seriesTimersSpy = vi.spyOn(api, 'getSeriesTimers')

    renderWithProviders(
      <Routes>
        <Route path="/livetv" element={<LiveTvPage />} />
      </Routes>,
      ['/livetv'],
    )

    const denied = await screen.findByTestId('livetv-access-denied')
    expect(denied).toBeInTheDocument()
    expect(within(denied).getByText(/Live TV Access Denied/i)).toBeInTheDocument()

    expect(channelsSpy).not.toHaveBeenCalled()
    expect(programsSpy).not.toHaveBeenCalled()
    expect(timersSpy).not.toHaveBeenCalled()
    expect(recordingsSpy).not.toHaveBeenCalled()
    expect(seriesTimersSpy).not.toHaveBeenCalled()
  })

  it('SearchPage renders Live TV channel LogoUrl when provided', async () => {
    seedSession({ userId: 'u-search-tv', userName: 'TvViewer', isAdmin: false, enableLiveTvAccess: true })
    vi.spyOn(api, 'getItems').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getLiveTvChannels').mockResolvedValue({
      Items: [
        {
          Id: 'ch-logo',
          Name: 'Discovery HD',
          Number: '12',
          LogoUrl: 'https://cdn.example.com/logos/discovery.png',
        },
      ],
      TotalRecordCount: 1,
    })

    renderWithProviders(
      <Routes>
        <Route path="/search" element={<SearchPage />} />
      </Routes>,
      ['/search?q=Discovery'],
    )

    const img = (await screen.findByAltText('Discovery HD')) as HTMLImageElement
    expect(img.src).toBe('https://cdn.example.com/logos/discovery.png')
  })

  it('UsersTab shows admin-override badges (all libraries, transcode, download, delete) even when policy flags are false', async () => {
    seedSession({ userId: 'u-admin', userName: 'AdminUser', isAdmin: true, enableLiveTvAccess: true })
    vi.spyOn(api, 'getUsers').mockResolvedValue([
      {
        Id: 'u-admin',
        Name: 'AdminUser',
        ServerId: 'srv-1',
        Policy: {
          IsAdministrator: true,
          EnableContentDownloading: false,
          EnableVideoPlaybackTranscoding: false,
          EnableContentDeletion: false,
          EnableAllFolders: false,
          EnabledFolders: [],
        },
      },
      {
        Id: 'u-member',
        Name: 'MemberUser',
        ServerId: 'srv-1',
        Policy: {
          IsAdministrator: false,
          EnableContentDownloading: false,
          EnableVideoPlaybackTranscoding: false,
          EnableContentDeletion: false,
          EnableAllFolders: false,
          EnabledFolders: [],
        },
      },
    ])
    vi.spyOn(api, 'getVirtualFolders').mockResolvedValue([])

    renderWithProviders(<UsersTab />, ['/admin/users'])

    const adminNameEl = await screen.findByText('AdminUser')
    const memberNameEl = await screen.findByText('MemberUser')

    const adminCard = adminNameEl.closest('.rounded-2xl') as HTMLElement
    const memberCard = memberNameEl.closest('.rounded-2xl') as HTMLElement

    expect(within(adminCard).getByText('Libraries: All')).toBeInTheDocument()
    expect(within(adminCard).getByText('Download: Allowed')).toBeInTheDocument()
    expect(within(adminCard).queryByText('Download: Denied')).toBeNull()
    expect(within(adminCard).getByText('Delete: Allowed')).toBeInTheDocument()
    expect(within(adminCard).queryByText('Delete: Denied')).toBeNull()

    expect(within(memberCard).queryByText('Libraries: All')).toBeNull()
    expect(within(memberCard).getByText('Download: Denied')).toBeInTheDocument()
    expect(within(memberCard).getByText('Delete: Denied')).toBeInTheDocument()
  })
})
