package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sheep-get/internal/config"
	"sheep-get/internal/credentials"
	"sheep-get/internal/duplicate"
	"sheep-get/internal/hls"
	"sheep-get/internal/logging"
	"sheep-get/internal/mediainfo"
	"sheep-get/internal/ratelimit"
	"sheep-get/internal/task"
)

var (
	ErrTaskAlreadyRunning = errors.New("task already running")
	ErrCannotResume       = errors.New("cannot resume task in current status")
	// ErrProcessingRetryRequired 表示传输已完成、只有处理失败；重新传输既不必要也会丢弃已下载分片。
	ErrProcessingRetryRequired = errors.New("task failed during media processing; retry processing instead")
	// ErrNotProcessingFailure 表示任务并非处理失败，不能按仅重试处理处理。
	ErrNotProcessingFailure = errors.New("task did not fail during media processing")
)

// TaskListener allows observing task state transitions and progress updates.
type TaskListener interface {
	OnTaskUpdated(t *task.Task)
}

// TaskDeleteListener allows observing task deletions.
type TaskDeleteListener interface {
	OnTaskDeleted(taskID string)
}

// Config holds manager settings.
type Config struct {
	MaxActiveTasks            int    `json:"maxActiveTasks"`
	TempDirectory             string `json:"tempDirectory"`
	UseServerFileTime         bool   `json:"useServerFileTime"`
	DefaultConnectionsPerTask int    `json:"defaultConnectionsPerTask"`
	SpeedLimitKB              int    `json:"speedLimitKB"`
}

// ProbeResult holds the probed metadata and duplicate-task state for a URL.
type ProbeResult struct {
	URL            string     `json:"url"`
	FinalURL       string     `json:"finalUrl,omitempty"`
	Filename       string     `json:"filename"`
	TotalBytes     int64      `json:"totalBytes"`
	Resumable      bool       `json:"resumable"`
	ETag           string     `json:"etag"`
	LastModified   string     `json:"lastModified"`
	ContentType    string     `json:"contentType"`
	DirectTransfer bool       `json:"directTransfer,omitempty"`
	ProxyAddr      string     `json:"proxyAddr,omitempty"`
	DuplicateTask  *task.Task `json:"duplicateTask,omitempty"`
	// HLS 是这条链接的 HLS 事实；为空表示它不是清单，按普通文件下载。
	HLS *HLSProbe `json:"hls,omitempty"`
}

type probeCacheEntry struct {
	result    *ProbeResult
	expiresAt time.Time
}

type probeFlightCall struct {
	wg     sync.WaitGroup
	result *ProbeResult
	err    error
}

func cloneProbeResult(p *ProbeResult) *ProbeResult {
	if p == nil {
		return nil
	}
	cp := *p
	cp.DuplicateTask = nil
	if p.HLS != nil {
		hlsCopy := *p.HLS
		if len(p.HLS.Variants) > 0 {
			hlsCopy.Variants = append([]hls.Variant(nil), p.HLS.Variants...)
		}
		if len(p.HLS.Options) > 0 {
			hlsCopy.Options = append([]hls.VariantOption(nil), p.HLS.Options...)
		}
		if p.HLS.Media != nil {
			mediaCopy := *p.HLS.Media
			hlsCopy.Media = &mediaCopy
		}
		cp.HLS = &hlsCopy
	}
	return &cp
}

func finalURLFrom(existing string, probe *ProbeResult) string {
	if probe != nil && probe.FinalURL != "" {
		return probe.FinalURL
	}
	return existing
}

// ConsistencyResult reports whether an updated URL is consistent with original task file.
type ConsistencyResult struct {
	Consistent bool   `json:"consistent"`
	Reason     string `json:"reason,omitempty"`
	TotalBytes int64  `json:"totalBytes"`
	ETag       string `json:"etag"`
	Resumable  bool   `json:"resumable"`
}

// SamePath checks whether two directory paths point to the same location,
// respecting platform case sensitivity (Windows case-insensitive).
func SamePath(a, b string) bool {
	if a == "" || b == "" {
		return a == b
	}
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// SameFilename checks whether two filenames match, respecting platform case sensitivity.
func SameFilename(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

var numberedCopyStrictRegex = regexp.MustCompile(`^(.+) \((\d+)\)$`)

// ExtractStemAndExt returns the base stem (without any (n) suffix) and extension.
func ExtractStemAndExt(filename string) (string, string) {
	ext := filepath.Ext(filename)
	stem := strings.TrimSuffix(filename, ext)
	if m := numberedSuffixRegex.FindStringSubmatch(stem); len(m) == 2 {
		stem = m[1]
	}
	return stem, ext
}

// IsNumberedCopyOf checks if candidate is a numbered copy of baseStem with matching ext (e.g. "name (1).ext").
// It returns the copy index and true, or 0 and false if it is the base file or unrelated.
func IsNumberedCopyOf(candidate, baseStem, ext string) (int, bool) {
	candExt := filepath.Ext(candidate)
	if !strings.EqualFold(candExt, ext) {
		return 0, false
	}
	candStem := strings.TrimSuffix(candidate, candExt)
	m := numberedCopyStrictRegex.FindStringSubmatch(candStem)
	if len(m) != 3 {
		return 0, false
	}
	if !strings.EqualFold(m[1], baseStem) {
		return 0, false
	}
	num, err := strconv.Atoi(m[2])
	if err != nil || num <= 0 {
		return 0, false
	}
	return num, true
}

var taskIDSeq atomic.Int64

func nextTaskID() string {
	return fmt.Sprintf("task_%d_%d", time.Now().UnixNano(), taskIDSeq.Add(1))
}

// Manager orchestrates task queues, concurrency, lifecycle, and progress reporting.
type Manager struct {
	mu         sync.Mutex
	store      task.TaskStore
	downloader *HTTPDownloader
	config     Config
	// activeTasks 只计下载名额：传输结束就从这里移除，媒体处理不再占用名额。
	activeTasks map[string]context.CancelFunc
	// executingTasks 持有一次运行从头到尾的取消句柄（含媒体处理），
	// 因此处理阶段仍然可以暂停；它比 activeTasks 活得久。
	executingTasks map[string]context.CancelFunc
	// deletedTasks 是运行期间被删除的任务的墓碑：在途的进度/收尾写库不能把它复活。
	deletedTasks map[string]struct{}
	taskDone     map[string]chan struct{}
	listeners    []TaskListener
	wg           sync.WaitGroup
	closed       bool
	limiter      *ratelimit.Limiter
	logger       atomic.Pointer[slog.Logger]
	probeCacheMu sync.Mutex
	probeCache   map[string]probeCacheEntry
	probeFlight  map[string]*probeFlightCall
	// bundleMu 串行化同一进程内的成员登记与闭合：Agent 可能并发发送多个成员，
	// 两个请求同时读到旧列表会丢掉其中一个。它不保护任务对象本身，只保护登记这段读改写。
	bundleMu      sync.Mutex
	bundleTaskIDs map[string]string // zipID -> taskID，受 bundleMu 保护
}

// SetLogger 设定任务日志出口，并同步给底层的传输器——两者的日志出口永远是同一个。
func (m *Manager) SetLogger(logger *slog.Logger) {
	if logger == nil {
		logger = discardLog
	}
	m.logger.Store(logger)
	if m.downloader != nil {
		m.downloader.SetLogger(logger)
	}
}

func (m *Manager) log() *slog.Logger {
	if logger := m.logger.Load(); logger != nil {
		return logger
	}
	return discardLog
}

// NewManager creates a download manager.
func NewManager(store task.TaskStore, downloader *HTTPDownloader, cfg Config) *Manager {
	if cfg.MaxActiveTasks <= 0 {
		cfg.MaxActiveTasks = 3 // default 3 active tasks as per spec A10
	}
	if cfg.DefaultConnectionsPerTask <= 0 {
		cfg.DefaultConnectionsPerTask = config.DefaultConnectionsPerTask
	}
	if downloader == nil {
		downloader = NewHTTPDownloader(nil)
	}

	m := &Manager{
		store:          store,
		downloader:     downloader,
		config:         cfg,
		activeTasks:    make(map[string]context.CancelFunc),
		executingTasks: make(map[string]context.CancelFunc),
		deletedTasks:   make(map[string]struct{}),
		taskDone:       make(map[string]chan struct{}),
		probeCache:     make(map[string]probeCacheEntry),
		probeFlight:    make(map[string]*probeFlightCall),
	}

	if cfg.TempDirectory != "" {
		downloader.SetTempDirectory(cfg.TempDirectory)
	}
	downloader.SetUseServerFileTime(cfg.UseServerFileTime)
	downloader.SetDefaultConcurrency(cfg.DefaultConnectionsPerTask)
	m.limiter = ratelimit.New(cfg.SpeedLimitKB)
	downloader.SetLimiter(m.limiter)
	return m
}
func (m *Manager) AddListener(l TaskListener) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listeners = append(m.listeners, l)
}

// SetSpeedLimit 动态配置下载速率限制 (KB/s)，0 表示不限速。
func (m *Manager) SetSpeedLimit(limitKB int) {
	m.mu.Lock()
	m.config.SpeedLimitKB = limitKB
	lim := m.limiter
	dl := m.downloader
	m.mu.Unlock()

	if lim != nil {
		lim.SetLimit(limitKB)
	}
	if dl != nil {
		dl.SetSpeedLimit(limitKB)
	}
}

// notify 广播一次任务变化。
//
// 交给监听者的一律是自有副本：事件载荷会被另一条 goroutine 序列化（Wails 的 mailbox 派发），
// 而发出事件的这一方随后还会继续改写自己的任务对象（状态、错误信息、分片进度）。共享同一个
// 对象就是一次数据竞争——监听者读到正在被改写的结构，还可能收到自相矛盾的载荷。
func (m *Manager) notify(t *task.Task) {
	// EventView 对普通任务就是 Clone；对 zip 聚合任务会剥掉成员明细，
	// 避免状态事件把整张成员表（含请求头）反复发给界面。
	m.notifyPayload(t.EventView())
}

// notifyPayload 广播一份已经确定不会再被改写的载荷；调用方负责保证这一点。
func (m *Manager) notifyPayload(payload *task.Task) {
	if payload == nil {
		return
	}
	m.mu.Lock()
	listeners := append([]TaskListener(nil), m.listeners...)
	m.mu.Unlock()
	for _, l := range listeners {
		l.OnTaskUpdated(payload)
	}
}

func (m *Manager) notifyDelete(taskID string) {
	m.mu.Lock()
	listeners := append([]TaskListener(nil), m.listeners...)
	m.mu.Unlock()
	for _, l := range listeners {
		if dl, ok := l.(TaskDeleteListener); ok {
			dl.OnTaskDeleted(taskID)
		}
	}
}

// WaitTaskIdle blocks until the transfer goroutine for taskID has fully stopped,
// ensuring open file handles are settled before the caller deletes or moves task files.
func (m *Manager) WaitTaskIdle(taskID string, timeout time.Duration) {
	m.waitTaskIdle(taskID, timeout)
}

// waitTaskIdle blocks until the transfer goroutine for taskID has fully stopped, so its
// final state write and its open file handles are settled before the caller moves or renames files.
func (m *Manager) waitTaskIdle(taskID string, timeout time.Duration) {
	m.mu.Lock()
	done, running := m.taskDone[taskID]
	m.mu.Unlock()
	if !running {
		return
	}

	select {
	case <-done:
	case <-time.After(timeout):
	}
}

// ProbeURL inspects the URL metadata and reports whether an existing task already uses the URL.
// headers 是这次请求的上下文（Referer/Cookie 等）：需要登录或防盗链才能访问的链接，只有带上
// 它才探得出真实的大小与文件名——交接过来的链接正是这种情形。
func (m *Manager) ProbeURL(ctx context.Context, urlStr string, headers map[string]string) (*ProbeResult, error) {
	existingList, err := m.store.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read task list: %w", err)
	}

	var dupTask *task.Task
	for _, ext := range existingList {
		if ext.URL == urlStr {
			dupTask = ext
			break
		}
	}

	probe, probeErr := m.probeResource(ctx, urlStr, credentials.New(headers))
	probe.DuplicateTask = dupTask
	return probe, probeErr
}

