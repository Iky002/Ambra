import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  api,
  clearAuth,
  embyFetch,
  getFallbackImageUrl,
  getImageUrl,
  getUserImageUrl,
  resolveApiUrl,
  saveAuth,
} from '../../api/client'
import { isDemoMode, setDemoModeOverride } from '../demoMode'
import { canDemoUserAccessItem, resetDemoStore } from '../mockServer'

describe('Demo Mock 引擎 - Serverless 完整闭环测试', () => {
  beforeEach(() => {
    localStorage.clear()
    sessionStorage.clear()
    resetDemoStore()
    setDemoModeOverride(true)
  })

  afterEach(() => {
    setDemoModeOverride(null)
    localStorage.clear()
    sessionStorage.clear()
    vi.restoreAllMocks()
  })

  async function loginAsDemo(username: 'admin' | 'guest' = 'admin') {
    const res = await api.authenticateByName(username, '')
    saveAuth({
      accessToken: res.AccessToken,
      userId: res.User.Id,
      serverId: res.ServerId,
      userName: res.User.Name,
      isAdmin: Boolean(res.User.Policy?.IsAdministrator),
      deviceId: 'test-dev',
    })
    return res
  }

  it('Demo 模式触发逻辑与 TMDB 官方海报/剧照及离线 SVG 回退生成器正常生效，不发真实网络请求', async () => {
    expect(isDemoMode()).toBe(true)
    const fetchSpy = vi.spyOn(globalThis, 'fetch')

    const pub = await api.getPublicSystemInfo()
    expect(pub.ServerName).toContain('Ambra Serverless Demo')

    // 电影/剧集/季/集返回真实 TMDB 官方图片 URL
    const poster = getImageUrl('item-wandering-earth-2', 'Primary')
    const backdrop = getImageUrl('item-wandering-earth-2', 'Backdrop')
    const seasonPoster = getImageUrl('season-tb-1', 'Primary')
    const epThumb = getImageUrl('ep-tb-s1e1', 'Primary')
    expect(poster.startsWith('https://image.tmdb.org/t/p/w500/')).toBe(true)
    expect(backdrop.startsWith('https://image.tmdb.org/t/p/w1280/')).toBe(true)
    expect(seasonPoster.startsWith('https://image.tmdb.org/t/p/w500/')).toBe(true)
    expect(epThumb.startsWith('https://image.tmdb.org/t/p/w1280/')).toBe(true)

    // 离线回退图片返回 SVG Data URL，断网环境优雅降级
    const fallbackPoster = getFallbackImageUrl('item-wandering-earth-2', 'Primary')
    const fallbackBackdrop = getFallbackImageUrl('item-wandering-earth-2', 'Backdrop')
    expect(fallbackPoster?.startsWith('data:image/svg+xml;charset=utf-8,')).toBe(true)
    expect(fallbackBackdrop?.startsWith('data:image/svg+xml;charset=utf-8,')).toBe(true)

    // 媒体库封面与用户头像继续使用精致本地 SVG
    const libThumb = getImageUrl('lib-movies', 'Primary')
    const avatar = getUserImageUrl('user-demo-admin')
    expect(libThumb.startsWith('data:image/svg+xml;charset=utf-8,')).toBe(true)
    expect(avatar.startsWith('data:image/svg+xml;charset=utf-8,')).toBe(true)

    // 演职员头像使用真实 TMDB w185 URL，并提供离线 SVG 回退
    const actorAvatar = getImageUrl('p-tim-robbins', 'Primary')
    const actorFallback = getFallbackImageUrl('p-tim-robbins', 'Primary')
    expect(actorAvatar.startsWith('https://image.tmdb.org/t/p/w185/')).toBe(true)
    expect(actorFallback?.startsWith('data:image/svg+xml;charset=utf-8,')).toBe(true)

    // data: URL 不应被 resolveApiUrl 篡改
    expect(resolveApiUrl(libThumb)).toBe(libThumb)
    expect(fetchSpy).not.toHaveBeenCalled()
  })

  it('扩充经典 Top 250 与实时热门作品（总计 20 部影片/剧集）并支持 GET /Tags 与 Tags 筛选', async () => {
    const authRes = await loginAsDemo('admin')
    const uid = authRes.User.Id

    const allTitles = await api.getItems(uid, {
      includeItemTypes: 'Movie,Series',
      limit: 50,
    })
    expect(allTitles.TotalRecordCount).toBe(20)

    const names = allTitles.Items.map((i) => i.Name)
    expect(names).toEqual(
      expect.arrayContaining([
        '肖申克的救赎',
        '教父',
        '蝙蝠侠：黑暗骑士',
        '霸王别姬',
        '阿甘正传',
        '周处除三害',
        '头脑特工队 2',
        '机器人之梦',
        '幕府将军',
        '繁花',
        '漫长的季节',
      ]),
    )

    // GET /emby/Tags 返回榜单标签
    const tagsRes = await api.getTags({ userId: uid })
    const tagNames = tagsRes.Items.map((t) => t.Name)
    expect(tagNames).toContain('豆瓣Top250')
    expect(tagNames).toContain('IMDb Top250')
    expect(tagNames).toContain('TMDB热门')
    expect(tagNames).toContain('豆瓣热门电影')
    expect(tagNames).toContain('豆瓣热门剧集')

    // 验证 StartIndex & Limit 服务端分页准确生效
    const page1 = await api.getItems(uid, {
      includeItemTypes: 'Movie,Series',
      sortBy: 'DateCreated',
      sortOrder: 'Descending',
      startIndex: 0,
      limit: 8,
    })
    const page2 = await api.getItems(uid, {
      includeItemTypes: 'Movie,Series',
      sortBy: 'DateCreated',
      sortOrder: 'Descending',
      startIndex: 8,
      limit: 8,
    })
    expect(page1.TotalRecordCount).toBe(20)
    expect(page1.Items).toHaveLength(8)
    expect(page2.TotalRecordCount).toBe(20)
    expect(page2.Items).toHaveLength(8)
    expect(page1.Items[0].Id).not.toBe(page2.Items[0].Id)

    // GET /Items?Tags=豆瓣Top250 与 IMDb Top250 筛选生效
    const doubanItems = await api.getItems(uid, {
      includeItemTypes: 'Movie',
      tags: '豆瓣Top250',
    })
    expect(doubanItems.TotalRecordCount).toBeGreaterThanOrEqual(9)
    expect(doubanItems.Items.some((i) => i.Name === '霸王别姬')).toBe(true)
    expect(doubanItems.Items.some((i) => i.Name === '肖申克的救赎')).toBe(true)

    const imdbItems = await api.getItems(uid, {
      includeItemTypes: 'Movie',
      tags: 'IMDb Top250',
    })
    expect(imdbItems.TotalRecordCount).toBeGreaterThanOrEqual(9)
    expect(imdbItems.Items.some((i) => i.Name === '教父')).toBe(true)
    expect(imdbItems.Items.some((i) => i.Name === '霸王别姬')).toBe(false)
  })

  it('登录（admin/guest）、首页媒体库视图、继续观看与最新添加数据完整', async () => {
    const authRes = await loginAsDemo('admin')
    expect(authRes.User.Name).toBe('admin')
    expect(authRes.User.Policy?.IsAdministrator).toBe(true)

    const views = await api.getUserViews(authRes.User.Id)
    expect(views.Items.length).toBe(5)
    expect(views.Items.map((v) => v.Name)).toEqual(['电影', '剧集', '4K 精选', '无损音乐', '家庭相册'])

    const resume = await api.getResumeItems(authRes.User.Id, 12)
    expect(resume.Items.length).toBeGreaterThanOrEqual(2)
    expect(resume.Items.some((i) => i.Name === '流浪地球 2')).toBe(true)

    const latest = await api.getLatestItems(authRes.User.Id, 'lib-movies', 10)
    expect(latest.length).toBeGreaterThanOrEqual(6)

    // 多季剧集与分集查询
    const seasons = await api.getSeasons('item-three-body', authRes.User.Id)
    expect(seasons.Items.length).toBe(2)
    const episodes = await api.getEpisodes('item-three-body', seasons.Items[0].Id, authRes.User.Id)
    expect(episodes.Items.length).toBeGreaterThanOrEqual(3)
  })

  it('支持中英文及多关键词乱序模糊搜索（片名、原名、导演/演员）', async () => {
    const authRes = await loginAsDemo('admin')

    // 乱序多词：地球 流浪 -> 流浪地球 2
    const r1 = await api.searchHints('地球 流浪', authRes.User.Id)
    expect(r1.SearchHints.some((h) => h.Name === '流浪地球 2')).toBe(true)

    // 导演 + 片名乱序：诺兰 盗梦 -> 盗梦空间
    const r2 = await api.searchHints('诺兰 盗梦', authRes.User.Id)
    expect(r2.SearchHints.some((h) => h.Name === '盗梦空间')).toBe(true)

    // 英文原名 + 年份：interstellar 2014 -> 星际穿越
    const r3 = await api.searchHints('interstellar 2014', authRes.User.Id)
    expect(r3.SearchHints.some((h) => h.Name === '星际穿越')).toBe(true)

    // 无空格中文乱序：球地浪流 -> 流浪地球 2
    const r4 = await api.searchHints('球地浪流', authRes.User.Id)
    expect(r4.SearchHints.some((h) => h.Name === '流浪地球 2')).toBe(true)
  })

  it('收藏 / 标已看状态可写并持久反映在查询结果中', async () => {
    const authRes = await loginAsDemo('admin')
    const uid = authRes.User.Id

    // 沙丘 2 初始未收藏未观看
    const before = await api.getItem(uid, 'item-dune-2')
    expect(before.UserData?.IsFavorite).toBe(false)
    expect(before.UserData?.Played).toBe(false)

    await api.toggleFavorite(uid, 'item-dune-2', false)
    await api.togglePlayed(uid, 'item-dune-2', false)

    const after = await api.getItem(uid, 'item-dune-2')
    expect(after.UserData?.IsFavorite).toBe(true)
    expect(after.UserData?.Played).toBe(true)

    const favs = await api.getItems(uid, { filters: 'IsFavorite' })
    expect(favs.Items.some((i) => i.Id === 'item-dune-2')).toBe(true)
  })

  it('管理控制台：新建用户、修改权限策略、新建媒体库与模拟目录浏览器、创建/吊销 API Key', async () => {
    await loginAsDemo('admin')

    // 1. 新建用户 & 修改 UserPolicy
    const createdUser = await api.createUser({
      Name: 'alice',
      Password: 'secret',
      IsAdministrator: false,
    })
    expect(createdUser.Name).toBe('alice')
    expect(createdUser.Policy?.IsAdministrator).toBe(false)

    await api.updateUserPolicy(createdUser.Id, {
      IsAdministrator: true,
      EnableAllFolders: false,
      EnabledFolders: ['lib-movies'],
    })
    const updatedUser = await api.getUser(createdUser.Id)
    expect(updatedUser.Policy?.IsAdministrator).toBe(true)
    expect(updatedUser.Policy?.EnabledFolders).toEqual(['lib-movies'])

    // 验证媒体库白名单过滤生效
    const restrictedViews = await api.getUserViews(createdUser.Id)
    expect(restrictedViews.Items.map((v) => v.Id)).toEqual(['lib-movies'])

    // 2. 模拟目录浏览器与新建/删除媒体库
    const drives = await api.getDrives()
    expect(drives.some((d) => d.Path === '/media')).toBe(true)
    expect(drives.some((d) => d.Path === '/mnt/nas')).toBe(true)

    const mediaDirs = await api.getDirectoryContents('/media', true, false)
    expect(mediaDirs.some((d) => d.Path === '/media/movies')).toBe(true)
    expect(mediaDirs.some((d) => d.Path === '/media/tvshows')).toBe(true)

    const newLib = await api.createVirtualFolder({
      Name: '纪录片精选',
      CollectionType: 'movies',
      Paths: ['/media/documentaries'],
    })
    expect(newLib.Name).toBe('纪录片精选')
    const libsAfterCreate = await api.getVirtualFolders()
    expect(libsAfterCreate.some((l) => l.ItemId === newLib.ItemId)).toBe(true)

    await api.deleteVirtualFolder({ id: newLib.ItemId })
    const libsAfterDelete = await api.getVirtualFolders()
    expect(libsAfterDelete.some((l) => l.ItemId === newLib.ItemId)).toBe(false)

    // 3. 创建与吊销 API Key（一次性完整 Token + 历史列表脱敏掩码 + 支持 Id/AccessToken 吊销）
    const newKey = await api.createApiKey('Infuse Sync')
    expect(newKey.AppName).toBe('Infuse Sync')
    expect(newKey.Id).toBeTruthy()
    expect(newKey.AccessToken).toBeTruthy()
    expect(newKey.AccessToken.includes('*')).toBe(false)
    const keysAfterCreate = await api.getApiKeys()
    const listedKey = keysAfterCreate.Items.find((k) => k.Id === newKey.Id)
    expect(listedKey).toBeDefined()
    expect(listedKey?.AccessToken).not.toBe(newKey.AccessToken)
    expect(listedKey?.MaskedToken || listedKey?.AccessToken).toMatch(/[•*]/)

    await api.deleteApiKey(newKey.Id || newKey.AccessToken)
    const keysAfterDelete = await api.getApiKeys()
    expect(keysAfterDelete.Items.some((k) => k.Id === newKey.Id)).toBe(false)

    // 4. 插件配置可写 & 计划任务 & 日志
    await api.updatePluginConfiguration('ambra.metadata.tmdb', {
      Enabled: true,
      Priority: 5,
      ApiKey: 'new-tmdb-key',
      Language: 'zh-TW',
    })
    const cfg = await api.getPluginConfiguration('ambra.metadata.tmdb')
    expect(cfg.ApiKey).toBe('********')
    expect(cfg.Language).toBe('zh-TW')

    await api.runScheduledTask('task-scan-libraries')
    const logs = await api.getServerLogs()
    expect(logs.length).toBeGreaterThan(0)
    const logContent = await api.getServerLogContent(logs[0].Name)
    expect(logContent).toContain('Ambra Media Server')
  })

  it('PlaybackInfo 返回离线可播视频源与内置 VTT/ASS 字幕 Data URL，并支持进度上报', async () => {
    const authRes = await loginAsDemo('admin')
    const pb = await api.getPlaybackInfo('item-wandering-earth-2', authRes.User.Id)
    expect(pb.PlaySessionId).toBeTruthy()
    expect(pb.MediaSources.length).toBe(2)

    const mainSource = pb.MediaSources[0]
    expect(mainSource.SupportsDirectPlay).toBe(true)
    expect(mainSource.DirectStreamUrl?.startsWith('data:video/mp4;base64,')).toBe(true)

    const subStreams = (mainSource.MediaStreams || []).filter((s) => s.Type === 'Subtitle')
    const vtt = subStreams.find((s) => s.Codec === 'vtt')
    const ass = subStreams.find((s) => s.Codec === 'ass')
    expect(vtt?.DeliveryUrl?.startsWith('data:text/vtt;charset=utf-8,')).toBe(true)
    expect(ass?.DeliveryUrl?.startsWith('data:text/plain;charset=utf-8,')).toBe(true)

    // 进度上报写入内存态
    await api.reportProgress({
      ItemId: 'item-dune-2',
      PositionTicks: 30 * 60 * 10_000_000,
      IsPaused: false,
      PlayMethod: 'DirectPlay',
    })
    const updatedDune = await api.getItem(authRes.User.Id, 'item-dune-2')
    expect(updatedDune.UserData?.PlaybackPositionTicks).toBe(30 * 60 * 10_000_000)

    clearAuth()
    await expect(api.getSystemInfo()).rejects.toMatchObject({ status: 401 })
  })

  it('管理员媒体管理闭环：元数据编辑、图片替换/上传/删除、远端识别、多版本拆分、删除与榜单刷新', async () => {
    const authRes = await loginAsDemo('admin')
    const uid = authRes.User.Id

    // 1. 元数据编辑与刷新
    await api.updateItemMetadata('item-wandering-earth-2', {
      Name: '流浪地球 2（重映版）',
      OriginalTitle: 'The Wandering Earth II',
      ProductionYear: 2023,
      CommunityRating: 8.8,
      OfficialRating: 'PG-13',
      Overview: '更新后的剧情简介内容',
      Genres: ['科幻', '灾难'],
      Tags: ['豆瓣Top250', '国产科幻'],
      ProviderIds: { Tmdb: '842675', Imdb: 'tt22050754', Douban: '35267208' },
    })
    const edited = await api.getItem(uid, 'item-wandering-earth-2')
    expect(edited.Name).toBe('流浪地球 2（重映版）')
    expect(edited.CommunityRating).toBe(8.8)
    expect(edited.Genres).toEqual(['科幻', '灾难'])
    expect(edited.Tags).toContain('豆瓣Top250')
    expect(edited.ProviderIds?.Douban).toBe('35267208')

    await expect(api.refreshItemMetadata('item-wandering-earth-2', true)).resolves.toBeUndefined()

    // 2. 图片管理：查询、远端下载替换、Base64 上传、URL 替换、删除
    const initialImgs = await api.getItemImages('item-wandering-earth-2')
    expect(initialImgs.some((i) => i.ImageType === 'Primary')).toBe(true)
    expect(initialImgs.some((i) => i.ImageType === 'Backdrop')).toBe(true)

    const remoteImgs = await api.getRemoteImages('item-wandering-earth-2', 'Primary')
    expect(remoteImgs.Images.length).toBeGreaterThan(1)
    const candidateUrl = remoteImgs.Images[1].Url
    await api.downloadRemoteImage('item-wandering-earth-2', 'Primary', candidateUrl)
    expect(getImageUrl('item-wandering-earth-2', 'Primary')).toBe(candidateUrl)

    const fakeBase64 = 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=='
    await api.uploadItemImage('item-wandering-earth-2', 'Backdrop', fakeBase64, 'image/png')
    expect(getImageUrl('item-wandering-earth-2', 'Backdrop')).toBe(
      `data:image/png;base64,${fakeBase64}`,
    )

    const customUrl = 'https://image.tmdb.org/t/p/w500/oYuLEt3zVCKq57qu2F8dT7NIa6f.jpg'
    await api.setItemImageByUrl('item-wandering-earth-2', 'Primary', customUrl)
    expect(getImageUrl('item-wandering-earth-2', 'Primary')).toBe(customUrl)

    await api.deleteItemImage('item-wandering-earth-2', 'Backdrop', 0)
    const afterDeleteImgs = await api.getItemImages('item-wandering-earth-2')
    expect(afterDeleteImgs.some((i) => i.ImageType === 'Backdrop')).toBe(false)

    // 3. 远端识别（Identify）与应用
    const candidates = await api.remoteSearch('Movie', { Name: '盗梦空间', Year: 2010 })
    expect(candidates.length).toBeGreaterThan(0)
    expect(candidates[0].Name).toBe('盗梦空间')
    await api.applyRemoteSearch('item-wandering-earth-2', candidates[0], true)
    const identified = await api.getItem(uid, 'item-wandering-earth-2')
    expect(identified.Name).toBe('盗梦空间')
    expect(identified.ProductionYear).toBe(2010)
    expect(identified.ProviderIds?.Tmdb).toBe('27205')

    // 4. 多版本拆分与合并
    const beforeSplit = await api.getItem(uid, 'item-shawshank-redemption')
    expect(beforeSplit.MediaSources?.length).toBe(2)
    const beforeTotal = (await api.getItems(uid, { includeItemTypes: 'Movie', limit: 50 }))
      .TotalRecordCount

    await api.splitItemVersions('item-shawshank-redemption')
    const afterSplit = await api.getItem(uid, 'item-shawshank-redemption')
    expect(afterSplit.MediaSources?.length).toBe(1)
    const afterMovies = await api.getItems(uid, { includeItemTypes: 'Movie', limit: 50 })
    expect(afterMovies.TotalRecordCount).toBe(beforeTotal + 1)

    const splitChild = afterMovies.Items.find((m) => m.Id.startsWith('item-shawshank-redemption-split-'))
    expect(splitChild).toBeDefined()
    await api.mergeItemVersions(['item-shawshank-redemption', splitChild!.Id])
    const afterMerge = await api.getItem(uid, 'item-shawshank-redemption')
    expect(afterMerge.MediaSources?.length).toBe(2)

    // 5. 榜单查询与刷新自动打标
    await api.updateItemMetadata('item-shawshank-redemption', { Tags: [] })
    const rankingsBefore = await api.getRankings()
    expect(rankingsBefore.douban_top250.count).toBe(250)
    expect(rankingsBefore.imdb_top250.count).toBe(250)

    const refreshRes = await api.refreshRankings()
    expect(refreshRes.matched_items).toBeGreaterThanOrEqual(8)
    expect(refreshRes.tags_added).toBeGreaterThanOrEqual(2)
    const retagged = await api.getItem(uid, 'item-shawshank-redemption')
    expect(retagged.Tags).toContain('豆瓣Top250')
    expect(retagged.Tags).toContain('IMDb Top250')

    // 6. 删除媒体
    await api.deleteItem('item-wandering-earth-2')
    await expect(api.getItem(uid, 'item-wandering-earth-2')).rejects.toMatchObject({ status: 404 })
  })

  it('支持 Trending 热门榜、Person 演职员详情与作品筛选、以及 BoxSet 合集查询', async () => {
    const authRes = await loginAsDemo('admin')
    const uid = authRes.User.Id

    // 1. TMDB Trending & 豆瓣热门电影/剧集榜单状态与 Tags 过滤
    const rankings = await api.getRankingsSummary()
    expect(rankings.tmdb_trending).toBeDefined()
    expect(rankings.tmdb_trending?.count).toBeGreaterThan(0)
    expect(rankings.douban_trending_movie).toBeDefined()
    expect(rankings.douban_trending_movie?.count).toBe(50)
    expect(rankings.douban_trending_tv).toBeDefined()
    expect(rankings.douban_trending_tv?.count).toBe(50)

    const trendingItems = await api.getItems(uid, {
      tags: 'TMDB热门',
      includeItemTypes: 'Movie,Series',
      limit: 50,
    })
    expect(trendingItems.TotalRecordCount).toBeGreaterThanOrEqual(6)
    expect(trendingItems.Items.some((i) => i.Id === 'item-dune-2')).toBe(true)
    expect(trendingItems.Items.some((i) => i.Id === 'item-shogun')).toBe(true)

    const doubanHotMovies = await api.getItems(uid, {
      tags: '豆瓣热门电影',
      includeItemTypes: 'Movie',
      limit: 50,
    })
    expect(doubanHotMovies.TotalRecordCount).toBeGreaterThanOrEqual(4)
    expect(doubanHotMovies.Items.some((i) => i.Name === '周处除三害')).toBe(true)
    expect(doubanHotMovies.Items.some((i) => i.Name === '机器人之梦')).toBe(true)

    const doubanHotTv = await api.getItems(uid, {
      tags: '豆瓣热门剧集',
      includeItemTypes: 'Series',
      limit: 50,
    })
    expect(doubanHotTv.TotalRecordCount).toBeGreaterThanOrEqual(4)
    expect(doubanHotTv.Items.some((i) => i.Name === '漫长的季节')).toBe(true)
    expect(doubanHotTv.Items.some((i) => i.Name === '繁花')).toBe(true)

    const refreshRes = await api.refreshRankings()
    expect(refreshRes.tmdb_trending_count).toBeGreaterThan(0)
    expect(refreshRes.douban_trending_movie_count).toBe(50)
    expect(refreshRes.douban_trending_tv_count).toBe(50)

    // 2. Person 演职员合成 DTO 与 PersonIds / Person 过滤
    const nolan = await api.getItem(uid, 'p-nolan')
    expect(nolan.Type).toBe('Person')
    expect(nolan.Name).toBe('克里斯托弗·诺兰')

    const nolanById = await api.getItems(uid, {
      personIds: 'p-nolan',
      includeItemTypes: 'Movie,Series',
    })
    expect(nolanById.TotalRecordCount).toBeGreaterThanOrEqual(3)
    expect(nolanById.Items.map((i) => i.Name)).toEqual(
      expect.arrayContaining(['盗梦空间', '星际穿越', '奥本海默']),
    )

    const nolanByName = await api.getItems(uid, {
      person: '诺兰',
      includeItemTypes: 'Movie,Series',
    })
    expect(nolanByName.TotalRecordCount).toBeGreaterThanOrEqual(3)

    // 3. BoxSet 合集列表与合集内子项查询
    const boxSets = await api.getItems(uid, {
      includeItemTypes: 'BoxSet',
      recursive: true,
    })
    expect(boxSets.TotalRecordCount).toBeGreaterThanOrEqual(2)
    const scifiBoxSet = boxSets.Items.find((b) => b.Id === 'boxset-scifi-epics')
    expect(scifiBoxSet).toBeDefined()

    const boxSetChildren = await api.getItems(uid, {
      parentId: 'boxset-scifi-epics',
      includeItemTypes: 'Movie,Series',
    })
    expect(boxSetChildren.TotalRecordCount).toBe(5)
    expect(boxSetChildren.Items.some((i) => i.Id === 'item-dune-2')).toBe(true)
  })

  it('P0-6 & P2-17: Demo Mock 完整支持系统健康诊断、媒体治理 (audit/storage/duplicates/locks/nfo/review) 与播放列表排序', async () => {
    const authRes = await loginAsDemo('admin')
    const uid = authRes.User.Id

    // 1. GET /api/admin/health
    const health = await embyFetch<{
      Status: string
      Library: { TotalItems: number; UserCount: number; PendingAudits: number }
      Disk: { TotalBytes: number }
    }>('/api/admin/health')
    expect(health.Status).toBe('healthy')
    expect(health.Library.TotalItems).toBeGreaterThan(0)
    expect(health.Library.UserCount).toBeGreaterThanOrEqual(2)
    expect(health.Disk.TotalBytes).toBeGreaterThan(0)

    // 2. GET /api/admin/governance/storage
    const storage = await embyFetch<{
      TotalMediaBytes: number
      Libraries: Array<{ LibraryId: string; ItemCount: number }>
    }>('/api/admin/governance/storage')
    expect(storage.Libraries.length).toBeGreaterThanOrEqual(4)
    expect(storage.TotalMediaBytes).toBeGreaterThanOrEqual(0)

    // 3. GET /api/admin/governance/audit & POST /api/admin/governance/orphans/cleanup
    const auditBefore = await embyFetch<{
      TotalChecked: number
      OrphanItems: Array<{ Id: string }>
    }>('/api/admin/governance/audit')
    expect(auditBefore.TotalChecked).toBeGreaterThan(0)
    expect(auditBefore.OrphanItems.length).toBe(1)

    const cleanupRes = await embyFetch<{ Deleted: number; DeletedIds: string[] }>(
      '/api/admin/governance/orphans/cleanup',
      {
        method: 'POST',
        body: JSON.stringify({ ItemIds: [auditBefore.OrphanItems[0].Id] }),
      },
    )
    expect(cleanupRes.Deleted).toBe(1)
    const auditAfter = await embyFetch<{ OrphanItems: Array<{ Id: string }> }>(
      '/api/admin/governance/audit',
    )
    expect(auditAfter.OrphanItems).toHaveLength(0)

    // 4. GET /api/admin/governance/review & approve/dismiss
    const reviews = await embyFetch<{ Items: Array<{ Id: string; Status: string }> }>(
      '/api/admin/governance/review?status=pending',
    )
    expect(reviews.Items.length).toBeGreaterThanOrEqual(1)
    const dismissed = await embyFetch<{ Status: string }>(
      `/api/admin/governance/review/${encodeURIComponent(reviews.Items[0].Id)}/dismiss`,
      { method: 'POST' },
    )
    expect(dismissed.Status).toBe('dismissed')

    // 5. GET/POST /api/admin/governance/items/{Id}/locks & /nfo
    await embyFetch('/api/admin/governance/items/item-dune-2/locks', {
      method: 'POST',
      body: JSON.stringify({ LockedFields: ['Name', 'Overview'], LockData: false }),
    })
    const lockState = await embyFetch<{ LockedFields: string[]; LockData: boolean }>(
      '/api/admin/governance/items/item-dune-2/locks',
    )
    expect(lockState.LockedFields).toEqual(['Name', 'Overview'])
    expect(lockState.LockData).toBe(false)

    const nfoRes = await api.writeItemNfo('item-dune-2')
    expect(nfoRes.NfoPath).toBeTruthy()
    expect(nfoRes.RootTag).toBe('movie')

    // 6. GET /api/admin/governance/duplicates & POST /merge
    await api.splitItemVersions('item-shawshank-redemption')
    const dupes = await embyFetch<{
      Groups: Array<{ Items: Array<{ Id: string }> }>
      TotalGroups: number
    }>('/api/admin/governance/duplicates')
    expect(dupes.TotalGroups).toBeGreaterThanOrEqual(1)
    const dupeIds = dupes.Groups[0].Items.map((i) => i.Id)
    const mergeRes = await embyFetch<{ MergedCount: number }>(
      '/api/admin/governance/duplicates/merge',
      {
        method: 'POST',
        body: JSON.stringify({ ItemIds: dupeIds }),
      },
    )
    expect(mergeRes.MergedCount).toBe(dupeIds.length)

    // 7. Playlist move reorder
    const pl = await api.createPlaylist('测试片单', uid, ['item-dune-2', 'item-oppenheimer'], 'Video')
    await api.movePlaylistItem(pl.Id, 'item-oppenheimer', 0)
    const plItems = await api.getPlaylistItems(pl.Id, uid)
    expect(plItems.Items.map((i) => i.Id)).toEqual(['item-oppenheimer', 'item-dune-2'])
  })

  it('M-22: 多用户观看进度、收藏、已看状态与实时播放会话完全隔离，切号不串号', async () => {
    const adminAuth = await loginAsDemo('admin')
    const adminId = adminAuth.User.Id

    // Admin 修改 item-dune-2 状态并上报播放会话
    await api.toggleFavorite(adminId, 'item-dune-2', false)
    await api.reportProgress({
      ItemId: 'item-dune-2',
      PositionTicks: 25 * 60 * 10_000_000,
      IsPaused: false,
      PlayMethod: 'DirectPlay',
    })
    const adminDune = await api.getItem(adminId, 'item-dune-2')
    expect(adminDune.UserData?.IsFavorite).toBe(true)
    expect(adminDune.UserData?.PlaybackPositionTicks).toBe(25 * 60 * 10_000_000)

    // 切换为 guest 账号，验证 item-dune-2 未受 admin 影响
    const guestAuth = await loginAsDemo('guest')
    const guestId = guestAuth.User.Id
    const guestDune = await api.getItem(guestId, 'item-dune-2')
    expect(guestDune.UserData?.IsFavorite).toBe(false)
    expect(guestDune.UserData?.PlaybackPositionTicks || 0).toBe(0)

    const guestResume = await api.getResumeItems(guestId, 20)
    expect(guestResume.Items.some((i) => i.Id === 'item-dune-2')).toBe(false)

    // Guest 独立操作 item-interstellar 并上报播放进度
    await api.togglePlayed(guestId, 'item-interstellar', false)
    await api.reportProgress({
      ItemId: 'item-oppenheimer',
      PositionTicks: 15 * 60 * 10_000_000,
      IsPaused: true,
      PlayMethod: 'DirectStream',
    })

    // 切回 admin 验证两者会话同时存在且各自观看状态独立
    await loginAsDemo('admin')
    const adminInterstellar = await api.getItem(adminId, 'item-interstellar')
    expect(adminInterstellar.UserData?.Played).toBe(false)

    const sessions = await api.getSessions()
    const adminSess = sessions.find((s) => s.UserId === adminId && s.NowPlayingItem)
    const guestSess = sessions.find((s) => s.UserId === guestId && s.NowPlayingItem)
    expect(adminSess?.NowPlayingItem?.Id).toBe('item-dune-2')
    expect(guestSess?.NowPlayingItem?.Id).toBe('item-oppenheimer')
  })

  it('M-22: 管理端写接口对非管理员强制返回 403，且仅在开启 EnableContentDeletion 时放行删片', async () => {
    const guestAuth = await loginAsDemo('guest')
    const guestId = guestAuth.User.Id

    await expect(
      api.createVirtualFolder({ Name: 'Hack', CollectionType: 'movies', Paths: ['/media/movies'] }),
    ).rejects.toMatchObject({ status: 403 })
    await expect(api.createUser({ Name: 'hacker' })).rejects.toMatchObject({ status: 403 })
    await expect(
      api.updateUserPolicy('user-demo-admin', { IsAdministrator: false }),
    ).rejects.toMatchObject({ status: 403 })
    await expect(api.updateServerConfig({ ServerName: 'Owned' })).rejects.toMatchObject({
      status: 403,
    })
    await expect(
      api.updatePluginConfiguration('ambra.metadata.tmdb', { Enabled: false }),
    ).rejects.toMatchObject({ status: 403 })
    await expect(
      api.saveWebhook({ Name: 'Hook', Url: 'https://example.com/hook', Events: ['*'] }),
    ).rejects.toMatchObject({ status: 403 })
    await expect(api.runScheduledTask('task-scan-libraries')).rejects.toMatchObject({ status: 403 })
    await expect(api.createBackup()).rejects.toMatchObject({ status: 403 })
    await expect(
      embyFetch('/api/admin/migration/status'),
    ).rejects.toMatchObject({ status: 403 })
    await expect(api.deleteItem('item-dune-2')).rejects.toMatchObject({ status: 403 })

    // 管理员授予 guest EnableContentDeletion 后，guest 可删除其有权访问的条目
    await loginAsDemo('admin')
    await api.updateUserPolicy(guestId, {
      IsAdministrator: false,
      EnableAllFolders: true,
      EnabledFolders: [],
      EnableContentDeletion: true,
    })

    await loginAsDemo('guest')
    await expect(api.deleteItem('item-dune-2')).resolves.toBeUndefined()
  })

  it('M-22: 媒体库白名单与家长控制 (MaxParentalRating / BlockUnratedItems / BlockedTags / AllowedTags) 全路由生效且局部更新不丢分级', async () => {
    await loginAsDemo('admin')
    const allLibs = await api.getVirtualFolders()
    const tvLibId =
      allLibs.find((l) => l.CollectionType === 'tvshows')?.ItemId || 'lib-series'

    // 将 item-wandering-earth-2 设为无分级以验证 BlockUnratedItems
    await api.updateItemMetadata('item-wandering-earth-2', { OfficialRating: '' })

    // 先配置媒体库白名单仅限电影库 + 最高 PG-13 (7) + 拦截未分级电影
    await api.updateUserPolicy('user-demo-guest', {
      IsAdministrator: false,
      EnableAllFolders: false,
      EnabledFolders: ['lib-movies'],
      MaxParentalRating: 7,
      BlockUnratedItems: ['Movie'],
      BlockedTags: [],
      AllowedTags: ['IMDb Top250'],
    })

    // 单独局部更新 BlockedTags 时，不应清除已有的 MaxParentalRating
    await embyFetch('/emby/Users/user-demo-guest/Policy', {
      method: 'POST',
      body: JSON.stringify({ BlockedTags: ['豆瓣热门电影'] }),
    })
    const guestProfile = await api.getUser('user-demo-guest')
    expect(guestProfile.Policy?.MaxParentalRating).toBe(7)
    expect(guestProfile.Policy?.BlockedTags).toEqual(['豆瓣热门电影'])

    // 切换为 guest，验证 Items / Resume / Latest / NextUp / Search / Collections / 单条目详情全部受控
    const guestAuth = await loginAsDemo('guest')
    const gid = guestAuth.User.Id

    const items = await api.getItems(gid, { includeItemTypes: 'Movie,Series', limit: 50 })
    // R 级电影（如肖申克的救赎/教父/奥本海默）、未分级电影（流浪地球 2）及剧集库条目均不应出现
    expect(items.Items.some((i) => i.Id === 'item-shawshank-redemption')).toBe(false)
    expect(items.Items.some((i) => i.Id === 'item-wandering-earth-2')).toBe(false)
    expect(items.Items.some((i) => i.Type === 'Series')).toBe(false)
    // PG-13 且带 IMDb Top250 标签的盗梦空间/星际穿越允许访问
    expect(items.Items.some((i) => i.Id === 'item-inception')).toBe(true)

    const nextUp = await api.getNextUp(gid, 10)
    expect(nextUp.Items).toHaveLength(0)

    const latestTv = await api.getLatestItems(gid, tvLibId, 10)
    expect(latestTv).toHaveLength(0)

    const hints = await api.searchHints('肖申克', gid)
    expect(hints.SearchHints).toHaveLength(0)

    await expect(api.getItem(gid, 'item-shawshank-redemption')).rejects.toMatchObject({
      status: 403,
    })

    const cols = await embyFetch<{ Items: Array<{ Id: string; ChildCount?: number }> }>(
      `/emby/Collections?UserId=${encodeURIComponent(gid)}`,
    )
    const scifiCol = cols.Items.find((c) => c.Id === 'boxset-scifi-epics')
    if (scifiCol) {
      const colChildren = await embyFetch<{ Items: Array<{ Id: string }> }>(
        `/emby/Collections/${scifiCol.Id}/Items?UserId=${encodeURIComponent(gid)}`,
      )
      expect(colChildren.Items.some((i) => i.Id === 'item-wandering-earth-2')).toBe(false)
    }
  })

  it('M-22: 支持标准 Authorization 头、配置与插件双向同步、6位 Hex PIN、Webhook URL 校验及迁移/转码新增路由', async () => {
    const adminAuth = await loginAsDemo('admin')
    const token = adminAuth.AccessToken

    // 1. 标准 Authorization 头解析
    clearAuth()
    const sysViaStdAuth = await embyFetch<{ Id: string }>('/emby/System/Info', {
      headers: { Authorization: `MediaBrowser Token="${token}"` },
    })
    expect(sysViaStdAuth.Id).toBeTruthy()

    // 恢复登录态继续测试
    await loginAsDemo('admin')

    // 2. /System/Configuration 返回掩码并与内置插件配置双向联动
    const cfg1 = await api.getServerConfig()
    expect(cfg1.TMDBApiKey).toBe('********')
    await api.updateServerConfig({
      ServerName: 'Ambra Pro',
      TMDBApiKey: '********',
      TMDBLanguage: 'ja-JP',
      EnableSTRM302: false,
      PlayedThreshold: 0.85,
      EnableDLNA: true,
      LocalNetworkSubnets: ['192.168.1.0/24'],
    })
    const tmdbPluginCfg = await api.getPluginConfiguration('ambra.metadata.tmdb')
    expect(tmdbPluginCfg.Language || tmdbPluginCfg.language).toBe('ja-JP')
    expect(tmdbPluginCfg.ApiKey || tmdbPluginCfg.api_key).toBe('********')

    await api.updatePluginConfiguration('ambra.metadata.tmdb', {
      Enabled: true,
      Priority: 8,
      ApiKey: '********',
      Language: 'ko-KR',
    })
    const cfg2 = await api.getServerConfig()
    expect(cfg2.TMDBLanguage).toBe('ko-KR')
    expect(cfg2.EnableDLNA).toBe(true)

    // 3. 找回密码支持 6 位十六进制 PIN，拒绝非法字符
    await expect(
      embyFetch('/emby/Users/ForgotPassword/Pin', {
        method: 'POST',
        body: JSON.stringify({ Pin: 'ZZZZZZ' }),
      }),
    ).rejects.toMatchObject({ status: 400 })
    const pinRes = await embyFetch<{ Success: boolean }>('/emby/Users/ForgotPassword/Pin', {
      method: 'POST',
      body: JSON.stringify({ Pin: 'A1B2F9' }),
    })
    expect(pinRes.Success).toBe(true)

    // 4. Webhook 测试校验合法 HTTP(S) URL 协议
    await expect(
      api.testWebhook({ Name: 'Bad', Url: 'ftp://internal.local/hook' }),
    ).rejects.toMatchObject({ status: 400 })

    // 5. Encoding FfmpegOptions & FullToneMapOptions 读写闭环
    await embyFetch('/emby/Encoding/FfmpegOptions', {
      method: 'POST',
      body: JSON.stringify({
        HardwareAccelerationMode: 5,
        EnableHardwareEncoding: true,
        AllowHevcEncoding: true,
        H264Crf: 20,
        H264Preset: 'fast',
        EnableThrottling: true,
        ThrottleBufferSize: 180,
        TranscodingTempPath: '/dev/shm/ambra-transcode',
      }),
    })
    const ffmpegOpts = await embyFetch<{ HardwareAccelerationMode: number; H264Preset: string }>(
      '/emby/Encoding/FfmpegOptions',
    )
    expect(ffmpegOpts.HardwareAccelerationMode).toBe(5)
    expect(ffmpegOpts.H264Preset).toBe('fast')

    await embyFetch('/emby/Encoding/FullToneMapOptions', {
      method: 'POST',
      body: JSON.stringify({ EnableToneMapping: true, ToneMappingAlgorithm: 'mobius' }),
    })
    const toneOpts = await embyFetch<{ EnableToneMapping: boolean; ToneMappingAlgorithm: string }>(
      '/emby/Encoding/FullToneMapOptions',
    )
    expect(toneOpts.EnableToneMapping).toBe(true)
    expect(toneOpts.ToneMappingAlgorithm).toBe('mobius')

    // 6. 迁移 5 路由完整闭环 (/api/admin/migration/{status,test,dry-run,start,cancel})
    const testConn = await embyFetch<{ users: Array<{ Id: string }> }>('/api/admin/migration/test', {
      method: 'POST',
      body: JSON.stringify({ source_url: 'http://192.168.1.88:8096', api_key: 'legacy-key' }),
    })
    expect(testConn.users.length).toBeGreaterThan(0)

    const dryRep = await embyFetch<{ dry_run: boolean; items_matched: number }>(
      '/api/admin/migration/dry-run',
      {
        method: 'POST',
        body: JSON.stringify({
          source_url: 'http://192.168.1.88:8096',
          api_key: 'legacy-key',
          user_ids: testConn.users.map((u) => u.Id),
          migrate_users: true,
          migrate_played: true,
          migrate_favorites: true,
          migrate_resume: true,
        }),
      },
    )
    expect(dryRep.dry_run).toBe(true)
    expect(dryRep.items_matched).toBeGreaterThan(0)

    const startRep = await embyFetch<{ status: string }>('/api/admin/migration/start', {
      method: 'POST',
      body: JSON.stringify({
        source_url: 'http://192.168.1.88:8096',
        api_key: 'legacy-key',
        user_ids: testConn.users.map((u) => u.Id),
      }),
    })
    expect(startRep.status).toBe('running')

    const cancelRes = await embyFetch<{ cancelled: boolean; report: { status: string } }>(
      '/api/admin/migration/cancel',
      { method: 'POST' },
    )
    expect(cancelRes.cancelled).toBe(true)
    expect(cancelRes.report.status).toBe('cancelled')

    // 7. LiveTv SeriesTimers / ChannelMappings 与在线字幕搜索模拟路由
    const seriesTimers = await embyFetch<{ Items: unknown[] }>('/emby/LiveTv/SeriesTimers')
    expect(Array.isArray(seriesTimers.Items)).toBe(true)
    const mappings = await embyFetch<unknown[]>('/emby/LiveTv/ChannelMappings')
    expect(Array.isArray(mappings)).toBe(true)
    const remoteSubs = await embyFetch<Array<{ Id: string }>>(
      '/emby/Items/item-dune-2/RemoteSearch/Subtitles/zh-CN',
    )
    expect(remoteSubs.length).toBeGreaterThan(0)
  })

  it('[H-15, C-01, 3.2-5, 3.2-6 & 3.2-9] 阻断 admin 子串提权与未知/吊销显式凭证回退、保护已完成初始化向导、支持 DeleteInfo / ChannelMappingOptions 解绑与普通用户查询自身设备', async () => {
    // H-15 Fix #1: 包含 "admin" 子串的伪造 Token 绝不能提权
    clearAuth()
    await expect(
      embyFetch('/emby/Users', {
        headers: { 'X-Emby-Token': 'forged-admin-escalation-token' },
      }),
    ).rejects.toMatchObject({ status: 401 })

    // H-15 Fix #3: demoSetupCompleted 为 true 时，匿名调用 /api/setup/admin 或 /api/setup/complete 必须返回 403
    await expect(
      api.setupAdmin({
        server_name: 'Hijacked',
        language: 'en-US',
        username: 'attacker',
        password: 'password123',
      }),
    ).rejects.toMatchObject({ status: 403 })
    await expect(
      embyFetch('/api/setup/complete', { method: 'POST', body: JSON.stringify({}) }, false),
    ).rejects.toMatchObject({ status: 403 })

    // H-15 Fix #2: 即使 localStorage 已登录管理员，显式传入未知或已注销凭证也必须立即返回 401，绝不回退 localStorage
    const adminSession = await loginAsDemo('admin')
    await expect(
      embyFetch('/emby/System/Info', {
        headers: { 'X-Emby-Token': 'unknown-explicit-token-999' },
      }),
    ).rejects.toMatchObject({ status: 401 })
    await expect(
      embyFetch('/emby/System/Info?api_key=invalid-query-key-888'),
    ).rejects.toMatchObject({ status: 401 })

    // 注销会话后，旧 Token 即使显式携带也立即失效 (401)
    const oldToken = adminSession.AccessToken
    await api.logout()
    clearAuth()
    await expect(
      embyFetch('/emby/System/Info', {
        headers: { Authorization: `MediaBrowser Token="${oldToken}"` },
      }),
    ).rejects.toMatchObject({ status: 401 })

    // 3.2-9: 普通已认证用户访问 GET /emby/Devices 允许通过并仅返回自身设备，DELETE /emby/Devices 仍返回 403
    const guestSession = await loginAsDemo('guest')
    const guestDevices = await api.getDevices()
    expect(guestDevices.Items.every((d) => d.LastUserId === guestSession.User.Id)).toBe(true)
    await expect(api.deleteDevice('dev-demo-01')).rejects.toMatchObject({ status: 403 })

    // 切换回管理员验证 C-01 DeleteInfo、3.2-9 ChannelMappingOptions 与 3.2-5 解绑、3.2-6 字段清空
    const adminAgain = await loginAsDemo('admin')
    const movieDelInfo = await api.getItemDeleteInfo('item-dune-2')
    expect(movieDelInfo.Paths && movieDelInfo.Paths.length).toBeGreaterThanOrEqual(2)
    expect(movieDelInfo.Paths?.some((p) => p.endsWith('.nfo'))).toBe(true)

    const seriesDelInfo = await api.getItemDeleteInfo('item-three-body')
    expect(seriesDelInfo.Paths && seriesDelInfo.Paths.length).toBeGreaterThanOrEqual(4)
    expect(seriesDelInfo.Paths?.some((p) => p.endsWith('tvshow.nfo'))).toBe(true)

    const mapOpts = await api.getChannelMappings('epg-demo-01')
    expect(mapOpts.TunerChannels.length).toBeGreaterThan(0)
    expect(mapOpts.ProviderChannels.length).toBeGreaterThan(0)

    await api.setChannelMapping({
      ProviderId: 'epg-demo-01',
      TunerChannelId: mapOpts.TunerChannels[0].Id,
      ProviderChannelId: 'xmltv-custom-01',
    })
    const afterBind = await api.getChannelMappings('epg-demo-01')
    expect(
      afterBind.Mappings.find((m) => m.TunerChannelId === mapOpts.TunerChannels[0].Id)
        ?.ProviderChannelId,
    ).toBe('xmltv-custom-01')

    // 解绑（空 ProviderChannelId）
    await api.setChannelMapping({
      ProviderId: 'epg-demo-01',
      TunerChannelId: mapOpts.TunerChannels[0].Id,
      ProviderChannelId: '',
    })
    const afterUnbind = await api.getChannelMappings('epg-demo-01')
    expect(
      afterUnbind.Mappings.find((m) => m.TunerChannelId === mapOpts.TunerChannels[0].Id),
    ).toBeUndefined()

    // 3.2-6: 显式传 null 清空年份与评分
    await api.updateItemMetadata('item-dune-2', {
      ProductionYear: null,
      CommunityRating: null,
      OfficialRating: '',
      LockData: true,
      LockedFields: ['Name', 'Overview'],
    })
    const clearedDune = await api.getItem(adminAgain.User.Id, 'item-dune-2')
    expect(clearedDune.ProductionYear).toBeUndefined()
    expect(clearedDune.CommunityRating).toBeUndefined()
    expect(clearedDune.OfficialRating).toBe('')
    expect(clearedDune.LockData).toBe(true)
    expect(clearedDune.LockedFields).toEqual(['Name', 'Overview'])
  })

  it('Demo 新增管理员路由与 RBAC/Emby 语义对齐（System 电源、HDHomeRun 发现、Sync/Jobs、密码重置校验、LiveTV 权限、Webhook Secret 清理、媒体库刮削器持久）', async () => {
    // 1. 管理员电源路由与活动日志
    await loginAsDemo('admin')
    await expect(embyFetch('/emby/System/Restart', { method: 'POST' })).resolves.toBeUndefined()
    const infoAfterRestart = await api.getSystemInfo()
    expect(infoAfterRestart.HasPendingRestart).toBe(true)
    await expect(embyFetch('/emby/System/Shutdown', { method: 'POST' })).resolves.toBeUndefined()
    const infoAfterShutdown = await api.getSystemInfo()
    expect(infoAfterShutdown.IsShuttingDown).toBe(true)
    const logs = await api.getActivityLogs(0, 20)
    expect(logs.Items.some((e) => e.Type === 'ServerRestarting')).toBe(true)
    expect(logs.Items.some((e) => e.Type === 'ServerShuttingDown')).toBe(true)

    // 1.5 删除 EPG ListingProvider 时同步清理对应频道映射
    const epgProvider = await embyFetch<{ Id: string }>('/emby/LiveTv/ListingProviders', {
      method: 'POST',
      body: JSON.stringify({ Type: 'xmltv', Path: 'https://epg.example.com/guide.xml' }),
    })
    await api.setChannelMapping({
      ProviderId: epgProvider.Id,
      TunerChannelId: 'ch-demo-01',
      ProviderChannelId: 'xmltv-temp-01',
    })
    const mappingsBeforeDel = await api.getChannelMappings(epgProvider.Id)
    expect(mappingsBeforeDel.Mappings.some((m) => m.ProviderId === epgProvider.Id)).toBe(true)
    await embyFetch(`/emby/LiveTv/ListingProviders?id=${encodeURIComponent(epgProvider.Id)}`, {
      method: 'DELETE',
    })
    const mappingsAfterDel = await api.getChannelMappings(epgProvider.Id)
    expect(mappingsAfterDel.Mappings.some((m) => m.ProviderId === epgProvider.Id)).toBe(false)

    // 2. HDHomeRun 发现
    const discovered = await embyFetch<Array<{ Type?: string; DeviceId?: string; Url: string }>>(
      '/emby/LiveTv/Tuners/Discover',
    )
    expect(Array.isArray(discovered)).toBe(true)
    expect(discovered.length).toBeGreaterThanOrEqual(1)
    expect(discovered[0].Type).toBe('hdhomerun')
    expect(discovered[0].Url).toMatch(/^http:\/\//)

    // 3. Sync/Jobs 列表与取消
    const syncList = await embyFetch<{ Items: Array<{ Id: string }>; TotalRecordCount: number }>(
      '/emby/Sync/Jobs',
    )
    expect(syncList.Items.length).toBe(2)
    expect(syncList.TotalRecordCount).toBe(2)
    const firstJobId = syncList.Items[0].Id
    await expect(
      embyFetch(`/emby/Sync/Jobs/${encodeURIComponent(firstJobId)}`, { method: 'DELETE' }),
    ).resolves.toBeUndefined()
    const syncAfterDelete = await embyFetch<{
      Items: Array<{ Id: string }>
      TotalRecordCount: number
    }>('/emby/Sync/Jobs')
    expect(syncAfterDelete.Items.length).toBe(1)
    expect(syncAfterDelete.Items.some((j) => j.Id === firstJobId)).toBe(false)

    // 4. VirtualFolders POST 剥离 PathInfos 并保留其余刮削器选项
    const createdLib = await embyFetch<{
      ItemId: string
      LibraryOptions?: Record<string, unknown>
    }>('/emby/Library/VirtualFolders', {
      method: 'POST',
      body: JSON.stringify({
        Name: '4K 剧集测试库',
        CollectionType: 'tvshows',
        Paths: ['/media/tv4k'],
        LibraryOptions: {
          PathInfos: [{ Path: '/media/tv4k' }],
          SaveLocalMetadata: false,
          MetadataFetcherOrder: ['TheTVDB', 'TheMovieDb'],
          DisabledLocalMetadataReaders: ['Nfo'],
        },
      }),
    })
    expect(createdLib.LibraryOptions?.PathInfos).toBeUndefined()
    expect(createdLib.LibraryOptions?.SaveLocalMetadata).toBe(false)
    expect(createdLib.LibraryOptions?.MetadataFetcherOrder).toEqual(['TheTVDB', 'TheMovieDb'])
    expect(createdLib.LibraryOptions?.DisabledLocalMetadataReaders).toEqual(['Nfo'])

    // 5. Webhook 更新时若 origin+pathname 变化且未提供新 Secret，必须清除旧 Secret
    const createdWh = await embyFetch<{ Id: string; HasSecret?: boolean }>('/emby/Webhooks', {
      method: 'POST',
      body: JSON.stringify({
        Name: 'Secret Guard Hook',
        Url: 'https://hooks.example.com/v1/notify?foo=1',
        Secret: 'super-secret-value',
        Events: ['*'],
      }),
    })
    expect(createdWh.HasSecret).toBe(true)

    // 仅 query 参数变化（origin+pathname 不变）保留旧 Secret
    const sameEndpointWh = await embyFetch<{ Id: string; HasSecret?: boolean }>('/emby/Webhooks', {
      method: 'POST',
      body: JSON.stringify({
        Id: createdWh.Id,
        Name: 'Secret Guard Hook',
        Url: 'https://hooks.example.com/v1/notify?foo=2',
        Events: ['*'],
      }),
    })
    expect(sameEndpointWh.HasSecret).toBe(true)

    // origin+pathname 变化且未传新 Secret -> 清除旧 Secret
    const changedEndpointWh = await embyFetch<{ Id: string; HasSecret?: boolean }>(
      '/emby/Webhooks',
      {
        method: 'POST',
        body: JSON.stringify({
          Id: createdWh.Id,
          Name: 'Secret Guard Hook',
          Url: 'https://other.example.com/v2/hook',
          Events: ['*'],
        }),
      },
    )
    expect(changedEndpointWh.HasSecret).toBe(false)

    // 6. 为 guest 设置密码并关闭 EnableLiveTvAccess，验证非管理员 RBAC
    const users = await api.getUsers()
    const guestUser = users.find((u) => u.Name.toLowerCase() === 'guest')!
    await api.updateUserPassword(guestUser.Id, { NewPw: 'guest-pass-123' })
    await api.updateUserPolicy(guestUser.Id, {
      ...(guestUser.Policy || {}),
      EnableLiveTvAccess: false,
    })

    // 切换为 guest 登录（使用新密码）
    const guestAuth = await api.authenticateByName('guest', 'guest-pass-123')
    saveAuth({
      accessToken: guestAuth.AccessToken,
      userId: guestAuth.User.Id,
      serverId: guestAuth.ServerId,
      userName: guestAuth.User.Name,
      isAdmin: false,
      deviceId: 'demo-guest-dev',
    })

    // guest 访问管理员路由均返回 403
    await expect(embyFetch('/emby/System/Restart', { method: 'POST' })).rejects.toMatchObject({
      status: 403,
    })
    await expect(embyFetch('/emby/System/Shutdown', { method: 'POST' })).rejects.toMatchObject({
      status: 403,
    })
    await expect(embyFetch('/emby/LiveTv/Tuners/Discover')).rejects.toMatchObject({ status: 403 })
    // 非管理员 GET /emby/Sync/Jobs 允许访问但仅返回自身任务；删除他人任务返回 403
    const guestSyncJobs = await embyFetch<{ Items: Array<{ Id: string }>; TotalRecordCount: number }>(
      '/emby/Sync/Jobs',
    )
    expect(guestSyncJobs.Items).toEqual([])
    expect(guestSyncJobs.TotalRecordCount).toBe(0)
    await expect(
      embyFetch('/emby/Sync/Jobs/sync-job-demo-02', { method: 'DELETE' }),
    ).rejects.toMatchObject({ status: 403 })

    // 非管理员 GET /emby/Library/VirtualFolders 允许访问但剥离服务端本地路径 Locations
    const guestVirtualFolders = await embyFetch<Array<{ ItemId: string; Locations: string[] }>>(
      '/emby/Library/VirtualFolders',
    )
    expect(guestVirtualFolders.length).toBeGreaterThan(0)
    expect(guestVirtualFolders.every((vf) => Array.isArray(vf.Locations) && vf.Locations.length === 0)).toBe(true)

    // guest 在 EnableLiveTvAccess === false 时访问 Programs/SeriesTimers/Timers/Recordings 均返回 403
    await expect(embyFetch('/emby/LiveTv/Programs')).rejects.toMatchObject({ status: 403 })
    await expect(embyFetch('/emby/LiveTv/SeriesTimers')).rejects.toMatchObject({ status: 403 })
    await expect(embyFetch('/emby/LiveTv/Timers')).rejects.toMatchObject({ status: 403 })
    await expect(embyFetch('/emby/LiveTv/Recordings')).rejects.toMatchObject({ status: 403 })

    // guest 尝试绕过 CurrentPw 直接 ResetPassword 必须被 401 拒绝
    await expect(
      embyFetch(`/emby/Users/${encodeURIComponent(guestUser.Id)}/Password`, {
        method: 'POST',
        body: JSON.stringify({ ResetPassword: true, CurrentPw: 'wrong-pw' }),
      }),
    ).rejects.toMatchObject({ status: 401 })

    // 提供正确 CurrentPw 后允许 ResetPassword
    await expect(
      embyFetch(`/emby/Users/${encodeURIComponent(guestUser.Id)}/Password`, {
        method: 'POST',
        body: JSON.stringify({ ResetPassword: true, CurrentPw: 'guest-pass-123' }),
      }),
    ).resolves.toBeUndefined()
  })

  it('合集与播放列表接口严格校验容器类型 (404) 与播放列表归属权 (403)', async () => {
    const adminAuth = await loginAsDemo('admin')
    const adminId = adminAuth.User.Id

    const col = await embyFetch<{ Id: string }>('/emby/Collections', {
      method: 'POST',
      body: JSON.stringify({ Name: '管理员合集', Ids: ['item-dune-2'] }),
    })
    const adminPl = await api.createPlaylist('管理员私密片单', adminId, ['item-dune-2'], 'Video')

    // 跨类型操作：用 Playlists 端点操作 BoxSet 或用 Collections 端点操作 Playlist 均返回 404
    await expect(
      embyFetch(`/emby/Playlists/${encodeURIComponent(col.Id)}/Items?Ids=item-oppenheimer`, {
        method: 'POST',
      }),
    ).rejects.toMatchObject({ status: 404 })
    await expect(
      embyFetch(`/emby/Playlists/${encodeURIComponent(col.Id)}`, { method: 'DELETE' }),
    ).rejects.toMatchObject({ status: 404 })
    await expect(
      embyFetch(`/emby/Collections/${encodeURIComponent(adminPl.Id)}/Items?Ids=item-oppenheimer`, {
        method: 'POST',
      }),
    ).rejects.toMatchObject({ status: 404 })
    await expect(
      embyFetch(`/emby/Collections/${encodeURIComponent(adminPl.Id)}`, { method: 'DELETE' }),
    ).rejects.toMatchObject({ status: 404 })

    // 切换为普通用户 guest：无法修改、排序或删除管理员创建的播放列表 (403)
    const guestAuth = await loginAsDemo('guest')
    const guestId = guestAuth.User.Id
    await expect(
      embyFetch(`/emby/Playlists/${encodeURIComponent(adminPl.Id)}/Items?Ids=item-oppenheimer`, {
        method: 'POST',
      }),
    ).rejects.toMatchObject({ status: 403 })
    await expect(
      embyFetch(`/emby/Playlists/${encodeURIComponent(adminPl.Id)}/Items?EntryIds=item-dune-2`, {
        method: 'DELETE',
      }),
    ).rejects.toMatchObject({ status: 403 })
    await expect(api.movePlaylistItem(adminPl.Id, 'item-dune-2', 0)).rejects.toMatchObject({
      status: 403,
    })
    await expect(
      embyFetch(`/emby/Playlists/${encodeURIComponent(adminPl.Id)}`, { method: 'DELETE' }),
    ).rejects.toMatchObject({ status: 403 })

    // guest 可以正常创建、修改并删除自己的播放列表
    const guestPl = await api.createPlaylist('访客自己的片单', guestId, ['item-dune-2'], 'Video')
    await expect(
      embyFetch(`/emby/Playlists/${encodeURIComponent(guestPl.Id)}/Items?Ids=item-oppenheimer`, {
        method: 'POST',
      }),
    ).resolves.toBeUndefined()
    await expect(
      embyFetch(`/emby/Playlists/${encodeURIComponent(guestPl.Id)}`, { method: 'DELETE' }),
    ).resolves.toBeUndefined()
  })

  it('非管理员无法读取、列出或通过通用 DELETE /emby/Items/{id} 删除他人的私有播放列表', async () => {
    const guestLogin = await loginAsDemo('guest')
    const guestId = guestLogin.User.Id

    const adminAuth = await loginAsDemo('admin')
    const adminId = adminAuth.User.Id
    const adminPl = await api.createPlaylist('管理员私有片单', adminId, ['item-dune-2'], 'Video')

    // 即使显式授予 guest EnableContentDeletion 权限，也不应越权访问或删除他人私有播放列表
    const guestPolicy = await api.getUser(guestId)
    await api.updateUserPolicy(guestId, {
      ...guestPolicy.Policy,
      EnableContentDeletion: true,
    })

    await loginAsDemo('guest')

    // 1. 无法读取他人私有播放列表内条目
    await expect(
      embyFetch(`/emby/Playlists/${encodeURIComponent(adminPl.Id)}/Items`),
    ).rejects.toMatchObject({ status: 403 })

    // 2. 列出播放列表时不包含他人私有播放列表
    const listed = await api.getItems(guestId, {
      includeItemTypes: 'Playlist',
      recursive: true,
    })
    expect(listed.Items.some((it) => it.Id === adminPl.Id)).toBe(false)

    // 3. 无法通过通用 DELETE /emby/Items/{id} 或 POST /emby/Items/{id}/Delete 删除他人私有播放列表
    await expect(
      embyFetch(`/emby/Items/${encodeURIComponent(adminPl.Id)}`, { method: 'DELETE' }),
    ).rejects.toMatchObject({ status: 403 })
    await expect(
      embyFetch(`/emby/Items/${encodeURIComponent(adminPl.Id)}/Delete`, { method: 'POST' }),
    ).rejects.toMatchObject({ status: 403 })

    // 4. guest 自己创建的播放列表可正常列出与读取
    const guestPl = await api.createPlaylist('访客私有片单', guestId, ['item-dune-2'], 'Video')
    const guestListed = await api.getItems(guestId, {
      includeItemTypes: 'Playlist',
      recursive: true,
    })
    expect(guestListed.Items.some((it) => it.Id === guestPl.Id)).toBe(true)
    const guestItems = await embyFetch<{ Items: Array<{ Id: string }> }>(
      `/emby/Playlists/${encodeURIComponent(guestPl.Id)}/Items`,
    )
    expect(guestItems.Items.some((it) => it.Id === 'item-dune-2')).toBe(true)

    // 5. 管理员可通过通用 DELETE /emby/Items/{id} 删除播放列表
    await loginAsDemo('admin')
    await expect(
      embyFetch(`/emby/Items/${encodeURIComponent(adminPl.Id)}`, { method: 'DELETE' }),
    ).resolves.toBeUndefined()
  })

  it('用户删除彻底吊销会话 Token/清理在线会话与私有片单，QuickConnect 拦截已禁用账号，且 SyncJobs 默认归属 user-demo-admin', async () => {
    await loginAsDemo('admin')

    // 1. SyncJobs 初始默认归属 user-demo-admin
    const syncJobs = await embyFetch<{ Items: Array<{ Id: string; UserId?: string }> }>(
      '/emby/Sync/Jobs',
    )
    expect(syncJobs.Items.length).toBeGreaterThanOrEqual(2)
    expect(syncJobs.Items.every((j) => j.UserId === 'user-demo-admin')).toBe(true)

    // 2. QuickConnect 对已禁用账号返回 403
    const guestLogin = await loginAsDemo('guest')
    const guestId = guestLogin.User.Id
    const guestToken = guestLogin.AccessToken
    const guestPlaylist = await api.createPlaylist('待清理访客片单', guestId, ['item-dune-2'], 'Video')
    await api.reportPlaying({
      ItemId: 'item-dune-2',
      PositionTicks: 60 * 10_000_000,
      IsPaused: false,
      PlayMethod: 'DirectPlay',
    })

    const qcInit = await embyFetch<{ Code: string; Secret: string }>(
      '/emby/QuickConnect/Initiate',
      { method: 'POST' },
      false,
    )
    await embyFetch(
      `/emby/QuickConnect/Authorize?code=${encodeURIComponent(qcInit.Code)}`,
      { method: 'POST' },
    )

    await loginAsDemo('admin')
    const guestBeforeDisable = await api.getUser(guestId)
    await api.updateUserPolicy(guestId, {
      ...guestBeforeDisable.Policy,
      IsDisabled: true,
    })
    await expect(
      api.authenticateWithQuickConnect(qcInit.Secret),
    ).rejects.toMatchObject({
      status: 403,
    })

    // 3. 删除用户后：其 Token 进入吊销表返回 401、在线会话清空、私有播放列表同步移除
    const sessionsBefore = await api.getSessions()
    expect(sessionsBefore.some((s) => s.UserId === guestId)).toBe(true)

    await api.deleteUser(guestId)

    const sessionsAfter = await api.getSessions()
    expect(sessionsAfter.some((s) => s.UserId === guestId)).toBe(false)
    await expect(api.getItem('user-demo-admin', guestPlaylist.Id)).rejects.toMatchObject({
      status: 404,
    })

    saveAuth({
      accessToken: guestToken,
      userId: guestId,
      serverId: guestLogin.ServerId,
      userName: 'guest',
      isAdmin: false,
      deviceId: 'test-dev',
    })
    await expect(api.getSystemInfo()).rejects.toMatchObject({ status: 401 })
  })

  it('canDemoUserAccessItem 对未传入 user 的私有片单默认拒绝，且子项受限后不锁定片单所有者；全子资源路由与片单成员过滤生效', async () => {
    const guestAuth = await loginAsDemo('guest')
    const guestId = guestAuth.User.Id

    // 1. 先创建包含沙丘 2 与肖申克的救赎的私有片单
    const pl = await api.createPlaylist(
      '访客测试片单',
      guestId,
      ['item-dune-2', 'item-shawshank-redemption'],
      'Video',
    )
    const plDto = await api.getItem(guestId, pl.Id)
    expect(canDemoUserAccessItem(undefined, plDto)).toBe(false)

    // 2. 管理员将 guest 限制为最高 PG-13 (7) 且禁止媒体播放时：
    await loginAsDemo('admin')
    const adminCol = await api.createCollection('测试合集容器', ['item-dune-2'])
    await api.updateUserPolicy(guestId, {
      IsAdministrator: false,
      EnableAllFolders: true,
      EnabledFolders: [],
      MaxParentalRating: 7,
      EnableMediaPlayback: false,
    })

    // TV-14 剧集 (score=8) 在 MaxParentalRating=7 下被拦截，在 MaxParentalRating=8 下放行
    await loginAsDemo('guest')
    const restrictedTv7 = await api.getItems(guestId, { includeItemTypes: 'Series', limit: 50 })
    expect(restrictedTv7.Items.some((s) => s.OfficialRating === 'TV-14')).toBe(false)

    // 即使片单内子项被设为全部 R 级，片单所有者仍可访问自己的片单本身
    const stillAccessiblePl = await api.getItem(guestId, pl.Id)
    expect(stillAccessiblePl.Id).toBe(pl.Id)

    // 片单创建与追加自动剔除无权访问的 R 级条目 (item-shawshank-redemption) 与 BoxSet/Playlist 容器
    const filteredPl = await api.createPlaylist(
      '受限过滤片单',
      guestId,
      ['item-inception', 'item-shawshank-redemption', adminCol.Id, pl.Id],
      'Video',
    )
    await embyFetch(
      `/emby/Playlists/${encodeURIComponent(filteredPl.Id)}/Items?Ids=${encodeURIComponent(`item-shawshank-redemption,${adminCol.Id}`)}`,
      { method: 'POST' },
    )
    const filteredPlItems = await api.getPlaylistItems(filteredPl.Id, guestId)
    expect(filteredPlItems.Items.map((i) => i.Id)).toEqual(['item-inception'])

    // 3. EnableMediaPlayback=false 时拦截 /Sessions/Playing*
    await expect(
      embyFetch('/emby/Sessions/Playing', {
        method: 'POST',
        body: JSON.stringify({
          ItemId: 'item-inception',
          PositionTicks: 10_000_000,
          IsPaused: false,
          PlayMethod: 'DirectPlay',
        }),
      }),
    ).rejects.toMatchObject({ status: 403 })

    // 恢复播放权限但保持 MaxParentalRating=8（放行 TV-14，继续拦截 R / TV-MA）
    await loginAsDemo('admin')
    const allLibs = await api.getVirtualFolders()
    const tvLibId = allLibs.find((l) => l.CollectionType === 'tvshows')?.ItemId || 'lib-tv'
    const adminAudioRes = await api.getItems('user-demo-admin', {
      includeItemTypes: 'Audio',
      recursive: true,
      limit: 1,
    })
    const realAudioId = adminAudioRes.Items[0].Id
    await api.updateUserPolicy(guestId, {
      IsAdministrator: false,
      EnableAllFolders: false,
      EnabledFolders: ['lib-movies', tvLibId],
      MaxParentalRating: 8,
      EnableMediaPlayback: true,
    })

    await loginAsDemo('guest')
    const allowedTv8 = await api.getItems(guestId, { includeItemTypes: 'Series', limit: 50 })
    expect(allowedTv8.Items.some((s) => s.OfficialRating === 'TV-14')).toBe(true)
    expect(allowedTv8.Items.some((s) => s.OfficialRating === 'TV-MA')).toBe(false)

    // 4. R 级电影与未授权音乐库条目在全部子资源端点均返回 403
    const restrictedMovie = 'item-shawshank-redemption'
    await expect(
      embyFetch('/emby/Sessions/Playing', {
        method: 'POST',
        body: JSON.stringify({
          ItemId: restrictedMovie,
          PositionTicks: 10_000_000,
          IsPaused: false,
          PlayMethod: 'DirectPlay',
        }),
      }),
    ).rejects.toMatchObject({ status: 403 })
    await expect(
      embyFetch('/emby/Sessions/Playing/Progress', {
        method: 'POST',
        body: JSON.stringify({
          ItemId: restrictedMovie,
          PositionTicks: 10_000_000,
          IsPaused: false,
          PlayMethod: 'DirectPlay',
        }),
      }),
    ).rejects.toMatchObject({ status: 403 })
    await expect(
      embyFetch('/emby/Sessions/Playing/Stopped', {
        method: 'POST',
        body: JSON.stringify({
          ItemId: restrictedMovie,
          PositionTicks: 10_000_000,
        }),
      }),
    ).rejects.toMatchObject({ status: 403 })
    await expect(api.searchRemoteSubtitles(restrictedMovie, 'chi')).rejects.toMatchObject({
      status: 403,
    })
    await expect(api.getItemImages(restrictedMovie)).rejects.toMatchObject({ status: 403 })
    await expect(api.hideFromResume(guestId, restrictedMovie)).rejects.toMatchObject({
      status: 403,
    })
    await expect(
      embyFetch(`/emby/Users/${guestId}/Items/${restrictedMovie}/Rating?Likes=true`, {
        method: 'POST',
      }),
    ).rejects.toMatchObject({ status: 403 })
    await expect(api.toggleFavorite(guestId, restrictedMovie, false)).rejects.toMatchObject({
      status: 403,
    })
    await expect(api.togglePlayed(guestId, restrictedMovie, false)).rejects.toMatchObject({
      status: 403,
    })
    await expect(api.getLocalTrailers(guestId, restrictedMovie)).rejects.toMatchObject({
      status: 403,
    })
    await expect(api.getSpecialFeatures(guestId, restrictedMovie)).rejects.toMatchObject({
      status: 403,
    })
    await expect(api.getAudioLyrics(realAudioId)).rejects.toMatchObject({ status: 403 })
    await expect(
      embyFetch(`/emby/Videos/${restrictedMovie}/ms-1/Attachments`),
    ).rejects.toMatchObject({
      status: 403,
    })
    await expect(embyFetch(`/emby/Videos/${restrictedMovie}/index.bif`)).rejects.toMatchObject({
      status: 403,
    })
    await expect(api.getThumbnailSet(restrictedMovie)).rejects.toMatchObject({ status: 403 })
  })

  it('DeleteInfo 与单条目删除严格校验虚拟非磁盘类型、剧集后代权限，并同步清理 libraryItems 与孤立项引用', async () => {
    await loginAsDemo('admin')
    const boxSet = await api.createCollection('待测虚拟合集', ['item-dune-2'])

    // 1. 管理员查看虚拟容器 DeleteInfo 返回空物理路径数组
    const boxSetDeleteInfo = await api.getItemDeleteInfo(boxSet.Id)
    expect(boxSetDeleteInfo.Paths).toEqual([])

    // 2. 找出一部包含分集的剧集并将其中一集打上受限标签，验证非管理员无法整部级联删除
    const adminSeriesList = await api.getItems('user-demo-admin', {
      includeItemTypes: 'Series',
      limit: 10,
    })
    const targetSeries = adminSeriesList.Items[0]
    expect(targetSeries).toBeDefined()
    const seriesEps = await api.getEpisodes(targetSeries.Id, 'user-demo-admin')
    expect(seriesEps.Items.length).toBeGreaterThan(0)
    await api.updateItemMetadata(seriesEps.Items[0].Id, {
      Tags: ['restricted-ep-tag'],
    })

    const guestUser = await api.getUser('user-demo-guest')
    await api.updateUserPolicy(guestUser.Id, {
      IsAdministrator: false,
      EnableAllFolders: true,
      EnabledFolders: [],
      EnableContentDeletion: true,
      BlockedTags: ['restricted-ep-tag'],
    })

    // 3. 切换为具备 EnableContentDeletion 的普通用户：禁止删除虚拟 BoxSet 及含受限分集的整部 Series
    await loginAsDemo('guest')
    await expect(api.getItemDeleteInfo(boxSet.Id)).rejects.toMatchObject({ status: 403 })
    await expect(api.deleteItem(boxSet.Id)).rejects.toMatchObject({ status: 403 })
    await expect(api.getItemDeleteInfo(targetSeries.Id)).rejects.toMatchObject({ status: 403 })
    await expect(api.deleteItem(targetSeries.Id)).rejects.toMatchObject({ status: 403 })

    // 4. 管理员删除 BoxSet 与清理孤立记录时同步清理 libraryItems
    await loginAsDemo('admin')
    await api.deleteItem(boxSet.Id)
    const collectionsAfter = await embyFetch<{ Items: Array<{ Id: string }> }>(
      '/emby/Collections?UserId=user-demo-admin',
    )
    expect(collectionsAfter.Items.some((c) => c.Id === boxSet.Id)).toBe(false)

    const colWithOrphan = await api.createCollection('含孤立项合集', ['item-inception'])
    const cleanRes = await embyFetch<{ Deleted: number }>('/api/admin/governance/orphans/cleanup', {
      method: 'POST',
      body: JSON.stringify({ ItemIds: ['item-inception'] }),
    })
    expect(cleanRes.Deleted).toBe(1)
    const colItemsAfterOrphan = await api.getCollectionItems(colWithOrphan.Id, 'user-demo-admin')
    expect(colItemsAfterOrphan.Items.some((i) => i.Id === 'item-inception')).toBe(false)
  })

  it('支持 DELETE /emby/Videos/ActiveEncodings、ForgotPassword/Pin 真实清空目标用户密码，以及 POST /emby/Playlists 写入 ParentId 与鉴权校验', async () => {
    const { demoFetch } = await import('../mockServer')

    // 1. 未认证调用 ActiveEncodings 与 Playlists 必须 401
    clearAuth()
    await expect(
      demoFetch('/emby/Videos/ActiveEncodings?DeviceId=dev-1', { method: 'DELETE' }, false),
    ).rejects.toMatchObject({ status: 401 })
    await expect(
      demoFetch('/emby/Playlists', { method: 'POST', body: JSON.stringify({ Name: 'Anon' }) }, false),
    ).rejects.toMatchObject({ status: 401 })

    // 2. 登录管理员后 ActiveEncodings 返回 undefined；为 guest 设置密码后通过 ForgotPassword + Pin 重置
    const adminAuth = await loginAsDemo('admin')
    await expect(
      api.stopActiveEncodings({ deviceId: 'dev-demo-1', playSessionId: 'ps-demo-1' }),
    ).resolves.toBeUndefined()

    await api.updateUserPassword('user-demo-guest', { NewPw: 'GuestSecret88!' })
    const guestBeforeReset = await api.getUser('user-demo-guest')
    expect(guestBeforeReset.HasPassword).toBe(true)

    clearAuth()
    await expect(api.authenticateByName('guest', '')).rejects.toMatchObject({ status: 401 })

    await api.forgotPassword('guest')
    const pinResetRes = await api.forgotPasswordPin('A1B2C3')
    expect(pinResetRes.Success).toBe(true)
    expect(pinResetRes.UsersReset).toEqual(['guest'])

    // 重置后 guest 密码已清空，可无密码直接登录且 HasPassword 为 false
    const guestAuth = await loginAsDemo('guest')
    expect(guestAuth.User.HasPassword).toBe(false)

    // 3. guest 冒充 adminId 创建播放列表被 403 拦截；创建自身播放列表自动写入 ParentId = guestId
    await expect(
      api.createPlaylist('越权片单', adminAuth.User.Id, ['item-dune-2'], 'Video'),
    ).rejects.toMatchObject({ status: 403 })

    const guestPl = await api.createPlaylist('访客片单', guestAuth.User.Id, ['item-dune-2'], 'Video')
    const guestPlDto = await api.getItem(guestAuth.User.Id, guestPl.Id)
    expect(guestPlDto.ParentId).toBe(guestAuth.User.Id)
  })

  it('H-09 / M-01 / M-09 / L-08: 插件默认 base_url 与协议降级清密钥、LiveTV 非管理员映射 ProviderId 校验、远端字幕与 CameraUploads 仅管理员及多版本 MediaSourceId、AdminOnly 通知隔离与停用字幕源过滤', async () => {
    await loginAsDemo('admin')

    // ---- 1. H-09: 默认 base_url 注入、空串重置与 HTTPS->HTTP 协议降级清空密钥 ----
    // 1a) TMDB 默认无 base_url 字段：修改到第三方域名且传 ******** 时必须识别出与默认 https://api.themoviedb.org/3 不同并清空 ApiKey
    await api.updatePluginConfiguration('ambra.metadata.tmdb', {
      Enabled: true,
      Priority: 10,
      ApiKey: '********',
      base_url: 'https://tmdb-mirror.example.org/3',
    })
    const tmdbAfterHostChange = await api.getPluginConfiguration('ambra.metadata.tmdb')
    expect(tmdbAfterHostChange.ApiKey || '').toBe('')

    // 在新镜像上配置新密钥，随后传 base_url: '' 重置回官方默认域名 -> 因域名变化再次清空密钥且 base_url 恢复默认
    await api.updatePluginConfiguration('ambra.metadata.tmdb', {
      Enabled: true,
      Priority: 10,
      ApiKey: 'mirror-only-key',
      base_url: 'https://tmdb-mirror.example.org/3',
    })
    expect((await api.getPluginConfiguration('ambra.metadata.tmdb')).ApiKey).toBe('********')

    await api.updatePluginConfiguration('ambra.metadata.tmdb', {
      Enabled: true,
      Priority: 10,
      ApiKey: '********',
      base_url: '',
    })
    const tmdbReset = await api.getPluginConfiguration('ambra.metadata.tmdb')
    expect(tmdbReset.base_url).toBe('https://api.themoviedb.org/3')
    expect(tmdbReset.ApiKey || '').toBe('')

    // 1b) HTTPS -> HTTP 同域名协议降级同样清空未重新输入的密钥
    await api.updatePluginConfiguration('ambra.builtin.subhd', {
      enabled: true,
      Enabled: true,
      priority: 35,
      base_url: 'https://subhd.tv',
      token: 'subhd-https-token',
      cookie: 'subhd-https-cookie',
    })
    expect((await api.getPluginConfiguration('ambra.builtin.subhd')).token).toBe('********')

    await api.updatePluginConfiguration('ambra.builtin.subhd', {
      enabled: true,
      Enabled: true,
      priority: 35,
      base_url: 'http://subhd.tv',
      token: '********',
      cookie: '********',
    })
    const subhdDowngraded = await api.getPluginConfiguration('ambra.builtin.subhd')
    expect(subhdDowngraded.token).toBe('')
    expect(subhdDowngraded.cookie).toBe('')

    // ---- 2. M-01: ChannelMappingOptions 返回默认 ProviderId；ChannelMappings 仅在单 EPG 源时允许空 ProviderId ----
    await api.updateUserPolicy('user-demo-guest', {
      IsAdministrator: false,
      EnableAllFolders: true,
      EnabledFolders: [],
      EnableLiveTvAccess: true,
      EnableLiveTvManagement: true,
    })
    await loginAsDemo('guest')

    // 单 EPG 源时：非管理员 DVR 管理员可不传 providerId 获取映射选项（响应含 ProviderId），且空 ProviderId 保存自动默认
    const mapOptsSingle = await api.getChannelMappings('')
    expect(mapOptsSingle.ProviderId).toBe('epg-demo-01')
    const channels = await api.getLiveTvChannels(10)
    const firstChId = channels.Items[0].Id
    const savedSingle = await api.setChannelMapping({
      ProviderId: '',
      TunerChannelId: firstChId,
      ProviderChannelId: 'xmltv-custom-1',
    })
    expect(savedSingle.ProviderId).toBe('epg-demo-01')

    // 添加第 2 个 EPG 源后：POST /emby/LiveTv/ChannelMappings 传空 ProviderId 必须抛 400
    await loginAsDemo('admin')
    const secondProv = await api.addListingProvider({
      Type: 'xmltv',
      Path: 'https://epg.example.com/second.xml',
    })
    await loginAsDemo('guest')
    await expect(
      api.setChannelMapping({
        ProviderId: '',
        TunerChannelId: firstChId,
        ProviderChannelId: 'xmltv-custom-2',
      }),
    ).rejects.toMatchObject({ status: 400 })
    // 显式携带 ProviderId 则成功
    const savedExplicit = await api.setChannelMapping({
      ProviderId: secondProv.Id,
      TunerChannelId: firstChId,
      ProviderChannelId: 'xmltv-custom-2',
    })
    expect(savedExplicit.ProviderId).toBe(secondProv.Id)

    // ---- 3. M-09: 非管理员禁止访问 RemoteSearch/Subtitles (GET/POST) 与 Devices/CameraUploads；多版本遵循 MediaSourceId ----
    await expect(api.searchRemoteSubtitles('item-dune-2', 'chi')).rejects.toMatchObject({
      status: 403,
    })
    await expect(api.downloadRemoteSubtitle('item-dune-2', 'sub-1')).rejects.toMatchObject({
      status: 403,
    })
    await expect(embyFetch('/emby/Devices/CameraUploads?DeviceId=dev-1')).rejects.toMatchObject({
      status: 403,
    })
    await expect(
      embyFetch('/emby/Devices/CameraUploads?DeviceId=dev-1&Name=a.jpg', { method: 'POST' }),
    ).rejects.toMatchObject({ status: 403 })

    // 管理员合并两个条目生成多版本 MediaSources，验证 ?MediaSourceId= 精准作用于第 2 个版本且未知 MediaSourceId 抛 404
    const adminAuth = await loginAsDemo('admin')
    await api.mergeItemVersions(['item-dune-2', 'item-oppenheimer'])
    const mergedItem = await api.getItem(adminAuth.User.Id, 'item-dune-2')
    expect((mergedItem.MediaSources || []).length).toBeGreaterThanOrEqual(2)
    const ms1Id = mergedItem.MediaSources![0].Id
    const ms2Id = mergedItem.MediaSources![1].Id
    const ms1SubsBefore = (mergedItem.MediaSources![0].MediaStreams || []).filter(
      (s) => s.Type === 'Subtitle',
    ).length
    const ms2SubsBefore = (mergedItem.MediaSources![1].MediaStreams || []).filter(
      (s) => s.Type === 'Subtitle',
    ).length

    await expect(
      api.uploadSubtitle(
        'item-dune-2',
        { Language: 'eng', Format: 'srt', Data: 'MQ==' },
        'ms-does-not-exist',
      ),
    ).rejects.toMatchObject({ status: 404 })

    await api.uploadSubtitle(
      'item-dune-2',
      { Language: 'eng', Format: 'srt', Data: 'MQ==' },
      ms2Id,
    )
    await api.downloadRemoteSubtitle('item-dune-2', 'remote-v2-sub', ms2Id)

    const afterAdd = await api.getItem(adminAuth.User.Id, 'item-dune-2')
    const ms1AfterAdd = afterAdd.MediaSources!.find((m) => m.Id === ms1Id)!
    const ms2AfterAdd = afterAdd.MediaSources!.find((m) => m.Id === ms2Id)!
    expect((ms1AfterAdd.MediaStreams || []).filter((s) => s.Type === 'Subtitle')).toHaveLength(
      ms1SubsBefore,
    )
    const ms2SubsAfterAdd = (ms2AfterAdd.MediaStreams || []).filter((s) => s.Type === 'Subtitle')
    expect(ms2SubsAfterAdd).toHaveLength(ms2SubsBefore + 2)

    // 删除 ms2 新增的最后一条外挂字幕，不影响 ms1
    const addedSubIdx = ms2SubsAfterAdd[ms2SubsAfterAdd.length - 1].Index
    await api.deleteSubtitle('item-dune-2', addedSubIdx, ms2Id)
    const afterDel = await api.getItem(adminAuth.User.Id, 'item-dune-2')
    expect(
      (afterDel.MediaSources!.find((m) => m.Id === ms2Id)!.MediaStreams || []).filter(
        (s) => s.Type === 'Subtitle',
      ),
    ).toHaveLength(ms2SubsBefore + 1)

    // ---- 4. L-08: 通知 Url 安全校验、AdminOnly 隔离，以及停用字幕插件严格过滤 ----
    await expect(
      api.sendAdminNotification({ Name: 'XSS', Url: 'javascript:alert(1)' }),
    ).rejects.toMatchObject({ status: 400 })
    await expect(
      api.sendAdminNotification({ Name: 'DataURI', Url: 'data:text/html,<h1>x</h1>' }),
    ).rejects.toMatchObject({ status: 400 })
    await expect(
      api.sendAdminNotification({ Name: 'ProtoRel', Url: '//evil.example.com/phish' }),
    ).rejects.toMatchObject({ status: 400 })

    // 默认无 UserId 的管理端通知 AdminOnly=true（仅管理员可见）；显式 AdminOnly=false 的全站广播所有用户可见
    const adminOnlyNotif = await api.sendAdminNotification({
      Name: '仅管理员告警',
      Url: '/admin',
      Level: 'Error',
    })
    expect(adminOnlyNotif.AdminOnly).toBe(true)

    const publicBroadcast = await api.sendAdminNotification({
      Name: '全员维护通知',
      Url: 'https://status.example.com',
      Level: 'Warning',
      AdminOnly: false,
    })

    const adminNotifs = await api.getNotifications(adminAuth.User.Id)
    expect(adminNotifs.Notifications.some((n) => n.Id === adminOnlyNotif.Id)).toBe(true)

    const guestAuth = await loginAsDemo('guest')
    const guestNotifs = await api.getNotifications(guestAuth.User.Id)
    expect(guestNotifs.Notifications.some((n) => n.Id === adminOnlyNotif.Id)).toBe(false)
    expect(guestNotifs.Notifications.some((n) => n.Id === publicBroadcast.Id)).toBe(true)
    const guestSummary = await api.getNotificationsSummary(guestAuth.User.Id)
    expect(guestSummary.MaxUnreadNotificationLevel).toBe('Warning')

    // L-08 远端字幕插件严格过滤：关闭所有 4 个内置在线源时，仅 chinese-variant 启用则返回 1 条示例；全部字幕插件停用则返回 []
    await loginAsDemo('admin')
    await api.updatePluginConfiguration('ambra.builtin.subhd', { enabled: false, Enabled: false })
    const fallbackSubs = await api.searchRemoteSubtitles('item-dune-2', 'chi')
    expect(fallbackSubs).toHaveLength(1)

    await api.updatePluginConfiguration('ambra.subtitle.chinese-variant', {
      enabled: false,
      Enabled: false,
    })
    const emptySubs = await api.searchRemoteSubtitles('item-dune-2', 'chi')
    expect(emptySubs).toEqual([])
  })

  it('v0.18.0 Cloud Mounts, Smart Playlists & Photo Shares 严格对齐 Go 后端 JSON 契约', async () => {
    await loginAsDemo('admin')

    // 1. Cloud Mounts: { mounts } wrapper, snake_case fields, masked secrets, { entries }, lowercase sync stats
    const rawMountsRes = await embyFetch<{ mounts: Array<{ id: string; password?: string; token?: string }> }>(
      '/api/admin/cloud-mounts',
    )
    expect(Array.isArray(rawMountsRes.mounts)).toBe(true)
    expect(rawMountsRes.mounts[0].id).toBe('mount-demo-alist')
    expect(rawMountsRes.mounts[0].password).toBe('********')
    expect(rawMountsRes.mounts[0].token).toBe('********')

    const mounts = await api.getCloudMounts()
    expect(mounts.length).toBeGreaterThanOrEqual(1)
    expect(mounts[0].base_url).toBe('https://alist.demo.local')

    const createdMount = await api.saveCloudMount({
      name: 'Test WebDAV',
      provider: 'webdav',
      enabled: false,
      base_url: 'https://dav.demo.local',
      remote_path: '/Movies',
      local_strm_dir: '/media/strm/dav',
      password: 'secret',
    })
    expect(createdMount.id).toBeTruthy()
    expect(createdMount.password).toBe('********')

    const rawBrowse = await embyFetch<{ entries: Array<{ name: string; path: string; is_dir: boolean }> }>(
      '/api/admin/cloud-mounts/browse',
      {
        method: 'POST',
        body: JSON.stringify({ provider: 'webdav', base_url: 'https://dav.demo.local', path: '/' }),
      },
    )
    expect(Array.isArray(rawBrowse.entries)).toBe(true)
    expect(rawBrowse.entries[0]).toMatchObject({ name: 'Movies', path: '/Movies', is_dir: true })

    const syncStats = await api.syncCloudMount(createdMount.id)
    expect(syncStats).toMatchObject({
      created: expect.any(Number),
      updated: expect.any(Number),
      removed: expect.any(Number),
      skipped: expect.any(Number),
      errors: expect.any(Number),
    })

    // 2. Smart Playlists: { Items, TotalRecordCount } wrapper, singular Rule, Unix-second timestamps
    const rawSmartRes = await embyFetch<{ Items: Array<{ Id: string; Rule: unknown; CreatedAt: number }>; TotalRecordCount: number }>(
      '/api/smart-playlists',
    )
    expect(Array.isArray(rawSmartRes.Items)).toBe(true)
    expect(rawSmartRes.TotalRecordCount).toBe(rawSmartRes.Items.length)
    expect(typeof rawSmartRes.Items[0].CreatedAt).toBe('number')
    expect(rawSmartRes.Items[0].Rule).toBeTruthy()

    const createdSp = await api.saveSmartPlaylist({
      Name: 'Top Audio',
      Rule: { MediaTypes: ['Audio'], Limit: 10 },
    })
    expect(createdSp.Rule.MediaTypes).toEqual(['Audio'])
    expect(typeof createdSp.CreatedAt).toBe('number')
    const spItems = await api.getSmartPlaylistItems(createdSp.Id)
    expect(Array.isArray(spItems.Items)).toBe(true)

    // 3. Photo Shares: { Items, TotalRecordCount }, Name + ExpiresHours, Unix-second timestamps, { Share, Items } + X-Share-Password
    const rawSharesRes = await embyFetch<{ Items: Array<{ Token: string; Name: string; CreatedAt: number }>; TotalRecordCount: number }>(
      '/api/photo-shares',
    )
    expect(Array.isArray(rawSharesRes.Items)).toBe(true)
    expect(rawSharesRes.TotalRecordCount).toBe(rawSharesRes.Items.length)
    expect(typeof rawSharesRes.Items[0].CreatedAt).toBe('number')

    const createdShare = await api.createPhotoShare({
      Name: 'Protected Trip',
      ParentId: 'lib-photos',
      ExpiresHours: 24,
      Password: 'pw123',
    })
    expect(createdShare.Name).toBe('Protected Trip')
    expect(createdShare.HasPassword).toBe(true)
    expect(typeof createdShare.ExpiresAt).toBe('number')

    // Missing/wrong password returns 401 with { RequiresPassword: true }
    await expect(api.getPublicPhotoShare(createdShare.Token)).rejects.toMatchObject({
      status: 401,
      data: { RequiresPassword: true },
    })

    // Correct password via X-Share-Password returns { Share, Items, TotalRecordCount }
    const unlocked = await api.getPublicPhotoShare(createdShare.Token, 'pw123')
    expect(unlocked.Share.Token).toBe(createdShare.Token)
    expect(unlocked.Share.Name).toBe('Protected Trip')
    expect(Array.isArray(unlocked.Items)).toBe(true)
    expect(unlocked.TotalRecordCount).toBe(unlocked.Items.length)
  })
})
