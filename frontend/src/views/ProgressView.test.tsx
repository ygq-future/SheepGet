// @vitest-environment happy-dom
import { afterEach, describe, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { ProgressView } from './ProgressView';
import * as taskModels from '../../bindings/sheep-get/internal/task/models';
import { Event } from '../lib/protocol.generated';
import * as configModels from '../../bindings/sheep-get/internal/config/models';
import { useSettingsStore } from '../stores/settings';

const bindings = vi.hoisted(() => ({
  listTasks: vi.fn(),
  getSettings: vi.fn<() => Promise<configModels.Settings | null>>(() => Promise.resolve(null)),
  hideProgressWindow: vi.fn(),
  openFile: vi.fn(() => Promise.resolve()),
  openFolder: vi.fn(() => Promise.resolve()),
  sealBundleTask: vi.fn(),
  deleteTask: vi.fn(() => Promise.resolve()),
}));

// 进度窗口的行为由事件驱动：把注册进来的处理函数留下，测试才能像桌面端那样推一条任务更新。
const eventHandlers = vi.hoisted(() => new Map<string, (event: unknown) => void>());

vi.mock('../../bindings/sheep-get/app', () => ({
  ListTasks: bindings.listTasks,
  GetSettings: bindings.getSettings,
  UpdateSettings: vi.fn(),
  GetStorageInfo: vi.fn(() => Promise.resolve({ mode: 'installed', dataDir: '' })),
  IsProgressWindowAlwaysOnTop: vi.fn(() => Promise.resolve(false)),
  ToggleProgressWindowAlwaysOnTop: vi.fn(() => Promise.resolve(false)),
  SetProgressWindowHeight: vi.fn(),
  HideProgressWindow: bindings.hideProgressWindow,
  MinimiseProgressWindow: vi.fn(),
  OpenFile: bindings.openFile,
  OpenFolder: bindings.openFolder,
  PauseTask: vi.fn(),
  ResumeTask: vi.fn(),
  RetryTask: vi.fn(),
  RetryProcessingTask: vi.fn(),
  SealBundleTask: bindings.sealBundleTask,
  DeleteTask: bindings.deleteTask,
}));

// 运行时的真实入口带副作用（会尝试连接开发服务器），而生成模型只需要 Create 的编解码辅助。
vi.mock('@wailsio/runtime', () => {
  const passthrough = (value: unknown) => value;
  return {
    Events: {
      On: vi.fn((name: string, handler: (event: unknown) => void) => {
        eventHandlers.set(name, handler);
        return () => eventHandlers.delete(name);
      }),
    },
    Create: Object.assign(passthrough, {
      Any: passthrough,
      Array: () => passthrough,
      Map: () => passthrough,
      Nullable: passthrough,
      Events: {},
    }),
  };
});

// happy-dom 的 WAAPI 实现在动画被取消时留下未处理的 AbortError；去掉 animate 让 motion
// 退回 requestAnimationFrame 路径。动画本身不是这里的验证目标。
Reflect.deleteProperty(Element.prototype, 'animate');

// happy-dom 不实现布局观察；窗口高度跟随不是这里要验证的行为，给一个空实现即可。
class ResizeObserverStub {
  observe() {}
  unobserve() {}
  disconnect() {}
}

function downloadingTask(filename: string): taskModels.Task {
  return new taskModels.Task({
    id: `task-${filename}`,
    url: `https://example.com/${filename}`,
    filename,
    directory: 'C:/Downloads',
    totalBytes: 1024,
    downloaded: 512,
    speed: 0,
    status: taskModels.Status.StatusDownloading,
    maxConcurrency: 8,
    resumable: true,
    createdAt: '2026-10-29T00:00:00.000Z',
    updatedAt: '2026-10-29T00:00:00.000Z',
  });
}

function pausedTask(filename: string): taskModels.Task {
  return new taskModels.Task({
    id: `task-${filename}`,
    url: `https://example.com/${filename}`,
    filename,
    directory: 'C:/Downloads',
    totalBytes: 2048,
    downloaded: 512,
    speed: 0,
    status: taskModels.Status.StatusPaused,
    maxConcurrency: 8,
    resumable: true,
    createdAt: '2026-10-28T00:00:00.000Z',
    updatedAt: '2026-10-28T00:00:00.000Z',
  });
}

function makeSettings(overrides?: Partial<configModels.DownloadConfig>): configModels.Settings {
  return new configModels.Settings({
    download: new configModels.DownloadConfig({
      showProgressWindow: true,
      keepCompletedInfo: true,
      focusProgressWindowOnComplete: true,
      autoRemoveCompletedOnOpen: false,
      ...overrides,
    }),
  });
}

describe('ProgressView', () => {
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    eventHandlers.clear();
    bindings.listTasks.mockReset();
    bindings.getSettings.mockReset();
    bindings.getSettings.mockResolvedValue(null);
    bindings.hideProgressWindow.mockReset();
    bindings.openFile.mockReset();
    bindings.openFile.mockResolvedValue(undefined);
    bindings.openFolder.mockReset();
    bindings.openFolder.mockResolvedValue(undefined);
    bindings.sealBundleTask.mockReset();
    bindings.deleteTask.mockReset();
    useSettingsStore.setState({ settings: null });
  });

  it('renders an active download from the task list', async () => {
    vi.stubGlobal('ResizeObserver', ResizeObserverStub);
    bindings.listTasks.mockResolvedValue([downloadingTask('movie.mp4')]);

    render(<ProgressView />);

    expect(await screen.findByText('movie.mp4')).toBeTruthy();
    expect(screen.getByText(/下载进度/)).toBeTruthy();
  });

  it('closes the window when there is nothing active to show', async () => {
    vi.stubGlobal('ResizeObserver', ResizeObserverStub);
    bindings.listTasks.mockResolvedValue([]);

    render(<ProgressView />);

    await vi.waitFor(() => expect(bindings.hideProgressWindow).toHaveBeenCalled());
    expect(screen.queryByText('movie.mp4')).toBeNull();
  });

  it('renders a collecting zip batch and seals it on demand', async () => {
    vi.stubGlobal('ResizeObserver', ResizeObserverStub);
    const collecting = new taskModels.Task({
      id: 'task-collecting',
      filename: 'model-pack.zip',
      directory: 'C:/Downloads',
      status: taskModels.Status.StatusCollecting,
      totalBytes: 2048,
      downloaded: 0,
      bundle: new taskModels.ZipBundle({
        zipId: 'pack-1',
        name: 'model-pack.zip',
        filesTotal: 3,
        filesDone: 0,
        knownBytes: 2048,
        sealed: false,
      }),
      createdAt: '2026-10-29T00:00:00.000Z',
      updatedAt: '2026-10-29T00:00:00.000Z',
    });
    bindings.listTasks.mockResolvedValue([collecting]);

    render(<ProgressView />);

    expect(await screen.findByText('model-pack.zip')).toBeTruthy();
    expect(screen.getByText('收集中')).toBeTruthy();
    expect(screen.getByText('已收集 3 个文件')).toBeTruthy();
    expect(screen.getByText('等待确认')).toBeTruthy();

    fireEvent.click(screen.getByTitle('立即打包并开始下载'));
    await vi.waitFor(() => expect(bindings.sealBundleTask).toHaveBeenCalledWith('task-collecting'));
  });

  it('drops the completed card when the task itself disabled keep completed info', async () => {
    vi.stubGlobal('ResizeObserver', ResizeObserverStub);
    const task = downloadingTask('quiet.mp4');
    bindings.listTasks.mockResolvedValue([task]);

    render(<ProgressView />);
    expect(await screen.findByText('quiet.mp4')).toBeTruthy();

    act(() => {
      eventHandlers.get(Event.TaskUpdated)?.({
        data: {
          ...task,
          status: taskModels.Status.StatusCompleted,
          // 全局默认保留完成信息；这次下载按次关掉了它，所以完成后不留下这一条并收窗。
          progressDisplay: new taskModels.ProgressDisplay({ keepCompletedInfo: false }),
        },
      });
    });

    await vi.waitFor(() => expect(bindings.hideProgressWindow).toHaveBeenCalled());
    expect(screen.queryByText('quiet.mp4')).toBeNull();
  });

  it('deletes an error task directly without confirmation dialog', async () => {
    vi.stubGlobal('ResizeObserver', ResizeObserverStub);
    const errorTask = new taskModels.Task({
      id: 'task-failed',
      filename: 'orca-failed.exe',
      directory: 'C:/Downloads',
      status: taskModels.Status.StatusError,
      totalBytes: 1024,
      downloaded: 0,
      errorMsg: 'server returned HTML page instead of expected binary file',
      createdAt: '2026-10-29T00:00:00.000Z',
      updatedAt: '2026-10-29T00:00:00.000Z',
    });
    bindings.listTasks.mockResolvedValue([errorTask]);

    render(<ProgressView />);
    expect(await screen.findByText('orca-failed.exe')).toBeTruthy();
    expect(screen.getByText('下载失败')).toBeTruthy();

    const deleteBtn = screen.getByTitle('删除任务');
    fireEvent.click(deleteBtn);

    await vi.waitFor(() => {
      expect(bindings.deleteTask).toHaveBeenCalledWith('task-failed', true);
    });
    expect(screen.queryByText('确认删除下载任务')).toBeNull();
  });

  it('prompts confirmation modal for active downloading task and deletes on confirmation', async () => {
    vi.stubGlobal('ResizeObserver', ResizeObserverStub);
    const task = downloadingTask('orca-windows-setup.exe');
    bindings.listTasks.mockResolvedValue([task]);

    render(<ProgressView />);
    expect(await screen.findByText('orca-windows-setup.exe')).toBeTruthy();
    expect(screen.getByText('下载中')).toBeTruthy();

    const deleteBtn = screen.getByTitle('删除任务');
    fireEvent.click(deleteBtn);

    expect(await screen.findByText('确认删除下载任务')).toBeTruthy();
    expect(bindings.deleteTask).not.toHaveBeenCalled();

    const confirmBtn = screen.getByRole('button', { name: /确认删除/ });
    fireEvent.click(confirmBtn);

    await vi.waitFor(() => {
      expect(bindings.deleteTask).toHaveBeenCalledWith(task.id, true);
    });
  });

  it('prompts confirmation modal for completed task and cancels without deletion', async () => {
    vi.stubGlobal('ResizeObserver', ResizeObserverStub);
    const completed = new taskModels.Task({
      id: 'task-done',
      filename: 'finished.zip',
      directory: 'C:/Downloads',
      status: taskModels.Status.StatusCompleted,
      totalBytes: 4096,
      downloaded: 4096,
      createdAt: '2026-10-29T00:00:00.000Z',
      updatedAt: '2026-10-29T00:00:00.000Z',
    });
    bindings.listTasks.mockResolvedValue([completed]);
    render(<ProgressView />);

    act(() => {
      eventHandlers.get(Event.ProgressFocusCompleted)?.('task-done');
    });

    expect(await screen.findByText('finished.zip')).toBeTruthy();

    const deleteBtn = screen.getByTitle('删除任务');
    fireEvent.click(deleteBtn);

    expect(await screen.findByText('确认删除下载任务')).toBeTruthy();

    const cancelBtn = screen.getByRole('button', { name: '取消' });
    fireEvent.click(cancelBtn);

    await vi.waitFor(() => {
      expect(screen.queryByText('确认删除下载任务')).toBeNull();
    });
    expect(bindings.deleteTask).not.toHaveBeenCalled();
  });

  it('dismisses in-card confirmation overlay when Escape is pressed', async () => {
    vi.stubGlobal('ResizeObserver', ResizeObserverStub);
    const task = downloadingTask('orca-esc-test.exe');
    bindings.listTasks.mockResolvedValue([task]);

    render(<ProgressView />);
    expect(await screen.findByText('orca-esc-test.exe')).toBeTruthy();

    const deleteBtn = screen.getByTitle('删除任务');
    fireEvent.click(deleteBtn);

    expect(await screen.findByText('确认删除下载任务')).toBeTruthy();

    fireEvent.keyDown(window, { key: 'Escape' });

    await vi.waitFor(() => {
      expect(screen.queryByText('确认删除下载任务')).toBeNull();
    });
    expect(bindings.deleteTask).not.toHaveBeenCalled();
  });

  it('closes progress window after opening file when autoRemoveCompletedOnOpen is enabled and only paused tasks remain', async () => {
    vi.stubGlobal('ResizeObserver', ResizeObserverStub);
    bindings.getSettings.mockResolvedValue(makeSettings({ autoRemoveCompletedOnOpen: true }));
    const paused = pausedTask('paused-archive.zip');
    const active = downloadingTask('new-release.exe');
    bindings.listTasks.mockResolvedValue([paused, active]);

    render(<ProgressView />);
    expect(await screen.findByText('new-release.exe')).toBeTruthy();
    expect(screen.getByText('paused-archive.zip')).toBeTruthy();

    act(() => {
      eventHandlers.get(Event.TaskUpdated)?.({
        data: {
          ...active,
          downloaded: active.totalBytes,
          status: taskModels.Status.StatusCompleted,
        },
      });
    });

    expect(await screen.findByText('打开文件')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: '打开文件' }));

    await vi.waitFor(() => {
      expect(bindings.openFile).toHaveBeenCalledWith('C:/Downloads/new-release.exe');
      expect(bindings.hideProgressWindow).toHaveBeenCalled();
    });
    expect(screen.queryByText('打开文件')).toBeNull();
  });

  it('closes progress window after opening folder when autoRemoveCompletedOnOpen is enabled and only paused tasks remain', async () => {
    vi.stubGlobal('ResizeObserver', ResizeObserverStub);
    bindings.getSettings.mockResolvedValue(makeSettings({ autoRemoveCompletedOnOpen: true }));
    const paused = pausedTask('paused-video.mp4');
    const active = downloadingTask('fresh-video.mp4');
    bindings.listTasks.mockResolvedValue([paused, active]);

    render(<ProgressView />);
    expect(await screen.findByText('fresh-video.mp4')).toBeTruthy();

    act(() => {
      eventHandlers.get(Event.TaskUpdated)?.({
        data: {
          ...active,
          downloaded: active.totalBytes,
          status: taskModels.Status.StatusCompleted,
        },
      });
    });

    expect(await screen.findByText('打开文件夹')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: '打开文件夹' }));

    await vi.waitFor(() => {
      expect(bindings.openFolder).toHaveBeenCalledWith('C:/Downloads');
      expect(bindings.hideProgressWindow).toHaveBeenCalled();
    });
  });

  it('keeps progress window open when another download is still running alongside a paused task', async () => {
    vi.stubGlobal('ResizeObserver', ResizeObserverStub);
    bindings.getSettings.mockResolvedValue(makeSettings({ autoRemoveCompletedOnOpen: true }));
    const paused = pausedTask('paused-old.zip');
    const first = downloadingTask('first.zip');
    const second = downloadingTask('second.zip');
    bindings.listTasks.mockResolvedValue([paused, first, second]);

    render(<ProgressView />);
    expect(await screen.findByText('first.zip')).toBeTruthy();
    expect(screen.getByText('second.zip')).toBeTruthy();

    act(() => {
      eventHandlers.get(Event.TaskUpdated)?.({
        data: {
          ...first,
          downloaded: first.totalBytes,
          status: taskModels.Status.StatusCompleted,
        },
      });
    });

    expect(await screen.findByText('打开文件')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: '打开文件' }));

    await vi.waitFor(() => {
      expect(bindings.openFile).toHaveBeenCalledWith('C:/Downloads/first.zip');
      expect(screen.queryByText('first.zip')).toBeNull();
    });
    expect(bindings.hideProgressWindow).not.toHaveBeenCalled();

    act(() => {
      eventHandlers.get(Event.TaskUpdated)?.({
        data: {
          ...second,
          downloaded: second.totalBytes,
          status: taskModels.Status.StatusCompleted,
        },
      });
    });

    expect(await screen.findByText('打开文件')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: '打开文件' }));

    await vi.waitFor(() => {
      expect(bindings.openFile).toHaveBeenCalledWith('C:/Downloads/second.zip');
      expect(bindings.hideProgressWindow).toHaveBeenCalledTimes(1);
    });
  });

  it('closes progress window on dismissing completed info or when keepCompletedInfo is false with paused tasks', async () => {
    vi.stubGlobal('ResizeObserver', ResizeObserverStub);
    bindings.getSettings.mockResolvedValue(makeSettings({ keepCompletedInfo: false }));
    const paused = pausedTask('paused-bg.zip');
    const active = downloadingTask('auto-close.zip');
    bindings.listTasks.mockResolvedValue([paused, active]);

    render(<ProgressView />);
    expect(await screen.findByText('auto-close.zip')).toBeTruthy();

    act(() => {
      eventHandlers.get(Event.TaskUpdated)?.({
        data: {
          ...active,
          downloaded: active.totalBytes,
          status: taskModels.Status.StatusCompleted,
        },
      });
    });

    await vi.waitFor(() => expect(bindings.hideProgressWindow).toHaveBeenCalled());
  });

  it('closes progress window when dismissing the last completed card and only paused tasks remain', async () => {
    vi.stubGlobal('ResizeObserver', ResizeObserverStub);
    bindings.getSettings.mockResolvedValue(makeSettings({ keepCompletedInfo: true }));
    const paused = pausedTask('paused-item.zip');
    const active = downloadingTask('done-item.zip');
    bindings.listTasks.mockResolvedValue([paused, active]);

    render(<ProgressView />);
    expect(await screen.findByText('done-item.zip')).toBeTruthy();

    act(() => {
      eventHandlers.get(Event.TaskUpdated)?.({
        data: {
          ...active,
          downloaded: active.totalBytes,
          status: taskModels.Status.StatusCompleted,
        },
      });
    });

    const dismissBtn = await screen.findByTitle('从进度窗口移除');
    fireEvent.click(dismissBtn);

    await vi.waitFor(() => expect(bindings.hideProgressWindow).toHaveBeenCalled());
  });
});