// probeResource 把下载器的探测结果整理成建任务与界面共用的那份事实。探测失败时它仍然返回一个
// 带兜底文件名的结果：界面据此显示「未知大小」，而失败的下载也还要留下一条看得见的任务记录。
// 同时在内存中提供 2 分钟短期缓存与在途请求合并（Singleflight），避免同一链接重复耗时建连。
func (m *Manager) probeResource(ctx context.Context, urlStr string, creds credentials.RequestCredentials) (*ProbeResult, error) {
	m.probeCacheMu.Lock()
	if entry, ok := m.probeCache[urlStr]; ok && time.Now().Before(entry.expiresAt) {
		m.probeCacheMu.Unlock()
		return cloneProbeResult(entry.result), nil
	}
	if call, ok := m.probeFlight[urlStr]; ok {
		m.probeCacheMu.Unlock()
		done := make(chan struct{})
		go func() {
			call.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
			return cloneProbeResult(call.result), call.err
		case <-ctx.Done():
			return &ProbeResult{URL: urlStr, TotalBytes: -1, Filename: extractFilenameFromURL(urlStr)}, ctx.Err()
		}
	}
	call := &probeFlightCall{}
	call.wg.Add(1)
	m.probeFlight[urlStr] = call
	m.probeCacheMu.Unlock()

	defer func() {
		m.probeCacheMu.Lock()
		delete(m.probeFlight, urlStr)
		call.wg.Done()
		m.probeCacheMu.Unlock()
	}()

	var (
		info *HTTPProbeInfo
		err  error
	)
	isPlaylistURL := looksLikePlaylist(urlStr, "")
	if !isPlaylistURL {
		info, err = m.downloader.Probe(ctx, urlStr, creds)
	}

	probe := &ProbeResult{URL: urlStr, TotalBytes: -1}
	if info != nil {
		probe.FinalURL = info.FinalURL
		probe.Filename = info.Filename
		probe.TotalBytes = info.TotalBytes
		probe.Resumable = info.Resumable
		probe.ETag = info.ETag
		probe.LastModified = info.LastModified
		probe.ContentType = info.ContentType
		probe.DirectTransfer = info.DirectTransfer
		probe.ProxyAddr = info.ProxyAddr
	}

	if isPlaylistURL || looksLikePlaylist(urlStr, probe.ContentType) {
		// 清单自己的字节数不是这次下载的大小；即使探测失败也不能把清单大小当成视频大小返回。
		probe.TotalBytes = -1
		hlsProbe, fetcher, inspectRes, hlsErr := m.inspectPlaylist(ctx, urlStr, creds)
		if hlsErr != nil {
			// 看起来是清单却读不出来，就不要把它当普通文件接着走：把一个 m3u8 下成成品文件
			// 不是用户要的东西，按失败报出来更接近事实。
			if probe.Filename == "" {
				probe.Filename = extractFilenameFromURL(urlStr)
			}
			probe.Filename = HLSOutputName(urlStr, probe.Filename)
			call.result = probe
			call.err = hlsErr
			return cloneProbeResult(probe), hlsErr
		}
		probe.HLS = hlsProbe
		if hlsProbe.DirectTransfer {
			probe.DirectTransfer = true
			probe.ProxyAddr = ""
		} else if hlsProbe.ProxyAddr != "" {
			probe.ProxyAddr = hlsProbe.ProxyAddr
		}
		probe.Filename = HLSOutputName(urlStr, probe.Filename)

		// 只有一版就没有选择可做，直接定下来。多清晰度时留在这里等用户选：
		// 替用户在几版之间挑一个，等于替他做了一个他没做过的决定。
		if len(hlsProbe.Variants) == 1 {
			src, resolveErr := m.resolveHLSFromInspect(ctx, fetcher, urlStr, inspectRes, hlsProbe.Variants[0].URI)
			if resolveErr != nil {
				call.result = probe
				call.err = resolveErr
				return cloneProbeResult(probe), resolveErr
			}
			ApplyHLSSelection(probe, src)
		}
	}

	if probe.Filename == "" {
		probe.Filename = extractFilenameFromURL(urlStr)
	}

	if err == nil && (probe.TotalBytes >= 0 || probe.Filename != "") {
		m.probeCacheMu.Lock()
		now := time.Now()
		if len(m.probeCache) > 100 {
			for k, v := range m.probeCache {
				if now.After(v.expiresAt) {
					delete(m.probeCache, k)
				}
			}
		}
		m.probeCache[urlStr] = probeCacheEntry{
			result:    cloneProbeResult(probe),
			expiresAt: now.Add(2 * time.Minute),
		}
		m.probeCacheMu.Unlock()
	}

	call.result = probe
	call.err = err
	return cloneProbeResult(probe), err
}

// ProbeMediaDuration 读远端媒体的时长（秒），供文件信息窗口在下载前展示。
// 它不是任务流程的一环：读不出来就不显示，绝不因此影响下载本身。
func (m *Manager) ProbeMediaDuration(ctx context.Context, urlStr, filename string, totalBytes int64, headers map[string]string) (float64, bool) {
	return m.downloader.ProbeMediaDuration(ctx, urlStr, filename, credentials.New(headers), totalBytes)
}

// DuplicateRequest 是按用户选定的动作处理一次重复链接的输入。
type DuplicateRequest struct {
	// TaskID 是那条同一 URL 的历史任务：续传落在它身上，覆盖与副本由它复制出来。
	TaskID string
	Action duplicate.Action
	// Directory 与 Filename 是这次下载最终要落的位置，为空时沿用历史任务的。
	Directory string
	Filename  string
	MaxConn   int
	// CategoryID 为空时沿用历史任务的分类。
	CategoryID string
	// Probe 是当次选定的探测事实（HLS 清晰度与大小）；为 nil 时沿用历史任务的。
	Probe *ProbeResult
	// ProgressDisplay 是这次请求的进度窗口展示覆盖；只有复制与覆盖会新建任务，
	// 续传沿用历史任务自己的那一份。
	ProgressDisplay *task.ProgressDisplay
}

