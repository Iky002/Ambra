import JASSUB from 'jassub'
import workerUrl from 'jassub/dist/jassub-worker.js?url'
import wasmUrl from 'jassub/dist/jassub-worker.wasm?url'
import modernWasmUrl from 'jassub/dist/jassub-worker-modern.wasm?url'
import fallbackFontUrl from 'jassub/dist/default.woff2?url'
import { fetchSubtitleWithPolling } from './subtitleFetch'

export const SERVER_CJK_FALLBACK_FONT_URL = '/emby/System/Fonts/Fallback'
export const SERVER_CJK_FALLBACK_FONT_NAME = 'noto sans cjk'
const FALLBACK_FONT_PROBE_TIMEOUT_MS = 2500
const JASSUB_READY_TIMEOUT_MS = 10_000
const JASSUB_PRESCALE_HEIGHT_LIMIT = 1080

let serverFallbackFontProbePromise: Promise<string | null> | null = null

/**
 * 探测服务端是否提供内置/托管 CJK 兜底字体（`/emby/System/Fonts/Fallback`）。
 * 使用模块级缓存 Promise，每个浏览器会话仅探测一次；404/离线/测试环境下静默降级为本地 `liberation sans`。
 */
export function probeServerFallbackFont(): Promise<string | null> {
  if (serverFallbackFontProbePromise) {
    return serverFallbackFontProbePromise
  }
  serverFallbackFontProbePromise = (async () => {
    if (typeof fetch !== 'function') return null
    const controller = typeof AbortController !== 'undefined' ? new AbortController() : null
    const timer = controller
      ? setTimeout(() => {
          controller.abort()
        }, FALLBACK_FONT_PROBE_TIMEOUT_MS)
      : null
    try {
      const res = await fetch(SERVER_CJK_FALLBACK_FONT_URL, {
        method: 'HEAD',
        signal: controller?.signal,
      })
      if (!res || !res.ok || res.status !== 200) return null
      const ct = (res.headers?.get('content-type') || '').toLowerCase().trim()
      const isFontContentType =
        ct.length > 0 &&
        (ct.startsWith('font/') || ct.includes('font') || ct.startsWith('application/octet-stream'))
      return isFontContentType ? SERVER_CJK_FALLBACK_FONT_URL : null
    } catch {
      return null
    } finally {
      if (timer !== null) clearTimeout(timer)
    }
  })()
  return serverFallbackFontProbePromise
}

/** 仅用于单元测试重置模块级 CJK 字体探测缓存 */
export function resetServerFallbackFontProbeCache(): void {
  serverFallbackFontProbePromise = null
}

export interface AssMountOptions {
  /** MKV 内封字体附件 URL 列表，自动挂载给 libass/JASSUB */
  fonts?: string[]
  /** 初始字幕时间轴偏移（秒） */
  timeOffset?: number
  /** 进入后台提取轮询（202/504）时的回调 */
  onExtracting?: () => void
  /** 外部取消信号 */
  signal?: AbortSignal
}

export interface VideoContentBox {
  cssWidth: number
  cssHeight: number
  left: number
  top: number
  renderWidth: number
  renderHeight: number
  videoWidth: number
  videoHeight: number
}

/**
 * 精确计算 `<video>` 元素在当前布局与 object-fit（contain/cover）下的实际画面矩形与高清渲染分辨率。
 * 当 `videoWidth/videoHeight` 尚未就绪（为 0）或元素未布局（offsetWidth/offsetHeight 为 0）时返回 null，
 * 避免 JASSUB 内置 `_getVideoPosition` 计算出 0/0 = NaN 导致画布尺寸归零、字幕静默消失。
 */
