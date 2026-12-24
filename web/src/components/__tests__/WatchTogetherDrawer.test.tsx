import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '../../api/client'
import type { Party } from '../../api/types'
import { I18nProvider } from '../../i18n/I18nContext'
import { WatchTogetherDrawer } from '../WatchTogetherDrawer'

describe('WatchTogetherDrawer', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    vi.spyOn(api, 'listParties').mockResolvedValue([])
    vi.spyOn(api, 'getPartyMessages').mockResolvedValue({ Items: [], TotalRecordCount: 0 })
  })

  it('creates a room, displays invite code, sends chat message, and leaves room', async () => {
    const createdParty: Party = {
      Id: 'party-101',
      Name: 'Movie Night',
      HostUserId: 'user-1',
      Members: ['user-1'],
      IsPublic: true,
      InviteCode: 'INV999',
      State: {
        ItemId: 'movie-1',
        PositionTicks: 0,
        IsPaused: false,
        PlaybackRate: 1,
        UpdatedAt: new Date().toISOString(),
      },
      Messages: [],
      DateCreated: new Date().toISOString(),
    }

    const createSpy = vi.spyOn(api, 'createParty').mockResolvedValue(createdParty)
    const getPartySpy = vi.spyOn(api, 'getParty').mockResolvedValue(createdParty)
    const postMsgSpy = vi.spyOn(api, 'postPartyMessage').mockResolvedValue({
      Id: 'msg-1',
      PartyId: 'party-101',
      UserId: 'user-1',
      UserName: 'Alice',
      Text: 'Hello everyone!',
      SentAt: new Date().toISOString(),
    })
    const leaveSpy = vi.spyOn(api, 'leaveParty').mockResolvedValue(undefined)

    let activeParty: Party | null = null
    const onPartyChange = vi.fn((p: Party | null) => {
      activeParty = p
    })

    const { rerender } = render(
      <I18nProvider>
        <WatchTogetherDrawer
          open
          onClose={vi.fn()}
          itemId="movie-1"
          itemName="Movie Night"
          currentUserId="user-1"
          activeParty={activeParty}
          onPartyChange={onPartyChange}
        />
      </I18nProvider>,
    )

    fireEvent.click(screen.getByRole('button', { name: /创建房间|Create Room/i }))

    await waitFor(() => {
      expect(createSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          ItemId: 'movie-1',
          IsPublic: true,
        }),
      )
      expect(onPartyChange).toHaveBeenCalledWith(createdParty)
    })

    rerender(
      <I18nProvider>
        <WatchTogetherDrawer
          open
          onClose={vi.fn()}
          itemId="movie-1"
          itemName="Movie Night"
          currentUserId="user-1"
          activeParty={createdParty}
          onPartyChange={onPartyChange}
        />
      </I18nProvider>,
    )

    expect(screen.getByText('party-101:INV999')).toBeInTheDocument()
    await waitFor(() => {
      expect(getPartySpy).toHaveBeenCalledWith('party-101')
    })

    const chatInput = screen.getByPlaceholderText(/发送聊天消息|Type a message/i)
    fireEvent.change(chatInput, { target: { value: 'Hello everyone!' } })
    fireEvent.submit(chatInput.closest('form')!)

    await waitFor(() => {
      expect(postMsgSpy).toHaveBeenCalledWith('Hello everyone!', 'party-101')
      expect(screen.getByText('Hello everyone!')).toBeInTheDocument()
    })

    fireEvent.click(screen.getByRole('button', { name: /退出|Leave/i }))
    await waitFor(() => {
      expect(leaveSpy).toHaveBeenCalledWith('party-101')
      expect(onPartyChange).toHaveBeenCalledWith(null)
    })
  })

  it('joins an existing room using RoomID:InviteCode format', async () => {
    const joinedParty: Party = {
      Id: 'party-202',
      Name: 'Friends Room',
      HostUserId: 'host-1',
      Members: ['host-1', 'user-2'],
      IsPublic: false,
      State: {
        ItemId: 'movie-1',
        PositionTicks: 1000,
        IsPaused: true,
        PlaybackRate: 1,
        UpdatedAt: new Date().toISOString(),
      },
      DateCreated: new Date().toISOString(),
    }

    const joinSpy = vi.spyOn(api, 'joinParty').mockResolvedValue(joinedParty)
    const onPartyChange = vi.fn()

    render(
      <I18nProvider>
        <WatchTogetherDrawer
          open
          onClose={vi.fn()}
          itemId="movie-1"
          itemName="Movie"
          currentUserId="user-2"
          activeParty={null}
          onPartyChange={onPartyChange}
        />
      </I18nProvider>,
    )

    const codeInput = screen.getByPlaceholderText(/Room ID|房间 ID/i)
    fireEvent.change(codeInput, { target: { value: 'party-202:SECRET42' } })
    fireEvent.click(screen.getByRole('button', { name: /^加入$|^Join$/i }))

    await waitFor(() => {
      expect(joinSpy).toHaveBeenCalledWith('party-202', 'SECRET42')
      expect(onPartyChange).toHaveBeenCalledWith(joinedParty)
    })
  })

  it('displays MemberNames for other party members and falls back to uid when absent', async () => {
    const partyWithNames: Party = {
      Id: 'party-303',
      Name: 'Weekend Watch',
      HostUserId: 'uid-alice',
      Members: ['uid-alice', 'uid-bob', 'uid-me'],
      MemberNames: {
        'uid-alice': 'Alice',
      },
      IsPublic: true,
      State: {
        ItemId: 'movie-1',
        PositionTicks: 0,
        IsPaused: false,
        PlaybackRate: 1,
        UpdatedAt: new Date().toISOString(),
      },
      DateCreated: new Date().toISOString(),
    }
    vi.spyOn(api, 'getParty').mockResolvedValue(partyWithNames)

    render(
      <I18nProvider initialLocale="en-US">
        <WatchTogetherDrawer
          open
          onClose={vi.fn()}
          itemId="movie-1"
          itemName="Movie"
          currentUserId="uid-me"
          activeParty={partyWithNames}
          onPartyChange={vi.fn()}
        />
      </I18nProvider>,
    )

    expect(await screen.findByText(/★ Alice/)).toBeInTheDocument()
    expect(screen.getByText('uid-bob')).toBeInTheDocument()
    expect(screen.getByText('You')).toBeInTheDocument()
  })
})