// ResolveDuplicate 按动作处理一次重复链接：续传、覆盖重下、另存序号副本，或只把历史任务
// 交回界面（show_completed）。动作取值与 duplicate.Action 一一对应，不必再翻译一次。
func (m *Manager) ResolveDuplicate(ctx context.Context, req DuplicateRequest) (*task.Task, error) {
	taskID, dir, filename, maxConn := req.TaskID, req.Directory, req.Filename, req.MaxConn
	probe, categoryID := req.Probe, req.CategoryID
	t, err := m.store.Get(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("task not found: %w", err)
	}
	switch req.Action {
	case duplicate.ActionContinue:
		// 续传沿用同一位置的既有分片，因此清理也按该位置进行：同链接的失效残留记录
		// （同落点、或同名但文件已不在磁盘上）一样要收掉，否则它们会一直挂在任务列表里。
		m.cleanStaleDuplicateRecords(ctx, taskID, t.URL, t.Directory, t.Filename)
		if t.Status == task.StatusPaused || t.Status == task.StatusError {
			if err := m.Resume(ctx, taskID); err != nil {
				return nil, err
			}
		}
		return t, nil

	case duplicate.ActionRedownload:
		if filename == "" {
			filename = t.Filename
		}
		if dir == "" {
			dir = t.Directory
		}
		if maxConn <= 0 {
			maxConn = t.MaxConcurrency
		}
		removeDestinationFiles(dir, filename)

		// 被这次下载替换掉的历史记录：落在同一目标位置，或成品文件已经不在磁盘上（也不剩分片），
		// 就都是残留记录，无论它当初落在哪个目录都要清掉——否则换过默认目录、手动存到别处或
		// 搬走过文件之后，这条记录会一直挂在列表里。文件仍完好的（可能在别的目录）保留，
		// 那是用户自己的一份成品，不是残留。
		if SamePath(t.Directory, dir) || !FileExists(filepath.Join(t.Directory, t.Filename)) {
			_ = m.Delete(ctx, taskID)
		}
		m.cleanStaleDuplicateRecords(ctx, taskID, t.URL, dir, filename)
		return m.spawnDuplicateTask(ctx, t, dir, filename, maxConn, categoryID, probe, req.ProgressDisplay)
	case duplicate.ActionCopy:
		if filename == "" {
			filename = t.Filename
		}
		if dir == "" {
			dir = t.Directory
		}
		// Clean up missing copy tasks now that user explicitly confirmed creating a copy
		_, _ = m.CleanMissingNumberedCopies(ctx, t.URL, dir, filename)
		filename = m.Occupancy(ctx, nil).NumberedCopy(dir, filename)
		if maxConn <= 0 {
			maxConn = t.MaxConcurrency
		}
		return m.spawnDuplicateTask(ctx, t, dir, filename, maxConn, categoryID, probe, req.ProgressDisplay)

	case duplicate.ActionShowCompleted:
		return t, nil

	default:
		return nil, fmt.Errorf("unknown duplicate strategy: %s", req.Action)
	}
}

func (m *Manager) spawnDuplicateTask(ctx context.Context, t *task.Task, dir, filename string, maxConn int, categoryID string, probe *ProbeResult, progressDisplay *task.ProgressDisplay) (*task.Task, error) {
	totalBytes := t.TotalBytes
	mediaSrc := t.Media
	if probe != nil {
		if probe.TotalBytes > 0 {
			totalBytes = probe.TotalBytes
		}
		if probe.HLS != nil && probe.HLS.Media != nil {
			mediaSrc = probe.HLS.Media
			filename = HLSOutputName(t.URL, filename)
		}
	}
	targetCatID := categoryID
	if targetCatID == "" {
		targetCatID = t.CategoryID
	}

	now := time.Now()
	newTask := &task.Task{
		ID:              nextTaskID(),
		URL:             t.URL,
		FinalURL:        finalURLFrom(t.FinalURL, probe),
		PageURL:         t.PageURL,
		CategoryID:      targetCatID,
		Filename:        filename,
		Directory:       dir,
		TempDir:         m.getTempDir(),
		TotalBytes:      totalBytes,
		Downloaded:      0,
		Status:          task.StatusQueued,
		MaxConcurrency:  maxConn,
		Resumable:       t.Resumable,
		ETag:            t.ETag,
		LastModified:    t.LastModified,
		CreatedAt:       now,
		UpdatedAt:       now,
		RequestHeaders:  t.RequestHeaders.Clone(),
		Media:           mediaSrc,
		ProgressDisplay: progressDisplay,
	}
	if err := m.store.Save(ctx, newTask); err != nil {
		return nil, err
	}
	m.notify(newTask)
	m.schedule()
	return newTask, nil
}

// cleanStaleDuplicateRecords 清理同一 URL 的失效残留记录：既包括会落在同一目标位置的记录，
// 也包括同名但成品文件已不在磁盘上的幽灵记录。正在传输、排队或处理中的任务以及 excludeID
// 本身不受影响。续传与重新下载共用它，使「确认一次就把该链接的残留收干净」的行为保持一致。
func (m *Manager) cleanStaleDuplicateRecords(ctx context.Context, excludeID, url, dir, filename string) {
	existingList, err := m.store.List(ctx)
	if err != nil {
		return
	}
	for _, et := range existingList {
		if et.ID == excludeID || et.URL != url {
			continue
		}
		if isTaskActive(et) {
			continue
		}
		isSameDest := SamePath(et.Directory, dir) && SameFilename(et.Filename, filename)
		isStaleGhost := SameFilename(et.Filename, filename) && !FileExists(filepath.Join(et.Directory, et.Filename))
		if isSameDest || isStaleGhost {
			_ = m.Delete(ctx, et.ID)
		}
	}
}

// ReuseRequest 是「把别处已有的同一份成品移到目标位置」的输入。
type ReuseRequest struct {
	// TaskID 是那条已完成的来源任务：成品从它的落点搬到这次选择的落点。
	TaskID    string
	Directory string
	Filename  string
	// PageURL 与 CategoryID 是这次选择的来源页面与分类；为空时沿用来源任务的。
	PageURL    string
	CategoryID string
}

// ReuseExistingFile moves an existing identical file from another directory to targetDir/targetFilename,
// cleans any duplicate stale tasks whose files do not exist, and registers/updates the file as a completed task.
func (m *Manager) ReuseExistingFile(ctx context.Context, req ReuseRequest) (*task.Task, error) {
	taskID, targetDir, targetFilename := req.TaskID, req.Directory, req.Filename
	t, err := m.store.Get(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("task not found: %w", err)
	}
	if t.Status != task.StatusCompleted {
		return nil, fmt.Errorf("task is not completed (status: %s)", t.Status)
	}

	srcPath := filepath.Join(t.Directory, t.Filename)
	if !FileExists(srcPath) {
		return nil, fmt.Errorf("source file does not exist on disk: %s", srcPath)
	}

	if targetFilename == "" {
		targetFilename = t.Filename
	}
	if targetDir == "" {
		targetDir = t.Directory
	}

	destPath := filepath.Join(targetDir, targetFilename)
	if !SamePath(srcPath, destPath) {
		if err := os.MkdirAll(targetDir, 0755); err != nil {
			return nil, fmt.Errorf("failed to create target directory: %w", err)
		}
		if err := moveFile(srcPath, destPath); err != nil {
			return nil, fmt.Errorf("failed to move file to %s: %w", destPath, err)
		}
	}

	// Clean other duplicate tasks for this URL where disk file does not exist
	if existingList, err := m.store.List(ctx); err == nil {
		for _, et := range existingList {
			if et.ID == taskID || et.URL != t.URL {
				continue
			}
			if et.Status == task.StatusDownloading || et.Status == task.StatusQueued || et.Status == task.StatusProcessing || et.Status == task.StatusCollecting {
				continue
			}
			targetFilePath := filepath.Join(et.Directory, et.Filename)
			if !FileExists(targetFilePath) {
				_ = m.Delete(ctx, et.ID)
			}
		}
	}

	t.Directory = targetDir
	t.Filename = targetFilename
	t.Status = task.StatusCompleted
	t.Downloaded = t.TotalBytes
	t.ErrorMsg = ""
	// 复用是「这次下载」的另一个出口：来源页面与分类同样要跟着这次选择走，
	// 否则列表里的来源会停留在上一处。
	if req.PageURL != "" {
		t.PageURL = req.PageURL
	}
	if req.CategoryID != "" {
		t.CategoryID = req.CategoryID
	}
	t.UpdatedAt = time.Now()

	if err := m.store.Save(ctx, t); err != nil {
		return nil, err
	}
	m.notify(t)
	return t, nil
}

// CleanMissingNumberedCopies scans tasks in dir matching the numbered copy pattern for filename
// (excluding the original base file itself). Any copy whose destination file no longer exists on disk
// (and is not actively downloading or preparing) is deleted from the task store.
// If urlStr is non-empty, only copies sharing the same URL are cleaned.
func (m *Manager) CleanMissingNumberedCopies(ctx context.Context, urlStr, dir, filename string) ([]string, error) {
	if dir == "" || filename == "" {
		return nil, nil
	}
	baseStem, ext := ExtractStemAndExt(filename)
	existingList, err := m.store.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read task list: %w", err)
	}

	var deletedIDs []string
	for _, t := range existingList {
		if !SamePath(t.Directory, dir) {
			continue
		}
		if urlStr != "" && t.URL != urlStr {
			continue
		}
		// Only check numbered copies, never touch the original task
		if _, ok := IsNumberedCopyOf(t.Filename, baseStem, ext); !ok {
			continue
		}
		// Do not delete active downloading/queued/processing tasks
		if isTaskActive(t) {
			continue
		}
		// Check if file exists on disk
		filePath := filepath.Join(t.Directory, t.Filename)
		if !FileExists(filePath) {
			if delErr := m.Delete(ctx, t.ID); delErr == nil {
				deletedIDs = append(deletedIDs, t.ID)
			}
		}
	}
	return deletedIDs, nil
}

