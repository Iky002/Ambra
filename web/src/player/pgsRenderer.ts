/**
 * 纯 TypeScript 零依赖 Blu-ray PGS (.sup) 图形字幕解码与 Canvas 同步渲染器。
 *
 * 完整实现 Blu-ray Presentation Graphic Stream (PGS) 规范：
 * - 头部魔数 0x50 0x47 ('PG') + 90kHz PTS/DTS 时间戳
 * - 0x14 PDS (Palette Definition Segment): YCbCr (BT.709) + Alpha -> RGBA 调色板
 * - 0x15 ODS (Object Definition Segment): 支持跨分片拼接 (First/Last sequence flag) 与 PGS RLE 位图解码
 * - 0x16 PCS (Presentation Composition Segment): 画布尺寸、Composition State、对象坐标与裁剪区域
 * - 0x17 WDS (Window Definition Segment): 窗口定义
 * - 0x80 END (End of Display Set): 提交完整渲染帧
 */

import {
  isRetryableSubtitleExtractStatus,
  pollSubtitleAfterRetryableResponse,
} from './subtitleFetch'

interface PgsPaletteEntry {
  r: number
  g: number
  b: number
  a: number
}

interface PgsObject {
  id: number
  width: number
  height: number
  /** 紧凑 PGS RLE 压缩位图负载（按需惰性解码，避免整片预解压占用数百 MB 内存） */
  rleData: Uint8Array
}

interface PgsCompositionObject {
  objectId: number
  windowId: number
  x: number
  y: number
  cropped: boolean
  cropX: number
  cropY: number
  cropWidth: number
  cropHeight: number
}

interface PgsWindow {
  id: number
  x: number
  y: number
  width: number
  height: number
}

export interface PgsDisplaySet {
  pts: number // 秒
  width: number
  height: number
  paletteId: number
  objects: Array<{
    readonly imageData: ImageData
    x: number
    y: number
  }>
  isClear: boolean
}

const SEG_PDS = 0x14
const SEG_ODS = 0x15
const SEG_PCS = 0x16
const SEG_WDS = 0x17
const SEG_END = 0x80

/** 限制单字幕帧最大像素数（4K 上限），防止恶意 .sup 字幕 OOM 炸弹 */
export const MAX_PGS_FRAME_PIXELS = 4096 * 2160
const MAX_PGS_ODS_BYTES = 16 * 1024 * 1024
/** 最近解码 RGBA ImageData 的有界 LRU 缓存容量（仅保留最近活跃的少量字幕帧） */
export const MAX_PGS_DECODED_CACHE_ENTRIES = 12

function isValidPgsDimensions(width: number, height: number): boolean {
  return width > 0 && height > 0 && width * height <= MAX_PGS_FRAME_PIXELS
}

function clampByte(v: number): number {
  return v < 0 ? 0 : v > 255 ? 255 : v | 0
}

/**
 * BT.709 limited-range YCbCr -> RGBA 转换
 */
function ycbcrToRgba(y: number, cr: number, cb: number, a: number): PgsPaletteEntry {
  const yNorm = y - 16
  const cbNorm = cb - 128
  const crNorm = cr - 128

  const r = clampByte(1.164383 * yNorm + 1.792741 * crNorm)
  const g = clampByte(1.164383 * yNorm - 0.213249 * cbNorm - 0.532909 * crNorm)
  const b = clampByte(1.164383 * yNorm + 2.112402 * cbNorm)
  return { r, g, b, a }
}

/**
 * 解码 PGS RLE 压缩位图数据为调色板索引数组
 */
export function decodePgsRle(
  data: Uint8Array,
  width: number,
  height: number,
): Uint8Array {
  if (!isValidPgsDimensions(width, height)) {
    return new Uint8Array(0)
  }
  const pixels = new Uint8Array(width * height)
  let x = 0
  let y = 0
  let i = 0
  const len = data.length

  while (i < len && y < height) {
    const b = data[i++]
    if (b !== 0) {
      if (x < width) pixels[y * width + x] = b
      x++
      continue
    }

    if (i >= len) break
    const flag = data[i++]
    if (flag === 0) {
      // 行结束 (EOL)
      x = 0
      y++
      continue
    }

    const isLong = (flag & 0x40) !== 0
    const hasColor = (flag & 0x80) !== 0
    let runLength = flag & 0x3f

    if (isLong) {
      if (i >= len) break
      runLength = (runLength << 8) | data[i++]
    }

    let color = 0
    if (hasColor) {
      if (i >= len) break
      color = data[i++]
    }

    if (color !== 0) {
      const rowOffset = y * width
      const endX = Math.min(width, x + runLength)
      for (let px = x; px < endX; px++) {
        pixels[rowOffset + px] = color
      }
    }
    x += runLength
  }

  return pixels
}

