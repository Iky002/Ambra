import { getStoredAuth } from '../api/client'

export const SUBTITLE_PREFS_STORAGE_KEY = 'ambra_subtitle_prefs'
export const SUBTITLE_ITEM_OFFSET_STORAGE_KEY = 'ambra_subtitle_item_offsets'
export const MAX_ITEM_SUBTITLE_OFFSETS = 100

export function getSubtitlePrefsStorageKey(userId?: string | null): string {
  const effectiveUserId = (userId ?? getStoredAuth()?.userId ?? '').trim()
  return effectiveUserId
    ? `${SUBTITLE_PREFS_STORAGE_KEY}:${effectiveUserId}`
    : SUBTITLE_PREFS_STORAGE_KEY
}

export function getItemSubtitleOffsetsStorageKey(userId?: string | null): string {
  const effectiveUserId = (userId ?? getStoredAuth()?.userId ?? '').trim()
  return effectiveUserId
    ? `${SUBTITLE_ITEM_OFFSET_STORAGE_KEY}:${effectiveUserId}`
    : SUBTITLE_ITEM_OFFSET_STORAGE_KEY
}

export interface SubtitlePrefs {
  /** 字幕时间轴偏移（秒），范围 -30 ~ +30，步进 0.1 */
  offsetSec: number
  /** 文本字幕字号缩放倍率，范围 0.75 ~ 1.6 */
  fontScale: number
  /** 文本字幕底边距（像素），范围 16 ~ 140 */
  bottomMarginPx: number
  /** 文本字幕背景不透明度，范围 0 ~ 0.95 */
  bgOpacity: number
}

export const SUBTITLE_PREFS_LIMITS = {
  offsetSec: { min: -30, max: 30, step: 0.1 },
  fontScale: { min: 0.75, max: 1.6, step: 0.05 },
  bottomMarginPx: { min: 16, max: 140, step: 4 },
  bgOpacity: { min: 0, max: 0.95, step: 0.05 },
} as const

export const DEFAULT_SUBTITLE_PREFS: SubtitlePrefs = {
  offsetSec: 0,
  fontScale: 1.0,
  bottomMarginPx: 56,
  bgOpacity: 0.65,
}

function clampNumber(
  value: unknown,
  min: number,
  max: number,
  fallback: number,
  decimals = 2,
): number {
  const num = typeof value === 'number' ? value : Number(value)
  if (!Number.isFinite(num)) return fallback
  const clamped = Math.min(max, Math.max(min, num))
  const factor = 10 ** decimals
  const rounded = Math.round(clamped * factor) / factor
  return Object.is(rounded, -0) ? 0 : rounded
}

export function clampSubtitleOffset(value: unknown): number {
  return clampNumber(
    value,
    SUBTITLE_PREFS_LIMITS.offsetSec.min,
    SUBTITLE_PREFS_LIMITS.offsetSec.max,
    DEFAULT_SUBTITLE_PREFS.offsetSec,
    1,
  )
}

export function clampSubtitlePrefs(partial?: Partial<SubtitlePrefs> | null): SubtitlePrefs {
  const src = partial ?? {}
  return {
    offsetSec: clampSubtitleOffset(src.offsetSec),
    fontScale: clampNumber(
      src.fontScale,
      SUBTITLE_PREFS_LIMITS.fontScale.min,
      SUBTITLE_PREFS_LIMITS.fontScale.max,
      DEFAULT_SUBTITLE_PREFS.fontScale,
      2,
    ),
    bottomMarginPx: clampNumber(
      src.bottomMarginPx,
      SUBTITLE_PREFS_LIMITS.bottomMarginPx.min,
      SUBTITLE_PREFS_LIMITS.bottomMarginPx.max,
      DEFAULT_SUBTITLE_PREFS.bottomMarginPx,
      0,
    ),
    bgOpacity: clampNumber(
      src.bgOpacity,
      SUBTITLE_PREFS_LIMITS.bgOpacity.min,
      SUBTITLE_PREFS_LIMITS.bgOpacity.max,
      DEFAULT_SUBTITLE_PREFS.bgOpacity,
      2,
    ),
  }
}

