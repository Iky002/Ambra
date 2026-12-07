import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, saveAuth } from '../../../api/client'
import type { MarketplaceCatalogResponse, MarketplaceRepository, PluginInfo } from '../../../api/types'
import { setDemoModeOverride } from '../../../demo/demoMode'
import { resetDemoStore } from '../../../demo/mockServer'
import { PluginsTab } from '../PluginsTab'

function renderPluginsTab() {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
    },
  })
  return render(
    <QueryClientProvider client={queryClient}>
      <PluginsTab />
    </QueryClientProvider>,
  )
}

const PLUGINS_WITH_ARR: PluginInfo[] = [
  {
    Id: 'arr',
    Name: 'Arr Automation',
    Version: '1.0.0',
    Description: 'Sonarr / Radarr / qBittorrent automation',
    Author: 'Ambra Team',
    BuiltIn: true,
    Enabled: false,
    Priority: 50,
    Kinds: ['notifier'],
    Status: 'Disabled',
  },
]

const MOCK_REPOS: MarketplaceRepository[] = [
  {
    id: 'repo-1',
    name: 'Ambra Official',
    url: 'https://plugins.ambra.dev/catalog.json',
    enabled: true,
  },
]

const MOCK_CATALOG: MarketplaceCatalogResponse = {
  repositories: MOCK_REPOS,
  plugins: [
    {
      id: 'ambra.wasm.anilist',
      name: 'AniList Metadata Scraper',
      version: '1.2.0',
      description: 'Fetch AniList metadata safely inside WASM sandbox.',
      author: 'Ambra Community',
      runtime: 'wasm',
      kinds: ['metadata', 'image'],
      permissions: ['net:https://graphql.anilist.co', 'storage:plugin-config'],
      download_url: 'https://plugins.ambra.dev/wasm/anilist-1.2.0.wasm',
      sha256: 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855',
      repository_id: 'repo-1',
      installed: false,
      update_available: false,
    },
  ],
}

describe('PluginsTab Marketplace & Arr Tests', () => {
  beforeEach(() => {
    localStorage.clear()
    sessionStorage.clear()
    resetDemoStore()
    setDemoModeOverride(false)
    saveAuth({
      accessToken: 'admin-token',
      userId: 'user-admin',
      serverId: 'srv-1',
      userName: 'admin',
      isAdmin: true,
      deviceId: 'dev-admin',
    })
  })

  afterEach(() => {
    vi.restoreAllMocks()
    setDemoModeOverride(null)
    localStorage.clear()
    sessionStorage.clear()
  })

  it('renders Test Sonarr / Radarr / qBittorrent buttons for built-in arr plugin and shows feedback', async () => {
    vi.spyOn(api, 'getPlugins').mockResolvedValue(PLUGINS_WITH_ARR)
    const testSpy = vi
      .spyOn(api, 'testArrConnection')
      .mockResolvedValueOnce({ ok: true, version: '4.0.9' })
      .mockResolvedValueOnce({ ok: false, error: 'Connection refused' })

    renderPluginsTab()

    await screen.findByText('Arr Automation')

    fireEvent.click(screen.getByRole('button', { name: /测试 Sonarr|Test Sonarr/i }))
    await waitFor(() => {
      expect(testSpy).toHaveBeenCalledWith('sonarr')
    })
    const versionMatches = await screen.findAllByText(/v4\.0\.9/)
    expect(versionMatches.length).toBeGreaterThan(0)

    fireEvent.click(screen.getByRole('button', { name: /测试 Radarr|Test Radarr/i }))
    await waitFor(() => {
      expect(testSpy).toHaveBeenCalledWith('radarr')
    })
    expect(await screen.findByText(/Connection refused/)).toBeInTheDocument()
  })

  it('switches to Marketplace, manages repositories, and requires sha256 + permissions checkbox before installing', async () => {
    vi.spyOn(api, 'getPlugins').mockResolvedValue(PLUGINS_WITH_ARR)
    vi.spyOn(api, 'getMarketplaceRepositories').mockResolvedValue(MOCK_REPOS)
    vi.spyOn(api, 'getMarketplaceCatalog').mockResolvedValue(MOCK_CATALOG)
    const addRepoSpy = vi.spyOn(api, 'addMarketplaceRepository').mockResolvedValue({
      repository: { id: 'repo-2', name: 'Extra', url: 'https://extra.dev/index.json', enabled: true },
    })
    const installSpy = vi.spyOn(api, 'installMarketplacePlugin').mockResolvedValue({
      status: 'installed',
      plugin: { ...MOCK_CATALOG.plugins[0], installed: true },
    })

    renderPluginsTab()
    await screen.findByText('Arr Automation')

    fireEvent.click(screen.getByRole('button', { name: /插件市场|Plugin Marketplace/i }))

    const card = await screen.findByTestId('marketplace-plugin-card-ambra.wasm.anilist')
    expect(within(card).getByText('WASM')).toBeInTheDocument()
    expect(within(card).getByText('AniList Metadata Scraper')).toBeInTheDocument()

    // Add a repository
    fireEvent.change(screen.getByPlaceholderText(/仓库名称|Repository name/i), {
      target: { value: 'Extra' },
    })
    fireEvent.change(screen.getByPlaceholderText(/catalog\.json/i), {
      target: { value: 'https://extra.dev/index.json' },
    })
    fireEvent.click(screen.getByRole('button', { name: /添加仓库|Add Repository/i }))
    await waitFor(() => {
      expect(addRepoSpy).toHaveBeenCalledWith('Extra', 'https://extra.dev/index.json')
    })

    // Click Install -> Security confirmation modal
    fireEvent.click(within(card).getByRole('button', { name: /安装|Install/i }))

    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByTestId('marketplace-install-sha256')).toHaveTextContent(
      'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855',
    )
    expect(within(dialog).getByTestId('marketplace-install-permissions')).toHaveTextContent(
      'net:https://graphql.anilist.co',
    )

    const confirmBtn = within(dialog).getByRole('button', { name: /确认安装|Confirm Install/i })
    expect(confirmBtn).toBeDisabled()

    const checkbox = within(dialog).getByRole('checkbox')
    fireEvent.click(checkbox)
    expect(confirmBtn).not.toBeDisabled()

    fireEvent.click(confirmBtn)
    await waitFor(() => {
      expect(installSpy).toHaveBeenCalledWith({
        plugin_id: 'ambra.wasm.anilist',
        repository_id: 'repo-1',
        accept_permissions: true,
      })
    })
  })
})
