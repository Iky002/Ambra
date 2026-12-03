import { useEffect, useRef, useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import {
  Award,
  ChevronDown,
  ChevronUp,
  Clock,
  FileCode2,
  Loader2,
  Lock,
  Plus,
  Save,
  Tag,
  Trash2,
  Unlock,
  Users,
  X,
} from 'lucide-react'
import { api } from '../../api/client'
import type {
  BaseItemDto,
  BaseItemPerson,
  ChapterInfo,
  ItemMetadataUpdatePayload,
} from '../../api/types'
import { useI18n } from '../../i18n/I18nContext'
import { AdminModal, FeedbackBanner } from '../../pages/admin/adminUtils'

const TICKS_PER_SECOND = 10_000_000

const PERSON_TYPES = ['Actor', 'Director', 'Writer', 'Producer'] as const
type PersonTypeOption = (typeof PERSON_TYPES)[number]

const CHAPTER_MARKER_TYPES = ['', 'IntroStart', 'IntroEnd', 'CreditsStart'] as const

interface EditablePerson {
  id: string
  name: string
  role: string
  type: PersonTypeOption
}

interface EditableChapter {
  name: string
  timeText: string
  markerType: string
  imageTag?: string
}

export function ticksToTimecode(ticks?: number): string {
  const totalSec = Math.max(0, Math.floor((ticks || 0) / TICKS_PER_SECOND))
  const h = Math.floor(totalSec / 3600)
  const m = Math.floor((totalSec % 3600) / 60)
  const s = totalSec % 60
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${pad(h)}:${pad(m)}:${pad(s)}`
}

export function parseTimecodeToTicks(raw: string): number {
  const trimmed = raw.trim()
  if (!trimmed) return 0
  if (/^\d+(\.\d+)?$/.test(trimmed)) {
    const sec = Number(trimmed)
    return Number.isFinite(sec) && sec >= 0 ? Math.round(sec * TICKS_PER_SECOND) : 0
  }
  const parts = trimmed.split(':').map((p) => Number(p.trim()))
  if (parts.some((n) => !Number.isFinite(n) || n < 0)) return 0
  if (parts.length === 3) {
    return Math.round((parts[0] * 3600 + parts[1] * 60 + parts[2]) * TICKS_PER_SECOND)
  }
  if (parts.length === 2) {
    return Math.round((parts[0] * 60 + parts[1]) * TICKS_PER_SECOND)
  }
  return 0
}

function normalizePersonType(raw?: string): PersonTypeOption {
  const found = PERSON_TYPES.find((pt) => pt.toLowerCase() === (raw || '').trim().toLowerCase())
  return found ?? 'Actor'
}

const LOCKABLE_FIELDS = [
  { key: 'Name', labelKey: 'modal.metadata.lockFieldName' },
  { key: 'Overview', labelKey: 'modal.metadata.lockFieldOverview' },
  { key: 'Genres', labelKey: 'modal.metadata.lockFieldGenres' },
  { key: 'Tags', labelKey: 'modal.metadata.lockFieldTags' },
  { key: 'Cast', labelKey: 'modal.metadata.lockFieldCast' },
] as const

const RANKING_QUICK_TAGS = [
  {
    value: '豆瓣Top250',
    labelKey: 'modal.metadata.quickTagDouban',
    activeClass: 'border-emerald-400/60 bg-emerald-500/20 text-emerald-200',
    idleClass: 'border-white/10 bg-white/[0.03] text-zinc-400 hover:border-emerald-400/40 hover:text-emerald-200',
  },
  {
    value: 'IMDb Top250',
    labelKey: 'modal.metadata.quickTagImdb',
    activeClass: 'border-amber-400/60 bg-amber-500/20 text-amber-200',
    idleClass: 'border-white/10 bg-white/[0.03] text-zinc-400 hover:border-amber-400/40 hover:text-amber-200',
  },
] as const

export interface MetadataEditorModalProps {
  open: boolean
  item: BaseItemDto | null
  onClose: () => void
  onSaved?: (message: string) => void
}

export function MetadataEditorModal({
  open,
  item,
  onClose,
  onSaved,
}: MetadataEditorModalProps) {
  const { t } = useI18n()
  const queryClient = useQueryClient()

  const [name, setName] = useState('')
  const [originalTitle, setOriginalTitle] = useState('')
  const [sortName, setSortName] = useState('')
  const [sortNameTouched, setSortNameTouched] = useState(false)
  const [productionYear, setProductionYear] = useState('')
  const [premiereDate, setPremiereDate] = useState('')
  const [parentIndexNumber, setParentIndexNumber] = useState('')
  const [indexNumber, setIndexNumber] = useState('')
  const [communityRating, setCommunityRating] = useState('')
  const [officialRating, setOfficialRating] = useState('')
  const [studiosInput, setStudiosInput] = useState('')
  const [overview, setOverview] = useState('')
  const [genres, setGenres] = useState<string[]>([])
  const [genreInput, setGenreInput] = useState('')
  const [tags, setTags] = useState<string[]>([])
  const [tagInput, setTagInput] = useState('')
  const [tmdbId, setTmdbId] = useState('')
  const [imdbId, setImdbId] = useState('')
  const [tvdbId, setTvdbId] = useState('')
  const [doubanId, setDoubanId] = useState('')
  const [bangumiId, setBangumiId] = useState('')
  const [people, setPeople] = useState<EditablePerson[]>([])
  const [chapters, setChapters] = useState<EditableChapter[]>([])
  const [error, setError] = useState<string | null>(null)
  const [govFeedback, setGovFeedback] = useState<{
    type: 'success' | 'error'
    message: string
  } | null>(null)
  const [govExpanded, setGovExpanded] = useState(true)
  const [lockedFields, setLockedFields] = useState<string[]>([])
  const [lockData, setLockData] = useState(false)
  const [locking, setLocking] = useState(false)
  const [writingNfo, setWritingNfo] = useState(false)
  const prevOpenRef = useRef(false)
  const prevItemIdRef = useRef<string | null>(null)

  const savedLockStateRef = useRef<{ lockData: boolean; lockedFieldsKey: string }>({
    lockData: false,
    lockedFieldsKey: '',
  })

  useEffect(() => {
    if (!open || !item) {
      prevOpenRef.current = false
      prevItemIdRef.current = null
      return
    }
    const shouldInitialize = !prevOpenRef.current || prevItemIdRef.current !== item.Id
    prevOpenRef.current = true
    prevItemIdRef.current = item.Id
    if (!shouldInitialize) return
    const initLockedFields = [...(item.LockedFields || [])]
    const initLockData = Boolean(item.LockData)
    setName(item.Name || '')
    setOriginalTitle(item.OriginalTitle || '')
    setSortName(item.SortName || '')
    setSortNameTouched(false)
    setProductionYear(item.ProductionYear != null ? String(item.ProductionYear) : '')
    setPremiereDate(item.PremiereDate ? item.PremiereDate.slice(0, 10) : '')
    setParentIndexNumber(item.ParentIndexNumber != null ? String(item.ParentIndexNumber) : '')
    setIndexNumber(item.IndexNumber != null ? String(item.IndexNumber) : '')
    setCommunityRating(item.CommunityRating != null ? String(item.CommunityRating) : '')
    setOfficialRating(item.OfficialRating || '')
    setStudiosInput(
      (item.Studios || [])
        .map((s) => s.Name?.trim() || '')
        .filter(Boolean)
        .join(', '),
    )
    setOverview(item.Overview || '')
    setGenres([...(item.Genres || [])])
    setGenreInput('')
    setTags([...(item.Tags || [])])
    setTagInput('')
    setTmdbId(item.ProviderIds?.Tmdb || '')
    setImdbId(item.ProviderIds?.Imdb || '')
    setTvdbId(item.ProviderIds?.Tvdb || '')
    setDoubanId(item.ProviderIds?.Douban || '')
    setBangumiId(item.ProviderIds?.Bangumi || '')
    setPeople(
      (item.People || []).map((p) => ({
        id: p.Id || '',
        name: p.Name || '',
        role: p.Role || '',
        type: normalizePersonType(p.Type),
      })),
    )
    setChapters(
      (item.Chapters || []).map((ch) => ({
        name: ch.Name || '',
        timeText: ticksToTimecode(ch.StartPositionTicks),
        markerType: ch.MarkerType || '',
        imageTag: ch.ImageTag,
      })),
    )
    setLockedFields(initLockedFields)
    setLockData(initLockData)
    savedLockStateRef.current = {
      lockData: initLockData,
      lockedFieldsKey: [...initLockedFields].sort().join('|'),
    }
    setError(null)
    setGovFeedback(null)
  }, [open, item])

  const computeEffectiveLockedFields = () =>
    lockData
      ? Array.from(new Set([...lockedFields, ...LOCKABLE_FIELDS.map((f) => f.key)]))
      : lockedFields

  const isLockConfigDirty = () => {
    const currentKey = [...lockedFields].sort().join('|')
    return (
      lockData !== savedLockStateRef.current.lockData ||
      currentKey !== savedLockStateRef.current.lockedFieldsKey
    )
  }

  const saveMutation = useMutation({
    mutationFn: async ({
      payload,
      syncLocks,
      fieldsToSave,
      nextLockData,
    }: {
      payload: ItemMetadataUpdatePayload
      syncLocks: boolean
      fieldsToSave: string[]
      nextLockData: boolean
    }) => {
      if (!item) return
      await api.updateItemMetadata(item.Id, payload)
      if (syncLocks) {
        await api.lockItemFields(item.Id, fieldsToSave, nextLockData)
        savedLockStateRef.current = {
          lockData: nextLockData,
          lockedFieldsKey: [...lockedFields].sort().join('|'),
        }
      }
    },
    onSuccess: async () => {
      if (!item) return
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ['item'] }),
        queryClient.invalidateQueries({ queryKey: ['item', item.Id] }),
        queryClient.invalidateQueries({ queryKey: ['libraryItems'] }),
        queryClient.invalidateQueries({ queryKey: ['tags'] }),
        queryClient.invalidateQueries({ queryKey: ['latestItems'] }),
        queryClient.invalidateQueries({ queryKey: ['admin-metadata-items'] }),
      ])
      onSaved?.(t('modal.metadata.savedSuccess', { name: name.trim() || item.Name }))
      onClose()
    },
    onError: (err) => {
      setError(err instanceof Error ? err.message : t('modal.metadata.saveError'))
    },
  })

  const addGenre = () => {
    const parts = genreInput
      .split(/[,，、]/)
      .map((s) => s.trim())
      .filter(Boolean)
    if (parts.length === 0) return
    setGenres((prev) => Array.from(new Set([...prev, ...parts])))
    setGenreInput('')
  }

  const removeGenre = (target: string) => {
    setGenres((prev) => prev.filter((g) => g !== target))
  }

  const addTag = () => {
    const parts = tagInput
      .split(/[,，、]/)
      .map((s) => s.trim())
      .filter(Boolean)
    if (parts.length === 0) return
    setTags((prev) => Array.from(new Set([...prev, ...parts])))
    setTagInput('')
  }

  const removeTag = (target: string) => {
    setTags((prev) => prev.filter((tagItem) => tagItem !== target))
  }

  const toggleQuickTag = (tagVal: string) => {
    setTags((prev) =>
      prev.includes(tagVal) ? prev.filter((tagItem) => tagItem !== tagVal) : [...prev, tagVal],
    )
  }

  const toggleLockedField = (fieldKey: string) => {
    setLockedFields((prev) =>
      prev.includes(fieldKey) ? prev.filter((f) => f !== fieldKey) : [...prev, fieldKey],
    )
  }

  const handleSaveLocks = async () => {
    if (!item) return
    setLocking(true)
    setGovFeedback(null)
    try {
      const fieldsToSave = computeEffectiveLockedFields()
      await api.lockItemFields(item.Id, fieldsToSave, lockData)
      savedLockStateRef.current = {
        lockData,
        lockedFieldsKey: [...lockedFields].sort().join('|'),
      }
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ['item'] }),
        queryClient.invalidateQueries({ queryKey: ['item', item.Id] }),
        queryClient.invalidateQueries({ queryKey: ['admin-metadata-items'] }),
      ])
      setGovFeedback({
        type: 'success',
        message: lockData
          ? t('modal.metadata.lockAllSaved')
          : t('modal.metadata.lockFieldsSaved', { count: fieldsToSave.length }),
      })
    } catch (err) {
      setGovFeedback({
        type: 'error',
        message: err instanceof Error ? err.message : t('modal.metadata.lockSaveError'),
      })
    } finally {
      setLocking(false)
    }
  }

  const handleWriteNfo = async () => {
    if (!item) return
    setWritingNfo(true)
    setGovFeedback(null)
    try {
      const res = await api.writeItemNfo(item.Id)
      const nfoPath = res?.NfoPath || res?.path
      setGovFeedback({
        type: 'success',
        message: nfoPath
          ? t('modal.metadata.writeNfoSuccessPath', { path: nfoPath })
          : t('modal.metadata.writeNfoSuccessItem', { name: item.Name }),
      })
    } catch (err) {
      setGovFeedback({
        type: 'error',
        message: err instanceof Error ? err.message : t('modal.metadata.writeNfoError'),
      })
    } finally {
      setWritingNfo(false)
    }
  }

  const handleSubmit = (e: React.FormEvent) => {
    e.preventDefault()
    if (!item) return
    const trimmedName = name.trim()
    if (!trimmedName) {
      setError(t('modal.metadata.nameRequired'))
      return
    }
    setError(null)

    const trimmedYear = productionYear.trim()
    const parsedYear = trimmedYear ? Number(trimmedYear) : undefined
    const resolvedYear =
      trimmedYear === ''
        ? item.ProductionYear != null
          ? null
          : undefined
        : Number.isFinite(parsedYear)
          ? parsedYear
          : undefined

    const trimmedRating = communityRating.trim()
    const parsedRating = trimmedRating ? Number(trimmedRating) : undefined
    const resolvedRating =
      trimmedRating === ''
        ? item.CommunityRating != null
          ? null
          : undefined
        : Number.isFinite(parsedRating)
          ? parsedRating
          : undefined

    const providerIds: Record<string, string> = { ...(item.ProviderIds || {}) }
    if (tmdbId.trim()) providerIds.Tmdb = tmdbId.trim()
    else delete providerIds.Tmdb
    if (imdbId.trim()) providerIds.Imdb = imdbId.trim()
    else delete providerIds.Imdb
    if (tvdbId.trim()) providerIds.Tvdb = tvdbId.trim()
    else delete providerIds.Tvdb
    if (doubanId.trim()) providerIds.Douban = doubanId.trim()
    else delete providerIds.Douban
    if (bangumiId.trim()) providerIds.Bangumi = bangumiId.trim()
    else delete providerIds.Bangumi

    const studiosList = Array.from(
      new Set(
        studiosInput
          .split(/[,，、]/)
          .map((s) => s.trim())
          .filter(Boolean),
      ),
    ).map((studioName) => ({ Name: studioName, Id: '' }))

    const trimmedPremiere = premiereDate.trim()
    const resolvedPremiereDate =
      trimmedPremiere === ''
        ? item.PremiereDate
          ? null
          : undefined
        : trimmedPremiere

    const isSeasonOrEpisode = item.Type === 'Episode' || item.Type === 'Season'
    const parseOptionalInt = (raw: string, prevVal?: number): number | null | undefined => {
      const trimmed = raw.trim()
      if (trimmed === '') {
        return prevVal != null ? null : undefined
      }
      const num = Number(trimmed)
      return Number.isInteger(num) ? num : undefined
    }

    const serializedPeople: BaseItemPerson[] = people
      .map((p) => ({
        Id: p.id || '',
        Name: p.name.trim(),
        Role: p.role.trim(),
        Type: p.type,
      }))
      .filter((p) => p.Name !== '')

    const serializedChapters: ChapterInfo[] = chapters
      .map((ch) => ({
        Name: ch.name.trim(),
        StartPositionTicks: parseTimecodeToTicks(ch.timeText),
        ...(ch.markerType ? { MarkerType: ch.markerType } : {}),
        ...(ch.imageTag ? { ImageTag: ch.imageTag } : {}),
      }))
      .filter((ch) => ch.Name !== '' || ch.StartPositionTicks > 0 || Boolean(ch.MarkerType))

    const trimmedSortName = sortName.trim()
    const nameChanged = trimmedName !== (item.Name || '').trim()
    const isIndexedItemType =
      item.Type === 'Episode' || item.Type === 'Season' || item.Type === 'Audio'
    const hasIndexPrefix =
      /^\d{2,4}[\s\-_.:]/.test(trimmedSortName) || /^s\d+e\d+/i.test(trimmedSortName)
    const effectiveSortName =
      nameChanged && !sortNameTouched && !isIndexedItemType && !hasIndexPrefix
        ? trimmedName.toLowerCase()
        : trimmedSortName || trimmedName.toLowerCase()

    const syncLocks = isLockConfigDirty()
    const fieldsToSave = computeEffectiveLockedFields()

    const payload: ItemMetadataUpdatePayload = {
      Name: trimmedName,
      OriginalTitle: originalTitle.trim(),
      SortName: effectiveSortName,
      ProductionYear: resolvedYear,
      ...(resolvedPremiereDate !== undefined ? { PremiereDate: resolvedPremiereDate } : {}),
      CommunityRating: resolvedRating,
      OfficialRating: officialRating.trim(),
      Overview: overview.trim(),
      Genres: genres,
      Tags: tags,
      Studios: studiosList,
      People: serializedPeople,
      Chapters: serializedChapters,
      ...(isSeasonOrEpisode
        ? {
            ParentIndexNumber: parseOptionalInt(parentIndexNumber, item.ParentIndexNumber),
            IndexNumber: parseOptionalInt(indexNumber, item.IndexNumber),
          }
        : {}),
      ProviderIds: providerIds,
      ...(syncLocks
        ? {
            LockData: lockData,
            LockedFields: fieldsToSave,
          }
        : {}),
    }

    saveMutation.mutate({
      payload,
      syncLocks,
      fieldsToSave,
      nextLockData: lockData,
    })
  }

  const showSeasonEpisodeFields = item?.Type === 'Episode' || item?.Type === 'Season'

  return (
    <AdminModal
      open={open}
      title={t('modal.metadata.title')}
      subtitle={item ? `${item.Name} · ${item.Type}` : undefined}
      maxWidthClass="max-w-3xl"
      onClose={onClose}
    >
      <form onSubmit={handleSubmit} className="space-y-5">
        <FeedbackBanner message={error ?? undefined} type="error" onClose={() => setError(null)} />

        {/* 基础标题 */}
        <div className="grid gap-4 sm:grid-cols-2">
          <label className="block space-y-1.5">
            <span className="text-xs font-medium text-zinc-300">
              {t('modal.metadata.fieldName')}
            </span>
            <input
              type="text"
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder={t('modal.metadata.fieldNamePlaceholder')}
              className="w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3.5 py-2 text-sm text-zinc-100 outline-none transition-colors focus:border-amber-400/60"
            />
          </label>
          <label className="block space-y-1.5">
            <span className="text-xs font-medium text-zinc-300">
              {t('modal.metadata.fieldOriginalTitle')}
            </span>
            <input
              type="text"
              value={originalTitle}
              onChange={(e) => setOriginalTitle(e.target.value)}
              placeholder={t('modal.metadata.fieldOriginalTitlePlaceholder')}
              className="w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3.5 py-2 text-sm text-zinc-100 outline-none transition-colors focus:border-amber-400/60"
            />
          </label>
        </div>

        <div className="grid gap-4 sm:grid-cols-4">
          <label className="block space-y-1.5 sm:col-span-2">
            <span className="text-xs font-medium text-zinc-300">
              {t('modal.metadata.fieldSortName')}
            </span>
            <input
              type="text"
              value={sortName}
              onChange={(e) => {
                setSortName(e.target.value)
                setSortNameTouched(true)
              }}
              placeholder={t('modal.metadata.fieldSortNamePlaceholder')}
              className="w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3.5 py-2 text-sm text-zinc-100 outline-none transition-colors focus:border-amber-400/60"
            />
          </label>
          <label className="block space-y-1.5">
            <span className="text-xs font-medium text-zinc-300">
              {t('modal.metadata.fieldYear')}
            </span>
            <input
              type="number"
              min={1880}
              max={2100}
              value={productionYear}
              onChange={(e) => setProductionYear(e.target.value)}
              placeholder="1994"
              className="w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3.5 py-2 text-sm text-zinc-100 outline-none transition-colors focus:border-amber-400/60"
            />
          </label>
          <label className="block space-y-1.5">
            <span className="text-xs font-medium text-zinc-300">
              {t('modal.metadata.fieldRating')}
            </span>
            <input
              type="number"
              step="0.1"
              min={0}
              max={10}
              value={communityRating}
              onChange={(e) => setCommunityRating(e.target.value)}
              placeholder="9.7"
              className="w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3.5 py-2 text-sm text-zinc-100 outline-none transition-colors focus:border-amber-400/60"
            />
          </label>
        </div>

        {/* 首映日期、分级与制作公司 */}
        <div className="grid gap-4 sm:grid-cols-3">
          <label className="block space-y-1.5">
            <span className="text-xs font-medium text-zinc-300">
              {t('modal.metadata.fieldPremiereDate')}
            </span>
            <input
              type="date"
              value={premiereDate}
              onChange={(e) => setPremiereDate(e.target.value)}
              className="w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3.5 py-2 text-sm text-zinc-100 outline-none transition-colors focus:border-amber-400/60"
            />
          </label>
          <label className="block space-y-1.5">
            <span className="text-xs font-medium text-zinc-300">
              {t('modal.metadata.fieldOfficialRating')}
            </span>
            <input
              type="text"
              value={officialRating}
              onChange={(e) => setOfficialRating(e.target.value)}
              placeholder="PG-13 / R"
              className="w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3.5 py-2 text-sm text-zinc-100 outline-none transition-colors focus:border-amber-400/60"
            />
          </label>
          <label className="block space-y-1.5">
            <span className="text-xs font-medium text-zinc-300">
              {t('modal.metadata.fieldStudios')}
            </span>
            <input
              type="text"
              value={studiosInput}
              onChange={(e) => setStudiosInput(e.target.value)}
              placeholder={t('modal.metadata.fieldStudiosPlaceholder')}
              className="w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3.5 py-2 text-sm text-zinc-100 outline-none transition-colors focus:border-amber-400/60"
            />
          </label>
        </div>

        {showSeasonEpisodeFields && (
          <div className="grid gap-4 sm:grid-cols-2">
            <label className="block space-y-1.5">
              <span className="text-xs font-medium text-zinc-300">
                {t('modal.metadata.fieldSeasonNumber')}
              </span>
              <input
                type="number"
                min={0}
                value={parentIndexNumber}
                onChange={(e) => setParentIndexNumber(e.target.value)}
                placeholder="1"
                className="w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3.5 py-2 text-sm text-zinc-100 outline-none transition-colors focus:border-amber-400/60"
              />
            </label>
            <label className="block space-y-1.5">
              <span className="text-xs font-medium text-zinc-300">
                {t('modal.metadata.fieldEpisodeNumber')}
              </span>
              <input
                type="number"
                min={0}
                value={indexNumber}
                onChange={(e) => setIndexNumber(e.target.value)}
                placeholder="1"
                className="w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3.5 py-2 text-sm text-zinc-100 outline-none transition-colors focus:border-amber-400/60"
              />
            </label>
          </div>
        )}

        {/* 外部数据源 ID */}
        <div className="grid gap-3 sm:grid-cols-5">
          <label className="block space-y-1.5">
            <span className="text-xs font-medium text-zinc-300">
              {t('modal.metadata.fieldTmdbId')}
            </span>
            <input
              type="text"
              value={tmdbId}
              onChange={(e) => setTmdbId(e.target.value)}
              placeholder="278"
              className="w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3 py-2 text-sm text-zinc-100 outline-none transition-colors focus:border-amber-400/60"
            />
          </label>
          <label className="block space-y-1.5">
            <span className="text-xs font-medium text-zinc-300">
              {t('modal.metadata.fieldImdbId')}
            </span>
            <input
              type="text"
              value={imdbId}
              onChange={(e) => setImdbId(e.target.value)}
              placeholder="tt0111161"
              className="w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3 py-2 text-sm text-zinc-100 outline-none transition-colors focus:border-amber-400/60"
            />
          </label>
          <label className="block space-y-1.5">
            <span className="text-xs font-medium text-zinc-300">
              {t('modal.metadata.fieldTvdbId')}
            </span>
            <input
              type="text"
              value={tvdbId}
              onChange={(e) => setTvdbId(e.target.value)}
              placeholder="121361"
              className="w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3 py-2 text-sm text-zinc-100 outline-none transition-colors focus:border-amber-400/60"
            />
          </label>
          <label className="block space-y-1.5">
            <span className="text-xs font-medium text-zinc-300">
              {t('modal.metadata.fieldDoubanId')}
            </span>
            <input
              type="text"
              value={doubanId}
              onChange={(e) => setDoubanId(e.target.value)}
              placeholder="1292052"
              className="w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3 py-2 text-sm text-zinc-100 outline-none transition-colors focus:border-amber-400/60"
            />
          </label>
          <label className="block space-y-1.5">
            <span className="text-xs font-medium text-zinc-300">
              {t('modal.metadata.fieldBangumiId')}
            </span>
            <input
              type="text"
              value={bangumiId}
              onChange={(e) => setBangumiId(e.target.value)}
              placeholder="328609"
              className="w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3 py-2 text-sm text-zinc-100 outline-none transition-colors focus:border-amber-400/60"
            />
          </label>
        </div>

        {/* 剧情简介 */}
        <label className="block space-y-1.5">
          <span className="text-xs font-medium text-zinc-300">
            {t('modal.metadata.fieldOverview')}
          </span>
          <textarea
            rows={4}
            value={overview}
            onChange={(e) => setOverview(e.target.value)}
            placeholder={t('modal.metadata.fieldOverviewPlaceholder')}
            className="w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3.5 py-2.5 text-sm leading-relaxed text-zinc-100 outline-none transition-colors focus:border-amber-400/60"
          />
        </label>

        {/* 演职员编辑 (People) */}
        <div className="space-y-2.5 rounded-xl border border-white/8 bg-white/[0.02] p-3.5">
          <div className="flex items-center justify-between gap-2">
            <span className="flex items-center gap-1.5 text-xs font-medium text-zinc-300">
              <Users className="h-3.5 w-3.5 text-amber-400" />
              {t('modal.metadata.fieldPeople')}
            </span>
            <button
              type="button"
              onClick={() =>
                setPeople((prev) => [...prev, { id: '', name: '', role: '', type: 'Actor' }])
              }
              className="inline-flex items-center gap-1 rounded-lg border border-white/12 bg-white/6 px-2.5 py-1 text-xs font-medium text-zinc-200 hover:bg-white/12"
            >
              <Plus className="h-3.5 w-3.5" />
              <span>{t('modal.metadata.addPersonBtn')}</span>
            </button>
          </div>
          {people.length === 0 ? (
            <p className="text-xs text-zinc-500">{t('modal.metadata.noPeople')}</p>
          ) : (
            <div className="max-h-48 space-y-2 overflow-y-auto pr-1">
              {people.map((person, idx) => (
                <div
                  key={`person-${idx}`}
                  className="grid grid-cols-12 items-center gap-2"
                >
                  <input
                    type="text"
                    value={person.name}
                    onChange={(e) =>
                      setPeople((prev) =>
                        prev.map((row, i) => (i === idx ? { ...row, name: e.target.value } : row)),
                      )
                    }
                    placeholder={t('modal.metadata.personNamePlaceholder')}
                    aria-label={`${t('modal.metadata.personNamePlaceholder')} ${idx + 1}`}
                    className="col-span-4 rounded-lg border border-white/10 bg-zinc-900 px-2.5 py-1.5 text-xs text-zinc-100 outline-none focus:border-amber-400/60"
                  />
                  <input
                    type="text"
                    value={person.role}
                    onChange={(e) =>
                      setPeople((prev) =>
                        prev.map((row, i) => (i === idx ? { ...row, role: e.target.value } : row)),
                      )
                    }
                    placeholder={t('modal.metadata.personRolePlaceholder')}
                    aria-label={`${t('modal.metadata.personRolePlaceholder')} ${idx + 1}`}
                    className="col-span-4 rounded-lg border border-white/10 bg-zinc-900 px-2.5 py-1.5 text-xs text-zinc-100 outline-none focus:border-amber-400/60"
                  />
                  <select
                    value={person.type}
                    onChange={(e) =>
                      setPeople((prev) =>
                        prev.map((row, i) =>
                          i === idx
                            ? { ...row, type: e.target.value as PersonTypeOption }
                            : row,
                        ),
                      )
                    }
                    aria-label={`${t('modal.metadata.personTypeLabel')} ${idx + 1}`}
                    className="col-span-3 rounded-lg border border-white/10 bg-zinc-900 px-2 py-1.5 text-xs text-zinc-100 outline-none focus:border-amber-400/60"
                  >
                    {PERSON_TYPES.map((pt) => (
                      <option key={pt} value={pt}>
                        {t(`modal.metadata.personType${pt}`)}
                      </option>
                    ))}
                  </select>
                  <button
                    type="button"
                    onClick={() => setPeople((prev) => prev.filter((_, i) => i !== idx))}
                    aria-label={t('modal.metadata.removePersonAria', { index: idx + 1 })}
                    className="col-span-1 flex items-center justify-center rounded-lg border border-red-500/20 bg-red-500/10 p-1.5 text-red-300 hover:bg-red-500/20"
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </button>
                </div>
              ))}
            </div>
          )}
        </div>

        {/* 章节与片头/片尾标记 (Chapters) */}
        <div className="space-y-2.5 rounded-xl border border-white/8 bg-white/[0.02] p-3.5">
          <div className="flex items-center justify-between gap-2">
            <span className="flex items-center gap-1.5 text-xs font-medium text-zinc-300">
              <Clock className="h-3.5 w-3.5 text-amber-400" />
              {t('modal.metadata.fieldChapters')}
            </span>
            <button
              type="button"
              onClick={() =>
                setChapters((prev) => [
                  ...prev,
                  { name: '', timeText: '00:00:00', markerType: '' },
                ])
              }
              className="inline-flex items-center gap-1 rounded-lg border border-white/12 bg-white/6 px-2.5 py-1 text-xs font-medium text-zinc-200 hover:bg-white/12"
            >
              <Plus className="h-3.5 w-3.5" />
              <span>{t('modal.metadata.addChapterBtn')}</span>
            </button>
          </div>
          {chapters.length === 0 ? (
            <p className="text-xs text-zinc-500">{t('modal.metadata.noChapters')}</p>
          ) : (
            <div className="max-h-48 space-y-2 overflow-y-auto pr-1">
              {chapters.map((ch, idx) => (
                <div
                  key={`chapter-${idx}`}
                  className="grid grid-cols-12 items-center gap-2"
                >
                  <input
                    type="text"
                    value={ch.name}
                    onChange={(e) =>
                      setChapters((prev) =>
                        prev.map((row, i) => (i === idx ? { ...row, name: e.target.value } : row)),
                      )
                    }
                    placeholder={t('modal.metadata.chapterNamePlaceholder')}
                    aria-label={`${t('modal.metadata.chapterNamePlaceholder')} ${idx + 1}`}
                    className="col-span-5 rounded-lg border border-white/10 bg-zinc-900 px-2.5 py-1.5 text-xs text-zinc-100 outline-none focus:border-amber-400/60"
                  />
                  <input
                    type="text"
                    value={ch.timeText}
                    onChange={(e) =>
                      setChapters((prev) =>
                        prev.map((row, i) =>
                          i === idx ? { ...row, timeText: e.target.value } : row,
                        ),
                      )
                    }
                    placeholder="00:01:30"
                    aria-label={`${t('modal.metadata.chapterStartLabel')} ${idx + 1}`}
                    className="col-span-3 rounded-lg border border-white/10 bg-zinc-900 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-amber-400/60"
                  />
                  <select
                    value={ch.markerType}
                    onChange={(e) =>
                      setChapters((prev) =>
                        prev.map((row, i) =>
                          i === idx ? { ...row, markerType: e.target.value } : row,
                        ),
                      )
                    }
                    aria-label={`${t('modal.metadata.chapterMarkerLabel')} ${idx + 1}`}
                    className="col-span-3 rounded-lg border border-white/10 bg-zinc-900 px-2 py-1.5 text-xs text-zinc-100 outline-none focus:border-amber-400/60"
                  >
                    {CHAPTER_MARKER_TYPES.map((mt) => (
                      <option key={mt || 'none'} value={mt}>
                        {mt === ''
                          ? t('modal.metadata.chapterMarkerNone')
                          : t(`modal.metadata.chapterMarker${mt}`)}
                      </option>
                    ))}
                  </select>
                  <button
                    type="button"
                    onClick={() => setChapters((prev) => prev.filter((_, i) => i !== idx))}
                    aria-label={t('modal.metadata.removeChapterAria', { index: idx + 1 })}
                    className="col-span-1 flex items-center justify-center rounded-lg border border-red-500/20 bg-red-500/10 p-1.5 text-red-300 hover:bg-red-500/20"
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </button>
                </div>
              ))}
            </div>
          )}
        </div>

        {/* 流派编辑 */}
        <div className="space-y-2 rounded-xl border border-white/8 bg-white/[0.02] p-3.5">
          <span className="text-xs font-medium text-zinc-300">
            {t('modal.metadata.fieldGenres')}
          </span>
          <div className="flex flex-wrap gap-1.5">
            {genres.map((g) => (
              <span
                key={g}
                className="inline-flex items-center gap-1 rounded-full bg-white/10 px-2.5 py-1 text-xs text-zinc-200"
              >
                {g}
                <button
                  type="button"
                  onClick={() => removeGenre(g)}
                  aria-label={t('modal.metadata.removeGenreAria', { genre: g })}
                  className="rounded-full p-0.5 text-zinc-400 hover:bg-white/10 hover:text-white"
                >
                  <X className="h-3 w-3" />
                </button>
              </span>
            ))}
          </div>
          <div className="flex gap-2">
            <input
              type="text"
              value={genreInput}
              onChange={(e) => setGenreInput(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter') {
                  e.preventDefault()
                  addGenre()
                }
              }}
              placeholder={t('modal.metadata.genreInputPlaceholder')}
              className="flex-1 rounded-lg border border-white/10 bg-zinc-900 px-3 py-1.5 text-xs text-zinc-100 outline-none focus:border-amber-400/60"
            />
            <button
              type="button"
              onClick={addGenre}
              className="inline-flex items-center gap-1 rounded-lg border border-white/12 bg-white/6 px-3 py-1.5 text-xs font-medium text-zinc-200 hover:bg-white/12"
            >
              <Plus className="h-3.5 w-3.5" />
              {t('modal.metadata.addBtn')}
            </button>
          </div>
        </div>

        {/* 标签编辑 + 榜单快捷打标 */}
        <div className="space-y-2.5 rounded-xl border border-white/8 bg-white/[0.02] p-3.5">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className="flex items-center gap-1.5 text-xs font-medium text-zinc-300">
              <Tag className="h-3.5 w-3.5 text-amber-400" />
              {t('modal.metadata.fieldTags')}
            </span>
            <div className="flex flex-wrap items-center gap-1.5">
              {RANKING_QUICK_TAGS.map((qt) => {
                const active = tags.includes(qt.value)
                const qtLabel = t(qt.labelKey)
                return (
                  <button
                    key={qt.value}
                    type="button"
                    onClick={() => toggleQuickTag(qt.value)}
                    className={`inline-flex items-center gap-1 rounded-lg border px-2.5 py-1 text-[11px] font-semibold transition-all ${
                      active ? qt.activeClass : qt.idleClass
                    }`}
                  >
                    <Award className="h-3 w-3" />
                    <span>
                      {active
                        ? t('modal.metadata.quickTagMarked', { label: qtLabel })
                        : `+ ${qtLabel}`}
                    </span>
                  </button>
                )
              })}
            </div>
          </div>

          <div className="flex flex-wrap gap-1.5">
            {tags.length === 0 && (
              <span className="text-xs text-zinc-500">{t('modal.metadata.noTags')}</span>
            )}
            {tags.map((tagItem) => (
              <span
                key={tagItem}
                className="inline-flex items-center gap-1 rounded-full border border-amber-500/25 bg-amber-500/10 px-2.5 py-1 text-xs text-amber-200"
              >
                {tagItem}
                <button
                  type="button"
                  onClick={() => removeTag(tagItem)}
                  aria-label={t('modal.metadata.removeTagAria', { tag: tagItem })}
                  className="rounded-full p-0.5 text-amber-300/70 hover:bg-amber-500/20 hover:text-amber-100"
                >
                  <X className="h-3 w-3" />
                </button>
              </span>
            ))}
          </div>

          <div className="flex gap-2">
            <input
              type="text"
              value={tagInput}
              onChange={(e) => setTagInput(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter') {
                  e.preventDefault()
                  addTag()
                }
              }}
              placeholder={t('modal.metadata.tagInputPlaceholder')}
              className="flex-1 rounded-lg border border-white/10 bg-zinc-900 px-3 py-1.5 text-xs text-zinc-100 outline-none focus:border-amber-400/60"
            />
            <button
              type="button"
              onClick={addTag}
              className="inline-flex items-center gap-1 rounded-lg border border-white/12 bg-white/6 px-3 py-1.5 text-xs font-medium text-zinc-200 hover:bg-white/12"
            >
              <Plus className="h-3.5 w-3.5" />
              {t('modal.metadata.addBtn')}
            </button>
          </div>
        </div>

        {/* 元数据锁定与 NFO 回写 */}
        <div className="rounded-xl border border-amber-500/20 bg-amber-500/[0.04] p-3.5">
          <button
            type="button"
            onClick={() => setGovExpanded((v) => !v)}
            className="flex w-full items-center justify-between text-left"
          >
            <span className="flex items-center gap-1.5 text-xs font-semibold text-amber-200">
              <Lock className="h-3.5 w-3.5 text-amber-400" />
              <span>{t('modal.metadata.governanceTitle')}</span>
            </span>
            {govExpanded ? (
              <ChevronUp className="h-4 w-4 text-zinc-400" />
            ) : (
              <ChevronDown className="h-4 w-4 text-zinc-400" />
            )}
          </button>

          {govExpanded && (
            <div className="mt-3 space-y-3 border-t border-white/8 pt-3">
              <FeedbackBanner
                message={govFeedback?.message}
                type={govFeedback?.type}
                onClose={() => setGovFeedback(null)}
              />

              <div className="flex flex-wrap items-center gap-1.5">
                {LOCKABLE_FIELDS.map((field) => {
                  const isLocked = lockData || lockedFields.includes(field.key)
                  return (
                    <button
                      key={field.key}
                      type="button"
                      disabled={lockData}
                      onClick={() => toggleLockedField(field.key)}
                      className={`inline-flex items-center gap-1 rounded-lg border px-2.5 py-1 text-[11px] font-medium transition-colors disabled:opacity-70 ${
                        isLocked
                          ? 'border-amber-400/50 bg-amber-500/20 text-amber-200'
                          : 'border-white/10 bg-white/[0.03] text-zinc-400 hover:border-white/20 hover:text-zinc-200'
                      }`}
                    >
                      {isLocked ? <Lock className="h-3 w-3" /> : <Unlock className="h-3 w-3" />}
                      <span>{t(field.labelKey)}</span>
                    </button>
                  )
                })}

                <button
                  type="button"
                  onClick={() => setLockData((v) => !v)}
                  className={`inline-flex items-center gap-1 rounded-lg border px-2.5 py-1 text-[11px] font-semibold transition-colors ${
                    lockData
                      ? 'border-red-400/50 bg-red-500/20 text-red-200'
                      : 'border-white/10 bg-white/[0.03] text-zinc-300 hover:border-red-400/40 hover:text-red-200'
                  }`}
                >
                  <Lock className="h-3 w-3" />
                  <span>
                    {lockData ? t('modal.metadata.lockedAllBtn') : t('modal.metadata.lockAllBtn')}
                  </span>
                </button>
              </div>

              <div className="flex flex-wrap items-center justify-between gap-2 pt-1">
                <button
                  type="button"
                  disabled={locking}
                  onClick={() => void handleSaveLocks()}
                  className="inline-flex items-center gap-1.5 rounded-lg border border-amber-500/35 bg-amber-500/15 px-3 py-1.5 text-xs font-medium text-amber-200 transition-colors hover:bg-amber-500/25 disabled:opacity-50"
                >
                  {locking ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  ) : (
                    <Lock className="h-3.5 w-3.5" />
                  )}
                  <span>{t('modal.metadata.saveLocksBtn')}</span>
                </button>

                <button
                  type="button"
                  disabled={writingNfo}
                  onClick={() => void handleWriteNfo()}
                  className="inline-flex items-center gap-1.5 rounded-lg border border-emerald-500/35 bg-emerald-500/15 px-3 py-1.5 text-xs font-medium text-emerald-200 transition-colors hover:bg-emerald-500/25 disabled:opacity-50"
                >
                  {writingNfo ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  ) : (
                    <FileCode2 className="h-3.5 w-3.5" />
                  )}
                  <span>{t('modal.metadata.writeNfoBtn')}</span>
                </button>
              </div>
            </div>
          )}
        </div>

        {/* 底部操作按钮 */}
        <div className="flex items-center justify-end gap-3 border-t border-white/8 pt-4">
          <button
            type="button"
            onClick={onClose}
            className="rounded-xl border border-white/10 bg-white/[0.04] px-4 py-2 text-sm font-medium text-zinc-300 transition-colors hover:bg-white/10"
          >
            {t('modal.metadata.cancel')}
          </button>
          <button
            type="submit"
            disabled={saveMutation.isPending}
            className="inline-flex items-center gap-2 rounded-xl bg-amber-500 px-5 py-2 text-sm font-semibold text-zinc-950 shadow-lg shadow-amber-500/20 transition-all hover:bg-amber-400 disabled:opacity-60"
          >
            {saveMutation.isPending ? (
              <Loader2 className="h-4 w-4 animate-spin" />
            ) : (
              <Save className="h-4 w-4" />
            )}
            <span>
              {saveMutation.isPending ? t('modal.metadata.saving') : t('modal.metadata.saveBtn')}
            </span>
          </button>
        </div>
      </form>
    </AdminModal>
  )
}
