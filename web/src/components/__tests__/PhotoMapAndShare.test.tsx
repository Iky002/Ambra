import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '../../api/client'
import type { BaseItemDto } from '../../api/types'
import { I18nProvider } from '../../i18n/I18nContext'
import { PhotoSharePage } from '../../pages/PhotoSharePage'
import { PhotoMapView, projectLatLon } from '../PhotoMapView'
import { PhotoShareModal, buildPublicShareUrl } from '../PhotoShareModal'

const GPS_PHOTOS: BaseItemDto[] = [
  {
    Id: 'p-tokyo',
    Name: 'Tokyo Tower',
    Type: 'Photo',
    MediaType: 'Photo',
    PremiereDate: '2025-11-18T10:00:00Z',
    Latitude: 35.6586,
    Longitude: 139.7454,
    ImageTags: { Primary: 'tag-1' },
  },
  {
    Id: 'p-paris',
    Name: 'Eiffel Dusk',
    Type: 'Photo',
    MediaType: 'Photo',
    PremiereDate: '2025-10-05T18:00:00Z',
    Latitude: 48.8584,
    Longitude: 2.2945,
    ImageTags: { Primary: 'tag-2' },
  },
]

function wrap(ui: React.ReactNode) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  return (
    <QueryClientProvider client={qc}>
      <I18nProvider>{ui}</I18nProvider>
    </QueryClientProvider>
  )
}

describe('PhotoMapView, PhotoShareModal & PhotoSharePage', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    localStorage.setItem('ambra_web_locale', 'en-US')
  })

  afterEach(() => {
    cleanup()
    localStorage.clear()
  })

  it('projects equirectangular coordinates accurately and handles pin clicks in PhotoMapView', () => {
    expect(projectLatLon(0, 0)).toEqual({ x: 500, y: 250 })
    const onSelect = vi.fn()

    render(wrap(<PhotoMapView photos={GPS_PHOTOS} onSelectPhoto={onSelect} />))

    expect(screen.getByTestId('photo-map-svg')).toBeTruthy()
    expect(screen.getByTestId('photo-map-location-p-tokyo')).toBeTruthy()
    expect(screen.getByTestId('photo-map-location-p-paris')).toBeTruthy()

    const tokyoPin = screen.getByTestId('photo-map-pin-p-tokyo')
    fireEvent.mouseEnter(tokyoPin)
    expect(screen.getByTestId('photo-map-tooltip')).toBeTruthy()
    fireEvent.click(tokyoPin)
    expect(onSelect).toHaveBeenCalledWith(GPS_PHOTOS[0])
  })

  it('renders empty GPS state when no photos have coordinates', () => {
    render(
      wrap(
        <PhotoMapView
          photos={[{ Id: 'p-nogps', Name: 'Indoor', Type: 'Photo' }]}
          onSelectPhoto={() => undefined}
        />,
      ),
    )
    expect(screen.getByTestId('photo-map-empty')).toBeTruthy()
  })

  it('creates and revokes public photo share links in PhotoShareModal', async () => {
    vi.spyOn(api, 'getPhotoShares').mockResolvedValue([
      { Token: 'existing-tok', Title: 'Summer Trip', HasPassword: true },
    ])
    const createSpy = vi.spyOn(api, 'createPhotoShare').mockResolvedValue({
      Token: 'new-tok-123',
      Title: 'Family Album',
      HasPassword: false,
    })
    const revokeSpy = vi.spyOn(api, 'deletePhotoShare').mockResolvedValue(undefined)

    render(
      wrap(
        <PhotoShareModal
          open
          libraryId="lib-photos"
          defaultTitle="Family Album"
          onClose={() => undefined}
        />,
      ),
    )

    await waitFor(() => {
      expect(screen.getByTestId('photo-share-row-existing-tok')).toBeTruthy()
    })

    fireEvent.click(screen.getByTestId('photo-share-create-submit'))
    await waitFor(() => {
      expect(createSpy).toHaveBeenCalledWith(
        expect.objectContaining({ Title: 'Family Album', ParentId: 'lib-photos' }),
      )
      expect(screen.getByTestId('photo-share-created-url')).toBeTruthy()
    })
    expect(buildPublicShareUrl('new-tok-123')).toContain('#/share/new-tok-123')

    fireEvent.click(screen.getByTestId('photo-share-revoke-existing-tok'))
    await waitFor(() => {
      expect(revokeSpy).toHaveBeenCalledWith('existing-tok')
    })
  })

  it('prompts for password on protected PhotoSharePage and opens lightbox after unlock', async () => {
    const shareSpy = vi.spyOn(api, 'getPublicPhotoShare').mockImplementation(async (_tok, pass) => {
      if (pass !== 'secret123') {
        return { Token: 'prot-1', Title: 'Private Vacation', RequiresPassword: true }
      }
      return {
        Token: 'prot-1',
        Title: 'Private Vacation',
        RequiresPassword: false,
        Items: GPS_PHOTOS,
        TotalRecordCount: 2,
      }
    })

    render(
      wrap(
        <MemoryRouter initialEntries={['/share/prot-1']}>
          <Routes>
            <Route path="/share/:token" element={<PhotoSharePage />} />
          </Routes>
        </MemoryRouter>,
      ),
    )

    await waitFor(() => {
      expect(screen.getByTestId('photo-share-password-form')).toBeTruthy()
    })

    fireEvent.change(screen.getByTestId('photo-share-password-input'), {
      target: { value: 'secret123' },
    })
    fireEvent.click(screen.getByTestId('photo-share-unlock-btn'))

    await waitFor(() => {
      expect(shareSpy).toHaveBeenCalledWith('prot-1', 'secret123')
      expect(screen.getByTestId('photo-share-grid')).toBeTruthy()
    })

    fireEvent.click(screen.getByTestId('shared-photo-p-tokyo'))
    expect(await screen.findByTestId('photo-lightbox-modal')).toBeTruthy()
  })
})
