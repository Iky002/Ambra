import { deflateSync } from 'node:zlib'
import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  fetchSubtitleWithPolling,
  withAsyncSubtitleQuery,
  withPgsStreamQuery,
} from '../subtitleFetch'
import { PgsCanvasRenderer, PgsStreamParser } from '../pgsRenderer'
import { computeVideoContentBox } from '../assRenderer'
import {
  buildFmp4MediaSegmentWithMeta,
  canDecodeMkvSubtitleTrackInline,
  decodeMkvTrackPayload,
  EBML_ID,
  parseTracks,
  splitCompleteReorderPrefix,
  StreamMkvRemuxer,
  type MkvFrame,
} from '../streamMkvRemuxer'

function concat(...parts: Uint8Array[]): Uint8Array {
  let len = 0
  for (const p of parts) len += p.byteLength
  const out = new Uint8Array(len)
  let off = 0
  for (const p of parts) {
    out.set(p, off)
    off += p.byteLength
  }
  return out
}

function encodeId(id: number): Uint8Array {
  const bytes: number[] = []
  let tmp = id
  while (tmp > 0) {
    bytes.unshift(tmp & 0xff)
    tmp = Math.floor(tmp / 256)
  }
  return new Uint8Array(bytes.length ? bytes : [0])
}

function encodeSize(size: number): Uint8Array {
  if (size < 0x7f) return new Uint8Array([0x80 | size])
  if (size < 0x3fff) return new Uint8Array([0x40 | (size >> 8), size & 0xff])
  if (size < 0x1fffff) {
    return new Uint8Array([0x20 | (size >> 16), (size >> 8) & 0xff, size & 0xff])
  }
  return new Uint8Array([
    0x10 | (size >> 24),
    (size >> 16) & 0xff,
    (size >> 8) & 0xff,
    size & 0xff,
  ])
}

function ebmlEl(id: number, ...payloads: Uint8Array[]): Uint8Array {
  const body = concat(...payloads)
  return concat(encodeId(id), encodeSize(body.byteLength), body)
}

function strBytes(s: string): Uint8Array {
  return new TextEncoder().encode(s)
}

function uintBytes(val: number): Uint8Array {
  if (val === 0) return new Uint8Array([0])
  const bytes: number[] = []
  let tmp = val
  while (tmp > 0) {
    bytes.unshift(tmp & 0xff)
    tmp = Math.floor(tmp / 256)
  }
  return new Uint8Array(bytes)
}

function float64Bytes(val: number): Uint8Array {
  const buf = new ArrayBuffer(8)
  new DataView(buf).setFloat64(0, val, false)
  return new Uint8Array(buf)
}

function makeSimpleBlock(
  trackNumber: number,
  relTimeMs: number,
  flags: number,
  payload: Uint8Array,
): Uint8Array {
  const header = new Uint8Array(4)
  header[0] = 0x80 | trackNumber
  const v = new DataView(header.buffer)
  v.setInt16(1, relTimeMs, false)
  header[3] = flags
  return ebmlEl(EBML_ID.SimpleBlock, concat(header, payload))
}

