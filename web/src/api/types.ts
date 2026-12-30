export interface QueryResult<T> {
  Items: T[]
  TotalRecordCount: number
}

export interface PublicSystemInfo {
  LocalAddress?: string
  ServerName: string
  Version: string
  AmbraVersion?: string
  ProductName?: string
  Id: string
}

export interface ServerConfiguration {
  ServerName: string
  IsStartupWizardCompleted?: boolean
  TMDBApiKey?: string
  HasTMDBApiKey?: boolean
  TMDBLanguage?: string
  EnableSTRM302?: boolean
  EnableDLNA?: boolean
  DLNADefaultUserID?: string
  EnableQuickConnect?: boolean
  EnableLoginUserList?: boolean
  EnableRemoteAccess?: boolean
  AllowedOrigins?: string[]
  TrustedProxies?: string[]
  LocalNetworkSubnets?: string[]
  SimultaneousStreamLimit?: number
  RemoteClientBitrateLimit?: number
  FFmpegPath?: string
  FFprobePath?: string
  PlayedThreshold?: number
  PreferredMetadataLanguage?: string
  MetadataCountryCode?: string
  UICulture?: string
}

export interface SystemInfo extends PublicSystemInfo {
  OperatingSystem?: string
  OperatingSystemDisplayName?: string
  HasPendingRestart?: boolean
  IsShuttingDown?: boolean
  SupportsLibraryMonitor?: boolean
  WebSocketPortNumber?: number
  CanSelfRestart?: boolean
  CanSelfUpdate?: boolean
  ProgramDataPath?: string
  CachePath?: string
  ChapterCachePath?: string
  BifCachePath?: string
  LogPath?: string
  InternalMetadataPath?: string
  TranscodingTempPath?: string
  HttpServerPortNumber?: number
  SupportsHttps?: boolean
  HasUpdateAvailable?: boolean
  EncoderLocationType?: string
  SystemArchitecture?: string
  StartupWizardCompleted?: boolean
}

export interface UserPolicy {
  IsAdministrator?: boolean
  IsHidden?: boolean
  IsDisabled?: boolean
  EnableAllFolders?: boolean
  EnabledFolders?: string[]
  EnableMediaPlayback?: boolean
  EnableAudioPlaybackTranscoding?: boolean
  EnableVideoPlaybackTranscoding?: boolean
  EnablePlaybackRemuxing?: boolean
  EnableContentDeletion?: boolean
  EnableContentDownloading?: boolean
  EnableSyncTranscoding?: boolean
  EnableRemoteAccess?: boolean
  EnableLiveTvAccess?: boolean
  EnableLiveTvManagement?: boolean
  MaxParentalRating?: number
  BlockUnratedItems?: string[]
  BlockedTags?: string[]
  AllowedTags?: string[]
  AuthenticationProviderId?: string
  SimultaneousStreamLimit?: number
  RemoteClientBitrateLimit?: number
}

export interface UserConfiguration {
  PlayDefaultAudioTrack?: boolean
  SubtitleLanguagePreference?: string
  AudioLanguagePreference?: string
  UICulture?: string
  UITheme?: string
  DisplayMissingEpisodes?: boolean
  SubtitleMode?: string
  EnableLocalPassword?: boolean
  OrderedViews?: string[]
  LatestItemsExcludes?: string[]
  MyMediaExcludes?: string[]
  HidePlayedInLatest?: boolean
  RememberAudioSelections?: boolean
  RememberSubtitleSelections?: boolean
  EnableNextEpisodeAutoPlay?: boolean
}

export interface UserDto {
  Name: string
  ServerId: string
  Id: string
  HasPassword?: boolean
  HasConfiguredPassword?: boolean
  PrimaryImageTag?: string
  LastLoginDate?: string
  LastActivityDate?: string
  Configuration?: UserConfiguration
  Policy?: UserPolicy
}

export interface AuthenticationResult {
  User: UserDto
  AccessToken: string
  ServerId: string
  SessionInfo?: {
    Id: string
    DeviceId: string
  }
}

export interface UserItemDataDto {
  PlaybackPositionTicks: number
  PlayCount: number
  IsFavorite: boolean
  Likes?: boolean
  Played: boolean
  UnplayedItemCount?: number
  PlayedPercentage?: number
  LastPlayedDate?: string
  Key?: string
}

