import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '../../api/client'
import type { BaseItemDto, SeriesEpisodeGroupsResponse } from '../../api/types'
import { AudioPlayerProvider } from '../../context/AudioPlayerContext'
import { AuthProvider } from '../../context/AuthContext'
import { WebSocketProvider } from '../../context/WebSocketContext'
import { I18nProvider } from '../../i18n/I18nContext'
import { ItemDetailPage } from '../ItemDetailPage'

function renderItemDetail(itemId: string) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const invalidateSpy = vi.spyOn(qc, 'invalidateQueries')
  const view = render(
    <QueryClientProvider client={qc}>
      <I18nProvider initialLocale="en-US">
        <AuthProvider>
          <WebSocketProvider>
            <AudioPlayerProvider>
              <MemoryRouter initialEntries={[`/item/${itemId}`]}>
                <Routes>
                  <Route path="/item/:id" element={<ItemDetailPage />} />
                </Routes>
              </MemoryRouter>
            </AudioPlayerProvider>
          </WebSocketProvider>
        </AuthProvider>
      </I18nProvider>
    </QueryClientProvider>,
  )
  return { ...view, qc, invalidateSpy }
}

const SAMPLE_GROUPS_RESPONSE: SeriesEpisodeGroupsResponse = {
  tmdb_id: '1429',
  current_group_id: '',
  groups: [
    {
      id: 'eg-dvd-1',
      name: 'DVD Order',
      description: 'Official Blu-ray / DVD disc ordering.',
      type: 3,
      type_name: 'DVD',
      episode_count: 25,
      group_count: 2,
      network: 'MBS',
    },
    {
      id: 'eg-abs-1',
      name: 'Absolute Order',
      description: 'Continuous numbering across all episodes.',
      type: 2,
      type_name: 'Absolute',
      episode_count: 25,
      group_count: 1,
      network: 'MBS',
    },
  ],
}

