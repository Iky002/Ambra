import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, saveAuth } from '../../api/client'
import type { CastDevice, CastPlaybackStatus } from '../../api/types'
import { AuthProvider } from '../../context/AuthContext'
import { I18nProvider } from '../../i18n/I18nContext'
import { CastButton } from '../CastButton'

const MOCK_DEVICE: CastDevice = {
  id: 'dlna-tv-1',
  name: 'Living Room TV',
  manufacturer: 'Sony',
  model: 'Bravia',
  host: '192.168.1.50',
  description_url: 'http://192.168.1.50:49152/description.xml',
  av_transport_url: 'http://192.168.1.50:49152/AVTransport',
  last_seen: 1700000000,
}

const MOCK_STATUS: CastPlaybackStatus = {
  device_id: 'dlna-tv-1',
  state: 'PLAYING',
  position_seconds: 120,
  duration_seconds: 3600,
}

function seedCastUser(isAdmin: boolean) {
  saveAuth({
    accessToken: isAdmin ? 'admin-tok' : 'member-tok',
    userId: isAdmin ? 'u-admin' : 'u-member',
    serverId: 'srv-1',
    userName: isAdmin ? 'admin' : 'member',
    isAdmin,
    deviceId: 'dev-cast-1',
  })
  vi.spyOn(api, 'getUser').mockResolvedValue({
    Id: isAdmin ? 'u-admin' : 'u-member',
    Name: isAdmin ? 'admin' : 'member',
    ServerId: 'srv-1',
    Policy: { IsAdministrator: isAdmin },
  })
}