export interface MediaStream {
  Codec?: string
  Language?: string
  Title?: string
  DisplayTitle?: string
  DisplayLanguage?: string
  IsInterlaced?: boolean
  BitRate?: number
  BitDepth?: number
  Channels?: number
  ChannelLayout?: string
  AudioSpatialFormat?: string
  SampleRate?: number
  Height?: number
  Width?: number
  AspectRatio?: string
  AverageFrameRate?: number
  Profile?: string
  Level?: number
  VideoRange?: string
  VideoRangeType?: string
  IsDefault?: boolean
  IsForced?: boolean
  IsExternal?: boolean
  Type: 'Video' | 'Audio' | 'Subtitle' | string
  Index: number
  Path?: string
  DeliveryMethod?: 'External' | 'Embed' | 'Encode' | 'Hls' | string
  DeliveryUrl?: string
  IsExternalUrl?: boolean
  /** Ambra 扩展字段: chs / cht / bilingual */
  SubVariant?: string
}

export interface MediaSourceInfo {
  Protocol?: string
  Id: string
  Path?: string
  Type?: string
  Container?: string
  Size?: number
  Name: string
  IsRemote?: boolean
  RunTimeTicks?: number
  Bitrate?: number
  SupportsTranscoding?: boolean
  SupportsDirectStream?: boolean
  SupportsDirectPlay?: boolean
  DirectStreamUrl?: string
  TranscodingUrl?: string
  TranscodingSubProtocol?: string
  TranscodingContainer?: string
  TranscodeReasons?: string[]
  MediaStreams?: MediaStream[]
  DefaultAudioStreamIndex?: number
  DefaultSubtitleStreamIndex?: number
}

export interface BaseItemPerson {
  Name: string
  Id: string
  Role?: string
  Type: string
  PrimaryImageTag?: string
}

export interface NameIdPair {
  Name: string
  Id: string
}

export interface ChapterInfo {
  StartPositionTicks: number
  Name?: string
  ImageTag?: string
  MarkerType?: string
}

export interface LiveTvTunerHostInfo {
  Id?: string
  Url: string
  Type?: string
  FriendlyName?: string
  UserAgent?: string
  ImportFavoritesOnly?: boolean
  TunerCount?: number
  ImportedChannelCount?: number
}

export interface LiveTvListingProviderInfo {
  Id?: string
  Type?: string
  Path: string
  UserAgent?: string
}

export interface LiveTvChannelInfo {
  Id: string
  Name: string
  Number?: string
  ChannelType?: string
  Type?: string
  ImageUrl?: string
  LogoUrl?: string
  StreamUrl?: string
  IsHls?: boolean
  StreamFormat?: string
  Catchup?: string
  CatchupSource?: string
  CatchupDays?: number
}

export interface LiveTvInfo {
  Services?: Array<{ Name?: string; Status?: string }>
  IsEnabled?: boolean
  EnabledUsers?: string[]
}

export interface TaskTriggerInfo {
  Type: 'DailyTrigger' | 'IntervalTrigger' | 'StartupTrigger' | 'WeeklyTrigger' | string
  TimeOfDayTicks?: number
  IntervalTicks?: number
  DayOfWeek?: string
  MaxRuntimeTicks?: number
}

export interface BackupFileInfo {
  Name: string
  Path?: string
  Size: number
  DateCreated: string
}

export interface BackupInfoResponse {
  BackupDirectory: string
  Backups: BackupFileInfo[]
}

export interface BackupRestoreResult {
  Restored: boolean
  BackupName: string
  StagedPath?: string
  RequiresRestart?: boolean
}

export interface LiveTvTimerInfo {
  Id: string
  ChannelId: string
  ChannelName?: string
  ProgramId?: string
  Name: string
  Overview?: string
  StartDate: string
  EndDate: string
  Status?: string
  PrePaddingSeconds?: number
  PostPaddingSeconds?: number
}

export interface LiveTvRecordingInfo {
  Id: string
  ChannelId?: string
  ChannelName?: string
  Name: string
  Overview?: string
  StartDate?: string
  EndDate?: string
  Status?: string
  Path?: string
}

export interface WebhookInfo {
  Id: string
  Name: string
  Url: string
  Secret?: string
  HasSecret?: boolean
  Format?: string
  Events: string[]
  Enabled: boolean
  CreatedAt?: number
}

export interface WebhookTestResult {
  Success: boolean
  StatusCode?: number
  DurationMs?: number
  Error?: string
}

export interface ParentalRatingOption {
  Name: string
  Value: number
}

export interface NotificationItem {
  Id: string
  UserId?: string
  AdminOnly?: boolean
  Date: string
  IsRead: boolean
  Name: string
  Description?: string
  Url?: string
  Level: 'Normal' | 'Warning' | 'Error' | string
}

export interface NotificationResult {
  Notifications: NotificationItem[]
  TotalRecordCount: number
}

