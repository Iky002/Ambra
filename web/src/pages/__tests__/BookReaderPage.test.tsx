import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, saveAuth } from '../../api/client'
import type { BookManifest, UserDto } from '../../api/types'
import { AuthProvider } from '../../context/AuthContext'
import { I18nProvider } from '../../i18n/I18nContext'
import { BookReaderPage } from '../BookReaderPage'

function seedReaderAuth(policy: NonNullable<UserDto['Policy']> = {}) {
  saveAuth({
    accessToken: 'secret-token-123',
    userId: 'user-1',
    serverId: 'srv-1',
    userName: 'reader',
    isAdmin: Boolean(policy.IsAdministrator),
    deviceId: 'dev-1',
  })
  vi.spyOn(api, 'getUser').mockResolvedValue({
    Id: 'user-1',
    Name: 'reader',
    ServerId: 'srv-1',
    Policy: policy,
  })
}

function renderBookReader(bookId = 'book-1') {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  return render(
    <QueryClientProvider client={qc}>
      <I18nProvider initialLocale="en-US">
        <AuthProvider>
          <MemoryRouter initialEntries={[`/book/${bookId}`]}>
            <Routes>
              <Route path="/book/:id" element={<BookReaderPage />} />
            </Routes>
          </MemoryRouter>
        </AuthProvider>
      </I18nProvider>
    </QueryClientProvider>,
  )
}

