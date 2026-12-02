import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import Hls from 'hls.js'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import * as clientModule from '../../api/client'
import { api, saveAuth } from '../../api/client'
import type { UserDto } from '../../api/types'
import { AudioPlayerProvider } from '../../context/AudioPlayerContext'
import { AuthProvider } from '../../context/AuthContext'
import { setDemoModeOverride } from '../../demo/demoMode'
import { I18nProvider } from '../../i18n/I18nContext'
import { LiveTvPage } from '../LiveTvPage'
import { LiveTvTab } from '../admin/LiveTvTab'

const CHANNEL_TOTAL = 3000
const EPG_TOTAL = 3000

function buildLargeDataset(mappedFirstCount = 10) {
  const tunerChannels = Array.from({ length: CHANNEL_TOTAL }, (_, idx) => {
    const num = String(idx + 1)
    const id = `ch-${num}`
    return {
      Id: id,
      Name: idx === 2833 ? '广东体育 4K' : `测试直播频道 ${num}`,
      Number: num,
      ProviderChannelId: idx < mappedFirstCount ? `epg-${num}` : undefined,
    }
  })

  const providerChannels = Array.from({ length: EPG_TOTAL }, (_, idx) => {
    const num = String(idx + 1)
    return {
      Id: `epg-${num}`,
      Name: idx === 2998 ? '51zmt 广东体育超清' : `51zmt 节目源 ${num}`,
    }
  })

  const mappings = Array.from({ length: mappedFirstCount }, (_, idx) => {
    const num = String(idx + 1)
    return {
      TunerChannelId: `ch-${num}`,
      ProviderChannelId: `epg-${num}`,
    }
  })

  return { tunerChannels, providerChannels, mappings }
}

const ADMIN_USER: UserDto = {
  Id: 'user-admin',
  Name: 'admin',
  ServerId: 'srv-1',
  Policy: {
    IsAdministrator: true,
    EnableLiveTvAccess: true,
    EnableLiveTvManagement: true,
  },
}

function renderWithProviders(ui: React.ReactElement) {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
  return render(
    <I18nProvider initialLocale="zh-CN">
      <QueryClientProvider client={queryClient}>
        <AuthProvider>
          <AudioPlayerProvider>
            <MemoryRouter initialEntries={['/livetv']}>{ui}</MemoryRouter>
          </AudioPlayerProvider>
        </AuthProvider>
      </QueryClientProvider>
    </I18nProvider>,
  )
}

