import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import Hls from 'hls.js'
import { MemoryRouter, Route, Routes, useLocation, useNavigate } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { saveAuth } from '../../api/client'
import type { BaseItemDto, MediaStream } from '../../api/types'
import { MediaCard } from '../../components/MediaCard'
import { AudioPlayerProvider, useAudioPlayer } from '../../context/AudioPlayerContext'
import { AuthProvider, useAuth } from '../../context/AuthContext'
import { WebSocketContext, type PlaystateCommand } from '../../context/WebSocketContext'
import {
  pickPreferredAudioIndex,
  pickPreferredSubtitleIndex,
  savePlaybackPrefs,
} from '../../player/playbackPrefs'
import { StreamMkvRemuxer } from '../../player/streamMkvRemuxer'
import * as wasmRemuxerMod from '../../player/wasmRemuxer'
import { PlayerPage } from '../PlayerPage'

function jsonRes(data: unknown, status = 200) {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: new Headers({ 'content-type': 'application/json' }),
    json: async () => data,
    text: async () => JSON.stringify(data),
  } as Response
}

function textRes(body: string, status = 200) {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: new Headers({ 'content-type': 'text/vtt; charset=utf-8' }),
    json: async () => ({}),
    text: async () => body,
  } as Response
}

function LocationProbe() {
  const loc = useLocation()
  return <div data-testid="location-probe">{`${loc.pathname}${loc.search}`}</div>
}

describe('PlayerPage P0-3 & P0-7 修复验证', () => {
  beforeEach(() => {
    localStorage.clear()
    saveAuth({
      accessToken: 'tok-player-test',
      userId: 'u-1',
      serverId: 'srv-1',
      userName: 'Tester',
      isAdmin: true,
      deviceId: 'dev-test',
    })
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => undefined)
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('点击「关闭字幕」后保持字幕关闭不回弹，且不触发多余的 Stopped/Playing 上报，同时缺失 DeliveryUrl 时回退到无 /0/ 的字幕 URL', async () => {
    const user = userEvent.setup()

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url === '/emby/Users/u-1') {
        return jsonRes({
          Id: 'u-1',
          Name: 'Tester',
          ServerId: 'srv-1',
          Policy: { IsAdministrator: true },
        })
      }
      if (url === '/emby/Users/u-1/Items/movie-1') {
        return jsonRes({
          Id: 'movie-1',
          Name: '测试电影',
          Type: 'Movie',
          RunTimeTicks: 3_600 * 10_000_000,
          UserData: {
            Played: false,
            PlaybackPositionTicks: 120 * 10_000_000,
          },
        })
      }
      if (url.startsWith('/emby/Items/movie-1/PlaybackInfo')) {
        return jsonRes({
          PlaySessionId: 'sess-1',
          MediaSources: [
            {
              Id: 'src-1',
              Container: 'mp4',
              SupportsDirectPlay: true,
              DirectStreamUrl: '/emby/Videos/movie-1/stream?Static=true&MediaSourceId=src-1',
              DefaultAudioStreamIndex: 1,
              DefaultSubtitleStreamIndex: 2,
              MediaStreams: [
                { Index: 0, Type: 'Video', Codec: 'h264', Width: 1920, Height: 1080 },
                { Index: 1, Type: 'Audio', Codec: 'aac', Channels: 2, Language: 'chi' },
                {
                  Index: 2,
                  Type: 'Subtitle',
                  Codec: 'subrip',
                  Language: 'chi',
                  DisplayTitle: '简体中文',
                },
              ],
            },
          ],
        })
      }
      if (url.includes('/Subtitles/2/Stream.vtt')) {
        return textRes('WEBVTT\n\n00:00:00.000 --> 00:05:00.000\n你好，世界\n')
      }
      if (url.startsWith('/emby/Sessions/Playing')) {
        return {
          ok: true,
          status: 204,
          headers: new Headers(),
          json: async () => undefined,
          text: async () => '',
        } as Response
      }
      return jsonRes({})
    })

    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })

    const { container } = render(
      <QueryClientProvider client={qc}>
        <AuthProvider>
          <MemoryRouter initialEntries={['/play/movie-1']}>
            <Routes>
              <Route path="/play/:id" element={<PlayerPage />} />
            </Routes>
          </MemoryRouter>
        </AuthProvider>
      </QueryClientProvider>,
    )

    // 1) 等待默认字幕加载并验证无 /0/ 的字幕回退 URL
    await waitFor(() => {
      expect(
        fetchSpy.mock.calls.some(([u]) =>
          String(u).includes('/emby/Videos/movie-1/src-1/Subtitles/2/Stream.vtt'),
        ),
      ).toBe(true)
    })
    expect(
      fetchSpy.mock.calls.some(([u]) => String(u).includes('/Subtitles/2/0/Stream.')),
    ).toBe(false)

    // 确认顶部 OSD 显示默认字幕已激活
    expect(await screen.findByText(/字幕:/)).toBeInTheDocument()

    // 2) 触发视频 loadedmetadata，验证自动续播到 item.UserData.PlaybackPositionTicks (120s)
    const video = container.querySelector('video') as HTMLVideoElement
    expect(video).toBeTruthy()
    Object.defineProperty(video, 'readyState', { configurable: true, value: 1 })
    fireEvent.loadedMetadata(video)
    await waitFor(() => {
      expect(video.currentTime).toBe(120)
    })

    // 3) 打开字幕面板并点击「关闭字幕」
    const subtitleToggleBtn = screen.getByTitle('切换字幕 (C)')
    await user.click(subtitleToggleBtn)
    const closeSubBtn = await screen.findByRole('button', { name: '关闭字幕' })
    await user.click(closeSubBtn)

    // 4) 验证字幕保持关闭，不会回弹到 DefaultSubtitleStreamIndex
    await waitFor(() => {
      expect(screen.queryByText(/字幕:/)).not.toBeInTheDocument()
    })
    // 再次打开字幕面板确认「关闭字幕」处于选中态
    await user.click(subtitleToggleBtn)
    const closeSubBtnAgain = await screen.findByRole('button', { name: '关闭字幕' })
    expect(closeSubBtnAgain.className).toContain('text-amber-300')

    // 5) 验证切换字幕未触发多余的 Stopped -> Playing 周期
    const playingCalls = fetchSpy.mock.calls.filter(([u]) => String(u) === '/emby/Sessions/Playing')
    const stoppedCallsBeforeHide = fetchSpy.mock.calls.filter(
      ([u]) => String(u) === '/emby/Sessions/Playing/Stopped',
    )
    expect(playingCalls.length).toBe(1)
    expect(stoppedCallsBeforeHide.length).toBe(0)

    // 6) 验证 pagehide 触发 keepalive: true 的 Stopped 上报
    window.dispatchEvent(new Event('pagehide'))
    const keepaliveStopCall = fetchSpy.mock.calls.find(
      ([u, init]) =>
        String(u) === '/emby/Sessions/Playing/Stopped' &&
        (init as RequestInit | undefined)?.keepalive === true,
    )
    expect(keepaliveStopCall).toBeDefined()
    expect(JSON.parse(String((keepaliveStopCall?.[1] as RequestInit)?.body))).toMatchObject({
      ItemId: 'movie-1',
      MediaSourceId: 'src-1',
      PlaySessionId: 'sess-1',
      PositionTicks: 120 * 10_000_000,
    })
  })
})

describe('MediaCard 继续观看续播链接 (P0-7)', () => {
  const baseItem: BaseItemDto = {
    Id: 'ep-42',
    Name: '第 1 集',
    Type: 'Episode',
    MediaType: 'Video',
    RunTimeTicks: 2_400 * 10_000_000,
    UserData: {
      Played: false,
      PlaybackPositionTicks: 645_000_000,
      PlayedPercentage: 26.8,
    },
  }

  it('showProgress=true 且存在 PlaybackPositionTicks 时，快速播放按钮携带 startTicks 参数', async () => {
    const user = userEvent.setup()
    render(
      <MemoryRouter initialEntries={['/']}>
        <Routes>
          <Route path="/" element={<MediaCard item={baseItem} showProgress />} />
          <Route path="/play/:id" element={<LocationProbe />} />
        </Routes>
      </MemoryRouter>,
    )

    await user.click(screen.getByTitle('立即播放'))
    expect(await screen.findByTestId('location-probe')).toHaveTextContent(
      '/play/ep-42?startTicks=645000000',
    )
  })

  it('showProgress=false 时，快速播放按钮不附加 startTicks 参数', async () => {
    const user = userEvent.setup()
    render(
      <MemoryRouter initialEntries={['/']}>
        <Routes>
          <Route path="/" element={<MediaCard item={baseItem} showProgress={false} />} />
          <Route path="/play/:id" element={<LocationProbe />} />
        </Routes>
      </MemoryRouter>,
    )

    await user.click(screen.getByTitle('立即播放'))
    expect(await screen.findByTestId('location-probe')).toHaveTextContent('/play/ep-42')
  })
})

