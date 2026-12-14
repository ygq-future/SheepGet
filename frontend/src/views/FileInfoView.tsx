import { useState, useEffect, useRef, useCallback, useMemo, type SyntheticEvent } from 'react';
import { AnimatePresence, motion } from 'motion/react';
import {
  FolderOpen,
  DownloadCloud,
  AlertCircle,
  Copy,
  RotateCcw,
  Minus,
  X,
  Loader2,
  AlertTriangle,
  CheckCircle2,
  ChevronLeft,
  ChevronRight,
  FileCheck,
  FolderInput,
} from 'lucide-react';
import { Input } from '../components/ui/Input';
import { Button } from '../components/ui/Button';
import { formatBytes, formatDuration } from '../lib/format';
import { isMediaFile } from '../lib/fileIcon';
import {
  GetActiveFileInfo,
  SubmitFileInfo,
  CancelCurrentFileInfo,
  MinimiseFileInfoWindow,
  SetFileInfoWindowHeight,
  SelectDirectory,
  ProbeURL,
  ProbeMediaDuration,
  CheckFileConflict,
  CheckURLFilesExist,
  ShowProgressWindow,
  SwitchFileInfoActive,
  ResolveDestination,
  ResolveCategoryDestination,
  ResolveDuplicateDecision,
  AssignExtensionToCategory,
  SetCategoryDirectory,
  SelectHLSVariant,
} from '../../bindings/sheep-get/app';
import type * as windowModels from '../../bindings/sheep-get/internal/window/models';
import * as duplicateModels from '../../bindings/sheep-get/internal/duplicate/models';
import { Events } from '@wailsio/runtime';
import { unwrapEventData } from '../lib/utils';
import { createResizeReporter } from '../lib/resizeReporter';
import { Event } from '../lib/protocol.generated';
import { useSettingsStore } from '../stores/settings';
import { useFileInfoDraftStore } from '../stores/fileInfoDraft';
import { Select } from '../components/ui/Select';
import { Checkbox } from '../components/ui/Checkbox';
import { extractExtension } from '../lib/category';
import {
  canKeepCategoryPathOf,
  effectiveCategoryIdOf,
  isHLSResource,
  overwriteOptionOf,
  patchFromProbedItem,
  resolveAction,
  reuseFields,
  shouldBlockForDiskConflict,
  type FileInfoDraft,
} from '../lib/fileInfoDraft';

