import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '../../api/client'
import { I18nProvider } from '../../i18n/I18nContext'
import { DashboardTab } from '../admin/DashboardTab'
import { ReportsTab } from '../admin/ReportsTab'

vi.mock('../../context/AuthContext', () => ({
  useAuth: () => ({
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
    userLoading: false,
    login: vi.fn(),
    applyAuthResult: vi.fn(),
    logout: vi.fn(),
    refreshUser: vi.fn(),
    switchDemoRole: vi.fn(),
  }),
}))

function renderWithProviders(ui: React.ReactElement) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  return render(
    <I18nProvider>
      <QueryClientProvider client={qc}>
        <MemoryRouter>{ui}</MemoryRouter>
      </QueryClientProvider>
    </I18nProvider>,
  )
}

describe('Admin Reports, Update Checker & Session Transcoding', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    localStorage.setItem('ambra_ui_locale', 'en-US')
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('renders DashboardTab update banner, release notes modal, ignore action, and session transcoding badges', async () => {
    vi.spyOn(api, 'getSystemInfo').mockResolvedValue({
      Id: 'srv-1',
      ServerName: 'Ambra Test',
      ProductName: 'Ambra',
      Version: '4.10.2.0',
      AmbraVersion: 'v0.16.0',
      HttpServerPortNumber: 8096,
    })
    vi.spyOn(api, 'getUpdateInfo').mockResolvedValue({
      CurrentVersion: 'v0.16.0',
      LatestVersion: 'v0.16.1',
      UpdateAvailable: true,
      IgnoredVersion: '',
      DeploymentType: 'docker',
      ReleaseNotes: 'Added playback reports and 2FA',
      ReleaseUrl: 'https://github.com/Iky002/Ambra/releases/tag/v0.16.1',
      CheckedAt: new Date().toISOString(),
      AutoCheckEnabled: true,
    })
    const ignoreSpy = vi.spyOn(api, 'updateUpdatePreferences').mockResolvedValue({
      CurrentVersion: 'v0.16.0',
      LatestVersion: 'v0.16.1',
      UpdateAvailable: true,
      IgnoredVersion: 'v0.16.1',
    })
    const checkSpy = vi.spyOn(api, 'checkForUpdate').mockResolvedValue({
      CurrentVersion: 'v0.16.0',
      LatestVersion: 'v0.16.1',
      UpdateAvailable: true,
      IgnoredVersion: '',
      CheckedAt: new Date().toISOString(),
    })
    vi.spyOn(api, 'getSessions').mockResolvedValue([
      {
        Id: 'sess-1',
        UserName: 'alice',
        Client: 'Ambra Web',
        DeviceName: 'Chrome',
        RemoteEndPoint: '192.168.1.42',
        PlayState: { PositionTicks: 100_000_000, PlayMethod: 'Transcode', IsPaused: false },
        NowPlayingItem: {
          Id: 'item-1',
          Name: 'Dune',
          Type: 'Movie',
          RunTimeTicks: 1_000_000_000,
        },
        TranscodingInfo: {
          VideoCodec: 'h264',
          AudioCodec: 'aac',
          HardwareAccelerationType: 'vaapi',
          Framerate: 59.94,
          TranscodeReasons: ['VideoCodecNotSupported'],
        },
      },
    ])
    vi.spyOn(api, 'getActivityLogs').mockResolvedValue({ Items: [], TotalRecordCount: 0 })

    renderWithProviders(<DashboardTab />)

    expect(await screen.findByTestId('update-available-banner')).toBeInTheDocument()
    expect(screen.getByText('v0.16.0 → v0.16.1')).toBeInTheDocument()
    expect(screen.getByText('docker compose pull && docker compose up -d')).toBeInTheDocument()

    // Session RemoteEndPoint and TranscodingInfo badges
    expect(screen.getByTestId('session-remote-endpoint')).toHaveTextContent('192.168.1.42')
    const tcBadges = screen.getByTestId('session-transcoding-badges')
    expect(tcBadges).toHaveTextContent('h264')
    expect(tcBadges).toHaveTextContent('aac')
    expect(tcBadges).toHaveTextContent('vaapi')
    expect(tcBadges).toHaveTextContent('60 FPS')
    expect(tcBadges).toHaveTextContent('VideoCodecNotSupported')

    // Open release notes modal
    fireEvent.click(screen.getByTestId('open-release-notes-btn'))
    expect(await screen.findByText('Added playback reports and 2FA')).toBeInTheDocument()

    // Check Update button
    fireEvent.click(screen.getByTestId('check-update-btn'))
    await waitFor(() => expect(checkSpy).toHaveBeenCalledWith(true))

    // Ignore version button hides banner
    fireEvent.click(screen.getByTestId('ignore-update-btn'))
    await waitFor(() => expect(ignoreSpy).toHaveBeenCalledWith({ IgnoredVersion: 'v0.16.1' }))
    await waitFor(() => {
      expect(screen.queryByTestId('update-available-banner')).not.toBeInTheDocument()
    })
  })

  it('renders ReportsTab KPIs, SVG bar chart, Top Users/Items, and switches 7/30/90 day ranges', async () => {
    const reportSpy = vi.spyOn(api, 'getPlaybackReport').mockImplementation(async (days = 30) => ({
      Days: days,
      TotalPlays: days === 7 ? 14 : 50,
      TotalDurationSeconds: days === 7 ? 36000 : 180000,
      Daily: [
        { Date: '2026-12-01', Plays: 10, DurationSeconds: 36000 },
        { Date: '2026-12-02', Plays: 4, DurationSeconds: 14400 },
      ],
      TopUsers: [{ UserId: 'u1', UserName: 'alice', Plays: 30, DurationSeconds: 72000 }],
      TopItems: [{ ItemId: 'm1', ItemName: 'Interstellar', Plays: 12, DurationSeconds: 43200 }],
      PlayMethods: { DirectPlay: 40, Transcode: 10 },
      Clients: { 'Ambra Web': 35, Infuse: 15 },
    }))

    renderWithProviders(<ReportsTab />)

    expect(await screen.findByTestId('kpi-total-plays')).toHaveTextContent('50')
    expect(screen.getByTestId('kpi-watch-hours')).toHaveTextContent('50.0h')
    expect(screen.getByTestId('kpi-direct-play')).toHaveTextContent('80%')
    expect(screen.getByTestId('kpi-transcode')).toHaveTextContent('20%')
    expect(screen.getByTestId('daily-plays-chart')).toBeInTheDocument()
    expect(screen.getByText('alice')).toBeInTheDocument()
    expect(screen.getByText('Interstellar')).toBeInTheDocument()
    expect(screen.getByText('Ambra Web')).toBeInTheDocument()

    fireEvent.click(screen.getByTestId('reports-range-7'))
    await waitFor(() => expect(reportSpy).toHaveBeenCalledWith(7))
    expect(await screen.findByTestId('kpi-total-plays')).toHaveTextContent('14')
  })
})