describe('Stream C: playbackPrefs 轨道偏好选择 (P0-1)', () => {
  const audioStreams: MediaStream[] = [
    { Index: 1, Type: 'Audio', Codec: 'aac', Language: 'eng', DisplayTitle: 'English' },
    { Index: 2, Type: 'Audio', Codec: 'aac', Language: 'jpn', DisplayTitle: '日本語' },
    { Index: 3, Type: 'Audio', Codec: 'aac', Language: 'chi', DisplayTitle: '国语' },
    { Index: 4, Type: 'Audio', Codec: 'aac', Language: 'kor', DisplayTitle: '한국어' },
  ]

  const subtitleStreams: MediaStream[] = [
    { Index: 5, Type: 'Subtitle', Codec: 'srt', Language: 'eng', DisplayTitle: 'English' },
    { Index: 6, Type: 'Subtitle', Codec: 'ass', Language: 'chi', DisplayTitle: '简体中文' },
    { Index: 7, Type: 'Subtitle', Codec: 'ass', Language: 'chi', DisplayTitle: '繁體中文' },
    { Index: 8, Type: 'Subtitle', Codec: 'vtt', Language: 'jpn', DisplayTitle: '日本語' },
  ]

  it('pickPreferredAudioIndex 支持多语言别名与未命中回退 serverDefault', () => {
    expect(pickPreferredAudioIndex(audioStreams, 'ja', 1)).toBe(2)
    expect(pickPreferredAudioIndex(audioStreams, 'zh', 1)).toBe(3)
    expect(pickPreferredAudioIndex(audioStreams, 'ko', 1)).toBe(4)
    expect(pickPreferredAudioIndex(audioStreams, 'en', 2)).toBe(1)
    expect(pickPreferredAudioIndex(audioStreams, 'fra', 3)).toBe(3)
    expect(pickPreferredAudioIndex(audioStreams, '', 2)).toBe(2)
  })

  it('pickPreferredSubtitleIndex 支持 off 关闭、chs/cht 简繁识别与未命中回退', () => {
    expect(pickPreferredSubtitleIndex(subtitleStreams, 'off', 6)).toBeUndefined()
    expect(pickPreferredSubtitleIndex(subtitleStreams, 'chs', 5)).toBe(6)
    expect(pickPreferredSubtitleIndex(subtitleStreams, 'cht', 5)).toBe(7)
    expect(pickPreferredSubtitleIndex(subtitleStreams, 'jpn', 5)).toBe(8)
    expect(pickPreferredSubtitleIndex(subtitleStreams, 'eng', 6)).toBe(5)
    expect(pickPreferredSubtitleIndex(subtitleStreams, 'spa', 6)).toBe(6)
  })
})

