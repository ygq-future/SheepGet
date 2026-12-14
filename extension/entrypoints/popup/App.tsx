import { useEffect, useRef, useState } from 'react';
import { Ports } from '../../lib/protocol.generated';
import { watchDesktopStatus } from '../../lib/liveStatus';
import { formatBytes, formatDuration, mimeShortLabel, type MediaResource } from '../../lib/media';
import { buildCurlCommand } from '../../lib/handover';
import type {
  DesktopStatus,
  HandoverResponse,
  HLSVariantOption,
  MediaProbeInfo,
} from '../../lib/types';

/** 读后台维护的链路状态；force 为真时要求先重新验证再回答。 */
function requestStatus(force: boolean): Promise<DesktopStatus | null> {
  return new Promise((resolve) => {
    chrome.runtime.sendMessage(
      { type: force ? 'RECONNECT' : 'GET_STATUS' },
      (res?: DesktopStatus) => {
        if (chrome.runtime.lastError) {
          resolve(null);
          return;
        }
        resolve(res ?? null);
      },
    );
  });
}

function formatClock(ts: number | null): string {
  if (!ts) return '—';
  const d = new Date(ts);
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

export default function App() {
  const [resources, setResources] = useState<MediaResource[]>([]);
  const [loading, setLoading] = useState(true);
  const [status, setStatus] = useState<DesktopStatus | null>(null);
  const [checking, setChecking] = useState(true);
  const [handoverStates, setHandoverStates] = useState<
    Record<string, 'idle' | 'sending' | 'success' | 'failed'>
  >({});
  const [errorMessage, setErrorMessage] = useState<string | null>(null);
  const [hlsVariants, setHlsVariants] = useState<Record<string, HLSVariantOption[]>>({});
  const [selectedVariants, setSelectedVariants] = useState<Record<string, string>>({});
  /** 每条资源探测到的展示信息（时长与大小），按资源 id 存。 */
  const [probeInfo, setProbeInfo] = useState<Record<string, MediaProbeInfo>>({});
  /** 已经发起过探测的资源：探测失败也不重试，避免面板开着时反复打桌面端。 */
  const probedRef = useRef<Set<string>>(new Set());
  /** 已经请求过 HLS 清晰度列表的资源：防止单清晰度清单或并发解析触发重复 RPC 风暴。 */
  const variantsRequestedRef = useRef<Set<string>>(new Set());

  const [copyFeedback, setCopyFeedback] = useState<Record<string, string | null>>({});
  const [editingPort, setEditingPort] = useState(false);
  const [customPortInput, setCustomPortInput] = useState('');
  const [savingPort, setSavingPort] = useState(false);

  const [activeTabId, setActiveTabId] = useState<number | undefined>();
  const online = status?.online === true;

  const handleSavePort = async () => {
    const portNum = parseInt(customPortInput, 10);
    if (isNaN(portNum) || portNum < 1024 || portNum > 65535) {
      return;
    }
    setSavingPort(true);
    try {
      const updatedStatus = await chrome.runtime.sendMessage({
        type: 'SET_TARGET_PORT',
        port: portNum,
      });
      if (updatedStatus) {
        setStatus(updatedStatus as DesktopStatus);
      }
      setEditingPort(false);
    } catch {
      // ignore
    } finally {
      setSavingPort(false);
    }
  };

  const triggerCopyFeedback = (id: string, text: string) => {
    setCopyFeedback((prev) => ({ ...prev, [id]: text }));
    setTimeout(() => {
      setCopyFeedback((prev) => ({ ...prev, [id]: null }));
    }, 2000);
  };

  const handleCopyUrl = async (res: MediaResource) => {
    const chosenVariant = res.isHls ? selectedVariants[res.id] : undefined;
    const targetUrl = chosenVariant || res.url;
    try {
      if (navigator?.clipboard?.writeText) {
        await navigator.clipboard.writeText(targetUrl);
        triggerCopyFeedback(res.id, '已复制链接 ✓');
      }
    } catch {
      triggerCopyFeedback(res.id, '复制失败');
    }
  };

  const handleCopyCurl = async (res: MediaResource) => {
    const chosenVariant = res.isHls ? selectedVariants[res.id] : undefined;
    const targetUrl = chosenVariant || res.url;
    let cookiesStr = '';
    try {
      const cookies = await chrome.cookies.getAll({ url: targetUrl });
      cookiesStr = cookies.map((c) => `${c.name}=${c.value}`).join('; ');
    } catch {}

    const cmd = buildCurlCommand({
      sourceType: 'resource_list',
      url: targetUrl,
      filenameSuggestion: res.filename,
      pageContext: { pageUrl: res.pageUrl || '' },
      credentials: {
        cookies: cookiesStr,
        headers: {
          'User-Agent': navigator.userAgent,
          ...(res.pageUrl ? { Referer: res.pageUrl } : {}),
        },
      },
    });

    try {
      if (navigator?.clipboard?.writeText) {
        await navigator.clipboard.writeText(cmd);
        triggerCopyFeedback(res.id, '已复制 cURL ✓');
      }
    } catch {
      triggerCopyFeedback(res.id, '复制失败');
    }
  };

  const handleDirectBrowserDownload = (res: MediaResource) => {
    const chosenVariant = res.isHls ? selectedVariants[res.id] : undefined;
    const targetUrl = chosenVariant || res.url;
    setHandoverStates((prev) => ({ ...prev, [res.id]: 'sending' }));
    chrome.runtime.sendMessage(
      {
        type: 'TRIGGER_BROWSER_DOWNLOAD',
        url: targetUrl,
        filename: res.filename,
      },
      (resp?: HandoverResponse) => {
        if (chrome.runtime.lastError) {
          setHandoverStates((prev) => ({ ...prev, [res.id]: 'failed' }));
          setErrorMessage('后台扩展连接已重置，请重试');
          return;
        }
        if (resp?.accepted) {
          setHandoverStates((prev) => ({ ...prev, [res.id]: 'success' }));
          setTimeout(() => {
            setHandoverStates((prev) => ({ ...prev, [res.id]: 'idle' }));
          }, 2500);
        } else {
          setHandoverStates((prev) => ({ ...prev, [res.id]: 'failed' }));
          setErrorMessage(resp?.reason || '浏览器下载触发失败');
        }
      },
    );
  };
  useEffect(() => {
    void loadMedia();
    void refreshLink(false);
    // 面板开着就一直盯着链路：桌面端中途退出、或者用户这会儿才启动它，状态都要跟着变，
    // 而不是停在打开面板那一刻的答案上。
    const watch = watchDesktopStatus({
      probe: () => requestStatus(true),
      onStatus: (next) => setStatus(next),
    });
    return watch.stop;
  }, []);

  // 链路在线时对还没探过的资源发起概览探测：时长与大小在下载之前就显示出来。
  // 后台预探测已经回填的资源（probe* 字段）直接用，不再发请求；探测本身命中
  // background 的 URL 级缓存，同一地址反复打开面板只算一次。失败静默——面板
  // 不为展示信息阻塞。
  useEffect(() => {
    if (!online) return;
    for (const res of resources) {
      if (probedRef.current.has(res.id)) continue;
      if (res.probeDuration || res.probeTotalBytes || res.probeVariants) continue;
      probedRef.current.add(res.id);
      chrome.runtime.sendMessage(
        {
          type: 'GET_MEDIA_PROBE',
          url: res.url,
          filename: res.filename,
          mimeType: res.mimeType,
          isHls: res.isHls,
          totalBytes: res.totalBytes,
          pageUrl: res.pageUrl,
        },
        (info: MediaProbeInfo | undefined) => {
          if (chrome.runtime.lastError) return;
          if (info && (info.durationSeconds || info.totalBytes || info.variants)) {
            setProbeInfo((prev) => ({ ...prev, [res.id]: info }));
          }
        },
      );
    }
  }, [online, resources]);
  useEffect(() => {
    if (!online) return;
    for (const res of resources) {
      if (!res.isHls || variantsRequestedRef.current.has(res.id)) continue;
      variantsRequestedRef.current.add(res.id);
      chrome.runtime.sendMessage(
        { type: 'GET_HLS_VARIANTS', url: res.url, pageUrl: res.pageUrl },
        (resp: { variants?: HLSVariantOption[] } | undefined) => {
          if (chrome.runtime.lastError) return;
          const rawVariants = resp?.variants || [];
          if (rawVariants.length > 0) {
            const variants = [...rawVariants].sort(
              (a, b) => (b.bandwidth || 0) - (a.bandwidth || 0),
            );
            setHlsVariants((prev) => ({ ...prev, [res.id]: variants }));
            setSelectedVariants((prev) => {
              if (prev[res.id]) return prev;
              const first = variants[0];
              return first ? { ...prev, [res.id]: first.uri } : prev;
            });
          }
        },
      );
    }
  }, [online, resources]);

  /**
   * 连接状态一律问后台，不问本地存下来的会话：存着会话不代表连得上
   * （桌面端重启会换端口），面板显示「已就绪」却交接失败是最误导人的状态。
   * 打开面板时如果缓存显示离线，就直接做一次真实重连，把答案给出来而不是让用户猜。
   */
  async function refreshLink(force: boolean) {
    setChecking(true);
    try {
      const cached = await requestStatus(force);
      if (cached && !cached.online && !force) {
        setStatus(await requestStatus(true));
      } else {
        setStatus(cached);
      }
    } finally {
      setChecking(false);
    }
  }

  async function loadMedia() {
    setLoading(true);
    try {
      // Query active tab in current window
      const tabs = await chrome.tabs.query({ active: true, currentWindow: true });
      const currentTab = tabs[0];
      if (currentTab?.id !== undefined) {
        setActiveTabId(currentTab.id);
        chrome.runtime.sendMessage(
          { type: 'GET_TAB_MEDIA', tabId: currentTab.id },
          (response: MediaResource[] | undefined) => {
            if (!chrome.runtime.lastError && response && Array.isArray(response)) {
              setResources(response);
            }
            setLoading(false);
          },
        );
      } else {
        setLoading(false);
      }
    } catch {
      setLoading(false);
    }
  }

  async function handleDownload(res: MediaResource) {
    const chosenVariant = res.isHls ? selectedVariants[res.id] : undefined;
    setHandoverStates((prev) => ({ ...prev, [res.id]: 'sending' }));
    setErrorMessage(null);

    chrome.runtime.sendMessage(
      {
        type: 'HANDOVER_MEDIA',
        resource: { ...res, variantUri: chosenVariant },
        tabId: activeTabId ?? res.tabId,
      },
      (response: HandoverResponse | undefined) => {
        const runtimeError = chrome.runtime.lastError?.message;
        if (response?.accepted) {
          setHandoverStates((prev) => ({ ...prev, [res.id]: 'success' }));
          setTimeout(() => {
            setHandoverStates((prev) => ({ ...prev, [res.id]: 'idle' }));
          }, 3000);
        } else {
          setHandoverStates((prev) => ({ ...prev, [res.id]: 'failed' }));
          setErrorMessage(response?.reason || runtimeError || '移交失败');
        }
        // 交接失败往往意味着链路刚断，顺手把面板状态刷新到真实值。
        void refreshLink(false);
      },
    );
  }

  return (
    <div
      style={{
        display: 'flex',
        flexDirection: 'column',
        width: '380px',
        boxSizing: 'border-box',
        minHeight: '160px',
        maxHeight: '540px',
        backgroundColor: '#11141b',
        color: '#f1f5f9',
        fontFamily: '-apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif',
        fontSize: '13px',
      }}
    >
      {/* Header */}
      <div
        style={{
          display: 'flex',
          alignItems: 'center',
          justifyContent: 'space-between',
          padding: '11px 16px',
          borderBottom: '1px solid rgba(255, 255, 255, 0.06)',
          backgroundColor: 'rgba(255, 255, 255, 0.02)',
        }}
      >
        <div
          style={{ display: 'flex', alignItems: 'center', gap: '8px', minWidth: 0, flexShrink: 0 }}
        >
          <img
            src="/icons/48.png"
            alt="SheepGet"
            style={{
              width: '20px',
              height: '20px',
              borderRadius: '4px',
              display: 'block',
              flexShrink: 0,
            }}
          />
          <span
            style={{
              fontWeight: 600,
              fontSize: '14px',
              letterSpacing: '-0.02em',
              color: '#ffffff',
              whiteSpace: 'nowrap',
              flexShrink: 0,
            }}
          >
            SheepGet
          </span>
          <span
            style={{
              display: 'inline-flex',
              alignItems: 'center',
              gap: '4px',
              fontSize: '11px',
              fontWeight: 500,
              whiteSpace: 'nowrap',
              flexShrink: 0,
              color: online ? '#34d399' : '#fbbf24',
              backgroundColor: online ? 'rgba(16, 185, 129, 0.12)' : 'rgba(245, 158, 11, 0.12)',
              padding: '2px 7px',
              borderRadius: '9999px',
            }}
          >
            <span
              style={{
                width: '6px',
                height: '6px',
                borderRadius: '50%',
                flexShrink: 0,
                backgroundColor: online ? '#34d399' : '#fbbf24',
                boxShadow: online ? '0 0 6px rgba(52, 211, 153, 0.6)' : 'none',
              }}
            />
            {checking ? '检测中…' : online ? '已连接' : '未连接'}
          </span>
        </div>
        <div style={{ display: 'flex', alignItems: 'center', gap: '6px', flexShrink: 0 }}>
          {/* 资源计数微型徽章 */}
          <span
            title={`当前页面共探测到 ${resources.length} 个媒体资源`}
            style={{
              fontSize: '11px',
              fontWeight: 500,
              color: '#94a3b8',
              backgroundColor: 'rgba(255, 255, 255, 0.05)',
              border: '1px solid rgba(255, 255, 255, 0.06)',
              padding: '2px 6px',
              borderRadius: '5px',
              whiteSpace: 'nowrap',
              flexShrink: 0,
            }}
          >
            {resources.length} 项
          </span>

          {/* 刷新连接纯图标按钮 */}
          <button
            type="button"
            onClick={() => void refreshLink(true)}
            disabled={checking}
            title={checking ? '正在检测连接…' : '刷新桌面端连接'}
            style={{
              display: 'inline-flex',
              alignItems: 'center',
              justifyContent: 'center',
              width: '26px',
              height: '26px',
              padding: 0,
              backgroundColor: 'rgba(255, 255, 255, 0.05)',
              color: checking ? '#64748b' : '#38bdf8',
              border: '1px solid rgba(255, 255, 255, 0.08)',
              borderRadius: '5px',
              cursor: checking ? 'default' : 'pointer',
              transition: 'all 0.15s ease',
              flexShrink: 0,
            }}
          >
            <svg
              width="13"
              height="13"
              viewBox="0 0 24 24"
              fill="none"
              stroke="currentColor"
              strokeWidth="2.3"
              strokeLinecap="round"
              strokeLinejoin="round"
              style={{ animation: checking ? 'sheepget-spin 0.9s linear infinite' : 'none' }}
            >
              <path d="M21 12a9 9 0 1 1-2.64-6.36" />
              <path d="M21 3v6h-6" />
            </svg>
          </button>
        </div>
      </div>
      {/* Disconnected notification banner */}
      {!online && !checking && (
        <div
          style={{
            padding: '8px 14px',
            backgroundColor: 'rgba(30, 41, 59, 0.7)',
            borderBottom: '1px solid #1e293b',
            display: 'flex',
            alignItems: 'center',
            justifyContent: 'space-between',
            fontSize: '11px',
            gap: '8px',
          }}
        >
          <span
            style={{
              color: '#fbbf24',
              flex: 1,
              minWidth: 0,
              whiteSpace: 'nowrap',
              overflow: 'hidden',
              textOverflow: 'ellipsis',
            }}
          >
            桌面端离线 · 下载时将自动降级为浏览器原生保存
          </span>
          <span
            style={{
              color: '#38bdf8',
              fontSize: '10px',
              backgroundColor: 'rgba(56, 189, 248, 0.1)',
              padding: '1px 6px',
              borderRadius: '3px',
              whiteSpace: 'nowrap',
              flexShrink: 0,
            }}
          >
            自动降级中
          </span>
        </div>
      )}

      {/* Error alert if any */}
      {errorMessage && (
        <div
          style={{
            padding: '8px 16px',
            backgroundColor: 'rgba(239, 68, 68, 0.15)',
            borderBottom: '1px solid rgba(239, 68, 68, 0.3)',
            color: '#fca5a5',
            fontSize: '12px',
          }}
        >
          {errorMessage}
        </div>
      )}

      {/* Content list */}
      <div
        style={{
          flex: 1,
          overflowY: 'auto',
          padding: '8px 12px',
          display: 'flex',
          flexDirection: 'column',
          gap: '8px',
        }}
      >
        {loading ? (
          <div
            style={{
              padding: '32px 16px',
              textAlign: 'center',
              color: '#64748b',
              fontSize: '12px',
            }}
          >
            正在探测页面媒体...
          </div>
        ) : resources.length === 0 ? (
          <div
            style={{
              padding: '40px 16px',
              textAlign: 'center',
              display: 'flex',
              flexDirection: 'column',
              alignItems: 'center',
              gap: '6px',
            }}
          >
            <span style={{ fontSize: '13px', color: '#94a3b8' }}>未探测到媒体资源</span>
            <span style={{ fontSize: '11px', color: '#64748b' }}>
              在页面中播放音视频或刷新页面后重新探测
            </span>
          </div>
        ) : (
          resources.map((item) => {
            const state = handoverStates[item.id] || 'idle';
            // 探测信息两路合并：面板自己探测到的优先，其次后台预探测回填到资源上的。
            // HLS 的响应头大小只是清单本身的大小（几 KB），没有意义，真实总大小要等
            // 桌面端逐分片问出来；时长同理，探到了才显示。
            const info = probeInfo[item.id];
            const durationText = formatDuration(info?.durationSeconds ?? item.probeDuration);
            const sizeText = formatBytes(
              info?.totalBytes ?? item.probeTotalBytes ?? item.totalBytes,
            );
            const variantCount = info?.variants ?? item.probeVariants;
            const variantsText = variantCount && variantCount > 1 ? `${variantCount} 个清晰度` : '';
            const mimeText = mimeShortLabel(item.mimeType);
            return (
              <div
                key={item.id}
                style={{
                  display: 'flex',
                  alignItems: 'center',
                  justifyContent: 'space-between',
                  padding: '9px 12px',
                  backgroundColor: 'rgba(255, 255, 255, 0.03)',
                  borderRadius: '8px',
                  border: '1px solid rgba(255, 255, 255, 0.06)',
                  gap: '12px',
                  transition: 'background-color 0.12s, border-color 0.12s',
                }}
              >
                {/* Media icon & info */}
                <div
                  style={{
                    flex: 1,
                    minWidth: 0,
                    display: 'flex',
                    flexDirection: 'column',
                    gap: '4px',
                  }}
                >
                  <div
                    style={{
                      display: 'flex',
                      alignItems: 'center',
                      gap: '6px',
                      minWidth: 0,
                    }}
                  >
                    <span
                      style={{
                        fontSize: '10px',
                        fontWeight: 600,
                        padding: '1px 5px',
                        borderRadius: '3px',
                        backgroundColor: item.isHls
                          ? 'rgba(168, 85, 247, 0.12)'
                          : 'rgba(16, 185, 129, 0.12)',
                        color: item.isHls ? '#c084fc' : '#34d399',
                        textTransform: 'uppercase',
                        letterSpacing: '0.02em',
                        flexShrink: 0,
                        whiteSpace: 'nowrap',
                      }}
                    >
                      {item.isHls ? 'HLS' : '直链'}
                    </span>
                    <span
                      title={item.filename}
                      style={{
                        fontSize: '12px',
                        fontWeight: 500,
                        color: '#f1f5f9',
                        overflow: 'hidden',
                        textOverflow: 'ellipsis',
                        whiteSpace: 'nowrap',
                        flex: 1,
                        minWidth: 0,
                      }}
                    >
                      {item.filename}
                    </span>
                  </div>

                  <div
                    style={{
                      display: 'flex',
                      alignItems: 'center',
                      gap: '6px',
                      fontSize: '11px',
                      color: '#64748b',
                      whiteSpace: 'nowrap',
                      minWidth: 0,
                    }}
                  >
                    {variantsText ? (
                      <span style={{ color: '#c084fc', flexShrink: 0 }}>{variantsText}</span>
                    ) : (
                      <>
                        {durationText && (
                          <span style={{ color: '#94a3b8', flexShrink: 0 }}>{durationText}</span>
                        )}
                        {durationText && <span style={{ color: '#475569', flexShrink: 0 }}>·</span>}
                        <span style={{ flexShrink: 0 }}>{sizeText}</span>
                      </>
                    )}
                    <span style={{ color: '#475569', flexShrink: 0 }}>·</span>
                    <span
                      title={item.mimeType}
                      style={{
                        overflow: 'hidden',
                        textOverflow: 'ellipsis',
                        whiteSpace: 'nowrap',
                        flex: 1,
                        minWidth: 0,
                      }}
                    >
                      {mimeText}
                    </span>
                  </div>
                </div>

                {/* Action button */}
                <div style={{ display: 'flex', alignItems: 'center', gap: '6px', flexShrink: 0 }}>
                  {item.isHls && (hlsVariants[item.id]?.length ?? 0) > 1 && (
                    <select
                      value={selectedVariants[item.id] || hlsVariants[item.id]?.[0]?.uri || ''}
                      onChange={(e) => {
                        setSelectedVariants((prev) => ({ ...prev, [item.id]: e.target.value }));
                      }}
                      style={{
                        padding: '4px 6px',
                        fontSize: '11px',
                        borderRadius: '5px',
                        border: '1px solid rgba(255, 255, 255, 0.1)',
                        backgroundColor: 'rgba(255, 255, 255, 0.05)',
                        color: '#f8fafc',
                        outline: 'none',
                        cursor: 'pointer',
                        maxWidth: '130px',
                      }}
                    >
                      {hlsVariants[item.id]?.map((v) => {
                        const dur = item.probeDuration || probeInfo[item.id]?.durationSeconds || 0;
                        const sizeSuffix =
                          dur > 0 && v.bandwidth && v.bandwidth > 0
                            ? ` (~${formatBytes((v.bandwidth * dur) / 8)})`
                            : v.bandwidth && v.bandwidth > 0
                              ? ` (${(v.bandwidth / 1e6).toFixed(1)} Mbps)`
                              : '';
                        return (
                          <option
                            key={v.uri}
                            value={v.uri}
                            style={{ background: '#181b22', color: '#f8fafc' }}
                          >
                            {(v.label || '清晰度') + sizeSuffix}
                          </option>
                        );
                      })}
                    </select>
                  )}
                  {/* 快捷通用操作：复制链接、复制 cURL、浏览器下载 */}
                  <div style={{ display: 'flex', alignItems: 'center', gap: '3px' }}>
                    <button
                      type="button"
                      onClick={() => void handleCopyUrl(item)}
                      title="复制下载直链"
                      style={{
                        display: 'inline-flex',
                        alignItems: 'center',
                        justifyContent: 'center',
                        width: '24px',
                        height: '24px',
                        padding: 0,
                        borderRadius: '4px',
                        border: '1px solid rgba(255, 255, 255, 0.08)',
                        backgroundColor: 'rgba(255, 255, 255, 0.04)',
                        color: '#94a3b8',
                        cursor: 'pointer',
                        transition: 'all 0.12s',
                      }}
                    >
                      <svg
                        width="12"
                        height="12"
                        viewBox="0 0 24 24"
                        fill="none"
                        stroke="currentColor"
                        strokeWidth="2.2"
                        strokeLinecap="round"
                        strokeLinejoin="round"
                      >
                        <path d="M10 13a5 5 0 0 0 7.54.54l3-3a5 5 0 0 0-7.07-7.07l-1.72 1.71" />
                        <path d="M14 11a5 5 0 0 0-7.54-.54l-3 3a5 5 0 0 0 7.07 7.07l1.71-1.71" />
                      </svg>
                    </button>

                    <button
                      type="button"
                      onClick={() => void handleCopyCurl(item)}
                      title="复制完整 cURL 命令行"
                      style={{
                        display: 'inline-flex',
                        alignItems: 'center',
                        justifyContent: 'center',
                        width: '24px',
                        height: '24px',
                        padding: 0,
                        borderRadius: '4px',
                        border: '1px solid rgba(255, 255, 255, 0.08)',
                        backgroundColor: 'rgba(255, 255, 255, 0.04)',
                        color: '#94a3b8',
                        cursor: 'pointer',
                        transition: 'all 0.12s',
                      }}
                    >
                      <svg
                        width="12"
                        height="12"
                        viewBox="0 0 24 24"
                        fill="none"
                        stroke="currentColor"
                        strokeWidth="2.2"
                        strokeLinecap="round"
                        strokeLinejoin="round"
                      >
                        <polyline points="4 17 10 11 4 5" />
                        <line x1="12" y1="19" x2="20" y2="19" />
                      </svg>
                    </button>

                    <button
                      type="button"
                      onClick={() => handleDirectBrowserDownload(item)}
                      title="通过浏览器内置下载直接保存"
                      style={{
                        display: 'inline-flex',
                        alignItems: 'center',
                        justifyContent: 'center',
                        width: '24px',
                        height: '24px',
                        padding: 0,
                        borderRadius: '4px',
                        border: '1px solid rgba(255, 255, 255, 0.08)',
                        backgroundColor: 'rgba(255, 255, 255, 0.04)',
                        color: '#38bdf8',
                        cursor: 'pointer',
                        transition: 'all 0.12s',
                      }}
                    >
                      <svg
                        width="12"
                        height="12"
                        viewBox="0 0 24 24"
                        fill="none"
                        stroke="currentColor"
                        strokeWidth="2.2"
                        strokeLinecap="round"
                        strokeLinejoin="round"
                      >
                        <path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4" />
                        <polyline points="7 10 12 15 17 10" />
                        <line x1="12" y1="15" x2="12" y2="3" />
                      </svg>
                    </button>
                  </div>

                  <button
                    type="button"
                    onClick={() => handleDownload(item)}
                    disabled={state === 'sending' || state === 'success'}
                    style={{
                      display: 'inline-flex',
                      alignItems: 'center',
                      gap: '4px',
                      padding: '5px 10px',
                      fontSize: '11px',
                      fontWeight: 500,
                      borderRadius: '5px',
                      cursor: state === 'sending' || state === 'success' ? 'default' : 'pointer',
                      border:
                        state === 'success'
                          ? '1px solid rgba(16, 185, 129, 0.3)'
                          : state === 'failed'
                            ? '1px solid rgba(239, 68, 68, 0.3)'
                            : '1px solid rgba(16, 185, 129, 0.28)',
                      backgroundColor:
                        state === 'success'
                          ? 'rgba(16, 185, 129, 0.22)'
                          : state === 'failed'
                            ? 'rgba(239, 68, 68, 0.18)'
                            : 'rgba(16, 185, 129, 0.14)',
                      color:
                        state === 'success'
                          ? '#34d399'
                          : state === 'failed'
                            ? '#fca5a5'
                            : '#34d399',
                      transition: 'all 0.15s ease',
                      flexShrink: 0,
                    }}
                  >
                    {state === 'idle' && (
                      <svg
                        width="11"
                        height="11"
                        viewBox="0 0 24 24"
                        fill="none"
                        stroke="currentColor"
                        strokeWidth="2.2"
                        strokeLinecap="round"
                        strokeLinejoin="round"
                      >
                        <path d="M12 15V3m0 12l-4-4m4 4l4-4M2 17l.621 2.485A2 2 0 0 0 4.561 21h14.878a2 2 0 0 0 1.94-1.515L22 17" />
                      </svg>
                    )}
                    {state === 'sending'
                      ? '下载中...'
                      : state === 'success'
                        ? '✓ 已完成'
                        : state === 'failed'
                          ? '重试'
                          : copyFeedback[item.id] || '下载'}
                  </button>
                </div>
              </div>
            );
          })
        )}
      </div>

      {/* Footer info */}
      <div
        style={{
          padding: '8px 16px',
          borderTop: '1px solid rgba(255, 255, 255, 0.05)',
          backgroundColor: 'rgba(0, 0, 0, 0.12)',
          fontSize: '11px',
          color: '#64748b',
          display: 'flex',
          justifyContent: 'space-between',
        }}
      >
        {editingPort ? (
          <div style={{ display: 'flex', alignItems: 'center', gap: '6px' }}>
            <span>端口:</span>
            <input
              type="text"
              inputMode="numeric"
              maxLength={5}
              autoFocus
              value={customPortInput}
              onChange={(e) => setCustomPortInput(e.target.value.replace(/\D/g, ''))}
              onKeyDown={(e) => {
                if (e.key === 'Enter') void handleSavePort();
                if (e.key === 'Escape') setEditingPort(false);
              }}
              style={{
                width: '56px',
                padding: '2px 4px',
                fontSize: '11px',
                textAlign: 'center',
                backgroundColor: 'rgba(255, 255, 255, 0.08)',
                border: '1px solid rgba(255, 255, 255, 0.2)',
                borderRadius: '4px',
                color: '#f1f5f9',
                outline: 'none',
              }}
            />
            <button
              disabled={savingPort}
              onClick={() => void handleSavePort()}
              style={{
                padding: '2px 8px',
                fontSize: '10px',
                backgroundColor: '#10b981',
                color: '#ffffff',
                border: 'none',
                borderRadius: '3px',
                cursor: 'pointer',
              }}
            >
              {savingPort ? '连接中…' : '连接'}
            </button>
            <button
              onClick={() => setEditingPort(false)}
              style={{
                padding: '2px 6px',
                fontSize: '10px',
                backgroundColor: 'transparent',
                color: '#94a3b8',
                border: 'none',
                cursor: 'pointer',
              }}
            >
              取消
            </button>
          </div>
        ) : (
          <div style={{ display: 'flex', alignItems: 'center', gap: '6px' }}>
            <span>
              {online
                ? `本地端口 ${status?.port} · 上次校验 ${formatClock(
                    status?.lastVerifiedAt ?? null,
                  )}`
                : `桌面端离线 · 目标端口 ${status?.port ?? Ports.DefaultServer}`}
            </span>
            {!online && (
              <button
                onClick={() => {
                  setCustomPortInput(String(status?.port ?? Ports.DefaultServer));
                  setEditingPort(true);
                }}
                style={{
                  padding: '1px 5px',
                  fontSize: '10px',
                  backgroundColor: 'rgba(255, 255, 255, 0.08)',
                  color: '#94a3b8',
                  border: '1px solid rgba(255, 255, 255, 0.1)',
                  borderRadius: '3px',
                  cursor: 'pointer',
                }}
                title="修改扩展连接桌面端的目标端口"
              >
                修改端口
              </button>
            )}
          </div>
        )}
        <span style={{ color: '#475569' }}>
          v
          {typeof chrome !== 'undefined' && chrome.runtime?.getManifest?.()?.version
            ? chrome.runtime.getManifest().version
            : '1.0.0'}
        </span>
      </div>
    </div>
  );
}
