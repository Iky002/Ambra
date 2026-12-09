import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, saveAuth } from '../../../api/client'
import type { MediaRequestListResponse } from '../../../api/types'
import { setDemoModeOverride } from '../../../demo/demoMode'
import { resetDemoStore } from '../../../demo/mockServer'
import { RequestsTab } from '../RequestsTab'

function renderRequestsTab() {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
    },
  })
  return render(
    <MemoryRouter>
      <QueryClientProvider client={queryClient}>
        <RequestsTab />
      </QueryClientProvider>
    </MemoryRouter>,
  )
}

const ADMIN_REQUESTS_RESPONSE: MediaRequestListResponse = {
  requests: [
    {
      id: 'req-a',
      user_id: 'u-1',
      username: 'bob',
      media_type: 'movie',
      title: '沙丘2',
      year: 2024,
      note: '需要 4K',
      status: 'pending',
      created_at: 1730000000,
      updated_at: 1730000000,
    },
    {
      id: 'req-b',
      user_id: 'u-2',
      username: 'charlie',
      media_type: 'tv',
      title: '幕府将军',
      year: 2024,
      status: 'failed',
      dispatch_target: 'sonarr',
      dispatch_error: 'Sonarr API 401 Unauthorized',
      created_at: 1729990000,
      updated_at: 1729995000,
    },
  ],
  total: 2,
  summary: {
    pending: 1,
    approved: 0,
    processing: 2,
    available: 5,
    declined: 0,
    failed: 1,
    total: 9,
  },
}

