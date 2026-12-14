import { useEffect, useState, useMemo, useRef, useCallback } from 'react';
import { Events } from '@wailsio/runtime';
import { AnimatePresence, motion, LayoutGroup } from 'motion/react';
import { unwrapEventData } from '../lib/utils';
import { Event } from '../lib/protocol.generated';
import {
  DownloadCloud,
  CheckCircle2,
  Folder,
  ExternalLink,
  X,
  Minus,
  Pin,
  Play,
  Pause,
  RotateCcw,
  Clock,
  AlertCircle,
  Loader2,
  Layers,
  Package,
  Trash2,
} from 'lucide-react';
import { useSettingsStore } from '../stores/settings';
import {
  ListTasks,
  OpenFile,
  OpenFolder,
  PauseTask,
  ResumeTask,
  RetryTask,
  RetryProcessingTask,
  SealBundleTask,
  MinimiseProgressWindow,
  HideProgressWindow,
  SetProgressWindowHeight,
  ToggleProgressWindowAlwaysOnTop,
  IsProgressWindowAlwaysOnTop,
  DeleteTask,
} from '../../bindings/sheep-get/app';
import { ToastContainer, showToast } from '../components/ui/Toast';
import { ProgressTaskDeleteOverlay } from '../components/ProgressTaskDeleteOverlay';
import { shouldDefaultDeleteDiskFileForTask } from '../lib/taskDelete';
import * as taskModels from '../../bindings/sheep-get/internal/task/models';
import { formatBytes, formatSpeed, formatTimeHMS } from '../lib/format';
import { progressWindowHeightFor } from '../lib/windowSize';
import { createResizeReporter } from '../lib/resizeReporter';
import {
  calculateChunkProgress,
  calculateChunkDividers,
  aggregateSegmentCells,
  isProcessingFailure,
  calculateUnknownSizeProgress,
  isInProgressTask,
} from '../lib/progress';

/**
 * Sort active (non-completed) tasks:
 * 1. StatusProcessing
 * 2. StatusDownloading (sorted by progress percentage descending; equal/unknown sorted by downloaded bytes descending)
 * 3. StatusQueued
 * 4. StatusPaused
 * 5. StatusError
 */
function taskStatusPriority(status: taskModels.Status): number {
  switch (status) {
    case taskModels.Status.StatusProcessing:
      return 1;
    case taskModels.Status.StatusDownloading:
      return 2;
    case taskModels.Status.StatusCollecting:
      return 3;
    case taskModels.Status.StatusQueued:
      return 4;
    case taskModels.Status.StatusPaused:
      return 5;
    case taskModels.Status.StatusError:
      return 6;
    default:
      return 7;
  }
}

export function sortActiveTasks(taskList: taskModels.Task[]): taskModels.Task[] {
  if (taskList.length <= 1) return [...taskList];
  const entries = taskList.map((task) => ({
    task,
    prio: taskStatusPriority(task.status),
    pct: task.totalBytes > 0 ? (task.downloaded / task.totalBytes) * 100 : -1,
    time: new Date(task.updatedAt || task.createdAt || 0).getTime(),
  }));

  entries.sort((a, b) => {
    if (a.prio !== b.prio) return a.prio - b.prio;
    if (
      a.task.status === taskModels.Status.StatusDownloading &&
      b.task.status === taskModels.Status.StatusDownloading
    ) {
      if (a.pct !== b.pct) return b.pct - a.pct;
      if (a.task.downloaded !== b.task.downloaded) {
        return b.task.downloaded - a.task.downloaded;
      }
    }
    return b.time - a.time;
  });

  return entries.map((e) => e.task);
}