// Occupancy 组装一份目标落点的占用判定：任务库快照取自本地存储，排队项来源由调用方补上
// （引擎不认识文件信息窗口的队列）。
//
// 任务库读不出来时按「没有记录」处理并记一条日志：命名不能因为一次读库失败就整个失败，
// 那会让窗口连一个可用的建议名字都给不出。磁盘与排队项两类来源仍然有效，判定只是少了一类。
func (m *Manager) Occupancy(ctx context.Context, reserved Reserved) Occupancy {
	existingList, err := m.store.List(ctx)
	if err != nil {
		m.log().Warn("occupancy: task list unavailable", "error", err.Error())
		return Occupancy{Reserved: reserved}
	}
	return Occupancy{Tasks: existingList, Reserved: reserved}
}

// FindDuplicateTaskWithVariant 在本地存储中查找匹配的已有任务。
// 当 variantURI 不为空（HLS 视频多清晰度）时，仅匹配同清晰度变体的历史任务；
// 若历史任务与待下载任务为不同清晰度规格，则判定为不同下载目标，不构成重复任务。
func (m *Manager) FindDuplicateTaskWithVariant(ctx context.Context, urlStr, variantURI string) (*task.Task, error) {
	if urlStr == "" {
		return nil, nil
	}
	existingList, err := m.store.List(ctx)
	if err != nil {
		return nil, err
	}
	variantURI = strings.TrimSpace(variantURI)
	for _, ext := range existingList {
		if ext.URL != urlStr {
			continue
		}
		// 若指定了目标清晰度变体
		if variantURI != "" {
			// 如果历史任务也是 HLS 且记录了变体信息，比对变体是否一致
			if ext.IsHLS() && ext.Media != nil && ext.Media.Variant.URI != "" {
				if ext.Media.Variant.URI == variantURI {
					return ext, nil
				}
				// 同 Master 链接但不同清晰度变体，跳过匹配
				continue
			}
		}
		return ext, nil
	}
	return nil, nil
}

// ConfirmRequest 是确认一条预下载任务的输入：最终落点、并发数与来源元数据。
// 页面地址与分类随确认一起写回，任务不必在建好之后再补一次。
type ConfirmRequest struct {
	TaskID     string
	Directory  string
	Filename   string
	MaxConn    int
	PageURL    string
	CategoryID string
}

// ConfirmPreDownload finalizes the save directory, filename and connection count of a task whose
// file info dialog was still open, moving any in-progress data to the confirmed destination.
func (m *Manager) ConfirmPreDownload(ctx context.Context, req ConfirmRequest) (*task.Task, error) {
	taskID, finalDir, finalFilename, maxConn := req.TaskID, req.Directory, req.Filename, req.MaxConn
	t, err := m.store.Get(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("task not found: %w", err)
	}

	if finalDir == "" {
		finalDir = t.Directory
	}
	if finalFilename == "" {
		finalFilename = t.Filename
	}

	// If name or directory changed, move files accordingly
	if finalDir != t.Directory || finalFilename != t.Filename {
		oldDest := filepath.Join(t.Directory, t.Filename)
		newDest := filepath.Join(finalDir, finalFilename)
		if err := os.MkdirAll(finalDir, 0755); err != nil {
			return nil, fmt.Errorf("failed to create target directory: %w", err)
		}

		if t.Status == task.StatusCompleted {
			if _, err := os.Stat(oldDest); err == nil {
				if err := moveFile(oldDest, newDest); err != nil {
					return nil, fmt.Errorf("failed to move completed file: %w", err)
				}
			}
		} else {
			// Stop the transfer or processing run and wait for file handles to close before moving partial data.
			m.mu.Lock()
			cancel, wasRunning := m.executingTasks[taskID]
			if cancel == nil {
				cancel, wasRunning = m.activeTasks[taskID]
			}
			delete(m.activeTasks, taskID)
			m.mu.Unlock()
			if wasRunning && cancel != nil {
				cancel()
			}
			m.waitTaskIdle(taskID, 5*time.Second)

			// The transfer goroutine persists its own pause state, so re-read before editing.
			if latest, getErr := m.store.Get(ctx, taskID); getErr == nil {
				t = latest
			}

			oldPart := m.downloader.GetPartPath(t)
			tempTask := *t
			tempTask.Directory = finalDir
			tempTask.Filename = finalFilename
			newPart := m.downloader.GetPartPath(&tempTask)
			if oldPart != newPart {
				if _, err := os.Stat(oldPart); err == nil {
					// 分片搬不过去就放弃已有进度：留在旧位置的分片与新落点的下载记录已脱节。
					if err := moveFile(oldPart, newPart); err != nil {
						_ = os.Remove(oldPart)
						t.Chunks = nil
						t.Downloaded = 0
					}
				}
				if t.IsHLS() || t.IsPairedMedia() {
					oldSegDir := segmentDirFor(oldPart)
					newSegDir := segmentDirFor(newPart)
					if oldSegDir != newSegDir {
						if _, err := os.Stat(oldSegDir); err == nil {
							if err := os.Rename(oldSegDir, newSegDir); err != nil {
								_ = os.RemoveAll(oldSegDir)
								t.Downloaded = 0
								t.SegmentsDone = 0
								t.SegmentProgress = nil
							}
						}
					}
				}
			}
			t.Status = task.StatusQueued
			t.ErrorMsg = ""
			t.Speed = 0
		}
		t.Directory = finalDir
		t.Filename = finalFilename
	}

	if maxConn > 0 {
		t.MaxConcurrency = maxConn
	}
	// 来源页面与分类随确认一起落盘：它们决定列表里的「下载来源」与后续分类归属，
	// 不该由调用方在建好任务之后再补一次写。
	if req.PageURL != "" {
		t.PageURL = req.PageURL
	}
	if req.CategoryID != "" {
		t.CategoryID = req.CategoryID
	}
	t.UpdatedAt = time.Now()
	if err := m.store.Save(ctx, t); err != nil {
		return nil, err
	}
	m.notify(t)
	m.schedule()
	return t, nil
}

// CancelPreDownload applies the cancel semantics of the file info dialog: a running transfer stops
// and stays as a paused task, a task that already finished keeps its completed state and file.
func (m *Manager) CancelPreDownload(ctx context.Context, taskID string) error {
	t, err := m.store.Get(ctx, taskID)
	if err != nil {
		return nil
	}

	if t.Status == task.StatusCompleted || t.Status == task.StatusError || t.Status == task.StatusPaused {
		return nil
	}

	if err := m.Pause(ctx, taskID); err != nil {
		return err
	}
	m.waitTaskIdle(taskID, 5*time.Second)
	return nil
}

// CheckURLConsistency decides whether an updated URL still serves the same resource, so that
// already-downloaded bytes can be reused. headers replaces the task request context when non-nil.
// Per A13 the answer is only "consistent" when identity is positively verified: size and range
// support alone cannot detect a replaced resource, so a validator (ETag, else Last-Modified) must match.
func (m *Manager) CheckURLConsistency(ctx context.Context, taskID, newURL string, headers map[string]string) (*ConsistencyResult, error) {
	t, err := m.store.Get(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("task not found: %w", err)
	}

	probeHeaders := t.RequestHeaders
	if headers != nil {
		probeHeaders = credentials.New(headers)
	}

	info, err := m.downloader.Probe(ctx, newURL, probeHeaders)
	if err != nil {
		return &ConsistencyResult{
			Consistent: false,
			Reason:     "无法连接到新链接: " + err.Error(),
		}, nil
	}

	result := &ConsistencyResult{
		TotalBytes: info.TotalBytes,
		ETag:       info.ETag,
		Resumable:  info.Resumable,
	}

	if t.TotalBytes > 0 && info.TotalBytes > 0 && t.TotalBytes != info.TotalBytes {
		result.Reason = fmt.Sprintf("文件大小不一致（原文件: %d 字节, 新链接: %d 字节）", t.TotalBytes, info.TotalBytes)
		return result, nil
	}

	if t.Downloaded > 0 && !info.Resumable {
		result.Reason = "新链接不支持断点续传 (Range 请求)"
		return result, nil
	}

	if t.Downloaded == 0 {
		// No bytes have been written yet, so there is nothing to mix: any URL is safe to adopt.
		result.Consistent = true
		return result, nil
	}

	switch {
	case t.ETag != "" && info.ETag != "":
		if t.ETag != info.ETag {
			result.Reason = fmt.Sprintf("文件版本 (ETag) 不一致（原文件: %s, 新链接: %s）", t.ETag, info.ETag)
			return result, nil
		}
	case t.LastModified != "" && info.LastModified != "":
		if t.LastModified != info.LastModified {
			result.Reason = fmt.Sprintf("文件修改时间不一致（原文件: %s, 新链接: %s）", t.LastModified, info.LastModified)
			return result, nil
		}
	default:
		// No shared validator: equal size may still be a different resource, so refuse to resume.
		result.Reason = "无法确认是同一文件（缺少 ETag 或 Last-Modified 校验信息），建议重新下载"
		return result, nil
	}

	result.Consistent = true
	return result, nil
}

