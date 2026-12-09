const CACHE_NAME = 'ambra-shell-v2'
const SHELL_ASSETS = ['./', './index.html', './favicon.svg', './manifest.webmanifest']
const STATIC_ASSET_RE = /\.(?:js|css|png|jpg|jpeg|webp|svg|ico|woff2?|wasm|webmanifest)$/i

function isCacheableResponse(response) {
  if (!response || !response.ok || response.type !== 'basic') return false
  const cacheControl = (response.headers.get('Cache-Control') || '').toLowerCase()
  if (cacheControl.includes('no-store') || cacheControl.includes('private')) {
    return false
  }
  return true
}

function hasApiKeyParam(url) {
  if (url.searchParams.has('api_key')) return true
  for (const key of url.searchParams.keys()) {
    if (key.toLowerCase() === 'api_key') return true
  }
  return false
}

function isBypassPath(pathname) {
  return (
    pathname.startsWith('/emby/') ||
    pathname.startsWith('/api/') ||
    pathname.startsWith('/socket') ||
    pathname.startsWith('/embywebsocket') ||
    pathname === '/Requests' ||
    pathname.startsWith('/Requests/') ||
    pathname === '/Discover' ||
    pathname.startsWith('/Discover/') ||
    pathname === '/Cast' ||
    pathname.startsWith('/Cast/') ||
    pathname === '/Books' ||
    pathname.startsWith('/Books/')
  )
}

self.addEventListener('install', (event) => {
  event.waitUntil(
    caches
      .open(CACHE_NAME)
      .then((cache) => cache.addAll(SHELL_ASSETS))
      .catch(() => undefined),
  )
  self.skipWaiting()
})

self.addEventListener('activate', (event) => {
  event.waitUntil(
    caches
      .keys()
      .then((keys) =>
        Promise.all(
          keys
            .filter((key) => key !== CACHE_NAME)
            .map((key) => caches.delete(key)),
        ),
      )
      .then(() => self.clients.claim()),
  )
})

self.addEventListener('fetch', (event) => {
  const { request } = event
  if (request.method !== 'GET') return

  // Bypass caching for any authenticated request
  if (
    request.headers.has('Authorization') ||
    request.headers.has('X-Emby-Token') ||
    request.headers.has('X-MediaBrowser-Token')
  ) {
    return
  }

  const url = new URL(request.url)
  if (url.origin !== self.location.origin) return

  // Bypass any request carrying an api_key query parameter
  if (hasApiKeyParam(url)) {
    return
  }

  // Always network-only for API, Emby, WebSocket, and feature endpoints
  if (isBypassPath(url.pathname)) {
    return
  }

  // Network-first for navigation requests and index.html so SPA deploys take effect immediately
  const isNavigation =
    request.mode === 'navigate' ||
    url.pathname.endsWith('/index.html') ||
    url.pathname === '/index.html'
  if (isNavigation) {
    event.respondWith(
      fetch(request)
        .then((response) => {
          if (isCacheableResponse(response)) {
            const copy = response.clone()
            void caches.open(CACHE_NAME).then((cache) => cache.put('./index.html', copy))
          }
          return response
        })
        .catch(() =>
          caches.match('./index.html').then((cached) => cached || Response.error()),
        ),
    )
    return
  }

  // Cache-first only for hashed immutable assets under /assets/
  if (url.pathname.includes('/assets/')) {
    event.respondWith(
      caches.match(request).then((cached) => {
        if (cached) return cached
        return fetch(request)
          .then((response) => {
            if (isCacheableResponse(response)) {
              const copy = response.clone()
              void caches.open(CACHE_NAME).then((cache) => cache.put(request, copy))
            }
            return response
          })
          .catch(() => cached || Response.error())
      }),
    )
    return
  }

  // Restrict fallback caching to safe static asset extensions only
  if (!STATIC_ASSET_RE.test(url.pathname)) {
    return
  }

  // Network-first with cache fallback for other static shell assets
  event.respondWith(
    fetch(request)
      .then((response) => {
        if (isCacheableResponse(response)) {
          const copy = response.clone()
          void caches.open(CACHE_NAME).then((cache) => cache.put(request, copy))
        }
        return response
      })
      .catch(() => caches.match(request).then((cached) => cached || Response.error())),
  )
})