export interface NotificationsSummary {
  UnreadCount: number
  MaxUnreadNotificationLevel?: 'Normal' | 'Warning' | 'Error' | string
}

export interface QuickConnectResult {
  Authenticated: boolean
  Secret: string
  Code: string
  DeviceId?: string
  DeviceName?: string
  AppName?: string
  AppVersion?: string
  DateAdded?: string
}

export interface BaseItemDto {
  Name: string
  OriginalTitle?: string
  ServerId?: string
  Id: string
  Etag?: string
  DateCreated?: string
  Container?: string
  SortName?: string
  PremiereDate?: string
  Path?: string
  OfficialRating?: string
  Overview?: string
  Taglines?: string[]
  Tags?: string[]
  TagItems?: NameIdPair[]
  Genres?: string[]
  GenreItems?: NameIdPair[]
  CommunityRating?: number
  RunTimeTicks?: number
  ProductionYear?: number
  IndexNumber?: number
  ParentIndexNumber?: number
  ProviderIds?: Record<string, string>
  IsFolder?: boolean
  ParentId?: string
  Type: string
  MediaType?: string
  CollectionType?: string
  SeriesName?: string
  SeriesId?: string
  SeasonId?: string
  SeasonName?: string
  Album?: string
  AlbumId?: string
  AlbumArtist?: string
  AlbumArtists?: Array<{ Name: string; Id: string }>
  AlbumPrimaryImageTag?: string
  Artists?: string[]
  ArtistItems?: Array<{ Name: string; Id: string }>
  Studios?: NameIdPair[]
  People?: BaseItemPerson[]
  UserData?: UserItemDataDto
  ChildCount?: number
  RecursiveItemCount?: number
  MediaSources?: MediaSourceInfo[]
  MediaStreams?: MediaStream[]
  Chapters?: ChapterInfo[]
  SeriesPrimaryImageTag?: string
  ParentBackdropItemId?: string
  ParentBackdropImageTags?: string[]
  ImageTags?: Record<string, string>
  BackdropImageTags?: string[]
  PrimaryImageAspectRatio?: number
  LocationType?: string
  Status?: string
  CanDownload?: boolean
  CanDelete?: boolean
  PlaylistItemId?: string
  LockedFields?: string[]
  LockData?: boolean
  IsPublic?: boolean
  OwnerUserId?: string
  Orientation?: number
  Latitude?: number
  Longitude?: number
}

export interface MediaAttachmentInfo {
  Index: number
  FileName: string
  MimeType: string
  Url: string
}

export interface LyricLine {
  Start?: number
  Text: string
}

export interface AudioLyricsResponse {
  Metadata?: {
    Artist?: string
    Album?: string
    Title?: string
    IsSynced?: boolean
  }
  Lyrics?: LyricLine[]
  RawLrc?: string
}

export interface PlaybackInfoResponse {
  MediaSources: MediaSourceInfo[]
  PlaySessionId: string
}

export interface SearchHint {
  ItemId: string
  Id: string
  Name: string
  MatchedTerm?: string
  ProductionYear?: number
  PrimaryImageTag?: string
  Type: string
  MediaType?: string
  RunTimeTicks?: number
  Series?: string
  SeriesId?: string
  IndexNumber?: number
  ParentIndexNumber?: number
  BackdropImageTag?: string
  BackdropImageItemId?: string
}

export interface SearchHintResult {
  SearchHints: SearchHint[]
  TotalRecordCount: number
}

export interface PluginInfo {
  Name: string
  Version?: string
  Description?: string
  Id: string
  Author?: string
  BuiltIn?: boolean
  Enabled?: boolean
  Priority?: number
  Kinds?: string[]
  ConfigurationFileName?: string
  Status?: string
}

export interface PlayerStateInfo {
  PositionTicks?: number
  CanSeek?: boolean
  IsPaused?: boolean
  IsMuted?: boolean
  VolumeLevel?: number
  AudioStreamIndex?: number
  SubtitleStreamIndex?: number
  MediaSourceId?: string
  PlayMethod?: string
  RepeatMode?: string
}

export interface TranscodingInfo {
  AudioCodec?: string
  VideoCodec?: string
  Container?: string
  IsVideoDirect?: boolean
  IsAudioDirect?: boolean
  Bitrate?: number
  Framerate?: number
  CompletionPercentage?: number
  Width?: number
  Height?: number
  AudioChannels?: number
  HardwareAccelerationType?: string
  TranscodeReasons?: string[]
}

