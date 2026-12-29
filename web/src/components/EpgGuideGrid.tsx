import { useEffect, useMemo, useRef, useState } from 'react'
import { ChevronLeft, ChevronRight, Clock, History, Play, Tv } from 'lucide-react'
import type { LiveTvChannelInfo } from '../api/types'
import { useI18n } from '../i18n/I18nContext'

export interface EpgGridProgram {
  Id?: string
  ChannelId?: string
  Name?: string
  Overview?: string
  StartDate?: string
  EndDate?: string
}

export function isProgramCatchupEligible(
  channel: LiveTvChannelInfo,
  startMs: number,
  endMs: number,
  nowMs: number,
): boolean {
  if (!channel.Catchup || !channel.Catchup.trim()) return false
  if (endMs > nowMs) return false
  const days = channel.CatchupDays && channel.CatchupDays > 0 ? channel.CatchupDays : 7
  return nowMs - startMs <= days * 86_400_000
}

interface EpgGuideGridProps {
  channels: LiveTvChannelInfo[]
  programs: EpgGridProgram[]
  nowMs: number
  onSelectChannel: (channelId: string) => void
  onPlayCatchup?: (channel: LiveTvChannelInfo, program: EpgGridProgram) => void
  onWindowChange?: (windowStartMs: number, windowEndMs: number) => void
}

const SLOT_MINUTES = 30
const SLOT_COUNT = 12 // 6 hours window
const SLOT_WIDTH_PX = 140
const TOTAL_WINDOW_MS = SLOT_COUNT * SLOT_MINUTES * 60_000
const TOTAL_GRID_WIDTH_PX = SLOT_COUNT * SLOT_WIDTH_PX

function formatSlotTime(ms: number): string {
  const d = new Date(ms)
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
}

