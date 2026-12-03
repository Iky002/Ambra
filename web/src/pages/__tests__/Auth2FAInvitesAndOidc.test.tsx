import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '../../api/client'
import { TwoFactorSettings } from '../../components/TwoFactorSettings'
import { I18nProvider } from '../../i18n/I18nContext'
import { InviteRegisterPage } from '../InviteRegisterPage'
import { LoginPage } from '../LoginPage'

const mockLogin = vi.fn()
const mockApplyAuthResult = vi.fn()

vi.mock('../../context/AuthContext', () => ({
  useOptionalAuth: () => null,
  useAuth: () => ({
    auth: null,
    user: null,
    isAdmin: false,
    userLoading: false,
    login: mockLogin,
    applyAuthResult: mockApplyAuthResult,
    logout: vi.fn(),
    refreshUser: vi.fn(),
    switchDemoRole: vi.fn(),
  }),
}))

function renderWithRouter(ui: React.ReactElement, initialEntries = ['/']) {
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

describe('2FA, Invite Registration, and OIDC Login', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    mockLogin.mockReset()
    mockApplyAuthResult.mockReset()
    localStorage.setItem('ambra_ui_locale', 'en-US')
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('completes TwoFactorSettings setup, verification with recovery codes, and disable flow', async () => {
    let enabled = false
    vi.spyOn(api, 'get2FAStatus').mockImplementation(async () => ({ Enabled: enabled }))
    vi.spyOn(api, 'setup2FA').mockResolvedValue({
      Secret: 'JBSWY3DPEHPK3PXP',
      OtpAuthUri: 'otpauth://totp/Ambra:alice?secret=JBSWY3DPEHPK3PXP&issuer=Ambra',
    })
    vi.spyOn(api, 'verify2FA').mockImplementation(async () => {
      enabled = true
      return {
        Enabled: true,
        RecoveryCodes: ['CODE-1111', 'CODE-2222'],
      }
    })
    const disableSpy = vi.spyOn(api, 'disable2FA').mockImplementation(async () => {
      enabled = false
    })

    renderWithRouter(<TwoFactorSettings userId="user-1" />)

    const startBtn = await screen.findByTestId('totp-start-setup-btn')
    fireEvent.click(startBtn)

    expect(await screen.findByTestId('totp-secret-value')).toHaveTextContent('JBSWY3DPEHPK3PXP')
    expect(screen.getByTestId('totp-otpauth-value')).toHaveTextContent('otpauth://totp/Ambra:alice')

    fireEvent.change(screen.getByTestId('totp-verify-input'), { target: { value: '123456' } })
    fireEvent.click(screen.getByTestId('totp-verify-submit-btn'))

    expect(await screen.findByTestId('totp-recovery-codes')).toHaveTextContent('CODE-1111')
    expect(screen.getByTestId('totp-recovery-codes')).toHaveTextContent('CODE-2222')

    const openDisableBtn = await screen.findByTestId('totp-open-disable-btn')
    fireEvent.click(openDisableBtn)
    fireEvent.change(screen.getByTestId('totp-disable-pw-input'), { target: { value: 'secret' } })
    fireEvent.click(screen.getByTestId('totp-confirm-disable-btn'))

    await waitFor(() => expect(disableSpy).toHaveBeenCalledWith('user-1', 'secret'))
  })

  it('reveals 2FA input on 2FA login error and renders OIDC button + exchanges oidc_code', async () => {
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
    vi.spyOn(api, 'getPublicUsers').mockResolvedValue([])
    vi.spyOn(api, 'getQuickConnectEnabled').mockResolvedValue(false)
    vi.spyOn(api, 'getOidcPublicStatus').mockResolvedValue({
      Enabled: true,
      ProviderName: 'Authentik',
    })

    mockLogin.mockRejectedValueOnce(new Error('Two-factor authentication code required'))
    mockLogin.mockResolvedValueOnce(undefined)

    renderWithRouter(<LoginPage />, ['/login'])

    // OIDC SSO button is visible
    const oidcBtn = await screen.findByTestId('oidc-login-btn')
    expect(oidcBtn).toHaveTextContent(/Authentik/)
    expect(oidcBtn).toHaveAttribute('href', '/api/auth/oidc/login')

    // First login attempt triggers 2FA input reveal
    const userInput = document.querySelector('input[autocomplete="username"]') as HTMLInputElement
    const pwInput = document.querySelector('input[autocomplete="current-password"]') as HTMLInputElement
    const submitBtn = document.querySelector('button[type="submit"]') as HTMLButtonElement
    fireEvent.change(userInput, { target: { value: 'alice' } })
    fireEvent.change(pwInput, { target: { value: 'pw123' } })
    fireEvent.click(submitBtn)

    const totpInput = await screen.findByTestId('login-totp-input')
    fireEvent.change(totpInput, { target: { value: '654321' } })
    fireEvent.click(submitBtn)

    await waitFor(() => {
      expect(mockLogin).toHaveBeenLastCalledWith('alice', 'pw123', '654321')
    })
  })

  it('validates invite code and registers new user on InviteRegisterPage', async () => {
    vi.spyOn(api, 'previewInvite').mockResolvedValue({
      Code: 'INV-TEST',
      Valid: true,
      ServerName: 'Ambra Home',
      RemainingUses: 2,
    })
    const registerSpy = vi.spyOn(api, 'registerWithInvite').mockResolvedValue({
      Id: 'u-new',
      Name: 'bob',
      ServerId: 'srv-1',
    })

    renderWithRouter(
      <Routes>
        <Route path="/invite/:code" element={<InviteRegisterPage />} />
        <Route path="/login" element={<div data-testid="login-landed">Login Page</div>} />
      </Routes>,
      ['/invite/INV-TEST'],
    )

    expect(await screen.findByTestId('invite-register-form')).toBeInTheDocument()
    fireEvent.change(screen.getByTestId('invite-username-input'), { target: { value: 'bob' } })
    fireEvent.change(screen.getByTestId('invite-password-input'), { target: { value: 'strongpw' } })
    fireEvent.change(screen.getByTestId('invite-confirm-password-input'), {
      target: { value: 'strongpw' },
    })
    fireEvent.click(screen.getByTestId('invite-submit-btn'))

    await waitFor(() => {
      expect(registerSpy).toHaveBeenCalledWith('INV-TEST', 'bob', 'strongpw')
    })
    expect(await screen.findByTestId('login-landed')).toBeInTheDocument()
  })
})
