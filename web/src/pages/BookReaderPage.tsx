import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import {
  AlertCircle,
  ArrowLeft,
  BookOpen,
  Check,
  ChevronLeft,
  ChevronRight,
  Columns2,
  Download,
  ExternalLink,
  List,
  Loader2,
  Maximize2,
  Minimize2,
  Moon,
  Save,
  ScrollText,
  Square,
  Sun,
  X,
} from 'lucide-react'
import { useNavigate, useParams } from 'react-router-dom'
import {
  api,
  downloadAuthenticatedFile,
  getBookFileUrl,
  getBookPageImageUrl,
  isSameOriginUrl,
  openAuthenticatedFileInNewTab,
  resolveApiUrl,
} from '../api/client'
import type { BookManifest } from '../api/types'
import { isDemoMode } from '../demo/demoMode'
import { useAuth } from '../context/AuthContext'
import { useI18n } from '../i18n/I18nContext'

function rewriteEpubResourceUrls(html: string): string {
  if (!html || isDemoMode()) return html
  return html.replace(
    /\b(src|href)\s*=\s*(["'])([^"']+)\2/gi,
    (match, attr: string, quote: string, rawUrl: string) => {
      const trimmed = rawUrl.trim().replace(/&amp;/g, '&')
      let pathname = ''
      let normalized = trimmed
      if (trimmed.startsWith('/')) {
        if (trimmed.startsWith('//')) return match
        pathname = trimmed.split(/[?#]/)[0]
        if (/^\/Books\//i.test(pathname)) {
          normalized = `/emby${trimmed}`
        }
      } else if (/^https?:\/\//i.test(trimmed)) {
        if (!isSameOriginUrl(trimmed)) return match
        try {
          const parsed = new URL(trimmed)
          pathname = parsed.pathname
          if (/^\/Books\//i.test(pathname)) {
            parsed.pathname = `/emby${parsed.pathname}`
            normalized = parsed.toString()
          }
        } catch {
          return match
        }
      } else {
        return match
      }
      if (!/^\/(?:emby\/)?Books\/[^/]+\/Resource\//i.test(pathname)) {
        return match
      }
      const resolved = resolveApiUrl(normalized)
      return `${attr}=${quote}${resolved}${quote}`
    },
  )
}

function computeBookPercent(
  format: BookManifest['format'],
  targetIndex: number,
  totalCount: number,
): number {
  if (format === 'pdf') {
    return totalCount > 0 ? Math.min(1, Math.max(0, (targetIndex + 1) / totalCount)) : 0
  }
  if (totalCount <= 0) return 0
  if (totalCount === 1) return 1
  return Math.min(1, Math.max(0, targetIndex / (totalCount - 1)))
}

type EpubTheme = 'dark' | 'sepia' | 'light'
type CbzViewMode = 'single' | 'double' | 'webtoon'
type CbzFitMode = 'width' | 'height'

const BOOK_THEME_STORAGE_KEY = 'ambra_book_reader_theme'
const BOOK_FONT_SIZE_STORAGE_KEY = 'ambra_book_reader_font_size'
const MIN_FONT_SIZE = 14
const MAX_FONT_SIZE = 28

function loadStoredTheme(): EpubTheme {
  if (typeof window === 'undefined') return 'dark'
  try {
    const val = window.localStorage.getItem(BOOK_THEME_STORAGE_KEY)
    if (val === 'dark' || val === 'sepia' || val === 'light') return val
    return 'dark'
  } catch {
    return 'dark'
  }
}

function loadStoredFontSize(): number {
  if (typeof window === 'undefined') return 18
  try {
    const num = Number(window.localStorage.getItem(BOOK_FONT_SIZE_STORAGE_KEY))
    if (Number.isFinite(num) && num >= MIN_FONT_SIZE && num <= MAX_FONT_SIZE) return num
    return 18
  } catch {
    return 18
  }
}

const THEME_STYLES: Record<
  EpubTheme,
  { page: string; surface: string; prose: string; border: string; muted: string }
> = {
  dark: {
    page: 'bg-[#09090d] text-zinc-100',
    surface: 'bg-[#111118] text-zinc-100',
    prose: 'text-zinc-200 [&_a]:text-amber-400 [&_h1]:text-white [&_h2]:text-zinc-100',
    border: 'border-white/10',
    muted: 'text-zinc-400',
  },
  sepia: {
    page: 'bg-[#f4ecd8] text-[#3b2f2f]',
    surface: 'bg-[#fbf5e6] text-[#3b2f2f]',
    prose: 'text-[#3b2f2f] [&_a]:text-amber-800 [&_h1]:text-[#241914] [&_h2]:text-[#241914]',
    border: 'border-[#d6c7a1]',
    muted: 'text-[#6e5b4b]',
  },
  light: {
    page: 'bg-[#f4f4f5] text-[#18181b]',
    surface: 'bg-[#ffffff] text-[#18181b]',
    prose: 'text-[#27272a] [&_a]:text-[#b45309] [&_h1]:text-[#09090b] [&_h2]:text-[#18181b]',
    border: 'border-[#e4e4e7]',
    muted: 'text-[#71717a]',
  },
}

export function BookReaderPage() {
  const { id } = useParams<{ id: string }>()
  const navigate = useNavigate()
  const { user, isAdmin } = useAuth()
  const { t } = useI18n()
  const canDownload = isAdmin || Boolean(user?.Policy?.EnableContentDownloading)

  const [pageIndex, setPageIndex] = useState(0)
  const [restoredForId, setRestoredForId] = useState<string | null>(null)
  const [tocOpen, setTocOpen] = useState(false)
  const [theme, setTheme] = useState<EpubTheme>(() => loadStoredTheme())
  const [fontSize, setFontSize] = useState<number>(() => loadStoredFontSize())
  const [cbzViewMode, setCbzViewMode] = useState<CbzViewMode>('single')
  const [cbzFitMode, setCbzFitMode] = useState<CbzFitMode>('width')
  const [pdfPageInput, setPdfPageInput] = useState(1)
  const [savedNotice, setSavedNotice] = useState(false)
  const lastSavedKeyRef = useRef<string | null>(null)
  const savedNoticeTimerRef = useRef<number | null>(null)
  const mountedRef = useRef(true)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      if (savedNoticeTimerRef.current !== null) {
        window.clearTimeout(savedNoticeTimerRef.current)
        savedNoticeTimerRef.current = null
      }
    }
  }, [])

  const {
    data: manifest,
    isLoading: manifestLoading,
    isError: manifestError,
    error: manifestErrorObj,
  } = useQuery({
    queryKey: ['bookManifest', id],
    queryFn: () => api.getBookManifest(id!),
    enabled: Boolean(id),
  })

  const totalCount = useMemo(() => {
    if (!manifest) return 0
    if (manifest.format === 'epub') {
      return Math.max(manifest.chapters?.length || 0, manifest.page_count || 0)
    }
    return Math.max(0, manifest.page_count || 0)
  }, [manifest])

  const maxIndex = Math.max(0, totalCount - 1)

  // Restore saved progress once per book ID
  useEffect(() => {
    if (!manifest || !id || restoredForId === id) return
    const savedIndex = manifest.progress?.page_index ?? 0
    const clamped =
      totalCount > 0 ? Math.max(0, Math.min(totalCount - 1, savedIndex)) : Math.max(0, savedIndex)
    setPageIndex(clamped)
    setPdfPageInput(clamped + 1)
    setRestoredForId(id)
    lastSavedKeyRef.current = `${id}:${clamped}`
  }, [manifest, id, restoredForId, totalCount])

  const {
    data: epubPage,
    isLoading: epubPageLoading,
    isError: epubPageError,
  } = useQuery({
    queryKey: ['bookEpubPage', id, pageIndex],
    queryFn: () => api.getBookEpubPage(id!, pageIndex),
    enabled: Boolean(id && manifest?.format === 'epub' && restoredForId === id),
  })

  const persistProgress = useCallback(
    (targetIndex: number, force = false) => {
      if (!id || !manifest) return
      const saveKey = `${id}:${targetIndex}`
      if (!force && lastSavedKeyRef.current === saveKey) return
      lastSavedKeyRef.current = saveKey
      const percent = computeBookPercent(manifest.format, targetIndex, totalCount)
      const location =
        manifest.format === 'epub'
          ? manifest.chapters?.[targetIndex]?.href || `chapter:${targetIndex}`
          : `page:${targetIndex}`
      void api
        .saveBookProgress(id, {
          location,
          page_index: targetIndex,
          percent,
        })
        .then(() => {
          if (force && mountedRef.current) {
            setSavedNotice(true)
            if (savedNoticeTimerRef.current !== null) {
              window.clearTimeout(savedNoticeTimerRef.current)
            }
            savedNoticeTimerRef.current = window.setTimeout(() => {
              savedNoticeTimerRef.current = null
              if (mountedRef.current) {
                setSavedNotice(false)
              }
            }, 1800)
          }
        })
        .catch(() => undefined)
    },
    [id, manifest, totalCount],
  )

  // Auto-save progress when pageIndex changes (after initial restore)
  useEffect(() => {
    if (!id || !manifest || restoredForId !== id) return
    if (manifest.format === 'pdf') return
    const timer = window.setTimeout(() => {
      persistProgress(pageIndex, false)
    }, 350)
    return () => window.clearTimeout(timer)
  }, [id, manifest, restoredForId, pageIndex, persistProgress])

  // Persist theme & font size preferences
  const handleThemeChange = (next: EpubTheme) => {
    setTheme(next)
    try {
      window.localStorage.setItem(BOOK_THEME_STORAGE_KEY, next)
    } catch {
      // ignore storage errors
    }
  }

  const handleFontSizeDelta = (delta: number) => {
    setFontSize((prev) => {
      const next = Math.max(MIN_FONT_SIZE, Math.min(MAX_FONT_SIZE, prev + delta))
      try {
        window.localStorage.setItem(BOOK_FONT_SIZE_STORAGE_KEY, String(next))
      } catch {
        // ignore storage errors
      }
      return next
    })
  }

  const stepSize = manifest?.format === 'cbz' && cbzViewMode === 'double' ? 2 : 1

  const goPrev = useCallback(() => {
    setPageIndex((prev) => Math.max(0, prev - stepSize))
  }, [stepSize])

  const goNext = useCallback(() => {
    setPageIndex((prev) => Math.min(maxIndex, prev + stepSize))
  }, [maxIndex, stepSize])

  // Keyboard navigation (ArrowLeft / ArrowRight)
  useEffect(() => {
    if (!manifest || manifest.format === 'pdf') return
    if (manifest.format === 'cbz' && cbzViewMode === 'webtoon') return
    const handleKeyDown = (e: KeyboardEvent) => {
      const target = e.target as HTMLElement | null
      if (
        target &&
        (target.tagName === 'INPUT' ||
          target.tagName === 'TEXTAREA' ||
          target.tagName === 'SELECT' ||
          target.isContentEditable)
      ) {
        return
      }
      if (e.key === 'ArrowLeft') {
        e.preventDefault()
        goPrev()
      } else if (e.key === 'ArrowRight') {
        e.preventDefault()
        goNext()
      }
    }
    window.addEventListener('keydown', handleKeyDown)
    return () => window.removeEventListener('keydown', handleKeyDown)
  }, [manifest, cbzViewMode, goPrev, goNext])

  const progressPercent = manifest
    ? Math.round(computeBookPercent(manifest.format, pageIndex, totalCount) * 100)
    : 0
  const epubHtml = useMemo(
    () => (epubPage?.html ? rewriteEpubResourceUrls(epubPage.html) : ''),
    [epubPage?.html],
  )

  if (manifestLoading) {
    return (
      <div
        data-testid="book-reader-loading"
        className="ambra-media-surface flex min-h-screen items-center justify-center bg-[#09090d] text-zinc-300"
      >
        <div className="flex items-center gap-3 text-sm">
          <Loader2 className="h-5 w-5 animate-spin text-amber-400" />
          <span>{t('bookReader.loading')}</span>
        </div>
      </div>
    )
  }

  if (manifestError || !manifest || !id) {
    return (
      <div
        data-testid="book-reader-error"
        className="ambra-media-surface flex min-h-screen flex-col items-center justify-center gap-4 bg-[#09090d] px-4 text-center text-zinc-200"
      >
        <AlertCircle className="h-10 w-10 text-red-400" />
        <p className="text-sm text-zinc-300">
          {manifestErrorObj instanceof Error
            ? manifestErrorObj.message
            : t('bookReader.loadFailed')}
        </p>
        <button
          type="button"
          onClick={() => navigate(-1)}
          className="inline-flex items-center gap-2 rounded-xl bg-amber-500 px-4 py-2 text-xs font-semibold text-zinc-950 hover:bg-amber-400"
        >
          <ArrowLeft className="h-4 w-4" />
          <span>{t('bookReader.back')}</span>
        </button>
      </div>
    )
  }

  const isDarkReader = manifest.format !== 'epub' || theme === 'dark'
  const activeTheme = manifest.format === 'epub' ? THEME_STYLES[theme] : THEME_STYLES.dark
  const pdfUrl = getBookFileUrl(id)
  const pdfPageHash = pdfPageInput > 1 ? `#page=${pdfPageInput}` : ''
  const pdfIframeUrl = `${pdfUrl}${pdfPageHash}`
  const pdfOpenHref = `/emby/Books/${encodeURIComponent(id)}/File${pdfPageHash}`
  const pdfDownloadPath = `/emby/Books/${encodeURIComponent(id)}/File?download=1`

  return (
    <div
      data-testid="book-reader-page"
      data-format={manifest.format}
      data-theme={manifest.format === 'epub' ? theme : 'dark'}
      className={`${isDarkReader ? 'ambra-media-surface ' : ''}flex min-h-screen flex-col ${activeTheme.page}`}
    >
      {/* Top Toolbar */}
      <header
        className={`sticky top-0 z-30 flex h-14 items-center justify-between gap-3 border-b px-3 backdrop-blur-xl sm:px-5 ${activeTheme.border} ${
          manifest.format === 'epub' && theme !== 'dark'
            ? theme === 'sepia'
              ? 'bg-[#efe4ca]/95'
              : 'bg-white/95'
            : 'bg-[#0d0d14]/95'
        }`}
      >
        <div className="flex min-w-0 items-center gap-2.5">
          <button
            type="button"
            data-testid="book-back-btn"
            onClick={() => navigate(-1)}
            aria-label={t('bookReader.back')}
            className="rounded-lg p-1.5 opacity-80 transition-colors hover:bg-black/10 hover:opacity-100"
          >
            <ArrowLeft className="h-4 w-4" />
          </button>

          {manifest.format === 'epub' && (
            <button
              type="button"
              data-testid="book-toc-btn"
              onClick={() => setTocOpen((v) => !v)}
              aria-label={t('bookReader.toc')}
              title={t('bookReader.toc')}
              className={`rounded-lg p-1.5 transition-colors ${
                tocOpen ? 'bg-amber-500 text-zinc-950' : 'hover:bg-black/10'
              }`}
            >
              <List className="h-4 w-4" />
            </button>
          )}

          <div className="min-w-0">
            <div className="flex items-center gap-2">
              <h1 className="truncate text-sm font-semibold">{manifest.title}</h1>
              <span className="shrink-0 rounded bg-amber-500/20 px-1.5 py-0.5 font-mono text-[10px] font-semibold uppercase text-amber-500">
                {manifest.format}
              </span>
            </div>
            {manifest.author && (
              <p className={`truncate text-[11px] ${activeTheme.muted}`}>{manifest.author}</p>
            )}
          </div>
        </div>

        {/* Right Controls */}
        <div className="flex shrink-0 items-center gap-1.5 sm:gap-2">
          {/* EPUB Controls: Font Size + Theme Switcher */}
          {manifest.format === 'epub' && (
            <>
              <div className="flex items-center rounded-lg border border-current/15 px-1 py-0.5">
                <button
                  type="button"
                  data-testid="book-font-dec"
                  disabled={fontSize <= MIN_FONT_SIZE}
                  onClick={() => handleFontSizeDelta(-2)}
                  aria-label={t('bookReader.fontSmaller')}
                  className="rounded px-1.5 py-0.5 text-xs font-semibold hover:bg-black/10 disabled:opacity-35"
                >
                  A-
                </button>
                <span
                  data-testid="book-font-size"
                  className="px-1 font-mono text-[11px] opacity-75"
                >
                  {fontSize}
                </span>
                <button
                  type="button"
                  data-testid="book-font-inc"
                  disabled={fontSize >= MAX_FONT_SIZE}
                  onClick={() => handleFontSizeDelta(2)}
                  aria-label={t('bookReader.fontLarger')}
                  className="rounded px-1.5 py-0.5 text-xs font-semibold hover:bg-black/10 disabled:opacity-35"
                >
                  A+
                </button>
              </div>

              <div className="flex items-center gap-1 rounded-lg border border-current/15 p-0.5">
                <button
                  type="button"
                  data-testid="book-theme-dark"
                  onClick={() => handleThemeChange('dark')}
                  title={t('bookReader.themeDark')}
                  aria-pressed={theme === 'dark'}
                  className={`rounded-md p-1 transition-colors ${
                    theme === 'dark' ? 'bg-amber-500 text-zinc-950' : 'opacity-70 hover:opacity-100'
                  }`}
                >
                  <Moon className="h-3.5 w-3.5" />
                </button>
                <button
                  type="button"
                  data-testid="book-theme-sepia"
                  onClick={() => handleThemeChange('sepia')}
                  title={t('bookReader.themeSepia')}
                  aria-pressed={theme === 'sepia'}
                  className={`shrink-0 whitespace-nowrap rounded-md px-1.5 py-0.5 text-[11px] font-medium transition-colors ${
                    theme === 'sepia'
                      ? 'bg-amber-500 text-zinc-950'
                      : 'opacity-70 hover:opacity-100'
                  }`}
                >
                  {t('bookReader.themeSepiaShort')}
                </button>
                <button
                  type="button"
                  data-testid="book-theme-light"
                  onClick={() => handleThemeChange('light')}
                  title={t('bookReader.themeLight')}
                  aria-pressed={theme === 'light'}
                  className={`rounded-md p-1 transition-colors ${
                    theme === 'light'
                      ? 'bg-amber-500 text-zinc-950'
                      : 'opacity-70 hover:opacity-100'
                  }`}
                >
                  <Sun className="h-3.5 w-3.5" />
                </button>
              </div>
            </>
          )}

          {/* CBZ Controls: View Mode + Fit Mode */}
          {manifest.format === 'cbz' && (
            <>
              <div className="flex shrink-0 items-center gap-1 rounded-lg border border-white/15 bg-white/5 p-0.5">
                <button
                  type="button"
                  data-testid="cbz-mode-single"
                  onClick={() => setCbzViewMode('single')}
                  title={t('bookReader.modeSingle')}
                  aria-pressed={cbzViewMode === 'single'}
                  className={`inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-md px-2 py-1 text-xs ${
                    cbzViewMode === 'single'
                      ? 'bg-amber-500 font-semibold text-zinc-950'
                      : 'text-zinc-300 hover:bg-white/10'
                  }`}
                >
                  <Square className="h-3.5 w-3.5 shrink-0" />
                  <span className="hidden md:inline">{t('bookReader.modeSingle')}</span>
                </button>
                <button
                  type="button"
                  data-testid="cbz-mode-double"
                  onClick={() => setCbzViewMode('double')}
                  title={t('bookReader.modeDouble')}
                  aria-pressed={cbzViewMode === 'double'}
                  className={`inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-md px-2 py-1 text-xs ${
                    cbzViewMode === 'double'
                      ? 'bg-amber-500 font-semibold text-zinc-950'
                      : 'text-zinc-300 hover:bg-white/10'
                  }`}
                >
                  <Columns2 className="h-3.5 w-3.5 shrink-0" />
                  <span className="hidden md:inline">{t('bookReader.modeDouble')}</span>
                </button>
                <button
                  type="button"
                  data-testid="cbz-mode-webtoon"
                  onClick={() => setCbzViewMode('webtoon')}
                  title={t('bookReader.modeWebtoon')}
                  aria-pressed={cbzViewMode === 'webtoon'}
                  className={`inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-md px-2 py-1 text-xs ${
                    cbzViewMode === 'webtoon'
                      ? 'bg-amber-500 font-semibold text-zinc-950'
                      : 'text-zinc-300 hover:bg-white/10'
                  }`}
                >
                  <ScrollText className="h-3.5 w-3.5 shrink-0" />
                  <span className="hidden md:inline">{t('bookReader.modeWebtoon')}</span>
                </button>
              </div>

              <button
                type="button"
                data-testid="cbz-fit-toggle"
                onClick={() => setCbzFitMode((m) => (m === 'width' ? 'height' : 'width'))}
                title={
                  cbzFitMode === 'width' ? t('bookReader.fitHeight') : t('bookReader.fitWidth')
                }
                className="inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-lg border border-white/15 bg-white/5 px-2.5 py-1 text-xs text-zinc-200 hover:bg-white/10"
              >
                {cbzFitMode === 'width' ? (
                  <Maximize2 className="h-3.5 w-3.5 shrink-0" />
                ) : (
                  <Minimize2 className="h-3.5 w-3.5 shrink-0" />
                )}
                <span className="hidden sm:inline">
                  {cbzFitMode === 'width' ? t('bookReader.fitWidth') : t('bookReader.fitHeight')}
                </span>
              </button>
            </>
          )}

          {/* PDF Controls */}
          {manifest.format === 'pdf' && (
            <div className="flex shrink-0 items-center gap-1.5">
              <div className="flex items-center gap-1 rounded-lg border border-white/15 bg-white/5 px-2 py-1 text-xs">
                <label htmlFor="pdf-page-input" className="sr-only whitespace-nowrap text-zinc-400 sm:not-sr-only">
                  {t('bookReader.pageShort')}
                </label>
                <input
                  id="pdf-page-input"
                  data-testid="pdf-page-input"
                  type="number"
                  min={1}
                  max={Math.max(1, totalCount || 9999)}
                  value={pdfPageInput}
                  onChange={(e) => {
                    const v = Math.max(1, Number(e.target.value) || 1)
                    setPdfPageInput(v)
                    setPageIndex(v - 1)
                  }}
                  className="w-12 rounded bg-black/40 px-1.5 py-0.5 text-center font-mono text-xs text-zinc-100 focus:outline-none"
                />
                <button
                  type="button"
                  data-testid="pdf-save-progress-btn"
                  title={savedNotice ? t('bookReader.saved') : t('bookReader.saveProgress')}
                  aria-label={savedNotice ? t('bookReader.saved') : t('bookReader.saveProgress')}
                  onClick={() => persistProgress(Math.max(0, pdfPageInput - 1), true)}
                  className="inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-md bg-amber-500 px-2 py-0.5 text-[11px] font-semibold text-zinc-950 hover:bg-amber-400"
                >
                  {savedNotice ? <Check className="h-3 w-3 shrink-0" /> : <Save className="h-3 w-3 shrink-0" />}
                  <span className="hidden sm:inline">{savedNotice ? t('bookReader.saved') : t('bookReader.saveProgress')}</span>
                </button>
              </div>
              <a
                href={pdfOpenHref}
                target="_blank"
                rel="noopener noreferrer"
                data-testid="pdf-open-new-tab"
                onClick={(e) => {
                  e.preventDefault()
                  void openAuthenticatedFileInNewTab(
                    `/emby/Books/${encodeURIComponent(id)}/File`,
                    pdfPageHash || undefined,
                  ).catch(() => undefined)
                }}
                className="inline-flex items-center gap-1 rounded-lg border border-white/15 bg-white/5 px-2.5 py-1.5 text-xs text-zinc-200 hover:bg-white/10"
                title={t('bookReader.openInNewTab')}
              >
                <ExternalLink className="h-3.5 w-3.5" />
                <span className="hidden sm:inline">{t('bookReader.openInNewTab')}</span>
              </a>
              {canDownload && (
                <a
                  href={pdfDownloadPath}
                  download
                  data-testid="pdf-download-link"
                  onClick={(e) => {
                    e.preventDefault()
                    void downloadAuthenticatedFile(
                      pdfDownloadPath,
                      `${manifest.title || id}.pdf`,
                    ).catch(() => undefined)
                  }}
                  className="inline-flex items-center gap-1 rounded-lg border border-white/15 bg-white/5 px-2.5 py-1.5 text-xs text-zinc-200 hover:bg-white/10"
                  title={t('bookReader.download')}
                >
                  <Download className="h-3.5 w-3.5" />
                </a>
              )}
            </div>
          )}

          {totalCount > 0 && manifest.format !== 'pdf' && (
            <span
              data-testid="book-progress-badge"
              className={`hidden font-mono text-xs sm:inline ${activeTheme.muted}`}
            >
              {pageIndex + 1}/{totalCount} ({progressPercent}%)
            </span>
          )}
        </div>
      </header>

      {/* EPUB TOC Sidebar Drawer */}
      {manifest.format === 'epub' && tocOpen && (
        <div
          data-testid="book-toc-drawer"
          className={`fixed inset-y-14 left-0 z-40 w-72 max-w-[85vw] overflow-y-auto border-r p-3 shadow-2xl ${activeTheme.surface} ${activeTheme.border}`}
        >
          <div className="mb-2 flex items-center justify-between border-b border-current/10 pb-2">
            <div className="flex items-center gap-2">
              <BookOpen className="h-4 w-4 text-amber-500" />
              <span className="text-xs font-semibold uppercase tracking-wider">
                {t('bookReader.toc')}
              </span>
            </div>
            <button
              type="button"
              onClick={() => setTocOpen(false)}
              aria-label={t('common.close')}
              className="rounded p-1 hover:bg-black/10"
            >
              <X className="h-4 w-4" />
            </button>
          </div>

          <div className="space-y-1">
            {(manifest.chapters || []).map((ch) => {
              const active = ch.index === pageIndex
              return (
                <button
                  key={`${ch.index}-${ch.href || ch.title}`}
                  type="button"
                  data-testid={`book-toc-item-${ch.index}`}
                  onClick={() => {
                    setPageIndex(ch.index)
                    setTocOpen(false)
                  }}
                  className={`block w-full truncate rounded-lg px-2.5 py-2 text-left text-xs transition-colors ${
                    active
                      ? 'bg-amber-500/20 font-semibold text-amber-500'
                      : 'hover:bg-black/10'
                  }`}
                >
                  {ch.title || t('bookReader.chapterNumber', { index: ch.index + 1 })}
                </button>
              )
            })}
          </div>
        </div>
      )}

      {/* Main Content Area */}
      <main className="flex flex-1 flex-col">
        {/* EPUB Reader */}
        {manifest.format === 'epub' && (
          <div className="mx-auto flex w-full max-w-3xl flex-1 flex-col px-4 py-8 sm:px-8">
            {epubPageLoading ? (
              <div className="flex flex-1 items-center justify-center py-20">
                <Loader2 className="h-6 w-6 animate-spin text-amber-500" />
              </div>
            ) : epubPageError || !epubPage ? (
              <div className="flex flex-1 flex-col items-center justify-center gap-2 py-20 text-sm opacity-75">
                <AlertCircle className="h-6 w-6 text-red-400" />
                <span>{t('bookReader.chapterLoadFailed')}</span>
              </div>
            ) : (
              <article
                data-testid="epub-content"
                style={{ fontSize: `${fontSize}px`, lineHeight: 1.8 }}
                className={`flex-1 rounded-2xl border p-6 shadow-sm sm:p-10 ${activeTheme.surface} ${activeTheme.border} ${activeTheme.prose}`}
              >
                {epubPage.title && (
                  <h2 className="mb-6 border-b border-current/10 pb-3 text-xl font-bold">
                    {epubPage.title}
                  </h2>
                )}
                <div
                  className="space-y-4 break-words [&>p]:mb-4"
                  dangerouslySetInnerHTML={{ __html: epubHtml }}
                />
              </article>
            )}

            {/* Chapter Prev / Next Navigation */}
            <div className="mt-6 flex items-center justify-between gap-4">
              <button
                type="button"
                data-testid="book-prev-btn"
                disabled={pageIndex <= 0}
                onClick={goPrev}
                className={`inline-flex items-center gap-1.5 rounded-xl border px-4 py-2.5 text-xs font-medium transition-colors disabled:opacity-35 ${activeTheme.surface} ${activeTheme.border}`}
              >
                <ChevronLeft className="h-4 w-4" />
                <span>{t('bookReader.prevChapter')}</span>
              </button>

              <span className={`font-mono text-xs ${activeTheme.muted}`}>
                {pageIndex + 1} / {Math.max(1, totalCount)}
              </span>

              <button
                type="button"
                data-testid="book-next-btn"
                disabled={pageIndex >= maxIndex}
                onClick={goNext}
                className={`inline-flex items-center gap-1.5 rounded-xl border px-4 py-2.5 text-xs font-medium transition-colors disabled:opacity-35 ${activeTheme.surface} ${activeTheme.border}`}
              >
                <span>{t('bookReader.nextChapter')}</span>
                <ChevronRight className="h-4 w-4" />
              </button>
            </div>
          </div>
        )}

        {/* CBZ Comic Reader */}
        {manifest.format === 'cbz' && (
          <div className="flex flex-1 flex-col items-center">
            {cbzViewMode === 'webtoon' ? (
              <div
                data-testid="cbz-webtoon-container"
                className="mx-auto flex w-full max-w-4xl flex-col items-center gap-1 px-2 py-4"
              >
                {Array.from({ length: totalCount }, (_, idx) => (
                  <img
                    key={idx}
                    src={getBookPageImageUrl(id, idx)}
                    alt={t('bookReader.pageAlt', { page: idx + 1 })}
                    loading="lazy"
                    onClick={() => setPageIndex(idx)}
                    className={
                      cbzFitMode === 'height'
                        ? 'max-h-[calc(100vh-5rem)] w-auto object-contain'
                        : 'w-full max-w-4xl object-contain'
                    }
                  />
                ))}
              </div>
            ) : (
              <div
                data-testid="cbz-page-stage"
                className="flex flex-1 items-center justify-center gap-2 overflow-auto px-4 py-4"
              >
                {totalCount > 0 && (
                  <img
                    data-testid="cbz-page-img-primary"
                    src={getBookPageImageUrl(id, pageIndex)}
                    alt={t('bookReader.pageAlt', { page: pageIndex + 1 })}
                    className={
                      cbzFitMode === 'height'
                        ? 'max-h-[calc(100vh-9.5rem)] w-auto rounded-lg object-contain shadow-xl'
                        : cbzViewMode === 'double'
                          ? 'w-[48%] max-w-2xl rounded-lg object-contain shadow-xl'
                          : 'w-full max-w-4xl rounded-lg object-contain shadow-xl'
                    }
                  />
                )}
                {cbzViewMode === 'double' && pageIndex + 1 < totalCount && (
                  <img
                    data-testid="cbz-page-img-secondary"
                    src={getBookPageImageUrl(id, pageIndex + 1)}
                    alt={t('bookReader.pageAlt', { page: pageIndex + 2 })}
                    className={
                      cbzFitMode === 'height'
                        ? 'max-h-[calc(100vh-9.5rem)] w-auto rounded-lg object-contain shadow-xl'
                        : 'w-[48%] max-w-2xl rounded-lg object-contain shadow-xl'
                    }
                  />
                )}
              </div>
            )}

            {/* Bottom CBZ Scrubber Bar */}
            {totalCount > 0 && (
              <div className="sticky bottom-0 z-20 flex w-full items-center justify-center gap-3 border-t border-white/10 bg-[#0d0d14]/95 px-4 py-2.5 backdrop-blur-xl">
                <button
                  type="button"
                  data-testid="book-prev-btn"
                  disabled={pageIndex <= 0}
                  onClick={goPrev}
                  aria-label={t('bookReader.prevPage')}
                  className="rounded-lg bg-white/10 p-1.5 text-zinc-200 hover:bg-white/20 disabled:opacity-35"
                >
                  <ChevronLeft className="h-4 w-4" />
                </button>

                <input
                  type="range"
                  data-testid="cbz-page-scrubber"
                  aria-label={t('bookReader.pageScrubber')}
                  min={0}
                  max={maxIndex}
                  step={1}
                  value={pageIndex}
                  onChange={(e) => setPageIndex(Number(e.target.value))}
                  className="h-1.5 w-full max-w-lg cursor-pointer accent-amber-500"
                />

                <span
                  data-testid="cbz-page-counter"
                  className="shrink-0 font-mono text-xs text-zinc-300"
                >
                  {pageIndex + 1} / {totalCount}
                </span>

                <button
                  type="button"
                  data-testid="book-next-btn"
                  disabled={pageIndex >= maxIndex}
                  onClick={goNext}
                  aria-label={t('bookReader.nextPage')}
                  className="rounded-lg bg-white/10 p-1.5 text-zinc-200 hover:bg-white/20 disabled:opacity-35"
                >
                  <ChevronRight className="h-4 w-4" />
                </button>
              </div>
            )}
          </div>
        )}

        {/* PDF Viewer */}
        {manifest.format === 'pdf' && (
          <div className="flex flex-1 flex-col">
            <iframe
              data-testid="pdf-viewer-iframe"
              src={pdfIframeUrl}
              title={manifest.title}
              className="h-[calc(100vh-3.5rem)] w-full flex-1 border-0 bg-white"
            />
          </div>
        )}
      </main>
    </div>
  )
}
