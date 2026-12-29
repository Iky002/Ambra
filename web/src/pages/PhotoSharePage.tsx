import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Calendar, Image as ImageIcon, Loader2, Lock } from 'lucide-react'
import { useParams } from 'react-router-dom'
import { ApiError, api, getPhotoShareImageUrl } from '../api/client'
import type { BaseItemDto } from '../api/types'
import { AmbraLogo } from '../components/AmbraLogo'
import { PhotoLightboxModal } from '../components/PhotoLightboxModal'
import { useI18n } from '../i18n/I18nContext'

function normalizeTimestamp(v: number | string): number | string {
  return typeof v === 'number' && v > 0 && v < 1e12 ? v * 1000 : v
}

export function PhotoSharePage() {
  const { token = '' } = useParams<{ token: string }>()
  const { t, formatDateTime } = useI18n()

  const [passwordInput, setPasswordInput] = useState('')
  const [submittedPassword, setSubmittedPassword] = useState('')
  const [lightboxIndex, setLightboxIndex] = useState<number | null>(null)

  const { data, isLoading, error } = useQuery({
    queryKey: ['publicPhotoShare', token, submittedPassword],
    queryFn: () => api.getPublicPhotoShare(token, submittedPassword || undefined),
    enabled: Boolean(token),
    retry: false,
  })

  const apiErr = error instanceof ApiError ? error : null
  const errRequiresPassword =
    apiErr?.status === 401 ||
    apiErr?.status === 403 ||
    Boolean(
      apiErr?.data &&
        typeof apiErr.data === 'object' &&
        (apiErr.data as { RequiresPassword?: boolean }).RequiresPassword,
    )

  const requiresPassword = Boolean(data?.RequiresPassword || errRequiresPassword)
  const shareInfo = data?.Share
  const items: BaseItemDto[] = data?.Items || []

  const handlePasswordSubmit = (e: React.FormEvent) => {
    e.preventDefault()
    setSubmittedPassword(passwordInput.trim())
  }

  return (
    <div className="min-h-screen bg-[var(--ambra-bg-canvas)] text-zinc-100">
      <header className="sticky top-0 z-20 border-b border-white/10 bg-[var(--ambra-bg-canvas)]/90 backdrop-blur-xl">
        <div className="mx-auto flex max-w-7xl items-center justify-between gap-4 px-4 py-3.5 lg:px-8">
          <div className="flex min-w-0 items-center gap-3">
            <AmbraLogo className="h-7 w-7 shrink-0" />
            <div className="min-w-0">
              <h1 className="truncate text-base font-bold text-white">
                {shareInfo?.Name || t('photoShare.publicAlbumTitle')}
              </h1>
              {Boolean(shareInfo?.ExpiresAt) && (
                <p className="flex items-center gap-1 text-[11px] text-zinc-400">
                  <Calendar className="h-3 w-3 text-amber-400" />
                  <span>
                    {t('photoShare.expiresAt', {
                      date: formatDateTime(normalizeTimestamp(shareInfo!.ExpiresAt!)),
                    })}
                  </span>
                </p>
              )}
            </div>
          </div>

          {!requiresPassword && items.length > 0 && (
            <span className="shrink-0 rounded-full border border-white/10 bg-white/[0.04] px-3 py-1 text-xs font-medium text-zinc-300">
              {t('photoShare.photoCount', { count: items.length })}
            </span>
          )}
        </div>
      </header>

      <main className="mx-auto max-w-7xl px-4 py-8 lg:px-8">
        {isLoading ? (
          <div className="flex h-64 items-center justify-center">
            <Loader2 className="h-7 w-7 animate-spin text-amber-400" />
          </div>
        ) : requiresPassword ? (
          <div className="mx-auto max-w-sm rounded-2xl border border-white/10 bg-[var(--ambra-bg-panel)] p-6 shadow-2xl">
            <div className="mx-auto mb-4 flex h-12 w-12 items-center justify-center rounded-2xl bg-amber-500/15 text-amber-400 ring-1 ring-amber-500/30">
              <Lock className="h-6 w-6" />
            </div>
            <h2 className="text-center text-base font-semibold text-white">
              {t('photoShare.passwordRequiredTitle')}
            </h2>
            <p className="mt-1 text-center text-xs text-zinc-400">
              {t('photoShare.passwordRequiredDesc')}
            </p>

            <form
              data-testid="photo-share-password-form"
              onSubmit={handlePasswordSubmit}
              className="mt-5 space-y-3"
            >
              <input
                type="password"
                data-testid="photo-share-password-input"
                value={passwordInput}
                onChange={(e) => setPasswordInput(e.target.value)}
                placeholder={t('photoShare.passwordPlaceholder')}
                className="w-full rounded-xl border border-white/12 bg-[var(--ambra-bg-elevated)] px-3.5 py-2.5 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
              />
              {submittedPassword && error && (
                <p className="text-xs text-red-400">{t('photoShare.invalidPassword')}</p>
              )}
              <button
                type="submit"
                data-testid="photo-share-unlock-btn"
                className="w-full rounded-xl bg-amber-500 px-4 py-2.5 text-sm font-semibold text-zinc-950 transition-colors hover:bg-amber-400"
              >
                {t('photoShare.unlockBtn')}
              </button>
            </form>
          </div>
        ) : error ? (
          <div
            data-testid="photo-share-error"
            className="mx-auto max-w-md rounded-2xl border border-red-500/25 bg-red-500/10 p-6 text-center"
          >
            <p className="text-sm font-semibold text-red-200">{t('photoShare.notFoundTitle')}</p>
            <p className="mt-1 text-xs text-red-300/80">
              {error instanceof Error ? error.message : t('photoShare.notFoundDesc')}
            </p>
          </div>
        ) : items.length === 0 ? (
          <div className="rounded-2xl border border-dashed border-white/12 bg-white/[0.02] py-20 text-center text-sm text-zinc-400">
            <ImageIcon className="mx-auto mb-3 h-8 w-8 text-zinc-600" />
            <p>{t('photoShare.emptyAlbum')}</p>
          </div>
        ) : (
          <div
            data-testid="photo-share-grid"
            className="grid grid-cols-2 gap-3 sm:grid-cols-3 md:grid-cols-4 lg:grid-cols-5"
          >
            {items.map((photo, idx) => {
              const src = getPhotoShareImageUrl(token, photo.Id, {
                maxWidth: 600,
              })
              return (
                <button
                  key={photo.Id}
                  type="button"
                  data-testid={`shared-photo-${photo.Id}`}
                  onClick={() => setLightboxIndex(idx)}
                  className="ambra-media-surface group relative aspect-square overflow-hidden rounded-xl border border-white/8 bg-zinc-900 text-left transition-all hover:border-amber-400/50"
                >
                  <img
                    src={src}
                    alt={photo.Name}
                    loading="lazy"
                    className="h-full w-full object-cover transition-transform duration-300 group-hover:scale-105"
                  />
                  <div className="absolute inset-x-0 bottom-0 bg-gradient-to-t from-black/80 via-black/30 to-transparent px-2.5 py-2">
                    <p className="truncate text-xs font-medium text-white">{photo.Name}</p>
                  </div>
                </button>
              )
            })}
          </div>
        )}
      </main>

      {lightboxIndex !== null && (
        <PhotoLightboxModal
          photos={items}
          activeIndex={lightboxIndex}
          onChangeIndex={setLightboxIndex}
          onClose={() => setLightboxIndex(null)}
          resolveImageUrl={(photo, zoomed) =>
            getPhotoShareImageUrl(token, photo.Id, {
              maxWidth: zoomed ? 3840 : 1920,
            })
          }
        />
      )}
    </div>
  )
}