export function loadSubtitlePrefs(userId?: string | null): SubtitlePrefs {
  try {
    if (typeof localStorage === 'undefined') return { ...DEFAULT_SUBTITLE_PREFS }
    const raw = localStorage.getItem(getSubtitlePrefsStorageKey(userId))
    if (!raw) return { ...DEFAULT_SUBTITLE_PREFS }
    const parsed = JSON.parse(raw) as Partial<SubtitlePrefs>
    return clampSubtitlePrefs(parsed)
  } catch {
    return { ...DEFAULT_SUBTITLE_PREFS }
  }
}

export function saveSubtitlePrefs(
  prefs: Partial<SubtitlePrefs>,
  userId?: string | null,
): SubtitlePrefs {
  const normalized = clampSubtitlePrefs(prefs)
  try {
    if (typeof localStorage !== 'undefined') {
      localStorage.setItem(getSubtitlePrefsStorageKey(userId), JSON.stringify(normalized))
    }
  } catch {
    // ignore storage quota / privacy mode errors
  }
  return normalized
}

export function resetSubtitlePrefs(userId?: string | null): SubtitlePrefs {
  return saveSubtitlePrefs(DEFAULT_SUBTITLE_PREFS, userId)
}

function readItemOffsetEntries(userId?: string | null): Array<[string, number]> {
  try {
    if (typeof localStorage === 'undefined') return []
    const raw = localStorage.getItem(getItemSubtitleOffsetsStorageKey(userId))
    if (!raw) return []
    const parsed: unknown = JSON.parse(raw)
    if (!Array.isArray(parsed)) return []
    const entries: Array<[string, number]> = []
    for (const entry of parsed) {
      if (Array.isArray(entry) && typeof entry[0] === 'string' && entry[0].trim().length > 0) {
        entries.push([entry[0].trim(), clampSubtitleOffset(entry[1])])
      }
    }
    return entries
  } catch {
    return []
  }
}

/**
 * 读取指定用户 + 指定影片的字幕时间轴偏移（秒，精度 0.1s，范围 [-30, +30]）。
 */
export function getItemSubtitleOffset(
  userId: string | null | undefined,
  itemId: string | null | undefined,
): number {
  const key = (itemId ?? '').trim()
  if (!key) return 0
  const entries = readItemOffsetEntries(userId)
  for (let i = entries.length - 1; i >= 0; i--) {
    if (entries[i][0] === key) {
      return clampSubtitleOffset(entries[i][1])
    }
  }
  return 0
}

/**
 * 保存指定用户 + 指定影片的字幕时间轴偏移（LRU 最多保留 100 条，0s 时自动清除该条目）。
 */
export function setItemSubtitleOffset(
  userId: string | null | undefined,
  itemId: string | null | undefined,
  offsetSec: number,
): number {
  const normalized = clampSubtitleOffset(offsetSec)
  const key = (itemId ?? '').trim()
  if (!key) return normalized
  try {
    if (typeof localStorage !== 'undefined') {
      const entries = readItemOffsetEntries(userId).filter(([id]) => id !== key)
      if (normalized !== 0) {
        entries.push([key, normalized])
      }
      const trimmed =
        entries.length > MAX_ITEM_SUBTITLE_OFFSETS
          ? entries.slice(entries.length - MAX_ITEM_SUBTITLE_OFFSETS)
          : entries
      localStorage.setItem(getItemSubtitleOffsetsStorageKey(userId), JSON.stringify(trimmed))
    }
  } catch {
    // ignore storage quota / privacy mode errors
  }
  return normalized
}

export function stepSubtitleOffset(currentSec: number, deltaSec: number): number {
  const base = Number.isFinite(currentSec) ? currentSec : 0
  const delta = Number.isFinite(deltaSec) ? deltaSec : 0
  return clampSubtitleOffset(base + delta)
}

export function formatSubtitleOffset(offsetSec: number): string {
  const normalized = clampSubtitleOffset(offsetSec)
  if (normalized > 0) return `+${normalized.toFixed(1)}s`
  return `${normalized.toFixed(1)}s`
}
