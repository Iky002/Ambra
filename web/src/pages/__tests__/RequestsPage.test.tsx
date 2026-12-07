import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, saveAuth } from '../../api/client'
import type { MediaRequestListResponse } from '../../api/types'
import { setDemoModeOverride } from '../../demo/demoMode'
import { resetDemoStore } from '../../demo/mockServer'
import { RequestsPage } from '../RequestsPage'

function renderRequestsPage() {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
    },
  })
  return render(
    <MemoryRouter>
      <QueryClientProvider client={queryClient}>
        <RequestsPage />
      </QueryClientProvider>
    </MemoryRouter>,
  )
}

const MOCK_RESPONSE: MediaRequestListResponse = {
  requests: [
    {
      id: 'req-1',
      user_id: 'user-1',
      username: 'alice',
      media_type: 'movie',
      title: '沙丘2',
      original_title: 'Dune: Part Two',
      year: 2024,
      tmdb_id: '693134',
      note: '4K HDR',
      status: 'pending',
      created_at: 1730000000,
      updated_at: 1730000000,
    },
    {
      id: 'req-2',
      user_id: 'user-1',
      username: 'alice',
      media_type: 'movie',
      title: '星际穿越',
      year: 2014,
      status: 'available',
      available_item_id: 'item-interstellar',
      created_at: 1729900000,
      updated_at: 1729950000,
    },
  ],
  total: 2,
  summary: {
    pending: 1,
    approved: 0,
    processing: 0,
    available: 1,
    declined: 0,
    failed: 0,
    total: 2,
  },
}

describe('RequestsPage', () => {
  beforeEach(() => {
    localStorage.clear()
    sessionStorage.clear()
    resetDemoStore()
    setDemoModeOverride(false)
    saveAuth({
      accessToken: 'test-token',
      userId: 'user-1',
      serverId: 'srv-1',
      userName: 'alice',
      isAdmin: false,
      deviceId: 'dev-1',
    })
  })

  afterEach(() => {
    vi.restoreAllMocks()
    setDemoModeOverride(null)
    localStorage.clear()
    sessionStorage.clear()
  })

  it('lists own requests, links available items to /item/:id, filters by status, and cancels pending request', async () => {
    const getSpy = vi.spyOn(api, 'getMediaRequests').mockResolvedValue(MOCK_RESPONSE)
    const delSpy = vi.spyOn(api, 'deleteMediaRequest').mockResolvedValue(undefined)

    renderRequestsPage()

    expect(await screen.findByText('沙丘2')).toBeInTheDocument()
    expect(screen.getByText('星际穿越')).toBeInTheDocument()

    expect(getSpy).toHaveBeenCalledWith({ mine: true, status: undefined, limit: 50, offset: 0 })

    const watchLink = screen.getByRole('link', { name: /前往观看|View in Library/i })
    expect(watchLink).toHaveAttribute('href', '/item/item-interstellar')

    const cancelBtn = screen.getByRole('button', { name: /取消请求|Cancel Request/i })
    fireEvent.click(cancelBtn)
    await waitFor(() => {
      expect(delSpy).toHaveBeenCalledWith('req-1')
    })

    const pendingPill = screen.getByRole('button', { name: /待审核|Pending/i })
    fireEvent.click(pendingPill)
    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledWith({ mine: true, status: 'pending', limit: 50, offset: 0 })
    })
  })

  it('renders pagination controls when total > 50 and resets page on filter change', async () => {
    const getSpy = vi.spyOn(api, 'getMediaRequests').mockResolvedValue({
      ...MOCK_RESPONSE,
      total: 120,
    })

    renderRequestsPage()

    expect(await screen.findByTestId('requests-pagination')).toBeInTheDocument()
    const prevBtn = screen.getByTestId('requests-prev-page') as HTMLButtonElement
    const nextBtn = screen.getByTestId('requests-next-page') as HTMLButtonElement
    expect(prevBtn.disabled).toBe(true)
    expect(nextBtn.disabled).toBe(false)

    fireEvent.click(nextBtn)
    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledWith({ mine: true, status: undefined, limit: 50, offset: 50 })
    })

    // Changing status filter resets offset back to 0
    fireEvent.click(screen.getByRole('button', { name: /待审核|Pending/i }))
    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledWith({ mine: true, status: 'pending', limit: 50, offset: 0 })
    })
  })

  it('opens New Request modal and submits via api.createMediaRequest', async () => {
    vi.spyOn(api, 'getMediaRequests').mockResolvedValue(MOCK_RESPONSE)
    const createSpy = vi.spyOn(api, 'createMediaRequest').mockResolvedValue({
      request: {
        id: 'req-new',
        user_id: 'user-1',
        username: 'alice',
        media_type: 'tv',
        title: '人生切割术',
        year: 2022,
        tmdb_id: '95396',
        note: '双语字幕',
        status: 'pending',
        created_at: 1730001000,
        updated_at: 1730001000,
      },
    })

    renderRequestsPage()

    await screen.findByText('沙丘2')
    fireEvent.click(screen.getByRole('button', { name: /手动求片|New Request/i }))

    const dialog = await screen.findByRole('dialog')
    fireEvent.click(screen.getByRole('button', { name: /剧集|TV Series/i }))
    fireEvent.change(screen.getByLabelText(/片名|Title/i), { target: { value: '人生切割术' } })
    fireEvent.change(screen.getByLabelText(/年份|Year/i), { target: { value: '2022' } })
    fireEvent.change(screen.getByLabelText(/TMDB ID/i), { target: { value: '95396' } })
    fireEvent.change(screen.getByLabelText(/备注|Note/i), { target: { value: '双语字幕' } })

    const submitBtn = dialog.querySelector('button[type="submit"]') as HTMLButtonElement
    fireEvent.click(submitBtn)

    await waitFor(() => {
      expect(createSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          media_type: 'tv',
          title: '人生切割术',
          year: 2022,
          tmdb_id: '95396',
          note: '双语字幕',
        }),
      )
    })
  })

  it('works seamlessly with Demo mockServer endpoints (Requests, Discover, Cast, Books)', async () => {
    setDemoModeOverride(true)
    saveAuth({
      accessToken: 'demo-admin-token',
      userId: 'user-demo-admin',
      serverId: 'srv-demo',
      userName: 'admin',
      isAdmin: true,
      deviceId: 'dev-demo',
    })

    const reqs = await api.getMediaRequests({ mine: true })
    expect(reqs.requests.length).toBeGreaterThan(0)

    const discover = await api.discoverMedia({ source: 'tmdb' })
    expect(discover.entries.length).toBeGreaterThan(0)
    expect(discover.entries.some((e) => e.in_library)).toBe(true)

    const devices = await api.getCastDevices()
    expect(devices.length).toBeGreaterThan(0)

    const manifest = await api.getBookManifest('book-demo-1')
    expect(manifest.format).toBe('epub')
    expect(manifest.chapters.length).toBeGreaterThan(0)
  })
})
