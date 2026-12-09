import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Route, Routes, useLocation } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { saveAuth } from '../../api/client'
import { AddToCollectionModal } from '../../components/media/AddToCollectionModal'
import { AudioPlayerProvider } from '../../context/AudioPlayerContext'
import { AuthProvider, useAuth } from '../../context/AuthContext'
import { loadPlaybackPrefs } from '../../player/playbackPrefs'
import { canEditPlaylist, CollectionsPage } from '../CollectionsPage'
import { LibraryPage } from '../LibraryPage'
import { PlayerPage } from '../PlayerPage'
import { ProfilePage } from '../ProfilePage'

function jsonRes(data: unknown, status = 200) {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: new Headers({ 'content-type': 'application/json' }),
    json: async () => data,
    text: async () => JSON.stringify(data),
  } as Response
}

function emptyRes(status = 204) {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: new Headers(),
    json: async () => undefined,
    text: async () => '',
  } as Response
}

function LocationProbe() {
  const loc = useLocation()
  return <div data-testid="location-probe">{`${loc.pathname}${loc.search}`}</div>
}

function LogoutTrigger() {
  const { logout } = useAuth()
  return (
    <button type="button" onClick={logout}>
      触发退出
    </button>
  )
}

function renderWithProviders(ui: React.ReactNode, initialEntries: string[]) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  return render(
    <QueryClientProvider client={qc}>
      <AuthProvider>
        <MemoryRouter initialEntries={initialEntries}>{ui}</MemoryRouter>
      </AuthProvider>
    </QueryClientProvider>,
  )
}

