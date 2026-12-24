import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  api,
  ApiError,
  buildEmbyAuthHeader,
  clearAuth,
  embyFetch,
  getBackdropUrl,
  getBifUrl,
  getBookFileUrl,
  getBookPageImageUrl,
  getChapterImageUrl,
  getDeviceId,
  getImageUrl,
  getStoredAuth,
  isSameOriginUrl,
  resolveApiUrl,
  saveAuth,
} from '../client'
import { DEMO_AUTH_STORAGE_KEY, setDemoModeOverride } from '../../demo/demoMode'

function mockJsonResponse(data: unknown, status = 200, contentType = 'application/json') {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: new Headers({ 'content-type': contentType }),
    json: async () => data,
    text: async () => (typeof data === 'string' ? data : JSON.stringify(data)),
  } as Response
}

const TEST_AUTH = {
  accessToken: 'secret-token-123',
  userId: 'user-admin-1',
  serverId: 'srv-001',
  userName: 'admin',
  isAdmin: true,
  deviceId: 'dev-001',
}

describe('api/client - 凭证管理、请求头注入与 401 处理', () => {
  beforeEach(() => {
    localStorage.clear()
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('持久化 DeviceId 与 AuthSession，并生成标准 X-Emby-Authorization 头', () => {
    const devId = getDeviceId()
    expect(devId).toMatch(/^ambra-web-/)
    expect(getDeviceId()).toBe(devId)

    expect(getStoredAuth()).toBeNull()
    saveAuth(TEST_AUTH)
    expect(getStoredAuth()).toEqual(TEST_AUTH)

    const authHeader = buildEmbyAuthHeader(TEST_AUTH.accessToken)
    expect(authHeader).toContain('MediaBrowser ')
    expect(authHeader).toContain('Client="Ambra Web"')
    expect(authHeader).toContain(`DeviceId="${devId}"`)
    expect(authHeader).toContain(`Token="${TEST_AUTH.accessToken}"`)

    clearAuth()
    expect(getStoredAuth()).toBeNull()
  })

  it('embyFetch 注入标准 HTTP Authorization 头，不再发送自定义 X-Emby-Token 或 X-Emby-Authorization', async () => {
    saveAuth(TEST_AUTH)
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockResolvedValueOnce(mockJsonResponse({ ServerName: 'Ambra NAS' }))

    const res = await embyFetch<{ ServerName: string }>('/emby/System/Info')
    expect(res.ServerName).toBe('Ambra NAS')

    expect(fetchSpy).toHaveBeenCalledTimes(1)
    const [url, init] = fetchSpy.mock.calls[0]
    expect(url).toBe('/emby/System/Info')
    const headers = init?.headers as Headers
    expect(headers.get('Authorization')).toContain('MediaBrowser ')
    expect(headers.get('Authorization')).toContain(`Token="${TEST_AUTH.accessToken}"`)
    expect(headers.get('X-Emby-Token')).toBeNull()
    expect(headers.get('X-Emby-Authorization')).toBeNull()
    expect(headers.get('Accept')).toBe('application/json')
  })

  it('未登录访问受保护接口直接抛出 ApiError(401) 且不发送网络请求', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch')
    await expect(api.getSystemInfo()).rejects.toMatchObject({
      status: 401,
    })
    expect(fetchSpy).not.toHaveBeenCalled()
  })

  it('服务端返回 401 时清空本地登录态并派发 ambra:unauthorized 事件', async () => {
    saveAuth(TEST_AUTH)
    const onUnauthorized = vi.fn()
    window.addEventListener('ambra:unauthorized', onUnauthorized)

    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(mockJsonResponse('Unauthorized', 401))

    await expect(api.getUser(TEST_AUTH.userId)).rejects.toBeInstanceOf(ApiError)
    expect(getStoredAuth()).toBeNull()
    expect(onUnauthorized).toHaveBeenCalledTimes(1)

    window.removeEventListener('ambra:unauthorized', onUnauthorized)
  })

  it('resolveApiUrl / getImageUrl / getBackdropUrl 仅同源拼接 api_key，普通图片不暴露 api_key', () => {
    saveAuth(TEST_AUTH)
    expect(isSameOriginUrl('/emby/Videos/1/stream.mp4')).toBe(true)
    expect(isSameOriginUrl(`${window.location.origin}/emby/Videos/1/stream.mp4`)).toBe(true)
    expect(isSameOriginUrl('https://cdn.external.example/video.m3u8')).toBe(false)
    expect(isSameOriginUrl('//cdn.external.example/video.m3u8')).toBe(false)
    expect(isSameOriginUrl('')).toBe(false)

    expect(resolveApiUrl('/emby/Videos/1/stream.mp4')).toBe(
      '/emby/Videos/1/stream.mp4?api_key=secret-token-123',
    )
    expect(resolveApiUrl('/emby/Videos/1/stream.mp4?Static=true')).toBe(
      '/emby/Videos/1/stream.mp4?Static=true&api_key=secret-token-123',
    )
    expect(resolveApiUrl('https://cdn.external.example/live/ch1.m3u8')).toBe(
      'https://cdn.external.example/live/ch1.m3u8',
    )
    expect(resolveApiUrl('https://cdn.external.example/live/ch1.m3u8')).not.toContain('api_key')

    const imgUrl = getImageUrl('item-1', 'Primary', { maxWidth: 400, tag: 't1' })
    expect(imgUrl).toContain('/emby/Items/item-1/Images/Primary?')
    expect(imgUrl).not.toContain('api_key')
    expect(getImageUrl('item-1', 'ClearLogo')).toContain('/emby/Items/item-1/Images/ClearLogo?')

    const backdropUrl = getBackdropUrl({
      Id: 'm1',
      Name: 'Movie',
      Type: 'Movie',
      BackdropImageTags: ['bg-tag'],
    })
    expect(backdropUrl).toContain('/emby/Items/m1/Images/Backdrop?')
    expect(backdropUrl).not.toContain('api_key')
  })

  it('setupAdmin 在已有登录态时自动附带认证头，Demo 模式使用独立会话存储不覆写真实会话', async () => {
    saveAuth(TEST_AUTH)
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockResolvedValueOnce(
        mockJsonResponse({
          AccessToken: 'setup-tok',
          ServerId: 'srv-1',
          User: { Id: 'u-admin', Name: 'admin', ServerId: 'srv-1' },
        }),
      )

    await api.setupAdmin({ username: 'admin', password: 'StrongPass123!' })
    const [, init] = fetchSpy.mock.calls[0]
    const headers = init?.headers as Headers
    expect(headers.get('Authorization')).toContain(`Token="${TEST_AUTH.accessToken}"`)
    expect(headers.get('X-Emby-Token')).toBeNull()
    expect(headers.get('X-Emby-Authorization')).toBeNull()

    // Demo 模式切换后写入独立存储键，不影响真实会话
    setDemoModeOverride(true)
    expect(getStoredAuth()).toBeNull()
    saveAuth({ ...TEST_AUTH, accessToken: 'demo-only-token', userId: 'demo-user' })
    expect(localStorage.getItem(DEMO_AUTH_STORAGE_KEY)).toContain('demo-only-token')

    setDemoModeOverride(false)
    expect(getStoredAuth()?.accessToken).toBe(TEST_AUTH.accessToken)
    setDemoModeOverride(null)
  })
})

describe('api/client - 核心媒体与 PlaybackInfo 零转码策略', () => {
  beforeEach(() => {
    localStorage.clear()
    saveAuth(TEST_AUTH)
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('authenticateByName 无需登录态即可提交用户名密码', async () => {
    clearAuth()
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      mockJsonResponse({
        AccessToken: 'new-tok',
        ServerId: 'srv-1',
        User: { Id: 'u1', Name: 'alice', ServerId: 'srv-1' },
      }),
    )

    const result = await api.authenticateByName('alice', 'pass123')
    expect(result.AccessToken).toBe('new-tok')
    const [url, init] = fetchSpy.mock.calls[0]
    expect(url).toBe('/emby/Users/AuthenticateByName')
    expect(init?.method).toBe('POST')
    expect(JSON.parse(String(init?.body))).toEqual({ Username: 'alice', Pw: 'pass123' })
  })

  it('getPlaybackInfo 显式声明 ass / ssa / pgssub / pgs / sup / vtt / srt 为 External 零转码', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      mockJsonResponse({ MediaSources: [], PlaySessionId: 'ps-1' }),
    )

    await api.getPlaybackInfo('movie-42', TEST_AUTH.userId, {
      mediaSourceId: 'ms-1',
      audioStreamIndex: 1,
      subtitleStreamIndex: 2,
    })

    expect(fetchSpy).toHaveBeenCalledTimes(1)
    const [url, init] = fetchSpy.mock.calls[0]
    expect(url).toBe(`/emby/Items/movie-42/PlaybackInfo?UserId=${TEST_AUTH.userId}`)
    expect(init?.method).toBe('POST')

    const body = JSON.parse(String(init?.body))
    const subtitleProfiles: Array<{ Format: string; Method: string }> =
      body.DeviceProfile.SubtitleProfiles

    const externalFormats = ['ass', 'ssa', 'pgssub', 'pgs', 'sup', 'vtt', 'webvtt', 'srt', 'subrip']
    for (const fmt of externalFormats) {
      expect(subtitleProfiles).toContainEqual({ Format: fmt, Method: 'External' })
    }
  })

  it('媒体库与用户视图相关接口调用路径与方法正确', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockImplementation(async () => mockJsonResponse({ Items: [], TotalRecordCount: 0 }))

    await api.getUserViews('u1')
    await api.getResumeItems('u1', 6)
    await api.getLatestItems('u1', 'lib-1', 10)
    await api.getItems('u1', { parentId: 'lib-1', searchTerm: '星际', limit: 20 })
    await api.toggleFavorite('u1', 'item-9', false)
    await api.togglePlayed('u1', 'item-9', true)
    await api.refreshLibrary('lib-1')

    const calls = fetchSpy.mock.calls.map(([u, init]) => [u, init?.method || 'GET'])
    expect(calls[0]).toEqual(['/emby/Users/u1/Views', 'GET'])
    expect(calls[1][0]).toContain('/emby/Users/u1/Items/Resume?')
    expect(calls[2][0]).toContain('/emby/Users/u1/Items/Latest?')
    expect(calls[3][0]).toContain('/emby/Users/u1/Items?')
    expect(calls[4]).toEqual(['/emby/Users/u1/FavoriteItems/item-9', 'POST'])
    expect(calls[5]).toEqual(['/emby/Users/u1/PlayedItems/item-9', 'DELETE'])
    expect(calls[6]).toEqual(['/emby/Library/Refresh?ParentId=lib-1', 'POST'])
  })
})