export interface SessionInfo {
  Id: string
  ServerId?: string
  UserId?: string
  UserName?: string
  Client?: string
  LastActivityDate?: string
  DeviceName?: string
  DeviceId?: string
  ApplicationVersion?: string
  RemoteEndPoint?: string
  SupportsRemoteControl?: boolean
  PlayState?: PlayerStateInfo
  NowPlayingItem?: BaseItemDto
  TranscodingInfo?: TranscodingInfo
  PlayableMediaTypes?: string[]
  SupportedCommands?: string[]
}

export interface ActivityLogEntry {
  Id: number
  Name: string
  Overview?: string
  ShortOverview?: string
  Type: string
  ItemId?: string
  Date: string
  UserId?: string
  Severity: string
}

export interface VirtualFolderLibraryOptions {
  SaveLocalMetadata?: boolean
  [key: string]: unknown
}

export interface VirtualFolderInfo {
  Name: string
  Locations?: string[]
  CollectionType?: string
  ItemId: string
  LibraryOptions?: VirtualFolderLibraryOptions
}

export interface FileSystemEntry {
  Name: string
  Path: string
  Type?: 'Directory' | 'File' | 'NetworkComputer' | 'NetworkShare' | string
}

export interface DeviceInfo {
  Name: string
  Id: string
  LastUserName?: string
  AppName?: string
  AppVersion?: string
  LastUserId?: string
  DateLastActivity?: string
}

export interface ApiKeyInfo {
  Id?: string
  AccessToken: string
  MaskedToken?: string
  AppName: string
  DateCreated?: string
  IsActive?: boolean
}

export type RemoteSearchItemType =
  | 'Movie'
  | 'Series'
  | 'Season'
  | 'Episode'
  | 'BoxSet'
  | 'MusicAlbum'
  | 'MusicArtist'
  | 'MusicVideo'
  | 'Person'
  | 'Book'
  | 'Game'
  | 'Trailer'

export interface RemoteSubtitleInfo {
  Id: string
  Name: string
  ProviderName?: string
  Language?: string
  ThreeLetterISOLanguageName?: string
  Format?: string
  Comment?: string
  Author?: string
  CommunityRating?: number
  DownloadCount?: number
  IsHashMatch?: boolean
}

export interface EncodingFfmpegOptions {
  HardwareAccelerationMode?: number
  EnableThrottling?: boolean
  ThrottleBufferSize?: number
  ThrottleHysteresis?: number
  H264Crf?: number
  H264Preset?: string
  EnableHardwareEncoding?: boolean
  AllowHevcEncoding?: boolean
  EnableAV1Encoding?: boolean
  EnableSubtitleExtraction?: boolean
  TranscodingTempPath?: string
  EncoderAppPathDisplay?: string
}

export interface ToneMapOptions {
  EnableToneMapping?: boolean
  ToneMappingAlgorithm?: string
  ToneMappingMode?: string
  ToneMappingDesat?: number
  ToneMappingParam?: number
  ToneMappingPeak?: number
}

export interface LiveTvSeriesTimerInfo {
  Id?: string
  ChannelId?: string
  ProgramId?: string
  SeriesId?: string
  Name: string
  Overview?: string
  RecordAnyTime?: boolean
  RecordAnyChannel?: boolean
  RecordNewOnly?: boolean
  Days?: string[]
  PrePaddingSeconds?: number
  PostPaddingSeconds?: number
}

export interface LiveTvChannelMapping {
  ProviderId?: string
  TunerChannelId: string
  ProviderChannelId: string
  TunerChannelName?: string
  ProviderChannelName?: string
}

export interface ChannelMappingOptionsResponse {
  TunerChannels: Array<{
    Id: string
    Name: string
    Number?: string
    ProviderChannelId?: string
  }>
  ProviderChannels: NameIdPair[]
  Mappings: LiveTvChannelMapping[]
  ProviderId?: string
  ProviderName?: string
}

export interface ItemFilters2Response {
  Genres?: Array<string | NameIdPair>
  Studios?: Array<string | NameIdPair>
  Tags?: string[]
  OfficialRatings?: string[]
  Years?: number[]
  VideoTypes?: string[]
  Codecs?: string[]
}

export interface ScheduledTaskExecutionResult {
  StartTimeUtc?: string
  EndTimeUtc?: string
  Status?: string
  Name?: string
  Key?: string
  Id?: string
  ErrorMessage?: string
}

export interface ScheduledTaskInfo {
  Name: string
  State: string
  Id: string
  Description?: string
  Category?: string
  IsHidden?: boolean
  Key?: string
  CurrentProgressPercentage?: number
  LastExecutionResult?: ScheduledTaskExecutionResult
  Triggers?: TaskTriggerInfo[]
}