describe('Batch 3B Web UI 功能测试 (P1-3 / P1-4 / P1-6 / P2-3)', () => {
  beforeEach(() => {
    localStorage.clear()
    saveAuth({
      accessToken: 'tok-batch3b',
      userId: 'u-1',
      serverId: 'srv-1',
      userName: 'Alice',
      isAdmin: false,
      deviceId: 'dev-batch3b',
    })
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => undefined)
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('ProfilePage：修改密码、持久化本地播放偏好，以及 logout 调用 /emby/Sessions/Logout', async () => {
    const user = userEvent.setup()
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input)
      const method = (init?.method || 'GET').toUpperCase()
      if (url === '/emby/Users/u-1' && method === 'GET') {
        return jsonRes({
          Id: 'u-1',
          Name: 'Alice',
          ServerId: 'srv-1',
          Policy: { IsAdministrator: false },
        })
      }
      if (url === '/emby/Users/u-1/Password' && method === 'POST') {
        return emptyRes(204)
      }
      if (url === '/emby/Sessions/Logout' && method === 'POST') {
        return emptyRes(204)
      }
      return jsonRes({})
    })

    renderWithProviders(
      <Routes>
        <Route
          path="/profile"
          element={
            <>
              <ProfilePage />
              <LogoutTrigger />
            </>
          }
        />
      </Routes>,
      ['/profile'],
    )

    expect(await screen.findByText('个人中心')).toBeInTheDocument()
    expect(screen.getByText('Alice')).toBeInTheDocument()

    // 切换本地自动连播偏好并验证 localStorage 持久化
    const autoNextSwitch = screen.getByRole('switch', { name: '剧集自动连播下一集' })
    expect(autoNextSwitch).toHaveAttribute('aria-checked', 'true')
    await user.click(autoNextSwitch)
    expect(autoNextSwitch).toHaveAttribute('aria-checked', 'false')
    expect(loadPlaybackPrefs().autoPlayNextEpisode).toBe(false)

    // 修改密码表单校验与提交
    await user.type(screen.getByLabelText('当前密码'), 'old123')
    await user.type(screen.getByLabelText('新密码'), 'new456')
    await user.type(screen.getByLabelText('确认新密码'), 'mismatch')
    await user.click(screen.getByRole('button', { name: '保存新密码' }))
    expect(await screen.findByText('两次输入的新密码不一致')).toBeInTheDocument()

    await user.clear(screen.getByLabelText('确认新密码'))
    await user.type(screen.getByLabelText('确认新密码'), 'new456')
    await user.click(screen.getByRole('button', { name: '保存新密码' }))

    await waitFor(() => {
      expect(
        fetchSpy.mock.calls.some(
          ([u, init]) =>
            String(u) === '/emby/Users/u-1/Password' &&
            (init as RequestInit)?.method === 'POST' &&
            String((init as RequestInit)?.body).includes('"NewPw":"new456"'),
        ),
      ).toBe(true)
    })
    expect(await screen.findByText(/登录密码已修改成功/)).toBeInTheDocument()

    // 验证真实退出登录调用 /emby/Sessions/Logout
    await user.click(screen.getByRole('button', { name: '触发退出' }))
    await waitFor(() => {
      expect(
        fetchSpy.mock.calls.some(
          ([u, init]) =>
            String(u) === '/emby/Sessions/Logout' && (init as RequestInit)?.method === 'POST',
        ),
      ).toBe(true)
    })
  })

  it('CollectionsPage：非管理员隐藏新建合集，管理员打开新建合集弹窗提交 POST /emby/Collections', async () => {
    const user = userEvent.setup()
    const createdCollections: Array<{ Id: string; Name: string; Type: string }> = []

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input)
      const method = (init?.method || 'GET').toUpperCase()
      if (url === '/emby/Users/u-1') {
        return jsonRes({ Id: 'u-1', Name: 'Alice', Policy: { IsAdministrator: false } })
      }
      if (url === '/emby/Users/u-admin') {
        return jsonRes({ Id: 'u-admin', Name: 'Admin', Policy: { IsAdministrator: true } })
      }
      if (
        (url.startsWith('/emby/Users/u-1/Items') || url.startsWith('/emby/Users/u-admin/Items')) &&
        url.includes('IncludeItemTypes=BoxSet')
      ) {
        return jsonRes({ Items: createdCollections, TotalRecordCount: createdCollections.length })
      }
      if (
        (url.startsWith('/emby/Users/u-1/Items') || url.startsWith('/emby/Users/u-admin/Items')) &&
        url.includes('IncludeItemTypes=Playlist')
      ) {
        return jsonRes({ Items: [], TotalRecordCount: 0 })
      }
      if (url.startsWith('/emby/Collections') && method === 'POST') {
        const body = JSON.parse(String(init?.body || '{}'))
        const created = { Id: 'col-99', Name: body.Name, Type: 'BoxSet' }
        createdCollections.push(created)
        return jsonRes({ Id: created.Id, Name: created.Name })
      }
      return jsonRes({})
    })

    const { unmount } = renderWithProviders(
      <Routes>
        <Route path="/collections" element={<CollectionsPage />} />
        <Route path="/collections/:id" element={<CollectionsPage />} />
      </Routes>,
      ['/collections'],
    )

    expect(await screen.findByText('合集与播放列表')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '新建合集' })).not.toBeInTheDocument()
    unmount()

    saveAuth({
      accessToken: 'tok-batch3b-admin',
      userId: 'u-admin',
      serverId: 'srv-1',
      userName: 'Admin',
      isAdmin: true,
      deviceId: 'dev-batch3b-admin',
    })

    renderWithProviders(
      <Routes>
        <Route path="/collections" element={<CollectionsPage />} />
        <Route path="/collections/:id" element={<CollectionsPage />} />
      </Routes>,
      ['/collections'],
    )

    await user.click(await screen.findByRole('button', { name: '新建合集' }))
    const nameInput = await screen.findByPlaceholderText('例如：诺兰科幻三部曲')
    await user.type(nameInput, '科幻经典合集')
    await user.click(screen.getByRole('button', { name: '创建' }))

    await waitFor(() => {
      expect(
        fetchSpy.mock.calls.some(
          ([u, init]) =>
            String(u).startsWith('/emby/Collections') &&
            (init as RequestInit)?.method === 'POST' &&
            String((init as RequestInit)?.body).includes('科幻经典合集'),
        ),
      ).toBe(true)
    })
    expect(await screen.findByText('已创建合集「科幻经典合集」')).toBeInTheDocument()
  })

  it('LibraryPage：从 URL searchParams 读取 genre/year/tag 并传递到 getItems 请求', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url === '/emby/Users/u-1') {
        return jsonRes({ Id: 'u-1', Name: 'Alice', Policy: { IsAdministrator: false } })
      }
      if (url === '/emby/Users/u-1/Items/lib-movies') {
        return jsonRes({ Id: 'lib-movies', Name: '电影库', Type: 'CollectionFolder' })
      }
      if (url.startsWith('/emby/Genres')) {
        return jsonRes({ Items: [{ Id: 'g1', Name: '科幻' }], TotalRecordCount: 1 })
      }
      if (url.startsWith('/emby/Years')) {
        return jsonRes({ Items: [{ Id: 'y1', Name: '2024' }], TotalRecordCount: 1 })
      }
      if (url.startsWith('/emby/Tags')) {
        return jsonRes({ Items: [{ Id: 't1', Name: '豆瓣Top250' }], TotalRecordCount: 1 })
      }
      if (url.startsWith('/emby/Users/u-1/Items?')) {
        return jsonRes({
          Items: [{ Id: 'm1', Name: '沙丘 2', Type: 'Movie', ProductionYear: 2024 }],
          TotalRecordCount: 1,
        })
      }
      return jsonRes({})
    })

    renderWithProviders(
      <Routes>
        <Route path="/library/:id" element={<LibraryPage />} />
      </Routes>,
      ['/library/lib-movies?genre=%E7%A7%91%E5%B9%BB&year=2024&tag=%E8%B1%86%E7%93%A3Top250'],
    )

    expect(await screen.findByText('沙丘 2')).toBeInTheDocument()

    const itemReq = fetchSpy.mock.calls.find(([u]) =>
      String(u).startsWith('/emby/Users/u-1/Items?'),
    )
    expect(itemReq).toBeDefined()
    const reqUrl = new URL(String(itemReq?.[0]), 'http://localhost')
    expect(reqUrl.searchParams.get('Genres')).toBe('科幻')
    expect(reqUrl.searchParams.get('Years')).toBe('2024')
    expect(reqUrl.searchParams.get('Tags')).toBe('豆瓣Top250')
  })

  it('PlayerPage：M 键静音切换、ArrowDown 归零同步静音、剧集播完展示 8 秒下一集倒计时浮层', async () => {
    const user = userEvent.setup()

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url === '/emby/Users/u-1') {
        return jsonRes({ Id: 'u-1', Name: 'Alice', Policy: { IsAdministrator: false } })
      }
      if (url === '/emby/Users/u-1/Items/ep-1') {
        return jsonRes({
          Id: 'ep-1',
          Name: '第一集：起点',
          Type: 'Episode',
          SeriesId: 'series-1',
          SeriesName: '三体',
          SeasonId: 'season-1',
          ParentIndexNumber: 1,
          IndexNumber: 1,
          RunTimeTicks: 2_400 * 10_000_000,
        })
      }
      if (url.startsWith('/emby/Shows/series-1/Episodes')) {
        return jsonRes({
          Items: [
            {
              Id: 'ep-1',
              Name: '第一集：起点',
              Type: 'Episode',
              ParentIndexNumber: 1,
              IndexNumber: 1,
            },
            {
              Id: 'ep-2',
              Name: '第二集：射手与农场主',
              Type: 'Episode',
              ParentIndexNumber: 1,
              IndexNumber: 2,
            },
          ],
          TotalRecordCount: 2,
        })
      }
      if (url.startsWith('/emby/Items/ep-1/PlaybackInfo')) {
        return jsonRes({
          PlaySessionId: 'sess-ep-1',
          MediaSources: [
            {
              Id: 'src-ep-1',
              Container: 'mp4',
              SupportsDirectPlay: true,
              DirectStreamUrl: '/emby/Videos/ep-1/stream?Static=true&MediaSourceId=src-ep-1',
              MediaStreams: [{ Index: 0, Type: 'Video', Codec: 'h264', Width: 1920, Height: 1080 }],
            },
          ],
        })
      }
      if (url.startsWith('/emby/Sessions/Playing')) {
        return emptyRes(204)
      }
      return jsonRes({})
    })

    const { container } = renderWithProviders(
      <Routes>
        <Route
          path="/play/:id"
          element={
            <>
              <PlayerPage />
              <LocationProbe />
            </>
          }
        />
      </Routes>,
      ['/play/ep-1'],
    )

    // 等待剧集分集列表加载并展示下一集按钮
    expect(await screen.findByLabelText('下一集')).toBeInTheDocument()

    const video = container.querySelector('video') as HTMLVideoElement
    expect(video).toBeTruthy()
    video.volume = 0.1
    video.muted = false

    // M 键切换静音
    fireEvent.keyDown(window, { key: 'm' })
    expect(video.muted).toBe(true)

    // 再按 M 取消静音
    fireEvent.keyDown(window, { key: 'm' })
    expect(video.muted).toBe(false)

    // ArrowDown 音量降至 0 时自动同步 muted = true
    fireEvent.keyDown(window, { key: 'ArrowDown' })
    expect(video.volume).toBe(0)
    expect(video.muted).toBe(true)

    // 触发视频播放结束 -> 显示 8 秒自动连播下一集浮层
    fireEvent.ended(video)
    expect(await screen.findByText('即将播放下一集')).toBeInTheDocument()
    expect(screen.getByText(/S01E02 第二集：射手与农场主/)).toBeInTheDocument()
    expect(screen.getByText('8 秒后自动播放')).toBeInTheDocument()

    // 点击「立即播放」跳转到 /play/ep-2
    await user.click(screen.getByRole('button', { name: '立即播放' }))
    await waitFor(() => {
      expect(screen.getByTestId('location-probe')).toHaveTextContent('/play/ep-2')
    })
  })

  it('CollectionsPage：非管理员查看他人公开播放列表时隐藏删除、排序与移除按钮，查看自有播放列表时正常展示', async () => {
    const user = userEvent.setup()
    saveAuth({
      accessToken: 'tok-uuid-user',
      userId: '11111111-2222-3333-4444-555555555555',
      serverId: 'srv-1',
      userName: 'Alice',
      isAdmin: false,
      deviceId: 'dev-batch3b',
    })

    const publicOtherPl = {
      Id: 'pl-public-other',
      Name: '公共精选片单',
      Type: 'Playlist',
      ParentId: '99999999999999999999999999999999',
      ChildCount: 2,
    }
    const ownedPl = {
      Id: 'pl-owned',
      Name: '我的私人片单',
      Type: 'Playlist',
      ParentId: '11111111222233334444555555555555',
      ChildCount: 2,
    }
    const sampleMembers = [
      { Id: 'm-1', PlaylistItemId: 'pe-1', Name: '星际穿越', Type: 'Movie' },
      { Id: 'm-2', PlaylistItemId: 'pe-2', Name: '盗梦空间', Type: 'Movie' },
    ]

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url.startsWith('/emby/Users/11111111-2222-3333-4444-555555555555') && !url.includes('/Items')) {
        return jsonRes({
          Id: '11111111-2222-3333-4444-555555555555',
          Name: 'Alice',
          Policy: { IsAdministrator: false },
        })
      }
      if (url.includes('IncludeItemTypes=BoxSet')) {
        return jsonRes({ Items: [], TotalRecordCount: 0 })
      }
      if (url.includes('IncludeItemTypes=Playlist')) {
        return jsonRes({ Items: [publicOtherPl, ownedPl], TotalRecordCount: 2 })
      }
      if (url.endsWith('/Items/pl-public-other')) {
        return jsonRes(publicOtherPl)
      }
      if (url.endsWith('/Items/pl-owned')) {
        return jsonRes(ownedPl)
      }
      if (url.includes('/emby/Playlists/pl-public-other/Items') || url.includes('/emby/Playlists/pl-owned/Items')) {
        return jsonRes({ Items: sampleMembers, TotalRecordCount: 2 })
      }
      return jsonRes({})
    })

    const { unmount } = renderWithProviders(
      <Routes>
        <Route path="/collections" element={<CollectionsPage />} />
        <Route path="/collections/:id" element={<CollectionsPage />} />
      </Routes>,
      ['/collections'],
    )

    await user.click(await screen.findByRole('button', { name: /播放列表/ }))
    expect(await screen.findByText('公共精选片单')).toBeInTheDocument()
    expect(screen.getByText('我的私人片单')).toBeInTheDocument()

    // 列表页：非自有公共片单隐藏删除按钮，自有片单（忽略连字符大小写匹配）展示删除按钮
    expect(screen.queryByRole('button', { name: /公共精选片单/ })).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: /我的私人片单/ })).toBeInTheDocument()

    // 进入非自有公共片单详情页：隐藏删除播放列表、上移/下移与移除条目按钮，但保留播放全部
    await user.click(screen.getByText('公共精选片单'))
    expect(await screen.findByText('星际穿越')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '播放全部' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '删除播放列表' })).not.toBeInTheDocument()
    expect(screen.queryByTitle('上移')).not.toBeInTheDocument()
    expect(screen.queryByTitle('下移')).not.toBeInTheDocument()
    expect(screen.queryByTitle('移出列表')).not.toBeInTheDocument()
    unmount()

    // 进入自有片单详情页：正常展示删除、上移/下移与移除按钮
    renderWithProviders(
      <Routes>
        <Route path="/collections/:id" element={<CollectionsPage />} />
      </Routes>,
      ['/collections/pl-owned'],
    )
    expect(await screen.findByText('星际穿越')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '删除播放列表' })).toBeInTheDocument()
    expect(screen.getAllByTitle('上移')).toHaveLength(2)
    expect(screen.getAllByTitle('移出列表')).toHaveLength(2)
  })

  it('M-07: canEditPlaylist 与 AddToCollectionModal 严格按 ParentId 过滤非管理员的播放列表所有权（缺失 ParentId 视为不可编辑）', async () => {
    // 1. 纯函数校验：缺失 ParentId 对非管理员必须返回 false，仅匹配自身 GUID（忽略连字符大小写）或管理员返回 true
    expect(canEditPlaylist({ Id: 'pl-orphan', Name: '无主片单', Type: 'Playlist' }, 'u-1', false)).toBe(
      false,
    )
    expect(canEditPlaylist({ Id: 'pl-orphan', Name: '无主片单', Type: 'Playlist' }, 'u-1', true)).toBe(
      true,
    )
    expect(
      canEditPlaylist(
        { Id: 'pl-other', Name: '他人片单', Type: 'Playlist', ParentId: 'u-other' },
        'u-1',
        false,
      ),
    ).toBe(false)
    expect(
      canEditPlaylist(
        { Id: 'pl-mine', Name: '我的片单', Type: 'Playlist', ParentId: 'U1' },
        'u-1',
        false,
      ),
    ).toBe(true)

    // 2. AddToCollectionModal：普通用户仅展示自身拥有的播放列表，隐藏无 ParentId 或他人拥有的片单
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url === '/emby/Users/u-1') {
        return jsonRes({ Id: 'u-1', Name: 'Alice', Policy: { IsAdministrator: false } })
      }
      if (url.startsWith('/emby/Users/u-1/Items') && url.includes('IncludeItemTypes=Playlist')) {
        return jsonRes({
          Items: [
            { Id: 'pl-no-parent', Name: '系统遗留无主片单', Type: 'Playlist' },
            { Id: 'pl-bob', Name: 'Bob 的公开片单', Type: 'Playlist', ParentId: 'u-bob' },
            { Id: 'pl-alice', Name: 'Alice 的专属片单', Type: 'Playlist', ParentId: 'U1' },
          ],
          TotalRecordCount: 3,
        })
      }
      return jsonRes({})
    })

    renderWithProviders(
      <AddToCollectionModal
        open
        itemIds={['movie-1']}
        itemLabel="沙丘 2"
        onClose={() => undefined}
      />,
    )

    expect(await screen.findByText('Alice 的专属片单')).toBeInTheDocument()
    expect(screen.queryByText('系统遗留无主片单')).not.toBeInTheDocument()
    expect(screen.queryByText('Bob 的公开片单')).not.toBeInTheDocument()
  })

  it('CollectionsPage Play All routes AudioBook playlists to AudioPlayer and excludes Book/Photo/audio when picking firstVideo', async () => {
    const user = userEvent.setup()
    const audioPlaySpy = vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'load').mockImplementation(() => undefined)

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url === '/emby/Users/u-1') {
        return jsonRes({ Id: 'u-1', Name: 'Alice', Policy: { IsAdministrator: false } })
      }
      if (url === '/emby/Users/u-1/Items/pl-audiobook') {
        return jsonRes({ Id: 'pl-audiobook', Name: '有声书清单', Type: 'Playlist' })
      }
      if (url.startsWith('/emby/Playlists/pl-audiobook/Items')) {
        return jsonRes({
          Items: [
            { Id: 'ab-1', Name: '三体有声书', Type: 'AudioBook', MediaType: 'Audio' },
            { Id: 'ab-2', Name: '黑暗森林有声书', Type: 'AudioBook', MediaType: 'Audio' },
          ],
          TotalRecordCount: 2,
        })
      }
      if (url === '/emby/Users/u-1/Items/pl-mixed-video') {
        return jsonRes({ Id: 'pl-mixed-video', Name: '混合片单', Type: 'Playlist' })
      }
      if (url.startsWith('/emby/Playlists/pl-mixed-video/Items')) {
        return jsonRes({
          Items: [
            { Id: 'book-1', Name: '原著小说', Type: 'Book' },
            { Id: 'photo-1', Name: '剧照', Type: 'Photo' },
            { Id: 'ab-mid', Name: '有声导读', Type: 'AudioBook', MediaType: 'Audio' },
            { Id: 'movie-real', Name: '正片电影', Type: 'Movie', MediaType: 'Video' },
          ],
          TotalRecordCount: 4,
        })
      }
      if (url === '/emby/Users/u-1/Items/pl-books-only') {
        return jsonRes({ Id: 'pl-books-only', Name: '纯图文清单', Type: 'Playlist' })
      }
      if (url.startsWith('/emby/Playlists/pl-books-only/Items')) {
        return jsonRes({
          Items: [
            { Id: 'book-only', Name: '电子书', Type: 'Book' },
            { Id: 'photo-only', Name: '照片', Type: 'Photo' },
          ],
          TotalRecordCount: 2,
        })
      }
      return jsonRes({ Items: [], TotalRecordCount: 0 })
    })

    const renderCollectionRoute = (initialPath: string) => {
      const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
      return render(
        <QueryClientProvider client={qc}>
          <AuthProvider>
            <AudioPlayerProvider>
              <MemoryRouter initialEntries={[initialPath]}>
                <Routes>
                  <Route path="/collections/:id" element={<CollectionsPage />} />
                  <Route path="/play/:id" element={<LocationProbe />} />
                </Routes>
              </MemoryRouter>
            </AudioPlayerProvider>
          </AuthProvider>
        </QueryClientProvider>,
      )
    }

    // 1. AudioBook playlist -> plays via AudioPlayer instead of navigating to /play/
    const r1 = renderCollectionRoute('/collections/pl-audiobook')
    expect(await screen.findByText('三体有声书')).toBeInTheDocument()
    audioPlaySpy.mockClear()
    await user.click(screen.getByRole('button', { name: '播放全部' }))
    await waitFor(() => {
      expect(audioPlaySpy).toHaveBeenCalled()
    })
    expect(screen.queryByTestId('location-probe')).not.toBeInTheDocument()
    r1.unmount()

    // 2. Mixed [Book, Photo, AudioBook, Movie] -> skips Book/Photo/AudioBook and navigates to Movie
    const r2 = renderCollectionRoute('/collections/pl-mixed-video')
    expect(await screen.findByText('正片电影')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '播放全部' }))
    expect(await screen.findByTestId('location-probe')).toHaveTextContent(
      '/play/movie-real?playlistId=pl-mixed-video',
    )
    r2.unmount()

    // 3. Pure [Book, Photo] playlist -> must NOT navigate to /play/book-only
    const r3 = renderCollectionRoute('/collections/pl-books-only')
    expect(await screen.findByText('电子书')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '播放全部' }))
    expect(screen.queryByTestId('location-probe')).not.toBeInTheDocument()
    r3.unmount()
  })
})