function buildCompactPaletteTable(palette: Map<number, PgsPaletteEntry>): Uint8Array {
  const table = new Uint8Array(256 * 4)
  for (const [idx, entry] of palette.entries()) {
    if (idx < 0 || idx > 255 || entry.a <= 0) continue
    const off = idx * 4
    table[off] = entry.r
    table[off + 1] = entry.g
    table[off + 2] = entry.b
    table[off + 3] = entry.a
  }
  return table
}

function decodeLazyObjectImageData(
  rleData: Uint8Array,
  objWidth: number,
  objHeight: number,
  srcX: number,
  srcY: number,
  drawW: number,
  drawH: number,
  paletteTable: Uint8Array,
): ImageData {
  const pixels = decodePgsRle(rleData, objWidth, objHeight)
  const rgba = new Uint8ClampedArray(drawW * drawH * 4)
  for (let row = 0; row < drawH; row++) {
    const objRowStart = (srcY + row) * objWidth + srcX
    const outRowStart = row * drawW * 4
    for (let col = 0; col < drawW; col++) {
      const palOff = pixels[objRowStart + col] * 4
      const alpha = paletteTable[palOff + 3]
      if (alpha > 0) {
        const dst = outRowStart + col * 4
        rgba[dst] = paletteTable[palOff]
        rgba[dst + 1] = paletteTable[palOff + 1]
        rgba[dst + 2] = paletteTable[palOff + 2]
        rgba[dst + 3] = alpha
      }
    }
  }
  return new ImageData(rgba, drawW, drawH)
}

const MAX_SUP_LEFTOVER_BYTES = 128 * 1024

/**
 * 增量式 PGS 字幕流解析器：
 * - `pushSupChunk(chunk)`: 支持任意字节边界切分的标准 `.sup` HTTP 流式输入（边下边显）；
 * - `pushMkvPacket(ptsSec, payload)`: 支持 Matroska `S_HDMV/PGS` 原始轨数据包（无 10 字节 PG+PTS+DTS 前缀），供 Stream MKV (MSE) 零服务端开销直解；
 * - 惰性解码 + 有界 LRU 缓存，避免整片位图常驻内存。
 */
export class PgsStreamParser {
  private decodedLruCache = new Map<number, ImageData>()
  private nextLazyObjectId = 1
  private palettes = new Map<number, Map<number, PgsPaletteEntry>>()
  private objects = new Map<number, PgsObject>()
  private windows = new Map<number, PgsWindow>()
  private pendingOds = new Map<
    number,
    { width: number; height: number; expectedLen: number; chunks: Uint8Array[]; totalLen: number }
  >()
  private currentPcs: {
    pts: number
    width: number
    height: number
    paletteId: number
    compositionObjects: PgsCompositionObject[]
  } | null = null
  private leftover = new Uint8Array(0)

  private getCachedOrDecode(key: number, factory: () => ImageData): ImageData {
    const hit = this.decodedLruCache.get(key)
    if (hit) {
      this.decodedLruCache.delete(key)
      this.decodedLruCache.set(key, hit)
      return hit
    }
    const decoded = factory()
    if (this.decodedLruCache.size >= MAX_PGS_DECODED_CACHE_ENTRIES) {
      const oldestKey = this.decodedLruCache.keys().next().value
      if (oldestKey !== undefined) {
        this.decodedLruCache.delete(oldestKey)
      }
    }
    this.decodedLruCache.set(key, decoded)
    return decoded
  }

  /** Seek 跨越不同 MKV Cluster 时清理未闭合的临时段，保留已解码缓存 */
  resetTransient(): void {
    this.currentPcs = null
    this.pendingOds.clear()
    this.leftover = new Uint8Array(0)
  }

