import { useState, useEffect, useMemo, useCallback, useRef, lazy, Suspense } from 'react';
import { AnimatePresence, motion } from 'motion/react';
import * as task from '../bindings/sheep-get/internal/task/models';
import {
  ListTasks,
  DeleteTask,
  OpenFile,
  OpenFolder,
  OpenNewDownload,
  ShowProgressWindow,
  PauseTask,
  ResumeTask,
  RetryTask,
  RetryProcessingTask,
  SealBundleTask,
  GetServerStatus,
} from '../bindings/sheep-get/app';
import { Events } from '@wailsio/runtime';
import { unwrapEventData } from './lib/utils';
import { Event, Ports } from './lib/protocol.generated';
import { TaskItem } from './components/TaskItem';
import { DeleteConfirmModal } from './components/DeleteConfirmModal';
import {
  Plus,
  Layers,
  CheckCircle2,
  PauseCircle,
  AlertTriangle,
  Inbox,
  Settings as SettingsIcon,
  Activity,
  Trash2,
  CheckCheck,
  ArrowUpCircle,
} from 'lucide-react';
import logoUrl from './assets/images/logo-universal.png';
import { useSettingsStore } from './stores/settings';
import { useAppUpdateStore, initAppUpdateListener } from './stores/appUpdate';
import { ToastContainer, showToast } from './components/ui/Toast';
import { Select } from './components/ui/Select';
import { filterTasks, type TaskFilterType } from './lib/taskFilter';
import { applyTaskUpdate, sortTasks } from './lib/taskList';
import { TitleBarDragRegion, WindowControls } from './native/window-controls';
import { Button } from './components/ui/Button';
import {
  shouldDefaultDeleteDiskFileForTask,
  shouldDefaultDeleteDiskFileForBatch,
} from './lib/taskDelete';
import { executeTaskControlAction } from './lib/taskControl';
import { isInProgressTask } from './lib/progress';
const SettingsPanel = lazy(() =>
  import('./components/SettingsPanel').then((m) => ({ default: m.SettingsPanel })),
);

function nonNullTasks(list: (task.Task | null)[] | null | undefined): task.Task[] {
  return (list || []).filter((t): t is task.Task => t !== null);
}

interface ServerStatusState {
  running: boolean;
  port: number;
  connectedCount: number;
  error?: string;
}