export function computeVideoContentBox(video: HTMLVideoElement): VideoContentBox | null {
  const vw = video.videoWidth
  const vh = video.videoHeight
  const boxW = video.offsetWidth || video.clientWidth
  const boxH = video.offsetHeight || video.clientHeight
  if (
    !Number.isFinite(vw) ||
    !Number.isFinite(vh) ||
    vw <= 0 ||
    vh <= 0 ||
    !Number.isFinite(boxW) ||
    !Number.isFinite(boxH) ||
    boxW <= 0 ||
    boxH <= 0
  ) {
    return null
  }

  let objectFit = 'contain'
  try {
    if (typeof window !== 'undefined' && typeof window.getComputedStyle === 'function') {
      const computed = window.getComputedStyle(video).objectFit
      if (computed) objectFit = computed
    }
  } catch {
    // ignore style lookup errors in non-DOM test environments
  }

  const videoRatio = vw / vh
  const boxRatio = boxW / boxH
  let cssWidth = boxW
  let cssHeight = boxH

  if (objectFit === 'cover') {
    if (boxRatio > videoRatio) {
      cssHeight = Math.round(boxW / videoRatio)
    } else {
      cssWidth = Math.round(boxH * videoRatio)
    }
  } else if (objectFit !== 'fill') {
    if (boxRatio > videoRatio) {
      cssWidth = Math.round(boxH * videoRatio)
    } else {
      cssHeight = Math.round(boxW / videoRatio)
    }
  }

  const left = Math.round((boxW - cssWidth) / 2)
  const top = Math.round((boxH - cssHeight) / 2)

  const dpr =
    typeof window !== 'undefined' && Number.isFinite(window.devicePixelRatio) && window.devicePixelRatio > 0
      ? window.devicePixelRatio
      : 1
  const scaledHeight = Math.min(JASSUB_PRESCALE_HEIGHT_LIMIT, Math.max(1, Math.round(cssHeight * dpr)))
  const renderHeight = Math.max(1, scaledHeight)
  const renderWidth = Math.max(1, Math.round((cssWidth * renderHeight) / Math.max(1, cssHeight)))

  return {
    cssWidth,
    cssHeight,
    left,
    top,
    renderWidth,
    renderHeight,
    videoWidth: vw,
    videoHeight: vh,
  }
}

type JassubInstanceWithExtras = JASSUB & {
  ready?: Promise<void>
  _loaded?: Promise<void>
  timeOffset?: number
  setCurrentTime?: (isPaused?: boolean, currentTime?: number, rate?: number) => void
  sendMessage?: (target: string, data?: Record<string, unknown>) => Promise<void> | void
}

type JassubConstructorOptions = ConstructorParameters<typeof JASSUB>[0] & {
  fonts?: string[]
  timeOffset?: number
  onDemandRender?: boolean
  targetFps?: number
}

function waitForJassubReady(inst: JassubInstanceWithExtras, signal: AbortSignal): Promise<void> {
  if (signal.aborted) return Promise.resolve()
  if (inst.ready && typeof inst.ready.then === 'function') {
    return inst.ready
  }
  if (inst._loaded && typeof inst._loaded.then === 'function') {
    return new Promise<void>((resolve) => {
      let settled = false
      const finish = () => {
        if (settled) return
        settled = true
        clearTimeout(timer)
        signal.removeEventListener('abort', finish)
        resolve()
      }
      const timer = setTimeout(finish, JASSUB_READY_TIMEOUT_MS)
      signal.addEventListener('abort', finish, { once: true })
      inst._loaded!.then(finish, finish)
    })
  }
  if (typeof inst.addEventListener === 'function') {
    return new Promise<void>((resolve) => {
      let settled = false
      const finish = () => {
        if (settled) return
        settled = true
        clearTimeout(timer)
        signal.removeEventListener('abort', finish)
        inst.removeEventListener?.('ready', finish)
        resolve()
      }
      const timer = setTimeout(finish, JASSUB_READY_TIMEOUT_MS)
      signal.addEventListener('abort', finish, { once: true })
      inst.addEventListener('ready', finish, { once: true })
    })
  }
  return Promise.resolve()
}

/**
 * JASSUB (libass WASM + Web Worker) ASS/SSA 特效字幕渲染控制器。
 * 使用 Vite 静态资源 URL 注入本地打包的 Worker/WASM/默认字体，支持局域网离线与 Go embed.FS 无缝运行。
 */
export class AssJassubRenderer {
  private instance: JassubInstanceWithExtras | null = null
  private rawResize: ((w?: number, h?: number, top?: number, left?: number, force?: boolean) => void) | null = null
  private video: HTMLVideoElement | null = null
  private canvas: HTMLCanvasElement | null = null
  private timeOffset = 0
  private abortController: AbortController | null = null
  private destroyed = false
  private mountSeq = 0
  private destroyedInstances = new WeakSet<object>()
  private videoCleanup: (() => void) | null = null
  private resizeObserver: ResizeObserver | null = null
  private postFontTimers: Array<ReturnType<typeof setTimeout>> = []

