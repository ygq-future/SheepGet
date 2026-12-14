import { formatBytes, isKnownMediaExtension, mimeShortLabel, type MediaResource } from './media';
import { isExtensionContextValid, safeSendMessage } from './runtime';
import { createThrottledRunner } from './throttle';
import type { HandoverResponse, HLSVariantOption } from './types';

export const MEDIA_BAR_MARGIN = 10;
export const MEDIA_BAR_VIEWPORT_PADDING = 8;
export const MEDIA_BAR_MIN_VIDEO_WIDTH = 100;
export const MEDIA_BAR_MIN_VIDEO_HEIGHT = 60;
/** 页面 DOM 变更后重扫播放器的最小间隔：高变更页面（弹幕、聊天、虚拟列表）每秒能抛上千条记录。 */
export const MEDIA_BAR_SCAN_INTERVAL_MS = 200;

/**
 * 一条变更记录是否完全由我们自己插入/移除的悬浮条宿主引起。
 *
 * 悬浮条本身就是插进 body 的节点，不排除掉的话「插入悬浮条」会再触发一次全页扫描，
 * 页面越活跃扫描越频繁。
 */
function isSameMediaResource(a?: MediaResource, b?: MediaResource): boolean {
  if (a === b) return true;
  if (!a || !b) return false;
  return (
    a.id === b.id &&
    a.url === b.url &&
    a.isHls === b.isHls &&
    a.filename === b.filename &&
    a.mimeType === b.mimeType &&
    a.totalBytes === b.totalBytes &&
    a.probeDuration === b.probeDuration &&
    a.probeTotalBytes === b.probeTotalBytes &&
    a.probeVariants === b.probeVariants
  );
}