export interface ServerLogFile {
  Name: string
  DateCreated?: string
  DateModified?: string
  Size?: number
}

export interface AuthSession {
  accessToken: string
  userId: string
  serverId: string
  userName: string
  isAdmin: boolean
  deviceId: string
}

export interface ItemMetadataUpdatePayload {
  Name?: string
  OriginalTitle?: string
  SortName?: string
  ProductionYear?: number | null
  PremiereDate?: string | null
  CommunityRating?: number | null
  OfficialRating?: string | null
  Overview?: string
  Genres?: string[]
  Tags?: string[]
  Studios?: NameIdPair[]
  People?: BaseItemPerson[]
  Chapters?: ChapterInfo[]
  ParentIndexNumber?: number | null
  IndexNumber?: number | null
  ProviderIds?: Record<string, string>
  LockData?: boolean
  LockedFields?: string[]
}

export interface ItemImageInfo {
  ImageType: string
  ImageIndex?: number
  Path?: string
  Filename?: string
  Height?: number
  Width?: number
  Size?: number
  ImageTag?: string
}

export interface RemoteImageInfo {
  ProviderName?: string
  Url: string
  ThumbnailUrl?: string
  Height?: number
  Width?: number
  CommunityRating?: number
  VoteCount?: number
  Language?: string
  Type: 'Primary' | 'Backdrop' | string
  RatingType?: string
}

export interface RemoteImageResult {
  Images: RemoteImageInfo[]
  TotalRecordCount: number
  Providers: string[]
}

export interface RemoteSearchResult {
  Name: string
  ProductionYear?: number
  PremiereDate?: string
  ImageUrl?: string
  BackdropUrl?: string
  SearchProviderName?: string
  Overview?: string
  ProviderIds?: Record<string, string>
}

export interface RankingsChartSnapshot {
  chart: string
  source: string
  updated_at: string
  count: number
}

export type RankingChartStatus = RankingsChartSnapshot

export interface RankingsSummary {
  douban_top250: RankingsChartSnapshot
  imdb_top250: RankingsChartSnapshot
  tmdb_trending?: RankingsChartSnapshot
  douban_trending_movie?: RankingChartStatus
  douban_trending_tv?: RankingChartStatus
}

export interface RankingsRefreshResult {
  douban_count: number
  douban_error?: string
  imdb_count: number
  imdb_error?: string
  tmdb_trending_count?: number
  tmdb_trending_error?: string
  douban_trending_movie_count?: number
  douban_trending_movie_error?: string
  douban_trending_tv_count?: number
  douban_trending_tv_error?: string
  matched_items: number
  tags_added: number
  synced_at: string
}

export interface LibraryScanProgress {
  library_id: string
  library_name: string
  phase: 'discovering' | 'enriching' | 'completed' | string
  total: number
  processed: number
  added: number
  updated: number
  skipped: number
  failed: number
  current_item: string
  current_action: string
  percentage: number
  started_at: string
  updated_at: string
}

export interface ScanProgressSnapshot {
  running: boolean
  paused?: boolean
  phase: 'idle' | 'discovering' | 'enriching' | string
  library_id?: string
  library_name?: string
  total: number
  processed: number
  added: number
  updated: number
  skipped: number
  failed: number
  current_item?: string
  current_action?: string
  percentage: number
  started_at?: string
  updated_at: string
  libraries?: LibraryScanProgress[]
}

export interface SetupStatus {
  completed: boolean
  server_name: string
  default_language: string
  has_users: boolean
  has_tmdb_key: boolean
}

export interface SetupAdminRequest {
  server_name?: string
  language?: string
  country?: string
  username: string
  password: string
}

export interface ThumbnailSetItem {
  PositionTicks: number
  ImageTag: string
}

export interface ThumbnailSetResponse {
  AspectRatio: number
  Thumbnails: ThumbnailSetItem[]
}

export interface SetupCompleteRequest {
  server_name?: string
  language?: string
  country?: string
  tmdb_api_key?: string
  tmdb_language?: string
  enable_strm_302?: boolean
  trigger_scan?: boolean
  sync_rankings?: boolean
}

export interface UserTraktStatus {
  Enabled: boolean
  Configured: boolean
  ClientId: string
  AccessTokenConfigured: boolean
  ScrobblePlayback: boolean
  SyncWatched: boolean
}

export interface UserTraktUpdate {
  ClientId?: string
  AccessToken?: string
  ScrobblePlayback?: boolean
  SyncWatched?: boolean
}