describe('PGS/ASS/VTT async subtitle polling & 504 resilience', () => {
  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('withAsyncSubtitleQuery appends async=1 only to Ambra /Subtitles/.../Stream.* URLs', () => {
    expect(withAsyncSubtitleQuery('/emby/Videos/1/ms1/Subtitles/2/Stream.sup?api_key=abc')).toBe(
      '/emby/Videos/1/ms1/Subtitles/2/Stream.sup?api_key=abc&async=1',
    )
    expect(withAsyncSubtitleQuery('/emby/Videos/1/ms1/Subtitles/2/Stream.ass')).toBe(
      '/emby/Videos/1/ms1/Subtitles/2/Stream.ass?async=1',
    )
    expect(withAsyncSubtitleQuery('/emby/Videos/1/ms1/Subtitles/2/Stream.sup?async=1')).toBe(
      '/emby/Videos/1/ms1/Subtitles/2/Stream.sup?async=1',
    )
    expect(withAsyncSubtitleQuery('data:text/plain;base64,QUJD')).toBe('data:text/plain;base64,QUJD')
    expect(withAsyncSubtitleQuery('blob:https://example.com/123')).toBe('blob:https://example.com/123')
  })

  it('fetchSubtitleWithPolling retries on 202 Accepted and 504 Gateway Timeout until 200 OK', async () => {
    let calls = 0
    const mockFetch = vi.fn(async () => {
      calls++
      if (calls === 1) {
        return new Response(JSON.stringify({ status: 'extracting' }), {
          status: 202,
          headers: { 'Retry-After': '1' },
        })
      }
      if (calls === 2) {
        return new Response('Gateway Timeout', { status: 504 })
      }
      return new Response('WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nHello', { status: 200 })
    }) as unknown as typeof fetch

    const onExtracting = vi.fn()
    const res = await fetchSubtitleWithPolling('/emby/Videos/1/ms1/Subtitles/2/Stream.vtt?async=1', {
      fetchImpl: mockFetch,
      retryDelayMs: 5,
      onExtracting,
    })
    expect(res.status).toBe(200)
    expect(calls).toBe(3)
    expect(onExtracting).toHaveBeenCalledTimes(1)
  })

  it('fetchSubtitleWithPolling throws explicit timeout error when 202 polling exceeds maxWaitMs', async () => {
    const mockFetch = vi.fn(async () => {
      return new Response(JSON.stringify({ status: 'extracting' }), {
        status: 202,
        headers: { 'Retry-After': '1' },
      })
    }) as unknown as typeof fetch

    await expect(
      fetchSubtitleWithPolling('/emby/Videos/1/ms1/Subtitles/2/Stream.sup?async=1', {
        fetchImpl: mockFetch,
        maxWaitMs: 0,
        retryDelayMs: 5,
      }),
    ).rejects.toThrow(/提取超时/)
  })

  it('fetchSubtitleWithPolling aborts cleanly during retry backoff', async () => {
    const controller = new AbortController()
    const mockFetch = vi.fn(async () => {
      setTimeout(() => controller.abort(), 10)
      return new Response('', { status: 202 })
    }) as unknown as typeof fetch

    await expect(
      fetchSubtitleWithPolling('/emby/Videos/1/ms1/Subtitles/2/Stream.sup?async=1', {
        fetchImpl: mockFetch,
        retryDelayMs: 5000,
        signal: controller.signal,
      }),
    ).rejects.toThrow()
  })

  it('PgsCanvasRenderer.loadFromUrl survives 202/504 extraction polling and parses .sup payload', async () => {
    // Minimal valid PGS PCS + END display set
    const pgsBytes = new Uint8Array([
      // PCS segment (empty composition -> clear)
      0x50, 0x47, 0x00, 0x01, 0x5f, 0x90, 0x00, 0x00, 0x00, 0x00, 0x16, 0x00, 0x0b,
      0x07, 0x80, 0x04, 0x38, 0x10, 0x00, 0x00, 0x80, 0x00, 0x00, 0x00,
      // END segment
      0x50, 0x47, 0x00, 0x01, 0x5f, 0x90, 0x00, 0x00, 0x00, 0x00, 0x80, 0x00, 0x00,
    ])
    let attempt = 0
    vi.spyOn(globalThis, 'fetch').mockImplementation(async () => {
      attempt++
      if (attempt === 1) return new Response('', { status: 504 })
      if (attempt === 2) return new Response('{"status":"extracting"}', { status: 202 })
      return new Response(pgsBytes, { status: 200 })
    })

    const canvas = document.createElement('canvas')
    const renderer = new PgsCanvasRenderer(canvas)
    const onExtracting = vi.fn()
    const count = await renderer.loadFromUrl('/emby/Videos/1/ms1/Subtitles/2/Stream.sup?async=1', {
      onExtracting,
      retryDelayMs: 5,
    })
    expect(count).toBe(1)
    expect(attempt).toBe(3)
    expect(onExtracting).toHaveBeenCalledTimes(1)
    renderer.destroy()
  })
})

describe('ASS canvas layout calculation (preventing 0x0/NaN & off-center subtitles)', () => {
  it('returns null when videoWidth/videoHeight or layout box is not ready yet', () => {
    const v = document.createElement('video')
    Object.defineProperty(v, 'videoWidth', { configurable: true, value: 0 })
    Object.defineProperty(v, 'videoHeight', { configurable: true, value: 0 })
    Object.defineProperty(v, 'offsetWidth', { configurable: true, value: 1280 })
    Object.defineProperty(v, 'offsetHeight', { configurable: true, value: 720 })
    expect(computeVideoContentBox(v)).toBeNull()
  })

  it('centers letterboxed 2.40:1 video inside 16:9 viewport with finite positive dimensions', () => {
    const v = document.createElement('video')
    Object.defineProperty(v, 'videoWidth', { configurable: true, value: 1920 })
    Object.defineProperty(v, 'videoHeight', { configurable: true, value: 800 })
    Object.defineProperty(v, 'offsetWidth', { configurable: true, value: 1280 })
    Object.defineProperty(v, 'offsetHeight', { configurable: true, value: 720 })
    const box = computeVideoContentBox(v)
    expect(box).not.toBeNull()
    expect(box!.cssWidth).toBe(1280)
    expect(box!.cssHeight).toBe(533)
    expect(box!.left).toBe(0)
    expect(box!.top).toBe(94)
    expect(box!.renderWidth).toBeGreaterThan(0)
    expect(box!.renderHeight).toBeGreaterThan(0)
  })
})