describe('admin RequestsTab', () => {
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

  it('renders KPI cards, dispatch_target/dispatch_error, and triggers Sync Availability', async () => {
    vi.spyOn(api, 'getMediaRequests').mockResolvedValue(ADMIN_REQUESTS_RESPONSE)
    const syncSpy = vi.spyOn(api, 'syncAvailableMediaRequests').mockResolvedValue({ updated: 2 })

    renderRequestsTab()

    expect(await screen.findByText('沙丘2')).toBeInTheDocument()
    expect(within(screen.getByTestId('requests-kpi-pending')).getByText('1')).toBeInTheDocument()
    expect(within(screen.getByTestId('requests-kpi-processing')).getByText('2')).toBeInTheDocument()
    expect(within(screen.getByTestId('requests-kpi-available')).getByText('5')).toBeInTheDocument()
    expect(within(screen.getByTestId('requests-kpi-total')).getByText('9')).toBeInTheDocument()

    expect(screen.getByText('sonarr')).toBeInTheDocument()
    expect(screen.getByText('Sonarr API 401 Unauthorized')).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: /检测已入库|Sync Availability/i }))
    await waitFor(() => {
      expect(syncSpy).toHaveBeenCalledTimes(1)
    })
  })

  it('approves, declines with reason, marks available, and deletes requests', async () => {
    vi.spyOn(api, 'getMediaRequests').mockResolvedValue(ADMIN_REQUESTS_RESPONSE)
    const approveSpy = vi.spyOn(api, 'approveMediaRequest').mockResolvedValue({
      request: { ...ADMIN_REQUESTS_RESPONSE.requests[0], status: 'approved' },
    })
    const declineSpy = vi.spyOn(api, 'declineMediaRequest').mockResolvedValue({
      request: { ...ADMIN_REQUESTS_RESPONSE.requests[0], status: 'declined' },
    })
    const availSpy = vi.spyOn(api, 'markMediaRequestAvailable').mockResolvedValue({
      request: { ...ADMIN_REQUESTS_RESPONSE.requests[0], status: 'available' },
    })
    const deleteSpy = vi.spyOn(api, 'deleteMediaRequest').mockResolvedValue(undefined)

    renderRequestsTab()

    const cardA = await screen.findByTestId('admin-request-card-req-a')

    fireEvent.click(within(cardA).getByRole('button', { name: /批准|Approve/i }))
    await waitFor(() => {
      expect(approveSpy).toHaveBeenCalledWith('req-a')
    })

    fireEvent.click(within(cardA).getByRole('button', { name: /标记已入库|Mark Available/i }))
    await waitFor(() => {
      expect(availSpy).toHaveBeenCalledWith('req-a')
    })

    fireEvent.click(within(cardA).getByRole('button', { name: /拒绝|Decline/i }))
    const dialog = await screen.findByRole('dialog')
    fireEvent.change(within(dialog).getByLabelText(/拒绝原因|Reason/i), {
      target: { value: '暂无片源' },
    })
    fireEvent.click(within(dialog).getByRole('button', { name: /确认拒绝|Confirm Decline/i }))
    await waitFor(() => {
      expect(declineSpy).toHaveBeenCalledWith('req-a', '暂无片源')
    })

    fireEvent.click(within(cardA).getByRole('button', { name: /删除|Delete/i }))
    await waitFor(() => {
      expect(deleteSpy).toHaveBeenCalledWith('req-a')
    })
  })

  it('renders pagination controls when total > 50 and resets page on filter change', async () => {
    const getSpy = vi.spyOn(api, 'getMediaRequests').mockResolvedValue({
      ...ADMIN_REQUESTS_RESPONSE,
      total: 85,
    })

    renderRequestsTab()

    expect(await screen.findByTestId('requests-pagination')).toBeInTheDocument()
    const nextBtn = screen.getByTestId('requests-next-page') as HTMLButtonElement
    fireEvent.click(nextBtn)

    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledWith({ status: undefined, limit: 50, offset: 50 })
    })

    fireEvent.click(screen.getByRole('button', { name: /待审核|Pending/i }))
    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledWith({ status: 'pending', limit: 50, offset: 0 })
    })
  })

  it('enforces exact Go state-machine button parity across all 6 statuses', async () => {
    const allStatusesResponse: MediaRequestListResponse = {
      requests: [
        {
          id: 'req-pending',
          user_id: 'u-1',
          username: 'alice',
          media_type: 'movie',
          title: 'Pending Movie',
          status: 'pending',
          created_at: 1730000001,
          updated_at: 1730000001,
        },
        {
          id: 'req-approved',
          user_id: 'u-1',
          username: 'alice',
          media_type: 'movie',
          title: 'Approved Movie',
          status: 'approved',
          created_at: 1730000002,
          updated_at: 1730000002,
        },
        {
          id: 'req-processing',
          user_id: 'u-1',
          username: 'alice',
          media_type: 'movie',
          title: 'Processing Movie',
          status: 'processing',
          created_at: 1730000003,
          updated_at: 1730000003,
        },
        {
          id: 'req-failed',
          user_id: 'u-1',
          username: 'alice',
          media_type: 'movie',
          title: 'Failed Movie',
          status: 'failed',
          created_at: 1730000004,
          updated_at: 1730000004,
        },
        {
          id: 'req-declined',
          user_id: 'u-1',
          username: 'alice',
          media_type: 'movie',
          title: 'Declined Movie',
          status: 'declined',
          created_at: 1730000005,
          updated_at: 1730000005,
        },
        {
          id: 'req-available',
          user_id: 'u-1',
          username: 'alice',
          media_type: 'movie',
          title: 'Available Movie',
          status: 'available',
          created_at: 1730000006,
          updated_at: 1730000006,
        },
      ],
      total: 6,
      summary: {
        pending: 1,
        approved: 1,
        processing: 1,
        available: 1,
        declined: 1,
        failed: 1,
        total: 6,
      },
    }
    vi.spyOn(api, 'getMediaRequests').mockResolvedValue(allStatusesResponse)

    renderRequestsTab()

    await screen.findByTestId('admin-request-card-req-pending')

    const expected: Record<
      string,
      { approve: boolean; decline: boolean; markAvailable: boolean }
    > = {
      'req-pending': { approve: true, decline: true, markAvailable: true },
      'req-approved': { approve: false, decline: true, markAvailable: true },
      'req-processing': { approve: false, decline: false, markAvailable: true },
      'req-failed': { approve: true, decline: true, markAvailable: true },
      'req-declined': { approve: true, decline: false, markAvailable: false },
      'req-available': { approve: false, decline: false, markAvailable: false },
    }

    for (const [id, flags] of Object.entries(expected)) {
      const card = screen.getByTestId(`admin-request-card-${id}`)
      const approveBtn = within(card).queryByRole('button', { name: /批准|Approve/i })
      const declineBtn = within(card).queryByRole('button', { name: /拒绝|Decline/i })
      const availBtn = within(card).queryByRole('button', { name: /标记已入库|Mark Available/i })
      expect(Boolean(approveBtn), `${id} approve`).toBe(flags.approve)
      expect(Boolean(declineBtn), `${id} decline`).toBe(flags.decline)
      expect(Boolean(availBtn), `${id} markAvailable`).toBe(flags.markAvailable)
    }
  })
})