  /** 重置全部解析状态 */
  reset(): void {
    this.decodedLruCache.clear()
    this.palettes.clear()
    this.objects.clear()
    this.windows.clear()
    this.pendingOds.clear()
    this.currentPcs = null
    this.leftover = new Uint8Array(0)
  }

  private processSegment(
    bytes: Uint8Array,
    view: DataView,
    pts: number,
    segType: number,
    segSize: number,
    payloadStart: number,
    payloadEnd: number,
    out: PgsDisplaySet[],
  ): void {
    if (segType === SEG_PCS && segSize >= 11) {
      const width = view.getUint16(payloadStart, false)
      const height = view.getUint16(payloadStart + 2, false)
      const compositionState = bytes[payloadStart + 7]
      const paletteId = bytes[payloadStart + 9]
      const numObjects = bytes[payloadStart + 10]

      // Epoch Start (0x80) 重置状态
      if (compositionState === 0x80) {
        this.palettes.clear()
        this.objects.clear()
        this.windows.clear()
        this.pendingOds.clear()
      }

      const compositionObjects: PgsCompositionObject[] = []
      let pos = payloadStart + 11
      for (let idx = 0; idx < numObjects && pos + 8 <= payloadEnd; idx++) {
        const objectId = view.getUint16(pos, false)
        const windowId = bytes[pos + 2]
        const croppedFlag = bytes[pos + 3]
        const x = view.getUint16(pos + 4, false)
        const y = view.getUint16(pos + 6, false)
        pos += 8

        const cropped = (croppedFlag & 0x80) !== 0
        let cropX = 0
        let cropY = 0
        let cropWidth = 0
        let cropHeight = 0

        if (cropped && pos + 8 <= payloadEnd) {
          cropX = view.getUint16(pos, false)
          cropY = view.getUint16(pos + 2, false)
          cropWidth = view.getUint16(pos + 4, false)
          cropHeight = view.getUint16(pos + 6, false)
          pos += 8
        }

        compositionObjects.push({
          objectId,
          windowId,
          x,
          y,
          cropped,
          cropX,
          cropY,
          cropWidth,
          cropHeight,
        })
      }

      this.currentPcs = { pts, width, height, paletteId, compositionObjects }
    } else if (segType === SEG_WDS && segSize >= 1) {
      const numWindows = bytes[payloadStart]
      let pos = payloadStart + 1
      for (let idx = 0; idx < numWindows && pos + 9 <= payloadEnd; idx++) {
        const id = bytes[pos]
        const x = view.getUint16(pos + 1, false)
        const y = view.getUint16(pos + 3, false)
        const width = view.getUint16(pos + 5, false)
        const height = view.getUint16(pos + 7, false)
        this.windows.set(id, { id, x, y, width, height })
        pos += 9
      }
    } else if (segType === SEG_PDS && segSize >= 2) {
      const paletteId = bytes[payloadStart]
      let palette = this.palettes.get(paletteId)
      if (!palette) {
        palette = new Map()
        this.palettes.set(paletteId, palette)
      }
      let pos = payloadStart + 2
      while (pos + 5 <= payloadEnd) {
        const entryId = bytes[pos]
        const y = bytes[pos + 1]
        const cr = bytes[pos + 2]
        const cb = bytes[pos + 3]
        const alpha = bytes[pos + 4]
        palette.set(entryId, ycbcrToRgba(y, cr, cb, alpha))
        pos += 5
      }
    } else if (segType === SEG_ODS && segSize >= 4) {
      const objectId = view.getUint16(payloadStart, false)
      const seqFlag = bytes[payloadStart + 3]
      const isFirst = (seqFlag & 0x80) !== 0
      const isLast = (seqFlag & 0x40) !== 0

      if (isFirst && segSize >= 11) {
        const dataLen =
          (bytes[payloadStart + 4] << 16) |
          (bytes[payloadStart + 5] << 8) |
          bytes[payloadStart + 6]
        const width = view.getUint16(payloadStart + 7, false)
        const height = view.getUint16(payloadStart + 9, false)
        const rleSlice = bytes.subarray(payloadStart + 11, payloadEnd)

        if (!isValidPgsDimensions(width, height)) {
          this.pendingOds.delete(objectId)
          this.objects.delete(objectId)
        } else if (isLast) {
          if (rleSlice.length <= MAX_PGS_ODS_BYTES) {
            this.objects.set(objectId, {
              id: objectId,
              width,
              height,
              rleData: rleSlice.slice(),
            })
          }
          this.pendingOds.delete(objectId)
        } else if (rleSlice.length <= MAX_PGS_ODS_BYTES) {
          this.pendingOds.set(objectId, {
            width,
            height,
            expectedLen: Math.max(0, dataLen - 4),
            chunks: [rleSlice.slice()],
            totalLen: rleSlice.length,
          })
        }
      } else {
        const pending = this.pendingOds.get(objectId)
        if (pending) {
          const rleSlice = bytes.subarray(payloadStart + 4, payloadEnd)
          if (pending.totalLen + rleSlice.length > MAX_PGS_ODS_BYTES) {
            this.pendingOds.delete(objectId)
          } else {
            pending.chunks.push(rleSlice.slice())
            pending.totalLen += rleSlice.length

            if (isLast) {
              const merged = new Uint8Array(pending.totalLen)
              let writePos = 0
              for (const c of pending.chunks) {
                merged.set(c, writePos)
                writePos += c.length
              }
              this.objects.set(objectId, {
                id: objectId,
                width: pending.width,
                height: pending.height,
                rleData: merged,
              })
              this.pendingOds.delete(objectId)
            }
          }
        }
      }
    } else if (segType === SEG_END && this.currentPcs) {
      const palette = this.palettes.get(this.currentPcs.paletteId)
      const renderedObjects: PgsDisplaySet['objects'] = []

      if (
        palette &&
        this.currentPcs.compositionObjects.length > 0 &&
        (this.currentPcs.width === 0 ||
          this.currentPcs.height === 0 ||
          isValidPgsDimensions(this.currentPcs.width, this.currentPcs.height))
      ) {
        const parserRef = this
        let paletteTable: Uint8Array | null = null
        for (const comp of this.currentPcs.compositionObjects) {
          const obj = this.objects.get(comp.objectId)
          if (!obj || !isValidPgsDimensions(obj.width, obj.height)) continue

          const srcX = comp.cropped ? comp.cropX : 0
          const srcY = comp.cropped ? comp.cropY : 0
          const drawW = comp.cropped ? Math.min(comp.cropWidth, obj.width - srcX) : obj.width
          const drawH = comp.cropped ? Math.min(comp.cropHeight, obj.height - srcY) : obj.height
          if (!isValidPgsDimensions(drawW, drawH)) continue

          if (!paletteTable) {
            paletteTable = buildCompactPaletteTable(palette)
          }
          const snappedPalette = paletteTable
          const snappedRle = obj.rleData
          const snappedObjW = obj.width
          const snappedObjH = obj.height
          const cacheKey = this.nextLazyObjectId++

          renderedObjects.push({
            x: comp.x,
            y: comp.y,
            get imageData(): ImageData {
              return parserRef.getCachedOrDecode(cacheKey, () =>
                decodeLazyObjectImageData(
                  snappedRle,
                  snappedObjW,
                  snappedObjH,
                  srcX,
                  srcY,
                  drawW,
                  drawH,
                  snappedPalette,
                ),
              )
            },
          })
        }
      }

      const safeWidth = isValidPgsDimensions(this.currentPcs.width, this.currentPcs.height)
        ? this.currentPcs.width
        : 1920
      const safeHeight = isValidPgsDimensions(this.currentPcs.width, this.currentPcs.height)
        ? this.currentPcs.height
        : 1080

      out.push({
        pts: this.currentPcs.pts,
        width: safeWidth,
        height: safeHeight,
        paletteId: this.currentPcs.paletteId,
        objects: renderedObjects,
        isClear: renderedObjects.length === 0,
      })

      this.currentPcs = null
    }
  }

