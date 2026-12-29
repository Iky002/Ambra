import { useEffect, useState } from 'react'
import {
  Calendar,
  ChevronLeft,
  ChevronRight,
  Info,
  Pause,
  Play,
  X,
  ZoomIn,
  ZoomOut,
} from 'lucide-react'
import { getImageUrl } from '../api/client'
import type { BaseItemDto } from '../api/types'
import { useI18n } from '../i18n/I18nContext'

interface PhotoLightboxModalProps {
  photos: BaseItemDto[]
  activeIndex: number
  onChangeIndex: (index: number) => void
  onClose: () => void
  resolveImageUrl?: (photo: BaseItemDto, zoomed: boolean) => string
}

export function PhotoLightboxModal({
  photos,
  activeIndex,
  onChangeIndex,
  onClose,
  resolveImageUrl,
}: PhotoLightboxModalProps) {
  const { t, formatDateTime } = useI18n()
  const [zoomed, setZoomed] = useState(false)
  const [slideshow, setSlideshow] = useState(false)
  const [showInfo, setShowInfo] = useState(true)

  const total = photos.length
  const safeIdx = Math.max(0, Math.min(total - 1, activeIndex))
  const photo = photos[safeIdx]

  useEffect(() => {
    setZoomed(false)
  }, [safeIdx])

  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        onClose()
      } else if (e.key === 'ArrowRight' && total > 1) {
        onChangeIndex((safeIdx + 1) % total)
      } else if (e.key === 'ArrowLeft' && total > 1) {
        onChangeIndex((safeIdx - 1 + total) % total)
      } else if (e.key === ' ') {
        e.preventDefault()
        setSlideshow((prev) => !prev)
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [onClose, onChangeIndex, safeIdx, total])

  useEffect(() => {
    if (!slideshow || total <= 1) return
    const timer = window.setInterval(() => {
      onChangeIndex((safeIdx + 1) % total)
    }, 4000)
    return () => window.clearInterval(timer)
  }, [slideshow, safeIdx, total, onChangeIndex])

  if (!photo) return null

  const imgSrc = resolveImageUrl
    ? resolveImageUrl(photo, zoomed)
    : getImageUrl(photo.Id, 'Primary', {
        maxWidth: zoomed ? 3840 : 1920,
        tag: photo.ImageTags?.Primary,
      })

  return (
    <div
      role="dialog"
      aria-modal="true"
      aria-label={photo.Name}
      data-testid="photo-lightbox-modal"
      className="ambra-media-surface fixed inset-0 z-50 flex flex-col bg-black/95 backdrop-blur-md"
    >
      {/* Top Toolbar */}
      <div className="flex items-center justify-between gap-3 border-b border-white/10 bg-zinc-950/75 px-4 py-3">
        <div className="min-w-0">
          <p className="truncate text-sm font-semibold text-zinc-100">{photo.Name}</p>
          <p className="text-[11px] font-mono text-zinc-400">
            {safeIdx + 1} / {total}
          </p>
        </div>

        <div className="flex items-center gap-1.5">
          <button
            type="button"
            data-testid="lightbox-zoom-btn"
            onClick={() => setZoomed((z) => !z)}
            aria-label={zoomed ? t('photo.zoomOut') : t('photo.zoomIn')}
            className="inline-flex items-center gap-1 rounded-lg border border-white/12 bg-white/[0.06] px-2.5 py-1.5 text-xs font-medium text-zinc-200 transition-colors hover:bg-white/12"
          >
            {zoomed ? <ZoomOut className="h-4 w-4" /> : <ZoomIn className="h-4 w-4" />}
            <span>{zoomed ? '2x' : '1x'}</span>
          </button>

          {total > 1 && (
            <button
              type="button"
              data-testid="lightbox-slideshow-btn"
              onClick={() => setSlideshow((s) => !s)}
              className={`inline-flex items-center gap-1 rounded-lg border px-2.5 py-1.5 text-xs font-medium transition-colors ${
                slideshow
                  ? 'border-amber-400/50 bg-amber-500/20 text-amber-200'
                  : 'border-white/12 bg-white/[0.06] text-zinc-200 hover:bg-white/12'
              }`}
            >
              {slideshow ? <Pause className="h-4 w-4" /> : <Play className="h-4 w-4" />}
              <span className="hidden sm:inline">
                {slideshow ? t('photo.pauseSlideshow') : t('photo.startSlideshow')}
              </span>
            </button>
          )}

          <button
            type="button"
            onClick={() => setShowInfo((v) => !v)}
            aria-label={t('photo.toggleExif')}
            className={`rounded-lg border p-1.5 transition-colors ${
              showInfo
                ? 'border-amber-400/40 bg-amber-500/15 text-amber-300'
                : 'border-white/12 bg-white/[0.06] text-zinc-300 hover:bg-white/12'
            }`}
          >
            <Info className="h-4 w-4" />
          </button>

          <button
            type="button"
            data-testid="lightbox-close-btn"
            onClick={onClose}
            aria-label={t('common.close')}
            className="rounded-lg border border-white/12 bg-white/[0.06] p-1.5 text-zinc-200 transition-colors hover:bg-white/15"
          >
            <X className="h-4 w-4" />
          </button>
        </div>
      </div>

      {/* Main Image Area */}
      <div className="relative flex flex-1 items-center justify-center overflow-auto p-4">
        {total > 1 && (
          <button
            type="button"
            data-testid="lightbox-prev-btn"
            onClick={() => onChangeIndex((safeIdx - 1 + total) % total)}
            aria-label={t('common.prev')}
            className="absolute left-3 top-1/2 z-10 -translate-y-1/2 rounded-full border border-white/15 bg-black/60 p-2.5 text-zinc-100 backdrop-blur-md transition-colors hover:bg-black/80"
          >
            <ChevronLeft className="h-5 w-5" />
          </button>
        )}

        <img
          src={imgSrc}
          alt={photo.Name}
          data-testid="lightbox-image"
          onClick={() => setZoomed((z) => !z)}
          className={`max-h-full max-w-full cursor-zoom-in rounded-lg object-contain transition-transform duration-300 ${
            zoomed ? 'scale-150 cursor-zoom-out sm:scale-200' : 'scale-100'
          }`}
        />

        {total > 1 && (
          <button
            type="button"
            data-testid="lightbox-next-btn"
            onClick={() => onChangeIndex((safeIdx + 1) % total)}
            aria-label={t('common.next')}
            className="absolute right-3 top-1/2 z-10 -translate-y-1/2 rounded-full border border-white/15 bg-black/60 p-2.5 text-zinc-100 backdrop-blur-md transition-colors hover:bg-black/80"
          >
            <ChevronRight className="h-5 w-5" />
          </button>
        )}
      </div>

      {/* EXIF / Metadata Footer */}
      {showInfo && (photo.Overview || photo.PremiereDate) && (
        <div
          data-testid="lightbox-exif-bar"
          className="border-t border-white/10 bg-zinc-950/85 px-5 py-3 text-xs text-zinc-300"
        >
          <div className="mx-auto flex max-w-4xl flex-wrap items-center justify-between gap-3">
            {photo.Overview && <p className="text-zinc-200">{photo.Overview}</p>}
            {photo.PremiereDate && (
              <span className="inline-flex items-center gap-1.5 font-mono text-[11px] text-zinc-400">
                <Calendar className="h-3.5 w-3.5 text-amber-400" />
                {formatDateTime(photo.PremiereDate)}
              </span>
            )}
          </div>
        </div>
      )}
    </div>
  )
}
