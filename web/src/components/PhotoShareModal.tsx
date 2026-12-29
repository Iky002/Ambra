import { useEffect, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Check, Copy, Link2, Loader2, Lock, Trash2 } from 'lucide-react'
import { api } from '../api/client'
import type { PhotoShare } from '../api/types'
import { useI18n } from '../i18n/I18nContext'
import { AdminModal, FeedbackBanner } from '../pages/admin/adminUtils'

interface PhotoShareModalProps {
  open: boolean
  libraryId?: string
  defaultTitle: string
  onClose: () => void
}

function normalizeTimestamp(v: number | string): number | string {
  return typeof v === 'number' && v > 0 && v < 1e12 ? v * 1000 : v
}

export function buildPublicShareUrl(token: string): string {
  const base =
    typeof window !== 'undefined' && window.location?.href
      ? window.location.href.split('#')[0].split('?')[0]
      : '/'
  return `${base}#/share/${encodeURIComponent(token)}`
}

export function PhotoShareModal({
  open,
  libraryId,
  defaultTitle,
  onClose,
}: PhotoShareModalProps) {
  const { t, formatDateTime } = useI18n()
  const queryClient = useQueryClient()

  const [title, setTitle] = useState(defaultTitle)
  const [expiresInHours, setExpiresInHours] = useState('168')
  const [password, setPassword] = useState('')
  const [createdShare, setCreatedShare] = useState<PhotoShare | null>(null)
  const [copiedToken, setCopiedToken] = useState<string | null>(null)
  const copiedTimerRef = useRef<number | null>(null)
  const [feedback, setFeedback] = useState<{ type: 'success' | 'error'; message: string } | null>(
    null,
  )

  useEffect(() => {
    return () => {
      if (copiedTimerRef.current !== null) {
        window.clearTimeout(copiedTimerRef.current)
        copiedTimerRef.current = null
      }
    }
  }, [])

  useEffect(() => {
    if (open) {
      setTitle(defaultTitle)
      setFeedback(null)
    }
  }, [open, defaultTitle])

  const { data: rawShares, isLoading: sharesLoading } = useQuery({
    queryKey: ['photoShares'],
    queryFn: () => api.getPhotoShares(),
    enabled: open,
    retry: false,
  })

  const shares: PhotoShare[] = Array.isArray(rawShares) ? rawShares : []

  const createMutation = useMutation({
    mutationFn: () => {
      const trimmedTitle = title.trim() || defaultTitle || t('photoShare.publicAlbumTitle')
      const hoursNum = Number(expiresInHours)
      return api.createPhotoShare({
        Name: trimmedTitle,
        ParentId: libraryId,
        ExpiresHours: Number.isFinite(hoursNum) && hoursNum > 0 ? hoursNum : undefined,
        Password: password.trim() || undefined,
      })
    },
    onSuccess: async (share) => {
      setCreatedShare(share)
      setPassword('')
      await queryClient.invalidateQueries({ queryKey: ['photoShares'] })
      setFeedback({ type: 'success', message: t('photoShare.createdSuccess') })
    },
    onError: (err) => {
      setFeedback({
        type: 'error',
        message: err instanceof Error ? err.message : t('photoShare.createFailed'),
      })
    },
  })

  const revokeMutation = useMutation({
    mutationFn: (token: string) => api.deletePhotoShare(token),
    onSuccess: async (_, token) => {
      if (createdShare?.Token === token) {
        setCreatedShare(null)
      }
      await queryClient.invalidateQueries({ queryKey: ['photoShares'] })
      setFeedback({ type: 'success', message: t('photoShare.revokedSuccess') })
    },
    onError: (err) => {
      setFeedback({
        type: 'error',
        message: err instanceof Error ? err.message : t('photoShare.revokeFailed'),
      })
    },
  })

  const copyShareLink = async (token: string) => {
    const url = buildPublicShareUrl(token)
    try {
      await navigator.clipboard?.writeText(url)
    } catch {
      // ignore clipboard errors in restricted environments
    }
    setCopiedToken(token)
    if (copiedTimerRef.current !== null) {
      window.clearTimeout(copiedTimerRef.current)
    }
    copiedTimerRef.current = window.setTimeout(() => {
      copiedTimerRef.current = null
      setCopiedToken((prev) => (prev === token ? null : prev))
    }, 2000)
  }

  return (
    <AdminModal
      open={open}
      title={t('photoShare.modalTitle')}
      subtitle={t('photoShare.modalSubtitle')}
      maxWidthClass="max-w-xl"
      onClose={onClose}
    >
      <div data-testid="photo-share-modal" className="space-y-5">
        <FeedbackBanner
          type={feedback?.type}
          message={feedback?.message}
          onClose={() => setFeedback(null)}
        />

        <form
          onSubmit={(e) => {
            e.preventDefault()
            createMutation.mutate()
          }}
          className="space-y-3 rounded-xl border border-white/10 bg-white/[0.02] p-4"
        >
          <div>
            <label
              htmlFor="photo-share-title"
              className="mb-1 block text-xs font-medium text-zinc-300"
            >
              {t('photoShare.titleLabel')}
            </label>
            <input
              id="photo-share-title"
              type="text"
              value={title}
              onChange={(e) => setTitle(e.target.value)}
              className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
            />
          </div>

          <div className="grid gap-3 sm:grid-cols-2">
            <div>
              <label
                htmlFor="photo-share-expiry"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('photoShare.expiryHoursLabel')}
              </label>
              <input
                id="photo-share-expiry"
                type="number"
                min={0}
                value={expiresInHours}
                onChange={(e) => setExpiresInHours(e.target.value)}
                placeholder="168"
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
              />
            </div>

            <div>
              <label
                htmlFor="photo-share-password"
                className="mb-1 block text-xs font-medium text-zinc-300"
              >
                {t('photoShare.optionalPasswordLabel')}
              </label>
              <input
                id="photo-share-password"
                type="password"
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                placeholder={t('photoShare.passwordPlaceholder')}
                autoComplete="new-password"
                className="w-full rounded-xl border border-white/10 bg-[var(--ambra-bg-elevated)] px-3 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
              />
            </div>
          </div>

          <div className="flex justify-end pt-1">
            <button
              type="submit"
              data-testid="photo-share-create-submit"
              disabled={createMutation.isPending}
              className="inline-flex items-center gap-1.5 rounded-xl bg-amber-500 px-4 py-2 text-xs font-semibold text-zinc-950 hover:bg-amber-400 disabled:opacity-60"
            >
              {createMutation.isPending ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
              ) : (
                <Link2 className="h-3.5 w-3.5" />
              )}
              <span>{t('photoShare.createLinkBtn')}</span>
            </button>
          </div>
        </form>

        {/* Newly created share link banner */}
        {createdShare && (
          <div
            data-testid="photo-share-created-url"
            className="space-y-1.5 rounded-xl border border-amber-500/35 bg-amber-500/10 p-3"
          >
            <p className="text-xs font-semibold text-amber-200">{t('photoShare.shareLinkReady')}</p>
            <div className="flex items-center gap-2">
              <input
                type="text"
                readOnly
                value={buildPublicShareUrl(createdShare.Token)}
                className="min-w-0 flex-1 rounded-lg border border-white/10 bg-black/40 px-2.5 py-1.5 font-mono text-xs text-zinc-200"
              />
              <button
                type="button"
                data-testid="photo-share-copy-created"
                onClick={() => void copyShareLink(createdShare.Token)}
                className="inline-flex shrink-0 items-center gap-1 rounded-lg bg-amber-500 px-3 py-1.5 text-xs font-semibold text-zinc-950 hover:bg-amber-400"
              >
                {copiedToken === createdShare.Token ? (
                  <Check className="h-3.5 w-3.5" />
                ) : (
                  <Copy className="h-3.5 w-3.5" />
                )}
                <span>
                  {copiedToken === createdShare.Token ? t('common.copied') : t('common.copy')}
                </span>
              </button>
            </div>
          </div>
        )}

        {/* Existing shares management */}
        <div className="space-y-2">
          <h4 className="text-xs font-semibold text-zinc-300">{t('photoShare.existingShares')}</h4>
          {sharesLoading ? (
            <div className="flex items-center justify-center py-4 text-xs text-zinc-400">
              <Loader2 className="mr-2 h-3.5 w-3.5 animate-spin text-amber-400" />
              <span>{t('common.loading')}</span>
            </div>
          ) : shares.length === 0 ? (
            <p className="rounded-xl border border-dashed border-white/10 py-4 text-center text-xs text-zinc-500">
              {t('photoShare.noExistingShares')}
            </p>
          ) : (
            <div className="max-h-52 divide-y divide-white/6 overflow-y-auto rounded-xl border border-white/10 bg-black/25">
              {shares.map((share) => (
                <div
                  key={share.Token}
                  data-testid={`photo-share-row-${share.Token}`}
                  className="flex items-center justify-between gap-3 px-3 py-2.5 text-xs"
                >
                  <div className="min-w-0 flex-1">
                    <p className="flex items-center gap-1.5 truncate font-medium text-zinc-100">
                      <span className="truncate">{share.Name}</span>
                      {share.HasPassword && <Lock className="h-3 w-3 shrink-0 text-amber-400" />}
                    </p>
                    <p className="mt-0.5 truncate font-mono text-[10px] text-zinc-500">
                      {buildPublicShareUrl(share.Token)}
                    </p>
                    {Boolean(share.ExpiresAt) && (
                      <p className="text-[10px] text-zinc-500">
                        {t('photoShare.expiresAt', {
                          date: formatDateTime(normalizeTimestamp(share.ExpiresAt!)),
                        })}
                      </p>
                    )}
                  </div>

                  <div className="flex shrink-0 items-center gap-1.5">
                    <button
                      type="button"
                      onClick={() => void copyShareLink(share.Token)}
                      aria-label={t('common.copy')}
                      className="rounded-lg border border-white/10 bg-white/[0.04] p-1.5 text-zinc-300 hover:bg-white/10"
                    >
                      {copiedToken === share.Token ? (
                        <Check className="h-3.5 w-3.5 text-emerald-400" />
                      ) : (
                        <Copy className="h-3.5 w-3.5" />
                      )}
                    </button>
                    <button
                      type="button"
                      data-testid={`photo-share-revoke-${share.Token}`}
                      disabled={revokeMutation.isPending}
                      onClick={() => revokeMutation.mutate(share.Token)}
                      aria-label={t('photoShare.revokeBtn')}
                      className="rounded-lg border border-red-500/20 bg-red-500/10 p-1.5 text-red-300 hover:bg-red-500/20"
                    >
                      <Trash2 className="h-3.5 w-3.5" />
                    </button>
                  </div>
                </div>
              ))}
            </div>
          )}
        </div>
      </div>
    </AdminModal>
  )
}