export function EpgGuideGrid({
  channels,
  programs,
  nowMs,
  onSelectChannel,
  onPlayCatchup,
  onWindowChange,
}: EpgGuideGridProps) {
  const { t } = useI18n()
  const [hourOffset, setHourOffset] = useState(0)
  const [selectedProgram, setSelectedProgram] = useState<{
    program: EpgGridProgram
    channel: LiveTvChannelInfo
  } | null>(null)
  const onWindowChangeRef = useRef(onWindowChange)
  onWindowChangeRef.current = onWindowChange

  const windowStartMs = useMemo(() => {
    const halfHourMs = SLOT_MINUTES * 60_000
    const base = Math.floor(nowMs / halfHourMs) * halfHourMs
    return base + hourOffset * 3600_000
  }, [nowMs, hourOffset])

  const windowEndMs = windowStartMs + TOTAL_WINDOW_MS

  useEffect(() => {
    onWindowChangeRef.current?.(windowStartMs, windowEndMs)
  }, [windowStartMs, windowEndMs])

  const timeSlots = useMemo(() => {
    return Array.from({ length: SLOT_COUNT }, (_, idx) => windowStartMs + idx * SLOT_MINUTES * 60_000)
  }, [windowStartMs])

  const programsByChannel = useMemo(() => {
    const map = new Map<string, Array<{ prog: EpgGridProgram; startMs: number; endMs: number }>>()
    for (const p of programs) {
      if (!p.ChannelId || !p.StartDate || !p.EndDate) continue
      const startMs = Date.parse(p.StartDate)
      const endMs = Date.parse(p.EndDate)
      if (!Number.isFinite(startMs) || !Number.isFinite(endMs) || endMs <= startMs) continue
      if (endMs <= windowStartMs || startMs >= windowEndMs) continue
      const list = map.get(p.ChannelId) || []
      list.push({ prog: p, startMs, endMs })
      map.set(p.ChannelId, list)
    }
    for (const list of map.values()) {
      list.sort((a, b) => a.startMs - b.startMs)
    }
    return map
  }, [programs, windowStartMs, windowEndMs])

  const nowOffsetPx = useMemo(() => {
    if (nowMs < windowStartMs || nowMs > windowEndMs) return null
    return ((nowMs - windowStartMs) / TOTAL_WINDOW_MS) * TOTAL_GRID_WIDTH_PX
  }, [nowMs, windowStartMs, windowEndMs])

  if (channels.length === 0) {
    return (
      <div className="rounded-2xl border border-white/8 bg-white/[0.02] p-10 text-center text-xs text-zinc-500">
        {t('liveTvUi.epgGridEmpty')}
      </div>
    )
  }

  return (
    <div data-testid="epg-guide-grid" className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex items-center gap-2 text-xs text-zinc-400">
          <Clock className="h-3.5 w-3.5 text-amber-400" />
          <span>
            {formatSlotTime(windowStartMs)} – {formatSlotTime(windowEndMs)}
          </span>
        </div>

        <div className="flex items-center gap-1.5">
          <button
            type="button"
            onClick={() => setHourOffset((h) => h - 2)}
            className="inline-flex items-center gap-1 rounded-lg border border-white/10 bg-white/[0.04] px-2.5 py-1 text-xs font-medium text-zinc-200 hover:bg-white/10"
          >
            <ChevronLeft className="h-3.5 w-3.5" />
            <span>-2h</span>
          </button>
          <button
            type="button"
            onClick={() => setHourOffset(0)}
            className="rounded-lg border border-amber-500/35 bg-amber-500/15 px-2.5 py-1 text-xs font-semibold text-amber-200 hover:bg-amber-500/25"
          >
            {t('liveTvUi.epgNowLabel')}
          </button>
          <button
            type="button"
            onClick={() => setHourOffset((h) => h + 2)}
            className="inline-flex items-center gap-1 rounded-lg border border-white/10 bg-white/[0.04] px-2.5 py-1 text-xs font-medium text-zinc-200 hover:bg-white/10"
          >
            <span>+2h</span>
            <ChevronRight className="h-3.5 w-3.5" />
          </button>
        </div>
      </div>

      {selectedProgram && (
        <div
          data-testid="epg-selected-program-banner"
          className="flex flex-wrap items-center justify-between gap-3 rounded-2xl border border-amber-500/30 bg-amber-500/[0.08] px-4 py-3"
        >
          <div className="min-w-0 space-y-0.5">
            <div className="flex flex-wrap items-center gap-2">
              <span className="rounded bg-amber-500/20 px-1.5 py-0.5 text-[10px] font-semibold text-amber-300">
                {selectedProgram.channel.Name}
              </span>
              <p className="truncate text-sm font-semibold text-zinc-100">
                {selectedProgram.program.Name}
              </p>
            </div>
            {selectedProgram.program.Overview && (
              <p className="line-clamp-2 text-xs text-zinc-300">
                {selectedProgram.program.Overview}
              </p>
            )}
          </div>
          <button
            type="button"
            onClick={() => onSelectChannel(selectedProgram.channel.Id)}
            className="inline-flex items-center gap-1.5 rounded-xl bg-amber-500 px-3.5 py-2 text-xs font-semibold text-zinc-950 hover:bg-amber-400"
          >
            <Play className="h-3.5 w-3.5 fill-current" />
            <span>{t('liveTvUi.epgWatchChannel')}</span>
          </button>
        </div>
      )}

      <div className="overflow-x-auto rounded-2xl border border-white/10 bg-zinc-950/75">
        <div className="min-w-[800px]">
          {/* Timeline Header */}
          <div className="flex border-b border-white/10 bg-white/[0.03]">
            <div className="sticky left-0 z-20 flex w-44 shrink-0 items-center gap-2 border-r border-white/10 bg-[var(--ambra-bg-surface)] px-3 py-2.5 text-xs font-semibold text-zinc-300">
              <Tv className="h-3.5 w-3.5 text-amber-400" />
              <span>{t('liveTvUi.tabChannels')}</span>
            </div>
            <div className="relative flex" style={{ width: `${TOTAL_GRID_WIDTH_PX}px` }}>
              {timeSlots.map((slotMs) => (
                <div
                  key={slotMs}
                  style={{ width: `${SLOT_WIDTH_PX}px` }}
                  className="shrink-0 border-r border-white/8 px-2.5 py-2.5 font-mono text-[11px] font-medium text-zinc-400"
                >
                  {formatSlotTime(slotMs)}
                </div>
              ))}
              {nowOffsetPx !== null && (
                <div
                  data-testid="epg-now-indicator"
                  style={{ left: `${nowOffsetPx}px` }}
                  className="pointer-events-none absolute inset-y-0 z-10 w-0.5 bg-amber-400"
                >
                  <span className="absolute -top-0.5 -translate-x-1/2 rounded bg-amber-400 px-1 text-[9px] font-bold text-zinc-950">
                    {t('liveTvUi.epgNowLabel')}
                  </span>
                </div>
              )}
            </div>
          </div>

          {/* Channel Rows */}
          <div className="divide-y divide-white/8">
            {channels.map((ch) => {
              const chProgs = programsByChannel.get(ch.Id) || []
              return (
                <div key={ch.Id} className="flex hover:bg-white/[0.015]">
                  <button
                    type="button"
                    onClick={() => onSelectChannel(ch.Id)}
                    className="sticky left-0 z-10 flex w-44 shrink-0 items-center gap-2 border-r border-white/10 bg-[var(--ambra-bg-surface)] px-3 py-3 text-left transition-colors hover:bg-amber-500/10"
                  >
                    {ch.Number && (
                      <span className="w-7 shrink-0 font-mono text-[11px] text-zinc-500">
                        {ch.Number}
                      </span>
                    )}
                    <span className="truncate text-xs font-semibold text-zinc-100">{ch.Name}</span>
                  </button>

                  <div
                    className="relative h-14 shrink-0"
                    style={{ width: `${TOTAL_GRID_WIDTH_PX}px` }}
                  >
                    {/* Half-hour slot grid lines */}
                    <div className="pointer-events-none absolute inset-0 flex">
                      {timeSlots.map((slotMs) => (
                        <div
                          key={slotMs}
                          style={{ width: `${SLOT_WIDTH_PX}px` }}
                          className="h-full shrink-0 border-r border-white/5"
                        />
                      ))}
                    </div>

                    {nowOffsetPx !== null && (
                      <div
                        style={{ left: `${nowOffsetPx}px` }}
                        className="pointer-events-none absolute inset-y-0 z-10 w-0.5 bg-amber-400/70"
                      />
                    )}

                    {chProgs.length === 0 ? (
                      <div className="flex h-full items-center px-3 text-[11px] text-zinc-600">
                        {t('liveTvUi.epgNoProgramInfo')}
                      </div>
                    ) : (
                      chProgs.map(({ prog, startMs, endMs }, idx) => {
                        const clampedStart = Math.max(windowStartMs, startMs)
                        const clampedEnd = Math.min(windowEndMs, endMs)
                        const leftPx =
                          ((clampedStart - windowStartMs) / TOTAL_WINDOW_MS) * TOTAL_GRID_WIDTH_PX
                        const widthPx = Math.max(
                          36,
                          ((clampedEnd - clampedStart) / TOTAL_WINDOW_MS) * TOTAL_GRID_WIDTH_PX - 3,
                        )
                        const isLive = nowMs >= startMs && nowMs < endMs
                        const isCatchup = isProgramCatchupEligible(ch, startMs, endMs, nowMs)
                        return (
                          <button
                            key={prog.Id || `${ch.Id}-${idx}`}
                            type="button"
                            data-testid={`epg-prog-block-${prog.Id || idx}`}
                            onClick={() => {
                              setSelectedProgram({ program: prog, channel: ch })
                              if (isCatchup && onPlayCatchup) {
                                onPlayCatchup(ch, prog)
                              }
                            }}
                            style={{ left: `${leftPx + 1}px`, width: `${widthPx}px` }}
                            className={`absolute top-1.5 bottom-1.5 overflow-hidden rounded-lg border px-2 py-1 text-left transition-colors ${
                              isLive
                                ? 'border-amber-400/45 bg-amber-500/20 text-amber-100 hover:bg-amber-500/30'
                                : isCatchup
                                  ? 'border-sky-400/35 bg-sky-500/15 text-sky-100 hover:border-sky-400/60 hover:bg-sky-500/25'
                                  : 'border-white/10 bg-white/[0.05] text-zinc-200 hover:border-white/25 hover:bg-white/[0.1]'
                            }`}
                          >
                            <div className="flex items-center gap-1">
                              <p className="truncate text-[11px] font-semibold">
                                {prog.Name || t('liveTvUi.epgNoProgramInfo')}
                              </p>
                              {isCatchup && (
                                <span
                                  data-testid={`epg-catchup-badge-${prog.Id || idx}`}
                                  className="inline-flex shrink-0 items-center gap-0.5 rounded bg-sky-500/25 px-1 py-0.5 text-[9px] font-semibold text-sky-200"
                                >
                                  <History className="h-2.5 w-2.5" />
                                  {t('liveTvUi.catchupBadge')}
                                </span>
                              )}
                            </div>
                            <p className="truncate font-mono text-[10px] text-zinc-400">
                              {formatSlotTime(startMs)}–{formatSlotTime(endMs)}
                            </p>
                          </button>
                        )
                      })
                    )}
                  </div>
                </div>
              )
            })}
          </div>
        </div>
      </div>
    </div>
  )
}
