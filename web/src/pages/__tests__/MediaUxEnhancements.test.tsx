import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '../../api/client'
import { EpgGuideGrid } from '../../components/EpgGuideGrid'
import { PhotoLightboxModal } from '../../components/PhotoLightboxModal'
import { demoFetch, resetDemoStore } from '../../demo/mockServer'
import { I18nProvider } from '../../i18n/I18nContext'
import { HomePage } from '../HomePage'

vi.mock('../../context/AuthContext', () => ({
  useAuth: () => ({
    auth: {
      accessToken: 'tok-user',
      userId: 'user-home-test',
      serverId: 'srv-1',
      userName: 'tester',
      isAdmin: true,
      deviceId: 'dev-1',
    },
    user: {
      Id: 'user-home-test',
      Name: 'tester',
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

describe('Media UX Enhancements & Demo Endpoints', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    localStorage.clear()
    localStorage.setItem('ambra_ui_locale', 'en-US')
    resetDemoStore()
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('HomePage renders >6 libraries and supports Customize Home modal toggling', async () => {
    const sevenViews = Array.from({ length: 7 }, (_, i) => ({
      Id: `lib-${i + 1}`,
      Name: `Library ${i + 1}`,
      Type: 'CollectionFolder',
      CollectionType: 'movies',
    }))
    vi.spyOn(api, 'getUserViews').mockResolvedValue({
      Items: sevenViews,
      TotalRecordCount: 7,
    })
    vi.spyOn(api, 'getResumeItems').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getNextUp').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getItems').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getLatestItems').mockImplementation(async (_uid, parentId) => [
      { Id: `latest-${parentId}`, Name: `Movie in ${parentId}`, Type: 'Movie' },
    ])

    renderWithProviders(<HomePage />)

    expect(await screen.findByText('Movie in lib-7')).toBeInTheDocument()

    // Open Customize Home modal and hide "latest" section
    fireEvent.click(screen.getByTestId('customize-home-btn'))
    expect(screen.getByTestId('customize-home-modal')).toBeInTheDocument()
    fireEvent.click(screen.getByTestId('toggle-section-latest'))
    expect(screen.queryByTestId('home-section-latest')).not.toBeInTheDocument()
  })

  it('PhotoLightboxModal supports zoom, navigation, slideshow, and EXIF display', () => {
    const photos = [
      {
        Id: 'p1',
        Name: 'Sunset.jpg',
        Type: 'Photo',
        Overview: 'f/2.8 · 1/500s · ISO 100',
        PremiereDate: '2026-08-01T18:30:00Z',
      },
      {
        Id: 'p2',
        Name: 'Mountain.jpg',
        Type: 'Photo',
        Overview: 'f/4.0 · 1/250s · ISO 200',
      },
    ]
    const onChangeIndex = vi.fn()
    const onClose = vi.fn()

    renderWithProviders(
      <PhotoLightboxModal
        photos={photos}
        activeIndex={0}
        onChangeIndex={onChangeIndex}
        onClose={onClose}
      />,
    )

    expect(screen.getByTestId('photo-lightbox-modal')).toBeInTheDocument()
    expect(screen.getByTestId('lightbox-exif-bar')).toHaveTextContent('f/2.8 · 1/500s · ISO 100')

    const zoomBtn = screen.getByTestId('lightbox-zoom-btn')
    expect(zoomBtn).toHaveTextContent('1x')
    fireEvent.click(zoomBtn)
    expect(zoomBtn).toHaveTextContent('2x')

    fireEvent.click(screen.getByTestId('lightbox-next-btn'))
    expect(onChangeIndex).toHaveBeenCalledWith(1)

    fireEvent.click(screen.getByTestId('lightbox-close-btn'))
    expect(onClose).toHaveBeenCalled()
  })

  it('EpgGuideGrid renders 2D timeline, Now indicator, and selects channel on click', () => {
    const nowMs = Date.parse('2026-12-03T12:15:00Z')
    const onSelectChannel = vi.fn()
    renderWithProviders(
      <EpgGuideGrid
        nowMs={nowMs}
        channels={[{ Id: 'ch-1', Name: 'HBO HD', Number: '101' }]}
        programs={[
          {
            Id: 'prog-1',
            ChannelId: 'ch-1',
            Name: 'Noon Cinema',
            Overview: 'Classic film showcase',
            StartDate: '2026-12-03T12:00:00Z',
            EndDate: '2026-12-03T13:30:00Z',
          },
        ]}
        onSelectChannel={onSelectChannel}
      />,
    )

    expect(screen.getByTestId('epg-guide-grid')).toBeInTheDocument()
    expect(screen.getByTestId('epg-now-indicator')).toBeInTheDocument()
    fireEvent.click(screen.getByTestId('epg-prog-block-prog-1'))
    expect(screen.getByTestId('epg-selected-program-banner')).toHaveTextContent('Noon Cinema')
  })

  it('Demo mockServer handles UpdateInfo, Playback Reports, 2FA, Invites, and OIDC endpoints', async () => {
    const authRes = await demoFetch<{ AccessToken: string; User: { Id: string } }>(
      '/emby/Users/AuthenticateByName',
      { method: 'POST', body: JSON.stringify({ Username: 'admin', Pw: '' }) },
      false,
    )
    const headers = { Authorization: `MediaBrowser Token="${authRes.AccessToken}"` }

    const updateInfo = await demoFetch<{ UpdateAvailable: boolean; LatestVersion: string }>(
      '/emby/System/UpdateInfo',
      { headers },
    )
    expect(updateInfo.UpdateAvailable).toBe(true)

    const checked = await demoFetch<{ CheckedAt: string }>('/emby/System/CheckUpdate', {
      method: 'POST',
      headers,
      body: JSON.stringify({ Force: true }),
    })
    expect(checked.CheckedAt).toBeTruthy()

    const prefs = await demoFetch<{ IgnoredVersion: string }>('/emby/System/UpdatePreferences', {
      method: 'POST',
      headers,
      body: JSON.stringify({ IgnoredVersion: updateInfo.LatestVersion }),
    })
    expect(prefs.IgnoredVersion).toBe(updateInfo.LatestVersion)

    const report = await demoFetch<{ Days: number; TotalPlays: number }>(
      '/api/admin/reports/playback?days=7',
      { headers },
    )
    expect(report.Days).toBe(7)
    expect(report.TotalPlays).toBeGreaterThan(0)

    // 2FA lifecycle
    const uid = authRes.User.Id
    const setup = await demoFetch<{ Secret: string; OtpAuthUri: string }>(
      `/emby/Users/${uid}/2FA/Setup`,
      { method: 'POST', headers },
    )
    expect(setup.Secret).toBeTruthy()
    const verified = await demoFetch<{ Enabled: boolean; RecoveryCodes: string[] }>(
      `/emby/Users/${uid}/2FA/Verify`,
      { method: 'POST', headers, body: JSON.stringify({ Code: '123456' }) },
    )
    expect(verified.Enabled).toBe(true)
    expect(verified.RecoveryCodes.length).toBeGreaterThan(0)

    // Invites lifecycle
    const createdInv = await demoFetch<{ Code: string }>('/api/admin/invites', {
      method: 'POST',
      headers,
      body: JSON.stringify({ ExpiresInHours: 24, MaxUses: 2, Label: 'QA' }),
    })
    const preview = await demoFetch<{ Valid: boolean }>(
      `/api/invites/${createdInv.Code}`,
      {},
      false,
    )
    expect(preview.Valid).toBe(true)
    await demoFetch(`/api/admin/invites/${createdInv.Code}`, { method: 'DELETE', headers })

    // OIDC lifecycle
    const oidcUpdated = await demoFetch<{ Enabled: boolean; ProviderName: string }>(
      '/api/admin/auth/oidc',
      {
        method: 'POST',
        headers,
        body: JSON.stringify({
          Enabled: true,
          ProviderName: 'Keycloak',
          Issuer: 'https://sso.example.com',
          ClientID: 'ambra',
          ClientSecret: 'top-secret',
        }),
      },
    )
    expect(oidcUpdated.Enabled).toBe(true)
    const pubOidc = await demoFetch<{ Enabled: boolean; ProviderName: string }>(
      '/api/auth/oidc/status',
      {},
      false,
    )
    expect(pubOidc.Enabled).toBe(true)
    expect(pubOidc.ProviderName).toBe('Keycloak')
  })
})
