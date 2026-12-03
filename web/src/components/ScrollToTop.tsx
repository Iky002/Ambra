import { useLayoutEffect, useRef } from 'react'
import { useLocation, useNavigationType } from 'react-router-dom'

const MAX_SCROLL_POSITIONS = 100
const scrollPositions = new Map<string, number>()

function recordScrollPosition(key: string, top: number) {
  if (scrollPositions.has(key)) {
    scrollPositions.delete(key)
  }
  scrollPositions.set(key, top)
  while (scrollPositions.size > MAX_SCROLL_POSITIONS) {
    const oldestKey = scrollPositions.keys().next().value
    if (oldestKey === undefined) break
    scrollPositions.delete(oldestKey)
  }
}

export function getScrollPositionsCount(): number {
  return scrollPositions.size
}

export function clearScrollPositions(): void {
  scrollPositions.clear()
}

function scrollWindowTo(top: number) {
  try {
    window.scrollTo({ top, left: 0, behavior: 'instant' as ScrollBehavior })
  } catch {
    window.scrollTo(0, top)
  }
  if (document.documentElement) {
    document.documentElement.scrollTop = top
  }
  if (document.body) {
    document.body.scrollTop = top
  }
}

function isAdminRoute(pathname: string): boolean {
  return pathname === '/admin' || pathname.startsWith('/admin/')
}

/**
 * Resets window scroll position to top on forward/replace route transitions
 * (e.g. clicking a movie card on HomePage to open ItemDetailPage), while
 * preserving scroll position on browser Back/Forward (POP) and across
 * in-place Admin Console tab switches (/admin/* -> /admin/*).
 */
export function ScrollToTop() {
  const location = useLocation()
  const navigationType = useNavigationType()
  const prevPathnameRef = useRef<string | null>(null)

  useLayoutEffect(() => {
    const key = location.key || `${location.pathname}${location.search}`
    const prevPathname = prevPathnameRef.current
    const isAdminTabSwitch =
      prevPathname !== null && isAdminRoute(prevPathname) && isAdminRoute(location.pathname)
    prevPathnameRef.current = location.pathname

    if (navigationType === 'POP' && scrollPositions.has(key)) {
      const savedTop = scrollPositions.get(key) ?? 0
      recordScrollPosition(key, savedTop)
      scrollWindowTo(savedTop)
    } else if (!isAdminTabSwitch) {
      scrollWindowTo(0)
    }

    return () => {
      const currentY =
        window.scrollY ||
        document.documentElement?.scrollTop ||
        document.body?.scrollTop ||
        0
      recordScrollPosition(key, currentY)
    }
  }, [location.key, location.pathname, location.search, navigationType])

  return null
}