export function FileInfoView() {
  const { loadSettings } = useSettingsStore();
  const [activeItem, setActiveItem] = useState<windowModels.FileInfoItem | null>(null);
  const [slideDirection, setSlideDirection] = useState(0);

  // 表单内容全部来自当前项的草稿：切换项时整体替换，任何一项的输入与提示都不会串到别的项。
  const draft = useFileInfoDraftStore((s) => s.draft);
  const openDraft = useFileInfoDraftStore((s) => s.open);
  const patch = useFileInfoDraftStore((s) => s.patch);
  const discardDraft = useFileInfoDraftStore((s) => s.discard);
  const probing = useFileInfoDraftStore((s) => s.probing);
  const loading = useFileInfoDraftStore((s) => s.loading);
  const setProbing = useFileInfoDraftStore((s) => s.setProbing);
  const setLoading = useFileInfoDraftStore((s) => s.setLoading);

  const {
    url,
    filename,
    directory,
    maxConn,
    duplicateDecision,
    selectedAction,
    fileConflict,
    suggestedFilename,
    overwriteConflict,
    error,
    originalFilename,
    rememberCategory,
    keepCategoryPath,
    canReuseExistingFile,
    existingPath,
  } = draft;

  const [manualProbing, setManualProbing] = useState(false);
  const probeSeqRef = useRef(0);
  const filenameSeqRef = useRef(0);
  const dirSeqRef = useRef(0);
  const categorySeqRef = useRef(0);
  const urlDebounceRef = useRef<number | null>(null);
  const nameConflictTimerRef = useRef<number | null>(null);
  const dirConflictTimerRef = useRef<number | null>(null);
  const containerRef = useRef<HTMLDivElement>(null);
  // 时长是异步读出来的：先转加载动画，读到了就显示，读不到就不再显示——它是附加信息，
  // 不参与任何下载决策，因此绝不阻塞别的操作，也绝不编一个数值出来。
  const [durationSeconds, setDurationSeconds] = useState(0);
  const [durationLoading, setDurationLoading] = useState(false);
  const durationSeqRef = useRef(0);
  // 已经读过时长的那个组合。同一份资源不重复读：界面会多次收到同一条更新事件，
  // 每来一次就发一次范围请求实在没必要。
  const durationKeyRef = useRef('');

  const clearPendingInputTimers = useCallback(() => {
    if (urlDebounceRef.current !== null) {
      window.clearTimeout(urlDebounceRef.current);
      urlDebounceRef.current = null;
    }
    if (nameConflictTimerRef.current !== null) {
      window.clearTimeout(nameConflictTimerRef.current);
      nameConflictTimerRef.current = null;
    }
    if (dirConflictTimerRef.current !== null) {
      window.clearTimeout(dirConflictTimerRef.current);
      dirConflictTimerRef.current = null;
    }
  }, []);

  const invalidateInFlight = useCallback(() => {
    clearPendingInputTimers();
    probeSeqRef.current += 1;
    filenameSeqRef.current += 1;
    dirSeqRef.current += 1;
    categorySeqRef.current += 1;
    setManualProbing(false);
  }, [clearPendingInputTimers]);

  const resetDuration = useCallback(() => {
    durationSeqRef.current += 1;
    durationKeyRef.current = '';
    setDurationLoading(false);
    setDurationSeconds(0);
  }, []);

  const refreshDuration = useCallback(
    async (nextUrl: string, nextFilename: string, size: number) => {
      // 不是音视频就不读：时长只对它们有意义，也没必要为别的类型多发一次请求。
      if (!nextUrl || !isMediaFile(nextFilename)) {
        resetDuration();
        return;
      }
      // 文件大小参与判断：非 faststart 的 mp4 时长在文件尾，只有知道大小时才读得到。
      const key = `${nextUrl}|${nextFilename}|${size}`;
      if (key === durationKeyRef.current) return;
      durationKeyRef.current = key;

      const seq = ++durationSeqRef.current;
      setDurationLoading(true);
      setDurationSeconds(0);
      try {
        const seconds = await ProbeMediaDuration(nextUrl, nextFilename, size);
        if (seq !== durationSeqRef.current) return;
        setDurationSeconds(seconds);
      } catch {
        // 读不出来就按「没有时长」显示，不给用户看一个永远转下去的加载动画。
        if (seq !== durationSeqRef.current) return;
        setDurationSeconds(0);
      } finally {
        if (seq === durationSeqRef.current) {
          setDurationLoading(false);
        }
      }
    },
    [resetDuration],
  );

  // 裁决结果与选中项一起写回：用户已经选过的动作只要仍然可选就保留，否则回落到裁决给出的默认项。
  const applyDecision = useCallback(
    (decision: duplicateModels.Decision, options?: { keepSelection?: boolean }) => {
      patch({
        duplicateDecision: decision,
        selectedAction: resolveAction(
          decision,
          useFileInfoDraftStore.getState().draft.selectedAction,
          options,
        ),
      });
    },
    [patch],
  );

  // 落点变化后向后端重新要一次裁决：给哪些选项、默认哪一项、目标位置是否已有成品文件，
  // 全部由后端依据策略与磁盘事实算出，界面只负责渲染。
  // owner 是发起这次请求时的队列项；等待期间切走了就把结果丢掉，不写进新项。
  const refreshDuplicateDecision = async (
    owner: string | null,
    nextUrl: string,
    nextDir: string,
    nextName: string,
    options?: { keepSelection?: boolean },
    stillCurrent?: () => boolean,
  ): Promise<duplicateModels.Decision> => {
    let next = new duplicateModels.Decision();
    if (nextUrl && nextDir && nextName) {
      next = await ResolveDuplicateDecision(nextUrl, nextDir, nextName);
    }
    if (owner !== useFileInfoDraftStore.getState().activeItemId) {
      return next;
    }
    // 连着改了几次分类/链接时，只让最后一次的结果落到草稿上。
    if (stillCurrent && !stillCurrent()) {
      return next;
    }
    applyDecision(next, options);
    return next;
  };

  const applyProbedItem = useCallback(
    (item: windowModels.FileInfoItem) => {
      setProbing(false);
      setActiveItem((prev) => (prev ? { ...prev, ...item } : item));
      // 真实文件名与文件大小都要等这次探测回来才有（扩展名决定能不能读时长，大小决定
      // 非 faststart 的 mp4 该读哪里），所以时长要在这里补一次。
      void refreshDuration(item.url, item.filename, item.totalBytes);
      const current = useFileInfoDraftStore.getState().draft;
      patch(patchFromProbedItem(item, current));
      if (item.url && (item.filename || current.filename)) {
        void (async () => {
          try {
            const checkName = item.filename || current.filename;
            const checkDir = item.directory || current.directory;
            if (checkDir && checkName) {
              const conf = await CheckURLFilesExist(item.url, checkDir, checkName);
              patch(reuseFields(conf), item.id);
            }
          } catch (err) {
            console.error('Failed to check URL files:', err);
          }
        })();
      }
    },
    [patch, refreshDuration, setProbing],
  );

  const initItem = useCallback(
    (item: windowModels.FileInfoItem) => {
      // 若当前已经在显示同一队列项且探测已完成，而迟到的初始快照仍标着 probing: true，
      // 只按探测完成更新合并，绝不用旧快照把已探明的大小与文件名倒退回转圈状态。
      if (
        useFileInfoDraftStore.getState().activeItemId === item.id &&
        !useFileInfoDraftStore.getState().probing &&
        item.probing
      ) {
        return;
      }
      invalidateInFlight();
      resetDuration();
      setActiveItem((prev) => ({
        ...item,
        queueIndex: item.queueIndex || prev?.queueIndex || 1,
        queueTotal: item.queueTotal || prev?.queueTotal || 1,
      }));
      setProbing(Boolean(item.probing));
      openDraft(item, useSettingsStore.getState().settings);
      void refreshDuration(item.url, item.filename, item.totalBytes);
    },
    [openDraft, invalidateInFlight, resetDuration, refreshDuration, setProbing],
  );

  useEffect(() => {
    void loadSettings();

    // 先注册事件监听，再拉取当前队列项，消除「拉取与监听注册之间探测恰好完成」的盲区。
    // Listen for next item in queue
    const unlistenNext = Events.On(Event.FileInfoNext, (ev: unknown) => {
      const item = unwrapEventData<windowModels.FileInfoItem>(ev);
      if (item) {
        if (useFileInfoDraftStore.getState().activeItemId === item.id && !item.probing) {
          applyProbedItem(item);
        } else {
          initItem(item);
        }
      } else {
        setActiveItem(null);
      }
    });

    // Listen for queue updates
    const unlistenQueue = Events.On(Event.FileInfoQueueUpdated, (ev: unknown) => {
      const status = unwrapEventData<{ index: number; total: number }>(ev);
      if (status) {
        setActiveItem((prev) =>
          prev
            ? {
                ...prev,
                queueIndex: status.index,
                queueTotal: status.total,
              }
            : null,
        );
      }
    });

    // Listen for probed updates on the active item
    const unlistenUpdated = Events.On(Event.FileInfoUpdated, (ev: unknown) => {
      const item = unwrapEventData<windowModels.FileInfoItem>(ev);
      if (!item) return;
      const currentActiveId = useFileInfoDraftStore.getState().activeItemId;
      if (!currentActiveId) {
        // 窗口冷启动时 FileInfoUpdated 可能先于首次 GetActiveFileInfo() 返回到达：
        // 直接用这份已完成探测的项初始化，避免因 activeItemId 尚未填入而丢弃事件。
        initItem(item);
        return;
      }
      if (item.id === currentActiveId) {
        applyProbedItem(item);
      }
    });

    let ignore = false;
    // Fetch initial active request
    void (async () => {
      try {
        const item = await GetActiveFileInfo();
        if (ignore) return;
        if (item) {
          if (useFileInfoDraftStore.getState().activeItemId === item.id && !item.probing) {
            applyProbedItem(item);
          } else {
            initItem(item);
          }
        }
      } catch (err) {
        console.error('Failed to get active file info:', err);
      }
    })();

    return () => {
      ignore = true;
      clearPendingInputTimers();
      unlistenNext();
      unlistenQueue();
      unlistenUpdated();
    };
  }, [loadSettings, initItem, applyProbedItem, clearPendingInputTimers]);

  // 兜底同步：当窗口冷启动创建 WebView2 期间，若后端在前端挂载前就已经广播过 FileInfoUpdated，
  // 或当前项正处于后台探测（activeItem.probing 为 true），定时向后端轮询一次最新状态，
  // 确保一旦后端探测落地，界面立即结束转圈并回填大小与文件名。
  useEffect(() => {
    if (!activeItem?.id || !activeItem.probing) {
      return;
    }
    let cancelled = false;
    const expectedId = activeItem.id;
    const timer = setInterval(() => {
      void (async () => {
        try {
          const latest = await GetActiveFileInfo();
          if (cancelled || !latest) return;
          if (latest.id !== expectedId) {
            initItem(latest);
            return;
          }
          if (!latest.probing) {
            applyProbedItem(latest);
          }
        } catch {
          // ignore transient poll error
        }
      })();
    }, 300);
    return () => {
      cancelled = true;
      clearInterval(timer);
    };
  }, [activeItem?.id, activeItem?.probing, applyProbedItem, initItem]);

  // Handle URL probe when URL is changed manually
  // 手动改链接后的探测。每一步 await 之后都要重新确认请求还有效，否则上一项的结果会写进下一项。
  const probeManualURL = async (rawUrl: string) => {
    const trimmed = rawUrl.trim();
    if (!trimmed) {
      return;
    }
    const seq = ++probeSeqRef.current;
    setManualProbing(true);
    setProbing(true);
    try {
      const result = await ProbeURL(trimmed);
      if (seq !== probeSeqRef.current || !result) return;
      const current = useFileInfoDraftStore.getState().draft;
      const rawName =
        (!current.nameEdited && result.filename
          ? result.filename
          : current.filename || result.filename) || '';
      const originalName = result.filename || current.filename;

      // 命中分类只取决于文件名，即使目录被用户手动改过也要更新；目录只在用户没改过时跟随。
      let effectiveDir = current.directory;
      let autoCategoryId = current.autoCategoryId;
      let destinationPatch: Partial<FileInfoDraft> = {};
      if (rawName) {
        try {
          const dest = await ResolveDestination(rawName);
          if (seq !== probeSeqRef.current) return;
          autoCategoryId = dest.categoryId || 'builtin-file';
          if (!current.categoryEdited && dest.directory) {
            destinationPatch = { categoryDefaultDir: dest.directory };
          }
          if (!current.dirEdited && dest.directory) {
            effectiveDir = dest.directory;
            if (dest.directory !== current.directory) {
              destinationPatch = { ...destinationPatch, directory: dest.directory };
            }
          }
        } catch {
          // fallback to currentDir
        }
      }

      let suggestedName = '';
      let conflictPatch: Partial<FileInfoDraft> = {};
      if (effectiveDir && rawName) {
        if (result.duplicateTask) {
          const conf = await CheckURLFilesExist(trimmed, effectiveDir, rawName);
          if (seq !== probeSeqRef.current) return;
          conflictPatch = reuseFields(conf);
          suggestedName = conf.suggestedFilename;
        } else {
          const conf = await CheckFileConflict(effectiveDir, rawName);
          if (seq !== probeSeqRef.current) return;
          conflictPatch = { fileConflict: conf.exists };
          suggestedName = conf.suggestedFilename;
        }
      }

      // 链接换了就要重新裁决：选项与默认动作取决于这个链接和最终落点。
      const decision =
        effectiveDir && rawName
          ? await ResolveDuplicateDecision(trimmed, effectiveDir, rawName)
          : new duplicateModels.Decision();
      if (seq !== probeSeqRef.current) return;

      // 默认动作是「序号副本」时预置后端算出的建议名称，这正是该动作的含义。
      const chosenName =
        decision.default === duplicateModels.Action.ActionCopy && suggestedName
          ? suggestedName
          : rawName;
      patch({
        ...destinationPatch,
        autoCategoryId,
        ...conflictPatch,
        ...(effectiveDir && rawName ? { suggestedFilename: suggestedName } : {}),
        filename: chosenName,
        originalFilename: originalName,
        duplicateDecision: decision,
        selectedAction: resolveAction(decision, current.selectedAction),
        error: null,
      });
      setActiveItem((prev) => {
        if (!prev) return null;
        // 手输链接换了，之前选定的清晰度与这个链接已经无关；多清晰度的清单把选项带出来，
        // 由界面先让用户选定再放开提交。选项与展示名由后端算好（ProbeResult.hls.options），
        // 界面不自行推导。
        const hlsOptions = result.hls?.options ?? [];
        return {
          ...prev,
          url: trimmed,
          filename: chosenName,
          totalBytes: result.totalBytes,
          resumable: result.resumable,
          duplicateTask: result.duplicateTask || null,
          variants: hlsOptions.length > 0 ? hlsOptions : undefined,
          qualityLabel: hlsOptions.length > 0 ? hlsOptions[0].label : undefined,
          mediaDuration: result.hls?.media?.duration ?? 0,
        };
      });
      // 手输多清晰度 HLS 时，默认定在首选最高清晰度并固定，进入对话框后不再重复选择。
      const hlsOptions = result.hls?.options ?? [];
      if (hlsOptions.length > 0) {
        const owner = useFileInfoDraftStore.getState().activeItemId;
        if (owner) {
          void SelectHLSVariant(owner, trimmed, hlsOptions[0].uri);
        }
      }
      // 手输链接没有登记时那次探测，这里拿到的就是它的真名与大小，时长按它们读。
      void refreshDuration(trimmed, chosenName, result.totalBytes);
    } catch (err: unknown) {
      if (seq !== probeSeqRef.current) return;
      const msg = err instanceof Error ? err.message : String(err);
      patch({ error: `资源探测失败: ${msg}` });
    } finally {
      if (seq === probeSeqRef.current) {
        setManualProbing(false);
        setProbing(false);
      }
    }
  };

  const currentSettings = useSettingsStore((s) => s.settings);
  const effectiveCategoryId = effectiveCategoryIdOf(draft);
  const isProbing = probing || Boolean(activeItem?.probing);
  const overwriteOption = overwriteOptionOf(duplicateDecision);
  const isOverwriteSelected = overwriteOption !== undefined && selectedAction === overwriteOption;
  const destinationOccupied =
    duplicateDecision.case === duplicateModels.Case.CaseDestinationOccupied;
  const isManualProbing = manualProbing;
  const hasUnselectedVariants = Boolean(
    activeItem?.variants && activeItem.variants.length > 1 && !activeItem?.qualityLabel,
  );
  const cannotSubmit = loading || isManualProbing || hasUnselectedVariants;

  const hlsDuration = activeItem?.mediaDuration ?? 0;
  const showQuality = isHLSResource(activeItem, draft.url);
  const categoryOptions = useMemo(() => {
    const opts: { value: string; label: string }[] = [];
    for (const c of currentSettings?.download?.customCategories || []) {
      opts.push({ value: c.id, label: `${c.name} (自定义)` });
    }
    for (const c of currentSettings?.download?.builtinCategories || []) {
      opts.push({ value: c.id, label: c.name });
    }
    return opts;
  }, [currentSettings?.download?.customCategories, currentSettings?.download?.builtinCategories]);

  const handleCategoryDropdownChange = (catId: string) => {
    const owner = useFileInfoDraftStore.getState().activeItemId;
    const current = useFileInfoDraftStore.getState().draft;
    const seq = ++categorySeqRef.current;
    void (async () => {
      try {
        // 分类目录的相对子目录由后端拼装；界面只回传分类 id，不再自己 join。
        const target = await ResolveCategoryDestination(catId, current.filename);
        // 连着换了几次分类时，只让最后一次结果落地。
        if (seq !== categorySeqRef.current) return;
        patch(
          {
            selectedCategoryId: catId,
            categoryEdited: true,
            dirEdited: true,
            directory: target.directory,
            categoryDefaultDir: target.directory,
          },
          owner,
        );
        const latest = useFileInfoDraftStore.getState().draft;
        if (!latest.filename) return;
        const conf = await CheckFileConflict(target.directory, latest.filename);
        if (seq !== categorySeqRef.current) return;
        patch({ fileConflict: conf.exists, suggestedFilename: conf.suggestedFilename }, owner);
        await refreshDuplicateDecision(
          owner,
          latest.url,
          target.directory,
          latest.filename,
          { keepSelection: true },
          () => seq === categorySeqRef.current,
        );
      } catch (err) {
        console.error('Failed to resolve category destination:', err);
      }
    })();
  };

  const canKeepCategoryPath = canKeepCategoryPathOf(draft);

  const handleSelectDir = async () => {
    try {
      const owner = useFileInfoDraftStore.getState().activeItemId;
      const selected = await SelectDirectory(directory);
      if (!selected) return;
      if (owner !== useFileInfoDraftStore.getState().activeItemId) return;

      const seq = ++dirSeqRef.current;
      patch({ directory: selected, dirEdited: true }, owner);
      const latest = useFileInfoDraftStore.getState().draft;
      if (latest.filename) {
        if (activeItem?.duplicateTask) {
          const conf = await CheckURLFilesExist(latest.url, selected, latest.filename);
          if (seq !== dirSeqRef.current) return;
          patch({ ...reuseFields(conf), suggestedFilename: conf.suggestedFilename }, owner);
        } else {
          const conf = await CheckFileConflict(selected, latest.filename);
          if (seq !== dirSeqRef.current) return;
          patch({ fileConflict: conf.exists, suggestedFilename: conf.suggestedFilename }, owner);
        }
        await refreshDuplicateDecision(
          owner,
          latest.url,
          selected,
          latest.filename,
          { keepSelection: true },
          () => seq === dirSeqRef.current,
        );
      }
    } catch (err) {
      console.error('Failed to select directory:', err);
    }
  };

  const handleConfirm = useCallback(
    async (actionOverride?: duplicateModels.Action, e?: SyntheticEvent) => {
      if (e) e.preventDefault();
      if (cannotSubmit) return;
      // 提交以草稿的最新值为准，不依赖渲染时捕获的那一份。
      const current = useFileInfoDraftStore.getState().draft;
      const {
        url,
        filename,
        directory,
        maxConn,
        preDownload,
        duplicateDecision,
        selectedAction,
        fileConflict,
        overwriteConflict,
        rememberCategory,
        keepCategoryPath,
        existingTaskID,
      } = current;
      const categoryId = effectiveCategoryIdOf(current);

      if (!url.trim()) {
        patch({ error: '请输入下载链接' });
        return;
      }
      if (!filename.trim()) {
        patch({ error: '请输入文件名' });
        return;
      }
      if (!directory.trim()) {
        patch({ error: '请选择保存目录' });
        return;
      }

      // 动作只来自后端给出的选项或裁决的默认项；界面不替用户决定，也不自行兜底。
      const action = actionOverride ?? selectedAction;
      if (duplicateDecision.case === duplicateModels.Case.CaseDestinationOccupied && !action) {
        patch({ error: '已有相同的下载链接和文件，请确认处理方式' });
        return;
      }

      // Disk conflict check: only block if not an explicit overwrite or copy action!
      if (shouldBlockForDiskConflict(fileConflict, overwriteConflict, action)) {
        patch({ error: '目标目录存在同名文件，请确认是否覆盖或使用建议名称' });
        return;
      }

      if (rememberCategory && categoryId) {
        const ext = extractExtension(filename);
        if (ext) {
          try {
            await AssignExtensionToCategory(ext, categoryId);
            await loadSettings();
          } catch (assignErr) {
            console.error('Failed to assign extension to category:', assignErr);
          }
        }
      }

      if (keepCategoryPath && categoryId && canKeepCategoryPathOf(current)) {
        try {
          await SetCategoryDirectory(categoryId, directory.trim());
          await loadSettings();
        } catch (catDirErr) {
          console.error('Failed to set category directory:', catDirErr);
        }
      }
      patch({ error: null });
      // 提交期间禁用按钮：提交会让后端把这一项移出队列并推进到下一项，
      // 连点两次会让第二次带着这一项的落点作用到下一项上。
      setLoading(true);
      const parsedConn = Math.min(32, Math.max(1, Number(maxConn) || 32));

      try {
        await SubmitFileInfo({
          requestId: activeItem?.id || '',
          url: url.trim(),
          filename: filename.trim(),
          directory: directory.trim(),
          categoryId: categoryId || undefined,
          maxConn: parsedConn,
          action,
          preDownload,
          reuseTaskId: action === duplicateModels.Action.ActionReuse ? existingTaskID : undefined,
        });
        if (activeItem?.id) {
          discardDraft(activeItem.id);
        }
        // 用户已经确认下载：这一项到此为止，不再为它读时长（下载完成后由任务自己的
        // 本地文件给出时长，那时才读得准）。
        resetDuration();
      } catch (err: unknown) {
        const msg = err instanceof Error ? err.message : String(err);
        patch({ error: `提交失败: ${msg}` });
      } finally {
        setLoading(false);
      }
    },
    [activeItem, discardDraft, loadSettings, patch, setLoading, resetDuration, cannotSubmit],
  );
  const handleCancel = useCallback(async () => {
    // 先记下这一项的 ID：取消成功后队列会推进到下一项，那时再读就取到别人了。
    const itemId = useFileInfoDraftStore.getState().activeItemId;
    try {
      await CancelCurrentFileInfo();
      if (itemId) {
        discardDraft(itemId);
      }
    } catch (err) {
      // 后端拒绝（例如这一次提交的引擎调用还在路上）：静默吞掉会让用户以为按了没反应，
      // 草稿也一并丢掉。把原因显示出来，草稿留着。
      patch({ error: err instanceof Error ? err.message : String(err) });
    }
  }, [discardDraft, patch]);
  const handleMinimise = () => {
    void MinimiseFileInfoWindow();
  };

  // Keyboard shortcut listener
  useEffect(() => {
    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.preventDefault();
        void handleCancel();
      } else if (e.key === 'Enter' && !e.shiftKey && !e.ctrlKey && !e.metaKey) {
        if ((e.target as HTMLElement)?.tagName === 'TEXTAREA') return;
        if (cannotSubmit) return;
        e.preventDefault();
        void handleConfirm();
      }
    };
    window.addEventListener('keydown', handleKeyDown);
    return () => window.removeEventListener('keydown', handleKeyDown);
  }, [handleConfirm, handleCancel, cannotSubmit]);

  // Resize window dynamically to wrap content perfectly
  useEffect(() => {
    const el = containerRef.current;
    if (!el) return;

    let lastHeight = 0;
    // 高度在动画期间逐帧变化：合并成每 60ms 一次原生窗口 resize，最后一个高度仍会送达。
    const reporter = createResizeReporter((height) => void SetFileInfoWindowHeight(height));
    const observer = new ResizeObserver((entries) => {
      for (const entry of entries) {
        const height = Math.ceil(entry.borderBoxSize?.[0]?.blockSize ?? entry.contentRect.height);
        if (height > 0 && Math.abs(height - lastHeight) >= 2) {
          lastHeight = height;
          reporter.push(height);
        }
      }
    });

    observer.observe(el);
    return () => {
      observer.disconnect();
      reporter.dispose();
    };
  }, []);

  return (
    <div
      ref={containerRef}
      className="flex flex-col overflow-hidden rounded-lg border border-[var(--border-subtle)] bg-[var(--bg-base)] font-sans text-[var(--text-primary)] shadow-2xl select-none [&::-webkit-scrollbar]:hidden"
      style={{ scrollbarWidth: 'none', msOverflowStyle: 'none' }}
    >
      <header
        className="relative flex h-8 shrink-0 cursor-default items-center justify-between border-b border-[var(--border-subtle)] bg-[var(--bg-surface)] px-3 select-none"
        style={{ ['--wails-draggable' as string]: 'drag' }}
      >
        <div className="pointer-events-none flex items-center gap-1.5">
          <DownloadCloud className="h-3.5 w-3.5 text-[var(--accent)]" />
          <span className="text-[11px] font-semibold tracking-wide text-[var(--text-primary)]">
            新建下载
          </span>
        </div>

        {/* Centered Floating Queue Switcher Pill */}
        {activeItem && activeItem.queueTotal > 1 && (
          <div
            className="absolute top-1/2 left-1/2 flex -translate-x-1/2 -translate-y-1/2 items-center gap-1.5 rounded-full border border-[var(--border-subtle)] bg-[var(--bg-subtle)]/90 px-1.5 py-0.5 shadow-xs backdrop-blur-md"
            style={{ ['--wails-draggable' as string]: 'no-drag' }}
          >
            <button
              type="button"
              disabled={activeItem.queueIndex <= 1}
              onClick={() => {
                setSlideDirection(-1);
                void SwitchFileInfoActive(activeItem.queueIndex - 2);
              }}
              className="flex h-5 w-5 cursor-pointer items-center justify-center rounded-full text-[var(--text-muted)] transition-all hover:bg-[var(--bg-surface)] hover:text-[var(--text-primary)] hover:shadow-xs active:scale-95 disabled:pointer-events-none disabled:opacity-20"
              title="上一条待下载任务"
            >
              <ChevronLeft className="h-3.5 w-3.5 stroke-[2.5]" />
            </button>
            <span className="font-mono text-[10px] font-bold tracking-tight text-[var(--accent)] select-none">
              {activeItem.queueIndex} / {activeItem.queueTotal}
            </span>
            <button
              type="button"
              disabled={activeItem.queueIndex >= activeItem.queueTotal}
              onClick={() => {
                setSlideDirection(1);
                void SwitchFileInfoActive(activeItem.queueIndex);
              }}
              className="flex h-5 w-5 cursor-pointer items-center justify-center rounded-full text-[var(--text-muted)] transition-all hover:bg-[var(--bg-surface)] hover:text-[var(--text-primary)] hover:shadow-xs active:scale-95 disabled:pointer-events-none disabled:opacity-20"
              title="下一条待下载任务"
            >
              <ChevronRight className="h-3.5 w-3.5 stroke-[2.5]" />
            </button>
          </div>
        )}
        <div
          className="flex items-center gap-1"
          style={{ ['--wails-draggable' as string]: 'no-drag' }}
        >
          <button
            type="button"
            onClick={handleMinimise}
            title="最小化"
            className="flex h-5 w-5 items-center justify-center rounded text-[var(--text-muted)] transition-colors hover:bg-[var(--bg-subtle)] hover:text-[var(--text-primary)]"
          >
            <Minus className="h-3 w-3" />
          </button>
          <button
            type="button"
            onClick={() => void handleCancel()}
            title="关闭"
            className="flex h-5 w-5 items-center justify-center rounded text-[var(--text-muted)] transition-colors hover:bg-red-500/20 hover:text-red-400"
          >
            <X className="h-3 w-3" />
          </button>
        </div>
      </header>

      {/* Main Content (strictly localized scrollbar suppression and smooth item transition) */}
      <main
        className="flex-1 overflow-x-hidden overflow-y-hidden p-3 [&::-webkit-scrollbar]:hidden"
        style={{ scrollbarWidth: 'none', msOverflowStyle: 'none' }}
      >
        <AnimatePresence mode="popLayout" custom={slideDirection} initial={false}>
          <motion.div
            key={activeItem?.id || 'default'}
            custom={slideDirection}
            initial={{ opacity: 0, x: slideDirection * 24 }}
            animate={{ opacity: 1, x: 0 }}
            exit={{ opacity: 0, x: slideDirection * -24 }}
            transition={{ duration: 0.16, ease: [0.16, 1, 0.3, 1] }}
            className="space-y-2 overflow-hidden"
          >
            <div className="space-y-0.5">
              <label className="text-[11px] font-medium text-[var(--text-secondary)]">
                下载链接
              </label>
              <div className="relative">
                <Input
                  value={url}
                  error={Boolean(error && error === '请输入下载链接')}
                  onChange={(e) => {
                    const nextUrl = e.target.value;
                    patch({ url: nextUrl, error: null });
                    if (urlDebounceRef.current !== null) {
                      window.clearTimeout(urlDebounceRef.current);
                    }
                    urlDebounceRef.current = window.setTimeout(() => {
                      urlDebounceRef.current = null;
                      void probeManualURL(nextUrl);
                    }, 300);
                  }}
                  placeholder="https://..."
                />
                {probing && (
                  <div className="absolute top-2 right-2.5">
                    <Loader2 className="h-3.5 w-3.5 animate-spin text-[var(--accent)]" />
                  </div>
                )}
              </div>
              {error && (
                <p className="mt-0.5 text-[10px] leading-tight text-red-500 dark:text-red-400">
                  {error}
                </p>
              )}
            </div>

            {/* Compact Resource Meta Line */}
            <div className="flex items-center justify-between px-0.5 text-[11px] text-[var(--text-muted)]">
              <span className="flex items-center gap-1.5">
                {/* 已选清晰度：选定后固定显示，不随其他元信息变化；仅在明确属于 HLS/流媒体候选时在探测中展示加载态。 */}
                {showQuality &&
                  (activeItem?.qualityLabel ? (
                    <span>
                      清晰度:{' '}
                      <span className="font-medium text-[var(--text-secondary)]">
                        {activeItem.qualityLabel}
                      </span>
                    </span>
                  ) : isProbing ? (
                    <span className="inline-flex items-center gap-1">
                      <span>清晰度:</span>
                      <Loader2 className="h-3 w-3 animate-spin text-[var(--accent)]" />
                    </span>
                  ) : null)}
                <span>
                  预估大小:{' '}
                  {isProbing ? (
                    <span className="inline-flex items-center gap-1 font-medium text-[var(--text-secondary)]">
                      <Loader2 className="h-3 w-3 animate-spin text-[var(--accent)]" />
                      <span>正在获取大小...</span>
                    </span>
                  ) : (
                    <span className="font-medium text-[var(--text-secondary)]">
                      {activeItem && activeItem.totalBytes > 0
                        ? formatBytes(activeItem.totalBytes)
                        : '未知大小'}
                    </span>
                  )}
                </span>
                {/* HLS 清单声明的时长在下载前就已知，直接展示；否则走异步探测。 */}
                {hlsDuration > 0 ? (
                  <span className="flex items-center gap-1">
                    <span className="text-[var(--border-hover)]">·</span>
                    <span>时长:</span>
                    <span className="font-medium text-[var(--text-secondary)]">
                      {formatDuration(hlsDuration)}
                    </span>
                  </span>
                ) : (
                  (durationLoading || durationSeconds > 0) && (
                    <span className="flex items-center gap-1">
                      <span className="text-[var(--border-hover)]">·</span>
                      <span>时长:</span>
                      {durationLoading ? (
                        <Loader2
                          className="h-3 w-3 animate-spin text-[var(--accent)]"
                          aria-label="正在读取时长"
                        />
                      ) : (
                        <span className="font-medium text-[var(--text-secondary)]">
                          {formatDuration(durationSeconds)}
                        </span>
                      )}
                    </span>
                  )
                )}
              </span>
              <span>
                续传支持:{' '}
                <span
                  className={
                    activeItem?.resumable
                      ? 'font-medium text-emerald-600 dark:text-emerald-400'
                      : 'text-[var(--text-muted)]'
                  }
                >
                  {activeItem?.resumable ? '支持' : '不支持 / 未知'}
                </span>
              </span>
            </div>

            {/* Duplicate Task Alert */}
            {/* Duplicate Task Alert - Linear/Raycast refined segmented banner */}
            {activeItem?.duplicateTask && (
              <div className="space-y-2.5 rounded-xl border border-[var(--border-subtle)] bg-[var(--bg-surface)] p-3 shadow-xs">
                {destinationOccupied ? (
                  <>
                    <div className="flex items-center justify-between gap-2">
                      <div className="flex items-center gap-2">
                        <div className="flex h-5 w-5 shrink-0 items-center justify-center rounded-md bg-amber-500/15 text-amber-600 dark:text-amber-400">
                          <AlertTriangle className="h-3.5 w-3.5" />
                        </div>
                        <span className="text-[11px] font-semibold tracking-tight text-[var(--text-primary)]">
                          已有相同下载链接与同名文件
                        </span>
                      </div>
                      <span className="text-[10px] text-[var(--text-muted)]">请选择处理方式</span>
                    </div>

                    {/* Refined Segmented Control */}
                    <div className="grid grid-cols-3 gap-1 rounded-lg border border-[var(--border-subtle)] bg-[var(--bg-subtle)]/70 p-1 select-none">
                      <button
                        type="button"
                        disabled={isProbing}
                        onClick={() => {
                          patch({ selectedAction: duplicateModels.Action.ActionShowCompleted });
                          if (activeItem.duplicateTask?.id) {
                            void ShowProgressWindow(activeItem.duplicateTask.id);
                          }
                          // Keep window open as requested by user
                        }}
                        className={`flex items-center justify-center gap-1.5 rounded-md py-1.5 text-[11px] font-medium transition-all disabled:cursor-not-allowed disabled:opacity-50 ${
                          selectedAction === duplicateModels.Action.ActionShowCompleted
                            ? 'bg-[var(--bg-surface)] text-[var(--text-primary)] shadow-xs ring-1 ring-black/5 dark:ring-white/10'
                            : 'text-[var(--text-secondary)] hover:text-[var(--text-primary)]'
                        }`}
                      >
                        <CheckCircle2 className="h-3 w-3 shrink-0 text-emerald-500" />
                        <span>查看已完成</span>
                      </button>

                      <button
                        type="button"
                        disabled={isProbing}
                        onClick={() => {
                          patch({
                            selectedAction: overwriteOption,
                            fileConflict: false,
                            error: null,
                            ...(originalFilename ? { filename: originalFilename } : {}),
                          });
                        }}
                        className={`flex items-center justify-center gap-1.5 rounded-md py-1.5 text-[11px] font-medium transition-all disabled:cursor-not-allowed disabled:opacity-50 ${
                          isOverwriteSelected
                            ? 'bg-[var(--bg-surface)] text-[var(--accent)] shadow-xs ring-1 ring-black/5 dark:ring-white/10'
                            : 'text-[var(--text-secondary)] hover:text-[var(--text-primary)]'
                        }`}
                      >
                        <RotateCcw className="h-3 w-3 shrink-0" />
                        <span>继续覆盖</span>
                      </button>

                      <button
                        type="button"
                        disabled={isProbing}
                        onClick={() => {
                          patch({
                            selectedAction: duplicateModels.Action.ActionCopy,
                            fileConflict: false,
                            error: null,
                          });
                          const owner = useFileInfoDraftStore.getState().activeItemId;
                          void (async () => {
                            try {
                              const baseName = originalFilename || activeItem?.filename || filename;
                              if (directory && baseName) {
                                const conf = await CheckURLFilesExist(url, directory, baseName);
                                if (
                                  conf.suggestedFilename &&
                                  useFileInfoDraftStore.getState().draft.selectedAction ===
                                    duplicateModels.Action.ActionCopy
                                ) {
                                  patch(
                                    {
                                      filename: conf.suggestedFilename,
                                      fileConflict: false,
                                    },
                                    owner,
                                  );
                                }
                              }
                            } catch (err) {
                              console.error('Failed to compute numbered copy filename:', err);
                            }
                          })();
                        }}
                        className={`flex items-center justify-center gap-1.5 rounded-md py-1.5 text-[11px] font-medium transition-all disabled:cursor-not-allowed disabled:opacity-50 ${
                          selectedAction === duplicateModels.Action.ActionCopy
                            ? 'bg-[var(--bg-surface)] text-[var(--accent)] shadow-xs ring-1 ring-black/5 dark:ring-white/10'
                            : 'text-[var(--text-secondary)] hover:text-[var(--text-primary)]'
                        }`}
                      >
                        <Copy className="h-3 w-3 shrink-0" />
                        <span>序号副本</span>
                      </button>
                    </div>
                  </>
                ) : (
                  <div className="space-y-2">
                    <div className="flex items-center justify-between gap-2">
                      <div className="flex items-center gap-2 text-amber-600 dark:text-amber-400">
                        <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
                        <span className="text-[11px] font-medium text-[var(--text-secondary)]">
                          {duplicateDecision.case === duplicateModels.Case.CaseHistoryUnfinished
                            ? '此链接上次未下载完成，将继续下载已有进度'
                            : '此前已下载过此链接，当前目录下无同名文件'}
                        </span>
                      </div>
                      <button
                        type="button"
                        onClick={() => {
                          if (activeItem.duplicateTask?.id) {
                            void ShowProgressWindow(activeItem.duplicateTask.id);
                          }
                        }}
                        className="flex items-center gap-1.5 rounded-md border border-[var(--border-subtle)] bg-[var(--bg-subtle)] px-2.5 py-1 text-[11px] font-medium text-[var(--text-primary)] transition-colors hover:bg-[var(--bg-surface-hover)]"
                      >
                        <CheckCircle2 className="h-3 w-3 text-emerald-500" />
                        <span>查看完成记录</span>
                      </button>
                    </div>

                    {canReuseExistingFile && existingPath && (
                      <div className="rounded-lg border border-blue-500/30 bg-blue-500/10 p-2.5 text-[11px] text-blue-900 dark:text-blue-200">
                        <div className="flex items-start gap-2">
                          <FileCheck className="mt-0.5 h-4 w-4 shrink-0 text-blue-600 dark:text-blue-400" />
                          <div className="flex-1 space-y-1">
                            <p className="font-medium text-[var(--text-primary)]">
                              在其他历史目录中发现相同文件
                            </p>
                            <p className="font-mono text-[10px] break-all text-[var(--text-muted)]">
                              {existingPath}
                            </p>
                            <div className="flex items-center gap-2 pt-1">
                              <Button
                                variant="primary"
                                disabled={isProbing}
                                className="h-6 gap-1 px-2 text-[11px]"
                                onClick={() =>
                                  void handleConfirm(duplicateModels.Action.ActionReuse)
                                }
                              >
                                <FolderInput className="h-3 w-3" />
                                <span>复用并移动到当前目录 (免下载)</span>
                              </Button>
                              <span className="text-[10px] text-[var(--text-muted)]">
                                或点击下方“开始下载”重新下载
                              </span>
                            </div>
                          </div>
                        </div>
                      </div>
                    )}
                  </div>
                )}
              </div>
            )}

            {/* File Conflict Alert */}
            {fileConflict && !activeItem?.duplicateTask && !isOverwriteSelected && (
              <div className="space-y-1 rounded-md border border-amber-500/40 bg-amber-500/10 p-2.5 text-[11px] font-medium text-amber-950 dark:text-amber-100">
                <div className="flex items-center gap-1.5 text-amber-900 dark:text-amber-200">
                  <AlertCircle className="h-3.5 w-3.5 shrink-0 text-amber-600 dark:text-amber-400" />
                  <span className="font-semibold text-amber-950 dark:text-amber-100">
                    目标目录存在同名文件: {filename}
                  </span>
                </div>
                <div className="flex flex-wrap gap-1.5 pt-0.5">
                  <Button
                    size="sm"
                    variant="secondary"
                    disabled={isProbing}
                    onClick={() => patch({ overwriteConflict: true })}
                    className={`h-6 px-2 text-[10px] ${
                      overwriteConflict
                        ? 'border-[var(--accent)] bg-[var(--accent-muted)] font-semibold text-[var(--accent)] shadow-xs'
                        : ''
                    }`}
                  >
                    覆盖现有
                  </Button>
                  {suggestedFilename && (
                    <Button
                      size="sm"
                      variant="secondary"
                      disabled={isProbing}
                      onClick={() => {
                        patch({
                          filename: suggestedFilename,
                          fileConflict: false,
                          overwriteConflict: false,
                        });
                      }}
                      className="h-6 px-2 text-[10px]"
                    >
                      使用序号: {suggestedFilename}
                    </Button>
                  )}
                </div>
              </div>
            )}
            {/* Filename & Concurrency (Same row, equal height h-8) */}
            <div className="flex items-end gap-2">
              <div className="flex-1 space-y-0.5">
                <label className="text-[11px] font-medium text-[var(--text-secondary)]">
                  文件名
                </label>
                <Input
                  value={filename}
                  placeholder="请输入文件名"
                  onChange={(e) => {
                    const newName = e.target.value;
                    patch({ filename: newName, nameEdited: true });

                    const seq = ++filenameSeqRef.current;
                    if (newName) {
                      void (async () => {
                        try {
                          const dest = await ResolveDestination(newName);
                          if (seq === filenameSeqRef.current) {
                            // 命中分类跟随文件名变化；目录仅在用户未手动改过时跟随。
                            const latest = useFileInfoDraftStore.getState().draft;
                            patch({ autoCategoryId: dest.categoryId || 'builtin-file' });
                            if (!latest.categoryEdited && dest.directory) {
                              patch({ categoryDefaultDir: dest.directory });
                            }
                            if (!latest.dirEdited && dest.directory) {
                              patch({ directory: dest.directory });
                            }
                          }
                        } catch {
                          // ignore
                        }
                      })();
                    }

                    if (nameConflictTimerRef.current !== null) {
                      window.clearTimeout(nameConflictTimerRef.current);
                      nameConflictTimerRef.current = null;
                    }
                    if (directory) {
                      const owner = useFileInfoDraftStore.getState().activeItemId;
                      nameConflictTimerRef.current = window.setTimeout(() => {
                        nameConflictTimerRef.current = null;
                        void (async () => {
                          try {
                            const latest = useFileInfoDraftStore.getState().draft;
                            const targetDir = latest.directory || directory;
                            const conf = await CheckFileConflict(targetDir, newName);
                            if (seq !== filenameSeqRef.current) return;
                            patch(
                              {
                                fileConflict: conf.exists,
                                suggestedFilename: conf.suggestedFilename,
                              },
                              owner,
                            );
                            await refreshDuplicateDecision(
                              owner,
                              latest.url,
                              targetDir,
                              newName,
                              { keepSelection: true },
                              () => seq === filenameSeqRef.current,
                            );
                          } catch (err) {
                            console.error('Failed to check file conflict:', err);
                          }
                        })();
                      }, 150);
                    }
                  }}
                  // 改名可能改变后缀，也就改变了「能不能读出时长」；每敲一个字都去读一次没必要。
                  onBlur={() => void refreshDuration(url, filename, activeItem?.totalBytes ?? -1)}
                />
              </div>

              <div className="w-20 shrink-0 space-y-0.5">
                <label className="text-[11px] font-medium text-[var(--text-secondary)]">
                  并发数
                </label>
                <Input
                  type="text"
                  inputMode="numeric"
                  value={maxConn}
                  onChange={(e) => {
                    const cleaned = e.target.value.replace(/[^\d]/g, '');
                    if (cleaned === '') {
                      patch({ maxConn: 0 });
                    } else {
                      const val = parseInt(cleaned, 10);
                      patch({ maxConn: Math.min(32, Math.max(1, val)) });
                    }
                  }}
                  onBlur={() => {
                    if (!maxConn || Number(maxConn) < 1) {
                      patch({ maxConn: 1 });
                    }
                  }}
                  className="text-center font-mono"
                />
              </div>
            </div>

            {/* Save Directory with IDM-style Category Select and Remember Checkbox */}
            <div className="space-y-1.5">
              <label className="text-[11px] font-medium text-[var(--text-secondary)]">
                保存目录
              </label>
              <div className="flex items-center gap-1.5">
                <div className="w-28 shrink-0">
                  <Select
                    value={effectiveCategoryId}
                    onChange={(catId) => handleCategoryDropdownChange(String(catId))}
                    options={categoryOptions}
                    className="h-8 py-1.5 text-xs"
                  />
                </div>
                <Input
                  value={directory}
                  onChange={(e) => {
                    const newDir = e.target.value;
                    patch({ directory: newDir, dirEdited: true });
                    const seq = ++dirSeqRef.current;
                    if (dirConflictTimerRef.current !== null) {
                      window.clearTimeout(dirConflictTimerRef.current);
                      dirConflictTimerRef.current = null;
                    }
                    if (filename) {
                      const owner = useFileInfoDraftStore.getState().activeItemId;
                      dirConflictTimerRef.current = window.setTimeout(() => {
                        dirConflictTimerRef.current = null;
                        void (async () => {
                          try {
                            const latest = useFileInfoDraftStore.getState().draft;
                            const conf = await CheckFileConflict(newDir, latest.filename);
                            if (seq !== dirSeqRef.current) return;
                            patch(
                              {
                                fileConflict: conf.exists,
                                suggestedFilename: conf.suggestedFilename,
                              },
                              owner,
                            );
                            await refreshDuplicateDecision(
                              owner,
                              latest.url,
                              newDir,
                              latest.filename,
                              { keepSelection: true },
                              () => seq === dirSeqRef.current,
                            );
                          } catch (err) {
                            console.error('Failed to check directory conflict:', err);
                          }
                        })();
                      }, 150);
                    }
                  }}
                  className="h-8 flex-1 font-mono text-xs"
                />
                <Button
                  size="icon"
                  variant="secondary"
                  onClick={() => void handleSelectDir()}
                  title="浏览选择保存目录"
                >
                  <FolderOpen className="h-4 w-4 text-[var(--text-secondary)]" />
                </Button>
              </div>

              {/* Checkboxes: 保持此类型文件为该分类 & 保持此分类为此路径 */}
              {(() => {
                const currentExt = extractExtension(filename);
                return (
                  <div className="flex flex-wrap items-center gap-4 px-0.5 py-0.5">
                    <div className="flex items-center gap-2">
                      <Checkbox
                        id="remember-category-checkbox"
                        checked={rememberCategory}
                        onCheckedChange={(checked) => patch({ rememberCategory: Boolean(checked) })}
                        disabled={!currentExt}
                      />
                      <label
                        htmlFor="remember-category-checkbox"
                        className={`cursor-pointer text-[11px] select-none ${
                          currentExt
                            ? 'text-[var(--text-secondary)] hover:text-[var(--text-primary)]'
                            : 'cursor-not-allowed text-[var(--text-muted)]'
                        }`}
                      >
                        记住此后缀分类{currentExt ? ` (.${currentExt})` : ''}
                      </label>
                    </div>

                    <div className="flex items-center gap-2">
                      <Checkbox
                        id="keep-category-path-checkbox"
                        checked={keepCategoryPath}
                        onCheckedChange={(checked) => patch({ keepCategoryPath: Boolean(checked) })}
                        disabled={!canKeepCategoryPath}
                      />
                      <label
                        htmlFor="keep-category-path-checkbox"
                        className={`cursor-pointer text-[11px] select-none ${
                          canKeepCategoryPath
                            ? 'text-[var(--text-secondary)] hover:text-[var(--text-primary)]'
                            : 'cursor-not-allowed text-[var(--text-muted)]'
                        }`}
                        title={
                          canKeepCategoryPath
                            ? '下载时将此分类的默认保存路径更新为当前路径'
                            : '仅在选择分类并修改路径后可用'
                        }
                      >
                        更新此分类默认路径
                      </label>
                    </div>
                  </div>
                );
              })()}
            </div>
          </motion.div>
        </AnimatePresence>
      </main>
      {/* Compact Footer */}
      <footer className="flex h-10 shrink-0 items-center justify-between border-t border-[var(--border-subtle)] bg-[var(--bg-surface)] px-3">
        <Button size="sm" variant="ghost" onClick={() => void handleCancel()}>
          取消 (Esc)
        </Button>
        <Button
          size="sm"
          variant="primary"
          disabled={cannotSubmit}
          onClick={() => void handleConfirm()}
        >
          {loading ? (
            <>
              <Loader2 className="h-3 w-3 animate-spin" />
              <span>提交中...</span>
            </>
          ) : isManualProbing ? (
            <>
              <Loader2 className="h-3 w-3 animate-spin" />
              <span>正在探测...</span>
            </>
          ) : (
            <span>开始下载 (Enter)</span>
          )}
        </Button>
      </footer>
    </div>
  );
}