export interface UserSimklStatus {
  Enabled: boolean
  Configured: boolean
  ClientId: string
  ClientSecretConfigured: boolean
  AccessTokenConfigured: boolean
  RefreshTokenConfigured: boolean
  ScrobblePlayback: boolean
  SyncWatched: boolean
}

export interface UserSimklUpdate {
  ClientId?: string
  ClientSecret?: string
  AccessToken?: string
  RefreshToken?: string
  ScrobblePlayback?: boolean
  SyncWatched?: boolean
}

export interface UserWeTrakrStatus {
  Enabled: boolean
  Configured: boolean
  ClientId: string
  AccessTokenConfigured: boolean
  RefreshTokenConfigured: boolean
  ScrobblePlayback: boolean
  SyncWatched: boolean
}

export interface UserWeTrakrUpdate {
  ClientId?: string
  AccessToken?: string
  RefreshToken?: string
  ScrobblePlayback?: boolean
  SyncWatched?: boolean
}

export interface TrackerDeviceCodeRequest {
  ClientId?: string
  ClientSecret?: string
  ScrobblePlayback?: boolean
  SyncWatched?: boolean
}

export interface TrackerDeviceCodeResponse {
  UserCode: string
  VerificationUrl: string
  VerificationUrlComplete?: string
  ExpiresIn: number
  Interval: number
}

export interface TrackerDeviceTokenResponse {
  Status: 'pending' | 'slow_down' | 'expired' | 'denied' | 'authorized'
}

export interface UpdateInfo {
  CurrentVersion: string
  LatestVersion: string
  UpdateAvailable: boolean
  IgnoredVersion?: string
  ReleaseNotes?: string
  ReleaseUrl?: string
  AssetName?: string
  AssetUrl?: string
  DeploymentType?: 'docker' | 'binary' | string
  RuntimeOS?: string
  RuntimeArch?: string
  PublishedAt?: string
  CheckedAt?: string
  LastCheckedAt?: string
  AutoCheckEnabled?: boolean
  UpdateCheckUrl?: string
  LastError?: string
}

export interface PlaybackReportDailyPoint {
  Date: string
  Plays: number
  DurationSeconds?: number
  WatchSeconds?: number
}

export interface PlaybackReportUserStat {
  UserId: string
  UserName: string
  Plays: number
  DurationSeconds?: number
  WatchSeconds?: number
}

export interface PlaybackReportItemStat {
  ItemId: string
  ItemName: string
  ItemType?: string
  Plays: number
  DurationSeconds?: number
  WatchSeconds?: number
}

export interface PlaybackReportBreakdownItem {
  Name: string
  Count: number
}

export interface PlaybackReport {
  Days: number
  TotalPlays: number
  TotalDurationSeconds?: number
  TotalWatchSeconds?: number
  TotalWatchHours?: number
  DirectPlayCount?: number
  DirectStreamCount?: number
  TranscodeCount?: number
  DirectPlayPercent?: number
  TranscodePercent?: number
  Daily?: PlaybackReportDailyPoint[]
  DailyPlays?: PlaybackReportDailyPoint[]
  TopUsers: PlaybackReportUserStat[]
  TopItems: PlaybackReportItemStat[]
  PlayMethods?: Record<string, number> | PlaybackReportBreakdownItem[]
  Clients?: Record<string, number> | PlaybackReportBreakdownItem[]
}

export interface UserInvite {
  Code: string
  Label?: string
  Note?: string
  CreatedBy?: string
  CreatedAt?: number | string
  ExpiresAt?: number | string
  MaxUses: number
  UsedCount: number
  EnableAllFolders?: boolean
  EnabledFolders?: string[]
  EnableRemoteAccess?: boolean
  IsAdministrator?: boolean
  Expired?: boolean
  Exhausted?: boolean
}

export interface InvitePreview {
  Code: string
  Valid?: boolean
  Label?: string
  ServerName?: string
  ExpiresAt?: number | string
  MaxUses?: number
  UsedCount?: number
  RemainingUses?: number
  Note?: string
}

export interface TotpStatus {
  Enabled: boolean
  RemainingRecoveryCodes?: number
}

export interface TotpSetupResponse {
  Secret: string
  OtpAuthUri?: string
  OtpAuthUrl?: string
  Issuer?: string
  AccountName?: string
}

export interface TotpVerifyResponse {
  Enabled: boolean
  RecoveryCodes?: string[]
}

export interface OidcPublicStatus {
  Enabled: boolean
  ProviderName?: string
}