describe('ItemDetailPage TMDB Episode Group Modal', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    localStorage.clear()
    localStorage.setItem('ambra_web_locale', 'en-US')
    localStorage.setItem(
      'ambra_web_auth_v1',
      JSON.stringify({
        accessToken: 'test-token',
        userId: 'user-admin',
        userName: 'Admin',
        serverId: 'srv-1',
        isAdmin: true,
        deviceId: 'dev-1',
      }),
    )
    vi.spyOn(api, 'getUser').mockResolvedValue({
      Id: 'user-admin',
      Name: 'Admin',
      ServerId: 'srv-1',
      Policy: { IsAdministrator: true },
    })
    vi.spyOn(api, 'getSimilarItems').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getSeasons').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getNextUp').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getLocalTrailers').mockResolvedValue([])
    vi.spyOn(api, 'getSpecialFeatures').mockResolvedValue([])
    vi.spyOn(api, 'getThemeSongs').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getThemeVideos').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getMissingEpisodes').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
    vi.spyOn(api, 'getWatchlist').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
  })

  afterEach(() => {
    cleanup()
    localStorage.clear()
  })

  it('opens modal, displays TMDB episode groups, toggles refresh_children, and applies selection', async () => {
    const seriesItem: BaseItemDto = {
      Id: 'series-aot',
      Name: 'Attack on Titan',
      Type: 'Series',
      ProviderIds: { Tmdb: '1429' },
    }
    vi.spyOn(api, 'getItem').mockResolvedValue(seriesItem)
    const getGroupsSpy = vi
      .spyOn(api, 'getSeriesEpisodeGroups')
      .mockResolvedValue(SAMPLE_GROUPS_RESPONSE)
    const setGroupSpy = vi.spyOn(api, 'setSeriesEpisodeGroup').mockResolvedValue({
      series_id: 'series-aot',
      group_id: 'eg-dvd-1',
      refreshed_count: 27,
    })

    const { invalidateSpy } = renderItemDetail('series-aot')

    await waitFor(() => {
      expect(screen.getByTestId('item-episode-group-btn')).toBeTruthy()
    })
    expect(screen.queryByTestId('episode-group-active-badge')).toBeNull()

    fireEvent.click(screen.getByTestId('item-episode-group-btn'))

    await waitFor(() => {
      expect(getGroupsSpy).toHaveBeenCalledWith('series-aot')
      expect(screen.getByTestId('episode-group-option-eg-dvd-1')).toBeTruthy()
    })

    // Verify group details are rendered
    const dvdOption = screen.getByTestId('episode-group-option-eg-dvd-1')
    expect(dvdOption.textContent).toContain('DVD Order')
    expect(dvdOption.textContent).toContain('DVD')
    expect(dvdOption.textContent).toContain('MBS')
    expect(dvdOption.textContent).toContain('Official Blu-ray / DVD disc ordering.')
    expect(screen.getByTestId('episode-group-option-eg-abs-1').textContent).toContain(
      'Absolute Order',
    )

    // Checkbox is checked by default
    const refreshCheckbox = screen.getByTestId(
      'episode-group-refresh-checkbox',
    ) as HTMLInputElement
    expect(refreshCheckbox.checked).toBe(true)

    // Select DVD Order and uncheck refresh_children
    fireEvent.click(dvdOption)
    fireEvent.click(refreshCheckbox)
    expect(refreshCheckbox.checked).toBe(false)

    // Apply
    fireEvent.click(screen.getByTestId('episode-group-apply-btn'))

    await waitFor(() => {
      expect(setGroupSpy).toHaveBeenCalledWith('series-aot', 'eg-dvd-1', false)
    })

    // Modal closes and queries are invalidated
    await waitFor(() => {
      expect(screen.queryByTestId('episode-group-modal')).toBeNull()
    })
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['item', 'series-aot'] })
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['item', 'user-admin', 'series-aot'] })
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['seasons'] })
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['episodes'] })
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['nextUp'] })
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['resumeItems'] })
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['seriesEpisodeGroups', 'series-aot'] })
    expect(screen.getByText(/27/)).toBeTruthy()
  })

  it('shows background re-scrape toast when server responds with async: true', async () => {
    const seriesItem: BaseItemDto = {
      Id: 'series-large',
      Name: 'One Piece',
      Type: 'Series',
      ProviderIds: { Tmdb: '37854' },
    }
    vi.spyOn(api, 'getItem').mockResolvedValue(seriesItem)
    vi.spyOn(api, 'getSeriesEpisodeGroups').mockResolvedValue({
      ...SAMPLE_GROUPS_RESPONSE,
      tmdb_id: '37854',
    })
    const setGroupSpy = vi.spyOn(api, 'setSeriesEpisodeGroup').mockResolvedValue({
      series_id: 'series-large',
      group_id: 'eg-dvd-1',
      refreshed_count: 0,
      total_count: 120,
      async: true,
    })

    const { invalidateSpy } = renderItemDetail('series-large')

    await waitFor(() => {
      expect(screen.getByTestId('item-episode-group-btn')).toBeTruthy()
    })

    fireEvent.click(screen.getByTestId('item-episode-group-btn'))

    await waitFor(() => {
      expect(screen.getByTestId('episode-group-option-eg-dvd-1')).toBeTruthy()
    })

    fireEvent.click(screen.getByTestId('episode-group-option-eg-dvd-1'))
    fireEvent.click(screen.getByTestId('episode-group-apply-btn'))

    await waitFor(() => {
      expect(setGroupSpy).toHaveBeenCalledWith('series-large', 'eg-dvd-1', true)
    })

    await waitFor(() => {
      expect(screen.queryByTestId('episode-group-modal')).toBeNull()
    })
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['nextUp'] })
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['resumeItems'] })
    expect(
      screen.getByText('Episode group updated (re-scraping 120 items in background)'),
    ).toBeTruthy()
  })

  it('shows active badge when TmdbEpisodeGroup is set and resets back to Default Aired Order', async () => {
    const seriesItem: BaseItemDto = {
      Id: 'series-active',
      Name: 'Three-Body',
      Type: 'Series',
      ProviderIds: { Tmdb: '204541', TmdbEpisodeGroup: 'eg-abs-1' },
    }
    vi.spyOn(api, 'getItem').mockResolvedValue(seriesItem)
    vi.spyOn(api, 'getSeriesEpisodeGroups').mockResolvedValue({
      ...SAMPLE_GROUPS_RESPONSE,
      tmdb_id: '204541',
      current_group_id: 'eg-abs-1',
    })
    const setGroupSpy = vi.spyOn(api, 'setSeriesEpisodeGroup').mockResolvedValue({
      series_id: 'series-active',
      group_id: '',
      refreshed_count: 12,
    })

    renderItemDetail('series-active')

    await waitFor(() => {
      expect(screen.getByTestId('item-episode-group-btn')).toBeTruthy()
      expect(screen.getByTestId('episode-group-active-badge')).toBeTruthy()
    })

    fireEvent.click(screen.getByTestId('item-episode-group-btn'))

    await waitFor(() => {
      expect(screen.getByTestId('episode-group-option-default')).toBeTruthy()
    })

    // Current selection starts as eg-abs-1
    const absRadio = screen
      .getByTestId('episode-group-option-eg-abs-1')
      .querySelector('input[type="radio"]') as HTMLInputElement
    expect(absRadio.checked).toBe(true)

    // Switch back to Default Aired Order (group_id = "")
    fireEvent.click(screen.getByTestId('episode-group-option-default'))
    const defaultRadio = screen
      .getByTestId('episode-group-option-default')
      .querySelector('input[type="radio"]') as HTMLInputElement
    expect(defaultRadio.checked).toBe(true)

    // Apply with refresh_children left checked (default = true)
    fireEvent.click(screen.getByTestId('episode-group-apply-btn'))

    await waitFor(() => {
      expect(setGroupSpy).toHaveBeenCalledWith('series-active', '', true)
    })
    await waitFor(() => {
      expect(screen.queryByTestId('episode-group-modal')).toBeNull()
    })
    expect(screen.getByText(/12/)).toBeTruthy()
  })

  it('shows friendly hint when series has no TMDB ID bound', async () => {
    const seriesItem: BaseItemDto = {
      Id: 'series-no-tmdb',
      Name: 'Unmatched Show',
      Type: 'Series',
    }
    vi.spyOn(api, 'getItem').mockResolvedValue(seriesItem)
    vi.spyOn(api, 'getSeriesEpisodeGroups').mockResolvedValue({
      tmdb_id: '',
      current_group_id: '',
      groups: [],
    })

    renderItemDetail('series-no-tmdb')

    await waitFor(() => {
      expect(screen.getByTestId('item-episode-group-btn')).toBeTruthy()
    })

    fireEvent.click(screen.getByTestId('item-episode-group-btn'))

    await waitFor(() => {
      expect(screen.getByTestId('episode-group-no-tmdb')).toBeTruthy()
    })
    expect(screen.queryByTestId('episode-group-option-default')).toBeNull()
    expect(screen.getByTestId('episode-group-go-identify-btn')).toBeTruthy()
  })

  it('does not render Episode Group button for Movie items', async () => {
    const movieItem: BaseItemDto = {
      Id: 'movie-1',
      Name: 'Dune',
      Type: 'Movie',
      ProviderIds: { Tmdb: '438631' },
    }
    vi.spyOn(api, 'getItem').mockResolvedValue(movieItem)

    renderItemDetail('movie-1')

    await waitFor(() => {
      expect(screen.getByText('Dune')).toBeTruthy()
    })
    expect(screen.queryByTestId('item-episode-group-btn')).toBeNull()
  })
})
