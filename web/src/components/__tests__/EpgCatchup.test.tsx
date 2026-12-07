import { fireEvent, render, screen } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import { getLiveTvChannelCatchupUrl } from '../../api/client'
import type { LiveTvChannelInfo } from '../../api/types'
import { I18nProvider } from '../../i18n/I18nContext'
import { EpgGuideGrid, isProgramCatchupEligible } from '../EpgGuideGrid'

describe('EpgGuideGrid Catchup', () => {
  const nowMs = Date.parse('2026-06-15T12:20:00.000Z')

  const catchupChannel: LiveTvChannelInfo = {
    Id: 'ch-catchup',
    Name: 'News HD',
    Number: '1',
    Catchup: 'default',
    CatchupDays: 7,
  }

  const liveOnlyChannel: LiveTvChannelInfo = {
    Id: 'ch-live-only',
    Name: 'Sports HD',
    Number: '2',
  }

  it('evaluates catchup eligibility accurately against CatchupDays and end time', () => {
    // Ended 1 hour ago on catchup channel -> eligible
    expect(
      isProgramCatchupEligible(
        catchupChannel,
        nowMs - 2 * 3600_000,
        nowMs - 3600_000,
        nowMs,
      ),
    ).toBe(true)

    // Still airing -> not eligible
    expect(
      isProgramCatchupEligible(
        catchupChannel,
        nowMs - 10 * 60_000,
        nowMs + 20 * 60_000,
        nowMs,
      ),
    ).toBe(false)

    // Older than CatchupDays (8 days ago) -> not eligible
    expect(
      isProgramCatchupEligible(
        catchupChannel,
        nowMs - 8 * 86_400_000,
        nowMs - 8 * 86_400_000 + 3600_000,
        nowMs,
      ),
    ).toBe(false)

    // Channel without Catchup configured -> not eligible
    expect(
      isProgramCatchupEligible(
        liveOnlyChannel,
        nowMs - 2 * 3600_000,
        nowMs - 3600_000,
        nowMs,
      ),
    ).toBe(false)
  })

  it('displays Catchup badge for ended eligible program and triggers onPlayCatchup on click', () => {
    const onSelectChannel = vi.fn()
    const onPlayCatchup = vi.fn()

    const endedProg = {
      Id: 'prog-ended',
      ChannelId: 'ch-catchup',
      Name: 'Morning News',
      StartDate: '2026-06-15T12:00:00.000Z',
      EndDate: '2026-06-15T12:15:00.000Z',
    }
    const liveProg = {
      Id: 'prog-live',
      ChannelId: 'ch-catchup',
      Name: 'Noon Live',
      StartDate: '2026-06-15T12:15:00.000Z',
      EndDate: '2026-06-15T13:00:00.000Z',
    }

    render(
      <I18nProvider>
        <EpgGuideGrid
          channels={[catchupChannel, liveOnlyChannel]}
          programs={[endedProg, liveProg]}
          nowMs={nowMs}
          onSelectChannel={onSelectChannel}
          onPlayCatchup={onPlayCatchup}
        />
      </I18nProvider>,
    )

    expect(screen.getByTestId('epg-catchup-badge-prog-ended')).toBeInTheDocument()
    expect(screen.queryByTestId('epg-catchup-badge-prog-live')).not.toBeInTheDocument()

    fireEvent.click(screen.getByTestId('epg-prog-block-prog-ended'))
    expect(onPlayCatchup).toHaveBeenCalledWith(catchupChannel, endedProg)
  })

  it('builds LiveTV Catchup URL with encoded start and end parameters', () => {
    const url = getLiveTvChannelCatchupUrl(
      'ch-catchup',
      '2026-06-15T12:00:00.000Z',
      '2026-06-15T12:15:00.000Z',
    )
    expect(url).toContain('/emby/LiveTv/Channels/ch-catchup/Catchup?')
    expect(url).toContain('start=2026-06-15T12%3A00%3A00.000Z')
    expect(url).toContain('end=2026-06-15T12%3A15%3A00.000Z')
  })
})
