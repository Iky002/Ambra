import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, saveAuth } from '../../../api/client'
import type { PluginInfo } from '../../../api/types'
import { setDemoModeOverride } from '../../../demo/demoMode'
import { resetDemoStore } from '../../../demo/mockServer'
import { MASKED_PLUGIN_SECRET, PluginsTab } from '../PluginsTab'

function renderWithQueryClient(ui: React.ReactElement) {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: {
        retry: false,
      },
    },
  })
  return {
    queryClient,
    ...render(<QueryClientProvider client={queryClient}>{ui}</QueryClientProvider>),
  }
}

async function loginDemoAdmin() {
  setDemoModeOverride(true)
  const auth = await api.authenticateByName('admin', 'admin123')
  saveAuth({
    accessToken: auth.AccessToken,
    userId: auth.User.Id,
    serverId: auth.ServerId,
    userName: auth.User.Name,
    isAdmin: Boolean(auth.User.Policy?.IsAdministrator),
    deviceId: 'dev-subtitle-test',
  })
  return auth
}

const SUBTITLE_PLUGINS: PluginInfo[] = [
  {
    Id: 'ambra.builtin.opensubtitles',
    Name: 'OpenSubtitles',
    Version: '1.0.0',
    Description: 'OpenSubtitles REST API v1 在线字幕源',
    Author: 'Ambra Team',
    BuiltIn: true,
    Enabled: false,
    Priority: 25,
    Kinds: ['subtitle'],
    Status: 'Disabled',
  },
  {
    Id: 'ambra.builtin.assrt',
    Name: 'Assrt 射手网(伪)',
    Version: '1.0.0',
    Description: '射手网(伪) 在线中文字幕源',
    Author: 'Ambra Team',
    BuiltIn: true,
    Enabled: false,
    Priority: 28,
    Kinds: ['subtitle'],
    Status: 'Disabled',
  },
  {
    Id: 'ambra.builtin.zimuku',
    Name: 'Zimuku 字幕库',
    Version: '1.0.0',
    Description: '字幕库镜像在线双语字幕源',
    Author: 'Ambra Team',
    BuiltIn: true,
    Enabled: false,
    Priority: 32,
    Kinds: ['subtitle'],
    Status: 'Disabled',
  },
  {
    Id: 'ambra.builtin.subhd',
    Name: 'SubHD 字幕站',
    Version: '1.0.0',
    Description: 'SubHD 镜像在线中文字幕源',
    Author: 'Ambra Team',
    BuiltIn: true,
    Enabled: false,
    Priority: 35,
    Kinds: ['subtitle'],
    Status: 'Disabled',
  },
]