describe('StreamMkvRemuxer B-frame boundary splitting, secondary SeekHead & seek gap snap', () => {
  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('splitCompleteReorderPrefix holds back unclosed trailing B-frame mini-GOP without touching monotonic streams', () => {
    const mkFrame = (pts: number, kf = false): MkvFrame => ({
      trackNumber: 1,
      timestampMs: pts,
      isKeyframe: kf,
      data: new Uint8Array([0x00, 0x01]),
    })

    // Monotonic stream -> nothing held back
    const mono = Array.from({ length: 14 }, (_, i) => mkFrame(i * 40, i === 0))
    const monoSplit = splitCompleteReorderPrefix(mono)
    expect(monoSplit.ready).toHaveLength(14)
    expect(monoSplit.tail).toHaveLength(0)

    // B-frame pyramid stream split mid-mini-GOP at the end:
    // mini-GOP 1: I(0), P(160), B(80), B(40), B(120)
    // mini-GOP 2: P(320), B(240), B(200), B(280)
    // mini-GOP 3 (incomplete at chunk end): P(480), B(400)
    const reordered = [
      mkFrame(0, true),
      mkFrame(160),
      mkFrame(80),
      mkFrame(40),
      mkFrame(120),
      mkFrame(320),
      mkFrame(240),
      mkFrame(200),
      mkFrame(280),
      mkFrame(480),
      mkFrame(400),
    ]
    const split = splitCompleteReorderPrefix(reordered, 6)
    expect(split.ready.map((f) => f.timestampMs)).toEqual([0, 160, 80, 40, 120, 320, 240, 200, 280])
    expect(split.tail.map((f) => f.timestampMs)).toEqual([480, 400])

    // Exact endDtsMs continuity across segments
    const seg1 = buildFmp4MediaSegmentWithMeta(split.ready, {
      sequenceNumber: 1,
      trackId: 1,
      defaultSampleDuration: 40,
    })
    const nextChunkFrames = split.tail.concat([mkFrame(360), mkFrame(440)])
    const seg2 = buildFmp4MediaSegmentWithMeta(nextChunkFrames, {
      sequenceNumber: 2,
      trackId: 1,
      defaultSampleDuration: 40,
      baseMediaDecodeTime: seg1.endDtsMs,
    })
    expect(seg2.startDtsMs).toBe(seg1.endDtsMs)
    expect(seg1.endDtsMs).toBe(360)
    expect(seg2.endDtsMs).toBe(520)

    // 4K high-bitrate chunk with only 7 frames still splits off trailing incomplete mini-GOP
    const small4kChunk = [
      mkFrame(0, true),
      mkFrame(160),
      mkFrame(80),
      mkFrame(40),
      mkFrame(120),
      mkFrame(320),
      mkFrame(240),
    ]
    const split4k = splitCompleteReorderPrefix(small4kChunk)
    expect(split4k.ready.map((f) => f.timestampMs)).toEqual([0, 160, 80, 40, 120])
    expect(split4k.tail.map((f) => f.timestampMs)).toEqual([320, 240])
  })

  it('follows secondary SeekHead to discover EOF Cues and snaps video.currentTime across small post-seek MSE gap', async () => {
    const ebmlHeader = ebmlEl(EBML_ID.EBML, ebmlEl(EBML_ID.DocType, strBytes('matroska')))
    const info = ebmlEl(
      EBML_ID.Info,
      ebmlEl(EBML_ID.TimecodeScale, uintBytes(1_000_000)),
      ebmlEl(EBML_ID.Duration, float64Bytes(120_000)),
    )
    const avcC = new Uint8Array([0x01, 0x64, 0x00, 0x28, 0xff, 0xe1, 0x00, 0x04, 0x67, 0x64, 0x00, 0x28])
    const tracks = ebmlEl(
      EBML_ID.Tracks,
      ebmlEl(
        EBML_ID.TrackEntry,
        ebmlEl(EBML_ID.TrackNumber, uintBytes(1)),
        ebmlEl(EBML_ID.TrackType, uintBytes(1)),
        ebmlEl(EBML_ID.CodecID, strBytes('V_MPEG4/ISO/AVC')),
        ebmlEl(EBML_ID.CodecPrivate, avcC),
      ),
    )
    const cluster1 = ebmlEl(
      EBML_ID.Cluster,
      ebmlEl(EBML_ID.Timecode, uintBytes(0)),
      makeSimpleBlock(1, 0, 0x80, new Uint8Array(64).fill(0x11)),
    )
    // Cluster 2 keyframe is at 60.200s (200ms AFTER target seek 60.000s, simulating Cue/B-frame offset!)
    const cluster2 = ebmlEl(
      EBML_ID.Cluster,
      ebmlEl(EBML_ID.Timecode, uintBytes(60_200)),
      makeSimpleBlock(1, 0, 0x80, new Uint8Array(64).fill(0x22)),
      makeSimpleBlock(1, 40, 0x00, new Uint8Array(32).fill(0x23)),
    )

    // Reserve a fixed-size primary SeekHead pointing to secondary SeekHead after clusters+cues
    const buildWithSeekHeadOffset = (secShPos: number, cuesPos: number, c1Pos: number, c2Pos: number) => {
      const sh1 = ebmlEl(
        EBML_ID.SeekHead,
        ebmlEl(
          EBML_ID.Seek,
          ebmlEl(EBML_ID.SeekID, encodeId(EBML_ID.SeekHead)),
          ebmlEl(EBML_ID.SeekPosition, uintBytes(secShPos)),
        ),
      )
      const cues = ebmlEl(
        EBML_ID.Cues,
        ebmlEl(
          EBML_ID.CuePoint,
          ebmlEl(EBML_ID.CueTime, uintBytes(0)),
          ebmlEl(
            EBML_ID.CueTrackPositions,
            ebmlEl(EBML_ID.CueTrack, uintBytes(1)),
            ebmlEl(EBML_ID.CueClusterPosition, uintBytes(c1Pos)),
          ),
        ),
        ebmlEl(
          EBML_ID.CuePoint,
          ebmlEl(EBML_ID.CueTime, uintBytes(60_000)),
          ebmlEl(
            EBML_ID.CueTrackPositions,
            ebmlEl(EBML_ID.CueTrack, uintBytes(1)),
            ebmlEl(EBML_ID.CueClusterPosition, uintBytes(c2Pos)),
          ),
        ),
      )
      const sh2 = ebmlEl(
        EBML_ID.SeekHead,
        ebmlEl(
          EBML_ID.Seek,
          ebmlEl(EBML_ID.SeekID, encodeId(EBML_ID.Cues)),
          ebmlEl(EBML_ID.SeekPosition, uintBytes(cuesPos)),
        ),
      )
      return { sh1, cues, sh2 }
    }

    // Converge exact offsets in 2 passes
    let secShPos = 500
    let cuesPos = 300
    let c1Pos = 100
    let c2Pos = 200
    for (let pass = 0; pass < 4; pass++) {
      const { sh1, cues } = buildWithSeekHeadOffset(secShPos, cuesPos, c1Pos, c2Pos)
      c1Pos = sh1.byteLength + info.byteLength + tracks.byteLength
      c2Pos = c1Pos + cluster1.byteLength
      cuesPos = c2Pos + cluster2.byteLength
      secShPos = cuesPos + cues.byteLength
    }
    const { sh1, cues, sh2 } = buildWithSeekHeadOffset(secShPos, cuesPos, c1Pos, c2Pos)
    const segment = ebmlEl(EBML_ID.Segment, concat(sh1, info, tracks, cluster1, cluster2, cues, sh2))
    const fileBytes = concat(ebmlHeader, segment)

    // Mock MediaSource + SourceBuffer with dynamic buffered range tracking
    const ranges: Array<[number, number]> = []
    class MockSourceBuffer extends EventTarget {
      updating = false
      get buffered() {
        return {
          length: ranges.length,
          start: (i: number) => ranges[i][0],
          end: (i: number) => ranges[i][1],
        } as unknown as TimeRanges
      }
      abort() {}
      remove(s: number, e: number) {
        for (let i = ranges.length - 1; i >= 0; i--) {
          if (ranges[i][0] >= s && ranges[i][1] <= e) ranges.splice(i, 1)
        }
        queueMicrotask(() => this.dispatchEvent(new Event('updateend')))
      }
      appendBuffer(buf: ArrayBuffer) {
        const u8 = new Uint8Array(buf)
        // Inspect tfdt if moof present to simulate browser buffered range
        if (u8.byteLength > 40 && String.fromCharCode(u8[4], u8[5], u8[6], u8[7]) === 'moof') {
          // Find 'tfdt'
          for (let i = 0; i < u8.byteLength - 20; i++) {
            if (
              u8[i + 4] === 0x74 &&
              u8[i + 5] === 0x66 &&
              u8[i + 6] === 0x64 &&
              u8[i + 7] === 0x74
            ) {
              const v = new DataView(u8.buffer, u8.byteOffset + i + 12, 8)
              const ms = v.getUint32(0, false) * 0x100000000 + v.getUint32(4, false)
              ranges.push([ms / 1000, ms / 1000 + 2])
              break
            }
          }
        }
        queueMicrotask(() => this.dispatchEvent(new Event('updateend')))
      }
    }
    class MockMediaSource extends EventTarget {
      readyState = 'open'
      duration = 0
      static isTypeSupported = () => true
      addSourceBuffer() {
        return new MockSourceBuffer()
      }
      endOfStream() {
        this.readyState = 'ended'
      }
    }

    const origMS = globalThis.MediaSource
    const origCreateObj = URL.createObjectURL
    const origRevokeObj = URL.revokeObjectURL
    globalThis.MediaSource = MockMediaSource as unknown as typeof MediaSource
    URL.createObjectURL = vi.fn(() => 'blob:mock-ms')
    URL.revokeObjectURL = vi.fn()

    try {
      const mockFetch = vi.fn(async (_url: RequestInfo | URL, init?: RequestInit) => {
        const range = ((init?.headers || {}) as Record<string, string>).Range || ''
        const m = /bytes=(\d+)-(\d+)/.exec(range)
        const s = m ? Number(m[1]) : 0
        const e = m ? Math.min(fileBytes.byteLength - 1, Number(m[2])) : fileBytes.byteLength - 1
        const slice = fileBytes.slice(s, e + 1)
        return new Response(slice, {
          status: 206,
          headers: {
            'Content-Range': `bytes ${s}-${e}/${fileBytes.byteLength}`,
            'Content-Length': String(slice.byteLength),
          },
        })
      }) as unknown as typeof fetch

      const videoEl = document.createElement('video')
      Object.defineProperty(videoEl, 'buffered', {
        configurable: true,
        get: () =>
          ({
            length: ranges.length,
            start: (i: number) => ranges[i][0],
            end: (i: number) => ranges[i][1],
          }) as unknown as TimeRanges,
      })
      Object.defineProperty(videoEl, 'src', {
        configurable: true,
        set: () => {
          queueMicrotask(() => {
            // Dispatch sourceopen on created MediaSource
          })
        },
        get: () => 'blob:mock-ms',
      })
      // Intercept MediaSource construction so we can trigger sourceopen immediately
      const origCtor = MockMediaSource
      globalThis.MediaSource = class extends origCtor {
        constructor() {
          super()
          queueMicrotask(() => this.dispatchEvent(new Event('sourceopen')))
        }
      } as unknown as typeof MediaSource

      const remuxer = new StreamMkvRemuxer()
      const meta = await remuxer.attach(videoEl, '/emby/Videos/sh2/stream', {}, {
        fetchImpl: mockFetch,
        initialHeaderBytes: 256,
        chunkSizeBytes: 256 * 1024,
      })
      // Verified secondary SeekHead resolved both EOF CuePoints!
      expect(meta.cuesCount).toBe(2)

      await new Promise((r) => setTimeout(r, 30))

      // Seek to 60.0s where Cue jumps to Cluster 2 starting at 60.200s (0.2s MSE gap!)
      Object.defineProperty(videoEl, 'currentTime', { configurable: true, writable: true, value: 60.0 })
      videoEl.dispatchEvent(new Event('seeking'))
      await new Promise((r) => setTimeout(r, 50))

      // Universal post-seek gap snap must advance currentTime into [60.200, 62.200] so MSE unblocks!
      expect(videoEl.currentTime).toBeGreaterThanOrEqual(60.2)
      expect(videoEl.currentTime).toBeLessThan(60.3)

      remuxer.dispose()
    } finally {
      globalThis.MediaSource = origMS
      URL.createObjectURL = origCreateObj
      URL.revokeObjectURL = origRevokeObj
    }
  })
})