function escapeHtml(text: string): string {
  return text
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

export function isOwnMutation(
  record: Pick<MutationRecord, 'addedNodes' | 'removedNodes'>,
  hosts: WeakSet<Node>,
): boolean {
  if (record.addedNodes.length === 0 && record.removedNodes.length === 0) {
    return true;
  }
  for (const node of record.addedNodes) {
    if (!hosts.has(node)) return false;
  }
  for (const node of record.removedNodes) {
    if (!hosts.has(node)) return false;
  }
  return true;
}

export interface RectLike {
  top: number;
  right: number;
  bottom: number;
  left: number;
  width: number;
  height: number;
}

export interface SizeLike {
  width: number;
  height: number;
}

export interface BarPosition {
  visible: boolean;
  left: number;
  top: number;
}

// 悬浮条停靠在对应播放器右上角外侧：右边缘与播放器对齐，整体位于画面上方，
// 因此不遮挡任何画面内容。上方放不下（播放器贴着视口顶、或被滚动到顶部）时退到播放器
// 下方，同样在画面之外；只有当播放器占满视口、上下都没有位置时才落回视口内。
// 播放器完全离开视口或小到放不下悬浮条时不显示。
export function computeBarPosition(
  videoRect: RectLike,
  viewport: SizeLike,
  bar: SizeLike,
): BarPosition {
  if (
    videoRect.width < MEDIA_BAR_MIN_VIDEO_WIDTH ||
    videoRect.height < MEDIA_BAR_MIN_VIDEO_HEIGHT
  ) {
    return { visible: false, left: 0, top: 0 };
  }

  const offscreen =
    videoRect.bottom <= 0 ||
    videoRect.right <= 0 ||
    videoRect.top >= viewport.height ||
    videoRect.left >= viewport.width;
  if (offscreen) {
    return { visible: false, left: 0, top: 0 };
  }

  const maxLeft = Math.max(
    MEDIA_BAR_VIEWPORT_PADDING,
    viewport.width - bar.width - MEDIA_BAR_VIEWPORT_PADDING,
  );
  const left = Math.min(Math.max(videoRect.right - bar.width, MEDIA_BAR_VIEWPORT_PADDING), maxLeft);

  const minTop = MEDIA_BAR_VIEWPORT_PADDING;
  const maxTop = Math.max(minTop, viewport.height - bar.height - MEDIA_BAR_VIEWPORT_PADDING);
  const above = videoRect.top - MEDIA_BAR_MARGIN - bar.height;
  const below = videoRect.bottom + MEDIA_BAR_MARGIN;
  const top = above >= minTop ? above : below <= maxTop ? below : minTop;

  return { visible: true, left, top };
}

export function shouldShowDismissAll(activeCount: number): boolean {
  return activeCount > 1;
}

export type PlayerTarget = HTMLVideoElement | HTMLIFrameElement;

export const SHEEPGET_PLAYER_FRAME_DETECTED = 'SHEEPGET_PLAYER_FRAME_DETECTED';
export const SHEEPGET_PLAYER_FRAME_CLAIMED = 'SHEEPGET_PLAYER_FRAME_CLAIMED';

export interface PlayerFrameDetectedMessage {
  type: typeof SHEEPGET_PLAYER_FRAME_DETECTED;
  version: 1;
  src?: string;
}

export interface PlayerFrameClaimedMessage {
  type: typeof SHEEPGET_PLAYER_FRAME_CLAIMED;
  version: 1;
}

/**
 * 从 HTMLMediaElement (video/audio) 提取可能的所有候选媒体 URL（归一化为完整绝对 URL）。
 * 优先取 currentSrc / src，若无则扫描子级 <source> 元素的 src。
 */
export function extractMediaUrls(target: PlayerTarget | HTMLMediaElement | Element): string[] {
  const urls: string[] = [];
  if (!target || typeof target !== 'object' || !('tagName' in target)) return urls;

  const media = target as HTMLMediaElement;
  const rawSources: string[] = [];

  if (media.currentSrc) rawSources.push(media.currentSrc);

  // HTML 中显式写了 <video src=""> 或 <source src="#"> 时，DOM 的 .src IDL 属性会被浏览器
  // 解析成当前网页 URL 本身（例如 view_video.php?...）；只在原属性非空且非纯锚点时采用。
  const rawVideoSrcAttr = media.getAttribute?.('src');
  const hasInvalidVideoAttr =
    rawVideoSrcAttr !== null &&
    rawVideoSrcAttr !== undefined &&
    (rawVideoSrcAttr.trim() === '' || rawVideoSrcAttr.trim().startsWith('#'));
  if (!hasInvalidVideoAttr) {
    if (media.src) rawSources.push(media.src);
    if (rawVideoSrcAttr) rawSources.push(rawVideoSrcAttr);
  }

  if ('querySelectorAll' in media && typeof media.querySelectorAll === 'function') {
    try {
      const sources = media.querySelectorAll('source');
      for (const s of Array.from(sources)) {
        const rawAttr = s.getAttribute?.('src');
        const invalidAttr =
          rawAttr !== null &&
          rawAttr !== undefined &&
          (rawAttr.trim() === '' || rawAttr.trim().startsWith('#'));
        if (invalidAttr) continue;
        if (s.src) rawSources.push(s.src);
        if (rawAttr) rawSources.push(rawAttr);
      }
    } catch {
      // Ignore DOM query error
    }
  }

  const hasLocation = typeof location !== 'undefined' && Boolean(location.href);
  const base = hasLocation ? location.href : 'http://localhost';
  const pageBaseNoHash = hasLocation ? location.href.split('#')[0] : '';
  for (const raw of rawSources) {
    const trimmed = raw.trim();
    if (!trimmed || trimmed.startsWith('#')) continue;
    if (trimmed.startsWith('blob:') || trimmed.startsWith('data:')) {
      if (!urls.includes(trimmed)) urls.push(trimmed);
      continue;
    }
    try {
      const resolved = new URL(trimmed, base).href;
      if (pageBaseNoHash && resolved.split('#')[0] === pageBaseNoHash) {
        continue;
      }
      if (!urls.includes(resolved)) {
        urls.push(resolved);
      }
    } catch {
      if (!urls.includes(trimmed)) {
        urls.push(trimmed);
      }
    }
  }

  return urls;
}

interface TrackedPlayer {
  target: PlayerTarget;
  container: HTMLDivElement;
  shadowRoot: ShadowRoot;
  dismissed: boolean;
  delegatedToParent?: boolean;
  initialSrc?: string;
  resource?: MediaResource;
  /** 预拉取到的清晰度列表 */
  variants?: HLSVariantOption[];
  loadingVariants?: boolean;
  /** 悬浮条菜单里选定的清晰度地址；交接时随资源一起带上。 */
  variantUri?: string;
  statusTimer?: ReturnType<typeof setTimeout>;
  menuCloseTimer?: ReturnType<typeof setTimeout>;
  closeAllMenuTimer?: ReturnType<typeof setTimeout>;
  variantMenuCleanup?: () => void;
  statusClickOverride?: () => void;
  videoCleanup?: () => void;
}

export class MediaBarManager {
  private players = new Map<PlayerTarget, TrackedPlayer>();
  private intersectionObserver?: IntersectionObserver;
  private resizeObserver?: ResizeObserver;
  private mutationObserver: MutationObserver | null = null;
  private scanRunner: ReturnType<typeof createThrottledRunner> | null = null;
  // 自己插进页面的悬浮条宿主：它们引起的 DOM 变更不该再触发一次全页扫描。
  // 用 WeakSet 而不是在卸载时删除：移除记录是异步送达的，删除之后就认不出那是我们自己的节点了；
  // WeakSet 也不会让已卸载的节点留下来。
  private hosts = new WeakSet<Node>();
  private availableResources: MediaResource[] = [];
  private frame = 0;
  private allDismissed = false;
  private isContextInvalidated = false;

  constructor() {
    // 播放器进出视口、被显示/隐藏都会由交叉观察器抛出，作为重算位置的触发点。
    if (typeof IntersectionObserver !== 'undefined') {
      this.intersectionObserver = new IntersectionObserver(
        () => {
          this.scheduleUpdate();
        },
        { threshold: [0, 0.1, 0.5, 1.0] },
      );
    }

    // 播放器自身的尺寸会随站点布局变化（懒布局、剧场模式、响应式），
    // 不跟随重算就会停在首次测量到的位置上。
    if (typeof ResizeObserver !== 'undefined') {
      this.resizeObserver = new ResizeObserver(() => {
        this.scheduleUpdate();
      });
    }
  }

  start() {
    this.scanVideos();

    // 动态插入的播放器靠 DOM 变更发现。高变更页面每秒能抛出上千条记录，因此：
    // 1) 自己插入的悬浮条宿主不算变更；2) 扫描按固定间隔合并，且不会被持续变更饿死。
    this.scanRunner = createThrottledRunner(() => this.scanVideos(), MEDIA_BAR_SCAN_INTERVAL_MS);
    this.mutationObserver = new MutationObserver((records) => {
      if (records.every((record) => isOwnMutation(record, this.hosts))) {
        return;
      }
      this.scanRunner?.trigger();
    });
    this.mutationObserver.observe(document.body || document.documentElement, {
      childList: true,
      subtree: true,
    });

    // 滚动事件不冒泡但会经过捕获路径，因此页面内滚动容器也能触发重算
    document.addEventListener('scroll', this.handleViewportChange, {
      capture: true,
      passive: true,
    });
    window.addEventListener('resize', this.handleViewportChange, { passive: true });
    document.addEventListener('fullscreenchange', this.handleViewportChange);
    if (typeof window !== 'undefined') {
      window.addEventListener('message', this.handleWindowMessage);
    }
  }

  stop() {
    this.intersectionObserver?.disconnect();
    this.resizeObserver?.disconnect();
    this.mutationObserver?.disconnect();
    this.scanRunner?.cancel();
    this.scanRunner = null;
    document.removeEventListener('scroll', this.handleViewportChange, { capture: true });
    window.removeEventListener('resize', this.handleViewportChange);
    document.removeEventListener('fullscreenchange', this.handleViewportChange);
    if (typeof window !== 'undefined') {
      window.removeEventListener('message', this.handleWindowMessage);
    }
    if (this.frame) {
      cancelAnimationFrame(this.frame);
      this.frame = 0;
    }

    for (const [target, tracked] of this.players.entries()) {
      this.teardownPlayer(target, tracked);
    }
    this.players.clear();
  }

  setResources(resources: MediaResource[]) {
    this.availableResources = resources;
    // Re-associate players with newly available resources
    for (const tracked of this.players.values()) {
      const prevResource = tracked.resource;
      this.associateResource(tracked);
      // 只有在关联资源真正发生改变（例如此前未关联，现在新探测到了资源；或者切换了视频源）时才重新渲染。
      // 绝不能在资源未变时反复调用 renderBar 重建 DOM，否则会造成闪烁并销毁正在展示的清晰度下拉菜单。
      if (!isSameMediaResource(tracked.resource, prevResource)) {
        if (!tracked.shadowRoot?.querySelector?.('.variant-menu')) {
          this.renderBar(tracked);
        }
      }
    }
    this.scheduleUpdate();
  }

  isInvalidated(): boolean {
    return this.isContextInvalidated || !isExtensionContextValid();
  }

  private markContextInvalidated() {
    this.isContextInvalidated = true;
    if (this.mutationObserver) {
      this.mutationObserver.disconnect();
      this.mutationObserver = null;
    }
  }

  private showReloadPrompt(tracked: TrackedPlayer) {
    this.markContextInvalidated();
    this.showStatus(
      tracked,
      '扩展已更新，点击刷新',
      '#f59e0b',
      0,
      () => {
        window.location.reload();
      },
      '扩展已重载或更新，点击刷新网页后恢复使用',
    );
  }

  isAllDismissed(): boolean {
    return this.allDismissed;
  }

  getActivePlayerCount(): number {
    if (this.allDismissed) return 0;
    let count = 0;
    for (const [target, tracked] of this.players.entries()) {
      if (!tracked.dismissed && (target.isConnected ?? true)) {
        count++;
      }
    }
    return count;
  }

  shouldShowDismissAllOption(): boolean {
    return !this.allDismissed && shouldShowDismissAll(this.getActivePlayerCount());
  }

  dismissSinglePlayer(target: PlayerTarget) {
    const tracked = this.players.get(target);
    if (tracked) {
      tracked.dismissed = true;
      if (tracked.container?.style) {
        tracked.container.style.display = 'none';
      }
      this.teardownPlayer(target, tracked);
    }
  }

  dismissAll() {
    this.allDismissed = true;
    for (const [target, tracked] of this.players.entries()) {
      tracked.dismissed = true;
      if (tracked.container?.style) {
        tracked.container.style.display = 'none';
      }
      this.teardownPlayer(target, tracked);
    }
  }

  private cleanupVariantMenu(tracked: TrackedPlayer) {
    tracked.variantMenuCleanup?.();
    tracked.variantMenuCleanup = undefined;
    tracked.shadowRoot?.querySelector?.('.variant-menu')?.remove();
  }

  private cleanupTrackedMenus(tracked: TrackedPlayer) {
    if (tracked.statusTimer) {
      clearTimeout(tracked.statusTimer);
      tracked.statusTimer = undefined;
    }
    if (tracked.menuCloseTimer) {
      clearTimeout(tracked.menuCloseTimer);
      tracked.menuCloseTimer = undefined;
    }
    if (tracked.closeAllMenuTimer) {
      clearTimeout(tracked.closeAllMenuTimer);
      tracked.closeAllMenuTimer = undefined;
    }
    tracked.statusClickOverride = undefined;
    this.cleanupVariantMenu(tracked);
    const closeAllMenu = tracked.shadowRoot?.querySelector?.('.close-all-menu');
    if (closeAllMenu) {
      closeAllMenu.remove();
      const bar = tracked.shadowRoot?.getElementById?.('bar');
      if (bar) {
        bar.style.borderBottomLeftRadius = '14px';
        bar.style.borderBottomRightRadius = '14px';
      }
    }
  }

  private teardownPlayer(target: PlayerTarget, tracked: TrackedPlayer) {
    this.intersectionObserver?.unobserve(target);
    this.resizeObserver?.unobserve(target);
    const bar = tracked.shadowRoot?.getElementById?.('bar');
    if (bar && this.resizeObserver) {
      this.resizeObserver.unobserve(bar);
    }
    tracked.videoCleanup?.();
    this.cleanupTrackedMenus(tracked);
    tracked.container?.remove?.();
  }

  registerTestPlayer(target: PlayerTarget, tracked?: Partial<TrackedPlayer>) {
    this.players.set(target, {
      target,
      container: tracked?.container ?? ({ style: {} } as HTMLDivElement),
      shadowRoot:
        tracked?.shadowRoot ??
        ({ querySelector: () => null, getElementById: () => null } as unknown as ShadowRoot),
      dismissed: tracked?.dismissed ?? false,
      ...tracked,
    });
  }

  testTriggerDownload(target: PlayerTarget) {
    const tracked = this.players.get(target);
    if (tracked) {
      this.triggerDownload(tracked);
    }
  }

  getTrackedPlayer(target: PlayerTarget): TrackedPlayer | undefined {
    return this.players.get(target);
  }

  setPlayerDelegated(target: PlayerTarget, delegated: boolean) {
    const tracked = this.players.get(target);
    if (tracked) {
      tracked.delegatedToParent = delegated;
      this.update(tracked);
    }
  }

  handleFullscreenChange() {
    for (const tracked of this.players.values()) {
      this.update(tracked);
    }
  }

  handleWindowMessage = (event: MessageEvent) => {
    const data = event.data;
    if (!data || typeof data !== 'object') return;

    if (data.type === SHEEPGET_PLAYER_FRAME_DETECTED && data.version === 1) {
      if (typeof document === 'undefined') return;
      const iframes = Array.from(document.querySelectorAll('iframe'));
      const matchingIframe = iframes.find((ifr) => {
        try {
          return ifr.contentWindow === event.source;
        } catch {
          return false;
        }
      });

      if (matchingIframe) {
        try {
          (event.source as WindowProxy)?.postMessage(
            { type: SHEEPGET_PLAYER_FRAME_CLAIMED, version: 1 } satisfies PlayerFrameClaimedMessage,
            '*',
          );
        } catch {
          // ignore
        }

        if (!this.players.has(matchingIframe)) {
          this.attachPlayer(matchingIframe, data.src);
        }
      }
    } else if (data.type === SHEEPGET_PLAYER_FRAME_CLAIMED && data.version === 1) {
      for (const tracked of this.players.values()) {
        tracked.delegatedToParent = true;
      }
      this.scheduleUpdate();
    }
  };

  private notifyParentOfPlayer(video: HTMLVideoElement) {
    if (typeof window === 'undefined' || window.self === window.top) return;
    try {
      const src = video.currentSrc || video.src || '';
      const msg: PlayerFrameDetectedMessage = {
        type: SHEEPGET_PLAYER_FRAME_DETECTED,
        version: 1,
        src,
      };
      window.parent.postMessage(msg, '*');
    } catch {
      // Cross-origin restriction or detached window
    }
  }

  private handleViewportChange = () => {
    this.scheduleUpdate();
  };

  private scheduleUpdate() {
    if (this.frame) return;
    if (typeof requestAnimationFrame !== 'function') {
      for (const tracked of this.players.values()) {
        this.update(tracked);
      }
      return;
    }
    let ranSync = false;
    const rafId = requestAnimationFrame(() => {
      ranSync = true;
      this.frame = 0;
      for (const tracked of this.players.values()) {
        this.update(tracked);
      }
    });
    if (!ranSync) {
      this.frame = rafId;
    }
  }

  private scanVideos() {
    if (this.allDismissed) return;
    if (typeof document === 'undefined') return;
    const videos = document.querySelectorAll('video');
    for (const video of Array.from(videos)) {
      if (!this.players.has(video)) {
        this.attachPlayer(video);
        this.notifyParentOfPlayer(video);
      }
    }

    // Clean up removed videos and iframes
    for (const [target, tracked] of this.players.entries()) {
      if (!target.isConnected) {
        this.teardownPlayer(target, tracked);
        this.players.delete(target);
      }
    }
  }

  private attachPlayer(target: PlayerTarget, initialSrc?: string) {
    if (this.allDismissed) return;
    const container = document.createElement('div');
    container.className = 'sheepget-mediabar-host';
    container.style.position = 'fixed';
    container.style.zIndex = '2147483647'; // Max z-index
    container.style.pointerEvents = 'auto';
    container.style.display = 'none';

    // Shadow DOM to isolate styles from host page
    const shadowRoot = container.attachShadow({ mode: 'closed' });

    const tracked: TrackedPlayer = {
      target,
      container,
      shadowRoot,
      dismissed: false,
      initialSrc,
    };

    this.players.set(target, tracked);
    this.hosts.add(container);
    (document.body || document.documentElement).appendChild(container);

    this.associateResource(tracked);
    this.renderBar(tracked);

    this.intersectionObserver?.observe(target);

    const isVideo =
      (typeof HTMLVideoElement !== 'undefined' && target instanceof HTMLVideoElement) ||
      ('tagName' in target && (target as Element).tagName === 'VIDEO');
    if (isVideo && 'addEventListener' in target) {
      const video = target as HTMLVideoElement;
      const onVideoEvent = () => {
        const prevResource = tracked.resource;
        this.associateResource(tracked);
        if (!isSameMediaResource(tracked.resource, prevResource)) {
          this.renderBar(tracked);
        }
        this.scheduleUpdate();
        this.notifyParentOfPlayer(video);
      };

      video.addEventListener('loadedmetadata', onVideoEvent);
      video.addEventListener('playing', onVideoEvent);
      video.addEventListener('play', onVideoEvent);
      video.addEventListener('canplay', onVideoEvent);

      tracked.videoCleanup = () => {
        video.removeEventListener('loadedmetadata', onVideoEvent);
        video.removeEventListener('playing', onVideoEvent);
        video.removeEventListener('play', onVideoEvent);
        video.removeEventListener('canplay', onVideoEvent);
      };
    }
    this.resizeObserver?.observe(target);
  }

  private associateResource(tracked: TrackedPlayer) {
    const candidateUrls = extractMediaUrls(tracked.target);
    if (!candidateUrls.length && tracked.initialSrc) {
      candidateUrls.push(tracked.initialSrc);
    }

    let directMatch: MediaResource | undefined;
    for (const cand of candidateUrls) {
      if (cand.startsWith('blob:')) continue;
      const match = this.availableResources.find((r) => r.url === cand);
      if (match) {
        directMatch = match;
        break;
      }
    }
    if (!directMatch) {
      for (const cand of candidateUrls) {
        if (cand.startsWith('blob:')) continue;
        const match = this.availableResources.findLast((r) => {
          try {
            const u1 = new URL(r.url);
            const u2 = new URL(cand);
            return u1.origin === u2.origin && u1.pathname === u2.pathname;
          } catch {
            return false;
          }
        });
        if (match) {
          directMatch = match;
          break;
        }
      }
    }

    let bestMatch = directMatch;
    if (!bestMatch) {
      const hasBlob = candidateUrls.some((u) => u.startsWith('blob:'));
      if (hasBlob) {
        const firstHls = this.availableResources.find((r) => r.isHls);
        bestMatch = firstHls
          ? this.availableResources.findLast((r) => {
              if (!r.isHls) return false;
              try {
                const first = new URL(firstHls.url);
                const candidate = new URL(r.url);
                return first.origin === candidate.origin && first.pathname === candidate.pathname;
              } catch {
                return r.url === firstHls.url;
              }
            })
          : this.availableResources[0];
      } else {
        const hlsResources = this.availableResources.filter((r) => r.isHls);
        if (hlsResources.length === 1 && hlsResources[0]) {
          bestMatch = hlsResources[0];
        } else if (this.availableResources.length === 1 && this.availableResources[0]) {
          bestMatch = this.availableResources[0];
        }
      }
    }

    if (!bestMatch) {
      tracked.resource = undefined;
      return;
    }

    const changedUrl = tracked.resource?.url !== bestMatch.url;
    tracked.resource = bestMatch;
    if (changedUrl) {
      tracked.variants = undefined;
      tracked.variantUri = undefined;
      tracked.loadingVariants = false;
      if (bestMatch.isHls) {
        this.prefetchVariants(tracked);
      }
    }
  }
  private fetchVariants(
    tracked: TrackedPlayer,
    onResult: (variants: HLSVariantOption[]) => void,
    onInvalidated?: () => void,
  ): boolean {
    const resource = tracked.resource;
    if (!resource || !resource.isHls) return false;
    const requestedUrl = resource.url;
    tracked.loadingVariants = true;
    return safeSendMessage<{ variants?: HLSVariantOption[] }>(
      { type: 'GET_HLS_VARIANTS', url: requestedUrl, pageUrl: resource.pageUrl },
      (resp) => {
        if (tracked.resource?.url !== requestedUrl || tracked.dismissed || this.allDismissed) {
          return;
        }
        tracked.loadingVariants = false;
        const variants = resp?.variants || [];
        tracked.variants = variants;
        onResult(variants);
      },
      {
        onContextInvalidated: () => {
          if (tracked.resource?.url === requestedUrl) {
            tracked.loadingVariants = false;
          }
          onInvalidated?.();
        },
      },
    );
  }

  private prefetchVariants(tracked: TrackedPlayer) {
    const resource = tracked.resource;
    if (
      this.isContextInvalidated ||
      !isExtensionContextValid() ||
      !resource ||
      !resource.isHls ||
      tracked.variants ||
      tracked.loadingVariants
    ) {
      return;
    }
    this.fetchVariants(
      tracked,
      () => {},
      () => this.markContextInvalidated(),
    );
  }

  private update(tracked: TrackedPlayer) {
    if (this.allDismissed || tracked.dismissed) {
      if (tracked.container.style.display !== 'none') {
        tracked.container.style.display = 'none';
      }
      return;
    }

    const isFullscreen = typeof document !== 'undefined' && Boolean(document.fullscreenElement);
    if (tracked.delegatedToParent && !isFullscreen) {
      if (tracked.container.style.display !== 'none') {
        tracked.container.style.display = 'none';
      }
      return;
    }

    if (!tracked.resource) {
      const prev = tracked.resource;
      this.associateResource(tracked);
      if (!isSameMediaResource(tracked.resource, prev)) {
        this.renderBar(tracked);
      }
    }

    if (!tracked.resource) {
      if (tracked.container.style.display !== 'none') {
        tracked.container.style.display = 'none';
      }
      return;
    }

    const bar = tracked.shadowRoot.getElementById('bar');
    const barRect = bar?.getBoundingClientRect?.();
    const targetRect = tracked.target?.getBoundingClientRect
      ? tracked.target.getBoundingClientRect()
      : { left: 0, top: 0, right: 0, bottom: 0, width: 0, height: 0 };
    const viewportWidth = typeof window !== 'undefined' ? window.innerWidth : 1024;
    const viewportHeight = typeof window !== 'undefined' ? window.innerHeight : 768;
    const position = computeBarPosition(
      targetRect,
      { width: viewportWidth, height: viewportHeight },
      { width: barRect?.width ?? 0, height: barRect?.height ?? 0 },
    );

    if (!position.visible) {
      if (tracked.container?.style && tracked.container.style.display !== 'none') {
        tracked.container.style.display = 'none';
      }
      return;
    }

    if (tracked.container?.style) {
      if (tracked.container.style.display !== 'block') {
        tracked.container.style.display = 'block';
      }

      tracked.container.style.left = `${position.left}px`;
      tracked.container.style.top = `${position.top}px`;
      tracked.container.style.right = 'auto';
      tracked.container.style.bottom = 'auto';
    }
  }
  private showStatus(
    tracked: TrackedPlayer,
    text: string,
    color: string,
    restoreMs = 2500,
    onClick?: () => void,
    title?: string,
  ) {
    const dlBtn = tracked.shadowRoot.getElementById('dl-btn');
    if (!dlBtn) return;
    if (tracked.statusTimer) {
      clearTimeout(tracked.statusTimer);
      tracked.statusTimer = undefined;
    }
    dlBtn.innerHTML = `<span class="status-msg" style="color:${color}">${escapeHtml(text)}</span>`;
    if (title) {
      dlBtn.title = title;
    }
    tracked.statusClickOverride = onClick;
    this.update(tracked);
    if (restoreMs > 0) {
      tracked.statusTimer = setTimeout(() => {
        tracked.statusClickOverride = undefined;
        if (!tracked.shadowRoot.querySelector('.variant-menu')) {
          this.renderBar(tracked);
          this.update(tracked);
        }
        tracked.statusTimer = undefined;
      }, restoreMs);
    }
  }

  private renderBar(tracked: TrackedPlayer) {
    const shadow = tracked.shadowRoot;
    const resource = tracked.resource;
    const getFormatBadge = (res?: MediaResource): string => {
      if (!res) return 'VIDEO';
      if (res.isHls) return 'HLS';
      const ext = res.filename?.split('.').pop()?.toUpperCase();
      if (ext && isKnownMediaExtension(ext) && ext.length <= 4 && /^[A-Z0-9]+$/.test(ext)) {
        return ext;
      }
      const shortMime = mimeShortLabel(res.mimeType).toUpperCase();
      if (shortMime && shortMime.length <= 4 && /^[A-Z0-9]+$/.test(shortMime)) {
        return shortMime;
      }
      return 'MP4';
    };
    const prevBarEl = shadow.getElementById('bar');
    if (prevBarEl && this.resizeObserver) {
      this.resizeObserver.unobserve(prevBarEl);
    }
    this.cleanupVariantMenu(tracked);
    tracked.statusClickOverride = undefined;
    const badgeText = getFormatBadge(resource);
    shadow.innerHTML = `
      <style>
        .bar {
          position: relative;
          display: inline-flex;
          width: max-content;
          align-items: center;
          background: rgba(17, 20, 27, 0.94);
          backdrop-filter: blur(12px);
          border: 1px solid rgba(255, 255, 255, 0.1);
          border-radius: 14px;
          padding: 3px 4px 3px 5px;
          gap: 3px;
          box-shadow: inset 0 1px 0 0 rgba(255, 255, 255, 0.14), 0 8px 24px -4px rgba(0, 0, 0, 0.55);
          font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
          user-select: none;
          animation: sheepget-fade-in 0.15s ease-out;
        }
        @keyframes sheepget-fade-in {
          from { opacity: 0; transform: translateY(-4px); }
          to { opacity: 1; transform: translateY(0); }
        }
        .btn-download {
          display: inline-flex;
          align-items: center;
          gap: 5px;
          background: transparent;
          border: none;
          color: #f1f5f9;
          font-size: 11px;
          font-weight: 500;
          cursor: pointer;
          padding: 2px 5px;
          border-radius: 10px;
          transition: background 0.15s ease, color 0.15s ease;
        }
        .btn-download:hover {
          background: rgba(255, 255, 255, 0.08);
          color: #ffffff;
        }
        .dl-icon {
          color: #94a3b8;
          transition: color 0.15s ease, transform 0.15s ease;
        }
        .btn-download:hover .dl-icon {
          color: #38bdf8;
          transform: translateY(1px);
        }
        .badge {
          display: inline-flex;
          align-items: center;
          justify-content: center;
          height: 17px;
          box-sizing: border-box;
          background: ${resource?.isHls ? 'rgba(168, 85, 247, 0.14)' : 'rgba(16, 185, 129, 0.14)'};
          color: ${resource?.isHls ? '#c084fc' : '#34d399'};
          border: 1px solid ${
            resource?.isHls ? 'rgba(168, 85, 247, 0.28)' : 'rgba(16, 185, 129, 0.28)'
          };
          font-size: 9.5px;
          font-weight: 700;
          line-height: 1;
          padding: 0 5px;
          border-radius: 5px;
          letter-spacing: 0.03em;
          text-transform: uppercase;
        }
        .divider {
          width: 1px;
          height: 12px;
          background: rgba(255, 255, 255, 0.12);
          margin: 0 1px;
        }
        .btn-close {
          display: inline-flex;
          align-items: center;
          justify-content: center;
          width: 20px;
          height: 20px;
          background: transparent;
          border: none;
          color: #94a3b8;
          cursor: pointer;
          border-radius: 50%;
          transition: color 0.12s, background 0.12s;
        }
        .btn-close:hover {
          color: #ffffff;
          background: rgba(255, 255, 255, 0.14);
        }
        .status-msg {
          font-size: 11px;
          color: #34d399;
          font-weight: 500;
          padding: 0 4px;
          white-space: nowrap;
        }
      </style>
      <div class="bar" id="bar">
        <button class="btn-download" id="dl-btn" title="下载视频 (${badgeText}) · 右键复制直链">
          <span class="badge">${badgeText}</span>
          <svg class="dl-icon" width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.3" stroke-linecap="round" stroke-linejoin="round">
            <path d="M12 15V3m0 12l-4-4m4 4l4-4M2 17l.621 2.485A2 2 0 0 0 4.561 21h14.878a2 2 0 0 0 1.94-1.515L22 17" />
          </svg>
        </button>
        <div class="divider"></div>
        <button class="btn-close" id="close-btn" title="关闭当前悬浮条 (刷新后恢复)">
          <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.3" stroke-linecap="round" stroke-linejoin="round">
            <path d="M18 6L6 18M6 6l12 12" />
          </svg>
        </button>
      </div>
    `;

    const dlBtn = shadow.getElementById('dl-btn');
    const closeBtn = shadow.getElementById('close-btn');
    const barEl = shadow.getElementById('bar');
    if (barEl && this.resizeObserver) {
      this.resizeObserver.observe(barEl);
    }
    closeBtn?.addEventListener('click', (e) => {
      e.stopPropagation();
      this.dismissSinglePlayer(tracked.target);
    });

    closeBtn?.addEventListener('mouseenter', () => {
      if (tracked.closeAllMenuTimer) {
        clearTimeout(tracked.closeAllMenuTimer);
        tracked.closeAllMenuTimer = undefined;
      }
      if (this.shouldShowDismissAllOption()) {
        this.showCloseAllMenu(tracked);
      }
    });

    closeBtn?.addEventListener('mouseleave', () => {
      this.scheduleHideCloseAllMenu(tracked);
    });

    const handleMouseEnter = () => {
      if (tracked.menuCloseTimer) {
        clearTimeout(tracked.menuCloseTimer);
        tracked.menuCloseTimer = undefined;
      }
      if (this.isContextInvalidated || !isExtensionContextValid()) {
        return;
      }
      if (!tracked.resource) {
        return;
      }
      if (!tracked.resource.isHls) return;

      if (tracked.variants && tracked.variants.length > 1) {
        this.showVariantMenu(tracked, tracked.variants);
        return;
      }
      if (tracked.loadingVariants) {
        this.showLoadingMenu(tracked);
        return;
      }
      if (!tracked.variants) {
        this.showLoadingMenu(tracked);
        this.fetchVariants(
          tracked,
          (variants) => {
            if (variants.length > 1) {
              this.showVariantMenu(tracked, variants);
            } else {
              this.cleanupVariantMenu(tracked);
            }
          },
          () => {
            this.cleanupVariantMenu(tracked);
            this.markContextInvalidated();
          },
        );
      }
    };

    dlBtn?.addEventListener('mouseenter', handleMouseEnter);
    barEl?.addEventListener?.('mouseleave', () => {
      this.scheduleHideMenu(tracked);
    });

    dlBtn?.addEventListener('contextmenu', (e) => {
      e.preventDefault();
      e.stopPropagation();
      const targetUrl = tracked.variantUri || tracked.resource?.url;
      if (targetUrl && navigator?.clipboard?.writeText) {
        navigator.clipboard
          .writeText(targetUrl)
          .then(() => {
            this.showStatus(tracked, '已复制媒体直链 ✓', '#34d399', 2500);
          })
          .catch(() => {
            this.showStatus(tracked, '复制失败', '#f87171', 2000);
          });
      }
    });
    dlBtn?.addEventListener('click', (e) => {
      e.stopPropagation();
      if (tracked.statusClickOverride) {
        const override = tracked.statusClickOverride;
        tracked.statusClickOverride = undefined;
        override();
        return;
      }
      if (this.isContextInvalidated || !isExtensionContextValid()) {
        this.showReloadPrompt(tracked);
        return;
      }
      if (!tracked.resource) {
        const sent = safeSendMessage<MediaResource[]>(
          { type: 'GET_TAB_MEDIA' },
          (resList) => {
            if (resList && resList.length > 0) {
              this.setResources(resList);
              if (tracked.resource) {
                this.beginDownload(tracked);
              }
            }
          },
          {
            onContextInvalidated: () => {
              this.showReloadPrompt(tracked);
            },
          },
        );
        if (!sent) {
          this.showReloadPrompt(tracked);
        }
        return;
      }
      this.beginDownload(tracked);
    });

    // 悬浮条自身宽度会随状态文案变化，渲染后立即重算锚点
    this.update(tracked);
  }

  /**
   * 点击「下载视频」后的入口。HLS 资源在交接前先问桌面端有哪些清晰度：
   * 多于一个时弹出菜单让用户选定，选定（或只有一个/拿不到）后才交接。
   */
  private beginDownload(tracked: TrackedPlayer) {
    const resource = tracked.resource;
    if (!resource) return;

    if (this.isContextInvalidated || !isExtensionContextValid()) {
      this.showReloadPrompt(tracked);
      return;
    }

    if (!resource.isHls) {
      this.triggerDownload(tracked);
      return;
    }

    if (tracked.variants && tracked.variants.length > 1) {
      this.showVariantMenu(tracked, tracked.variants);
      return;
    }

    if (tracked.variants && tracked.variants.length <= 1) {
      this.triggerDownload(tracked);
      return;
    }

    this.showLoadingMenu(tracked);
    const sent = this.fetchVariants(
      tracked,
      (variants) => {
        if (variants.length > 1) {
          this.showVariantMenu(tracked, variants);
          return;
        }
        this.cleanupVariantMenu(tracked);
        this.triggerDownload(tracked);
      },
      () => {
        this.cleanupVariantMenu(tracked);
        this.showReloadPrompt(tracked);
      },
    );

    if (!sent) {
      tracked.loadingVariants = false;
      this.cleanupVariantMenu(tracked);
      this.showReloadPrompt(tracked);
    }
  }

  private showLoadingMenu(tracked: TrackedPlayer) {
    const shadow = tracked.shadowRoot;
    if (shadow.querySelector('.variant-menu')) return;
    const menu = document.createElement('div');
    menu.className = 'variant-menu';
    menu.style.cssText =
      'position:absolute;top:100%;left:0;right:0;width:100%;box-sizing:border-box;' +
      'margin-top:4px;background:rgba(17,20,27,0.96);border:1px solid rgba(255,255,255,0.1);' +
      'border-radius:8px;box-shadow:inset 0 1px 0 0 rgba(255,255,255,0.12),0 12px 28px rgba(0,0,0,0.55);' +
      'padding:6px 10px;z-index:2;font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;' +
      'backdrop-filter:blur(12px);animation:sheepget-fade-in 0.12s ease-out;';

    const text = document.createElement('span');
    text.textContent = '正在读取清晰度…';
    text.style.cssText = 'font-size:11px;color:#94a3b8;white-space:nowrap;';
    menu.appendChild(text);

    menu.addEventListener('mouseenter', () => {
      if (tracked.menuCloseTimer) {
        clearTimeout(tracked.menuCloseTimer);
        tracked.menuCloseTimer = undefined;
      }
    });
    menu.addEventListener('mouseleave', () => {
      this.scheduleHideMenu(tracked);
    });

    const host = shadow.getElementById('bar');
    host?.appendChild(menu);
  }

  private scheduleHideMenu(tracked: TrackedPlayer) {
    if (tracked.menuCloseTimer) clearTimeout(tracked.menuCloseTimer);
    tracked.menuCloseTimer = setTimeout(() => {
      this.cleanupVariantMenu(tracked);
      tracked.menuCloseTimer = undefined;
    }, 200);
  }

  private showVariantMenu(tracked: TrackedPlayer, variants: HLSVariantOption[]) {
    const shadow = tracked.shadowRoot;
    // 菜单追加在悬浮条之后，随它一起定位；选定或点空白后移除。
    this.cleanupVariantMenu(tracked);

    const target = tracked.target;
    let duration = 0;
    if ('duration' in target && typeof (target as HTMLMediaElement).duration === 'number') {
      const d = (target as HTMLMediaElement).duration;
      if (Number.isFinite(d) && d > 0) {
        duration = d;
      }
    }
    if (!duration && tracked.resource?.probeDuration) {
      duration = tracked.resource.probeDuration;
    }

    const sortedVariants = [...variants].sort((a, b) => (b.bandwidth || 0) - (a.bandwidth || 0));

    const menu = document.createElement('div');
    menu.className = 'variant-menu';
    menu.style.cssText =
      'position:absolute;top:100%;right:0;width:max-content;box-sizing:border-box;' +
      'margin-top:4px;background:rgba(17,20,27,0.96);border:1px solid rgba(255,255,255,0.1);' +
      'border-radius:8px;box-shadow:inset 0 1px 0 0 rgba(255,255,255,0.12),0 12px 28px rgba(0,0,0,0.55);' +
      'padding:2px;z-index:2;font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;' +
      'backdrop-filter:blur(12px);animation:sheepget-fade-in 0.12s ease-out;';

    for (const v of sortedVariants) {
      const item = document.createElement('button');
      item.type = 'button';
      item.style.cssText =
        'display:flex;width:100%;align-items:center;justify-content:space-between;gap:8px;' +
        'background:transparent;border:none;color:#f1f5f9;font-size:11px;padding:3px 6px;' +
        'border-radius:5px;cursor:pointer;text-align:left;transition:background 0.12s,color 0.12s;';
      item.addEventListener('mouseenter', () => {
        item.style.background = 'rgba(255,255,255,0.08)';
        item.style.color = '#ffffff';
      });
      item.addEventListener('mouseleave', () => {
        item.style.background = 'transparent';
        item.style.color = '#f1f5f9';
      });

      const label = document.createElement('span');
      label.textContent = v.label || '清晰度';
      label.style.cssText = 'font-weight:500;';
      item.appendChild(label);

      if (v.bandwidth && v.bandwidth > 0) {
        const bw = document.createElement('span');
        if (duration > 0) {
          const estBytes = (v.bandwidth * duration) / 8;
          bw.textContent = formatBytes(estBytes);
          bw.title = `预估大小: ${formatBytes(estBytes)} (码率: ${(v.bandwidth / 1e6).toFixed(
            1,
          )} Mbps)`;
        } else {
          bw.textContent = `${(v.bandwidth / 1e6).toFixed(1)} Mbps`;
          bw.title = `码率: ${(v.bandwidth / 1e6).toFixed(1)} Mbps`;
        }
        bw.style.cssText =
          'font-size:10px;color:#94a3b8;flex-shrink:0;font-variant-numeric:tabular-nums;';
        item.appendChild(bw);
      }
      item.addEventListener('click', (e) => {
        e.stopPropagation();
        this.cleanupVariantMenu(tracked);
        tracked.variantUri = v.uri;
        this.triggerDownload(tracked);
      });
      menu.appendChild(item);
    }

    menu.addEventListener('mouseenter', () => {
      if (tracked.menuCloseTimer) {
        clearTimeout(tracked.menuCloseTimer);
        tracked.menuCloseTimer = undefined;
      }
    });
    menu.addEventListener('mouseleave', () => {
      this.scheduleHideMenu(tracked);
    });

    const host = shadow.getElementById('bar');
    host?.appendChild(menu);

    // 点击菜单与悬浮条外部时关闭。使用 pointerdown + composedPath 穿透 Shadow DOM，
    // 并通过 variantMenuCleanup 确保任意关闭/销毁路径都撤销全局监听，杜绝监听器泄漏。
    const close = (ev: Event) => {
      const path = ev.composedPath();
      if (!path.includes(menu) && !path.includes(tracked.container)) {
        this.cleanupVariantMenu(tracked);
      }
    };
    const attachTimer = setTimeout(() => {
      document.addEventListener('pointerdown', close, true);
    }, 0);
    tracked.variantMenuCleanup = () => {
      clearTimeout(attachTimer);
      document.removeEventListener('pointerdown', close, true);
    };
  }

  private triggerDownload(tracked: TrackedPlayer) {
    const resource = tracked.resource;
    if (!resource) return;

    if (this.isContextInvalidated || !isExtensionContextValid()) {
      this.showReloadPrompt(tracked);
      return;
    }

    this.showStatus(tracked, '正在投递…', '#93c5fd', 10000);

    const sent = safeSendMessage<HandoverResponse>(
      { type: 'HANDOVER_MEDIA', resource: { ...resource, variantUri: tracked.variantUri } },
      (resp) => {
        if (resp?.accepted) {
          this.showStatus(tracked, '已投递至桌面端 ✓', '#34d399', 3000);
        } else {
          const reason = resp?.reason?.trim();
          const failText = reason ? `移交失败 (${reason})` : '移交失败';
          this.showStatus(tracked, failText, '#f87171', 3500, undefined, reason);
        }
      },
      {
        onContextInvalidated: () => {
          this.showReloadPrompt(tracked);
        },
      },
    );

    if (!sent) {
      this.showReloadPrompt(tracked);
    }
  }

  private showCloseAllMenu(tracked: TrackedPlayer) {
    const shadow = tracked.shadowRoot;
    if (shadow.querySelector('.close-all-menu')) return;
    const bar = shadow.getElementById('bar');
    if (!bar) return;

    bar.style.borderBottomLeftRadius = '0';
    bar.style.borderBottomRightRadius = '0';

    const btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'close-all-menu';
    btn.style.cssText =
      'position:absolute;top:100%;left:-1px;right:-1px;width:calc(100% + 2px);margin-top:-1px;box-sizing:border-box;' +
      'display:flex;align-items:center;justify-content:center;gap:5px;' +
      'background:rgba(17,20,27,0.96);border:1px solid rgba(255,255,255,0.1);border-top:1px solid rgba(255,255,255,0.06);' +
      'border-radius:0 0 14px 14px;box-shadow:0 8px 20px rgba(0,0,0,0.45);padding:4px 8px;z-index:2;' +
      'font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;' +
      'font-size:11px;font-weight:500;line-height:16px;color:#94a3b8;letter-spacing:-0.01em;cursor:pointer;' +
      'white-space:nowrap;backdrop-filter:blur(12px);transition:all 0.15s ease;animation:sheepget-fade-in 0.12s ease-out;';
    btn.innerHTML = `
      <svg width="11" height="11" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.3" stroke-linecap="round" stroke-linejoin="round">
        <circle cx="12" cy="12" r="10" />
        <path d="M4.93 4.93l14.14 14.14" />
      </svg>
      <span>全部关闭</span>
    `;
    btn.title = '关闭当前页面所有悬浮条 (刷新后恢复)';
    btn.addEventListener('mouseenter', () => {
      if (tracked.closeAllMenuTimer) {
        clearTimeout(tracked.closeAllMenuTimer);
        tracked.closeAllMenuTimer = undefined;
      }
      btn.style.background = 'rgba(239,68,68,0.16)';
      btn.style.color = '#fca5a5';
      btn.style.borderColor = 'rgba(239,68,68,0.3)';
    });
    btn.addEventListener('mouseleave', () => {
      btn.style.background = 'rgba(17,20,27,0.96)';
      btn.style.color = '#94a3b8';
      btn.style.borderColor = 'rgba(255,255,255,0.1)';
      this.scheduleHideCloseAllMenu(tracked);
    });

    btn.addEventListener('click', (e) => {
      e.stopPropagation();
      this.dismissAll();
    });

    bar.appendChild(btn);
  }

  private scheduleHideCloseAllMenu(tracked: TrackedPlayer) {
    if (tracked.closeAllMenuTimer) clearTimeout(tracked.closeAllMenuTimer);
    tracked.closeAllMenuTimer = setTimeout(() => {
      const shadow = tracked.shadowRoot;
      const menu = shadow?.querySelector?.('.close-all-menu');
      if (menu) {
        menu.remove();
        const bar = shadow?.getElementById?.('bar');
        if (bar) {
          bar.style.borderBottomLeftRadius = '14px';
          bar.style.borderBottomRightRadius = '14px';
        }
      }
      tracked.closeAllMenuTimer = undefined;
    }, 200);
  }
}