  /**
   * 增量解析标准 `.sup` 字节块，自动拼接跨块截断段，返回本次新闭合的 DisplaySet。
   */
  pushSupChunk(chunk: Uint8Array): PgsDisplaySet[] {
    if (chunk.byteLength === 0) return []
    let bytes: Uint8Array
    if (this.leftover.byteLength > 0) {
      bytes = new Uint8Array(this.leftover.byteLength + chunk.byteLength)
      bytes.set(this.leftover, 0)
      bytes.set(chunk, this.leftover.byteLength)
    } else {
      bytes = chunk
    }

    const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength)
    const totalBytes = bytes.byteLength
    const out: PgsDisplaySet[] = []
    let offset = 0

    while (offset + 13 <= totalBytes) {
      if (bytes[offset] !== 0x50 || bytes[offset + 1] !== 0x47) {
        offset++
        continue
      }

      const ptsTicks = view.getUint32(offset + 2, false)
      const segType = bytes[offset + 10]
      const segSize = view.getUint16(offset + 11, false)
      const payloadStart = offset + 13
      const payloadEnd = payloadStart + segSize

      if (payloadEnd > totalBytes) break

      this.processSegment(bytes, view, ptsTicks / 90000, segType, segSize, payloadStart, payloadEnd, out)
      offset = payloadEnd
    }