// UpdateTaskURL adopts a refreshed URL and request context, then resumes the transfer so the
// confirmed-same file continues from its existing progress.
func (m *Manager) UpdateTaskURL(ctx context.Context, taskID, newURL string, headers map[string]string) (*task.Task, error) {
	wasActive := false
	m.mu.Lock()
	if _, running := m.activeTasks[taskID]; running {
		wasActive = true
	}
	m.mu.Unlock()
	if wasActive {
		return nil, ErrTaskAlreadyRunning
	}

	t, err := m.store.Get(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("task not found: %w", err)
	}

	t.URL = newURL
	if headers != nil {
		t.RequestHeaders = credentials.New(headers)
	}
	// Adopt the refreshed resource's metadata so size, resumability and validators stop describing
	// the dead link. A failed probe is not fatal here: the caller already verified the link, and the
	// transfer itself reports a real error if it cannot proceed.
	//
	// HLS 任务换链接要重新选定清晰度，认不出原来那一个就拒绝这次更新——替用户挑版本不是
	// 这里该做的事。
	if err := m.adoptNewURL(ctx, t, newURL); err != nil {
		return nil, err
	}
	t.ErrorMsg = ""
	if t.Status != task.StatusCompleted {
		t.Status = task.StatusQueued
	}
	t.UpdatedAt = time.Now()
	if err := m.store.Save(ctx, t); err != nil {
		return nil, err
	}
	m.notify(t)
	m.schedule()
	return t, nil
}

// adoptNewURL 把一次针对新链接的探测结果落进已有任务：大小、断点、校验信息，以及 HLS 来源。
//
// 换了链接就不再是同一份媒体，旧的 HLS 状态一律清掉——留着它会让任务按上一个链接选定的
// 清晰度去下载另一个版本。
func (m *Manager) adoptNewURL(ctx context.Context, t *task.Task, newURL string) error {
	previous := t.Media
	probe, _ := m.probeResource(ctx, newURL, t.RequestHeaders)
	t.URL = newURL

	t.Media = nil
	t.MediaInputs = nil
	t.TransferDone = false
	if probe == nil {
		return nil
	}
	t.TotalBytes = probe.TotalBytes
	t.Resumable = probe.Resumable
	t.ETag = probe.ETag
	t.LastModified = probe.LastModified

	if probe.HLS == nil {
		// 新链接不是清单：名字回到探测给出的那个，不再按成品规则保留 .mp4。
		if previous != nil && probe.Filename != "" {
			t.Filename = probe.Filename
		}
		return nil
	}

	// 新链接还是清单：成品名不变（仍然是处理出来的 MP4），清晰度沿用原来选定的那一个。
	t.Filename = HLSOutputName(newURL, t.Filename)
	picked, ok := reuseVariant(previous, probe.HLS.Variants)
	if !ok {
		return errors.New("新链接的清晰度清单与原来选定的对不上，请重新添加这次下载并选择清晰度")
	}
	source, err := m.resolveHLS(ctx, newURL, picked.URI, t.RequestHeaders.RawHeaders())
	if err != nil {
		return err
	}
	t.Media = source
	t.TotalBytes = source.TotalBytes
	return nil
}

// reuseVariant 在新清单里找回原来选定的清晰度。候选唯一时它本来就没有选择可做；
// 候选多于一个时只认地址完全一致的那一个，认不出来就说明该由用户重新选。
func reuseVariant(previous *hls.Source, variants []hls.Variant) (hls.Variant, bool) {
	if len(variants) == 1 {
		return variants[0], true
	}
	if previous == nil {
		return hls.Variant{}, false
	}
	for _, v := range variants {
		if v.URI == previous.Variant.URI {
			return v, true
		}
	}
	return hls.Variant{}, false
}

// ResetAndDownloadWithNewURL resets progress and downloads from scratch with new URL.
func (m *Manager) ResetAndDownloadWithNewURL(ctx context.Context, taskID, newURL string, headers map[string]string) (*task.Task, error) {
	_ = m.Pause(ctx, taskID)
	m.waitTaskIdle(taskID, 5*time.Second)
	t, err := m.store.Get(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("task not found: %w", err)
	}

	m.RemoveTaskFiles(t)

	if headers != nil {
		t.RequestHeaders = credentials.New(headers)
	}
	if err := m.adoptNewURL(ctx, t, newURL); err != nil {
		return nil, err
	}
	t.Downloaded = 0
	t.ElapsedNano = 0
	t.Chunks = nil
	t.Status = task.StatusQueued
	t.ErrorMsg = ""
	t.UpdatedAt = time.Now()
	if err := m.store.Save(ctx, t); err != nil {
		return nil, err
	}
	m.notify(t)
	m.schedule()
	return t, nil
}

// CreateRequest 是建立一条任务的全部输入：链接、落点、请求上下文、来源元数据，以及调用方
// 可能已经拿到的那份探测事实。变体收在这里，入口不必在「带不带 Headers / 带不带探测结果」
// 的几层包装之间挑一个。
type CreateRequest struct {
	URL        string
	AudioURL   string
	Directory  string
	Filename   string
	MaxConn    int
	Headers    map[string]string
	PageURL    string
	CategoryID string
	// Probe 是调用方已经得到的探测事实：文件信息窗口在登记时探到的那一份，HLS 链接还带着
	// 选定清晰度的来源。为 nil 时引擎自己探一次——手输链接与直下载入口都走这条。
	//
	// 提前下载同样是它：对话框开着时开始传输并不需要引擎换一套规则，只是调用方更早地
	// 把同一份目标交进来。
	Probe *ProbeResult
	// ProbeErr 是那次探测的失败原因。它随结果一起递进来，引擎据此决定降级排队还是留下
	// 一条看得见的失败任务（A03）。
	ProbeErr error
	// ProgressDisplay 是调用方按次给定的进度窗口展示覆盖（HTTP 直连接口的参数）。
	// 为 nil 时跟随配置中心，与从文件信息窗口创建的下载完全一致。
	ProgressDisplay *task.ProgressDisplay
}