describe('Built-in Online Subtitle Provider Plugins', () => {
  beforeEach(() => {
    localStorage.clear()
    sessionStorage.clear()
    resetDemoStore()
    setDemoModeOverride(false)
    saveAuth({
      accessToken: 'test-admin-token',
      userId: 'user-admin',
      serverId: 'srv-1',
      userName: 'admin',
      isAdmin: true,
      deviceId: 'dev-test',
    })
  })

  afterEach(() => {
    vi.restoreAllMocks()
    setDemoModeOverride(null)
    localStorage.clear()
    sessionStorage.clear()
  })

  it('Demo 模式暴露全部 4 个内置在线字幕插件并在 PluginsTab 中正确渲染为内置停用状态', async () => {
    await loginDemoAdmin()
    const demoPlugins = await api.getPlugins()

    const expected = [
      { Id: 'ambra.builtin.opensubtitles', Name: 'OpenSubtitles', Priority: 25 },
      { Id: 'ambra.builtin.assrt', Name: 'Assrt 射手网(伪)', Priority: 28 },
      { Id: 'ambra.builtin.zimuku', Name: 'Zimuku 字幕库', Priority: 32 },
      { Id: 'ambra.builtin.subhd', Name: 'SubHD 字幕站', Priority: 35 },
    ]

    for (const item of expected) {
      const found = demoPlugins.find((p) => p.Id === item.Id)
      expect(found).toMatchObject({
        Id: item.Id,
        Name: item.Name,
        Priority: item.Priority,
        BuiltIn: true,
        Enabled: false,
        Kinds: ['subtitle'],
        Status: 'Disabled',
      })
    }

    renderWithQueryClient(<PluginsTab />)

    for (const item of expected) {
      const heading = await screen.findByText(item.Name)
      const card = heading.closest('div.rounded-2xl') as HTMLElement
      expect(within(card).getByText(item.Id)).toBeInTheDocument()
      expect(within(card).getByText('已停用')).toBeInTheDocument()
      expect(within(card).getByText('内置')).toBeInTheDocument()
      expect(within(card).getByText('字幕扩展')).toBeInTheDocument()
      expect(within(card).queryByRole('button', { name: '卸载插件' })).not.toBeInTheDocument()
    }
  })

  it('OpenSubtitles 配置表单支持填写凭据、******** 脱敏保留、清除密钥与撤销清除，并保持 extraJson 干净', async () => {
    vi.spyOn(api, 'getPlugins').mockResolvedValue(SUBTITLE_PLUGINS)
    const getCfgSpy = vi.spyOn(api, 'getPluginConfiguration').mockResolvedValueOnce({
      enabled: false,
      priority: 25,
      api_key: '',
      username: '',
      password: '',
      base_url: 'https://api.opensubtitles.com/api/v1',
    })
    const updateSpy = vi.spyOn(api, 'updatePluginConfiguration').mockResolvedValue(undefined)

    renderWithQueryClient(<PluginsTab />)

    const osHeading = await screen.findByText('OpenSubtitles')
    const osCard = osHeading.closest('div.rounded-2xl') as HTMLElement
    fireEvent.click(within(osCard).getByRole('button', { name: '编辑配置' }))

    const apiKeyInput = (await screen.findByLabelText('API Key')) as HTMLInputElement
    const usernameInput = screen.getByLabelText('用户名（可选）') as HTMLInputElement
    const passwordInput = screen.getByLabelText('密码（可选）') as HTMLInputElement
    const baseUrlInput = screen.getByLabelText('API Base URL') as HTMLInputElement
    const extraTextarea = document.querySelector('textarea') as HTMLTextAreaElement

    expect(apiKeyInput.id).toBe('opensubtitles-api-key')
    expect(apiKeyInput.type).toBe('password')
    expect(usernameInput.id).toBe('opensubtitles-username')
    expect(passwordInput.id).toBe('opensubtitles-password')
    expect(passwordInput.type).toBe('password')
    expect(baseUrlInput.id).toBe('opensubtitles-base-url')
    expect(baseUrlInput.value).toBe('https://api.opensubtitles.com/api/v1')
    expect(extraTextarea.value).toBe('{}')

    fireEvent.click(screen.getByRole('switch', { name: /启用插件/ }))
    fireEvent.change(apiKeyInput, { target: { value: 'os-live-api-key-123' } })
    fireEvent.change(usernameInput, { target: { value: 'vip_user' } })
    fireEvent.change(passwordInput, { target: { value: 'vip_secret_pw' } })
    // 留空 base_url 验证自动回退默认地址
    fireEvent.change(baseUrlInput, { target: { value: '   ' } })

    fireEvent.click(screen.getByRole('button', { name: '保存配置' }))

    await waitFor(() => {
      expect(updateSpy).toHaveBeenCalledWith('ambra.builtin.opensubtitles', {
        enabled: true,
        Enabled: true,
        priority: 25,
        Priority: 25,
        api_key: 'os-live-api-key-123',
        username: 'vip_user',
        password: 'vip_secret_pw',
        base_url: 'https://api.opensubtitles.com/api/v1',
      })
    })

    // 第二次打开：后端返回脱敏 ********，未修改保存保留 ********
    updateSpy.mockClear()
    getCfgSpy.mockResolvedValueOnce({
      enabled: true,
      priority: 25,
      api_key: MASKED_PLUGIN_SECRET,
      username: 'vip_user',
      password: MASKED_PLUGIN_SECRET,
      base_url: 'https://api.opensubtitles.com/api/v1',
    })

    fireEvent.click(within(osCard).getByRole('button', { name: '编辑配置' }))
    const maskedKeyInput = (await screen.findByLabelText('API Key')) as HTMLInputElement
    const maskedPwInput = screen.getByLabelText('密码（可选）') as HTMLInputElement
    expect(maskedKeyInput.value).toBe('')
    expect(maskedPwInput.value).toBe('')
    expect(maskedKeyInput.placeholder).toContain('已配置密钥')
    expect((document.querySelector('textarea') as HTMLTextAreaElement).value).toBe('{}')

    fireEvent.click(screen.getByRole('button', { name: '保存配置' }))
    await waitFor(() => {
      expect(updateSpy).toHaveBeenCalledWith(
        'ambra.builtin.opensubtitles',
        expect.objectContaining({
          api_key: MASKED_PLUGIN_SECRET,
          username: 'vip_user',
          password: MASKED_PLUGIN_SECRET,
        }),
      )
    })

    // 第三次打开：测试点击清除密钥与撤销清除
    updateSpy.mockClear()
    getCfgSpy.mockResolvedValueOnce({
      enabled: true,
      priority: 25,
      api_key: MASKED_PLUGIN_SECRET,
      username: 'vip_user',
      password: MASKED_PLUGIN_SECRET,
      base_url: 'https://api.opensubtitles.com/api/v1',
    })

    fireEvent.click(within(osCard).getByRole('button', { name: '编辑配置' }))
    await screen.findByLabelText('API Key')

    // 清除 API Key 并清除密码，随后对密码点击「撤销清除」
    fireEvent.click(screen.getByTestId('opensubtitles-api-key-clear'))
    fireEvent.click(screen.getByTestId('opensubtitles-password-clear'))
    expect(screen.getByTestId('opensubtitles-password-undo-clear')).toBeInTheDocument()
    fireEvent.click(screen.getByTestId('opensubtitles-password-undo-clear'))

    fireEvent.click(screen.getByRole('button', { name: '保存配置' }))
    await waitFor(() => {
      expect(updateSpy).toHaveBeenCalledWith(
        'ambra.builtin.opensubtitles',
        expect.objectContaining({
          api_key: '',
          password: MASKED_PLUGIN_SECRET,
        }),
      )
    })
  })

  it('支持配置 Assrt、Zimuku 与 SubHD 镜像地址及可选 Token / Cookie，并剥离别名字段', async () => {
    vi.spyOn(api, 'getPlugins').mockResolvedValue(SUBTITLE_PLUGINS)
    const getCfgSpy = vi.spyOn(api, 'getPluginConfiguration')
    const updateSpy = vi.spyOn(api, 'updatePluginConfiguration').mockResolvedValue(undefined)

    renderWithQueryClient(<PluginsTab />)

    // 1. Assrt：兼容旧字段 ApiKey 加载，剥离 extraJson 中的 token/ApiKey，保存标准 payload.token
    getCfgSpy.mockResolvedValueOnce({
      enabled: false,
      priority: 28,
      ApiKey: MASKED_PLUGIN_SECRET,
      BaseURL: 'https://api.assrt.net/v1',
    })
    const assrtCard = (await screen.findByText('Assrt 射手网(伪)')).closest(
      'div.rounded-2xl',
    ) as HTMLElement
    fireEvent.click(within(assrtCard).getByRole('button', { name: '编辑配置' }))

    const assrtTokenInput = (await screen.findByLabelText('API Token')) as HTMLInputElement
    const assrtUrlInput = screen.getByLabelText('API Base URL') as HTMLInputElement
    expect(assrtTokenInput.id).toBe('assrt-token')
    expect(assrtTokenInput.value).toBe('')
    expect(assrtTokenInput.placeholder).toContain('已配置密钥')
    expect((document.querySelector('textarea') as HTMLTextAreaElement).value).toBe('{}')

    fireEvent.click(screen.getByRole('switch', { name: /启用插件/ }))
    fireEvent.change(assrtTokenInput, {
      target: { value: 'assrt_32_characters_minimum_token_xyz' },
    })
    fireEvent.change(assrtUrlInput, {
      target: { value: 'https://assrt-mirror.example.com/v1' },
    })
    fireEvent.click(screen.getByRole('button', { name: '保存配置' }))

    await waitFor(() => {
      expect(updateSpy).toHaveBeenCalledWith('ambra.builtin.assrt', {
        enabled: true,
        Enabled: true,
        priority: 28,
        Priority: 28,
        token: 'assrt_32_characters_minimum_token_xyz',
        base_url: 'https://assrt-mirror.example.com/v1',
      })
    })

    // 2. Zimuku：自定义镜像站 Base URL + 可选 Cookie
    updateSpy.mockClear()
    getCfgSpy.mockResolvedValueOnce({
      enabled: false,
      priority: 32,
      base_url: 'https://srtku.com',
      cookie: '',
    })
    const zimukuCard = screen.getByText('Zimuku 字幕库').closest('div.rounded-2xl') as HTMLElement
    fireEvent.click(within(zimukuCard).getByRole('button', { name: '编辑配置' }))

    const zimukuUrlInput = (await screen.findByLabelText('镜像站 / Base URL')) as HTMLInputElement
    const zimukuCookieInput = screen.getByLabelText('Cookie（可选）') as HTMLInputElement
    expect(zimukuUrlInput.id).toBe('zimuku-base-url')
    expect(zimukuCookieInput.id).toBe('zimuku-cookie')
    expect((document.querySelector('textarea') as HTMLTextAreaElement).value).toBe('{}')

    fireEvent.click(screen.getByRole('switch', { name: /启用插件/ }))
    fireEvent.change(zimukuUrlInput, { target: { value: 'https://zimuku.org' } })
    fireEvent.change(zimukuCookieInput, { target: { value: 'zmk_verify=passed123' } })
    fireEvent.click(screen.getByRole('button', { name: '保存配置' }))

    await waitFor(() => {
      expect(updateSpy).toHaveBeenCalledWith('ambra.builtin.zimuku', {
        enabled: true,
        Enabled: true,
        priority: 32,
        Priority: 32,
        base_url: 'https://zimuku.org',
        cookie: 'zmk_verify=passed123',
      })
    })

    // 3. SubHD：自定义镜像站 Base URL + 可选 API Token + 可选 Cookie
    updateSpy.mockClear()
    getCfgSpy.mockResolvedValueOnce({
      enabled: false,
      priority: 35,
      base_url: 'https://subhd.tv',
      token: '',
      cookie: '',
    })
    const subhdCard = screen.getByText('SubHD 字幕站').closest('div.rounded-2xl') as HTMLElement
    fireEvent.click(within(subhdCard).getByRole('button', { name: '编辑配置' }))

    const subhdUrlInput = (await screen.findByLabelText('镜像站 / Base URL')) as HTMLInputElement
    const subhdTokenInput = screen.getByLabelText('API Token（可选）') as HTMLInputElement
    const subhdCookieInput = screen.getByLabelText('Cookie（可选）') as HTMLInputElement
    expect(subhdUrlInput.id).toBe('subhd-base-url')
    expect(subhdTokenInput.id).toBe('subhd-token')
    expect(subhdCookieInput.id).toBe('subhd-cookie')

    fireEvent.click(screen.getByRole('switch', { name: /启用插件/ }))
    fireEvent.change(subhdUrlInput, { target: { value: 'https://subhdtw.com' } })
    fireEvent.change(subhdTokenInput, { target: { value: 'subhd-api-tok-01' } })
    fireEvent.change(subhdCookieInput, { target: { value: 'cf_clearance=subhd_ok' } })
    fireEvent.click(screen.getByRole('button', { name: '保存配置' }))

    await waitFor(() => {
      expect(updateSpy).toHaveBeenCalledWith('ambra.builtin.subhd', {
        enabled: true,
        Enabled: true,
        priority: 35,
        Priority: 35,
        base_url: 'https://subhdtw.com',
        token: 'subhd-api-tok-01',
        cookie: 'cf_clearance=subhd_ok',
      })
    })
  })

  it('Demo mockServer 完整闭环：字幕插件密钥脱敏、变更 Host 自动清空旧凭据、按优先级排序搜索并下载远端字幕', async () => {
    const auth = await loginDemoAdmin()

    // 1. 配置 SubHD 密钥与 Cookie，GET 返回 ********
    await api.updatePluginConfiguration('ambra.builtin.subhd', {
      enabled: true,
      Enabled: true,
      priority: 12,
      Priority: 12,
      base_url: 'https://subhd.tv',
      token: 'subhd-secret-token',
      cookie: 'subhd-secret-cookie',
    })
    const savedSubhd = await api.getPluginConfiguration('ambra.builtin.subhd')
    expect(savedSubhd.token).toBe(MASKED_PLUGIN_SECRET)
    expect(savedSubhd.cookie).toBe(MASKED_PLUGIN_SECRET)
    expect(savedSubhd.base_url).toBe('https://subhd.tv')

    // 2. 同域名提交 ******** 保留原密钥
    await api.updatePluginConfiguration('ambra.builtin.subhd', {
      enabled: true,
      Enabled: true,
      priority: 12,
      Priority: 12,
      base_url: 'https://subhd.tv/custom-path',
      token: MASKED_PLUGIN_SECRET,
      cookie: MASKED_PLUGIN_SECRET,
    })
    const keptSubhd = await api.getPluginConfiguration('ambra.builtin.subhd')
    expect(keptSubhd.token).toBe(MASKED_PLUGIN_SECRET)
    expect(keptSubhd.cookie).toBe(MASKED_PLUGIN_SECRET)

    // 3. 变更 base_url 的 Host 且未提供新密钥时自动清空旧密钥（防止向不可信镜像泄露凭据）
    await api.updatePluginConfiguration('ambra.builtin.subhd', {
      enabled: true,
      Enabled: true,
      priority: 12,
      Priority: 12,
      base_url: 'https://mirror-other.example.org',
      token: MASKED_PLUGIN_SECRET,
      cookie: MASKED_PLUGIN_SECRET,
    })
    const hostChangedSubhd = await api.getPluginConfiguration('ambra.builtin.subhd')
    expect(hostChangedSubhd.token).toBe('')
    expect(hostChangedSubhd.cookie).toBe('')

    // 4. 同时启用 Zimuku（优先级 18），验证远端字幕搜索优先按已启用插件及其优先级排序
    await api.updatePluginConfiguration('ambra.builtin.zimuku', {
      enabled: true,
      Enabled: true,
      priority: 18,
      Priority: 18,
      base_url: 'https://srtku.com',
      cookie: 'zimuku-session=abc',
    })

    const subs = await api.searchRemoteSubtitles('item-dune-2', 'chi')
    expect(subs).toHaveLength(2)
    expect(subs.map((s) => s.ProviderName)).toEqual(['SubHD 字幕站', 'Zimuku 字幕库'])

    // 5. 下载远端字幕并验证外挂字幕轨写入条目 PlaybackInfo
    const beforePb = await api.getPlaybackInfo('item-dune-2', auth.User.Id)
    const beforeSubCount = (beforePb.MediaSources[0].MediaStreams || []).filter(
      (s) => s.Type === 'Subtitle',
    ).length

    await api.downloadRemoteSubtitle('item-dune-2', subs[0].Id)

    const afterPb = await api.getPlaybackInfo('item-dune-2', auth.User.Id)
    const afterSubs = (afterPb.MediaSources[0].MediaStreams || []).filter(
      (s) => s.Type === 'Subtitle',
    )
    expect(afterSubs.length).toBe(beforeSubCount + 1)
    expect(afterSubs[afterSubs.length - 1].Title).toContain(subs[0].Id)
  })

  it('H-09: PluginsTab 在修改 base_url 域名或将 HTTPS 降级为 HTTP 时展示安全警告横幅、更新密钥占位提示，并在未重填时自动清空旧密钥', async () => {
    vi.spyOn(api, 'getPlugins').mockResolvedValue(SUBTITLE_PLUGINS)
    const getCfgSpy = vi.spyOn(api, 'getPluginConfiguration').mockResolvedValueOnce({
      enabled: true,
      priority: 35,
      base_url: 'https://subhd.tv',
      token: MASKED_PLUGIN_SECRET,
      cookie: MASKED_PLUGIN_SECRET,
    })
    const updateSpy = vi.spyOn(api, 'updatePluginConfiguration').mockResolvedValue(undefined)

    renderWithQueryClient(<PluginsTab />)

    const subhdCard = (await screen.findByText('SubHD 字幕站')).closest(
      'div.rounded-2xl',
    ) as HTMLElement
    fireEvent.click(within(subhdCard).getByRole('button', { name: '编辑配置' }))

    const urlInput = (await screen.findByLabelText('镜像站 / Base URL')) as HTMLInputElement
    const tokenInput = screen.getByLabelText('API Token（可选）') as HTMLInputElement
    const cookieInput = screen.getByLabelText('Cookie（可选）') as HTMLInputElement

    // 初始同源 HTTPS：无警告横幅，显示常规已配置占位符
    expect(screen.queryByTestId('plugin-baseurl-origin-warning')).not.toBeInTheDocument()
    expect(tokenInput.placeholder).toContain('已配置密钥')
    expect(cookieInput.placeholder).toContain('已配置密钥')

    // 1. 同域名仅修改路径：不触发警告
    fireEvent.change(urlInput, { target: { value: 'https://subhd.tv/v2' } })
    expect(screen.queryByTestId('plugin-baseurl-origin-warning')).not.toBeInTheDocument()
    expect(tokenInput.placeholder).toContain('已配置密钥')

    // 2. HTTPS -> HTTP 协议降级（同域名）：立即触发警告横幅并切换占位符
    fireEvent.change(urlInput, { target: { value: 'http://subhd.tv/v2' } })
    expect(screen.getByTestId('plugin-baseurl-origin-warning')).toHaveTextContent(
      /将 HTTPS 降级为 HTTP/,
    )
    expect(tokenInput.placeholder).toContain('域名或协议已变更')
    expect(cookieInput.placeholder).toContain('域名或协议已变更')

    // 3. 修改为第三方镜像域名，仅重填 cookie，token 留空 -> 保存时 token 清空为空串、cookie 使用新值
    fireEvent.change(urlInput, { target: { value: 'https://other-subhd.example.com' } })
    expect(screen.getByTestId('plugin-baseurl-origin-warning')).toBeInTheDocument()
    fireEvent.change(cookieInput, { target: { value: 'new_mirror_cookie=1' } })

    fireEvent.click(screen.getByRole('button', { name: '保存配置' }))
    await waitFor(() => {
      expect(updateSpy).toHaveBeenCalledWith('ambra.builtin.subhd', {
        enabled: true,
        Enabled: true,
        priority: 35,
        Priority: 35,
        base_url: 'https://other-subhd.example.com',
        token: '',
        cookie: 'new_mirror_cookie=1',
      })
    })

    // 4. 若原本是镜像域名，清空输入框回退默认官方域名（不同 Host）同样触发警告
    getCfgSpy.mockResolvedValueOnce({
      enabled: true,
      priority: 28,
      base_url: 'https://assrt-mirror.example.org/v1',
      token: MASKED_PLUGIN_SECRET,
    })
    const assrtCard = screen.getByText('Assrt 射手网(伪)').closest('div.rounded-2xl') as HTMLElement
    fireEvent.click(within(assrtCard).getByRole('button', { name: '编辑配置' }))
    const assrtUrlInput = (await screen.findByLabelText('API Base URL')) as HTMLInputElement
    expect(screen.queryByTestId('plugin-baseurl-origin-warning')).not.toBeInTheDocument()

    fireEvent.change(assrtUrlInput, { target: { value: '' } })
    expect(screen.getByTestId('plugin-baseurl-origin-warning')).toBeInTheDocument()
  })

  it('STRM 302 插件支持加载与保存 allowed_loopback_hosts（剥离 extraJson 且 Demo 模式闭环持久化）', async () => {
    const strmPlugin: PluginInfo = {
      Id: 'ambra.stream.strm302',
      Name: 'STRM 302 直链重定向',
      Version: '1.0.0',
      Description: 'STRM 302',
      Status: 'Active',
      Enabled: true,
      Priority: 20,
      BuiltIn: true,
    }
    vi.spyOn(api, 'getPlugins').mockResolvedValue([strmPlugin])
    vi.spyOn(api, 'getPluginConfiguration').mockResolvedValue({
      enabled: true,
      priority: 20,
      enable_302: true,
      allowed_loopback_hosts: ['127.0.0.1:5244', 'localhost:19798'],
    })
    const updateSpy = vi.spyOn(api, 'updatePluginConfiguration').mockResolvedValue(undefined)

    renderWithQueryClient(<PluginsTab />)

    const strmCard = (await screen.findByText('STRM 302 直链重定向')).closest(
      'div.rounded-2xl',
    ) as HTMLElement
    fireEvent.click(within(strmCard).getByRole('button', { name: '编辑配置' }))

    const hostsInput = (await screen.findByLabelText(
      /允许的本地云盘代理主机/,
    )) as HTMLTextAreaElement
    expect(hostsInput.id).toBe('strm-allowed-loopback-hosts')
    expect(hostsInput.value).toBe('127.0.0.1:5244\nlocalhost:19798')

    // extraJson 不应残留 allowed_loopback_hosts
    const textareas = Array.from(document.querySelectorAll('textarea'))
    const extraTextarea = textareas.find((el) => el.id !== 'strm-allowed-loopback-hosts')
    expect(extraTextarea?.value).toBe('{}')

    fireEvent.change(hostsInput, {
      target: { value: '127.0.0.1:5244, localhost:19798\n[::1]:5244' },
    })
    fireEvent.click(screen.getByRole('button', { name: '保存配置' }))

    await waitFor(() => {
      expect(updateSpy).toHaveBeenCalledWith(
        'ambra.stream.strm302',
        expect.objectContaining({
          enable_302: true,
          Enable302: true,
          allowed_loopback_hosts: ['127.0.0.1:5244', 'localhost:19798', '[::1]:5244'],
        }),
      )
    })

    // Demo mockServer 闭环校验：默认配置包含 allowed_loopback_hosts 且保存后保留
    vi.restoreAllMocks()
    await loginDemoAdmin()
    const initialDemoCfg = await api.getPluginConfiguration('ambra.stream.strm302')
    expect(initialDemoCfg.allowed_loopback_hosts).toEqual([])

    await api.updatePluginConfiguration('ambra.stream.strm302', {
      enabled: true,
      enable_302: true,
      allowed_loopback_hosts: ['127.0.0.1:5244'],
    })
    const savedDemoCfg = await api.getPluginConfiguration('ambra.stream.strm302')
    expect(savedDemoCfg.allowed_loopback_hosts).toEqual(['127.0.0.1:5244'])
  })

  it('内置刮削器插件 Douban / Bangumi / Fanart 默认关闭且支持密钥脱敏、清除与域名变更告警', async () => {
    await loginDemoAdmin()
    const demoPlugins = await api.getPlugins()

    const expectedScrapers = [
      { Id: 'ambra.builtin.douban', Priority: 35, Kinds: ['metadata', 'image'] },
      { Id: 'ambra.builtin.bangumi', Priority: 38, Kinds: ['metadata', 'image'] },
      { Id: 'ambra.builtin.fanart', Priority: 40, Kinds: ['image'] },
    ]
    for (const item of expectedScrapers) {
      const found = demoPlugins.find((p) => p.Id === item.Id)
      expect(found).toBeDefined()
      expect(found?.BuiltIn).toBe(true)
      expect(found?.Enabled).toBe(false)
      expect(found?.Priority).toBe(item.Priority)
      expect(found?.Kinds).toEqual(item.Kinds)
    }

    // 1. 测试 Bangumi 配置加载剥离 token/AccessToken/api_key 且域名变更触发密钥清空告警
    setDemoModeOverride(false)
    const bangumiPlugin: PluginInfo = {
      Id: 'ambra.builtin.bangumi',
      Name: 'Bangumi 番组计划',
      Version: '1.0.0',
      BuiltIn: true,
      Enabled: false,
      Priority: 38,
      Kinds: ['metadata', 'image'],
      Status: 'Disabled',
    }
    const doubanPlugin: PluginInfo = {
      Id: 'ambra.builtin.douban',
      Name: 'Douban 豆瓣刮削器',
      Version: '1.0.0',
      BuiltIn: true,
      Enabled: false,
      Priority: 35,
      Kinds: ['metadata', 'image'],
      Status: 'Disabled',
    }
    const fanartPlugin: PluginInfo = {
      Id: 'ambra.builtin.fanart',
      Name: 'Fanart.tv 艺术图源',
      Version: '1.0.0',
      BuiltIn: true,
      Enabled: false,
      Priority: 40,
      Kinds: ['image'],
      Status: 'Disabled',
    }

    vi.spyOn(api, 'getPlugins').mockResolvedValue([doubanPlugin, bangumiPlugin, fanartPlugin])
    vi.spyOn(api, 'getPluginConfiguration').mockImplementation(async (pluginId) => {
      if (pluginId === 'ambra.builtin.bangumi') {
        return {
          enabled: false,
          priority: 38,
          base_url: 'https://api.bgm.tv/v0',
          access_token: MASKED_PLUGIN_SECRET,
          token: 'legacy-tok',
          ApiKey: 'legacy-key',
        }
      }
      if (pluginId === 'ambra.builtin.fanart') {
        return {
          enabled: false,
          priority: 40,
          base_url: 'https://webservice.fanart.tv/v3',
          api_key: MASKED_PLUGIN_SECRET,
          client_key: MASKED_PLUGIN_SECRET,
        }
      }
      return {
        enabled: false,
        priority: 35,
        base_url: 'https://frodo.douban.com/api/v2',
        api_key: MASKED_PLUGIN_SECRET,
        cookie: '',
      }
    })
    const updateSpy = vi.spyOn(api, 'updatePluginConfiguration').mockResolvedValue(undefined)

    renderWithQueryClient(<PluginsTab />)
    await screen.findByText('Bangumi 番组计划')

    const bangumiCard = screen.getByText('ambra.builtin.bangumi').closest('div.rounded-2xl') as HTMLElement
    fireEvent.click(within(bangumiCard).getByRole('button', { name: '编辑配置' }))

    const bgmBaseInput = (await screen.findByLabelText(/API Base URL/)) as HTMLInputElement
    expect(bgmBaseInput.id).toBe('bangumi-base-url')
    expect(bgmBaseInput.value).toBe('https://api.bgm.tv/v0')

    // extraJson 不应残留 token / ApiKey
    const extraTextarea = document.querySelector('textarea') as HTMLTextAreaElement
    expect(extraTextarea.value).toBe('{}')

    // 修改 base_url 域名 -> 出现告警并清空未重填的 access_token
    fireEvent.change(bgmBaseInput, { target: { value: 'https://bgm-mirror.example.com/v0' } })
    expect(await screen.findByTestId('plugin-baseurl-origin-warning')).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: '保存配置' }))

    await waitFor(() => {
      expect(updateSpy).toHaveBeenCalledWith(
        'ambra.builtin.bangumi',
        expect.objectContaining({
          base_url: 'https://bgm-mirror.example.com/v0',
          access_token: '',
        }),
      )
    })

    // 2. 测试 Fanart.tv 清除 api_key 但保留 client_key
    const fanartCard = screen.getByText('ambra.builtin.fanart').closest('div.rounded-2xl') as HTMLElement
    fireEvent.click(within(fanartCard).getByRole('button', { name: '编辑配置' }))
    await screen.findByTestId('fanart-api-key-clear')
    fireEvent.click(screen.getByTestId('fanart-api-key-clear'))
    fireEvent.click(screen.getByRole('button', { name: '保存配置' }))

    await waitFor(() => {
      expect(updateSpy).toHaveBeenCalledWith(
        'ambra.builtin.fanart',
        expect.objectContaining({
          api_key: '',
          client_key: MASKED_PLUGIN_SECRET,
          base_url: 'https://webservice.fanart.tv/v3',
        }),
      )
    })
  })
})