export function ProgressView() {
  const { settings, loadSettings } = useSettingsStore();
  const [activeTasks, setActiveTasks] = useState<taskModels.Task[]>([]);
  const [completedTasks, setCompletedTasks] = useState<taskModels.Task[]>([]);
  const activeTasksRef = useRef<taskModels.Task[]>([]);
  const completedTasksRef = useRef<taskModels.Task[]>([]);
  const autoCloseTimerRef = useRef<number | null>(null);

  const updateActiveTasks = useCallback(
    (updater: (prev: taskModels.Task[]) => taskModels.Task[]): taskModels.Task[] => {
      const next = updater(activeTasksRef.current);
      activeTasksRef.current = next;
      setActiveTasks(next);
      return next;
    },
    [],
  );

  const updateCompletedTasks = useCallback(
    (updater: (prev: taskModels.Task[]) => taskModels.Task[]): taskModels.Task[] => {
      const next = updater(completedTasksRef.current);
      completedTasksRef.current = next;
      setCompletedTasks(next);
      return next;
    },
    [],
  );

  const clearPendingAutoClose = useCallback(() => {
    if (autoCloseTimerRef.current !== null) {
      window.clearTimeout(autoCloseTimerRef.current);
      autoCloseTimerRef.current = null;
    }
  }, []);
  const [focusedTaskId, setFocusedTaskId] = useState<string | null>(() => {
    const params = new URLSearchParams(window.location.search);
    return params.get('focus');
  });

  const [alwaysOnTop, setAlwaysOnTop] = useState<boolean>(false);
  const [deletingTask, setDeletingTask] = useState<taskModels.Task | null>(null);

  useEffect(() => {
    let ignore = false;
    void (async () => {
      try {
        const top = await IsProgressWindowAlwaysOnTop();
        if (!ignore) {
          setAlwaysOnTop(top);
        }
      } catch (err) {
        console.error('Failed to get always on top state:', err);
      }
    })();
    return () => {
      ignore = true;
    };
  }, []);

  const handleToggleAlwaysOnTop = async () => {
    try {
      const next = await ToggleProgressWindowAlwaysOnTop();
      setAlwaysOnTop(next);
    } catch (err) {
      console.error('Failed to toggle always on top:', err);
    }
  };
  const contentRef = useRef<HTMLDivElement>(null);

  const globalKeepCompletedInfo = settings?.download?.keepCompletedInfo ?? true;
  const globalKeepCompletedInfoRef = useRef(globalKeepCompletedInfo);
  useEffect(() => {
    globalKeepCompletedInfoRef.current = globalKeepCompletedInfo;
  }, [globalKeepCompletedInfo]);
  const autoRemoveCompletedOnOpen = settings?.download?.autoRemoveCompletedOnOpen ?? false;

  // Dynamic window height observation
  // 窗口高度跟随内容自然高度，只受上限约束：超过上限后由内容区滚动，不再继续变高。
  // 自定义横向删除确认弹窗高度仅 ~46px，在单任务最小自然高度下即可完整容纳，窗口高度无需突变放大。
  useEffect(() => {
    const el = contentRef.current;
    if (!el) return;

    let lastHeight = 0;
    // 高度在动画期间逐帧变化：合并成每 60ms 一次原生窗口 resize，最后一个高度仍会送达。
    const reporter = createResizeReporter((height) => void SetProgressWindowHeight(height));
    const observer = new ResizeObserver((entries) => {
      for (const entry of entries) {
        const contentHeight = Math.ceil(
          entry.borderBoxSize?.[0]?.blockSize ?? entry.contentRect.height,
        );
        const targetHeight = progressWindowHeightFor(contentHeight);
        if (Math.abs(targetHeight - lastHeight) >= 2) {
          lastHeight = targetHeight;
          reporter.push(targetHeight);
        }
      }
    });

    observer.observe(el);
    return () => {
      observer.disconnect();
      reporter.dispose();
    };
  }, []);
  // Initial load and live event subscription
  useEffect(() => {
    void loadSettings();
    let ignore = false;

    void (async () => {
      try {
        const list = await ListTasks();
        if (ignore) return;
        const valid = (list || []).filter((t): t is taskModels.Task => t !== null);

        // Active tasks: all non-completed tasks
        const active = valid.filter((t) => t.status !== taskModels.Status.StatusCompleted);
        updateActiveTasks(() => sortActiveTasks(active));

        // Completed tasks: only if explicitly focused on startup via URL param
        const initialFocus = new URLSearchParams(window.location.search).get('focus');
        let hasFocused = false;
        if (initialFocus) {
          const focused = valid.find(
            (t) => t.id === initialFocus && t.status === taskModels.Status.StatusCompleted,
          );
          if (focused) {
            hasFocused = true;
            updateCompletedTasks(() => [focused]);
          }
        }

        // If on initial open there are no active tasks and no focused task, close window
        if (active.length === 0 && !hasFocused) {
          void HideProgressWindow();
        }
      } catch (err) {
        console.error('Failed to fetch tasks in progress window:', err);
      }
    })();
    // Listen for live task updates
    const unlistenTask = Events.On(Event.TaskUpdated, (ev: unknown) => {
      const updated = unwrapEventData<taskModels.Task>(ev);
      if (!updated || !updated.id) return;
      if (updated.status === taskModels.Status.StatusCompleted) {
        // 这份完成信息留不留由这次任务自己说了算：HTTP 直连接口可以按次覆盖，
        // 没覆盖的项才回落到配置中心。
        const keepCompletedInfo =
          updated.progressDisplay?.keepCompletedInfo ?? globalKeepCompletedInfoRef.current;
        // Transition from active to completed
        const nextActive = updateActiveTasks((prev) => prev.filter((t) => t.id !== updated.id));
        const nextCompleted = keepCompletedInfo
          ? updateCompletedTasks((prev) => [updated, ...prev.filter((t) => t.id !== updated.id)])
          : completedTasksRef.current;

        // If keepCompletedInfo is disabled and no in-progress downloads remain, auto-close window
        if (
          !keepCompletedInfo &&
          nextCompleted.length === 0 &&
          !nextActive.some(isInProgressTask)
        ) {
          clearPendingAutoClose();
          autoCloseTimerRef.current = window.setTimeout(() => {
            autoCloseTimerRef.current = null;
            if (
              completedTasksRef.current.length === 0 &&
              !activeTasksRef.current.some(isInProgressTask)
            ) {
              void HideProgressWindow();
            }
          }, 350);
        }
      } else {
        if (isInProgressTask(updated)) {
          clearPendingAutoClose();
        }
        // Active status update: remove from completedTasks only if present, avoiding spurious re-renders
        updateCompletedTasks((prev) =>
          prev.some((t) => t.id === updated.id) ? prev.filter((t) => t.id !== updated.id) : prev,
        );
        updateActiveTasks((prev) => {
          const idx = prev.findIndex((t) => t.id === updated.id);
          let next: taskModels.Task[];
          if (idx !== -1) {
            next = [...prev];
            next[idx] = updated;
          } else {
            next = [updated, ...prev];
          }
          return sortActiveTasks(next);
        });
      }
    });

    // Append task on focus without re-fetching or replacing existing items
    const handleAppendTask = (id: string) => {
      setFocusedTaskId(id);
      void (async () => {
        try {
          const list = await ListTasks();
          if (ignore) return;
          const target = (list || []).find((t) => t?.id === id);
          if (!target) return;

          if (target.status === taskModels.Status.StatusCompleted) {
            // Manual view of completed task: append to completedTasks AND remove from activeTasks
            updateActiveTasks((prev) =>
              prev.some((t) => t.id === id) ? prev.filter((t) => t.id !== id) : prev,
            );
            updateCompletedTasks((prev) => {
              if (prev.some((t) => t.id === id)) {
                return prev;
              }
              return [target, ...prev];
            });
          } else {
            if (isInProgressTask(target)) {
              clearPendingAutoClose();
            }
            // Active task: append to activeTasks AND remove from completedTasks
            updateCompletedTasks((prev) =>
              prev.some((t) => t.id === id) ? prev.filter((t) => t.id !== id) : prev,
            );
            updateActiveTasks((prev) => {
              if (prev.some((t) => t.id === id)) {
                return prev;
              }
              return sortActiveTasks([target, ...prev]);
            });
          }
        } catch (err) {
          console.error('Failed to append focused task:', err);
        }
      })();
    };

    const unlistenFocus = Events.On(Event.ProgressFocusCompleted, (ev: unknown) => {
      const id = unwrapEventData<string>(ev);
      if (id) {
        handleAppendTask(id);
      }
    });

    const unlistenFocusTask = Events.On(Event.ProgressFocusTask, (ev: unknown) => {
      const id = unwrapEventData<string>(ev);
      if (id) {
        handleAppendTask(id);
      }
    });

    // Clear manually viewed tasks on window close or new download initiation
    const unlistenClear = Events.On(Event.ProgressClearViewed, () => {
      updateCompletedTasks(() => []);
    });

    // Listen for task deletion to keep progress window clean
    const unlistenDeleted = Events.On(Event.TaskDeleted, (ev: unknown) => {
      const deletedId = unwrapEventData<string>(ev);
      if (!deletedId) return;
      updateActiveTasks((prev) => prev.filter((t) => t.id !== deletedId));
      updateCompletedTasks((prev) => prev.filter((t) => t.id !== deletedId));
    });

    return () => {
      ignore = true;
      clearPendingAutoClose();
      unlistenTask();
      unlistenFocus();
      unlistenFocusTask();
      unlistenClear();
      unlistenDeleted();
    };
  }, [loadSettings, updateActiveTasks, updateCompletedTasks, clearPendingAutoClose]);

  const removeCompletedAndMaybeHide = (id: string) => {
    const nextCompleted = updateCompletedTasks((prev) => prev.filter((item) => item.id !== id));
    if (nextCompleted.length === 0 && !activeTasksRef.current.some(isInProgressTask)) {
      void HideProgressWindow();
    }
  };

  const handleOpenFile = async (t: taskModels.Task) => {
    const fullPath = `${t.directory}/${t.filename}`.replace(/\\/g, '/');
    try {
      await OpenFile(fullPath);
      if (autoRemoveCompletedOnOpen) {
        removeCompletedAndMaybeHide(t.id);
      }
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : String(err);
      showToast(msg || '文件不存在或已被移动/删除', 'error', '无法打开文件');
    }
  };

  const handleOpenFolder = async (t: taskModels.Task) => {
    try {
      await OpenFolder(t.directory);
      if (autoRemoveCompletedOnOpen) {
        removeCompletedAndMaybeHide(t.id);
      }
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : String(err);
      showToast(msg || '文件夹不存在或无法访问', 'error', '无法打开文件夹');
    }
  };

  const handleDismissCompleted = (id: string) => {
    removeCompletedAndMaybeHide(id);
  };

  const handleClearAllCompleted = () => {
    updateCompletedTasks(() => []);
    if (!activeTasksRef.current.some(isInProgressTask)) {
      void HideProgressWindow();
    }
  };
  const handlePause = async (id: string) => {
    try {
      await PauseTask(id);
    } catch (err) {
      console.error('Failed to pause task:', err);
    }
  };

  const handleResume = async (id: string) => {
    try {
      await ResumeTask(id);
    } catch (err) {
      console.error('Failed to resume task:', err);
    }
  };

  const handleRetry = async (t: taskModels.Task) => {
    try {
      if (isProcessingFailure(t)) {
        await RetryProcessingTask(t.id);
      } else {
        await RetryTask(t.id);
      }
    } catch (err) {
      console.error('Failed to retry task:', err);
    }
  };

  const handleSeal = async (t: taskModels.Task) => {
    try {
      await SealBundleTask(t.id);
    } catch (err) {
      console.error('Failed to seal zip bundle:', err);
    }
  };

  const performDeleteTask = async (targetId: string, deleteDiskFile: boolean) => {
    try {
      await DeleteTask(targetId, deleteDiskFile);
      updateActiveTasks((prev) => prev.filter((t) => t.id !== targetId));
      updateCompletedTasks((prev) => prev.filter((t) => t.id !== targetId));
      showToast('任务已删除', 'success');
    } catch (err) {
      console.error('Failed to delete task in progress window:', err);
      showToast('删除任务失败', 'error');
    }
  };

  const handleDeleteTask = (t: taskModels.Task) => {
    if (t.status === taskModels.Status.StatusError) {
      // 下载异常的点击直接删掉
      void performDeleteTask(t.id, true);
      return;
    }
    // 正在运行中的或者是下载完成的提示二次弹窗，和主页的删除任务类似
    setDeletingTask(t);
  };

  const handleConfirmDelete = async (deleteDiskFile: boolean) => {
    if (!deletingTask) return;
    const target = deletingTask;
    setDeletingTask(null);
    await performDeleteTask(target.id, deleteDiskFile);
  };

  const sortedActive = useMemo(() => {
    if (completedTasks.length === 0) {
      return activeTasks;
    }
    const completedIds = new Set(completedTasks.map((c) => c.id));
    return activeTasks.filter(
      (t) => t.status !== taskModels.Status.StatusCompleted && !completedIds.has(t.id),
    );
  }, [activeTasks, completedTasks]);
  return (
    <div
      className="flex h-screen w-full flex-col overflow-hidden rounded-lg border border-[var(--border-subtle)] bg-[var(--bg-base)] font-sans text-[var(--text-primary)] shadow-2xl select-none [&::-webkit-scrollbar]:hidden"
      style={{ scrollbarWidth: 'none', msOverflowStyle: 'none' }}
    >
      {/* Frameless Draggable Header */}
      <header
        className="relative flex h-8 shrink-0 cursor-default items-center justify-between border-b border-[var(--border-subtle)] bg-[var(--bg-surface)] px-3 select-none"
        style={{ ['--wails-draggable' as string]: 'drag' }}
      >
        <div className="pointer-events-none flex items-center gap-1.5">
          <DownloadCloud className="h-3.5 w-3.5 text-[var(--accent)]" />
          <span className="text-[11px] font-semibold tracking-wide text-[var(--text-primary)]">
            下载进度
          </span>
          <span className="py-0.2 ml-1 rounded-full bg-[var(--bg-subtle)] px-1.5 text-[10px] font-medium text-[var(--text-muted)]">
            {sortedActive.length} 进行中
            {completedTasks.length > 0 && ` · ${completedTasks.length} 已完成`}
          </span>
        </div>

        <div
          className="flex items-center gap-1"
          style={{ ['--wails-draggable' as string]: 'no-drag' }}
        >
          <button
            type="button"
            onClick={() => void handleToggleAlwaysOnTop()}
            title={alwaysOnTop ? '取消置顶' : '窗口置顶'}
            aria-label={alwaysOnTop ? '取消置顶' : '窗口置顶'}
            className={`flex h-5 w-5 items-center justify-center rounded transition-colors ${
              alwaysOnTop
                ? 'bg-[var(--accent-muted)] text-[var(--accent)]'
                : 'text-[var(--text-muted)] hover:bg-[var(--bg-subtle)] hover:text-[var(--text-primary)]'
            }`}
          >
            <Pin className={`h-3 w-3 ${alwaysOnTop ? 'fill-current' : ''}`} />
          </button>
          <button
            type="button"
            onClick={() => void MinimiseProgressWindow()}
            title="最小化"
            className="flex h-5 w-5 items-center justify-center rounded text-[var(--text-muted)] transition-colors hover:bg-[var(--bg-subtle)] hover:text-[var(--text-primary)]"
          >
            <Minus className="h-3 w-3" />
          </button>
          <button
            type="button"
            onClick={() => {
              updateCompletedTasks(() => []);
              void HideProgressWindow();
            }}
            title="关闭窗口 (后台继续下载)"
            className="flex h-5 w-5 items-center justify-center rounded text-[var(--text-muted)] transition-colors hover:bg-red-500/20 hover:text-red-400"
          >
            <X className="h-3 w-3" />
          </button>
        </div>
      </header>

      {/* Main Scrollable Area with contentRef wrapper for natural height observation */}
      <main className="flex-1 overflow-y-auto p-3">
        <div ref={contentRef} className="space-y-3">
          {/* Pinned Completed Area at Top */}
          {completedTasks.length > 0 && (
            <div className="space-y-2">
              <div className="flex items-center justify-between px-0.5 text-[11px] font-semibold text-emerald-600 dark:text-emerald-400">
                <div className="flex items-center gap-1.5">
                  <CheckCircle2 className="h-3.5 w-3.5" />
                  <span>已完成任务 ({completedTasks.length})</span>
                </div>
                {completedTasks.length > 1 && (
                  <button
                    type="button"
                    onClick={handleClearAllCompleted}
                    className="text-[10px] text-[var(--text-muted)] transition-colors hover:text-[var(--text-primary)]"
                  >
                    全部移除
                  </button>
                )}
              </div>

              <AnimatePresence mode="popLayout">
                {completedTasks.map((t) => {
                  const isFocused = focusedTaskId === t.id;
                  // 完成时的真实大小：任务可能全程没拿到总大小（HLS 逐分片探测超时），
                  // 此时显示实际写入的字节数。这里不能用 `||`——未知标记是 -1，它是真值。
                  const sizeBytes = t.totalBytes > 0 ? t.totalBytes : t.downloaded;
                  return (
                    <motion.div
                      key={t.id}
                      layout="position"
                      initial={{ opacity: 0, y: -8 }}
                      animate={{ opacity: 1, y: 0 }}
                      exit={{ opacity: 0, scale: 0.95 }}
                      transition={{
                        layout: { type: 'spring', stiffness: 350, damping: 28 },
                        opacity: { duration: 0.15 },
                      }}
                      className={`relative overflow-hidden rounded-xl border p-2.5 text-xs shadow-xs transition-all ${
                        isFocused
                          ? 'border-emerald-500 bg-emerald-500/15 ring-1 ring-emerald-500'
                          : 'border-emerald-500/30 bg-emerald-500/10'
                      }`}
                    >
                      <div className="flex items-center justify-between gap-3">
                        <div className="min-w-0 flex-1 space-y-0.5">
                          <div
                            className="truncate text-xs font-semibold text-[var(--text-primary)]"
                            title={t.filename}
                          >
                            {t.filename}
                          </div>
                          <div className="flex items-center gap-2 truncate text-[11px] text-[var(--text-secondary)]">
                            <span className="font-mono">
                              {sizeBytes > 0 ? formatBytes(sizeBytes) : '未知大小'}
                            </span>
                            {t.elapsedNano && t.elapsedNano > 0 && (
                              <>
                                <span>•</span>
                                <span className="font-mono text-emerald-600 dark:text-emerald-400">
                                  耗时 {formatTimeHMS(t.elapsedNano / 1e9)}
                                </span>
                              </>
                            )}
                            <span>•</span>
                            <span className="truncate font-mono" title={t.directory}>
                              {t.directory}
                            </span>
                          </div>
                        </div>

                        <div className="flex shrink-0 items-center gap-1.5">
                          <button
                            type="button"
                            onClick={() => void handleOpenFile(t)}
                            className="flex items-center gap-1.5 rounded-lg border border-[var(--border-subtle)] bg-[var(--bg-surface)] px-2.5 py-1 text-xs font-medium text-[var(--text-primary)] shadow-xs transition-colors hover:bg-[var(--bg-surface-hover)]"
                          >
                            <ExternalLink className="h-3 w-3 text-emerald-500" />
                            <span>打开文件</span>
                          </button>
                          <button
                            type="button"
                            onClick={() => void handleOpenFolder(t)}
                            className="flex items-center gap-1.5 rounded-lg border border-[var(--border-subtle)] bg-[var(--bg-surface)] px-2.5 py-1 text-xs font-medium text-[var(--text-primary)] shadow-xs transition-colors hover:bg-[var(--bg-surface-hover)]"
                          >
                            <Folder className="h-3 w-3 text-emerald-500" />
                            <span>打开文件夹</span>
                          </button>
                          <button
                            type="button"
                            onClick={() => handleDeleteTask(t)}
                            title="删除任务"
                            aria-label="删除任务"
                            className="rounded p-1 text-[var(--text-muted)] transition-colors hover:bg-rose-500/15 hover:text-rose-500"
                          >
                            <Trash2 className="h-3.5 w-3.5" />
                          </button>
                          <button
                            type="button"
                            onClick={() => handleDismissCompleted(t.id)}
                            title="从进度窗口移除"
                            className="rounded p-1 text-[var(--text-muted)] transition-colors hover:bg-black/10 hover:text-[var(--text-primary)] dark:hover:bg-white/10"
                          >
                            <X className="h-3.5 w-3.5" />
                          </button>
                        </div>
                      </div>
                      <AnimatePresence>
                        {deletingTask?.id === t.id && (
                          <ProgressTaskDeleteOverlay
                            task={t}
                            defaultDeleteDiskFile={shouldDefaultDeleteDiskFileForTask(t)}
                            onConfirm={(deleteDiskFile) => {
                              void handleConfirmDelete(deleteDiskFile);
                            }}
                            onCancel={() => setDeletingTask(null)}
                          />
                        )}
                      </AnimatePresence>
                    </motion.div>
                  );
                })}
              </AnimatePresence>
            </div>
          )}

          {/* Active Downloading / Queue Tasks */}
          {sortedActive.length > 0 && (
            <div className="space-y-2">
              {completedTasks.length > 0 && (
                <div className="flex items-center gap-1.5 px-0.5 pt-1 text-[11px] font-semibold text-[var(--text-secondary)]">
                  <Layers className="h-3.5 w-3.5 text-[var(--accent)]" />
                  <span>正在下载 / 队列中 ({sortedActive.length})</span>
                </div>
              )}

              <LayoutGroup id="active-tasks-list">
                <AnimatePresence mode="popLayout">
                  {sortedActive.map((t) => {
                    const isCollecting = t.status === taskModels.Status.StatusCollecting;
                    const bundleKnown = t.bundle?.knownBytes ?? 0;
                    const isUnknownSize = t.totalBytes <= 0;
                    const percent =
                      t.totalBytes > 0
                        ? Math.min(100, Math.round((t.downloaded / t.totalBytes) * 100))
                        : calculateUnknownSizeProgress(t.downloaded);
                    const isProcessingError = isProcessingFailure(t);
                    const isFocused = focusedTaskId === t.id;

                    return (
                      <motion.div
                        key={t.id}
                        layout
                        initial={{ opacity: 0, y: 10, scale: 0.98 }}
                        animate={{ opacity: 1, y: 0, scale: 1 }}
                        exit={{ opacity: 0, scale: 0.95 }}
                        transition={{
                          layout: { type: 'spring', stiffness: 260, damping: 26 },
                          opacity: { duration: 0.2 },
                        }}
                        className={`relative overflow-hidden rounded-xl border border-[var(--border-subtle)] bg-[var(--bg-surface)] p-2.5 shadow-xs transition-colors hover:border-[var(--border-hover)] ${
                          isFocused ? 'ring-1 ring-[var(--accent)]' : ''
                        }`}
                      >
                        {/* Top Row: Filename + Status Badge + Actions */}
                        <div className="flex items-center justify-between gap-2">
                          {/* min-w-0 让这一列可以收缩：长文件名在这里截断省略，
                              而不是把行撑爆、把状态徽章挤到逐字换行。 */}
                          <div className="flex min-w-0 flex-1 items-center gap-2">
                            <span
                              className="min-w-0 flex-1 truncate text-xs font-semibold text-[var(--text-primary)]"
                              title={t.filename}
                            >
                              {t.filename}
                            </span>
                            {/* Status Badge */}
                            {t.status === taskModels.Status.StatusCollecting && (
                              <span className="py-0.2 inline-flex shrink-0 items-center gap-1 rounded-full border border-sky-500/30 bg-sky-500/15 px-1.5 text-[9px] font-medium text-sky-400">
                                <Loader2 className="h-2 w-2 animate-spin" />
                                收集中
                              </span>
                            )}
                            {t.status === taskModels.Status.StatusDownloading && (
                              <span className="py-0.2 inline-flex shrink-0 items-center gap-1 rounded-full border border-[var(--border-focus)] bg-[var(--accent-muted)] px-1.5 text-[9px] font-medium text-[var(--accent)]">
                                <span className="h-1 w-1 animate-pulse rounded-full bg-[var(--accent)]" />
                                下载中
                              </span>
                            )}
                            {t.status === taskModels.Status.StatusProcessing && (
                              <span className="py-0.2 inline-flex shrink-0 items-center gap-1 rounded-full border border-cyan-500/30 bg-cyan-500/15 px-1.5 text-[9px] font-medium text-cyan-400">
                                <Loader2 className="h-2 w-2 animate-spin" />
                                {t.bundle ? '打包中' : '处理中'}
                              </span>
                            )}
                            {t.status === taskModels.Status.StatusQueued && (
                              <span className="py-0.2 inline-flex shrink-0 items-center gap-1 rounded-full border border-amber-500/30 bg-amber-500/15 px-1.5 text-[9px] font-medium text-amber-400">
                                <Clock className="h-2 w-2" />
                                排队中
                              </span>
                            )}
                            {t.status === taskModels.Status.StatusPaused && (
                              <span className="py-0.2 inline-flex shrink-0 items-center gap-1 rounded-full border border-[var(--border-subtle)] bg-[var(--bg-subtle)] px-1.5 text-[9px] font-medium text-[var(--text-muted)]">
                                <Pause className="h-2 w-2" />
                                已暂停
                              </span>
                            )}
                            {t.status === taskModels.Status.StatusError && (
                              <span className="py-0.2 inline-flex shrink-0 items-center gap-1 rounded-full border border-rose-500/30 bg-rose-500/15 px-1.5 text-[9px] font-medium text-rose-400">
                                <AlertCircle className="h-2 w-2" />
                                {isProcessingError
                                  ? t.bundle
                                    ? '打包失败'
                                    : '处理失败'
                                  : '下载失败'}
                              </span>
                            )}
                          </div>

                          {/* Control Buttons */}
                          <div className="flex shrink-0 items-center gap-1">
                            {t.status === taskModels.Status.StatusCollecting && (
                              <button
                                type="button"
                                onClick={() => void handleSeal(t)}
                                className="flex items-center gap-1 rounded-md px-1.5 py-0.5 text-[10px] font-medium text-sky-400 transition-colors hover:bg-sky-500/10 hover:text-sky-300"
                                title="立即打包并开始下载"
                              >
                                <Package className="h-3 w-3" />
                                <span>立即打包</span>
                              </button>
                            )}
                            {t.status === taskModels.Status.StatusDownloading && (
                              <button
                                type="button"
                                onClick={() => void handlePause(t.id)}
                                className="rounded-md p-1 text-[var(--text-muted)] transition-colors hover:bg-amber-500/10 hover:text-amber-500"
                                title="暂停下载"
                              >
                                <Pause className="h-3.5 w-3.5" />
                              </button>
                            )}
                            {(t.status === taskModels.Status.StatusPaused ||
                              t.status === taskModels.Status.StatusQueued) && (
                              <button
                                type="button"
                                onClick={() => void handleResume(t.id)}
                                className="rounded-md p-1 text-[var(--text-muted)] transition-colors hover:bg-[var(--accent-muted)] hover:text-[var(--accent)]"
                                title="继续下载"
                              >
                                <Play className="h-3.5 w-3.5" />
                              </button>
                            )}
                            {t.status === taskModels.Status.StatusError && (
                              <button
                                type="button"
                                onClick={() => void handleRetry(t)}
                                className="flex items-center gap-1 rounded-md px-1.5 py-0.5 text-[10px] font-medium text-sky-400 transition-colors hover:bg-sky-500/10 hover:text-sky-300"
                                title={
                                  isProcessingError
                                    ? t.bundle
                                      ? '仅重试打包'
                                      : '仅重试媒体处理'
                                    : '重试下载'
                                }
                              >
                                <RotateCcw className="h-3 w-3" />
                                <span>
                                  {isProcessingError
                                    ? t.bundle
                                      ? '重试打包'
                                      : '重试处理'
                                    : '重试'}
                                </span>
                              </button>
                            )}
                            <button
                              type="button"
                              onClick={() => handleDeleteTask(t)}
                              className="rounded-md p-1 text-[var(--text-muted)] transition-colors hover:bg-rose-500/15 hover:text-rose-500"
                              title="删除任务"
                              aria-label="删除任务"
                            >
                              <Trash2 className="h-3.5 w-3.5" />
                            </button>
                          </div>
                        </div>

                        {/* Seamless Multi-Chunk Progress Bar with In-place Split Dividers */}
                        <div className="mt-1.5 space-y-1">
                          <div className="relative h-1.5 w-full overflow-hidden rounded-full bg-[var(--bg-subtle)] p-[0.5px]">
                            {isCollecting ? (
                              /* 收集阶段没有下载字节：用不确定态表示「正在等待 Agent 登记」，
                                 不伪造一个 0% 或持续增长的百分比。 */
                              <div className="h-full w-full animate-pulse rounded-full bg-[var(--accent)]/30" />
                            ) : t.segmentProgress && t.segmentProgress.length > 1 ? (
                              /* HLS 分段格子条：一格一分片（长清单按组聚合），按已落盘字节实时填充。
                                 分片之间画出独立的分隔线：每格都可能是部分填充，只靠 flex gap 在
                                 高 DPI 缩放下会糊成一整条，看不出分段结构。 */
                              (() => {
                                const cells = aggregateSegmentCells(t.segmentProgress);
                                const isSegmentError = t.status === taskModels.Status.StatusError;
                                return (
                                  <div className="absolute inset-0 flex items-stretch">
                                    {cells.map((ratio, i) => (
                                      <div
                                        key={i}
                                        className="relative h-full min-w-0 flex-1"
                                        title={`分片 ${i + 1}/${cells.length}${
                                          ratio < 1 && ratio > 0
                                            ? `（${Math.round(ratio * 100)}%）`
                                            : ''
                                        }`}
                                      >
                                        {ratio > 0 && (
                                          <div
                                            className={`absolute inset-y-0 left-0 rounded-[1px] ${
                                              isSegmentError ? 'bg-rose-500' : 'bg-[var(--accent)]'
                                            }`}
                                            style={{ width: `${ratio * 100}%` }}
                                          />
                                        )}
                                        {/* 分片分隔线画在填充之上：无论这格填到多少，边界都在。 */}
                                        {i < cells.length - 1 && (
                                          <div className="pointer-events-none absolute inset-y-0 right-0 z-10 w-[1px] bg-[var(--bg-app)]" />
                                        )}
                                      </div>
                                    ))}
                                  </div>
                                );
                              })()
                            ) : t.chunks && t.chunks.length > 1 ? (
                              (() => {
                                const chunkItems = calculateChunkProgress(t.chunks, t.totalBytes);
                                const dividers = calculateChunkDividers(t.chunks, t.totalBytes);
                                return (
                                  <>
                                    {/* Active / Completed Chunk Fills */}
                                    {chunkItems.map((item) => {
                                      if (item.downloadedPercent <= 0) return null;
                                      return (
                                        <div
                                          key={item.id}
                                          className={`absolute top-0 bottom-0 transition-[width] duration-200 ease-linear ${
                                            t.status === taskModels.Status.StatusError
                                              ? 'bg-rose-500'
                                              : item.completed
                                                ? 'bg-[var(--accent)]'
                                                : 'bg-[var(--accent)]/90'
                                          }`}
                                          style={{
                                            left: `${item.startPercent}%`,
                                            width: `${item.downloadedPercent}%`,
                                          }}
                                          title={`通道 ${item.index + 1}${
                                            item.assisted ? ' (动态协助)' : ''
                                          }: ${formatBytes(item.downloaded)} / ${formatBytes(
                                            item.chunkSize,
                                          )} (${Math.round(
                                            (item.downloaded / item.chunkSize) * 100,
                                          )}%)`}
                                        />
                                      );
                                    })}

                                    {/* In-place Spatial Chunk Dividers */}
                                    {dividers.map((div) => (
                                      <div
                                        key={div.id}
                                        className={`pointer-events-none absolute top-0 bottom-0 z-10 w-[1px] ${
                                          div.assisted
                                            ? 'bg-amber-400/80 shadow-[0_0_2px_rgba(251,191,36,0.8)]'
                                            : 'bg-[var(--bg-surface)]/80'
                                        }`}
                                        style={{ left: `${div.positionPercent}%` }}
                                        title={div.assisted ? '慢块就地协助切分点' : '分块边界'}
                                      />
                                    ))}
                                  </>
                                );
                              })()
                            ) : (
                              <div
                                className={`h-full rounded-full transition-[width] duration-200 ease-linear ${
                                  t.status === taskModels.Status.StatusError
                                    ? 'bg-rose-500'
                                    : t.status === taskModels.Status.StatusPaused
                                      ? 'bg-[var(--text-muted)]/70'
                                      : 'bg-[var(--accent)]'
                                }`}
                                style={{ width: `${percent}%` }}
                              />
                            )}
                          </div>

                          {/* Detail Metrics Row */}
                          <div className="flex items-center justify-between font-mono text-[10px] text-[var(--text-muted)]">
                            <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5">
                              {isCollecting ? (
                                <>
                                  <span className="font-semibold text-[var(--text-secondary)]">
                                    已收集 {t.bundle?.filesTotal ?? 0} 个文件
                                  </span>
                                  {bundleKnown > 0 && (
                                    <>
                                      <span>•</span>
                                      <span>{formatBytes(bundleKnown)}</span>
                                    </>
                                  )}
                                </>
                              ) : (
                                <>
                                  <span>{formatBytes(t.downloaded)}</span>
                                  <span>/</span>
                                  <span>
                                    {isUnknownSize ? '未知大小' : formatBytes(t.totalBytes)}
                                  </span>
                                </>
                              )}
                              {t.bundle &&
                                (t.status === taskModels.Status.StatusDownloading ||
                                  t.status === taskModels.Status.StatusProcessing ||
                                  t.status === taskModels.Status.StatusPaused) && (
                                  <>
                                    <span>•</span>
                                    <span className="font-semibold text-[var(--text-secondary)]">
                                      文件 {t.bundle.filesDone}/{t.bundle.filesTotal}
                                    </span>
                                  </>
                                )}
                              {/* HLS 分片进度：分片是多路并发抓取的，把计数亮出来，
                                  「正在并发下载」对用户才是可见的，而不是看起来像单线程流。 */}
                              {(t.segmentsTotal ?? 0) > 0 && (
                                <>
                                  <span>•</span>
                                  <span className="font-semibold text-[var(--text-secondary)]">
                                    分片 {t.segmentsDone ?? 0}/{t.segmentsTotal}
                                  </span>
                                </>
                              )}
                              {t.speed > 0 && t.status === taskModels.Status.StatusDownloading && (
                                <>
                                  <span>•</span>
                                  <span className="font-semibold text-[var(--text-secondary)]">
                                    {formatSpeed(t.speed)}
                                  </span>
                                </>
                              )}
                              {/* 下载已用时间 */}
                              {t.elapsedNano && t.elapsedNano > 0 && (
                                <>
                                  <span>•</span>
                                  <span>已用 {formatTimeHMS(t.elapsedNano / 1e9)}</span>
                                </>
                              )}
                              {/* 下载预估剩余时间 (ETA) */}
                              {t.status === taskModels.Status.StatusDownloading &&
                                !isUnknownSize &&
                                t.speed > 0 &&
                                t.totalBytes > t.downloaded && (
                                  <>
                                    <span>•</span>
                                    <span className="text-[var(--accent)]">
                                      剩余 {formatTimeHMS((t.totalBytes - t.downloaded) / t.speed)}
                                    </span>
                                  </>
                                )}
                            </div>
                            <div className="shrink-0">
                              {isCollecting
                                ? '等待确认'
                                : isUnknownSize
                                  ? '未知大小'
                                  : `${percent}%`}
                            </div>
                          </div>

                          {/* Error message if error */}
                          {t.status === taskModels.Status.StatusError && t.errorMsg && (
                            <div className="rounded bg-rose-500/10 px-2 py-1 text-[10px] text-rose-400">
                              {t.errorMsg}
                            </div>
                          )}
                        </div>
                        <AnimatePresence>
                          {deletingTask?.id === t.id && (
                            <ProgressTaskDeleteOverlay
                              task={t}
                              defaultDeleteDiskFile={shouldDefaultDeleteDiskFileForTask(t)}
                              onConfirm={(deleteDiskFile) => {
                                void handleConfirmDelete(deleteDiskFile);
                              }}
                              onCancel={() => setDeletingTask(null)}
                            />
                          )}
                        </AnimatePresence>
                      </motion.div>
                    );
                  })}
                </AnimatePresence>
              </LayoutGroup>
            </div>
          )}

          {/* Empty State: compact ~100px so window height is exactly 160px */}
          {completedTasks.length === 0 && sortedActive.length === 0 && (
            <div className="flex h-[100px] flex-col items-center justify-center space-y-1 text-center text-xs text-[var(--text-muted)]">
              <div className="flex h-8 w-8 items-center justify-center rounded-lg bg-[var(--bg-subtle)] text-[var(--text-muted)]">
                <DownloadCloud className="h-4 w-4" />
              </div>
              <p className="font-medium text-[var(--text-secondary)]">当前没有下载任务</p>
              <p className="text-[10px] text-[var(--text-muted)]">
                新建下载或从主列表继续后将在此实时展示
              </p>
            </div>
          )}
        </div>
      </main>

      <ToastContainer />
    </div>
  );
}
