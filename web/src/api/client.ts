import { getCachedDemoServer, loadDemoServer } from '../demo/demoLoader'
import { DEMO_AUTH_STORAGE_KEY, isDemoMode } from '../demo/demoMode'
import { getActiveLocale, translateForLocale } from '../i18n/I18nContext'
import type {
  ActivityLogEntry,
  ApiKeyInfo,
  AudioLyricsResponse,
  AuthSession,
  AuthenticationResult,
  BackupFileInfo,
  BackupInfoResponse,
  BackupRestoreResult,
  BaseItemDto,
  BookEpubPageResponse,
  BookManifest,
  BookProgress,
  CastDevice,
  CastPlaybackStatus,
  ChannelMappingOptionsResponse,
  CloudMountBrowseEntry,
  CloudMountBrowseRequest,
  CloudMountConfig,
  CloudMountSyncResult,
  CloudMountUpsertPayload,
  DeviceInfo,
  DiscoverResponse,
  FileSystemEntry,
  InvitePreview,
  ItemFilters2Response,
  ItemImageInfo,
  ItemMetadataUpdatePayload,
  LiveTvChannelInfo,
  LiveTvChannelMapping,
  LiveTvInfo,
  LiveTvListingProviderInfo,
  LiveTvRecordingInfo,
  LiveTvSeriesTimerInfo,
  LiveTvTimerInfo,
  LiveTvTunerHostInfo,
  MarketplaceCatalogPlugin,
  MarketplaceCatalogResponse,
  MarketplaceRepository,
  MediaAttachmentInfo,
  MediaRequest,
  MediaRequestCreatePayload,
  MediaRequestListResponse,
  NameIdPair,
  NotificationItem,
  NotificationResult,
  NotificationsSummary,
  OidcConfig,
  OidcPublicStatus,
  ParentalRatingOption,
  Party,
  PartyInfoResponse,
  PartyMessage,
  PhotoShare,
  PhotoShareCreatePayload,
  PlaybackInfoResponse,
  PlaybackReport,
  PluginInfo,
  PublicPhotoShareResponse,
  PublicSystemInfo,
  QueryResult,
  QuickConnectResult,
  RankingsRefreshResult,
  RankingsSummary,
  RecommendationCategory,
  RemoteImageResult,
  RemoteSearchItemType,
  RemoteSearchResult,
  RemoteSubtitleInfo,
  ScanProgressSnapshot,
  ScheduledTaskInfo,
  SearchHintResult,
  SeriesEpisodeGroupsResponse,
  ServerConfiguration,
  ServerLogFile,
  SessionInfo,
  SetSeriesEpisodeGroupResponse,
  SetupAdminRequest,
  SetupCompleteRequest,
  SetupStatus,
  SmartPlaylist,
  SmartPlaylistUpsertPayload,
  SyncJob,
  SyncJobCreationResult,
  SyncJobItem,
  SystemInfo,
  TaskTriggerInfo,
  ThemeMediaResult,
  ThumbnailSetResponse,
  TotpSetupResponse,
  TotpStatus,
  TotpVerifyResponse,
  UpdateInfo,
  UserConfiguration,
  UserDto,
  UserInvite,
  UserItemDataDto,
  UserPolicy,
  UserTraktStatus,
  UserTraktUpdate,
  UserSimklStatus,
  UserSimklUpdate,
  UserWeTrakrStatus,
  UserWeTrakrUpdate,
  TrackerDeviceCodeRequest,
  TrackerDeviceCodeResponse,
  TrackerDeviceTokenResponse,
  VirtualFolderInfo,
  WebhookInfo,
  WebhookTestResult,
} from './types'

const STORAGE_KEY = 'ambra_web_auth_v1'
const DEVICE_ID_KEY = 'ambra_web_device_id'

export function getAuthStorageKey(): string {
  return isDemoMode() ? DEMO_AUTH_STORAGE_KEY : STORAGE_KEY
}

export function isSameOriginUrl(rawUrl: string): boolean {
  if (!rawUrl) return false
  if (typeof window === 'undefined' || !window.location?.origin) {
    return !/^[a-zA-Z][a-zA-Z\d+\-.]*:/.test(rawUrl) && !rawUrl.startsWith('//')
  }
  try {
    const parsed = new URL(rawUrl, window.location.origin)
    return parsed.origin === window.location.origin
  } catch {
    return false
  }
}

export function getDeviceId(): string {
  let id = localStorage.getItem(DEVICE_ID_KEY)
  if (!id) {
    id = 'ambra-web-' + Math.random().toString(36).slice(2) + Date.now().toString(36)
    localStorage.setItem(DEVICE_ID_KEY, id)
  }
  return id
}

export function getStoredAuth(): AuthSession | null {
  try {
    const raw = localStorage.getItem(getAuthStorageKey())
    if (!raw) return null
    const parsed = JSON.parse(raw) as AuthSession
    if (!parsed.accessToken || !parsed.userId) return null
    return parsed
  } catch {
    return null
  }
}

export function saveAuth(auth: AuthSession): void {
  localStorage.setItem(getAuthStorageKey(), JSON.stringify(auth))
}

export function clearAuth(): void {
  localStorage.removeItem(getAuthStorageKey())
}

export function buildEmbyAuthHeader(token?: string): string {
  const deviceId = getDeviceId()
  const parts = [
    'Client="Ambra Web"',
    'Device="Web Browser"',
    `DeviceId="${deviceId}"`,
    'Version="0.19.19"',
  ]
  if (token) {
    parts.push(`Token="${token}"`)
  }
  return `MediaBrowser ${parts.join(', ')}`
}

export class ApiError extends Error {
  status: number
  data?: unknown
  constructor(status: number, message: string, data?: unknown) {
    super(message)
    this.status = status
    this.data = data
  }
}

export async function embyFetch<T>(
  path: string,
  options: RequestInit = {},
  requireAuth = true,
): Promise<T> {
  const normalizedPath = path.startsWith('/') ? path : `/${path}`

  if (isDemoMode()) {
    const demo = await loadDemoServer()
    return demo.demoFetch<T>(normalizedPath, options, requireAuth)
  }

  const auth = getStoredAuth()
  const headers = new Headers(options.headers || {})
  const hadExplicitAuth = headers.has('Authorization')

  if (!headers.has('Content-Type') && options.body && typeof options.body === 'string') {
    headers.set('Content-Type', 'application/json')
  }
  if (!headers.has('Accept')) {
    headers.set('Accept', 'application/json')
  }
  if (!headers.has('Accept-Language')) {
    headers.set('Accept-Language', getActiveLocale())
  }

  const token = auth?.accessToken
  if (!token && !hadExplicitAuth && requireAuth) {
    throw new ApiError(401, translateForLocale(getActiveLocale(), 'api.error.notAuthenticated'))
  }
  if (!hadExplicitAuth) {
    headers.set('Authorization', buildEmbyAuthHeader(token))
  }

  const res = await fetch(normalizedPath, {
    ...options,
    headers,
  })

  if (res.status === 401 && requireAuth && !hadExplicitAuth) {
    const latestToken = getStoredAuth()?.accessToken
    if (!token || !latestToken || latestToken === token) {
      clearAuth()
      window.dispatchEvent(new CustomEvent('ambra:unauthorized'))
    }
    throw new ApiError(401, translateForLocale(getActiveLocale(), 'api.error.sessionExpired'))
  }

  if (!res.ok) {
    const text = await res.text().catch(() => '')
    let message = text
    let parsedData: unknown
    const trimmed = text.trim()
    if (trimmed.startsWith('{')) {
      try {
        const obj = JSON.parse(trimmed) as Record<string, unknown>
        if (obj && typeof obj === 'object') {
          parsedData = obj
          const candidate = obj.Message ?? obj.LastError ?? obj.Error ?? obj.message ?? obj.error
          if (typeof candidate === 'string' && candidate.trim()) {
            message = candidate.trim()
          }
        }
      } catch {
        // Fallback to raw text
      }
    }
    throw new ApiError(
      res.status,
      message ||
        translateForLocale(getActiveLocale(), 'api.error.requestFailedStatus', {
          status: res.status,
        }),
      parsedData,
    )
  }

  if (res.status === 204) {
    return undefined as unknown as T
  }

  const contentType = res.headers.get('content-type') || ''
  if (contentType.includes('application/json')) {
    return (await res.json()) as T
  }
  return (await res.text()) as unknown as T
}

export function resolveApiUrl(urlOrPath: string): string {
  if (!urlOrPath) return ''
  if (/^(data|blob):/i.test(urlOrPath)) {
    return urlOrPath
  }
  const auth = getStoredAuth()
  const token = auth?.accessToken
  const hasProtocol = /^https?:\/\//i.test(urlOrPath)
  const isProtocolRelative = urlOrPath.startsWith('//')
  const base =
    hasProtocol || isProtocolRelative
      ? urlOrPath
      : urlOrPath.startsWith('/')
        ? urlOrPath
        : `/${urlOrPath}`

  if (!isSameOriginUrl(base)) {
    return base
  }
  const hashIdx = base.indexOf('#')
  const beforeHash = hashIdx >= 0 ? base.slice(0, hashIdx) : base
  const hashPart = hashIdx >= 0 ? base.slice(hashIdx) : ''
  if (!token || /(?:^|[?&])api_key=/.test(beforeHash)) {
    return base
  }
  const sep = beforeHash.includes('?') ? '&' : '?'
  return `${beforeHash}${sep}api_key=${encodeURIComponent(token)}${hashPart}`
}

export function getImageUrl(
  itemId: string,
  type: 'Primary' | 'Backdrop' | 'Thumb' | 'Logo' | 'Banner' | (string & {}) = 'Primary',
  options?: { maxWidth?: number; maxHeight?: number; tag?: string; quality?: number; index?: number },
): string {
  if (!itemId) return ''
  if (isDemoMode()) {
    const demoType: 'Primary' | 'Backdrop' | 'Thumb' | 'Logo' | 'Banner' =
      type === 'Backdrop'
        ? 'Backdrop'
        : type === 'Thumb'
          ? 'Thumb'
          : type === 'Logo'
            ? 'Logo'
            : type === 'Banner'
              ? 'Banner'
              : 'Primary'
    return getCachedDemoServer()?.getDemoImageUrl(itemId, demoType) ?? ''
  }
  const params = new URLSearchParams()
  if (options?.maxWidth) params.set('maxWidth', String(options.maxWidth))
  if (options?.maxHeight) params.set('maxHeight', String(options.maxHeight))
  if (options?.tag) params.set('tag', options.tag)
  params.set('quality', String(options?.quality ?? 88))
  const indexSegment =
    options?.index !== undefined && Number.isInteger(options.index) && options.index >= 0
      ? `/${options.index}`
      : ''
  return `/emby/Items/${encodeURIComponent(itemId)}/Images/${encodeURIComponent(type)}${indexSegment}?${params.toString()}`
}

export function getFallbackImageUrl(
  itemId: string,
  type: 'Primary' | 'Backdrop' | 'Thumb' | 'Logo' | 'Banner' = 'Primary',
): string | null {
  if (!itemId || !isDemoMode()) return null
  return getCachedDemoServer()?.getDemoFallbackImageUrl(itemId, type) ?? null
}

export function getUserImageUrl(userId: string, tag?: string): string {
  if (isDemoMode()) {
    return getCachedDemoServer()?.getDemoUserImageUrl(userId) ?? ''
  }
  const params = new URLSearchParams({ maxWidth: '200', quality: '90' })
  if (tag) params.set('tag', tag)
  return `/emby/Users/${encodeURIComponent(userId)}/Images/Primary?${params.toString()}`
}

export function getBackdropUrl(item: BaseItemDto, maxWidth = 1920): string | null {
  if (item.BackdropImageTags && item.BackdropImageTags.length > 0) {
    return getImageUrl(item.Id, 'Backdrop', { maxWidth, tag: item.BackdropImageTags[0] })
  }
  if (item.SeriesId) {
    return getImageUrl(item.SeriesId, 'Backdrop', { maxWidth })
  }
  if (item.ImageTags?.Primary) {
    return getImageUrl(item.Id, 'Primary', { maxWidth, tag: item.ImageTags.Primary })
  }
  return null
}

export function getAudioStreamUrl(itemId: string): string {
  if (!itemId) return ''
  if (isDemoMode()) {
    return getCachedDemoServer()?.getDemoAudioUrl(itemId) ?? ''
  }
  const auth = getStoredAuth()
  const params = new URLSearchParams({
    Container: 'mp3,flac,aac,m4a,ogg,opus,wav',
    AudioCodec: 'aac,mp3,flac,opus,vorbis',
    MaxStreamingBitrate: '140000000',
  })
  if (auth?.userId) params.set('UserId', auth.userId)
  if (auth?.accessToken) params.set('api_key', auth.accessToken)
  return `/emby/Audio/${encodeURIComponent(itemId)}/universal?${params.toString()}`
}

// ==================== API Endpoints ====================

