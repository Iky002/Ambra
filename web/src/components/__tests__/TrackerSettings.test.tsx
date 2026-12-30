import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, saveAuth } from '../../api/client'
import { setDemoModeOverride } from '../../demo/demoMode'
import { resetDemoStore } from '../../demo/mockServer'
import { I18nProvider } from '../../i18n/I18nContext'
import { PluginsTab } from '../../pages/admin/PluginsTab'
import { SimklSettings } from '../SimklSettings'
import { WeTrakrSettings } from '../WeTrakrSettings'

function renderApp(ui: React.ReactElement) {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
    },
  })
  return render(
    <QueryClientProvider client={queryClient}>
      <I18nProvider>{ui}</I18nProvider>
    </QueryClientProvider>,
  )
}

describe('Simkl & WeTrakr personal bindings and admin plugin controls', () => {
  beforeEach(() => {
    localStorage.clear()
    sessionStorage.clear()
    resetDemoStore()
    setDemoModeOverride(true)
    saveAuth({
      accessToken: 'demo-admin-token',
      userId: 'user-admin',
      serverId: 'srv-demo',
      userName: 'admin',
      isAdmin: true,
      deviceId: 'dev-demo',
    })
  })

  afterEach(() => {
    vi.restoreAllMocks()
    vi.useRealTimers()
    setDemoModeOverride(null)
    localStorage.clear()
    sessionStorage.clear()
  })

  it('Demo 模式展示 Simkl 与 WeTrakr 内置插件，管理员弹窗仅配置开关与优先级', async () => {
    const demoPlugins = await api.getPlugins()
    expect(demoPlugins.find((p) => p.Id === 'ambra.builtin.simkl')).toMatchObject({
      Id: 'ambra.builtin.simkl',
      Name: 'Simkl Scrobble & Sync',
      Enabled: false,
      Priority: 41,
      BuiltIn: true,
    })
    expect(demoPlugins.find((p) => p.Id === 'ambra.builtin.wetrakr')).toMatchObject({
      Id: 'ambra.builtin.wetrakr',
      Name: 'WeTrakr Scrobble & Sync',
      Enabled: false,
      Priority: 42,
      BuiltIn: true,
    })

    const updateSpy = vi.spyOn(api, 'updatePluginConfiguration')
    renderApp(<PluginsTab />)

    const simklHeading = await screen.findByText('Simkl Scrobble & Sync')
    const simklCard = simklHeading.closest('div.rounded-2xl') as HTMLElement
    fireEvent.click(within(simklCard).getByRole('button', { name: '编辑配置' }))

    expect(await screen.findByText(/个人中心 → Simkl 账号/)).toBeInTheDocument()
    expect(document.querySelector('textarea')).toBeNull()

    fireEvent.click(screen.getByRole('switch', { name: /启用插件/ }))
    fireEvent.click(screen.getByRole('button', { name: '保存配置' }))

    await waitFor(() => {
      expect(updateSpy).toHaveBeenCalledWith('ambra.builtin.simkl', {
        Enabled: true,
        enabled: true,
        Priority: 41,
        priority: 41,
      })
    })
  })

  it('SimklSettings 支持手动保存、解除绑定与设备码授权流程', async () => {
    await api.updatePluginConfiguration('ambra.builtin.simkl', { enabled: true, priority: 41 })

    renderApp(<SimklSettings userId="user-admin" />)
    const clientInput = await screen.findByLabelText('Client ID')
    const secretInput = screen.getByLabelText(/Client Secret/)
    const tokenInput = screen.getByLabelText('Access Token')

    fireEvent.change(clientInput, { target: { value: 'simkl-app-id' } })
    fireEvent.change(secretInput, { target: { value: 'simkl-app-secret' } })
    fireEvent.change(tokenInput, { target: { value: 'simkl-manual-token' } })
    fireEvent.click(screen.getByRole('button', { name: '保存绑定与偏好' }))

    expect(await screen.findByText('Simkl 绑定与同步偏好已保存')).toBeInTheDocument()
    expect(screen.getByText('已配置绑定')).toBeInTheDocument()

    // Disconnect
    fireEvent.click(screen.getByRole('button', { name: '解除绑定' }))
    expect(await screen.findByText('已解除你的 Simkl 绑定')).toBeInTheDocument()

    // Device Code flow -> start & poll to authorized
    vi.spyOn(api, 'startSimklDeviceAuth').mockResolvedValue({
      UserCode: 'SMKL-9876',
      VerificationUrl: 'https://simkl.com/pin',
      VerificationUrlComplete: 'https://simkl.com/pin?code=SMKL-9876',
      ExpiresIn: 600,
      Interval: 5,
    })
    const pollSpy = vi.spyOn(api, 'pollSimklDeviceToken').mockResolvedValue({ Status: 'authorized' })
    vi.spyOn(api, 'getUserSimkl').mockResolvedValue({
      Enabled: true,
      Configured: true,
      ClientId: 'simkl-app-id',
      ClientSecretConfigured: true,
      AccessTokenConfigured: true,
      RefreshTokenConfigured: true,
      ScrobblePlayback: true,
      SyncWatched: true,
    })

    fireEvent.change(screen.getByLabelText('Client ID'), { target: { value: 'simkl-app-id' } })
    fireEvent.click(screen.getByRole('button', { name: '设备码授权' }))

    expect(await screen.findByText('SMKL-9876')).toBeInTheDocument()
    const verifyLink = screen.getByRole('link', { name: '打开 Simkl 授权页面' })
    expect(verifyLink).toHaveAttribute('href', 'https://simkl.com/pin?code=SMKL-9876')

    await waitFor(
      () => {
        expect(pollSpy).toHaveBeenCalled()
        expect(screen.getByText(/Simkl 设备码授权成功/)).toBeInTheDocument()
      },
      { timeout: 7000 },
    )
    expect(await screen.findByText('自动续期')).toBeInTheDocument()
  }, 10000)

  it('WeTrakrSettings 支持管理员未启用提示、手动保存与设备码授权', async () => {
    const first = renderApp(<WeTrakrSettings userId="user-admin" />)
    expect(await screen.findByText(/管理员尚未启用 WeTrakr/)).toBeInTheDocument()
    first.unmount()

    // Enable WeTrakr and render cleanly
    await api.updatePluginConfiguration('ambra.builtin.wetrakr', { enabled: true, priority: 42 })
    renderApp(<WeTrakrSettings userId="user-admin" />)

    const clientInput = await screen.findByLabelText('Client ID')
    await waitFor(() => expect(clientInput).not.toBeDisabled())
    const tokenInput = screen.getByLabelText('Access Token')

    fireEvent.change(clientInput, { target: { value: 'wt-client-id' } })
    fireEvent.change(tokenInput, { target: { value: 'wt-manual-token' } })
    fireEvent.click(screen.getByRole('button', { name: '保存绑定与偏好' }))

    expect(await screen.findByText('WeTrakr 绑定与同步偏好已保存')).toBeInTheDocument()

    // Start WeTrakr device code flow using mockServer
    fireEvent.click(screen.getByRole('button', { name: '设备码授权' }))
    expect(await screen.findByText('WTRK-DEMO')).toBeInTheDocument()
    const link = screen.getByRole('link', { name: '打开 WeTrakr 授权页面' })
    expect(link).toHaveAttribute('href', 'https://wetrakr.com/activate?code=WTRK-DEMO')
  })
})
