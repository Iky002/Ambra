import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

const ffmpegMockHooks = vi.hoisted(() => ({
  load: null as ((...args: unknown[]) => Promise<boolean>) | null,
  terminate: vi.fn(),
}))

vi.mock('@ffmpeg/ffmpeg', () => ({
  FFmpeg: class MockFFmpeg {
    load = (...args: unknown[]) =>
      ffmpegMockHooks.load ? ffmpegMockHooks.load(...args) : Promise.resolve(true)
    terminate = () => {
      ffmpegMockHooks.terminate()
    }
    on = vi.fn()
    off = vi.fn()
    writeFile = vi.fn()
    exec = vi.fn()
    readFile = vi.fn()
    deleteFile = vi.fn()
  },
}))
import {
  canUseWasmRemux,
  computeSha256Hex,
  DEFAULT_WASM_MAX_BYTES,
  fetchVerifiedCoreBlobUrl,
  FFMPEG_CORE_SHA256,
  formatBytes,
  getPreferWasmRemux,
  needsClientRemux,
  probeLocalCoreAvailable,
  resetLocalCoreProbeCache,
  resolveLocalCoreBase,
  setPreferWasmRemux,
  WASM_REMUX_PREF_KEY,
  WasmRemuxer,
  WasmRemuxFallbackError,
} from '../wasmRemuxer'

describe('wasmRemuxer - 容器与音轨转封装判定', () => {
  it('非浏览器原生容器（mkv / matroska,webm / ts / m2ts / avi）需要客户端转封装', () => {
    expect(needsClientRemux('mkv', 'aac')).toBe(true)
    expect(needsClientRemux('matroska,webm', 'aac')).toBe(true)
    expect(needsClientRemux('ts', 'aac')).toBe(true)
    expect(needsClientRemux('m2ts', 'mp3')).toBe(true)
    expect(needsClientRemux('AVI', 'aac')).toBe(true)
  })

  it('非浏览器原生音轨（ac3 / eac3 / dts / truehd）即使在 mp4 中也需要客户端转封装', () => {
    expect(needsClientRemux('mp4', 'ac3')).toBe(true)
    expect(needsClientRemux('mp4', 'eac3')).toBe(true)
    expect(needsClientRemux('mp4', 'dts')).toBe(true)
    expect(needsClientRemux('mp4', 'TrueHD')).toBe(true)
  })

  it('浏览器原生兼容组合（mp4/aac, webm/opus, mov/mp3）无需客户端转封装', () => {
    expect(needsClientRemux('mp4', 'aac')).toBe(false)
    expect(needsClientRemux('m4v', 'aac')).toBe(false)
    expect(needsClientRemux('webm', 'opus')).toBe(false)
    expect(needsClientRemux('mov', 'mp3')).toBe(false)
    expect(needsClientRemux(undefined, undefined)).toBe(false)
  })
})

describe('wasmRemuxer - 浏览器能力探测与用户偏好持久化', () => {
  const originalWorker = globalThis.Worker
  const originalCreateObjectURL = URL.createObjectURL

  beforeEach(() => {
    localStorage.clear()
  })

  afterEach(() => {
    globalThis.Worker = originalWorker
    URL.createObjectURL = originalCreateObjectURL
    vi.restoreAllMocks()
  })

  it('canUseWasmRemux 正确响应开关选项与环境能力', () => {
    expect(canUseWasmRemux({ enabled: false })).toBe(false)

    // 模拟完整浏览器环境
    globalThis.Worker = class MockWorker {} as unknown as typeof Worker
    URL.createObjectURL = vi.fn(() => 'blob:mock-url')
    expect(canUseWasmRemux()).toBe(true)

    // 缺少 Worker 时返回 false
    // @ts-expect-error 测试缺少 Worker 的降级分支
    globalThis.Worker = undefined
    expect(canUseWasmRemux()).toBe(false)
  })

  it('getPreferWasmRemux / setPreferWasmRemux 正确读写 localStorage', () => {
    // 默认开启
    expect(getPreferWasmRemux()).toBe(true)

    setPreferWasmRemux(false)
    expect(localStorage.getItem(WASM_REMUX_PREF_KEY)).toBe('false')
    expect(getPreferWasmRemux()).toBe(false)

    setPreferWasmRemux(true)
    expect(localStorage.getItem(WASM_REMUX_PREF_KEY)).toBe('true')
    expect(getPreferWasmRemux()).toBe(true)
  })

  it('formatBytes 格式化人类可读体积', () => {
    expect(formatBytes(0)).toBe('0 B')
    expect(formatBytes(1024)).toBe('1.0 KB')
    expect(formatBytes(150 * 1024 * 1024)).toBe('150 MB')
  })
})