describe('BookReaderPage', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    localStorage.clear()
    localStorage.setItem('ambra_web_locale', 'en-US')
  })

  afterEach(() => {
    cleanup()
    localStorage.clear()
  })

  it('renders EPUB reader, rewrites embedded resource URLs to /emby/Books with auth token, restores saved progress, switches theme & font size, navigates chapters, and auto-saves 0..1 percent', async () => {
    seedReaderAuth({ IsAdministrator: false })

    const manifest: BookManifest = {
      id: 'epub-1',
      title: 'The Three-Body Problem',
      author: 'Liu Cixin',
      format: 'epub',
      page_count: 3,
      chapters: [
        { index: 0, title: 'Prologue', href: 'ch0.xhtml' },
        { index: 1, title: 'Chapter 1', href: 'ch1.xhtml' },
        { index: 2, title: 'Chapter 2', href: 'ch2.xhtml' },
      ],
      progress: {
        location: 'ch1.xhtml',
        page_index: 1,
        percent: 0.5,
      },
    }

    vi.spyOn(api, 'getBookManifest').mockResolvedValue(manifest)
    const epubPageSpy = vi.spyOn(api, 'getBookEpubPage').mockImplementation(async (_id, idx) => ({
      index: idx,
      title: manifest.chapters[idx].title,
      html: `<p>Content for chapter ${idx}</p><img data-testid="epub-img" src="/Books/epub-1/Resource/images/fig${idx}.png?size=lg" /><a data-testid="epub-res-link" href="/Books/epub-1/Resource/notes.html">Notes</a><img data-testid="ext-img" src="https://example.com/Books/epub-1/Resource/ext.png" />`,
    }))
    const saveProgressSpy = vi.spyOn(api, 'saveBookProgress').mockResolvedValue({
      progress: { location: 'ch2.xhtml', page_index: 2, percent: 1 },
    })

    renderBookReader('epub-1')

    // Should restore page_index = 1 from manifest.progress
    await waitFor(() => {
      expect(screen.getByTestId('epub-content').textContent).toContain('Content for chapter 1')
    })
    expect(epubPageSpy).toHaveBeenCalledWith('epub-1', 1)
    expect(screen.getByTestId('book-progress-badge').textContent).toContain('50%')

    // Embedded /Books/.../Resource/... URLs should rewrite to /emby/Books/.../Resource/... with api_key auth token while preserving query params
    const epubImg = screen.getByTestId('epub-img') as HTMLImageElement
    expect(epubImg.getAttribute('src')).toBe(
      '/emby/Books/epub-1/Resource/images/fig1.png?size=lg&api_key=secret-token-123',
    )
    const epubLink = screen.getByTestId('epub-res-link') as HTMLAnchorElement
    expect(epubLink.getAttribute('href')).toBe(
      '/emby/Books/epub-1/Resource/notes.html?api_key=secret-token-123',
    )
    const extImg = screen.getByTestId('ext-img') as HTMLImageElement
    expect(extImg.getAttribute('src')).toBe('https://example.com/Books/epub-1/Resource/ext.png')

    // Switch theme to sepia
    fireEvent.click(screen.getByTestId('book-theme-sepia'))
    expect(screen.getByTestId('book-reader-page').getAttribute('data-theme')).toBe('sepia')

    // Increase font size
    fireEvent.click(screen.getByTestId('book-font-inc'))
    expect(screen.getByTestId('book-font-size').textContent).toBe('20')

    // Open TOC and jump to chapter 2
    fireEvent.click(screen.getByTestId('book-toc-btn'))
    expect(screen.getByTestId('book-toc-drawer')).toBeTruthy()
    fireEvent.click(screen.getByTestId('book-toc-item-2'))

    await waitFor(() => {
      expect(screen.getByTestId('epub-content').textContent).toContain('Content for chapter 2')
    })

    // Auto-save should be triggered for chapter 2 with 0..1 percent
    await waitFor(() => {
      expect(saveProgressSpy).toHaveBeenCalledWith('epub-1', {
        location: 'ch2.xhtml',
        page_index: 2,
        percent: 1,
      })
    })

    // Keyboard ArrowLeft navigates back to chapter 1
    fireEvent.keyDown(window, { key: 'ArrowLeft' })
    await waitFor(() => {
      expect(screen.getByTestId('epub-content').textContent).toContain('Content for chapter 1')
    })
  })

  it('renders CBZ comic reader with single, double, webtoon modes, fit toggle, and scrubber', async () => {
    seedReaderAuth({ IsAdministrator: false })
    const manifest: BookManifest = {
      id: 'cbz-1',
      title: 'Akira Vol. 1',
      format: 'cbz',
      page_count: 5,
      chapters: [],
      progress: {
        location: 'page:2',
        page_index: 2,
        percent: 0.5,
      },
    }

    vi.spyOn(api, 'getBookManifest').mockResolvedValue(manifest)
    const saveProgressSpy = vi.spyOn(api, 'saveBookProgress').mockResolvedValue({
      progress: { location: 'page:3', page_index: 3, percent: 0.75 },
    })

    renderBookReader('cbz-1')

    await waitFor(() => {
      expect(screen.getByTestId('cbz-page-counter').textContent).toBe('3 / 5')
    })

    const primaryImg = screen.getByTestId('cbz-page-img-primary') as HTMLImageElement
    expect(primaryImg.src).toContain('/emby/Books/cbz-1/Page/2')

    // Switch to double page mode
    fireEvent.click(screen.getByTestId('cbz-mode-double'))
    expect(screen.getByTestId('cbz-page-img-secondary')).toBeTruthy()

    // Switch to webtoon strip mode
    fireEvent.click(screen.getByTestId('cbz-mode-webtoon'))
    const webtoonImgs = screen.getByTestId('cbz-webtoon-container').querySelectorAll('img')
    expect(webtoonImgs).toHaveLength(5)

    // Switch back to single and scrub to page 3
    fireEvent.click(screen.getByTestId('cbz-mode-single'))
    fireEvent.change(screen.getByTestId('cbz-page-scrubber'), { target: { value: '3' } })
    expect(screen.getByTestId('cbz-page-counter').textContent).toBe('4 / 5')

    await waitFor(() => {
      expect(saveProgressSpy).toHaveBeenCalledWith('cbz-1', {
        location: 'page:3',
        page_index: 3,
        percent: 0.75,
      })
    })
  })

  it('renders PDF reader iframe, hides download link when EnableContentDownloading is false, and saves progress', async () => {
    seedReaderAuth({ IsAdministrator: false, EnableContentDownloading: false })
    const manifest: BookManifest = {
      id: 'pdf-1',
      title: 'System Design Manual',
      format: 'pdf',
      page_count: 20,
      chapters: [],
    }

    vi.spyOn(api, 'getBookManifest').mockResolvedValue(manifest)
    const saveProgressSpy = vi.spyOn(api, 'saveBookProgress').mockResolvedValue({
      progress: { location: 'page:4', page_index: 4, percent: 0.2 },
    })

    renderBookReader('pdf-1')

    await waitFor(() => {
      expect(screen.getByTestId('pdf-viewer-iframe')).toBeTruthy()
    })

    const iframe = screen.getByTestId('pdf-viewer-iframe') as HTMLIFrameElement
    expect(iframe.src).toContain('/emby/Books/pdf-1/File')
    expect(iframe.src).not.toContain('download=1')
    expect(iframe.title).toBe('System Design Manual')
    expect(screen.getByTestId('pdf-open-new-tab')).toBeTruthy()
    expect(screen.queryByTestId('pdf-download-link')).toBeNull()

    fireEvent.change(screen.getByTestId('pdf-page-input'), { target: { value: '5' } })
    fireEvent.click(screen.getByTestId('pdf-save-progress-btn'))

    await waitFor(() => {
      expect(saveProgressSpy).toHaveBeenCalledWith('pdf-1', {
        location: 'page:4',
        page_index: 4,
        percent: 0.2,
      })
    })
  })

  it('renders PDF download link with ?download=1 when user has EnableContentDownloading', async () => {
    seedReaderAuth({ IsAdministrator: false, EnableContentDownloading: true })
    const manifest: BookManifest = {
      id: 'pdf-2',
      title: 'Distributed Systems',
      format: 'pdf',
      page_count: 10,
      chapters: [],
    }
    vi.spyOn(api, 'getBookManifest').mockResolvedValue(manifest)

    renderBookReader('pdf-2')

    const downloadLink = (await screen.findByTestId('pdf-download-link')) as HTMLAnchorElement
    expect(downloadLink.getAttribute('href')).toBe(
      '/emby/Books/pdf-2/File?download=1&api_key=secret-token-123',
    )
    const iframe = screen.getByTestId('pdf-viewer-iframe') as HTMLIFrameElement
    expect(iframe.getAttribute('src')).toBe('/emby/Books/pdf-2/File?api_key=secret-token-123')
  })
})
