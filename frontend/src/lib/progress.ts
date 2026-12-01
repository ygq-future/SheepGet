import * as taskModels from '../../bindings/sheep-get/internal/task/models';

export interface ChunkProgressItem {
  id: string;
  index: number;
  start: number;
  end: number;
  chunkSize: number;
  startPercent: number;
  widthPercent: number;
  downloadedPercent: number;
  downloaded: number;
  completed: boolean;
  assisted: boolean;
}

export interface ChunkDivider {
  id: string;
  positionPercent: number;
  assisted: boolean;
  targetChunkIndex: number;
}

/**
 * Calculates progress items for each individual chunk with stable keys and physical positions,
 * ensuring zero layout jumps or misattributed animations when chunks progress or merge.
 */
export function calculateChunkProgress(
  chunks: taskModels.Chunk[] | undefined,
  totalBytes: number,
): ChunkProgressItem[] {
  if (!chunks || chunks.length === 0 || totalBytes <= 0) {
    return [];
  }

  return chunks.map((chunk) => {
    const chunkSize = Math.max(1, chunk.end - chunk.start + 1);
    const startPercent = Math.max(0, Math.min(100, (chunk.start / totalBytes) * 100));
    const widthPercent = Math.max(0, Math.min(100 - startPercent, (chunkSize / totalBytes) * 100));
    const validDownloaded = chunk.completed
      ? chunkSize
      : Math.min(chunkSize, Math.max(0, chunk.downloaded));
    const downloadedPercent = Math.max(
      0,
      Math.min(widthPercent, (validDownloaded / totalBytes) * 100),
    );

    return {
      id: `chunk-${chunk.index}`,
      index: chunk.index,
      start: chunk.start,
      end: chunk.end,
      chunkSize,
      startPercent,
      widthPercent,
      downloadedPercent,
      downloaded: validDownloaded,
      completed: chunk.completed,
      assisted: !!chunk.assisted,
    };
  });
}

/**
 * Calculates physical chunk boundary dividers in spatial ascending order,
 * clearly marking split points including dynamic assisted slow chunk splits in-place.
 */
export function calculateChunkDividers(
  chunks: taskModels.Chunk[] | undefined,
  totalBytes: number,
): ChunkDivider[] {
  if (!chunks || chunks.length <= 1 || totalBytes <= 0) {
    return [];
  }

  // Sort chunks by start position ascending so dividers match spatial sequence regardless of array append order
  const sorted = [...chunks].sort((a, b) => a.start - b.start);
  const dividers: ChunkDivider[] = [];

  for (let i = 1; i < sorted.length; i++) {
    const c = sorted[i];
    const positionPercent = Math.max(0, Math.min(100, (c.start / totalBytes) * 100));
    dividers.push({
      id: `divider-${c.index}-${c.start}`,
      positionPercent,
      assisted: !!c.assisted,
      targetChunkIndex: c.index,
    });
  }

  return dividers;
}

/**
 * 处理失败与传输失败是两条不同的恢复路径：只有处理阶段失败的任务才提供「重试处理」，
 * 且重试复用已下载分片而不是重新传输。判定来自任务契约的 failurePhase，
 * 不从错误文案推断失败类型。
 */
export function isProcessingFailure(t: taskModels.Task): boolean {
  return (
    t.status === taskModels.Status.StatusError &&
    t.failurePhase === taskModels.FailurePhase.FailurePhaseProcessing
  );
}

/**
 * 判断任务是否处于「进行中 / 等待调度」状态（下载中、处理中、收集中、排队中）。
 * 已暂停或已失败的任务不会自行继续推进：主界面「打开进度窗口」与进度窗口自动收窗共用此判定。
 */
export function isInProgressTask(t: taskModels.Task): boolean {
  return (
    t.status === taskModels.Status.StatusDownloading ||
    t.status === taskModels.Status.StatusProcessing ||
    t.status === taskModels.Status.StatusCollecting ||
    t.status === taskModels.Status.StatusQueued
  );
}

/** 分段格子数上限：长视频分片可达上千，格子按组聚合后视觉密度保持稳定。 */
export const SEGMENT_CELL_LIMIT = 160;

/**
 * 把 HLS 分片完成比例折算成进度条上的分段格子：每格一个 0~1 的填充比例。
 * 分片数不超过上限时一格一分片；超过时相邻分片合并成一组，按组内平均值填充，
 * 让「多路并发抓分片」在任何分片数下都看得见（整条从左到右逐步填充）。
 * 比例来自后端按已落盘字节算出的实时值，下载中的分片因此会逐格增长，而不是整片完成才跳一格。
 */
export function aggregateSegmentCells(
  progress: number[] | undefined,
  maxCells: number = SEGMENT_CELL_LIMIT,
): number[] {
  if (!progress || progress.length === 0) {
    return [];
  }
  const total = progress.length;
  const groupSize = Math.ceil(total / Math.min(maxCells, total));
  const cells: number[] = [];
  for (let start = 0; start < total; start += groupSize) {
    const end = Math.min(start + groupSize, total);
    let filled = 0;
    for (let i = start; i < end; i++) {
      filled += Math.min(1, Math.max(0, progress[i] ?? 0));
    }
    cells.push(filled / (end - start));
  }
  return cells;
}

/**
 * 为未知大小任务计算平滑渐进百分比（0% ~ 95%）：
 * 从 0 开始，随着已下载字节数平滑递增；越接近 90% 增长越平缓，封顶 95%。
 */
export function calculateUnknownSizeProgress(downloaded: number): number {
  if (downloaded <= 0) return 0;
  const mb = downloaded / (1024 * 1024);
  const raw = (Math.log10(mb + 0.1) + 1) * 30;
  return Math.min(95, Math.max(1, Math.round(raw)));
}
