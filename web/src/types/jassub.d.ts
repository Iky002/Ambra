declare module 'jassub' {
  export interface JassubOptions {
    video?: HTMLVideoElement
    canvas?: HTMLCanvasElement
    subUrl?: string
    subContent?: string
    workerUrl?: string
    wasmUrl?: string
    modernWasmUrl?: string
    legacyWasmUrl?: string
    fallbackFont?: string
    fonts?: string[]
    availableFonts?: Record<string, string>
    debug?: boolean
    prescaleFactor?: number
    prescaleHeightLimit?: number
    maxRenderHeight?: number
    dropAllAnimations?: boolean
    offscreenRender?: boolean
    onDemandRender?: boolean
    targetFps?: number
    timeOffset?: number
  }

  export default class JASSUB extends EventTarget {
    constructor(options: JassubOptions)
    ready?: Promise<void>
    _loaded?: Promise<void>
    timeOffset?: number
    setTrackByUrl(url: string): void
    setTrack(content: string): void
    freeTrack(): void
    setVideo(video: HTMLVideoElement): void
    setCurrentTime?(isPaused?: boolean, currentTime?: number, rate?: number): void
    resize(width?: number, height?: number, top?: number, left?: number, force?: boolean): void
    destroy(): Promise<void> | void
  }
}

declare module 'jassub/dist/jassub-worker.js?url' {
  const src: string
  export default src
}
declare module 'jassub/dist/jassub-worker.wasm?url' {
  const src: string
  export default src
}
declare module 'jassub/dist/jassub-worker-modern.wasm?url' {
  const src: string
  export default src
}
declare module 'jassub/dist/default.woff2?url' {
  const src: string
  export default src
}