describe('wasmRemuxer - 超大文件 (>150MB) 降级保护', () => {
  const originalWorker = globalThis.Worker
  const originalCreateObjectURL = URL.createObjectURL

  beforeEach(() => {
    globalThis.Worker = class MockWorker {} as unknown as typeof Worker
    URL.createObjectURL = vi.fn(() => 'blob:mock-url')
  })

  afterEach(() => {
    globalThis.Worker = originalWorker
    URL.createObjectURL = originalCreateObjectURL
    vi.restoreAllMocks()
  })

  it('已知文件体积 knownSizeBytes > 150MB 时直接抛出 WasmRemuxFallbackError("size_exceeded") 且不发起拉流', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch')
    const remuxer = new WasmRemuxer()

    const oversizeBytes = DEFAULT_WASM_MAX_BYTES + 10 * 1024 * 1024 // 160 MB
    await expect(
      remuxer.remuxToMP4('/emby/Videos/1/stream.mkv', undefined, {
        knownSizeBytes: oversizeBytes,
        container: 'mkv',
      }),
    ).rejects.toSatisfy((err: unknown) => {
      return err instanceof WasmRemuxFallbackError && err.reason === 'size_exceeded'
    })

    expect(fetchSpy).not.toHaveBeenCalled()
    remuxer.dispose()
  })

  it('响应头 Content-Length 超过 150MB 时主动取消拉流并抛出 size_exceeded', async () => {
    const cancelSpy = vi.fn().mockResolvedValue(undefined)
    vi.spyOn(globalThis, 'fetch').mockResolvedValue({
      ok: true,
      status: 200,
      headers: new Headers({ 'content-length': String(200 * 1024 * 1024) }),
      body: { cancel: cancelSpy } as unknown as ReadableStream<Uint8Array>,
    } as Response)

    const remuxer = new WasmRemuxer()
    await expect(
      remuxer.remuxToMP4('/emby/Videos/2/stream.mkv', { 'X-Emby-Token': 'tok' }),
    ).rejects.toSatisfy((err: unknown) => {
      return err instanceof WasmRemuxFallbackError && err.reason === 'size_exceeded'
    })

    expect(cancelSpy).toHaveBeenCalledTimes(1)
    remuxer.dispose()
  })

  it('无 Content-Length 但流式读取累计超出阈值时中止并抛出 size_exceeded', async () => {
    const chunk = new Uint8Array(64)
    const cancelSpy = vi.fn().mockResolvedValue(undefined)
    let reads = 0
    const fakeStream = {
      getReader: () => ({
        read: vi.fn(async () => {
          reads++
          if (reads <= 3) return { done: false, value: chunk }
          return { done: true, value: undefined }
        }),
        cancel: cancelSpy,
      }),
    }

    vi.spyOn(globalThis, 'fetch').mockResolvedValue({
      ok: true,
      status: 200,
      headers: new Headers(),
      body: fakeStream as unknown as ReadableStream<Uint8Array>,
    } as Response)

    const remuxer = new WasmRemuxer()
    await expect(
      remuxer.remuxToMP4('/emby/Videos/3/stream.ts', undefined, { maxBytes: 100 }),
    ).rejects.toSatisfy((err: unknown) => {
      return err instanceof WasmRemuxFallbackError && err.reason === 'size_exceeded'
    })

    expect(cancelSpy).toHaveBeenCalledTimes(1)
    remuxer.dispose()
  })
})