function buildSupSegment(pts90k: number, segType: number, payload: Uint8Array): Uint8Array {
  const out = new Uint8Array(13 + payload.byteLength)
  const v = new DataView(out.buffer)
  out[0] = 0x50 // 'P'
  out[1] = 0x47 // 'G'
  v.setUint32(2, pts90k >>> 0, false)
  v.setUint32(6, 0, false)
  out[10] = segType
  v.setUint16(11, payload.byteLength, false)
  out.set(payload, 13)
  return out
}

function buildMkvPgsSegment(segType: number, payload: Uint8Array): Uint8Array {
  const out = new Uint8Array(3 + payload.byteLength)
  const v = new DataView(out.buffer)
  out[0] = segType
  v.setUint16(1, payload.byteLength, false)
  out.set(payload, 3)
  return out
}

function makeVisiblePgsPayloads() {
  // PCS: 1920x1080, 1 object (id=0, window=0, x=10, y=20)
  const pcs = new Uint8Array([
    0x07, 0x80, // width 1920
    0x04, 0x38, // height 1080
    0x10, // frame rate
    0x00, 0x01, // comp number
    0x80, // epoch start
    0x00, // palette update = 0
    0x00, // palette id = 0
    0x01, // 1 composition object
    0x00, 0x00, // object id = 0
    0x00, // window id = 0
    0x00, // not cropped
    0x00, 0x0a, // x = 10
    0x00, 0x14, // y = 20
  ])
  // PDS: palette id=0, version=0, entry 1 = bright white opaque (Y=235, Cr=128, Cb=128, A=255)
  const pds = new Uint8Array([0x00, 0x00, 0x01, 0xeb, 0x80, 0x80, 0xff])
  // ODS: object id=0, version=0, first+last(0xc0), dataLen=7 (4 bytes w/h + 3 bytes RLE: 2x color1 + EOL)
  const ods = new Uint8Array([
    0x00, 0x00, 0x00, 0xc0,
    0x00, 0x00, 0x07,
    0x00, 0x02, // width 2
    0x00, 0x01, // height 1
    0x01, 0x01, 0x00, 0x00, // 2 pixels of color 1 + EOL
  ])
  const end = new Uint8Array(0)
  return { pcs, pds, ods, end }
}

