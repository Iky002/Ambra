import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { ApiError, api, clearAuth, getStoredAuth, saveAuth } from '../../api/client'
import { LanguageSwitcher } from '../../components/LanguageSwitcher'
import { ThemeSwitcher } from '../../components/ThemeSwitcher'
import { setDemoModeOverride } from '../../demo/demoMode'
import { resetDemoStore } from '../../demo/mockServer'
import { I18nProvider } from '../../i18n/I18nContext'
import { ProfilePage } from '../../pages/ProfilePage'
import {
  DEFAULT_THEME_ID,
  SUPPORTED_THEMES,
  THEME_LAST_STORAGE_KEY,
  applyThemeToDocument,
  getThemeStorageKey,
  normalizeThemeId,
} from '../../theme/themes'
import { AuthProvider, useAuth } from '../AuthContext'
import { ThemeProvider, useTheme } from '../ThemeContext'

function ensureThemeColorMeta() {
  let meta = document.querySelector('meta[name="theme-color"]')
  if (!meta) {
    meta = document.createElement('meta')
    meta.setAttribute('name', 'theme-color')
    meta.setAttribute('content', '#09090d')
    document.head.appendChild(meta)
  }
  return meta
}

function createQueryClient() {
  return new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
}

function ThemeAuthHarness() {
  const { auth, user, login, logout, switchDemoRole } = useAuth()
  const { themeId, theme, setTheme } = useTheme()
  return (
    <div>
      <span data-testid="active-user">{auth?.userName || 'anon'}</span>
      <span data-testid="server-theme">{user?.Configuration?.UITheme || 'none'}</span>
      <span data-testid="server-culture">{user?.Configuration?.UICulture || 'none'}</span>
      <span data-testid="active-theme">{themeId}</span>
      <span data-testid="active-mode">{theme.mode}</span>
      <ThemeSwitcher />
      <LanguageSwitcher />
      <button type="button" data-testid="btn-login-admin" onClick={() => void login('admin', '')}>
        Login Admin
      </button>
      <button
        type="button"
        data-testid="btn-switch-guest"
        onClick={() => void switchDemoRole('guest')}
      >
        Switch Guest
      </button>
      <button
        type="button"
        data-testid="btn-switch-admin"
        onClick={() => void switchDemoRole('admin')}
      >
        Switch Admin
      </button>
      <button type="button" data-testid="btn-logout" onClick={() => logout()}>
        Logout
      </button>
      <button
        type="button"
        data-testid="btn-set-midnight"
        onClick={() => void setTheme('midnight-ocean')}
      >
        Midnight
      </button>
      <button
        type="button"
        data-testid="btn-set-aurora"
        onClick={() => void setTheme('aurora-violet')}
      >
        Aurora
      </button>
      <button
        type="button"
        data-testid="btn-set-emerald"
        onClick={() => void setTheme('emerald-forest')}
      >
        Emerald
      </button>
      <button
        type="button"
        data-testid="btn-set-ivory"
        onClick={() => void setTheme('daylight-ivory')}
      >
        Ivory
      </button>
    </div>
  )
}