// CreateTask 建一条任务：先挡住重复链接，再按探测事实落成一条任务并交给调度。
// 探测失败时仍然建一条可见的失败任务（A03），而不是什么都不留下。
func (m *Manager) CreateTask(ctx context.Context, req CreateRequest) (*task.Task, error) {
	urlStr, dir, filename, maxConn := req.URL, req.Directory, req.Filename, req.MaxConn
	pageURL, categoryID := req.PageURL, req.CategoryID
	creds := credentials.New(req.Headers)
	probe, probeErr := req.Probe, req.ProbeErr
	// 手输链接与直下载入口没有现成的探测结果：这里替它们探一次。探测结果与失败原因
	// 都只在「什么都没给」时才去取，调用方手上的事实一律原样使用。
	if probe == nil && probeErr == nil {
		probe, probeErr = m.probeResource(ctx, urlStr, creds)
		if probeErr == nil && probe != nil && req.AudioURL != "" && probe.HLS == nil {
			if audioProbe, audioErr := m.probeResource(ctx, req.AudioURL, creds); audioErr == nil && audioProbe != nil && probe.TotalBytes > 0 && audioProbe.TotalBytes > 0 {
				probe.TotalBytes += audioProbe.TotalBytes
			} else {
				probe.TotalBytes = -1
			}
		}
	}
	// （FindDuplicateTaskWithVariant），不另写一份「只看 URL」的口径——那会把第二个清晰度
	// 当成重复链接拒绝掉。
	variantURI := ""
	if probe != nil && probe.HLS != nil && probe.HLS.Media != nil {
		variantURI = probe.HLS.Media.Variant.URI
	}
	if dup, _ := m.FindDuplicateTaskWithVariant(ctx, urlStr, variantURI); dup != nil && dup.Status != task.StatusCompleted {
		return nil, fmt.Errorf("该下载链接已存在于任务列表中（状态：%s），请勿重复添加", dup.Status)
	}

	now := time.Now()
	if probeErr != nil {
		if errors.Is(probeErr, context.DeadlineExceeded) || errors.Is(probeErr, context.Canceled) || strings.Contains(strings.ToLower(probeErr.Error()), "deadline exceeded") {
			// 探测阶段由于网络延迟或多次重定向未能在时限内获取到元数据，
			// 但这不代表资源不存在或无法下载。降级为未知大小普通任务，进入队列调度实际下载。
			m.log().Warn("pre-download probe timed out, falling back to queued download", "url", logging.SafeURL(urlStr), "error", probeErr.Error())
			probeErr = nil
			if probe == nil {
				probe = &ProbeResult{
					URL:        urlStr,
					TotalBytes: -1,
					Filename:   extractFilenameFromURL(urlStr),
				}
			}
		} else {
			// As per A03: even if probe/network fails immediately upon manual confirmation, keep task with error
			t := &task.Task{
				ID:              nextTaskID(),
				AudioURL:        req.AudioURL,
				URL:             urlStr,
				PageURL:         pageURL,
				CategoryID:      categoryID,
				Filename:        filename,
				Directory:       dir,
				TempDir:         m.getTempDir(),
				TotalBytes:      -1,
				Status:          task.StatusError,
				FailurePhase:    task.FailurePhaseTransfer,
				ErrorMsg:        probeErr.Error(),
				MaxConcurrency:  maxConn,
				RequestHeaders:  creds,
				ProgressDisplay: req.ProgressDisplay,
				CreatedAt:       now,
				UpdatedAt:       now,
			}
			if t.Filename == "" {
				t.Filename = extractFilenameFromURL(urlStr)
			}
			if saveErr := m.store.Save(ctx, t); saveErr != nil {
				return nil, saveErr
			}
			m.notify(t)
			return t, nil
		}
	}

	// 清单还没定下要下哪一版就不能建任务：下出来的会是清单本身（只是名字被改成 .mp4），
	// 既不是用户要的成品，也永远不会成功。多清晰度时这一步该由用户选定，其余情形
	// probeResource 已经替它定好了。
	if probe.HLS != nil && probe.HLS.Media == nil {
		return nil, errors.New("这份清单还没有选定清晰度，请先选定一个")
	}

	if filename == "" {
		filename = probe.Filename
	}
	// HLS 的成品是处理出来的 MP4：无论名字从哪来（用户输入、服务器头、URL），
	// 后缀都要落在成品上，不能留下一个名字与内容不符的文件。
	if probe.HLS != nil {
		filename = HLSOutputName(urlStr, filename)
		if len(probe.HLS.Variants) > 1 && probe.HLS.Media != nil {
			filename = HLSVariantFilename(filename, probe.HLS.Media.Variant)
		}
	}
	if maxConn <= 0 {
		maxConn = m.config.DefaultConnectionsPerTask
	}

	t := &task.Task{
		ID:              nextTaskID(),
		AudioURL:        req.AudioURL,
		URL:             urlStr,
		FinalURL:        finalURLFrom("", probe),
		PageURL:         pageURL,
		CategoryID:      categoryID,
		Filename:        filename,
		Directory:       dir,
		TempDir:         m.getTempDir(),
		TotalBytes:      probe.TotalBytes,
		Downloaded:      0,
		Status:          task.StatusQueued,
		MaxConcurrency:  maxConn,
		Resumable:       probe.Resumable,
		ETag:            probe.ETag,
		LastModified:    probe.LastModified,
		RequestHeaders:  creds,
		DirectTransfer:  probe.DirectTransfer,
		ProxyAddr:       probe.ProxyAddr,
		ProgressDisplay: req.ProgressDisplay,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	// HLS 任务的总大小来自选定的清晰度：清单自己的字节数与这次下载无关。
	if probe.HLS != nil && probe.HLS.Media != nil {
		t.Media = probe.HLS.Media
		t.TotalBytes = probe.HLS.Media.TotalBytes
		if probe.HLS.Media.DirectTransfer || probe.HLS.DirectTransfer {
			t.DirectTransfer = true
			t.ProxyAddr = ""
		} else if probe.HLS.Media.ProxyAddr != "" {
			t.ProxyAddr = probe.HLS.Media.ProxyAddr
		} else if probe.HLS.ProxyAddr != "" {
			t.ProxyAddr = probe.HLS.ProxyAddr
		}
		// 不再覆盖它——同一个数值来回变只会让人以为哪里错了。
		t.Duration = probe.HLS.Media.Duration
	}
	if err := m.store.Save(ctx, t); err != nil {
		return nil, err
	}

	m.notify(t)
	m.schedule()
	return t, nil
}

// Pause stops an active or queued task, releasing slot and scheduling next.
func (m *Manager) Pause(ctx context.Context, id string) error {
	m.mu.Lock()
	// 取消句柄属于整次运行：传输结束、进入媒体处理之后它仍然在这里。
	if cancel, executing := m.executingTasks[id]; executing {
		cancel()
	}
	// 下载名额在传输结束时就该释放；暂停也立即让出，让后面的任务进来。
	delete(m.activeTasks, id)
	m.mu.Unlock()

	t, err := m.store.Get(ctx, id)
	if err != nil {
		return err
	}

	if t.Status == task.StatusCompleted {
		return nil
	}
	if t.IsBundle() && !t.Bundle.Sealed {
		return errors.New("zip 批次仍在收集成员，无需暂停")
	}

	t.Status = task.StatusPaused
	t.Speed = 0
	t.UpdatedAt = time.Now()
	_ = m.store.Save(ctx, t)
	m.notify(t)

	m.schedule()
	return nil
}

// Resume enqueues or starts a paused or errored task.
func (m *Manager) Resume(ctx context.Context, id string) error {
	t, err := m.store.Get(ctx, id)
	if err != nil {
		return err
	}

	if t.Status == task.StatusCompleted || t.Status == task.StatusDownloading || t.Status == task.StatusProcessing || t.Status == task.StatusQueued {
		return nil
	}
	// 收集中的批次没有传输可继续；它要么等 Agent 闭合，要么由用户手动打包。
	if t.IsBundle() && !t.Bundle.Sealed {
		return nil
	}
	if t.Status == task.StatusError {
		t.DirectTransfer = false
		t.ProxyAddr = ""
	}
	t.Status = task.StatusQueued
	t.ErrorMsg = ""
	t.UpdatedAt = time.Now()
	if err := m.store.Save(ctx, t); err != nil {
		return err
	}
	m.notify(t)
	m.schedule()
	return nil
}

// Retry retries a failed or paused task, restarting its transfer from the last checkpoint.
// 处理阶段失败的任务必须走 RetryProcessing：分片已就绪，重新传输既无必要也会使分片失效。
func (m *Manager) Retry(ctx context.Context, id string) error {
	t, err := m.store.Get(ctx, id)
	if err != nil {
		return err
	}
	if t.FailurePhase == task.FailurePhaseProcessing {
		return ErrProcessingRetryRequired
	}
	if t.IsBundle() {
		return m.retryBundle(ctx, t)
	}
	// 用户手动重试时，先清除上一轮失败残留的代理回退/直连标记，保证重新从首选代理开始按序轮询
	t.DirectTransfer = false
	t.ProxyAddr = ""
	// 若任务大小未知或之前失败（含尚未解析出 Media 的 HLS 任务），重试前重新探测一次元数据
	if (t.TotalBytes <= 0 || (!t.IsHLS() && looksLikePlaylist(t.URL, ""))) && t.URL != "" {
		var headers map[string]string
		if t.RequestHeaders != nil {
			headers = t.RequestHeaders.RawHeaders()
		}
		probeTimeout := 5 * time.Second
		if looksLikePlaylist(t.URL, "") {
			probeTimeout = 15 * time.Second
		}
		probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
		probe, probeErr := m.probeResource(probeCtx, t.URL, credentials.New(headers))
		cancel()
		if probeErr == nil && probe != nil {
			if probe.HLS != nil && probe.HLS.Media != nil {
				t.Media = probe.HLS.Media
				t.TotalBytes = probe.HLS.Media.TotalBytes
				t.Duration = probe.HLS.Media.Duration
				t.Filename = HLSOutputName(t.URL, t.Filename)
				if len(probe.HLS.Variants) > 1 {
					t.Filename = HLSVariantFilename(t.Filename, probe.HLS.Media.Variant)
				}
			} else if probe.TotalBytes > 0 {
				t.TotalBytes = probe.TotalBytes
				t.Resumable = probe.Resumable
			}
			if probe.FinalURL != "" && t.FinalURL == "" {
				t.FinalURL = probe.FinalURL
			}
			if probe.DirectTransfer {
				t.DirectTransfer = true
				t.ProxyAddr = ""
			} else if probe.ProxyAddr != "" {
				t.ProxyAddr = probe.ProxyAddr
			}
		} else if probeErr != nil && !t.IsHLS() && looksLikePlaylist(t.URL, "") {
			t.Status = task.StatusError
			t.FailurePhase = task.FailurePhaseTransfer
			t.ErrorMsg = probeErr.Error()
			t.UpdatedAt = time.Now()
			_ = m.store.Save(ctx, t)
			m.notify(t)
			return nil
		}
	}
	_ = m.store.Save(ctx, t)
	return m.Resume(ctx, id)
}

// RetryProcessing 重新跑一次媒体处理，复用已经落盘的分片而不是重新传输。
//
// 它不联网：清单、清晰度与分片落点都记在任务里，处理失败留下的分片也原样保留，
// 于是重试既不必再取一次清单，也不会丢掉上一次失败的原因（ADR-0004）。
func (m *Manager) RetryProcessing(ctx context.Context, id string) error {
	t, err := m.store.Get(ctx, id)
	if err != nil {
		return err
	}
	if t.FailurePhase != task.FailurePhaseProcessing {
		return ErrNotProcessingFailure
	}
	if !t.NeedsProcessing() || !t.TransferDone {
		// 没有处理阶段的任务谈不上「仅重试处理」；分片不在就不能假装它还在。
		return ErrNotProcessingFailure
	}

	t.Status = task.StatusQueued
	t.FailurePhase = task.FailurePhaseNone
	t.ErrorMsg = ""
	t.UpdatedAt = time.Now()
	if err := m.store.Save(ctx, t); err != nil {
		return err
	}
	m.notify(t)
	m.schedule()
	return nil
}

// Delete removes task from store and stops running transfer.
func (m *Manager) Delete(ctx context.Context, id string) error {
	_ = m.Pause(ctx, id)

	// zip 聚合的暂存目录是内部数据：无论用户是否勾选「删除磁盘文件」都要清掉。
	// 先等这次运行真正退出，避免迟到的成员写入把刚删掉的目录重新建出来。
	var bundleZipID string
	if t, err := m.store.Get(ctx, id); err == nil && t.IsBundle() {
		bundleZipID = t.Bundle.ZipID
		m.waitTaskIdle(id, 2*time.Second)
		m.removeBundleStaging(t)
	}

	// 先立墓碑再删库：在途的进度/收尾写库看到墓碑就不再写，
	// 否则被取消的协程会把刚删掉的任务重新插回去。
	marked := false
	m.mu.Lock()
	if _, executing := m.executingTasks[id]; executing {
		if _, exists := m.deletedTasks[id]; !exists {
			m.deletedTasks[id] = struct{}{}
			marked = true
		}
	}
	m.mu.Unlock()

	if err := m.store.Delete(ctx, id); err != nil {
		if marked {
			m.mu.Lock()
			delete(m.deletedTasks, id)
			m.mu.Unlock()
		}
		return err
	}
	if bundleZipID != "" {
		m.bundleMu.Lock()
		if m.bundleTaskIDs != nil && m.bundleTaskIDs[bundleZipID] == id {
			delete(m.bundleTaskIDs, bundleZipID)
		}
		m.bundleMu.Unlock()
	}
	m.notifyDelete(id)
	return nil
}

// DeleteMany 批量删除任务并只触发一次任务库持久化，同时正确清理运行中句柄与 zip 暂存目录。
func (m *Manager) DeleteMany(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	var bundleZipIDs []struct {
		zipID  string
		taskID string
	}
	for _, id := range ids {
		_ = m.Pause(ctx, id)
		if t, err := m.store.Get(ctx, id); err == nil && t.IsBundle() {
			bundleZipIDs = append(bundleZipIDs, struct {
				zipID  string
				taskID string
			}{zipID: t.Bundle.ZipID, taskID: id})
			m.waitTaskIdle(id, 2*time.Second)
			m.removeBundleStaging(t)
		}
	}

	var marked []string
	m.mu.Lock()
	for _, id := range ids {
		if _, executing := m.executingTasks[id]; executing {
			if _, exists := m.deletedTasks[id]; !exists {
				m.deletedTasks[id] = struct{}{}
				marked = append(marked, id)
			}
		}
	}
	m.mu.Unlock()

	if err := m.store.DeleteMany(ctx, ids); err != nil {
		if len(marked) > 0 {
			m.mu.Lock()
			for _, id := range marked {
				delete(m.deletedTasks, id)
			}
			m.mu.Unlock()
		}
		return err
	}
	if len(bundleZipIDs) > 0 {
		m.bundleMu.Lock()
		if m.bundleTaskIDs != nil {
			for _, item := range bundleZipIDs {
				if m.bundleTaskIDs[item.zipID] == item.taskID {
					delete(m.bundleTaskIDs, item.zipID)
				}
			}
		}
		m.bundleMu.Unlock()
	}
	for _, id := range ids {
		m.notifyDelete(id)
	}
	return nil
}

// List returns all tasks.
func (m *Manager) List(ctx context.Context) ([]*task.Task, error) {
	return m.store.List(ctx)
}

// SetMaxActiveTasks updates concurrency limit and triggers scheduling.
func (m *Manager) SetMaxActiveTasks(n int) {
	m.mu.Lock()
	if n > 0 {
		m.config.MaxActiveTasks = n
	}
	m.mu.Unlock()
	m.schedule()
}

// SetTempDirectory updates the configured temporary directory for downloads.
func (m *Manager) SetTempDirectory(dir string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.config.TempDirectory = dir
	if m.downloader != nil {
		m.downloader.SetTempDirectory(dir)
	}
}

// SetUseServerFileTime updates whether completed files should adopt server Last-Modified time.

// GetPartPath returns the temporary part file path for a task, delegating to downloader.
func (m *Manager) GetPartPath(t *task.Task) string {
	if m.downloader != nil {
		return m.downloader.GetPartPath(t)
	}
	return filepath.Join(t.Directory, t.Filename+".sheepget")
}

func (m *Manager) getTempDir() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.config.TempDirectory
}
func (m *Manager) SetUseServerFileTime(enabled bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.config.UseServerFileTime = enabled
	if m.downloader != nil {
		m.downloader.SetUseServerFileTime(enabled)
	}
}