    const remaining = totalBytes - offset
    if (remaining > 0 && remaining <= MAX_SUP_LEFTOVER_BYTES) {
      this.leftover = bytes.slice(offset)
    } else {
      this.leftover = new Uint8Array(0)
    }

    return out
  }

  /**
   * 解析 Matroska `S_HDMV/PGS` 轨原始数据包（每个段仅含 1B segType + 2B segSize + payload，时间戳来自 MKV Block）。
   * 若单包未携带显式 `0x80 END` 段但以 PCS 起始且包含段数据，某些封装器会分多块发送同一 PTS 的段，
   * 状态机将跨包保留 `currentPcs` / `palettes` / `objects` 直至收到 `0x80 END` 提交渲染。
   */
  pushMkvPacket(ptsSec: number, payload: Uint8Array): PgsDisplaySet[] {
    if (payload.byteLength < 3 || !Number.isFinite(ptsSec) || ptsSec < 0) return []
    const view = new DataView(payload.buffer, payload.byteOffset, payload.byteLength)
    const totalBytes = payload.byteLength
    const out: PgsDisplaySet[] = []
    let offset = 0

    while (offset + 3 <= totalBytes) {
      const segType = payload[offset]
      const segSize = view.getUint16(offset + 1, false)
      const payloadStart = offset + 3
      const payloadEnd = payloadStart + segSize
      if (payloadEnd > totalBytes) break
      this.processSegment(payload, view, ptsSec, segType, segSize, payloadStart, payloadEnd, out)
      offset = payloadEnd
    }

    return out
  }
}

/**
 * 解析完整 .sup PGS 二进制流为按 PTS 排序的 DisplaySet 列表。
 * 解析阶段仅保存紧凑 RLE 字节流与 1KB 调色板快照，在实际渲染/访问时按需惰性解码 RGBA ImageData 并受 LRU 容量约束。
 */
export function parsePgsSup(buffer: ArrayBuffer): PgsDisplaySet[] {
  const parser = new PgsStreamParser()
  const displaySets = parser.pushSupChunk(new Uint8Array(buffer))
  return displaySets.sort((a, b) => a.pts - b.pts)
}

/**
 * PGS 字幕覆盖层 Canvas 控制器
 */
export class PgsCanvasRenderer {
  private canvas: HTMLCanvasElement
  private ctx: CanvasRenderingContext2D | null
  private displaySets: PgsDisplaySet[] = []
  /** undefined=尚未渲染或需强制重绘，null=已清屏，PgsDisplaySet=当前画布上已绘制的对象引用 */
  private lastRenderedDisplaySet: PgsDisplaySet | null | undefined = undefined
  private timeOffset = 0
  private lastTimeSec: number | null = null
  private offscreenCanvas: HTMLCanvasElement
  private offscreenCtx: CanvasRenderingContext2D | null
  private abortController: AbortController | null = null
  private streamParser = new PgsStreamParser()

  constructor(canvas: HTMLCanvasElement) {
    this.canvas = canvas
    this.ctx = canvas.getContext('2d')
    this.offscreenCanvas = document.createElement('canvas')
    this.offscreenCtx = this.offscreenCanvas.getContext('2d')
  }

  /**
   * 动态调整 PGS 字幕时间轴偏移（秒），并按当前时间点立即重绘
   */
  setTimeOffset(seconds: number): void {
    const next = Number.isFinite(seconds) ? seconds : 0
    if (next === this.timeOffset) return
    this.timeOffset = next
    this.lastRenderedDisplaySet = undefined
    if (this.lastTimeSec !== null) {
      this.renderAtTime(this.lastTimeSec)
    }
  }