describe('LiveTV Channel & EPG Mapping Scale (3000 x 3000) & Combobox Interactions', () => {
  beforeEach(() => {
    localStorage.clear()
    sessionStorage.clear()
    setDemoModeOverride(false)
    saveAuth({
      accessToken: 'tok-mapping-scale',
      userId: 'user-admin',
      serverId: 'srv-1',
      userName: 'admin',
      isAdmin: true,
      deviceId: 'dev-mapping-scale',
    })
    vi.spyOn(api, 'getUser').mockResolvedValue(ADMIN_USER)
  })

  afterEach(() => {
    vi.restoreAllMocks()
    setDemoModeOverride(null)
    localStorage.clear()
    sessionStorage.clear()
  })

  it('LiveTvTab (Admin): 3,000 频道 × 3,000 EPG 下 DOM 行数 ≤ 25、候选项常数级，且支持搜索、分页、点选 EPG、自定义 ID、保存与清空', async () => {
    const dataset = buildLargeDataset(10)
    const savedCalls: Array<{
      ProviderId: string
      TunerChannelId: string
      ProviderChannelId: string
    }> = []

    vi.spyOn(api, 'getTunerHosts').mockResolvedValue([])
    vi.spyOn(api, 'getListingProviders').mockResolvedValue([
      { Id: 'epg-51zmt', Type: 'xmltv', Path: 'https://epg.51zmt.top:8000/e.xml' },
    ])
    vi.spyOn(api, 'getLiveTvChannels').mockResolvedValue({
      Items: dataset.tunerChannels.slice(0, 100),
      TotalRecordCount: CHANNEL_TOTAL,
    })

    vi.spyOn(clientModule, 'embyFetch').mockImplementation(
      async (path: string, init?: RequestInit) => {
        if (path.startsWith('/emby/LiveTv/ChannelMappingOptions')) {
          return {
            TunerChannels: dataset.tunerChannels.map((c) => ({ ...c })),
            ProviderChannels: dataset.providerChannels,
            Mappings: dataset.mappings.map((m) => ({ ...m })),
          }
        }
        if (path === '/emby/LiveTv/ChannelMappings' && init?.method === 'POST') {
          const payload = JSON.parse(String(init.body || '{}'))
          savedCalls.push(payload)
          const existingIdx = dataset.mappings.findIndex(
            (m) => m.TunerChannelId === payload.TunerChannelId,
          )
          if (payload.ProviderChannelId) {
            if (existingIdx >= 0) {
              dataset.mappings[existingIdx] = payload
            } else {
              dataset.mappings.push(payload)
            }
          } else if (existingIdx >= 0) {
            dataset.mappings.splice(existingIdx, 1)
          }
          const tc = dataset.tunerChannels.find((c) => c.Id === payload.TunerChannelId)
          if (tc) {
            tc.ProviderChannelId = payload.ProviderChannelId || undefined
          }
          return payload
        }
        return undefined
      },
    )

    const { container } = renderWithProviders(<LiveTvTab />)

    fireEvent.click(await screen.findByTestId('toggle-channel-mapping-btn'))
    await screen.findByTestId('channel-mapping-row-ch-1')

    // 1. 验证首屏 DOM 规模：挂载行数 === 25，全页 <option> 与 [role="option"] 节点均为常数级
    const mountedRows = container.querySelectorAll('[data-testid^="channel-mapping-row-"]')
    expect(mountedRows.length).toBe(25)
    expect(container.querySelectorAll('option').length).toBeLessThanOrEqual(5)
    expect(container.querySelectorAll('[role="option"]').length).toBe(0)
    expect(screen.getByTestId('channel-mapping-pagination')).toHaveTextContent(
      '第 1–25 条 / 共 3000 个频道（第 1 / 120 页）',
    )

    // 展开单行 EPG 候选列表：渲染的候选项节点仍 ≤ 200（60 条 + 1 条自动匹配）
    const firstInput = screen.getByTestId('channel-mapping-select-ch-1') as HTMLInputElement
    fireEvent.focus(firstInput)
    const openOptions = container.querySelectorAll('[role="option"]')
    expect(openOptions.length).toBeGreaterThan(1)
    expect(openOptions.length).toBeLessThanOrEqual(65)

    // 2. 清空已映射频道 ch-1 并保存
    fireEvent.click(screen.getByTestId('clear-channel-mapping-ch-1'))
    expect(firstInput.value).toBe('')
    fireEvent.click(screen.getByTestId('save-channel-mapping-ch-1'))
    await waitFor(() => {
      expect(savedCalls).toContainEqual({
        ProviderId: 'epg-51zmt',
        TunerChannelId: 'ch-1',
        ProviderChannelId: '',
      })
    })

    // 3. 分页切换（下一页 -> 第 26–50 条）
    fireEvent.click(screen.getByTestId('channel-mapping-next-page'))
    expect(await screen.findByTestId('channel-mapping-row-ch-26')).toBeInTheDocument()
    expect(screen.queryByTestId('channel-mapping-row-ch-1')).not.toBeInTheDocument()

    // 4. 状态筛选（已映射：剩余 9 条）
    fireEvent.click(screen.getByTestId('channel-mapping-filter-mapped'))
    expect(screen.getByTestId('channel-mapping-pagination')).toHaveTextContent('共 9 个频道')
    fireEvent.click(screen.getByTestId('channel-mapping-filter-all'))

    // 5. 搜索频道（按频道名或频道号 2834 定位「广东体育 4K」），搜索并点选第 2,999 个 EPG 候选后保存
    const searchInput = screen.getByTestId('channel-mapping-search-input')
    fireEvent.change(searchInput, { target: { value: '2834' } })
    expect(await screen.findByTestId('channel-mapping-row-ch-2834')).toHaveTextContent('广东体育 4K')

    const ch2834Input = screen.getByTestId('channel-mapping-select-ch-2834') as HTMLInputElement
    fireEvent.focus(ch2834Input)
    fireEvent.change(ch2834Input, { target: { value: '51zmt 广东体育超清' } })

    const dropdown2834 = await screen.findByTestId('channel-mapping-dropdown-ch-2834')
    fireEvent.click(within(dropdown2834).getByRole('option', { name: /epg-2999/ }))
    expect(ch2834Input.value).toBe('epg-2999')

    fireEvent.click(screen.getByTestId('save-channel-mapping-ch-2834'))
    await waitFor(() => {
      expect(savedCalls).toContainEqual({
        ProviderId: 'epg-51zmt',
        TunerChannelId: 'ch-2834',
        ProviderChannelId: 'epg-2999',
      })
    })

    // 6. 手动输入自定义 XMLTV 频道 ID 并保存
    fireEvent.change(ch2834Input, { target: { value: 'custom.gdty.4k' } })
    fireEvent.click(screen.getByTestId('save-channel-mapping-ch-2834'))
    await waitFor(() => {
      expect(savedCalls).toContainEqual({
        ProviderId: 'epg-51zmt',
        TunerChannelId: 'ch-2834',
        ProviderChannelId: 'custom.gdty.4k',
      })
    })
  })

  it('LiveTvPage (User): 3,000 频道 × 3,000 EPG 下 DOM 行数 ≤ 25、候选项常数级，且支持搜索、分页、选择、自定义 ID 与清空', async () => {
    const dataset = buildLargeDataset(5)

    vi.spyOn(Hls, 'isSupported').mockReturnValue(false)
    vi.spyOn(api, 'getLiveTvChannels').mockResolvedValue({
      Items: dataset.tunerChannels.slice(0, 50),
      TotalRecordCount: CHANNEL_TOTAL,
    })
    vi.spyOn(api, 'getLiveTvPrograms').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getLiveTvTimers').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getListingProviders').mockResolvedValue([
      { Id: 'prov-51zmt', Type: 'xmltv', Path: 'http://epg.local/51zmt.xml' },
    ])
    vi.spyOn(api, 'getChannelMappings').mockImplementation(async () => ({
      TunerChannels: dataset.tunerChannels,
      ProviderChannels: dataset.providerChannels,
      Mappings: dataset.mappings.map((m) => ({ ...m })),
    }))
    const setMappingSpy = vi
      .spyOn(api, 'setChannelMapping')
      .mockImplementation(async (mapping) => {
        const idx = dataset.mappings.findIndex((m) => m.TunerChannelId === mapping.TunerChannelId)
        if (mapping.ProviderChannelId) {
          if (idx >= 0) {
            dataset.mappings[idx] = {
              TunerChannelId: mapping.TunerChannelId,
              ProviderChannelId: mapping.ProviderChannelId,
            }
          } else {
            dataset.mappings.push({
              TunerChannelId: mapping.TunerChannelId,
              ProviderChannelId: mapping.ProviderChannelId,
            })
          }
        } else if (idx >= 0) {
          dataset.mappings.splice(idx, 1)
        }
        const tc = dataset.tunerChannels.find((c) => c.Id === mapping.TunerChannelId)
        if (tc) {
          tc.ProviderChannelId = mapping.ProviderChannelId || undefined
        }
        return {
          TunerChannelId: mapping.TunerChannelId,
          ProviderChannelId: mapping.ProviderChannelId,
        }
      })

    const { container } = renderWithProviders(<LiveTvPage />)

    fireEvent.click(await screen.findByRole('tab', { name: '频道映射' }))
    await screen.findByTestId('livetv-mapping-row-ch-1')

    // 1. 验证 DOM 节点边界
    expect(container.querySelectorAll('[data-testid^="livetv-mapping-row-"]').length).toBe(25)
    expect(container.querySelectorAll('option').length).toBeLessThanOrEqual(5)
    expect(container.querySelectorAll('[role="option"]').length).toBe(0)

    // 2. 清空 ch-1 已有映射并保存
    fireEvent.click(screen.getByTestId('livetv-clear-mapping-ch-1'))
    fireEvent.click(screen.getByTestId('livetv-save-mapping-ch-1'))
    await waitFor(() => {
      expect(setMappingSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          ProviderId: 'prov-51zmt',
          TunerChannelId: 'ch-1',
          ProviderChannelId: '',
        }),
      )
    })

    // 3. 分页与搜索定位 ch-2834，通过候选搜索点选 epg-2999 并保存
    fireEvent.click(screen.getByTestId('livetv-mapping-next-page'))
    expect(await screen.findByTestId('livetv-mapping-row-ch-26')).toBeInTheDocument()

    fireEvent.change(screen.getByTestId('livetv-mapping-search-input'), {
      target: { value: '广东体育' },
    })
    expect(await screen.findByTestId('livetv-mapping-row-ch-2834')).toBeInTheDocument()

    const ch2834Input = screen.getByTestId('livetv-mapping-select-ch-2834') as HTMLInputElement
    fireEvent.focus(ch2834Input)
    const openOpts = container.querySelectorAll('[role="option"]')
    expect(openOpts.length).toBeLessThanOrEqual(65)

    fireEvent.change(ch2834Input, { target: { value: 'epg-2999' } })
    const dropdown = await screen.findByTestId('livetv-mapping-dropdown-ch-2834')
    fireEvent.click(within(dropdown).getByRole('option', { name: /51zmt 广东体育超清/ }))
    expect(ch2834Input.value).toBe('epg-2999')

    fireEvent.click(screen.getByTestId('livetv-save-mapping-ch-2834'))
    await waitFor(() => {
      expect(setMappingSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          ProviderId: 'prov-51zmt',
          TunerChannelId: 'ch-2834',
          ProviderChannelId: 'epg-2999',
        }),
      )
    })
  })

  it('M-01: 非管理员但具备 EnableLiveTvManagement 权限的用户在 LiveTvPage 中不调用管理员专属 getListingProviders，直接通过 ChannelMappingOptions 返回的 ProviderId 加载并保存 EPG 映射', async () => {
    saveAuth({
      accessToken: 'tok-dvr-operator',
      userId: 'user-dvr-op',
      serverId: 'srv-1',
      userName: 'dvr_op',
      isAdmin: false,
      deviceId: 'dev-dvr-op',
    })
    vi.spyOn(api, 'getUser').mockResolvedValue({
      Id: 'user-dvr-op',
      Name: 'dvr_op',
      ServerId: 'srv-1',
      Policy: {
        IsAdministrator: false,
        EnableLiveTvAccess: true,
        EnableLiveTvManagement: true,
      },
    })
    vi.spyOn(Hls, 'isSupported').mockReturnValue(false)

    const getChannelsSpy = vi.spyOn(api, 'getLiveTvChannels').mockResolvedValue({
      Items: [{ Id: 'ch-cctv5', Name: 'CCTV-5 体育', Number: '5' }],
      TotalRecordCount: 1,
    })
    vi.spyOn(api, 'getLiveTvPrograms').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getLiveTvTimers').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getSeriesTimers').mockResolvedValue({ Items: [], TotalRecordCount: 0 })

    // 若误调管理员专属 ListingProviders 将直接抛出 403
    const listingProvSpy = vi
      .spyOn(api, 'getListingProviders')
      .mockRejectedValue(Object.assign(new Error('403 Forbidden'), { status: 403 }))

    const getMappingsSpy = vi.spyOn(api, 'getChannelMappings').mockResolvedValue({
      TunerChannels: [{ Id: 'ch-cctv5', Name: 'CCTV-5 体育', Number: '5' }],
      ProviderChannels: [{ Id: 'xmltv-cctv5', Name: 'CCTV5 高清 EPG' }],
      Mappings: [],
      ProviderId: 'epg-auto-default',
      ProviderName: 'epg-auto-default',
    })
    const setMappingSpy = vi.spyOn(api, 'setChannelMapping').mockResolvedValue({
      ProviderId: 'epg-auto-default',
      TunerChannelId: 'ch-cctv5',
      ProviderChannelId: 'xmltv-cctv5',
    })

    renderWithProviders(<LiveTvPage />)

    await waitFor(() => {
      expect(getChannelsSpy).toHaveBeenCalledWith(5000)
    })

    fireEvent.click(await screen.findByRole('tab', { name: '频道映射' }))
    await screen.findByTestId('livetv-mapping-row-ch-cctv5')

    expect(listingProvSpy).not.toHaveBeenCalled()
    expect(getMappingsSpy).toHaveBeenCalledWith('')

    const mapInput = screen.getByTestId('livetv-mapping-select-ch-cctv5') as HTMLInputElement
    fireEvent.focus(mapInput)
    const dropdown = await screen.findByTestId('livetv-mapping-dropdown-ch-cctv5')
    fireEvent.click(within(dropdown).getByRole('option', { name: /CCTV5 高清 EPG/ }))
    expect(mapInput.value).toBe('xmltv-cctv5')

    const saveBtn = screen.getByTestId('livetv-save-mapping-ch-cctv5')
    expect(saveBtn).not.toBeDisabled()
    fireEvent.click(saveBtn)

    await waitFor(() => {
      expect(setMappingSpy).toHaveBeenCalledWith({
        ProviderId: 'epg-auto-default',
        TunerChannelId: 'ch-cctv5',
        ProviderChannelId: 'xmltv-cctv5',
      })
    })
  })
})