describe('CastButton', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    localStorage.clear()
    localStorage.setItem('ambra_web_locale', 'en-US')
  })

  afterEach(() => {
    cleanup()
    localStorage.clear()
    delete (window as unknown as { chrome?: unknown }).chrome
  })

  it('lists DLNA devices, scans LAN, adds manual URL (admin), casts item, and sends remote controls', async () => {
    seedCastUser(true)
    const getDevicesSpy = vi.spyOn(api, 'getCastDevices').mockResolvedValue([MOCK_DEVICE])
    const discoverSpy = vi.spyOn(api, 'discoverCastDevices').mockResolvedValue([
      MOCK_DEVICE,
      {
        ...MOCK_DEVICE,
        id: 'dlna-speaker-2',
        name: 'Bedroom Speaker',
        host: '192.168.1.60',
      },
    ])
    const addManualSpy = vi.spyOn(api, 'addManualCastDevice').mockResolvedValue({
      device: {
        ...MOCK_DEVICE,
        id: 'dlna-manual-3',
        name: 'Manual TV',
        manual: true,
      },
    })
    const playSpy = vi.spyOn(api, 'castPlayItem').mockResolvedValue({
      status: 'ok',
      device_id: 'dlna-tv-1',
      item_id: 'movie-42',
    })
    const statusSpy = vi.spyOn(api, 'getCastDeviceStatus').mockResolvedValue(MOCK_STATUS)
    const controlSpy = vi.spyOn(api, 'castControl').mockResolvedValue({ status: 'ok' })

    render(
      <I18nProvider initialLocale="en-US">
        <AuthProvider>
          <CastButton itemId="movie-42" itemName="Interstellar" currentPositionTicks={600_000_000} />
        </AuthProvider>
      </I18nProvider>,
    )

    fireEvent.click(screen.getByTestId('cast-button'))
    await waitFor(() => {
      expect(getDevicesSpy).toHaveBeenCalledTimes(1)
      expect(screen.getByTestId('cast-device-dlna-tv-1')).toBeTruthy()
      expect(screen.getByTestId('cast-manual-toggle')).toBeTruthy()
    })

    // Scan LAN
    fireEvent.click(screen.getByTestId('cast-scan-btn'))
    await waitFor(() => {
      expect(discoverSpy).toHaveBeenCalledTimes(1)
      expect(screen.getByTestId('cast-device-dlna-speaker-2')).toBeTruthy()
    })

    // Add manual URL (admin)
    fireEvent.click(screen.getByTestId('cast-manual-toggle'))
    fireEvent.change(screen.getByTestId('cast-manual-url-input'), {
      target: { value: 'http://192.168.1.99:49152/desc.xml' },
    })
    fireEvent.click(screen.getByTestId('cast-manual-submit'))
    await waitFor(() => {
      expect(addManualSpy).toHaveBeenCalledWith('http://192.168.1.99:49152/desc.xml')
      expect(screen.getByTestId('cast-device-dlna-manual-3')).toBeTruthy()
    })

    // Cast item to device
    fireEvent.click(screen.getByTestId('cast-device-dlna-tv-1'))
    await waitFor(() => {
      expect(playSpy).toHaveBeenCalledWith('dlna-tv-1', 'movie-42', 600_000_000)
      expect(screen.getByTestId('cast-remote-strip')).toBeTruthy()
      expect(statusSpy).toHaveBeenCalledWith('dlna-tv-1')
    })

    // Remote controls: pause, seek +15s, volume, stop
    fireEvent.click(screen.getByTestId('cast-ctrl-pause'))
    await waitFor(() => {
      expect(controlSpy).toHaveBeenCalledWith({
        device_id: 'dlna-tv-1',
        command: 'pause',
      })
    })

    fireEvent.click(screen.getByTestId('cast-seek-forward'))
    await waitFor(() => {
      expect(controlSpy).toHaveBeenCalledWith({
        device_id: 'dlna-tv-1',
        command: 'seek',
        position_seconds: 135,
      })
    })

    fireEvent.change(screen.getByTestId('cast-volume-slider'), { target: { value: '50' } })
    await waitFor(() => {
      expect(controlSpy).toHaveBeenCalledWith({
        device_id: 'dlna-tv-1',
        command: 'volume',
        volume: 50,
      })
    })

    fireEvent.click(screen.getByTestId('cast-ctrl-stop'))
    await waitFor(() => {
      expect(controlSpy).toHaveBeenCalledWith({
        device_id: 'dlna-tv-1',
        command: 'stop',
      })
      expect(screen.queryByTestId('cast-remote-strip')).toBeNull()
    })
  })

  it('hides Add Manual URL form and manual device delete button for non-admin users', async () => {
    seedCastUser(false)
    vi.spyOn(api, 'getCastDevices').mockResolvedValue([
      {
        ...MOCK_DEVICE,
        id: 'dlna-manual-1',
        name: 'Manual TV',
        manual: true,
      },
    ])

    render(
      <I18nProvider initialLocale="en-US">
        <AuthProvider>
          <CastButton itemId="movie-42" itemName="Interstellar" />
        </AuthProvider>
      </I18nProvider>,
    )

    fireEvent.click(screen.getByTestId('cast-button'))
    await waitFor(() => {
      expect(screen.getByTestId('cast-device-dlna-manual-1')).toBeTruthy()
    })

    expect(screen.queryByTestId('cast-manual-toggle')).toBeNull()
    expect(screen.queryByLabelText(/Remove device/i)).toBeNull()
  })

  it('detects Safari AirPlay webkitShowPlaybackTargetPicker and invokes it', async () => {
    seedCastUser(false)
    vi.spyOn(api, 'getCastDevices').mockResolvedValue([])
    const videoEl = document.createElement('video')
    const pickerSpy = vi.fn()
    ;(videoEl as unknown as { webkitShowPlaybackTargetPicker: () => void }).webkitShowPlaybackTargetPicker =
      pickerSpy

    render(
      <I18nProvider initialLocale="en-US">
        <AuthProvider>
          <CastButton itemId="movie-1" videoElement={videoEl} />
        </AuthProvider>
      </I18nProvider>,
    )

    fireEvent.click(screen.getByTestId('cast-button'))
    await waitFor(() => {
      expect(screen.getByTestId('cast-airplay-btn')).toBeTruthy()
    })

    fireEvent.click(screen.getByTestId('cast-airplay-btn'))
    expect(pickerSpy).toHaveBeenCalledTimes(1)
  })

  it('hides Chromecast section when Cast SDK is absent and renders/invokes requestSession when available', async () => {
    seedCastUser(false)
    vi.spyOn(api, 'getCastDevices').mockResolvedValue([])

    const { rerender } = render(
      <I18nProvider initialLocale="en-US">
        <AuthProvider>
          <CastButton itemId="movie-1" />
        </AuthProvider>
      </I18nProvider>,
    )

    fireEvent.click(screen.getByTestId('cast-button'))
    await waitFor(() => {
      expect(screen.getByTestId('cast-popover')).toBeTruthy()
    })

    // Without Cast SDK loaded, Chromecast button should not be rendered
    expect(screen.queryByTestId('cast-chromecast-btn')).toBeNull()

    const requestSession = vi.fn()
    ;(window as unknown as { chrome: { cast: { isAvailable: boolean; requestSession: typeof requestSession } } }).chrome = {
      cast: { isAvailable: true, requestSession },
    }

    rerender(
      <I18nProvider initialLocale="en-US">
        <AuthProvider>
          <CastButton itemId="movie-1" itemName="Test" />
        </AuthProvider>
      </I18nProvider>,
    )

    expect(screen.getByTestId('cast-chromecast-btn')).toBeTruthy()
    fireEvent.click(screen.getByTestId('cast-chromecast-btn'))
    expect(requestSession).toHaveBeenCalledTimes(1)
  })

  it('preserves activeItemName across itemId changes and clears activeDevice when status polling fails with 404', async () => {
    seedCastUser(false)
    const secondDevice: CastDevice = {
      ...MOCK_DEVICE,
      id: 'dlna-tv-2',
      name: 'Bedroom TV',
      host: '192.168.1.51',
    }
    vi.spyOn(api, 'getCastDevices').mockResolvedValue([MOCK_DEVICE, secondDevice])
    vi.spyOn(api, 'castPlayItem').mockResolvedValue({
      status: 'ok',
      device_id: 'dlna-tv-1',
      item_id: 'track-1',
    })
    const statusSpy = vi
      .spyOn(api, 'getCastDeviceStatus')
      .mockImplementation(async (deviceId) => {
        if (deviceId === 'dlna-tv-2') {
          throw Object.assign(new Error('Device not found'), { status: 404 })
        }
        return MOCK_STATUS
      })

    const { rerender } = render(
      <I18nProvider initialLocale="en-US">
        <AuthProvider>
          <CastButton itemId="track-1" itemName="First Track" />
        </AuthProvider>
      </I18nProvider>,
    )

    fireEvent.click(screen.getByTestId('cast-button'))
    await waitFor(() => {
      expect(screen.getByTestId('cast-device-dlna-tv-1')).toBeTruthy()
    })

    fireEvent.click(screen.getByTestId('cast-device-dlna-tv-1'))
    await waitFor(() => {
      expect(screen.getByTestId('cast-remote-strip')).toBeTruthy()
      expect(screen.getByTestId('cast-active-item-name').textContent).toBe('First Track')
    })

    // Changing itemId/itemName while mounted should still display what is actually casting
    rerender(
      <I18nProvider initialLocale="en-US">
        <AuthProvider>
          <CastButton itemId="track-2" itemName="Second Track" />
        </AuthProvider>
      </I18nProvider>,
    )
    expect(screen.getByTestId('cast-active-item-name').textContent).toBe('First Track')

    // Casting to a device whose status endpoint returns 404 clears activeDevice cleanly
    fireEvent.click(screen.getByTestId('cast-device-dlna-tv-2'))
    await waitFor(() => {
      expect(statusSpy).toHaveBeenCalledWith('dlna-tv-2')
      expect(screen.queryByTestId('cast-remote-strip')).toBeNull()
      expect(screen.queryByTestId('cast-active-indicator')).toBeNull()
    })
  })
})
