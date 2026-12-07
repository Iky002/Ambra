import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter, Route, Routes, useLocation } from 'react-router-dom'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '../../api/client'
import { I18nProvider } from '../../i18n/I18nContext'
import { Layout } from '../Layout'

vi.mock('../../context/AuthContext', () => ({
  useAuth: () => ({
    auth: { userId: 'u-1', accessToken: 'tok-1', serverId: 'srv-1' },
    user: { Id: 'u-1', Name: 'Alice', ServerId: 'srv-1', Policy: { IsAdministrator: true } },
    isAdmin: true,
    logout: vi.fn(),
    switchDemoRole: vi.fn(),
  }),
  useOptionalAuth: () => null,
}))

vi.mock('../../context/AudioPlayerContext', () => ({
  useAudioPlayer: () => ({
    currentTrack: null,
    isPlaying: false,
    pause: vi.fn(),
  }),
}))

vi.mock('../AudioPlayerBar', () => ({
  AudioPlayerBar: () => null,
}))

vi.mock('../NotificationBell', () => ({
  NotificationBell: () => null,
}))

vi.mock('../ScanProgressBar', () => ({
  ScanProgressBar: () => null,
}))

vi.mock('../SearchModal', () => ({
  SearchModal: ({ open }: { open: boolean }) =>
    open ? <div data-testid="search-modal-open">Search Open</div> : null,
}))

function LocationProbe() {
  const loc = useLocation()
  return (
    <div>
      <span data-testid="current-path">{loc.pathname}</span>
      <input data-testid="dummy-input" />
    </div>
  )
}

describe('Layout global keyboard shortcuts', () => {
  beforeEach(() => {
    vi.spyOn(api, 'getUserViews').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getLiveTvInfo').mockResolvedValue({ IsEnabled: false })
  })

  function renderLayout(initialPath = '/favorites') {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    return render(
      <QueryClientProvider client={qc}>
        <I18nProvider>
          <MemoryRouter initialEntries={[initialPath]}>
            <Routes>
              <Route element={<Layout />}>
                <Route path="*" element={<LocationProbe />} />
              </Route>
            </Routes>
          </MemoryRouter>
        </I18nProvider>
      </QueryClientProvider>,
    )
  }

  it('opens search on /, opens shortcuts help on ?, and navigates home on g then h', () => {
    renderLayout('/favorites')

    expect(screen.getByTestId('current-path')).toHaveTextContent('/favorites')

    // '/' opens search modal
    fireEvent.keyDown(window, { key: '/' })
    expect(screen.getByTestId('search-modal-open')).toBeInTheDocument()

    // '?' opens shortcuts modal
    fireEvent.keyDown(window, { key: '?' })
    expect(screen.getByTestId('keyboard-shortcuts-modal')).toBeInTheDocument()

    // Escape closes shortcuts modal
    fireEvent.keyDown(window, { key: 'Escape' })
    expect(screen.queryByTestId('keyboard-shortcuts-modal')).not.toBeInTheDocument()

    // 'g' then 'h' navigates home
    fireEvent.keyDown(window, { key: 'g' })
    fireEvent.keyDown(window, { key: 'h' })
    expect(screen.getByTestId('current-path')).toHaveTextContent('/')
  })

  it('ignores shortcuts when typing inside an input element', () => {
    renderLayout('/favorites')
    const input = screen.getByTestId('dummy-input')

    fireEvent.keyDown(input, { key: '/' })
    fireEvent.keyDown(input, { key: '?' })
    fireEvent.keyDown(input, { key: 'g' })
    fireEvent.keyDown(input, { key: 'h' })

    expect(screen.queryByTestId('search-modal-open')).not.toBeInTheDocument()
    expect(screen.queryByTestId('keyboard-shortcuts-modal')).not.toBeInTheDocument()
    expect(screen.getByTestId('current-path')).toHaveTextContent('/favorites')
  })
})