describe('api/client - 管理控制台全部 API 方法', () => {
  beforeEach(() => {
    localStorage.clear()
    saveAuth(TEST_AUTH)
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('覆盖系统信息、用户管理、会话日志、媒体库目录、设备密钥、插件与计划任务全部端点', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockImplementation(async (input) => {
        const url = String(input)
        if (url.startsWith('/emby/System/Logs/server.log')) {
          return mockJsonResponse('[INFO] Ambra started', 200, 'text/plain')
        }
        return mockJsonResponse({}, 200)
      })

    await api.getSystemInfo()
    await api.getUser('u1')
    await api.getUsers()
    await api.createUser({ Name: 'bob', Password: 'pwd', IsAdministrator: false })
    await api.deleteUser('u2')
    await api.updateUserPassword('u2', { NewPw: 'newpwd' })
    await api.updateUserPolicy('u2', { IsAdministrator: true })
    await api.getSessions()
    await api.getActivityLogs(0, 25)
    await api.getVirtualFolders()
    await api.createVirtualFolder({ Name: '电影', CollectionType: 'movies', Paths: ['/media/movies'] })
    await api.deleteVirtualFolder({ name: '电影', id: 'vf-1' })
    await api.getDrives()
    await api.getDirectoryContents('/media', true, false)
    await api.getDevices()
    await api.deleteDevice('dev-9')
    await api.getApiKeys()
    await api.createApiKey('Infuse')
    await api.deleteApiKey('key-abc')
    await api.getPlugins()
    await api.getPluginConfiguration('tmdb')
    await api.updatePluginConfiguration('tmdb', { ApiKey: 'xyz' })
    await api.getScheduledTasks()
    await api.runScheduledTask('task-scan')
    await api.getServerLogs()
    const logText = await api.getServerLogContent('server.log')
    expect(logText).toBe('[INFO] Ambra started')

    const endpoints = fetchSpy.mock.calls.map(([u, init]) => `${init?.method || 'GET'} ${u}`)
    expect(endpoints).toEqual([
      'GET /emby/System/Info',
      'GET /emby/Users/u1',
      'GET /emby/Users',
      'POST /emby/Users/New',
      'DELETE /emby/Users/u2',
      'POST /emby/Users/u2/Password',
      'POST /emby/Users/u2/Policy',
      'GET /emby/Sessions',
      'GET /emby/System/ActivityLog/Entries?StartIndex=0&Limit=25',
      'GET /emby/Library/VirtualFolders',
      'POST /emby/Library/VirtualFolders?name=%E7%94%B5%E5%BD%B1&collectionType=movies&refreshLibrary=true',
      'DELETE /emby/Library/VirtualFolders?name=%E7%94%B5%E5%BD%B1&id=vf-1',
      'GET /emby/Environment/Drives',
      'GET /emby/Environment/DirectoryContents?path=%2Fmedia&includeDirectories=true&includeFiles=false',
      'GET /emby/Devices',
      'DELETE /emby/Devices?id=dev-9',
      'GET /emby/Auth/Keys',
      'POST /emby/Auth/Keys?app=Infuse',
      'DELETE /emby/Auth/Keys/key-abc',
      'GET /emby/Plugins',
      'GET /emby/Plugins/tmdb/Configuration',
      'POST /emby/Plugins/tmdb/Configuration',
      'GET /emby/ScheduledTasks',
      'POST /emby/ScheduledTasks/Running/task-scan',
      'GET /emby/System/Logs/Query',
      'GET /emby/System/Logs/server.log',
    ])
  })

  it('覆盖元数据编辑、图片管理、远端识别、多版本拆分合并与榜单管理全部端点', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockImplementation(async () => mockJsonResponse({}, 200))

    await api.updateItemMetadata('item-1', { Name: '测试影片' })
    await api.refreshItemMetadata('item-1', true)
    await api.deleteItem('item-1')
    await api.splitItemVersions('item-1')
    await api.mergeItemVersions(['item-1', 'item-2'])
    await api.remoteSearch('Movie', { Name: '盗梦空间', Year: 2010 })
    await api.applyRemoteSearch('item-1', { Name: '盗梦空间' }, true)
    await api.getItemImages('item-1')
    await api.getRemoteImages('item-1', 'Primary')
    await api.downloadRemoteImage('item-1', 'Primary', 'https://img.test/a.jpg')
    await api.uploadItemImage('item-1', 'Primary', 'data:image/png;base64,AAAA', 'image/png')
    await api.setItemImageByUrl('item-1', 'Backdrop', 'https://img.test/b.jpg')
    await api.deleteItemImage('item-1', 'Primary', 0)
    await api.getRankings()
    await api.refreshRankings()

    const endpoints = fetchSpy.mock.calls.map(([u, init]) => `${init?.method || 'GET'} ${u}`)
    expect(endpoints).toEqual([
      'POST /emby/Items/item-1',
      'POST /emby/Items/item-1/Refresh?Recursive=true&MetadataRefreshMode=FullRefresh&ImageRefreshMode=Default&ReplaceAllMetadata=true&ReplaceAllImages=false',
      'DELETE /emby/Items/item-1',
      'DELETE /emby/Videos/item-1/AlternateSources',
      'POST /emby/Videos/MergeVersions?Ids=item-1%2Citem-2',
      'POST /emby/Items/RemoteSearch/Movie',
      'POST /emby/Items/RemoteSearch/Apply/item-1?ReplaceAllImages=true',
      'GET /emby/Items/item-1/Images',
      'GET /emby/Items/item-1/RemoteImages?Type=Primary',
      'POST /emby/Items/item-1/RemoteImages/Download?Type=Primary&ImageUrl=https%3A%2F%2Fimg.test%2Fa.jpg',
      'POST /emby/Items/item-1/Images/Primary',
      'POST /emby/Items/item-1/Images/Backdrop/0/Url',
      'DELETE /emby/Items/item-1/Images/Primary/0',
      'GET /emby/System/Rankings',
      'POST /emby/System/Rankings/Refresh',
    ])
  })

  it('getServerLogs 兼容 { Items, TotalRecordCount } 分页对象与裸数组两种响应格式', async () => {
    const sampleLogs = [
      {
        Name: 'ambra-2026-11-24.log',
        Size: 4096,
        DateCreated: '2026-11-24T08:00:00Z',
        DateModified: '2026-11-24T09:00:00Z',
      },
    ]

    vi.spyOn(globalThis, 'fetch')
      .mockResolvedValueOnce(
        mockJsonResponse({ Items: sampleLogs, TotalRecordCount: sampleLogs.length }),
      )
      .mockResolvedValueOnce(mockJsonResponse(sampleLogs))
      .mockResolvedValueOnce(mockJsonResponse({}))

    await expect(api.getServerLogs()).resolves.toEqual(sampleLogs)
    await expect(api.getServerLogs()).resolves.toEqual(sampleLogs)
    await expect(api.getServerLogs()).resolves.toEqual([])
  })

  it('覆盖 Filters2、在线字幕搜索下载、SeriesTimers、ChannelMappings 与歌单 EntryIds 精确移除接口', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url.startsWith('/emby/LiveTv/ChannelMappingOptions')) {
        return mockJsonResponse({
          TunerChannels: [{ Id: 'ch-1', Name: 'CCTV-1' }],
          ProviderChannels: [{ Id: 'epg-1', Name: 'CCTV1 综合' }],
          Mappings: [{ Name: 'ch-1', Value: 'epg-1' }],
          ProviderName: 'xmltv-1',
        })
      }
      return mockJsonResponse({}, 200)
    })

    await api.getItemFilters2({ userId: 'u1', parentId: 'lib-1', includeItemTypes: 'Movie' })
    await api.searchRemoteSubtitles('movie-1', 'chi')
    await api.downloadRemoteSubtitle('movie-1', 'sub-abc')
    await api.getSeriesTimers()
    await api.createSeriesTimer({ Name: '新闻联播', ChannelId: 'ch-1', RecordNewOnly: true })
    await api.deleteSeriesTimer('st-1')
    const mappingRes = await api.getChannelMappings('prov-1')
    expect(mappingRes.Mappings[0]).toMatchObject({
      TunerChannelId: 'ch-1',
      ProviderChannelId: 'epg-1',
    })
    await api.setChannelMapping({
      ProviderId: 'prov-1',
      TunerChannelId: 'ch-1',
      ProviderChannelId: 'epg-1',
    })
    await api.removePlaylistItems('pl-1', ['entry-dup-2'], { isPlaylistItemId: true })

    const endpoints = fetchSpy.mock.calls.map(([u, init]) => `${init?.method || 'GET'} ${u}`)
    expect(endpoints).toEqual([
      'GET /emby/Items/Filters2?UserId=u1&ParentId=lib-1&IncludeItemTypes=Movie',
      'GET /emby/Items/movie-1/RemoteSearch/Subtitles/chi',
      'POST /emby/Items/movie-1/RemoteSearch/Subtitles/sub-abc',
      'GET /emby/LiveTv/SeriesTimers',
      'POST /emby/LiveTv/SeriesTimers',
      'DELETE /emby/LiveTv/SeriesTimers/st-1',
      'GET /emby/LiveTv/ChannelMappingOptions?providerId=prov-1',
      'POST /emby/LiveTv/ChannelMappings',
      'DELETE /emby/Playlists/pl-1/Items?EntryIds=entry-dup-2',
    ])
  })

  it('[C-01, M-18, L-11 & 3.2-5] getItemDeleteInfo、getChapterImageUrl/getBifUrl 避免冗余 api_key 泄露、resolveApiUrl 正确保留 #fragment 顺序与 getLiveTvPrograms 时间窗参数', async () => {
    saveAuth(TEST_AUTH)
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url.endsWith('/DeleteInfo')) {
        return mockJsonResponse({ Paths: ['/media/movies/dune.mkv', '/media/movies/dune.nfo'] })
      }
      return mockJsonResponse({ Items: [], TotalRecordCount: 0 })
    })

    // C-01: getItemDeleteInfo
    const delInfo = await api.getItemDeleteInfo('item-dune-2')
    expect(delInfo.Paths).toEqual(['/media/movies/dune.mkv', '/media/movies/dune.nfo'])
    expect(fetchSpy).toHaveBeenCalledWith(
      '/emby/Items/item-dune-2/DeleteInfo',
      expect.any(Object),
    )

    // M-18: getChapterImageUrl 生成公开可缓存 URL，不携带 api_key
    const chapterUrl = getChapterImageUrl('item-dune-2', 3, 'etag-ch3', 480)
    expect(chapterUrl).toBe('/emby/Items/item-dune-2/Images/Chapter/3?maxWidth=480&quality=85&tag=etag-ch3')
    expect(chapterUrl).not.toContain('api_key=')

    // M-18: getBifUrl 默认通过 Authorization 头鉴权，不在 URL 中冗余追加 api_key（显式 includeTokenQuery 时才追加）
    const bifClean = getBifUrl('item-dune-2', 320, 'ms-1')
    expect(bifClean).toBe('/emby/Videos/item-dune-2/index.bif?Width=320&MediaSourceId=ms-1')
    expect(bifClean).not.toContain('api_key=')
    const bifWithQuery = api.getBifUrl('item-dune-2', 320, 'ms-1', { includeTokenQuery: true })
    expect(bifWithQuery).toContain('api_key=secret-token-123')

    // L-11: resolveApiUrl 必须在 #fragment 之前插入 api_key，避免破坏 query 与锚点
    expect(resolveApiUrl('/emby/Videos/1/stream?Static=true#t=120')).toBe(
      '/emby/Videos/1/stream?Static=true&api_key=secret-token-123#t=120',
    )
    expect(resolveApiUrl('/emby/Videos/1/stream#t=45')).toBe(
      '/emby/Videos/1/stream?api_key=secret-token-123#t=45',
    )
    expect(
      resolveApiUrl('/emby/Videos/1/stream?api_key=already-set#t=45'),
    ).toBe('/emby/Videos/1/stream?api_key=already-set#t=45')

    // 3.2-5: getLiveTvPrograms 支持 minEndDate / maxStartDate 与大 Limit
    await api.getLiveTvPrograms(['ch-1', 'ch-2'], 2000, {
      minEndDate: '2026-11-27T00:00:00.000Z',
      maxStartDate: '2026-11-28T00:00:00.000Z',
    })
    const lastUrl = String(fetchSpy.mock.calls[fetchSpy.mock.calls.length - 1]?.[0])
    expect(lastUrl).toContain('/emby/LiveTv/Programs?')
    expect(lastUrl).toContain('Limit=2000')
    expect(lastUrl).toContain('ChannelIds=ch-1%2Cch-2')
    expect(lastUrl).toContain('MinEndDate=2026-11-27T00%3A00%3A00.000Z')
    expect(lastUrl).toContain('MaxStartDate=2026-11-28T00%3A00%3A00.000Z')
  })

  it('stopActiveEncodings 仅拼接非空参数，且 reportStopped 显式 accessToken 覆写不会在 401 时清空当前新账号会话', async () => {
    saveAuth(TEST_AUTH)
    const onUnauthorized = vi.fn()
    window.addEventListener('ambra:unauthorized', onUnauthorized)

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url === '/emby/Sessions/Playing/Stopped') {
        return mockJsonResponse('Expired previous token', 401)
      }
      return {
        ok: true,
        status: 204,
        headers: new Headers(),
        json: async () => undefined,
        text: async () => '',
      } as Response
    })

    try {
      await api.stopActiveEncodings({ deviceId: 'dev-001', playSessionId: 'ps-hls-1' })
      await api.stopActiveEncodings({ deviceId: 'dev-001' })
      await api.stopActiveEncodings({})

      expect(fetchSpy.mock.calls.slice(0, 3).map(([u, init]) => `${init?.method} ${u}`)).toEqual([
        'DELETE /emby/Videos/ActiveEncodings?DeviceId=dev-001&PlaySessionId=ps-hls-1',
        'DELETE /emby/Videos/ActiveEncodings?DeviceId=dev-001',
        'DELETE /emby/Videos/ActiveEncodings',
      ])

      await api.reportPlaybackStopped(
        { ItemId: 'm-prev', PlaySessionId: 'ps-prev', PositionTicks: 100_000_000 },
        { accessToken: 'old-user-a-token' },
      )

      const stopCall = fetchSpy.mock.calls[3]
      const stopHeaders = stopCall?.[1]?.headers as Headers
      expect(stopHeaders.get('Authorization')).toContain('Token="old-user-a-token"')
      expect(getStoredAuth()?.accessToken).toBe(TEST_AUTH.accessToken)
      expect(onUnauthorized).not.toHaveBeenCalled()
    } finally {
      window.removeEventListener('ambra:unauthorized', onUnauthorized)
    }
  })

  it('Requests / Discover / Cast / Books 接口均携带 /emby/ 前缀，getBookFileUrl 支持 download=1，且 >50 频道 EPG 自动使用 POST', async () => {
    saveAuth(TEST_AUTH)
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockImplementation(async () => mockJsonResponse({ Items: [], TotalRecordCount: 0, devices: [] }))

    await api.getMediaRequests({ status: 'pending', mine: true })
    await api.createMediaRequest({ media_type: 'movie', title: 'Dune' })
    await api.deleteMediaRequest('req-1')
    await api.approveMediaRequest('req-1')
    await api.declineMediaRequest('req-1', 'duplicate')
    await api.markMediaRequestAvailable('req-1', 'item-1')
    await api.syncAvailableMediaRequests()
    await api.testArrConnection('radarr')
    await api.discoverMedia({ source: 'tmdb', q: 'dune', media_type: 'movie' })
    await api.getCastDevices()
    await api.discoverCastDevices()
    await api.addManualCastDevice('http://192.168.1.50:49152/desc.xml')
    await api.deleteCastDevice('dev-1')
    await api.castPlayItem('dev-1', 'item-1', 0)
    await api.castControl({ device_id: 'dev-1', command: 'pause' })
    await api.getCastDeviceStatus('dev-1')
    await api.getBookManifest('book-1')
    await api.getBookEpubPage('book-1', 0)
    await api.saveBookProgress('book-1', { location: 'ch0', page_index: 0, percent: 0 })

    const endpoints = fetchSpy.mock.calls.map(([u, init]) => `${init?.method || 'GET'} ${u}`)
    expect(endpoints).toEqual([
      'GET /emby/Requests?status=pending&mine=true',
      'POST /emby/Requests',
      'DELETE /emby/Requests/req-1',
      'POST /emby/Requests/req-1/Approve',
      'POST /emby/Requests/req-1/Decline',
      'POST /emby/Requests/req-1/Available',
      'POST /emby/Requests/SyncAvailable',
      'POST /emby/Requests/Arr/Test',
      'GET /emby/Discover?source=tmdb&q=dune&media_type=movie',
      'GET /emby/Cast/Devices',
      'POST /emby/Cast/Discover',
      'POST /emby/Cast/Devices/Manual',
      'DELETE /emby/Cast/Devices/dev-1',
      'POST /emby/Cast/Play',
      'POST /emby/Cast/Control',
      'GET /emby/Cast/Devices/dev-1/Status',
      'GET /emby/Books/book-1/Manifest',
      'GET /emby/Books/book-1/Page/0',
      'POST /emby/Books/book-1/Progress',
    ])

    expect(getBookPageImageUrl('book-1', 3)).toBe(
      '/emby/Books/book-1/Page/3?api_key=secret-token-123',
    )
    expect(getBookFileUrl('book-1')).toBe('/emby/Books/book-1/File?api_key=secret-token-123')
    expect(getBookFileUrl('book-1', { download: true })).toBe(
      '/emby/Books/book-1/File?download=1&api_key=secret-token-123',
    )

    // >50 个频道时切换为 POST /emby/LiveTv/Programs，避免 HTTP 414
    fetchSpy.mockClear()
    const manyChannels = Array.from({ length: 55 }, (_, i) => `ch-${i + 1}`)
    await api.getLiveTvPrograms(manyChannels, 2000, {
      minEndDate: '2026-11-27T00:00:00.000Z',
      maxStartDate: '2026-11-28T00:00:00.000Z',
    })
    expect(fetchSpy).toHaveBeenCalledTimes(1)
    const [postUrl, postInit] = fetchSpy.mock.calls[0]
    expect(postUrl).toBe('/emby/LiveTv/Programs')
    expect(postInit?.method).toBe('POST')
    expect(JSON.parse(String(postInit?.body))).toEqual({
      ChannelIds: manyChannels,
      Limit: 2000,
      MinEndDate: '2026-11-27T00:00:00.000Z',
      MaxStartDate: '2026-11-28T00:00:00.000Z',
    })
  })

  it('uses /emby/BackupRestore/Backups/{Name}/Download for getBackupDownloadUrl and downloadBackup', async () => {
    saveAuth({
      accessToken: 'tok-backup',
      userId: 'u-admin',
      serverId: 'srv-1',
      userName: 'admin',
      isAdmin: true,
      deviceId: 'dev-1',
    })

    expect(api.getBackupDownloadUrl('ambra-backup 2026.zip')).toBe(
      '/emby/BackupRestore/Backups/ambra-backup%202026.zip/Download',
    )

    const expectedBlob = new Blob(['zip-bytes'], { type: 'application/zip' })
    const fetchMock = vi.fn().mockResolvedValue({
      ok: true,
      status: 200,
      blob: async () => expectedBlob,
    })
    vi.stubGlobal('fetch', fetchMock)

    const blob = await api.downloadBackup('ambra-backup-2026.zip')
    expect(blob).toBe(expectedBlob)
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(fetchMock.mock.calls[0][0]).toBe(
      '/emby/BackupRestore/Backups/ambra-backup-2026.zip/Download',
    )
  })
})
