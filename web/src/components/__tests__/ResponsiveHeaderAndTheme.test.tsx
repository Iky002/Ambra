import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { api, clearAuth, saveAuth } from '../../api/client'
import { AudioPlayerProvider } from '../../context/AudioPlayerContext'
import { AuthProvider } from '../../context/AuthContext'
import { ThemeProvider } from '../../context/ThemeContext'
import { I18nProvider } from '../../i18n/I18nContext'
import { LanguageSwitcher } from '../LanguageSwitcher'
import { Layout } from '../Layout'
import { NotificationBell } from '../NotificationBell'
import { ThemeSwitcher } from '../ThemeSwitcher'

function wrapWithProviders(ui: React.ReactNode) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  return (
    <QueryClientProvider client={qc}>
      <I18nProvider>
        <ThemeProvider>
          <AuthProvider>
            <AudioPlayerProvider>
              <MemoryRouter initialEntries={['/']}>{ui}</MemoryRouter>
            </AudioPlayerProvider>
          </AuthProvider>
        </ThemeProvider>
      </I18nProvider>
    </QueryClientProvider>
  )
}

describe('Mobile TopBar non-overflow, single-line controls & light theme badge polish', () => {
  afterEach(() => {
    vi.restoreAllMocks()
    clearAuth()
    localStorage.clear()
  })

  it('LanguageSwitcher and ThemeSwitcher enforce h-9 shrink-0 whitespace-nowrap and viewport-safe right-0 menus', () => {
    render(
      wrapWithProviders(
        <div className="flex items-center gap-2">
          <ThemeSwitcher compact />
          <LanguageSwitcher compact />
        </div>,
      ),
    )

    const themeBtn = screen.getByTestId('theme-switcher-button')
    expect(themeBtn.className).toContain('h-9')
    expect(themeBtn.className).toContain('shrink-0')
    expect(themeBtn.className).toContain('whitespace-nowrap')

    fireEvent.click(themeBtn)
    const themeMenu = screen.getByTestId('theme-switcher-menu')
    expect(themeMenu.className).toContain('fixed')
    expect(themeMenu.className).toContain('right-3')
    expect(themeMenu.className).toContain('sm:right-0')
    expect(themeMenu.className).not.toContain('-right-16')
    expect(themeMenu.className).toContain('max-w-[calc(100vw-1.5rem)]')

    const langBtn = screen.getByRole('button', { name: /语言|Language/ })
    expect(langBtn.className).toContain('h-9')
    expect(langBtn.className).toContain('shrink-0')
    expect(langBtn.className).toContain('whitespace-nowrap')
  })

  it('NotificationBell unread badge uses theme-aware canvas ring instead of hardcoded dark hex', async () => {
    saveAuth({ userId: 'u-1', userName: 'alice', accessToken: 'tok-1', serverId: 's-1' })
    vi.spyOn(api, 'getUser').mockResolvedValue({ Id: 'u-1', Name: 'alice' } as never)
    vi.spyOn(api, 'getNotificationsSummary').mockResolvedValue({ UnreadCount: 38, MaxUnreadNotificationLevel: 'Normal' } as never)

    render(wrapWithProviders(<NotificationBell />))

    const badge = await screen.findByTestId('notification-unread-badge')
    expect(badge.textContent).toBe('38')
    expect(badge.className).toContain('ring-[var(--ambra-bg-canvas)]')
    expect(badge.className).not.toContain('ring-[#09090d]')
  })

  it('Layout header uses fluid min-w-0 flex-1 search trigger on mobile and clips horizontal overflow on main column', () => {
    saveAuth({ userId: 'u-1', userName: 'alice', accessToken: 'tok-1', serverId: 's-1' })
    vi.spyOn(api, 'getUser').mockResolvedValue({ Id: 'u-1', Name: 'alice' } as never)
    vi.spyOn(api, 'getUserViews').mockResolvedValue({ Items: [], TotalRecordCount: 0 } as never)
    vi.spyOn(api, 'getNotificationsSummary').mockResolvedValue({ UnreadCount: 0 } as never)

    const { container } = render(
      wrapWithProviders(
        <Routes>
          <Route path="/" element={<Layout />}>
            <Route index element={<div>Home</div>} />
          </Route>
        </Routes>,
      ),
    )

    const header = container.querySelector('header')
    expect(header).not.toBeNull()
    expect(header!.parentElement?.className).toContain('overflow-x-clip')

    const searchBtn = screen.getByRole('button', { name: /搜索|Search/ })
    expect(searchBtn.className).toContain('min-w-0')
    expect(searchBtn.className).toContain('flex-1')
    expect(searchBtn.className).not.toMatch(/\bw-56\b/)
  })
})