  /**
   * 按 PTS 严格升序增量合并新解析的 DisplaySet（支持流式顺序追加与 Seek 后乱序插入去重），
   * 仅当当前画面命中的 DisplaySet 对象引用发生变化时才重绘 Canvas。
   */
  private mergeDisplaySets(incoming: PgsDisplaySet[]): void {
    if (incoming.length === 0) return
    const EPS = 0.0005
    for (const ds of incoming) {
      const len = this.displaySets.length
      if (len === 0 || ds.pts > this.displaySets[len - 1].pts + EPS) {
        this.displaySets.push(ds)
        continue
      }
      // 标准 lower_bound：寻找首个 pts >= ds.pts 的位置 pos
      let lo = 0
      let hi = len
      while (lo < hi) {
        const mid = (lo + hi) >>> 1
        if (this.displaySets[mid].pts < ds.pts) {
          lo = mid + 1
        } else {
          hi = mid
        }
      }
      const pos = lo
      // 仅在严格不破坏左右邻居升序不变式的前提下，覆盖与 ds.pts 差值 <= EPS 的最近邻居
      let replaceIdx = -1
      let bestDist = EPS + 1
      for (const cand of [pos - 1, pos]) {
        if (cand < 0 || cand >= len) continue
        const dist = Math.abs(this.displaySets[cand].pts - ds.pts)
        if (dist <= EPS && dist < bestDist) {
          const prevOk = cand === 0 || ds.pts >= this.displaySets[cand - 1].pts
          const nextOk = cand + 1 === len || ds.pts <= this.displaySets[cand + 1].pts
          if (prevOk && nextOk) {
            replaceIdx = cand
            bestDist = dist
          }
        }
      }
      if (replaceIdx >= 0) {
        this.displaySets[replaceIdx] = ds
      } else {
        this.displaySets.splice(pos, 0, ds)
      }
    }
    if (this.lastTimeSec !== null) {
      this.renderAtTime(this.lastTimeSec)
    }
  }

  /**
   * 启动 Stream MKV (MSE) 内联 PGS 直解模式（零服务端 FFmpeg 提取、零等待）。
   */
  startInlineMode(): void {
    this.cancel()
    this.displaySets = []
    this.lastRenderedDisplaySet = undefined
    this.streamParser.reset()
    this.clear()
  }

  /**
   * 投喂来自 MKV Cluster 的原始 `S_HDMV/PGS` 字幕包，闭合后立即上屏渲染。
   */
  pushMkvPacket(ptsSec: number, payload: Uint8Array): number {
    const produced = this.streamParser.pushMkvPacket(ptsSec, payload)
    if (produced.length > 0) {
      this.mergeDisplaySets(produced)
    }
    return produced.length
  }

  /**
   * 返回当前已解析并缓存的 PGS DisplaySet 数量。
   */
  getCueCount(): number {
    return this.displaySets.length
  }

  /**
   * Seek 跳转到未缓冲新 MKV Cluster 时清空旧区间 DisplaySet 与解析器状态，防止跨未缓冲跳转残留旧字幕。
   */
  resetInlineEpoch(): void {
    this.displaySets = []
    this.streamParser.reset()
    this.lastRenderedDisplaySet = undefined
    this.clear()
  }