describe('wasmRemuxer - H-07 完整性校验、HTML/404 快速失败与 VFS 泄漏防护', () => {
  const originalWorker = globalThis.Worker
  const originalCreateObjectURL = URL.createObjectURL
  const originalRevokeObjectURL = URL.revokeObjectURL

  beforeEach(() => {
    globalThis.Worker = class MockWorker {} as unknown as typeof Worker
    URL.createObjectURL = vi.fn(() => 'blob:verified-core-url')
    URL.revokeObjectURL = vi.fn()
  })

  afterEach(() => {
    globalThis.Worker = originalWorker
    URL.createObjectURL = originalCreateObjectURL
    URL.revokeObjectURL = originalRevokeObjectURL
    vi.restoreAllMocks()
  })

  it('fetchVerifiedCoreBlobUrl 校验固定版本 SHA-256，哈希不匹配时拒绝创建 Blob URL', async () => {
    const jsBytes = new TextEncoder().encode('export default function createFFmpegCore() {}')
    const expectedHash = await computeSha256Hex(jsBytes.buffer)

    expect(FFMPEG_CORE_SHA256['ffmpeg-core.js']).toMatch(/^[0-9a-f]{64}$/)
    expect(FFMPEG_CORE_SHA256['ffmpeg-core.wasm']).toMatch(/^[0-9a-f]{64}$/)

    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      new Response(jsBytes, {
        status: 200,
        headers: { 'content-type': 'application/javascript' },
      }),
    )

    const blobUrl = await fetchVerifiedCoreBlobUrl(
      'https://cdn.jsdelivr.net/npm/@ffmpeg/core@0.12.6/dist/esm/ffmpeg-core.js',
      'text/javascript',
      { expectedSha256: expectedHash },
    )
    expect(blobUrl).toBe('blob:verified-core-url')

    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      new Response(jsBytes, {
        status: 200,
        headers: { 'content-type': 'application/javascript' },
      }),
    )

    await expect(
      fetchVerifiedCoreBlobUrl(
        'https://cdn.jsdelivr.net/npm/@ffmpeg/core@0.12.6/dist/esm/ffmpeg-core.js',
        'text/javascript',
        { expectedSha256: '0'.repeat(64) },
      ),
    ).rejects.toSatisfy(
      (err: unknown) => err instanceof WasmRemuxFallbackError && err.reason === 'integrity_failed',
    )
  })

  it('fetchVerifiedCoreBlobUrl 对 404、HTML 回退页和非法 WASM 魔数立即失败', async () => {
    // 1. 404 快速失败
    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(new Response('Not Found', { status: 404 }))
    await expect(
      fetchVerifiedCoreBlobUrl('/web/ffmpeg/ffmpeg-core.js', 'text/javascript'),
    ).rejects.toSatisfy(
      (err: unknown) => err instanceof WasmRemuxFallbackError && err.reason === 'load_failed',
    )

    // 2. SPA HTML 回退响应快速失败
    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      new Response('<!doctype html><html></html>', {
        status: 200,
        headers: { 'content-type': 'text/html; charset=utf-8' },
      }),
    )
    await expect(
      fetchVerifiedCoreBlobUrl('/web/ffmpeg/ffmpeg-core.js', 'text/javascript'),
    ).rejects.toSatisfy(
      (err: unknown) => err instanceof WasmRemuxFallbackError && err.reason === 'load_failed',
    )

    // 3. 非法 WASM 魔数快速失败
    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      new Response(new Uint8Array([0x01, 0x02, 0x03, 0x04]), {
        status: 200,
        headers: { 'content-type': 'application/wasm' },
      }),
    )
    await expect(
      fetchVerifiedCoreBlobUrl('/web/ffmpeg/ffmpeg-core.wasm', 'application/wasm'),
    ).rejects.toSatisfy(
      (err: unknown) => err instanceof WasmRemuxFallbackError && err.reason === 'load_failed',
    )
  })

  it('remuxToMP4 无论转封装失败（非零退出码）还是抛错，都在 finally 中清理 VFS 临时文件', async () => {
    const deleteFileSpy = vi.fn().mockResolvedValue(true)
    const writeFileSpy = vi.fn().mockResolvedValue(true)
    const execSpy = vi.fn().mockResolvedValueOnce(1).mockRejectedValueOnce(new Error('wasm trap'))
    const fakeFfmpeg = {
      writeFile: writeFileSpy,
      exec: execSpy,
      readFile: vi.fn(),
      deleteFile: deleteFileSpy,
      on: vi.fn(),
      off: vi.fn(),
      terminate: vi.fn(),
    }

    vi.spyOn(globalThis, 'fetch').mockImplementation(
      async () =>
        new Response(new Uint8Array([0x1a, 0x45, 0xdf, 0xa3]), {
          status: 200,
          headers: { 'content-length': '4' },
        }),
    )

    const remuxer = new WasmRemuxer()
    // 注入已加载的 mock ffmpeg 实例
    const internal = remuxer as unknown as { ffmpeg: unknown; loaded: boolean }
    internal.ffmpeg = fakeFfmpeg
    internal.loaded = true

    // 1) 非零退出码 -> 必须清理独立 input_<jobId>.mkv 与 output_<jobId>.mp4
    await expect(
      remuxer.remuxToMP4('/emby/Videos/fail-1/stream', undefined, { container: 'mkv' }),
    ).rejects.toSatisfy(
      (err: unknown) => err instanceof WasmRemuxFallbackError && err.reason === 'exec_failed',
    )
    expect(deleteFileSpy).toHaveBeenCalledWith(expect.stringMatching(/^input_\d+\.mkv$/))
    expect(deleteFileSpy).toHaveBeenCalledWith(expect.stringMatching(/^output_\d+\.mp4$/))

    deleteFileSpy.mockClear()

    // 2) exec 抛错 -> 依然清理独立 input_<jobId>.ts 与 output_<jobId>.mp4
    await expect(
      remuxer.remuxToMP4('/emby/Videos/fail-2/stream', undefined, { container: 'ts' }),
    ).rejects.toSatisfy(
      (err: unknown) => err instanceof WasmRemuxFallbackError && err.reason === 'exec_failed',
    )
    expect(deleteFileSpy).toHaveBeenCalledWith(expect.stringMatching(/^input_\d+\.ts$/))
    expect(deleteFileSpy).toHaveBeenCalledWith(expect.stringMatching(/^output_\d+\.mp4$/))

    remuxer.dispose()
  })

  it('[L-11] 并发调用 remuxToMP4 时通过异步互斥锁串行执行并使用隔离的 MEMFS 文件名', async () => {
    const events: string[] = []
    const writtenFiles: string[] = []
    const deletedFiles: string[] = []
    const fakeFfmpeg = {
      on: vi.fn(),
      off: vi.fn(),
      writeFile: vi.fn().mockImplementation(async (name: string) => {
        writtenFiles.push(name)
        events.push(`write:${name}`)
      }),
      exec: vi.fn().mockImplementation(async (args: string[]) => {
        const inFile = args[1]
        events.push(`exec-start:${inFile}`)
        await new Promise((r) => setTimeout(r, 15))
        events.push(`exec-end:${inFile}`)
        return 0
      }),
      readFile: vi.fn().mockResolvedValue(new Uint8Array([0x00, 0x00, 0x00, 0x18])),
      deleteFile: vi.fn().mockImplementation(async (name: string) => {
        deletedFiles.push(name)
      }),
      terminate: vi.fn(),
    }

    vi.spyOn(globalThis, 'fetch').mockImplementation(async () =>
      new Response(new Uint8Array([1, 2, 3, 4]), {
        status: 200,
        headers: { 'content-length': '4' },
      }),
    )
    vi.spyOn(URL, 'createObjectURL').mockImplementation(() => `blob:test-${Math.random()}`)
    vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => undefined)

    const remuxer = new WasmRemuxer()
    const internal = remuxer as unknown as { ffmpeg: unknown; loaded: boolean }
    internal.ffmpeg = fakeFfmpeg
    internal.loaded = true

    const [res1, res2] = await Promise.all([
      remuxer.remuxToMP4('/emby/Videos/job-1/stream', undefined, { container: 'mkv' }),
      remuxer.remuxToMP4('/emby/Videos/job-2/stream', undefined, { container: 'mkv' }),
    ])

    expect(res1.url).toContain('blob:test-')
    expect(res2.url).toContain('blob:test-')
    expect(writtenFiles).toHaveLength(2)
    expect(writtenFiles[0]).not.toBe(writtenFiles[1])
    // 第一个任务必须完整 exec-end 后第二个任务才开始 write
    const firstEndIdx = events.findIndex((e) => e.startsWith('exec-end:'))
    const secondWriteIdx = events.findIndex((e, idx) => idx > 0 && e.startsWith('write:'))
    expect(firstEndIdx).toBeGreaterThanOrEqual(0)
    expect(secondWriteIdx).toBeGreaterThan(firstEndIdx)
    expect(deletedFiles).toHaveLength(4)

    remuxer.dispose()
  })

  it('[H-01 & L-08] resolveLocalCoreBase 适配 BASE_URL，probeLocalCoreAvailable 优雅探测缓存，且跨源重定向被立即阻断', async () => {
    expect(resolveLocalCoreBase('/')).toBe('/ffmpeg')
    expect(resolveLocalCoreBase('/web/')).toBe('/web/ffmpeg')
    expect(resolveLocalCoreBase('./')).toBe('./ffmpeg')

    resetLocalCoreProbeCache()
    const headSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockResolvedValueOnce(
        new Response(null, {
          status: 200,
          headers: { 'content-type': 'text/html' }, // SPA fallback HTML -> not available
        }),
      )
    expect(await probeLocalCoreAvailable('/ffmpeg')).toBe(false)
    // 命中缓存，不重复发 HEAD 请求
    expect(await probeLocalCoreAvailable('/ffmpeg')).toBe(false)
    expect(headSpy).toHaveBeenCalledTimes(1)
    resetLocalCoreProbeCache()

    // 跨源重定向阻断测试
    const redirectedRes = new Response(new Uint8Array([1, 2, 3, 4]), { status: 200 })
    Object.defineProperty(redirectedRes, 'redirected', { value: true })
    Object.defineProperty(redirectedRes, 'url', { value: 'https://thirdparty.example.org/v.ts' })
    headSpy.mockResolvedValueOnce(redirectedRes)

    const remuxer = new WasmRemuxer()
    await expect(remuxer.remuxToMP4('/emby/Videos/strm/stream')).rejects.toSatisfy(
      (err: unknown) => err instanceof WasmRemuxFallbackError && err.reason === 'fetch_failed',
    )
    remuxer.dispose()
  })

  it('ensureLoaded 在 ffmpeg.load() 进行中调用 dispose() 时立即终止 Worker 并释放 Blob URLs', async () => {
    const jsBytes = new TextEncoder().encode('export default function createFFmpegCore() {}')
    const wasmBytes = new Uint8Array([0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00])

    let blobCounter = 0
    const createdUrls: string[] = []
    vi.spyOn(URL, 'createObjectURL').mockImplementation(() => {
      const url = `blob:mid-load-${++blobCounter}`
      createdUrls.push(url)
      return url
    })
    const revokeSpy = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => undefined)

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url.endsWith('/ffmpeg-core.js')) {
        return new Response(jsBytes, {
          status: 200,
          headers: { 'content-type': 'application/javascript' },
        })
      }
      if (url.endsWith('/ffmpeg-core.wasm')) {
        return new Response(wasmBytes, {
          status: 200,
          headers: { 'content-type': 'application/wasm' },
        })
      }
      return new Response(new Uint8Array([0x1a, 0x45, 0xdf, 0xa3]), {
        status: 200,
        headers: { 'content-length': '4' },
      })
    })

    ffmpegMockHooks.terminate.mockClear()
    let resolveLoad!: (val: boolean) => void
    const loadStarted = new Promise<void>((resolve) => {
      ffmpegMockHooks.load = () => {
        resolve()
        return new Promise<boolean>((res) => {
          resolveLoad = res
        })
      }
    })

    const remuxer = new WasmRemuxer()
    const remuxPromise = remuxer.remuxToMP4('/emby/Videos/mid-dispose/stream', undefined, {
      container: 'mkv',
      coreBaseUrl: '/ffmpeg',
    })

    try {
      // 等待进入 ffmpeg.load()，此时触发 dispose()，再让 load() 完成
      await loadStarted
      remuxer.dispose()
      resolveLoad(true)

      await expect(remuxPromise).rejects.toSatisfy(
        (err: unknown) => err instanceof WasmRemuxFallbackError && err.reason === 'aborted',
      )

      expect(ffmpegMockHooks.terminate).toHaveBeenCalledTimes(1)
      expect(createdUrls).toHaveLength(2)
      for (const url of createdUrls) {
        expect(revokeSpy).toHaveBeenCalledWith(url)
      }
    } finally {
      ffmpegMockHooks.load = null
    }
  })

  it('[Round2] 拒绝无 SHA-256 的协议相对/跨源 URL 与跨源重定向，AbortError 不污染探测缓存，且 Worker 超时不死锁互斥锁', async () => {
    // 1. 无 expectedSha256 时拒绝协议相对 URL (//evil.example/...) 与跨源 URL
    await expect(
      fetchVerifiedCoreBlobUrl('//evil.example/ffmpeg/ffmpeg-core.js', 'text/javascript'),
    ).rejects.toSatisfy(
      (err: unknown) => err instanceof WasmRemuxFallbackError && err.reason === 'integrity_failed',
    )
    await expect(
      fetchVerifiedCoreBlobUrl('https://evil.example/ffmpeg/ffmpeg-core.js', 'text/javascript'),
    ).rejects.toSatisfy(
      (err: unknown) => err instanceof WasmRemuxFallbackError && err.reason === 'integrity_failed',
    )

    // 2. 无 expectedSha256 时同源 URL 发生跨源重定向必须拒绝
    const redirectedCore = new Response('export default function() {}', {
      status: 200,
      headers: { 'content-type': 'application/javascript' },
    })
    Object.defineProperty(redirectedCore, 'redirected', { value: true })
    Object.defineProperty(redirectedCore, 'url', { value: 'https://evil.example/core.js' })
    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(redirectedCore)
    await expect(
      fetchVerifiedCoreBlobUrl('/ffmpeg/ffmpeg-core.js', 'text/javascript'),
    ).rejects.toSatisfy(
      (err: unknown) => err instanceof WasmRemuxFallbackError && err.reason === 'integrity_failed',
    )

    // 3. probeLocalCoreAvailable 遇到 AbortError 不污染 localCoreProbeState 缓存，后续可探测成功；跨源重定向返回 false
    resetLocalCoreProbeCache()
    const abortCtrl = new AbortController()
    abortCtrl.abort()
    vi.spyOn(globalThis, 'fetch')
      .mockRejectedValueOnce(new DOMException('Aborted', 'AbortError'))
      .mockResolvedValueOnce(
        new Response(null, {
          status: 200,
          headers: { 'content-type': 'application/javascript' },
        }),
      )
    expect(await probeLocalCoreAvailable('/ffmpeg', abortCtrl.signal)).toBe(false)
    expect(await probeLocalCoreAvailable('/ffmpeg')).toBe(true)

    resetLocalCoreProbeCache()
    const redirectedHead = new Response(null, {
      status: 200,
      headers: { 'content-type': 'application/javascript' },
    })
    Object.defineProperty(redirectedHead, 'redirected', { value: true })
    Object.defineProperty(redirectedHead, 'url', { value: 'https://evil.example/ffmpeg-core.js' })
    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(redirectedHead)
    expect(await probeLocalCoreAvailable('/ffmpeg')).toBe(false)
    resetLocalCoreProbeCache()

    // 4. Worker exec 超时或中止时立即 terminate 并释放 remuxMutex，不阻塞后续任务
    const terminateSpy = vi.fn()
    const deleteFileSpy = vi.fn().mockImplementation(() => new Promise(() => {})) // 模拟卡死的 Worker
    const fakeFfmpeg = {
      writeFile: vi.fn().mockResolvedValue(true),
      exec: vi.fn().mockRejectedValue(new WasmRemuxFallbackError('timeout', 'exec timeout')),
      readFile: vi.fn(),
      deleteFile: deleteFileSpy,
      on: vi.fn(),
      off: vi.fn(),
      terminate: terminateSpy,
    }
    vi.spyOn(globalThis, 'fetch').mockImplementation(
      async () =>
        new Response(new Uint8Array([0x1a, 0x45, 0xdf, 0xa3]), {
          status: 200,
          headers: { 'content-length': '4' },
        }),
    )

    const remuxer = new WasmRemuxer()
    const internal = remuxer as unknown as { ffmpeg: unknown; loaded: boolean }
    internal.ffmpeg = fakeFfmpeg
    internal.loaded = true

    await expect(
      remuxer.remuxToMP4('/emby/Videos/stuck-1/stream', undefined, { container: 'mkv' }),
    ).rejects.toSatisfy(
      (err: unknown) => err instanceof WasmRemuxFallbackError && err.reason === 'timeout',
    )
    expect(terminateSpy).toHaveBeenCalledTimes(1)
    expect(internal.ffmpeg).toBeNull()
    expect(internal.loaded).toBe(false)
    expect(deleteFileSpy).not.toHaveBeenCalled()

    // 后续任务可立即获得互斥锁执行，不会永久死锁
    const nextFfmpeg = {
      writeFile: vi.fn().mockResolvedValue(true),
      exec: vi.fn().mockResolvedValue(0),
      readFile: vi.fn().mockResolvedValue(new Uint8Array([0x00, 0x00, 0x00, 0x18])),
      deleteFile: vi.fn().mockResolvedValue(true),
      on: vi.fn(),
      off: vi.fn(),
      terminate: vi.fn(),
    }
    internal.ffmpeg = nextFfmpeg
    internal.loaded = true
    vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:after-timeout')
    vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => undefined)
    const ok = await remuxer.remuxToMP4('/emby/Videos/ok-2/stream', undefined, { container: 'mkv' })
    expect(ok.url).toBe('blob:after-timeout')
    remuxer.dispose()
  })

  it('ensureLoaded 在某候选源 load 失败/超时后先 terminate() 当前 Worker 实例再回退下一候选源', async () => {
    const jsBytes = new TextEncoder().encode('export default function createFFmpegCore() {}')
    const wasmBytes = new Uint8Array([0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00])
    const events: string[] = []

    vi.spyOn(URL, 'createObjectURL').mockImplementation(() => `blob:fallback-${Math.random()}`)
    vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => undefined)

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url.startsWith('/ffmpeg-broken/')) {
        if (url.endsWith('/ffmpeg-core.js')) {
          events.push('fetch:base1-js')
          return new Response(jsBytes, {
            status: 200,
            headers: { 'content-type': 'application/javascript' },
          })
        }
        if (url.endsWith('/ffmpeg-core.wasm')) {
          events.push('fetch:base1-wasm')
          return new Response(wasmBytes, {
            status: 200,
            headers: { 'content-type': 'application/wasm' },
          })
        }
      }
      events.push(`fetch:fallback:${url}`)
      return new Response(null, { status: 503 })
    })

    ffmpegMockHooks.terminate.mockClear()
    ffmpegMockHooks.terminate.mockImplementation(() => {
      events.push('terminate')
    })
    ffmpegMockHooks.load = async () => {
      events.push('load:base1')
      throw new WasmRemuxFallbackError('timeout', 'worker boot timeout')
    }

    const remuxer = new WasmRemuxer()
    try {
      await expect(
        remuxer.ensureLoaded({ coreBaseUrl: '/ffmpeg-broken' }),
      ).rejects.toSatisfy(
        (err: unknown) => err instanceof WasmRemuxFallbackError && err.reason === 'load_failed',
      )

      const loadIdx = events.indexOf('load:base1')
      const terminateIdx = events.indexOf('terminate')
      const firstFallbackFetchIdx = events.findIndex((e) => e.startsWith('fetch:fallback:'))

      expect(loadIdx).toBeGreaterThanOrEqual(0)
      expect(terminateIdx).toBeGreaterThan(loadIdx)
      expect(firstFallbackFetchIdx).toBeGreaterThan(terminateIdx)
      // 每个失败候选源的独立 FFmpeg 实例均被 terminate()
      expect(ffmpegMockHooks.terminate.mock.calls.length).toBeGreaterThanOrEqual(2)
    } finally {
      ffmpegMockHooks.load = null
      ffmpegMockHooks.terminate.mockReset()
      remuxer.dispose()
    }
  })

  it('ensureLoaded 在 core.wasm 失败时立即撤销已创建的 core.js Blob URL 并通过 attemptAbort 中止同组并发拉取', async () => {
    const jsBytes = new TextEncoder().encode('export default function createFFmpegCore() {}')
    const createdUrls: string[] = []
    const revokedUrls: string[] = []
    let urlSeq = 0

    vi.spyOn(URL, 'createObjectURL').mockImplementation(() => {
      const u = `blob:partial-${++urlSeq}`
      createdUrls.push(u)
      return u
    })
    vi.spyOn(URL, 'revokeObjectURL').mockImplementation((u: string) => {
      revokedUrls.push(u)
    })

    // 场景 1: core.js 先成功创建 Blob URL，随后 core.wasm 失败 -> 已创建的 core.js Blob URL 必须被撤销
    // 场景 2: core.wasm 立即失败而 core.js 仍在请求中 -> attemptAbort 立即中止 core.js 的 fetch signal
    let siblingSignal: AbortSignal | undefined
    let resolveDelayedJs: ((res: Response) => void) | null = null

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input)
      if (url === '/ffmpeg-case1/ffmpeg-core.js') {
        return new Response(jsBytes, {
          status: 200,
          headers: { 'content-type': 'application/javascript' },
        })
      }
      if (url === '/ffmpeg-case1/ffmpeg-core.wasm') {
        // 延后一个微任务再失败，确保 core.js 已先完成并创建 Blob URL
        await Promise.resolve()
        return new Response(null, { status: 500 })
      }
      if (url === '/ffmpeg-case2/ffmpeg-core.js') {
        siblingSignal = init?.signal ?? undefined
        return await new Promise<Response>((resolve) => {
          resolveDelayedJs = resolve
        })
      }
      if (url === '/ffmpeg-case2/ffmpeg-core.wasm') {
        return new Response(null, { status: 500 })
      }
      return new Response(null, { status: 503 })
    })

    const remuxer1 = new WasmRemuxer()
    try {
      await expect(
        remuxer1.ensureLoaded({ coreBaseUrl: '/ffmpeg-case1' }),
      ).rejects.toSatisfy(
        (err: unknown) => err instanceof WasmRemuxFallbackError && err.reason === 'load_failed',
      )
      expect(createdUrls).toContain('blob:partial-1')
      expect(revokedUrls).toContain('blob:partial-1')
    } finally {
      remuxer1.dispose()
    }

    const remuxer2 = new WasmRemuxer()
    try {
      await expect(
        remuxer2.ensureLoaded({ coreBaseUrl: '/ffmpeg-case2' }),
      ).rejects.toSatisfy(
        (err: unknown) => err instanceof WasmRemuxFallbackError && err.reason === 'load_failed',
      )
      expect(siblingSignal).toBeDefined()
      expect(siblingSignal?.aborted).toBe(true)

      // 即使延迟的 core.js 在中止后仍 resolve，也不会泄漏未撤销的 Blob URL
      const resolveLateJs = resolveDelayedJs as ((res: Response) => void) | null
      if (resolveLateJs) {
        resolveLateJs(
          new Response(jsBytes, {
            status: 200,
            headers: { 'content-type': 'application/javascript' },
          }),
        )
        await new Promise((r) => setTimeout(r, 0))
      }
      for (const u of createdUrls) {
        expect(revokedUrls).toContain(u)
      }
    } finally {
      remuxer2.dispose()
    }
  })

  it('fetchVerifiedCoreBlobUrl / ensureLoaded 将信号中止归类为 aborted，且 remuxToMP4 在 readFile 期间 dispose 时不泄漏输出 Blob URL', async () => {
    // 1. fetchVerifiedCoreBlobUrl: 读取响应体期间被中止时抛出 aborted 而非 load_failed
    const abortCtrl1 = new AbortController()
    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce({
      ok: true,
      status: 200,
      redirected: false,
      url: '/web/ffmpeg/ffmpeg-core.js',
      headers: new Headers({ 'content-type': 'application/javascript' }),
      arrayBuffer: async () => {
        abortCtrl1.abort()
        throw new DOMException('The operation was aborted.', 'AbortError')
      },
    } as unknown as Response)

    await expect(
      fetchVerifiedCoreBlobUrl('/web/ffmpeg/ffmpeg-core.js', 'text/javascript', {
        signal: abortCtrl1.signal,
      }),
    ).rejects.toSatisfy(
      (err: unknown) => err instanceof WasmRemuxFallbackError && err.reason === 'aborted',
    )

    // 2. ensureLoaded: ffmpeg.load 被中止或实例已 dispose 时抛出 aborted 而非遍历完回退为 load_failed
    const jsBytes = new TextEncoder().encode('export default function createFFmpegCore() {}')
    const wasmBytes = new Uint8Array([0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00])
    const abortCtrl2 = new AbortController()
    ffmpegMockHooks.load = async () => {
      abortCtrl2.abort()
      throw new DOMException('Aborted', 'AbortError')
    }
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url.endsWith('.js')) {
        return new Response(jsBytes, {
          status: 200,
          headers: { 'content-type': 'application/javascript' },
        })
      }
      return new Response(wasmBytes, {
        status: 200,
        headers: { 'content-type': 'application/wasm' },
      })
    })

    const remuxerLoadAbort = new WasmRemuxer()
    try {
      await expect(
        // @ts-expect-error 访问私有方法验证加载期中止归类
        remuxerLoadAbort.ensureLoaded({ coreBaseUrl: '/web/ffmpeg', signal: abortCtrl2.signal }),
      ).rejects.toSatisfy(
        (err: unknown) => err instanceof WasmRemuxFallbackError && err.reason === 'aborted',
      )
    } finally {
      ffmpegMockHooks.load = null
      remuxerLoadAbort.dispose()
    }

    // 3. remuxToMP4: readFile 解析前触发 dispose()，不应创建或残留输出 Blob URL
    const createdOutputUrls: string[] = []
    vi.spyOn(URL, 'createObjectURL').mockImplementation(() => {
      const u = `blob:mp4-out-${createdOutputUrls.length + 1}`
      createdOutputUrls.push(u)
      return u
    })
    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      new Response(new Uint8Array([0x1a, 0x45, 0xdf, 0xa3]), {
        status: 200,
        headers: { 'content-length': '4' },
      }),
    )

    const remuxerDisposeDuringRead = new WasmRemuxer()
    const fakeLoadedFfmpeg = {
      writeFile: vi.fn().mockResolvedValue(true),
      exec: vi.fn().mockResolvedValue(0),
      readFile: vi.fn().mockImplementation(async () => {
        remuxerDisposeDuringRead.dispose()
        return new Uint8Array([0x00, 0x00, 0x00, 0x18, 0x66, 0x74, 0x79, 0x70])
      }),
      deleteFile: vi.fn().mockResolvedValue(true),
      on: vi.fn(),
      off: vi.fn(),
      terminate: vi.fn(),
    }
    // @ts-expect-error 注入已加载的伪造 FFmpeg 实例以精确覆盖 readFile 后 dispose 竞态
    remuxerDisposeDuringRead.ffmpeg = fakeLoadedFfmpeg
    // @ts-expect-error 标记已加载
    remuxerDisposeDuringRead.loaded = true

    await expect(
      remuxerDisposeDuringRead.remuxToMP4('/emby/Videos/race/stream.mkv', undefined, {
        container: 'mkv',
      }),
    ).rejects.toSatisfy(
      (err: unknown) => err instanceof WasmRemuxFallbackError && err.reason === 'aborted',
    )
    expect(createdOutputUrls).toHaveLength(0)
  })
})