describe('Progressive PGS streaming & Stream MKV inline PGS decoding', () => {
  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('withPgsStreamQuery appends stream=1 only to bitmap .sup/.pgssub stream URLs', () => {
    expect(withPgsStreamQuery('/emby/Videos/1/ms1/Subtitles/2/Stream.sup?api_key=abc')).toBe(
      '/emby/Videos/1/ms1/Subtitles/2/Stream.sup?api_key=abc&stream=1',
    )
    expect(withPgsStreamQuery('/emby/Videos/1/ms1/Subtitles/2/Stream.sup?stream=1')).toBe(
      '/emby/Videos/1/ms1/Subtitles/2/Stream.sup?stream=1',
    )
    expect(withPgsStreamQuery('/emby/Videos/1/ms1/Subtitles/2/Stream.ass')).toBe(
      '/emby/Videos/1/ms1/Subtitles/2/Stream.ass',
    )
    expect(withPgsStreamQuery('blob:https://example.com/abc')).toBe('blob:https://example.com/abc')
  })

  it('PgsStreamParser.pushSupChunk parses incremental display sets split across arbitrary chunk boundaries', () => {
    const { pcs, pds, ods, end } = makeVisiblePgsPayloads()
    const ds1 = concat(
      buildSupSegment(90_000 * 2, 0x16, pcs),
      buildSupSegment(90_000 * 2, 0x14, pds),
      buildSupSegment(90_000 * 2, 0x15, ods),
      buildSupSegment(90_000 * 2, 0x80, end),
    )
    const ds2 = concat(
      buildSupSegment(90_000 * 5, 0x16, new Uint8Array([0x07, 0x80, 0x04, 0x38, 0x10, 0x00, 0x02, 0x00, 0x00, 0x00, 0x00])),
      buildSupSegment(90_000 * 5, 0x80, end),
    )
    const full = concat(ds1, ds2)

    const parser = new PgsStreamParser()
    const collected = []
    // Feed in tiny 7-byte slices to stress cross-chunk framing
    for (let i = 0; i < full.byteLength; i += 7) {
      collected.push(...parser.pushSupChunk(full.subarray(i, Math.min(full.byteLength, i + 7))))
    }
    expect(collected).toHaveLength(2)
    expect(collected[0].pts).toBeCloseTo(2.0, 3)
    expect(collected[0].isClear).toBe(false)
    expect(collected[0].objects).toHaveLength(1)
    expect(collected[0].objects[0].x).toBe(10)
    expect(collected[0].objects[0].y).toBe(20)
    expect(collected[1].pts).toBeCloseTo(5.0, 3)
    expect(collected[1].isClear).toBe(true)
  })

  it('PgsStreamParser.pushMkvPacket parses raw MKV S_HDMV/PGS blocks without 10-byte PG+PTS header', () => {
    const { pcs, pds, ods, end } = makeVisiblePgsPayloads()
    const parser = new PgsStreamParser()

    expect(parser.pushMkvPacket(12.5, buildMkvPgsSegment(0x16, pcs))).toHaveLength(0)
    expect(parser.pushMkvPacket(12.5, buildMkvPgsSegment(0x14, pds))).toHaveLength(0)
    expect(parser.pushMkvPacket(12.5, buildMkvPgsSegment(0x15, ods))).toHaveLength(0)
    const emitted = parser.pushMkvPacket(12.5, buildMkvPgsSegment(0x80, end))

    expect(emitted).toHaveLength(1)
    expect(emitted[0].pts).toBeCloseTo(12.5, 3)
    expect(emitted[0].isClear).toBe(false)
    expect(emitted[0].objects).toHaveLength(1)
  })

  it('PgsCanvasRenderer.loadFromUrl renders early DisplaySets progressively before HTTP stream finishes', async () => {
    const { pcs, pds, ods, end } = makeVisiblePgsPayloads()
    const ds1 = concat(
      buildSupSegment(90_000 * 1, 0x16, pcs),
      buildSupSegment(90_000 * 1, 0x14, pds),
      buildSupSegment(90_000 * 1, 0x15, ods),
      buildSupSegment(90_000 * 1, 0x80, end),
    )
    const ds2 = concat(
      buildSupSegment(90_000 * 10, 0x16, pcs),
      buildSupSegment(90_000 * 10, 0x80, end),
    )

    let releaseSecondChunk!: () => void
    const secondChunkGate = new Promise<void>((resolve) => {
      releaseSecondChunk = resolve
    })

    const body = new ReadableStream<Uint8Array>({
      async start(controller) {
        controller.enqueue(ds1)
        await secondChunkGate
        controller.enqueue(ds2)
        controller.close()
      },
    })

    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      new Response(body, { status: 200, headers: { 'Content-Type': 'application/octet-stream' } }),
    )

    const canvas = document.createElement('canvas')
    const renderer = new PgsCanvasRenderer(canvas)
    renderer.renderAtTime(1.5)

    const loadPromise = renderer.loadFromUrl('/emby/Videos/1/ms1/Subtitles/2/Stream.sup?stream=1')

    // Wait briefly for chunk #1 to be processed while stream is still open!
    await new Promise((r) => setTimeout(r, 25))
    expect(renderer.getCueCount()).toBe(1)

    releaseSecondChunk()
    const total = await loadPromise
    expect(total).toBe(2)
    expect(renderer.getCueCount()).toBe(2)
    renderer.destroy()
  })

  it('parseTracks & decodeMkvTrackPayload handle zlib (algo=0), header stripping (algo=3), and reject encrypted tracks', async () => {
    const rawPayload = new Uint8Array([0x16, 0x00, 0x04, 0xde, 0xad, 0xbe, 0xef])
    const deflated = new Uint8Array(deflateSync(rawPayload))

    const tracksBody = concat(
      // Track 3: S_HDMV/PGS with zlib ContentCompression (implicit default algo=0)
      ebmlEl(
        EBML_ID.TrackEntry,
        ebmlEl(EBML_ID.TrackNumber, uintBytes(3)),
        ebmlEl(EBML_ID.TrackType, uintBytes(0x11)),
        ebmlEl(EBML_ID.CodecID, strBytes('S_HDMV/PGS')),
        ebmlEl(
          EBML_ID.ContentEncodings,
          ebmlEl(
            EBML_ID.ContentEncoding,
            ebmlEl(EBML_ID.ContentEncodingType, uintBytes(0)),
            ebmlEl(EBML_ID.ContentCompression),
          ),
        ),
      ),
      // Track 4: S_HDMV/PGS with header stripping (algo=3, settings=[0x16, 0x00])
      ebmlEl(
        EBML_ID.TrackEntry,
        ebmlEl(EBML_ID.TrackNumber, uintBytes(4)),
        ebmlEl(EBML_ID.TrackType, uintBytes(0x11)),
        ebmlEl(EBML_ID.CodecID, strBytes('S_HDMV/PGS')),
        ebmlEl(
          EBML_ID.ContentEncodings,
          ebmlEl(
            EBML_ID.ContentEncoding,
            ebmlEl(
              EBML_ID.ContentCompression,
              ebmlEl(EBML_ID.ContentCompAlgo, uintBytes(3)),
              ebmlEl(EBML_ID.ContentCompSettings, new Uint8Array([0x16, 0x00])),
            ),
          ),
        ),
      ),
      // Track 5: Encrypted S_HDMV/PGS (ContentEncodingType=1)
      ebmlEl(
        EBML_ID.TrackEntry,
        ebmlEl(EBML_ID.TrackNumber, uintBytes(5)),
        ebmlEl(EBML_ID.TrackType, uintBytes(0x11)),
        ebmlEl(EBML_ID.CodecID, strBytes('S_HDMV/PGS')),
        ebmlEl(
          EBML_ID.ContentEncodings,
          ebmlEl(
            EBML_ID.ContentEncoding,
            ebmlEl(EBML_ID.ContentEncodingType, uintBytes(1)),
          ),
        ),
      ),
    )

    const tracks = parseTracks(tracksBody)
    expect(tracks).toHaveLength(3)
    expect(tracks[0].contentCompressionAlgo).toBe(0)
    expect(canDecodeMkvSubtitleTrackInline(tracks[0])).toBe(true)
    expect(tracks[1].contentCompressionAlgo).toBe(3)
    expect(canDecodeMkvSubtitleTrackInline(tracks[1])).toBe(true)
    expect(tracks[2].isEncrypted).toBe(true)
    expect(canDecodeMkvSubtitleTrackInline(tracks[2])).toBe(false)

    const decodedZlib = await decodeMkvTrackPayload(tracks[0], deflated)
    expect(Array.from(decodedZlib)).toEqual(Array.from(rawPayload))

    const decodedStrip = await decodeMkvTrackPayload(tracks[1], new Uint8Array([0x04, 0xde, 0xad, 0xbe, 0xef]))
    expect(Array.from(decodedStrip)).toEqual(Array.from(rawPayload))
  })

  it('StreamMkvRemuxer delivers zlib-compressed inline S_HDMV/PGS packets, replays on track switch, and resets on seek', async () => {
    const { pcs, pds, ods, end } = makeVisiblePgsPayloads()
    const mkvPgsBundle1 = concat(
      buildMkvPgsSegment(0x16, pcs),
      buildMkvPgsSegment(0x14, pds),
      buildMkvPgsSegment(0x15, ods),
      buildMkvPgsSegment(0x80, end),
    )
    const mkvPgsBundle2 = concat(
      buildMkvPgsSegment(0x16, pcs),
      buildMkvPgsSegment(0x80, end),
    )

    const ebmlHeader = ebmlEl(EBML_ID.EBML, ebmlEl(EBML_ID.DocType, strBytes('matroska')))
    const info = ebmlEl(
      EBML_ID.Info,
      ebmlEl(EBML_ID.TimecodeScale, uintBytes(1_000_000)),
      ebmlEl(EBML_ID.Duration, float64Bytes(120_000)),
    )
    const avcC = new Uint8Array([0x01, 0x64, 0x00, 0x28, 0xff, 0xe1, 0x00, 0x04, 0x67, 0x64, 0x00, 0x28])
    const tracks = ebmlEl(
      EBML_ID.Tracks,
      ebmlEl(
        EBML_ID.TrackEntry,
        ebmlEl(EBML_ID.TrackNumber, uintBytes(1)),
        ebmlEl(EBML_ID.TrackType, uintBytes(1)),
        ebmlEl(EBML_ID.CodecID, strBytes('V_MPEG4/ISO/AVC')),
        ebmlEl(EBML_ID.CodecPrivate, avcC),
      ),
      ebmlEl(
        EBML_ID.TrackEntry,
        ebmlEl(EBML_ID.TrackNumber, uintBytes(3)),
        ebmlEl(EBML_ID.TrackType, uintBytes(0x11)),
        ebmlEl(EBML_ID.CodecID, strBytes('S_HDMV/PGS')),
        ebmlEl(
          EBML_ID.ContentEncodings,
          ebmlEl(
            EBML_ID.ContentEncoding,
            ebmlEl(EBML_ID.ContentCompression, ebmlEl(EBML_ID.ContentCompAlgo, uintBytes(0))),
          ),
        ),
      ),
    )
    const cluster1 = ebmlEl(
      EBML_ID.Cluster,
      ebmlEl(EBML_ID.Timecode, uintBytes(0)),
      makeSimpleBlock(1, 0, 0x80, new Uint8Array(64).fill(0x11)),
      makeSimpleBlock(3, 1500, 0x00, new Uint8Array(deflateSync(mkvPgsBundle1))),
    )
    const cluster2 = ebmlEl(
      EBML_ID.Cluster,
      ebmlEl(EBML_ID.Timecode, uintBytes(60_000)),
      makeSimpleBlock(1, 0, 0x80, new Uint8Array(64).fill(0x22)),
      makeSimpleBlock(3, 500, 0x00, new Uint8Array(deflateSync(mkvPgsBundle2))),
    )
    const c1Pos = info.byteLength + tracks.byteLength
    const c2Pos = c1Pos + cluster1.byteLength
    const cues = ebmlEl(
      EBML_ID.Cues,
      ebmlEl(
        EBML_ID.CuePoint,
        ebmlEl(EBML_ID.CueTime, uintBytes(0)),
        ebmlEl(
          EBML_ID.CueTrackPositions,
          ebmlEl(EBML_ID.CueTrack, uintBytes(1)),
          ebmlEl(EBML_ID.CueClusterPosition, uintBytes(c1Pos)),
        ),
      ),
      ebmlEl(
        EBML_ID.CuePoint,
        ebmlEl(EBML_ID.CueTime, uintBytes(60_000)),
        ebmlEl(
          EBML_ID.CueTrackPositions,
          ebmlEl(EBML_ID.CueTrack, uintBytes(1)),
          ebmlEl(EBML_ID.CueClusterPosition, uintBytes(c2Pos)),
        ),
      ),
    )
    const segment = ebmlEl(EBML_ID.Segment, concat(info, tracks, cluster1, cluster2, cues))
    const fileBytes = concat(ebmlHeader, segment)

    const ranges: Array<[number, number]> = []
    class MockSourceBuffer extends EventTarget {
      updating = false
      get buffered() {
        return {
          length: ranges.length,
          start: (i: number) => ranges[i][0],
          end: (i: number) => ranges[i][1],
        } as unknown as TimeRanges
      }
      abort() {}
      remove() {
        ranges.length = 0
        queueMicrotask(() => this.dispatchEvent(new Event('updateend')))
      }
      appendBuffer() {
        ranges.push([0, 2])
        queueMicrotask(() => this.dispatchEvent(new Event('updateend')))
      }
    }
    class MockMediaSource extends EventTarget {
      readyState = 'open'
      duration = 0
      static isTypeSupported = () => true
      constructor() {
        super()
        queueMicrotask(() => this.dispatchEvent(new Event('sourceopen')))
      }
      addSourceBuffer() {
        return new MockSourceBuffer()
      }
      endOfStream() {
        this.readyState = 'ended'
      }
    }

    const origMS = globalThis.MediaSource
    const origCreateObj = URL.createObjectURL
    const origRevokeObj = URL.revokeObjectURL
    globalThis.MediaSource = MockMediaSource as unknown as typeof MediaSource
    URL.createObjectURL = vi.fn(() => 'blob:mock-ms-pgs')
    URL.revokeObjectURL = vi.fn()

    try {
      const mockFetch = vi.fn(async (_url: RequestInfo | URL, init?: RequestInit) => {
        const range = ((init?.headers || {}) as Record<string, string>).Range || ''
        const m = /bytes=(\d+)-(\d+)/.exec(range)
        const s = m ? Number(m[1]) : 0
        const e = m ? Math.min(fileBytes.byteLength - 1, Number(m[2])) : fileBytes.byteLength - 1
        const slice = fileBytes.slice(s, e + 1)
        return new Response(slice, {
          status: 206,
          headers: {
            'Content-Range': `bytes ${s}-${e}/${fileBytes.byteLength}`,
            'Content-Length': String(slice.byteLength),
          },
        })
      }) as unknown as typeof fetch

      const videoEl = document.createElement('video')
      Object.defineProperty(videoEl, 'buffered', {
        configurable: true,
        get: () =>
          ({
            length: ranges.length,
            start: (i: number) => ranges[i][0],
            end: (i: number) => ranges[i][1],
          }) as unknown as TimeRanges,
      })
      Object.defineProperty(videoEl, 'src', {
        configurable: true,
        set: () => {},
        get: () => 'blob:mock-ms-pgs',
      })

      const remuxer = new StreamMkvRemuxer()
      await remuxer.attach(videoEl, '/emby/Videos/pgs-inline/stream', {}, {
        fetchImpl: mockFetch,
        initialHeaderBytes: fileBytes.byteLength,
        chunkSizeBytes: 256 * 1024,
      })

      // Wait for initial pump to ingest cluster 1 + 2 PGS packets into recent ring buffer
      await new Promise((r) => setTimeout(r, 50))

      // Attach inline subtitle sink mid-playback -> must replay buffered packets!
      const received: Array<{ pts: number; bytes: Uint8Array }> = []
      const onReset = vi.fn()
      const attached = remuxer.setSubtitleSink(0, {
        onPacket: (ptsSec, data) => {
          received.push({ pts: ptsSec, bytes: data })
        },
        onReset,
      })
      expect(attached).toBe(true)

      await new Promise((r) => setTimeout(r, 50))
      expect(received.length).toBeGreaterThanOrEqual(1)
      expect(received[0].pts).toBeCloseTo(1.5, 2)
      expect(Array.from(received[0].bytes)).toEqual(Array.from(mkvPgsBundle1))

      // Out-of-bounds ordinal must return false (never mis-match MKV trackNumber)
      expect(
        remuxer.setSubtitleSink(3, {
          onPacket: () => {},
        }),
      ).toBe(false)

      // Feed received inline packet into PgsCanvasRenderer in inline mode
      const canvas = document.createElement('canvas')
      const renderer = new PgsCanvasRenderer(canvas)
      renderer.startInlineMode()
      renderer.pushMkvPacket(received[0].pts, received[0].bytes)
      expect(renderer.getCueCount()).toBe(1)

      // resetInlineEpoch clears stale pre-seek displaySets to prevent ghost subtitles after unbuffered seeks
      renderer.resetInlineEpoch()
      expect(renderer.getCueCount()).toBe(0)

      // Re-attach valid ordinal 0 and trigger seek -> sink.onReset must fire
      expect(
        remuxer.setSubtitleSink(0, {
          onPacket: () => {},
          onReset,
        }),
      ).toBe(true)
      Object.defineProperty(videoEl, 'currentTime', { configurable: true, writable: true, value: 60.0 })
      videoEl.dispatchEvent(new Event('seeking'))
      await new Promise((r) => setTimeout(r, 40))
      expect(onReset).toHaveBeenCalled()

      renderer.destroy()
      remuxer.dispose()
    } finally {
      globalThis.MediaSource = origMS
      URL.createObjectURL = origCreateObj
      URL.revokeObjectURL = origRevokeObj
    }
  })
})

