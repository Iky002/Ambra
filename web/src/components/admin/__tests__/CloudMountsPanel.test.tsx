import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '../../../api/client'
import type { CloudMountConfig } from '../../../api/types'
import { I18nProvider } from '../../../i18n/I18nContext'
import { CloudMountsPanel } from '../CloudMountsPanel'

function renderPanel() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  return render(
    <QueryClientProvider client={qc}>
      <I18nProvider>
        <CloudMountsPanel />
      </I18nProvider>
    </QueryClientProvider>,
  )
}

describe('CloudMountsPanel', () => {
  const initialMount: CloudMountConfig = {
    Id: 'mount-1',
    Name: 'Alist 4K',
    Provider: 'alist',
    BaseURL: 'https://alist.local',
    Username: 'admin',
    HasPassword: true,
    HasToken: true,
    RemotePath: '/Movies',
    LocalStrmDir: '/media/strm/movies',
    Enabled: false,
    AutoSyncIntervalMin: 60,
    LastSyncAt: '2026-01-01T10:00:00.000Z',
    LastSyncStatus: 'ok',
    LastSyncCreated: 5,
    LastSyncUpdated: 1,
    LastSyncRemoved: 0,
  }

  beforeEach(() => {
    vi.restoreAllMocks()
    localStorage.setItem('ambra_web_locale', 'en-US')
  })

  afterEach(() => {
    cleanup()
    localStorage.clear()
  })

  it('lists mounts with masked credentials and triggers one-click sync', async () => {
    vi.spyOn(api, 'getCloudMounts').mockResolvedValue([initialMount])
    const syncSpy = vi.spyOn(api, 'syncCloudMount').mockResolvedValue({
      MountId: 'mount-1',
      Created: 3,
      Updated: 2,
      Removed: 1,
      Status: 'ok',
    })

    renderPanel()

    await waitFor(() => {
      expect(screen.getByTestId('cloud-mount-card-mount-1')).toBeTruthy()
    })
    expect(screen.getByText('Alist 4K')).toBeTruthy()
    expect(screen.getByText(/••••••••/)).toBeTruthy()
    expect(screen.getByText('+5 / ~1 / -0')).toBeTruthy()

    fireEvent.click(screen.getByTestId('cloud-mount-sync-mount-1'))
    await waitFor(() => {
      expect(syncSpy).toHaveBeenCalledWith('mount-1')
    })
    expect(await screen.findByText(/3.*2.*1/)).toBeTruthy()
  })

  it('creates a new disabled mount and browses remote folders', async () => {
    vi.spyOn(api, 'getCloudMounts').mockResolvedValue([])
    const browseSpy = vi.spyOn(api, 'browseCloudMount').mockResolvedValue([
      { Name: 'Movies', Path: '/Movies', IsDir: true },
      { Name: 'readme.txt', Path: '/readme.txt', IsDir: false },
    ])
    const saveSpy = vi.spyOn(api, 'saveCloudMount').mockResolvedValue({
      ...initialMount,
      Id: 'mount-new',
      Name: 'My WebDAV',
      Provider: 'webdav',
    })

    renderPanel()

    await waitFor(() => {
      expect(screen.getByTestId('cloud-mounts-empty')).toBeTruthy()
    })

    fireEvent.click(screen.getByTestId('cloud-mounts-add-btn'))

    fireEvent.change(document.getElementById('cloud-mount-name') as HTMLInputElement, {
      target: { value: 'My WebDAV' },
    })
    fireEvent.change(document.getElementById('cloud-mount-url') as HTMLInputElement, {
      target: { value: 'https://dav.example.com' },
    })
    fireEvent.change(document.getElementById('cloud-mount-local-dir') as HTMLInputElement, {
      target: { value: '/data/strm/dav' },
    })

    fireEvent.click(screen.getByTestId('cloud-mount-browse-btn'))
    await waitFor(() => {
      expect(browseSpy).toHaveBeenCalled()
    })
    expect(await screen.findByText('Movies')).toBeTruthy()

    fireEvent.click(screen.getByTestId('cloud-mount-use-path-btn'))
    fireEvent.click(screen.getByTestId('cloud-mount-save-btn'))

    await waitFor(() => {
      expect(saveSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          Name: 'My WebDAV',
          Provider: 'webdav',
          BaseURL: 'https://dav.example.com',
          LocalStrmDir: '/data/strm/dav',
          Enabled: false,
        }),
      )
    })
  })

  it('deletes a mount after confirmation', async () => {
    vi.spyOn(api, 'getCloudMounts').mockResolvedValue([initialMount])
    const deleteSpy = vi.spyOn(api, 'deleteCloudMount').mockResolvedValue(undefined)

    renderPanel()

    await waitFor(() => {
      expect(screen.getByTestId('cloud-mount-delete-mount-1')).toBeTruthy()
    })

    fireEvent.click(screen.getByTestId('cloud-mount-delete-mount-1'))
    fireEvent.click(await screen.findByTestId('cloud-mount-confirm-delete-btn'))

    await waitFor(() => {
      expect(deleteSpy).toHaveBeenCalledWith('mount-1')
    })
  })
})
