package engine

import (
	"context"
	"sync"
	"time"

	"sheep-get/internal/task"
)

const (
	// progressPublishInterval 是界面刷新节流：约 16 FPS，足够让进度条与排序动画平滑。
	progressPublishInterval = 60 * time.Millisecond
	// progressSaveInterval / progressSaveBytes 是落盘节流：两次写盘至少间隔 500ms，且至少攒够
	// 1MB 才值得写。前者限制写盘频率（高速下载不必每个发布窗口都重写全库），后者限制写入放大
	// （慢速下载不必为几百 KB 重写一遍全部任务）。
	progressSaveInterval = 500 * time.Millisecond
	progressSaveBytes    = 1 << 20
	// speedWindow 是速度结算的时间窗口：速率按「这段时间里发布的字节 / 实际经过的时间」折算。
	// HLS 分片按整片完成才汇报进度，慢链路上两片之间可能隔好几秒；若按固定的 1 秒时间桶清零，
	// 这些分片永远落不进同一桶，界面上整段下载都没有速度可显示。窗口以时间而非固定桶衡量，
	// 跨多秒的一次汇报同样得到正确的平均速率。
	speedWindow = 1 * time.Second
)

// speedMeter 把相邻两次进度发布之间的字节差折算成每秒速率。
// 它只由持有该计量器的发布路径在锁内调用，因此内部不需要额外同步。
type speedMeter struct {
	windowStart time.Time
	windowBytes int64
	rate        int64
}

// observe 记入 delta 字节，并在距上次结算满一个窗口时更新速率。
// 不足一个窗口时沿用上一次结算的速率，避免 60ms 一次的发布把数字抖成噪声。
func (s *speedMeter) observe(now time.Time, delta int64) int64 {
	if delta > 0 {
		s.windowBytes += delta
	}
	if s.windowStart.IsZero() {
		s.windowStart = now
		return s.rate
	}
	if elapsed := now.Sub(s.windowStart); elapsed >= speedWindow {
		s.rate = int64(float64(s.windowBytes) / elapsed.Seconds())
		s.windowStart = now
		s.windowBytes = 0
	}
	return s.rate
}

// progressSink 是传输期间对外发布的唯一出口。
//
// 传输侧持有正在被改写的任务对象，外部只应该看到一份此后不会再变的副本，因此这里只做两件事：
// 按节流回答「此刻要不要一份快照」，以及把收到的副本落盘并广播。速度同样由这条发布路径自己
// 结算：把相邻两次已发布字节数的差值折算成每秒速率，不再依赖另一条定时器在任务之间搬运样本，
// 于是每个事件携带的都是发布这一刻的真实速率。
//
// 两件事分属两段：WantsSnapshot 在传输侧的一致性锁内被调用（分片路径是 coord.mu），因此只做
// 短临界区的记账；PublishSnapshot 要做全量 JSON 落盘与监听者回调，分片路径必须把它留在
// coord.mu 之外——副本在锁内取走，发布在解锁之后。
type progressSink struct {
	manager     *Manager
	ctx         context.Context
	taskID      string
	baseElapsed int64     // 本轮运行启动前已累计的耗时（纳秒）
	runStarted  time.Time // 本轮运行开始的时刻

	mu             sync.Mutex
	published      int64      // 已发布的字节数：速度采样与节流都以它为基准
	speed          speedMeter // 已发布字节数随时间折算出的速率
	lastPublish    time.Time  // 上一次预约发布窗口的时刻
	lastSave       time.Time  // 上一次落盘的时刻
	lastSavedBytes int64      // 上一次落盘时的字节数：1MB 门槛按「距上次落盘」计，不是按单个发布窗口
}

func newProgressSink(ctx context.Context, m *Manager, taskID string, baseElapsed int64, runStarted time.Time) *progressSink {
	return &progressSink{
		manager:     m,
		ctx:         ctx,
		taskID:      taskID,
		baseElapsed: baseElapsed,
		runStarted:  runStarted,
	}
}

// WantsSnapshot 报告此刻是否需要一份快照，并在肯定答复时预约这一帧：它会被多个分片工作协程
// 并发调用，只有第一个得到 true，其余在下一个发布窗口再问。
func (s *progressSink) WantsSnapshot() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.lastPublish) < progressPublishInterval {
		return false
	}
	s.lastPublish = time.Now()
	return true
}

// PublishSnapshot 落盘并广播一份自有副本。
func (s *progressSink) PublishSnapshot(snapshot *task.Task) {
	if snapshot == nil || s.manager.taskDeleted(s.taskID) {
		return
	}

	s.mu.Lock()
	if snapshot.Downloaded < s.published {
		// 并发工作协程的副本可能后到；落后的那一份不再发布，界面进度不会往回退。
		s.mu.Unlock()
		return
	}
	delta := snapshot.Downloaded - s.published
	s.published = snapshot.Downloaded
	speed := s.speed.observe(time.Now(), delta)
	// 1MB 门槛按「距上次落盘」的字节数算：delta 只是这一个发布窗口（60ms）的量，用它判断会在
	// 高速链路上让每个窗口都触发一次全库重写。
	dueSave := s.lastSave.IsZero() ||
		(time.Since(s.lastSave) >= progressSaveInterval &&
			snapshot.Downloaded-s.lastSavedBytes >= progressSaveBytes)
	if dueSave {
		s.lastSave = time.Now()
		s.lastSavedBytes = snapshot.Downloaded
	}
	s.mu.Unlock()

	if !s.runStarted.IsZero() {
		snapshot.ElapsedNano = s.baseElapsed + time.Since(s.runStarted).Nanoseconds()
	}
	snapshot.Speed = speed

	m := s.manager
	if dueSave && !m.taskDeleted(s.taskID) {
		_ = m.store.Save(s.ctx, snapshot)
	}
	// 删除是终止性的：在途的快照不能把已经删掉的任务重新推回界面。
	if m.taskDeleted(s.taskID) {
		return
	}
	// 这份快照从传输侧交出来之后就没有第二个写方了，可以直接发布，不必再拷一次。
	m.notifyPayload(snapshot)
}