  private async safeDestroyInstance(inst: JassubInstanceWithExtras | null): Promise<void> {
    if (!inst || this.destroyedInstances.has(inst)) return
    this.destroyedInstances.add(inst)
    try {
      await inst.destroy()
    } catch {
      // ignore teardown errors
    }
  }

  private clearPostFontTimers(): void {
    for (const timer of this.postFontTimers) {
      clearTimeout(timer)
    }
    this.postFontTimers = []
  }

  private resetCanvasPresentation(canvas: HTMLCanvasElement | null): void {
    if (!canvas) return
    try {
      canvas.style.removeProperty('width')
      canvas.style.removeProperty('height')
      canvas.style.removeProperty('top')
      canvas.style.removeProperty('left')
      const ctx = canvas.getContext?.('2d')
      if (ctx && canvas.width > 0 && canvas.height > 0) {
        ctx.clearRect(0, 0, canvas.width, canvas.height)
      }
    } catch {
      // ignore canvas teardown errors
    }
  }

  private async teardownActive(): Promise<void> {
    this.clearPostFontTimers()
    if (this.videoCleanup) {
      this.videoCleanup()
      this.videoCleanup = null
    }
    if (this.resizeObserver) {
      try {
        this.resizeObserver.disconnect()
      } catch {
        // ignore observer disconnect error
      }
      this.resizeObserver = null
    }
    if (this.abortController) {
      this.abortController.abort()
      this.abortController = null
    }
    const prevCanvas = this.canvas
    this.video = null
    this.canvas = null
    this.rawResize = null
    if (this.instance) {
      const inst = this.instance
      this.instance = null
      await this.safeDestroyInstance(inst)
    }
    this.resetCanvasPresentation(prevCanvas)
  }

  private syncCurrentTime(): void {
    if (!this.instance || !this.video) return
    const curTime = Number.isFinite(this.video.currentTime) ? this.video.currentTime : 0
    const rate =
      Number.isFinite(this.video.playbackRate) && this.video.playbackRate > 0
        ? this.video.playbackRate
        : 1
    if (typeof this.instance.setCurrentTime === 'function') {
      try {
        this.instance.setCurrentTime(
          this.video.paused,
          Math.max(0, curTime + this.timeOffset),
          rate,
        )
      } catch {
        // ignore sync race during teardown
      }
    }
  }

  private syncCanvasLayout(forceRender = false): boolean {
    if (!this.instance || !this.video || !this.canvas) return false
    const box = computeVideoContentBox(this.video)
    if (!box) {
      // 视频元数据或布局尚未就绪，跳过 resize，防止把 NaN / 0x0 传给 libass worker
      return false
    }

    this.canvas.style.width = `${box.cssWidth}px`
    this.canvas.style.height = `${box.cssHeight}px`
    this.canvas.style.left = `${box.left}px`
    this.canvas.style.top = `${box.top}px`

    try {
      if (this.rawResize) {
        this.rawResize.call(
          this.instance,
          box.renderWidth,
          box.renderHeight,
          box.top,
          box.left,
          forceRender,
        )
      } else {
        this.instance.resize(box.renderWidth, box.renderHeight, box.top, box.left, forceRender)
      }
    } catch {
      // ignore resize race during teardown
    }

    if (forceRender) {
      this.syncCurrentTime()
    }
    return true
  }