describe('Web Multi-Theme Engine & Per-User Persistence', () => {
  beforeEach(() => {
    localStorage.clear()
    sessionStorage.clear()
    clearAuth()
    resetDemoStore()
    setDemoModeOverride(true)
    ensureThemeColorMeta()
    applyThemeToDocument(DEFAULT_THEME_ID)
  })

  afterEach(() => {
    setDemoModeOverride(null)
    localStorage.clear()
    sessionStorage.clear()
    vi.restoreAllMocks()
  })

  it('keeps web/index.html free of inline scripts (strict CSP script-src self) and executes external theme-init.js cleanly', () => {
    const htmlPath = resolve(__dirname, '../../../index.html')
    const initJsPath = resolve(__dirname, '../../../public/theme-init.js')
    const html = readFileSync(htmlPath, 'utf-8')
    const initJs = readFileSync(initJsPath, 'utf-8')

    // Every <script> tag in web/index.html must load an external src (no inline scripts)
    const scriptTags = [...html.matchAll(/<script\b([^>]*)>([\s\S]*?)<\/script>/gi)]
    expect(scriptTags.length).toBeGreaterThanOrEqual(2)
    for (const [, attrs, body] of scriptTags) {
      expect(attrs).toMatch(/\bsrc\s*=\s*["'][^"']+["']/i)
      expect(body.trim()).toBe('')
    }
    expect(html).toContain('./theme-init.js')

    // Execute theme-init.js against a stored authenticated session and verify FOUC prevention
    localStorage.setItem(
      'ambra_web_auth_v1',
      JSON.stringify({ userId: 'u-csp', accessToken: 'tok-valid' }),
    )
    localStorage.setItem(getThemeStorageKey('u-csp'), 'daylight-ivory')
    new Function(initJs)()
    expect(document.documentElement.dataset.theme).toBe('daylight-ivory')
    expect(document.documentElement.dataset.themeMode).toBe('light')
    expect(document.documentElement.classList.contains('light')).toBe(true)

    // Without accessToken, stale/incomplete auth object must not leak another user's theme
    localStorage.setItem('ambra_web_auth_v1', JSON.stringify({ userId: 'u-csp' }))
    localStorage.removeItem(THEME_LAST_STORAGE_KEY)
    new Function(initJs)()
    expect(document.documentElement.dataset.theme).toBe('amber-obsidian')
    expect(document.documentElement.dataset.themeMode).toBe('dark')
  })

  it('defines 7 curated themes with amber-obsidian default and updates DOM attributes accurately', () => {
    expect(SUPPORTED_THEMES).toHaveLength(7)
    expect(DEFAULT_THEME_ID).toBe('amber-obsidian')
    expect(normalizeThemeId('  Midnight-Ocean ')).toBe('midnight-ocean')
    expect(normalizeThemeId('unknown-theme')).toBeNull()
    expect(normalizeThemeId('')).toBeNull()

    applyThemeToDocument('daylight-ivory')
    expect(document.documentElement.dataset.theme).toBe('daylight-ivory')
    expect(document.documentElement.dataset.themeMode).toBe('light')
    expect(document.documentElement.classList.contains('light')).toBe(true)
    expect(document.documentElement.classList.contains('dark')).toBe(false)
    expect(document.querySelector('meta[name="theme-color"]')?.getAttribute('content')).toBe(
      '#f5f4ef',
    )

    applyThemeToDocument('oled-pure')
    expect(document.documentElement.dataset.theme).toBe('oled-pure')
    expect(document.documentElement.dataset.themeMode).toBe('dark')
    expect(document.documentElement.classList.contains('dark')).toBe(true)
    expect(document.documentElement.classList.contains('light')).toBe(false)
    expect(document.querySelector('meta[name="theme-color"]')?.getAttribute('content')).toBe(
      '#000000',
    )
  })

  it('switches themes via ThemeSwitcher with keyboard navigation, syncs partial UserConfiguration, and preserves existing fields', async () => {
    const qc = createQueryClient()
    render(
      <QueryClientProvider client={qc}>
        <I18nProvider>
          <AuthProvider>
            <ThemeProvider>
              <ThemeAuthHarness />
            </ThemeProvider>
          </AuthProvider>
        </I18nProvider>
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(screen.getByTestId('active-user').textContent).toBe('admin')
    })
    expect(screen.getByTestId('active-theme').textContent).toBe('amber-obsidian')

    // Pre-populate SubtitleMode to verify Partial update preserves sibling fields
    const userId = getStoredAuth()!.userId
    await api.updateUserConfigurationPartial(userId, { SubtitleMode: 'Always' })

    // Open ThemeSwitcher and test keyboard navigation (ArrowDown / End / Home / Escape focus restore)
    const triggerBtn = screen.getByTestId('theme-switcher-button')
    fireEvent.click(triggerBtn)
    expect(screen.getByTestId('theme-switcher-menu')).toBeTruthy()
    const firstOpt = screen.getByTestId('theme-option-amber-obsidian')
    const secondOpt = screen.getByTestId('theme-option-midnight-ocean')
    const lastOpt = screen.getByTestId('theme-option-daylight-ivory')
    expect(document.activeElement).toBe(firstOpt)

    fireEvent.keyDown(firstOpt, { key: 'ArrowDown' })
    expect(document.activeElement).toBe(secondOpt)

    fireEvent.keyDown(secondOpt, { key: 'End' })
    expect(document.activeElement).toBe(lastOpt)

    fireEvent.keyDown(lastOpt, { key: 'Home' })
    expect(document.activeElement).toBe(firstOpt)

    fireEvent.keyDown(window, { key: 'Escape' })
    expect(screen.queryByTestId('theme-switcher-menu')).toBeNull()
    expect(document.activeElement).toBe(triggerBtn)

    // Re-open and pick midnight-ocean
    fireEvent.click(triggerBtn)
    fireEvent.click(screen.getByTestId('theme-option-midnight-ocean'))

    await waitFor(() => {
      expect(screen.getByTestId('active-theme').textContent).toBe('midnight-ocean')
      expect(document.documentElement.dataset.theme).toBe('midnight-ocean')
      expect(screen.getByTestId('server-theme').textContent).toBe('midnight-ocean')
    })

    // Verify server stored UITheme AND preserved SubtitleMode, and authenticated user did NOT pollute ambra_theme:last
    const afterUser = await api.getUser(userId)
    expect(afterUser.Configuration?.UITheme).toBe('midnight-ocean')
    expect(afterUser.Configuration?.SubtitleMode).toBe('Always')
    expect(localStorage.getItem(getThemeStorageKey(afterUser.Id))).toBe('midnight-ocean')
    expect(localStorage.getItem(THEME_LAST_STORAGE_KEY)).toBeNull()
  })

  it('isolates and restores themes per user across account switches, logout, and post-logout reload', async () => {
    const qc = createQueryClient()
    render(
      <QueryClientProvider client={qc}>
        <I18nProvider>
          <AuthProvider>
            <ThemeProvider>
              <ThemeAuthHarness />
            </ThemeProvider>
          </AuthProvider>
        </I18nProvider>
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(screen.getByTestId('active-user').textContent).toBe('admin')
    })

    // 1. admin sets aurora-violet
    fireEvent.click(screen.getByTestId('btn-set-aurora'))
    await waitFor(() => {
      expect(screen.getByTestId('active-theme').textContent).toBe('aurora-violet')
      expect(screen.getByTestId('server-theme').textContent).toBe('aurora-violet')
    })

    // 2. Switch to guest -> must isolate to guest's default (amber-obsidian)
    fireEvent.click(screen.getByTestId('btn-switch-guest'))
    await waitFor(() => {
      expect(screen.getByTestId('active-user').textContent).toBe('guest')
      expect(screen.getByTestId('active-theme').textContent).toBe('amber-obsidian')
      expect(document.documentElement.dataset.theme).toBe('amber-obsidian')
    })

    // 3. guest sets daylight-ivory (light mode)
    fireEvent.click(screen.getByTestId('btn-set-ivory'))
    await waitFor(() => {
      expect(screen.getByTestId('active-theme').textContent).toBe('daylight-ivory')
      expect(screen.getByTestId('active-mode').textContent).toBe('light')
      expect(document.documentElement.dataset.themeMode).toBe('light')
      expect(document.documentElement.classList.contains('light')).toBe(true)
      expect(screen.getByTestId('server-theme').textContent).toBe('daylight-ivory')
    })

    // 4. Switch back to admin -> must restore admin's aurora-violet (dark mode)
    fireEvent.click(screen.getByTestId('btn-switch-admin'))
    await waitFor(() => {
      expect(screen.getByTestId('active-user').textContent).toBe('admin')
      expect(screen.getByTestId('active-theme').textContent).toBe('aurora-violet')
      expect(screen.getByTestId('active-mode').textContent).toBe('dark')
      expect(document.documentElement.dataset.theme).toBe('aurora-violet')
      expect(document.documentElement.classList.contains('dark')).toBe(true)
    })

    // 5. Logout -> resets cleanly to default amber-obsidian AND clears ambra_theme:last so reload won't leak
    fireEvent.click(screen.getByTestId('btn-logout'))
    await waitFor(() => {
      expect(screen.getByTestId('active-user').textContent).toBe('anon')
      expect(screen.getByTestId('active-theme').textContent).toBe('amber-obsidian')
      expect(document.documentElement.dataset.theme).toBe('amber-obsidian')
    })
    expect(localStorage.getItem(THEME_LAST_STORAGE_KEY)).toBeNull()

    // Simulating reload via theme-init.js after logout stays on amber-obsidian
    const initJs = readFileSync(resolve(__dirname, '../../../public/theme-init.js'), 'utf-8')
    new Function(initJs)()
    expect(document.documentElement.dataset.theme).toBe('amber-obsidian')
  })

  it('coalesces rapid theme clicks, syncs User B even while User A sync is in-flight, and preserves UITheme during concurrent LanguageSwitcher updates', async () => {
    const qc = createQueryClient()
    render(
      <QueryClientProvider client={qc}>
        <I18nProvider>
          <AuthProvider>
            <ThemeProvider>
              <ThemeAuthHarness />
            </ThemeProvider>
          </AuthProvider>
        </I18nProvider>
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(screen.getByTestId('active-user').textContent).toBe('admin')
    })

    // Pre-configure guest with daylight-ivory on server
    const guestLogin = await api.authenticateByName('guest', '')
    await api.updateUserConfigurationPartial(guestLogin.User.Id, { UITheme: 'daylight-ivory' })
    // Re-save admin session as active
    const adminLogin = await api.authenticateByName('admin', '')
    const realPartial = api.updateUserConfigurationPartial.bind(api)

    // 1. Rapid multi-click coalescing (midnight -> aurora -> emerald): first request blocks, second/third coalesce into emerald
    let releaseFirst!: () => void
    let callCount = 0
    const spy = vi.spyOn(api, 'updateUserConfigurationPartial').mockImplementation(
      async (uid, patch) => {
        callCount += 1
        if (callCount === 1) {
          await new Promise<void>((r) => {
            releaseFirst = r
          })
        }
        return realPartial(uid, patch)
      },
    )

    fireEvent.click(screen.getByTestId('btn-set-midnight'))
    fireEvent.click(screen.getByTestId('btn-set-aurora'))
    fireEvent.click(screen.getByTestId('btn-set-emerald'))
    expect(screen.getByTestId('active-theme').textContent).toBe('emerald-forest')
    expect(callCount).toBe(1)

    await act(async () => {
      releaseFirst()
      await Promise.resolve()
    })

    await waitFor(() => {
      expect(callCount).toBe(2)
      expect(screen.getByTestId('server-theme').textContent).toBe('emerald-forest')
    })
    spy.mockRestore()

    // 2. Concurrent Theme + LanguageSwitcher update must NOT clobber UITheme
    fireEvent.click(screen.getByTestId('btn-set-aurora'))
    fireEvent.click(screen.getByLabelText(/语言|Language/i))
    fireEvent.click(screen.getByRole('option', { name: /English/i }))

    await waitFor(() => {
      expect(screen.getByTestId('server-theme').textContent).toBe('aurora-violet')
      expect(screen.getByTestId('server-culture').textContent).toBe('en-US')
    })

    // 3. Cross-tab storage event syncs theme reactively
    act(() => {
      window.dispatchEvent(
        new StorageEvent('storage', {
          key: getThemeStorageKey(adminLogin.User.Id),
          newValue: 'crimson-cinema',
        }),
      )
    })
    await waitFor(() => {
      expect(screen.getByTestId('active-theme').textContent).toBe('crimson-cinema')
    })

    // 4. Switching from admin -> guest while admin's partial sync is still in-flight MUST still sync guest's server UITheme (daylight-ivory)
    let releaseSlowAdmin!: () => void
    const slowSpy = vi
      .spyOn(api, 'updateUserConfigurationPartial')
      .mockImplementationOnce(
        () =>
          new Promise<void>((r) => {
            releaseSlowAdmin = r
          }),
      )

    fireEvent.click(screen.getByTestId('btn-set-midnight'))
    fireEvent.click(screen.getByTestId('btn-switch-guest'))

    await waitFor(() => {
      expect(screen.getByTestId('active-user').textContent).toBe('guest')
      expect(screen.getByTestId('active-theme').textContent).toBe('daylight-ivory')
      expect(document.documentElement.dataset.theme).toBe('daylight-ivory')
    })

    await act(async () => {
      releaseSlowAdmin()
      await Promise.resolve()
    })
    slowSpy.mockRestore()
  })

  it('renders all 7 theme cards in ProfilePage, saves cleanly, and handles sync errors gracefully', async () => {
    const qc = createQueryClient()
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/profile']}>
          <I18nProvider>
            <AuthProvider>
              <ThemeProvider>
                <ProfilePage />
              </ThemeProvider>
            </AuthProvider>
          </I18nProvider>
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(screen.getByTestId('profile-theme-card-amber-obsidian')).toBeTruthy()
    })

    for (const def of SUPPORTED_THEMES) {
      expect(screen.getByTestId(`profile-theme-card-${def.id}`)).toBeTruthy()
    }

    // Select emerald-forest via ProfilePage card
    fireEvent.click(screen.getByTestId('profile-theme-card-emerald-forest'))
    await waitFor(() => {
      expect(
        screen.getByTestId('profile-theme-card-emerald-forest').getAttribute('aria-checked'),
      ).toBe('true')
      expect(document.documentElement.dataset.theme).toBe('emerald-forest')
    })

    // Simulate backend sync failure -> local theme stays applied and error banner is shown
    const spy = vi
      .spyOn(api, 'updateUserConfigurationPartial')
      .mockRejectedValueOnce(new Error('network offline'))

    fireEvent.click(screen.getByTestId('profile-theme-card-crimson-cinema'))
    await waitFor(() => {
      expect(document.documentElement.dataset.theme).toBe('crimson-cinema')
      expect(screen.getByText(/network offline/)).toBeTruthy()
    })
    spy.mockRestore()
  })

  it('validates UITheme types and differentiates /Configuration replace vs /Configuration/Partial merge in Demo mockServer', async () => {
    const authRes = await api.authenticateByName('admin', '')
    saveAuth({
      accessToken: authRes.AccessToken,
      userId: authRes.User.Id,
      serverId: authRes.ServerId,
      userName: authRes.User.Name,
      isAdmin: Boolean(authRes.User.Policy?.IsAdministrator),
      deviceId: 'theme-test-dev',
    })
    const uid = authRes.User.Id

    // Invalid string & non-string UITheme values must reject with 400
    await expect(
      api.updateUserConfigurationPartial(uid, { UITheme: 'bad theme!!' }),
    ).rejects.toMatchObject({ status: 400 } satisfies Partial<ApiError>)
    await expect(
      api.updateUserConfigurationPartial(uid, { UITheme: 123 as unknown as string }),
    ).rejects.toMatchObject({ status: 400 } satisfies Partial<ApiError>)

    // Partial update merges cleanly without wiping SubtitleMode
    await api.updateUserConfigurationPartial(uid, { SubtitleMode: 'Always' })
    await api.updateUserConfigurationPartial(uid, { UITheme: '  OLED-Pure ' })
    const afterPartial = await api.getUser(uid)
    expect(afterPartial.Configuration?.UITheme).toBe('oled-pure')
    expect(afterPartial.Configuration?.SubtitleMode).toBe('Always')

    // Full /Configuration update replaces configuration (matching Go backend semantics)
    await api.updateUserConfiguration(uid, { SubtitleMode: 'Smart' })
    const afterFull = await api.getUser(uid)
    expect(afterFull.Configuration?.SubtitleMode).toBe('Smart')
    expect(afterFull.Configuration?.UITheme).toBeUndefined()
  })
})