export interface OidcConfig {
  Enabled: boolean
  ProviderName: string
  Issuer: string
  ClientID: string
  ClientSecret?: string
  HasClientSecret?: boolean
  RedirectURL?: string
  AutoCreateUser?: boolean
  Scopes?: string | string[]
}

export interface PartyState {
  ItemId?: string
  PositionTicks: number
  IsPaused: boolean
  PlaybackRate: number
  UpdatedAt: string
}

export interface PartyMessage {
  Id: string
  PartyId: string
  UserId: string
  UserName?: string
  Text: string
  SentAt: string
}

export interface Party {
  Id: string
  Name: string
  HostUserId?: string
  Members: string[]
  MemberNames?: Record<string, string>
  IsPublic: boolean
  InviteCode?: string
  State: PartyState
  Messages?: PartyMessage[]
  DateCreated: string
}

export interface PartyInfoResponse {
  InParty: boolean
  Party?: Party
}

export interface SyncJob {
  Id: string
  TargetId: string
  TargetName?: string
  Quality?: string
  Bitrate?: number
  Profile?: string
  Category?: string
  ParentId?: string
  Progress: number
  Name: string
  Status: string
  UserId?: string
  UnwatchedOnly?: boolean
  SyncNewContent?: boolean
  ItemLimit?: number
  RequestedItemIds?: string[]
  DateCreated: string
  DateLastModified?: string
  ItemCount: number
}

export interface SyncJobItem {
  Id: string
  JobId: string
  ItemId: string
  ItemName: string
  TargetId: string
  Status: string
  Progress: number
  OutputPath?: string
  SourcePath?: string
  MediaType?: string
  Transcoded?: boolean
  MediaSourceId?: string
}

export interface SyncJobCreationResult {
  Job: SyncJob
  JobItems: SyncJobItem[]
}

export interface RecommendationCategory {
  Items: BaseItemDto[]
  RecommendationType: string
  BaselineItemName?: string
  CategoryId: string
}

export interface ThemeMediaResult {
  Items: BaseItemDto[]
  TotalRecordCount: number
  OwnerId?: string
}

export type CloudMountProvider = 'webdav' | 'alist' | 'openlist'

export interface CloudMountSyncStats {
  created: number
  updated: number
  removed: number
  skipped: number
  errors: number
}

export type CloudMountSyncResult = CloudMountSyncStats

export interface CloudMountConfig {
  id: string
  name: string
  provider: CloudMountProvider | string
  enabled: boolean
  base_url: string
  remote_path: string
  username?: string
  password?: string
  token?: string
  local_strm_dir: string
  stream_url_prefix?: string
  allow_private_lan?: boolean
  extensions?: string[]
  delete_orphans?: boolean
  last_sync_at?: string
  last_sync_stats?: CloudMountSyncStats
  last_error?: string
}

export interface CloudMountUpsertPayload {
  id?: string
  name: string
  provider: CloudMountProvider | string
  enabled: boolean
  base_url: string
  remote_path: string
  username?: string
  password?: string
  token?: string
  clear_password?: boolean
  clear_token?: boolean
  local_strm_dir: string
  stream_url_prefix?: string
  allow_private_lan?: boolean
  extensions?: string[]
  delete_orphans?: boolean
}

export type CloudMountInput = CloudMountUpsertPayload

export interface CloudMountBrowseEntry {
  name: string
  path: string
  is_dir: boolean
  size?: number
  modified?: string
  raw_url?: string
}

export interface CloudMountBrowseRequest {
  mount_id?: string
  provider?: CloudMountProvider | string
  base_url?: string
  path?: string
  username?: string
  password?: string
  token?: string
  allow_private_lan?: boolean
}

export interface SmartPlaylistRule {
  MediaTypes?: string[]
  Genres?: string[]
  MinRating?: number
  YearFrom?: number
  YearTo?: number
  UnplayedOnly?: boolean
  FavoritesOnly?: boolean
  AddedWithinDays?: number
  SortBy?: string
  SortOrder?: string
  Limit?: number
}

export type SmartPlaylistRules = SmartPlaylistRule

export interface SmartPlaylist {
  Id: string
  UserId?: string
  Name: string
  Description?: string
  Rule: SmartPlaylistRule
  ItemCount?: number
  CreatedAt?: number | string
  UpdatedAt?: number | string
}

export interface SmartPlaylistUpsertPayload {
  Id?: string
  Name: string
  Description?: string
  Rule: SmartPlaylistRule
}

export interface PhotoShare {
  Token: string
  Name: string
  OwnerUserId?: string
  ParentId?: string
  ItemIds?: string[]
  HasPassword?: boolean
  CreatedAt?: number | string
  ExpiresAt?: number | string
  ItemCount?: number
}

