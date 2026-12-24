import { useEffect, useRef, useState } from 'react'
import {
  Check,
  Copy,
  LogOut,
  MessageSquare,
  Plus,
  Send,
  Trash2,
  Users,
  X,
} from 'lucide-react'
import { api, ApiError } from '../api/client'
import type { Party, PartyMessage } from '../api/types'
import { useI18n } from '../i18n/I18nContext'

export interface WatchTogetherDrawerProps {
  open: boolean
  onClose: () => void
  itemId: string
  itemName: string
  currentUserId: string
  currentUserName?: string
  isAdmin?: boolean
  currentPositionTicks?: number
  isPaused?: boolean
  activeParty: Party | null
  onPartyChange: (party: Party | null) => void
  autoCreate?: boolean
  initialPartyId?: string
}

export function WatchTogetherDrawer({
  open,
  onClose,
  itemId,
  itemName,
  currentUserId,
  currentUserName,
  isAdmin = false,
  currentPositionTicks = 0,
  isPaused = false,
  activeParty,
  onPartyChange,
  autoCreate = false,
  initialPartyId,
}: WatchTogetherDrawerProps) {
  const { t } = useI18n()
  const [roomName, setRoomName] = useState('')
  const [isPublic, setIsPublic] = useState(true)
  const [joinInput, setJoinInput] = useState(() => initialPartyId ?? '')
  const [joinInviteCode, setJoinInviteCode] = useState('')
  const [chatText, setChatText] = useState('')
  const [messages, setMessages] = useState<PartyMessage[]>([])
  const [publicParties, setPublicParties] = useState<Party[]>([])
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [copied, setCopied] = useState(false)
  const autoCreatedRef = useRef(false)
  const autoJoinedIdRef = useRef<string | null>(null)
  const copiedTimerRef = useRef<number | null>(null)
  const chatEndRef = useRef<HTMLDivElement | null>(null)

  useEffect(() => {
    return () => {
      if (copiedTimerRef.current !== null) {
        window.clearTimeout(copiedTimerRef.current)
        copiedTimerRef.current = null
      }
    }
  }, [])

  const isHost = Boolean(
    activeParty && (activeParty.HostUserId === currentUserId || isAdmin),
  )

  useEffect(() => {
    if (!open) return
    let cancelled = false
    const partyId = activeParty?.Id
    const loadState = async () => {
      try {
        if (partyId) {
          let partyNotFound = false
          const [freshParty, msgRes] = await Promise.all([
            api.getParty(partyId).catch((err: unknown) => {
              if (err instanceof ApiError && err.status === 404) {
                partyNotFound = true
                return null
              }
              return undefined
            }),
            api.getPartyMessages(partyId, 0, 100).catch(() => null),
          ])
          if (cancelled) return
          if (partyNotFound) {
            onPartyChange(null)
            setMessages([])
            return
          }
          if (freshParty) onPartyChange(freshParty)
          if (msgRes?.Items) {
            setMessages(msgRes.Items)
          } else if (freshParty?.Messages) {
            setMessages(freshParty.Messages)
          }
        } else {
          const list = await api.listParties().catch(() => [])
          if (!cancelled && Array.isArray(list)) {
            setPublicParties(list)
          }
        }
      } catch {
        // non-fatal background refresh
      }
    }
    void loadState()
    const timer = window.setInterval(() => {
      void loadState()
    }, 5000)
    return () => {
      cancelled = true
      window.clearInterval(timer)
    }
  }, [open, activeParty?.Id])

  useEffect(() => {
    if (activeParty?.Messages && messages.length === 0) {
      setMessages(activeParty.Messages)
    }
  }, [activeParty])

  useEffect(() => {
    if (open && autoCreate && !activeParty && !autoCreatedRef.current && itemId) {
      autoCreatedRef.current = true
      void handleCreateRoom()
    }
  }, [open, autoCreate, activeParty, itemId])

  useEffect(() => {
    if (!initialPartyId) return
    setJoinInput((prev) => prev || initialPartyId)
    if (open && !activeParty && autoJoinedIdRef.current !== initialPartyId) {
      autoJoinedIdRef.current = initialPartyId
      if (initialPartyId.includes(':')) {
        const [idPart, codePart] = initialPartyId.split(':', 2)
        void handleJoinRoom(idPart.trim(), codePart.trim())
      } else {
        void handleJoinRoom(initialPartyId.trim())
      }
    }
  }, [open, initialPartyId, activeParty])

  useEffect(() => {
    chatEndRef.current?.scrollIntoView?.({ behavior: 'smooth' })
  }, [messages.length])

  const handleCreateRoom = async () => {
    setBusy(true)
    setError(null)
    try {
      const party = await api.createParty({
        Name: roomName.trim() || itemName || t('watchTogether.defaultRoomName'),
        ItemId: itemId,
        PositionTicks: Math.max(0, Math.floor(currentPositionTicks)),
        IsPaused: isPaused,
        IsPublic: isPublic,
      })
      onPartyChange(party)
      setMessages(party.Messages ?? [])
      setRoomName('')
    } catch (err) {
      setError(err instanceof Error ? err.message : t('watchTogether.createFailed'))
    } finally {
      setBusy(false)
    }
  }

  const handleJoinRoom = async (explicitPartyId?: string, explicitCode?: string) => {
    const raw = (explicitPartyId ?? joinInput).trim()
    if (!raw) return
    setBusy(true)
    setError(null)
    try {
      let targetPartyId = raw
      let code = (explicitCode ?? joinInviteCode).trim()
      if (raw.includes(':') && !explicitPartyId) {
        const [idPart, codePart] = raw.split(':', 2)
        targetPartyId = idPart.trim()
        code = code || codePart.trim()
      }
      const party = await api.joinParty(targetPartyId, code || undefined)
      onPartyChange(party)
      setMessages(party.Messages ?? [])
      setJoinInput('')
      setJoinInviteCode('')
    } catch (err) {
      setError(err instanceof Error ? err.message : t('watchTogether.joinFailed'))
    } finally {
      setBusy(false)
    }
  }

  const handleLeaveRoom = async () => {
    if (!activeParty) return
    setBusy(true)
    setError(null)
    try {
      await api.leaveParty(activeParty.Id)
      onPartyChange(null)
      setMessages([])
    } catch (err) {
      setError(err instanceof Error ? err.message : t('watchTogether.leaveFailed'))
    } finally {
      setBusy(false)
    }
  }

  const handleCloseRoom = async () => {
    if (!activeParty) return
    setBusy(true)
    setError(null)
    try {
      await api.deleteParty(activeParty.Id)
      onPartyChange(null)
      setMessages([])
    } catch (err) {
      setError(err instanceof Error ? err.message : t('watchTogether.closeFailed'))
    } finally {
      setBusy(false)
    }
  }

  const handleSendMessage = async (e: React.FormEvent) => {
    e.preventDefault()
    const trimmed = chatText.trim()
    if (!trimmed || !activeParty) return
    setChatText('')
    try {
      const msg = await api.postPartyMessage(trimmed, activeParty.Id)
      if (msg && msg.Id) {
        setMessages((prev) => [...prev, msg])
      } else {
        setMessages((prev) => [
          ...prev,
          {
            Id: `local-${Date.now()}`,
            PartyId: activeParty.Id,
            UserId: currentUserId,
            UserName: currentUserName,
            Text: trimmed,
            SentAt: new Date().toISOString(),
          },
        ])
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : t('watchTogether.sendFailed'))
    }
  }

  const shareCode = activeParty
    ? activeParty.InviteCode
      ? `${activeParty.Id}:${activeParty.InviteCode}`
      : activeParty.Id
    : ''

  const handleCopyCode = async () => {
    if (!shareCode) return
    try {
      await navigator.clipboard?.writeText(shareCode)
      setCopied(true)
      if (copiedTimerRef.current !== null) {
        window.clearTimeout(copiedTimerRef.current)
      }
      copiedTimerRef.current = window.setTimeout(() => {
        copiedTimerRef.current = null
        setCopied(false)
      }, 2000)
    } catch {
      // ignore clipboard errors in restricted contexts
    }
  }

  if (!open) return null

  return (
    <aside
      aria-label={t('watchTogether.title')}
      className="fixed inset-y-0 right-0 z-50 flex w-full max-w-sm flex-col border-l border-white/10 bg-zinc-950/95 text-zinc-100 shadow-2xl backdrop-blur-xl"
    >
      <div className="flex items-center justify-between border-b border-white/10 px-4 py-3">
        <div className="flex items-center gap-2">
          <Users className="h-4 w-4 text-amber-400" />
          <h2 className="text-sm font-semibold">{t('watchTogether.title')}</h2>
        </div>
        <button
          type="button"
          onClick={onClose}
          aria-label={t('common.close')}
          className="rounded-lg p-1.5 text-zinc-400 hover:bg-white/10 hover:text-white"
        >
          <X className="h-4 w-4" />
        </button>
      </div>

      {error && (
        <div className="mx-4 mt-3 rounded-lg border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-200">
          {error}
        </div>
      )}

      {!activeParty ? (
        <div className="flex-1 space-y-5 overflow-y-auto p-4">
          <section className="space-y-3 rounded-xl border border-white/10 bg-white/[0.03] p-3.5">
            <h3 className="text-xs font-semibold uppercase tracking-wider text-zinc-400">
              {t('watchTogether.createRoom')}
            </h3>
            <input
              type="text"
              value={roomName}
              onChange={(e) => setRoomName(e.target.value)}
              placeholder={itemName || t('watchTogether.roomNamePlaceholder')}
              className="w-full rounded-lg border border-white/10 bg-zinc-900 px-3 py-2 text-xs text-white placeholder-zinc-500 focus:border-amber-500/60 focus:outline-none"
            />
            <label className="flex items-center gap-2 text-xs text-zinc-300">
              <input
                type="checkbox"
                checked={isPublic}
                onChange={(e) => setIsPublic(e.target.checked)}
                className="rounded border-white/20 bg-zinc-900 accent-amber-500"
              />
              {t('watchTogether.publicRoom')}
            </label>
            <button
              type="button"
              disabled={busy}
              onClick={handleCreateRoom}
              className="flex w-full items-center justify-center gap-1.5 rounded-lg bg-amber-500 px-3 py-2 text-xs font-semibold text-zinc-950 transition hover:bg-amber-400 disabled:opacity-50"
            >
              <Plus className="h-3.5 w-3.5" />
              {t('watchTogether.createRoom')}
            </button>
          </section>

          <section className="space-y-3 rounded-xl border border-white/10 bg-white/[0.03] p-3.5">
            <h3 className="text-xs font-semibold uppercase tracking-wider text-zinc-400">
              {t('watchTogether.joinRoom')}
            </h3>
            <input
              type="text"
              value={joinInput}
              onChange={(e) => setJoinInput(e.target.value)}
              placeholder={t('watchTogether.joinCodePlaceholder')}
              className="w-full rounded-lg border border-white/10 bg-zinc-900 px-3 py-2 text-xs text-white placeholder-zinc-500 focus:border-amber-500/60 focus:outline-none"
            />
            <input
              type="text"
              value={joinInviteCode}
              onChange={(e) => setJoinInviteCode(e.target.value)}
              placeholder={t('watchTogether.inviteCodeOptional')}
              className="w-full rounded-lg border border-white/10 bg-zinc-900 px-3 py-2 text-xs text-white placeholder-zinc-500 focus:border-amber-500/60 focus:outline-none"
            />
            <button
              type="button"
              disabled={busy || !joinInput.trim()}
              onClick={() => handleJoinRoom()}
              className="w-full rounded-lg border border-white/15 bg-white/5 px-3 py-2 text-xs font-medium text-white transition hover:bg-white/10 disabled:opacity-50"
            >
              {t('watchTogether.joinButton')}
            </button>
          </section>

          {publicParties.length > 0 && (
            <section className="space-y-2">
              <h3 className="text-xs font-semibold uppercase tracking-wider text-zinc-400">
                {t('watchTogether.activeRooms')}
              </h3>
              <div className="space-y-2">
                {publicParties.map((p) => (
                  <div
                    key={p.Id}
                    className="flex items-center justify-between rounded-lg border border-white/10 bg-white/[0.03] px-3 py-2"
                  >
                    <div className="min-w-0">
                      <p className="truncate text-xs font-medium text-white">{p.Name}</p>
                      <p className="text-[11px] text-zinc-400">
                        {t('watchTogether.memberCount', { count: p.Members?.length ?? 0 })}
                      </p>
                    </div>
                    <button
                      type="button"
                      disabled={busy}
                      onClick={() => handleJoinRoom(p.Id)}
                      className="rounded-md bg-amber-500/20 px-2.5 py-1 text-xs font-medium text-amber-300 hover:bg-amber-500/30"
                    >
                      {t('watchTogether.joinButton')}
                    </button>
                  </div>
                ))}
              </div>
            </section>
          )}
        </div>
      ) : (
        <div className="flex flex-1 flex-col overflow-hidden">
          <div className="space-y-3 border-b border-white/10 p-4">
            <div className="flex items-start justify-between gap-2">
              <div className="min-w-0">
                <p className="truncate text-sm font-semibold text-white">{activeParty.Name}</p>
                <p className="text-[11px] text-zinc-400">
                  {t('watchTogether.memberCount', { count: activeParty.Members?.length ?? 0 })}
                </p>
              </div>
              <div className="flex items-center gap-1.5">
                <button
                  type="button"
                  disabled={busy}
                  onClick={handleLeaveRoom}
                  title={t('watchTogether.leaveRoom')}
                  className="flex items-center gap-1 rounded-lg border border-white/10 bg-white/5 px-2.5 py-1 text-xs text-zinc-300 hover:bg-white/10 hover:text-white"
                >
                  <LogOut className="h-3.5 w-3.5" />
                  {t('watchTogether.leaveRoom')}
                </button>
                {isHost && (
                  <button
                    type="button"
                    disabled={busy}
                    onClick={handleCloseRoom}
                    title={t('watchTogether.closeRoom')}
                    className="rounded-lg border border-red-500/30 bg-red-500/10 p-1.5 text-red-300 hover:bg-red-500/20"
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </button>
                )}
              </div>
            </div>

            <div className="rounded-lg border border-white/10 bg-zinc-900/80 p-2.5">
              <div className="mb-1 text-[10px] font-medium uppercase tracking-wider text-zinc-400">
                {t('watchTogether.inviteCode')}
              </div>
              <div className="flex items-center gap-2">
                <code className="flex-1 truncate font-mono text-xs text-amber-300">
                  {shareCode}
                </code>
                <button
                  type="button"
                  onClick={handleCopyCode}
                  className="flex items-center gap-1 rounded-md bg-white/10 px-2 py-1 text-[11px] text-white hover:bg-white/20"
                >
                  {copied ? (
                    <>
                      <Check className="h-3 w-3 text-emerald-400" />
                      {t('watchTogether.copied')}
                    </>
                  ) : (
                    <>
                      <Copy className="h-3 w-3" />
                      {t('watchTogether.copyCode')}
                    </>
                  )}
                </button>
              </div>
            </div>

            <div className="flex flex-wrap gap-1.5">
              {(activeParty.Members ?? []).map((memberId) => (
                <span
                  key={memberId}
                  className="inline-flex items-center gap-1 rounded-full bg-white/[0.06] px-2 py-0.5 text-[11px] text-zinc-300"
                >
                  {memberId === activeParty.HostUserId ? '★ ' : ''}
                  {memberId === currentUserId
                    ? t('watchTogether.you')
                    : activeParty.MemberNames?.[memberId] || memberId}
                </span>
              ))}
            </div>
          </div>

          <div className="flex items-center gap-1.5 px-4 pt-3 text-xs font-medium text-zinc-400">
            <MessageSquare className="h-3.5 w-3.5" />
            {t('watchTogether.chat')}
          </div>

          <div className="flex-1 space-y-2 overflow-y-auto px-4 py-2">
            {messages.length === 0 ? (
              <p className="py-6 text-center text-xs text-zinc-500">
                {t('watchTogether.noMessages')}
              </p>
            ) : (
              messages.map((msg) => (
                <div
                  key={msg.Id}
                  className="rounded-lg bg-white/[0.04] px-3 py-2 text-xs"
                >
                  <div className="mb-0.5 flex items-center justify-between text-[10px] text-zinc-400">
                    <span className="font-medium text-amber-300">
                      {msg.UserName ||
                        (msg.UserId === currentUserId
                          ? t('watchTogether.you')
                          : activeParty.MemberNames?.[msg.UserId] || msg.UserId)}
                    </span>
                    <span>
                      {msg.SentAt ? new Date(msg.SentAt).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }) : ''}
                    </span>
                  </div>
                  <p className="break-words text-zinc-100">{msg.Text}</p>
                </div>
              ))
            )}
            <div ref={chatEndRef} />
          </div>

          <form
            onSubmit={handleSendMessage}
            className="flex items-center gap-2 border-t border-white/10 p-3"
          >
            <input
              type="text"
              value={chatText}
              onChange={(e) => setChatText(e.target.value)}
              placeholder={t('watchTogether.chatPlaceholder')}
              className="flex-1 rounded-lg border border-white/10 bg-zinc-900 px-3 py-2 text-xs text-white placeholder-zinc-500 focus:border-amber-500/60 focus:outline-none"
            />
            <button
              type="submit"
              disabled={!chatText.trim()}
              aria-label={t('watchTogether.send')}
              className="rounded-lg bg-amber-500 p-2 text-zinc-950 transition hover:bg-amber-400 disabled:opacity-40"
            >
              <Send className="h-3.5 w-3.5" />
            </button>
          </form>
        </div>
      )}
    </aside>
  )
}
