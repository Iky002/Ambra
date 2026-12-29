import { useEffect, useId, useMemo, useRef, useState } from 'react'
import { Check, ChevronDown, X } from 'lucide-react'

export interface EpgProviderChannelOption {
  Id: string
  Name?: string
}

export interface EpgChannelComboboxProps {
  value: string
  onChange: (nextValue: string) => void
  providerChannels: readonly EpgProviderChannelOption[]
  providerChannelMap: ReadonlyMap<string, EpgProviderChannelOption>
  ariaLabel: string
  placeholder: string
  autoOptionLabel: string
  clearAriaLabel: string
  toggleAriaLabel: string
  noMatchingLabel: (value: string) => string
  noCandidatesLabel: string
  moreMatchesHintLabel: (shown: number, total: number) => string
  customBadgeLabel: string
  inputTestId?: string
  clearTestId?: string
  toggleTestId?: string
  dropdownTestId?: string
  maxCandidates?: number
}

interface FilteredCandidatesResult {
  items: EpgProviderChannelOption[]
  totalMatches: number
}

const CLOSED_CANDIDATES: FilteredCandidatesResult = {
  items: [],
  totalMatches: 0,
}

export function EpgChannelCombobox({
  value,
  onChange,
  providerChannels,
  providerChannelMap,
  ariaLabel,
  placeholder,
  autoOptionLabel,
  clearAriaLabel,
  toggleAriaLabel,
  noMatchingLabel,
  noCandidatesLabel,
  moreMatchesHintLabel,
  customBadgeLabel,
  inputTestId,
  clearTestId,
  toggleTestId,
  dropdownTestId,
  maxCandidates = 60,
}: EpgChannelComboboxProps) {
  const [isOpen, setIsOpen] = useState(false)
  const [hasTypedSinceOpen, setHasTypedSinceOpen] = useState(false)
  const containerRef = useRef<HTMLDivElement | null>(null)
  const inputRef = useRef<HTMLInputElement | null>(null)
  const listboxId = useId()

  useEffect(() => {
    if (!isOpen) return
    const handlePointerDown = (e: MouseEvent) => {
      if (containerRef.current && !containerRef.current.contains(e.target as Node)) {
        setIsOpen(false)
        setHasTypedSinceOpen(false)
      }
    }
    document.addEventListener('mousedown', handlePointerDown)
    return () => document.removeEventListener('mousedown', handlePointerDown)
  }, [isOpen])

  const matchedOption = value ? providerChannelMap.get(value) : undefined
  const isCustomValue = Boolean(value.trim()) && !matchedOption && providerChannelMap.size > 0

  const candidates = useMemo<FilteredCandidatesResult>(() => {
    if (!isOpen || providerChannels.length === 0) {
      return CLOSED_CANDIDATES
    }
    const query = hasTypedSinceOpen ? value.trim().toLowerCase() : ''
    if (!query) {
      const limit = Math.max(1, maxCandidates)
      const slice: EpgProviderChannelOption[] = []
      let includesCurrent = !value
      for (let i = 0; i < providerChannels.length && slice.length < limit; i += 1) {
        const pc = providerChannels[i]
        if (pc.Id === value) includesCurrent = true
        slice.push(pc)
      }
      if (!includesCurrent && matchedOption) {
        if (slice.length >= limit) {
          slice.pop()
        }
        slice.unshift(matchedOption)
      }
      return {
        items: slice,
        totalMatches: providerChannels.length,
      }
    }

    const limit = Math.max(1, maxCandidates)
    const items: EpgProviderChannelOption[] = []
    let totalMatches = 0
    for (let i = 0; i < providerChannels.length; i += 1) {
      const pc = providerChannels[i]
      const idMatch = pc.Id.toLowerCase().includes(query)
      const nameMatch = Boolean(pc.Name && pc.Name.toLowerCase().includes(query))
      if (idMatch || nameMatch) {
        totalMatches += 1
        if (items.length < limit) {
          items.push(pc)
        }
      }
    }
    return { items, totalMatches }
  }, [hasTypedSinceOpen, isOpen, matchedOption, maxCandidates, providerChannels, value])

  const handleSelectOption = (nextVal: string) => {
    onChange(nextVal)
    setIsOpen(false)
    setHasTypedSinceOpen(false)
  }

  return (
    <div ref={containerRef} className="relative w-full min-w-[220px]">
      <div className="flex items-center gap-1 rounded-lg border border-white/10 bg-[var(--ambra-bg-elevated)] pr-1.5 focus-within:border-amber-400/60">
        <input
          ref={inputRef}
          type="text"
          role="combobox"
          aria-expanded={isOpen}
          aria-autocomplete="list"
          aria-controls={isOpen ? listboxId : undefined}
          aria-label={ariaLabel}
          data-testid={inputTestId}
          value={value}
          placeholder={placeholder}
          onFocus={() => {
            setIsOpen(true)
            setHasTypedSinceOpen(false)
          }}
          onClick={() => {
            if (!isOpen) {
              setIsOpen(true)
              setHasTypedSinceOpen(false)
            }
          }}
          onChange={(e) => {
            onChange(e.target.value)
            if (isOpen || document.activeElement === inputRef.current) {
              setIsOpen(true)
              setHasTypedSinceOpen(true)
            }
          }}
          onKeyDown={(e) => {
            if (e.key === 'Escape' && isOpen) {
              e.stopPropagation()
              setIsOpen(false)
              setHasTypedSinceOpen(false)
            } else if (e.key === 'ArrowDown' && !isOpen) {
              setIsOpen(true)
              setHasTypedSinceOpen(false)
            } else if (e.key === 'Enter' && isOpen) {
              e.preventDefault()
              setIsOpen(false)
              setHasTypedSinceOpen(false)
            }
          }}
          className="min-w-0 flex-1 bg-transparent px-2.5 py-1.5 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none"
        />

        {!isOpen && matchedOption?.Name && matchedOption.Name !== value && (
          <span
            title={`${matchedOption.Name} (${matchedOption.Id})`}
            className="pointer-events-none hidden max-w-[120px] truncate rounded bg-amber-500/12 px-1.5 py-0.5 text-[10px] font-medium text-amber-300 sm:inline-block"
          >
            {matchedOption.Name}
          </span>
        )}

        {!isOpen && isCustomValue && (
          <span className="pointer-events-none hidden rounded bg-white/8 px-1.5 py-0.5 text-[10px] text-zinc-400 sm:inline-block">
            {customBadgeLabel}
          </span>
        )}

        {value !== '' && (
          <button
            type="button"
            tabIndex={-1}
            data-testid={clearTestId}
            aria-label={clearAriaLabel}
            onMouseDown={(e) => e.preventDefault()}
            onClick={() => {
              onChange('')
              setHasTypedSinceOpen(false)
            }}
            className="rounded p-1 text-zinc-400 transition-colors hover:bg-white/8 hover:text-zinc-100"
          >
            <X className="h-3.5 w-3.5" />
          </button>
        )}

        <button
          type="button"
          tabIndex={-1}
          data-testid={toggleTestId}
          aria-label={toggleAriaLabel}
          onMouseDown={(e) => e.preventDefault()}
          onClick={() => {
            setIsOpen((prev) => !prev)
            setHasTypedSinceOpen(false)
          }}
          className="rounded p-1 text-zinc-400 transition-colors hover:bg-white/8 hover:text-zinc-100"
        >
          <ChevronDown
            className={`h-3.5 w-3.5 transition-transform ${isOpen ? 'rotate-180 text-amber-300' : ''}`}
          />
        </button>
      </div>

      {isOpen && (
        <div
          id={listboxId}
          role="listbox"
          data-testid={dropdownTestId}
          className="absolute left-0 right-0 z-30 mt-1 max-h-64 overflow-y-auto rounded-xl border border-white/12 bg-[var(--ambra-bg-card)] p-1 shadow-2xl"
        >
          <button
            type="button"
            role="option"
            aria-selected={value === ''}
            onMouseDown={(e) => e.preventDefault()}
            onClick={() => handleSelectOption('')}
            className={`flex w-full items-center justify-between gap-2 rounded-lg px-2.5 py-1.5 text-left text-xs transition-colors ${
              value === ''
                ? 'bg-amber-500/15 font-medium text-amber-300'
                : 'text-zinc-300 hover:bg-white/6'
            }`}
          >
            <span className="truncate">{autoOptionLabel}</span>
            {value === '' && <Check className="h-3.5 w-3.5 shrink-0 text-amber-400" />}
          </button>

          {providerChannels.length === 0 ? (
            <div className="px-2.5 py-2 text-[11px] text-zinc-500">{noCandidatesLabel}</div>
          ) : candidates.items.length === 0 ? (
            <div className="px-2.5 py-2 text-[11px] text-zinc-400">
              {noMatchingLabel(value.trim())}
            </div>
          ) : (
            <>
              {candidates.items.map((pc) => {
                const selected = pc.Id === value
                const label = pc.Name && pc.Name !== pc.Id ? `${pc.Name} (${pc.Id})` : pc.Id
                return (
                  <button
                    key={pc.Id}
                    type="button"
                    role="option"
                    aria-selected={selected}
                    onMouseDown={(e) => e.preventDefault()}
                    onClick={() => handleSelectOption(pc.Id)}
                    className={`flex w-full items-center justify-between gap-2 rounded-lg px-2.5 py-1.5 text-left text-xs transition-colors ${
                      selected
                        ? 'bg-amber-500/15 font-medium text-amber-300'
                        : 'text-zinc-200 hover:bg-white/6'
                    }`}
                  >
                    <span className="truncate">{label}</span>
                    {selected && <Check className="h-3.5 w-3.5 shrink-0 text-amber-400" />}
                  </button>
                )
              })}
              {candidates.totalMatches > candidates.items.length && (
                <div className="border-t border-white/8 px-2.5 py-1.5 text-[10px] text-zinc-500">
                  {moreMatchesHintLabel(candidates.items.length, candidates.totalMatches)}
                </div>
              )}
            </>
          )}
        </div>
      )}
    </div>
  )
}