describe('Stream C: PlayerPage 综合修复 (P0-1/P0-2/P0-3/P1-10/P1-11/P0-5)', () => {
  beforeEach(() => {
    localStorage.clear()
    saveAuth({
      accessToken: 'tok-stream-c',
      userId: 'u-1',
      serverId: 'srv-1',
      userName: 'Tester',
      isAdmin: true,
      deviceId: 'dev-stream-c',
    })
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => undefined)
    vi.spyOn(HTMLMediaElement.prototype, 'load').mockImplementation(() => undefined)
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('P0-1 & P0-3: 消费 playbackPrefs 默认语言，并在音轨切换后保留 currentTime 与 playbackRate', async () => {
    const user = userEvent.setup()
    savePlaybackPrefs({
      preferredAudioLang: 'jpn',
      preferredSubtitleLang: 'off',
    })

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url === '/emby/Users/u-1') {
        return jsonRes({ Id: 'u-1', Name: 'Tester', Policy: { IsAdministrator: true } })
      }
      if (url === '/emby/Users/u-1/Items/movie-prefs') {
        return jsonRes({
          Id: 'movie-prefs',
          Name: '偏好测试片',
          Type: 'Movie',
          RunTimeTicks: 3_600 * 10_000_000,
        })
      }
      if (url.startsWith('/emby/Items/movie-prefs/PlaybackInfo')) {
        return jsonRes({
          PlaySessionId: 'sess-prefs',
          MediaSources: [
            {
              Id: 'src-prefs',
              Container: 'mp4',
              SupportsDirectPlay: true,
              DefaultAudioStreamIndex: 1,
              DefaultSubtitleStreamIndex: 3,
              MediaStreams: [
                { Index: 0, Type: 'Video', Codec: 'h264', Width: 1920, Height: 1080 },
                { Index: 1, Type: 'Audio', Codec: 'aac', Channels: 2, Language: 'eng', DisplayTitle: 'English' },
                { Index: 2, Type: 'Audio', Codec: 'aac', Channels: 2, Language: 'jpn', DisplayTitle: '日本語' },
                { Index: 3, Type: 'Subtitle', Codec: 'subrip', Language: 'chi', DisplayTitle: '简体中文' },
              ],
            },
          ],
        })
      }
      if (url.startsWith('/emby/Sessions/Playing')) {
        return {
          ok: true,
          status: 204,
          headers: new Headers(),
          json: async () => undefined,
          text: async () => '',
        } as Response
      }
      return jsonRes({})
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const { container } = render(
      <QueryClientProvider client={qc}>
        <AuthProvider>
          <AudioPlayerProvider>
            <MemoryRouter initialEntries={['/play/movie-prefs']}>
              <Routes>
                <Route path="/play/:id" element={<PlayerPage />} />
              </Routes>
            </MemoryRouter>
          </AudioPlayerProvider>
        </AuthProvider>
      </QueryClientProvider>,
    )

    const video = container.querySelector('video') as HTMLVideoElement
    await waitFor(() => {
      expect(video.src).toContain('AudioStreamIndex=2')
    })
    // 偏好字幕为 off，不加载默认中文字幕
    expect(screen.queryByText(/字幕:/)).not.toBeInTheDocument()

    // 模拟播放到 85 秒并切换 1.5x 倍速
    fireEvent.loadedMetadata(video)
    video.currentTime = 85
    await user.click(screen.getByRole('button', { name: '1x' }))
    await user.click(screen.getByRole('button', { name: '1.5x' }))
    expect(video.playbackRate).toBe(1.5)

    // 切换音轨到 English (Index=1)
    await user.click(screen.getByTitle('切换音轨 (A)'))
    await user.click(await screen.findByRole('button', { name: /English/ }))

    await waitFor(() => {
      expect(video.src).toContain('AudioStreamIndex=1')
    })

    // 模拟新流加载完成：恢复 85s 进度与 1.5x 倍速
    video.currentTime = 0
    video.playbackRate = 1
    fireEvent.loadedMetadata(video)
    await waitFor(() => {
      expect(video.currentTime).toBe(85)
      expect(video.playbackRate).toBe(1.5)
    })
  })

  it('P0-2 & P1-11: 当前季最后一集支持跨季 NextUp 下一集，并在切集后重置轨道/进度/错误状态', async () => {
    const user = userEvent.setup()

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url === '/emby/Users/u-1') {
        return jsonRes({ Id: 'u-1', Name: 'Tester', Policy: { IsAdministrator: true } })
      }
      if (url === '/emby/Users/u-1/Items/s1e10') {
        return jsonRes({
          Id: 's1e10',
          Name: '第一季大结局',
          Type: 'Episode',
          SeriesId: 'series-1',
          SeasonId: 'season-1',
          SeriesName: '测试剧集',
        })
      }
      if (url === '/emby/Users/u-1/Items/s2e1') {
        return jsonRes({
          Id: 's2e1',
          Name: '第二季首播',
          Type: 'Episode',
          SeriesId: 'series-1',
          SeasonId: 'season-2',
          SeriesName: '测试剧集',
        })
      }
      if (url.startsWith('/emby/Shows/series-1/Episodes') && url.includes('SeasonId=season-1')) {
        return jsonRes({
          Items: [
            { Id: 's1e9', Name: '第 9 集', Type: 'Episode' },
            { Id: 's1e10', Name: '第一季大结局', Type: 'Episode' },
          ],
          TotalRecordCount: 2,
        })
      }
      if (url.startsWith('/emby/Shows/series-1/Episodes') && url.includes('SeasonId=season-2')) {
        return jsonRes({
          Items: [{ Id: 's2e1', Name: '第二季首播', Type: 'Episode' }],
          TotalRecordCount: 1,
        })
      }
      if (url.startsWith('/emby/Shows/NextUp') && url.includes('SeriesId=series-1')) {
        return jsonRes({
          Items: [
            { Id: 's1e10', Name: '第一季大结局', Type: 'Episode' },
            { Id: 's2e1', Name: '第二季首播', Type: 'Episode', ParentIndexNumber: 2, IndexNumber: 1 },
          ],
          TotalRecordCount: 2,
        })
      }
      if (url.startsWith('/emby/Items/s1e10/PlaybackInfo')) {
        return jsonRes({
          PlaySessionId: 'sess-s1e10',
          MediaSources: [
            {
              Id: 'src-s1e10',
              Container: 'mp4',
              SupportsDirectPlay: true,
              DefaultAudioStreamIndex: 1,
              MediaStreams: [
                { Index: 0, Type: 'Video', Codec: 'h264' },
                { Index: 1, Type: 'Audio', Codec: 'aac', Language: 'chi' },
              ],
            },
          ],
        })
      }
      if (url.startsWith('/emby/Items/s2e1/PlaybackInfo')) {
        return jsonRes({
          PlaySessionId: 'sess-s2e1',
          MediaSources: [
            {
              Id: 'src-s2e1',
              Container: 'mp4',
              SupportsDirectPlay: true,
              DefaultAudioStreamIndex: 2,
              MediaStreams: [
                { Index: 0, Type: 'Video', Codec: 'h264' },
                { Index: 2, Type: 'Audio', Codec: 'aac', Language: 'eng' },
              ],
            },
          ],
        })
      }
      if (url.startsWith('/emby/Sessions/Playing')) {
        return {
          ok: true,
          status: 204,
          headers: new Headers(),
          json: async () => undefined,
          text: async () => '',
        } as Response
      }
      return jsonRes({})
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const { container } = render(
      <QueryClientProvider client={qc}>
        <AuthProvider>
          <AudioPlayerProvider>
            <MemoryRouter initialEntries={['/play/s1e10']}>
              <Routes>
                <Route path="/play/:id" element={<PlayerPage />} />
              </Routes>
            </MemoryRouter>
          </AudioPlayerProvider>
        </AuthProvider>
      </QueryClientProvider>,
    )

    const nextBtn = await screen.findByRole('button', { name: '下一集' })
    expect(nextBtn).toHaveAttribute('title', '下一集：第二季首播')

    await user.click(nextBtn)

    await waitFor(() => {
      expect(screen.getByText(/第二季首播/)).toBeInTheDocument()
    })
    const video = container.querySelector('video') as HTMLVideoElement
    await waitFor(() => {
      expect(video.src).toContain('MediaSourceId=src-s2e1')
      expect(video.src).toContain('AudioStreamIndex=2')
    })
  })

  it('P1-10: 播放错误浮层显示「重试播放」与「返回上一页」，点击「重试播放」可重新发起播放', async () => {
    const user = userEvent.setup()
    let failCount = 0

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url === '/emby/Users/u-1') {
        return jsonRes({ Id: 'u-1', Name: 'Tester', Policy: { IsAdministrator: true } })
      }
      if (url === '/emby/Users/u-1/Items/err-1') {
        return jsonRes({ Id: 'err-1', Name: '异常测试片', Type: 'Movie' })
      }
      if (url.startsWith('/emby/Items/err-1/PlaybackInfo')) {
        failCount += 1
        if (failCount === 1) {
          return jsonRes({ error: 'Network Error' }, 500)
        }
        return jsonRes({
          PlaySessionId: 'sess-recovered',
          MediaSources: [
            {
              Id: 'src-recovered',
              Container: 'mp4',
              SupportsDirectPlay: true,
              MediaStreams: [{ Index: 0, Type: 'Video', Codec: 'h264' }],
            },
          ],
        })
      }
      return jsonRes({})
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <AuthProvider>
          <AudioPlayerProvider>
            <MemoryRouter initialEntries={['/play/err-1']}>
              <Routes>
                <Route path="/play/:id" element={<PlayerPage />} />
              </Routes>
            </MemoryRouter>
          </AudioPlayerProvider>
        </AuthProvider>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('无法播放该媒体')).toBeInTheDocument()
    const retryBtn = screen.getByRole('button', { name: '重试播放' })
    expect(screen.getByRole('button', { name: '返回上一页' })).toBeInTheDocument()

    await user.click(retryBtn)

    await waitFor(() => {
      expect(screen.queryByText('无法播放该媒体')).not.toBeInTheDocument()
    })
  })

  it('P0-5: 进入 PlayerPage 时自动暂停正在播放的全局音乐播放器', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url === '/emby/Users/u-1') {
        return jsonRes({ Id: 'u-1', Name: 'Tester', Policy: { IsAdministrator: true } })
      }
      if (url === '/emby/Users/u-1/Items/v-1') {
        return jsonRes({ Id: 'v-1', Name: '测试视频', Type: 'Movie' })
      }
      if (url.startsWith('/emby/Items/v-1/PlaybackInfo')) {
        return jsonRes({
          PlaySessionId: 'sess-v1',
          MediaSources: [
            {
              Id: 'src-v1',
              Container: 'mp4',
              SupportsDirectPlay: true,
              MediaStreams: [{ Index: 0, Type: 'Video', Codec: 'h264' }],
            },
          ],
        })
      }
      return jsonRes({})
    })

    function AudioStarter({ onReady }: { onReady: () => void }) {
      const { playTrack, isPlaying } = useAudioPlayer()
      return (
        <div>
          <span data-testid="audio-playing-state">{isPlaying ? 'playing' : 'paused'}</span>
          <button
            type="button"
            onClick={() => {
              playTrack({ Id: 'song-1', Name: 'BGM', Type: 'Audio' })
              onReady()
            }}
          >
            播放背景音乐
          </button>
        </div>
      )
    }

    const user = userEvent.setup()
    let mountPlayer = false
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const { rerender } = render(
      <QueryClientProvider client={qc}>
        <AuthProvider>
          <AudioPlayerProvider>
            <MemoryRouter initialEntries={['/play/v-1']}>
              <AudioStarter
                onReady={() => {
                  mountPlayer = true
                }}
              />
              {mountPlayer && (
                <Routes>
                  <Route path="/play/:id" element={<PlayerPage />} />
                </Routes>
              )}
            </MemoryRouter>
          </AudioPlayerProvider>
        </AuthProvider>
      </QueryClientProvider>,
    )

    await user.click(screen.getByRole('button', { name: '播放背景音乐' }))
    await waitFor(() => {
      expect(screen.getByTestId('audio-playing-state')).toHaveTextContent('playing')
    })

    // 挂载 PlayerPage，验证全局音频自动暂停
    rerender(
      <QueryClientProvider client={qc}>
        <AuthProvider>
          <AudioPlayerProvider>
            <MemoryRouter initialEntries={['/play/v-1']}>
              <AudioStarter onReady={() => undefined} />
              <Routes>
                <Route path="/play/:id" element={<PlayerPage />} />
              </Routes>
            </MemoryRouter>
          </AudioPlayerProvider>
        </AuthProvider>
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(screen.getByTestId('audio-playing-state')).toHaveTextContent('paused')
    })
  })

  it('Server HLS 激活期间忽略原生 <video onError>，且 fatal 重试耗尽时先调用 hls.destroy() 再展示错误', async () => {
    let hlsErrorHandler:
      | ((evt: string, data: { fatal: boolean; type: string; details: string }) => void)
      | null = null

    vi.spyOn(Hls, 'isSupported').mockReturnValue(true)
    vi.spyOn(Hls.prototype, 'loadSource').mockImplementation(() => undefined)
    vi.spyOn(Hls.prototype, 'attachMedia').mockImplementation(() => undefined)
    const startLoadSpy = vi.spyOn(Hls.prototype, 'startLoad').mockImplementation(() => undefined)
    const recoverMediaSpy = vi
      .spyOn(Hls.prototype, 'recoverMediaError')
      .mockImplementation(() => undefined)
    const destroySpy = vi.spyOn(Hls.prototype, 'destroy').mockImplementation(() => undefined)
    vi.spyOn(Hls.prototype, 'on').mockImplementation(function (
      this: Hls,
      event: string,
      cb: (...args: unknown[]) => void,
    ) {
      if (event === Hls.Events.ERROR) {
        hlsErrorHandler = cb as (
          evt: string,
          data: { fatal: boolean; type: string; details: string },
        ) => void
      }
      return this
    } as unknown as Hls['on'])

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url === '/emby/Users/u-1') {
        return jsonRes({ Id: 'u-1', Name: 'Tester', Policy: { IsAdministrator: true } })
      }
      if (url === '/emby/Users/u-1/Items/hls-only-1') {
        return jsonRes({ Id: 'hls-only-1', Name: 'HLS 测试片', Type: 'Movie' })
      }
      if (url.startsWith('/emby/Items/hls-only-1/PlaybackInfo')) {
        return jsonRes({
          PlaySessionId: 'sess-hls-only',
          MediaSources: [
            {
              Id: 'src-hls-only',
              Container: 'ts',
              SupportsDirectPlay: false,
              SupportsDirectStream: false,
              SupportsTranscoding: true,
              TranscodingUrl: '/emby/Videos/hls-only-1/master.m3u8?MediaSourceId=src-hls-only',
              MediaStreams: [{ Index: 0, Type: 'Video', Codec: 'hevc' }],
            },
          ],
        })
      }
      if (url.startsWith('/emby/Sessions/Playing')) {
        return {
          ok: true,
          status: 204,
          headers: new Headers(),
          json: async () => undefined,
          text: async () => '',
        } as Response
      }
      return jsonRes({})
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const { container } = render(
      <QueryClientProvider client={qc}>
        <AuthProvider>
          <AudioPlayerProvider>
            <MemoryRouter initialEntries={['/play/hls-only-1']}>
              <Routes>
                <Route path="/play/:id" element={<PlayerPage />} />
              </Routes>
            </MemoryRouter>
          </AudioPlayerProvider>
        </AuthProvider>
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(hlsErrorHandler).not.toBeNull()
    })

    const video = container.querySelector('video') as HTMLVideoElement
    expect(video).toBeTruthy()

    // 1) hls.js 激活期间触发原生 <video onError>：必须被忽略，不提前弹出播放失败浮层
    fireEvent.error(video)
    expect(screen.queryByText('无法播放该媒体')).not.toBeInTheDocument()
    expect(destroySpy).not.toHaveBeenCalled()

    // 2) 前 2 次可恢复 fatal 错误分别调用 startLoad / recoverMediaError，不销毁实例
    act(() => {
      hlsErrorHandler!(Hls.Events.ERROR, {
        fatal: true,
        type: Hls.ErrorTypes.NETWORK_ERROR,
        details: 'fragLoadError',
      })
      hlsErrorHandler!(Hls.Events.ERROR, {
        fatal: true,
        type: Hls.ErrorTypes.MEDIA_ERROR,
        details: 'bufferAppendError',
      })
    })
    expect(startLoadSpy).toHaveBeenCalledTimes(1)
    expect(recoverMediaSpy).toHaveBeenCalledTimes(1)
    expect(destroySpy).not.toHaveBeenCalled()
    expect(screen.queryByText('无法播放该媒体')).not.toBeInTheDocument()

    // 3) 第 3 次耗尽重试：先 destroy 实例再展示 HLS 错误，随后 <video onPlaying> 可清理错误状态
    act(() => {
      hlsErrorHandler!(Hls.Events.ERROR, {
        fatal: true,
        type: Hls.ErrorTypes.MEDIA_ERROR,
        details: 'bufferStalledError',
      })
    })
    expect(destroySpy).toHaveBeenCalledTimes(1)
    expect(await screen.findByText('无法播放该媒体')).toBeInTheDocument()

    fireEvent.playing(video)
    await waitFor(() => {
      expect(screen.queryByText('无法播放该媒体')).not.toBeInTheDocument()
    })
  })

  it('[Round2] 外挂音轨路由至服务端 HLS (含 AudioStreamIndex)，且卸载 video.load() 清零 currentTime 后仍保留真实续播进度', async () => {
    vi.spyOn(Hls, 'isSupported').mockReturnValue(true)
    const loadedHlsUrls: string[] = []
    vi.spyOn(Hls.prototype, 'loadSource').mockImplementation((url: string) => {
      loadedHlsUrls.push(url)
    })
    vi.spyOn(Hls.prototype, 'attachMedia').mockImplementation(() => undefined)
    vi.spyOn(Hls.prototype, 'on').mockImplementation(() => Hls.prototype)
    vi.spyOn(Hls.prototype, 'destroy').mockImplementation(() => undefined)

    const stoppedPayloads: Array<Record<string, unknown>> = []
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input)
      if (url === '/emby/Users/u-1') {
        return jsonRes({
          Id: 'u-1',
          Name: 'Tester',
          ServerId: 'srv-1',
          Policy: { IsAdministrator: true },
        })
      }
      if (url === '/emby/Users/u-1/Items/ext-audio-1') {
        return jsonRes({
          Id: 'ext-audio-1',
          Name: '外挂音轨测试',
          Type: 'Movie',
          RunTimeTicks: 3_600 * 10_000_000,
        })
      }
      if (url.startsWith('/emby/Items/ext-audio-1/PlaybackInfo')) {
        return jsonRes({
          PlaySessionId: 'sess-ext-1',
          MediaSources: [
            {
              Id: 'src-ext-1',
              Container: 'mp4',
              SupportsDirectPlay: true,
              DirectStreamUrl: '/emby/Videos/ext-audio-1/stream?Static=true&MediaSourceId=src-ext-1',
              DefaultAudioStreamIndex: 2,
              MediaStreams: [
                { Index: 0, Type: 'Video', Codec: 'h264', Width: 1920, Height: 1080 },
                { Index: 1, Type: 'Audio', Codec: 'aac', Channels: 2, Language: 'eng', IsExternal: false },
                { Index: 2, Type: 'Audio', Codec: 'aac', Channels: 2, Language: 'chi', IsExternal: true },
              ],
            },
          ],
        })
      }
      if (url === '/emby/Sessions/Playing/Stopped') {
        if (init?.body) {
          stoppedPayloads.push(JSON.parse(String(init.body)))
        }
        return { ok: true, status: 204, headers: new Headers(), json: async () => undefined, text: async () => '' } as Response
      }
      if (url.startsWith('/emby/Sessions/Playing')) {
        return { ok: true, status: 204, headers: new Headers(), json: async () => undefined, text: async () => '' } as Response
      }
      return jsonRes({})
    })

    // 模拟真实浏览器 video.load() 会将 currentTime 重置为 0
    vi.spyOn(HTMLMediaElement.prototype, 'load').mockImplementation(function (this: HTMLMediaElement) {
      this.currentTime = 0
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const { container, unmount } = render(
      <QueryClientProvider client={qc}>
        <AuthProvider>
          <AudioPlayerProvider>
            <MemoryRouter initialEntries={['/play/ext-audio-1?audio=2']}>
              <Routes>
                <Route path="/play/:id" element={<PlayerPage />} />
              </Routes>
            </MemoryRouter>
          </AudioPlayerProvider>
        </AuthProvider>
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(loadedHlsUrls.some((u) => u.includes('/master.m3u8') && u.includes('AudioStreamIndex=2'))).toBe(true)
    })

    const video = container.querySelector('video') as HTMLVideoElement
    video.currentTime = 245
    fireEvent.timeUpdate(video)

    // 卸载时 stream cleanup 先执行 video.load() 将 currentTime 归零，随后 session cleanup 触发 stop
    unmount()

    await waitFor(() => {
      expect(stoppedPayloads.length).toBeGreaterThanOrEqual(1)
    })
    expect(stoppedPayloads[0]).toMatchObject({
      ItemId: 'ext-audio-1',
      PositionTicks: 245 * 10_000_000,
    })
  })

  it('切回已缓存剧集时不携带上一集的陈旧 audioIndex / subtitleIndex 上报 Sessions/Playing', async () => {
    const playingPayloads: Array<Record<string, unknown>> = []
    const requestedUrls: string[] = []

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input)
      requestedUrls.push(url)
      if (url === '/emby/Users/u-1') {
        return jsonRes({
          Id: 'u-1',
          Name: 'Tester',
          ServerId: 'srv-1',
          Policy: { IsAdministrator: true },
        })
      }
      if (url === '/emby/Users/u-1/Items/ep-cache-1') {
        return jsonRes({
          Id: 'ep-cache-1',
          Name: '第 1 集',
          Type: 'Episode',
          RunTimeTicks: 1_800 * 10_000_000,
        })
      }
      if (url === '/emby/Users/u-1/Items/ep-cache-2') {
        return jsonRes({
          Id: 'ep-cache-2',
          Name: '第 2 集',
          Type: 'Episode',
          RunTimeTicks: 1_800 * 10_000_000,
        })
      }
      if (url.startsWith('/emby/Items/ep-cache-1/PlaybackInfo')) {
        return jsonRes({
          PlaySessionId: 'sess-ep-1',
          MediaSources: [
            {
              Id: 'src-ep-1',
              Container: 'mp4',
              SupportsDirectPlay: true,
              DefaultAudioStreamIndex: 1,
              DefaultSubtitleStreamIndex: 2,
              MediaStreams: [
                { Index: 0, Type: 'Video', Codec: 'h264', Width: 1920, Height: 1080 },
                { Index: 1, Type: 'Audio', Codec: 'aac', Channels: 2, Language: 'chi' },
                { Index: 2, Type: 'Subtitle', Codec: 'subrip', Language: 'chi', DisplayTitle: '中字' },
              ],
            },
          ],
        })
      }
      if (url.startsWith('/emby/Items/ep-cache-2/PlaybackInfo')) {
        return jsonRes({
          PlaySessionId: 'sess-ep-2',
          MediaSources: [
            {
              Id: 'src-ep-2',
              Container: 'mp4',
              SupportsDirectPlay: true,
              DefaultAudioStreamIndex: 5,
              DefaultSubtitleStreamIndex: 6,
              MediaStreams: [
                { Index: 0, Type: 'Video', Codec: 'h264', Width: 1920, Height: 1080 },
                { Index: 5, Type: 'Audio', Codec: 'aac', Channels: 2, Language: 'jpn' },
                { Index: 6, Type: 'Subtitle', Codec: 'subrip', Language: 'jpn', DisplayTitle: '日字' },
              ],
            },
          ],
        })
      }
      if (url.includes('/Subtitles/') && url.includes('/Stream.vtt')) {
        return textRes('WEBVTT\n\n00:00:00.000 --> 00:01:00.000\n测试字幕\n')
      }
      if (url === '/emby/Sessions/Playing') {
        if (init?.body) {
          playingPayloads.push(JSON.parse(String(init.body)))
        }
        return {
          ok: true,
          status: 204,
          headers: new Headers(),
          json: async () => undefined,
          text: async () => '',
        } as Response
      }
      if (url.startsWith('/emby/Sessions/Playing')) {
        return {
          ok: true,
          status: 204,
          headers: new Headers(),
          json: async () => undefined,
          text: async () => '',
        } as Response
      }
      return jsonRes({})
    })

    function EpisodeSwitcher() {
      const navigate = useNavigate()
      return (
        <div>
          <button type="button" onClick={() => navigate('/play/ep-cache-1')}>
            切回第1集
          </button>
          <button type="button" onClick={() => navigate('/play/ep-cache-2')}>
            切到第2集
          </button>
        </div>
      )
    }

    const user = userEvent.setup()
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: 60_000 } },
    })
    const { container } = render(
      <QueryClientProvider client={qc}>
        <AuthProvider>
          <AudioPlayerProvider>
            <MemoryRouter initialEntries={['/play/ep-cache-1']}>
              <EpisodeSwitcher />
              <Routes>
                <Route path="/play/:id" element={<PlayerPage />} />
              </Routes>
            </MemoryRouter>
          </AudioPlayerProvider>
        </AuthProvider>
      </QueryClientProvider>,
    )

    // 1) 首次进入第 1 集并等待 Sessions/Playing 上报完成
    await waitFor(() => {
      expect(playingPayloads.some((p) => p.ItemId === 'ep-cache-1')).toBe(true)
    })

    // 2) 切换到第 2 集并等待第 2 集音轨(5)/字幕(6)初始化及上报完成
    await user.click(screen.getByRole('button', { name: '切到第2集' }))
    await waitFor(() => {
      expect(playingPayloads.some((p) => p.ItemId === 'ep-cache-2')).toBe(true)
    })
    await waitFor(() => {
      expect(
        requestedUrls.some((u) => u.includes('/emby/Videos/ep-cache-2/src-ep-2/Subtitles/6/Stream.vtt')),
      ).toBe(true)
    })

    const playingCountBeforeReturn = playingPayloads.length

    // 3) 切回已缓存的第 1 集：首帧 playbackInfo 立即命中缓存，绝不能以第 2 集的 audioIndex=5 / subtitleIndex=6 触发上报或挂载流
    await user.click(screen.getByRole('button', { name: '切回第1集' }))
    await waitFor(() => {
      expect(
        playingPayloads
          .slice(playingCountBeforeReturn)
          .some((p) => p.ItemId === 'ep-cache-1'),
      ).toBe(true)
    })

    const returnedEp1Payloads = playingPayloads
      .slice(playingCountBeforeReturn)
      .filter((p) => p.ItemId === 'ep-cache-1')
    expect(returnedEp1Payloads.length).toBeGreaterThanOrEqual(1)
    for (const payload of returnedEp1Payloads) {
      expect(payload.AudioStreamIndex).not.toBe(5)
      expect(payload.SubtitleStreamIndex).not.toBe(6)
    }

    const video = container.querySelector('video') as HTMLVideoElement
    expect(video.src).not.toContain('AudioStreamIndex=5')
  })

  it('播放结束触发 reportStopped 后，ended=true 时的并发 pause 与 10 秒心跳均不会误发 reportProgress，重播后正常恢复', async () => {
    const progressPayloads: Array<Record<string, unknown>> = []
    const stoppedPayloads: Array<Record<string, unknown>> = []
    const heartbeatCallbacks: Array<() => void> = []
    const origSetInterval = window.setInterval.bind(window)

    vi.spyOn(window, 'setInterval').mockImplementation(((
      handler: TimerHandler,
      timeout?: number,
      ...args: unknown[]
    ) => {
      if (timeout === 10_000 && typeof handler === 'function') {
        heartbeatCallbacks.push(handler as () => void)
      }
      return origSetInterval(handler, timeout, ...args)
    }) as typeof window.setInterval)

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input)
      if (url === '/emby/Users/u-1') {
        return jsonRes({
          Id: 'u-1',
          Name: 'Tester',
          ServerId: 'srv-1',
          Policy: { IsAdministrator: true },
        })
      }
      if (url === '/emby/Users/u-1/Items/movie-ended') {
        return jsonRes({
          Id: 'movie-ended',
          Name: '结局测试电影',
          Type: 'Movie',
          RunTimeTicks: 3_600 * 10_000_000,
          UserData: { Played: false, PlaybackPositionTicks: 0 },
        })
      }
      if (url.startsWith('/emby/Items/movie-ended/PlaybackInfo')) {
        return jsonRes({
          PlaySessionId: 'sess-ended-1',
          MediaSources: [
            {
              Id: 'src-ended-1',
              Container: 'mp4',
              SupportsDirectPlay: true,
              DirectStreamUrl: '/emby/Videos/movie-ended/stream?Static=true&MediaSourceId=src-ended-1',
              MediaStreams: [
                { Index: 0, Type: 'Video', Codec: 'h264', Width: 1920, Height: 1080 },
                { Index: 1, Type: 'Audio', Codec: 'aac', Channels: 2, Language: 'chi' },
              ],
            },
          ],
        })
      }
      if (url === '/emby/Sessions/Playing/Progress') {
        progressPayloads.push(JSON.parse(String(init?.body || '{}')))
        return { ok: true, status: 204, headers: new Headers(), json: async () => undefined, text: async () => '' } as Response
      }
      if (url === '/emby/Sessions/Playing/Stopped') {
        stoppedPayloads.push(JSON.parse(String(init?.body || '{}')))
        return { ok: true, status: 204, headers: new Headers(), json: async () => undefined, text: async () => '' } as Response
      }
      if (url === '/emby/Sessions/Playing') {
        return { ok: true, status: 204, headers: new Headers(), json: async () => undefined, text: async () => '' } as Response
      }
      return jsonRes({})
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const { container } = render(
      <QueryClientProvider client={qc}>
        <AuthProvider>
          <AudioPlayerProvider>
            <MemoryRouter initialEntries={['/play/movie-ended']}>
              <Routes>
                <Route path="/play/:id" element={<PlayerPage />} />
              </Routes>
            </MemoryRouter>
          </AudioPlayerProvider>
        </AuthProvider>
      </QueryClientProvider>,
    )

    const video = await waitFor(() => {
      const el = container.querySelector('video') as HTMLVideoElement | null
      expect(el).toBeTruthy()
      expect(heartbeatCallbacks.length).toBeGreaterThan(0)
      return el!
    })

    // 模拟 HTML5 规范的播放结束事件序列：ended 置为 true -> 触发 pause -> 触发 ended
    Object.defineProperty(video, 'currentTime', { configurable: true, writable: true, value: 3598 })
    Object.defineProperty(video, 'ended', { configurable: true, value: true })
    fireEvent.pause(video)
    fireEvent.ended(video)

    await waitFor(() => {
      expect(stoppedPayloads).toHaveLength(1)
    })
    expect(progressPayloads).toHaveLength(0)

    // 完播后再次触发 pause 或 10s 定时心跳，均不应发送 Progress 复活残余进度
    fireEvent.pause(video)
    act(() => {
      for (const cb of heartbeatCallbacks) {
        cb()
      }
    })
    expect(progressPayloads).toHaveLength(0)

    // 用户重新点击播放（ended 恢复 false 且触发 play）后，正常恢复进度上报
    Object.defineProperty(video, 'currentTime', { configurable: true, writable: true, value: 0 })
    Object.defineProperty(video, 'ended', { configurable: true, value: false })
    fireEvent.play(video)
    await waitFor(() => {
      expect(progressPayloads.some((p) => p.EventName === 'Unpause')).toBe(true)
    })
  })

  it('直接切换账号时不会用新账号 Token 发送旧账号的视频或音乐 Stopped/Progress 上报，并重置同路由续播状态', async () => {
    const authCalls: Array<{ url: string; authHeader: string; body: Record<string, unknown> }> = []

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input)
      const hdrs = new Headers(init?.headers || {})
      const authHeader = hdrs.get('Authorization') || ''
      if (url === '/emby/Users/u-1') {
        return jsonRes({
          Id: 'u-1',
          Name: 'UserA',
          ServerId: 'srv-1',
          Policy: { IsAdministrator: true },
        })
      }
      if (url === '/emby/Users/u-2') {
        return jsonRes({
          Id: 'u-2',
          Name: 'UserB',
          ServerId: 'srv-1',
          Policy: { IsAdministrator: false },
        })
      }
      if (url === '/emby/Users/u-1/Items/movie-shared') {
        return jsonRes({
          Id: 'movie-shared',
          Name: '共享电影',
          Type: 'Movie',
          RunTimeTicks: 3_600 * 10_000_000,
          UserData: { Played: false, PlaybackPositionTicks: 900 * 10_000_000 },
        })
      }
      if (url === '/emby/Users/u-2/Items/movie-shared') {
        return jsonRes({
          Id: 'movie-shared',
          Name: '共享电影',
          Type: 'Movie',
          RunTimeTicks: 3_600 * 10_000_000,
          UserData: { Played: false, PlaybackPositionTicks: 15 * 10_000_000 },
        })
      }
      if (url.startsWith('/emby/Items/movie-shared/PlaybackInfo')) {
        const isUserB = url.includes('UserId=u-2')
        return jsonRes({
          PlaySessionId: isUserB ? 'sess-video-u2' : 'sess-video-u1',
          MediaSources: [
            {
              Id: 'src-shared',
              Container: 'mp4',
              SupportsDirectPlay: true,
              DirectStreamUrl: '/emby/Videos/movie-shared/stream?Static=true&MediaSourceId=src-shared',
              MediaStreams: [
                { Index: 0, Type: 'Video', Codec: 'h264', Width: 1920, Height: 1080 },
                { Index: 1, Type: 'Audio', Codec: 'aac', Channels: 2, Language: 'chi' },
              ],
            },
          ],
        })
      }
      if (url.startsWith('/emby/Sessions/Playing')) {
        authCalls.push({
          url,
          authHeader,
          body: init?.body ? JSON.parse(String(init.body)) : {},
        })
        return { ok: true, status: 204, headers: new Headers(), json: async () => undefined, text: async () => '' } as Response
      }
      return jsonRes({})
    })

    function DirectAccountSwitchControls() {
      const { applyAuthResult } = useAuth()
      const audio = useAudioPlayer()
      return (
        <div>
          <button
            type="button"
            onClick={() =>
              audio.playTrack({
                Id: 'song-u1',
                Name: 'UserA Track',
                Type: 'Audio',
                MediaType: 'Audio',
                RunTimeTicks: 180 * 10_000_000,
              })
            }
          >
            播放用户A音乐
          </button>
          <button
            type="button"
            onClick={() =>
              applyAuthResult({
                AccessToken: 'tok-user-b',
                ServerId: 'srv-1',
                User: {
                  Id: 'u-2',
                  Name: 'UserB',
                  ServerId: 'srv-1',
                  Policy: { IsAdministrator: false },
                },
              })
            }
          >
            直切用户B
          </button>
        </div>
      )
    }

    const user = userEvent.setup()
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const { container } = render(
      <QueryClientProvider client={qc}>
        <AuthProvider>
          <AudioPlayerProvider>
            <MemoryRouter initialEntries={['/play/movie-shared']}>
              <DirectAccountSwitchControls />
              <Routes>
                <Route path="/play/:id" element={<PlayerPage />} />
              </Routes>
            </MemoryRouter>
          </AudioPlayerProvider>
        </AuthProvider>
      </QueryClientProvider>,
    )

    // 1) 等待用户 A 的视频会话上报开始，并定位到 900s
    await waitFor(() => {
      expect(
        authCalls.some(
          (c) => c.url === '/emby/Sessions/Playing' && c.body.PlaySessionId === 'sess-video-u1',
        ),
      ).toBe(true)
    })
    const video = container.querySelector('video') as HTMLVideoElement
    Object.defineProperty(video, 'readyState', { configurable: true, value: 1 })
    fireEvent.loadedMetadata(video)
    await waitFor(() => {
      expect(video.currentTime).toBe(900)
    })

    // 2) 同时启动用户 A 的全局音乐会话
    await user.click(screen.getByRole('button', { name: '播放用户A音乐' }))
    await waitFor(() => {
      expect(
        authCalls.some((c) => c.url === '/emby/Sessions/Playing' && c.body.ItemId === 'song-u1'),
      ).toBe(true)
    })

    // 3) 不经过 logout 直接切换为用户 B
    await user.click(screen.getByRole('button', { name: '直切用户B' }))

    // 等待用户 B 的新视频会话建立
    await waitFor(() => {
      expect(
        authCalls.some(
          (c) => c.url === '/emby/Sessions/Playing' && c.body.PlaySessionId === 'sess-video-u2',
        ),
      ).toBe(true)
    })

    // 4) 核心断言：绝没有任何携带 tok-user-b 的请求上报用户 A 的 song-u1 或 sess-video-u1 Stopped/Progress，
    //    同时用户 A 的视频与音乐 Stopped 上报均使用保存的旧 Token (tok-stream-c) 正常落盘清理会话
    const contaminatedCalls = authCalls.filter(
      (c) =>
        c.authHeader.includes('tok-user-b') &&
        (c.body.ItemId === 'song-u1' || c.body.PlaySessionId === 'sess-video-u1'),
    )
    expect(contaminatedCalls).toHaveLength(0)

    expect(
      authCalls.some(
        (c) =>
          c.url === '/emby/Sessions/Playing/Stopped' &&
          c.authHeader.includes('tok-stream-c') &&
          c.body.PlaySessionId === 'sess-video-u1',
      ),
    ).toBe(true)
    expect(
      authCalls.some(
        (c) =>
          c.url === '/emby/Sessions/Playing/Stopped' &&
          c.authHeader.includes('tok-stream-c') &&
          c.body.ItemId === 'song-u1',
      ),
    ).toBe(true)

    // 5) 验证同路由切换账号重置了 initialSeekDoneRef，使用户 B 能自动续播到自己的 15s
    fireEvent.loadedMetadata(video)
    await waitFor(() => {
      expect(video.currentTime).toBe(15)
    })
  })

  it('PlayerPage 忽略携带 PartyId 的 Watch Party 广播，并在 Server HLS 卸载及 pagehide 时清理 ActiveEncodings', async () => {
    vi.spyOn(Hls, 'isSupported').mockReturnValue(true)
    vi.spyOn(Hls.prototype, 'loadSource').mockImplementation(() => undefined)
    vi.spyOn(Hls.prototype, 'attachMedia').mockImplementation(() => undefined)
    vi.spyOn(Hls.prototype, 'on').mockImplementation(() => Hls.prototype)
    vi.spyOn(Hls.prototype, 'destroy').mockImplementation(() => undefined)

    const pauseSpy = vi.spyOn(HTMLMediaElement.prototype, 'pause')
    const playstateListeners = new Set<(cmd: PlaystateCommand) => void>()
    const activeEncodingDeletes: Array<{ url: string; keepalive?: boolean }> = []

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input)
      const method = (init?.method || 'GET').toUpperCase()
      if (url === '/emby/Users/u-1') {
        return jsonRes({ Id: 'u-1', Name: 'Tester', Policy: { IsAdministrator: true } })
      }
      if (url === '/emby/Users/u-1/Items/hls-wp-1') {
        return jsonRes({ Id: 'hls-wp-1', Name: 'HLS 会话清理片', Type: 'Movie' })
      }
      if (url.startsWith('/emby/Items/hls-wp-1/PlaybackInfo')) {
        return jsonRes({
          PlaySessionId: 'ps-hls-wp-1',
          MediaSources: [
            {
              Id: 'src-hls-wp-1',
              Container: 'ts',
              SupportsDirectPlay: false,
              SupportsDirectStream: false,
              SupportsTranscoding: true,
              TranscodingUrl:
                '/emby/Videos/hls-wp-1/master.m3u8?MediaSourceId=src-hls-wp-1&PlaySessionId=ps-hls-wp-1',
              MediaStreams: [{ Index: 0, Type: 'Video', Codec: 'hevc' }],
            },
          ],
        })
      }
      if (url.startsWith('/emby/Videos/ActiveEncodings') && method === 'DELETE') {
        activeEncodingDeletes.push({ url, keepalive: init?.keepalive })
        return {
          ok: true,
          status: 204,
          headers: new Headers(),
          json: async () => undefined,
          text: async () => '',
        } as Response
      }
      if (url.startsWith('/emby/Sessions/Playing')) {
        return {
          ok: true,
          status: 204,
          headers: new Headers(),
          json: async () => undefined,
          text: async () => '',
        } as Response
      }
      return jsonRes({})
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const { container, unmount } = render(
      <QueryClientProvider client={qc}>
        <AuthProvider>
          <WebSocketContext.Provider
            value={{
              connected: true,
              subscribePlaystate: (cb) => {
                playstateListeners.add(cb)
                return () => {
                  playstateListeners.delete(cb)
                }
              },
            }}
          >
            <AudioPlayerProvider>
              <MemoryRouter initialEntries={['/play/hls-wp-1']}>
                <Routes>
                  <Route path="/play/:id" element={<PlayerPage />} />
                </Routes>
              </MemoryRouter>
            </AudioPlayerProvider>
          </WebSocketContext.Provider>
        </AuthProvider>
      </QueryClientProvider>,
    )

    const video = await waitFor(() => {
      const el = container.querySelector('video') as HTMLVideoElement | null
      expect(el).toBeTruthy()
      return el!
    })
    await waitFor(() => {
      expect(Hls.prototype.loadSource).toHaveBeenCalled()
    })

    pauseSpy.mockClear()

    // 1) 携带 PartyId 的广播（即使 ItemId 为空串或匹配当前影片）不得劫持独立播放页
    act(() => {
      for (const cb of playstateListeners) {
        cb({ Command: 'Pause', PartyId: 'party-room-1', ItemId: '' })
        cb({ Command: 'Seek', PartyId: 'party-room-1', ItemId: 'hls-wp-1', SeekPositionTicks: 500_000_000 })
      }
    })
    expect(pauseSpy).not.toHaveBeenCalled()
    expect(video.currentTime).toBe(0)

    // 2) pagehide 时对激活的 Server HLS 会话发起 keepalive DELETE /emby/Videos/ActiveEncodings
    window.dispatchEvent(new Event('pagehide'))
    await waitFor(() => {
      expect(
        activeEncodingDeletes.some(
          (d) =>
            d.keepalive === true &&
            d.url.includes('PlaySessionId=ps-hls-wp-1') &&
            d.url.includes('DeviceId='),
        ),
      ).toBe(true)
    })

    unmount()
  })

  it('gates Server HLS on video/audio transcode & remux permissions across Step 4, needsTrackSwitchRemux, WASM catch, StreamMkv fallback, and video onError', async () => {
    vi.spyOn(Hls, 'isSupported').mockReturnValue(true)
    const hlsLoadSpy = vi.spyOn(Hls.prototype, 'loadSource').mockImplementation(() => undefined)
    vi.spyOn(Hls.prototype, 'attachMedia').mockImplementation(() => undefined)
    vi.spyOn(Hls.prototype, 'on').mockImplementation(() => Hls.prototype)
    vi.spyOn(Hls.prototype, 'destroy').mockImplementation(() => undefined)

    saveAuth({
      accessToken: 'tok-member',
      userId: 'u-member',
      serverId: 'srv-1',
      userName: 'Member',
      isAdmin: false,
      deviceId: 'dev-member',
    })

    const renderPlayer = (
      route: string,
      policy: Record<string, boolean>,
      mediaSource: Record<string, unknown>,
    ) => {
      vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
        const url = String(input)
        if (url === '/emby/Users/u-member') {
          return jsonRes({ Id: 'u-member', Name: 'Member', Policy: policy })
        }
        if (url.startsWith('/emby/Users/u-member/Items/')) {
          return jsonRes({ Id: 'vid-1', Name: '测试影片', Type: 'Movie' })
        }
        if (url.includes('/PlaybackInfo')) {
          return jsonRes({ PlaySessionId: 'ps-gate-1', MediaSources: [mediaSource] })
        }
        if (url.startsWith('/emby/Sessions/Playing')) {
          return {
            ok: true,
            status: 204,
            headers: new Headers(),
            json: async () => undefined,
            text: async () => '',
          } as Response
        }
        return jsonRes({})
      })

      const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
      return render(
        <QueryClientProvider client={qc}>
          <AuthProvider>
            <AudioPlayerProvider>
              <MemoryRouter initialEntries={[route]}>
                <Routes>
                  <Route path="/play/:id" element={<PlayerPage />} />
                </Routes>
              </MemoryRouter>
            </AudioPlayerProvider>
          </AuthProvider>
        </QueryClientProvider>,
      )
    }

    // 1. Step 4 (large TS needing HLS) with all transcode/remux permissions disabled -> blocked, no master.m3u8
    hlsLoadSpy.mockClear()
    const r1 = renderPlayer(
      '/play/vid-1',
      {
        IsAdministrator: false,
        EnableVideoPlaybackTranscoding: false,
        EnableAudioPlaybackTranscoding: false,
        EnablePlaybackRemuxing: false,
      },
      {
        Id: 'ms-ts',
        Container: 'ts',
        Size: 500 * 1024 * 1024,
        SupportsDirectPlay: false,
        MediaStreams: [
          { Index: 0, Type: 'Video', Codec: 'h264' },
          { Index: 1, Type: 'Audio', Codec: 'aac' },
        ],
      },
    )
    expect(await screen.findByText(/需要管理员开启转码权限|Requires admin transcoding permission/i)).toBeInTheDocument()
    expect(hlsLoadSpy).not.toHaveBeenCalled()
    r1.unmount()

    // 2. needsTrackSwitchRemux (MP4 ?audio=2) without remux/transcode permission -> blocked, no master.m3u8
    hlsLoadSpy.mockClear()
    const r2 = renderPlayer(
      '/play/vid-1?audio=2',
      {
        IsAdministrator: false,
        EnableVideoPlaybackTranscoding: false,
        EnableAudioPlaybackTranscoding: false,
        EnablePlaybackRemuxing: false,
      },
      {
        Id: 'ms-mp4',
        Container: 'mp4',
        SupportsDirectPlay: true,
        DefaultAudioStreamIndex: 1,
        MediaStreams: [
          { Index: 0, Type: 'Video', Codec: 'h264' },
          { Index: 1, Type: 'Audio', Codec: 'aac', Language: 'eng' },
          { Index: 2, Type: 'Audio', Codec: 'aac', Language: 'jpn' },
        ],
      },
    )
    expect(await screen.findByText(/需要管理员开启转码权限|Requires admin transcoding permission/i)).toBeInTheDocument()
    expect(hlsLoadSpy).not.toHaveBeenCalled()
    r2.unmount()

    // 3. Remux-only user (EnablePlaybackRemuxing=true, transcoding=false):
    //    - H.264 + AAC MKV (preferWasmRemux=false) -> ALLOWED with VideoCodec=copy
    //    - H.264 + AC3 MKV (audio transcode needed, !canAudioTranscode) -> BLOCKED
    //    - MPEG2 + MP3 AVI (video transcode needed, !canServerTranscode) -> BLOCKED
    wasmRemuxerMod.setPreferWasmRemux(false)
    hlsLoadSpy.mockClear()
    const r3a = renderPlayer(
      '/play/vid-1',
      {
        IsAdministrator: false,
        EnableVideoPlaybackTranscoding: false,
        EnableAudioPlaybackTranscoding: false,
        EnablePlaybackRemuxing: true,
      },
      {
        Id: 'ms-mkv-aac',
        Container: 'mkv',
        Size: 500 * 1024 * 1024,
        SupportsDirectPlay: false,
        MediaStreams: [
          { Index: 0, Type: 'Video', Codec: 'h264' },
          { Index: 1, Type: 'Audio', Codec: 'aac' },
        ],
      },
    )
    await waitFor(() => {
      expect(hlsLoadSpy).toHaveBeenCalledTimes(1)
    })
    expect(hlsLoadSpy.mock.calls[0][0]).toContain('VideoCodec=copy')
    r3a.unmount()

    hlsLoadSpy.mockClear()
    const r3b = renderPlayer(
      '/play/vid-1',
      {
        IsAdministrator: false,
        EnableVideoPlaybackTranscoding: false,
        EnableAudioPlaybackTranscoding: false,
        EnablePlaybackRemuxing: true,
      },
      {
        Id: 'ms-mkv-ac3',
        Container: 'mkv',
        Size: 500 * 1024 * 1024,
        SupportsDirectPlay: false,
        MediaStreams: [
          { Index: 0, Type: 'Video', Codec: 'h264' },
          { Index: 1, Type: 'Audio', Codec: 'ac3' },
        ],
      },
    )
    expect(await screen.findByText(/需要管理员开启转码权限|Requires admin transcoding permission/i)).toBeInTheDocument()
    expect(hlsLoadSpy).not.toHaveBeenCalled()
    r3b.unmount()

    hlsLoadSpy.mockClear()
    const r3c = renderPlayer(
      '/play/vid-1',
      {
        IsAdministrator: false,
        EnableVideoPlaybackTranscoding: false,
        EnableAudioPlaybackTranscoding: false,
        EnablePlaybackRemuxing: true,
      },
      {
        Id: 'ms-avi-mpeg2',
        Container: 'avi',
        Size: 500 * 1024 * 1024,
        SupportsDirectPlay: false,
        MediaStreams: [
          { Index: 0, Type: 'Video', Codec: 'mpeg2video' },
          { Index: 1, Type: 'Audio', Codec: 'mp3' },
        ],
      },
    )
    expect(await screen.findByText(/需要管理员开启转码权限|Requires admin transcoding permission/i)).toBeInTheDocument()
    expect(hlsLoadSpy).not.toHaveBeenCalled()
    r3c.unmount()

    // 4. mountWasmRemux().catch without transcode/remux permission -> aborts cleanly, no master.m3u8
    wasmRemuxerMod.setPreferWasmRemux(true)
    vi.spyOn(wasmRemuxerMod, 'canUseWasmRemux').mockReturnValue(true)
    vi.spyOn(wasmRemuxerMod.WasmRemuxer.prototype, 'remuxToMP4').mockRejectedValue(
      new Error('WASM boom'),
    )
    hlsLoadSpy.mockClear()
    const r4 = renderPlayer(
      '/play/vid-1',
      {
        IsAdministrator: false,
        EnableVideoPlaybackTranscoding: false,
        EnableAudioPlaybackTranscoding: false,
        EnablePlaybackRemuxing: false,
      },
      {
        Id: 'ms-small-ts',
        Container: 'ts',
        Size: 10 * 1024 * 1024,
        SupportsDirectPlay: false,
        MediaStreams: [
          { Index: 0, Type: 'Video', Codec: 'h264' },
          { Index: 1, Type: 'Audio', Codec: 'aac' },
        ],
      },
    )
    expect(await screen.findByText(/需要管理员开启转码权限|Requires admin transcoding permission/i)).toBeInTheDocument()
    expect(hlsLoadSpy).not.toHaveBeenCalled()
    r4.unmount()

    // 5. fallbackFromStreamMkv without transcode/remux permission -> aborts cleanly, no master.m3u8
    const origMS = globalThis.MediaSource
    // @ts-expect-error mock MediaSource
    globalThis.MediaSource = {
      isTypeSupported: vi.fn(() => true),
    }
    vi.spyOn(StreamMkvRemuxer.prototype, 'attach').mockRejectedValue(new Error('MKV demux fail'))
    hlsLoadSpy.mockClear()
    try {
      const r5 = renderPlayer(
        '/play/vid-1',
        {
          IsAdministrator: false,
          EnableVideoPlaybackTranscoding: false,
          EnableAudioPlaybackTranscoding: false,
          EnablePlaybackRemuxing: false,
        },
        {
          Id: 'ms-big-mkv',
          Container: 'mkv',
          Size: 500 * 1024 * 1024,
          SupportsDirectPlay: false,
          MediaStreams: [
            { Index: 0, Type: 'Video', Codec: 'h264' },
            { Index: 1, Type: 'Audio', Codec: 'aac' },
          ],
        },
      )
      expect(await screen.findByText(/需要管理员开启转码权限|Requires admin transcoding permission/i)).toBeInTheDocument()
      expect(hlsLoadSpy).not.toHaveBeenCalled()
      r5.unmount()
    } finally {
      globalThis.MediaSource = origMS
    }

    // 6. <video onError> during DirectPlay without video transcode permission -> aborts cleanly, no master.m3u8
    hlsLoadSpy.mockClear()
    const r6 = renderPlayer(
      '/play/vid-1',
      {
        IsAdministrator: false,
        EnableVideoPlaybackTranscoding: false,
        EnableAudioPlaybackTranscoding: false,
        EnablePlaybackRemuxing: true,
      },
      {
        Id: 'ms-direct-mp4',
        Container: 'mp4',
        SupportsDirectPlay: true,
        MediaStreams: [
          { Index: 0, Type: 'Video', Codec: 'h264' },
          { Index: 1, Type: 'Audio', Codec: 'aac' },
        ],
      },
    )
    const videoEl = r6.container.querySelector('video') as HTMLVideoElement
    await waitFor(() => {
      expect(videoEl.src).toContain('MediaSourceId=ms-direct-mp4')
    })
    fireEvent.error(videoEl)
    expect(await screen.findByText(/需要管理员开启转码权限|Requires admin transcoding permission/i)).toBeInTheDocument()
    expect(hlsLoadSpy).not.toHaveBeenCalled()
    r6.unmount()
  })

  it('does not retry HTTP 401/403 in Hls.Events.ERROR and immediately shows permission error on 403', async () => {
    let hlsErrorHandler:
      | ((
          evt: string,
          data: { fatal: boolean; type: string; details: string; response?: { code: number } },
        ) => void)
      | null = null

    vi.spyOn(Hls, 'isSupported').mockReturnValue(true)
    vi.spyOn(Hls.prototype, 'loadSource').mockImplementation(() => undefined)
    vi.spyOn(Hls.prototype, 'attachMedia').mockImplementation(() => undefined)
    const startLoadSpy = vi.spyOn(Hls.prototype, 'startLoad').mockImplementation(() => undefined)
    const destroySpy = vi.spyOn(Hls.prototype, 'destroy').mockImplementation(() => undefined)
    vi.spyOn(Hls.prototype, 'on').mockImplementation(function (
      this: Hls,
      event: string,
      cb: (...args: unknown[]) => void,
    ) {
      if (event === Hls.Events.ERROR) {
        hlsErrorHandler = cb as typeof hlsErrorHandler
      }
      return this
    } as unknown as Hls['on'])

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url === '/emby/Users/u-1') {
        return jsonRes({ Id: 'u-1', Name: 'Tester', Policy: { IsAdministrator: true } })
      }
      if (url === '/emby/Users/u-1/Items/hls-403-1') {
        return jsonRes({ Id: 'hls-403-1', Name: 'HLS 403 测试片', Type: 'Movie' })
      }
      if (url.startsWith('/emby/Items/hls-403-1/PlaybackInfo')) {
        return jsonRes({
          PlaySessionId: 'ps-403',
          MediaSources: [
            {
              Id: 'src-403',
              Container: 'ts',
              SupportsDirectPlay: false,
              TranscodingUrl: '/emby/Videos/hls-403-1/master.m3u8?MediaSourceId=src-403',
              MediaStreams: [{ Index: 0, Type: 'Video', Codec: 'hevc' }],
            },
          ],
        })
      }
      if (url.startsWith('/emby/Sessions/Playing')) {
        return {
          ok: true,
          status: 204,
          headers: new Headers(),
          json: async () => undefined,
          text: async () => '',
        } as Response
      }
      return jsonRes({})
    })

    const renderHlsTest = () => {
      const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
      return render(
        <QueryClientProvider client={qc}>
          <AuthProvider>
            <AudioPlayerProvider>
              <MemoryRouter initialEntries={['/play/hls-403-1']}>
                <Routes>
                  <Route path="/play/:id" element={<PlayerPage />} />
                </Routes>
              </MemoryRouter>
            </AudioPlayerProvider>
          </AuthProvider>
        </QueryClientProvider>,
      )
    }

    // HTTP 403 -> zero startLoad retries, immediate destroy, shows transcodePermissionRequired
    const r403 = renderHlsTest()
    await waitFor(() => {
      expect(hlsErrorHandler).not.toBeNull()
    })
    act(() => {
      hlsErrorHandler!(Hls.Events.ERROR, {
        fatal: true,
        type: Hls.ErrorTypes.NETWORK_ERROR,
        details: 'manifestLoadError',
        response: { code: 403 },
      })
    })
    expect(startLoadSpy).not.toHaveBeenCalled()
    expect(destroySpy).toHaveBeenCalledTimes(1)
    expect(
      await screen.findByText(/需要管理员开启转码权限|Requires admin transcoding permission/i),
    ).toBeInTheDocument()
    r403.unmount()

    // HTTP 401 -> zero startLoad retries, immediate destroy
    hlsErrorHandler = null
    startLoadSpy.mockClear()
    destroySpy.mockClear()
    const r401 = renderHlsTest()
    await waitFor(() => {
      expect(hlsErrorHandler).not.toBeNull()
    })
    act(() => {
      hlsErrorHandler!(Hls.Events.ERROR, {
        fatal: true,
        type: Hls.ErrorTypes.NETWORK_ERROR,
        details: 'manifestLoadError',
        response: { code: 401 },
      })
    })
    expect(startLoadSpy).not.toHaveBeenCalled()
    expect(destroySpy).toHaveBeenCalledTimes(1)
    expect(await screen.findByText(/无法播放该媒体|Unable to play media/i)).toBeInTheDocument()
    r401.unmount()
  })

  it('excludes Audio, AudioBook, Book, and Photo from PlayerPage playlistVideoItems queue', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input)
      if (url === '/emby/Users/u-1') {
        return jsonRes({ Id: 'u-1', Name: 'Tester', Policy: { IsAdministrator: true } })
      }
      if (url === '/emby/Users/u-1/Items/vid-first') {
        return jsonRes({ Id: 'vid-first', Name: '第一部影片', Type: 'Movie' })
      }
      if (url.startsWith('/emby/Items/vid-first/PlaybackInfo')) {
        return jsonRes({
          PlaySessionId: 'ps-pl-filter',
          MediaSources: [
            {
              Id: 'src-first',
              Container: 'mp4',
              SupportsDirectPlay: true,
              MediaStreams: [
                { Index: 0, Type: 'Video', Codec: 'h264' },
                { Index: 1, Type: 'Audio', Codec: 'aac' },
              ],
            },
          ],
        })
      }
      if (url.startsWith('/emby/Playlists/pl-mixed/Items')) {
        return jsonRes({
          Items: [
            { Id: 'vid-first', Name: '第一部影片', Type: 'Movie', MediaType: 'Video' },
            { Id: 'song-1', Name: '插曲', Type: 'Audio', MediaType: 'Audio' },
            { Id: 'ab-1', Name: '有声书', Type: 'AudioBook', MediaType: 'Audio' },
            { Id: 'book-1', Name: '原著电子书', Type: 'Book' },
            { Id: 'photo-1', Name: '剧照', Type: 'Photo' },
            { Id: 'vid-second', Name: '第二部影片', Type: 'Movie', MediaType: 'Video' },
          ],
          TotalRecordCount: 6,
        })
      }
      if (url.startsWith('/emby/Sessions/Playing')) {
        return {
          ok: true,
          status: 204,
          headers: new Headers(),
          json: async () => undefined,
          text: async () => '',
        } as Response
      }
      return jsonRes({})
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const { container } = render(
      <QueryClientProvider client={qc}>
        <AuthProvider>
          <AudioPlayerProvider>
            <MemoryRouter initialEntries={['/play/vid-first?playlistId=pl-mixed']}>
              <Routes>
                <Route path="/play/:id" element={<PlayerPage />} />
              </Routes>
              <LocationProbe />
            </MemoryRouter>
          </AudioPlayerProvider>
        </AuthProvider>
      </QueryClientProvider>,
    )

    const video = container.querySelector('video') as HTMLVideoElement
    await waitFor(() => {
      expect(video.src).toContain('MediaSourceId=src-first')
    })

    // Trigger video ended -> nextUpCountdown should target vid-second (skipping Audio/AudioBook/Book/Photo)
    fireEvent.ended(video)
    expect(await screen.findByText('第二部影片')).toBeInTheDocument()
    expect(screen.queryByText('插曲')).not.toBeInTheDocument()
    expect(screen.queryByText('有声书')).not.toBeInTheDocument()
    expect(screen.queryByText('原著电子书')).not.toBeInTheDocument()
    expect(screen.queryByText('剧照')).not.toBeInTheDocument()
  })

  it('prefers VideoCodec=copy + SegmentContainer=m4s for admin HEVC HLS fallback and auto-escalates on fatal MEDIA_ERROR', async () => {
    saveAuth({
      accessToken: 'tok-admin-copy',
      userId: 'u-admin',
      serverId: 'srv-1',
      userName: 'admin',
      isAdmin: true,
      deviceId: 'dev-admin',
    })

    const origMS = globalThis.MediaSource
    let hlsErrorHandler:
      | ((evt: string, data: { fatal: boolean; type: string; details: string }) => void)
      | null = null
    const loadedUrls: string[] = []

    vi.spyOn(Hls, 'isSupported').mockReturnValue(true)
    vi.spyOn(Hls.prototype, 'loadSource').mockImplementation((url: string) => {
      loadedUrls.push(url)
    })
    vi.spyOn(Hls.prototype, 'attachMedia').mockImplementation(() => undefined)
    vi.spyOn(Hls.prototype, 'recoverMediaError').mockImplementation(() => undefined)
    vi.spyOn(Hls.prototype, 'destroy').mockImplementation(() => undefined)
    vi.spyOn(Hls.prototype, 'on').mockImplementation(function (
      this: Hls,
      event: string,
      handler: (...args: unknown[]) => void,
    ) {
      if (event === Hls.Events.ERROR) {
        hlsErrorHandler = handler as typeof hlsErrorHandler
      }
      return this
    } as unknown as Hls['on'])

    wasmRemuxerMod.setPreferWasmRemux(false)
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
      if (url === '/emby/Users/u-admin') {
        return jsonRes({
          Id: 'u-admin',
          Name: 'admin',
          Policy: {
            IsAdministrator: true,
            EnableVideoPlaybackTranscoding: true,
            EnableAudioPlaybackTranscoding: true,
            EnablePlaybackRemuxing: true,
          },
        })
      }
      if (url === '/emby/Users/u-admin/Items/hevc-mkv-1') {
        return jsonRes({ Id: 'hevc-mkv-1', Name: 'HEVC BluRay', Type: 'Movie' })
      }
      if (url.startsWith('/emby/Items/hevc-mkv-1/PlaybackInfo')) {
        return jsonRes({
          PlaySessionId: 'ps-hevc-copy',
          MediaSources: [
            {
              Id: 'ms-hevc-1',
              Container: 'mkv',
              Size: 10 * 1024 * 1024 * 1024,
              SupportsDirectPlay: false,
              TranscodingUrl: '/emby/Videos/hevc-mkv-1/master.m3u8?MediaSourceId=ms-hevc-1&PlaySessionId=ps-hevc-copy&VideoCodec=copy&AudioCodec=aac',
              MediaStreams: [
                { Index: 0, Type: 'Video', Codec: 'hevc', BitDepth: 10, Profile: 'Main 10' },
                { Index: 1, Type: 'Audio', Codec: 'ac3', Channels: 6 },
              ],
            },
          ],
        })
      }
      if (url.startsWith('/emby/Sessions/Playing')) {
        return { ok: true, status: 204, headers: new Headers(), json: async () => undefined, text: async () => '' } as Response
      }
      return jsonRes({})
    })

    // 1. Browser supports 10-bit HEVC (Main 10: hvc1.2.4) in MSE -> injects SegmentContainer=m4s even when Tier 4 TranscodingUrl already has VideoCodec=copy
    // @ts-expect-error mock MediaSource
    globalThis.MediaSource = {
      isTypeSupported: vi.fn((mime: string) => mime.includes('hvc1.2.4') || mime.includes('avc1')),
    }
    try {
      const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
      const r1 = render(
        <QueryClientProvider client={qc}>
          <AuthProvider>
            <AudioPlayerProvider>
              <MemoryRouter initialEntries={['/play/hevc-mkv-1']}>
                <Routes>
                  <Route path="/play/:id" element={<PlayerPage />} />
                </Routes>
              </MemoryRouter>
            </AudioPlayerProvider>
          </AuthProvider>
        </QueryClientProvider>,
      )

      await waitFor(() => {
        expect(loadedUrls.length).toBe(1)
      })
      expect(loadedUrls[0]).toContain('VideoCodec=copy')
      expect(loadedUrls[0]).toContain('SegmentContainer=m4s')

      // 2. Fatal MEDIA_ERROR after 2 recovery attempts -> auto-escalates to full H.264 transcode with distinct PlaySessionId
      expect(hlsErrorHandler).not.toBeNull()
      act(() => {
        hlsErrorHandler?.(Hls.Events.ERROR, { fatal: true, type: Hls.ErrorTypes.MEDIA_ERROR, details: 'bufferAppendError' })
        hlsErrorHandler?.(Hls.Events.ERROR, { fatal: true, type: Hls.ErrorTypes.MEDIA_ERROR, details: 'bufferAppendError' })
        hlsErrorHandler?.(Hls.Events.ERROR, { fatal: true, type: Hls.ErrorTypes.MEDIA_ERROR, details: 'bufferAppendError' })
      })

      await waitFor(() => {
        expect(loadedUrls.length).toBe(2)
      })
      expect(loadedUrls[1]).not.toContain('VideoCodec=copy')
      expect(loadedUrls[1]).not.toContain('SegmentContainer=m4s')
      expect(loadedUrls[1]).toContain('PlaySessionId=ps-hevc-copy-tc')
      r1.unmount()

      // 3. Browser WITHOUT 10-bit HEVC support (e.g. Firefox or 8-bit-only decoder) -> strips Tier 4 VideoCodec=copy and transcodes HEVC -> H.264
      loadedUrls.length = 0
      // @ts-expect-error mock MediaSource without 10-bit HEVC
      globalThis.MediaSource = {
        isTypeSupported: vi.fn((mime: string) => mime.includes('avc1') || mime.includes('hvc1.1.6')),
      }
      const qc2 = new QueryClient({ defaultOptions: { queries: { retry: false } } })
      const r2 = render(
        <QueryClientProvider client={qc2}>
          <AuthProvider>
            <AudioPlayerProvider>
              <MemoryRouter initialEntries={['/play/hevc-mkv-1']}>
                <Routes>
                  <Route path="/play/:id" element={<PlayerPage />} />
                </Routes>
              </MemoryRouter>
            </AudioPlayerProvider>
          </AuthProvider>
        </QueryClientProvider>,
      )

      await waitFor(() => {
        expect(loadedUrls.length).toBe(1)
      })
      expect(loadedUrls[0]).not.toContain('VideoCodec=copy')
      expect(loadedUrls[0]).not.toContain('SegmentContainer=m4s')
      r2.unmount()
    } finally {
      globalThis.MediaSource = origMS
      wasmRemuxerMod.setPreferWasmRemux(true)
    }
  })
})