export function App() {
  const [tasks, setTasks] = useState<task.Task[]>([]);
  const [filter, setFilter] = useState<TaskFilterType | 'settings'>(() => {
    const params = new URLSearchParams(window.location.search);
    return params.get('open') === 'settings' ? 'settings' : 'all';
  });
  const [deletingTask, setDeletingTask] = useState<task.Task | null>(null);
  const [selectedCategory, setSelectedCategory] = useState<string>('');
  const [isBatchDeleting, setIsBatchDeleting] = useState<boolean>(false);
  const [selectedTaskIds, setSelectedTaskIds] = useState<Set<string>>(new Set());
  const [selectionAnchor, setSelectionAnchor] = useState<string | null>(null);
  const [baseSelectedIds, setBaseSelectedIds] = useState<Set<string>>(new Set());

  const batchDefaultDeleteDiskFile = useMemo(() => {
    if (!isBatchDeleting || selectedTaskIds.size === 0) return false;
    const selected = tasks.filter((t) => selectedTaskIds.has(t.id));
    return shouldDefaultDeleteDiskFileForBatch(selected);
  }, [isBatchDeleting, selectedTaskIds, tasks]);
  const [sidebarCollapsed, setSidebarCollapsed] = useState<boolean>(() => {
    try {
      return localStorage.getItem('sheep_sidebar_collapsed') === 'true';
    } catch {
      return false;
    }
  });

  const [serverStatus, setServerStatus] = useState<ServerStatusState>({
    running: false,
    port: Ports.DefaultServer,
    connectedCount: 0,
  });
  const { availableUpdate } = useAppUpdateStore();
  const [updateNavTrigger, setUpdateNavTrigger] = useState<number>(0);

  useEffect(() => {
    const unlistenUpdate = initAppUpdateListener();
    return () => {
      unlistenUpdate();
    };
  }, []);

  useEffect(() => {
    let ignore = false;
    void GetServerStatus()
      .then((st) => {
        if (!ignore && st) {
          setServerStatus({
            running: Boolean(st.running),
            port: st.port || Ports.DefaultServer,
            connectedCount: st.connectedCount || 0,
            error: st.error,
          });
        }
      })
      .catch((err) => {
        console.error('Failed to get server status:', err);
      });

    const unsubscribeServer = Events.On(Event.ServerStatusChanged, (e) => {
      const data = unwrapEventData<ServerStatusState>(e.data);
      if (data) {
        setServerStatus({
          running: Boolean(data.running),
          port: data.port || Ports.DefaultServer,
          connectedCount: data.connectedCount || 0,
          error: data.error,
        });
      }
    });

    return () => {
      ignore = true;
      unsubscribeServer();
    };
  }, []);
  useEffect(() => {
    try {
      localStorage.setItem('sheep_sidebar_collapsed', String(sidebarCollapsed));
    } catch {
      // ignore
    }
  }, [sidebarCollapsed]);

  const { settings } = useSettingsStore();

  useEffect(() => {
    let ignore = false;
    void (async () => {
      try {
        const list = await ListTasks();
        if (!ignore) setTasks(sortTasks(nonNullTasks(list)));
      } catch (err) {
        console.error('Failed to load tasks:', err);
      }
    })();

    const onUpdated = (event: unknown) => {
      const updated = unwrapEventData<task.Task>(event);
      if (!updated || !updated.id) return;
      setTasks((prev) => applyTaskUpdate(prev, updated));
    };

    const onDeleted = (event: unknown) => {
      const deletedId = unwrapEventData<string>(event);
      if (!deletedId) return;
      setTasks((prev) => prev.filter((t) => t.id !== deletedId));
      setSelectedTaskIds((prev) => {
        if (!prev.has(deletedId)) return prev;
        const next = new Set(prev);
        next.delete(deletedId);
        return next;
      });
    };

    const unsubscribeDeleted = Events.On(Event.TaskDeleted, onDeleted);

    const unsubscribe = Events.On(Event.TaskUpdated, onUpdated);
    const unsubscribeOpenSettings = Events.On(Event.AppOpenSettings, () => {
      setFilter('settings');
    });
    return () => {
      ignore = true;
      unsubscribe();
      unsubscribeDeleted();
      unsubscribeOpenSettings();
    };
  }, []);

  const categoryOptions = useMemo(() => {
    const opts: { value: string; label: string }[] = [];
    for (const c of settings?.download?.customCategories || []) {
      opts.push({ value: c.id, label: c.name });
    }
    for (const c of settings?.download?.builtinCategories || []) {
      opts.push({ value: c.id, label: c.name });
    }
    return opts;
  }, [settings?.download?.customCategories, settings?.download?.builtinCategories]);

  const filteredTasks = useMemo(
    () => (filter === 'settings' ? [] : filterTasks(tasks, filter, selectedCategory)),
    [tasks, filter, selectedCategory],
  );

  // Handle single task delete request
  // 传给任务项的回调必须是稳定引用，否则每个进度事件都会让整列任务重渲染。
  const handleDeleteSingleRequest = useCallback((target: task.Task) => {
    setDeletingTask(target);
  }, []);

  const handleConfirmSingleDelete = async (deleteDiskFile: boolean) => {
    if (!deletingTask) return;
    const targetId = deletingTask.id;
    try {
      await DeleteTask(targetId, deleteDiskFile);
      setTasks((prev) => prev.filter((t) => t.id !== targetId));
      setSelectedTaskIds((prev) => {
        const next = new Set(prev);
        next.delete(targetId);
        return next;
      });
      setBaseSelectedIds((prev) => {
        const next = new Set(prev);
        next.delete(targetId);
        return next;
      });
      setDeletingTask(null);
      showToast('任务已删除', 'success');
    } catch (err) {
      console.error('Failed to delete task:', err);
      showToast('删除任务失败', 'error');
    }
  };
  const handleResumeTask = useCallback((t: task.Task) => {
    executeTaskControlAction(t, 'resume', {
      resumeTask: ResumeTask,
      pauseTask: PauseTask,
      retryTask: RetryTask,
      retryProcessingTask: RetryProcessingTask,
      showProgressWindow: ShowProgressWindow,
    }).catch((err: unknown) => {
      console.error('Failed to resume task:', err);
      showToast('继续下载失败', 'error');
    });
  }, []);

  const handlePauseTask = useCallback((t: task.Task) => {
    executeTaskControlAction(t, 'pause', {
      resumeTask: ResumeTask,
      pauseTask: PauseTask,
      retryTask: RetryTask,
      retryProcessingTask: RetryProcessingTask,
      showProgressWindow: ShowProgressWindow,
    }).catch((err: unknown) => {
      console.error('Failed to pause task:', err);
      showToast('暂停任务失败', 'error');
    });
  }, []);

  const handleRetryTask = useCallback((t: task.Task) => {
    executeTaskControlAction(t, 'retry', {
      resumeTask: ResumeTask,
      pauseTask: PauseTask,
      retryTask: RetryTask,
      retryProcessingTask: RetryProcessingTask,
      showProgressWindow: ShowProgressWindow,
    }).catch((err: unknown) => {
      console.error('Failed to retry task:', err);
      showToast('重试任务失败', 'error');
    });
  }, []);

  // Agent 忘记发送 zipFinal 时，用户可以手动闭合批次；闭合后立即进入下载队列。
  const handleSealBundle = useCallback((t: task.Task) => {
    SealBundleTask(t.id).catch((err: unknown) => {
      console.error('Failed to seal zip bundle:', err);
      showToast('打包失败', 'error');
    });
  }, []);

  // 列表顺序在事件回调里要用（Shift 连选），但它每次进度事件后都会换一个新数组。
  // 用 ref 跟随最新顺序，回调本身只随选择状态变化：一次进度更新不再让整列任务项重渲染。
  const orderedTaskIdsRef = useRef<string[]>([]);
  useEffect(() => {
    orderedTaskIdsRef.current = filteredTasks.map((t) => t.id);
  }, [filteredTasks]);

  const selectionStateRef = useRef({
    selectedTaskIds,
    selectionAnchor,
    baseSelectedIds,
  });
  useEffect(() => {
    selectionStateRef.current = { selectedTaskIds, selectionAnchor, baseSelectedIds };
  }, [selectedTaskIds, selectionAnchor, baseSelectedIds]);

  // Selection model: Exclusive Single Selection by default, Shift for range, Ctrl/Cmd for toggle.
  // Reading selection via ref keeps this callback referentially stable across selection changes so
  // React.memo on unselected TaskItem rows is never busted.
  const handleToggleSelect = useCallback(
    (id: string, modifiers: { ctrlKey: boolean; shiftKey: boolean; forceSelect?: boolean }) => {
      const orderedIds = orderedTaskIdsRef.current;
      const {
        selectedTaskIds: curSelected,
        selectionAnchor: curAnchor,
        baseSelectedIds: curBase,
      } = selectionStateRef.current;
      // 0. Force Select (e.g. on double-click open progress)
      if (modifiers.forceSelect) {
        const next = new Set([id]);
        setSelectedTaskIds(next);
        setSelectionAnchor(id);
        setBaseSelectedIds(next);
        return;
      }
      // 1. Shift key pressed: continuous range selection based on anchor
      if (modifiers.shiftKey) {
        const anchorId = curAnchor || id;
        const anchorIdx = orderedIds.indexOf(anchorId);
        const currIdx = orderedIds.indexOf(id);
        if (anchorIdx !== -1 && currIdx !== -1) {
          const start = Math.min(anchorIdx, currIdx);
          const end = Math.max(anchorIdx, currIdx);
          const rangeIds = new Set(orderedIds.slice(start, end + 1));
          const next = new Set([...curBase, ...rangeIds]);
          setSelectedTaskIds(next);
          if (!curAnchor) {
            setSelectionAnchor(id);
          }
          return;
        }
      }

      // 2. Ctrl / Cmd key pressed: non-continuous discrete toggle selection
      if (modifiers.ctrlKey) {
        const next = new Set(curSelected);
        if (next.has(id)) {
          next.delete(id);
        } else {
          next.add(id);
        }
        setSelectedTaskIds(next);
        setSelectionAnchor(id);
        setBaseSelectedIds(next);
        return;
      }

      // 3. Normal single click: if already exclusively selected, deselect it; otherwise select it exclusively
      if (curSelected.size === 1 && curSelected.has(id)) {
        setSelectedTaskIds(new Set());
        setSelectionAnchor(null);
        setBaseSelectedIds(new Set());
        return;
      }

      const next = new Set([id]);
      setSelectedTaskIds(next);
      setSelectionAnchor(id);
      setBaseSelectedIds(next);
    },
    [],
  );

  const handleToggleSelectAll = () => {
    if (selectedTaskIds.size > 0) {
      setSelectedTaskIds(new Set());
      setSelectionAnchor(null);
      setBaseSelectedIds(new Set());
    } else {
      const allIds = new Set(filteredTasks.map((t) => t.id));
      setSelectedTaskIds(allIds);
      setSelectionAnchor(filteredTasks[0]?.id || null);
      setBaseSelectedIds(allIds);
    }
  };

  const handleCancelSelection = useCallback(() => {
    setSelectedTaskIds(new Set());
    setSelectionAnchor(null);
    setBaseSelectedIds(new Set());
  }, []);
  useEffect(() => {
    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && selectedTaskIds.size > 0 && !isBatchDeleting && !deletingTask) {
        handleCancelSelection();
      }
    };
    window.addEventListener('keydown', handleKeyDown);
    return () => window.removeEventListener('keydown', handleKeyDown);
  }, [selectedTaskIds.size, isBatchDeleting, deletingTask, handleCancelSelection]);

  const handleSelectFilter = (nextFilter: TaskFilterType | 'settings') => {
    setFilter(nextFilter);
    handleCancelSelection();
  };

  // Progress window trigger button logic
  const handleProgressWindowClick = () => {
    if (selectedTaskIds.size > 0) {
      const ids = Array.from(selectedTaskIds);
      void ShowProgressWindow(ids[0]);
      for (let i = 1; i < ids.length; i++) {
        void Events.Emit(Event.ProgressFocusTask, ids[i]);
      }
      return;
    }

    const hasActive = tasks.some(isInProgressTask);
    if (hasActive) {
      void ShowProgressWindow('');
      return;
    }

    showToast('当前没有正在进行的下载任务', 'info', '进度窗口');
  };

  // Batch delete logic
  const handleRequestBatchDelete = () => {
    if (selectedTaskIds.size === 0) return;
    setIsBatchDeleting(true);
  };

  const handleConfirmBatchDelete = async (deleteDiskFile: boolean) => {
    const idsToDelete = Array.from(selectedTaskIds);
    setIsBatchDeleting(false);
    try {
      await Promise.all(idsToDelete.map((id) => DeleteTask(id, deleteDiskFile)));
      setTasks((prev) => prev.filter((t) => !selectedTaskIds.has(t.id)));
      setSelectedTaskIds(new Set());
      setSelectionAnchor(null);
      setBaseSelectedIds(new Set());
      showToast(`已成功删除 ${idsToDelete.length} 个任务`, 'success');
    } catch (err) {
      console.error('Failed to batch delete tasks:', err);
      showToast('部分或全部任务删除失败', 'error');
    }
  };

  const handleOpenFile = useCallback((filePath: string) => {
    void (async () => {
      try {
        await OpenFile(filePath);
      } catch (err: unknown) {
        const msg = err instanceof Error ? err.message : String(err);
        showToast(msg || '文件不存在或已被移动/删除', 'error', '无法打开文件');
      }
    })();
  }, []);

  const handleOpenFolder = useCallback((folderPath: string) => {
    void (async () => {
      try {
        await OpenFolder(folderPath);
      } catch (err) {
        console.error('Failed to open folder:', err);
        showToast('无法打开目标文件夹', 'error');
      }
    })();
  }, []);

  const handleShowProgress = useCallback((id: string) => {
    void ShowProgressWindow(id);
  }, []);

  const handleNewDownload = async () => {
    try {
      await OpenNewDownload();
    } catch (err) {
      console.error('Failed to open new download window:', err);
    }
  };

  const counts = useMemo(() => {
    let paused = 0;
    let completed = 0;
    let error = 0;
    for (const t of tasks) {
      if (t.status === task.Status.StatusPaused) paused++;
      else if (t.status === task.Status.StatusCompleted) completed++;
      else if (t.status === task.Status.StatusError) error++;
    }
    return { total: tasks.length, paused, completed, error };
  }, [tasks]);

  const navItems = [
    {
      id: 'all' as const,
      label: '全部任务',
      icon: Layers,
      count: counts.total,
      color: 'text-[var(--text-primary)]',
    },
    {
      id: 'paused' as const,
      label: '已暂停',
      icon: PauseCircle,
      count: counts.paused,
      color: 'text-amber-500',
    },
    {
      id: 'completed' as const,
      label: '已完成',
      icon: CheckCircle2,
      count: counts.completed,
      color: 'text-[var(--accent)]',
    },
    {
      id: 'error' as const,
      label: '下载异常',
      icon: AlertTriangle,
      count: counts.error,
      color: 'text-rose-500',
    },
  ];
  const isServerErr = !serverStatus.running || Boolean(serverStatus.error);
  const isServerConnected = serverStatus.running && serverStatus.connectedCount > 0;
  const serverStatusColor = isServerErr
    ? 'bg-rose-500 shadow-[0_0_8px_rgba(244,63,94,0.6)]'
    : isServerConnected
      ? 'bg-emerald-400 shadow-[0_0_8px_rgba(52,211,153,0.7)]'
      : 'bg-amber-400 shadow-[0_0_8px_rgba(251,191,36,0.6)] animate-pulse';

  const serverStatusTitle = isServerErr
    ? serverStatus.error
      ? `HTTP 服务异常: ${serverStatus.error}`
      : `HTTP 服务未运行或端口被占用`
    : isServerConnected
      ? `HTTP 服务已连接 (端口 ${serverStatus.port})，浏览器扩展通信就绪`
      : `HTTP 服务监听中 (端口 ${serverStatus.port})，等待浏览器扩展连接`;

  return (
    <div className="flex h-screen w-screen overflow-hidden bg-[var(--bg-base)] font-sans text-[var(--text-primary)] antialiased select-none">
      {/* Left Full-Height Aside (Unified vertical border-r, Linear-inspired) */}
      <aside
        className={`flex h-screen shrink-0 flex-col justify-between overflow-hidden border-r border-[var(--border-subtle)] bg-[var(--bg-app)]/80 ${
          sidebarCollapsed ? 'w-14 px-2' : 'w-[160px] px-2.5'
        } pt-[var(--sidebar-header-pt,0.5rem)] pb-3 backdrop-blur-xl transition-[width] duration-200 ease-out`}
      >
        {/* Aside Top: Brand Header & Categorized Navigation */}
        <div className="w-full space-y-2">
          {/* Brand Header: 收起时水平居中 */}
          <div
            data-shell-header
            className={`flex h-10 items-center ${
              sidebarCollapsed ? 'w-full justify-center px-0' : 'gap-2.5 px-0.5'
            } overflow-hidden [--wails-draggable:drag]`}
          >
            <button
              onClick={() => setSidebarCollapsed(!sidebarCollapsed)}
              title={sidebarCollapsed ? '展开侧边栏' : '收起侧边栏'}
              className="flex h-9 w-9 shrink-0 cursor-pointer items-center justify-center transition-transform [--wails-draggable:no-drag] hover:scale-105 active:scale-95"
            >
              <img
                src={logoUrl}
                alt="SheepGet"
                className="h-8 w-8 rounded-lg object-contain drop-shadow-xs"
              />
            </button>

            <AnimatePresence initial={false}>
              {!sidebarCollapsed && (
                <motion.span
                  initial={{ opacity: 0, x: -6, width: 0 }}
                  animate={{ opacity: 1, x: 0, width: 'auto' }}
                  exit={{ opacity: 0, x: -6, width: 0 }}
                  transition={{ duration: 0.18, ease: 'easeOut' }}
                  className="overflow-hidden text-base font-semibold tracking-tight whitespace-nowrap text-[var(--text-primary)]"
                >
                  SheepGet
                </motion.span>
              )}
            </AnimatePresence>
            <TitleBarDragRegion />
          </div>

          {/* Navigation Section */}
          <div className="space-y-1">
            <AnimatePresence initial={false}>
              {!sidebarCollapsed && (
                <motion.div
                  initial={{ opacity: 0, height: 0 }}
                  animate={{ opacity: 1, height: 'auto' }}
                  exit={{ opacity: 0, height: 0 }}
                  transition={{ duration: 0.18, ease: 'easeOut' }}
                  className="overflow-hidden px-2 pb-1 text-[10px] font-semibold tracking-wider whitespace-nowrap text-[var(--text-dim)] uppercase"
                >
                  任务列表
                </motion.div>
              )}
            </AnimatePresence>

            {navItems.map((item) => {
              const Icon = item.icon;
              const isActive = filter === item.id;

              return (
                <button
                  key={item.id}
                  onClick={() => handleSelectFilter(item.id)}
                  title={sidebarCollapsed ? `${item.label} (${item.count})` : undefined}
                  className={`group relative flex h-9 w-full cursor-pointer items-center ${
                    sidebarCollapsed ? 'justify-center px-0' : 'justify-between px-2.5'
                  } rounded-lg text-xs font-medium outline-hidden transition-colors duration-150 select-none ${
                    isActive
                      ? 'bg-white/[0.07] text-[var(--text-primary)] shadow-xs ring-1 ring-white/5 dark:bg-white/[0.06]'
                      : 'text-[var(--text-secondary)] hover:bg-[var(--bg-surface-hover)] hover:text-[var(--text-primary)]'
                  }`}
                >
                  {/* Active Indicator Bar */}
                  {isActive && (
                    <span
                      className={`absolute top-2 bottom-2 left-1 w-0.5 rounded-full shadow-xs ${
                        item.id === 'error' ? 'bg-rose-500' : 'bg-[var(--accent)]'
                      }`}
                    />
                  )}
                  {sidebarCollapsed && item.id === 'error' && item.count > 0 && (
                    <span className="absolute top-1.5 right-1.5 h-1.5 w-1.5 rounded-full bg-rose-500" />
                  )}
                  <div
                    className={`flex min-w-0 items-center ${
                      sidebarCollapsed ? 'justify-center' : 'gap-2.5'
                    } transition-colors ${
                      isActive
                        ? item.color
                        : 'text-[var(--text-secondary)] group-hover:text-[var(--text-primary)]'
                    }`}
                  >
                    <Icon className="h-4 w-4 shrink-0" />
                    <AnimatePresence initial={false}>
                      {!sidebarCollapsed && (
                        <motion.span
                          initial={{ opacity: 0, x: -6, width: 0 }}
                          animate={{ opacity: 1, x: 0, width: 'auto' }}
                          exit={{ opacity: 0, x: -6, width: 0 }}
                          transition={{ duration: 0.18, ease: 'easeOut' }}
                          className="overflow-hidden whitespace-nowrap"
                        >
                          {item.label}
                        </motion.span>
                      )}
                    </AnimatePresence>
                  </div>

                  <AnimatePresence initial={false}>
                    {!sidebarCollapsed && (
                      <motion.span
                        initial={{ opacity: 0, scale: 0.8 }}
                        animate={{ opacity: 1, scale: 1 }}
                        exit={{ opacity: 0, scale: 0.8 }}
                        transition={{ duration: 0.18, ease: 'easeOut' }}
                        className={`shrink-0 overflow-hidden rounded-full px-1.5 py-0.5 font-mono text-[10px] whitespace-nowrap transition-colors ${
                          isActive
                            ? item.id === 'error'
                              ? 'bg-rose-500/15 font-semibold text-rose-500'
                              : 'bg-[var(--accent-muted)] font-semibold text-[var(--accent)]'
                            : item.id === 'error' && item.count > 0
                              ? 'bg-rose-500/10 font-medium text-rose-500'
                              : 'bg-[var(--bg-subtle)] text-[var(--text-muted)] group-hover:text-[var(--text-secondary)]'
                        }`}
                      >
                        {item.count}
                      </motion.span>
                    )}
                  </AnimatePresence>
                </button>
              );
            })}
          </div>
        </div>

        {/* Aside Footer: Settings Tab Button & Error status */}
        <div className="w-full space-y-2 border-t border-[var(--border-subtle)] pt-2.5">
          <button
            onClick={() => handleSelectFilter('settings')}
            title={sidebarCollapsed ? '设置' : undefined}
            className={`group relative flex h-9 w-full cursor-pointer items-center ${
              sidebarCollapsed ? 'justify-center px-0' : 'justify-between px-2.5'
            } rounded-lg text-xs font-medium outline-hidden transition-colors duration-150 select-none ${
              filter === 'settings'
                ? 'bg-white/[0.07] text-[var(--text-primary)] shadow-xs ring-1 ring-white/5 dark:bg-white/[0.06]'
                : 'text-[var(--text-secondary)] hover:bg-[var(--bg-surface-hover)] hover:text-[var(--text-primary)]'
            }`}
          >
            {filter === 'settings' && (
              <span className="absolute top-2 bottom-2 left-1 w-0.5 rounded-full bg-[var(--accent)] shadow-xs" />
            )}

            <div
              className={`flex min-w-0 items-center ${
                sidebarCollapsed ? 'justify-center' : 'gap-2.5'
              } transition-colors ${
                filter === 'settings'
                  ? 'text-[var(--text-primary)]'
                  : 'text-[var(--text-secondary)] group-hover:text-[var(--text-primary)]'
              }`}
            >
              <SettingsIcon className="h-4 w-4 shrink-0" />
              <AnimatePresence initial={false}>
                {!sidebarCollapsed && (
                  <motion.span
                    initial={{ opacity: 0, x: -6, width: 0 }}
                    animate={{ opacity: 1, x: 0, width: 'auto' }}
                    exit={{ opacity: 0, x: -6, width: 0 }}
                    transition={{ duration: 0.18, ease: 'easeOut' }}
                    className="overflow-hidden whitespace-nowrap"
                  >
                    设置
                  </motion.span>
                )}
              </AnimatePresence>
            </div>

            {sidebarCollapsed ? (
              <span
                className={`absolute top-1.5 right-1.5 h-2 w-2 rounded-full ${serverStatusColor}`}
                title={serverStatusTitle}
              />
            ) : (
              <AnimatePresence initial={false}>
                <motion.div
                  initial={{ opacity: 0, scale: 0.8 }}
                  animate={{ opacity: 1, scale: 1 }}
                  exit={{ opacity: 0, scale: 0.8 }}
                  transition={{ duration: 0.18, ease: 'easeOut' }}
                  className="flex shrink-0 items-center gap-1.5 overflow-hidden rounded-md px-1.5 py-0.5 whitespace-nowrap transition-colors group-hover:bg-white/5"
                  title={serverStatusTitle}
                >
                  <span className={`h-2 w-2 shrink-0 rounded-full ${serverStatusColor}`} />
                  <span className="font-mono text-[10px] text-[var(--text-muted)]">
                    {serverStatus.port}
                  </span>
                </motion.div>
              </AnimatePresence>
            )}
          </button>
        </div>
      </aside>

      {/* Right Main Workspace */}
      <div className="flex min-w-0 flex-1 flex-col overflow-hidden">
        {/* Right Header Bar: Aligns perfectly on top of right workspace */}
        <header
          data-shell-header
          className="relative flex h-[var(--shell-titlebar-h)] w-full shrink-0 items-center justify-between border-b border-[var(--border-subtle)] bg-[var(--bg-app)]/40 pr-[calc(1rem+var(--shell-window-controls-w,0px))] pl-4 [--wails-draggable:drag]"
        >
          {/* Header Left: Compact Select All & Selection Status */}
          <div className="flex items-center gap-2 [--wails-draggable:no-drag]">
            {filter !== 'settings' && (
              <div className="flex items-center gap-1.5">
                <div className="w-[88px] sm:w-[96px]">
                  <Select
                    value={selectedCategory}
                    onChange={(val) => {
                      setSelectedCategory(String(val));
                      setSelectedTaskIds(new Set());
                      setBaseSelectedIds(new Set());
                      setSelectionAnchor(null);
                    }}
                    clearable
                    placeholder="全部分类"
                    options={categoryOptions}
                    className="h-7 py-1 text-xs"
                  />
                </div>

                {filteredTasks.length > 0 && (
                  <button
                    type="button"
                    onClick={handleToggleSelectAll}
                    title={selectedTaskIds.size > 0 ? '取消全选' : '全部选择'}
                    className={`inline-flex h-7 shrink-0 cursor-pointer items-center justify-center gap-1.5 rounded-lg transition-colors duration-150 active:scale-95 ${
                      selectedTaskIds.size > 0
                        ? 'bg-[var(--accent-muted)] px-2 text-[var(--accent)] hover:bg-[var(--accent)]/20'
                        : 'w-7 text-[var(--text-muted)] hover:bg-black/5 hover:text-[var(--text-primary)] dark:hover:bg-white/10'
                    }`}
                  >
                    <CheckCheck className="h-4 w-4 shrink-0" />
                    {selectedTaskIds.size > 0 && (
                      <span className="text-xs font-medium whitespace-nowrap">
                        已选择 {selectedTaskIds.size} 项
                      </span>
                    )}
                  </button>
                )}
              </div>
            )}
          </div>

          <TitleBarDragRegion />
          <div className="flex shrink-0 items-center gap-1.5 [--wails-draggable:no-drag] sm:gap-2">
            {/* Header Update Icon Button */}
            {availableUpdate?.hasUpdate && (
              <motion.button
                initial={{ opacity: 0, scale: 0.9 }}
                animate={{ opacity: 1, scale: 1 }}
                type="button"
                onClick={() => {
                  setFilter('settings');
                  setUpdateNavTrigger((prev) => prev + 1);
                }}
                className="group relative flex h-7 w-7 shrink-0 cursor-pointer items-center justify-center rounded-lg border border-emerald-500/30 bg-emerald-500/10 text-emerald-500 shadow-xs transition-all hover:bg-emerald-500/20 hover:text-emerald-400 active:scale-95"
                title={`发现新版本 v${availableUpdate.latestVersion}，点击前往版本与更新`}
              >
                <ArrowUpCircle className="h-4 w-4" />
                <span className="absolute -top-0.5 -right-0.5 flex h-2 w-2">
                  <span className="absolute inline-flex h-full w-full animate-ping rounded-full bg-emerald-400 opacity-75" />
                  <span className="relative inline-flex h-2 w-2 rounded-full bg-emerald-500" />
                </span>
              </motion.button>
            )}

            {/* Batch Delete Button (紧凑排版，调换到下载进度前) */}
            {filter !== 'settings' && (
              <button
                type="button"
                onClick={handleRequestBatchDelete}
                disabled={selectedTaskIds.size === 0}
                className={`inline-flex h-7 items-center gap-1.5 rounded-lg px-2 text-xs font-medium transition-colors ${
                  selectedTaskIds.size > 0
                    ? 'cursor-pointer text-rose-500 hover:bg-rose-500/15 active:scale-95'
                    : 'cursor-not-allowed text-[var(--text-muted)] opacity-35'
                }`}
                title={
                  selectedTaskIds.size > 0
                    ? `批量删除已选择的 ${selectedTaskIds.size} 项`
                    : '删除任务（请先选择任务）'
                }
              >
                <Trash2 className="h-4 w-4 shrink-0" />
                <span className="whitespace-nowrap">删除</span>
              </button>
            )}

            {/* Shared Progress Window Button (紧凑排版，调换到下载进度后) */}
            <button
              type="button"
              onClick={handleProgressWindowClick}
              className="inline-flex h-7 cursor-pointer items-center gap-1.5 rounded-lg px-2 text-xs font-medium text-[var(--text-muted)] transition-colors hover:bg-black/5 hover:text-[var(--accent)] active:scale-95 dark:hover:bg-white/10"
              title="打开下载进度窗口"
            >
              <Activity className="h-4 w-4 shrink-0 text-[var(--accent)]" />
              <span className="whitespace-nowrap">进度</span>
            </button>

            {/* New Download */}
            <Button
              variant="primary"
              size="sm"
              onClick={() => void handleNewDownload()}
              className="font-medium"
            >
              <Plus className="h-3.5 w-3.5 stroke-[2.5] text-[var(--accent)]" />
              <span>新建任务</span>
            </Button>
          </div>
          <WindowControls />
        </header>

        {/* Main Content Area */}
        <main
          onClick={(e) => {
            const target = e.target as HTMLElement;
            if (
              !target.closest('[data-task-item]') &&
              !target.closest('button, input, select, textarea, [role="button"], [role="menuitem"]')
            ) {
              handleCancelSelection();
            }
          }}
          className={`flex min-w-0 flex-1 flex-col bg-[var(--bg-base)] ${
            filter === 'settings' ? 'overflow-hidden p-0' : 'overflow-x-hidden overflow-y-auto p-3'
          }`}
        >
          {filter === 'settings' ? (
            <Suspense fallback={null}>
              <SettingsPanel updateNavTrigger={updateNavTrigger} />
            </Suspense>
          ) : filteredTasks.length === 0 ? (
            <motion.div
              initial={{ opacity: 0, y: 10 }}
              animate={{ opacity: 1, y: 0 }}
              className="flex flex-1 flex-col items-center justify-center text-center select-none"
            >
              <div className="rounded-2xl border border-[var(--border-subtle)] bg-[var(--bg-surface)] p-5 text-[var(--text-muted)] shadow-xs">
                <Inbox className="h-8 w-8 stroke-1 text-[var(--text-muted)]" />
              </div>
              <p className="mt-3 text-xs font-medium text-[var(--text-primary)]">暂无下载任务</p>
              <p className="mt-1 text-[11px] text-[var(--text-muted)]">
                点击右上角“新建任务”开始下载
              </p>
            </motion.div>
          ) : (
            <div className="flex w-full min-w-0 flex-1 flex-col space-y-1">
              <AnimatePresence mode="popLayout">
                {filteredTasks.map((t) => (
                  <TaskItem
                    key={t.id}
                    task={t}
                    selected={selectedTaskIds.has(t.id)}
                    onToggleSelect={handleToggleSelect}
                    onDelete={handleDeleteSingleRequest}
                    onOpenFile={handleOpenFile}
                    onOpenFolder={handleOpenFolder}
                    onShowProgress={handleShowProgress}
                    onResume={handleResumeTask}
                    onPause={handlePauseTask}
                    onRetry={handleRetryTask}
                    onSeal={handleSealBundle}
                  />
                ))}
              </AnimatePresence>
              {/* 点击任务列表下方空白延伸区域取消选中 */}
              <div className="min-h-12 flex-1 cursor-default" />
            </div>
          )}
        </main>
      </div>

      {/* Single Delete Confirm */}
      <DeleteConfirmModal
        open={Boolean(deletingTask)}
        onOpenChange={(open) => {
          if (!open) setDeletingTask(null);
        }}
        filename={deletingTask?.filename || ''}
        count={1}
        defaultDeleteDiskFile={shouldDefaultDeleteDiskFileForTask(deletingTask)}
        onConfirm={(deleteDiskFile) => {
          void handleConfirmSingleDelete(deleteDiskFile);
        }}
      />

      {/* Batch Delete Confirm */}
      <DeleteConfirmModal
        open={isBatchDeleting}
        onOpenChange={(open) => {
          if (!open) setIsBatchDeleting(false);
        }}
        count={selectedTaskIds.size}
        defaultDeleteDiskFile={batchDefaultDeleteDiskFile}
        onConfirm={(deleteDiskFile) => {
          void handleConfirmBatchDelete(deleteDiskFile);
        }}
      />

      <ToastContainer />
    </div>
  );
}

export default App;