// SetProxy updates the proxy configuration on the downloader.
func (m *Manager) SetProxy(mode string, customAddrs ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.downloader != nil {
		return m.downloader.SetProxy(mode, customAddrs...)
	}
	return nil
}

func (m *Manager) schedule() {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return
	}

	ctx := context.Background()
	tasks, err := m.store.List(ctx)
	if err != nil {
		return
	}

	activeCount := len(m.activeTasks)
	availableSlots := m.config.MaxActiveTasks - activeCount
	if availableSlots <= 0 {
		return
	}

	// Schedule in order of creation (queue discipline)
	for _, t := range tasks {
		if availableSlots <= 0 {
			break
		}
		if t.Status == task.StatusQueued {
			// 上一次运行（可能正在收尾媒体处理）还没退出时不能再起一份，
			// 否则同一个任务会有两个写方。
			if _, executing := m.executingTasks[t.ID]; executing {
				continue
			}
			if _, running := m.activeTasks[t.ID]; running {
				continue
			}
			taskCtx, cancel := context.WithCancel(context.Background())
			m.activeTasks[t.ID] = cancel
			m.executingTasks[t.ID] = cancel
			availableSlots--

			m.wg.Add(1)
			done := make(chan struct{})
			m.taskDone[t.ID] = done
			go func(id string, finished chan struct{}) {
				defer m.wg.Done()
				defer func() {
					m.mu.Lock()
					delete(m.executingTasks, id)
					delete(m.deletedTasks, id)
					close(finished)
					delete(m.taskDone, id)
					m.mu.Unlock()
					// 运行期间可能有人把它重新排进队列（暂停后又继续）；
					// 旧运行退出后再让调度器决定要不要起新的一份。
					m.schedule()
				}()
				m.runTask(taskCtx, id)
			}(t.ID, done)
		}
	}
}