  async mount(
    video: HTMLVideoElement,
    canvas: HTMLCanvasElement,
    subtitleUrl: string,
    options?: AssMountOptions | string[],
  ): Promise<void> {
    const seq = ++this.mountSeq
    this.destroyed = false
    await this.teardownActive()
    if (seq !== this.mountSeq || this.destroyed) {
      return
    }

    const abortController = new AbortController()
    this.abortController = abortController
    const { signal } = abortController
    const opts: AssMountOptions = Array.isArray(options) ? { fonts: options } : (options ?? {})
    const onExternalAbort = () => abortController.abort()
    if (opts.signal) {
      if (opts.signal.aborted) {
        abortController.abort()
        return
      }
      opts.signal.addEventListener('abort', onExternalAbort, { once: true })
    }

    this.video = video
    this.canvas = canvas
    this.timeOffset = Number.isFinite(opts.timeOffset) ? Number(opts.timeOffset) : 0
    const attachmentFonts = (opts.fonts ?? []).filter((u) => typeof u === 'string' && u.length > 0)

    try {
      let res: Response
      try {
        res = await fetchSubtitleWithPolling(subtitleUrl, {
          signal,
          onExtracting: opts.onExtracting,
        })
      } catch (err) {
        if (seq !== this.mountSeq || signal.aborted || this.destroyed) {
          return
        }
        throw err
      }

      if (seq !== this.mountSeq || signal.aborted || this.destroyed) {
        return
      }
      if (!res.ok || res.status === 202) {
        throw new Error(`加载 ASS/SSA 字幕失败 (${res.status})`)
      }
      const [rawSubContent, serverCjkFontUrl] = await Promise.all([
        res.text(),
        probeServerFallbackFont(),
      ])
      if (seq !== this.mountSeq || signal.aborted || this.destroyed) {
        return
      }

      // 去除 UTF-8 BOM，避免 jassub-worker.js 的 /^\[(.*)\]$/ 正则漏解析首个 [Script Info] 节
      const subContent = rawSubContent.replace(/^\uFEFF/, '')

      const availableFonts: Record<string, string> = {
        'liberation sans': fallbackFontUrl,
      }
      let fallbackFont = 'liberation sans'
      if (serverCjkFontUrl) {
        availableFonts[SERVER_CJK_FALLBACK_FONT_NAME] = serverCjkFontUrl
        fallbackFont = SERVER_CJK_FALLBACK_FONT_NAME
      }

      // 显式关闭 onDemandRender（requestVideoFrameCallback）：
      // 1) 规避 JASSUB 在 paused + resize 下触发 this.busy=true 永久死锁导致字幕静默不显示的已知缺陷；
      // 2) 在 StreamMkvRemuxer/HLS 异步替换 video.src 或暂停拖动进度条后依然稳定渲染。
      const jassubOptions: JassubConstructorOptions = {
        video,
        canvas,
        subContent,
        workerUrl,
        wasmUrl,
        modernWasmUrl,
        timeOffset: this.timeOffset,
        fonts: attachmentFonts.length > 0 ? attachmentFonts : undefined,
        fallbackFont,
        availableFonts,
        prescaleFactor: 1.0,
        prescaleHeightLimit: JASSUB_PRESCALE_HEIGHT_LIMIT,
        offscreenRender: false,
        onDemandRender: false,
        targetFps: 30,
      }
      const instance = new JASSUB(jassubOptions) as JassubInstanceWithExtras & {
        _boundResize?: EventListener
        _boundSetRate?: EventListener
        _playstate?: boolean
      }
      if (seq !== this.mountSeq || signal.aborted || this.destroyed) {
        await this.safeDestroyInstance(instance)
        return
      }
      this.instance = instance

      // 解除 JASSUB 1.8.8 构造函数已绑定的原生 resize/ratechange 监听：
      // - 原生 _boundResize 会绕过自定义居中逻辑将 canvas.style.top/left 覆写为 0px；
      // - 原生 _boundSetRate 会把 DOM Event 直接传给 worker.postMessage 导致倍速切换抛出 DataCloneError。
      if (typeof instance._boundResize === 'function') {
        video.removeEventListener('resize', instance._boundResize)
      }
      if (typeof instance._boundSetRate === 'function') {
        video.removeEventListener('ratechange', instance._boundSetRate)
      }

      // 拦截 JASSUB 内部 ResizeObserver 触发的 0 参 resize()，避免在 videoWidth===0 时向 worker 传入 NaN 或取消居中偏移
      if (typeof instance.resize === 'function') {
        const boundRawResize = instance.resize.bind(instance)
        this.rawResize = boundRawResize
        instance.resize = (
          w?: number,
          h?: number,
          top?: number,
          left?: number,
          force?: boolean,
        ) => {
          if (w && h && Number.isFinite(w) && Number.isFinite(h) && w > 0 && h > 0) {
            boundRawResize(w, h, top ?? 0, left ?? 0, force)
            return
          }
          this.syncCanvasLayout(Boolean(force))
        }
      }

      // 若构造函数内已因 videoWidth > 0 执行过一次未居中 resize，立即以居中坐标覆盖修正
      if (video.videoWidth > 0 && video.videoHeight > 0) {
        this.syncCanvasLayout(false)
      }

      // 绑定视频元数据与播放生命周期事件：元数据到达、帧解码就绪、seek 或尺寸变化时立即对齐画布并重绘
      const onVideoLayoutReady = () => {
        if (this.destroyed || this.instance !== instance) return
        this.syncCanvasLayout(true)
      }
      const onVideoPlaybackSync = () => {
        if (this.destroyed || this.instance !== instance) return
        // 同步清除 JASSUB 1.8.8 在已缓冲区间内 seeking->seeked 时遗留的 _playstate=true，防止动画掉帧
        if ('_playstate' in instance) {
          instance._playstate = Boolean(video.paused)
        }
        if (!this.canvas || this.canvas.width === 0 || this.canvas.height === 0) {
          this.syncCanvasLayout(true)
        } else {
          this.syncCurrentTime()
        }
      }

      video.addEventListener('loadedmetadata', onVideoLayoutReady)
      video.addEventListener('loadeddata', onVideoLayoutReady)
      video.addEventListener('resize', onVideoLayoutReady)
      video.addEventListener('playing', onVideoPlaybackSync)
      video.addEventListener('seeked', onVideoPlaybackSync)
      video.addEventListener('pause', onVideoPlaybackSync)
      video.addEventListener('ratechange', onVideoPlaybackSync)

      this.videoCleanup = () => {
        video.removeEventListener('loadedmetadata', onVideoLayoutReady)
        video.removeEventListener('loadeddata', onVideoLayoutReady)
        video.removeEventListener('resize', onVideoLayoutReady)
        video.removeEventListener('playing', onVideoPlaybackSync)
        video.removeEventListener('seeked', onVideoPlaybackSync)
        video.removeEventListener('pause', onVideoPlaybackSync)
        video.removeEventListener('ratechange', onVideoPlaybackSync)
      }

      if (typeof ResizeObserver !== 'undefined') {
        const ro = new ResizeObserver(() => {
          if (!this.destroyed && this.instance === instance) {
            this.syncCanvasLayout(false)
          }
        })
        ro.observe(video)
        this.resizeObserver = ro
      }

      try {
        await waitForJassubReady(instance, signal)
      } catch (err) {
        if (this.instance === instance) {
          this.instance = null
        }
        await this.safeDestroyInstance(instance)
        if (seq === this.mountSeq && !signal.aborted && !this.destroyed) {
          throw err
        }
        return
      }

      if (seq !== this.mountSeq || signal.aborted || this.destroyed) {
        if (this.instance === instance) {
          this.instance = null
        }
        await this.safeDestroyInstance(instance)
        return
      }

      // Worker 就绪后立即同步画布尺寸与当前播放时间（兼容已起播或暂停态挂载）
      this.syncCanvasLayout(true)
      this.syncCurrentTime()

      // 内封字体与 CJK 兜底字体在 Worker 内异步加载完成调用 reloadFonts() 后不会自动触发暂停态重绘，
      // 轻量补刷两次确保字体就绪后字幕即时呈现。
      for (const delay of [400, 1500]) {
        const t = setTimeout(() => {
          if (!this.destroyed && this.instance === instance) {
            this.syncCanvasLayout(true)
          }
        }, delay)
        this.postFontTimers.push(t)
      }
    } finally {
      opts.signal?.removeEventListener('abort', onExternalAbort)
    }
  }

  /**
   * 动态调整 ASS 字幕渲染时间轴偏移（秒），立即触发重绘。
   */
  setTimeOffset(seconds: number): void {
    this.timeOffset = Number.isFinite(seconds) ? seconds : 0
    if (!this.instance) return
    this.instance.timeOffset = this.timeOffset
    this.syncCurrentTime()
  }

  resize(): void {
    if (!this.instance) return
    if (!this.syncCanvasLayout(true)) {
      this.syncCurrentTime()
    }
  }

  async destroy(): Promise<void> {
    this.mountSeq += 1
    this.destroyed = true
    await this.teardownActive()
  }
}

export { AssJassubRenderer as AssSubtitleRenderer }