export const api = {
  getUserTrakt: () => embyFetch<UserTraktStatus>('/emby/Users/Me/Trakt'),
  updateUserTrakt: (config: UserTraktUpdate) =>
    embyFetch<UserTraktStatus>('/emby/Users/Me/Trakt', {
      method: 'POST',
      body: JSON.stringify(config),
    }),
  disconnectUserTrakt: () =>
    embyFetch<void>('/emby/Users/Me/Trakt', { method: 'DELETE' }),

  getUserSimkl: () => embyFetch<UserSimklStatus>('/emby/Users/Me/Simkl'),
  updateUserSimkl: (config: UserSimklUpdate) =>
    embyFetch<UserSimklStatus>('/emby/Users/Me/Simkl', {
      method: 'POST',
      body: JSON.stringify(config),
    }),
  disconnectUserSimkl: () =>
    embyFetch<void>('/emby/Users/Me/Simkl', { method: 'DELETE' }),
  startSimklDeviceAuth: (req: TrackerDeviceCodeRequest) =>
    embyFetch<TrackerDeviceCodeResponse>('/emby/Users/Me/Simkl/DeviceCode', {
      method: 'POST',
      body: JSON.stringify(req),
    }),
  pollSimklDeviceToken: () =>
    embyFetch<TrackerDeviceTokenResponse>('/emby/Users/Me/Simkl/DeviceToken', {
      method: 'POST',
    }),

  getUserWeTrakr: () => embyFetch<UserWeTrakrStatus>('/emby/Users/Me/WeTrakr'),
  updateUserWeTrakr: (config: UserWeTrakrUpdate) =>
    embyFetch<UserWeTrakrStatus>('/emby/Users/Me/WeTrakr', {
      method: 'POST',
      body: JSON.stringify(config),
    }),
  disconnectUserWeTrakr: () =>
    embyFetch<void>('/emby/Users/Me/WeTrakr', { method: 'DELETE' }),
  startWeTrakrDeviceAuth: (req: TrackerDeviceCodeRequest) =>
    embyFetch<TrackerDeviceCodeResponse>('/emby/Users/Me/WeTrakr/DeviceCode', {
      method: 'POST',
      body: JSON.stringify(req),
    }),
  pollWeTrakrDeviceToken: () =>
    embyFetch<TrackerDeviceTokenResponse>('/emby/Users/Me/WeTrakr/DeviceToken', {
      method: 'POST',
    }),

  getPublicSystemInfo: () =>
    embyFetch<PublicSystemInfo>('/emby/System/Info/Public', {}, false),

  getSystemInfo: () => embyFetch<SystemInfo>('/emby/System/Info'),

  getPublicUsers: () => embyFetch<UserDto[]>('/emby/Users/Public', {}, false),

  authenticateByName: (username: string, password: string, totpCode?: string) => {
    const payload: Record<string, string> = {
      Username: username,
      Pw: password,
    }
    if (totpCode && totpCode.trim()) {
      payload.TotpCode = totpCode.trim()
    }
    return embyFetch<AuthenticationResult>(
      '/emby/Users/AuthenticateByName',
      {
        method: 'POST',
        body: JSON.stringify(payload),
      },
      false,
    )
  },

  logout: () =>
    embyFetch<void>('/emby/Sessions/Logout', {
      method: 'POST',
    }),

  getUserViews: (userId: string) =>
    embyFetch<QueryResult<BaseItemDto>>(`/emby/Users/${encodeURIComponent(userId)}/Views`),

  getResumeItems: (userId: string, limit = 12) => {
    const q = new URLSearchParams({
      Limit: String(limit),
      Recursive: 'true',
      Fields: 'PrimaryImageAspectRatio,Overview,MediaSources,Genres',
      ImageTypeLimit: '1',
      EnableImageTypes: 'Primary,Backdrop,Thumb',
      MediaTypes: 'Video',
    })
    return embyFetch<QueryResult<BaseItemDto>>(
      `/emby/Users/${encodeURIComponent(userId)}/Items/Resume?${q.toString()}`,
    )
  },

  getLatestItems: (userId: string, parentId?: string, limit = 16) => {
    const q = new URLSearchParams({
      Limit: String(limit),
      Fields: 'PrimaryImageAspectRatio,Overview,MediaSources,Genres,CommunityRating,ProductionYear',
      ImageTypeLimit: '1',
      EnableImageTypes: 'Primary,Backdrop,Thumb',
    })
    if (parentId) q.set('ParentId', parentId)
    return embyFetch<BaseItemDto[]>(
      `/emby/Users/${encodeURIComponent(userId)}/Items/Latest?${q.toString()}`,
    )
  },

  getItems: (
    userId: string,
    params: {
      parentId?: string
      includeItemTypes?: string
      sortBy?: string
      sortOrder?: 'Ascending' | 'Descending'
      filters?: string
      genres?: string
      years?: string
      tags?: string
      studios?: string
      personIds?: string
      person?: string
      startIndex?: number
      limit?: number
      recursive?: boolean
      searchTerm?: string
      nameStartsWith?: string
      nameStartsWithOrGreater?: string
      nameLessThan?: string
      minCommunityRating?: number
      is4K?: boolean
      isHD?: boolean
      isHDR?: boolean
      videoTypes?: string
      videoCodecs?: string
      codecs?: string
      officialRatings?: string
      hasSubtitles?: boolean
      isLiked?: boolean
      fields?: string
    } = {},
  ) => {
    const q = new URLSearchParams()
    if (params.parentId) q.set('ParentId', params.parentId)
    if (params.includeItemTypes) q.set('IncludeItemTypes', params.includeItemTypes)
    if (params.sortBy) q.set('SortBy', params.sortBy)
    if (params.sortOrder) q.set('SortOrder', params.sortOrder)
    if (params.filters) q.set('Filters', params.filters)
    if (params.genres) q.set('Genres', params.genres)
    if (params.years) q.set('Years', params.years)
    if (params.tags) q.set('Tags', params.tags)
    if (params.studios) q.set('Studios', params.studios)
    if (params.personIds) q.set('PersonIds', params.personIds)
    if (params.person) q.set('Person', params.person)
    if (params.startIndex !== undefined) q.set('StartIndex', String(params.startIndex))
    if (params.limit !== undefined) q.set('Limit', String(params.limit))
    if (params.recursive !== false) q.set('Recursive', 'true')
    if (params.searchTerm) q.set('SearchTerm', params.searchTerm)
    if (params.nameStartsWith) q.set('NameStartsWith', params.nameStartsWith)
    if (params.nameStartsWithOrGreater)
      q.set('NameStartsWithOrGreater', params.nameStartsWithOrGreater)
    if (params.nameLessThan) q.set('NameLessThan', params.nameLessThan)
    if (params.minCommunityRating !== undefined && Number.isFinite(params.minCommunityRating)) {
      q.set('MinCommunityRating', String(params.minCommunityRating))
    }
    if (params.is4K !== undefined) q.set('Is4K', String(params.is4K))
    if (params.isHD !== undefined) q.set('IsHD', String(params.isHD))
    if (params.isHDR !== undefined) q.set('IsHDR', String(params.isHDR))
    if (params.videoTypes) q.set('VideoTypes', params.videoTypes)
    const videoCodecs = [params.videoCodecs, params.codecs].filter(Boolean).join(',')
    if (videoCodecs) q.set('VideoCodecs', videoCodecs)
    if (params.officialRatings) q.set('OfficialRatings', params.officialRatings)
    if (params.hasSubtitles !== undefined) q.set('HasSubtitles', String(params.hasSubtitles))
    if (params.isLiked !== undefined) q.set('IsLiked', String(params.isLiked))
    q.set(
      'Fields',
      params.fields ??
        'PrimaryImageAspectRatio,Overview,MediaSources,Genres,Tags,Studios,ProviderIds,CommunityRating,ProductionYear,DateCreated',
    )
    return embyFetch<QueryResult<BaseItemDto>>(
      `/emby/Users/${encodeURIComponent(userId)}/Items?${q.toString()}`,
    )
  },

  getTags: (params?: { userId?: string; parentId?: string }) => {
    const q = new URLSearchParams()
    if (params?.userId) q.set('UserId', params.userId)
    if (params?.parentId) q.set('ParentId', params.parentId)
    const qs = q.toString()
    return embyFetch<QueryResult<NameIdPair>>(`/emby/Tags${qs ? `?${qs}` : ''}`)
  },

  getGenres: (params?: { userId?: string; parentId?: string }) => {
    const q = new URLSearchParams()
    if (params?.userId) q.set('UserId', params.userId)
    if (params?.parentId) q.set('ParentId', params.parentId)
    const qs = q.toString()
    return embyFetch<QueryResult<NameIdPair>>(`/emby/Genres${qs ? `?${qs}` : ''}`)
  },

  getYears: (params?: { userId?: string; parentId?: string }) => {
    const q = new URLSearchParams()
    if (params?.userId) q.set('UserId', params.userId)
    if (params?.parentId) q.set('ParentId', params.parentId)
    const qs = q.toString()
    return embyFetch<QueryResult<NameIdPair>>(`/emby/Years${qs ? `?${qs}` : ''}`)
  },

  getItemFilters2: (params?: {
    userId?: string
    parentId?: string
    includeItemTypes?: string
  }) => {
    const q = new URLSearchParams()
    if (params?.userId) q.set('UserId', params.userId)
    if (params?.parentId) q.set('ParentId', params.parentId)
    if (params?.includeItemTypes) q.set('IncludeItemTypes', params.includeItemTypes)
    const qs = q.toString()
    return embyFetch<ItemFilters2Response>(`/emby/Items/Filters2${qs ? `?${qs}` : ''}`)
  },

  getNextUp: (
    userId: string,
    options?: { seriesId?: string; limit?: number; parentId?: string },
  ) => {
    const q = new URLSearchParams({
      UserId: userId,
      Limit: String(options?.limit ?? 12),
      Fields: 'Overview,PrimaryImageAspectRatio,MediaSources,UserData',
    })
    if (options?.seriesId) q.set('SeriesId', options.seriesId)
    if (options?.parentId) q.set('ParentId', options.parentId)
    return embyFetch<QueryResult<BaseItemDto>>(`/emby/Shows/NextUp?${q.toString()}`)
  },

  getSimilarItems: (itemId: string, userId: string, limit = 12) => {
    const q = new URLSearchParams({
      UserId: userId,
      Limit: String(limit),
      Fields: 'PrimaryImageAspectRatio,Overview,Genres,CommunityRating,ProductionYear',
    })
    return embyFetch<QueryResult<BaseItemDto>>(
      `/emby/Items/${encodeURIComponent(itemId)}/Similar?${q.toString()}`,
    )
  },

  getDownloadUrl: (itemId: string) =>
    resolveApiUrl(`/emby/Items/${encodeURIComponent(itemId)}/Download`),

  getAudioLyrics: (itemId: string) =>
    embyFetch<AudioLyricsResponse | string>(
      `/emby/Audio/${encodeURIComponent(itemId)}/Lyrics`,
    ),

  // ==================== Collections & Playlists CRUD ====================

  createCollection: (name: string, ids: string[] = []) => {
    const q = new URLSearchParams({ Name: name })
    if (ids.length > 0) q.set('Ids', ids.join(','))
    return embyFetch<{ Id: string; Name: string }>(`/emby/Collections?${q.toString()}`, {
      method: 'POST',
      body: JSON.stringify({ Name: name, Ids: ids }),
    })
  },

  deleteCollection: (collectionId: string) =>
    embyFetch<void>(`/emby/Collections/${encodeURIComponent(collectionId)}`, {
      method: 'DELETE',
    }),

  getCollectionItems: (collectionId: string, userId?: string) => {
    const q = new URLSearchParams({
      Fields: 'PrimaryImageAspectRatio,Overview,Genres,CommunityRating,ProductionYear,UserData',
    })
    if (userId) q.set('UserId', userId)
    return embyFetch<QueryResult<BaseItemDto>>(
      `/emby/Collections/${encodeURIComponent(collectionId)}/Items?${q.toString()}`,
    )
  },

  addCollectionItems: (collectionId: string, itemIds: string[]) => {
    const q = new URLSearchParams({ Ids: itemIds.join(',') })
    return embyFetch<void>(
      `/emby/Collections/${encodeURIComponent(collectionId)}/Items?${q.toString()}`,
      {
        method: 'POST',
        body: JSON.stringify({ Ids: itemIds }),
      },
    )
  },

  removeCollectionItems: (collectionId: string, itemIds: string[]) => {
    const q = new URLSearchParams({ Ids: itemIds.join(',') })
    return embyFetch<void>(
      `/emby/Collections/${encodeURIComponent(collectionId)}/Items?${q.toString()}`,
      {
        method: 'DELETE',
      },
    )
  },

  createPlaylist: (
    name: string,
    userId: string,
    ids: string[] = [],
    mediaType = 'Video',
    isPublic?: boolean,
  ) =>
    embyFetch<{ Id: string; Name: string; IsPublic?: boolean }>('/emby/Playlists', {
      method: 'POST',
      body: JSON.stringify({
        Name: name,
        UserId: userId,
        Ids: ids,
        MediaType: mediaType,
        ...(isPublic !== undefined ? { IsPublic: isPublic } : {}),
      }),
    }),

  setPlaylistVisibility: (playlistId: string, isPublic: boolean) =>
    embyFetch<{ Id: string; IsPublic: boolean }>(
      `/emby/Playlists/${encodeURIComponent(playlistId)}/Visibility`,
      {
        method: 'POST',
        body: JSON.stringify({ IsPublic: isPublic }),
      },
    ),

  deletePlaylist: (playlistId: string) =>
    embyFetch<void>(`/emby/Playlists/${encodeURIComponent(playlistId)}`, {
      method: 'DELETE',
    }),

  getPlaylistItems: (playlistId: string, userId?: string) => {
    const q = new URLSearchParams({
      Fields: 'PrimaryImageAspectRatio,Overview,Genres,CommunityRating,ProductionYear,UserData',
    })
    if (userId) q.set('UserId', userId)
    return embyFetch<QueryResult<BaseItemDto>>(
      `/emby/Playlists/${encodeURIComponent(playlistId)}/Items?${q.toString()}`,
    )
  },

  addPlaylistItems: (playlistId: string, itemIds: string[], userId?: string) => {
    const q = new URLSearchParams({ Ids: itemIds.join(',') })
    if (userId) q.set('UserId', userId)
    return embyFetch<void>(
      `/emby/Playlists/${encodeURIComponent(playlistId)}/Items?${q.toString()}`,
      {
        method: 'POST',
        body: JSON.stringify({ Ids: itemIds }),
      },
    )
  },

  removePlaylistItems: (
    playlistId: string,
    entryOrItemIds: string[],
    options?: { isPlaylistItemId?: boolean },
  ) => {
    const q = new URLSearchParams({
      EntryIds: entryOrItemIds.join(','),
    })
    if (options?.isPlaylistItemId === false) {
      q.set('Ids', entryOrItemIds.join(','))
    }
    return embyFetch<void>(
      `/emby/Playlists/${encodeURIComponent(playlistId)}/Items?${q.toString()}`,
      {
        method: 'DELETE',
      },
    )
  },

  movePlaylistItem: (playlistId: string, itemId: string, newIndex: number) =>
    embyFetch<void>(
      `/emby/Playlists/${encodeURIComponent(playlistId)}/Items/${encodeURIComponent(itemId)}/Move/${newIndex}`,
      {
        method: 'POST',
      },
    ),

  uploadUserImage: (userId: string, base64: string, contentType: string) => {
    const cleanBase64 = base64.replace(/^data:[^;]+;base64,/, '')
    return embyFetch<void>(`/emby/Users/${encodeURIComponent(userId)}/Images/Primary`, {
      method: 'POST',
      headers: {
        'Content-Type': contentType || 'image/jpeg',
      },
      body: cleanBase64,
    })
  },

  deleteUserImage: (userId: string) =>
    embyFetch<void>(`/emby/Users/${encodeURIComponent(userId)}/Images/Primary`, {
      method: 'DELETE',
    }),

  getItem: (userId: string, itemId: string) =>
    embyFetch<BaseItemDto>(
      `/emby/Users/${encodeURIComponent(userId)}/Items/${encodeURIComponent(itemId)}`,
    ),

  getSeasons: (seriesId: string, userId: string) => {
    const q = new URLSearchParams({
      UserId: userId,
      Fields: 'ItemCounts,PrimaryImageAspectRatio,Overview',
    })
    return embyFetch<QueryResult<BaseItemDto>>(
      `/emby/Shows/${encodeURIComponent(seriesId)}/Seasons?${q.toString()}`,
    )
  },

  getEpisodes: (seriesId: string, seasonId: string, userId: string) => {
    const q = new URLSearchParams({
      UserId: userId,
      SeasonId: seasonId,
      Fields: 'Overview,MediaSources,PrimaryImageAspectRatio,UserData',
    })
    return embyFetch<QueryResult<BaseItemDto>>(
      `/emby/Shows/${encodeURIComponent(seriesId)}/Episodes?${q.toString()}`,
    )
  },

  searchHints: (searchTerm: string, userId?: string, limit = 20) => {
    const q = new URLSearchParams({
      SearchTerm: searchTerm,
      Limit: String(limit),
    })
    if (userId) q.set('UserId', userId)
    return embyFetch<SearchHintResult>(`/emby/Search/Hints?${q.toString()}`)
  },

  toggleFavorite: (userId: string, itemId: string, isFavorite: boolean) =>
    embyFetch<UserItemDataDto>(
      `/emby/Users/${encodeURIComponent(userId)}/FavoriteItems/${encodeURIComponent(itemId)}`,
      { method: isFavorite ? 'DELETE' : 'POST' },
    ),

  togglePlayed: (userId: string, itemId: string, isPlayed: boolean) =>
    embyFetch<UserItemDataDto>(
      `/emby/Users/${encodeURIComponent(userId)}/PlayedItems/${encodeURIComponent(itemId)}`,
      { method: isPlayed ? 'DELETE' : 'POST' },
    ),

  updateUserItemRating: (itemId: string, likes: boolean | null, userId?: string) => {
    const resolvedUserId = userId || getStoredAuth()?.userId
    if (!resolvedUserId) {
      return Promise.reject(
        new ApiError(401, translateForLocale(getActiveLocale(), 'api.error.notAuthenticated')),
      )
    }
    const basePath = `/emby/Users/${encodeURIComponent(resolvedUserId)}/Items/${encodeURIComponent(itemId)}/Rating`
    if (likes === null) {
      return embyFetch<UserItemDataDto>(basePath, { method: 'DELETE' })
    }
    return embyFetch<UserItemDataDto>(`${basePath}?Likes=${likes ? 'true' : 'false'}`, {
      method: 'POST',
    })
  },

  /**
   * 请求播放信息。
   * 核心零转码策略：在 DeviceProfile.SubtitleProfiles 中将 ass / ssa / pgssub / vtt / srt 显式声明为 External，
   * 让服务端直接返回外挂字幕流 URL，交由客户端 JASSUB / PGS Canvas / Native VTT 渲染，不触发服务端视频烧录转码。
   */
  getPlaybackInfo: (
    itemId: string,
    userId: string,
    options?: {
      mediaSourceId?: string
      audioStreamIndex?: number
      subtitleStreamIndex?: number
      startTimeTicks?: number
    },
  ) => {
    const q = new URLSearchParams({ UserId: userId })
    const body = {
      UserId: userId,
      MediaSourceId: options?.mediaSourceId,
      AudioStreamIndex: options?.audioStreamIndex,
      SubtitleStreamIndex: options?.subtitleStreamIndex,
      StartTimeTicks: options?.startTimeTicks ?? 0,
      AutoOpenLiveStream: true,
      DeviceProfile: {
        Name: 'Ambra Modern Web Client (Zero-Transcode)',
        MaxStreamingBitrate: 140_000_000,
        MaxStaticBitrate: 140_000_000,
        DirectPlayProfiles: [
          {
            Container: 'mp4,m4v,webm,mkv,mov,ts',
            Type: 'Video',
            VideoCodec: 'h264,hevc,h265,vp8,vp9,av1',
            AudioCodec: 'aac,mp3,opus,flac,vorbis,ac3,eac3',
          },
          {
            Container: 'mp3,flac,aac,ogg,opus,wav,m4a',
            Type: 'Audio',
          },
        ],
        TranscodingProfiles: [
          {
            Container: 'ts',
            Type: 'Video',
            VideoCodec: 'h264',
            AudioCodec: 'aac,mp3',
            Protocol: 'hls',
            EstimateContentLength: false,
            EnableMpegtsM2TsMode: false,
            TranscodeSeekInfo: 'Auto',
            CopyTimestamps: false,
            Context: 'Streaming',
          },
        ],
        SubtitleProfiles: [
          { Format: 'ass', Method: 'External' },
          { Format: 'ssa', Method: 'External' },
          { Format: 'pgssub', Method: 'External' },
          { Format: 'pgs', Method: 'External' },
          { Format: 'sup', Method: 'External' },
          { Format: 'vtt', Method: 'External' },
          { Format: 'webvtt', Method: 'External' },
          { Format: 'srt', Method: 'External' },
          { Format: 'subrip', Method: 'External' },
        ],
      },
    }

    return embyFetch<PlaybackInfoResponse>(
      `/emby/Items/${encodeURIComponent(itemId)}/PlaybackInfo?${q.toString()}`,
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
    )
  },

  getMediaAttachments: (itemId: string, mediaSourceId: string): Promise<MediaAttachmentInfo[]> => {
    if (isDemoMode() || !itemId || !mediaSourceId) {
      return Promise.resolve([])
    }
    return embyFetch<MediaAttachmentInfo[]>(
      `/emby/Videos/${encodeURIComponent(itemId)}/${encodeURIComponent(mediaSourceId)}/Attachments`,
    ).catch(() => [])
  },

  reportPlaying: (payload: {
    ItemId: string
    MediaSourceId?: string
    PlaySessionId?: string
    PositionTicks: number
    IsPaused: boolean
    IsMuted?: boolean
    VolumeLevel?: number
    AudioStreamIndex?: number
    SubtitleStreamIndex?: number
    PlayMethod?: string
  }) =>
    embyFetch<void>('/emby/Sessions/Playing', {
      method: 'POST',
      body: JSON.stringify(payload),
    }).catch(() => undefined),

  reportProgress: (payload: {
    ItemId: string
    MediaSourceId?: string
    PlaySessionId?: string
    PositionTicks: number
    IsPaused: boolean
    IsMuted?: boolean
    VolumeLevel?: number
    AudioStreamIndex?: number
    SubtitleStreamIndex?: number
    PlayMethod?: string
    EventName?: string
  }) =>
    embyFetch<void>('/emby/Sessions/Playing/Progress', {
      method: 'POST',
      body: JSON.stringify(payload),
    }).catch(() => undefined),

  stopActiveEncodings: (params: { playSessionId?: string; deviceId?: string } = {}) => {
    const q = new URLSearchParams()
    if (params.deviceId) q.set('DeviceId', params.deviceId)
    if (params.playSessionId) q.set('PlaySessionId', params.playSessionId)
    const qs = q.toString()
    return embyFetch<void>(`/emby/Videos/ActiveEncodings${qs ? `?${qs}` : ''}`, {
      method: 'DELETE',
    })
  },

  reportStopped: (
    payload: {
      ItemId: string
      MediaSourceId?: string
      PlaySessionId?: string
      PositionTicks: number
      AudioStreamIndex?: number
      SubtitleStreamIndex?: number
    },
    options?: { accessToken?: string },
  ) =>
    embyFetch<void>('/emby/Sessions/Playing/Stopped', {
      method: 'POST',
      headers: options?.accessToken
        ? { Authorization: buildEmbyAuthHeader(options.accessToken) }
        : undefined,
      body: JSON.stringify(payload),
    }).catch(() => undefined),

  reportPlaybackStart: (payload: {
    ItemId: string
    MediaSourceId?: string
    PlaySessionId?: string
    PositionTicks: number
    IsPaused: boolean
    IsMuted?: boolean
    VolumeLevel?: number
    AudioStreamIndex?: number
    SubtitleStreamIndex?: number
    PlayMethod?: string
  }) => api.reportPlaying(payload),

  reportPlaybackProgress: (payload: {
    ItemId: string
    MediaSourceId?: string
    PlaySessionId?: string
    PositionTicks: number
    IsPaused: boolean
    IsMuted?: boolean
    VolumeLevel?: number
    AudioStreamIndex?: number
    SubtitleStreamIndex?: number
    PlayMethod?: string
    EventName?: string
  }) => api.reportProgress(payload),

  reportPlaybackStopped: (
    payload: {
      ItemId: string
      MediaSourceId?: string
      PlaySessionId?: string
      PositionTicks: number
      AudioStreamIndex?: number
      SubtitleStreamIndex?: number
    },
    options?: { accessToken?: string },
  ) => (options ? api.reportStopped(payload, options) : api.reportStopped(payload)),

  refreshLibrary: (parentId?: string) => {
    const q = parentId ? `?ParentId=${encodeURIComponent(parentId)}` : ''
    return embyFetch<void>(`/emby/Library/Refresh${q}`, { method: 'POST' })
  },

  // ==================== Admin & Management APIs ====================

  getUser: (userId: string) =>
    embyFetch<UserDto>(`/emby/Users/${encodeURIComponent(userId)}`),

  getUsers: () => embyFetch<UserDto[]>('/emby/Users'),

  createUser: (payload: { Name: string; Password?: string; IsAdministrator?: boolean }) =>
    embyFetch<UserDto>('/emby/Users/New', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),

  deleteUser: (userId: string) =>
    embyFetch<void>(`/emby/Users/${encodeURIComponent(userId)}`, {
      method: 'DELETE',
    }),

  updateUserPassword: (
    userId: string,
    payload: { CurrentPw?: string; NewPw?: string; ResetPassword?: boolean },
  ) =>
    embyFetch<void>(`/emby/Users/${encodeURIComponent(userId)}/Password`, {
      method: 'POST',
      body: JSON.stringify(payload),
    }),

  updateUserPolicy: (userId: string, policy: UserPolicy) =>
    embyFetch<void>(`/emby/Users/${encodeURIComponent(userId)}/Policy`, {
      method: 'POST',
      body: JSON.stringify(policy),
    }),

  updateUserConfiguration: (userId: string, config: UserConfiguration) =>
    embyFetch<void>(`/emby/Users/${encodeURIComponent(userId)}/Configuration`, {
      method: 'POST',
      body: JSON.stringify(config),
    }),

  updateUserConfigurationPartial: (userId: string, patch: Partial<UserConfiguration>) =>
    embyFetch<void>(`/emby/Users/${encodeURIComponent(userId)}/Configuration/Partial`, {
      method: 'POST',
      body: JSON.stringify(patch),
    }),

  getSessions: () => embyFetch<SessionInfo[]>('/emby/Sessions'),

  getActivityLogs: (startIndex = 0, limit = 50) => {
    const q = new URLSearchParams({
      StartIndex: String(startIndex),
      Limit: String(limit),
    })
    return embyFetch<QueryResult<ActivityLogEntry>>(
      `/emby/System/ActivityLog/Entries?${q.toString()}`,
    )
  },

  getVirtualFolders: () => embyFetch<VirtualFolderInfo[]>('/emby/Library/VirtualFolders'),

  createVirtualFolder: (payload: {
    Name: string
    CollectionType: string
    Paths: string[]
    refreshLibrary?: boolean
    saveLocalMetadata?: boolean
  }) => {
    const q = new URLSearchParams({
      name: payload.Name,
      collectionType: payload.CollectionType,
      refreshLibrary: String(payload.refreshLibrary ?? true),
    })
    return embyFetch<VirtualFolderInfo>(`/emby/Library/VirtualFolders?${q.toString()}`, {
      method: 'POST',
      body: JSON.stringify({
        Name: payload.Name,
        CollectionType: payload.CollectionType,
        Paths: payload.Paths,
        LibraryOptions: {
          PathInfos: payload.Paths.map((p) => ({ Path: p })),
          SaveLocalMetadata: payload.saveLocalMetadata ?? true,
        },
      }),
    })
  },

  updateVirtualFolderOptions: (id: string, libraryOptions: Record<string, unknown>) =>
    embyFetch<void>('/emby/Library/VirtualFolders/LibraryOptions', {
      method: 'POST',
      body: JSON.stringify({
        Id: id,
        LibraryOptions: libraryOptions,
      }),
    }),

  deleteVirtualFolder: (params: { name?: string; id?: string }) => {
    const q = new URLSearchParams()
    if (params.name) q.set('name', params.name)
    if (params.id) q.set('id', params.id)
    return embyFetch<void>(`/emby/Library/VirtualFolders?${q.toString()}`, {
      method: 'DELETE',
    })
  },

  renameVirtualFolder: (name: string, newName: string, id?: string) => {
    const q = new URLSearchParams({
      Name: name,
      NewName: newName,
    })
    if (id) q.set('Id', id)
    return embyFetch<void>(`/emby/Library/VirtualFolders/Name?${q.toString()}`, {
      method: 'POST',
      body: JSON.stringify({ Name: name, NewName: newName, ...(id ? { Id: id } : {}) }),
    })
  },

  addVirtualFolderPath: (name: string, path: string, refreshLibrary = false, id?: string) =>
    embyFetch<void>('/emby/Library/VirtualFolders/Paths', {
      method: 'POST',
      body: JSON.stringify({
        Name: name,
        Path: path,
        RefreshLibrary: refreshLibrary,
        ...(id ? { Id: id } : {}),
      }),
    }),

  removeVirtualFolderPath: (name: string, path: string, id?: string) => {
    const q = new URLSearchParams({
      Name: name,
      Path: path,
    })
    if (id) q.set('Id', id)
    return embyFetch<void>(`/emby/Library/VirtualFolders/Paths?${q.toString()}`, {
      method: 'DELETE',
    })
  },

  getServerConfig: () => embyFetch<ServerConfiguration>('/emby/System/Configuration'),

  updateServerConfig: (cfg: Partial<ServerConfiguration>) =>
    embyFetch<void>('/emby/System/Configuration', {
      method: 'POST',
      body: JSON.stringify(cfg),
    }),

  getDrives: () => embyFetch<FileSystemEntry[]>('/emby/Environment/Drives'),

  getDirectoryContents: (path: string, includeDirectories = true, includeFiles = false) => {
    const q = new URLSearchParams({
      path,
      includeDirectories: String(includeDirectories),
      includeFiles: String(includeFiles),
    })
    return embyFetch<FileSystemEntry[]>(
      `/emby/Environment/DirectoryContents?${q.toString()}`,
    )
  },

  getDevices: () => embyFetch<QueryResult<DeviceInfo>>('/emby/Devices'),

  deleteDevice: (deviceId: string) =>
    embyFetch<void>(`/emby/Devices?id=${encodeURIComponent(deviceId)}`, {
      method: 'DELETE',
    }),

  getApiKeys: () => embyFetch<QueryResult<ApiKeyInfo>>('/emby/Auth/Keys'),

  createApiKey: (appName: string) =>
    embyFetch<ApiKeyInfo>(`/emby/Auth/Keys?app=${encodeURIComponent(appName)}`, {
      method: 'POST',
      body: JSON.stringify({ App: appName, AppName: appName }),
    }),

  deleteApiKey: (key: string) =>
    embyFetch<void>(`/emby/Auth/Keys/${encodeURIComponent(key)}`, {
      method: 'DELETE',
    }),

  getPlugins: () => embyFetch<PluginInfo[]>('/emby/Plugins'),

  getPluginConfiguration: (pluginId: string) =>
    embyFetch<Record<string, unknown>>(
      `/emby/Plugins/${encodeURIComponent(pluginId)}/Configuration`,
    ),

  updatePluginConfiguration: (pluginId: string, config: Record<string, unknown>) =>
    embyFetch<void>(`/emby/Plugins/${encodeURIComponent(pluginId)}/Configuration`, {
      method: 'POST',
      body: JSON.stringify(config),
    }),

  getScheduledTasks: () => embyFetch<ScheduledTaskInfo[]>('/emby/ScheduledTasks'),

  runScheduledTask: (taskId: string) =>
    embyFetch<void>(`/emby/ScheduledTasks/Running/${encodeURIComponent(taskId)}`, {
      method: 'POST',
    }),

  stopScheduledTask: (taskId: string) =>
    embyFetch<void>(`/emby/ScheduledTasks/Running/${encodeURIComponent(taskId)}`, {
      method: 'DELETE',
    }),

  getServerLogs: async (): Promise<ServerLogFile[]> => {
    const res = await embyFetch<ServerLogFile[] | QueryResult<ServerLogFile>>(
      '/emby/System/Logs/Query',
    )
    if (Array.isArray(res)) return res
    if (res && Array.isArray(res.Items)) return res.Items
    return []
  },

  getServerLogContent: (name: string) =>
    embyFetch<string>(`/emby/System/Logs/${encodeURIComponent(name)}`, {
      headers: { Accept: 'text/plain, application/json' },
    }),

  // ==================== Media Metadata, Images & Rankings Admin APIs ====================

  updateItemMetadata: (itemId: string, payload: ItemMetadataUpdatePayload) =>
    embyFetch<void>(`/emby/Items/${encodeURIComponent(itemId)}`, {
      method: 'POST',
      body: JSON.stringify(payload),
    }),

  refreshItemMetadata: (
    itemId: string,
    replaceAllMetadata = false,
    replaceAllImages = false,
  ) => {
    const q = new URLSearchParams({
      Recursive: 'true',
      MetadataRefreshMode: replaceAllMetadata ? 'FullRefresh' : 'Default',
      ImageRefreshMode: replaceAllImages ? 'FullRefresh' : 'Default',
      ReplaceAllMetadata: String(replaceAllMetadata),
      ReplaceAllImages: String(replaceAllImages),
    })
    return embyFetch<void>(
      `/emby/Items/${encodeURIComponent(itemId)}/Refresh?${q.toString()}`,
      { method: 'POST' },
    )
  },

  getSeriesEpisodeGroups: (seriesId: string) =>
    embyFetch<SeriesEpisodeGroupsResponse>(
      `/emby/Items/${encodeURIComponent(seriesId)}/EpisodeGroups`,
    ),

  setSeriesEpisodeGroup: (seriesId: string, groupId: string, refreshChildren = true) =>
    embyFetch<SetSeriesEpisodeGroupResponse>(
      `/emby/Items/${encodeURIComponent(seriesId)}/EpisodeGroup`,
      {
        method: 'POST',
        body: JSON.stringify({ group_id: groupId, refresh_children: refreshChildren }),
      },
    ),

  getItemDeleteInfo: (itemId: string) =>
    embyFetch<{ Paths?: string[] }>(`/emby/Items/${encodeURIComponent(itemId)}/DeleteInfo`),

  deleteItem: (itemId: string) =>
    embyFetch<void>(`/emby/Items/${encodeURIComponent(itemId)}`, {
      method: 'DELETE',
    }),

  splitItemVersions: (itemId: string) =>
    embyFetch<void>(`/emby/Videos/${encodeURIComponent(itemId)}/AlternateSources`, {
      method: 'DELETE',
    }),

  mergeItemVersions: (itemIds: string[]) =>
    embyFetch<void>(
      `/emby/Videos/MergeVersions?Ids=${encodeURIComponent(itemIds.join(','))}`,
      { method: 'POST' },
    ),

  remoteSearch: (
    itemType: RemoteSearchItemType,
    query: {
      Name?: string
      Year?: number
      ProviderIds?: Record<string, string>
      ItemId?: string
      IndexNumber?: number
      ParentIndexNumber?: number
    },
  ) =>
    embyFetch<RemoteSearchResult[]>(
      `/emby/Items/RemoteSearch/${encodeURIComponent(itemType)}`,
      {
        method: 'POST',
        body: JSON.stringify({
          ItemId: query.ItemId || undefined,
          SearchInfo: {
            Name: query.Name || undefined,
            Year: query.Year || undefined,
            ProviderIds: query.ProviderIds || undefined,
            IndexNumber: query.IndexNumber,
            ParentIndexNumber: query.ParentIndexNumber,
          },
        }),
      },
    ),

  searchRemoteSubtitles: (itemId: string, language = 'chi') =>
    embyFetch<RemoteSubtitleInfo[]>(
      `/emby/Items/${encodeURIComponent(itemId)}/RemoteSearch/Subtitles/${encodeURIComponent(language)}`,
    ),

  downloadRemoteSubtitle: (itemId: string, subtitleId: string, mediaSourceId?: string) => {
    const qs = mediaSourceId ? `?MediaSourceId=${encodeURIComponent(mediaSourceId)}` : ''
    return embyFetch<void>(
      `/emby/Items/${encodeURIComponent(itemId)}/RemoteSearch/Subtitles/${encodeURIComponent(subtitleId)}${qs}`,
      {
        method: 'POST',
      },
    )
  },

  applyRemoteSearch: (
    itemId: string,
    result: RemoteSearchResult,
    replaceAllImages = true,
  ) => {
    const q = new URLSearchParams({
      ReplaceAllImages: String(replaceAllImages),
    })
    return embyFetch<void>(
      `/emby/Items/RemoteSearch/Apply/${encodeURIComponent(itemId)}?${q.toString()}`,
      {
        method: 'POST',
        body: JSON.stringify(result),
      },
    )
  },

  getItemImages: (itemId: string) =>
    embyFetch<ItemImageInfo[]>(`/emby/Items/${encodeURIComponent(itemId)}/Images`),

  getRemoteImages: (
    itemId: string,
    type?: 'Primary' | 'Backdrop' | 'Logo' | 'Thumb' | 'Banner' | 'Art' | 'Disc' | string,
  ) => {
    const q = new URLSearchParams()
    if (type) q.set('Type', type)
    const qs = q.toString()
    return embyFetch<RemoteImageResult>(
      `/emby/Items/${encodeURIComponent(itemId)}/RemoteImages${qs ? `?${qs}` : ''}`,
    )
  },

  downloadRemoteImage: (
    itemId: string,
    type: 'Primary' | 'Backdrop' | string,
    imageUrl: string,
  ) => {
    const q = new URLSearchParams({
      Type: type,
      ImageUrl: imageUrl,
    })
    return embyFetch<void>(
      `/emby/Items/${encodeURIComponent(itemId)}/RemoteImages/Download?${q.toString()}`,
      { method: 'POST' },
    )
  },

  uploadItemImage: (
    itemId: string,
    type: 'Primary' | 'Backdrop' | string,
    base64: string,
    contentType: string,
  ) => {
    const cleanBase64 = base64.replace(/^data:[^;]+;base64,/, '')
    return embyFetch<void>(
      `/emby/Items/${encodeURIComponent(itemId)}/Images/${encodeURIComponent(type)}`,
      {
        method: 'POST',
        headers: {
          'Content-Type': contentType || 'image/jpeg',
        },
        body: cleanBase64,
      },
    )
  },

  setItemImageByUrl: (
    itemId: string,
    type: 'Primary' | 'Backdrop' | string,
    url: string,
  ) =>
    embyFetch<void>(
      `/emby/Items/${encodeURIComponent(itemId)}/Images/${encodeURIComponent(type)}/0/Url`,
      {
        method: 'POST',
        body: JSON.stringify({ Url: url }),
      },
    ),

  deleteItemImage: (
    itemId: string,
    type: 'Primary' | 'Backdrop' | string,
    index = 0,
  ) =>
    embyFetch<void>(
      `/emby/Items/${encodeURIComponent(itemId)}/Images/${encodeURIComponent(type)}/${index}`,
      { method: 'DELETE' },
    ),

  getRankings: () => embyFetch<RankingsSummary>('/emby/System/Rankings'),

  getRankingsSummary: () => embyFetch<RankingsSummary>('/emby/System/Rankings'),

  refreshRankings: () =>
    embyFetch<RankingsRefreshResult>('/emby/System/Rankings/Refresh', {
      method: 'POST',
    }),

  getScanProgress: () => embyFetch<ScanProgressSnapshot>('/api/admin/scanner/progress'),

  pauseScan: () =>
    embyFetch<void>('/api/admin/scanner/pause', {
      method: 'POST',
    }),

  resumeScan: () =>
    embyFetch<void>('/api/admin/scanner/resume', {
      method: 'POST',
    }),

  cancelScan: () =>
    embyFetch<void>('/api/admin/scanner/cancel', {
      method: 'POST',
    }),

  lockItemFields: (itemId: string, fields: string[], lockData: boolean) =>
    embyFetch<{ item_id?: string; locked_fields?: string[]; lock_data?: boolean }>(
      `/api/admin/governance/items/${encodeURIComponent(itemId)}/lock`,
      {
        method: 'POST',
        body: JSON.stringify({
          LockedFields: fields,
          fields,
          LockData: lockData,
          lock_data: lockData,
        }),
      },
    ),

  writeItemNfo: (itemId: string) =>
    embyFetch<{
      ItemId?: string
      NfoPath?: string
      RootTag?: string
      BytesSize?: number
      item_id?: string
      path?: string
      written?: boolean
    }>(`/api/admin/governance/items/${encodeURIComponent(itemId)}/nfo`, {
      method: 'POST',
    }),

  // ==================== First-Run Setup Wizard APIs ====================

  getSetupStatus: () => embyFetch<SetupStatus>('/api/setup/status', {}, false),

  setupAdmin: (req: SetupAdminRequest) => {
    const auth = getStoredAuth()
    const headers: Record<string, string> = {}
    if (auth?.accessToken) {
      headers['Authorization'] = buildEmbyAuthHeader(auth.accessToken)
    }
    return embyFetch<AuthenticationResult>(
      '/api/setup/admin',
      {
        method: 'POST',
        headers,
        body: JSON.stringify(req),
      },
      false,
    )
  },

  completeSetup: (req: SetupCompleteRequest) =>
    embyFetch<{ completed: boolean }>(
      '/api/setup/complete',
      {
        method: 'POST',
        body: JSON.stringify(req),
      },
      true,
    ),

  // ==================== v0.8.0 Emby Parity APIs ====================

  hideFromResume: (userId: string, itemId: string, hide = true) =>
    embyFetch<UserItemDataDto>(
      `/emby/Users/${encodeURIComponent(userId)}/Items/${encodeURIComponent(itemId)}/HideFromResume?Hide=${hide}`,
      { method: 'POST' },
    ),

  uploadSubtitle: (
    itemId: string,
    payload: { Language: string; Format: string; IsForced?: boolean; Data: string },
    mediaSourceId?: string,
  ) => {
    const qs = mediaSourceId ? `?MediaSourceId=${encodeURIComponent(mediaSourceId)}` : ''
    return embyFetch<void>(`/emby/Videos/${encodeURIComponent(itemId)}/Subtitles${qs}`, {
      method: 'POST',
      body: JSON.stringify(payload),
    })
  },

  deleteSubtitle: (itemId: string, index: number, mediaSourceId?: string) => {
    const qs = mediaSourceId ? `?MediaSourceId=${encodeURIComponent(mediaSourceId)}` : ''
    return embyFetch<void>(`/emby/Videos/${encodeURIComponent(itemId)}/Subtitles/${index}${qs}`, {
      method: 'DELETE',
    })
  },

  sendSessionPlaystateCommand: (
    sessionId: string,
    command: 'Pause' | 'Unpause' | 'PlayPause' | 'Stop' | string,
  ) =>
    embyFetch<void>(
      `/emby/Sessions/${encodeURIComponent(sessionId)}/Playing/${encodeURIComponent(command)}`,
      { method: 'POST' },
    ),

  sendSessionMessage: (
    sessionId: string,
    payload: { Header: string; Text: string; TimeoutMs?: number },
  ) =>
    embyFetch<void>(`/emby/Sessions/${encodeURIComponent(sessionId)}/Message`, {
      method: 'POST',
      body: JSON.stringify({
        Header: payload.Header,
        Text: payload.Text,
        TimeoutMs: payload.TimeoutMs ?? 5000,
      }),
    }),

  updateTaskTriggers: (taskId: string, triggers: TaskTriggerInfo[]) =>
    embyFetch<void>(`/emby/ScheduledTasks/${encodeURIComponent(taskId)}/Triggers`, {
      method: 'POST',
      body: JSON.stringify(triggers),
    }),

  getLiveTvInfo: () => embyFetch<LiveTvInfo>('/emby/LiveTv/Info'),

  getLiveTvChannels: (limit = 100) =>
    embyFetch<QueryResult<LiveTvChannelInfo>>(`/emby/LiveTv/Channels?Limit=${limit}`),

  getTunerHosts: () => embyFetch<LiveTvTunerHostInfo[]>('/emby/LiveTv/TunerHosts'),

  addTunerHost: (host: LiveTvTunerHostInfo) =>
    embyFetch<LiveTvTunerHostInfo>('/emby/LiveTv/TunerHosts', {
      method: 'POST',
      body: JSON.stringify(host),
    }),

  deleteTunerHost: (id: string) =>
    embyFetch<void>(`/emby/LiveTv/TunerHosts?id=${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  refreshTunerHost: (id: string) =>
    embyFetch<LiveTvTunerHostInfo>(`/emby/LiveTv/TunerHosts/${encodeURIComponent(id)}/Refresh`, {
      method: 'POST',
    }),

  getListingProviders: () =>
    embyFetch<LiveTvListingProviderInfo[]>('/emby/LiveTv/ListingProviders'),

  addListingProvider: (provider: LiveTvListingProviderInfo) =>
    embyFetch<LiveTvListingProviderInfo>('/emby/LiveTv/ListingProviders', {
      method: 'POST',
      body: JSON.stringify(provider),
    }),

  deleteListingProvider: (id: string) =>
    embyFetch<void>(`/emby/LiveTv/ListingProviders?id=${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  // ==================== v0.9.0 Backup & Extras APIs ====================

  getLocalTrailers: (userId: string, itemId: string) =>
    embyFetch<BaseItemDto[]>(
      `/emby/Users/${encodeURIComponent(userId)}/Items/${encodeURIComponent(itemId)}/LocalTrailers`,
    ),

  getSpecialFeatures: (userId: string, itemId: string) =>
    embyFetch<BaseItemDto[]>(
      `/emby/Users/${encodeURIComponent(userId)}/Items/${encodeURIComponent(itemId)}/SpecialFeatures`,
    ),

  getBackupInfo: () => embyFetch<BackupInfoResponse>('/emby/BackupRestore/BackupInfo'),

  createBackup: () =>
    embyFetch<BackupFileInfo>('/emby/BackupRestore/Backup', {
      method: 'POST',
    }),

  restoreBackup: (name: string) =>
    embyFetch<BackupRestoreResult>('/emby/BackupRestore/Restore', {
      method: 'POST',
      body: JSON.stringify({ Name: name }),
    }),

  getBackupDownloadUrl: (name: string) =>
    `/emby/BackupRestore/Backups/${encodeURIComponent(name)}/Download`,

  downloadBackup: async (name: string): Promise<Blob> => {
    const path = `/emby/BackupRestore/Backups/${encodeURIComponent(name)}/Download`
    if (isDemoMode()) {
      const demo = await loadDemoServer()
      return demo.demoFetch<Blob>(path, { method: 'GET' }, true)
    }
    const auth = getStoredAuth()
    const token = auth?.accessToken
    if (!token) {
      throw new ApiError(401, translateForLocale(getActiveLocale(), 'api.error.notAuthenticated'))
    }
    const res = await fetch(path, {
      method: 'GET',
      headers: {
        Authorization: buildEmbyAuthHeader(token),
        'Accept-Language': getActiveLocale(),
      },
    })
    if (res.status === 401) {
      const latestToken = getStoredAuth()?.accessToken
      if (!latestToken || latestToken === token) {
        clearAuth()
        window.dispatchEvent(new CustomEvent('ambra:unauthorized'))
      }
      throw new ApiError(401, translateForLocale(getActiveLocale(), 'api.error.sessionExpired'))
    }
    if (!res.ok) {
      const text = await res.text().catch(() => '')
      throw new ApiError(
        res.status,
        text ||
          translateForLocale(getActiveLocale(), 'api.error.requestFailedStatus', {
            status: res.status,
          }),
      )
    }
    return await res.blob()
  },

  deleteBackup: (name: string) =>
    embyFetch<void>(`/emby/BackupRestore/Backups/${encodeURIComponent(name)}`, {
      method: 'DELETE',
    }),

  // ==================== v0.9.1 Theme Songs, ForgotPassword & Live TV Stream ====================

  getThemeSongs: (itemId: string, inheritFromParent = true) =>
    embyFetch<QueryResult<BaseItemDto>>(
      `/emby/Items/${encodeURIComponent(itemId)}/ThemeSongs?InheritFromParent=${inheritFromParent}`,
    ),

  forgotPassword: (enteredUsername: string) =>
    embyFetch<{ Action?: string; PinFile?: string; PinExpirationDate?: string }>(
      '/emby/Users/ForgotPassword',
      {
        method: 'POST',
        body: JSON.stringify({ EnteredUsername: enteredUsername }),
      },
      false,
    ),

  forgotPasswordPin: (pin: string) =>
    embyFetch<{ Success: boolean; UsersReset?: string[] }>(
      '/emby/Users/ForgotPassword/Pin',
      {
        method: 'POST',
        body: JSON.stringify({ Pin: pin }),
      },
      false,
    ),

  getLiveTvPrograms: (
    channelIds?: string[],
    limit = 100,
    options?: { minEndDate?: string; maxStartDate?: string },
  ) => {
    type LiveTvProgramList = QueryResult<{
      Id: string
      ChannelId: string
      Name: string
      Overview?: string
      StartDate?: string
      EndDate?: string
    }>
    if (channelIds && channelIds.length > 50) {
      const payload: {
        ChannelIds: string[]
        Limit: number
        MinEndDate?: string
        MaxStartDate?: string
      } = {
        ChannelIds: channelIds,
        Limit: limit,
      }
      if (options?.minEndDate) {
        payload.MinEndDate = options.minEndDate
      }
      if (options?.maxStartDate) {
        payload.MaxStartDate = options.maxStartDate
      }
      return embyFetch<LiveTvProgramList>('/emby/LiveTv/Programs', {
        method: 'POST',
        body: JSON.stringify(payload),
      })
    }
    const q = new URLSearchParams({ Limit: String(limit) })
    if (channelIds && channelIds.length > 0) {
      q.set('ChannelIds', channelIds.join(','))
    }
    if (options?.minEndDate) {
      q.set('MinEndDate', options.minEndDate)
    }
    if (options?.maxStartDate) {
      q.set('MaxStartDate', options.maxStartDate)
    }
    return embyFetch<LiveTvProgramList>(`/emby/LiveTv/Programs?${q.toString()}`)
  },

  // ==================== v0.9.2 DVR, Webhooks, Parental & InstantMix APIs ====================

  getLiveTvTimers: () => embyFetch<QueryResult<LiveTvTimerInfo>>('/emby/LiveTv/Timers'),

  createLiveTvTimer: (timer: {
    ChannelId: string
    ChannelName?: string
    ProgramId?: string
    Name: string
    Overview?: string
    StartDate: string
    EndDate: string
    PrePaddingSeconds?: number
    PostPaddingSeconds?: number
  }) =>
    embyFetch<LiveTvTimerInfo>('/emby/LiveTv/Timers', {
      method: 'POST',
      body: JSON.stringify(timer),
    }),

  deleteLiveTvTimer: (id: string) =>
    embyFetch<void>(`/emby/LiveTv/Timers/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  getSeriesTimers: () =>
    embyFetch<QueryResult<LiveTvSeriesTimerInfo>>('/emby/LiveTv/SeriesTimers'),

  createSeriesTimer: (timer: LiveTvSeriesTimerInfo) =>
    embyFetch<LiveTvSeriesTimerInfo>('/emby/LiveTv/SeriesTimers', {
      method: 'POST',
      body: JSON.stringify(timer),
    }),

  deleteSeriesTimer: (id: string) =>
    embyFetch<void>(`/emby/LiveTv/SeriesTimers/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  getChannelMappings: async (providerId = ''): Promise<ChannelMappingOptionsResponse> => {
    const q = new URLSearchParams()
    if (providerId) q.set('providerId', providerId)
    const qs = q.toString()
    const raw = await embyFetch<{
      TunerChannels?: Array<{
        Id: string
        Name: string
        Number?: string
        ProviderChannelId?: string
      }>
      ProviderChannels?: NameIdPair[]
      Mappings?: Array<
        | LiveTvChannelMapping
        | {
            Name?: string
            Value?: string
            TunerChannelId?: string
            ProviderChannelId?: string
          }
      >
      ProviderId?: string
      ProviderName?: string
    }>(`/emby/LiveTv/ChannelMappingOptions${qs ? `?${qs}` : ''}`)

    const tunerChannels = raw?.TunerChannels || []
    const providerChannels = raw?.ProviderChannels || []
    const tunerNameById = new Map<string, string | undefined>()
    for (const c of tunerChannels) {
      if (c.Id) tunerNameById.set(c.Id, c.Name)
    }
    const providerNameById = new Map<string, string | undefined>()
    for (const c of providerChannels) {
      if (c.Id) providerNameById.set(c.Id, c.Name)
    }
    const resolvedProviderId = providerId || raw?.ProviderId
    const normalizedMappings: LiveTvChannelMapping[] = (raw?.Mappings || []).map((m) => {
      const tunerId =
        ('TunerChannelId' in m && m.TunerChannelId) ||
        ('Name' in m && m.Name) ||
        ''
      const provId =
        ('ProviderChannelId' in m && m.ProviderChannelId) ||
        ('Value' in m && m.Value) ||
        ''
      return {
        ProviderId: resolvedProviderId || raw?.ProviderName,
        TunerChannelId: tunerId,
        ProviderChannelId: provId,
        TunerChannelName: tunerNameById.get(tunerId),
        ProviderChannelName: providerNameById.get(provId),
      }
    })
    return {
      TunerChannels: tunerChannels,
      ProviderChannels: providerChannels,
      Mappings: normalizedMappings,
      ProviderId: raw?.ProviderId,
      ProviderName: raw?.ProviderName,
    }
  },

  setChannelMapping: (mapping: LiveTvChannelMapping) =>
    embyFetch<{ TunerChannelId: string; ProviderChannelId: string }>(
      '/emby/LiveTv/ChannelMappings',
      {
        method: 'POST',
        body: JSON.stringify({
          ProviderId: mapping.ProviderId || '',
          TunerChannelId: mapping.TunerChannelId,
          ProviderChannelId: mapping.ProviderChannelId,
        }),
      },
    ),

  getLiveTvRecordings: () =>
    embyFetch<QueryResult<LiveTvRecordingInfo>>('/emby/LiveTv/Recordings'),

  deleteLiveTvRecording: (id: string) =>
    embyFetch<void>(`/emby/LiveTv/Recordings/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  getWebhooks: () => embyFetch<WebhookInfo[]>('/emby/Webhooks'),

  saveWebhook: (
    webhook: Partial<WebhookInfo> & {
      Name: string
      Url: string
      Events: string[]
      ClearSecret?: boolean
    },
  ) =>
    embyFetch<WebhookInfo>('/emby/Webhooks', {
      method: 'POST',
      body: JSON.stringify(webhook),
    }),

  deleteWebhook: (id: string) =>
    embyFetch<void>(`/emby/Webhooks/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  testWebhook: (payload: { Id?: string; Url?: string; Secret?: string; Name?: string }) =>
    embyFetch<WebhookTestResult>('/emby/Webhooks/Test', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),

  getParentalRatings: () => embyFetch<ParentalRatingOption[]>('/emby/Localization/ParentalRatings'),

  getInstantMix: (itemId: string, userId: string, limit = 50) =>
    embyFetch<QueryResult<BaseItemDto>>(
      `/emby/Items/${encodeURIComponent(itemId)}/InstantMix?UserId=${encodeURIComponent(userId)}&Limit=${limit}`,
    ),

  // ==================== v0.9.3 Notifications & QuickConnect APIs ====================

  getNotifications: (userId: string, startIndex = 0, limit = 20) =>
    embyFetch<NotificationResult>(
      `/emby/Notifications/${encodeURIComponent(userId)}?StartIndex=${startIndex}&Limit=${limit}`,
    ),

  getNotificationsSummary: (userId: string) =>
    embyFetch<NotificationsSummary>(
      `/emby/Notifications/${encodeURIComponent(userId)}/Summary`,
    ),

  markNotificationsRead: (userId: string, ids?: string[]) => {
    const qs = ids && ids.length > 0 ? `?Ids=${encodeURIComponent(ids.join(','))}` : ''
    return embyFetch<void>(`/emby/Notifications/${encodeURIComponent(userId)}/Read${qs}`, {
      method: 'POST',
      body: JSON.stringify({ Ids: ids ?? [] }),
    })
  },

  sendAdminNotification: (payload: {
    Name: string
    Description?: string
    Url?: string
    Level?: 'Normal' | 'Warning' | 'Error'
    UserId?: string
    AdminOnly?: boolean
  }) =>
    embyFetch<NotificationItem>('/emby/Notifications/Admin', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),

  getQuickConnectEnabled: () => embyFetch<boolean>('/emby/QuickConnect/Enabled', {}, false),

  quickConnectInitiate: (signal?: AbortSignal) =>
    embyFetch<QuickConnectResult>(
      '/emby/QuickConnect/Initiate',
      { method: 'POST', signal },
      false,
    ),

  quickConnectConnect: (secret: string, signal?: AbortSignal) =>
    embyFetch<QuickConnectResult>(
      `/emby/QuickConnect/Connect?secret=${encodeURIComponent(secret)}`,
      { signal },
      false,
    ),

  quickConnectAuthorize: (code: string) =>
    embyFetch<boolean>(
      `/emby/QuickConnect/Authorize?code=${encodeURIComponent(code)}`,
      {
        method: 'POST',
        body: JSON.stringify({ Code: code }),
      },
      true,
    ),

  authenticateWithQuickConnect: (secret: string) =>
    embyFetch<AuthenticationResult>(
      '/emby/Users/AuthenticateWithQuickConnect',
      {
        method: 'POST',
        body: JSON.stringify({ Secret: secret }),
      },
      false,
    ),

  getBifUrl: (
    itemId: string,
    width = 320,
    mediaSourceId?: string,
    options?: { includeTokenQuery?: boolean },
  ) => getBifUrl(itemId, width, mediaSourceId, options),

  getThumbnailSet: (itemId: string, width = 320, mediaSourceId?: string) => {
    const q = new URLSearchParams({ Width: String(width) })
    if (mediaSourceId) q.set('MediaSourceId', mediaSourceId)
    return embyFetch<ThumbnailSetResponse>(
      `/emby/Items/${encodeURIComponent(itemId)}/ThumbnailSet?${q.toString()}`,
    )
  },

  // ==================== Update Checker APIs ====================

  getUpdateInfo: () => embyFetch<UpdateInfo>('/emby/System/UpdateInfo'),

  checkForUpdate: (force = false) =>
    embyFetch<UpdateInfo>(`/emby/System/CheckUpdate${force ? '?force=true' : ''}`, {
      method: 'POST',
      body: JSON.stringify({ Force: force }),
    }),

  updateUpdatePreferences: (body: {
    AutoCheckEnabled?: boolean
    IgnoredVersion?: string
    UpdateCheckUrl?: string
  }) =>
    embyFetch<UpdateInfo>('/emby/System/UpdatePreferences', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  // ==================== Playback Reports APIs ====================

  getPlaybackReport: (days = 30) =>
    embyFetch<PlaybackReport>(`/api/admin/reports/playback?days=${encodeURIComponent(String(days))}`),

  // ==================== 2FA (TOTP) APIs ====================

  get2FAStatus: (userId: string) =>
    embyFetch<TotpStatus>(`/emby/Users/${encodeURIComponent(userId)}/2FA/Status`),

  setup2FA: (userId: string) =>
    embyFetch<TotpSetupResponse>(`/emby/Users/${encodeURIComponent(userId)}/2FA/Setup`, {
      method: 'POST',
    }),

  verify2FA: (userId: string, code: string) =>
    embyFetch<TotpVerifyResponse>(`/emby/Users/${encodeURIComponent(userId)}/2FA/Verify`, {
      method: 'POST',
      body: JSON.stringify({ Code: code.trim() }),
    }),

  disable2FA: (userId: string, currentPw?: string) =>
    embyFetch<void>(`/emby/Users/${encodeURIComponent(userId)}/2FA/Disable`, {
      method: 'POST',
      body: JSON.stringify(currentPw ? { CurrentPw: currentPw } : {}),
    }),

  // ==================== User Invites APIs ====================

  getInvites: () => embyFetch<UserInvite[]>('/api/admin/invites'),

  createInvite: (body: {
    ExpiresInHours?: number
    MaxUses?: number
    Label?: string
    Note?: string
    IsAdministrator?: boolean
  }) =>
    embyFetch<UserInvite>('/api/admin/invites', {
      method: 'POST',
      body: JSON.stringify({
        ...body,
        Label: body.Label ?? body.Note,
      }),
    }),

  deleteInvite: (code: string) =>
    embyFetch<void>(`/api/admin/invites/${encodeURIComponent(code)}`, {
      method: 'DELETE',
    }),

  previewInvite: (code: string) =>
    embyFetch<InvitePreview>(`/api/invites/${encodeURIComponent(code)}`, {}, false),

  registerWithInvite: (code: string, username: string, password: string) =>
    embyFetch<UserDto>(
      `/api/invites/${encodeURIComponent(code)}/Register`,
      {
        method: 'POST',
        body: JSON.stringify({ Username: username, Password: password }),
      },
      false,
    ),

  // ==================== OIDC / SSO APIs ====================

  getOidcPublicStatus: () =>
    embyFetch<OidcPublicStatus>('/api/auth/oidc/status', {}, false),

  getOidcConfig: () => embyFetch<OidcConfig>('/api/admin/auth/oidc'),

  updateOidcConfig: (body: Partial<OidcConfig>) =>
    embyFetch<OidcConfig>('/api/admin/auth/oidc', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  exchangeOidcCode: (code: string) =>
    embyFetch<AuthenticationResult>(
      '/api/auth/oidc/exchange',
      {
        method: 'POST',
        body: JSON.stringify({ Code: code }),
      },
      false,
    ),

  // ==================== Watch Together (Parties) APIs ====================

  listParties: () => embyFetch<Party[]>('/emby/Parties'),

  getCurrentPartyInfo: () => embyFetch<PartyInfoResponse>('/emby/Parties/Info'),

  getParty: (partyId: string) =>
    embyFetch<Party>(`/emby/Parties/${encodeURIComponent(partyId)}`),

  createParty: (body: {
    Name?: string
    ItemId?: string
    PositionTicks?: number
    IsPaused?: boolean
    IsPublic?: boolean
    InviteCode?: string
  }) =>
    embyFetch<Party>('/emby/Parties', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  joinParty: (partyId: string, inviteCode?: string) =>
    embyFetch<Party>(`/emby/Parties/${encodeURIComponent(partyId)}/Join`, {
      method: 'POST',
      body: JSON.stringify(inviteCode ? { InviteCode: inviteCode } : {}),
    }),

  leaveParty: (partyId?: string) =>
    embyFetch<void>(
      partyId ? `/emby/Parties/${encodeURIComponent(partyId)}/Leave` : '/emby/Parties/Leave',
      {
        method: 'POST',
        body: JSON.stringify({}),
      },
    ),

  deleteParty: (partyId: string) =>
    embyFetch<void>(`/emby/Parties/${encodeURIComponent(partyId)}`, {
      method: 'DELETE',
    }),

  getPartyMessages: (partyId?: string, startIndex = 0, limit = 100) => {
    const q = new URLSearchParams({
      StartIndex: String(startIndex),
      Limit: String(limit),
    })
    if (partyId) q.set('PartyId', partyId)
    return embyFetch<QueryResult<PartyMessage>>(`/emby/Parties/Messages?${q.toString()}`)
  },

  postPartyMessage: (text: string, partyId?: string): Promise<PartyMessage | void> =>
    embyFetch<PartyMessage | void>('/emby/Parties/Messages', {
      method: 'POST',
      body: JSON.stringify({
        Text: text,
        ...(partyId ? { PartyId: partyId } : {}),
      }),
    }),

  updatePartyState: (
    partyId: string,
    state: {
      ItemId?: string
      PositionTicks?: number
      IsPaused?: boolean
      PlaybackRate?: number
    },
  ) =>
    embyFetch<Party>(`/emby/Parties/${encodeURIComponent(partyId)}/State`, {
      method: 'POST',
      body: JSON.stringify(state),
    }),

  // ==================== Offline Sync Jobs APIs ====================

  getSyncJobs: () => embyFetch<QueryResult<SyncJob>>('/emby/Sync/Jobs'),

  getSyncJobItems: (jobId?: string) => {
    const qs = jobId ? `?JobId=${encodeURIComponent(jobId)}` : ''
    return embyFetch<QueryResult<SyncJobItem>>(`/emby/Sync/JobItems${qs}`)
  },

  createSyncJob: (body: {
    ItemIds: string[]
    Quality?: string
    Bitrate?: number
    Name?: string
    TargetId?: string
    Profile?: string
  }) =>
    embyFetch<SyncJobCreationResult>('/emby/Sync/Jobs', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  deleteSyncJob: (jobId: string) =>
    embyFetch<void>(`/emby/Sync/Jobs/${encodeURIComponent(jobId)}`, {
      method: 'DELETE',
    }),

  getSyncJobItemFileUrl: (jobItemId: string) =>
    resolveApiUrl(`/emby/Sync/JobItems/${encodeURIComponent(jobItemId)}/File`),

  // ==================== Watchlist APIs ====================

  getWatchlist: (startIndex = 0, limit = 100) =>
    embyFetch<QueryResult<BaseItemDto>>(
      `/api/watchlist?StartIndex=${startIndex}&Limit=${limit}`,
    ),

  addToWatchlist: (itemId: string) =>
    embyFetch<{ InWatchlist?: boolean; ItemId?: string }>(
      `/api/watchlist/${encodeURIComponent(itemId)}`,
      { method: 'POST' },
    ),

  removeFromWatchlist: (itemId: string) =>
    embyFetch<void>(`/api/watchlist/${encodeURIComponent(itemId)}`, {
      method: 'DELETE',
    }),

  // ==================== Recommendations & ThemeVideos APIs ====================

  getMovieRecommendations: (userId?: string, categoryLimit = 4, itemLimit = 8) => {
    const q = new URLSearchParams({
      CategoryLimit: String(categoryLimit),
      ItemLimit: String(itemLimit),
      Fields: 'PrimaryImageAspectRatio,Overview,Genres,CommunityRating,ProductionYear,UserData',
    })
    if (userId) q.set('UserId', userId)
    return embyFetch<RecommendationCategory[]>(`/emby/Movies/Recommendations?${q.toString()}`)
  },

  getThemeVideos: (itemId: string, userId?: string) => {
    const qs = userId ? `?UserId=${encodeURIComponent(userId)}` : ''
    return embyFetch<ThemeMediaResult>(
      `/emby/Items/${encodeURIComponent(itemId)}/ThemeVideos${qs}`,
    )
  },

  getLiveTvChannelCatchupUrl: (channelId: string, start: string | Date, end: string | Date) =>
    getLiveTvChannelCatchupUrl(channelId, start, end),

  // ==================== Cloud Mounts (WebDAV / Alist / OpenList) APIs ====================

  getCloudMounts: async (): Promise<CloudMountConfig[]> => {
    const res = await embyFetch<{ mounts?: CloudMountConfig[] }>('/api/admin/cloud-mounts')
    return res?.mounts ?? []
  },

  saveCloudMount: (payload: CloudMountUpsertPayload) =>
    embyFetch<CloudMountConfig>('/api/admin/cloud-mounts', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),

  deleteCloudMount: (id: string) =>
    embyFetch<void>(`/api/admin/cloud-mounts/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  syncCloudMount: (id: string) =>
    embyFetch<CloudMountSyncResult>(`/api/admin/cloud-mounts/${encodeURIComponent(id)}/sync`, {
      method: 'POST',
    }),

  browseCloudMount: async (req: CloudMountBrowseRequest): Promise<CloudMountBrowseEntry[]> => {
    const res = await embyFetch<{ entries?: CloudMountBrowseEntry[] }>(
      '/api/admin/cloud-mounts/browse',
      {
        method: 'POST',
        body: JSON.stringify(req),
      },
    )
    return res?.entries ?? []
  },

  // ==================== Smart Playlists APIs ====================

  getSmartPlaylists: async (): Promise<SmartPlaylist[]> => {
    const res = await embyFetch<QueryResult<SmartPlaylist>>('/api/smart-playlists')
    return res?.Items ?? []
  },

  saveSmartPlaylist: (payload: SmartPlaylistUpsertPayload) =>
    embyFetch<SmartPlaylist>('/api/smart-playlists', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),

  deleteSmartPlaylist: (id: string) =>
    embyFetch<void>(`/api/smart-playlists/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  getSmartPlaylistItems: (id: string) =>
    embyFetch<QueryResult<BaseItemDto>>(`/api/smart-playlists/${encodeURIComponent(id)}/items`),

  // ==================== Photo Shares APIs ====================

  getPhotoShares: async (): Promise<PhotoShare[]> => {
    const res = await embyFetch<QueryResult<PhotoShare>>('/api/photo-shares')
    return res?.Items ?? []
  },

  createPhotoShare: (payload: PhotoShareCreatePayload) =>
    embyFetch<PhotoShare>('/api/photo-shares', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),

  deletePhotoShare: (token: string) =>
    embyFetch<void>(`/api/photo-shares/${encodeURIComponent(token)}`, {
      method: 'DELETE',
    }),

  getPublicPhotoShare: (token: string, password?: string) => {
    const headers: Record<string, string> = {}
    if (password) headers['X-Share-Password'] = password
    return embyFetch<PublicPhotoShareResponse>(
      `/api/share/${encodeURIComponent(token)}`,
      { headers },
      false,
    )
  },

  // ==================== Media Requests, Discovery & Missing ====================

  getMediaRequests: (params?: {
    status?: string
    mine?: boolean
    limit?: number
    offset?: number
  }) => {
    const q = new URLSearchParams()
    if (params?.status) q.set('status', params.status)
    if (params?.mine) q.set('mine', 'true')
    if (params?.limit) q.set('limit', String(params.limit))
    if (params?.offset) q.set('offset', String(params.offset))
    const qs = q.toString()
    return embyFetch<MediaRequestListResponse>(`/emby/Requests${qs ? `?${qs}` : ''}`)
  },

  createMediaRequest: (payload: MediaRequestCreatePayload) =>
    embyFetch<{ request: MediaRequest }>('/emby/Requests', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),

  deleteMediaRequest: (id: string) =>
    embyFetch<void>(`/emby/Requests/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  approveMediaRequest: (id: string) =>
    embyFetch<{ request: MediaRequest }>(`/emby/Requests/${encodeURIComponent(id)}/Approve`, {
      method: 'POST',
    }),

  declineMediaRequest: (id: string, reason?: string) =>
    embyFetch<{ request: MediaRequest }>(`/emby/Requests/${encodeURIComponent(id)}/Decline`, {
      method: 'POST',
      body: JSON.stringify({ reason: reason ?? '' }),
    }),

  markMediaRequestAvailable: (id: string, itemId?: string) =>
    embyFetch<{ request: MediaRequest }>(`/emby/Requests/${encodeURIComponent(id)}/Available`, {
      method: 'POST',
      body: JSON.stringify({ item_id: itemId ?? '' }),
    }),

  syncAvailableMediaRequests: () =>
    embyFetch<{ updated: number }>('/emby/Requests/SyncAvailable', {
      method: 'POST',
    }),

  testArrConnection: (target: 'sonarr' | 'radarr' | 'qbittorrent') =>
    embyFetch<{ ok: boolean; version?: string; error?: string }>('/emby/Requests/Arr/Test', {
      method: 'POST',
      body: JSON.stringify({ target }),
    }),

  discoverMedia: (params?: { source?: string; q?: string; media_type?: string }) => {
    const q = new URLSearchParams()
    if (params?.source) q.set('source', params.source)
    if (params?.q) q.set('q', params.q)
    if (params?.media_type) q.set('media_type', params.media_type)
    const qs = q.toString()
    return embyFetch<DiscoverResponse>(`/emby/Discover${qs ? `?${qs}` : ''}`)
  },

  getMissingEpisodes: (params?: {
    userId?: string
    seriesId?: string
    parentId?: string
    startIndex?: number
    limit?: number
  }) => {
    const q = new URLSearchParams()
    if (params?.userId) q.set('UserId', params.userId)
    if (params?.seriesId) q.set('SeriesId', params.seriesId)
    if (params?.parentId) q.set('ParentId', params.parentId)
    if (params?.startIndex !== undefined) q.set('StartIndex', String(params.startIndex))
    if (params?.limit !== undefined) q.set('Limit', String(params.limit))
    const qs = q.toString()
    return embyFetch<QueryResult<BaseItemDto>>(`/emby/Shows/Missing${qs ? `?${qs}` : ''}`)
  },

  getCollectionMissing: (collectionId: string, userId?: string) => {
    const qs = userId ? `?UserId=${encodeURIComponent(userId)}` : ''
    return embyFetch<QueryResult<BaseItemDto>>(
      `/emby/Collections/${encodeURIComponent(collectionId)}/Missing${qs}`,
    )
  },

  // ==================== Remote Plugin Marketplace ====================

  getMarketplaceRepositories: async (): Promise<MarketplaceRepository[]> => {
    const res = await embyFetch<{ repositories?: MarketplaceRepository[] }>(
      '/emby/Plugins/Marketplace/Repositories',
    )
    return res?.repositories ?? []
  },

  addMarketplaceRepository: (name: string, url: string, publicKeys?: string[]) =>
    embyFetch<{ repository: MarketplaceRepository }>('/emby/Plugins/Marketplace/Repositories', {
      method: 'POST',
      body: JSON.stringify(
        publicKeys && publicKeys.length > 0 ? { name, url, public_keys: publicKeys } : { name, url },
      ),
    }),

  deleteMarketplaceRepository: (id: string) =>
    embyFetch<void>(`/emby/Plugins/Marketplace/Repositories/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  getMarketplaceCatalog: () =>
    embyFetch<MarketplaceCatalogResponse>('/emby/Plugins/Marketplace/Catalog'),

  installMarketplacePlugin: (payload: {
    plugin_id: string
    repository_id?: string
    accept_permissions: boolean
  }) =>
    embyFetch<{ status: string; plugin: MarketplaceCatalogPlugin }>(
      '/emby/Plugins/Marketplace/Install',
      {
        method: 'POST',
        body: JSON.stringify(payload),
      },
    ),

  // ==================== DLNA PlayTo Casting ====================

  getCastDevices: async (): Promise<CastDevice[]> => {
    const res = await embyFetch<{ devices?: CastDevice[] }>('/emby/Cast/Devices')
    return res?.devices ?? []
  },

  discoverCastDevices: async (): Promise<CastDevice[]> => {
    const res = await embyFetch<{ devices?: CastDevice[] }>('/emby/Cast/Discover', {
      method: 'POST',
    })
    return res?.devices ?? []
  },

  addManualCastDevice: (descriptionUrl: string) =>
    embyFetch<{ device: CastDevice }>('/emby/Cast/Devices/Manual', {
      method: 'POST',
      body: JSON.stringify({ description_url: descriptionUrl }),
    }),

  deleteCastDevice: (id: string) =>
    embyFetch<void>(`/emby/Cast/Devices/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  castPlayItem: (deviceId: string, itemId: string, startPositionTicks = 0) =>
    embyFetch<{ status: string; device_id: string; item_id: string }>('/emby/Cast/Play', {
      method: 'POST',
      body: JSON.stringify({
        device_id: deviceId,
        item_id: itemId,
        start_position_ticks: Math.max(0, Math.floor(startPositionTicks)),
      }),
    }),

  castControl: (payload: {
    device_id: string
    command: 'play' | 'pause' | 'stop' | 'seek' | 'volume'
    position_seconds?: number
    volume?: number
  }) =>
    embyFetch<{ status: string }>('/emby/Cast/Control', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),

  getCastDeviceStatus: (deviceId: string) =>
    embyFetch<CastPlaybackStatus>(`/emby/Cast/Devices/${encodeURIComponent(deviceId)}/Status`),

  // ==================== Books / Comics / PDF Reader ====================

  getBookManifest: (bookId: string) =>
    embyFetch<BookManifest>(`/emby/Books/${encodeURIComponent(bookId)}/Manifest`),

  getBookEpubPage: (bookId: string, index: number) =>
    embyFetch<BookEpubPageResponse>(`/emby/Books/${encodeURIComponent(bookId)}/Page/${index}`),

  saveBookProgress: (
    bookId: string,
    payload: { location: string; page_index: number; percent: number },
  ) =>
    embyFetch<{ progress: BookProgress }>(`/emby/Books/${encodeURIComponent(bookId)}/Progress`, {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
}

export function getHlsMasterUrl(
  itemId: string,
  options?: {
    mediaSourceId?: string
    playSessionId?: string
    audioStreamIndex?: number
    maxStreamingBitrate?: number
    maxWidth?: number
    maxHeight?: number
    videoCodec?: string
    segmentContainer?: 'ts' | 'm4s' | 'mp4'
    abr?: boolean
  },
): string {
  if (!itemId) return ''
  const q = new URLSearchParams()
  if (options?.mediaSourceId) q.set('MediaSourceId', options.mediaSourceId)
  if (options?.playSessionId) q.set('PlaySessionId', options.playSessionId)
  if (options?.audioStreamIndex !== undefined) {
    q.set('AudioStreamIndex', String(options.audioStreamIndex))
  }
  if (options?.videoCodec) q.set('VideoCodec', options.videoCodec)
  if (options?.segmentContainer) q.set('SegmentContainer', options.segmentContainer)
  if (options?.abr) {
    q.set('abr', 'true')
  } else {
    if (options?.maxStreamingBitrate) {
      q.set('MaxStreamingBitrate', String(options.maxStreamingBitrate))
    }
    if (options?.maxWidth) q.set('MaxWidth', String(options.maxWidth))
    if (options?.maxHeight) q.set('MaxHeight', String(options.maxHeight))
  }
  const qs = q.toString()
  return resolveApiUrl(
    `/emby/Videos/${encodeURIComponent(itemId)}/master.m3u8${qs ? `?${qs}` : ''}`,
  )
}

export function getPhotoShareImageUrl(
  token: string,
  itemId: string,
  options?: { maxWidth?: number },
): string {
  if (!token || !itemId) return ''
  if (isDemoMode()) {
    return getCachedDemoServer()?.getDemoImageUrl(itemId, 'Primary') ?? ''
  }
  const q = new URLSearchParams()
  if (options?.maxWidth) q.set('maxWidth', String(options.maxWidth))
  const qs = q.toString()
  return `/api/share/${encodeURIComponent(token)}/image/${encodeURIComponent(itemId)}${qs ? `?${qs}` : ''}`
}

export function getBifUrl(
  itemId: string,
  width = 320,
  mediaSourceId?: string,
  options?: { includeTokenQuery?: boolean },
): string {
  if (!itemId) return ''
  const q = new URLSearchParams({ Width: String(width) })
  if (mediaSourceId) q.set('MediaSourceId', mediaSourceId)
  const rawPath = `/emby/Videos/${encodeURIComponent(itemId)}/index.bif?${q.toString()}`
  return options?.includeTokenQuery ? resolveApiUrl(rawPath) : rawPath
}

export function getLiveTvChannelStreamUrl(channelId: string): string {
  return resolveApiUrl(`/emby/LiveTv/Channels/${encodeURIComponent(channelId)}/Stream`)
}

export function getLiveTvChannelCatchupUrl(
  channelId: string,
  start: string | Date,
  end: string | Date,
): string {
  const startIso = start instanceof Date ? start.toISOString() : start
  const endIso = end instanceof Date ? end.toISOString() : end
  const q = new URLSearchParams({ start: startIso, end: endIso })
  return resolveApiUrl(
    `/emby/LiveTv/Channels/${encodeURIComponent(channelId)}/Catchup?${q.toString()}`,
  )
}

export function getLiveTvRecordingStreamUrl(recordingId: string): string {
  return resolveApiUrl(`/emby/LiveTv/LiveRecordings/${encodeURIComponent(recordingId)}/stream`)
}

export function getLiveTvRecordingHlsUrl(
  recordingId: string,
  options?: { playSessionId?: string; deviceId?: string },
): string {
  const q = new URLSearchParams()
  if (options?.deviceId) q.set('DeviceId', options.deviceId)
  if (options?.playSessionId) q.set('PlaySessionId', options.playSessionId)
  const qs = q.toString()
  return resolveApiUrl(
    `/emby/LiveTv/LiveRecordings/${encodeURIComponent(recordingId)}/hls/master.m3u8${qs ? `?${qs}` : ''}`,
  )
}

export function getUniversalAudioTranscodeUrl(
  itemId: string,
  options?: {
    mediaSourceId?: string
    audioStreamIndex?: number
    startTimeTicks?: number
    isStrm?: boolean
    userId?: string
  },
): string {
  if (!itemId) return ''
  const q = new URLSearchParams({
    Container: 'aac,m4a,mp3',
    TranscodingContainer: 'm4a',
    AudioCodec: 'aac',
    AudioBitrate: '192000',
    MaxAudioChannels: '2',
  })
  if (options?.userId) q.set('UserId', options.userId)
  if (options?.mediaSourceId) q.set('MediaSourceId', options.mediaSourceId)
  if (options?.audioStreamIndex !== undefined) {
    q.set('AudioStreamIndex', String(options.audioStreamIndex))
  }
  if (options?.startTimeTicks && options.startTimeTicks > 0) {
    q.set('StartTimeTicks', String(Math.floor(options.startTimeTicks)))
  }
  if (options?.isStrm) {
    q.set('proxy', '1')
  }
  return resolveApiUrl(`/emby/Audio/${encodeURIComponent(itemId)}/universal?${q.toString()}`)
}

export function getChapterImageUrl(
  itemId: string,
  chapterIndex: number,
  tag?: string,
  maxWidth = 480,
): string {
  if (!itemId) return ''
  if (isDemoMode()) {
    return getCachedDemoServer()?.getDemoImageUrl(itemId, 'Backdrop') ?? ''
  }
  const q = new URLSearchParams({ maxWidth: String(maxWidth), quality: '85' })
  if (tag) q.set('tag', tag)
  return `/emby/Items/${encodeURIComponent(itemId)}/Images/Chapter/${chapterIndex}?${q.toString()}`
}

export function getBookPageImageUrl(bookId: string, pageIndex: number): string {
  if (!bookId) return ''
  return resolveApiUrl(`/emby/Books/${encodeURIComponent(bookId)}/Page/${pageIndex}`)
}

export function getBookFileUrl(bookId: string, options?: { download?: boolean }): string {
  if (!bookId) return ''
  const suffix = options?.download ? '?download=1' : ''
  return resolveApiUrl(`/emby/Books/${encodeURIComponent(bookId)}/File${suffix}`)
}

function parseFilenameFromContentDisposition(header: string | null): string | null {
  if (!header) return null
  const utf8Match = header.match(/filename\*\s*=\s*UTF-8''([^;\r\n]+)/i)
  if (utf8Match?.[1]) {
    try {
      return decodeURIComponent(utf8Match[1].trim().replace(/^["']|["']$/g, ''))
    } catch {
      return utf8Match[1].trim().replace(/^["']|["']$/g, '')
    }
  }
  const plainMatch = header.match(/filename\s*=\s*(?:"([^"]+)"|'([^']+)'|([^;\r\n]+))/i)
  const raw = plainMatch?.[1] ?? plainMatch?.[2] ?? plainMatch?.[3]
  return raw ? raw.trim() : null
}

function stripApiKeyFromPath(rawUrl: string): string {
  try {
    const base =
      typeof window !== 'undefined' && window.location?.origin
        ? window.location.origin
        : 'http://localhost'
    const parsed = new URL(rawUrl, base)
    parsed.searchParams.delete('api_key')
    parsed.searchParams.delete('ApiKey')
    return parsed.origin === base
      ? `${parsed.pathname}${parsed.search}${parsed.hash}`
      : parsed.toString()
  } catch {
    return rawUrl
  }
}

function inferDemoDownloadFilename(rawUrl: string, fallbackFilename?: string): string {
  if (fallbackFilename && fallbackFilename.trim()) {
    return fallbackFilename.trim()
  }
  try {
    const parsed = new URL(rawUrl, 'http://localhost')
    const segments = parsed.pathname.split('/').filter(Boolean)
    const last = segments[segments.length - 1]
    if (last && last !== 'Download' && last !== 'File') {
      return decodeURIComponent(last)
    }
    const itemSegment = segments.length >= 2 ? segments[segments.length - 2] : 'ambra-demo'
    return `${decodeURIComponent(itemSegment)}.txt`
  } catch {
    return 'ambra-demo-file.txt'
  }
}

function createDemoSyntheticBlob(rawUrl: string, filename: string): Blob {
  const cleanPath = stripApiKeyFromPath(rawUrl)
  const lower = filename.toLowerCase()
  if (lower.endsWith('.json')) {
    return new Blob([JSON.stringify({ demo: true, filename, source: cleanPath }, null, 2)], {
      type: 'application/json;charset=utf-8',
    })
  }
  if (lower.endsWith('.m3u') || lower.endsWith('.m3u8')) {
    return new Blob(
      ['#EXTM3U\n#EXTINF:-1,Ambra Demo Stream\nhttps://example.invalid/demo.m3u8\n'],
      { type: 'application/x-mpegurl;charset=utf-8' },
    )
  }
  if (lower.endsWith('.html') || lower.endsWith('.htm')) {
    const safeName = filename
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;')
      .replace(/'/g, '&#39;')
    return new Blob(
      [
        `<!doctype html><html><head><meta charset="utf-8"><title>${safeName}</title></head><body><h1>Ambra Demo Preview</h1><p>${safeName}</p></body></html>`,
      ],
      { type: 'text/html;charset=utf-8' },
    )
  }
  return new Blob(
    [`Ambra Demo Mode synthetic file\nFilename: ${filename}\nSource: ${cleanPath}\n`],
    { type: 'text/plain;charset=utf-8' },
  )
}

export async function downloadAuthenticatedFile(
  rawUrl: string,
  fallbackFilename?: string,
): Promise<void> {
  if (isDemoMode()) {
    const filename = inferDemoDownloadFilename(rawUrl, fallbackFilename)
    const blob = createDemoSyntheticBlob(rawUrl, filename)
    const objectUrl = URL.createObjectURL(blob)
    try {
      const anchor = document.createElement('a')
      anchor.href = objectUrl
      anchor.download = filename
      document.body.appendChild(anchor)
      anchor.click()
      document.body.removeChild(anchor)
    } finally {
      window.setTimeout(() => {
        URL.revokeObjectURL(objectUrl)
      }, 1000)
    }
    return
  }

  const cleanUrl = stripApiKeyFromPath(rawUrl)
  const auth = getStoredAuth()
  const headers = new Headers()
  if (auth?.accessToken) {
    headers.set('Authorization', buildEmbyAuthHeader(auth.accessToken))
  }
  const res = await fetch(cleanUrl, { headers })
  if (!res.ok) {
    throw new ApiError(res.status, `Download failed (${res.status})`)
  }
  const blob = await res.blob()
  const filename =
    parseFilenameFromContentDisposition(res.headers.get('content-disposition')) ||
    fallbackFilename ||
    'download'
  const objectUrl = URL.createObjectURL(blob)
  try {
    const anchor = document.createElement('a')
    anchor.href = objectUrl
    anchor.download = filename
    document.body.appendChild(anchor)
    anchor.click()
    document.body.removeChild(anchor)
  } finally {
    window.setTimeout(() => {
      URL.revokeObjectURL(objectUrl)
    }, 1000)
  }
}

export function triggerNativeDownload(rawUrl: string, filename?: string): void {
  if (isDemoMode()) {
    const demoFilename = inferDemoDownloadFilename(rawUrl, filename)
    const blob = createDemoSyntheticBlob(rawUrl, demoFilename)
    const objectUrl = URL.createObjectURL(blob)
    try {
      const anchor = document.createElement('a')
      anchor.href = objectUrl
      anchor.download = demoFilename
      anchor.rel = 'noopener noreferrer'
      anchor.click()
    } finally {
      window.setTimeout(() => {
        URL.revokeObjectURL(objectUrl)
      }, 1000)
    }
    return
  }

  const authenticatedUrl = resolveApiUrl(stripApiKeyFromPath(rawUrl))
  const anchor = document.createElement('a')
  anchor.href = authenticatedUrl
  anchor.download = filename || ''
  anchor.rel = 'noopener noreferrer'
  anchor.click()
}

export async function openAuthenticatedFileInNewTab(
  rawUrl: string,
  hashFragment?: string,
): Promise<void> {
  const popup = window.open('about:blank', '_blank')
  if (!popup) {
    throw new Error('Popup blocked by browser')
  }
  try {
    popup.opener = null
  } catch {
    // Ignore read-only opener in restricted environments
  }

  let objectUrl: string | null = null
  try {
    if (isDemoMode()) {
      const demoFilename = inferDemoDownloadFilename(rawUrl)
      const blob = createDemoSyntheticBlob(rawUrl, demoFilename)
      objectUrl = URL.createObjectURL(blob)
      const targetUrl = hashFragment ? `${objectUrl}${hashFragment}` : objectUrl
      popup.location.replace(targetUrl)
      const urlToRevoke = objectUrl
      window.setTimeout(() => {
        URL.revokeObjectURL(urlToRevoke)
      }, 60_000)
      return
    }

    const cleanUrl = stripApiKeyFromPath(rawUrl)
    const auth = getStoredAuth()
    const headers = new Headers()
    if (auth?.accessToken) {
      headers.set('Authorization', buildEmbyAuthHeader(auth.accessToken))
    }
    const res = await fetch(cleanUrl, { headers })
    if (!res.ok) {
      throw new ApiError(res.status, `Failed to open file (${res.status})`)
    }
    const blob = await res.blob()
    objectUrl = URL.createObjectURL(blob)
    const targetUrl = hashFragment ? `${objectUrl}${hashFragment}` : objectUrl
    popup.location.replace(targetUrl)
    const urlToRevoke = objectUrl
    window.setTimeout(() => {
      URL.revokeObjectURL(urlToRevoke)
    }, 60_000)
  } catch (err) {
    if (objectUrl) {
      URL.revokeObjectURL(objectUrl)
    }
    try {
      popup.close()
    } catch {
      // Ignore close errors
    }
    throw err
  }
}