export interface PhotoShareCreatePayload {
  Name: string
  ParentId?: string
  ItemIds?: string[]
  ExpiresHours?: number
  Password?: string
}

export interface PublicPhotoShareResponse {
  Share: PhotoShare
  Items: BaseItemDto[]
  TotalRecordCount: number
  RequiresPassword?: boolean
}

// ==================== Media Requests & Discovery ====================

export type MediaRequestStatus =
  | 'pending'
  | 'approved'
  | 'processing'
  | 'available'
  | 'declined'
  | 'failed'

export interface MediaRequest {
  id: string
  user_id: string
  username: string
  media_type: 'movie' | 'tv'
  title: string
  original_title?: string
  year?: number
  tmdb_id?: string
  tvdb_id?: string
  imdb_id?: string
  douban_id?: string
  poster_url?: string
  overview?: string
  note?: string
  status: MediaRequestStatus
  dispatch_target?: string
  dispatch_error?: string
  reviewed_by?: string
  reviewed_at?: number
  available_item_id?: string
  created_at: number
  updated_at: number
}

export interface MediaRequestSummary {
  pending: number
  approved: number
  processing: number
  available: number
  declined: number
  failed: number
  total: number
}

export interface MediaRequestListResponse {
  requests: MediaRequest[]
  total: number
  summary: MediaRequestSummary
}

export interface MediaRequestCreatePayload {
  media_type: 'movie' | 'tv'
  title: string
  original_title?: string
  year?: number
  tmdb_id?: string
  tvdb_id?: string
  imdb_id?: string
  douban_id?: string
  poster_url?: string
  overview?: string
  note?: string
}

export interface DiscoverEntry {
  rank?: number
  title: string
  original_title?: string
  year?: number
  rating?: number
  media_type: 'movie' | 'tv' | string
  overview?: string
  poster_url?: string
  tmdb_id?: string
  imdb_id?: string
  douban_id?: string
  source?: string
  in_library: boolean
  library_item_id?: string
  request_status?: MediaRequestStatus | ''
  request_id?: string
}

export interface DiscoverResponse {
  entries: DiscoverEntry[]
  source: string
  total: number
}

// ==================== Remote Plugin Marketplace ====================

export interface MarketplaceRepository {
  id: string
  name: string
  url: string
  enabled: boolean
  public_keys?: string[]
}

export interface MarketplaceCatalogPlugin {
  id: string
  name: string
  version: string
  description: string
  author?: string
  runtime: 'wasm' | 'http' | string
  kinds: string[]
  permissions: string[]
  download_url: string
  sha256: string
  homepage?: string
  min_ambra_version?: string
  repository_id?: string
  repository_name?: string
  installed: boolean
  installed_version?: string
  update_available: boolean
}

export interface MarketplaceCatalogResponse {
  plugins: MarketplaceCatalogPlugin[]
  repositories: MarketplaceRepository[]
  errors?: string[]
}

// ==================== DLNA PlayTo Casting ====================

export interface CastDevice {
  id: string
  name: string
  manufacturer?: string
  model?: string
  host: string
  description_url: string
  av_transport_url: string
  rendering_control_url?: string
  manual?: boolean
  last_seen: number
}

export interface CastPlaybackStatus {
  device_id: string
  state: 'PLAYING' | 'PAUSED_PLAYBACK' | 'STOPPED' | 'TRANSITIONING' | 'UNKNOWN' | string
  position_seconds: number
  duration_seconds: number
  current_uri?: string
}

// ==================== Books / Comics / PDF Reader ====================

export interface BookChapterInfo {
  index: number
  title: string
  href?: string
}

export interface BookProgress {
  location: string
  page_index: number
  percent: number
  updated_at?: number
}

export interface BookManifest {
  id: string
  title: string
  author?: string
  overview?: string
  format: 'epub' | 'cbz' | 'pdf'
  page_count: number
  chapters: BookChapterInfo[]
  progress?: BookProgress
}

export interface BookEpubPageResponse {
  index: number
  title: string
  html: string
}

// ==================== TMDB Episode Groups ====================

export interface TmdbEpisodeGroup {
  id: string
  name: string
  description?: string
  type: number
  type_name: string
  episode_count: number
  group_count: number
  network?: string
}

export interface SeriesEpisodeGroupsResponse {
  tmdb_id: string
  current_group_id: string
  groups: TmdbEpisodeGroup[]
}

export interface SetSeriesEpisodeGroupResponse {
  series_id: string
  group_id: string
  refreshed_count: number
  total_count?: number
  async?: boolean
  timed_out?: boolean
}