  async loadFromUrl(
    url: string,
    opts?: {
      signal?: AbortSignal
      onExtracting?: () => void
      onStreamStart?: () => void
      retryDelayMs?: number
    },
  ): Promise<number> {
    this.cancel()
    const controller = new AbortController()
    this.abortController = controller
    const onExternalAbort = () => controller.abort()
    if (opts?.signal) {
      if (opts.signal.aborted) {
        controller.abort()
        return 0
      }
      opts.signal.addEventListener('abort', onExternalAbort, { once: true })
    }
    try {
      let res: Response
      try {
        res = await fetch(url, { signal: controller.signal })
        if (controller.signal.aborted || this.abortController !== controller) {
          return 0
        }
        if (isRetryableSubtitleExtractStatus(res.status)) {
          res = await pollSubtitleAfterRetryableResponse(url, res, {
            signal: controller.signal,
            onExtracting: opts?.onExtracting,
            retryDelayMs: opts?.retryDelayMs,
          })
        }
      } catch (err) {
        if (controller.signal.aborted || this.abortController !== controller) {
          return 0
        }
        throw err
      }
      if (controller.signal.aborted || this.abortController !== controller) {
        return 0
      }
      if (!res.ok || res.status === 202) {
        throw new Error(`加载 PGS 字幕失败 (${res.status})`)
      }

      // 优先使用 ReadableStream 渐进式流式解析（边提边显，开播 1–3 秒即可出字幕，无需等待整部影片扫完）
      if (res.body && typeof res.body.getReader === 'function') {
        const reader = res.body.getReader()
        this.displaySets = []
        this.lastRenderedDisplaySet = undefined
        this.streamParser.reset()
        this.clear()
        let streamNotified = false
        try {
          while (true) {
            if (controller.signal.aborted || this.abortController !== controller) {
              await reader.cancel().catch(() => undefined)
              return 0
            }
            const { done, value } = await reader.read()
            if (controller.signal.aborted || this.abortController !== controller) {
              await reader.cancel().catch(() => undefined)
              return 0
            }
            if (done) break
            if (value && value.byteLength > 0) {
              if (!streamNotified) {
                streamNotified = true
                opts?.onStreamStart?.()
              }
              const produced = this.streamParser.pushSupChunk(value)
              if (produced.length > 0) {
                this.mergeDisplaySets(produced)
              }
            }
          }
        } catch (err) {
          if (controller.signal.aborted || this.abortController !== controller) {
            return 0
          }
          throw err
        } finally {
          reader.releaseLock?.()
        }
        return this.displaySets.length
      }

      const buf = await res.arrayBuffer()
      if (controller.signal.aborted || this.abortController !== controller) {
        return 0
      }
      opts?.onStreamStart?.()
      this.displaySets = parsePgsSup(buf)
      this.lastRenderedDisplaySet = undefined
      this.clear()
      if (this.lastTimeSec !== null) {
        this.renderAtTime(this.lastTimeSec)
      }
      return this.displaySets.length
    } finally {
      opts?.signal?.removeEventListener('abort', onExternalAbort)
    }
  }

  /**
   * 二分查找当前时间点（叠加时间轴偏移）生效的 PGS DisplaySet 并绘制到 Canvas
   */
  renderAtTime(currentTimeSec: number): void {
    this.lastTimeSec = currentTimeSec
    if (!this.ctx || this.displaySets.length === 0) return

    const effectiveTime = currentTimeSec + this.timeOffset
    let lo = 0
    let hi = this.displaySets.length - 1
    let idx = -1

    while (lo <= hi) {
      const mid = (lo + hi) >>> 1
      if (this.displaySets[mid].pts <= effectiveTime) {
        idx = mid
        lo = mid + 1
      } else {
        hi = mid - 1
      }
    }

    const targetDs = idx === -1 ? null : this.displaySets[idx]
    if (targetDs === this.lastRenderedDisplaySet) return
    this.lastRenderedDisplaySet = targetDs

    if (!targetDs || targetDs.isClear) {
      this.clear()
      return
    }

    // 与视频坐标系对齐
    if (this.canvas.width !== targetDs.width || this.canvas.height !== targetDs.height) {
      this.canvas.width = targetDs.width
      this.canvas.height = targetDs.height
    }

    this.ctx.clearRect(0, 0, this.canvas.width, this.canvas.height)

    for (const obj of targetDs.objects) {
      if (!this.offscreenCtx) continue
      this.offscreenCanvas.width = obj.imageData.width
      this.offscreenCanvas.height = obj.imageData.height
      this.offscreenCtx.putImageData(obj.imageData, 0, 0)
      this.ctx.drawImage(this.offscreenCanvas, obj.x, obj.y)
    }
  }

  clear(): void {
    if (this.ctx) {
      this.ctx.clearRect(0, 0, this.canvas.width, this.canvas.height)
    }
  }

  cancel(): void {
    if (this.abortController) {
      this.abortController.abort()
      this.abortController = null
    }
  }

  destroy(): void {
    this.cancel()
    this.displaySets = []
    this.lastRenderedDisplaySet = undefined
    this.lastTimeSec = null
    this.streamParser.reset()
    this.clear()
  }
}
