/**
 * 字幕异步提取轮询加载器：
 * - 大体积 MKV 内封字幕（尤其是 Blu-ray PGS .sup）首次提取可能超过反代 60s 超时；
 * - 服务端在 `?async=1` 下超过等待窗口返回 HTTP 202 Accepted，同时后台 singleflight 持续提取；
 * - 本模块在收到 202 或反代 504/502/503 时按 Retry-After 自动退避轮询，直至提取完成返回 200，
 *   并在切换字幕/销毁播放器时通过 AbortSignal 立即取消。
 */

export interface SubtitleFetchOptions {
  signal?: AbortSignal
  /** 进入后台提取轮询时触发（可用于展示温和加载提示而非报错） */
  onExtracting?: () => void
  /** 最大总等待时长（默认 310s，覆盖服务端 5 分钟 FFmpeg 提取上限） */
  maxWaitMs?: number
  /** 自定义重试间隔覆盖（主要用于单元测试加速） */
  retryDelayMs?: number
  /** 自定义 fetch 实现 */
  fetchImpl?: typeof fetch
}

const DEFAULT_MAX_WAIT_MS = 310_000
const DEFAULT_202_RETRY_MS = 2_000
const DEFAULT_5XX_RETRY_MS = 3_000
const MIN_RETRY_MS = 1_000
const MAX_RETRY_MS = 5_000

const RETRYABLE_EXTRACT_STATUSES = new Set([202, 502, 503, 504])

export function isRetryableSubtitleExtractStatus(status: number): boolean {
  return RETRYABLE_EXTRACT_STATUSES.has(status)
}

/**
 * 为同源 Ambra `/Subtitles/.../Stream.*` 字幕接口附加 `async=1`，启用服务端非阻塞 202 提取轮询。
 * `data:`、`blob:` 及跨源外链原样返回。
 */
export function withAsyncSubtitleQuery(url: string): string {
  if (!url || /^(data|blob):/i.test(url)) return url
  if (!/\/Subtitles\/\d+\/Stream\.[^/?#]+/i.test(url)) return url
  if (/[?&]async=/i.test(url)) return url
  const hashIdx = url.indexOf('#')
  const base = hashIdx >= 0 ? url.slice(0, hashIdx) : url
  const hash = hashIdx >= 0 ? url.slice(hashIdx) : ''
  const sep = base.includes('?') ? '&' : '?'
  return `${base}${sep}async=1${hash}`
}

/**
 * 为同源 Ambra 位图 PGS 字幕接口附加 `stream=1`，启用服务端边提边传的渐进式流式输出。
 */
export function withPgsStreamQuery(url: string): string {
  if (!url || /^(data|blob):/i.test(url)) return url
  if (!/\/Subtitles\/\d+\/Stream\.(sup|pgssub)(?:[?#]|$)/i.test(url)) return url
  if (/[?&]stream=/i.test(url)) return url
  const hashIdx = url.indexOf('#')
  const base = hashIdx >= 0 ? url.slice(0, hashIdx) : url
  const hash = hashIdx >= 0 ? url.slice(hashIdx) : ''
  const sep = base.includes('?') ? '&' : '?'
  return `${base}${sep}stream=1${hash}`
}

function parseRetryAfterMs(res: Response, fallbackMs: number): number {
  const raw = res.headers?.get?.('retry-after')?.trim()
  if (raw) {
    const seconds = Number(raw)
    if (Number.isFinite(seconds) && seconds > 0) {
      return Math.min(MAX_RETRY_MS, Math.max(MIN_RETRY_MS, Math.round(seconds * 1000)))
    }
  }
  return fallbackMs
}

function abortError(): Error {
  if (typeof DOMException !== 'undefined') {
    return new DOMException('Aborted', 'AbortError')
  }
  const err = new Error('Aborted')
  err.name = 'AbortError'
  return err
}

function sleepWithAbort(ms: number, signal?: AbortSignal): Promise<void> {
  if (signal?.aborted) {
    return Promise.reject(abortError())
  }
  if (ms <= 0) return Promise.resolve()
  return new Promise<void>((resolve, reject) => {
    const onAbort = () => {
      clearTimeout(timer)
      reject(abortError())
    }
    const timer = setTimeout(() => {
      signal?.removeEventListener('abort', onAbort)
      resolve()
    }, ms)
    signal?.addEventListener('abort', onAbort, { once: true })
  })
}

export async function pollSubtitleAfterRetryableResponse(
  url: string,
  initialRes: Response,
  opts: SubtitleFetchOptions = {},
): Promise<Response> {
  const fetchFn = opts.fetchImpl ?? ((...args: Parameters<typeof fetch>) => fetch(...args))
  const maxWaitMs = opts.maxWaitMs ?? DEFAULT_MAX_WAIT_MS
  const deadline = Date.now() + maxWaitMs
  let notifiedExtracting = false
  let res = initialRes

  while (RETRYABLE_EXTRACT_STATUSES.has(res.status)) {
    if (opts.signal?.aborted) {
      throw abortError()
    }

    try {
      await res.body?.cancel?.()
    } catch {
      // ignore body cancel error
    }

    const remainingMs = deadline - Date.now()
    if (remainingMs <= 0) {
      throw new Error(`字幕后台提取超时 (${res.status})`)
    }

    if (!notifiedExtracting) {
      notifiedExtracting = true
      opts.onExtracting?.()
    }

    const defaultDelay = res.status === 202 ? DEFAULT_202_RETRY_MS : DEFAULT_5XX_RETRY_MS
    const delayMs =
      opts.retryDelayMs !== undefined
        ? opts.retryDelayMs
        : parseRetryAfterMs(res, defaultDelay)
    await sleepWithAbort(Math.min(delayMs, remainingMs), opts.signal)

    if (opts.signal?.aborted) {
      throw abortError()
    }
    res = await fetchFn(url, { signal: opts.signal })
  }

  return res
}

export async function fetchSubtitleWithPolling(
  url: string,
  opts: SubtitleFetchOptions = {},
): Promise<Response> {
  const fetchFn = opts.fetchImpl ?? ((...args: Parameters<typeof fetch>) => fetch(...args))
  if (opts.signal?.aborted) {
    throw abortError()
  }
  const firstRes = await fetchFn(url, { signal: opts.signal })
  if (!RETRYABLE_EXTRACT_STATUSES.has(firstRes.status)) {
    return firstRes
  }
  return pollSubtitleAfterRetryableResponse(url, firstRes, opts)
}
