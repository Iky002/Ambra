import { ApiError, getStoredAuth } from '../api/client'
import type {
  ApiKeyInfo,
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
  CloudMountBrowseEntry,
  CloudMountConfig,
  DiscoverEntry,
  DiscoverResponse,
  EncodingFfmpegOptions,
  ItemImageInfo,
  LibraryScanProgress,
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
  MediaRequest,
  MediaRequestListResponse,
  MediaRequestStatus,
  MediaRequestSummary,
  NotificationItem,
  NotificationResult,
  NotificationsSummary,
  ParentalRatingOption,
  PhotoShare,
  PlaybackInfoResponse,
  PublicSystemInfo,
  QueryResult,
  QuickConnectResult,
  RankingsRefreshResult,
  RankingsSummary,
  RemoteImageInfo,
  RemoteImageResult,
  RemoteSearchResult,
  RemoteSubtitleInfo,
  ScanProgressSnapshot,
  SearchHint,
  SearchHintResult,
  SeriesEpisodeGroupsResponse,
  ServerConfiguration,
  SessionInfo,
  SetSeriesEpisodeGroupResponse,
  SetupStatus,
  SmartPlaylist,
  SmartPlaylistRules,
  TaskTriggerInfo,
  TmdbEpisodeGroup,
  ToneMapOptions,
  UserDto,
  UserItemDataDto,
  UserPolicy,
  UserSimklStatus,
  UserTraktStatus,
  UserWeTrakrStatus,
  TrackerDeviceCodeResponse,
  TrackerDeviceTokenResponse,
  VirtualFolderInfo,
  WebhookInfo,
  WebhookTestResult,
} from '../api/types'
import { registerDemoServer } from './demoLoader'
import { DEMO_VIDEO_DATA_URL, makeDemoAudioDataUrl, makeDemoBifBuffer, makeDemoVttDataUrl } from './demoMedia'
import { createInitialDemoState, DEMO_SERVER_ID, type DemoState } from './mockData'
import { makeAvatarDataUrl, makeLibraryThumbDataUrl, makePosterDataUrl } from './svgArt'

const PINYIN_COLLATOR = new Intl.Collator('zh-CN-u-co-pinyin')
const PINYIN_BOUNDARIES: Array<[string, string]> = [
  ['z', '匝'],
  ['y', '压'],
  ['x', '昔'],
  ['w', '挖'],
  ['t', '塌'],
  ['s', '撒'],
  ['r', '然'],
  ['q', '期'],
  ['p', '啪'],
  ['o', '哦'],
  ['n', '拿'],
  ['m', '妈'],
  ['l', '垃'],
  ['k', '咔'],
  ['j', '讥'],
  ['h', '哈'],
  ['g', '旮'],
  ['f', '发'],
  ['e', '妸'],
  ['d', '哒'],
  ['c', '嚓'],
  ['b', '八'],
  ['a', '阿'],
]

function getDemoSortKey(raw: string): string {
  const trimmed = raw.trim().replace(/^[《〈「『【（“‘]+/, '')
  if (!trimmed) return ''
  const first = trimmed[0]
  if (/[\u4e00-\u9fff]/.test(first)) {
    for (const [letter, boundary] of PINYIN_BOUNDARIES) {
      if (PINYIN_COLLATOR.compare(first, boundary) >= 0) {
        return letter + trimmed.slice(1).toLowerCase()
      }
    }
  }
  return trimmed.toLowerCase()
}

const DEMO_MASKED_SECRET = '********'

function maskApiKeyToken(token: string): string {
  if (!token) return ''
  if (token.includes('•') || token.includes('*')) return token
  if (token.length <= 12) {
    return `${token.slice(0, 3)}••••••••${token.slice(-2)}`
  }
  return `${token.slice(0, 8)}••••••••••••••••${token.slice(-4)}`
}

let store: DemoState = createInitialDemoState()
const demoTraktAccounts = new Map<string, UserTraktStatus>()
const demoSimklAccounts = new Map<string, UserSimklStatus>()
const demoWeTrakrAccounts = new Map<string, UserWeTrakrStatus>()
const demoPendingSimklDevice = new Map<string, { clientId: string; hasSecret: boolean; scrobble: boolean; watched: boolean }>()
const demoPendingWeTrakrDevice = new Map<string, { clientId: string; scrobble: boolean; watched: boolean }>()
const demoTokenUserMap = new Map<string, string>()
const demoRawApiKeys = new Map<string, string>()

function seedInitialApiKeys(): void {
  demoRawApiKeys.clear()
  for (const key of store.apiKeys) {
    const id = key.Id || `apikey-${key.AppName.toLowerCase()}`
    key.Id = id
    const raw = key.AccessToken
    demoRawApiKeys.set(id, raw)
    const masked = key.MaskedToken || maskApiKeyToken(raw)
    key.MaskedToken = masked
  }
}
seedInitialApiKeys()

interface DemoRankingsState {
  doubanUpdatedAt: string
  imdbUpdatedAt: string
  tmdbTrendingUpdatedAt: string
  doubanTrendingMovieUpdatedAt: string
  doubanTrendingTvUpdatedAt: string
}

function createInitialRankingsState(): DemoRankingsState {
  const threeHoursAgo = new Date(Date.now() - 3 * 3600_000).toISOString()
  return {
    doubanUpdatedAt: threeHoursAgo,
    imdbUpdatedAt: threeHoursAgo,
    tmdbTrendingUpdatedAt: threeHoursAgo,
    doubanTrendingMovieUpdatedAt: threeHoursAgo,
    doubanTrendingTvUpdatedAt: threeHoursAgo,
  }
}

let rankingsState: DemoRankingsState = createInitialRankingsState()

interface DemoScanState {
  startedAtMs: number
  durationMs: number
  libraryId: string
  libraryName: string
  items: string[]
  paused?: boolean
  pausedAtMs?: number
}

let activeDemoScan: DemoScanState | null = null
let demoSetupCompleted = true
let demoDefaultLanguage = 'zh-CN'
let demoRawTmdbApiKey = 'demo_tmdb_v3_key_xxxxxxxx'

interface DemoOrphanItem {
  Id: string
  Name: string
  Type: string
  LibraryId: string
  Path: string
  Year?: number
  IsStrm: boolean
}

interface DemoScrapeCandidate {
  ProviderId: string
  ProviderName?: string
  Title: string
  OriginalTitle?: string
  Year?: number
  Overview?: string
  Rating?: number
  PosterUrl?: string
  Confidence: number
  Genres?: string[]
  Tags?: string[]
}

interface DemoScrapeAuditItem {
  Id: string
  ItemId: string
  ItemName: string
  ItemType: string
  Path: string
  Confidence: number
  Candidates: DemoScrapeCandidate[]
  Status: 'pending' | 'approved' | 'dismissed'
  CreatedAt: number
  UpdatedAt: number
}

function createInitialDemoOrphans(): DemoOrphanItem[] {
  return [
    {
      Id: 'orphan-demo-01',
      Name: '失落的测试样片 (磁盘已移除)',
      Type: 'Movie',
      LibraryId: 'lib-movies',
      Path: '/media/movies/Archived/Lost.Sample.2021.mkv',
      Year: 2021,
      IsStrm: false,
    },
  ]
}

function createInitialDemoReviews(): DemoScrapeAuditItem[] {
  const nowSec = Math.floor(Date.now() / 1000)
  return [
    {
      Id: 'audit-demo-01',
      ItemId: 'item-dune-2',
      ItemName: 'Dune.Part.Two.2024.2160p.REMUX.mkv',
      ItemType: 'Movie',
      Path: '/media/movies/Dune.Part.Two.2024.2160p.REMUX.mkv',
      Confidence: 0.68,
      Status: 'pending',
      CreatedAt: nowSec - 3600,
      UpdatedAt: nowSec - 3600,
      Candidates: [
        {
          ProviderId: '693134',
          ProviderName: 'TheMovieDb',
          Title: '沙丘 2',
          OriginalTitle: 'Dune: Part Two',
          Year: 2024,
          Overview: '保罗·厄崔迪与契妮和弗雷曼人联手，踏上复仇与宿命之战。',
          Rating: 8.6,
          Confidence: 0.96,
          Genres: ['科幻', '冒险'],
          Tags: ['TMDB热门'],
        },
      ],
    },
  ]
}

let demoOrphans: DemoOrphanItem[] = createInitialDemoOrphans()
let demoReviews: DemoScrapeAuditItem[] = createInitialDemoReviews()

function createInitialServerConfig(): ServerConfiguration {
  return {
    ServerName: store.systemInfo.ServerName,
    IsStartupWizardCompleted: true,
    TMDBApiKey: DEMO_MASKED_SECRET,
    HasTMDBApiKey: true,
    TMDBLanguage: 'zh-CN',
    EnableSTRM302: true,
    EnableDLNA: false,
    DLNADefaultUserID: '',
    EnableQuickConnect: true,
    EnableLoginUserList: false,
    EnableRemoteAccess: true,
    LocalNetworkSubnets: ['192.168.0.0/16', '10.0.0.0/8'],
    TrustedProxies: ['127.0.0.1', '::1'],
    AllowedOrigins: [],
    SimultaneousStreamLimit: 0,
    RemoteClientBitrateLimit: 0,
    PlayedThreshold: 0.9,
    PreferredMetadataLanguage: 'zh',
    MetadataCountryCode: 'CN',
    UICulture: 'zh-cn',
  }
}

function createInitialFfmpegOptions(): EncodingFfmpegOptions {
  return {
    HardwareAccelerationMode: 1,
    EnableThrottling: true,
    ThrottleBufferSize: 120,
    ThrottleHysteresis: 8,
    H264Crf: 23,
    H264Preset: 'veryfast',
    EnableHardwareEncoding: true,
    AllowHevcEncoding: true,
    EnableAV1Encoding: false,
    EnableSubtitleExtraction: true,
    TranscodingTempPath: store.systemInfo.TranscodingTempPath || '/tmp/ambra-transcode',
    EncoderAppPathDisplay: 'ffmpeg',
  }
}

interface DemoPhotoShareRecord extends PhotoShare {
  Password?: string
}

function createInitialDemoCloudMounts(): CloudMountConfig[] {
  return [
    {
      id: 'mount-demo-alist',
      name: 'Alist 云盘示例',
      provider: 'alist',
      enabled: false,
      base_url: 'https://alist.demo.local',
      remote_path: '/Movies/4K',
      username: 'admin',
      password: '********',
      token: '********',
      local_strm_dir: '/media/strm/alist-4k',
      allow_private_lan: true,
      delete_orphans: true,
      last_sync_at: new Date(Date.now() - 3600_000).toISOString(),
      last_sync_stats: {
        created: 12,
        updated: 2,
        removed: 0,
        skipped: 0,
        errors: 0,
      },
    },
  ]
}

function createInitialDemoSmartPlaylists(): SmartPlaylist[] {
  const nowSec = Math.floor(Date.now() / 1000)
  return [
    {
      Id: 'sp-demo-scifi',
      UserId: 'user-demo-admin',
      Name: '高分科幻精选',
      Description: '评分 ≥ 8.0 的科幻电影自动合集',
      Rule: {
        MediaTypes: ['Movie'],
        Genres: ['科幻'],
        MinRating: 8,
        SortBy: 'CommunityRating',
        Limit: 25,
      },
      ItemCount: 5,
      CreatedAt: nowSec - 86_400,
      UpdatedAt: nowSec - 86_400,
    },
    {
      Id: 'sp-demo-music',
      UserId: 'user-demo-admin',
      Name: '原声无损音乐',
      Description: '自动收录所有音乐曲目',
      Rule: {
        MediaTypes: ['Audio'],
        SortBy: 'SortName',
        Limit: 50,
      },
      ItemCount: 6,
      CreatedAt: nowSec - 43_200,
      UpdatedAt: nowSec - 43_200,
    },
  ]
}

function createInitialDemoPhotoShares(): DemoPhotoShareRecord[] {
  const nowSec = Math.floor(Date.now() / 1000)
  return [
    {
      Token: 'demo-travel-2025',
      Name: '2025 环球旅行相册',
      OwnerUserId: 'user-demo-admin',
      ParentId: 'lib-photos',
      HasPassword: false,
      CreatedAt: nowSec - 3600,
      ExpiresAt: nowSec + 7 * 86_400,
      ItemCount: 4,
    },
  ]
}

let demoCloudMounts: CloudMountConfig[] = createInitialDemoCloudMounts()
let demoSmartPlaylists: SmartPlaylist[] = createInitialDemoSmartPlaylists()
let demoPhotoShares: DemoPhotoShareRecord[] = createInitialDemoPhotoShares()

function ensureDemoArrPlugin(): void {
  if (!store.plugins.some((p) => p.Id === 'arr')) {
    store.plugins.push({
      Id: 'arr',
      Name: 'Arr Automation (Sonarr / Radarr / qBittorrent)',
      Version: '1.0.0',
      Description:
        '默认关闭；配置 Sonarr / Radarr / qBittorrent 后，管理员审批通过的求片请求可自动下发下载。',
      Author: 'Ambra Team',
      BuiltIn: true,
      Enabled: false,
      Priority: 50,
      Kinds: ['notifier'],
      Status: 'Disabled',
    })
  }
  if (!store.pluginConfigs.has('arr')) {
    store.pluginConfigs.set('arr', {
      enabled: false,
      priority: 50,
      sonarr_url: 'http://127.0.0.1:8989',
      radarr_url: 'http://127.0.0.1:7878',
      qbittorrent_url: 'http://127.0.0.1:8080',
    })
  }
}
ensureDemoArrPlugin()

function createInitialDemoMediaRequests(): MediaRequest[] {
  const nowSec = Math.floor(Date.now() / 1000)
  const firstMovie = Array.from(store.items.values()).find((it) => it.Type === 'Movie')
  return [
    {
      id: 'req-demo-1',
      user_id: 'user-demo-admin',
      username: 'admin',
      media_type: 'movie',
      title: '沙丘2',
      original_title: 'Dune: Part Two',
      year: 2024,
      tmdb_id: '693134',
      imdb_id: 'tt15239678',
      overview: '保罗·厄崔迪与弗雷曼人联手，踏上向阴谋毁灭其家族的敌人复仇的征程。',
      note: '希望能有 4K HDR 杜比全景声版本',
      status: 'pending',
      created_at: nowSec - 7200,
      updated_at: nowSec - 7200,
    },
    {
      id: 'req-demo-2',
      user_id: 'user-demo-member',
      username: 'member',
      media_type: 'tv',
      title: '幕府将军',
      original_title: 'Shōgun',
      year: 2024,
      tmdb_id: '126308',
      overview: '1600 年日本关原之战前夕，英国领航员与大名吉井虎永的命运交织。',
      note: '需要中英双语字幕',
      status: 'processing',
      dispatch_target: 'sonarr',
      reviewed_by: 'user-demo-admin',
      reviewed_at: nowSec - 3600,
      created_at: nowSec - 14400,
      updated_at: nowSec - 3600,
    },
    {
      id: 'req-demo-3',
      user_id: 'user-demo-admin',
      username: 'admin',
      media_type: 'movie',
      title: firstMovie?.Name || '星际穿越',
      original_title: firstMovie?.OriginalTitle || 'Interstellar',
      year: firstMovie?.ProductionYear || 2014,
      tmdb_id: '157336',
      status: 'available',
      dispatch_target: 'radarr',
      reviewed_by: 'user-demo-admin',
      reviewed_at: nowSec - 86400,
      available_item_id: firstMovie?.Id || 'movie-1',
      created_at: nowSec - 172800,
      updated_at: nowSec - 43200,
    },
  ]
}

function createInitialDemoMarketplaceRepos(): MarketplaceRepository[] {
  return [
    {
      id: 'repo-ambra-official',
      name: 'Ambra Official Repository',
      url: 'https://plugins.ambra.dev/catalog.json',
      enabled: true,
    },
    {
      id: 'repo-community-cn',
      name: 'Ambra Community CN',
      url: 'https://community.ambra.dev/cn/catalog.json',
      enabled: true,
    },
  ]
}

function createInitialDemoMarketplaceCatalog(): MarketplaceCatalogPlugin[] {
  return [
    {
      id: 'ambra.wasm.anilist',
      name: 'AniList Metadata Scraper',
      version: '1.2.0',
      description: '通过 WASM 沙箱安全拉取 AniList 动画元数据、标签与角色海报。',
      author: 'Ambra Community',
      runtime: 'wasm',
      kinds: ['metadata', 'image'],
      permissions: ['net:https://graphql.anilist.co', 'storage:plugin-config'],
      download_url: 'https://plugins.ambra.dev/wasm/anilist-1.2.0.wasm',
      sha256: 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855',
      homepage: 'https://github.com/ambra-plugins/anilist',
      min_ambra_version: '0.19.15',
      repository_id: 'repo-ambra-official',
      repository_name: 'Ambra Official Repository',
      installed: false,
      update_available: false,
    },
    {
      id: 'ambra.http.danmaku',
      name: 'Danmaku彈幕聚合服务',
      version: '2.1.0',
      description: '聚合 Bilibili / 弹弹play 弹幕源，为剧集与番剧提供实时弹幕流。',
      author: 'Ambra CN Guild',
      runtime: 'http',
      kinds: ['subtitle'],
      permissions: ['net:https://api.dandanplay.net', 'read:library-metadata'],
      download_url: 'https://community.ambra.dev/cn/danmaku-2.1.0.tar.gz',
      sha256: '8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4',
      homepage: 'https://github.com/ambra-plugins/danmaku',
      min_ambra_version: '0.19.15',
      repository_id: 'repo-community-cn',
      repository_name: 'Ambra Community CN',
      installed: false,
      update_available: false,
    },
    {
      id: 'ambra.wasm.intro-skipper',
      name: 'Intro & Credits Chapter Detector',
      version: '1.4.2',
      description: '基于音频指纹自动标记剧集片头与片尾章节，支持一键跳过。',
      author: 'Ambra Labs',
      runtime: 'wasm',
      kinds: ['metadata'],
      permissions: ['read:media-streams', 'write:chapters'],
      download_url: 'https://plugins.ambra.dev/wasm/intro-skipper-1.4.2.wasm',
      sha256: '2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae',
      min_ambra_version: '0.19.15',
      repository_id: 'repo-ambra-official',
      repository_name: 'Ambra Official Repository',
      installed: false,
      update_available: false,
    },
  ]
}

function createInitialDemoCastDevices(): CastDevice[] {
  const nowSec = Math.floor(Date.now() / 1000)
  return [
    {
      id: 'cast-living-room-tv',
      name: '客厅 Apple TV / DLNA',
      manufacturer: 'Sony',
      model: 'BRAVIA XR-65A95L',
      host: '192.168.1.88',
      description_url: 'http://192.168.1.88:52323/dmr.xml',
      av_transport_url: 'http://192.168.1.88:52323/upnp/control/AVTransport',
      rendering_control_url: 'http://192.168.1.88:52323/upnp/control/RenderingControl',
      manual: false,
      last_seen: nowSec,
    },
  ]
}

let demoMediaRequests: MediaRequest[] = createInitialDemoMediaRequests()
let demoMarketplaceRepos: MarketplaceRepository[] = createInitialDemoMarketplaceRepos()
let demoMarketplaceCatalog: MarketplaceCatalogPlugin[] = createInitialDemoMarketplaceCatalog()
let demoCastDevices: CastDevice[] = createInitialDemoCastDevices()
let demoCastStatusById = new Map<string, CastPlaybackStatus>()
let demoBookProgressById = new Map<string, BookProgress>()

function computeDemoRequestSummary(list: MediaRequest[]): MediaRequestSummary {
  const summary: MediaRequestSummary = {
    pending: 0,
    approved: 0,
    processing: 0,
    available: 0,
    declined: 0,
    failed: 0,
    total: list.length,
  }
  for (const r of list) {
    if (r.status in summary) {
      summary[r.status] += 1
    }
  }
  return summary
}

function evaluateDemoSmartPlaylistItems(rules: SmartPlaylistRules): BaseItemDto[] {
  const mediaTypes = new Set((rules.MediaTypes || []).map((m) => m.toLowerCase()))
  const genres = (rules.Genres || []).map((g) => g.toLowerCase())
  const nowMs = Date.now()
  let list = Array.from(store.items.values()).filter((it) => {
    if (mediaTypes.size > 0) {
      const t = (it.Type || '').toLowerCase()
      const mt = (it.MediaType || '').toLowerCase()
      if (!mediaTypes.has(t) && !mediaTypes.has(mt)) return false
    }
    if (genres.length > 0) {
      const itemGenres = (it.Genres || []).map((g) => g.toLowerCase())
      if (!genres.some((g) => itemGenres.some((ig) => ig.includes(g)))) return false
    }
    if (typeof rules.MinRating === 'number' && rules.MinRating > 0) {
      if ((it.CommunityRating ?? 0) < rules.MinRating) return false
    }
    if (typeof rules.YearFrom === 'number' && rules.YearFrom > 0) {
      if ((it.ProductionYear ?? 0) < rules.YearFrom) return false
    }
    if (typeof rules.YearTo === 'number' && rules.YearTo > 0) {
      if ((it.ProductionYear ?? 9999) > rules.YearTo) return false
    }
    if (rules.UnplayedOnly && it.UserData?.Played) return false
    if (rules.FavoritesOnly && !it.UserData?.IsFavorite) return false
    if (typeof rules.AddedWithinDays === 'number' && rules.AddedWithinDays > 0 && it.DateCreated) {
      const createdMs = Date.parse(it.DateCreated)
      if (!Number.isNaN(createdMs) && nowMs - createdMs > rules.AddedWithinDays * 86_400_000) {
        return false
      }
    }
    return true
  })

  const sortOrder = rules.SortOrder
  const asc =
    sortOrder === 'Ascending'
      ? true
      : sortOrder === 'Descending'
        ? false
        : rules.SortBy === 'SortName'
  const dir = asc ? 1 : -1

  if (rules.SortBy === 'CommunityRating') {
    list.sort((a, b) => ((a.CommunityRating ?? 0) - (b.CommunityRating ?? 0)) * dir)
  } else if (rules.SortBy === 'PremiereDate') {
    list.sort((a, b) => ((a.ProductionYear ?? 0) - (b.ProductionYear ?? 0)) * dir)
  } else if (rules.SortBy === 'SortName') {
    list.sort((a, b) => (a.SortName || a.Name).localeCompare(b.SortName || b.Name) * dir)
  } else {
    list.sort((a, b) => (a.DateCreated || '').localeCompare(b.DateCreated || '') * dir)
  }

  const limit = rules.Limit && rules.Limit > 0 ? rules.Limit : 50
  return list.slice(0, limit).map((it) => ({ ...it }))
}

function createInitialToneMapOptions(): ToneMapOptions {
  return {
    EnableToneMapping: true,
    ToneMappingAlgorithm: 'hable',
    ToneMappingMode: 'auto',
    ToneMappingDesat: 0,
    ToneMappingParam: 0,
    ToneMappingPeak: 100,
  }
}

let demoServerConfig: ServerConfiguration = createInitialServerConfig()
let demoFfmpegOptions: EncodingFfmpegOptions = createInitialFfmpegOptions()
let demoToneMapOptions: ToneMapOptions = createInitialToneMapOptions()

interface DemoMigrationConflict {
  user_name?: string
  source_item_id?: string
  item_name?: string
  item_type?: string
  reason: string
}

interface DemoMigrationReport {
  status: 'idle' | 'running' | 'completed' | 'cancelled' | 'failed'
  dry_run: boolean
  source_url?: string
  source_server_name?: string
  started_at?: string
  completed_at?: string
  total_users: number
  processed_users: number
  current_user?: string
  users_matched: number
  users_created: number
  items_scanned: number
  items_matched: number
  items_skipped: number
  played_migrated: number
  favorites_migrated: number
  resume_migrated: number
  conflicts: DemoMigrationConflict[]
  errors: string[]
  resumed_from_checkpoint: boolean
  checkpoint_key?: string
}

interface DemoMigrationState {
  report: DemoMigrationReport
  migrateUsers: boolean
  migratePlayed: boolean
  migrateFavorites: boolean
  migrateResume: boolean
  checkpointByUrl: Map<string, { checkpointKey: string; processedUsers: number }>
}

const DEMO_MIGRATION_SOURCE_USERS = [
  {
    Id: 'demo-u-1',
    Name: 'Admin',
    Policy: { IsAdministrator: true, IsDisabled: false },
    LastActivityDate: new Date(Date.now() - 3600_000).toISOString(),
  },
  {
    Id: 'demo-u-2',
    Name: '家庭观影',
    Policy: { IsAdministrator: false, IsDisabled: false },
    LastActivityDate: new Date(Date.now() - 86400_000).toISOString(),
  },
  {
    Id: 'demo-u-3',
    Name: '访客账号',
    Policy: { IsAdministrator: false, IsDisabled: false },
    LastActivityDate: new Date(Date.now() - 7 * 86400_000).toISOString(),
  },
]

function createInitialMigrationState(): DemoMigrationState {
  return {
    report: {
      status: 'idle',
      dry_run: false,
      total_users: 0,
      processed_users: 0,
      users_matched: 0,
      users_created: 0,
      items_scanned: 0,
      items_matched: 0,
      items_skipped: 0,
      played_migrated: 0,
      favorites_migrated: 0,
      resume_migrated: 0,
      conflicts: [],
      errors: [],
      resumed_from_checkpoint: false,
    },
    migrateUsers: true,
    migratePlayed: true,
    migrateFavorites: true,
    migrateResume: true,
    checkpointByUrl: new Map(),
  }
}

let demoMigrationState: DemoMigrationState = createInitialMigrationState()

function createInitialTunerHosts(): LiveTvTunerHostInfo[] {
  return [
    {
      Id: 'tuner-demo-01',
      Type: 'm3u',
      FriendlyName: 'IPTV 高清演示源',
      Url: 'https://demo.ambra.local/iptv-hd.m3u',
      TunerCount: 4,
    },
  ]
}

function createInitialListingProviders(): LiveTvListingProviderInfo[] {
  return [
    {
      Id: 'epg-demo-01',
      Type: 'xmltv',
      Path: 'https://demo.ambra.local/epg.xml',
    },
  ]
}

function createInitialLiveTvChannels(): LiveTvChannelInfo[] {
  return [
    {
      Id: 'ch-demo-01',
      Name: 'CCTV-1 综合高清',
      Number: '1',
      ChannelType: 'TV',
      Type: 'TvChannel',
      StreamUrl: 'https://demo.ambra.local/live/cctv1.m3u8',
      Catchup: 'default',
      CatchupDays: 7,
    },
    {
      Id: 'ch-demo-02',
      Name: 'CCTV-6 电影频道',
      Number: '6',
      ChannelType: 'TV',
      Type: 'TvChannel',
      StreamUrl: 'https://demo.ambra.local/live/cctv6.m3u8',
      Catchup: 'default',
      CatchupDays: 3,
    },
    {
      Id: 'ch-demo-03',
      Name: '4K 超高清测试台',
      Number: '401',
      ChannelType: 'TV',
      Type: 'TvChannel',
      StreamUrl: 'https://demo.ambra.local/live/uhd4k.m3u8',
    },
  ]
}

interface DemoSyncJob {
  Id: string
  Name: string
  Status: string
  Progress: number
  TargetId: string
  TargetName: string
  Quality: string
  Profile: string
  Bitrate: number
  UserId: string
  ItemCount: number
  RequestedItemIds?: string[]
  DateCreated: string
  DateLastModified: string
}

interface DemoSyncJobItem {
  Id: string
  JobId: string
  ItemId: string
  ItemName: string
  TargetId: string
  Status: string
  Progress: number
}

const demoSyncJobItems: DemoSyncJobItem[] = []
const demoWatchlistByUser = new Map<string, string[]>()
const demoParties: Array<{
  Id: string
  Name: string
  HostUserId: string
  Members: string[]
  IsPublic: boolean
  InviteCode: string
  State: {
    ItemId?: string
    PositionTicks: number
    IsPaused: boolean
    PlaybackRate: number
    UpdatedAt: string
  }
  Messages: Array<{
    Id: string
    PartyId: string
    UserId: string
    UserName?: string
    Text: string
    SentAt: string
  }>
  DateCreated: string
}> = []

function createInitialDemoSyncJobs(): DemoSyncJob[] {
  const now = Date.now()
  return [
    {
      Id: 'sync-job-demo-01',
      Name: '星际穿越 (4K -> 1080p 离线缓存)',
      Status: 'Converting',
      Progress: 64,
      TargetId: 'device-ipad-pro-demo',
      TargetName: 'iPad Pro 13" (Offline)',
      Quality: 'High',
      Profile: '1080p H.264',
      Bitrate: 8_000_000,
      UserId: 'user-demo-admin',
      ItemCount: 1,
      DateCreated: new Date(now - 25 * 60_000).toISOString(),
      DateLastModified: new Date(now - 2 * 60_000).toISOString(),
    },
    {
      Id: 'sync-job-demo-02',
      Name: '三体 S01 合集 (720p 移动端同步)',
      Status: 'Completed',
      Progress: 100,
      TargetId: 'device-iphone-demo',
      TargetName: 'iPhone 16 Pro',
      Quality: 'Medium',
      Profile: '720p H.264',
      Bitrate: 4_000_000,
      UserId: 'user-demo-admin',
      ItemCount: 8,
      DateCreated: new Date(now - 3 * 3600_000).toISOString(),
      DateLastModified: new Date(now - 45 * 60_000).toISOString(),
    },
  ]
}

let demoTunerHosts: LiveTvTunerHostInfo[] = createInitialTunerHosts()
let demoListingProviders: LiveTvListingProviderInfo[] = createInitialListingProviders()
let demoLiveTvChannels: LiveTvChannelInfo[] = createInitialLiveTvChannels()
let demoSyncJobs: DemoSyncJob[] = createInitialDemoSyncJobs()

function createInitialLiveTvTimers(): LiveTvTimerInfo[] {
  const start = new Date(Date.now() + 3600_000)
  const end = new Date(Date.now() + 7200_000)
  return [
    {
      Id: 'timer-demo-01',
      ChannelId: 'ch-demo-02',
      ChannelName: 'CCTV-6 电影频道',
      ProgramId: 'prog-ch-demo-02-1',
      Name: '佳片有约：经典科幻之夜',
      Overview: '定时录制 CCTV-6 电影频道晚间精选影片',
      StartDate: start.toISOString(),
      EndDate: end.toISOString(),
      Status: 'New',
      PrePaddingSeconds: 120,
      PostPaddingSeconds: 300,
    },
  ]
}

function createInitialLiveTvSeriesTimers(): LiveTvSeriesTimerInfo[] {
  return [
    {
      Id: 'stimer-demo-01',
      ChannelId: 'ch-demo-01',
      Name: '新闻联播每日连录',
      Overview: '自动按 EPG 节目单匹配并录制最新一期节目',
      RecordAnyTime: false,
      RecordAnyChannel: false,
      RecordNewOnly: true,
      Days: ['Monday', 'Tuesday', 'Wednesday', 'Thursday', 'Friday', 'Saturday', 'Sunday'],
      PrePaddingSeconds: 60,
      PostPaddingSeconds: 180,
    },
  ]
}

function createInitialLiveTvChannelMappings(): LiveTvChannelMapping[] {
  return [
    {
      ProviderId: 'epg-demo-01',
      TunerChannelId: 'ch-demo-01',
      TunerChannelName: 'CCTV-1 综合高清',
      ProviderChannelId: 'cctv1.cn',
      ProviderChannelName: 'CCTV-1 HD (XMLTV)',
    },
    {
      ProviderId: 'epg-demo-01',
      TunerChannelId: 'ch-demo-02',
      TunerChannelName: 'CCTV-6 电影频道',
      ProviderChannelId: 'cctv6.cn',
      ProviderChannelName: 'CCTV-6 Movies (XMLTV)',
    },
  ]
}

function createInitialLiveTvRecordings(): LiveTvRecordingInfo[] {
  const start = new Date(Date.now() - 26 * 3600_000)
  const end = new Date(Date.now() - 24 * 3600_000)
  return [
    {
      Id: 'rec-demo-01',
      ChannelId: 'ch-demo-01',
      ChannelName: 'CCTV-1 综合高清',
      Name: '新闻联播（录制回看）',
      Overview: '已完成录制的示范电视节目',
      StartDate: start.toISOString(),
      EndDate: end.toISOString(),
      Status: 'Completed',
      Path: '/data/recordings/cctv1-news-demo.ts',
    },
  ]
}

function sanitizeWebhookForResponse(w: WebhookInfo): WebhookInfo {
  const { Secret: _secret, ...rest } = w
  return {
    ...rest,
    HasSecret: Boolean(w.Secret || w.HasSecret),
    Events: [...w.Events],
  }
}

function validateHttpUrl(rawUrl: string, label: string): string {
  const trimmed = rawUrl.trim()
  if (!trimmed) {
    throw new ApiError(400, `${label}不能为空`)
  }
  let parsed: URL
  try {
    parsed = new URL(trimmed)
  } catch {
    throw new ApiError(400, `${label}格式无效，必须为合法的 http:// 或 https:// 地址`)
  }
  if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
    throw new ApiError(400, `${label}必须使用 http:// 或 https:// 协议`)
  }
  return trimmed
}

function isSensitivePluginConfigKey(key: string): boolean {
  const lower = key.trim().toLowerCase()
  return (
    lower === 'api_key' ||
    lower === 'apikey' ||
    lower === 'tmdb_api_key' ||
    lower === 'tvdb_api_key' ||
    lower === 'opensubtitles_api_key' ||
    lower === 'pin' ||
    lower === 'tvdb_pin' ||
    lower === 'secret' ||
    lower === 'token' ||
    lower === 'access_token' ||
    lower === 'accesstoken' ||
    lower === 'password' ||
    lower === 'cookie' ||
    lower === 'credential' ||
    lower === 'authorization' ||
    lower === 'bot_token' ||
    lower.endsWith('_secret') ||
    lower.endsWith('_token') ||
    lower.endsWith('_key') ||
    lower.endsWith('_cookie') ||
    lower.endsWith('secret') ||
    lower.endsWith('token') ||
    lower.endsWith('apikey') ||
    lower.endsWith('password') ||
    lower.endsWith('cookie')
  )
}

function normalizePluginConfigKeyLookup(key: string): string {
  return key.trim().toLowerCase().replace(/_/g, '')
}

function isPluginUrlOrHostConfigKey(key: string): boolean {
  const norm = normalizePluginConfigKeyLookup(key)
  if (!norm || norm === 'imagebaseurl' || norm.endsWith('imagebaseurl')) {
    return false
  }
  if (
    norm === 'baseurl' ||
    norm === 'endpoint' ||
    norm === 'apiurl' ||
    norm === 'serverurl' ||
    norm === 'url' ||
    norm === 'host' ||
    norm === 'apihost' ||
    norm === 'basehost' ||
    norm === 'endpointurl'
  ) {
    return true
  }
  return norm.endsWith('url') || norm.endsWith('endpoint') || norm.endsWith('host')
}

const DEMO_PLUGIN_DEFAULT_BASE_URLS: Record<string, string> = {
  'ambra.builtin.opensubtitles': 'https://api.opensubtitles.com/api/v1',
  'ambra.builtin.assrt': 'https://api.assrt.net/v1',
  'ambra.builtin.zimuku': 'https://srtku.com',
  'ambra.builtin.subhd': 'https://subhd.tv',
  'ambra.builtin.douban': 'https://frodo.douban.com/api/v2',
  'ambra.builtin.bangumi': 'https://api.bgm.tv/v0',
  'ambra.builtin.fanart': 'https://webservice.fanart.tv/v3',
  'ambra.metadata.tmdb': 'https://api.themoviedb.org/3',
  'ambra.builtin.tvdb': 'https://api4.thetvdb.com/v4',
  'ambra.metadata.tvdb': 'https://api4.thetvdb.com/v4',
}

function extractPluginUrlOriginInfo(val: unknown): { host: string; protocol: string } {
  if (typeof val !== 'string') return { host: '', protocol: '' }
  const trimmed = val.trim()
  if (!trimmed) return { host: '', protocol: '' }
  try {
    const parsed = new URL(trimmed)
    if (parsed.host) {
      return {
        host: parsed.host.toLowerCase(),
        protocol: parsed.protocol.toLowerCase(),
      }
    }
  } catch {
    if (!trimmed.includes('://') && !/[\s/]/.test(trimmed)) {
      return { host: trimmed.toLowerCase(), protocol: '' }
    }
  }
  return { host: '', protocol: '' }
}

function seedPluginDefaultBaseUrl(
  prev: Record<string, unknown>,
  defaultBaseUrl: string,
): Record<string, unknown> {
  if (!defaultBaseUrl) return prev
  let hasNonEmptyBaseUrl = false
  const out: Record<string, unknown> = {}
  for (const [k, v] of Object.entries(prev)) {
    if (normalizePluginConfigKeyLookup(k) === 'baseurl') {
      if (typeof v === 'string' && v.trim() !== '') {
        hasNonEmptyBaseUrl = true
        out[k] = v
      }
      continue
    }
    out[k] = v
  }
  if (!hasNonEmptyBaseUrl) {
    out.base_url = defaultBaseUrl
  }
  return out
}

function pluginConfigUrlHostChanged(
  prev: Record<string, unknown>,
  incoming: Record<string, unknown>,
): boolean {
  const prevByNorm = new Map<string, unknown>()
  for (const [k, v] of Object.entries(prev)) {
    prevByNorm.set(normalizePluginConfigKeyLookup(k), v)
  }
  for (const [k, v] of Object.entries(incoming)) {
    if (!isPluginUrlOrHostConfigKey(k)) continue
    const norm = normalizePluginConfigKeyLookup(k)
    const oldInfo = prevByNorm.has(norm)
      ? extractPluginUrlOriginInfo(prevByNorm.get(norm))
      : { host: '', protocol: '' }
    const newInfo = extractPluginUrlOriginInfo(v)
    if (newInfo.host !== oldInfo.host) {
      return true
    }
    if (oldInfo.protocol === 'https:' && newInfo.protocol !== 'https:') {
      return true
    }
  }
  return false
}

function maskPluginConfigForResponse(cfg: Record<string, unknown>): Record<string, unknown> {
  const masked: Record<string, unknown> = {}
  for (const [key, val] of Object.entries(cfg)) {
    if (isSensitivePluginConfigKey(key) && typeof val === 'string' && val.trim() !== '') {
      masked[key] = DEMO_MASKED_SECRET
    } else {
      masked[key] = val
    }
  }
  return masked
}

function mergePluginConfigForSave(
  prev: Record<string, unknown>,
  incoming: Record<string, unknown>,
  canonicalPluginId = '',
): Record<string, unknown> {
  const defaultBaseUrl = DEMO_PLUGIN_DEFAULT_BASE_URLS[canonicalPluginId] || ''
  const baselinePrev = seedPluginDefaultBaseUrl(prev, defaultBaseUrl)

  const normalizedIncoming: Record<string, unknown> = {}
  for (const [k, v] of Object.entries(incoming)) {
    if (
      defaultBaseUrl &&
      normalizePluginConfigKeyLookup(k) === 'baseurl' &&
      typeof v === 'string' &&
      v.trim() === ''
    ) {
      normalizedIncoming[k] = defaultBaseUrl
    } else {
      normalizedIncoming[k] = v
    }
  }

  const hostChanged = pluginConfigUrlHostChanged(baselinePrev, normalizedIncoming)
  const effectivePrev: Record<string, unknown> = {}
  for (const [k, v] of Object.entries(baselinePrev)) {
    if (hostChanged && isSensitivePluginConfigKey(k)) continue
    effectivePrev[k] = v
  }

  const prevLowerMap = new Map<string, string>()
  for (const [k, v] of Object.entries(effectivePrev)) {
    if (typeof v === 'string' && v.trim() !== '') {
      prevLowerMap.set(k.toLowerCase(), v)
    }
  }

  const merged: Record<string, unknown> = {}
  const incomingNormKeys = new Set<string>()
  for (const [key, val] of Object.entries(normalizedIncoming)) {
    incomingNormKeys.add(normalizePluginConfigKeyLookup(key))
    if (isSensitivePluginConfigKey(key) && typeof val === 'string') {
      const trimmed = val.trim()
      if (trimmed === DEMO_MASKED_SECRET) {
        const lower = key.toLowerCase()
        const existing =
          (typeof effectivePrev[key] === 'string' && (effectivePrev[key] as string).trim() !== ''
            ? (effectivePrev[key] as string)
            : prevLowerMap.get(lower)) ||
          (lower === 'api_key' || lower === 'apikey' || lower.endsWith('_api_key')
            ? prevLowerMap.get('apikey') || prevLowerMap.get('api_key')
            : undefined) ||
          (lower.includes('pin')
            ? prevLowerMap.get('pin') || prevLowerMap.get('tvdb_pin')
            : undefined)
        merged[key] = existing || ''
      } else if (trimmed === '') {
        merged[key] = ''
      } else {
        merged[key] = trimmed
      }
    } else {
      merged[key] = val
    }
  }

  for (const [key, val] of Object.entries(effectivePrev)) {
    const norm = normalizePluginConfigKeyLookup(key)
    if (!(key in merged) && isPluginUrlOrHostConfigKey(key) && !incomingNormKeys.has(norm)) {
      merged[key] = val
      continue
    }
    if (
      !(key in merged) &&
      isSensitivePluginConfigKey(key) &&
      typeof val === 'string' &&
      val.trim() !== ''
    ) {
      const lower = key.toLowerCase()
      const explicitlyCleared = Object.entries(normalizedIncoming).some(
        ([ik, iv]) =>
          typeof iv === 'string' &&
          iv.trim() === '' &&
          (ik.toLowerCase() === lower ||
            ((lower === 'api_key' || lower === 'apikey' || lower.endsWith('_api_key')) &&
              (ik.toLowerCase() === 'api_key' || ik.toLowerCase() === 'apikey')) ||
            (lower.includes('pin') &&
              (ik.toLowerCase() === 'pin' || ik.toLowerCase() === 'tvdb_pin'))),
      )
      if (!explicitlyCleared) {
        merged[key] = val
      }
    }
  }
  return merged
}

function resolveCanonicalPluginId(pluginId: string): string {
  const lower = pluginId.toLowerCase()
  if (lower === 'ambra.builtin.tmdb') return 'ambra.metadata.tmdb'
  if (lower === 'ambra.metadata.tvdb') return 'ambra.builtin.tvdb'
  if (lower === 'ambra.builtin.strm302' || lower === 'ambra.builtin.strm') {
    return 'ambra.stream.strm302'
  }
  if (lower === 'ambra.builtin.chinese-subtitle' || lower === 'ambra.builtin.subtitle') {
    return 'ambra.subtitle.chinese-variant'
  }
  return pluginId
}

function createInitialDemoWebhooks(): WebhookInfo[] {
  return [
    {
      Id: 'wh-demo-01',
      Name: 'Discord 媒体入库通知',
      Url: 'https://discord.com/api/webhooks/demo/ambra-notify',
      Secret: 'demo-hmac-secret',
      HasSecret: true,
      Format: 'discord',
      Events: ['LibraryChanged', 'PlaybackStart'],
      Enabled: true,
      CreatedAt: Math.floor(Date.now() / 1000) - 86400,
    },
  ]
}

let demoLiveTvTimers: LiveTvTimerInfo[] = createInitialLiveTvTimers()
let demoLiveTvSeriesTimers: LiveTvSeriesTimerInfo[] = createInitialLiveTvSeriesTimers()
let demoLiveTvChannelMappings: LiveTvChannelMapping[] = createInitialLiveTvChannelMappings()
let demoLiveTvRecordings: LiveTvRecordingInfo[] = createInitialLiveTvRecordings()
let demoWebhooks: WebhookInfo[] = createInitialDemoWebhooks()

const DEMO_PARENTAL_RATINGS: ParentalRatingOption[] = [
  { Name: 'G', Value: 1 },
  { Name: 'TV-Y', Value: 1 },
  { Name: 'TV-G', Value: 1 },
  { Name: 'PG', Value: 5 },
  { Name: 'TV-PG', Value: 5 },
  { Name: 'PG-13', Value: 7 },
  { Name: 'TV-14', Value: 8 },
  { Name: 'R', Value: 9 },
  { Name: 'TV-MA', Value: 9 },
  { Name: 'NC-17', Value: 10 },
]

const DEMO_PARENTAL_SCORE_MAP: Record<string, number> = {
  G: 1,
  'TV-Y': 1,
  'TV-G': 1,
  U: 1,
  '0': 1,
  '0+': 1,
  I: 1,
  'FSK-0': 1,
  ALL: 1,
  AL: 1,
  APPROVED: 1,
  PASSED: 1,
  'TV-Y7': 4,
  'TV-Y7-FV': 4,
  '6': 4,
  '6+': 4,
  'FSK-6': 4,
  PG: 5,
  'TV-PG': 5,
  IIA: 5,
  '7+': 5,
  'PG-12': 7,
  PG12: 7,
  'PG-13': 7,
  PG13: 7,
  '12': 7,
  '12A': 7,
  '12+': 7,
  '13+': 7,
  'FSK-12': 7,
  M: 7,
  'TV-14': 8,
  '14A': 8,
  '14+': 8,
  '15': 8,
  '15+': 8,
  IIB: 8,
  'MA15+': 8,
  'MA-15+': 8,
  'R-15': 8,
  R15: 8,
  'R15+': 8,
  R: 9,
  'TV-MA': 9,
  '16': 9,
  '16+': 9,
  '17+': 9,
  '18': 9,
  '18+': 9,
  '18A': 9,
  III: 9,
  'CAT-III': 9,
  M18: 9,
  'FSK-16': 9,
  'FSK-18': 9,
  'R+': 9,
  NR: 9,
  UNRATED: 9,
  'NOT-RATED': 9,
  'NOT RATED': 9,
  'R18+': 9,
  '19': 10,
  '19+': 10,
  'R-18': 10,
  R18: 10,
  'R-18+': 10,
  R21: 10,
  'NC-17': 10,
  NC17: 10,
  AO: 10,
  ADULT: 10,
  EXPLICIT: 10,
  X: 10,
  XXX: 10,
}

function parseParentalRatingValue(raw?: string): number | null {
  if (!raw) return null
  let key = raw.trim().toUpperCase()
  if (!key) return null
  if (key in DEMO_PARENTAL_SCORE_MAP) {
    return DEMO_PARENTAL_SCORE_MAP[key]
  }
  const colonIdx = key.indexOf(':')
  if (colonIdx > 0 && colonIdx < key.length - 1) {
    key = key.slice(colonIdx + 1).trim()
    if (key in DEMO_PARENTAL_SCORE_MAP) {
      return DEMO_PARENTAL_SCORE_MAP[key]
    }
  }
  const norm = key.replace(/[\s_]+/g, '-').replace(/-+/g, '-')
  if (norm in DEMO_PARENTAL_SCORE_MAP) {
    return DEMO_PARENTAL_SCORE_MAP[norm]
  }
  if (norm.startsWith('TV-MA-')) return 9
  if (norm.startsWith('TV-14-')) return 8
  if (norm.startsWith('TV-PG-')) return 5
  if (norm.startsWith('TV-Y7-')) return 4
  if (norm.startsWith('TV-G-') || norm.startsWith('TV-Y-')) return 1
  const matched = DEMO_PARENTAL_RATINGS.find((r) => r.Name.toUpperCase() === key)
  return matched ? matched.Value : 100
}

function createInitialDemoBackups(): BackupFileInfo[] {
  return [
    {
      Name: 'ambra-backup-20261124-030000.zip',
      Path: '/data/config/backups/ambra-backup-20261124-030000.zip',
      Size: 2_621_440,
      DateCreated: new Date(Date.now() - 8 * 3600_000).toISOString(),
    },
    {
      Name: 'ambra-backup-20261123-030000.zip',
      Path: '/data/config/backups/ambra-backup-20261123-030000.zip',
      Size: 2_490_368,
      DateCreated: new Date(Date.now() - 32 * 3600_000).toISOString(),
    },
  ]
}

let demoBackups: BackupFileInfo[] = createInitialDemoBackups()

interface DemoNotificationRecord {
  Id: string
  UserId?: string
  AdminOnly?: boolean
  Date: string
  Name: string
  Description?: string
  Url?: string
  Level: 'Normal' | 'Warning' | 'Error' | string
  defaultRead?: boolean
  readByUsers: Set<string>
}

interface DemoQuickConnectSession extends QuickConnectResult {
  AuthorizedUserId?: string
}

function createInitialDemoNotifications(): DemoNotificationRecord[] {
  const now = Date.now()
  return [
    {
      Id: 'notif-demo-01',
      Date: new Date(now - 15 * 60_000).toISOString(),
      Name: '欢迎体验 Ambra v0.19.15',
      Description: '已上线应用内通知中心、家长控制分级过滤与 Quick Connect 设备授权码登录。',
      Level: 'Normal',
      readByUsers: new Set(),
    },
    {
      Id: 'notif-demo-02',
      Date: new Date(now - 2 * 3600_000).toISOString(),
      Name: '媒体库扫描完成',
      Description: '「电影」与「剧集」媒体库已完成增量扫描，共识别 20 部影片与剧集。',
      Level: 'Normal',
      readByUsers: new Set(),
    },
    {
      Id: 'notif-demo-03',
      Date: new Date(now - 12 * 3600_000).toISOString(),
      Name: '检测到 1 条待复核刮削记录',
      Description: '可在「管理控制台 → 媒体治理」中查看并确认低置信度识别结果。',
      Url: '/admin',
      Level: 'Warning',
      defaultRead: true,
      readByUsers: new Set(),
    },
  ]
}

let demoNotifications: DemoNotificationRecord[] = createInitialDemoNotifications()
let demoQuickConnectSessions = new Map<string, DemoQuickConnectSession>()

const DEMO_TMDB_TRENDING_TMDB_IDS = new Set([
  '693134', // 沙丘 2
  '872585', // 奥本海默
  '157336', // 星际穿越
  '842675', // 流浪地球 2
  '1046090', // 周处除三害
  '1022789', // 头脑特工队 2
  '204541', // 三体
  '1429', // 进击的巨人
  '126308', // 幕府将军
])

const DEMO_DOUBAN_TRENDING_MOVIE_TMDB_IDS = new Set([
  '1046090', // 周处除三害
  '1022789', // 头脑特工队 2
  '838240', // 机器人之梦
  '693134', // 沙丘 2
  '872585', // 奥本海默
  '842675', // 流浪地球 2
])

const DEMO_DOUBAN_TRENDING_TV_TMDB_IDS = new Set([
  '126308', // 幕府将军
  '126506', // 繁花
  '224937', // 漫长的季节
  '204541', // 三体
  '1429', // 进击的巨人
])

const DEMO_DOUBAN_TOP250_TMDB_IDS = new Set([
  '278', // 肖申克的救赎
  '238', // 教父
  '155', // 蝙蝠侠：黑暗骑士
  '10997', // 霸王别姬
  '13', // 阿甘正传
  '27205', // 盗梦空间
  '157336', // 星际穿越
  '129', // 千与千寻
  '872585', // 奥本海默
  '693134', // 沙丘 2
])

const DEMO_IMDB_TOP250_TMDB_IDS = new Set([
  '278',
  '238',
  '155',
  '13',
  '27205',
  '157336',
  '129',
  '872585',
  '693134',
  '335984', // 银翼杀手 2049
])

const demoRevokedTokens = new Set<string>()
const demoPlaylistOwners = new Map<string, string>()
let demoPendingForgotUsername: string | null = null

interface DemoUpdateInfoState {
  CurrentVersion: string
  LatestVersion: string
  UpdateAvailable: boolean
  IgnoredVersion?: string
  ReleaseNotes: string
  ReleaseUrl: string
  AssetUrl: string
  DeploymentType: 'docker' | 'binary'
  PublishedAt: string
  CheckedAt: string
  AutoCheckEnabled: boolean
  UpdateCheckUrl: string
}

interface DemoTotpRecord {
  enabled: boolean
  secret: string
  pendingSecret?: string
  recoveryCodes: string[]
}

interface DemoInviteRecord {
  Code: string
  Label?: string
  CreatedBy: string
  CreatedAt: number
  ExpiresAt: number
  MaxUses: number
  UsedCount: number
}

interface DemoOidcConfigState {
  Enabled: boolean
  ProviderName: string
  Issuer: string
  ClientID: string
  ClientSecret: string
  HasClientSecret: boolean
  RedirectURL: string
  AutoCreateUser: boolean
}

function createInitialDemoUpdateInfo(): DemoUpdateInfoState {
  return {
    CurrentVersion: 'v0.19.15',
    LatestVersion: 'v0.20.0',
    UpdateAvailable: true,
    IgnoredVersion: '',
    ReleaseNotes:
      '### Ambra v0.20.0\n- Admin Update Checker & Playback Reports\n- TOTP 2FA, Invite Links & OIDC SSO\n- Mobile Player Gestures, Photo Lightbox & 2D EPG Guide',
    ReleaseUrl: 'https://github.com/Iky002/Ambra/releases/tag/v0.20.0',
    AssetUrl: 'https://github.com/Iky002/Ambra/releases/download/v0.20.0/ambra-linux-amd64.tar.gz',
    DeploymentType: 'docker',
    PublishedAt: new Date(Date.now() - 2 * 3600_000).toISOString(),
    CheckedAt: new Date().toISOString(),
    AutoCheckEnabled: true,
    UpdateCheckUrl: '',
  }
}

function createInitialDemoInvites(): DemoInviteRecord[] {
  const nowSec = Math.floor(Date.now() / 1000)
  return [
    {
      Code: 'DEMO-INVITE-01',
      Label: 'Demo Guest Pass',
      CreatedBy: 'admin',
      CreatedAt: nowSec - 3600,
      ExpiresAt: nowSec + 72 * 3600,
      MaxUses: 5,
      UsedCount: 1,
    },
  ]
}

function createInitialDemoOidcConfig(): DemoOidcConfigState {
  return {
    Enabled: false,
    ProviderName: 'Authentik SSO',
    Issuer: '',
    ClientID: '',
    ClientSecret: '',
    HasClientSecret: false,
    RedirectURL: '',
    AutoCreateUser: false,
  }
}

let demoUpdateInfo: DemoUpdateInfoState = createInitialDemoUpdateInfo()
const demoTotpByUser = new Map<string, DemoTotpRecord>()
let demoInvites: DemoInviteRecord[] = createInitialDemoInvites()
let demoOidcConfig: DemoOidcConfigState = createInitialDemoOidcConfig()

/**
 * 重置 Demo 内存态数据（供单元测试与演示重置使用）
 */
export function resetDemoStore(): void {
  store = createInitialDemoState()
  demoTraktAccounts.clear()
  demoSimklAccounts.clear()
  demoWeTrakrAccounts.clear()
  demoPendingSimklDevice.clear()
  demoPendingWeTrakrDevice.clear()
  demoTokenUserMap.clear()
  demoRevokedTokens.clear()
  demoPlaylistOwners.clear()
  demoPendingForgotUsername = null
  demoUpdateInfo = createInitialDemoUpdateInfo()
  demoTotpByUser.clear()
  demoInvites = createInitialDemoInvites()
  demoOidcConfig = createInitialDemoOidcConfig()
  seedInitialApiKeys()
  rankingsState = createInitialRankingsState()
  activeDemoScan = null
  demoSetupCompleted = true
  demoDefaultLanguage = 'zh-CN'
  demoRawTmdbApiKey = 'demo_tmdb_v3_key_xxxxxxxx'
  demoServerConfig = createInitialServerConfig()
  demoFfmpegOptions = createInitialFfmpegOptions()
  demoToneMapOptions = createInitialToneMapOptions()
  demoMigrationState = createInitialMigrationState()
  demoOrphans = createInitialDemoOrphans()
  demoReviews = createInitialDemoReviews()
  demoTunerHosts = createInitialTunerHosts()
  demoListingProviders = createInitialListingProviders()
  demoLiveTvChannels = createInitialLiveTvChannels()
  demoLiveTvTimers = createInitialLiveTvTimers()
  demoLiveTvSeriesTimers = createInitialLiveTvSeriesTimers()
  demoLiveTvChannelMappings = createInitialLiveTvChannelMappings()
  demoLiveTvRecordings = createInitialLiveTvRecordings()
  demoSyncJobs = createInitialDemoSyncJobs()
  demoWebhooks = createInitialDemoWebhooks()
  demoBackups = createInitialDemoBackups()
  demoNotifications = createInitialDemoNotifications()
  demoQuickConnectSessions = new Map<string, DemoQuickConnectSession>()
  demoCloudMounts = createInitialDemoCloudMounts()
  demoSmartPlaylists = createInitialDemoSmartPlaylists()
  demoPhotoShares = createInitialDemoPhotoShares()
  ensureDemoArrPlugin()
  demoMediaRequests = createInitialDemoMediaRequests()
  demoMarketplaceRepos = createInitialDemoMarketplaceRepos()
  demoMarketplaceCatalog = createInitialDemoMarketplaceCatalog()
  demoCastDevices = createInitialDemoCastDevices()
  demoCastStatusById = new Map<string, CastPlaybackStatus>()
  demoBookProgressById = new Map<string, BookProgress>()
}

export function getDemoImageUrl(
  itemId: string,
  type: 'Primary' | 'Backdrop' | 'Thumb' | 'Logo' | 'Banner' = 'Primary',
): string {
  const art = store.artById.get(itemId)
  if (art) {
    return type === 'Backdrop' ? art.backdrop : art.poster
  }
  const item = store.items.get(itemId)
  if (item) {
    return makePosterDataUrl({
      title: item.Name,
      subtitle: item.OriginalTitle,
      year: item.ProductionYear,
      palette: ['#1e1b4b', '#312e81', '#f59e0b'],
    })
  }
  return makePosterDataUrl({
    title: 'Ambra',
    subtitle: itemId,
    palette: ['#18181b', '#27272a', '#f59e0b'],
  })
}

export function getDemoFallbackImageUrl(
  itemId: string,
  type: 'Primary' | 'Backdrop' | 'Thumb' | 'Logo' | 'Banner' = 'Primary',
): string {
  const art = store.artById.get(itemId)
  if (art) {
    return type === 'Backdrop'
      ? art.fallbackBackdrop || art.backdrop
      : art.fallbackPoster || art.poster
  }
  return getDemoImageUrl(itemId, type)
}

export function getDemoAudioUrl(_itemId: string): string {
  return makeDemoAudioDataUrl()
}

export function getDemoUserImageUrl(userId: string): string {
  const existing = store.userAvatarById.get(userId)
  if (existing) return existing
  const rec = store.users.find((u) => u.user.Id === userId)
  const avatar = makeAvatarDataUrl(rec?.user.Name || 'U', ['#d97706', '#78350f'])
  store.userAvatarById.set(userId, avatar)
  return avatar
}

/**
 * 中英文及多关键字任意顺序/乱序模糊匹配（覆盖片名 / 原名 / 排序名 / 年份 / 类型 / 演职员 / 所属剧集）
 */
export function matchesFuzzySearch(item: BaseItemDto, rawTerm: string): boolean {
  const trimmed = rawTerm.trim().toLowerCase()
  if (!trimmed) return true

  const haystack = [
    item.Name,
    item.OriginalTitle,
    item.SortName,
    item.SeriesName,
    item.ProductionYear ? String(item.ProductionYear) : '',
    ...(item.Genres || []),
    ...(item.Tags || []),
    ...(item.Studios?.map((s) => s.Name) || []),
    ...(item.People?.map((p) => p.Name) || []),
  ]
    .filter(Boolean)
    .join(' ')
    .toLowerCase()

  const tokens = trimmed.split(/\s+/).filter(Boolean)
  if (tokens.length > 1) {
    return tokens.every((tok) => haystack.includes(tok))
  }

  if (haystack.includes(trimmed)) {
    return true
  }

  const chars = Array.from(trimmed).filter((ch) => !/\s/.test(ch))
  if (chars.length >= 2 && /[\u4e00-\u9fff]/.test(trimmed)) {
    return chars.every((ch) => haystack.includes(ch))
  }

  return false
}

function parseJsonBody(options?: RequestInit): Record<string, unknown> {
  if (!options?.body || typeof options.body !== 'string') return {}
  try {
    const parsed = JSON.parse(options.body)
    return parsed && typeof parsed === 'object' ? (parsed as Record<string, unknown>) : {}
  } catch {
    return {}
  }
}

function pushActivity(
  name: string,
  type: string,
  shortOverview?: string,
  userId?: string,
  severity = 'Info',
): void {
  store.activityLogs.unshift({
    Id: store.nextActivityId++,
    Name: name,
    ShortOverview: shortOverview,
    Type: type,
    Date: new Date().toISOString(),
    UserId: userId,
    Severity: severity,
  })
}

function extractTokenFromAuthHeader(rawHeader: string | null): string | null {
  if (!rawHeader) return null
  const trimmed = rawHeader.trim()
  if (!trimmed) return null
  const tokenParamMatch = trimmed.match(/Token="([^"]+)"/i) || trimmed.match(/Token=([^,\s"]+)/i)
  if (tokenParamMatch?.[1]) {
    return tokenParamMatch[1].trim()
  }
  const bearerMatch = trimmed.match(/^Bearer\s+(.+)$/i)
  if (bearerMatch?.[1]) {
    return bearerMatch[1].trim()
  }
  return null
}

function hasExplicitAuthCredentialHeader(rawHeader: string | null): boolean {
  if (rawHeader === null) return false
  const trimmed = rawHeader.trim()
  if (!trimmed) return false
  if (/Token\s*=/i.test(trimmed)) return true
  if (!/^MediaBrowser\b/i.test(trimmed)) return true
  return false
}

function extractDemoToken(options: RequestInit, qs: URLSearchParams): {
  token: string | null
  fromExplicitHeaderOrQuery: boolean
} {
  const headers = new Headers(options.headers || {})
  const rawAuth = headers.get('Authorization')
  const stdAuthToken = extractTokenFromAuthHeader(rawAuth)
  if (stdAuthToken || hasExplicitAuthCredentialHeader(rawAuth)) {
    return { token: stdAuthToken, fromExplicitHeaderOrQuery: true }
  }
  const rawEmbyAuth = headers.get('X-Emby-Authorization')
  const embyAuthToken = extractTokenFromAuthHeader(rawEmbyAuth)
  if (embyAuthToken || hasExplicitAuthCredentialHeader(rawEmbyAuth)) {
    return { token: embyAuthToken, fromExplicitHeaderOrQuery: true }
  }
  if (headers.has('X-Emby-Token') || headers.has('X-MediaBrowser-Token')) {
    const directHeaderToken =
      headers.get('X-Emby-Token')?.trim() || headers.get('X-MediaBrowser-Token')?.trim() || null
    return { token: directHeaderToken, fromExplicitHeaderOrQuery: true }
  }
  if (qs.has('api_key') || qs.has('ApiKey')) {
    const queryToken = qs.get('api_key')?.trim() || qs.get('ApiKey')?.trim() || null
    return { token: queryToken, fromExplicitHeaderOrQuery: true }
  }
  const stored = getStoredAuth()
  if (stored?.accessToken) {
    return { token: stored.accessToken, fromExplicitHeaderOrQuery: false }
  }
  return { token: null, fromExplicitHeaderOrQuery: false }
}

interface DemoCaller {
  token: string | null
  userId: string
  user?: UserDto
  isAdmin: boolean
  isApiKey?: boolean
}

function resolveDemoCaller(options: RequestInit, qs: URLSearchParams): DemoCaller {
  const unauthenticated: DemoCaller = {
    token: null,
    userId: '',
    user: undefined,
    isAdmin: false,
  }
  const { token, fromExplicitHeaderOrQuery } = extractDemoToken(options, qs)
  if (!token || demoRevokedTokens.has(token)) {
    return unauthenticated
  }

  // 1. 仅精确匹配服务端签发的登录会话 Token
  const mappedUserId = demoTokenUserMap.get(token)
  if (mappedUserId) {
    const rec = store.users.find((u) => u.user.Id === mappedUserId)
    if (rec) {
      return {
        token,
        userId: rec.user.Id,
        user: rec.user,
        isAdmin: Boolean(rec.user.Policy?.IsAdministrator),
      }
    }
    return unauthenticated
  }

  // 2. 仅精确匹配服务端签发且未吊销的管理员 API Key
  for (const apiKey of store.apiKeys) {
    const raw = (apiKey.Id && demoRawApiKeys.get(apiKey.Id)) || apiKey.AccessToken
    if (apiKey.IsActive !== false && raw && raw === token) {
      const adminRec = store.users.find((u) => u.user.Policy?.IsAdministrator) || store.users[0]
      return {
        token,
        userId: adminRec?.user.Id || 'user-demo-admin',
        user: adminRec?.user,
        isAdmin: true,
        isApiKey: true,
      }
    }
  }

  const stored = getStoredAuth()

  // 3. 若显式携带了 Authorization / X-Emby-Token / api_key 凭证但未知或已吊销，
  //    绝不回退到 localStorage 当前登录用户（仅当显式 Token 恰好等于当前有效会话 Token 时允许匹配）
  if (fromExplicitHeaderOrQuery) {
    if (stored && stored.accessToken === token && stored.userId) {
      const rec = store.users.find((u) => u.user.Id === stored.userId)
      if (rec) {
        return {
          token,
          userId: rec.user.Id,
          user: rec.user,
          isAdmin: Boolean(rec.user.Policy?.IsAdministrator),
        }
      }
      if (import.meta.env.MODE === 'test') {
        return {
          token,
          userId: stored.userId,
          user: undefined,
          isAdmin: Boolean(stored.isAdmin),
        }
      }
      return unauthenticated
    }
    return unauthenticated
  }

  // 4. 未显式传入凭证时使用 localStorage 当前会话，并优先从 store.users 读取权威角色（杜绝篡改 localStorage 越权）
  if (stored?.userId && stored.accessToken === token) {
    const rec = store.users.find((u) => u.user.Id === stored.userId)
    if (rec) {
      return {
        token,
        userId: rec.user.Id,
        user: rec.user,
        isAdmin: Boolean(rec.user.Policy?.IsAdministrator),
      }
    }
    // 仅在单元测试模式下兼容虚拟 userId（如 user-admin）；生产/演示构建严格拒绝未知用户
    if (import.meta.env.MODE === 'test') {
      return {
        token,
        userId: stored.userId,
        user: undefined,
        isAdmin: Boolean(stored.isAdmin),
      }
    }
    return unauthenticated
  }

  return unauthenticated
}

function requireDemoAuth(caller: DemoCaller): void {
  if (!caller.token || !caller.userId) {
    throw new ApiError(401, '未登录或登录已过期')
  }
  if (caller.user?.Policy?.IsDisabled) {
    throw new ApiError(403, `账号「${caller.user.Name}」已被管理员禁用`)
  }
}

function requireDemoAdmin(caller: DemoCaller): void {
  requireDemoAuth(caller)
  if (!caller.isAdmin) {
    throw new ApiError(403, '需要管理员权限 (403 Forbidden)')
  }
}

function requireSelfOrAdmin(caller: DemoCaller, targetUserId: string): void {
  if (!targetUserId) return
  requireDemoAuth(caller)
  if (!caller.isAdmin && caller.userId !== targetUserId) {
    throw new ApiError(403, '无权访问或修改其他用户的数据 (403 Forbidden)')
  }
}

function resolveUserDto(userId: string, fallbackCaller: DemoCaller): UserDto | undefined {
  if (userId) {
    const rec = store.users.find((u) => u.user.Id === userId)
    if (rec) return rec.user
  }
  return fallbackCaller.user
}

function getUserDataMap(userId: string): Map<string, UserItemDataDto> {
  const effectiveUserId = userId || 'user-demo-admin'
  let map = store.userDataByUser.get(effectiveUserId)
  if (!map) {
    map = new Map<string, UserItemDataDto>()
    store.userDataByUser.set(effectiveUserId, map)
  }
  return map
}

function ensureUserDataForUser(userId: string, itemId: string): UserItemDataDto {
  const map = getUserDataMap(userId)
  let ud = map.get(itemId)
  if (!ud) {
    ud = {
      PlaybackPositionTicks: 0,
      PlayCount: 0,
      IsFavorite: false,
      Played: false,
    }
    map.set(itemId, ud)
  }
  return ud
}

function getUserDataSnapshot(userId: string, itemId: string): UserItemDataDto {
  const existing = store.userDataByUser.get(userId || 'user-demo-admin')?.get(itemId)
  if (existing) {
    return { ...existing }
  }
  return {
    PlaybackPositionTicks: 0,
    PlayCount: 0,
    IsFavorite: false,
    Played: false,
  }
}

function projectItemForUser(item: BaseItemDto, userId: string): BaseItemDto {
  const uid = userId || 'user-demo-admin'
  const ud = getUserDataSnapshot(uid, item.Id)

  if (item.Type === 'Series') {
    const seasons = store.seasonsBySeries.get(item.Id) || []
    const allEps = seasons.flatMap((s) => store.episodesBySeason.get(s.Id) || [])
    if (allEps.length > 0) {
      const unplayed = allEps.filter((ep) => !getUserDataSnapshot(uid, ep.Id).Played).length
      ud.UnplayedItemCount = unplayed
    }
  } else if (item.Type === 'Season') {
    const eps = store.episodesBySeason.get(item.Id) || []
    if (eps.length > 0) {
      const unplayed = eps.filter((ep) => !getUserDataSnapshot(uid, ep.Id).Played).length
      ud.UnplayedItemCount = unplayed
    }
  }

  return {
    ...item,
    UserData: ud,
  }
}

function getItemLibraryIds(item: BaseItemDto, visited = new Set<string>()): Set<string> {
  const result = new Set<string>()
  if (visited.has(item.Id)) return result
  visited.add(item.Id)

  const knownLibIds = new Set(store.libraries.map((l) => l.ItemId))

  for (const lib of store.libraries) {
    const ids = store.libraryItems.get(lib.ItemId)
    if (ids?.includes(item.Id)) {
      result.add(lib.ItemId)
    }
  }

  const parentCandidates = [item.ParentId, item.SeriesId, item.SeasonId, item.AlbumId].filter(
    (x): x is string => Boolean(x),
  )

  for (const pid of parentCandidates) {
    if (knownLibIds.has(pid)) {
      result.add(pid)
    } else {
      const parentItem = store.items.get(pid)
      if (parentItem) {
        for (const subLib of getItemLibraryIds(parentItem, visited)) {
          result.add(subLib)
        }
      }
    }
  }

  if (result.size === 0 && item.Type === 'MusicArtist' && knownLibIds.has('lib-music')) {
    result.add('lib-music')
  }

  return result
}

function getEffectiveOfficialRating(item: BaseItemDto): string | undefined {
  if (item.OfficialRating && item.OfficialRating.trim()) {
    return item.OfficialRating.trim()
  }
  if (item.SeriesId) {
    const series = store.items.get(item.SeriesId)
    if (series?.OfficialRating && series.OfficialRating.trim()) {
      return series.OfficialRating.trim()
    }
  }
  if (item.ParentId) {
    const parent = store.items.get(item.ParentId)
    if (parent?.OfficialRating && parent.OfficialRating.trim()) {
      return parent.OfficialRating.trim()
    }
  }
  return undefined
}

function getEffectiveItemTags(item: BaseItemDto): Set<string> {
  const set = new Set<string>()
  for (const t of item.Tags || []) {
    if (t && t.trim()) set.add(t.trim().toLowerCase())
  }
  if (item.SeriesId) {
    const series = store.items.get(item.SeriesId)
    for (const t of series?.Tags || []) {
      if (t && t.trim()) set.add(t.trim().toLowerCase())
    }
  }
  if (item.ParentId) {
    const parent = store.items.get(item.ParentId)
    for (const t of parent?.Tags || []) {
      if (t && t.trim()) set.add(t.trim().toLowerCase())
    }
  }
  return set
}

function isUnratedBlockedByPolicy(item: BaseItemDto, blockUnrated: string[]): boolean {
  const blockedTypes = new Set(blockUnrated.map((s) => s.trim().toLowerCase()).filter(Boolean))
  if (blockedTypes.size === 0) return false
  const itemTypeLower = item.Type.toLowerCase()
  if (blockedTypes.has(itemTypeLower)) return true
  if (
    blockedTypes.has('video') &&
    (item.MediaType === 'Video' ||
      ['movie', 'series', 'season', 'episode', 'video', 'trailer', 'extra'].includes(itemTypeLower))
  ) {
    return true
  }
  if (blockedTypes.has('series') && (itemTypeLower === 'season' || itemTypeLower === 'episode')) {
    return true
  }
  return false
}

export function canDemoUserAccessItem(
  user: UserDto | undefined,
  item: BaseItemDto,
  visitedContainer = new Set<string>(),
): boolean {
  const policy = user?.Policy
  if (item.Type === 'Playlist') {
    const ownerId = demoPlaylistOwners.get(item.Id) || item.ParentId
    if (ownerId && !policy?.IsAdministrator && user?.Id !== ownerId) {
      return false
    }
  }
  if (!policy) return true

  // BoxSet / Playlist 容器按子项可见性及自身标签判定
  if (item.Type === 'BoxSet' || item.Type === 'Playlist') {
    if (visitedContainer.has(item.Id)) return true
    visitedContainer.add(item.Id)
    if (policy.BlockedTags && policy.BlockedTags.length > 0) {
      const ownTags = getEffectiveItemTags(item)
      if (policy.BlockedTags.some((bt) => bt.trim() && ownTags.has(bt.trim().toLowerCase()))) {
        return false
      }
    }
    if (item.Type === 'Playlist') {
      return true
    }
    const childIds = store.libraryItems.get(item.Id) || []
    if (childIds.length === 0) {
      return true
    }
    return childIds.some((cid) => {
      const child = store.items.get(cid)
      return child ? canDemoUserAccessItem(user, child, visitedContainer) : false
    })
  }

  // 1. 媒体库白名单 (EnableAllFolders === false)
  if (policy.EnableAllFolders === false) {
    const allowedFolders = new Set(policy.EnabledFolders || [])
    const itemLibs = getItemLibraryIds(item)
    if (itemLibs.size > 0) {
      let hasAllowedLib = false
      for (const libId of itemLibs) {
        if (allowedFolders.has(libId)) {
          hasAllowedLib = true
          break
        }
      }
      if (!hasAllowedLib) return false
    } else {
      return false
    }
  }

  // 2. 未分级内容拦截 (BlockUnratedItems) & 最高分级 (MaxParentalRating)
  const effectiveRating = getEffectiveOfficialRating(item)
  const ratingVal = parseParentalRatingValue(effectiveRating)
  if (ratingVal === null) {
    if (
      Array.isArray(policy.BlockUnratedItems) &&
      policy.BlockUnratedItems.length > 0 &&
      isUnratedBlockedByPolicy(item, policy.BlockUnratedItems)
    ) {
      return false
    }
  } else if (typeof policy.MaxParentalRating === 'number' && ratingVal > policy.MaxParentalRating) {
    return false
  }

  // 3. 屏蔽标签黑名单 (BlockedTags)
  const effectiveTags = getEffectiveItemTags(item)
  if (Array.isArray(policy.BlockedTags) && policy.BlockedTags.length > 0) {
    for (const bt of policy.BlockedTags) {
      const normalized = bt.trim().toLowerCase()
      if (normalized && effectiveTags.has(normalized)) {
        return false
      }
    }
  }

  // 4. 白名单允许标签 (AllowedTags)
  if (Array.isArray(policy.AllowedTags)) {
    const allowedTags = policy.AllowedTags.map((t) => t.trim().toLowerCase()).filter(Boolean)
    if (allowedTags.length > 0) {
      const hasAllowedTag = allowedTags.some((at) => effectiveTags.has(at))
      if (!hasAllowedTag) return false
    }
  }

  return true
}

const VIRTUAL_NON_DISK_DEMO_TYPES = new Set([
  'BoxSet',
  'Playlist',
  'CollectionFolder',
  'MusicArtist',
  'Person',
])

function isVirtualNonDiskDemoType(itemType: string | undefined): boolean {
  return Boolean(itemType && VIRTUAL_NON_DISK_DEMO_TYPES.has(itemType))
}

function filterValidPlaylistMemberIds(
  ids: string[],
  targetUser: UserDto | undefined,
): string[] {
  const result: string[] = []
  const seen = new Set<string>()
  for (const rawId of ids) {
    const id = rawId.trim()
    if (!id || seen.has(id)) continue
    const item = store.items.get(id)
    if (!item) continue
    if (item.Type === 'BoxSet' || item.Type === 'Playlist' || item.Type === 'CollectionFolder') {
      continue
    }
    if (!canDemoUserAccessItem(targetUser, item)) continue
    seen.add(id)
    result.push(id)
  }
  return result
}

function canNonAdminDeleteDemoItem(caller: DemoCaller, item: BaseItemDto): boolean {
  if (!caller.user?.Policy?.EnableContentDeletion) {
    return false
  }
  if (!canDemoUserAccessItem(caller.user, item)) {
    return false
  }
  if (item.Type === 'Playlist') {
    const ownerUserId = demoPlaylistOwners.get(item.Id) || item.ParentId
    return Boolean(caller.userId && ownerUserId && caller.userId === ownerUserId)
  }
  if (isVirtualNonDiskDemoType(item.Type)) {
    return false
  }
  if (item.Type === 'Series') {
    const seasons = store.seasonsBySeries.get(item.Id) || []
    for (const s of seasons) {
      if (!canDemoUserAccessItem(caller.user, s)) return false
      const eps = store.episodesBySeason.get(s.Id) || []
      for (const ep of eps) {
        if (!canDemoUserAccessItem(caller.user, ep)) return false
      }
    }
  } else if (item.Type === 'Season') {
    const eps = store.episodesBySeason.get(item.Id) || []
    for (const ep of eps) {
      if (!canDemoUserAccessItem(caller.user, ep)) return false
    }
  }
  return true
}

function isLibraryAllowedForUser(user: UserDto | undefined, libraryId: string): boolean {
  const policy = user?.Policy
  if (!policy || policy.EnableAllFolders !== false) return true
  return (policy.EnabledFolders || []).includes(libraryId)
}

function getVisibleLibrariesForUser(userId: string): VirtualFolderInfo[] {
  const rec = store.users.find((u) => u.user.Id === userId)
  const policy = rec?.user.Policy
  if (!policy || policy.EnableAllFolders !== false) {
    return store.libraries
  }
  const allowed = new Set(policy.EnabledFolders || [])
  return store.libraries.filter((lib) => allowed.has(lib.ItemId))
}

function libraryToViewDto(lib: VirtualFolderInfo): BaseItemDto {
  return {
    Id: lib.ItemId,
    Name: lib.Name,
    ServerId: DEMO_SERVER_ID,
    Type: 'CollectionFolder',
    CollectionType: lib.CollectionType,
    IsFolder: true,
    ImageTags: { Primary: 'demo-lib' },
  }
}

function sortItems(items: BaseItemDto[], sortBy: string, sortOrder: string): BaseItemDto[] {
  const primary = (sortBy || 'DateCreated').split(',')[0].trim()
  const dir = sortOrder === 'Ascending' ? 1 : -1

  return [...items].sort((a, b) => {
    let cmp = 0
    if (primary === 'SortName' || primary === 'Name') {
      cmp = (a.SortName || a.Name).localeCompare(b.SortName || b.Name, 'zh-Hans-CN')
    } else if (primary === 'ParentIndexNumber' || primary === 'IndexNumber') {
      const discDiff = (a.ParentIndexNumber || 0) - (b.ParentIndexNumber || 0)
      if (discDiff !== 0) {
        cmp = discDiff
      } else {
        const trackDiff = (a.IndexNumber || 0) - (b.IndexNumber || 0)
        cmp =
          trackDiff !== 0
            ? trackDiff
            : (a.SortName || a.Name).localeCompare(b.SortName || b.Name, 'zh-Hans-CN')
      }
    } else if (primary === 'CommunityRating') {
      cmp = (a.CommunityRating || 0) - (b.CommunityRating || 0)
    } else if (primary === 'PremiereDate' || primary === 'ProductionYear') {
      cmp = (a.ProductionYear || 0) - (b.ProductionYear || 0)
    } else if (primary === 'PlayCount') {
      cmp = (a.UserData?.PlayCount || 0) - (b.UserData?.PlayCount || 0)
    } else {
      const ta = a.DateCreated ? Date.parse(a.DateCreated) : 0
      const tb = b.DateCreated ? Date.parse(b.DateCreated) : 0
      cmp = ta - tb
    }
    return cmp * dir
  })
}

function syncTmdbPluginFromServerConfig(): void {
  const prev = store.pluginConfigs.get('ambra.metadata.tmdb') || {}
  store.pluginConfigs.set('ambra.metadata.tmdb', {
    ...prev,
    ApiKey: demoRawTmdbApiKey,
    api_key: demoRawTmdbApiKey,
    Language: demoServerConfig.TMDBLanguage || 'zh-CN',
    language: demoServerConfig.TMDBLanguage || 'zh-CN',
  })
}

function syncStrmPluginFromServerConfig(): void {
  const enabled = Boolean(demoServerConfig.EnableSTRM302)
  const prev = store.pluginConfigs.get('ambra.stream.strm302') || {}
  store.pluginConfigs.set('ambra.stream.strm302', {
    ...prev,
    Enabled: enabled,
    enabled,
    Enable302: enabled,
    enable_302: enabled,
    allowed_loopback_hosts: Array.isArray(prev.allowed_loopback_hosts)
      ? prev.allowed_loopback_hosts
      : [],
  })
  const plugin = store.plugins.find((p) => p.Id === 'ambra.stream.strm302')
  if (plugin) {
    plugin.Enabled = enabled
    plugin.Status = enabled ? 'Active' : 'Disabled'
  }
}

/**
 * 纯前端内存态 Emby Mock 请求引擎。
 * 由 src/api/client.ts 的 embyFetch 在 isDemoMode() === true 时直接调用。
 */
export async function demoFetch<T>(
  path: string,
  options: RequestInit = {},
  requireAuth = true,
): Promise<T> {
  const method = (options.method || 'GET').toUpperCase()
  const url = new URL(path.startsWith('/') ? path : `/${path}`, 'http://ambra.demo')
  const rawPathname = url.pathname
  const pathname =
    rawPathname.startsWith('/api/') || rawPathname.startsWith('/emby/')
      ? rawPathname
      : `/emby${rawPathname}`
  const qs = url.searchParams

  const caller = resolveDemoCaller(options, qs)
  if (requireAuth && !caller.token) {
    throw new ApiError(401, '未登录或登录已过期')
  }
  if (requireAuth && caller.user?.Policy?.IsDisabled) {
    throw new ApiError(403, `账号「${caller.user.Name}」已被管理员禁用`)
  }

  if (pathname === '/emby/Users/Me/Trakt') {
    if (!caller.userId) throw new ApiError(403, 'A personal user session is required')
    const enabled = store.plugins.find((p) => p.Id === 'ambra.builtin.trakt')?.Enabled === true
    if (method === 'DELETE') {
      demoTraktAccounts.delete(caller.userId)
      return undefined as T
    }
    const status: UserTraktStatus = {
      Configured: false,
      ClientId: '',
      AccessTokenConfigured: false,
      ScrobblePlayback: true,
      SyncWatched: true,
      ...demoTraktAccounts.get(caller.userId),
      Enabled: enabled,
    }
    if (method === 'POST') {
      if (!enabled) throw new ApiError(403, 'Trakt is disabled by the administrator')
      const body = parseJsonBody(options)
      const clientId = String(body.ClientId ?? status.ClientId).trim()
      const token = typeof body.AccessToken === 'string' ? body.AccessToken.trim() : undefined
      if (
        !clientId ||
        (token === undefined && (!status.Configured || clientId !== status.ClientId)) ||
        token === '' ||
        token === DEMO_MASKED_SECRET
      ) {
        throw new ApiError(400, 'A valid Client ID and Access Token are required')
      }
      status.ClientId = clientId
      status.Configured = status.AccessTokenConfigured = true
      if (typeof body.ScrobblePlayback === 'boolean') status.ScrobblePlayback = body.ScrobblePlayback
      if (typeof body.SyncWatched === 'boolean') status.SyncWatched = body.SyncWatched
      demoTraktAccounts.set(caller.userId, { ...status })
    }
    return status as T
  }

  if (pathname === '/emby/Users/Me/Simkl') {
    if (!caller.userId) throw new ApiError(403, 'A personal user session is required')
    const enabled = store.plugins.find((p) => p.Id === 'ambra.builtin.simkl')?.Enabled === true
    if (method === 'DELETE') {
      demoSimklAccounts.delete(caller.userId)
      demoPendingSimklDevice.delete(caller.userId)
      return undefined as T
    }
    const status: UserSimklStatus = {
      Configured: false,
      ClientId: '',
      ClientSecretConfigured: false,
      AccessTokenConfigured: false,
      RefreshTokenConfigured: false,
      ScrobblePlayback: true,
      SyncWatched: true,
      ...demoSimklAccounts.get(caller.userId),
      Enabled: enabled,
    }
    if (method === 'POST') {
      if (!enabled) throw new ApiError(403, 'Simkl is disabled by the administrator')
      const body = parseJsonBody(options)
      const clientId = String(body.ClientId ?? status.ClientId).trim()
      const clientSecret = typeof body.ClientSecret === 'string' ? body.ClientSecret.trim() : undefined
      const token = typeof body.AccessToken === 'string' ? body.AccessToken.trim() : undefined
      const refreshToken = typeof body.RefreshToken === 'string' ? body.RefreshToken.trim() : undefined
      if (
        !clientId ||
        (token === undefined && (!status.Configured || clientId !== status.ClientId)) ||
        token === '' ||
        token === DEMO_MASKED_SECRET
      ) {
        throw new ApiError(400, 'A valid Client ID and Access Token are required')
      }
      if (clientSecret === DEMO_MASKED_SECRET) {
        throw new ApiError(400, 'Invalid Client Secret')
      }
      if (refreshToken === DEMO_MASKED_SECRET) {
        throw new ApiError(400, 'Invalid Refresh Token')
      }
      const clientChanged = clientId !== status.ClientId
      if (clientChanged && clientSecret === undefined) {
        status.ClientSecretConfigured = false
      }
      status.ClientId = clientId
      if (clientSecret !== undefined) {
        status.ClientSecretConfigured = clientSecret !== ''
      }
      if (token !== undefined) {
        status.AccessTokenConfigured = true
        if (refreshToken === undefined) {
          status.RefreshTokenConfigured = false
        }
      }
      if (refreshToken !== undefined) {
        status.RefreshTokenConfigured = refreshToken !== ''
      }
      status.Configured = true
      if (typeof body.ScrobblePlayback === 'boolean') status.ScrobblePlayback = body.ScrobblePlayback
      if (typeof body.SyncWatched === 'boolean') status.SyncWatched = body.SyncWatched
      demoSimklAccounts.set(caller.userId, { ...status })
      demoPendingSimklDevice.delete(caller.userId)
    }
    return status as T
  }

  if (pathname === '/emby/Users/Me/Simkl/DeviceCode' && method === 'POST') {
    if (!caller.userId) throw new ApiError(403, 'A personal user session is required')
    const enabled = store.plugins.find((p) => p.Id === 'ambra.builtin.simkl')?.Enabled === true
    if (!enabled) throw new ApiError(403, 'Simkl is disabled by the administrator')
    const body = parseJsonBody(options)
    const existing = demoSimklAccounts.get(caller.userId)
    const clientId = String(body.ClientId ?? existing?.ClientId ?? '').trim()
    const clientSecret = typeof body.ClientSecret === 'string' ? body.ClientSecret.trim() : undefined
    if (!clientId) throw new ApiError(400, 'A valid Client ID is required')
    if (clientSecret === DEMO_MASKED_SECRET) throw new ApiError(400, 'Invalid Client Secret')
    demoPendingSimklDevice.set(caller.userId, {
      clientId,
      hasSecret:
        clientSecret !== undefined
          ? clientSecret !== ''
          : Boolean(existing?.ClientId === clientId && existing?.ClientSecretConfigured),
      scrobble: typeof body.ScrobblePlayback === 'boolean' ? body.ScrobblePlayback : (existing?.ScrobblePlayback ?? true),
      watched: typeof body.SyncWatched === 'boolean' ? body.SyncWatched : (existing?.SyncWatched ?? true),
    })
    const resp: TrackerDeviceCodeResponse = {
      UserCode: 'SMKL-DEMO',
      VerificationUrl: 'https://simkl.com/pin',
      VerificationUrlComplete: 'https://simkl.com/pin?code=SMKL-DEMO',
      ExpiresIn: 600,
      Interval: 5,
    }
    return resp as T
  }

  if (pathname === '/emby/Users/Me/Simkl/DeviceToken' && method === 'POST') {
    if (!caller.userId) throw new ApiError(403, 'A personal user session is required')
    const enabled = store.plugins.find((p) => p.Id === 'ambra.builtin.simkl')?.Enabled === true
    if (!enabled) throw new ApiError(403, 'Simkl is disabled by the administrator')
    const pending = demoPendingSimklDevice.get(caller.userId)
    if (!pending) {
      return { Status: 'expired' } as TrackerDeviceTokenResponse as T
    }
    demoPendingSimklDevice.delete(caller.userId)
    demoSimklAccounts.set(caller.userId, {
      Enabled: true,
      Configured: true,
      ClientId: pending.clientId,
      ClientSecretConfigured: pending.hasSecret,
      AccessTokenConfigured: true,
      RefreshTokenConfigured: true,
      ScrobblePlayback: pending.scrobble,
      SyncWatched: pending.watched,
    })
    return { Status: 'authorized' } as TrackerDeviceTokenResponse as T
  }

  if (pathname === '/emby/Users/Me/WeTrakr') {
    if (!caller.userId) throw new ApiError(403, 'A personal user session is required')
    const enabled = store.plugins.find((p) => p.Id === 'ambra.builtin.wetrakr')?.Enabled === true
    if (method === 'DELETE') {
      demoWeTrakrAccounts.delete(caller.userId)
      demoPendingWeTrakrDevice.delete(caller.userId)
      return undefined as T
    }
    const status: UserWeTrakrStatus = {
      Configured: false,
      ClientId: '',
      AccessTokenConfigured: false,
      RefreshTokenConfigured: false,
      ScrobblePlayback: true,
      SyncWatched: true,
      ...demoWeTrakrAccounts.get(caller.userId),
      Enabled: enabled,
    }
    if (method === 'POST') {
      if (!enabled) throw new ApiError(403, 'WeTrakr is disabled by the administrator')
      const body = parseJsonBody(options)
      const clientId = String(body.ClientId ?? status.ClientId).trim()
      const token = typeof body.AccessToken === 'string' ? body.AccessToken.trim() : undefined
      const refreshToken = typeof body.RefreshToken === 'string' ? body.RefreshToken.trim() : undefined
      if (
        !clientId ||
        (token === undefined && (!status.Configured || clientId !== status.ClientId)) ||
        token === '' ||
        token === DEMO_MASKED_SECRET
      ) {
        throw new ApiError(400, 'A valid Client ID and Access Token are required')
      }
      if (refreshToken === DEMO_MASKED_SECRET) {
        throw new ApiError(400, 'Invalid Refresh Token')
      }
      status.ClientId = clientId
      if (token !== undefined) {
        status.AccessTokenConfigured = true
        if (refreshToken === undefined) {
          status.RefreshTokenConfigured = false
        }
      }
      if (refreshToken !== undefined) {
        status.RefreshTokenConfigured = refreshToken !== ''
      }
      status.Configured = true
      if (typeof body.ScrobblePlayback === 'boolean') status.ScrobblePlayback = body.ScrobblePlayback
      if (typeof body.SyncWatched === 'boolean') status.SyncWatched = body.SyncWatched
      demoWeTrakrAccounts.set(caller.userId, { ...status })
      demoPendingWeTrakrDevice.delete(caller.userId)
    }
    return status as T
  }

  if (pathname === '/emby/Users/Me/WeTrakr/DeviceCode' && method === 'POST') {
    if (!caller.userId) throw new ApiError(403, 'A personal user session is required')
    const enabled = store.plugins.find((p) => p.Id === 'ambra.builtin.wetrakr')?.Enabled === true
    if (!enabled) throw new ApiError(403, 'WeTrakr is disabled by the administrator')
    const body = parseJsonBody(options)
    const existing = demoWeTrakrAccounts.get(caller.userId)
    const clientId = String(body.ClientId ?? existing?.ClientId ?? '').trim()
    if (!clientId) throw new ApiError(400, 'A valid Client ID is required')
    demoPendingWeTrakrDevice.set(caller.userId, {
      clientId,
      scrobble: typeof body.ScrobblePlayback === 'boolean' ? body.ScrobblePlayback : (existing?.ScrobblePlayback ?? true),
      watched: typeof body.SyncWatched === 'boolean' ? body.SyncWatched : (existing?.SyncWatched ?? true),
    })
    const resp: TrackerDeviceCodeResponse = {
      UserCode: 'WTRK-DEMO',
      VerificationUrl: 'https://wetrakr.com/activate',
      VerificationUrlComplete: 'https://wetrakr.com/activate?code=WTRK-DEMO',
      ExpiresIn: 600,
      Interval: 5,
    }
    return resp as T
  }

  if (pathname === '/emby/Users/Me/WeTrakr/DeviceToken' && method === 'POST') {
    if (!caller.userId) throw new ApiError(403, 'A personal user session is required')
    const enabled = store.plugins.find((p) => p.Id === 'ambra.builtin.wetrakr')?.Enabled === true
    if (!enabled) throw new ApiError(403, 'WeTrakr is disabled by the administrator')
    const pending = demoPendingWeTrakrDevice.get(caller.userId)
    if (!pending) {
      return { Status: 'expired' } as TrackerDeviceTokenResponse as T
    }
    demoPendingWeTrakrDevice.delete(caller.userId)
    demoWeTrakrAccounts.set(caller.userId, {
      Enabled: true,
      Configured: true,
      ClientId: pending.clientId,
      AccessTokenConfigured: true,
      RefreshTokenConfigured: true,
      ScrobblePlayback: pending.scrobble,
      SyncWatched: pending.watched,
    })
    return { Status: 'authorized' } as TrackerDeviceTokenResponse as T
  }

  // ==================== 0. 首次运行初始化向导 ====================
  if (pathname === '/api/setup/status' && method === 'GET') {
    const status: SetupStatus = {
      completed: demoSetupCompleted,
      server_name: store.systemInfo.ServerName,
      default_language: demoDefaultLanguage,
      has_users: store.users.length > 0,
      has_tmdb_key: Boolean(demoRawTmdbApiKey),
    }
    return status as T
  }

  if (pathname === '/api/setup/admin' && method === 'POST') {
    if (demoSetupCompleted && !caller.isAdmin) {
      throw new ApiError(403, '初始化向导已完成，仅管理员可修改管理员配置')
    }
    const body = parseJsonBody(options)
    const serverName = String(body.server_name || '').trim()
    const language = String(body.language || '').trim()
    const country = String(body.country || '').trim()
    const username = String(body.username || '').trim()
    const password = String(body.password ?? '')

    if (!username) {
      throw new ApiError(400, '管理员用户名不能为空')
    }
    if (serverName) {
      store.systemInfo.ServerName = serverName
      demoServerConfig.ServerName = serverName
    }
    if (language) {
      demoDefaultLanguage = language
      demoServerConfig.TMDBLanguage = language
      demoServerConfig.PreferredMetadataLanguage = language
    }
    if (country) {
      demoServerConfig.MetadataCountryCode = country
    }

    let rec = store.users.find((u) => u.user.Name.toLowerCase() === username.toLowerCase())
    if (!rec) {
      const id = `user-setup-${Date.now().toString(36)}`
      const newUser: UserDto = {
        Id: id,
        Name: username,
        ServerId: DEMO_SERVER_ID,
        HasPassword: password.length > 0,
        HasConfiguredPassword: password.length > 0,
        PrimaryImageTag: 'demo-user',
        LastActivityDate: new Date().toISOString(),
        Policy: {
          IsAdministrator: true,
          IsDisabled: false,
          EnableAllFolders: true,
          EnabledFolders: [],
          EnableMediaPlayback: true,
          EnableAudioPlaybackTranscoding: true,
          EnableVideoPlaybackTranscoding: true,
          EnablePlaybackRemuxing: true,
          EnableContentDeletion: true,
          EnableContentDownloading: true,
          EnableRemoteAccess: true,
        },
      }
      rec = { user: newUser, password }
      store.users.push(rec)
      store.userAvatarById.set(id, makeAvatarDataUrl(username, ['#d97706', '#78350f']))
    } else {
      rec.password = password
      rec.user.Policy = { ...rec.user.Policy, IsAdministrator: true, IsDisabled: false }
    }

    const token = `demo_tok_setup_${rec.user.Id}_${Date.now().toString(36)}`
    demoTokenUserMap.set(token, rec.user.Id)
    pushActivity(`初始化向导创建管理员「${rec.user.Name}」`, 'UserCreated', '系统初始化', rec.user.Id)
    const result: AuthenticationResult = {
      User: { ...rec.user, Policy: { ...rec.user.Policy } },
      AccessToken: token,
      ServerId: DEMO_SERVER_ID,
      SessionInfo: {
        Id: `sess-${rec.user.Id}`,
        DeviceId: 'dev-demo-web-01',
      },
    }
    return result as T
  }

  if (pathname === '/api/setup/complete' && method === 'POST') {
    if (demoSetupCompleted && !caller.isAdmin) {
      throw new ApiError(403, '需要管理员权限')
    }
    const body = parseJsonBody(options)
    const serverName = String(body.server_name || '').trim()
    const language = String(body.language || '').trim()
    const country = String(body.country || '').trim()
    const tmdbLanguage = String(body.tmdb_language || '').trim()
    if (serverName) {
      store.systemInfo.ServerName = serverName
      demoServerConfig.ServerName = serverName
    }
    if (language) {
      demoDefaultLanguage = language
      demoServerConfig.PreferredMetadataLanguage = language
      if (!tmdbLanguage) {
        demoServerConfig.TMDBLanguage = language
      }
    }
    if (country) {
      demoServerConfig.MetadataCountryCode = country
    }
    if (tmdbLanguage) {
      demoDefaultLanguage = tmdbLanguage
      demoServerConfig.TMDBLanguage = tmdbLanguage
    }
    if (typeof body.tmdb_api_key === 'string' && body.tmdb_api_key.trim()) {
      demoRawTmdbApiKey = body.tmdb_api_key.trim()
      syncTmdbPluginFromServerConfig()
    }
    if (typeof body.enable_strm_302 === 'boolean') {
      demoServerConfig.EnableSTRM302 = body.enable_strm_302
      syncStrmPluginFromServerConfig()
    }
    demoSetupCompleted = true
    store.systemInfo.StartupWizardCompleted = true
    pushActivity('已完成服务器首次运行初始化向导', 'SetupCompleted')
    return { completed: true } as T
  }

  // ==================== 1. 系统配置、转码配置与公开信息 ====================
  if (pathname === '/emby/System/Configuration') {
    requireDemoAdmin(caller)
    if (method === 'GET') {
      const hasKey = demoRawTmdbApiKey.trim().length > 0
      return {
        ...demoServerConfig,
        ServerName: store.systemInfo.ServerName,
        TMDBApiKey: hasKey ? DEMO_MASKED_SECRET : '',
        HasTMDBApiKey: hasKey,
        LocalNetworkSubnets: [...(demoServerConfig.LocalNetworkSubnets || [])],
        TrustedProxies: [...(demoServerConfig.TrustedProxies || [])],
        AllowedOrigins: [...(demoServerConfig.AllowedOrigins || [])],
      } as T
    }
    if (method === 'POST') {
      const body = parseJsonBody(options)
      if (typeof body.ServerName === 'string' && body.ServerName.trim()) {
        const nextName = body.ServerName.trim()
        demoServerConfig.ServerName = nextName
        store.systemInfo.ServerName = nextName
      }
      if (typeof body.TMDBApiKey === 'string') {
        const trimmedKey = body.TMDBApiKey.trim()
        if (trimmedKey !== DEMO_MASKED_SECRET) {
          demoRawTmdbApiKey = trimmedKey
        }
      }
      if (typeof body.TMDBLanguage === 'string' && body.TMDBLanguage.trim()) {
        demoServerConfig.TMDBLanguage = body.TMDBLanguage.trim()
        demoDefaultLanguage = body.TMDBLanguage.trim()
      }
      if (
        typeof body.PreferredMetadataLanguage === 'string' &&
        body.PreferredMetadataLanguage.trim()
      ) {
        demoServerConfig.PreferredMetadataLanguage = body.PreferredMetadataLanguage.trim()
      }
      if (typeof body.MetadataCountryCode === 'string' && body.MetadataCountryCode.trim()) {
        demoServerConfig.MetadataCountryCode = body.MetadataCountryCode.trim()
      }
      if (typeof body.EnableSTRM302 === 'boolean') {
        demoServerConfig.EnableSTRM302 = body.EnableSTRM302
      }
      if (typeof body.PlayedThreshold === 'number') {
        if (body.PlayedThreshold < 0.5 || body.PlayedThreshold > 0.99) {
          throw new ApiError(400, 'PlayedThreshold 必须在 0.50 到 0.99 之间')
        }
        demoServerConfig.PlayedThreshold = body.PlayedThreshold
      }
      if (typeof body.EnableDLNA === 'boolean') {
        demoServerConfig.EnableDLNA = body.EnableDLNA
      }
      if (typeof body.DLNADefaultUserID === 'string') {
        demoServerConfig.DLNADefaultUserID = body.DLNADefaultUserID.trim()
      }
      if (typeof body.EnableQuickConnect === 'boolean') {
        demoServerConfig.EnableQuickConnect = body.EnableQuickConnect
      }
      if (typeof body.EnableLoginUserList === 'boolean') {
        demoServerConfig.EnableLoginUserList = body.EnableLoginUserList
      }
      if (typeof body.EnableRemoteAccess === 'boolean') {
        demoServerConfig.EnableRemoteAccess = body.EnableRemoteAccess
      }
      if (Array.isArray(body.LocalNetworkSubnets)) {
        demoServerConfig.LocalNetworkSubnets = body.LocalNetworkSubnets.map((s) =>
          String(s).trim(),
        ).filter(Boolean)
      }
      if (Array.isArray(body.TrustedProxies)) {
        demoServerConfig.TrustedProxies = body.TrustedProxies.map((s) => String(s).trim()).filter(
          Boolean,
        )
      }
      if (Array.isArray(body.AllowedOrigins)) {
        demoServerConfig.AllowedOrigins = body.AllowedOrigins.map((s) => String(s).trim()).filter(
          Boolean,
        )
      }
      if (typeof body.SimultaneousStreamLimit === 'number') {
        demoServerConfig.SimultaneousStreamLimit = Math.max(
          0,
          Math.floor(body.SimultaneousStreamLimit),
        )
      }
      if (typeof body.RemoteClientBitrateLimit === 'number') {
        demoServerConfig.RemoteClientBitrateLimit = Math.max(
          0,
          Math.floor(body.RemoteClientBitrateLimit),
        )
      }
      syncTmdbPluginFromServerConfig()
      syncStrmPluginFromServerConfig()
      pushActivity('已更新服务器常规与网络设置', 'ServerConfigUpdated', undefined, caller.userId)
      return undefined as T
    }
  }

  if (pathname === '/emby/Encoding/FfmpegOptions') {
    requireDemoAdmin(caller)
    if (method === 'GET') {
      return { ...demoFfmpegOptions } as T
    }
    if (method === 'POST') {
      const body = parseJsonBody(options)
      if (typeof body.HardwareAccelerationMode === 'number') {
        demoFfmpegOptions.HardwareAccelerationMode = body.HardwareAccelerationMode
      }
      if (typeof body.EnableHardwareEncoding === 'boolean') {
        demoFfmpegOptions.EnableHardwareEncoding = body.EnableHardwareEncoding
      }
      if (typeof body.AllowHevcEncoding === 'boolean') {
        demoFfmpegOptions.AllowHevcEncoding = body.AllowHevcEncoding
      }
      if (typeof body.EnableAV1Encoding === 'boolean') {
        demoFfmpegOptions.EnableAV1Encoding = body.EnableAV1Encoding
      }
      if (typeof body.H264Crf === 'number') {
        demoFfmpegOptions.H264Crf = Math.min(51, Math.max(0, Math.round(body.H264Crf)))
      }
      if (typeof body.H264Preset === 'string' && body.H264Preset.trim()) {
        demoFfmpegOptions.H264Preset = body.H264Preset.trim()
      }
      if (typeof body.EnableThrottling === 'boolean') {
        demoFfmpegOptions.EnableThrottling = body.EnableThrottling
      }
      if (typeof body.ThrottleBufferSize === 'number') {
        demoFfmpegOptions.ThrottleBufferSize = Math.max(10, Math.round(body.ThrottleBufferSize))
      }
      if (typeof body.ThrottleHysteresis === 'number') {
        demoFfmpegOptions.ThrottleHysteresis = Math.max(1, Math.round(body.ThrottleHysteresis))
      }
      if (typeof body.EnableSubtitleExtraction === 'boolean') {
        demoFfmpegOptions.EnableSubtitleExtraction = body.EnableSubtitleExtraction
      }
      if (typeof body.TranscodingTempPath === 'string') {
        demoFfmpegOptions.TranscodingTempPath = body.TranscodingTempPath.trim()
        store.systemInfo.TranscodingTempPath =
          demoFfmpegOptions.TranscodingTempPath || '/tmp/ambra-transcode'
      }
      pushActivity('已更新 FFmpeg 转码与硬件加速配置', 'EncodingConfigUpdated', undefined, caller.userId)
      return undefined as T
    }
  }

  if (pathname === '/emby/Encoding/FullToneMapOptions') {
    requireDemoAdmin(caller)
    if (method === 'GET') {
      return { ...demoToneMapOptions } as T
    }
    if (method === 'POST') {
      const body = parseJsonBody(options)
      if (typeof body.EnableToneMapping === 'boolean') {
        demoToneMapOptions.EnableToneMapping = body.EnableToneMapping
      }
      if (typeof body.ToneMappingAlgorithm === 'string' && body.ToneMappingAlgorithm.trim()) {
        demoToneMapOptions.ToneMappingAlgorithm = body.ToneMappingAlgorithm.trim()
      }
      if (typeof body.ToneMappingMode === 'string' && body.ToneMappingMode.trim()) {
        demoToneMapOptions.ToneMappingMode = body.ToneMappingMode.trim()
      }
      if (typeof body.ToneMappingDesat === 'number') {
        demoToneMapOptions.ToneMappingDesat = body.ToneMappingDesat
      }
      if (typeof body.ToneMappingParam === 'number') {
        demoToneMapOptions.ToneMappingParam = body.ToneMappingParam
      }
      if (typeof body.ToneMappingPeak === 'number') {
        demoToneMapOptions.ToneMappingPeak = body.ToneMappingPeak
      }
      pushActivity('已更新 HDR 色调映射配置', 'ToneMapConfigUpdated', undefined, caller.userId)
      return undefined as T
    }
  }

  if (pathname === '/emby/System/Info/Public' && method === 'GET') {
    const pub: PublicSystemInfo = {
      Id: store.systemInfo.Id,
      ServerName: store.systemInfo.ServerName,
      Version: store.systemInfo.Version,
      ProductName: store.systemInfo.ProductName,
      LocalAddress: store.systemInfo.LocalAddress,
    }
    return pub as T
  }

  if (pathname === '/emby/System/Info' && method === 'GET') {
    requireDemoAdmin(caller)
    return { ...store.systemInfo } as T
  }

  if (pathname === '/emby/System/Restart' && method === 'POST') {
    requireDemoAdmin(caller)
    store.systemInfo.HasPendingRestart = true
    pushActivity('管理员触发了服务器重启（Demo 模拟）', 'ServerRestarting', undefined, caller.userId)
    return undefined as T
  }

  if (pathname === '/emby/System/Shutdown' && method === 'POST') {
    requireDemoAdmin(caller)
    store.systemInfo.IsShuttingDown = true
    pushActivity('管理员触发了服务器关闭（Demo 模拟）', 'ServerShuttingDown', undefined, caller.userId)
    return undefined as T
  }

  if (pathname === '/emby/Users/Public' && method === 'GET') {
    if (!demoServerConfig.EnableLoginUserList) {
      return [] as unknown as T
    }
    return store.users
      .filter((u) => !u.user.Policy?.IsDisabled && !u.user.Policy?.IsHidden)
      .map((u) => ({
        ...u.user,
        Configuration: {},
        Policy: { EnabledFolders: [], BlockedTags: [] },
      })) as T
  }

  // ==================== 2. 认证登录 ====================
  if (pathname === '/emby/Users/AuthenticateByName' && method === 'POST') {
    const body = parseJsonBody(options)
    const username = String(body.Username || '').trim()
    const pw = String(body.Pw ?? '')
    const rec = store.users.find(
      (u) => u.user.Name.toLowerCase() === username.toLowerCase(),
    )
    if (!rec) {
      throw new ApiError(401, `用户「${username}」不存在（Demo 内置账号：admin / guest）`)
    }
    if (rec.user.Policy?.IsDisabled) {
      throw new ApiError(403, `账号「${rec.user.Name}」已被管理员禁用`)
    }
    if (rec.password && rec.password !== pw) {
      throw new ApiError(401, '密码错误，请重试')
    }
    const totpRec = demoTotpByUser.get(rec.user.Id)
    if (totpRec?.enabled) {
      const totpCode = String(body.TotpCode || '').trim()
      if (!totpCode) {
        throw new ApiError(401, 'two-factor authentication code required')
      }
      const isSixDigit = /^\d{6}$/.test(totpCode)
      const recoveryIdx = totpRec.recoveryCodes.findIndex(
        (c) => c.toUpperCase() === totpCode.toUpperCase(),
      )
      if (!isSixDigit && recoveryIdx === -1) {
        throw new ApiError(401, 'invalid two-factor authentication code')
      }
      if (recoveryIdx !== -1) {
        totpRec.recoveryCodes.splice(recoveryIdx, 1)
      }
    }

    const now = new Date().toISOString()
    rec.user.LastLoginDate = now
    rec.user.LastActivityDate = now
    const token = `demo_tok_${rec.user.Id}_${Date.now().toString(36)}`
    demoTokenUserMap.set(token, rec.user.Id)
    pushActivity(
      `${rec.user.Name} 登录了 Ambra Serverless Demo`,
      'AuthenticationSucceeded',
      rec.user.Policy?.IsAdministrator ? '角色：管理员' : '角色：普通用户',
      rec.user.Id,
    )

    const result: AuthenticationResult = {
      User: { ...rec.user, Policy: { ...rec.user.Policy } },
      AccessToken: token,
      ServerId: DEMO_SERVER_ID,
      SessionInfo: {
        Id: `sess-${rec.user.Id}`,
        DeviceId: 'dev-demo-web-01',
      },
    }
    return result as T
  }

  if (pathname === '/emby/Sessions/Logout' && method === 'POST') {
    if (caller.token) {
      demoTokenUserMap.delete(caller.token)
      demoRevokedTokens.add(caller.token)
    }
    return undefined as T
  }

  // 忘记密码 & PIN 重置（支持 6 位十六进制 PIN /^[0-9A-Fa-f]{6}$/）
  if (pathname === '/emby/Users/ForgotPassword' && method === 'POST') {
    const body = parseJsonBody(options)
    const entered = String(body.EnteredUsername || '').trim()
    demoPendingForgotUsername = entered || 'admin'
    pushActivity(
      `收到账号「${demoPendingForgotUsername}」的密码重置请求`,
      'ForgotPasswordRequested',
    )
    return {
      Action: 'PinCode',
      PinFile: '/demo-data/passwordreset-demo01.txt',
      PinExpirationDate: new Date(Date.now() + 30 * 60_000).toISOString(),
    } as T
  }

  if (pathname === '/emby/Users/ForgotPassword/Pin' && method === 'POST') {
    const body = parseJsonBody(options)
    const pin = String(body.Pin || '').trim()
    if (!/^[0-9A-Fa-f]{6}$/.test(pin)) {
      throw new ApiError(400, 'PIN 验证码无效，请输入 6 位十六进制字符（Demo 可使用 123456 或 A1B2C3）')
    }
    const targetUsername = (demoPendingForgotUsername || 'admin').trim()
    demoPendingForgotUsername = null
    const rec = store.users.find(
      (u) => u.user.Name.toLowerCase() === targetUsername.toLowerCase(),
    )
    const usersReset: string[] = []
    if (rec) {
      rec.password = ''
      rec.user.HasPassword = false
      rec.user.HasConfiguredPassword = false
      usersReset.push(rec.user.Name)
    }
    pushActivity('已通过 PIN 码完成密码重置（Demo 模式）', 'ForgotPasswordReset')
    return {
      Success: true,
      UsersReset: usersReset.length > 0 ? usersReset : [targetUsername],
    } as T
  }

  // ==================== 3. 用户与权限管理 ====================
  if (pathname === '/emby/Users' && method === 'GET') {
    requireDemoAdmin(caller)
    return store.users.map((u) => ({ ...u.user, Policy: { ...u.user.Policy } })) as T
  }

  if (pathname === '/emby/Users/New' && method === 'POST') {
    requireDemoAdmin(caller)
    const body = parseJsonBody(options)
    const name = String(body.Name || '').trim()
    if (!name) throw new ApiError(400, '用户名不能为空')
    if (store.users.some((u) => u.user.Name.toLowerCase() === name.toLowerCase())) {
      throw new ApiError(409, `用户名「${name}」已存在`)
    }
    const password = String(body.Password ?? '')
    const isAdmin = Boolean(body.IsAdministrator)
    const id = `user-demo-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 6)}`
    const newUser: UserDto = {
      Id: id,
      Name: name,
      ServerId: DEMO_SERVER_ID,
      HasPassword: password.length > 0,
      HasConfiguredPassword: password.length > 0,
      PrimaryImageTag: 'demo-user',
      LastActivityDate: new Date().toISOString(),
      Policy: {
        IsAdministrator: isAdmin,
        IsDisabled: false,
        EnableAllFolders: true,
        EnabledFolders: [],
        EnableMediaPlayback: true,
        EnableAudioPlaybackTranscoding: true,
        EnableVideoPlaybackTranscoding: true,
        EnablePlaybackRemuxing: true,
        EnableContentDeletion: isAdmin,
        EnableContentDownloading: isAdmin,
        EnableRemoteAccess: true,
      },
    }
    store.users.push({ user: newUser, password })
    store.userDataByUser.set(id, new Map())
    store.userAvatarById.set(id, makeAvatarDataUrl(name, ['#7c3aed', '#2e1065']))
    pushActivity(
      `管理员创建了新用户「${name}」`,
      'UserCreated',
      isAdmin ? '管理员权限' : '普通用户',
      caller.userId,
    )
    return { ...newUser } as T
  }

  const userConfigMatch = pathname.match(/^\/emby\/Users\/([^/]+)\/Configuration(?:\/Partial)?$/)
  if (userConfigMatch && method === 'POST') {
    const userId = decodeURIComponent(userConfigMatch[1])
    requireSelfOrAdmin(caller, userId)
    const rec = store.users.find((u) => u.user.Id === userId)
    if (!rec) throw new ApiError(404, '用户不存在')
    const patch = parseJsonBody(options) as Record<string, unknown>
    if ('UITheme' in patch && patch.UITheme !== undefined && patch.UITheme !== null) {
      if (typeof patch.UITheme !== 'string') {
        throw new ApiError(400, 'invalid UITheme value')
      }
      const norm = patch.UITheme.trim().toLowerCase()
      if (norm !== '' && !/^[a-z0-9-]{1,40}$/.test(norm)) {
        throw new ApiError(400, 'invalid UITheme value')
      }
      patch.UITheme = norm
    }
    const isPartial = pathname.endsWith('/Partial')
    rec.user.Configuration = isPartial
      ? { ...rec.user.Configuration, ...patch }
      : { ...patch }
    return undefined as T
  }

  const userPolicyMatch = pathname.match(/^\/emby\/Users\/([^/]+)\/Policy$/)
  if (userPolicyMatch && method === 'POST') {
    requireDemoAdmin(caller)
    const userId = decodeURIComponent(userPolicyMatch[1])
    const rec = store.users.find((u) => u.user.Id === userId)
    if (!rec) throw new ApiError(404, '用户不存在')
    const rawBody = parseJsonBody(options)
    const patch = rawBody as UserPolicy
    const nextPolicy: UserPolicy = { ...rec.user.Policy, ...patch }

    // 显式传 null/空串，或完整表单提交（含 EnableAllFolders）但省略了 MaxParentalRating 时清除分级限制；
    // 仅局部更新 BlockedTags / AllowedTags 等单字段时，绝不误删已有的 MaxParentalRating！
    if (
      ('MaxParentalRating' in rawBody &&
        (rawBody.MaxParentalRating === null ||
          rawBody.MaxParentalRating === undefined ||
          rawBody.MaxParentalRating === '')) ||
      (!('MaxParentalRating' in rawBody) && 'EnableAllFolders' in rawBody)
    ) {
      delete nextPolicy.MaxParentalRating
    }
    rec.user.Policy = nextPolicy
    pushActivity(`已更新用户「${rec.user.Name}」的权限策略`, 'UserPolicyUpdated', undefined, caller.userId)
    return undefined as T
  }

  const userPasswordMatch = pathname.match(/^\/emby\/Users\/([^/]+)\/Password$/)
  if (userPasswordMatch && method === 'POST') {
    const userId = decodeURIComponent(userPasswordMatch[1])
    requireSelfOrAdmin(caller, userId)
    const rec = store.users.find((u) => u.user.Id === userId)
    if (!rec) throw new ApiError(404, '用户不存在')
    const body = parseJsonBody(options)
    if (!caller.isAdmin && rec.password) {
      const currentPw = String(body.CurrentPw ?? '')
      if (currentPw !== rec.password) {
        throw new ApiError(401, '当前密码不正确')
      }
    }
    if (body.ResetPassword) {
      rec.password = ''
      rec.user.HasPassword = false
      rec.user.HasConfiguredPassword = false
    } else {
      const nextPw = String(body.NewPw ?? '')
      rec.password = nextPw
      rec.user.HasPassword = nextPw.length > 0
      rec.user.HasConfiguredPassword = nextPw.length > 0
    }
    pushActivity(`已更新用户「${rec.user.Name}」的登录密码`, 'UserPasswordChanged', undefined, caller.userId)
    return undefined as T
  }

  const userImageMatch = pathname.match(/^\/emby\/Users\/([^/]+)\/Images\/Primary(?:\/0)?$/)
  if (userImageMatch) {
    const userId = decodeURIComponent(userImageMatch[1])
    requireSelfOrAdmin(caller, userId)
    const rec = store.users.find((u) => u.user.Id === userId)
    if (!rec) throw new ApiError(404, '用户不存在')
    if (method === 'POST') {
      const headers = new Headers(options?.headers || {})
      const contentType = headers.get('Content-Type') || 'image/jpeg'
      const rawBody = typeof options?.body === 'string' ? options.body : ''
      const dataUrl = rawBody.startsWith('data:')
        ? rawBody
        : `data:${contentType};base64,${rawBody}`
      store.userAvatarById.set(userId, dataUrl)
      rec.user.PrimaryImageTag = `avatar-${Date.now().toString(36)}`
      pushActivity(`用户「${rec.user.Name}」更新了个人头像`, 'UserImageUpdated', undefined, caller.userId)
      return undefined as T
    }
    if (method === 'DELETE') {
      store.userAvatarById.delete(userId)
      delete rec.user.PrimaryImageTag
      pushActivity(`用户「${rec.user.Name}」移除了个人头像`, 'UserImageDeleted', undefined, caller.userId)
      return undefined as T
    }
  }

  // ==================== 4. 媒体视图 / 首页 / 列表 / 详情 ====================
  const userViewsMatch = pathname.match(/^\/emby\/Users\/([^/]+)\/Views$/)
  if (userViewsMatch && method === 'GET') {
    const userId = decodeURIComponent(userViewsMatch[1])
    requireSelfOrAdmin(caller, userId)
    const visible = getVisibleLibrariesForUser(userId).map(libraryToViewDto)
    const res: QueryResult<BaseItemDto> = {
      Items: visible,
      TotalRecordCount: visible.length,
    }
    return res as T
  }

  const userResumeMatch = pathname.match(/^\/emby\/Users\/([^/]+)\/Items\/Resume$/)
  if (userResumeMatch && method === 'GET') {
    const userId = decodeURIComponent(userResumeMatch[1])
    requireSelfOrAdmin(caller, userId)
    const targetUser = resolveUserDto(userId, caller)
    const limit = Number(qs.get('Limit') || 12)
    const resumable = Array.from(store.items.values())
      .filter((it) => it.Type === 'Movie' || it.Type === 'Episode')
      .filter((it) => canDemoUserAccessItem(targetUser, it))
      .map((it) => projectItemForUser(it, userId))
      .filter(
        (it) =>
          (it.UserData?.PlaybackPositionTicks || 0) > 0 &&
          !it.UserData?.Played,
      )
      .sort((a, b) => {
        const ta = a.UserData?.LastPlayedDate ? Date.parse(a.UserData.LastPlayedDate) : 0
        const tb = b.UserData?.LastPlayedDate ? Date.parse(b.UserData.LastPlayedDate) : 0
        return tb - ta
      })
      .slice(0, limit)
    return { Items: resumable, TotalRecordCount: resumable.length } as T
  }

  const userLatestMatch = pathname.match(/^\/emby\/Users\/([^/]+)\/Items\/Latest$/)
  if (userLatestMatch && method === 'GET') {
    const userId = decodeURIComponent(userLatestMatch[1])
    requireSelfOrAdmin(caller, userId)
    const targetUser = resolveUserDto(userId, caller)
    const parentId = qs.get('ParentId') || ''
    const limit = Number(qs.get('Limit') || 16)
    if (
      parentId &&
      store.libraries.some((l) => l.ItemId === parentId) &&
      !isLibraryAllowedForUser(targetUser, parentId)
    ) {
      return [] as unknown as T
    }
    let list: BaseItemDto[] = []
    if (parentId && store.libraryItems.has(parentId)) {
      list = (store.libraryItems.get(parentId) || [])
        .map((id) => store.items.get(id))
        .filter((it): it is BaseItemDto => Boolean(it))
    } else {
      list = Array.from(store.items.values()).filter(
        (it) => it.Type === 'Movie' || it.Type === 'Series',
      )
    }
    const filtered = list
      .filter((it) => canDemoUserAccessItem(targetUser, it))
      .map((it) => projectItemForUser(it, userId))
    return sortItems(filtered, 'DateCreated', 'Descending').slice(0, limit) as T
  }

  if (pathname === '/emby/Tags' && method === 'GET') {
    const qUserId = qs.get('UserId') || caller.userId
    if (qs.get('UserId')) requireSelfOrAdmin(caller, qUserId)
    const targetUser = resolveUserDto(qUserId, caller)
    const parentId = qs.get('ParentId') || ''
    if (
      parentId &&
      store.libraries.some((l) => l.ItemId === parentId) &&
      !isLibraryAllowedForUser(targetUser, parentId)
    ) {
      return { Items: [], TotalRecordCount: 0 } as T
    }
    const pool = (
      parentId && store.libraryItems.has(parentId)
        ? (store.libraryItems.get(parentId) || [])
            .map((id) => store.items.get(id))
            .filter((it): it is BaseItemDto => Boolean(it))
        : Array.from(store.items.values())
    ).filter((it) => canDemoUserAccessItem(targetUser, it))

    const tagSet = new Set<string>()
    for (const it of pool) {
      for (const t of it.Tags || []) {
        if (t) tagSet.add(t)
      }
    }
    const items = Array.from(tagSet)
      .sort((a, b) => a.localeCompare(b, 'zh-Hans-CN'))
      .map((name) => ({ Name: name, Id: `tag-${name}` }))
    return { Items: items, TotalRecordCount: items.length } as T
  }

  if (pathname === '/emby/Genres' && method === 'GET') {
    const qUserId = qs.get('UserId') || caller.userId
    if (qs.get('UserId')) requireSelfOrAdmin(caller, qUserId)
    const targetUser = resolveUserDto(qUserId, caller)
    const parentId = qs.get('ParentId') || ''
    if (
      parentId &&
      store.libraries.some((l) => l.ItemId === parentId) &&
      !isLibraryAllowedForUser(targetUser, parentId)
    ) {
      return { Items: [], TotalRecordCount: 0 } as T
    }
    const pool = (
      parentId && store.libraryItems.has(parentId)
        ? (store.libraryItems.get(parentId) || [])
            .map((id) => store.items.get(id))
            .filter((it): it is BaseItemDto => Boolean(it))
        : Array.from(store.items.values())
    ).filter((it) => canDemoUserAccessItem(targetUser, it))

    const genreSet = new Set<string>()
    for (const it of pool) {
      for (const g of it.Genres || []) {
        if (g) genreSet.add(g)
      }
    }
    const items = Array.from(genreSet)
      .sort((a, b) => a.localeCompare(b, 'zh-Hans-CN'))
      .map((name) => ({ Name: name, Id: `genre-${name}` }))
    return { Items: items, TotalRecordCount: items.length } as T
  }

  if (pathname === '/emby/Years' && method === 'GET') {
    const qUserId = qs.get('UserId') || caller.userId
    if (qs.get('UserId')) requireSelfOrAdmin(caller, qUserId)
    const targetUser = resolveUserDto(qUserId, caller)
    const parentId = qs.get('ParentId') || ''
    if (
      parentId &&
      store.libraries.some((l) => l.ItemId === parentId) &&
      !isLibraryAllowedForUser(targetUser, parentId)
    ) {
      return { Items: [], TotalRecordCount: 0 } as T
    }
    const pool = (
      parentId && store.libraryItems.has(parentId)
        ? (store.libraryItems.get(parentId) || [])
            .map((id) => store.items.get(id))
            .filter((it): it is BaseItemDto => Boolean(it))
        : Array.from(store.items.values())
    ).filter((it) => canDemoUserAccessItem(targetUser, it))

    const yearSet = new Set<number>()
    for (const it of pool) {
      if (it.ProductionYear) yearSet.add(it.ProductionYear)
    }
    const items = Array.from(yearSet)
      .sort((a, b) => b - a)
      .map((y) => ({ Name: String(y), Id: `year-${y}` }))
    return { Items: items, TotalRecordCount: items.length } as T
  }

  if (
    (pathname === '/emby/Items/Filters' || pathname === '/emby/Items/Filters2') &&
    method === 'GET'
  ) {
    const isV2 = pathname.endsWith('/Filters2')
    const qUserId = qs.get('UserId') || caller.userId
    if (qs.get('UserId')) requireSelfOrAdmin(caller, qUserId)
    const targetUser = resolveUserDto(qUserId, caller)
    const parentId = qs.get('ParentId') || ''
    const includeTypesRaw = qs.get('IncludeItemTypes') || ''
    const includeTypes = includeTypesRaw
      ? new Set(includeTypesRaw.split(',').map((s) => s.trim()))
      : null

    let pool: BaseItemDto[] =
      parentId &&
      store.libraries.some((l) => l.ItemId === parentId) &&
      !isLibraryAllowedForUser(targetUser, parentId)
        ? []
        : parentId && store.libraryItems.has(parentId)
          ? (store.libraryItems.get(parentId) || [])
              .map((id) => store.items.get(id))
              .filter((it): it is BaseItemDto => Boolean(it))
          : Array.from(store.items.values())

    pool = pool.filter((it) => canDemoUserAccessItem(targetUser, it))
    if (includeTypes) {
      pool = pool.filter((it) => includeTypes.has(it.Type))
    }

    const genreSet = new Set<string>()
    const tagSet = new Set<string>()
    const yearSet = new Set<number>()
    const studioSet = new Set<string>()
    const ratingSet = new Set<string>()

    for (const it of pool) {
      for (const g of it.Genres || []) {
        if (g) genreSet.add(g)
      }
      for (const t of it.Tags || []) {
        if (t) tagSet.add(t)
      }
      if (it.ProductionYear) yearSet.add(it.ProductionYear)
      for (const st of it.Studios || []) {
        if (st?.Name) studioSet.add(st.Name)
      }
      if (it.OfficialRating) ratingSet.add(it.OfficialRating)
    }

    const genres = Array.from(genreSet).sort((a, b) => a.localeCompare(b, 'zh-Hans-CN'))
    const tags = Array.from(tagSet).sort((a, b) => a.localeCompare(b, 'zh-Hans-CN'))
    const years = Array.from(yearSet).sort((a, b) => b - a)
    const studios = Array.from(studioSet).sort((a, b) => a.localeCompare(b, 'zh-Hans-CN'))
    const officialRatings = Array.from(ratingSet).sort((a, b) => a.localeCompare(b, 'en'))

    if (isV2) {
      return {
        Genres: genres.map((name) => ({ Name: name, Id: `genre-${name}` })),
        Tags: tags,
        Years: years,
        Studios: studios.map((name) => ({ Name: name, Id: `studio-${name}` })),
        OfficialRatings: officialRatings,
      } as T
    }

    return {
      Genres: genres,
      Tags: tags,
      Years: years,
      Studios: studios,
      OfficialRatings: officialRatings,
    } as T
  }

  const userItemsMatch = pathname.match(/^\/emby\/Users\/([^/]+)\/Items$/)
  const isGlobalItemsQuery = pathname === '/emby/Items'
  if ((userItemsMatch || isGlobalItemsQuery) && method === 'GET') {
    const targetUserId = userItemsMatch
      ? decodeURIComponent(userItemsMatch[1])
      : qs.get('UserId') || caller.userId
    if (userItemsMatch || qs.get('UserId')) {
      requireSelfOrAdmin(caller, targetUserId)
    }
    const targetUser = resolveUserDto(targetUserId, caller)
    const parentId = qs.get('ParentId') || ''
    const includeTypesRaw = qs.get('IncludeItemTypes') || ''
    const includeTypes = includeTypesRaw
      ? new Set(includeTypesRaw.split(',').map((s) => s.trim()))
      : null
    const filters = (qs.get('Filters') || '').split(',').filter(Boolean)
    const genresParam = (qs.get('Genres') || '')
      .split(/[|,]/)
      .map((s) => s.trim().toLowerCase())
      .filter(Boolean)
    const yearsParam = (qs.get('Years') || '')
      .split(/[|,]/)
      .map((s) => s.trim())
      .filter(Boolean)
    const tagsParam = (qs.get('Tags') || '')
      .split(/[|,]/)
      .map((s) => s.trim().toLowerCase())
      .filter(Boolean)
    const studiosParam = (qs.get('Studios') || '')
      .split(/[|,]/)
      .map((s) => s.trim().toLowerCase())
      .filter(Boolean)
    const personIdsParam = (qs.get('PersonIds') || '')
      .split(/[|,]/)
      .map((s) => s.trim().toLowerCase())
      .filter(Boolean)
    const personParam = (qs.get('Person') || '').trim().toLowerCase()
    const searchTerm = qs.get('SearchTerm') || ''
    const nameStartsWith = (qs.get('NameStartsWith') || '').trim().toLowerCase()
    const nameStartsWithOrGreater = (qs.get('NameStartsWithOrGreater') || '').trim().toLowerCase()
    const nameLessThan = (qs.get('NameLessThan') || '').trim().toLowerCase()
    const sortBy = qs.get('SortBy') || 'DateCreated'
    const sortOrder = qs.get('SortOrder') || 'Descending'
    const startIndex = Number(qs.get('StartIndex') || 0)
    const limit = Number(qs.get('Limit') || 50)

    if (
      parentId &&
      store.libraries.some((l) => l.ItemId === parentId) &&
      !isLibraryAllowedForUser(targetUser, parentId)
    ) {
      return { Items: [], TotalRecordCount: 0 } as T
    }

    let pool: BaseItemDto[]
    if (parentId && store.libraryItems.has(parentId)) {
      const directItems = (store.libraryItems.get(parentId) || [])
        .map((id) => store.items.get(id))
        .filter((it): it is BaseItemDto => Boolean(it))
      const isMusicLibrary =
        parentId === 'lib-music' ||
        store.libraries.find((l) => l.ItemId === parentId)?.CollectionType?.toLowerCase() === 'music'

      if (isMusicLibrary && (includeTypes?.has('Audio') || includeTypes?.has('MusicArtist'))) {
        const seenIds = new Set<string>()
        const expanded: BaseItemDto[] = []
        const pushUnique = (item: BaseItemDto) => {
          if (!seenIds.has(item.Id)) {
            seenIds.add(item.Id)
            expanded.push(item)
          }
        }
        for (const it of directItems) {
          pushUnique(it)
        }
        if (includeTypes.has('Audio')) {
          for (const album of directItems) {
            if (album.Type === 'MusicAlbum' || store.libraryItems.has(album.Id)) {
              const trackIds = store.libraryItems.get(album.Id) || []
              for (const tid of trackIds) {
                const track = store.items.get(tid)
                if (track && track.Type === 'Audio') {
                  pushUnique(track)
                }
              }
              for (const candidate of store.items.values()) {
                if (
                  candidate.Type === 'Audio' &&
                  (candidate.ParentId === album.Id || candidate.AlbumId === album.Id)
                ) {
                  pushUnique(candidate)
                }
              }
            }
          }
        }
        if (includeTypes.has('MusicArtist')) {
          for (const candidate of store.items.values()) {
            if (
              candidate.Type === 'MusicArtist' &&
              (!candidate.ParentId || candidate.ParentId === parentId)
            ) {
              pushUnique(candidate)
            }
          }
        }
        pool = expanded
      } else {
        pool = directItems
      }
    } else if (parentId) {
      pool = []
    } else {
      pool = Array.from(store.items.values())
    }

    pool = pool
      .filter((it) => canDemoUserAccessItem(targetUser, it))
      .map((it) => projectItemForUser(it, targetUserId))

    if (includeTypes) {
      pool = pool.filter((it) => includeTypes.has(it.Type))
    }
    if (filters.includes('IsFavorite')) {
      pool = pool.filter((it) => Boolean(it.UserData?.IsFavorite))
    }
    if (filters.includes('IsPlayed')) {
      pool = pool.filter((it) => Boolean(it.UserData?.Played))
    }
    if (filters.includes('IsUnplayed')) {
      pool = pool.filter((it) => !it.UserData?.Played)
    }
    const isLikedParam = qs.get('IsLiked')?.toLowerCase()
    const filterLiked =
      filters.includes('IsLiked') ||
      filters.includes('Likes') ||
      filters.includes('IsLikes') ||
      isLikedParam === 'true'
    if (filterLiked) {
      pool = pool.filter((it) => it.UserData?.Likes === true)
    } else if (isLikedParam === 'false') {
      pool = pool.filter((it) => it.UserData?.Likes !== true)
    }
    if (genresParam.length > 0) {
      pool = pool.filter((it) =>
        (it.Genres || []).some((g) => genresParam.includes(g.toLowerCase())),
      )
    }
    if (yearsParam.length > 0) {
      pool = pool.filter(
        (it) => it.ProductionYear != null && yearsParam.includes(String(it.ProductionYear)),
      )
    }
    if (tagsParam.length > 0) {
      pool = pool.filter((it) =>
        (it.Tags || []).some((t) => tagsParam.includes(t.toLowerCase())),
      )
    }
    if (studiosParam.length > 0) {
      pool = pool.filter((it) =>
        (it.Studios || []).some(
          (st) =>
            studiosParam.includes(st.Name.toLowerCase()) ||
            studiosParam.includes(st.Id.toLowerCase()),
        ),
      )
    }
    if (personIdsParam.length > 0) {
      pool = pool.filter((it) =>
        (it.People || []).some((p) => personIdsParam.includes(p.Id.toLowerCase())),
      )
    }
    if (personParam) {
      pool = pool.filter((it) =>
        (it.People || []).some((p) => p.Name.toLowerCase().includes(personParam)),
      )
    }
    if (searchTerm) {
      pool = pool.filter((it) => matchesFuzzySearch(it, searchTerm))
    }
    if (nameStartsWith) {
      pool = pool.filter((it) => {
        const sortKey = getDemoSortKey(it.SortName || it.Name)
        const nameKey = getDemoSortKey(it.Name)
        const rawSort = (it.SortName || it.Name).trim().toLowerCase()
        const rawName = it.Name.trim().toLowerCase()
        return (
          sortKey.startsWith(nameStartsWith) ||
          nameKey.startsWith(nameStartsWith) ||
          rawSort.startsWith(nameStartsWith) ||
          rawName.startsWith(nameStartsWith)
        )
      })
    }
    if (nameStartsWithOrGreater) {
      pool = pool.filter((it) => {
        const sortKey = getDemoSortKey(it.SortName || it.Name)
        return sortKey >= nameStartsWithOrGreater
      })
    }
    if (nameLessThan) {
      pool = pool.filter((it) => {
        const sortKey = getDemoSortKey(it.SortName || it.Name)
        return sortKey.length > 0 && sortKey < nameLessThan
      })
    }

    const sorted = sortItems(pool, sortBy, sortOrder)
    const paged = sorted.slice(startIndex, startIndex + limit)
    const res: QueryResult<BaseItemDto> = {
      Items: paged,
      TotalRecordCount: sorted.length,
    }
    return res as T
  }

  const userSingleItemMatch = pathname.match(/^\/emby\/Users\/([^/]+)\/Items\/([^/]+)$/)
  if (userSingleItemMatch && method === 'GET') {
    const userId = decodeURIComponent(userSingleItemMatch[1])
    const itemId = decodeURIComponent(userSingleItemMatch[2])
    requireSelfOrAdmin(caller, userId)
    const targetUser = resolveUserDto(userId, caller)

    const item = store.items.get(itemId)
    if (item) {
      if (!canDemoUserAccessItem(targetUser, item)) {
        throw new ApiError(403, '受家长控制或媒体库访问权限限制，无权查看该条目')
      }
      return projectItemForUser(item, userId) as T
    }
    const lib = store.libraries.find((l) => l.ItemId === itemId)
    if (lib) {
      if (!isLibraryAllowedForUser(targetUser, lib.ItemId)) {
        throw new ApiError(403, '无权访问该媒体库')
      }
      return libraryToViewDto(lib) as T
    }

    // 若 ID 命中任意可访问作品的演职员，则合成 Person DTO 返回
    let matchedPerson: { Id: string; Name: string; Type: string; PrimaryImageTag?: string } | null =
      null
    const knownTitles: string[] = []
    for (const it of store.items.values()) {
      if (!canDemoUserAccessItem(targetUser, it)) continue
      for (const p of it.People || []) {
        if (p.Id === itemId || p.Name === itemId) {
          if (!matchedPerson) {
            matchedPerson = p
          }
          if (!knownTitles.includes(it.Name)) {
            knownTitles.push(it.Name)
          }
        }
      }
    }
    if (matchedPerson) {
      const personDto: BaseItemDto = {
        Id: matchedPerson.Id,
        Name: matchedPerson.Name,
        ServerId: DEMO_SERVER_ID,
        Type: 'Person',
        Overview:
          knownTitles.length > 0
            ? `${matchedPerson.Name}，当前媒体库中收录其参与的作品共 ${knownTitles.length} 部，包括《${knownTitles.slice(0, 4).join('》《')}》。`
            : `${matchedPerson.Name} 的演职员资料。`,
        ImageTags: matchedPerson.PrimaryImageTag
          ? { Primary: matchedPerson.PrimaryImageTag }
          : undefined,
      }
      return personDto as T
    }

    throw new ApiError(404, `未找到项目 ${itemId}`)
  }

  // ==================== 5. 剧集季、分集与 NextUp ====================
  if (pathname === '/emby/Shows/NextUp' && method === 'GET') {
    const qUserId = qs.get('UserId') || caller.userId
    if (qs.get('UserId')) requireSelfOrAdmin(caller, qUserId)
    const targetUser = resolveUserDto(qUserId, caller)
    const seriesId = qs.get('SeriesId') || ''
    const limit = Number(qs.get('Limit') || 12)
    const targetSeriesIds = seriesId ? [seriesId] : Array.from(store.seasonsBySeries.keys())
    const nextUpList: BaseItemDto[] = []
    for (const sid of targetSeriesIds) {
      const series = store.items.get(sid)
      if (series && !canDemoUserAccessItem(targetUser, series)) continue
      const seasons = store.seasonsBySeries.get(sid) || []
      const allEps = seasons
        .flatMap((s) => store.episodesBySeason.get(s.Id) || [])
        .filter((ep) => canDemoUserAccessItem(targetUser, ep))
        .map((ep) => projectItemForUser(ep, qUserId))
      const nextEp =
        allEps.find((ep) => !ep.UserData?.Played && (ep.UserData?.PlaybackPositionTicks || 0) > 0) ||
        allEps.find((ep) => !ep.UserData?.Played) ||
        allEps[0]
      if (nextEp) nextUpList.push(nextEp)
    }
    const sliced = nextUpList.slice(0, limit)
    return { Items: sliced, TotalRecordCount: nextUpList.length } as T
  }

  const similarMatch = pathname.match(/^\/emby\/Items\/([^/]+)\/Similar$/)
  if (similarMatch && method === 'GET') {
    const itemId = decodeURIComponent(similarMatch[1])
    const qUserId = qs.get('UserId') || caller.userId
    if (qs.get('UserId')) requireSelfOrAdmin(caller, qUserId)
    const targetUser = resolveUserDto(qUserId, caller)
    const limit = Number(qs.get('Limit') || 12)
    const source = store.items.get(itemId)
    if (!source || !canDemoUserAccessItem(targetUser, source)) {
      return { Items: [], TotalRecordCount: 0 } as T
    }
    const srcGenres = new Set((source.Genres || []).map((g) => g.toLowerCase()))
    const candidates = Array.from(store.items.values())
      .filter((it) => it.Id !== itemId && it.Type === source.Type)
      .filter((it) => canDemoUserAccessItem(targetUser, it))
      .map((it) => {
        const overlap = (it.Genres || []).filter((g) => srcGenres.has(g.toLowerCase())).length
        return {
          item: projectItemForUser(it, qUserId),
          score: overlap * 10 + (it.CommunityRating || 0),
        }
      })
      .sort((a, b) => b.score - a.score)
      .slice(0, limit)
      .map((x) => x.item)
    return { Items: candidates, TotalRecordCount: candidates.length } as T
  }

  // ==================== 5b. 合集 (Collections) & 播放列表 (Playlists) CRUD ====================
  if (pathname === '/emby/Collections' && method === 'GET') {
    const qUserId = qs.get('UserId') || caller.userId
    if (qs.get('UserId')) requireSelfOrAdmin(caller, qUserId)
    const targetUser = resolveUserDto(qUserId, caller)
    const startIndex = Number(qs.get('StartIndex') || 0)
    const limit = Number(qs.get('Limit') || 50)

    const collections = Array.from(store.items.values())
      .filter((it) => it.Type === 'BoxSet')
      .filter((it) => canDemoUserAccessItem(targetUser, it))
      .map((col) => {
        const childIds = store.libraryItems.get(col.Id) || []
        const visibleCount = childIds.filter((cid) => {
          const child = store.items.get(cid)
          return child ? canDemoUserAccessItem(targetUser, child) : false
        }).length
        return {
          ...projectItemForUser(col, qUserId),
          ChildCount: visibleCount,
        }
      })

    const paged = collections.slice(startIndex, startIndex + limit)
    return { Items: paged, TotalRecordCount: collections.length } as T
  }

  if (pathname === '/emby/Collections' && method === 'POST') {
    requireDemoAdmin(caller)
    const body = parseJsonBody(options)
    const name = String(qs.get('Name') || body.Name || '').trim()
    if (!name) throw new ApiError(400, '合集名称不能为空')
    const idsRaw = qs.get('Ids') || (Array.isArray(body.Ids) ? body.Ids.join(',') : '')
    const ids = idsRaw
      .split(',')
      .map((s) => s.trim())
      .filter(Boolean)
    const id = `col-demo-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 6)}`
    const dto: BaseItemDto = {
      Id: id,
      Name: name,
      SortName: name.toLowerCase(),
      ServerId: DEMO_SERVER_ID,
      Type: 'BoxSet',
      IsFolder: true,
      ChildCount: ids.length,
      DateCreated: new Date().toISOString(),
    }
    store.items.set(id, dto)
    store.libraryItems.set(id, Array.from(new Set(ids)))
    pushActivity(`已创建合集「${name}」`, 'CollectionCreated', undefined, caller.userId)
    return { Id: id, Name: name } as T
  }

  if (pathname === '/emby/Playlists' && method === 'POST') {
    requireDemoAuth(caller)
    const body = parseJsonBody(options)
    const qUserId = String(qs.get('UserId') || body.UserId || '').trim()
    if (qUserId) requireSelfOrAdmin(caller, qUserId)
    const ownerUserId = qUserId || caller.userId
    const ownerUser = resolveUserDto(ownerUserId, caller)
    const name = String(qs.get('Name') || body.Name || '').trim()
    if (!name) throw new ApiError(400, '播放列表名称不能为空')
    const idsRaw = qs.get('Ids') || (Array.isArray(body.Ids) ? body.Ids.join(',') : '')
    const rawIds = idsRaw
      .split(',')
      .map((s) => s.trim())
      .filter(Boolean)
    const ids = filterValidPlaylistMemberIds(rawIds, ownerUser)
    const id = `pl-demo-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 6)}`
    const dto: BaseItemDto = {
      Id: id,
      Name: name,
      SortName: name.toLowerCase(),
      ServerId: DEMO_SERVER_ID,
      ParentId: ownerUserId,
      Type: 'Playlist',
      MediaType: String(body.MediaType || 'Video'),
      IsFolder: true,
      ChildCount: ids.length,
      DateCreated: new Date().toISOString(),
    }
    store.items.set(id, dto)
    store.libraryItems.set(id, ids)
    demoPlaylistOwners.set(id, ownerUserId)
    pushActivity(`已创建播放列表「${name}」`, 'PlaylistCreated', undefined, caller.userId)
    return { Id: id, Name: name } as T
  }

  const movePlaylistItemMatch = pathname.match(
    /^\/emby\/Playlists\/([^/]+)\/Items\/([^/]+)\/Move\/(-?\d+)$/,
  )
  if (movePlaylistItemMatch && method === 'POST') {
    requireDemoAuth(caller)
    const playlistId = decodeURIComponent(movePlaylistItemMatch[1])
    const itemId = decodeURIComponent(movePlaylistItemMatch[2])
    const newIndexRaw = Number(movePlaylistItemMatch[3])
    const container = store.items.get(playlistId)
    if (!container || container.Type !== 'Playlist') {
      throw new ApiError(404, '播放列表不存在')
    }
    const ownerUserId = demoPlaylistOwners.get(playlistId) || container.ParentId
    if (ownerUserId) {
      requireSelfOrAdmin(caller, ownerUserId)
    } else {
      requireDemoAdmin(caller)
    }
    const list = [...(store.libraryItems.get(playlistId) || [])]
    const fromIdx = list.indexOf(itemId)
    if (fromIdx < 0) {
      throw new ApiError(404, '播放列表中不存在该项目')
    }
    const clampedIndex = Math.max(0, Math.min(list.length - 1, newIndexRaw))
    list.splice(fromIdx, 1)
    list.splice(clampedIndex, 0, itemId)
    store.libraryItems.set(playlistId, list)
    return undefined as T
  }

  const containerItemsMatch = pathname.match(/^\/emby\/(Collections|Playlists)\/([^/]+)\/Items$/)
  if (containerItemsMatch) {
    const containerKind = containerItemsMatch[1]
    const containerId = decodeURIComponent(containerItemsMatch[2])
    const container = store.items.get(containerId)
    const expectedType = containerKind === 'Collections' ? 'BoxSet' : 'Playlist'
    if (!container || container.Type !== expectedType) {
      throw new ApiError(404, '合集或播放列表不存在')
    }
    if (method === 'GET') {
      if (containerKind === 'Playlists') {
        const ownerUserId = demoPlaylistOwners.get(containerId) || container.ParentId
        if (ownerUserId) requireSelfOrAdmin(caller, ownerUserId)
      }
      const qUserId = qs.get('UserId') || caller.userId
      if (qs.get('UserId')) requireSelfOrAdmin(caller, qUserId)
      const targetUser = resolveUserDto(qUserId, caller)
      const ids = store.libraryItems.get(containerId) || []
      const items = ids
        .map((mid) => store.items.get(mid))
        .filter((it): it is BaseItemDto => Boolean(it))
        .filter((it) => canDemoUserAccessItem(targetUser, it))
        .map((it) => projectItemForUser(it, qUserId))
      return { Items: items, TotalRecordCount: items.length } as T
    }
    if (method === 'POST') {
      requireDemoAuth(caller)
      if (containerKind === 'Collections') {
        requireDemoAdmin(caller)
      } else {
        const ownerUserId = demoPlaylistOwners.get(containerId) || container.ParentId
        if (ownerUserId) {
          requireSelfOrAdmin(caller, ownerUserId)
        } else {
          requireDemoAdmin(caller)
        }
      }
      const body = parseJsonBody(options)
      const idsRaw = qs.get('Ids') || (Array.isArray(body.Ids) ? body.Ids.join(',') : '')
      const rawToAdd = idsRaw
        .split(',')
        .map((s) => s.trim())
        .filter(Boolean)
      const toAdd =
        containerKind === 'Playlists'
          ? filterValidPlaylistMemberIds(rawToAdd, caller.user)
          : rawToAdd.filter((mid) => {
              const it = store.items.get(mid)
              return Boolean(it && it.Type !== 'BoxSet' && it.Type !== 'Playlist')
            })
      const existing = store.libraryItems.get(containerId) || []
      const merged = Array.from(new Set([...existing, ...toAdd]))
      store.libraryItems.set(containerId, merged)
      container.ChildCount = merged.length
      return undefined as T
    }
    if (method === 'DELETE') {
      requireDemoAuth(caller)
      if (containerKind === 'Collections') {
        requireDemoAdmin(caller)
      } else {
        const ownerUserId = demoPlaylistOwners.get(containerId) || container.ParentId
        if (ownerUserId) {
          requireSelfOrAdmin(caller, ownerUserId)
        } else {
          requireDemoAdmin(caller)
        }
      }
      const idsRaw = qs.get('EntryIds') || qs.get('Ids') || ''
      const toRemove = new Set(
        idsRaw
          .split(',')
          .map((s) => s.trim())
          .filter(Boolean),
      )
      const existing = store.libraryItems.get(containerId) || []
      const next = existing.filter((mid) => !toRemove.has(mid))
      store.libraryItems.set(containerId, next)
      container.ChildCount = next.length
      return undefined as T
    }
  }

  const deleteContainerMatch = pathname.match(/^\/emby\/(Collections|Playlists)\/([^/]+)$/)
  if (deleteContainerMatch && method === 'DELETE') {
    requireDemoAuth(caller)
    const containerKind = deleteContainerMatch[1]
    if (containerKind === 'Collections') {
      requireDemoAdmin(caller)
    }
    const containerId = decodeURIComponent(deleteContainerMatch[2])
    const container = store.items.get(containerId)
    const expectedType = containerKind === 'Collections' ? 'BoxSet' : 'Playlist'
    if (!container || container.Type !== expectedType) {
      throw new ApiError(404, '合集或播放列表不存在')
    }
    if (containerKind === 'Playlists') {
      const ownerUserId = demoPlaylistOwners.get(containerId) || container.ParentId
      if (ownerUserId) {
        requireSelfOrAdmin(caller, ownerUserId)
      } else {
        requireDemoAdmin(caller)
      }
    }
    store.items.delete(containerId)
    store.libraryItems.delete(containerId)
    demoPlaylistOwners.delete(containerId)
    pushActivity(`已删除「${container.Name}」`, 'ContainerDeleted', undefined, caller.userId)
    return undefined as T
  }

  const seasonsMatch = pathname.match(/^\/emby\/Shows\/([^/]+)\/Seasons$/)
  if (seasonsMatch && method === 'GET') {
    const seriesId = decodeURIComponent(seasonsMatch[1])
    const qUserId = qs.get('UserId') || caller.userId
    if (qs.get('UserId')) requireSelfOrAdmin(caller, qUserId)
    const targetUser = resolveUserDto(qUserId, caller)
    const series = store.items.get(seriesId)
    if (series && !canDemoUserAccessItem(targetUser, series)) {
      return { Items: [], TotalRecordCount: 0 } as T
    }
    const seasons = (store.seasonsBySeries.get(seriesId) || [])
      .filter((s) => canDemoUserAccessItem(targetUser, s))
      .map((s) => projectItemForUser(s, qUserId))
    return { Items: seasons, TotalRecordCount: seasons.length } as T
  }

  const episodesMatch = pathname.match(/^\/emby\/Shows\/([^/]+)\/Episodes$/)
  if (episodesMatch && method === 'GET') {
    const seriesId = decodeURIComponent(episodesMatch[1])
    const qUserId = qs.get('UserId') || caller.userId
    if (qs.get('UserId')) requireSelfOrAdmin(caller, qUserId)
    const targetUser = resolveUserDto(qUserId, caller)
    const series = store.items.get(seriesId)
    if (series && !canDemoUserAccessItem(targetUser, series)) {
      return { Items: [], TotalRecordCount: 0 } as T
    }
    const seasonId = qs.get('SeasonId') || ''
    let eps: BaseItemDto[] = []
    if (seasonId && store.episodesBySeason.has(seasonId)) {
      eps = store.episodesBySeason.get(seasonId) || []
    } else {
      const seasons = store.seasonsBySeries.get(seriesId) || []
      eps = seasons.flatMap((s) => store.episodesBySeason.get(s.Id) || [])
    }
    const filtered = eps
      .filter((ep) => canDemoUserAccessItem(targetUser, ep))
      .map((ep) => projectItemForUser(ep, qUserId))
    return { Items: filtered, TotalRecordCount: filtered.length } as T
  }

  // ==================== 6. 中文乱序模糊搜索 ====================
  if (pathname === '/emby/Search/Hints' && method === 'GET') {
    const qUserId = qs.get('UserId') || caller.userId
    if (qs.get('UserId')) requireSelfOrAdmin(caller, qUserId)
    const targetUser = resolveUserDto(qUserId, caller)
    const term = qs.get('SearchTerm') || ''
    const limit = Number(qs.get('Limit') || 20)
    const matched = Array.from(store.items.values())
      .filter(
        (it) =>
          it.Type === 'Movie' ||
          it.Type === 'Series' ||
          it.Type === 'Episode' ||
          it.Type === 'MusicAlbum' ||
          it.Type === 'Audio',
      )
      .filter((it) => canDemoUserAccessItem(targetUser, it))
      .filter((it) => matchesFuzzySearch(it, term))
      .slice(0, limit)

    const hints: SearchHint[] = matched.map((it) => ({
      ItemId: it.Id,
      Id: it.Id,
      Name: it.Name,
      MatchedTerm: term,
      ProductionYear: it.ProductionYear,
      PrimaryImageTag: it.ImageTags?.Primary,
      Type: it.Type,
      MediaType: it.MediaType,
      RunTimeTicks: it.RunTimeTicks,
      Series: it.SeriesName,
      SeriesId: it.SeriesId,
      IndexNumber: it.IndexNumber,
      ParentIndexNumber: it.ParentIndexNumber,
      BackdropImageTag: it.BackdropImageTags?.[0],
      BackdropImageItemId: it.Id,
    }))
    const res: SearchHintResult = {
      SearchHints: hints,
      TotalRecordCount: hints.length,
    }
    return res as T
  }

  // ==================== 7. 按用户隔离的收藏 / 赞踩 / 已看 / 继续观看移除 ====================
  const hideResumeMatch = pathname.match(
    /^\/emby\/Users\/([^/]+)\/Items\/([^/]+)\/HideFromResume$/,
  )
  if (hideResumeMatch && method === 'POST') {
    const userId = decodeURIComponent(hideResumeMatch[1])
    const itemId = decodeURIComponent(hideResumeMatch[2])
    requireSelfOrAdmin(caller, userId)
    const targetUser = resolveUserDto(userId, caller)
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    if (!canDemoUserAccessItem(targetUser, item)) {
      throw new ApiError(403, '受家长控制或媒体库访问权限限制，无权操作该条目')
    }
    const ud = ensureUserDataForUser(userId, itemId)
    const hide = qs.get('Hide') !== 'false'
    if (hide) {
      ud.PlaybackPositionTicks = 0
      ud.PlayedPercentage = 0
    }
    return { ...ud } as T
  }

  const userItemRatingMatch = pathname.match(/^\/emby\/Users\/([^/]+)\/Items\/([^/]+)\/Rating$/)
  if (userItemRatingMatch && (method === 'POST' || method === 'DELETE')) {
    const userId = decodeURIComponent(userItemRatingMatch[1])
    const itemId = decodeURIComponent(userItemRatingMatch[2])
    requireSelfOrAdmin(caller, userId)
    const targetUser = resolveUserDto(userId, caller)
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    if (!canDemoUserAccessItem(targetUser, item)) {
      throw new ApiError(403, '受家长控制或媒体库访问权限限制，无权操作该条目')
    }
    const ud = ensureUserDataForUser(userId, itemId)
    if (method === 'DELETE') {
      delete ud.Likes
    } else {
      const likesParam = qs.get('Likes')
      ud.Likes = likesParam === null ? true : likesParam.toLowerCase() === 'true'
    }
    return { ...ud } as T
  }

  const favMatch = pathname.match(/^\/emby\/Users\/([^/]+)\/FavoriteItems\/([^/]+)$/)
  if (favMatch && (method === 'POST' || method === 'DELETE')) {
    const userId = decodeURIComponent(favMatch[1])
    const itemId = decodeURIComponent(favMatch[2])
    requireSelfOrAdmin(caller, userId)
    const targetUser = resolveUserDto(userId, caller)
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    if (!canDemoUserAccessItem(targetUser, item)) {
      throw new ApiError(403, '受家长控制或媒体库访问权限限制，无权操作该条目')
    }
    const ud = ensureUserDataForUser(userId, itemId)
    ud.IsFavorite = method === 'POST'
    return { ...ud } as T
  }

  const playedMatch = pathname.match(/^\/emby\/Users\/([^/]+)\/PlayedItems\/([^/]+)$/)
  if (playedMatch && (method === 'POST' || method === 'DELETE')) {
    const userId = decodeURIComponent(playedMatch[1])
    const itemId = decodeURIComponent(playedMatch[2])
    requireSelfOrAdmin(caller, userId)
    const targetUser = resolveUserDto(userId, caller)
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    if (!canDemoUserAccessItem(targetUser, item)) {
      throw new ApiError(403, '受家长控制或媒体库访问权限限制，无权操作该条目')
    }
    const ud = ensureUserDataForUser(userId, itemId)
    ud.Played = method === 'POST'
    if (ud.Played) {
      ud.PlayCount = Math.max(1, ud.PlayCount + 1)
      ud.PlaybackPositionTicks = 0
      ud.PlayedPercentage = 100
      ud.LastPlayedDate = new Date().toISOString()
    } else {
      ud.PlayedPercentage = 0
    }
    if (item.Type === 'Series') {
      const seasons = (store.seasonsBySeries.get(itemId) || []).filter((s) =>
        canDemoUserAccessItem(targetUser, s),
      )
      let totalEps = 0
      for (const season of seasons) {
        const sUd = ensureUserDataForUser(userId, season.Id)
        sUd.Played = ud.Played
        sUd.PlayedPercentage = ud.Played ? 100 : 0
        if (ud.Played) sUd.PlaybackPositionTicks = 0
        const eps = (store.episodesBySeason.get(season.Id) || []).filter((ep) =>
          canDemoUserAccessItem(targetUser, ep),
        )
        totalEps += eps.length
        sUd.UnplayedItemCount = ud.Played ? 0 : eps.length
        for (const ep of eps) {
          const epUd = ensureUserDataForUser(userId, ep.Id)
          epUd.Played = ud.Played
          epUd.PlayedPercentage = ud.Played ? 100 : 0
          if (ud.Played) {
            epUd.PlayCount = Math.max(1, epUd.PlayCount + 1)
            epUd.PlaybackPositionTicks = 0
            epUd.LastPlayedDate = ud.LastPlayedDate
          }
        }
      }
      ud.UnplayedItemCount = ud.Played ? 0 : totalEps
    } else if (item.Type === 'Season') {
      const eps = (store.episodesBySeason.get(itemId) || []).filter((ep) =>
        canDemoUserAccessItem(targetUser, ep),
      )
      for (const ep of eps) {
        const epUd = ensureUserDataForUser(userId, ep.Id)
        epUd.Played = ud.Played
        epUd.PlayedPercentage = ud.Played ? 100 : 0
        if (ud.Played) {
          epUd.PlayCount = Math.max(1, epUd.PlayCount + 1)
          epUd.PlaybackPositionTicks = 0
          epUd.LastPlayedDate = ud.LastPlayedDate
        }
      }
      ud.UnplayedItemCount = ud.Played ? 0 : eps.length
    }
    return { ...ud } as T
  }

  const localTrailersMatch = pathname.match(/^\/emby\/Users\/([^/]+)\/Items\/([^/]+)\/LocalTrailers$/)
  if (localTrailersMatch && method === 'GET') {
    const userId = decodeURIComponent(localTrailersMatch[1])
    const itemId = decodeURIComponent(localTrailersMatch[2])
    requireSelfOrAdmin(caller, userId)
    const targetUser = resolveUserDto(userId, caller)
    const rawTrailers = store.localTrailersByItemId.get(itemId)
    const item =
      store.items.get(itemId) ||
      (rawTrailers?.[0]?.ParentId ? store.items.get(rawTrailers[0].ParentId) : undefined)
    if (!item && !rawTrailers) throw new ApiError(404, '项目不存在')
    if (item && !canDemoUserAccessItem(targetUser, item)) {
      throw new ApiError(403, '受家长控制或媒体库访问权限限制，无权查看该条目预告片')
    }
    const trailers = (rawTrailers || []).filter((t) => canDemoUserAccessItem(targetUser, t))
    return trailers.map((t) => projectItemForUser(t, userId)) as T
  }

  const specialFeaturesMatch = pathname.match(
    /^\/emby\/Users\/([^/]+)\/Items\/([^/]+)\/SpecialFeatures$/,
  )
  if (specialFeaturesMatch && method === 'GET') {
    const userId = decodeURIComponent(specialFeaturesMatch[1])
    const itemId = decodeURIComponent(specialFeaturesMatch[2])
    requireSelfOrAdmin(caller, userId)
    const targetUser = resolveUserDto(userId, caller)
    const rawExtras = store.specialFeaturesByItemId.get(itemId)
    const item =
      store.items.get(itemId) ||
      (rawExtras?.[0]?.ParentId ? store.items.get(rawExtras[0].ParentId) : undefined)
    if (!item && !rawExtras) throw new ApiError(404, '项目不存在')
    if (item && !canDemoUserAccessItem(targetUser, item)) {
      throw new ApiError(403, '受家长控制或媒体库访问权限限制，无权查看该条目花絮')
    }
    const extras = (rawExtras || []).filter((e) => canDemoUserAccessItem(targetUser, e))
    return extras.map((e) => projectItemForUser(e, userId)) as T
  }

  // ==================== 8. PlaybackInfo、音频歌词 & 播放状态上报（按用户隔离） ====================
  const audioLyricsMatch = pathname.match(/^\/emby\/Audio\/([^/]+)\/Lyrics$/)
  if (audioLyricsMatch && method === 'GET') {
    const itemId = decodeURIComponent(audioLyricsMatch[1])
    const item =
      store.items.get(itemId) ||
      (itemId.startsWith('theme-') ? store.items.get(itemId.slice('theme-'.length)) : undefined)
    if (!item) {
      throw new ApiError(404, '音频不存在')
    }
    if (!canDemoUserAccessItem(caller.user, item)) {
      throw new ApiError(403, '受家长控制或媒体库访问权限限制，无权访问该音频歌词')
    }
    const lyrics = store.lyricsByItemId.get(itemId)
    if (lyrics) {
      return lyrics as T
    }
    return { Metadata: { IsSynced: false }, Lyrics: [] } as T
  }

  const playbackMatch = pathname.match(/^\/emby\/Items\/([^/]+)\/PlaybackInfo$/)
  if (playbackMatch && method === 'POST') {
    const itemId = decodeURIComponent(playbackMatch[1])
    const body = parseJsonBody(options)
    const qUserId = String(qs.get('UserId') || body.UserId || caller.userId || '')
    if (qUserId) requireSelfOrAdmin(caller, qUserId)
    const targetUser = resolveUserDto(qUserId, caller)
    if (targetUser?.Policy?.EnableMediaPlayback === false) {
      throw new ApiError(403, '当前账号已被禁止播放媒体')
    }
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '找不到可播放的媒体')
    if (!canDemoUserAccessItem(targetUser, item)) {
      throw new ApiError(403, '受家长控制或媒体库访问权限限制，无权播放该媒体')
    }
    const sources = item.MediaSources || []
    const res: PlaybackInfoResponse = {
      MediaSources: sources,
      PlaySessionId: `demo-play-${Date.now().toString(36)}`,
    }
    return res as T
  }

  const videoAttachmentsMatch = pathname.match(/^\/emby\/Videos\/([^/]+)\/([^/]+)\/Attachments$/)
  if (videoAttachmentsMatch && method === 'GET') {
    const itemId = decodeURIComponent(videoAttachmentsMatch[1])
    const item = store.items.get(itemId)
    if (!item) {
      throw new ApiError(404, '项目不存在')
    }
    if (!canDemoUserAccessItem(caller.user, item)) {
      throw new ApiError(403, '受家长控制或媒体库访问权限限制，无权访问该条目附件')
    }
    return [] as T
  }

  const videoBifMatch = pathname.match(/^\/emby\/Videos\/([^/]+)\/index\.bif$/)
  if (videoBifMatch && method === 'GET') {
    const itemId = decodeURIComponent(videoBifMatch[1])
    const item = store.items.get(itemId)
    if (!item) {
      throw new ApiError(404, 'BIF 预览图不存在')
    }
    if (!canDemoUserAccessItem(caller.user, item)) {
      throw new ApiError(403, '受家长控制或媒体库访问权限限制，无权访问该预览图')
    }
    return makeDemoBifBuffer() as T
  }

  const thumbnailSetMatch = pathname.match(/^\/emby\/Items\/([^/]+)\/ThumbnailSet$/)
  if (thumbnailSetMatch && method === 'GET') {
    const itemId = decodeURIComponent(thumbnailSetMatch[1])
    const item = store.items.get(itemId)
    if (!item) {
      throw new ApiError(404, '缩略图集不存在')
    }
    if (!canDemoUserAccessItem(caller.user, item)) {
      throw new ApiError(403, '受家长控制或媒体库访问权限限制，无权访问该缩略图集')
    }
    return {
      AspectRatio: 1.777,
      Thumbnails: [0, 5, 10, 15, 20].map((sec, idx) => ({
        PositionTicks: sec * 10_000_000,
        ImageTag: `demo-bif-${idx}`,
      })),
    } as T
  }

  if (
    (pathname === '/emby/Sessions/Playing' ||
      pathname === '/emby/Sessions/Playing/Progress' ||
      pathname === '/emby/Sessions/Playing/Stopped') &&
    method === 'POST'
  ) {
    if (caller.user?.Policy?.EnableMediaPlayback === false) {
      throw new ApiError(403, '当前账号已被禁止播放媒体')
    }
    const body = parseJsonBody(options)
    const itemId = String(body.ItemId || '')
    const posTicks = Number(body.PositionTicks || 0)
    const sessionUserId = caller.userId || 'user-demo-admin'
    const item = store.items.get(itemId)
    if (item) {
      if (!canDemoUserAccessItem(caller.user, item)) {
        throw new ApiError(403, '受家长控制或媒体库访问权限限制，无权播放该媒体')
      }
      const ud = ensureUserDataForUser(sessionUserId, itemId)
      ud.PlaybackPositionTicks = posTicks
      ud.LastPlayedDate = new Date().toISOString()
      if (item.RunTimeTicks && item.RunTimeTicks > 0) {
        const ratio = posTicks / item.RunTimeTicks
        ud.PlayedPercentage = Math.min(100, Math.round(ratio * 100))
        const threshold = demoServerConfig.PlayedThreshold || 0.9
        if (ratio >= threshold) {
          ud.Played = true
          ud.PlayCount = Math.max(1, (ud.PlayCount || 0) + 1)
          if (pathname.endsWith('/Stopped')) {
            ud.PlaybackPositionTicks = 0
            ud.PlayedPercentage = 100
          }
        }
      }

      // 按当前请求用户隔离会话状态，绝不覆盖其他用户的播放会话
      let userSess = store.sessions.find((s) => s.UserId === sessionUserId)
      if (!userSess) {
        userSess = {
          Id: `sess-web-${sessionUserId}`,
          ServerId: DEMO_SERVER_ID,
          UserId: sessionUserId,
          UserName: caller.user?.Name || sessionUserId,
          Client: 'Ambra Web',
          ApplicationVersion: '0.19.15',
          DeviceName: 'Web Browser (Demo)',
          DeviceId: `dev-web-${sessionUserId}`,
          LastActivityDate: new Date().toISOString(),
          SupportsRemoteControl: true,
        }
        store.sessions.push(userSess)
      }
      userSess.LastActivityDate = new Date().toISOString()
      if (pathname.endsWith('/Stopped')) {
        userSess.NowPlayingItem = undefined
        userSess.PlayState = undefined
      } else {
        userSess.NowPlayingItem = projectItemForUser(item, sessionUserId)
        userSess.PlayState = {
          PositionTicks: posTicks,
          IsPaused: Boolean(body.IsPaused),
          IsMuted: Boolean(body.IsMuted),
          VolumeLevel: typeof body.VolumeLevel === 'number' ? body.VolumeLevel : 100,
          PlayMethod: String(body.PlayMethod || 'DirectPlay'),
          CanSeek: true,
        }
      }
    }
    return undefined as T
  }

  if (pathname === '/emby/Videos/ActiveEncodings' && method === 'DELETE') {
    requireDemoAuth(caller)
    return undefined as T
  }

  // ==================== 9. 扫描控制、健康治理与一键迁移 (/api/admin/**) ====================
  if (pathname.startsWith('/api/admin/')) {
    requireDemoAdmin(caller)
  }

  if (pathname === '/api/admin/migration/status' && method === 'GET') {
    const rep = demoMigrationState.report
    if (rep.status === 'running') {
      const nextProcessed = Math.min(rep.total_users, rep.processed_users + 1)
      const done = nextProcessed >= rep.total_users
      rep.processed_users = nextProcessed
      rep.current_user = done ? '' : DEMO_MIGRATION_SOURCE_USERS[nextProcessed]?.Name || ''
      rep.users_matched = Math.min(1, nextProcessed)
      rep.users_created = demoMigrationState.migrateUsers ? Math.max(0, nextProcessed - 1) : 0
      rep.items_scanned = nextProcessed * 142
      rep.items_matched = nextProcessed * 134
      rep.items_skipped = nextProcessed * 8
      rep.played_migrated = demoMigrationState.migratePlayed ? nextProcessed * 96 : 0
      rep.favorites_migrated = demoMigrationState.migrateFavorites ? nextProcessed * 24 : 0
      rep.resume_migrated = demoMigrationState.migrateResume ? nextProcessed * 14 : 0
      if (done) {
        rep.status = 'completed'
        rep.completed_at = new Date().toISOString()
        rep.conflicts = [
          {
            user_name: 'Admin',
            item_name: '沙丘 (2021)',
            item_type: 'Movie',
            reason: '本地存在多版本重复条目，已安全跳过',
          },
        ]
        if (rep.source_url) {
          demoMigrationState.checkpointByUrl.delete(rep.source_url)
        }
        pushActivity('已完成旧 Emby 数据迁移任务', 'MigrationCompleted', undefined, caller.userId)
      }
    }
    return {
      ...rep,
      conflicts: [...rep.conflicts],
      errors: [...rep.errors],
    } as T
  }

  if (pathname === '/api/admin/migration/test' && method === 'POST') {
    const body = parseJsonBody(options)
    const sourceUrl = validateHttpUrl(String(body.source_url || ''), '旧 Emby 服务器地址')
    const apiKey = String(body.api_key || '').trim()
    if (!apiKey) {
      throw new ApiError(400, '旧 Emby 管理员 API Key 不能为空')
    }
    return {
      server: {
        Id: 'demo-legacy-emby-01',
        ServerName: '旧 Emby NAS 影院 (Demo)',
        Version: '4.8.10.0',
        ProductName: 'Emby Server',
        OperatingSystem: 'Linux',
        LocalAddress: sourceUrl,
        Status: 'ok',
      },
      users: DEMO_MIGRATION_SOURCE_USERS.map((u) => ({ ...u, Policy: { ...u.Policy } })),
      virtual_folders: [
        { ItemId: 'src-lib-1', Name: '4K 电影', CollectionType: 'movies', Locations: ['/volume1/media/movies'] },
        { ItemId: 'src-lib-2', Name: '精选剧集', CollectionType: 'tvshows', Locations: ['/volume1/media/tv'] },
        { ItemId: 'src-lib-3', Name: '动画番剧', CollectionType: 'tvshows', Locations: ['/volume1/media/anime'] },
      ],
    } as T
  }

  if (pathname === '/api/admin/migration/dry-run' && method === 'POST') {
    const body = parseJsonBody(options)
    const sourceUrl = validateHttpUrl(String(body.source_url || ''), '旧 Emby 服务器地址')
    const apiKey = String(body.api_key || '').trim()
    if (!apiKey) {
      throw new ApiError(400, '旧 Emby 管理员 API Key 不能为空')
    }
    const userIds = Array.isArray(body.user_ids) ? body.user_ids.map((x) => String(x)) : []
    const userCount = Math.max(1, userIds.length || DEMO_MIGRATION_SOURCE_USERS.length)
    const migUsers = body.migrate_users !== false
    const migPlayed = body.migrate_played !== false
    const migFavs = body.migrate_favorites !== false
    const migResume = body.migrate_resume !== false
    const hasCp = !body.reset_checkpoint && demoMigrationState.checkpointByUrl.has(sourceUrl)
    const nowIso = new Date().toISOString()

    const dryReport: DemoMigrationReport = {
      status: 'completed',
      dry_run: true,
      source_url: sourceUrl,
      source_server_name: '旧 Emby NAS 影院 (Demo)',
      started_at: nowIso,
      completed_at: nowIso,
      total_users: userCount,
      processed_users: userCount,
      users_matched: 1,
      users_created: migUsers ? Math.max(0, userCount - 1) : 0,
      items_scanned: userCount * 142,
      items_matched: userCount * 134,
      items_skipped: userCount * 8,
      played_migrated: migPlayed ? userCount * 96 : 0,
      favorites_migrated: migFavs ? userCount * 24 : 0,
      resume_migrated: migResume ? userCount * 14 : 0,
      conflicts: [
        {
          user_name: 'Admin',
          item_name: '沙丘 (2021)',
          item_type: 'Movie',
          reason: '本地存在多版本重复条目，已安全跳过',
        },
      ],
      errors: [],
      resumed_from_checkpoint: hasCp,
      checkpoint_key: hasCp
        ? demoMigrationState.checkpointByUrl.get(sourceUrl)?.checkpointKey
        : undefined,
    }
    return dryReport as T
  }

  if (pathname === '/api/admin/migration/start' && method === 'POST') {
    const body = parseJsonBody(options)
    const sourceUrl = validateHttpUrl(String(body.source_url || ''), '旧 Emby 服务器地址')
    const apiKey = String(body.api_key || '').trim()
    if (!apiKey) {
      throw new ApiError(400, '旧 Emby 管理员 API Key 不能为空')
    }
    const userIds = Array.isArray(body.user_ids) ? body.user_ids.map((x) => String(x)) : []
    const totalUsers = Math.max(1, userIds.length || DEMO_MIGRATION_SOURCE_USERS.length)
    const resetCp = Boolean(body.reset_checkpoint)
    if (resetCp) {
      demoMigrationState.checkpointByUrl.delete(sourceUrl)
    }
    const savedCp = !resetCp ? demoMigrationState.checkpointByUrl.get(sourceUrl) : undefined
    const initialProcessed = savedCp ? Math.min(totalUsers - 1, savedCp.processedUsers) : 0

    demoMigrationState.migrateUsers = body.migrate_users !== false
    demoMigrationState.migratePlayed = body.migrate_played !== false
    demoMigrationState.migrateFavorites = body.migrate_favorites !== false
    demoMigrationState.migrateResume = body.migrate_resume !== false

    const startedReport: DemoMigrationReport = {
      status: 'running',
      dry_run: false,
      source_url: sourceUrl,
      source_server_name: '旧 Emby NAS 影院 (Demo)',
      started_at: new Date().toISOString(),
      total_users: totalUsers,
      processed_users: initialProcessed,
      current_user: DEMO_MIGRATION_SOURCE_USERS[initialProcessed]?.Name || 'Admin',
      users_matched: initialProcessed > 0 ? 1 : 0,
      users_created: demoMigrationState.migrateUsers ? Math.max(0, initialProcessed - 1) : 0,
      items_scanned: initialProcessed * 142,
      items_matched: initialProcessed * 134,
      items_skipped: initialProcessed * 8,
      played_migrated: demoMigrationState.migratePlayed ? initialProcessed * 96 : 0,
      favorites_migrated: demoMigrationState.migrateFavorites ? initialProcessed * 24 : 0,
      resume_migrated: demoMigrationState.migrateResume ? initialProcessed * 14 : 0,
      conflicts: [],
      errors: [],
      resumed_from_checkpoint: Boolean(savedCp),
      checkpoint_key: savedCp?.checkpointKey,
    }
    demoMigrationState.report = startedReport
    pushActivity('已启动旧 Emby 数据迁移任务', 'MigrationStarted', sourceUrl, caller.userId)
    return { ...startedReport, conflicts: [], errors: [] } as T
  }

  if (pathname === '/api/admin/migration/cancel' && method === 'POST') {
    const rep = demoMigrationState.report
    if (rep.status === 'running') {
      const processed = Math.max(1, rep.processed_users)
      const cpKey = `cp-${Date.now().toString(36)}`
      rep.status = 'cancelled'
      rep.processed_users = processed
      rep.completed_at = new Date().toISOString()
      rep.checkpoint_key = cpKey
      if (rep.source_url) {
        demoMigrationState.checkpointByUrl.set(rep.source_url, {
          checkpointKey: cpKey,
          processedUsers: processed,
        })
      }
      pushActivity('已取消迁移任务并持久化断点', 'MigrationCancelled', rep.source_url, caller.userId)
      return {
        cancelled: true,
        report: { ...rep, conflicts: [...rep.conflicts], errors: [...rep.errors] },
      } as T
    }
    return {
      cancelled: false,
      report: { ...rep, conflicts: [...rep.conflicts], errors: [...rep.errors] },
    } as T
  }

  if (pathname === '/api/admin/scanner/progress' && method === 'GET') {
    const nowMs = Date.now()
    const nowIso = new Date(nowMs).toISOString()

    if (!activeDemoScan) {
      const idle: ScanProgressSnapshot = {
        running: false,
        phase: 'idle',
        total: 0,
        processed: 0,
        added: 0,
        updated: 0,
        skipped: 0,
        failed: 0,
        percentage: 0,
        updated_at: nowIso,
        libraries: [],
      }
      return idle as T
    }

    const elapsed = Math.max(0, nowMs - activeDemoScan.startedAtMs)
    if (elapsed >= activeDemoScan.durationMs) {
      activeDemoScan = null
      const done: ScanProgressSnapshot = {
        running: false,
        phase: 'idle',
        total: 0,
        processed: 0,
        added: 0,
        updated: 0,
        skipped: 0,
        failed: 0,
        percentage: 0,
        updated_at: nowIso,
        libraries: [],
      }
      return done as T
    }

    const total = Math.max(1, activeDemoScan.items.length)
    const discoverWindow = activeDemoScan.durationMs * 0.2
    const isDiscovering = elapsed < discoverWindow
    const phase = isDiscovering ? 'discovering' : 'enriching'
    const currentAction = isDiscovering
      ? '扫描媒体目录与文件'
      : '刮削 TMDB 中文元数据与海报'

    let processed: number
    let percentage: number
    if (isDiscovering) {
      const ratio = elapsed / discoverWindow
      processed = Math.min(total, Math.max(1, Math.ceil(ratio * Math.max(1, Math.floor(total * 0.25)))))
      percentage = Math.min(19, Math.max(5, Math.round((elapsed / activeDemoScan.durationMs) * 100)))
    } else {
      const enrichRatio = (elapsed - discoverWindow) / (activeDemoScan.durationMs - discoverWindow)
      processed = Math.min(total, Math.max(1, Math.ceil(enrichRatio * total)))
      percentage = Math.min(99, Math.max(20, Math.round((elapsed / activeDemoScan.durationMs) * 100)))
    }

    const currentItem =
      activeDemoScan.items[Math.min(activeDemoScan.items.length - 1, Math.max(0, processed - 1))] ||
      '媒体索引项'
    const updated = Math.floor(processed * 0.7)
    const added = Math.floor(processed * 0.2)
    const skipped = Math.max(0, processed - updated - added)
    const startedIso = new Date(activeDemoScan.startedAtMs).toISOString()

    const libProgress: LibraryScanProgress = {
      library_id: activeDemoScan.libraryId || 'all',
      library_name: activeDemoScan.libraryName,
      phase,
      total,
      processed,
      added,
      updated,
      skipped,
      failed: 0,
      current_item: currentItem,
      current_action: currentAction,
      percentage,
      started_at: startedIso,
      updated_at: nowIso,
    }

    const snapshot: ScanProgressSnapshot = {
      running: true,
      paused: Boolean(activeDemoScan.paused),
      phase,
      library_id: activeDemoScan.libraryId || undefined,
      library_name: activeDemoScan.libraryName,
      total,
      processed,
      added,
      updated,
      skipped,
      failed: 0,
      current_item: currentItem,
      current_action: activeDemoScan.paused ? '扫描已暂停' : currentAction,
      percentage,
      started_at: startedIso,
      updated_at: nowIso,
      libraries: [libProgress],
    }
    return snapshot as T
  }

  if (pathname === '/api/admin/scanner/pause' && method === 'POST') {
    if (activeDemoScan && !activeDemoScan.paused) {
      activeDemoScan.paused = true
      activeDemoScan.pausedAtMs = Date.now()
      pushActivity('已暂停媒体库扫描任务', 'LibraryScanPaused', undefined, caller.userId)
    }
    return undefined as T
  }

  if (pathname === '/api/admin/scanner/resume' && method === 'POST') {
    if (activeDemoScan && activeDemoScan.paused) {
      const pausedDelta = activeDemoScan.pausedAtMs ? Date.now() - activeDemoScan.pausedAtMs : 0
      activeDemoScan.startedAtMs += pausedDelta
      activeDemoScan.paused = false
      activeDemoScan.pausedAtMs = undefined
      pushActivity('已恢复媒体库扫描任务', 'LibraryScanResumed', undefined, caller.userId)
    }
    return undefined as T
  }

  if (pathname === '/api/admin/scanner/cancel' && method === 'POST') {
    if (activeDemoScan) {
      activeDemoScan = null
      pushActivity('已取消当前媒体库扫描任务', 'LibraryScanCancelled', undefined, caller.userId)
    }
    return undefined as T
  }

  // ==================== 9b. 系统健康诊断与媒体库治理 (Governance) ====================
  if (pathname === '/api/admin/health' && method === 'GET') {
    const allItems = Array.from(store.items.values())
    const movieCount = allItems.filter((i) => i.Type === 'Movie').length
    const seriesCount = allItems.filter((i) => i.Type === 'Series').length
    const episodeCount = allItems.filter((i) => i.Type === 'Episode').length
    const pendingAudits = demoReviews.filter((r) => r.Status === 'pending').length
    const totalDisk = 2 * 1024 * 1024 * 1024 * 1024 // 2 TB
    const freeDisk = Math.floor(totalDisk * 0.62)
    return {
      CollectedAt: Math.floor(Date.now() / 1000),
      Status: 'healthy',
      GoVersion: 'go1.24.0 (Demo)',
      NumCpu: 8,
      NumGoroutine: 42,
      Memory: {
        AllocBytes: 96 * 1024 * 1024,
        TotalAllocBytes: 512 * 1024 * 1024,
        SysBytes: 184 * 1024 * 1024,
        HeapInuseBytes: 112 * 1024 * 1024,
        NumGC: 28,
      },
      Database: {
        DbPath: '/data/ambra.db',
        DbBytes: 24 * 1024 * 1024,
        WalBytes: 4 * 1024 * 1024,
        ShmBytes: 32 * 1024,
        TotalBytes: 28 * 1024 * 1024 + 32 * 1024,
      },
      Cache: {
        ImagesBytes: 186 * 1024 * 1024,
        ChaptersBytes: 24 * 1024 * 1024,
        BifBytes: 42 * 1024 * 1024,
        SubtitlesBytes: 12 * 1024 * 1024,
        TranscodeBytes: 0,
        TotalBytes: 264 * 1024 * 1024,
      },
      Disk: {
        Path: '/data',
        TotalBytes: totalDisk,
        FreeBytes: freeDisk,
        AvailableBytes: freeDisk,
        UsedPercent: 38.0,
      },
      Library: {
        TotalItems: allItems.length,
        MovieCount: movieCount,
        SeriesCount: seriesCount,
        EpisodeCount: episodeCount,
        UserCount: store.users.length,
        PendingAudits: pendingAudits,
      },
      Scheduler: {
        TotalTasks: store.scheduledTasks.length,
        ActiveTasks: activeDemoScan ? 1 : 0,
        BudgetInUse: activeDemoScan ? 2 : 0,
        BudgetCapacity: 8,
        BudgetUsagePct: activeDemoScan ? 25 : 0,
      },
    } as T
  }

  if (pathname === '/api/admin/governance/storage' && method === 'GET') {
    const librariesBreakdown = store.libraries.map((lib) => {
      const ids = store.libraryItems.get(lib.ItemId) || []
      let totalSize = 0
      for (const id of ids) {
        const it = store.items.get(id)
        for (const src of it?.MediaSources || []) {
          totalSize += src.Size || 0
        }
      }
      return {
        LibraryId: lib.ItemId,
        LibraryName: lib.Name,
        CollectionType: lib.CollectionType || 'mixed',
        ItemCount: ids.length,
        TotalBytes: totalSize,
      }
    })
    const totalMediaBytes = librariesBreakdown.reduce((acc, l) => acc + l.TotalBytes, 0)
    return {
      GeneratedAt: Math.floor(Date.now() / 1000),
      TotalMediaBytes: totalMediaBytes,
      CacheBytes: 264 * 1024 * 1024,
      DatabaseBytes: 28 * 1024 * 1024,
      Libraries: librariesBreakdown,
    } as T
  }

  if (pathname === '/api/admin/governance/duplicates' && method === 'GET') {
    const byKey = new Map<string, BaseItemDto[]>()
    for (const it of store.items.values()) {
      if (it.Type !== 'Movie' && it.Type !== 'Series') continue
      const key = it.ProviderIds?.Tmdb
        ? `${it.Type}:tmdb:${it.ProviderIds.Tmdb}`
        : `${it.Type}:name:${it.Name.toLowerCase()}`
      const list = byKey.get(key) || []
      list.push(it)
      byKey.set(key, list)
    }
    const groups = Array.from(byKey.entries())
      .filter(([, list]) => list.length > 1)
      .map(([key, list]) => ({
        GroupKey: key,
        Name: list[0].Name,
        Type: list[0].Type,
        Items: list.map((it) => ({
          Id: it.Id,
          Name: it.Name,
          Path: it.Path || '',
          Year: it.ProductionYear,
          MediaSourceCount: it.MediaSources?.length || 0,
        })),
      }))
    return {
      Groups: groups,
      TotalGroups: groups.length,
    } as T
  }

  if (pathname === '/api/admin/governance/duplicates/merge' && method === 'POST') {
    const body = parseJsonBody(options)
    const rawIds = Array.isArray(body.ItemIds)
      ? body.ItemIds
      : Array.isArray(body.item_ids)
        ? body.item_ids
        : Array.isArray(body.Ids)
          ? body.Ids
          : []
    const ids = rawIds.map((x) => String(x).trim()).filter(Boolean)
    if (ids.length < 2) {
      throw new ApiError(400, '至少需要选择 2 个重复条目进行合并')
    }
    const primaryId = String(body.PrimaryItemId || body.primary_item_id || ids[0]).trim()
    const primary = store.items.get(primaryId)
    if (!primary) throw new ApiError(404, '主条目不存在')
    const mergedSources = [...(primary.MediaSources || [])]
    const removedIds: string[] = []
    for (const otherId of ids) {
      if (otherId === primaryId) continue
      const other = store.items.get(otherId)
      if (!other) continue
      if (other.MediaSources) mergedSources.push(...other.MediaSources)
      store.items.delete(otherId)
      removedIds.push(otherId)
      for (const [libId, libIds] of store.libraryItems.entries()) {
        store.libraryItems.set(
          libId,
          libIds.filter((id) => id !== otherId),
        )
      }
    }
    primary.MediaSources = mergedSources
    pushActivity(
      `已合并 ${removedIds.length + 1} 个重复条目至「${primary.Name}」`,
      'DuplicatesMerged',
      undefined,
      caller.userId,
    )
    return {
      PrimaryItemId: primaryId,
      MergedCount: removedIds.length + 1,
      RemovedIds: removedIds,
    } as T
  }

  if (pathname === '/api/admin/governance/audit' && method === 'GET') {
    const allItems = Array.from(store.items.values()).filter(
      (it) => it.Type === 'Movie' || it.Type === 'Series',
    )
    const missingPosters: DemoOrphanItem[] = []
    const missingTmdb: DemoOrphanItem[] = []
    for (const it of allItems) {
      if (!it.ImageTags?.Primary) {
        missingPosters.push({
          Id: it.Id,
          Name: it.Name,
          Type: it.Type,
          LibraryId: it.ParentId || '',
          Path: it.Path || '',
          Year: it.ProductionYear,
          IsStrm: Boolean(it.Path?.toLowerCase().endsWith('.strm')),
        })
      }
      if (!it.ProviderIds?.Tmdb) {
        missingTmdb.push({
          Id: it.Id,
          Name: it.Name,
          Type: it.Type,
          LibraryId: it.ParentId || '',
          Path: it.Path || '',
          Year: it.ProductionYear,
          IsStrm: Boolean(it.Path?.toLowerCase().endsWith('.strm')),
        })
      }
    }
    return {
      ScannedAt: Math.floor(Date.now() / 1000),
      TotalChecked: allItems.length,
      MissingPosters: missingPosters,
      MissingTmdb: missingTmdb,
      OrphanItems: [...demoOrphans],
    } as T
  }

  if (pathname === '/api/admin/governance/orphans/cleanup' && method === 'POST') {
    const body = parseJsonBody(options)
    const rawIds = Array.isArray(body.ItemIds)
      ? body.ItemIds
      : Array.isArray(body.item_ids)
        ? body.item_ids
        : []
    const ids = rawIds.map((x) => String(x).trim()).filter(Boolean)
    if (ids.length === 0) {
      throw new ApiError(400, 'ItemIds must not be empty')
    }
    const idSet = new Set(ids)
    const deletedIds: string[] = []
    demoOrphans = demoOrphans.filter((o) => {
      if (idSet.has(o.Id)) {
        deletedIds.push(o.Id)
        return false
      }
      return true
    })
    for (const id of ids) {
      if (store.items.has(id) && !deletedIds.includes(id)) {
        store.items.delete(id)
        deletedIds.push(id)
      }
    }
    if (deletedIds.length > 0) {
      const deletedSet = new Set(deletedIds)
      for (const id of deletedSet) {
        store.libraryItems.delete(id)
      }
      for (const [libId, libIds] of store.libraryItems.entries()) {
        if (libIds.some((id) => deletedSet.has(id))) {
          store.libraryItems.set(
            libId,
            libIds.filter((id) => !deletedSet.has(id)),
          )
        }
      }
    }
    pushActivity(`已清理 ${deletedIds.length} 条磁盘孤立记录`, 'OrphansCleaned', undefined, caller.userId)
    return {
      Requested: ids.length,
      Deleted: deletedIds.length,
      DeletedIds: deletedIds,
    } as T
  }

  if (pathname === '/api/admin/governance/review' && method === 'GET') {
    const status = (qs.get('status') || 'pending').toLowerCase()
    const filtered =
      status === 'all'
        ? demoReviews
        : demoReviews.filter((r) => r.Status.toLowerCase() === status)
    return {
      Items: filtered.map((r) => ({ ...r, Candidates: [...r.Candidates] })),
      TotalRecordCount: filtered.length,
    } as T
  }

  const govReviewApproveMatch = pathname.match(
    /^\/api\/admin\/governance\/review\/([^/]+)\/approve$/,
  )
  if (govReviewApproveMatch && method === 'POST') {
    const reviewId = decodeURIComponent(govReviewApproveMatch[1])
    const audit = demoReviews.find((r) => r.Id === reviewId)
    if (!audit) throw new ApiError(404, '审校记录不存在')
    const body = parseJsonBody(options)
    const cand = body.Candidate as DemoScrapeCandidate | undefined
    const lockFields = Array.isArray(body.LockFields)
      ? body.LockFields.map((f) => String(f)).filter(Boolean)
      : []
    const targetItem = store.items.get(audit.ItemId)
    if (targetItem && cand) {
      if (cand.Title) targetItem.Name = cand.Title
      if (cand.OriginalTitle) targetItem.OriginalTitle = cand.OriginalTitle
      if (cand.Year) targetItem.ProductionYear = cand.Year
      if (cand.Overview) targetItem.Overview = cand.Overview
      if (cand.ProviderId) {
        targetItem.ProviderIds = { ...(targetItem.ProviderIds || {}), Tmdb: cand.ProviderId }
      }
      if (lockFields.length > 0) {
        targetItem.LockedFields = Array.from(
          new Set([...(targetItem.LockedFields || []), ...lockFields]),
        )
      }
    }
    audit.Status = 'approved'
    audit.UpdatedAt = Math.floor(Date.now() / 1000)
    pushActivity(`已通过审校项「${audit.ItemName}」`, 'ScrapeReviewApproved', undefined, caller.userId)
    return { ...audit } as T
  }

  const govReviewDismissMatch = pathname.match(
    /^\/api\/admin\/governance\/review\/([^/]+)\/dismiss$/,
  )
  if (govReviewDismissMatch && method === 'POST') {
    const reviewId = decodeURIComponent(govReviewDismissMatch[1])
    const audit = demoReviews.find((r) => r.Id === reviewId)
    if (!audit) throw new ApiError(404, '审校记录不存在')
    audit.Status = 'dismissed'
    audit.UpdatedAt = Math.floor(Date.now() / 1000)
    pushActivity(`已忽略审校项「${audit.ItemName}」`, 'ScrapeReviewDismissed', undefined, caller.userId)
    return { ...audit } as T
  }

  const govLockMatch = pathname.match(/^\/api\/admin\/governance\/items\/([^/]+)\/locks?$/)
  if (govLockMatch && method === 'GET') {
    const itemId = decodeURIComponent(govLockMatch[1])
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    const fields = [...(item.LockedFields || [])]
    const lockAll = Boolean(item.LockData)
    return {
      ItemId: itemId,
      LockedFields: fields,
      LockData: lockAll,
      item_id: itemId,
      locked_fields: fields,
      lock_data: lockAll,
    } as T
  }

  if (govLockMatch && method === 'POST') {
    const itemId = decodeURIComponent(govLockMatch[1])
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    const body = parseJsonBody(options)
    const rawFields = Array.isArray(body.LockedFields)
      ? body.LockedFields
      : Array.isArray(body.fields)
        ? body.fields
        : []
    const fields = rawFields.map((f) => String(f)).filter(Boolean)
    const lockAll = Boolean(body.LockData ?? body.lock_data)
    item.LockedFields = fields
    item.LockData = lockAll
    pushActivity(`已更新「${item.Name}」的元数据锁定配置`, 'ItemFieldsLocked', undefined, caller.userId)
    return {
      ItemId: itemId,
      LockedFields: fields,
      LockData: lockAll,
      item_id: itemId,
      locked_fields: fields,
      lock_data: lockAll,
    } as T
  }

  const govNfoMatch = pathname.match(/^\/api\/admin\/governance\/items\/([^/]+)\/nfo$/)
  if (govNfoMatch && method === 'POST') {
    const itemId = decodeURIComponent(govNfoMatch[1])
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    const rootTag =
      item.Type === 'Series' ? 'tvshow' : item.Type === 'Episode' ? 'episodedetails' : 'movie'
    const nfoPath = item.Path
      ? item.Path.replace(/\.[^/.]+$/, '.nfo')
      : `/media/${item.Name}/${rootTag}.nfo`
    pushActivity(`已原子回写「${item.Name}」的 NFO 文件`, 'ItemNfoWritten', nfoPath, caller.userId)
    return {
      ItemId: itemId,
      NfoPath: nfoPath,
      RootTag: rootTag,
      BytesSize: 1280,
      item_id: itemId,
      path: nfoPath,
      written: true,
    } as T
  }

  if (pathname === '/emby/Library/Refresh' && method === 'POST') {
    requireDemoAdmin(caller)
    const parentId = qs.get('ParentId')
    const lib = parentId ? store.libraries.find((l) => l.ItemId === parentId) : null
    const targetItems = lib
      ? (store.libraryItems.get(lib.ItemId) || [])
          .map((id) => store.items.get(id)?.Name)
          .filter((name): name is string => Boolean(name))
      : Array.from(store.items.values())
          .filter((it) => it.Type === 'Movie' || it.Type === 'Series')
          .map((it) => it.Name)

    activeDemoScan = {
      startedAtMs: Date.now(),
      durationMs: 4000,
      libraryId: lib?.ItemId || '',
      libraryName: lib?.Name || '全部媒体库',
      items: targetItems.length > 0 ? targetItems : ['流浪地球 2', '三体', '沙丘 2', '奥本海默'],
    }

    pushActivity(
      lib ? `已触发媒体库「${lib.Name}」扫描任务` : '已触发全部媒体库扫描任务',
      'LibraryScan',
      `正在扫描与刮削 ${activeDemoScan.items.length} 个媒体条目`,
      caller.userId,
    )
    return undefined as T
  }

  if (pathname === '/emby/Library/VirtualFolders/Name' && method === 'POST') {
    requireDemoAdmin(caller)
    const body = parseJsonBody(options)
    const oldName = String(qs.get('Name') || qs.get('name') || body.Name || '').trim()
    const newName = String(qs.get('NewName') || qs.get('newName') || body.NewName || '').trim()
    const id = String(body.Id || qs.get('Id') || '').trim()
    if (!newName) throw new ApiError(400, '新名称不能为空')
    const lib = store.libraries.find(
      (l) => (id && l.ItemId === id) || (oldName && l.Name === oldName),
    )
    if (!lib) throw new ApiError(404, '媒体库不存在')
    const prevName = lib.Name
    lib.Name = newName
    pushActivity(`已将媒体库「${prevName}」重命名为「${newName}」`, 'LibraryRenamed', undefined, caller.userId)
    return undefined as T
  }

  if (pathname === '/emby/Library/VirtualFolders/Paths') {
    requireDemoAdmin(caller)
    if (method === 'POST') {
      const body = parseJsonBody(options)
      const name = String(body.Name || qs.get('Name') || qs.get('name') || '').trim()
      const id = String(body.Id || qs.get('Id') || '').trim()
      const targetPath = String(
        body.Path || (body.PathInfo as { Path?: string } | undefined)?.Path || '',
      ).trim()
      if (!targetPath) throw new ApiError(400, '路径不能为空')
      const lib = store.libraries.find((l) => (id && l.ItemId === id) || (name && l.Name === name))
      if (!lib) throw new ApiError(404, '媒体库不存在')
      const locations = lib.Locations || []
      if (!locations.includes(targetPath)) {
        lib.Locations = [...locations, targetPath]
      }
      pushActivity(`为媒体库「${lib.Name}」添加路径`, 'LibraryPathAdded', targetPath, caller.userId)
      return undefined as T
    }
    if (method === 'DELETE') {
      const name = String(qs.get('Name') || qs.get('name') || '').trim()
      const id = String(qs.get('Id') || qs.get('id') || '').trim()
      const targetPath = String(qs.get('Path') || qs.get('path') || '').trim()
      const lib = store.libraries.find((l) => (id && l.ItemId === id) || (name && l.Name === name))
      if (!lib) throw new ApiError(404, '媒体库不存在')
      lib.Locations = (lib.Locations || []).filter((p) => p !== targetPath)
      pushActivity(`从媒体库「${lib.Name}」移除路径`, 'LibraryPathRemoved', targetPath, caller.userId)
      return undefined as T
    }
  }

  if (pathname === '/emby/Library/VirtualFolders/LibraryOptions' && method === 'POST') {
    requireDemoAdmin(caller)
    const body = parseJsonBody(options)
    const id = String(body.Id || qs.get('id') || '').trim()
    const lib = store.libraries.find((l) => l.ItemId === id)
    if (!lib) throw new ApiError(404, '未找到对应媒体库')
    const incoming = (body.LibraryOptions || {}) as Record<string, unknown>
    lib.LibraryOptions = {
      SaveLocalMetadata: true,
      ...(lib.LibraryOptions || {}),
      ...incoming,
    }
    pushActivity(
      `更新媒体库「${lib.Name}」元数据选项`,
      'LibraryOptionsUpdated',
      `保存本地 NFO/图片：${lib.LibraryOptions.SaveLocalMetadata === false ? '关闭' : '开启'}`,
      caller.userId,
    )
    return undefined as T
  }

  if (pathname === '/emby/Library/VirtualFolders') {
    if (method === 'GET') {
      const visibleLibs = caller.isAdmin
        ? store.libraries
        : getVisibleLibrariesForUser(caller.userId)
      return visibleLibs.map((l) => ({
        ...l,
        Locations: caller.isAdmin ? [...(l.Locations || [])] : [],
        LibraryOptions: {
          SaveLocalMetadata: true,
          ...(l.LibraryOptions || {}),
        },
      })) as T
    }
    requireDemoAdmin(caller)
    if (method === 'POST') {
      const body = parseJsonBody(options)
      const name = String(body.Name || qs.get('name') || '').trim()
      const collectionType = String(body.CollectionType || qs.get('collectionType') || 'movies')
      const paths = Array.isArray(body.Paths) ? body.Paths.map((p) => String(p)) : []
      if (!name) throw new ApiError(400, '媒体库名称不能为空')
      const incomingOpts = (body.LibraryOptions || {}) as Record<string, unknown>
      const { PathInfos: _ignoredPathInfos, ...persistedOpts } = incomingOpts
      void _ignoredPathInfos
      const newLib: VirtualFolderInfo = {
        ItemId: `lib-demo-${Date.now().toString(36)}`,
        Name: name,
        CollectionType: collectionType,
        Locations: paths,
        LibraryOptions: {
          ...persistedOpts,
          SaveLocalMetadata:
            typeof incomingOpts.SaveLocalMetadata === 'boolean'
              ? incomingOpts.SaveLocalMetadata
              : true,
        },
      }
      store.libraries.push(newLib)
      store.libraryItems.set(newLib.ItemId, [])
      const thumb = makeLibraryThumbDataUrl(name, collectionType.toUpperCase(), [
        '#1e293b',
        '#334155',
        '#f59e0b',
      ])
      store.artById.set(newLib.ItemId, { poster: thumb, backdrop: thumb })
      pushActivity(
        `新建媒体库「${name}」`,
        'LibraryCreated',
        `挂载目录：${paths.join(', ')}`,
        caller.userId,
      )
      return newLib as T
    }
    if (method === 'DELETE') {
      const id = qs.get('id') || ''
      const name = qs.get('name') || ''
      const idx = store.libraries.findIndex(
        (l) => (id && l.ItemId === id) || (name && l.Name === name),
      )
      if (idx >= 0) {
        const [removed] = store.libraries.splice(idx, 1)
        store.libraryItems.delete(removed.ItemId)
        pushActivity(`已移除媒体库「${removed.Name}」`, 'LibraryDeleted', undefined, caller.userId)
      }
      return undefined as T
    }
  }

  if (pathname === '/emby/Environment/Drives' && method === 'GET') {
    requireDemoAdmin(caller)
    return [...store.fsDrives] as T
  }

  if (pathname === '/emby/Environment/DirectoryContents' && method === 'GET') {
    requireDemoAdmin(caller)
    const rawPath = (qs.get('path') || '/').replace(/\/+$/, '') || '/'
    const entries = store.fsDirs[rawPath] || []
    return [...entries] as T
  }

  // ==================== 10. 会话、远程控制、活动日志、设备与 API Key ====================
  if (pathname === '/emby/Sessions' && method === 'GET') {
    const visibleSessions = caller.isAdmin
      ? store.sessions
      : store.sessions.filter((s) => s.UserId === caller.userId)
    return visibleSessions.map((s) => ({
      ...s,
      NowPlayingItem: s.NowPlayingItem
        ? projectItemForUser(s.NowPlayingItem, s.UserId || caller.userId)
        : undefined,
      PlayState: s.PlayState ? { ...s.PlayState } : undefined,
    })) as T
  }

  const sessionPlaystateMatch = pathname.match(/^\/emby\/Sessions\/([^/]+)\/Playing\/([^/]+)$/)
  if (sessionPlaystateMatch && method === 'POST') {
    requireDemoAdmin(caller)
    const sessionId = decodeURIComponent(sessionPlaystateMatch[1])
    const command = decodeURIComponent(sessionPlaystateMatch[2])
    const sess = store.sessions.find((s) => s.Id === sessionId)
    if (!sess) throw new ApiError(404, '会话不存在')
    const cmdLower = command.toLowerCase()
    if (cmdLower === 'stop') {
      sess.NowPlayingItem = undefined
      sess.PlayState = undefined
    } else if (sess.PlayState) {
      if (cmdLower === 'pause') {
        sess.PlayState.IsPaused = true
      } else if (cmdLower === 'unpause') {
        sess.PlayState.IsPaused = false
      } else if (cmdLower === 'playpause') {
        sess.PlayState.IsPaused = !sess.PlayState.IsPaused
      }
    }
    sess.LastActivityDate = new Date().toISOString()
    pushActivity(
      `已向会话「${sess.DeviceName || sess.Id}」发送远程指令：${command}`,
      'SessionRemoteControl',
      undefined,
      caller.userId,
    )
    if (typeof window !== 'undefined') {
      window.dispatchEvent(
        new CustomEvent('ambra:ws-mock', {
          detail: {
            MessageType: 'Playstate',
            Data: {
              Command: command,
              SessionId: sessionId,
            },
          },
        }),
      )
    }
    return undefined as T
  }

  const sessionMessageMatch = pathname.match(/^\/emby\/Sessions\/([^/]+)\/Message$/)
  if (sessionMessageMatch && method === 'POST') {
    requireDemoAdmin(caller)
    const sessionId = decodeURIComponent(sessionMessageMatch[1])
    const sess = store.sessions.find((s) => s.Id === sessionId)
    if (!sess) throw new ApiError(404, '会话不存在')
    const body = parseJsonBody(options)
    const header = String(body.Header || '系统通知')
    const text = String(body.Text || '')
    const timeoutMs = Number(body.TimeoutMs ?? 5000)
    sess.LastActivityDate = new Date().toISOString()
    pushActivity(
      `已向会话「${sess.DeviceName || sess.Id}」发送消息：${header}`,
      'SessionMessageSent',
      text,
      caller.userId,
    )
    if (typeof window !== 'undefined') {
      window.dispatchEvent(
        new CustomEvent('ambra:ws-mock', {
          detail: {
            MessageType: 'GeneralCommand',
            Data: {
              Name: 'DisplayMessage',
              Arguments: {
                Header: header,
                Text: text,
                TimeoutMs: String(timeoutMs),
              },
            },
          },
        }),
      )
    }
    return undefined as T
  }

  if (pathname === '/emby/System/ActivityLog/Entries' && method === 'GET') {
    requireDemoAdmin(caller)
    const startIndex = Math.max(0, Number(qs.get('StartIndex') || 0))
    const limit = Math.max(1, Number(qs.get('Limit') || 50))
    const severityRaw = (qs.get('Severity') || '').trim().toLowerCase()
    const searchRaw = (qs.get('SearchTerm') || '').trim().toLowerCase()

    let filtered = store.activityLogs
    if (severityRaw && severityRaw !== 'all') {
      filtered = filtered.filter((entry) => {
        const entrySev = (entry.Severity || 'Info').toLowerCase()
        if (severityRaw === 'warn' || severityRaw === 'warning') {
          return entrySev === 'warn' || entrySev === 'warning'
        }
        return entrySev === severityRaw
      })
    }
    if (searchRaw) {
      filtered = filtered.filter((entry) => {
        const haystack = [entry.Name, entry.ShortOverview, entry.Overview, entry.Type]
          .filter(Boolean)
          .join(' ')
          .toLowerCase()
        return haystack.includes(searchRaw)
      })
    }

    return {
      Items: filtered.slice(startIndex, startIndex + limit),
      TotalRecordCount: filtered.length,
    } as T
  }

  if (pathname === '/emby/Devices/CameraUploads') {
    requireDemoAdmin(caller)
    if (method === 'GET') {
      return {
        DeviceId: qs.get('DeviceId') || qs.get('deviceId') || '',
        FilesUploaded: [],
      } as T
    }
    if (method === 'POST') {
      return undefined as T
    }
  }

  if (pathname === '/emby/Devices') {
    if (method === 'GET') {
      if (!caller.token || !caller.userId) {
        throw new ApiError(401, '未登录或登录已过期')
      }
      const visibleDevices = caller.isAdmin
        ? [...store.devices]
        : store.devices.filter((d) => d.LastUserId === caller.userId)
      return { Items: visibleDevices, TotalRecordCount: visibleDevices.length } as T
    }
    if (method === 'DELETE') {
      requireDemoAdmin(caller)
      const devId = qs.get('id') || ''
      const idx = store.devices.findIndex((d) => d.Id === devId)
      if (idx >= 0) {
        const [removed] = store.devices.splice(idx, 1)
        store.sessions = store.sessions.filter((s) => s.DeviceId !== devId)
        pushActivity(`已注销并踢出设备「${removed.Name}」`, 'DeviceRevoked', undefined, caller.userId)
      }
      return undefined as T
    }
  }

  if (pathname === '/emby/Auth/Keys') {
    requireDemoAdmin(caller)
    if (method === 'GET') {
      const items: ApiKeyInfo[] = store.apiKeys.map((k) => {
        const masked = k.MaskedToken || maskApiKeyToken(k.AccessToken)
        return {
          ...k,
          AccessToken: masked,
          MaskedToken: masked,
        }
      })
      return { Items: items, TotalRecordCount: items.length } as T
    }
    if (method === 'POST') {
      const body = parseJsonBody(options)
      const appName = String(body.AppName || body.App || qs.get('app') || '').trim()
      if (!appName) throw new ApiError(400, '应用名称不能为空')
      const id = `apikey-demo-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 6)}`
      const token =
        'ambra_demo_' +
        Math.random().toString(36).slice(2, 10) +
        Date.now().toString(36)
      const masked = maskApiKeyToken(token)
      const storedRecord: ApiKeyInfo = {
        Id: id,
        AccessToken: masked,
        MaskedToken: masked,
        AppName: appName,
        DateCreated: new Date().toISOString(),
        IsActive: true,
      }
      demoRawApiKeys.set(id, token)
      store.apiKeys.unshift(storedRecord)
      pushActivity(`为「${appName}」签发了新的 API Key`, 'ApiKeyCreated', undefined, caller.userId)
      // 一次性返回完整 AccessToken 供前端复制
      return {
        ...storedRecord,
        AccessToken: token,
      } as T
    }
  }

  const deleteKeyMatch = pathname.match(/^\/emby\/Auth\/Keys\/([^/]+)(?:\/Delete)?$/)
  if (deleteKeyMatch && (method === 'DELETE' || method === 'POST')) {
    requireDemoAdmin(caller)
    const key = decodeURIComponent(deleteKeyMatch[1])
    store.apiKeys = store.apiKeys.filter((k) => {
      const raw = k.Id ? demoRawApiKeys.get(k.Id) : undefined
      const match =
        k.Id === key || k.AccessToken === key || k.MaskedToken === key || (raw && raw === key)
      if (match) {
        if (raw) demoRevokedTokens.add(raw)
        if (k.AccessToken) demoRevokedTokens.add(k.AccessToken)
        if (k.Id) demoRawApiKeys.delete(k.Id)
      }
      return !match
    })
    pushActivity('已吊销一个第三方 API Key', 'ApiKeyRevoked', undefined, caller.userId)
    return undefined as T
  }

  // ==================== 11. 插件管理（支持双向联动、优先级更新与外部插件卸载） ====================
  if (pathname === '/emby/Plugins' && method === 'GET') {
    requireDemoAdmin(caller)
    return store.plugins.map((p) => ({ ...p })) as T
  }

  const pluginCfgMatch = pathname.match(/^\/emby\/Plugins\/([^/]+)\/Configuration$/)
  if (pluginCfgMatch) {
    requireDemoAdmin(caller)
    const rawPluginId = decodeURIComponent(pluginCfgMatch[1])
    const canonicalId = resolveCanonicalPluginId(rawPluginId)
    const personalTracker =
      canonicalId === 'ambra.builtin.trakt' ||
      canonicalId === 'ambra.builtin.simkl' ||
      canonicalId === 'ambra.builtin.wetrakr'

    if (method === 'GET') {
      const cfg = store.pluginConfigs.get(canonicalId) || store.pluginConfigs.get(rawPluginId) || {}
      return maskPluginConfigForResponse(cfg) as T
    }
    if (method === 'POST') {
      const body = parseJsonBody(options)
      const prevCfg =
        store.pluginConfigs.get(canonicalId) || store.pluginConfigs.get(rawPluginId) || {}
      const nextCfg = personalTracker
        ? Object.fromEntries(
            Object.entries(body).filter(([key]) =>
              ['Enabled', 'enabled', 'Priority', 'priority'].includes(key),
            ),
          )
        : mergePluginConfigForSave(prevCfg, body, canonicalId)
      store.pluginConfigs.set(canonicalId, nextCfg)

      const plugin = store.plugins.find((p) => p.Id === canonicalId || p.Id === rawPluginId)
      if (plugin) {
        if (typeof nextCfg.enabled === 'boolean') plugin.Enabled = nextCfg.enabled
        else if (typeof nextCfg.Enabled === 'boolean') plugin.Enabled = nextCfg.Enabled
        plugin.Status = plugin.Enabled ? 'Active' : 'Disabled'
        if (typeof nextCfg.priority === 'number') plugin.Priority = nextCfg.priority
        else if (typeof nextCfg.Priority === 'number') plugin.Priority = nextCfg.Priority
        pushActivity(`更新了插件「${plugin.Name}」的配置`, 'PluginConfigured', undefined, caller.userId)
      }

      // 与 /System/Configuration 双向联动
      if (canonicalId === 'ambra.metadata.tmdb') {
        const keyCandidate =
          typeof nextCfg.api_key === 'string'
            ? nextCfg.api_key
            : typeof nextCfg.ApiKey === 'string'
              ? nextCfg.ApiKey
              : ''
        demoRawTmdbApiKey = keyCandidate.trim()
        const langCandidate =
          typeof nextCfg.language === 'string'
            ? nextCfg.language
            : typeof nextCfg.Language === 'string'
              ? nextCfg.Language
              : undefined
        if (langCandidate && langCandidate.trim()) {
          demoServerConfig.TMDBLanguage = langCandidate.trim()
          demoDefaultLanguage = langCandidate.trim()
        }
      } else if (canonicalId === 'ambra.stream.strm302') {
        const strmEnabled =
          typeof nextCfg.enable_302 === 'boolean'
            ? nextCfg.enable_302
            : typeof nextCfg.Enable302 === 'boolean'
              ? nextCfg.Enable302
              : typeof nextCfg.enabled === 'boolean'
                ? nextCfg.enabled
                : typeof nextCfg.Enabled === 'boolean'
                  ? nextCfg.Enabled
                  : undefined
        if (strmEnabled !== undefined) {
          demoServerConfig.EnableSTRM302 = strmEnabled
        }
        const rawLoopback = nextCfg.allowed_loopback_hosts ?? nextCfg.AllowedLoopbackHosts
        if (Array.isArray(rawLoopback)) {
          nextCfg.allowed_loopback_hosts = rawLoopback
            .map((h) => (typeof h === 'string' ? h.trim() : ''))
            .filter(Boolean)
        } else if (!Array.isArray(nextCfg.allowed_loopback_hosts)) {
          nextCfg.allowed_loopback_hosts = []
        }
        delete nextCfg.AllowedLoopbackHosts
        store.pluginConfigs.set(canonicalId, nextCfg)
      }
      return undefined as T
    }
  }

  const pluginDeleteMatch = pathname.match(/^\/emby\/Plugins\/([^/]+)$/)
  if (pluginDeleteMatch && method === 'DELETE') {
    requireDemoAdmin(caller)
    const pluginId = decodeURIComponent(pluginDeleteMatch[1])
    const idx = store.plugins.findIndex((p) => p.Id === pluginId)
    if (idx < 0) {
      throw new ApiError(404, '插件不存在')
    }
    if (store.plugins[idx].BuiltIn !== false) {
      throw new ApiError(400, '内置插件不可卸载')
    }
    const [removed] = store.plugins.splice(idx, 1)
    store.pluginConfigs.delete(pluginId)
    pushActivity(`已卸载外部插件「${removed.Name}」`, 'PluginUninstalled', pluginId, caller.userId)
    return undefined as T
  }

  // ==================== 12. 计划任务、触发规则、Live TV 与服务器日志 ====================
  if (pathname === '/emby/ScheduledTasks' && method === 'GET') {
    requireDemoAdmin(caller)
    return store.scheduledTasks.map((t) => ({
      ...t,
      Triggers: t.Triggers ? t.Triggers.map((tr) => ({ ...tr })) : [],
    })) as T
  }

  const taskTriggersMatch = pathname.match(/^\/emby\/ScheduledTasks\/([^/]+)\/Triggers$/)
  if (taskTriggersMatch && method === 'POST') {
    requireDemoAdmin(caller)
    const taskId = decodeURIComponent(taskTriggersMatch[1])
    const task = store.scheduledTasks.find((t) => t.Id === taskId)
    if (!task) throw new ApiError(404, '计划任务不存在')
    let parsedTriggers: TaskTriggerInfo[] = []
    if (typeof options.body === 'string') {
      try {
        const raw = JSON.parse(options.body)
        if (Array.isArray(raw)) {
          parsedTriggers = raw as TaskTriggerInfo[]
        }
      } catch {
        parsedTriggers = []
      }
    }
    task.Triggers = parsedTriggers
    pushActivity(
      `已更新计划任务「${task.Name}」的触发规则（${parsedTriggers.length} 条）`,
      'ScheduledTaskTriggersUpdated',
      undefined,
      caller.userId,
    )
    return undefined as T
  }

  // Live TV (M3U Tuner Hosts / XMLTV EPG / Channels / ChannelMappings / Timers / SeriesTimers)
  if (pathname === '/emby/LiveTv/Info' && method === 'GET') {
    const info: LiveTvInfo = {
      IsEnabled: true,
      Services: [{ Name: 'Ambra M3U / XMLTV', Status: 'Ok' }],
      EnabledUsers: store.users
        .filter((u) => u.user.Policy?.EnableLiveTvAccess !== false)
        .map((u) => u.user.Id),
    }
    return info as T
  }

  if (pathname === '/emby/LiveTv/Channels' && method === 'GET') {
    if (caller.user?.Policy?.EnableLiveTvAccess === false) {
      throw new ApiError(403, '当前账号无 Live TV 访问权限')
    }
    const limit = Number(qs.get('Limit') || 100)
    const sliced = demoLiveTvChannels.slice(0, limit)
    return { Items: sliced, TotalRecordCount: demoLiveTvChannels.length } as T
  }

  const liveTvStreamMatch = pathname.match(/^\/emby\/LiveTv\/Channels\/([^/]+)\/Stream$/)
  if (liveTvStreamMatch && method === 'GET') {
    if (caller.user?.Policy?.EnableLiveTvAccess === false) {
      throw new ApiError(403, '当前账号无 Live TV 访问权限')
    }
    const channelId = decodeURIComponent(liveTvStreamMatch[1])
    const channel = demoLiveTvChannels.find((ch) => ch.Id === channelId)
    if (!channel) {
      throw new ApiError(404, `频道「${channelId}」不存在`)
    }
    return {
      ChannelId: channel.Id,
      Name: channel.Name,
      StreamUrl: DEMO_VIDEO_DATA_URL,
      MimeType: 'video/mp4',
    } as T
  }

  if (pathname === '/emby/LiveTv/Programs' && (method === 'GET' || method === 'POST')) {
    if (caller.user?.Policy?.EnableLiveTvAccess === false) {
      throw new ApiError(403, '当前账号无 Live TV 访问权限')
    }
    const nowMs = Date.now()
    const halfHour = 30 * 60_000
    const oneHour = 60 * 60_000
    const postBody = method === 'POST' ? parseJsonBody(options) : null
    const channelIdsParam = qs.get('ChannelIds')
    const rawChannelIds = Array.isArray(postBody?.ChannelIds)
      ? postBody.ChannelIds.map(String)
      : typeof postBody?.ChannelIds === 'string'
        ? postBody.ChannelIds.split(',')
        : channelIdsParam
          ? channelIdsParam.split(',')
          : null
    const filterSet =
      rawChannelIds && rawChannelIds.length > 0
        ? new Set(rawChannelIds.map((s) => s.trim()).filter(Boolean))
        : null
    const limit = Number(postBody?.Limit || qs.get('Limit') || 100)
    const minEndDateRaw =
      typeof postBody?.MinEndDate === 'string' ? postBody.MinEndDate : qs.get('MinEndDate')
    const maxStartDateRaw =
      typeof postBody?.MaxStartDate === 'string' ? postBody.MaxStartDate : qs.get('MaxStartDate')
    const minEndMs = minEndDateRaw ? Date.parse(minEndDateRaw) : Number.NaN
    const maxStartMs = maxStartDateRaw ? Date.parse(maxStartDateRaw) : Number.NaN

    const epgTemplates: Record<
      string,
      Array<{ name: string; overview: string; offsetStart: number; offsetEnd: number }>
    > = {
      'ch-demo-01': [
        {
          name: '早间要闻回顾',
          overview: '早间重点新闻与时政专题回看。',
          offsetStart: -2 * oneHour,
          offsetEnd: -halfHour,
        },
        {
          name: '新闻联播',
          overview: '每日晚间权威时政与国际要闻播报。',
          offsetStart: -halfHour,
          offsetEnd: halfHour,
        },
        {
          name: '焦点访谈',
          overview: '深度聚焦社会热点与民生话题。',
          offsetStart: halfHour,
          offsetEnd: halfHour + oneHour,
        },
        {
          name: '黄金档剧场',
          overview: '精品国产剧连播。',
          offsetStart: halfHour + oneHour,
          offsetEnd: halfHour + 2 * oneHour,
        },
      ],
      'ch-demo-02': [
        {
          name: '佳片有约：经典科幻之夜',
          overview: '深度影评导赏与高分科幻经典展映。',
          offsetStart: -halfHour,
          offsetEnd: oneHour,
        },
        {
          name: '中国电影报道',
          overview: '聚焦院线新片动态与幕后花絮。',
          offsetStart: oneHour,
          offsetEnd: 2 * oneHour,
        },
      ],
      'ch-demo-03': [
        {
          name: '4K HDR 自然纪录片：蔚蓝星球',
          overview: '超高清 60fps 实拍深海与极地奇观。',
          offsetStart: -halfHour,
          offsetEnd: oneHour,
        },
        {
          name: '杜比视界演示片合集',
          overview: '高动态范围色彩与声场测试节目。',
          offsetStart: oneHour,
          offsetEnd: 2 * oneHour,
        },
      ],
    }

    const allPrograms = demoLiveTvChannels.flatMap((ch) => {
      const templates = epgTemplates[ch.Id] || [
        {
          name: `${ch.Name} 实时节目`,
          overview: `${ch.Name} 正在播出的高清直播内容。`,
          offsetStart: -halfHour,
          offsetEnd: halfHour,
        },
        {
          name: `${ch.Name} 精彩预告`,
          overview: '下一时段精选节目即将开始。',
          offsetStart: halfHour,
          offsetEnd: halfHour + oneHour,
        },
      ]
      return templates.map((tpl, idx) => ({
        Id: `prog-${ch.Id}-${idx + 1}`,
        ChannelId: ch.Id,
        Name: tpl.name,
        Overview: tpl.overview,
        StartDate: new Date(nowMs + tpl.offsetStart).toISOString(),
        EndDate: new Date(nowMs + tpl.offsetEnd).toISOString(),
      }))
    })

    const filtered = allPrograms.filter((p) => {
      if (filterSet && !filterSet.has(p.ChannelId)) return false
      if (Number.isFinite(maxStartMs) && Date.parse(p.StartDate) > maxStartMs) return false
      if (Number.isFinite(minEndMs) && Date.parse(p.EndDate) < minEndMs) return false
      return true
    })
    const sliced = filtered.slice(0, limit)
    return { Items: sliced, TotalRecordCount: filtered.length } as T
  }

  if (pathname === '/emby/LiveTv/Tuners/Discover' && method === 'GET') {
    requireDemoAdmin(caller)
    return [
      {
        Id: 'hdhr-demo-108a3f21',
        Url: 'http://192.168.1.58',
        Type: 'hdhomerun',
        DeviceId: '108A3F21',
        FriendlyName: 'HDHomeRun FLEX 4K',
        TunerCount: 4,
        ImportFavoritesOnly: false,
      },
      {
        Id: 'hdhr-demo-104c9b10',
        Url: 'http://192.168.1.62',
        Type: 'hdhomerun',
        DeviceId: '104C9B10',
        FriendlyName: 'HDHomeRun CONNECT DUO',
        TunerCount: 2,
        ImportFavoritesOnly: false,
      },
    ] as T
  }

  if (pathname === '/emby/LiveTv/TunerHosts') {
    requireDemoAdmin(caller)
    if (method === 'GET') {
      return demoTunerHosts.map((h) => ({ ...h })) as T
    }
    if (method === 'POST') {
      const body = parseJsonBody(options)
      const urlVal = String(body.Url || '').trim()
      if (!urlVal) throw new ApiError(400, 'M3U 地址不能为空')
      const created: LiveTvTunerHostInfo = {
        Id: `tuner-demo-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 5)}`,
        Type: String(body.Type || 'm3u'),
        FriendlyName: String(body.FriendlyName || '').trim() || 'M3U 直播源',
        Url: urlVal,
        TunerCount: typeof body.TunerCount === 'number' ? body.TunerCount : 4,
      }
      demoTunerHosts.push(created)
      pushActivity(
        `已添加 Live TV 直播源「${created.FriendlyName}」`,
        'LiveTvTunerAdded',
        urlVal,
        caller.userId,
      )
      return { ...created } as T
    }
    if (method === 'DELETE') {
      const id = qs.get('id') || ''
      const idx = demoTunerHosts.findIndex((h) => h.Id === id)
      if (idx >= 0) {
        const [removed] = demoTunerHosts.splice(idx, 1)
        pushActivity(
          `已删除 Live TV 直播源「${removed.FriendlyName || id}」`,
          'LiveTvTunerDeleted',
          undefined,
          caller.userId,
        )
      }
      return undefined as T
    }
  }

  const refreshTunerMatch = pathname.match(/^\/emby\/LiveTv\/TunerHosts\/([^/]+)\/Refresh$/)
  if (refreshTunerMatch && method === 'POST') {
    requireDemoAdmin(caller)
    const id = decodeURIComponent(refreshTunerMatch[1])
    const host = demoTunerHosts.find((h) => h.Id === id)
    if (!host) {
      throw new ApiError(404, '未找到指定的 Live TV 直播源')
    }
    if (!host.Url || !host.Url.trim()) {
      throw new ApiError(400, '该直播源未配置可刷新的远程地址')
    }
    const updated: LiveTvTunerHostInfo = {
      ...host,
      ImportedChannelCount: demoLiveTvChannels.length,
    }
    pushActivity(
      `已刷新 Live TV 直播源「${host.FriendlyName || id}」`,
      'LiveTvTunerRefreshed',
      `${demoLiveTvChannels.length} channels`,
      caller.userId,
    )
    return updated as T
  }

  if (pathname === '/emby/LiveTv/ListingProviders') {
    requireDemoAdmin(caller)
    if (method === 'GET') {
      return demoListingProviders.map((p) => ({ ...p })) as T
    }
    if (method === 'POST') {
      const body = parseJsonBody(options)
      const pathVal = String(body.Path || '').trim()
      if (!pathVal) throw new ApiError(400, 'EPG 路径不能为空')
      const created: LiveTvListingProviderInfo = {
        Id: `epg-demo-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 5)}`,
        Type: String(body.Type || 'xmltv'),
        Path: pathVal,
      }
      demoListingProviders.push(created)
      pushActivity(`已添加 XMLTV EPG 节目单来源`, 'LiveTvEpgAdded', pathVal, caller.userId)
      return { ...created } as T
    }
    if (method === 'DELETE') {
      const id = qs.get('id') || ''
      const idx = demoListingProviders.findIndex((p) => p.Id === id)
      if (idx >= 0) {
        demoListingProviders.splice(idx, 1)
        demoLiveTvChannelMappings = demoLiveTvChannelMappings.filter((m) => m.ProviderId !== id)
        pushActivity(`已删除 XMLTV EPG 节目单来源`, 'LiveTvEpgDeleted', undefined, caller.userId)
      }
      return undefined as T
    }
  }

  const canManageDvr = caller.isAdmin || Boolean(caller.user?.Policy?.EnableLiveTvManagement)

  if (pathname === '/emby/LiveTv/ChannelMappingOptions' && method === 'GET') {
    if (!canManageDvr) {
      throw new ApiError(403, '需要管理员或 Live TV 管理权限 (403 Forbidden)')
    }
    const providerId =
      (qs.get('providerId') || qs.get('ProviderId') || '').trim() ||
      (demoListingProviders[0]?.Id ?? '')
    const activeMappings = providerId
      ? demoLiveTvChannelMappings.filter((m) => !m.ProviderId || m.ProviderId === providerId)
      : []
    const tunerChannels = demoLiveTvChannels.map((ch) => ({
      Id: ch.Id,
      Name: ch.Name,
      Number: ch.Number,
      ProviderChannelId:
        activeMappings.find((m) => m.TunerChannelId === ch.Id)?.ProviderChannelId || undefined,
    }))
    const providerChannels = providerId
      ? demoLiveTvChannels.map((ch, idx) => ({
          Id: `xmltv-${ch.Id || idx + 1}`,
          Name: `${ch.Name} (XMLTV)`,
        }))
      : []
    for (const m of activeMappings) {
      if (m.ProviderChannelId && !providerChannels.some((p) => p.Id === m.ProviderChannelId)) {
        providerChannels.push({
          Id: m.ProviderChannelId,
          Name: m.ProviderChannelName || m.ProviderChannelId,
        })
      }
    }
    return {
      TunerChannels: tunerChannels,
      ProviderChannels: providerChannels,
      Mappings: activeMappings.map((m) => ({ ...m })),
      ProviderId: providerId,
      ProviderName: providerId,
    } as T
  }

  if (pathname === '/emby/LiveTv/ChannelMappings') {
    if (!canManageDvr) {
      throw new ApiError(403, '需要管理员或 Live TV 管理权限 (403 Forbidden)')
    }
    if (method === 'GET') {
      return demoLiveTvChannelMappings.map((m) => ({ ...m })) as T
    }
    if (method === 'POST') {
      const body = parseJsonBody(options)
      const tunerChannelId = String(body.TunerChannelId || '').trim()
      const providerChannelId = String(body.ProviderChannelId ?? '').trim()
      let providerId = String(body.ProviderId ?? '').trim()
      if (!providerId && demoListingProviders.length === 1) {
        providerId = demoListingProviders[0].Id || ''
      }
      if (!providerId) {
        throw new ApiError(400, 'ProviderId is required')
      }
      if (!tunerChannelId) {
        throw new ApiError(400, 'TunerChannelId 不能为空')
      }
      const ch = demoLiveTvChannels.find((c) => c.Id === tunerChannelId)
      const existingIdx = demoLiveTvChannelMappings.findIndex(
        (m) =>
          m.TunerChannelId === tunerChannelId && (!m.ProviderId || m.ProviderId === providerId),
      )
      if (!providerChannelId) {
        if (existingIdx >= 0) {
          demoLiveTvChannelMappings.splice(existingIdx, 1)
        }
        pushActivity(
          `已解除频道「${ch?.Name || tunerChannelId}」的 EPG 映射`,
          'LiveTvChannelUnmapped',
          undefined,
          caller.userId,
        )
        return {
          ProviderId: providerId,
          TunerChannelId: tunerChannelId,
          ProviderChannelId: '',
        } as T
      }
      const mapping: LiveTvChannelMapping = {
        ProviderId: providerId,
        TunerChannelId: tunerChannelId,
        TunerChannelName: String(body.TunerChannelName || ch?.Name || tunerChannelId),
        ProviderChannelId: providerChannelId,
        ProviderChannelName: String(body.ProviderChannelName || providerChannelId),
      }
      if (existingIdx >= 0) {
        demoLiveTvChannelMappings[existingIdx] = mapping
      } else {
        demoLiveTvChannelMappings.push(mapping)
      }
      pushActivity(
        `已更新频道映射「${mapping.TunerChannelName} -> ${mapping.ProviderChannelId}」`,
        'LiveTvChannelMapped',
        undefined,
        caller.userId,
      )
      return { ...mapping } as T
    }
  }

  // Live TV DVR 系列录制规则 (SeriesTimers)
  if (pathname === '/emby/LiveTv/SeriesTimers') {
    if (method === 'GET') {
      if (caller.user?.Policy?.EnableLiveTvAccess === false) {
        throw new ApiError(403, '当前账号无 Live TV 访问权限')
      }
      const items = demoLiveTvSeriesTimers.map((t) => ({
        ...t,
        Days: t.Days ? [...t.Days] : [],
      }))
      return { Items: items, TotalRecordCount: items.length } as T
    }
    if (method === 'POST') {
      if (!canManageDvr) throw new ApiError(403, '需要管理员或 DVR 录制管理权限')
      const body = parseJsonBody(options)
      const name = String(body.Name || '').trim()
      if (!name) throw new ApiError(400, '系列录制名称不能为空')
      const created: LiveTvSeriesTimerInfo = {
        Id: `stimer-demo-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 5)}`,
        ChannelId: body.ChannelId ? String(body.ChannelId) : undefined,
        ProgramId: body.ProgramId ? String(body.ProgramId) : undefined,
        SeriesId: body.SeriesId ? String(body.SeriesId) : undefined,
        Name: name,
        Overview: body.Overview ? String(body.Overview) : undefined,
        RecordAnyTime: Boolean(body.RecordAnyTime),
        RecordAnyChannel: Boolean(body.RecordAnyChannel),
        RecordNewOnly: body.RecordNewOnly !== false,
        Days: Array.isArray(body.Days) ? body.Days.map((d) => String(d)) : [],
        PrePaddingSeconds: typeof body.PrePaddingSeconds === 'number' ? body.PrePaddingSeconds : 60,
        PostPaddingSeconds:
          typeof body.PostPaddingSeconds === 'number' ? body.PostPaddingSeconds : 180,
      }
      demoLiveTvSeriesTimers.push(created)
      pushActivity(`已创建系列录制规则「${created.Name}」`, 'LiveTvSeriesTimerCreated', undefined, caller.userId)
      return { ...created } as T
    }
    if (method === 'DELETE') {
      if (!canManageDvr) throw new ApiError(403, '需要管理员或 DVR 录制管理权限')
      const id = qs.get('id') || qs.get('Id') || ''
      demoLiveTvSeriesTimers = demoLiveTvSeriesTimers.filter((t) => t.Id !== id)
      return undefined as T
    }
  }

  const seriesTimerSingleMatch = pathname.match(/^\/emby\/LiveTv\/SeriesTimers\/([^/]+)(?:\/Delete)?$/)
  if (seriesTimerSingleMatch && (method === 'DELETE' || method === 'POST')) {
    if (!canManageDvr) throw new ApiError(403, '需要管理员或 DVR 录制管理权限')
    const id = decodeURIComponent(seriesTimerSingleMatch[1])
    if (method === 'DELETE' || pathname.endsWith('/Delete')) {
      demoLiveTvSeriesTimers = demoLiveTvSeriesTimers.filter((t) => t.Id !== id)
      return undefined as T
    }
  }

  // Live TV DVR 预约录制 (Timers)
  if (pathname === '/emby/LiveTv/Timers') {
    if (method === 'GET') {
      if (caller.user?.Policy?.EnableLiveTvAccess === false) {
        throw new ApiError(403, '当前账号无 Live TV 访问权限')
      }
      const items = demoLiveTvTimers.map((t) => ({ ...t }))
      return { Items: items, TotalRecordCount: items.length } as T
    }
    if (method === 'POST') {
      if (!canManageDvr) throw new ApiError(403, '需要管理员或 DVR 录制管理权限')
      const body = parseJsonBody(options)
      const channelId = String(body.ChannelId || '').trim()
      const name = String(body.Name || '').trim()
      if (!channelId || !name) {
        throw new ApiError(400, '频道 ID 与录制名称不能为空')
      }
      const ch = demoLiveTvChannels.find((c) => c.Id === channelId)
      const created: LiveTvTimerInfo = {
        Id: `timer-demo-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 5)}`,
        ChannelId: channelId,
        ChannelName: String(body.ChannelName || ch?.Name || channelId),
        ProgramId: body.ProgramId ? String(body.ProgramId) : undefined,
        Name: name,
        Overview: body.Overview ? String(body.Overview) : undefined,
        StartDate: String(body.StartDate || new Date().toISOString()),
        EndDate: String(body.EndDate || new Date(Date.now() + 3600_000).toISOString()),
        Status: 'New',
        PrePaddingSeconds:
          typeof body.PrePaddingSeconds === 'number' ? body.PrePaddingSeconds : 0,
        PostPaddingSeconds:
          typeof body.PostPaddingSeconds === 'number' ? body.PostPaddingSeconds : 0,
      }
      demoLiveTvTimers.push(created)
      pushActivity(`已创建 DVR 录制计划「${created.Name}」`, 'LiveTvTimerCreated', undefined, caller.userId)
      return { ...created } as T
    }
    if (method === 'DELETE') {
      if (!canManageDvr) throw new ApiError(403, '需要管理员或 DVR 录制管理权限')
      const id = qs.get('id') || qs.get('Id') || ''
      const idx = demoLiveTvTimers.findIndex((t) => t.Id === id)
      if (idx >= 0) {
        const [removed] = demoLiveTvTimers.splice(idx, 1)
        pushActivity(`已取消 DVR 录制计划「${removed.Name}」`, 'LiveTvTimerDeleted', undefined, caller.userId)
      }
      return undefined as T
    }
  }

  const liveTvTimerDeleteMatch = pathname.match(/^\/emby\/LiveTv\/Timers\/([^/]+)$/)
  if (liveTvTimerDeleteMatch && method === 'DELETE') {
    if (!canManageDvr) throw new ApiError(403, '需要管理员或 DVR 录制管理权限')
    const id = decodeURIComponent(liveTvTimerDeleteMatch[1])
    const idx = demoLiveTvTimers.findIndex((t) => t.Id === id)
    if (idx >= 0) {
      const [removed] = demoLiveTvTimers.splice(idx, 1)
      pushActivity(`已取消 DVR 录制计划「${removed.Name}」`, 'LiveTvTimerDeleted', undefined, caller.userId)
    }
    return undefined as T
  }

  // Live TV DVR 已完成录制 (Recordings)
  if (pathname === '/emby/LiveTv/Recordings') {
    if (method === 'GET') {
      if (caller.user?.Policy?.EnableLiveTvAccess === false) {
        throw new ApiError(403, '当前账号无 Live TV 访问权限')
      }
      const items = demoLiveTvRecordings.map((r) => ({ ...r }))
      return { Items: items, TotalRecordCount: items.length } as T
    }
    if (method === 'DELETE') {
      if (!canManageDvr) throw new ApiError(403, '需要管理员或 DVR 录制管理权限')
      const id = qs.get('id') || qs.get('Id') || ''
      const idx = demoLiveTvRecordings.findIndex((r) => r.Id === id)
      if (idx >= 0) {
        const [removed] = demoLiveTvRecordings.splice(idx, 1)
        pushActivity(`已删除 DVR 录制文件「${removed.Name}」`, 'LiveTvRecordingDeleted', undefined, caller.userId)
      }
      return undefined as T
    }
  }

  const liveTvRecordingDeleteMatch = pathname.match(/^\/emby\/LiveTv\/Recordings\/([^/]+)$/)
  if (liveTvRecordingDeleteMatch && method === 'DELETE') {
    if (!canManageDvr) throw new ApiError(403, '需要管理员或 DVR 录制管理权限')
    const id = decodeURIComponent(liveTvRecordingDeleteMatch[1])
    const idx = demoLiveTvRecordings.findIndex((r) => r.Id === id)
    if (idx >= 0) {
      const [removed] = demoLiveTvRecordings.splice(idx, 1)
      pushActivity(`已删除 DVR 录制文件「${removed.Name}」`, 'LiveTvRecordingDeleted', undefined, caller.userId)
    }
    return undefined as T
  }

  // 离线同步与转码任务 (Sync Jobs)
  if (pathname === '/emby/Sync/Jobs' && method === 'GET') {
    const visibleJobs = caller.isAdmin
      ? demoSyncJobs
      : demoSyncJobs.filter((j) => j.UserId === caller.userId)
    const items = visibleJobs.map((j) => ({ ...j }))
    return { Items: items, TotalRecordCount: items.length } as T
  }

  if (pathname === '/emby/Sync/Jobs' && method === 'POST') {
    const callerUser = store.users.find((u) => u.user.Id === caller.userId)?.user
    if (
      !caller.isAdmin &&
      (!callerUser?.Policy?.EnableSyncTranscoding || !callerUser?.Policy?.EnableContentDownloading)
    ) {
      throw new ApiError(403, '需要离线转码与下载权限 (403 Forbidden)')
    }
    const body = parseJsonBody(options)
    const itemIds = Array.isArray(body.ItemIds) ? body.ItemIds.map(String) : []
    const jobId = `sync-job-${Date.now().toString(36)}`
    const job: DemoSyncJob = {
      Id: jobId,
      Name: String(body.Name || 'Offline Transcode'),
      Status: 'ReadyToTransfer',
      Progress: 100,
      TargetId: String(body.TargetId || 'web-offline'),
      TargetName: 'Web Offline',
      Quality: String(body.Quality || 'High'),
      Profile: String(body.Profile || 'MP4'),
      Bitrate: Number(body.Bitrate || 8_000_000),
      UserId: caller.userId,
      ItemCount: itemIds.length,
      RequestedItemIds: itemIds,
      DateCreated: new Date().toISOString(),
      DateLastModified: new Date().toISOString(),
    }
    demoSyncJobs.unshift(job)
    const createdItems: DemoSyncJobItem[] = itemIds.map((itemId, idx) => {
      const targetItem = store.items.get(itemId)
      const ji: DemoSyncJobItem = {
        Id: `${jobId}-item-${idx + 1}`,
        JobId: jobId,
        ItemId: itemId,
        ItemName: targetItem?.Name || itemId,
        TargetId: job.TargetId,
        Status: 'ReadyToTransfer',
        Progress: 100,
      }
      demoSyncJobItems.unshift(ji)
      return ji
    })
    return { Job: job, JobItems: createdItems } as T
  }

  if (pathname === '/emby/Sync/JobItems' && method === 'GET') {
    const jobIdFilter = qs.get('JobId') || ''
    const allowedJobIds = new Set(
      (caller.isAdmin ? demoSyncJobs : demoSyncJobs.filter((j) => j.UserId === caller.userId)).map(
        (j) => j.Id,
      ),
    )
    const filtered = demoSyncJobItems.filter(
      (ji) => allowedJobIds.has(ji.JobId) && (!jobIdFilter || ji.JobId === jobIdFilter),
    )
    return { Items: filtered, TotalRecordCount: filtered.length } as T
  }

  const syncJobDeleteMatch = pathname.match(/^\/emby\/Sync\/Jobs\/([^/]+)$/)
  if (syncJobDeleteMatch && method === 'DELETE') {
    const id = decodeURIComponent(syncJobDeleteMatch[1])
    const idx = demoSyncJobs.findIndex((j) => j.Id === id)
    if (idx >= 0) {
      if (!caller.isAdmin && demoSyncJobs[idx].UserId !== caller.userId) {
        throw new ApiError(403, '无权取消其他用户的同步任务 (403 Forbidden)')
      }
      const [removed] = demoSyncJobs.splice(idx, 1)
      pushActivity(`已取消同步任务「${removed.Name}」`, 'SyncJobDeleted', undefined, caller.userId)
    }
    return undefined as T
  }

  // Webhooks 事件通知管理（含合法 http/https 协议校验）
  if (pathname === '/emby/Webhooks') {
    requireDemoAdmin(caller)
    if (method === 'GET') {
      return demoWebhooks.map((w) => sanitizeWebhookForResponse(w)) as T
    }
    if (method === 'POST') {
      const body = parseJsonBody(options)
      const name = String(body.Name || '').trim()
      const rawUrl = String(body.Url || '').trim()
      if (!name || !rawUrl) {
        throw new ApiError(400, 'Webhook 名称与推送 URL 不能为空')
      }
      const urlVal = validateHttpUrl(rawUrl, 'Webhook 推送 URL')
      const events = Array.isArray(body.Events)
        ? body.Events.map((e) => String(e).trim()).filter(Boolean)
        : ['*']
      const clearSecret = Boolean(body.ClearSecret)
      const incomingSecret =
        typeof body.Secret === 'string' && body.Secret.trim() ? body.Secret.trim() : undefined
      const formatVal =
        typeof body.Format === 'string' && body.Format.trim() ? body.Format.trim().toLowerCase() : ''
      const enabledVal = body.Enabled !== undefined ? Boolean(body.Enabled) : true
      const existingId = typeof body.Id === 'string' ? body.Id.trim() : ''
      const existingIdx = existingId ? demoWebhooks.findIndex((w) => w.Id === existingId) : -1

      if (existingIdx >= 0) {
        const prev = demoWebhooks[existingIdx]
        const endpointKey = (raw: string): string => {
          try {
            const parsed = new URL(raw)
            return `${parsed.origin}${parsed.pathname}`
          } catch {
            return raw
          }
        }
        const endpointChanged = endpointKey(prev.Url) !== endpointKey(urlVal)
        const nextSecret = clearSecret
          ? undefined
          : (incomingSecret ?? (endpointChanged ? undefined : prev.Secret))
        const updated: WebhookInfo = {
          ...prev,
          Name: name,
          Url: urlVal,
          Secret: nextSecret,
          HasSecret: Boolean(nextSecret),
          Format: formatVal || prev.Format || 'ambra',
          Events: events.length > 0 ? events : ['*'],
          Enabled: enabledVal,
        }
        demoWebhooks[existingIdx] = updated
        pushActivity(`已更新 Webhook「${updated.Name}」`, 'WebhookUpdated', undefined, caller.userId)
        return sanitizeWebhookForResponse(updated) as T
      }

      const created: WebhookInfo = {
        Id: `wh-demo-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 5)}`,
        Name: name,
        Url: urlVal,
        Secret: incomingSecret,
        HasSecret: Boolean(incomingSecret),
        Format: formatVal || 'ambra',
        Events: events.length > 0 ? events : ['*'],
        Enabled: enabledVal,
        CreatedAt: Math.floor(Date.now() / 1000),
      }
      demoWebhooks.push(created)
      pushActivity(`已创建 Webhook「${created.Name}」`, 'WebhookCreated', undefined, caller.userId)
      return sanitizeWebhookForResponse(created) as T
    }
  }

  if (pathname === '/emby/Webhooks/Test' && method === 'POST') {
    requireDemoAdmin(caller)
    const body = parseJsonBody(options)
    const id = typeof body.Id === 'string' ? body.Id.trim() : ''
    const existing = id ? demoWebhooks.find((w) => w.Id === id) : undefined
    const rawTargetUrl = String(body.Url || existing?.Url || '').trim()
    const targetUrl = validateHttpUrl(rawTargetUrl, 'Webhook 测试 URL')
    if (targetUrl.includes('fail.invalid') || targetUrl.includes('/fail-test')) {
      const failRes: WebhookTestResult = {
        Success: false,
        StatusCode: 502,
        DurationMs: 128,
        Error: '远端 Webhook 端点返回 502 Bad Gateway',
      }
      return failRes as T
    }
    const res: WebhookTestResult = {
      Success: true,
      StatusCode: 200,
      DurationMs: 42,
    }
    return res as T
  }

  const webhookDeleteMatch = pathname.match(/^\/emby\/Webhooks\/([^/]+)$/)
  if (webhookDeleteMatch && method === 'DELETE') {
    requireDemoAdmin(caller)
    const id = decodeURIComponent(webhookDeleteMatch[1])
    const idx = demoWebhooks.findIndex((w) => w.Id === id)
    if (idx >= 0) {
      const [removed] = demoWebhooks.splice(idx, 1)
      pushActivity(`已删除 Webhook「${removed.Name}」`, 'WebhookDeleted', undefined, caller.userId)
    }
    return undefined as T
  }

  // 家长控制内容分级列表
  if (pathname === '/emby/Localization/ParentalRatings' && method === 'GET') {
    return DEMO_PARENTAL_RATINGS.map((r) => ({ ...r })) as T
  }

  const runTaskMatch = pathname.match(/^\/emby\/ScheduledTasks\/Running\/([^/]+)$/)
  if (runTaskMatch && method === 'POST') {
    requireDemoAdmin(caller)
    const taskId = decodeURIComponent(runTaskMatch[1])
    const task = store.scheduledTasks.find((t) => t.Id === taskId)
    if (!task) throw new ApiError(404, '计划任务不存在')
    const now = new Date().toISOString()
    task.State = 'Idle'
    task.CurrentProgressPercentage = 100
    task.LastExecutionResult = {
      Status: 'Completed',
      StartTimeUtc: now,
      EndTimeUtc: now,
    }
    pushActivity(`手动执行计划任务「${task.Name}」完成`, 'ScheduledTaskCompleted', undefined, caller.userId)
    return undefined as T
  }

  if (runTaskMatch && method === 'DELETE') {
    requireDemoAdmin(caller)
    const taskId = decodeURIComponent(runTaskMatch[1])
    const task = store.scheduledTasks.find((t) => t.Id === taskId)
    if (!task) throw new ApiError(404, '计划任务不存在')
    const now = new Date().toISOString()
    task.State = 'Idle'
    task.CurrentProgressPercentage = 0
    task.LastExecutionResult = {
      Status: 'Aborted',
      StartTimeUtc: now,
      EndTimeUtc: now,
    }
    pushActivity(`已手动停止计划任务「${task.Name}」`, 'ScheduledTaskStopped', undefined, caller.userId)
    return undefined as T
  }

  if (pathname === '/emby/System/Logs/Query' && method === 'GET') {
    requireDemoAdmin(caller)
    return [...store.serverLogs] as T
  }

  const logContentMatch = pathname.match(/^\/emby\/System\/Logs\/([^/]+)$/)
  if (logContentMatch && method === 'GET') {
    requireDemoAdmin(caller)
    const name = decodeURIComponent(logContentMatch[1])
    const content = store.serverLogContents.get(name)
    if (content === undefined) throw new ApiError(404, `日志文件 ${name} 不存在`)
    return content as T
  }

  // ==================== 13. 榜单缓存与自动打标 ====================
  if (pathname === '/emby/System/Rankings' && method === 'GET') {
    const summary: RankingsSummary = {
      douban_top250: {
        chart: 'douban_top250',
        source: '豆瓣电影 Top 250 (Demo 内存缓存)',
        updated_at: rankingsState.doubanUpdatedAt,
        count: 250,
      },
      imdb_top250: {
        chart: 'imdb_top250',
        source: 'IMDb Top 250 (Demo 内存缓存)',
        updated_at: rankingsState.imdbUpdatedAt,
        count: 250,
      },
      tmdb_trending: {
        chart: 'tmdb_trending',
        source: 'TMDB Trending Weekly (Demo 内存缓存)',
        updated_at: rankingsState.tmdbTrendingUpdatedAt,
        count: 40,
      },
      douban_trending_movie: {
        chart: 'douban_trending_movie',
        source: '豆瓣热门电影 (Demo 内存缓存)',
        updated_at: rankingsState.doubanTrendingMovieUpdatedAt,
        count: 50,
      },
      douban_trending_tv: {
        chart: 'douban_trending_tv',
        source: '豆瓣热门剧集 (Demo 内存缓存)',
        updated_at: rankingsState.doubanTrendingTvUpdatedAt,
        count: 50,
      },
    }
    return summary as T
  }

  if (pathname === '/emby/System/Rankings/Refresh' && method === 'POST') {
    requireDemoAdmin(caller)
    const now = new Date().toISOString()
    rankingsState.doubanUpdatedAt = now
    rankingsState.imdbUpdatedAt = now
    rankingsState.tmdbTrendingUpdatedAt = now
    rankingsState.doubanTrendingMovieUpdatedAt = now
    rankingsState.doubanTrendingTvUpdatedAt = now

    let matchedItems = 0
    let tagsAdded = 0

    for (const item of store.items.values()) {
      if (item.Type !== 'Movie' && item.Type !== 'Series') continue
      const tmdbId = item.ProviderIds?.Tmdb || ''
      const inDouban =
        DEMO_DOUBAN_TOP250_TMDB_IDS.has(tmdbId) || Boolean(item.Tags?.includes('豆瓣Top250'))
      const inImdb =
        DEMO_IMDB_TOP250_TMDB_IDS.has(tmdbId) || Boolean(item.Tags?.includes('IMDb Top250'))
      const inTmdbTrending =
        DEMO_TMDB_TRENDING_TMDB_IDS.has(tmdbId) || Boolean(item.Tags?.includes('TMDB热门'))
      const inDoubanTrendingMovie =
        item.Type === 'Movie' &&
        (DEMO_DOUBAN_TRENDING_MOVIE_TMDB_IDS.has(tmdbId) ||
          Boolean(item.Tags?.includes('豆瓣热门电影')))
      const inDoubanTrendingTv =
        item.Type === 'Series' &&
        (DEMO_DOUBAN_TRENDING_TV_TMDB_IDS.has(tmdbId) ||
          Boolean(item.Tags?.includes('豆瓣热门剧集')))
      const inAnyTrending =
        inTmdbTrending ||
        inDoubanTrendingMovie ||
        inDoubanTrendingTv ||
        Boolean(item.Tags?.includes('Trending'))

      if (!inDouban && !inImdb && !inAnyTrending) continue
      matchedItems++
      const tags = new Set(item.Tags || [])
      if (inDouban && !tags.has('豆瓣Top250')) {
        tags.add('豆瓣Top250')
        tagsAdded++
      }
      if (inImdb && !tags.has('IMDb Top250')) {
        tags.add('IMDb Top250')
        tagsAdded++
      }
      if (inAnyTrending && !tags.has('Trending')) {
        tags.add('Trending')
        tagsAdded++
      }
      if (inTmdbTrending && !tags.has('TMDB热门')) {
        tags.add('TMDB热门')
        tagsAdded++
      }
      if (inDoubanTrendingMovie && !tags.has('豆瓣热门电影')) {
        tags.add('豆瓣热门电影')
        tagsAdded++
      }
      if (inDoubanTrendingTv && !tags.has('豆瓣热门剧集')) {
        tags.add('豆瓣热门剧集')
        tagsAdded++
      }
      item.Tags = Array.from(tags)
    }

    pushActivity(
      '已同步豆瓣 Top 250 / IMDb Top 250 / TMDB 热门 / 豆瓣热门电影与剧集缓存',
      'RankingsSynced',
      `命中 ${matchedItems} 部影片，新增标签 ${tagsAdded} 个`,
      caller.userId,
    )

    const result: RankingsRefreshResult = {
      douban_count: 250,
      imdb_count: 250,
      tmdb_trending_count: 40,
      douban_trending_movie_count: 50,
      douban_trending_tv_count: 50,
      matched_items: matchedItems,
      tags_added: tagsAdded,
      synced_at: now,
    }
    return result as T
  }

  // ==================== 14. 媒体元数据、图片、远端字幕搜索下载、远端识别与多版本 ====================
  const remoteSubtitlesMatch = pathname.match(
    /^\/emby\/Items\/([^/]+)\/RemoteSearch\/Subtitles\/([^/]+)$/,
  )
  if (remoteSubtitlesMatch) {
    requireDemoAdmin(caller)
    const itemId = decodeURIComponent(remoteSubtitlesMatch[1])
    const param = decodeURIComponent(remoteSubtitlesMatch[2])
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    if (!canDemoUserAccessItem(caller.user, item)) {
      throw new ApiError(403, '受家长控制或媒体库访问权限限制，无权搜索或下载该条目字幕')
    }

    if (method === 'GET') {
      const lang = param || 'chi'
      const lookupPlugin = (id: string, fallbackPriority: number) => {
        const found = store.plugins.find((p) => p.Id === id)
        return {
          enabled: found?.Enabled === true,
          priority: found?.Priority ?? fallbackPriority,
          name: found?.Name,
        }
      }
      const osMeta = lookupPlugin('ambra.builtin.opensubtitles', 25)
      const assrtMeta = lookupPlugin('ambra.builtin.assrt', 28)
      const zimukuMeta = lookupPlugin('ambra.builtin.zimuku', 32)
      const subhdMeta = lookupPlugin('ambra.builtin.subhd', 35)

      const candidates: Array<{
        enabled: boolean
        priority: number
        info: RemoteSubtitleInfo
      }> = [
        {
          enabled: osMeta.enabled,
          priority: osMeta.priority,
          info: {
            Id: `sub-remote-${itemId}-${lang}-opensubtitles`,
            Name: `${item.Name}.${lang}.简体中英双语.srt`,
            ProviderName: osMeta.name || 'OpenSubtitles',
            Language: lang,
            ThreeLetterISOLanguageName: lang,
            Format: 'srt',
            CommunityRating: 9.4,
            DownloadCount: 1280,
            IsHashMatch: true,
          },
        },
        {
          enabled: assrtMeta.enabled,
          priority: assrtMeta.priority,
          info: {
            Id: `sub-remote-${itemId}-${lang}-assrt`,
            Name: `${item.Name}.${lang}.特效字幕.ass`,
            ProviderName: assrtMeta.name || 'Assrt 射手网(伪)',
            Language: lang,
            ThreeLetterISOLanguageName: lang,
            Format: 'ass',
            CommunityRating: 9.3,
            DownloadCount: 960,
            IsHashMatch: false,
          },
        },
        {
          enabled: zimukuMeta.enabled,
          priority: zimukuMeta.priority,
          info: {
            Id: `sub-remote-${itemId}-${lang}-zimuku`,
            Name: `${item.Name}.${lang}.蓝光原盘简繁双语.ass`,
            ProviderName: zimukuMeta.name || 'Zimuku 字幕库',
            Language: lang,
            ThreeLetterISOLanguageName: lang,
            Format: 'ass',
            CommunityRating: 9.2,
            DownloadCount: 820,
            IsHashMatch: false,
          },
        },
        {
          enabled: subhdMeta.enabled,
          priority: subhdMeta.priority,
          info: {
            Id: `sub-remote-${itemId}-${lang}-subhd`,
            Name: `${item.Name}.${lang}.官方精校中字.srt`,
            ProviderName: subhdMeta.name || 'SubHD 字幕站',
            Language: lang,
            ThreeLetterISOLanguageName: lang,
            Format: 'srt',
            CommunityRating: 9.0,
            DownloadCount: 640,
            IsHashMatch: false,
          },
        },
      ]

      const enabledOnline = candidates
        .filter((c) => c.enabled === true)
        .sort((a, b) => a.priority - b.priority)

      if (enabledOnline.length > 0) {
        return enabledOnline.map((c) => c.info) as T
      }

      const chineseVariant = store.plugins.find((p) => p.Id === 'ambra.subtitle.chinese-variant')
      if (chineseVariant?.Enabled === true) {
        return [
          {
            Id: `sub-remote-${itemId}-${lang}-demo-sample`,
            Name: `${item.Name}.${lang}.简体中英双语.srt`,
            ProviderName: chineseVariant.Name || 'Ambra Demo Subtitle',
            Language: lang,
            ThreeLetterISOLanguageName: lang,
            Format: 'srt',
            CommunityRating: 9.2,
            DownloadCount: 512,
            IsHashMatch: true,
          },
        ] as T
      }

      return [] as T
    }
    if (method === 'POST') {
      const subtitleId = param
      const reqMsId = (qs.get('MediaSourceId') || qs.get('mediaSourceId') || '').trim()
      let src = item.MediaSources?.[0]
      if (reqMsId) {
        const reqNorm = reqMsId.replace(/-/g, '').toLowerCase()
        src = (item.MediaSources || []).find(
          (ms) => ms.Id === reqMsId || ms.Id.replace(/-/g, '').toLowerCase() === reqNorm,
        )
        if (!src) {
          throw new ApiError(404, 'MediaSource not found')
        }
      }
      if (src) {
        const streams = src.MediaStreams || []
        const nextIdx = streams.reduce((max, s) => Math.max(max, s.Index), -1) + 1
        streams.push({
          Type: 'Subtitle',
          Index: nextIdx,
          Codec: 'vtt',
          Language: 'chi',
          DisplayLanguage: '简体中文',
          Title: `远端下载字幕 (${subtitleId})`,
          DisplayTitle: '远端下载字幕',
          SubVariant: 'chs',
          IsDefault: false,
          IsExternal: true,
          DeliveryMethod: 'External',
          DeliveryUrl: makeDemoVttDataUrl(item.Name),
        })
        src.MediaStreams = streams
      }
      pushActivity(`已为「${item.Name}」下载远端字幕`, 'RemoteSubtitleDownloaded', subtitleId, caller.userId)
      return undefined as T
    }
  }

  const remoteSearchMatch = pathname.match(
    /^\/emby\/Items\/RemoteSearch\/(Movie|Series|Season|Episode|BoxSet|MusicAlbum|MusicArtist|MusicVideo|Person|Book|Game|Trailer)$/,
  )
  if (remoteSearchMatch && method === 'POST') {
    requireDemoAdmin(caller)
    const itemType = remoteSearchMatch[1]
    const body = parseJsonBody(options)
    const searchInfo = (body.SearchInfo && typeof body.SearchInfo === 'object'
      ? (body.SearchInfo as Record<string, unknown>)
      : body) as {
      Name?: string
      Year?: number
      ProviderIds?: Record<string, string>
    }
    const qName = String(searchInfo.Name || '').trim()
    const qYear = searchInfo.Year ? Number(searchInfo.Year) : undefined
    const qTmdb = searchInfo.ProviderIds?.Tmdb?.trim()
    const qImdb = searchInfo.ProviderIds?.Imdb?.trim()

    const exactPool = Array.from(store.items.values()).filter((it) => it.Type === itemType)
    const pool =
      exactPool.length > 0
        ? exactPool
        : Array.from(store.items.values()).filter(
            (it) => it.Type === 'Movie' || it.Type === 'Series',
          )

    const scored = pool
      .map((it) => {
        let score = 0
        if (qTmdb && it.ProviderIds?.Tmdb === qTmdb) score += 100
        if (qImdb && it.ProviderIds?.Imdb === qImdb) score += 100
        if (qName && matchesFuzzySearch(it, qName)) score += 50
        if (qYear && it.ProductionYear === qYear) score += 20
        return { item: it, score }
      })
      .sort((a, b) => b.score - a.score)

    const topItems =
      scored.filter((s) => s.score > 0).length > 0
        ? scored
            .filter((s) => s.score > 0)
            .slice(0, 5)
            .map((s) => s.item)
        : pool.slice(0, 4)

    const results: RemoteSearchResult[] = topItems.map((it) => {
      const art = store.artById.get(it.Id)
      return {
        Name: it.Name,
        ProductionYear: it.ProductionYear,
        PremiereDate: it.PremiereDate,
        ImageUrl: art?.poster,
        BackdropUrl: art?.backdrop,
        SearchProviderName: 'TheMovieDb',
        Overview: it.Overview,
        ProviderIds: { ...(it.ProviderIds || {}) },
      }
    })

    if (qName && !results.some((r) => r.Name.toLowerCase() === qName.toLowerCase())) {
      const donor = topItems[0] || pool[0]
      const donorArt = donor ? store.artById.get(donor.Id) : undefined
      results.unshift({
        Name: qName,
        ProductionYear: qYear || 2024,
        ImageUrl: donorArt?.poster,
        BackdropUrl: donorArt?.backdrop,
        SearchProviderName: 'TheMovieDb',
        Overview: `来自 TMDB 的「${qName}」高清元数据匹配结果，支持一键写入片名、年份、简介、外部 ID 与官方海报/剧照。`,
        ProviderIds: {
          Tmdb: qTmdb || '990250',
          ...(qImdb ? { Imdb: qImdb } : { Imdb: 'tt9900250' }),
        },
      })
    }

    return results as T
  }

  const remoteApplyMatch = pathname.match(/^\/emby\/Items\/RemoteSearch\/Apply\/([^/]+)$/)
  if (remoteApplyMatch && method === 'POST') {
    requireDemoAdmin(caller)
    const itemId = decodeURIComponent(remoteApplyMatch[1])
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    const body = parseJsonBody(options) as unknown as RemoteSearchResult
    const replaceAllImages = qs.get('ReplaceAllImages') !== 'false'

    if (body.Name) {
      item.Name = body.Name
      item.SortName = body.Name.toLowerCase()
    }
    if (body.ProductionYear !== undefined && body.ProductionYear !== null) {
      item.ProductionYear = Number(body.ProductionYear)
    }
    if (body.PremiereDate) {
      item.PremiereDate = body.PremiereDate
    }
    if (body.Overview) {
      item.Overview = body.Overview
    }
    if (body.ProviderIds && Object.keys(body.ProviderIds).length > 0) {
      item.ProviderIds = { ...(item.ProviderIds || {}), ...body.ProviderIds }
    }
    if (replaceAllImages && (body.ImageUrl || body.BackdropUrl)) {
      const prevArt = store.artById.get(itemId) || { poster: '', backdrop: '' }
      const nextTag = `demo-id-${Date.now().toString(36)}`
      store.artById.set(itemId, {
        ...prevArt,
        poster: body.ImageUrl || prevArt.poster,
        backdrop: body.BackdropUrl || prevArt.backdrop,
      })
      if (body.ImageUrl) {
        item.ImageTags = { ...(item.ImageTags || {}), Primary: nextTag }
      }
      if (body.BackdropUrl) {
        item.BackdropImageTags = [nextTag]
      }
    }
    item.Etag = `etag-${Date.now().toString(36)}`
    pushActivity(`已将远端识别结果应用于「${item.Name}」`, 'ItemIdentified', undefined, caller.userId)
    return undefined as T
  }

  const itemThemeSongsMatch = pathname.match(/^\/emby\/Items\/([^/]+)\/ThemeSongs$/)
  if (itemThemeSongsMatch && method === 'GET') {
    const itemId = decodeURIComponent(itemThemeSongsMatch[1])
    const item = store.items.get(itemId)
    if (!item || !canDemoUserAccessItem(caller.user, item)) {
      return { Items: [], TotalRecordCount: 0 } as T
    }
    const themeSong: BaseItemDto = {
      Id: `theme-${item.Id}`,
      Name: `${item.Name} — 原声主题曲`,
      ServerId: DEMO_SERVER_ID,
      Type: 'Audio',
      MediaType: 'Audio',
      Album: `${item.Name} (Original Soundtrack)`,
      Artists: ['Ambra Demo Orchestra'],
      RunTimeTicks: 200_000_000,
      ParentId: item.Id,
    }
    return { Items: [themeSong], TotalRecordCount: 1 } as T
  }

  const itemInstantMixMatch = pathname.match(/^\/emby\/Items\/([^/]+)\/InstantMix$/)
  if (itemInstantMixMatch && method === 'GET') {
    const itemId = decodeURIComponent(itemInstantMixMatch[1])
    const qUserId = qs.get('UserId') || caller.userId
    if (qs.get('UserId')) requireSelfOrAdmin(caller, qUserId)
    const targetUser = resolveUserDto(qUserId, caller)
    const limit = Math.max(1, Number(qs.get('Limit') || 50))
    const seed = store.items.get(itemId)
    const audioItems = Array.from(store.items.values())
      .filter((it) => it.Type === 'Audio' || it.MediaType === 'Audio')
      .filter((it) => canDemoUserAccessItem(targetUser, it))
      .map((it) => projectItemForUser(it, qUserId))
    const ordered = [...audioItems].sort((a, b) => {
      const aSeed = a.Id === itemId ? -1 : 0
      const bSeed = b.Id === itemId ? -1 : 0
      if (aSeed !== bSeed) return aSeed - bSeed
      const aSameArtist =
        seed?.Artists?.length && a.Artists?.some((ar) => seed.Artists?.includes(ar)) ? -1 : 0
      const bSameArtist =
        seed?.Artists?.length && b.Artists?.some((ar) => seed.Artists?.includes(ar)) ? -1 : 0
      return aSameArtist - bSameArtist
    })
    const sliced = ordered.slice(0, limit)
    return { Items: sliced, TotalRecordCount: ordered.length } as T
  }

  const itemRefreshMatch = pathname.match(/^\/emby\/Items\/([^/]+)\/Refresh$/)
  if (itemRefreshMatch && method === 'POST') {
    requireDemoAdmin(caller)
    const itemId = decodeURIComponent(itemRefreshMatch[1])
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    item.Etag = `etag-${Date.now().toString(36)}`
    pushActivity(`已刷新「${item.Name}」的元数据`, 'ItemRefreshed', undefined, caller.userId)
    return undefined as T
  }

  const itemEpisodeGroupsMatch = pathname.match(/^\/emby\/Items\/([^/]+)\/EpisodeGroups$/)
  if (itemEpisodeGroupsMatch && method === 'GET') {
    requireDemoAdmin(caller)
    const itemId = decodeURIComponent(itemEpisodeGroupsMatch[1])
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    const providerIds = item.ProviderIds || {}
    const tmdbEntry = Object.entries(providerIds).find(
      ([k, v]) => k.toLowerCase() === 'tmdb' && typeof v === 'string' && v.trim(),
    )
    const tmdbId = tmdbEntry ? tmdbEntry[1].trim() : ''
    const currentGroupId =
      Object.entries(providerIds).find(
        ([k, v]) => k.toLowerCase() === 'tmdbepisodegroup' && typeof v === 'string' && v.trim(),
      )?.[1]?.trim() || ''

    if (!tmdbId) {
      const emptyRes: SeriesEpisodeGroupsResponse = {
        tmdb_id: '',
        current_group_id: currentGroupId,
        groups: [],
      }
      return emptyRes as T
    }

    const seriesSeasons = Array.from(store.items.values()).filter(
      (it) => it.Type === 'Season' && (it.SeriesId === itemId || it.ParentId === itemId),
    )
    const seriesEpisodes = Array.from(store.items.values()).filter(
      (it) => it.Type === 'Episode' && it.SeriesId === itemId,
    )
    const epCount = seriesEpisodes.length > 0 ? seriesEpisodes.length : 24
    const seasonCount = seriesSeasons.length > 0 ? seriesSeasons.length : 2
    const networkName = item.Studios?.[0]?.Name || 'TMDB Network'

    const groups: TmdbEpisodeGroup[] = [
      {
        id: `demo-eg-dvd-${tmdbId}`,
        name: 'DVD Order',
        description: 'Official Blu-ray / DVD disc release ordering with restored episode splits.',
        type: 3,
        type_name: 'DVD',
        episode_count: epCount,
        group_count: seasonCount,
        network: networkName,
      },
      {
        id: `demo-eg-abs-${tmdbId}`,
        name: 'Absolute Order',
        description: 'Continuous single-season numbering across all episodes.',
        type: 2,
        type_name: 'Absolute',
        episode_count: epCount,
        group_count: 1,
        network: networkName,
      },
      {
        id: `demo-eg-arc-${tmdbId}`,
        name: 'Story Arc',
        description: 'Episodes grouped by major narrative arcs rather than broadcast seasons.',
        type: 5,
        type_name: 'Story arc',
        episode_count: epCount,
        group_count: Math.max(seasonCount + 1, 3),
      },
    ]

    const res: SeriesEpisodeGroupsResponse = {
      tmdb_id: tmdbId,
      current_group_id: currentGroupId,
      groups,
    }
    return res as T
  }

  const itemEpisodeGroupMatch = pathname.match(/^\/emby\/Items\/([^/]+)\/EpisodeGroup$/)
  if (itemEpisodeGroupMatch && method === 'POST') {
    requireDemoAdmin(caller)
    const itemId = decodeURIComponent(itemEpisodeGroupMatch[1])
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    const body = parseJsonBody(options)
    const groupId = typeof body.group_id === 'string' ? body.group_id.trim() : ''
    const refreshChildren = body.refresh_children !== false

    if (groupId === '') {
      if (item.ProviderIds) {
        const nextIds = { ...item.ProviderIds }
        for (const k of Object.keys(nextIds)) {
          if (k.toLowerCase() === 'tmdbepisodegroup') {
            delete nextIds[k]
          }
        }
        item.ProviderIds = nextIds
      }
    } else {
      item.ProviderIds = {
        ...(item.ProviderIds || {}),
        TmdbEpisodeGroup: groupId,
      }
    }

    let refreshedCount = 0
    if (refreshChildren) {
      for (const child of store.items.values()) {
        if (
          (child.Type === 'Season' || child.Type === 'Episode') &&
          (child.SeriesId === itemId || child.ParentId === itemId)
        ) {
          child.Etag = `etag-${Date.now().toString(36)}`
          refreshedCount += 1
        }
      }
    }

    item.Etag = `etag-${Date.now().toString(36)}`
    pushActivity(
      groupId
        ? `已为「${item.Name}」应用剧集组 ${groupId}`
        : `已将「${item.Name}」恢复为默认播出顺序`,
      'ItemRefreshed',
      undefined,
      caller.userId,
    )

    const res: SetSeriesEpisodeGroupResponse = {
      series_id: itemId,
      group_id: groupId,
      refreshed_count: refreshedCount,
    }
    return res as T
  }

  const itemImagesListMatch = pathname.match(/^\/emby\/Items\/([^/]+)\/Images$/)
  if (itemImagesListMatch && method === 'GET') {
    const itemId = decodeURIComponent(itemImagesListMatch[1])
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    if (!canDemoUserAccessItem(caller.user, item)) {
      throw new ApiError(403, '受家长控制或媒体库访问权限限制，无权访问该条目图片')
    }
    const art = store.artById.get(itemId)
    const list: ItemImageInfo[] = []
    if (item.ImageTags?.Primary && art?.poster) {
      list.push({
        ImageType: 'Primary',
        ImageIndex: 0,
        Filename: 'poster.jpg',
        Width: 1000,
        Height: 1500,
        Size: 286_400,
        ImageTag: item.ImageTags.Primary,
      })
    }
    if (item.BackdropImageTags && item.BackdropImageTags.length > 0 && art?.backdrop) {
      list.push({
        ImageType: 'Backdrop',
        ImageIndex: 0,
        Filename: 'backdrop.jpg',
        Width: 1920,
        Height: 1080,
        Size: 542_800,
        ImageTag: item.BackdropImageTags[0],
      })
    }
    return list as T
  }

  const remoteImagesDownloadMatch = pathname.match(
    /^\/emby\/Items\/([^/]+)\/RemoteImages\/Download$/,
  )
  if (remoteImagesDownloadMatch && method === 'POST') {
    requireDemoAdmin(caller)
    const itemId = decodeURIComponent(remoteImagesDownloadMatch[1])
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    const imgType = qs.get('Type') || 'Primary'
    const imageUrl = qs.get('ImageUrl') || ''
    if (!imageUrl) throw new ApiError(400, 'ImageUrl 不能为空')

    const prevArt = store.artById.get(itemId) || { poster: '', backdrop: '' }
    const nextTag = `demo-img-${Date.now().toString(36)}`
    if (imgType.toLowerCase() === 'backdrop') {
      store.artById.set(itemId, { ...prevArt, backdrop: imageUrl })
      item.BackdropImageTags = [nextTag]
    } else {
      store.artById.set(itemId, { ...prevArt, poster: imageUrl })
      item.ImageTags = { ...(item.ImageTags || {}), Primary: nextTag }
    }
    pushActivity(`已为「${item.Name}」替换远端 ${imgType} 图片`, 'ItemImageUpdated', undefined, caller.userId)
    return undefined as T
  }

  const remoteImagesMatch = pathname.match(/^\/emby\/Items\/([^/]+)\/RemoteImages$/)
  if (remoteImagesMatch && method === 'GET') {
    requireDemoAdmin(caller)
    const itemId = decodeURIComponent(remoteImagesMatch[1])
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    const filterType = qs.get('Type') || ''

    const images: RemoteImageInfo[] = []
    const seenUrls = new Set<string>()

    const candidateIds = [
      itemId,
      ...Array.from(store.items.values())
        .filter((it) => it.Id !== itemId && (it.Type === 'Movie' || it.Type === 'Series'))
        .map((it) => it.Id),
    ]

    for (const cid of candidateIds) {
      const art = store.artById.get(cid)
      if (!art) continue
      if (
        (!filterType || filterType.toLowerCase() === 'primary') &&
        art.poster &&
        art.poster.startsWith('http') &&
        !seenUrls.has(art.poster)
      ) {
        seenUrls.add(art.poster)
        images.push({
          ProviderName: 'TheMovieDb',
          Url: art.poster,
          ThumbnailUrl: art.poster,
          Width: 1000,
          Height: 1500,
          CommunityRating: cid === itemId ? 9.2 : 8.6,
          VoteCount: cid === itemId ? 128 : 64,
          Language: cid === itemId ? 'zh' : 'en',
          Type: 'Primary',
        })
      }
      if (
        (!filterType || filterType.toLowerCase() === 'backdrop') &&
        art.backdrop &&
        art.backdrop.startsWith('http') &&
        !seenUrls.has(art.backdrop)
      ) {
        seenUrls.add(art.backdrop)
        images.push({
          ProviderName: 'TheMovieDb',
          Url: art.backdrop,
          ThumbnailUrl: art.backdrop,
          Width: 1920,
          Height: 1080,
          CommunityRating: cid === itemId ? 9.4 : 8.8,
          VoteCount: cid === itemId ? 96 : 48,
          Language: 'null',
          Type: 'Backdrop',
        })
      }
      const extraArtTypes = ['logo', 'thumb', 'banner', 'art', 'disc']
      const normalizedFilter = filterType.toLowerCase()
      if (extraArtTypes.includes(normalizedFilter)) {
        const sampleUrl = normalizedFilter === 'disc' ? art.poster : art.backdrop || art.poster
        if (sampleUrl && sampleUrl.startsWith('http') && !seenUrls.has(sampleUrl)) {
          seenUrls.add(sampleUrl)
          images.push({
            ProviderName: 'Fanart.tv',
            Url: sampleUrl,
            ThumbnailUrl: sampleUrl,
            Width: normalizedFilter === 'disc' ? 1000 : 1000,
            Height: normalizedFilter === 'disc' ? 1000 : 562,
            CommunityRating: 9.0,
            VoteCount: 32,
            Language: 'zh',
            Type: filterType,
          })
        }
      }
      if (images.length >= 12) break
    }

    const res: RemoteImageResult = {
      Images: images,
      TotalRecordCount: images.length,
      Providers: ['TheMovieDb'],
    }
    return res as T
  }

  const imageByUrlMatch = pathname.match(
    /^\/emby\/Items\/([^/]+)\/Images\/([^/]+)(?:\/(\d+))?\/Url$/,
  )
  if (imageByUrlMatch && method === 'POST') {
    requireDemoAdmin(caller)
    const itemId = decodeURIComponent(imageByUrlMatch[1])
    const imgType = decodeURIComponent(imageByUrlMatch[2])
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    const body = parseJsonBody(options)
    const targetUrl = String(body.Url || body.url || '').trim()
    if (!targetUrl) throw new ApiError(400, '图片 URL 不能为空')

    const prevArt = store.artById.get(itemId) || { poster: '', backdrop: '' }
    const nextTag = `demo-url-${Date.now().toString(36)}`
    if (imgType.toLowerCase() === 'backdrop') {
      store.artById.set(itemId, { ...prevArt, backdrop: targetUrl })
      item.BackdropImageTags = [nextTag]
    } else {
      store.artById.set(itemId, { ...prevArt, poster: targetUrl })
      item.ImageTags = { ...(item.ImageTags || {}), Primary: nextTag }
    }
    pushActivity(`已通过 URL 更新「${item.Name}」的 ${imgType} 图片`, 'ItemImageUpdated', undefined, caller.userId)
    return undefined as T
  }

  const itemImageDeleteMatch = pathname.match(
    /^\/emby\/Items\/([^/]+)\/Images\/([^/]+)(?:\/(\d+))?$/,
  )
  if (itemImageDeleteMatch && method === 'DELETE') {
    requireDemoAdmin(caller)
    const itemId = decodeURIComponent(itemImageDeleteMatch[1])
    const imgType = decodeURIComponent(itemImageDeleteMatch[2])
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    const prevArt = store.artById.get(itemId) || { poster: '', backdrop: '' }
    if (imgType.toLowerCase() === 'backdrop') {
      store.artById.set(itemId, { ...prevArt, backdrop: '' })
      item.BackdropImageTags = []
    } else {
      store.artById.set(itemId, { ...prevArt, poster: '' })
      if (item.ImageTags) {
        const nextTags = { ...item.ImageTags }
        delete nextTags.Primary
        item.ImageTags = nextTags
      }
    }
    pushActivity(`已删除「${item.Name}」的 ${imgType} 图片`, 'ItemImageDeleted', undefined, caller.userId)
    return undefined as T
  }

  const itemImageUploadMatch = pathname.match(
    /^\/emby\/Items\/([^/]+)\/Images\/([^/]+)(?:\/(\d+))?$/,
  )
  if (itemImageUploadMatch && method === 'POST') {
    requireDemoAdmin(caller)
    const itemId = decodeURIComponent(itemImageUploadMatch[1])
    const imgType = decodeURIComponent(itemImageUploadMatch[2])
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')

    const rawBody = typeof options.body === 'string' ? options.body.trim() : ''
    if (!rawBody) throw new ApiError(400, '上传图片内容为空')
    const hdrs = new Headers(options.headers || {})
    const contentType = hdrs.get('Content-Type') || 'image/jpeg'
    const dataUrl = rawBody.startsWith('data:')
      ? rawBody
      : `data:${contentType};base64,${rawBody}`

    const prevArt = store.artById.get(itemId) || { poster: '', backdrop: '' }
    const nextTag = `demo-up-${Date.now().toString(36)}`
    if (imgType.toLowerCase() === 'backdrop') {
      store.artById.set(itemId, { ...prevArt, backdrop: dataUrl })
      item.BackdropImageTags = [nextTag]
    } else {
      store.artById.set(itemId, { ...prevArt, poster: dataUrl })
      item.ImageTags = { ...(item.ImageTags || {}), Primary: nextTag }
    }
    pushActivity(`已上传「${item.Name}」的 ${imgType} 图片`, 'ItemImageUploaded', undefined, caller.userId)
    return undefined as T
  }

  const resolveSubtitleTargetMediaSource = (item: BaseItemDto) => {
    const reqMsId = (qs.get('MediaSourceId') || qs.get('mediaSourceId') || '').trim()
    if (!reqMsId) {
      return item.MediaSources?.[0]
    }
    const reqNorm = reqMsId.replace(/-/g, '').toLowerCase()
    const matched = (item.MediaSources || []).find(
      (ms) => ms.Id === reqMsId || ms.Id.replace(/-/g, '').toLowerCase() === reqNorm,
    )
    if (!matched) {
      throw new ApiError(404, 'MediaSource not found')
    }
    return matched
  }

  const uploadSubtitleMatch = pathname.match(/^\/emby\/Videos\/([^/]+)\/Subtitles$/)
  if (uploadSubtitleMatch && method === 'POST') {
    requireDemoAdmin(caller)
    const itemId = decodeURIComponent(uploadSubtitleMatch[1])
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    const body = parseJsonBody(options)
    const language = String(body.Language || 'chi').trim() || 'chi'
    const format = String(body.Format || 'srt').trim().replace(/^\./, '').toLowerCase() || 'srt'
    if (!['srt', 'vtt', 'ass', 'ssa', 'sub'].includes(format)) {
      throw new ApiError(400, 'unsupported subtitle format')
    }
    const rawData = String(body.Data || '')
    const approxBytes = Math.floor((rawData.length * 3) / 4)
    if (approxBytes > 5 * 1024 * 1024) {
      throw new ApiError(413, 'subtitle file exceeds 5 MB limit')
    }
    const isForced = Boolean(body.IsForced)
    const src = resolveSubtitleTargetMediaSource(item)
    if (src) {
      const streams = src.MediaStreams || []
      const nextIdx = streams.reduce((max, s) => Math.max(max, s.Index), -1) + 1
      streams.push({
        Type: 'Subtitle',
        Index: nextIdx,
        Codec: format,
        Language: language,
        DisplayLanguage: language,
        Title: `外挂上传字幕 (${language.toUpperCase()} · ${format.toUpperCase()})`,
        DisplayTitle: `${language.toUpperCase()} (${format.toUpperCase()})`,
        IsForced: isForced,
        IsExternal: true,
        DeliveryMethod: 'External',
        DeliveryUrl: `data:text/plain;base64,${rawData}`,
      })
      src.MediaStreams = streams
    }
    pushActivity(
      `已为「${item.Name}」上传外挂字幕 (${format.toUpperCase()})`,
      'SubtitleUploaded',
      undefined,
      caller.userId,
    )
    return undefined as T
  }

  const deleteSubtitleMatch = pathname.match(/^\/emby\/Videos\/([^/]+)\/Subtitles\/(\d+)$/)
  if (deleteSubtitleMatch && method === 'DELETE') {
    requireDemoAdmin(caller)
    const itemId = decodeURIComponent(deleteSubtitleMatch[1])
    const subIdx = Number(deleteSubtitleMatch[2])
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    const src = resolveSubtitleTargetMediaSource(item)
    if (src && src.MediaStreams) {
      src.MediaStreams = src.MediaStreams.filter(
        (s) => !(s.Type === 'Subtitle' && s.Index === subIdx),
      )
    }
    pushActivity(`已删除「${item.Name}」的外挂字幕 #${subIdx}`, 'SubtitleDeleted', undefined, caller.userId)
    return undefined as T
  }

  const splitVersionsMatch = pathname.match(/^\/emby\/Videos\/([^/]+)\/AlternateSources$/)
  if (splitVersionsMatch && method === 'DELETE') {
    requireDemoAdmin(caller)
    const itemId = decodeURIComponent(splitVersionsMatch[1])
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    const sources = item.MediaSources || []
    if (sources.length <= 1) return undefined as T

    const [first, ...rest] = sources
    item.MediaSources = [first]
    const parentArt = store.artById.get(itemId)

    for (let i = 0; i < rest.length; i++) {
      const src = rest[i]
      const newId = `${itemId}-split-${i + 1}-${Date.now().toString(36)}`
      const cloned: BaseItemDto = {
        ...item,
        Id: newId,
        Name: `${item.Name} (${src.Name})`,
        SortName: `${item.SortName || item.Name} ${i + 1}`,
        MediaSources: [src],
        DateCreated: new Date().toISOString(),
        ImageTags: item.ImageTags ? { ...item.ImageTags } : undefined,
        BackdropImageTags: item.BackdropImageTags ? [...item.BackdropImageTags] : undefined,
      }
      delete cloned.UserData
      store.items.set(newId, cloned)
      if (parentArt) {
        store.artById.set(newId, { ...parentArt })
      }
      for (const [libId, ids] of store.libraryItems.entries()) {
        if (ids.includes(itemId)) {
          store.libraryItems.set(libId, [...ids, newId])
        }
      }
    }

    pushActivity(
      `已拆分「${item.Name}」的 ${sources.length} 个多版本为独立条目`,
      'ItemVersionsSplit',
      undefined,
      caller.userId,
    )
    return undefined as T
  }

  if (pathname === '/emby/Videos/MergeVersions' && method === 'POST') {
    requireDemoAdmin(caller)
    const ids = (qs.get('Ids') || '')
      .split(',')
      .map((s) => s.trim())
      .filter(Boolean)
    if (ids.length >= 2) {
      const primary = store.items.get(ids[0])
      if (primary) {
        const mergedSources = [...(primary.MediaSources || [])]
        for (const otherId of ids.slice(1)) {
          const other = store.items.get(otherId)
          if (!other) continue
          if (other.MediaSources) mergedSources.push(...other.MediaSources)
          store.items.delete(otherId)
          for (const [libId, libIds] of store.libraryItems.entries()) {
            store.libraryItems.set(
              libId,
              libIds.filter((id) => id !== otherId),
            )
          }
        }
        primary.MediaSources = mergedSources
        pushActivity(
          `已将 ${ids.length} 个媒体合并为多版本「${primary.Name}」`,
          'ItemVersionsMerged',
          undefined,
          caller.userId,
        )
      }
    }
    return undefined as T
  }

  const singleItemDeleteInfoMatch = pathname.match(/^\/emby\/Items\/([^/]+)\/DeleteInfo$/)
  if (singleItemDeleteInfoMatch && method === 'GET') {
    const itemId = decodeURIComponent(singleItemDeleteInfoMatch[1])
    const item = store.items.get(itemId)
    if (!item) {
      if (store.libraries.some((l) => l.ItemId === itemId)) {
        if (!caller.isAdmin) {
          throw new ApiError(403, '无权查看虚拟媒体库删除信息')
        }
        return { Paths: [] } as T
      }
      throw new ApiError(404, '项目不存在')
    }
    if (!caller.isAdmin) {
      if (!canNonAdminDeleteDemoItem(caller, item)) {
        throw new ApiError(403, '无权查看删除信息（需要管理员或完整的删除访问权限）')
      }
    }
    if (isVirtualNonDiskDemoType(item.Type)) {
      return { Paths: [] } as T
    }

    const paths: string[] = []
    const pushMediaWithSidecars = (target: BaseItemDto) => {
      const primaryPath =
        target.Path ||
        target.MediaSources?.[0]?.Path ||
        `/media/${target.Type.toLowerCase()}/${target.Name}.mkv`
      if (primaryPath && !paths.includes(primaryPath)) {
        paths.push(primaryPath)
      }
      if (target.Type !== 'Series' && target.Type !== 'Season' && target.Type !== 'MusicAlbum') {
        const baseNoExt = primaryPath.replace(/\.[^/.]+$/, '')
        const nfoPath = `${baseNoExt}.nfo`
        if (!paths.includes(nfoPath)) {
          paths.push(nfoPath)
        }
        const extSubs = (target.MediaSources?.[0]?.MediaStreams || []).filter(
          (s) => s.Type === 'Subtitle' && s.IsExternal,
        )
        for (const sub of extSubs) {
          const subExt = (sub.Codec || 'srt').toLowerCase()
          const subLang = sub.Language || 'zh'
          const subPath = `${baseNoExt}.${subLang}.${subExt}`
          if (!paths.includes(subPath)) {
            paths.push(subPath)
          }
        }
      }
    }

    if (item.Type === 'Series') {
      const seriesRoot = item.Path || `/media/tvshows/${item.Name}`
      paths.push(`${seriesRoot}/tvshow.nfo`, `${seriesRoot}/poster.jpg`)
      const seasons = store.seasonsBySeries.get(itemId) || []
      for (const s of seasons) {
        const eps = store.episodesBySeason.get(s.Id) || []
        for (const ep of eps) {
          pushMediaWithSidecars(ep)
        }
      }
    } else if (item.Type === 'Season') {
      if (item.Path) {
        paths.push(`${item.Path}/season.nfo`)
      }
      const eps = store.episodesBySeason.get(itemId) || []
      for (const ep of eps) {
        pushMediaWithSidecars(ep)
      }
    } else {
      pushMediaWithSidecars(item)
    }

    return { Paths: paths } as T
  }

  const singleItemDeletePostMatch = pathname.match(/^\/emby\/Items\/([^/]+)\/Delete$/)
  const singleItemMutationMatch = pathname.match(/^\/emby\/Items\/([^/]+)$/)
  if (singleItemMutationMatch && method === 'POST') {
    requireDemoAdmin(caller)
    const itemId = decodeURIComponent(singleItemMutationMatch[1])
    const item = store.items.get(itemId)
    if (!item) throw new ApiError(404, '项目不存在')
    const body = parseJsonBody(options)

    if (typeof body.Name === 'string' && body.Name.trim()) {
      item.Name = body.Name.trim()
    }
    if (typeof body.OriginalTitle === 'string') {
      item.OriginalTitle = body.OriginalTitle
    }
    if (typeof body.SortName === 'string') {
      item.SortName = body.SortName
    }
    if (body.ProductionYear === null || body.ProductionYear === '' || body.ProductionYear === 0) {
      delete item.ProductionYear
    } else if (body.ProductionYear !== undefined) {
      item.ProductionYear = Number(body.ProductionYear)
    }
    if (body.PremiereDate === null || body.PremiereDate === '') {
      delete item.PremiereDate
    } else if (typeof body.PremiereDate === 'string') {
      item.PremiereDate = body.PremiereDate
    }
    if (body.ParentIndexNumber === null || body.ParentIndexNumber === '') {
      delete item.ParentIndexNumber
    } else if (body.ParentIndexNumber !== undefined) {
      item.ParentIndexNumber = Number(body.ParentIndexNumber)
    }
    if (body.IndexNumber === null || body.IndexNumber === '') {
      delete item.IndexNumber
    } else if (body.IndexNumber !== undefined) {
      item.IndexNumber = Number(body.IndexNumber)
    }
    if (body.CommunityRating === null || body.CommunityRating === '') {
      delete item.CommunityRating
    } else if (body.CommunityRating !== undefined) {
      item.CommunityRating = Number(body.CommunityRating)
    }
    if (body.OfficialRating === null) {
      item.OfficialRating = ''
    } else if (typeof body.OfficialRating === 'string') {
      item.OfficialRating = body.OfficialRating
    }
    if (typeof body.Overview === 'string') {
      item.Overview = body.Overview
    }
    if (Array.isArray(body.Genres)) {
      item.Genres = body.Genres.map((g) => String(g).trim()).filter(Boolean)
    }
    if (Array.isArray(body.Tags)) {
      item.Tags = body.Tags.map((t) => String(t).trim()).filter(Boolean)
    }
    if (Array.isArray(body.Studios)) {
      item.Studios = body.Studios
        .filter((s): s is Record<string, unknown> => Boolean(s && typeof s === 'object'))
        .map((s) => ({ Name: String(s.Name ?? '').trim(), Id: String(s.Id ?? '') }))
        .filter((s) => s.Name !== '')
    }
    if (Array.isArray(body.People)) {
      item.People = body.People
        .filter((p): p is Record<string, unknown> => Boolean(p && typeof p === 'object'))
        .map((p) => ({
          Id: String(p.Id ?? ''),
          Name: String(p.Name ?? '').trim(),
          Role: String(p.Role ?? '').trim(),
          Type: String(p.Type ?? 'Actor').trim() || 'Actor',
        }))
        .filter((p) => p.Name !== '')
    }
    if (Array.isArray(body.Chapters)) {
      item.Chapters = body.Chapters
        .filter((c): c is Record<string, unknown> => Boolean(c && typeof c === 'object'))
        .map((c) => ({
          Name: String(c.Name ?? '').trim(),
          StartPositionTicks: Math.max(0, Math.floor(Number(c.StartPositionTicks) || 0)),
          ...(typeof c.MarkerType === 'string' && c.MarkerType.trim()
            ? { MarkerType: c.MarkerType.trim() }
            : {}),
          ...(typeof c.ImageTag === 'string' && c.ImageTag.trim()
            ? { ImageTag: c.ImageTag.trim() }
            : {}),
        }))
    }
    if (body.ProviderIds && typeof body.ProviderIds === 'object') {
      const nextProviders: Record<string, string> = {}
      for (const [k, v] of Object.entries(body.ProviderIds as Record<string, unknown>)) {
        const val = String(v ?? '').trim()
        if (val) nextProviders[k] = val
      }
      item.ProviderIds = nextProviders
    }
    if (typeof body.LockData === 'boolean') {
      item.LockData = body.LockData
    }
    if (Array.isArray(body.LockedFields)) {
      item.LockedFields = body.LockedFields.map((f) => String(f).trim()).filter(Boolean)
    }
    item.Etag = `etag-${Date.now().toString(36)}`
    pushActivity(`已更新「${item.Name}」的元数据`, 'ItemMetadataUpdated', undefined, caller.userId)
    return undefined as T
  }

  if (
    (singleItemMutationMatch && method === 'DELETE') ||
    (singleItemDeletePostMatch && method === 'POST')
  ) {
    const rawId = singleItemMutationMatch
      ? singleItemMutationMatch[1]
      : singleItemDeletePostMatch![1]
    const itemId = decodeURIComponent(rawId)
    const item = store.items.get(itemId)
    if (!caller.isAdmin) {
      if (store.libraries.some((l) => l.ItemId === itemId)) {
        throw new ApiError(403, '无权删除媒体库顶层容器')
      }
      if (!caller.user?.Policy?.EnableContentDeletion) {
        throw new ApiError(403, '无权删除媒体内容（需要管理员或 EnableContentDeletion 权限）')
      }
      if (item && !canNonAdminDeleteDemoItem(caller, item)) {
        throw new ApiError(403, '无权删除该媒体内容或其受限子项')
      }
    }
    if (item) {
      const removedIds = new Set<string>([itemId])
      store.items.delete(itemId)
      store.artById.delete(itemId)
      store.libraryItems.delete(itemId)
      demoPlaylistOwners.delete(itemId)
      if (item.Type === 'Series') {
        const seasons = store.seasonsBySeries.get(itemId) || []
        for (const s of seasons) {
          removedIds.add(s.Id)
          const eps = store.episodesBySeason.get(s.Id) || []
          for (const ep of eps) {
            removedIds.add(ep.Id)
            store.items.delete(ep.Id)
            store.artById.delete(ep.Id)
          }
          store.episodesBySeason.delete(s.Id)
          store.items.delete(s.Id)
          store.artById.delete(s.Id)
        }
        store.seasonsBySeries.delete(itemId)
      } else if (item.Type === 'Season') {
        const eps = store.episodesBySeason.get(itemId) || []
        for (const ep of eps) {
          removedIds.add(ep.Id)
          store.items.delete(ep.Id)
          store.artById.delete(ep.Id)
        }
        store.episodesBySeason.delete(itemId)
        if (item.SeriesId) {
          const prevSeasons = store.seasonsBySeries.get(item.SeriesId)
          if (prevSeasons) {
            store.seasonsBySeries.set(
              item.SeriesId,
              prevSeasons.filter((s) => s.Id !== itemId),
            )
          }
        }
      } else if (item.Type === 'Episode' && item.SeasonId) {
        const prevEps = store.episodesBySeason.get(item.SeasonId)
        if (prevEps) {
          store.episodesBySeason.set(
            item.SeasonId,
            prevEps.filter((ep) => ep.Id !== itemId),
          )
        }
      }
      for (const [libId, libIds] of store.libraryItems.entries()) {
        if (libIds.some((id) => removedIds.has(id))) {
          store.libraryItems.set(
            libId,
            libIds.filter((id) => !removedIds.has(id)),
          )
        }
      }
      pushActivity(`已删除媒体「${item.Name}」`, 'ItemDeleted', undefined, caller.userId)
    }
    return undefined as T
  }

  // ==================== 14.5 数据库备份与恢复 (BackupRestore) ====================
  if (pathname === '/emby/BackupRestore/BackupInfo' && method === 'GET') {
    requireDemoAdmin(caller)
    const res: BackupInfoResponse = {
      BackupDirectory: '/data/config/backups',
      Backups: demoBackups.map((b) => ({ ...b })),
    }
    return res as T
  }

  if (pathname === '/emby/BackupRestore/Backup' && method === 'POST') {
    requireDemoAdmin(caller)
    const now = new Date()
    const pad = (n: number) => String(n).padStart(2, '0')
    const stamp = `${now.getUTCFullYear()}${pad(now.getUTCMonth() + 1)}${pad(now.getUTCDate())}-${pad(now.getUTCHours())}${pad(now.getUTCMinutes())}${pad(now.getUTCSeconds())}`
    const name = `ambra-backup-${stamp}-${Math.random().toString(36).slice(2, 5)}.zip`
    const created: BackupFileInfo = {
      Name: name,
      Path: `/data/config/backups/${name}`,
      Size: 2_684_354,
      DateCreated: now.toISOString(),
    }
    demoBackups.unshift(created)
    pushActivity(`已创建数据库热备份「${name}」`, 'BackupCreated', undefined, caller.userId)
    return { ...created } as T
  }

  if (pathname === '/emby/BackupRestore/Restore' && method === 'POST') {
    requireDemoAdmin(caller)
    const body = parseJsonBody(options)
    const name = String(body.Name || '').trim()
    if (!name) throw new ApiError(400, '请指定要恢复的备份文件名')
    const exists = demoBackups.find((b) => b.Name === name)
    if (!exists) throw new ApiError(404, `备份文件「${name}」不存在`)
    pushActivity(`已暂存数据库备份恢复「${name}」（重启后生效）`, 'BackupRestoreStaged', undefined, caller.userId)
    const res: BackupRestoreResult = {
      Restored: true,
      BackupName: name,
      StagedPath: '/data/ambra.db.restore',
      RequiresRestart: true,
    }
    return res as T
  }

  const backupDownloadMatch = pathname.match(/^\/emby\/BackupRestore\/Backups\/([^/]+)\/Download$/)
  if (backupDownloadMatch && method === 'GET') {
    requireDemoAdmin(caller)
    const name = decodeURIComponent(backupDownloadMatch[1])
    const target = demoBackups.find((b) => b.Name === name)
    if (!target) {
      throw new ApiError(404, `备份文件「${name}」不存在`)
    }
    const content = `Ambra Demo Backup Archive: ${target.Name}\nCreated: ${target.DateCreated}\nSize: ${target.Size}\n`
    return new Blob([content], { type: 'application/zip' }) as T
  }

  const backupItemMatch = pathname.match(/^\/emby\/BackupRestore\/Backups\/([^/]+)$/)
  if (backupItemMatch && method === 'DELETE') {
    requireDemoAdmin(caller)
    const name = decodeURIComponent(backupItemMatch[1])
    const idx = demoBackups.findIndex((b) => b.Name === name)
    if (idx < 0) {
      throw new ApiError(404, `备份文件「${name}」不存在`)
    }
    const [removed] = demoBackups.splice(idx, 1)
    pushActivity(`已删除数据库备份「${removed.Name}」`, 'BackupDeleted', undefined, caller.userId)
    return undefined as T
  }

  // ==================== 14.6 应用内通知中心 (Notifications) ====================
  if (pathname === '/emby/Notifications/Admin' && method === 'POST') {
    requireDemoAdmin(caller)
    const body = parseJsonBody(options)
    const name = String(body.Name || '').trim()
    if (!name) {
      throw new ApiError(400, '通知标题不能为空')
    }
    const isSafeNotifUrl = (raw: unknown): boolean => {
      if (raw === undefined || raw === null) return true
      if (typeof raw !== 'string') return false
      const u = raw.trim()
      if (!u) return true
      if (/[\r\n\0]/.test(u)) return false
      if (u.startsWith('/') && !u.startsWith('//')) return true
      const lower = u.toLowerCase()
      return lower.startsWith('http://') || lower.startsWith('https://')
    }
    if (!isSafeNotifUrl(body.Url)) {
      throw new ApiError(400, 'invalid notification Url scheme')
    }
    if (!isSafeNotifUrl(body.ImageUrl)) {
      throw new ApiError(400, 'invalid notification ImageUrl scheme')
    }
    const description = typeof body.Description === 'string' ? body.Description.trim() : undefined
    const targetUrl = typeof body.Url === 'string' && body.Url.trim() ? body.Url.trim() : undefined
    const level =
      body.Level === 'Warning' || body.Level === 'Error' || body.Level === 'Normal'
        ? body.Level
        : 'Normal'
    const targetUserId =
      typeof body.UserId === 'string' && body.UserId.trim() ? body.UserId.trim() : undefined
    const adminOnly =
      body.AdminOnly !== undefined && body.AdminOnly !== null
        ? Boolean(body.AdminOnly)
        : !targetUserId

    const record: DemoNotificationRecord = {
      Id: `notif-demo-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 6)}`,
      UserId: targetUserId,
      AdminOnly: adminOnly,
      Date: new Date().toISOString(),
      Name: name,
      Description: description,
      Url: targetUrl,
      Level: level,
      readByUsers: new Set(),
    }
    demoNotifications.unshift(record)
    pushActivity(`管理员发送了系统通知「${name}」`, 'NotificationSent', description, caller.userId)

    const item: NotificationItem = {
      Id: record.Id,
      UserId: record.UserId,
      AdminOnly: record.AdminOnly || undefined,
      Date: record.Date,
      IsRead: false,
      Name: record.Name,
      Description: record.Description,
      Url: record.Url,
      Level: record.Level,
    }
    return item as T
  }

  const notifSummaryMatch = pathname.match(/^\/emby\/Notifications\/([^/]+)\/Summary$/)
  if (notifSummaryMatch && method === 'GET') {
    const userId = decodeURIComponent(notifSummaryMatch[1])
    requireSelfOrAdmin(caller, userId)
    const visible = demoNotifications.filter(
      (n) => (!n.AdminOnly || caller.isAdmin) && (!n.UserId || n.UserId === userId),
    )
    const unread = visible.filter((n) => !n.defaultRead && !n.readByUsers.has(userId))
    let maxLevel: 'Normal' | 'Warning' | 'Error' = 'Normal'
    if (unread.some((n) => n.Level === 'Error')) {
      maxLevel = 'Error'
    } else if (unread.some((n) => n.Level === 'Warning')) {
      maxLevel = 'Warning'
    }
    const summary: NotificationsSummary = {
      UnreadCount: unread.length,
      MaxUnreadNotificationLevel: maxLevel,
    }
    return summary as T
  }

  const notifReadMatch = pathname.match(/^\/emby\/Notifications\/([^/]+)\/Read$/)
  if (notifReadMatch && method === 'POST') {
    const userId = decodeURIComponent(notifReadMatch[1])
    requireSelfOrAdmin(caller, userId)
    const body = parseJsonBody(options)
    const qsIds = (qs.get('Ids') || '')
      .split(',')
      .map((s) => s.trim())
      .filter(Boolean)
    const bodyIds = Array.isArray(body.Ids)
      ? body.Ids.map((id) => String(id).trim()).filter(Boolean)
      : []
    const targetIds = new Set([...qsIds, ...bodyIds])

    for (const notif of demoNotifications) {
      if (notif.AdminOnly && !caller.isAdmin) continue
      if (notif.UserId && notif.UserId !== userId) continue
      if (targetIds.size === 0 || targetIds.has(notif.Id)) {
        notif.readByUsers.add(userId)
      }
    }
    return undefined as T
  }

  const notifListMatch = pathname.match(/^\/emby\/Notifications\/([^/]+)$/)
  if (notifListMatch && method === 'GET') {
    const userId = decodeURIComponent(notifListMatch[1])
    requireSelfOrAdmin(caller, userId)
    const startIndex = Math.max(0, Number(qs.get('StartIndex') || '0') || 0)
    const limit = Math.max(1, Number(qs.get('Limit') || '20') || 20)
    const visible = demoNotifications.filter(
      (n) => (!n.AdminOnly || caller.isAdmin) && (!n.UserId || n.UserId === userId),
    )
    const paged: NotificationItem[] = visible.slice(startIndex, startIndex + limit).map((n) => ({
      Id: n.Id,
      UserId: n.UserId,
      AdminOnly: n.AdminOnly || undefined,
      Date: n.Date,
      IsRead: Boolean(n.defaultRead || n.readByUsers.has(userId)),
      Name: n.Name,
      Description: n.Description,
      Url: n.Url,
      Level: n.Level,
    }))
    const res: NotificationResult = {
      Notifications: paged,
      TotalRecordCount: visible.length,
    }
    return res as T
  }

  // ==================== 14.7 Quick Connect 设备授权码登录 ====================
  if (pathname === '/emby/QuickConnect/Enabled' && method === 'GET') {
    return (demoServerConfig.EnableQuickConnect !== false) as T
  }

  if (pathname === '/emby/QuickConnect/Initiate' && method === 'POST') {
    if (demoServerConfig.EnableQuickConnect === false) {
      throw new ApiError(403, 'Quick Connect 已在服务器设置中禁用')
    }
    const code = String(Math.floor(100000 + Math.random() * 900000))
    const secret = `qc-demo-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 8)}`
    const session: DemoQuickConnectSession = {
      Authenticated: false,
      Secret: secret,
      Code: code,
      DeviceId: 'dev-demo-web-01',
      DeviceName: 'Ambra Web Demo',
      AppName: 'Ambra Web',
      AppVersion: '0.19.15',
      DateAdded: new Date().toISOString(),
    }
    demoQuickConnectSessions.set(secret, session)
    const { AuthorizedUserId: _ignored, ...pub } = session
    return pub as T
  }

  if (pathname === '/emby/QuickConnect/Connect' && method === 'GET') {
    const secret = (qs.get('secret') || qs.get('Secret') || '').trim()
    const session = demoQuickConnectSessions.get(secret)
    if (!session) {
      throw new ApiError(404, 'Quick Connect 会话不存在或已过期')
    }
    const demoApprove = qs.get('demoApprove')
    if (demoApprove === '1' || demoApprove === 'true') {
      if (caller.userId) {
        session.Authenticated = true
        session.AuthorizedUserId = caller.userId
      } else {
        const targetRec =
          store.users.find((u) => u.user.Id === 'user-demo-admin') ||
          store.users.find((u) => u.user.Policy?.IsAdministrator) ||
          store.users[0]
        if (targetRec && !targetRec.password && !targetRec.user.Policy?.IsDisabled) {
          session.Authenticated = true
          session.AuthorizedUserId = targetRec.user.Id
        }
      }
    }
    const { AuthorizedUserId: _ignored, ...pub } = session
    return pub as T
  }

  if (pathname === '/emby/QuickConnect/Authorize' && method === 'POST') {
    requireDemoAuth(caller)
    const body = parseJsonBody(options)
    const code = String(
      qs.get('code') || qs.get('Code') || body.Code || body.code || '',
    ).trim()
    if (!code) {
      throw new ApiError(400, '请输入 6 位 Quick Connect 授权码')
    }
    let matched: DemoQuickConnectSession | undefined
    for (const session of demoQuickConnectSessions.values()) {
      if (session.Code === code) {
        matched = session
        break
      }
    }
    if (matched) {
      matched.Authenticated = true
      matched.AuthorizedUserId = caller.userId
      pushActivity(
        `已通过 Quick Connect 授权新设备登录（授权码 ${code}）`,
        'QuickConnectAuthorized',
        undefined,
        caller.userId,
      )
      return true as T
    }
    if (code === '123456') {
      pushActivity(
        '已通过 Quick Connect 授权演示设备登录（授权码 123456）',
        'QuickConnectAuthorized',
        undefined,
        caller.userId,
      )
      return true as T
    }
    throw new ApiError(404, '授权码无效或已过期，请核对后重试')
  }

  if (pathname === '/emby/Users/AuthenticateWithQuickConnect' && method === 'POST') {
    const body = parseJsonBody(options)
    const secret = String(body.Secret || body.secret || '').trim()
    const session = demoQuickConnectSessions.get(secret)
    if (!session || !session.Authenticated) {
      throw new ApiError(401, 'Quick Connect 尚未完成授权或已过期')
    }
    demoQuickConnectSessions.delete(secret)
    const rec = session.AuthorizedUserId
      ? store.users.find((u) => u.user.Id === session.AuthorizedUserId)
      : store.users.find((u) => u.user.Policy?.IsAdministrator) || store.users[0]
    if (!rec) {
      throw new ApiError(401, 'Demo 用户不存在')
    }
    if (rec.user.Policy?.IsDisabled) {
      throw new ApiError(403, `账号「${rec.user.Name}」已被管理员禁用`)
    }
    const now = new Date().toISOString()
    rec.user.LastLoginDate = now
    rec.user.LastActivityDate = now
    const token = `demo_tok_qc_${rec.user.Id}_${Date.now().toString(36)}`
    demoTokenUserMap.set(token, rec.user.Id)
    pushActivity(
      `${rec.user.Name} 通过 Quick Connect 登录了 Ambra Serverless Demo`,
      'AuthenticationSucceeded',
      'Quick Connect 设备授权',
      rec.user.Id,
    )
    const result: AuthenticationResult = {
      User: { ...rec.user, Policy: { ...rec.user.Policy } },
      AccessToken: token,
      ServerId: DEMO_SERVER_ID,
      SessionInfo: {
        Id: `sess-qc-${rec.user.Id}`,
        DeviceId: session.DeviceId || 'dev-demo-web-01',
      },
    }
    return result as T
  }

  // ==================== 14.5. 版本更新、播放报表、2FA、邀请链接与 OIDC ====================
  if (pathname === '/emby/System/UpdateInfo' && method === 'GET') {
    requireDemoAdmin(caller)
    return { ...demoUpdateInfo } as T
  }

  if (pathname === '/emby/System/CheckUpdate' && method === 'POST') {
    requireDemoAdmin(caller)
    demoUpdateInfo = {
      ...demoUpdateInfo,
      CheckedAt: new Date().toISOString(),
    }
    return { ...demoUpdateInfo } as T
  }

  if (pathname === '/emby/System/UpdatePreferences' && method === 'POST') {
    requireDemoAdmin(caller)
    const body = parseJsonBody(options)
    if (typeof body.AutoCheckEnabled === 'boolean') {
      demoUpdateInfo.AutoCheckEnabled = body.AutoCheckEnabled
    }
    if (typeof body.IgnoredVersion === 'string') {
      demoUpdateInfo.IgnoredVersion = body.IgnoredVersion
    }
    if (typeof body.UpdateCheckUrl === 'string') {
      demoUpdateInfo.UpdateCheckUrl = body.UpdateCheckUrl
    }
    return { ...demoUpdateInfo } as T
  }

  if (pathname === '/api/admin/reports/playback' && method === 'GET') {
    requireDemoAdmin(caller)
    const rawDays = Number(url.searchParams.get('days') || '30')
    const days = rawDays === 7 || rawDays === 90 ? rawDays : 30
    const daily = Array.from({ length: Math.min(days, 30) }, (_, idx) => {
      const d = new Date(Date.now() - (Math.min(days, 30) - 1 - idx) * 86400_000)
      const dateStr = d.toISOString().slice(0, 10)
      const plays = 3 + ((idx * 5 + days) % 11)
      return { Date: dateStr, Plays: plays, DurationSeconds: plays * 2400 }
    })
    const totalPlays = daily.reduce((sum, pt) => sum + pt.Plays, 0)
    const totalDur = daily.reduce((sum, pt) => sum + pt.DurationSeconds, 0)
    const directPlay = Math.round(totalPlays * 0.68)
    const directStream = Math.round(totalPlays * 0.18)
    const transcode = Math.max(0, totalPlays - directPlay - directStream)
    return {
      Days: days,
      TotalPlays: totalPlays,
      TotalDurationSeconds: totalDur,
      Daily: daily,
      TopUsers: [
        {
          UserId: store.users[0]?.user.Id || 'user-admin',
          UserName: store.users[0]?.user.Name || 'admin',
          Plays: Math.round(totalPlays * 0.65),
          DurationSeconds: Math.round(totalDur * 0.65),
        },
        {
          UserId: store.users[1]?.user.Id || 'user-guest',
          UserName: store.users[1]?.user.Name || 'guest',
          Plays: Math.max(1, totalPlays - Math.round(totalPlays * 0.65)),
          DurationSeconds: Math.max(600, totalDur - Math.round(totalDur * 0.65)),
        },
      ],
      TopItems: Array.from(store.items.values())
        .filter((it) => it.Type === 'Movie' || it.Type === 'Episode')
        .slice(0, 5)
        .map((it, idx) => ({
          ItemId: it.Id,
          ItemName: it.Name,
          ItemType: it.Type,
          Plays: Math.max(2, 14 - idx * 2),
          DurationSeconds: Math.max(1800, (14 - idx * 2) * 3200),
        })),
      PlayMethods: {
        DirectPlay: directPlay,
        DirectStream: directStream,
        Transcode: transcode,
      },
      Clients: {
        'Ambra Web': Math.round(totalPlays * 0.55),
        'Infuse iOS': Math.round(totalPlays * 0.25),
        'Android TV': Math.max(1, totalPlays - Math.round(totalPlays * 0.8)),
      },
    } as T
  }

  const twoFaMatch = pathname.match(/^\/emby\/Users\/([^/]+)\/2FA\/(Status|Setup|Verify|Disable)$/)
  if (twoFaMatch) {
    const userId = decodeURIComponent(twoFaMatch[1])
    const action = twoFaMatch[2]
    requireSelfOrAdmin(caller, userId)
    const rec = demoTotpByUser.get(userId) || {
      enabled: false,
      secret: '',
      recoveryCodes: [],
    }
    if (action === 'Status' && method === 'GET') {
      return {
        Enabled: rec.enabled,
        RemainingRecoveryCodes: rec.recoveryCodes.length,
      } as T
    }
    if (action === 'Setup' && method === 'POST') {
      const secret = 'JBSWY3DPEHPK3PXP'
      rec.pendingSecret = secret
      demoTotpByUser.set(userId, rec)
      const userObj = store.users.find((u) => u.user.Id === userId)?.user
      const account = encodeURIComponent(userObj?.Name || userId)
      const uri = `otpauth://totp/Ambra:${account}?secret=${secret}&issuer=Ambra`
      return {
        Secret: secret,
        OtpAuthUri: uri,
        OtpAuthUrl: uri,
      } as T
    }
    if (action === 'Verify' && method === 'POST') {
      const body = parseJsonBody(options)
      const code = String(body.Code || '').trim()
      if (!/^\d{6}$/.test(code)) {
        throw new ApiError(400, '请输入 6 位数字验证码')
      }
      rec.enabled = true
      rec.secret = rec.pendingSecret || 'JBSWY3DPEHPK3PXP'
      rec.pendingSecret = undefined
      rec.recoveryCodes = [
        'AMBR-1001-DEMO',
        'AMBR-2002-DEMO',
        'AMBR-3003-DEMO',
        'AMBR-4004-DEMO',
      ]
      demoTotpByUser.set(userId, rec)
      return {
        Enabled: true,
        RecoveryCodes: [...rec.recoveryCodes],
      } as T
    }
    if (action === 'Disable' && method === 'POST') {
      const body = parseJsonBody(options)
      const targetRec = store.users.find((u) => u.user.Id === userId)
      const currentPw = String(body.CurrentPw ?? '')
      if (targetRec && currentPw !== (targetRec.password || '')) {
        throw new ApiError(400, '当前密码不正确')
      }
      rec.enabled = false
      rec.secret = ''
      rec.pendingSecret = undefined
      rec.recoveryCodes = []
      demoTotpByUser.set(userId, rec)
      return undefined as T
    }
  }

  if (pathname === '/api/admin/invites' && method === 'GET') {
    requireDemoAdmin(caller)
    return demoInvites.map((inv) => ({ ...inv })) as T
  }

  if (pathname === '/api/admin/invites' && method === 'POST') {
    requireDemoAdmin(caller)
    const body = parseJsonBody(options)
    const nowSec = Math.floor(Date.now() / 1000)
    const hours = Math.max(1, Math.min(720, Number(body.ExpiresInHours) || 72))
    const maxUses = Math.max(1, Math.min(100, Number(body.MaxUses) || 1))
    const code = `INV-${Math.random().toString(36).slice(2, 8).toUpperCase()}`
    const created: DemoInviteRecord = {
      Code: code,
      Label: typeof body.Label === 'string' && body.Label.trim() ? body.Label.trim() : undefined,
      CreatedBy: caller.userId || 'admin',
      CreatedAt: nowSec,
      ExpiresAt: nowSec + hours * 3600,
      MaxUses: maxUses,
      UsedCount: 0,
    }
    demoInvites = [created, ...demoInvites]
    return { ...created } as T
  }

  const adminInviteDeleteMatch = pathname.match(/^\/api\/admin\/invites\/([^/]+)$/)
  if (adminInviteDeleteMatch && method === 'DELETE') {
    requireDemoAdmin(caller)
    const code = decodeURIComponent(adminInviteDeleteMatch[1])
    demoInvites = demoInvites.filter((inv) => inv.Code !== code)
    return undefined as T
  }

  const publicInvitePreviewMatch = pathname.match(/^\/api\/invites\/([^/]+)$/)
  if (publicInvitePreviewMatch && method === 'GET') {
    const code = decodeURIComponent(publicInvitePreviewMatch[1])
    const found = demoInvites.find((inv) => inv.Code === code)
    const nowSec = Math.floor(Date.now() / 1000)
    if (!found || found.ExpiresAt <= nowSec || found.UsedCount >= found.MaxUses) {
      throw new ApiError(404, '邀请链接无效或已过期')
    }
    return {
      Code: found.Code,
      Valid: true,
      Label: found.Label,
      ServerName: demoServerConfig.ServerName || 'Ambra Media Server',
      ExpiresAt: found.ExpiresAt,
      MaxUses: found.MaxUses,
      UsedCount: found.UsedCount,
      RemainingUses: Math.max(0, found.MaxUses - found.UsedCount),
    } as T
  }

  const publicInviteRegisterMatch = pathname.match(/^\/api\/invites\/([^/]+)\/[Rr]egister$/)
  if (publicInviteRegisterMatch && method === 'POST') {
    const code = decodeURIComponent(publicInviteRegisterMatch[1])
    const found = demoInvites.find((inv) => inv.Code === code)
    const nowSec = Math.floor(Date.now() / 1000)
    if (!found || found.ExpiresAt <= nowSec || found.UsedCount >= found.MaxUses) {
      throw new ApiError(404, '邀请链接无效或已过期')
    }
    const body = parseJsonBody(options)
    const username = String(body.Username || '').trim()
    const password = String(body.Password || '')
    if (!username) throw new ApiError(400, '用户名不能为空')
    if (store.users.some((u) => u.user.Name.toLowerCase() === username.toLowerCase())) {
      throw new ApiError(409, `用户名「${username}」已存在`)
    }
    const id = `user-inv-${Date.now().toString(36)}`
    const newUser: UserDto = {
      Id: id,
      Name: username,
      ServerId: DEMO_SERVER_ID,
      HasPassword: password.length > 0,
      HasConfiguredPassword: password.length > 0,
      PrimaryImageTag: 'demo-user',
      LastActivityDate: new Date().toISOString(),
      Policy: {
        IsAdministrator: false,
        IsDisabled: false,
        EnableAllFolders: true,
        EnabledFolders: [],
        EnableMediaPlayback: true,
        EnableRemoteAccess: true,
      },
    }
    store.users.push({ user: newUser, password })
    store.userDataByUser.set(id, new Map())
    found.UsedCount += 1
    return { ...newUser } as T
  }

  if (pathname === '/api/auth/oidc/status' && method === 'GET') {
    return {
      Enabled: demoOidcConfig.Enabled,
      ProviderName: demoOidcConfig.ProviderName || 'SSO',
    } as T
  }

  if (
    (pathname === '/api/admin/auth/oidc' || pathname === '/api/auth/oidc/config') &&
    method === 'GET'
  ) {
    requireDemoAdmin(caller)
    return {
      ...demoOidcConfig,
      ClientSecret: demoOidcConfig.HasClientSecret ? '********' : '',
    } as T
  }

  if (
    (pathname === '/api/admin/auth/oidc' || pathname === '/api/auth/oidc/config') &&
    method === 'POST'
  ) {
    requireDemoAdmin(caller)
    const body = parseJsonBody(options)
    const nextSecret =
      typeof body.ClientSecret === 'string' && body.ClientSecret !== '********'
        ? body.ClientSecret
        : demoOidcConfig.ClientSecret
    demoOidcConfig = {
      Enabled: Boolean(body.Enabled),
      ProviderName: String(body.ProviderName || 'SSO').trim() || 'SSO',
      Issuer: String(body.Issuer || '').trim(),
      ClientID: String(body.ClientID || '').trim(),
      ClientSecret: nextSecret,
      HasClientSecret: Boolean(nextSecret),
      RedirectURL: String(body.RedirectURL || '').trim(),
      AutoCreateUser: Boolean(body.AutoCreateUser),
    }
    return {
      ...demoOidcConfig,
      ClientSecret: demoOidcConfig.HasClientSecret ? '********' : '',
    } as T
  }

  if (pathname === '/api/auth/oidc/exchange' && method === 'POST') {
    const body = parseJsonBody(options)
    const code = String(body.Code || '').trim()
    if (!code) throw new ApiError(400, 'OIDC 授权码无效')
    const rec = store.users.find((u) => u.user.Policy?.IsAdministrator) || store.users[0]
    if (!rec) throw new ApiError(401, 'Demo 用户不存在')
    const token = `demo_tok_oidc_${rec.user.Id}_${Date.now().toString(36)}`
    demoTokenUserMap.set(token, rec.user.Id)
    return {
      User: { ...rec.user, Policy: { ...rec.user.Policy } },
      AccessToken: token,
      ServerId: DEMO_SERVER_ID,
      SessionInfo: {
        Id: `sess-oidc-${rec.user.Id}`,
        DeviceId: 'dev-demo-web-01',
      },
    } as T
  }

  // ==================== Watchlist, Parties, Playlist Visibility, Recommendations, ThemeVideos ====================

  if (pathname === '/api/watchlist' && method === 'GET') {
    const ids = demoWatchlistByUser.get(caller.userId) ?? []
    const items = ids
      .map((id) => store.items.get(id))
      .filter((it): it is BaseItemDto => Boolean(it))
      .map((it) => ({ ...it }))
    return { Items: items, TotalRecordCount: items.length } as T
  }

  const watchlistItemMatch = pathname.match(/^\/api\/watchlist\/([^/]+)$/)
  if (watchlistItemMatch) {
    const itemId = decodeURIComponent(watchlistItemMatch[1])
    const current = demoWatchlistByUser.get(caller.userId) ?? []
    if (method === 'POST') {
      if (!current.includes(itemId)) {
        demoWatchlistByUser.set(caller.userId, [itemId, ...current])
      }
      return { InWatchlist: true, ItemId: itemId } as T
    }
    if (method === 'DELETE') {
      demoWatchlistByUser.set(
        caller.userId,
        current.filter((id) => id !== itemId),
      )
      return undefined as T
    }
  }

  const playlistVisibilityMatch = pathname.match(/^\/emby\/Playlists\/([^/]+)\/Visibility$/)
  if (playlistVisibilityMatch && method === 'POST') {
    const playlistId = decodeURIComponent(playlistVisibilityMatch[1])
    const pl = store.items.get(playlistId)
    if (!pl) throw new ApiError(404, '播放列表不存在')
    const owner = demoPlaylistOwners.get(playlistId)
    if (!caller.isAdmin && owner && owner !== caller.userId) {
      throw new ApiError(403, '无权修改播放列表可见性')
    }
    const body = parseJsonBody(options)
    pl.IsPublic = Boolean(body.IsPublic)
    return { Id: pl.Id, IsPublic: Boolean(pl.IsPublic) } as T
  }

  if (pathname === '/emby/Movies/Recommendations' && method === 'GET') {
    const movies = Array.from(store.items.values())
      .filter((it) => it.Type === 'Movie')
      .slice(0, 8)
      .map((it) => ({ ...it }))
    if (movies.length === 0) return [] as T
    return [
      {
        CategoryId: 'demo-rec-1',
        RecommendationType: 'SimilarToRecentlyPlayed',
        BaselineItemName: movies[0]?.Name,
        Items: movies.slice(1).length > 0 ? movies.slice(1) : movies,
      },
    ] as T
  }

  const itemThemeVideosMatch = pathname.match(/^\/emby\/Items\/([^/]+)\/ThemeVideos$/)
  if (itemThemeVideosMatch && method === 'GET') {
    const ownerId = decodeURIComponent(itemThemeVideosMatch[1])
    return { Items: [], TotalRecordCount: 0, OwnerId: ownerId } as T
  }

  if (pathname === '/emby/Parties' && method === 'GET') {
    const visible = demoParties.filter(
      (p) => p.IsPublic || caller.isAdmin || p.Members.includes(caller.userId),
    )
    return visible as T
  }

  if (pathname === '/emby/Parties' && method === 'POST') {
    const body = parseJsonBody(options)
    const party = {
      Id: `party-${Date.now().toString(36)}`,
      Name: String(body.Name || 'Watch Party'),
      HostUserId: caller.userId,
      Members: [caller.userId],
      IsPublic: body.IsPublic !== undefined ? Boolean(body.IsPublic) : true,
      InviteCode: String(body.InviteCode || Math.random().toString(36).slice(2, 8).toUpperCase()),
      State: {
        ItemId: body.ItemId ? String(body.ItemId) : undefined,
        PositionTicks: Number(body.PositionTicks || 0),
        IsPaused: Boolean(body.IsPaused),
        PlaybackRate: 1,
        UpdatedAt: new Date().toISOString(),
      },
      Messages: [],
      DateCreated: new Date().toISOString(),
    }
    demoParties.unshift(party)
    return party as T
  }

  if (pathname === '/emby/Parties/Info' && method === 'GET') {
    const found = demoParties.find((p) => p.Members.includes(caller.userId))
    return (found ? { InParty: true, Party: found } : { InParty: false }) as T
  }

  if (pathname === '/emby/Parties/Messages' && method === 'GET') {
    const partyId = qs.get('PartyId') || ''
    const found = partyId
      ? demoParties.find((p) => p.Id === partyId)
      : demoParties.find((p) => p.Members.includes(caller.userId))
    const msgs = found?.Messages ?? []
    return { Items: msgs, TotalRecordCount: msgs.length } as T
  }

  if (pathname === '/emby/Parties/Messages' && method === 'POST') {
    const body = parseJsonBody(options)
    const partyId = String(body.PartyId || '')
    const found = partyId
      ? demoParties.find((p) => p.Id === partyId)
      : demoParties.find((p) => p.Members.includes(caller.userId))
    if (!found) throw new ApiError(404, '未加入任何一起看房间')
    const callerUser = store.users.find((u) => u.user.Id === caller.userId)?.user
    const msg = {
      Id: `pmsg-${Date.now().toString(36)}`,
      PartyId: found.Id,
      UserId: caller.userId,
      UserName: callerUser?.Name || caller.userId,
      Text: String(body.Text || body.Message || ''),
      SentAt: new Date().toISOString(),
    }
    found.Messages.push(msg)
    return msg as T
  }

  if (pathname === '/emby/Parties/Leave' && method === 'POST') {
    for (const p of demoParties) {
      p.Members = p.Members.filter((m) => m !== caller.userId)
    }
    return undefined as T
  }

  const partyJoinMatch = pathname.match(/^\/emby\/Parties\/([^/]+)\/Join$/)
  if (partyJoinMatch && method === 'POST') {
    const id = decodeURIComponent(partyJoinMatch[1])
    const found = demoParties.find((p) => p.Id === id)
    if (!found) throw new ApiError(404, '房间不存在')
    const body = parseJsonBody(options)
    if (!found.IsPublic && found.InviteCode && String(body.InviteCode || '') !== found.InviteCode) {
      throw new ApiError(403, '邀请码无效')
    }
    if (!found.Members.includes(caller.userId)) {
      found.Members.push(caller.userId)
    }
    return found as T
  }

  const partyLeaveMatch = pathname.match(/^\/emby\/Parties\/([^/]+)\/Leave$/)
  if (partyLeaveMatch && method === 'POST') {
    const id = decodeURIComponent(partyLeaveMatch[1])
    const found = demoParties.find((p) => p.Id === id)
    if (found) {
      found.Members = found.Members.filter((m) => m !== caller.userId)
    }
    return undefined as T
  }

  const partyStateMatch = pathname.match(/^\/emby\/Parties\/([^/]+)\/State$/)
  if (partyStateMatch && method === 'POST') {
    const id = decodeURIComponent(partyStateMatch[1])
    const found = demoParties.find((p) => p.Id === id)
    if (!found) throw new ApiError(404, '房间不存在')
    const body = parseJsonBody(options)
    if (body.ItemId !== undefined) found.State.ItemId = String(body.ItemId)
    if (body.PositionTicks !== undefined) found.State.PositionTicks = Number(body.PositionTicks)
    if (body.IsPaused !== undefined) found.State.IsPaused = Boolean(body.IsPaused)
    if (body.PlaybackRate !== undefined) found.State.PlaybackRate = Number(body.PlaybackRate)
    found.State.UpdatedAt = new Date().toISOString()
    return found as T
  }

  const partySingleMatch = pathname.match(/^\/emby\/Parties\/([^/]+)$/)
  if (partySingleMatch) {
    const id = decodeURIComponent(partySingleMatch[1])
    const idx = demoParties.findIndex((p) => p.Id === id)
    if (method === 'GET') {
      if (idx < 0) throw new ApiError(404, '房间不存在')
      return demoParties[idx] as T
    }
    if (method === 'DELETE') {
      if (idx >= 0) demoParties.splice(idx, 1)
      return undefined as T
    }
  }

  // ==================== 15. 单用户查询/删除（放在更具体路由之后） ====================
  const singleUserMatch = pathname.match(/^\/emby\/Users\/([^/]+)$/)
  if (singleUserMatch) {
    const userId = decodeURIComponent(singleUserMatch[1])
    if (method === 'GET') {
      requireSelfOrAdmin(caller, userId)
      const rec = store.users.find((u) => u.user.Id === userId)
      if (!rec) throw new ApiError(404, '用户不存在')
      return { ...rec.user, Policy: { ...rec.user.Policy } } as T
    }
    if (method === 'DELETE') {
      requireDemoAdmin(caller)
      const idx = store.users.findIndex((u) => u.user.Id === userId)
      if (idx >= 0) {
        const [removed] = store.users.splice(idx, 1)
        store.userDataByUser.delete(userId)
        for (const [tok, uid] of demoTokenUserMap.entries()) {
          if (uid === userId) {
            demoTokenUserMap.delete(tok)
            demoRevokedTokens.add(tok)
          }
        }
        const currentStored = getStoredAuth()
        if (currentStored?.userId === userId && currentStored.accessToken) {
          demoRevokedTokens.add(currentStored.accessToken)
        }
        store.sessions = store.sessions.filter((s) => s.UserId !== userId)
        for (const [playlistId, ownerId] of demoPlaylistOwners.entries()) {
          if (ownerId === userId) {
            demoPlaylistOwners.delete(playlistId)
            store.items.delete(playlistId)
            store.libraryItems.delete(playlistId)
          }
        }
        demoTraktAccounts.delete(userId)
        demoSimklAccounts.delete(userId)
        demoWeTrakrAccounts.delete(userId)
        demoPendingSimklDevice.delete(userId)
        demoPendingWeTrakrDevice.delete(userId)
        pushActivity(`已删除用户「${removed.user.Name}」`, 'UserDeleted', undefined, caller.userId)
      }
      return undefined as T
    }
  }

  // ==================== Cloud Mounts, Smart Playlists & Photo Shares ====================

  const publicShareMatch = pathname.match(/^\/api\/share\/([^/]+)$/)
  if (publicShareMatch && method === 'GET') {
    const token = decodeURIComponent(publicShareMatch[1])
    const share = demoPhotoShares.find((s) => s.Token === token)
    if (!share) {
      throw new ApiError(404, '分享链接不存在或已失效')
    }
    const headersObj =
      options.headers instanceof Headers
        ? options.headers
        : new Headers(options.headers || {})
    const providedPass = headersObj.get('X-Share-Password') || qs.get('password') || ''
    if (share.Password && providedPass !== share.Password) {
      throw new ApiError(401, '需要访问密码', { RequiresPassword: true })
    }
    const photoIds = share.ItemIds?.length
      ? share.ItemIds
      : store.libraryItems.get(share.ParentId || 'lib-photos') || []
    const items = photoIds
      .map((id) => store.items.get(id))
      .filter((it): it is BaseItemDto => Boolean(it))
      .map((it) => ({ ...it }))
    return {
      Share: {
        Token: share.Token,
        Name: share.Name,
        HasPassword: Boolean(share.Password),
        CreatedAt: share.CreatedAt,
        ExpiresAt: share.ExpiresAt,
      },
      Items: items,
      TotalRecordCount: items.length,
    } as T
  }

  if (pathname === '/api/photo-shares' && method === 'GET') {
    const items = demoPhotoShares.map(({ Password: _p, ...rest }) => ({ ...rest }))
    return {
      Items: items,
      TotalRecordCount: items.length,
    } as T
  }

  if (pathname === '/api/photo-shares' && method === 'POST') {
    const body = parseJsonBody(options)
    const token = `share-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 6)}`
    const hours = Number(body.ExpiresHours)
    const pass =
      typeof body.Password === 'string' && body.Password.trim() ? body.Password.trim() : undefined
    const parentId =
      typeof body.ParentId === 'string' && body.ParentId ? body.ParentId : 'lib-photos'
    const nowSec = Math.floor(Date.now() / 1000)
    const record: DemoPhotoShareRecord = {
      Token: token,
      Name: (typeof body.Name === 'string' && body.Name.trim()) || '共享相册',
      OwnerUserId: caller.userId,
      ParentId: parentId,
      ItemIds: Array.isArray(body.ItemIds) ? (body.ItemIds as string[]) : undefined,
      HasPassword: Boolean(pass),
      Password: pass,
      CreatedAt: nowSec,
      ExpiresAt: Number.isFinite(hours) && hours > 0 ? nowSec + Math.round(hours * 3600) : undefined,
      ItemCount: (store.libraryItems.get(parentId) || []).length,
    }
    demoPhotoShares = [record, ...demoPhotoShares]
    const { Password: _p, ...publicDto } = record
    return publicDto as T
  }

  const photoShareDeleteMatch = pathname.match(/^\/api\/photo-shares\/([^/]+)$/)
  if (photoShareDeleteMatch && method === 'DELETE') {
    const token = decodeURIComponent(photoShareDeleteMatch[1])
    demoPhotoShares = demoPhotoShares.filter((s) => s.Token !== token)
    return undefined as T
  }

  if (pathname === '/api/smart-playlists' && method === 'GET') {
    const items = demoSmartPlaylists.map((sp) => ({
      ...sp,
      ItemCount: evaluateDemoSmartPlaylistItems(sp.Rule || {}).length,
    }))
    return {
      Items: items,
      TotalRecordCount: items.length,
    } as T
  }

  if (pathname === '/api/smart-playlists' && method === 'POST') {
    const body = parseJsonBody(options)
    const rule = (body.Rule && typeof body.Rule === 'object' ? body.Rule : {}) as SmartPlaylistRules
    const id =
      typeof body.Id === 'string' && body.Id.trim()
        ? body.Id.trim()
        : `sp-${Date.now().toString(36)}`
    const existing = demoSmartPlaylists.find((sp) => sp.Id === id)
    const nowSec = Math.floor(Date.now() / 1000)
    const saved: SmartPlaylist = {
      Id: id,
      UserId: caller.userId,
      Name: (typeof body.Name === 'string' && body.Name.trim()) || 'Smart Playlist',
      Description: typeof body.Description === 'string' ? body.Description.trim() : undefined,
      Rule: rule,
      ItemCount: evaluateDemoSmartPlaylistItems(rule).length,
      CreatedAt: existing?.CreatedAt ?? nowSec,
      UpdatedAt: nowSec,
    }
    const existingIdx = demoSmartPlaylists.findIndex((sp) => sp.Id === id)
    if (existingIdx >= 0) {
      demoSmartPlaylists[existingIdx] = saved
    } else {
      demoSmartPlaylists = [saved, ...demoSmartPlaylists]
    }
    return saved as T
  }

  const smartPlaylistItemsMatch = pathname.match(/^\/api\/smart-playlists\/([^/]+)\/items$/)
  if (smartPlaylistItemsMatch && method === 'GET') {
    const spId = decodeURIComponent(smartPlaylistItemsMatch[1])
    const sp = demoSmartPlaylists.find((s) => s.Id === spId)
    if (!sp) throw new ApiError(404, '智能播放列表不存在')
    const items = evaluateDemoSmartPlaylistItems(sp.Rule || {})
    return { Items: items, TotalRecordCount: items.length } as T
  }

  const smartPlaylistDeleteMatch = pathname.match(/^\/api\/smart-playlists\/([^/]+)$/)
  if (smartPlaylistDeleteMatch && method === 'DELETE') {
    const spId = decodeURIComponent(smartPlaylistDeleteMatch[1])
    demoSmartPlaylists = demoSmartPlaylists.filter((s) => s.Id !== spId)
    return undefined as T
  }

  if (pathname === '/api/admin/cloud-mounts' && method === 'GET') {
    if (!caller.isAdmin) throw new ApiError(403, '需要管理员权限')
    return {
      mounts: demoCloudMounts.map((m) => ({
        ...m,
        password: m.password ? '********' : undefined,
        token: m.token ? '********' : undefined,
      })),
    } as T
  }

  if (pathname === '/api/admin/cloud-mounts' && method === 'POST') {
    if (!caller.isAdmin) throw new ApiError(403, '需要管理员权限')
    const body = parseJsonBody(options)
    const id =
      typeof body.id === 'string' && body.id.trim()
        ? body.id.trim()
        : `mount-${Date.now().toString(36)}`
    const existing = demoCloudMounts.find((m) => m.id === id)
    const incomingPass = typeof body.password === 'string' ? body.password.trim() : ''
    const incomingTok = typeof body.token === 'string' ? body.token.trim() : ''
    const clearPassword = body.clear_password === true
    const clearToken = body.clear_token === true
    const resolvedPassword = incomingPass
      ? '********'
      : clearPassword
        ? undefined
        : existing?.password
    const resolvedToken = incomingTok
      ? '********'
      : clearToken
        ? undefined
        : existing?.token
    const saved: CloudMountConfig = {
      id,
      name: (typeof body.name === 'string' && body.name.trim()) || existing?.name || 'Cloud Mount',
      provider:
        (typeof body.provider === 'string' && body.provider) || existing?.provider || 'webdav',
      enabled: typeof body.enabled === 'boolean' ? body.enabled : (existing?.enabled ?? false),
      base_url:
        typeof body.base_url === 'string' ? body.base_url.trim() : (existing?.base_url ?? ''),
      remote_path:
        typeof body.remote_path === 'string'
          ? body.remote_path.trim() || '/'
          : existing?.remote_path || '/',
      username: typeof body.username === 'string' ? body.username.trim() : existing?.username,
      password: resolvedPassword,
      token: resolvedToken,
      local_strm_dir:
        typeof body.local_strm_dir === 'string'
          ? body.local_strm_dir.trim()
          : (existing?.local_strm_dir ?? ''),
      stream_url_prefix:
        typeof body.stream_url_prefix === 'string'
          ? body.stream_url_prefix.trim()
          : existing?.stream_url_prefix,
      allow_private_lan:
        typeof body.allow_private_lan === 'boolean'
          ? body.allow_private_lan
          : (existing?.allow_private_lan ?? true),
      extensions: Array.isArray(body.extensions)
        ? (() => {
            const list = (body.extensions as string[])
              .map((ext) => String(ext).trim())
              .filter(Boolean)
            return list.length > 0 ? list : undefined
          })()
        : existing?.extensions,
      delete_orphans:
        typeof body.delete_orphans === 'boolean'
          ? body.delete_orphans
          : (existing?.delete_orphans ?? true),
      last_sync_at: existing?.last_sync_at,
      last_sync_stats: existing?.last_sync_stats,
      last_error: existing?.last_error,
    }
    const idx = demoCloudMounts.findIndex((m) => m.id === id)
    if (idx >= 0) {
      demoCloudMounts[idx] = saved
    } else {
      demoCloudMounts = [saved, ...demoCloudMounts]
    }
    return saved as T
  }

  if (pathname === '/api/admin/cloud-mounts/browse' && method === 'POST') {
    if (!caller.isAdmin) throw new ApiError(403, '需要管理员权限')
    const body = parseJsonBody(options)
    const remotePath = (typeof body.path === 'string' && body.path.trim()) || '/'
    const base = remotePath.endsWith('/') ? remotePath.slice(0, -1) : remotePath
    const entries: CloudMountBrowseEntry[] =
      base === '' || base === '/'
        ? [
            { name: 'Movies', path: '/Movies', is_dir: true, size: 0 },
            { name: 'TV Shows', path: '/TV Shows', is_dir: true, size: 0 },
            { name: 'Music', path: '/Music', is_dir: true, size: 0 },
          ]
        : [
            { name: '4K HDR', path: `${base}/4K HDR`, is_dir: true, size: 0 },
            {
              name: 'Sample.Movie.2025.2160p.mkv',
              path: `${base}/Sample.Movie.2025.2160p.mkv`,
              is_dir: false,
              size: 8_500_000_000,
            },
          ]
    return { entries } as T
  }

  const cloudMountSyncMatch = pathname.match(/^\/api\/admin\/cloud-mounts\/([^/]+)\/sync$/)
  if (cloudMountSyncMatch && method === 'POST') {
    if (!caller.isAdmin) throw new ApiError(403, '需要管理员权限')
    const id = decodeURIComponent(cloudMountSyncMatch[1])
    const mount = demoCloudMounts.find((m) => m.id === id)
    if (!mount) throw new ApiError(404, '云挂载配置不存在')
    const nowIso = new Date().toISOString()
    const stats = {
      created: 3,
      updated: 1,
      removed: 0,
      skipped: 0,
      errors: 0,
    }
    mount.last_sync_at = nowIso
    mount.last_sync_stats = stats
    mount.last_error = undefined
    return stats as T
  }

  const cloudMountDeleteMatch = pathname.match(/^\/api\/admin\/cloud-mounts\/([^/]+)$/)
  if (cloudMountDeleteMatch && method === 'DELETE') {
    if (!caller.isAdmin) throw new ApiError(403, '需要管理员权限')
    const id = decodeURIComponent(cloudMountDeleteMatch[1])
    demoCloudMounts = demoCloudMounts.filter((m) => m.id !== id)
    return undefined as T
  }

  // ==================== v0.19.15: Media Requests, Discovery & Missing ====================

  if (pathname === '/emby/Requests' && method === 'GET') {
    const mine = qs.get('mine') === 'true'
    const statusFilter = (qs.get('status') || '').trim().toLowerCase()
    const limit = Number(qs.get('limit') || 0)
    const offset = Math.max(0, Number(qs.get('offset') || 0))

    const scoped =
      mine || !caller.isAdmin
        ? demoMediaRequests.filter((r) => r.user_id === caller.userId)
        : demoMediaRequests
    const summary = computeDemoRequestSummary(scoped)
    const filtered =
      statusFilter && statusFilter !== 'all'
        ? scoped.filter((r) => r.status === statusFilter)
        : scoped
    const paged =
      limit > 0 ? filtered.slice(offset, offset + limit) : filtered.slice(offset)

    const resp: MediaRequestListResponse = {
      requests: paged.map((r) => ({ ...r })),
      total: filtered.length,
      summary,
    }
    return resp as T
  }

  if (pathname === '/emby/Requests' && method === 'POST') {
    const body = parseJsonBody(options)
    const title = typeof body.title === 'string' ? body.title.trim() : ''
    if (!title) throw new ApiError(400, '请填写片名')
    const mediaType = body.media_type === 'tv' ? 'tv' : 'movie'
    const nowSec = Math.floor(Date.now() / 1000)
    const callerUser = store.users.find((u) => u.user.Id === caller.userId)?.user
    const created: MediaRequest = {
      id: `req-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 6)}`,
      user_id: caller.userId,
      username: callerUser?.Name || caller.userId,
      media_type: mediaType,
      title,
      original_title:
        typeof body.original_title === 'string' && body.original_title.trim()
          ? body.original_title.trim()
          : undefined,
      year:
        typeof body.year === 'number' && Number.isFinite(body.year) && body.year > 0
          ? Math.round(body.year)
          : undefined,
      tmdb_id:
        typeof body.tmdb_id === 'string' && body.tmdb_id.trim() ? body.tmdb_id.trim() : undefined,
      tvdb_id:
        typeof body.tvdb_id === 'string' && body.tvdb_id.trim() ? body.tvdb_id.trim() : undefined,
      imdb_id:
        typeof body.imdb_id === 'string' && body.imdb_id.trim() ? body.imdb_id.trim() : undefined,
      douban_id:
        typeof body.douban_id === 'string' && body.douban_id.trim()
          ? body.douban_id.trim()
          : undefined,
      poster_url:
        typeof body.poster_url === 'string' && body.poster_url.trim()
          ? body.poster_url.trim()
          : undefined,
      overview:
        typeof body.overview === 'string' && body.overview.trim()
          ? body.overview.trim()
          : undefined,
      note: typeof body.note === 'string' && body.note.trim() ? body.note.trim() : undefined,
      status: 'pending',
      created_at: nowSec,
      updated_at: nowSec,
    }
    demoMediaRequests = [created, ...demoMediaRequests]
    pushActivity(`提交了求片请求「${created.title}」`, 'MediaRequestCreated', undefined, caller.userId)
    return { request: { ...created } } as T
  }

  if (pathname === '/emby/Requests/SyncAvailable' && method === 'POST') {
    requireDemoAdmin(caller)
    const nowSec = Math.floor(Date.now() / 1000)
    const allItems = Array.from(store.items.values())
    let updated = 0
    for (const req of demoMediaRequests) {
      if (req.status === 'available' || req.status === 'declined') continue
      const match = allItems.find(
        (it) =>
          (it.Type === 'Movie' || it.Type === 'Series') &&
          (it.Name.toLowerCase() === req.title.toLowerCase() ||
            (req.original_title &&
              it.OriginalTitle?.toLowerCase() === req.original_title.toLowerCase())),
      )
      if (match) {
        req.status = 'available'
        req.available_item_id = match.Id
        req.updated_at = nowSec
        updated += 1
      }
    }
    return { updated } as T
  }

  if (pathname === '/emby/Requests/Arr/Test' && method === 'POST') {
    requireDemoAdmin(caller)
    const body = parseJsonBody(options)
    const target = typeof body.target === 'string' ? body.target.toLowerCase() : ''
    if (target === 'sonarr') {
      return { ok: true, version: '4.0.9.2244' } as T
    }
    if (target === 'radarr') {
      return { ok: true, version: '5.14.0.9383' } as T
    }
    if (target === 'qbittorrent') {
      return { ok: true, version: 'v4.6.7' } as T
    }
    return { ok: false, error: `不支持的目标服务: ${target || 'unknown'}` } as T
  }

  const reqApproveMatch = pathname.match(/^\/emby\/Requests\/([^/]+)\/Approve$/)
  if (reqApproveMatch && method === 'POST') {
    requireDemoAdmin(caller)
    const id = decodeURIComponent(reqApproveMatch[1])
    const found = demoMediaRequests.find((r) => r.id === id)
    if (!found) throw new ApiError(404, '求片记录不存在')
    const nowSec = Math.floor(Date.now() / 1000)
    const arrPlugin = store.plugins.find((p) => p.Id === 'arr')
    if (arrPlugin?.Enabled) {
      found.status = 'processing'
      found.dispatch_target = found.media_type === 'tv' ? 'sonarr' : 'radarr'
    } else {
      found.status = 'approved'
    }
    found.dispatch_error = undefined
    found.reviewed_by = caller.userId
    found.reviewed_at = nowSec
    found.updated_at = nowSec
    return { request: { ...found } } as T
  }

  const reqDeclineMatch = pathname.match(/^\/emby\/Requests\/([^/]+)\/Decline$/)
  if (reqDeclineMatch && method === 'POST') {
    requireDemoAdmin(caller)
    const id = decodeURIComponent(reqDeclineMatch[1])
    const found = demoMediaRequests.find((r) => r.id === id)
    if (!found) throw new ApiError(404, '求片记录不存在')
    const body = parseJsonBody(options)
    const nowSec = Math.floor(Date.now() / 1000)
    found.status = 'declined'
    found.dispatch_error =
      typeof body.reason === 'string' && body.reason.trim() ? body.reason.trim() : undefined
    found.reviewed_by = caller.userId
    found.reviewed_at = nowSec
    found.updated_at = nowSec
    return { request: { ...found } } as T
  }

  const reqAvailableMatch = pathname.match(/^\/emby\/Requests\/([^/]+)\/Available$/)
  if (reqAvailableMatch && method === 'POST') {
    requireDemoAdmin(caller)
    const id = decodeURIComponent(reqAvailableMatch[1])
    const found = demoMediaRequests.find((r) => r.id === id)
    if (!found) throw new ApiError(404, '求片记录不存在')
    const body = parseJsonBody(options)
    const nowSec = Math.floor(Date.now() / 1000)
    const fallbackItem = Array.from(store.items.values()).find((it) =>
      found.media_type === 'tv' ? it.Type === 'Series' : it.Type === 'Movie',
    )
    found.status = 'available'
    found.available_item_id =
      typeof body.item_id === 'string' && body.item_id.trim()
        ? body.item_id.trim()
        : found.available_item_id || fallbackItem?.Id
    found.dispatch_error = undefined
    found.updated_at = nowSec
    return { request: { ...found } } as T
  }

  const reqSingleMatch = pathname.match(/^\/emby\/Requests\/([^/]+)$/)
  if (reqSingleMatch && method === 'DELETE') {
    const id = decodeURIComponent(reqSingleMatch[1])
    const idx = demoMediaRequests.findIndex((r) => r.id === id)
    if (idx < 0) throw new ApiError(404, '求片记录不存在')
    const target = demoMediaRequests[idx]
    if (!caller.isAdmin && (target.user_id !== caller.userId || target.status !== 'pending')) {
      throw new ApiError(403, '仅允许取消自己待审核的求片请求')
    }
    demoMediaRequests.splice(idx, 1)
    return undefined as T
  }

  if (pathname === '/emby/Discover' && method === 'GET') {
    const sourceParam = (qs.get('source') || 'all').trim().toLowerCase()
    const queryParam = (qs.get('q') || '').trim().toLowerCase()
    const mediaTypeParam = (qs.get('media_type') || 'all').trim().toLowerCase()

    const firstMovie = Array.from(store.items.values()).find((it) => it.Type === 'Movie')
    const firstSeries = Array.from(store.items.values()).find((it) => it.Type === 'Series')

    const baseEntries: DiscoverEntry[] = [
      {
        rank: 1,
        title: firstMovie?.Name || '星际穿越',
        original_title: firstMovie?.OriginalTitle || 'Interstellar',
        year: firstMovie?.ProductionYear || 2014,
        rating: firstMovie?.CommunityRating || 9.4,
        media_type: 'movie',
        overview:
          firstMovie?.Overview || '一队探险家利用他们针对虫洞的新发现，超越人类对于太空旅行的极限。',
        poster_url: firstMovie ? getDemoImageUrl(firstMovie.Id, 'Primary') : undefined,
        tmdb_id: '157336',
        imdb_id: 'tt0816692',
        source: 'tmdb',
        in_library: true,
        library_item_id: firstMovie?.Id || 'movie-1',
      },
      {
        rank: 2,
        title: '沙丘2',
        original_title: 'Dune: Part Two',
        year: 2024,
        rating: 8.5,
        media_type: 'movie',
        overview: '保罗·厄崔迪与弗雷曼人联手，踏上向阴谋毁灭其家族的敌人复仇的征程。',
        tmdb_id: '693134',
        imdb_id: 'tt15239678',
        source: 'tmdb',
        in_library: false,
      },
      {
        rank: 3,
        title: '幕府将军',
        original_title: 'Shōgun',
        year: 2024,
        rating: 8.7,
        media_type: 'tv',
        overview: '1600 年日本关原之战前夕，英国领航员与大名吉井虎永的命运交织。',
        tmdb_id: '126308',
        source: 'tmdb',
        in_library: false,
      },
      {
        rank: 4,
        title: '人生切割术',
        original_title: 'Severance',
        year: 2022,
        rating: 8.9,
        media_type: 'tv',
        overview: '一家科技公司的员工接受了记忆分离手术，将工作记忆与私人生活彻底隔绝。',
        tmdb_id: '95396',
        source: 'tmdb',
        in_library: false,
      },
      {
        rank: 5,
        title: firstSeries?.Name || '繁花',
        original_title: firstSeries?.OriginalTitle || 'Blossoms Shanghai',
        year: firstSeries?.ProductionYear || 2023,
        rating: firstSeries?.CommunityRating || 8.7,
        media_type: 'tv',
        overview: firstSeries?.Overview || '九十年代的上海黄河路，阿宝在时代浪潮中书写传奇。',
        poster_url: firstSeries ? getDemoImageUrl(firstSeries.Id, 'Primary') : undefined,
        douban_id: '34874432',
        source: 'douban',
        in_library: true,
        library_item_id: firstSeries?.Id || 'series-1',
      },
      {
        rank: 6,
        title: '好东西',
        original_title: 'Her Story',
        year: 2024,
        rating: 9.1,
        media_type: 'movie',
        overview: '爱逞强的单亲妈妈王铁梅带小孩搬到新家，结识了清醒恋爱脑的邻居小叶。',
        douban_id: '36154853',
        source: 'douban',
        in_library: false,
      },
      {
        rank: 7,
        title: '山花烂漫时',
        original_title: 'She and Her Girls',
        year: 2024,
        rating: 9.6,
        media_type: 'tv',
        overview: '根据张桂梅校长真实事迹改编，讲述华坪女子高级中学的动人故事。',
        douban_id: '35372417',
        source: 'douban',
        in_library: false,
      },
    ]

    const enriched = baseEntries.map((entry) => {
      if (entry.in_library) return entry
      const existingReq = demoMediaRequests.find(
        (r) =>
          (entry.tmdb_id && r.tmdb_id === entry.tmdb_id) ||
          (entry.douban_id && r.douban_id === entry.douban_id) ||
          r.title.toLowerCase() === entry.title.toLowerCase(),
      )
      if (existingReq) {
        return {
          ...entry,
          request_status: existingReq.status as MediaRequestStatus,
          request_id: existingReq.id,
        }
      }
      return entry
    })

    const filtered = enriched.filter((entry) => {
      if (sourceParam && sourceParam !== 'all' && entry.source !== sourceParam) return false
      if (mediaTypeParam && mediaTypeParam !== 'all' && entry.media_type !== mediaTypeParam) {
        return false
      }
      if (queryParam) {
        const hay = `${entry.title} ${entry.original_title || ''} ${entry.overview || ''}`.toLowerCase()
        if (!hay.includes(queryParam)) return false
      }
      return true
    })

    const resp: DiscoverResponse = {
      entries: filtered,
      source: sourceParam || 'all',
      total: filtered.length,
    }
    return resp as T
  }

  if (pathname === '/emby/Shows/Missing' && method === 'GET') {
    const seriesIdFilter = qs.get('SeriesId') || ''
    const startIndex = Math.max(0, Number(qs.get('StartIndex') || 0))
    const limit = Number(qs.get('Limit') || 50)
    const firstSeries = Array.from(store.items.values()).find((it) => it.Type === 'Series')
    const missingEpisodes: BaseItemDto[] = [
      {
        Id: 'missing-ep-1',
        Name: '第 9 集：未归档的尾声',
        Type: 'Episode',
        MediaType: 'Video',
        LocationType: 'Virtual',
        SeriesId: firstSeries?.Id || 'series-1',
        SeriesName: firstSeries?.Name || '演示剧集',
        ParentIndexNumber: 1,
        IndexNumber: 9,
        PremiereDate: '2025-03-15T00:00:00Z',
        Overview: '该剧集已在 TMDB 收录播出，但本地媒体库尚未入库。',
      },
      {
        Id: 'missing-ep-2',
        Name: '第 10 集：大结局',
        Type: 'Episode',
        MediaType: 'Video',
        LocationType: 'Virtual',
        SeriesId: firstSeries?.Id || 'series-1',
        SeriesName: firstSeries?.Name || '演示剧集',
        ParentIndexNumber: 1,
        IndexNumber: 10,
        PremiereDate: '2025-03-22T00:00:00Z',
        Overview: '季终集，本地媒体库尚未入库。',
      },
    ]
    const filtered = seriesIdFilter
      ? missingEpisodes.filter((ep) => ep.SeriesId === seriesIdFilter)
      : missingEpisodes
    const paged = limit > 0 ? filtered.slice(startIndex, startIndex + limit) : filtered.slice(startIndex)
    return { Items: paged, TotalRecordCount: filtered.length } as T
  }

  const collectionMissingMatch = pathname.match(/^\/emby\/Collections\/([^/]+)\/Missing$/)
  if (collectionMissingMatch && method === 'GET') {
    const missingItems: BaseItemDto[] = [
      {
        Id: 'missing-col-movie-1',
        Name: '沙丘2',
        OriginalTitle: 'Dune: Part Two',
        Type: 'Movie',
        MediaType: 'Video',
        LocationType: 'Virtual',
        ProductionYear: 2024,
        ProviderIds: { Tmdb: '693134' },
        Overview: '该合集成员尚未入库。',
      },
    ]
    return { Items: missingItems, TotalRecordCount: missingItems.length } as T
  }

  // ==================== v0.19.15: Remote Plugin Marketplace ====================

  if (pathname === '/emby/Plugins/Marketplace/Repositories' && method === 'GET') {
    requireDemoAdmin(caller)
    return { repositories: demoMarketplaceRepos.map((r) => ({ ...r })) } as T
  }

  if (pathname === '/emby/Plugins/Marketplace/Repositories' && method === 'POST') {
    requireDemoAdmin(caller)
    const body = parseJsonBody(options)
    const url = typeof body.url === 'string' ? body.url.trim() : ''
    if (!url) throw new ApiError(400, '请输入仓库 URL')
    const name =
      typeof body.name === 'string' && body.name.trim() ? body.name.trim() : 'Custom Repository'
    const publicKeys = Array.isArray(body.public_keys)
      ? (body.public_keys as unknown[])
          .map((k) => (typeof k === 'string' ? k.trim() : ''))
          .filter(Boolean)
      : []
    const repo: MarketplaceRepository = {
      id: `repo-${Date.now().toString(36)}`,
      name,
      url,
      enabled: true,
      ...(publicKeys.length > 0 ? { public_keys: publicKeys } : {}),
    }
    demoMarketplaceRepos = [...demoMarketplaceRepos, repo]
    return { repository: { ...repo } } as T
  }

  const marketplaceRepoDeleteMatch = pathname.match(
    /^\/emby\/Plugins\/Marketplace\/Repositories\/([^/]+)$/,
  )
  if (marketplaceRepoDeleteMatch && method === 'DELETE') {
    requireDemoAdmin(caller)
    const id = decodeURIComponent(marketplaceRepoDeleteMatch[1])
    demoMarketplaceRepos = demoMarketplaceRepos.filter((r) => r.id !== id)
    return undefined as T
  }

  if (pathname === '/emby/Plugins/Marketplace/Catalog' && method === 'GET') {
    requireDemoAdmin(caller)
    const activeRepoIds = new Set(demoMarketplaceRepos.map((r) => r.id))
    const plugins = demoMarketplaceCatalog
      .filter((p) => !p.repository_id || activeRepoIds.has(p.repository_id))
      .map((p) => {
        const installedPlugin = store.plugins.find((sp) => sp.Id === p.id)
        const installed = Boolean(installedPlugin)
        const installedVersion = installedPlugin?.Version
        const updateAvailable = Boolean(
          installed && installedVersion && installedVersion !== p.version,
        )
        return {
          ...p,
          installed,
          installed_version: installedVersion,
          update_available: updateAvailable,
        }
      })
    const resp: MarketplaceCatalogResponse = {
      plugins,
      repositories: demoMarketplaceRepos.map((r) => ({ ...r })),
    }
    return resp as T
  }

  if (pathname === '/emby/Plugins/Marketplace/Install' && method === 'POST') {
    requireDemoAdmin(caller)
    const body = parseJsonBody(options)
    if (body.accept_permissions !== true) {
      throw new ApiError(400, '必须确认并接受插件权限后方可安装')
    }
    const pluginId = typeof body.plugin_id === 'string' ? body.plugin_id.trim() : ''
    const catalogEntry = demoMarketplaceCatalog.find((p) => p.id === pluginId)
    if (!catalogEntry) throw new ApiError(404, '插件市场中未找到该插件')

    const existingIdx = store.plugins.findIndex((p) => p.Id === catalogEntry.id)
    const nextPluginInfo = {
      Id: catalogEntry.id,
      Name: catalogEntry.name,
      Version: catalogEntry.version,
      Description: catalogEntry.description,
      Author: catalogEntry.author || 'Community',
      BuiltIn: false,
      Enabled: true,
      Priority: 50,
      Kinds: [...catalogEntry.kinds],
      Status: 'Active',
    }
    if (existingIdx >= 0) {
      store.plugins[existingIdx] = nextPluginInfo
    } else {
      store.plugins.push(nextPluginInfo)
    }
    if (!store.pluginConfigs.has(catalogEntry.id)) {
      store.pluginConfigs.set(catalogEntry.id, { enabled: true, priority: 50 })
    }
    pushActivity(`从插件市场安装了「${catalogEntry.name}」`, 'PluginInstalled', undefined, caller.userId)

    return {
      status: 'installed',
      plugin: {
        ...catalogEntry,
        installed: true,
        installed_version: catalogEntry.version,
        update_available: false,
      },
    } as T
  }

  // ==================== v0.19.15: DLNA PlayTo Casting ====================

  if (pathname === '/emby/Cast/Devices' && method === 'GET') {
    return { devices: demoCastDevices.map((d) => ({ ...d })) } as T
  }

  if (pathname === '/emby/Cast/Discover' && method === 'POST') {
    const nowSec = Math.floor(Date.now() / 1000)
    demoCastDevices = demoCastDevices.map((d) => ({ ...d, last_seen: nowSec }))
    return { devices: demoCastDevices.map((d) => ({ ...d })) } as T
  }

  if (pathname === '/emby/Cast/Devices/Manual' && method === 'POST') {
    const body = parseJsonBody(options)
    const descUrl = typeof body.description_url === 'string' ? body.description_url.trim() : ''
    if (!descUrl) throw new ApiError(400, '请输入 DLNA 设备描述 URL')
    let host = '192.168.1.99'
    try {
      host = new URL(descUrl).hostname || host
    } catch {
      // ignore invalid url host parse
    }
    const device: CastDevice = {
      id: `cast-manual-${Date.now().toString(36)}`,
      name: `手动 DLNA 设备 (${host})`,
      manufacturer: 'Generic UPnP',
      model: 'MediaRenderer',
      host,
      description_url: descUrl,
      av_transport_url: descUrl.replace(/\/[^/]*$/, '/upnp/control/AVTransport'),
      manual: true,
      last_seen: Math.floor(Date.now() / 1000),
    }
    demoCastDevices = [...demoCastDevices, device]
    return { device: { ...device } } as T
  }

  const castStatusMatch = pathname.match(/^\/emby\/Cast\/Devices\/([^/]+)\/Status$/)
  if (castStatusMatch && method === 'GET') {
    const id = decodeURIComponent(castStatusMatch[1])
    const existing = demoCastStatusById.get(id) || {
      device_id: id,
      state: 'STOPPED',
      position_seconds: 0,
      duration_seconds: 0,
    }
    return { ...existing } as T
  }

  const castDeleteMatch = pathname.match(/^\/emby\/Cast\/Devices\/([^/]+)$/)
  if (castDeleteMatch && method === 'DELETE') {
    const id = decodeURIComponent(castDeleteMatch[1])
    demoCastDevices = demoCastDevices.filter((d) => d.id !== id)
    demoCastStatusById.delete(id)
    return undefined as T
  }

  if (pathname === '/emby/Cast/Play' && method === 'POST') {
    const body = parseJsonBody(options)
    const deviceId = typeof body.device_id === 'string' ? body.device_id : ''
    const itemId = typeof body.item_id === 'string' ? body.item_id : ''
    const startTicks = Number(body.start_position_ticks || 0)
    demoCastStatusById.set(deviceId, {
      device_id: deviceId,
      state: 'PLAYING',
      position_seconds: Math.floor(startTicks / 10_000_000),
      duration_seconds: 7200,
      current_uri: `/emby/Videos/${encodeURIComponent(itemId)}/stream`,
    })
    return { status: 'playing', device_id: deviceId, item_id: itemId } as T
  }

  if (pathname === '/emby/Cast/Control' && method === 'POST') {
    const body = parseJsonBody(options)
    const deviceId = typeof body.device_id === 'string' ? body.device_id : ''
    const command = typeof body.command === 'string' ? body.command : ''
    const current = demoCastStatusById.get(deviceId) || {
      device_id: deviceId,
      state: 'STOPPED',
      position_seconds: 0,
      duration_seconds: 7200,
    }
    if (command === 'play') current.state = 'PLAYING'
    else if (command === 'pause') current.state = 'PAUSED_PLAYBACK'
    else if (command === 'stop') {
      current.state = 'STOPPED'
      current.position_seconds = 0
    } else if (command === 'seek' && typeof body.position_seconds === 'number') {
      current.position_seconds = Math.max(0, Math.floor(body.position_seconds))
    }
    demoCastStatusById.set(deviceId, current)
    return { status: 'ok' } as T
  }

  // ==================== v0.19.15: Books / Comics / PDF Reader ====================

  const bookManifestMatch = pathname.match(/^\/emby\/Books\/([^/]+)\/Manifest$/)
  if (bookManifestMatch && method === 'GET') {
    const bookId = decodeURIComponent(bookManifestMatch[1])
    const item = store.items.get(bookId)
    const manifest: BookManifest = {
      id: bookId,
      title: item?.Name || 'Ambra 电子书示例',
      author: item?.AlbumArtist || 'Ambra Press',
      overview: item?.Overview || '这是一个用于演示 EPUB 章节阅读与进度保存的示例电子书。',
      format: 'epub',
      page_count: 3,
      chapters: [
        { index: 0, title: '第一章：启程' },
        { index: 1, title: '第二章：星海漫游' },
        { index: 2, title: '第三章：归航' },
      ],
      progress: demoBookProgressById.get(bookId) || {
        location: 'chapter-0',
        page_index: 0,
        percent: 0,
      },
    }
    return manifest as T
  }

  const bookPageMatch = pathname.match(/^\/emby\/Books\/([^/]+)\/Page\/(\d+)$/)
  if (bookPageMatch && method === 'GET') {
    const index = Number(bookPageMatch[2])
    const chapters = [
      {
        title: '第一章：启程',
        html: '<h2>第一章：启程</h2><p>在漫长的冬夜之后，信号塔终于收到了来自远方星域的第一束回波。</p>',
      },
      {
        title: '第二章：星海漫游',
        html: '<h2>第二章：星海漫游</h2><p>飞船穿过尘埃星云，舷窗外映出琥珀色的光晕。</p>',
      },
      {
        title: '第三章：归航',
        html: '<h2>第三章：归航</h2><p>一切数据都已归档，媒体库在静谧中继续运转。</p>',
      },
    ]
    const ch = chapters[index] || chapters[0]
    const resp: BookEpubPageResponse = {
      index,
      title: ch.title,
      html: ch.html,
    }
    return resp as T
  }

  const bookProgressMatch = pathname.match(/^\/emby\/Books\/([^/]+)\/Progress$/)
  if (bookProgressMatch && method === 'POST') {
    const bookId = decodeURIComponent(bookProgressMatch[1])
    const body = parseJsonBody(options)
    const rawPercent = Number(body.percent || 0)
    const normalizedPercent = Number.isFinite(rawPercent)
      ? rawPercent > 1
        ? rawPercent / 100
        : rawPercent
      : 0
    const progress: BookProgress = {
      location: typeof body.location === 'string' ? body.location : `chapter-${Number(body.page_index || 0)}`,
      page_index: Math.max(0, Number(body.page_index || 0)),
      percent: Math.min(1, Math.max(0, normalizedPercent)),
      updated_at: Math.floor(Date.now() / 1000),
    }
    demoBookProgressById.set(bookId, progress)
    return { progress } as T
  }

  throw new ApiError(404, `[Demo Mock] 未实现的端点: ${method} ${pathname}`)
}

export function getDemoVideoUrl(): string {
  return DEMO_VIDEO_DATA_URL
}

registerDemoServer({
  demoFetch,
  getDemoImageUrl,
  getDemoFallbackImageUrl,
  getDemoUserImageUrl,
  getDemoAudioUrl,
  getDemoVideoUrl,
})
