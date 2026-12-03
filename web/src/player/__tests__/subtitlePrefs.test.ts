import { beforeEach, describe, expect, it } from 'vitest'
import {
  clampSubtitlePrefs,
  DEFAULT_SUBTITLE_PREFS,
  formatSubtitleOffset,
  getItemSubtitleOffset,
  loadSubtitlePrefs,
  MAX_ITEM_SUBTITLE_OFFSETS,
  resetSubtitlePrefs,
  saveSubtitlePrefs,
  setItemSubtitleOffset,
  stepSubtitleOffset,
  SUBTITLE_PREFS_LIMITS,
  SUBTITLE_PREFS_STORAGE_KEY,
} from '../subtitlePrefs'

describe('subtitlePrefs', () => {
  beforeEach(() => {
    localStorage.clear()
  })

  it('returns default preferences when localStorage is empty or invalid', () => {
    expect(loadSubtitlePrefs()).toEqual(DEFAULT_SUBTITLE_PREFS)

    localStorage.setItem(SUBTITLE_PREFS_STORAGE_KEY, '{bad-json')
    expect(loadSubtitlePrefs()).toEqual(DEFAULT_SUBTITLE_PREFS)
  })

  it('clamps out-of-range and non-finite values to valid bounds', () => {
    expect(SUBTITLE_PREFS_LIMITS.offsetSec).toEqual({ min: -30, max: 30, step: 0.1 })

    expect(
      clampSubtitlePrefs({
        offsetSec: 45,
        fontScale: 0.1,
        bottomMarginPx: 999,
        bgOpacity: -0.5,
      }),
    ).toEqual({
      offsetSec: 30,
      fontScale: 0.75,
      bottomMarginPx: 140,
      bgOpacity: 0,
    })

    expect(
      clampSubtitlePrefs({
        offsetSec: -45,
        fontScale: 3.2,
        bottomMarginPx: 2,
        bgOpacity: 1.5,
      }),
    ).toEqual({
      offsetSec: -30,
      fontScale: 1.6,
      bottomMarginPx: 16,
      bgOpacity: 0.95,
    })

    expect(
      clampSubtitlePrefs({
        offsetSec: Number.NaN,
        fontScale: Number.POSITIVE_INFINITY,
        bottomMarginPx: undefined,
        bgOpacity: Number.NaN,
      }),
    ).toEqual(DEFAULT_SUBTITLE_PREFS)
  })

  it('persists and reloads preferences under ambra_subtitle_prefs', () => {
    const saved = saveSubtitlePrefs({
      offsetSec: -1.5,
      fontScale: 1.25,
      bottomMarginPx: 88,
      bgOpacity: 0.8,
    })
    expect(saved).toEqual({
      offsetSec: -1.5,
      fontScale: 1.25,
      bottomMarginPx: 88,
      bgOpacity: 0.8,
    })

    const raw = localStorage.getItem(SUBTITLE_PREFS_STORAGE_KEY)
    expect(raw).toBeTruthy()
    expect(loadSubtitlePrefs()).toEqual(saved)

    const reset = resetSubtitlePrefs()
    expect(reset).toEqual(DEFAULT_SUBTITLE_PREFS)
    expect(loadSubtitlePrefs()).toEqual(DEFAULT_SUBTITLE_PREFS)
  })

  it('steps and formats subtitle time offset accurately with 0.1s precision', () => {
    expect(stepSubtitleOffset(0, 0.1)).toBe(0.1)
    expect(stepSubtitleOffset(0.1, 0.2)).toBe(0.3)
    expect(stepSubtitleOffset(0.3, -0.1)).toBe(0.2)
    expect(stepSubtitleOffset(0, 0.5)).toBe(0.5)
    expect(stepSubtitleOffset(0.5, -0.5)).toBe(0)
    expect(stepSubtitleOffset(29.8, 0.5)).toBe(30)
    expect(stepSubtitleOffset(-29.8, -0.5)).toBe(-30)

    expect(formatSubtitleOffset(0)).toBe('0.0s')
    expect(formatSubtitleOffset(0.1)).toBe('+0.1s')
    expect(formatSubtitleOffset(1.5)).toBe('+1.5s')
    expect(formatSubtitleOffset(-2)).toBe('-2.0s')
  })

  it('[M-02] scopes subtitle preferences by userId so switching accounts does not leak offsets', () => {
    saveSubtitlePrefs({ ...DEFAULT_SUBTITLE_PREFS, offsetSec: 2.5, fontScale: 1.3 }, 'user-1')
    expect(loadSubtitlePrefs('user-1').offsetSec).toBe(2.5)
    expect(loadSubtitlePrefs('user-2')).toEqual(DEFAULT_SUBTITLE_PREFS)

    resetSubtitlePrefs('user-1')
    expect(loadSubtitlePrefs('user-1')).toEqual(DEFAULT_SUBTITLE_PREFS)
  })

  it('persists per-item subtitle offsets with 0.1s clamping and 100-item LRU eviction', () => {
    expect(getItemSubtitleOffset('user-1', 'item-a')).toBe(0)

    expect(setItemSubtitleOffset('user-1', 'item-a', 1.24)).toBe(1.2)
    expect(setItemSubtitleOffset('user-1', 'item-b', -42)).toBe(-30)
    expect(getItemSubtitleOffset('user-1', 'item-a')).toBe(1.2)
    expect(getItemSubtitleOffset('user-1', 'item-b')).toBe(-30)
    expect(getItemSubtitleOffset('user-2', 'item-a')).toBe(0)

    // Resetting an item to 0 clears it cleanly
    expect(setItemSubtitleOffset('user-1', 'item-b', 0)).toBe(0)
    expect(getItemSubtitleOffset('user-1', 'item-b')).toBe(0)

    // Fill beyond MAX_ITEM_SUBTITLE_OFFSETS (100) and verify LRU eviction
    localStorage.clear()
    for (let i = 1; i <= MAX_ITEM_SUBTITLE_OFFSETS + 5; i++) {
      setItemSubtitleOffset('user-lru', `movie-${i}`, 0.1 * ((i % 9) + 1))
    }
    expect(getItemSubtitleOffset('user-lru', 'movie-1')).toBe(0)
    expect(getItemSubtitleOffset('user-lru', 'movie-5')).toBe(0)
    expect(getItemSubtitleOffset('user-lru', 'movie-6')).toBe(0.7)
    expect(getItemSubtitleOffset('user-lru', `movie-${MAX_ITEM_SUBTITLE_OFFSETS + 5}`)).toBe(0.7)
  })
})