func (m *Manager) runTask(ctx context.Context, taskID string) {
	bgCtx := context.Background()
	taskStarted := time.Now()
	t, err := m.store.Get(bgCtx, taskID)
	if err != nil {
		m.finishTask(taskID)
		return
	}

	t.Status = task.StatusDownloading
	// 本次运行重新开始，清掉上一轮遗留的失败阶段。
	t.FailurePhase = task.FailurePhaseNone
	t.UpdatedAt = time.Now()
	if m.saveIfPresent(bgCtx, t) {
		m.notify(t)
	}
	baseElapsed := t.ElapsedNano
	sink := newProgressSink(bgCtx, m, taskID, baseElapsed, taskStarted)

	// TransferDone 是「分片已经全部就绪」这一事实的记录。处理失败重试时它让任务直接进入
	// 处理阶段，不必再为取一次清单把网络走一遍（ADR-0004：两条失败路径各自恢复）。
	var transferErr error
	if !t.TransferDone {
		// 传输期间任务的可变对象只属于传输侧：交出去的是工作副本，这里手上的那份不再被改写，
		// 所有对外发布都经 sink 走副本。传输结束后以工作副本为准合并——分片进度、ETag、
		// 大小这些由传输侧写出的全部事实都在里面，因此失败与暂停路径保存的也是最新状态，
		// 断点续传不受影响。
		work := t.Clone()
		transferErr = m.runTransfer(ctx, work, sink)
		if latest, getErr := m.store.Get(bgCtx, taskID); getErr == nil {
			latestPageURL := latest.PageURL
			latestCategoryID := latest.CategoryID
			*t = *work
			if latestPageURL != "" {
				t.PageURL = latestPageURL
			}
			if latestCategoryID != "" {
				t.CategoryID = latestCategoryID
			}
		} else {
			*t = *work
		}
		if transferErr == nil {
			t.TransferDone = true
			m.saveIfPresent(bgCtx, t)
		}
	}

	// 传输一结束就释放下载名额：媒体处理不再占用它，排队中的下一个任务可以进来。
	m.finishTask(taskID)
	m.schedule()

	var processErr error
	// 已被删除的任务不再进入处理：删除是终止性的，没必要再为它生成成品。
	if transferErr == nil && t.NeedsProcessing() && !m.taskDeleted(taskID) {
		t.Status = task.StatusProcessing
		t.UpdatedAt = time.Now()
		if m.saveIfPresent(bgCtx, t) {
			m.notify(t)
		}

		processErr = m.runProcessing(ctx, t)
		if processErr == nil {
			// 成品已经生成，分片/暂存不再有任何用途。
			m.removeProcessingInputs(t)
		}
	}
	t.ElapsedNano = baseElapsed + time.Since(taskStarted).Nanoseconds()
	t.Speed = 0
	switch {
	case transferErr != nil && canceledOrPaused(transferErr, ctx):
		t.Status = task.StatusPaused
		t.FailurePhase = task.FailurePhaseNone
	case transferErr != nil && m.pausedElsewhere(bgCtx, taskID):
		// A concurrent Pause already persisted the paused state; keep it.
		t.Status = task.StatusPaused
		t.FailurePhase = task.FailurePhaseNone
	case transferErr != nil:
		t.Status = task.StatusError
		t.FailurePhase = task.FailurePhaseTransfer
		t.ErrorMsg = transferErr.Error()
	case processErr != nil && canceledOrPaused(processErr, ctx):
		// 处理中途被暂停或取消：分片原样保留，继续时从处理阶段接着走。
		t.Status = task.StatusPaused
		t.FailurePhase = task.FailurePhaseNone
	case processErr != nil && m.pausedElsewhere(bgCtx, taskID):
		t.Status = task.StatusPaused
		t.FailurePhase = task.FailurePhaseNone
	case processErr != nil && errors.Is(processErr, ErrBundleInputsMissing):
		// 打包前发现成员文件缺失：这不是打包本身的错，而是传输结果不完整。
		// 归到传输失败，界面才会给出「重试下载」而不是「重试处理」。
		t.Status = task.StatusError
		t.FailurePhase = task.FailurePhaseTransfer
		t.TransferDone = false
		t.ErrorMsg = processErr.Error()
	case processErr != nil:
		t.Status = task.StatusError
		t.FailurePhase = task.FailurePhaseProcessing
		t.ErrorMsg = processErr.Error()
	default:
		t.Status = task.StatusCompleted
		t.FailurePhase = task.FailurePhaseNone
		resolveCompletedSize(t)
		if t.TotalBytes > 0 {
			// For a known size the transfer is complete by definition; when the size was never
			// known, keep the bytes actually written instead of reporting the unknown marker.
			t.Downloaded = t.TotalBytes
		}
		t.ErrorMsg = ""
		// 文件已经落地：媒体时长从这里读，不再回头看远端。读不出来就留 0，
		// 界面按「没有时长」显示，而不是一直转圈。
		if t.Duration <= 0 {
			if seconds, ok := mediainfo.FromFile(filepath.Join(t.Directory, t.Filename)); ok {
				t.Duration = seconds
			}
		}
	}
	t.UpdatedAt = time.Now()
	saved, err := m.finalizeRun(bgCtx, t)
	if err != nil {
		m.log().Warn("task finalize failed", "task", taskID, "error", err)
	}
	if saved {
		m.notify(t)

		// 任务收尾记一行：失败了要有原因，完成了要有耗时与请求数——「是网络还是引擎」的答案就在这行。
		logFields := []any{
			"task", t.ID, "status", string(t.Status), "phase", string(t.FailurePhase),
			"bytes", t.Downloaded, "total", t.TotalBytes,
			"ms", time.Since(taskStarted).Milliseconds(), "url", logging.SafeURL(t.URL),
		}
		if t.ErrorMsg != "" {
			logFields = append(logFields, "error", t.ErrorMsg)
		}
		if t.Status == task.StatusError {
			m.log().Warn("task finished", logFields...)
		} else {
			m.log().Info("task finished", logFields...)
		}
	}

	// Free slot and promote next queued task
	m.schedule()
}

// runTransfer 执行任务的传输阶段：zip 聚合下载成员，HLS 任务下载分片，其余任务走 HTTP 传输。
// t 是这次传输的工作副本，sink 是它对外发布的唯一出口。
func (m *Manager) runTransfer(ctx context.Context, t *task.Task, sink TransferSink) error {
	if t.IsBundle() {
		return m.runBundleTransfer(ctx, t, sink)
	}
	if t.IsPairedMedia() {
		return m.runPairedMediaTransfer(ctx, t, sink)
	}
	if !t.IsHLS() {
		if looksLikePlaylist(t.EffectiveURL(), "") {
			src, err := m.resolveHLS(ctx, t.EffectiveURL(), "", t.RequestHeaders)
			if err != nil {
				return err
			}
			t.Media = src
			if src.TotalBytes > 0 {
				t.TotalBytes = src.TotalBytes
			}
			if src.Duration > 0 {
				t.Duration = src.Duration
			}
			if src.DirectTransfer {
				t.DirectTransfer = true
				t.ProxyAddr = ""
			} else if src.ProxyAddr != "" {
				t.ProxyAddr = src.ProxyAddr
			}
		} else {
			return m.downloader.Download(ctx, t, sink)
		}
	}
	inputs, err := m.runHLSTransfer(ctx, t, sink)
	if err != nil {
		return err
	}
	t.MediaInputs = inputs
	return nil
}

// runProcessing 执行传输之后的处理阶段：zip 聚合打包成品，HLS 合并音视频。
func (m *Manager) runProcessing(ctx context.Context, t *task.Task) error {
	if t.IsBundle() {
		return m.runBundlePackaging(ctx, t)
	}
	if t.IsPairedMedia() {
		return m.runPairedMediaProcessing(ctx, t)
	}
	return m.runMediaProcessing(ctx, t)
}

// removeProcessingInputs 在成品生成成功后清理处理阶段的输入。
func (m *Manager) removeProcessingInputs(t *task.Task) {
	if t.IsBundle() {
		m.removeBundleStaging(t)
		return
	}
	m.removeSegmentDir(t)
}

// canceledOrPaused 判断一次失败是不是这次运行的上下文被取消（暂停或退出）导致的。
func canceledOrPaused(err error, ctx context.Context) bool {
	return errors.Is(err, context.Canceled) || ctx.Err() != nil
}

// pausedElsewhere 判断任务是否已被别的路径（例如并发到达的暂停操作）置为暂停。
func (m *Manager) pausedElsewhere(ctx context.Context, taskID string) bool {
	latest, err := m.store.Get(ctx, taskID)
	return err == nil && latest.Status == task.StatusPaused
}

// taskDeleted 报告这次运行是否已经被用户删除。删除是终止性的：
// 在途的进度与收尾都不能再把任务写回存储或推给界面。
func (m *Manager) taskDeleted(taskID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, deleted := m.deletedTasks[taskID]
	return deleted
}

// saveIfPresent 只在任务仍然存在时写库。传输/处理期间的中间状态不属于「创建」，
// 任务被删除后不能因为一次迟到的写入复活。
func (m *Manager) saveIfPresent(ctx context.Context, t *task.Task) bool {
	if m.taskDeleted(t.ID) {
		return false
	}
	if _, err := m.store.Get(ctx, t.ID); err != nil {
		return false
	}
	if err := m.store.Save(ctx, t); err != nil {
		m.log().Warn("task save failed", "task", t.ID, "error", err)
		return false
	}
	return true
}

// resolveCompletedSize 用成品的真实字节数补齐任务大小。
//
// 传输阶段没能确定总大小的任务（HLS 逐分片探测超时、批次里有未知成员）完成时不应该
// 继续停留在「未知大小」：成品已经落盘，大小就是磁盘上的事实。只有连成品都读不到时
// 才保持未知，界面据此继续显示「未知大小」而不是编一个数值。
func resolveCompletedSize(t *task.Task) {
	if t == nil || t.TotalBytes > 0 {
		return
	}
	info, err := os.Stat(filepath.Join(t.Directory, t.Filename))
	if err != nil || info.IsDir() || info.Size() <= 0 {
		return
	}
	t.TotalBytes = info.Size()
}

// finalizeRun 把一次运行的最终结果写回存储。
//
// 运行期间用户可能已经暂停、继续或删除这个任务：
//   - 删除是终止性的，不写；
//   - 暂停/继续是用户意图，本次运行的结果不能把它覆盖成完成或失败。
func (m *Manager) finalizeRun(ctx context.Context, t *task.Task) (bool, error) {
	if m.taskDeleted(t.ID) {
		return false, nil
	}
	latest, err := m.store.Get(ctx, t.ID)
	if errors.Is(err, task.ErrTaskNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if (latest.Status == task.StatusPaused || latest.Status == task.StatusQueued) &&
		t.Status != latest.Status {
		t.Status = latest.Status
		t.FailurePhase = latest.FailurePhase
		t.ErrorMsg = latest.ErrorMsg
	}
	if err := m.store.Save(ctx, t); err != nil {
		return false, err
	}
	return true, nil
}

func (m *Manager) finishTask(taskID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.activeTasks, taskID)
}

// Close stops the manager and cancels all running tasks.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	// 处理阶段已经不在 activeTasks 里，但它的取消句柄还在 executingTasks。
	for _, cancel := range m.executingTasks {
		cancel()
	}
	for _, cancel := range m.activeTasks {
		cancel()
	}
	m.activeTasks = make(map[string]context.CancelFunc)
	m.executingTasks = make(map[string]context.CancelFunc)
	m.deletedTasks = make(map[string]struct{})
	m.mu.Unlock()
	m.wg.Wait()
}
