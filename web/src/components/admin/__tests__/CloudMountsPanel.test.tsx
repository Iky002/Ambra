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
    id: 'mount-1',
    name: 'Alist 4K',
    provider: 'alist',
    base_url: 'https://alist.local',
    username: 'admin',
    password: '********',
    token: '********',
    remote_path: '/Movies',
    local_strm_dir: '/media/strm/movies',
    enabled: false,
    allow_private_lan: true,
    delete_orphans: true,
    last_sync_at: '2026-01-01T10:00:00.000Z',
    last_sync_stats: {
      created: 5,
      updated: 1,
      removed: 0,
      skipped: 0,
      errors: 0,
    },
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
      created: 3,
      updated: 2,
      removed: 1,
      skipped: 0,
      errors: 0,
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

  it('creates a new disabled mount and browses remote folders using snake_case payloads', async () => {
    vi.spyOn(api, 'getCloudMounts').mockResolvedValue([])
    const browseSpy = vi.spyOn(api, 'browseCloudMount').mockResolvedValue([
      { name: 'Movies', path: '/Movies', is_dir: true, size: 0 },
      { name: 'readme.txt', path: '/readme.txt', is_dir: false, size: 128 },
    ])
    const saveSpy = vi.spyOn(api, 'saveCloudMount').mockResolvedValue({
      ...initialMount,
      id: 'mount-new',
      name: 'My WebDAV',
      provider: 'webdav',
    })

    renderPanel()

    await waitFor(() => {
      expect(screen.getByTestId('cloud-mounts-empty')).toBeTruthy()
    })

    fireEvent.click(screen.getByTestId('cloud-mounts-add-btn'))
    expect(document.getElementById('cloud-mount-interval')).toBeNull()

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
      expect(browseSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          provider: 'webdav',
          base_url: 'https://dav.example.com',
          path: '/',
        }),
      )
    })
    expect(await screen.findByText('Movies')).toBeTruthy()

    fireEvent.click(screen.getByTestId('cloud-mount-use-path-btn'))
    fireEvent.click(screen.getByTestId('cloud-mount-save-btn'))

    await waitFor(() => {
      expect(saveSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          name: 'My WebDAV',
          provider: 'webdav',
          base_url: 'https://dav.example.com',
          remote_path: '/',
          local_strm_dir: '/data/strm/dav',
          enabled: false,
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

  it('preserves advanced sync options on edit and sends clear_password / clear_token when checked', async () => {
    const advancedMount: CloudMountConfig = {
      ...initialMount,
      stream_url_prefix: 'https://cdn.example.com/strm',
      allow_private_lan: false,
      delete_orphans: false,
      extensions: ['.mkv', '.mp4'],
    }
    vi.spyOn(api, 'getCloudMounts').mockResolvedValue([advancedMount])
    const saveSpy = vi.spyOn(api, 'saveCloudMount').mockResolvedValue(advancedMount)

    renderPanel()

    await waitFor(() => {
      expect(screen.getByTestId('cloud-mount-edit-mount-1')).toBeTruthy()
    })
    fireEvent.click(screen.getByTestId('cloud-mount-edit-mount-1'))

    const prefixInput = document.getElementById('cloud-mount-stream-url-prefix') as HTMLInputElement
    const extInput = document.getElementById('cloud-mount-extensions') as HTMLInputElement
    expect(prefixInput.value).toBe('https://cdn.example.com/strm')
    expect(extInput.value).toBe('.mkv, .mp4')

    fireEvent.click(screen.getByTestId('cloud-mount-clear-password'))
    fireEvent.click(screen.getByTestId('cloud-mount-clear-token'))
    fireEvent.click(screen.getByTestId('cloud-mount-save-btn'))

    await waitFor(() => {
      expect(saveSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          id: 'mount-1',
          stream_url_prefix: 'https://cdn.example.com/strm',
          allow_private_lan: false,
          delete_orphans: false,
          extensions: ['.mkv', '.mp4'],
          clear_password: true,
          clear_token: true,
        }),
      )
    })
  })

  it('demo mockServer honors clear_password/clear_token and preserves omitted sync options', async () => {
    const { setDemoModeOverride } = await import('../../../demo/demoMode')
    const { resetDemoStore } = await import('../../../demo/mockServer')
    const { saveAuth, clearAuth } = await import('../../../api/client')
    setDemoModeOverride(true)
    resetDemoStore()
    try {
      const auth = await api.authenticateByName('admin', '')
      saveAuth({
        accessToken: auth.AccessToken,
        userId: auth.User.Id,
        serverId: auth.ServerId,
        userName: auth.User.Name,
        isAdmin: true,
        deviceId: 'dev-cloud-mount-test',
      })

      const created = await api.saveCloudMount({
        name: 'Demo Mount',
        provider: 'alist',
        enabled: true,
        base_url: 'https://alist.demo.local',
        remote_path: '/Movies',
        local_strm_dir: '/strm/demo',
        password: 'secret-pw',
        token: 'secret-tok',
        stream_url_prefix: 'https://cdn.demo.local',
        allow_private_lan: false,
        delete_orphans: false,
        extensions: ['.mkv', '.mp4'],
      })
      expect(created.password).toBe('********')
      expect(created.token).toBe('********')

      // Partial update omitting sync options preserves them, while clear_password & clear_token clear secrets
      const updated = await api.saveCloudMount({
        id: created.id,
        name: 'Demo Mount Updated',
        provider: 'alist',
        enabled: true,
        base_url: 'https://alist.demo.local',
        remote_path: '/Movies',
        local_strm_dir: '/strm/demo',
        clear_password: true,
        clear_token: true,
      })
      expect(updated.password).toBeUndefined()
      expect(updated.token).toBeUndefined()
      expect(updated.stream_url_prefix).toBe('https://cdn.demo.local')
      expect(updated.allow_private_lan).toBe(false)
      expect(updated.delete_orphans).toBe(false)
      expect(updated.extensions).toEqual(['.mkv', '.mp4'])

      // Explicit empty extensions array resets custom extensions back to defaults
      const resetExt = await api.saveCloudMount({
        id: created.id,
        name: 'Demo Mount Reset',
        provider: 'alist',
        enabled: true,
        base_url: 'https://alist.demo.local',
        remote_path: '/Movies',
        local_strm_dir: '/strm/demo',
        username: '',
        extensions: [],
      })
      expect(resetExt.extensions).toBeUndefined()
      expect(resetExt.username).toBe('')
    } finally {
      clearAuth()
      setDemoModeOverride(null)
    }
  })
})
