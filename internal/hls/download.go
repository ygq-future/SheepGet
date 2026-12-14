package hls

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sheep-get/internal/atomicfile"
	"sheep-get/internal/credentials"
	"sheep-get/internal/logging"
	"sheep-get/internal/ratelimit"
	"sheep-get/internal/stallwatch"
)

const (
	// segmentFetchAttempts 是单个分片的下载尝试次数（含首次）。分片重试之间通过指数退避等待，
	// 给瞬态网络抖动或服务端 429/503 限流留出恢复窗口，消除 0 延迟紧循环。
	segmentFetchAttempts      = 3
	defaultSegmentConcurrency = 8

	segmentRetryMaxDelay = 5 * time.Second
	segmentRetryMaxShift = 5
	// segmentProgressInterval 是分片下载期间进度回调的节奏：200ms 足够让速度与格子平滑走动，
	// 又不至于把整份任务快照按 60ms 的频率往界面推。
	segmentProgressInterval = 200 * time.Millisecond
	flowControlCooldown     = 1 * time.Second
	successesPerScaleUp     = 4
)

// requestTimeout 是单次 HLS 请求（清单、密钥、分片、大小探测）愿意等一个响应的上限。
// 下载器的 HTTP 客户端整体超时是 0——大文件的传输不该有总时长限制；但 HLS 的每个请求都
// 小而独立，服务器在响应中途停住时，没有这个上限一次卡住就会挂住整个任务：8 个分片
// worker 全部停在半截响应上，进度既不前进也不报错。到点按失败处理，fetchSegment 的
// 既有重试会再试，最终把错误报给界面，而不是让任务永远停在 0%。
// 用 var 而非 const 是为了测试能把等它超时的用例跑到毫秒级。
var requestTimeout = 45 * time.Second

// idleTimeout 是「连续这么久没有读到任何字节」的判定上限。总超时兜住整个响应的时长，
// 但大分片在慢速服务器上合法地传输很久，一刀切的总超时会误杀慢而不死的下载；
// 停摆连接的特征是字节完全停止，15 秒静默就能判定，不必等总超时。
var idleTimeout = 15 * time.Second

// ErrStalled 表示响应在读取途中停摆：连续 idleTimeout 没有任何字节到达。
// 判定本身在 internal/stallwatch：引擎的 HTTP 传输与这里的每个请求用同一套看门狗，
// 语义（停摆 ≠ 取消）因此只有一处定义。
var ErrStalled = stallwatch.ErrStalled
var segmentRetryBaseDelay = 200 * time.Millisecond

// SetRetryBaseDelayForTest 供测试把分片重试的基础退避调小，避免等待真实数百毫秒耗时。
func SetRetryBaseDelayForTest(d time.Duration) (restore func()) {
	old := segmentRetryBaseDelay
	segmentRetryBaseDelay = d
	return func() { segmentRetryBaseDelay = old }
}

func segmentRetryBackoff(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if attempt > segmentRetryMaxShift {
		attempt = segmentRetryMaxShift
	}
	delay := segmentRetryBaseDelay << attempt
	if delay > segmentRetryMaxDelay {
		return segmentRetryMaxDelay
	}
	return delay
}

// statusError 是服务器返回 4xx/5xx 的错误。4xx 大多是防盗链令牌失效或地址过期，
// 重试三次也不会变；fetchSegment 对它们不再重试，尽快把真实原因亮给用户。
type statusError struct {
	code   int
	status string
}

func (e *statusError) Error() string { return "服务器返回 " + e.status }

// isFatalSegmentError 判断分片下载错误是否属于重试也不会改变结果的致命错误（如 404/403/401 等确定性客户端错误）。
// 408 请求超时与 429 限流属于瞬态/流控异常，允许退避重试。
func isFatalSegmentError(err error) bool {
	var se *statusError
	if errors.As(err, &se) {
		if se.code == http.StatusRequestTimeout || se.code == http.StatusTooManyRequests {
			return false
		}
		return se.code >= 400 && se.code < 500
	}
	return false
}

// drainAndClose 抽干残留的少量响应体字节后关闭，以确保底层 HTTP/1.1 Keep-Alive 连接能安全归还至连接池复用。
func drainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.CopyN(io.Discard, body, 64*1024)
	_ = body.Close()
}

// IsStaleKeepAliveError 识别长周期 HTTP/HLS 传输中复用空闲 Keep-Alive 连接时对端恰好关闭连接产生的瞬态错误
// （如 EOF、connection reset by peer、broken pipe、server closed idle connection）。
// 遇到此类半开连接错误时，驱逐连接池中的陈旧空闲连接并立即自愈重发请求，避免消耗分片重试配额。
func IsStaleKeepAliveError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrStalled) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, token := range []string{
		"eof",
		"server closed idle connection",
		"connection reset by peer",
		"wsarecv",
		"wsasend",
		"forcibly closed",
		"broken pipe",
		"use of closed network connection",
	} {
		if strings.Contains(msg, token) {
			return true
		}
	}
	return false
}

// segmentFlowGate 管理 HLS 分片下载的自适应并发窗口。
// 当遇到 429/503 或连接异常时自动收缩并发上限，平稳完成分片后逐步恢复至任务配置的上限。
type segmentFlowGate struct {
	mu           sync.Mutex
	cond         *sync.Cond
	maxLimit     int
	currentLimit int
	active       int
	successCount int
	failStreak   int
	lastBackoff  time.Time
	closed       bool
}

func newSegmentFlowGate(maxLimit int) *segmentFlowGate {
	if maxLimit < 1 {
		maxLimit = 1
	}
	g := &segmentFlowGate{
		maxLimit:     maxLimit,
		currentLimit: maxLimit,
	}
	g.cond = sync.NewCond(&g.mu)
	return g
}

func (g *segmentFlowGate) acquire(ctx context.Context) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for !g.closed && ctx.Err() == nil && g.active >= g.currentLimit {
		g.cond.Wait()
	}
	if g.closed || ctx.Err() != nil {
		return false
	}
	g.active++
	return true
}

func (g *segmentFlowGate) release() {
	g.mu.Lock()
	g.active--
	g.cond.Broadcast()
	g.mu.Unlock()
}

func (g *segmentFlowGate) close() {
	g.mu.Lock()
	g.closed = true
	g.cond.Broadcast()
	g.mu.Unlock()
}

func (g *segmentFlowGate) onFailure(err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	g.failStreak++
	var se *statusError
	isRateLimit := errors.As(err, &se) && (se.code == http.StatusTooManyRequests || se.code == http.StatusServiceUnavailable)
	if isRateLimit || g.failStreak >= 2 || (!g.lastBackoff.IsZero() && now.Sub(g.lastBackoff) < flowControlCooldown) {
		if g.currentLimit > 1 {
			g.currentLimit--
		}
	}
	g.lastBackoff = now
	g.successCount = 0
}

func (g *segmentFlowGate) onSuccess() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.failStreak = 0
	if g.currentLimit >= g.maxLimit {
		return
	}
	if !g.lastBackoff.IsZero() && time.Since(g.lastBackoff) < flowControlCooldown {
		return
	}
	g.successCount++
	if g.successCount >= successesPerScaleUp {
		g.successCount = 0
		g.currentLimit++
		if g.currentLimit > g.maxLimit {
			g.currentLimit = g.maxLimit
		}
		g.cond.Broadcast()
	}
}

// yield 在退避期间让出并发名额：源站限流时占着名额重试，只会让其他分片继续撞上 429，
// 收缩后的上限也就永远落不了地。退避结束（或 ctx 取消、gate 关闭）后名额会重新计回，
// 调用方的 release 因此仍然只需调用一次。返回错误表示这次重试不应继续。
func (g *segmentFlowGate) yield(ctx context.Context, delay time.Duration) error {
	g.mu.Lock()
	g.active--
	g.cond.Broadcast()
	g.mu.Unlock()

	select {
	case <-time.After(delay):
	case <-ctx.Done():
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	for !g.closed && ctx.Err() == nil && g.active >= g.currentLimit {
		g.cond.Wait()
	}
	g.active++
	if err := ctx.Err(); err != nil {
		return err
	}
	if g.closed {
		return context.Canceled
	}
	return nil
}

// withRequestTimeout 给一次 HLS 请求套上单次超时。调用方负责在函数体里用它返回的 ctx
// 发起请求并读完全部响应体——超时一旦到期，ctx 取消会同时打断读取中的 body。
func withRequestTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, requestTimeout)
}

// SetRequestTimeoutForTest 供测试把单次请求超时调到毫秒级（否则「服务器停住」的用例
// 要等 45 秒）。返回恢复函数，测试用 defer 恢复。
func SetRequestTimeoutForTest(d time.Duration) (restore func()) {
	old := requestTimeout
	requestTimeout = d
	return func() { requestTimeout = old }
}

// IdleTimeout 返回当前的空闲判定上限。测试用它保存旧值，以便恢复。
func IdleTimeout() time.Duration { return idleTimeout }

// SetIdleTimeoutForTest 供测试把空闲判定调到毫秒级。
func SetIdleTimeoutForTest(d time.Duration) { idleTimeout = d }

// stallWatch 给一次请求挂上看门狗：从发请求到读完响应体，连续 idleTimeout 没有字节到达就
// 取消这次请求。空闲判定本身在 internal/stallwatch——引擎的普通 HTTP 传输用的是同一套。
func stallWatch(ctx context.Context) (context.Context, *stallwatch.Watch) {
	return stallwatch.New(ctx, idleTimeout)
}

// Inputs 是一次传输已经落盘的输入：初始化片段与按播放顺序排列的媒体分片。
//
// 存的是分片目录内的文件名而不是绝对路径：这份输入要随任务一起持久化，重启、换临时目录、
// 换机器之后仍然对得上（见 Paths）。
type Inputs struct {
	Init     []string `json:"init,omitempty"`
	Segments []string `json:"segments"`
}

// Paths 把输入展开成 Media Processor 需要的绝对路径。
func (in *Inputs) Paths(dir string) (initPaths, segmentPaths []string) {
	if in == nil {
		return nil, nil
	}
	for _, name := range in.Init {
		initPaths = append(initPaths, filepath.Join(dir, name))
	}
	for _, name := range in.Segments {
		segmentPaths = append(segmentPaths, filepath.Join(dir, name))
	}
	return initPaths, segmentPaths
}

// Progress 是一次分片下载进度回调的内容。
type Progress struct {
	// Downloaded 是已落盘字节总量，包含进行中分片已经写入的部分；续传起点也计入。
	Downloaded int64
	// Completed / TotalCount 是已完成分片数与分片总数。
	Completed, TotalCount int
	// CompletedIndices 是自上一次回调以来新完成的分片序号（续传时第一次回调会一次带出磁盘上已有的
	// 分片）。它只在本次回调内有效，调用方要留存就自己复制：这样每个分片完成都不必复制整张位图，
	// 分片数上千时进度汇报仍然是 O(1)。
	CompletedIndices []int
	// SegmentRatios 是每个分片已完成的比例（0..1），只在本次回调内有效。
	// 字节按流写入时持续更新，界面上正在下载的那几格因此能逐格填充，而不是整片落盘才跳一格。
	SegmentRatios []float64
}

type ProgressFunc func(Progress)

// FallbackTarget 描述主客户端失效时的一个有序备用传输通道（下一个自定义代理或最终直连）。
type FallbackTarget struct {
	Client         *http.Client
	ProxyAddr      string
	DirectTransfer bool
}

// Fetcher 负责抓取清单、密钥与分片，始终带着任务的请求上下文（Referer/Cookie 等）。
// 当配置了 fallbackTargets（例如自定义多代理列表与直连客户端）且主客户端因网络/代理故障请求失败时，
// 自动按顺序依次尝试备用客户端，一旦连通即切换主客户端并触发回调。
//
// 「故障」不只包括请求阶段：服务器发出响应头之后在响应体中途停摆同样会让分片下载卡死。
// 这类失败发生在 doWithFallback 返回之后，由分片重试循环带着响应所属的 targetGen 回来
// 调用 failoverFromBodyFailure，走同一条回退链——否则 8 个 worker 会在同一个坏代理上
// 把重试次数耗尽，备用的代理与直连永远不会被尝试。
type keyFetchCall struct {
	done chan struct{}
	key  []byte
	gen  uint64
	err  error
}

type Fetcher struct {
	client          *http.Client
	fallbackTargets []FallbackTarget
	fallbackCursor  int
	targetGen       uint64
	onTargetSwitch  func(FallbackTarget)
	switchedTarget  *FallbackTarget
	creds           credentials.RequestCredentials
	userAgt         string
	mu              sync.Mutex
	keys            map[string][]byte
	keyInFlight     map[string]*keyFetchCall
	limiter         *ratelimit.Limiter
}

// NewFetcher 构造一个属于某次任务的抓取器。creds 是这次请求的上下文（Referer/Cookie 等），
// 清单、密钥与分片都必须带着它——需要登录或防盗链的站点的分片只有带上才取得到。
func NewFetcher(client *http.Client, creds credentials.RequestCredentials) *Fetcher {
	if client == nil {
		client = http.DefaultClient
	}
	return &Fetcher{
		client:      client,
		targetGen:   1,
		creds:       creds,
		userAgt:     "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36",
		keys:        make(map[string][]byte),
		keyInFlight: make(map[string]*keyFetchCall),
	}
}

// WithFallback 配置主客户端请求失败时的单一备用客户端（如直连客户端）及切换成功回调。
func (f *Fetcher) WithFallback(fallback *http.Client, onFallback func()) *Fetcher {
	if fallback == nil {
		f.mu.Lock()
		f.fallbackTargets = nil
		f.fallbackCursor = 0
		f.onTargetSwitch = nil
		f.mu.Unlock()
		return f
	}
	return f.WithFallbackChain([]FallbackTarget{
		{Client: fallback, DirectTransfer: true},
	}, func(FallbackTarget) {
		if onFallback != nil {
			onFallback()
		}
	})
}

// WithLimiter 挂载全局带宽速率限制器。
func (f *Fetcher) WithLimiter(lim *ratelimit.Limiter) *Fetcher {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.limiter = lim
	return f
}

// WithFallbackChain 配置主客户端故障时的有序备用通道链（依次尝试后续自定义代理，最终尝试直连）。
func (f *Fetcher) WithFallbackChain(targets []FallbackTarget, onSwitch func(FallbackTarget)) *Fetcher {
	f.mu.Lock()
	defer f.mu.Unlock()
	valid := make([]FallbackTarget, 0, len(targets))
	for _, t := range targets {
		if t.Client != nil {
			valid = append(valid, t)
		}
	}
	f.fallbackTargets = valid
	f.fallbackCursor = 0
	f.onTargetSwitch = onSwitch
	return f
}

// UsedFallback 报告该抓取器在运行期间是否因主客户端故障切换到了直连备用通道。
func (f *Fetcher) UsedFallback() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.switchedTarget != nil && f.switchedTarget.DirectTransfer
}

// SwitchedProxyAddr 返回抓取器在故障回退期间锁定到的备用自定义代理地址（若未切换或已切至直连则返回空）。
func (f *Fetcher) SwitchedProxyAddr() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.switchedTarget == nil || f.switchedTarget.DirectTransfer {
		return ""
	}
	return f.switchedTarget.ProxyAddr
}

func (f *Fetcher) activeClient() *http.Client {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.client
}

// doWithFallback 发起一次请求，主通道失败时沿回退链选择可用通道。它不追踪响应体归属，
// 供清单与 HEAD 探测这类整块读取的调用方使用；分片路径用 doWithFallbackTracked。
func (f *Fetcher) doWithFallback(ctx context.Context, buildReq func() (*http.Request, error)) (*http.Response, error) {
	resp, _, err := f.doWithFallbackTracked(ctx, buildReq)
	return resp, err
}

// doWithFallbackTracked 与 doWithFallback 相同，但额外返回这次响应所属通道的 targetGen。
// 响应体读取失败时，调用方用它判断自己是不是最后一个发现停摆的人：并发分片同时停摆时，
// 只有通道代号仍等于当前值的那一个推进回退链，其余直接在新通道上重试，不能越级跳过可用代理。
func (f *Fetcher) doWithFallbackTracked(ctx context.Context, buildReq func() (*http.Request, error)) (*http.Response, uint64, error) {
	req, err := buildReq()
	if err != nil {
		return nil, 0, err
	}

	f.mu.Lock()
	client := f.client
	gen := f.targetGen
	targets := append([]FallbackTarget(nil), f.fallbackTargets...)
	cursor := f.fallbackCursor
	f.mu.Unlock()

	resp, err := client.Do(req)
	// P2-2: 若因复用连接池中的半开/空闲过期连接（对端已关闭 Keep-Alive）导致首次 Do 立即报错，
	// 立即清理陈旧空闲连接并透明重试一次新建连接，实现长周期连接关闭自愈。
	if err != nil && ctx.Err() == nil && IsStaleKeepAliveError(err) {
		client.CloseIdleConnections()
		if retryReq, rErr := buildReq(); rErr == nil {
			resp, err = client.Do(retryReq)
		}
	}
	if err == nil && resp.StatusCode != http.StatusBadGateway && resp.StatusCode != http.StatusGatewayTimeout {
		return resp, gen, nil
	}

	if cursor >= len(targets) || ctx.Err() != nil {
		return resp, gen, err
	}

	// 记录主客户端返回的网关错误（如 502/504），并关闭旧响应体，以便回退失败时不会返回 (nil, nil) 或已关闭的 resp。
	primaryErr := err
	if primaryErr == nil && resp != nil {
		primaryErr = &statusError{code: resp.StatusCode, status: resp.Status}
	}
	if resp != nil && resp.Body != nil {
		drainAndClose(resp.Body)
	}

	var last4xxResp *http.Response
	for idx := cursor; idx < len(targets); idx++ {
		if ctx.Err() != nil {
			break
		}
		target := targets[idx]
		fbReq, fbReqErr := buildReq()
		if fbReqErr != nil {
			if last4xxResp != nil && last4xxResp.Body != nil {
				drainAndClose(last4xxResp.Body)
			}
			return nil, gen, primaryErr
		}
		fbResp, fbErr := target.Client.Do(fbReq)
		if fbErr != nil {
			continue
		}
		if fbResp.StatusCode == http.StatusBadGateway || fbResp.StatusCode == http.StatusGatewayTimeout {
			drainAndClose(fbResp.Body)
			continue
		}
		if fbResp.StatusCode >= 400 {
			if err != nil {
				drainAndClose(fbResp.Body)
				continue
			}
			if last4xxResp != nil && last4xxResp.Body != nil {
				drainAndClose(last4xxResp.Body)
			}
			last4xxResp = fbResp
			continue
		}

		if last4xxResp != nil && last4xxResp.Body != nil {
			drainAndClose(last4xxResp.Body)
		}
		chosen := target
		f.mu.Lock()
		// 并发分片可能已经推进到更远的通道：只前进不后退，否则一个迟到的成功响应
		// 会把已经切到直连的状态又改回坏代理。
		adopt := idx+1 > f.fallbackCursor
		if adopt {
			f.fallbackCursor = idx + 1
			f.client = chosen.Client
			f.targetGen++
			f.switchedTarget = &chosen
			gen = f.targetGen
		}
		onSwitch := f.onTargetSwitch
		f.mu.Unlock()
		if adopt && onSwitch != nil {
			onSwitch(chosen)
		}
		return fbResp, gen, nil
	}

	if last4xxResp != nil {
		return last4xxResp, gen, nil
	}
	return nil, gen, primaryErr
}

// failoverFromBodyFailure 处理「响应头已到达、响应体在传输途中停摆」的回退。
//
// 返回 true 表示这次失败已由通道切换处置：调用方应立即用当前客户端重新抓取整个分片，
// 不消耗常规重试配额，也不做退避——换一条通道本身就是补救。gen 是该响应所属通道的代号；
// 若并发分片已经推进过回退链，这里只返回 true 让它用新通道重试，不再重复推进，
// 避免两个同时停摆的 worker 把可用的中间代理一起跳过。
func (f *Fetcher) failoverFromBodyFailure(gen uint64) bool {
	f.mu.Lock()
	if gen == 0 {
		gen = f.targetGen
	}
	if gen != f.targetGen {
		f.mu.Unlock()
		return true
	}
	if f.fallbackCursor >= len(f.fallbackTargets) {
		f.mu.Unlock()
		return false
	}
	chosen := f.fallbackTargets[f.fallbackCursor]
	f.fallbackCursor++
	f.client = chosen.Client
	f.targetGen++
	f.switchedTarget = &chosen
	onSwitch := f.onTargetSwitch
	f.mu.Unlock()
	if onSwitch != nil {
		onSwitch(chosen)
	}
	return true
}

// GetText 抓取一份文本清单（主清单或媒体清单）。
func (f *Fetcher) GetText(ctx context.Context, rawURL string) ([]byte, error) {
	ctx, cancel := withRequestTimeout(ctx)
	defer cancel()
	resp, err := f.do(ctx, rawURL, 0, 0)
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)
	return io.ReadAll(resp.Body)
}

// Download 把媒体清单里的全部分片下载到 dir，返回交给 Media Processor 的输入。
//
// 断点续传按分片粒度实现：分片先写 .part 再改名，因此「目标文件存在」等价于
// 「这个分片已完整落盘」。暂停后继续、处理失败重试、重启后继续都只补缺失的分片。
func (f *Fetcher) Download(ctx context.Context, pl *MediaPlaylist, dir string, concurrency int, onProgress ProgressFunc) (*Inputs, error) {
	return f.DownloadWithPrefix(ctx, pl, dir, "", concurrency, onProgress)
}

// segmentProgress 是分片下载的进度记账：完成位图、已下载字节、完成计数，以及「自上次回调
// 以来」完成的分片序号。
//
// 增量而不是整张位图是这条路径保持 O(1) 的关键：每个分片完成都复制一遍位图，会让数千分片的
// 清单在进度汇报上付出平方级的分配。需要留存的调用方（任务快照）按自己的节流复制一次。
type segmentProgress struct {
	done        []bool
	downloaded  int64
	completed   int
	sinceReport []int
}

func newSegmentProgress(segments int) *segmentProgress {
	return &segmentProgress{
		done:        make([]bool, segments),
		sinceReport: make([]int, 0, min(segments, 64)),
	}
}

// markComplete 记下一个分片完成。续传时磁盘上已有的分片同样走这里，只是大小为文件大小。
func (p *segmentProgress) markComplete(index int, size int64) {
	p.done[index] = true
	p.downloaded += size
	p.completed++
	p.sinceReport = append(p.sinceReport, index)
}

// delta 返回自上次 resetDelta 以来完成的分片序号。调用方只能在本次回调内读它。
func (p *segmentProgress) delta() []int { return p.sinceReport }

func (p *segmentProgress) resetDelta() { p.sinceReport = p.sinceReport[:0] }

// segmentMeter 是一个分片的字节计量器：已写入字节与响应头给出的分片大小。
// 写入发生在分片工作协程（io.Copy 的每一块），读取发生在进度回调，因此用原子量。
type segmentMeter struct {
	written atomic.Int64
	size    atomic.Int64
}

// recordSize 记下分片的期望大小：清单给了字节范围就用它，否则用响应头。
func (m *segmentMeter) recordSize(seg Segment, resp *http.Response) {
	if seg.RangeLength > 0 {
		m.size.Store(seg.RangeLength)
		return
	}
	if n, err := strconv.ParseInt(strings.TrimSpace(resp.Header.Get("Content-Length")), 10, 64); err == nil && n > 0 {
		m.size.Store(n)
	}
}

// ratio 返回这个分片已完成的比例。大小未知（服务端没有给出长度）时只能等整片落盘。
func (m *segmentMeter) ratio() float64 {
	size := m.size.Load()
	if size <= 0 {
		return 0
	}
	return math.Min(1, float64(m.written.Load())/float64(size))
}

// progressWriter 把落盘字节累加进分片计量器，让进行中的分片也能被统计。
type progressWriter struct {
	file  io.Writer
	meter *segmentMeter
}

func (w progressWriter) Write(p []byte) (int, error) {
	n, err := w.file.Write(p)
	if n > 0 {
		w.meter.written.Add(int64(n))
	}
	return n, err
}

// DownloadWithPrefix 支持带文件名前缀下载分片（如音视频分离时使用 "video" / "audio" 前缀区分落盘文件）。
func (f *Fetcher) DownloadWithPrefix(ctx context.Context, pl *MediaPlaylist, dir string, prefix string, concurrency int, onProgress ProgressFunc) (*Inputs, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("无法创建分片临时目录: %w", err)
	}
	if concurrency <= 0 {
		concurrency = defaultSegmentConcurrency
	}
	if concurrency > len(pl.Segments) {
		concurrency = len(pl.Segments)
	}

	inputs, err := f.planInputs(ctx, pl, dir, prefix)
	if err != nil {
		return nil, err
	}

	// 已完成的分片（续传时已在磁盘上）直接计入进度起点。meters 记录每个分片正在写入的字节；
	// active 仅追踪正在下载中的分片（大小 ≤ concurrency），让 report 在数千分片清单下保持 O(concurrency)。
	var mu sync.Mutex
	progress := newSegmentProgress(len(pl.Segments))
	meters := make([]segmentMeter, len(pl.Segments))
	ratios := make([]float64, len(pl.Segments))
	active := make(map[int]struct{}, concurrency)
	for i, name := range inputs.Segments {
		if info, statErr := os.Stat(filepath.Join(dir, name)); statErr == nil {
			progress.markComplete(i, info.Size())
			ratios[i] = 1
		}
	}
	report := func() {
		if onProgress != nil {
			live := progress.downloaded
			for idx := range active {
				ratios[idx] = meters[idx].ratio()
				live += meters[idx].written.Load()
			}
			onProgress(Progress{
				Downloaded:       live,
				Completed:        progress.completed,
				TotalCount:       len(pl.Segments),
				CompletedIndices: progress.delta(),
				SegmentRatios:    ratios,
			})
		}
		progress.resetDelta()
	}
	report()

	type pendingSeg struct {
		index int
		seg   Segment
		dest  string
	}
	var pending []pendingSeg
	for i, seg := range pl.Segments {
		if progress.done[i] {
			continue
		}
		pending = append(pending, pendingSeg{
			index: i,
			seg:   seg,
			dest:  filepath.Join(dir, inputs.Segments[i]),
		})
	}
	if len(pending) == 0 {
		return inputs, nil
	}
	if concurrency > len(pending) {
		concurrency = len(pending)
	}

	// 周期性汇报字节级进度：并发抓分片时单片可能要几十秒，只在完成时汇报会让界面整段停住。
	// ticker 与工作协程共用 mu，回调因此仍是串行的；函数返回前必须等它退出，避免回调在
	// 传输结束之后继续改写任务。
	if onProgress != nil {
		stopReport := make(chan struct{})
		var reportWG sync.WaitGroup
		reportWG.Go(func() {
			ticker := time.NewTicker(segmentProgressInterval)
			defer ticker.Stop()
			for {
				select {
				case <-stopReport:
					return
				case <-ticker.C:
					mu.Lock()
					report()
					mu.Unlock()
				}
			}
		})
		defer func() {
			close(stopReport)
			reportWG.Wait()
		}()
	}

	dlCtx, dlCancel := context.WithCancel(ctx)
	defer dlCancel()

	gate := newSegmentFlowGate(concurrency)
	stopWatchCancel := make(chan struct{})
	go func() {
		select {
		case <-dlCtx.Done():
			gate.close()
		case <-stopWatchCancel:
		}
	}()
	defer func() {
		close(stopWatchCancel)
		gate.close()
	}()

	var nextIdx int
	var firstErr error
	var wg sync.WaitGroup

	for range concurrency {
		wg.Go(func() {
			for {
				if !gate.acquire(dlCtx) {
					return
				}
				mu.Lock()
				if firstErr != nil || nextIdx >= len(pending) {
					mu.Unlock()
					gate.release()
					return
				}
				item := pending[nextIdx]
				nextIdx++
				active[item.index] = struct{}{}
				mu.Unlock()

				written, fetchErr := f.fetchSegmentWithFlow(dlCtx, item.seg, item.dest, gate, &meters[item.index])
				gate.release()

				mu.Lock()
				delete(active, item.index)
				if fetchErr != nil {
					ratios[item.index] = 0
					if firstErr == nil && !errors.Is(fetchErr, context.Canceled) {
						firstErr = fetchErr
						gate.close()
						dlCancel()
					}
					mu.Unlock()
					return
				}
				ratios[item.index] = 1
				progress.markComplete(item.index, written)
				report()
				mu.Unlock()
			}
		})
	}
	wg.Wait()

	if ctx.Err() != nil {
		return inputs, ctx.Err()
	}
	if firstErr != nil {
		return inputs, firstErr
	}
	return inputs, nil
}

// planInputs 定下每个分片在磁盘上的落点，并按需下载初始化片段。
// 分片文件名带序号，与清单顺序一一对应，续传因此不必额外记录已完成列表。
func (f *Fetcher) planInputs(ctx context.Context, pl *MediaPlaylist, dir string, prefix string) (*Inputs, error) {
	inputs := &Inputs{}

	var initSection *InitSection
	for _, seg := range pl.Segments {
		if seg.Map == nil {
			continue
		}
		if initSection == nil {
			initSection = seg.Map
			continue
		}
		if seg.Map.URI != initSection.URI {
			// 同一份成品中途更换初始化片段意味着编码参数改变，属于首期明确不支持的结构。
			return nil, fmt.Errorf("清单在中途更换初始化片段（EXT-X-MAP），暂不支持拼成一份成品")
		}
	}

	for i, seg := range pl.Segments {
		inputs.Segments = append(inputs.Segments, segmentName(prefix, i, seg.URI))
	}

	if initSection != nil {
		name := initName(prefix, initSection.URI)
		initPath := filepath.Join(dir, name)
		if _, err := os.Stat(initPath); err != nil {
			if _, err := f.fetchSegment(ctx, segmentFromInit(initSection), initPath); err != nil {
				return nil, fmt.Errorf("下载初始化片段失败: %w", err)
			}
		}
		inputs.Init = append(inputs.Init, name)
	}
	return inputs, nil
}

func segmentFromInit(init *InitSection) Segment {
	return Segment{
		URI:         init.URI,
		RangeStart:  init.RangeStart,
		RangeLength: init.RangeLength,
	}
}

func segmentName(prefix string, index int, rawURL string) string {
	if prefix != "" {
		return fmt.Sprintf("%s_seg_%05d%s", prefix, index, segmentExt(rawURL))
	}
	return fmt.Sprintf("seg_%05d%s", index, segmentExt(rawURL))
}

func initName(prefix, rawURL string) string {
	if prefix != "" {
		return fmt.Sprintf("%s_init%s", prefix, segmentExt(rawURL))
	}
	return "init" + segmentExt(rawURL)
}

// segmentExt 从分片地址取后缀，只用于让落盘名可读；真正的容器类型由 Media Processor
// 按内容判断，不靠后缀。
func segmentExt(rawURL string) string {
	clean := rawURL
	if idx := strings.IndexAny(clean, "?#"); idx >= 0 {
		clean = clean[:idx]
	}
	ext := path.Ext(clean)
	if ext == "" || len(ext) > 8 || strings.ContainsAny(ext, "/\\") {
		return ".bin"
	}
	return ext
}

// fetchSegment 抓取并解密一个分片，成功时文件已经原子改名到 dest；返回落盘字节数。
func (f *Fetcher) fetchSegment(ctx context.Context, seg Segment, dest string) (int64, error) {
	return f.fetchSegmentWithFlow(ctx, seg, dest, nil, nil)
}

func (f *Fetcher) fetchSegmentWithFlow(ctx context.Context, seg Segment, dest string, gate *segmentFlowGate, meter *segmentMeter) (int64, error) {
	var lastErr error
	staleRecovered := false
	for attempt := 0; attempt < segmentFetchAttempts; attempt++ {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		// 每次尝试都从头写 .part：上一轮的已写字节不能再算进进度。
		if meter != nil {
			meter.written.Store(0)
		}
		written, gen, err := f.downloadOnce(ctx, seg, dest, meter)
		if err == nil {
			if gate != nil {
				gate.onSuccess()
			}
			return written, nil
		}
		lastErr = err
		if errors.Is(err, context.Canceled) || isFatalSegmentError(err) {
			return 0, fmt.Errorf("分片 %s 下载失败: %w", seg.URI, err)
		}
		// P2-2: 若分片在读取途中遭遇长连接被服务端主动关闭/重置，首次触发时主动清理空闲连接池并立即自愈重试，
		// 不计入分片失败次数、不触发并发缩容也不引入退避等待。
		if !staleRecovered && ctx.Err() == nil && IsStaleKeepAliveError(err) {
			staleRecovered = true
			f.activeClient().CloseIdleConnections()
			attempt--
			continue
		}
		// 响应体停摆发生在 doWithFallback 返回之后：请求阶段已经成功，只有把这次失败带回
		// 回退链才能切到备用代理/直连。换通道不消耗分片重试配额，也不退避——继续在坏
		// 通道上等着重试只会让整个任务停在那里。
		if ctx.Err() == nil && errors.Is(err, ErrStalled) && f.failoverFromBodyFailure(gen) {
			staleRecovered = false
			attempt--
			continue
		}
		if gate != nil {
			gate.onFailure(err)
		}
		if attempt+1 < segmentFetchAttempts {
			delay := segmentRetryBackoff(attempt)
			if gate != nil {
				if err := gate.yield(ctx, delay); err != nil {
					return 0, err
				}
			} else {
				select {
				case <-ctx.Done():
					return 0, ctx.Err()
				case <-time.After(delay):
				}
			}
		}
	}
	return 0, fmt.Errorf("分片 %s 下载失败: %w", seg.URI, lastErr)
}

func (f *Fetcher) downloadOnce(ctx context.Context, seg Segment, dest string, meter *segmentMeter) (int64, uint64, error) {
	if seg.Key == nil {
		return f.streamToDisk(ctx, seg, dest, meter)
	}
	if !strings.EqualFold(seg.Key.Method, MethodAES128) {
		return 0, 0, fmt.Errorf("不支持的加密方法 %s（首期只支持标准 AES-128）", seg.Key.Method)
	}
	if seg.Key.URI == "" {
		return 0, 0, fmt.Errorf("加密分片缺少密钥地址（EXT-X-KEY 没有 URI）")
	}

	key, gen, err := f.fetchKey(ctx, seg.Key.URI)
	if err != nil {
		return 0, gen, err
	}
	iv := seg.Key.IV
	if len(iv) == 0 {
		iv = SequenceIV(seg.MediaSeq)
	}

	encrypted, gen, err := f.readAll(ctx, seg)
	if err != nil {
		return 0, gen, err
	}
	plain, err := DecryptAES128InPlace(encrypted, key, iv)
	if err != nil {
		return 0, gen, err
	}
	if err := atomicfile.Write(dest, plain, 0o644, false); err != nil {
		return 0, gen, err
	}
	if meter != nil {
		meter.written.Store(int64(len(plain)))
		if seg.RangeLength > 0 {
			meter.size.Store(seg.RangeLength)
		}
	}
	return int64(len(plain)), gen, nil
}

// streamToDisk 直接把未加密的分片写进目标文件：不经过内存，大分片也不会占用额外内存。
func (f *Fetcher) streamToDisk(ctx context.Context, seg Segment, dest string, meter *segmentMeter) (int64, uint64, error) {
	partPath := dest + ".part"
	// 若上一次尝试已经完整下载并校验通过、仅在最终 Rename 时被外部句柄短暂阻塞，
	// 且该 .part 文件长度与期望完全一致，在发起网络请求前直接完成原子改名，免去重复下载。
	if seg.RangeLength > 0 {
		if info, statErr := os.Stat(partPath); statErr == nil && info.Size() == seg.RangeLength {
			if err := atomicfile.Rename(partPath, dest); err == nil {
				f.mu.Lock()
				gen := f.targetGen
				f.mu.Unlock()
				return seg.RangeLength, gen, nil
			}
		}
	}

	// 超时覆盖从发请求到读完响应体的全程：服务器发出响应头后停住不动是最难缠的
	// 卡死形态，只有把 body 读取也放进同一个期限里才兜得住。空闲看门狗再补一刀：
	// 字节流彻底停止时不必等满总超时。
	ctx, cancel := withRequestTimeout(ctx)
	defer cancel()
	reqCtx, watch := stallWatch(ctx)
	defer watch.Stop()
	resp, gen, err := f.doTracked(reqCtx, seg.URI, seg.RangeStart, seg.RangeLength)
	if err != nil {
		return 0, gen, watch.Err(ctx, err)
	}
	defer drainAndClose(resp.Body)
	if meter != nil {
		meter.recordSize(seg, resp)
	}
	watch.Touch()
	body := watch.Reader(resp.Body)
	f.mu.Lock()
	lim := f.limiter
	f.mu.Unlock()
	if lim != nil {
		body = lim.Reader(ctx, body)
	}

	file, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, gen, err
	}
	var dst io.Writer = file
	if meter != nil {
		dst = progressWriter{file: file, meter: meter}
	}
	written, copyErr := io.Copy(dst, body)
	closeErr := file.Close()
	if copyErr != nil {
		_ = os.Remove(partPath)
		return 0, gen, watch.Err(ctx, copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(partPath)
		return 0, gen, closeErr
	}
	if seg.RangeLength > 0 && written != seg.RangeLength {
		_ = os.Remove(partPath)
		return 0, gen, fmt.Errorf("分片长度不符：期望 %d 字节，实际 %d 字节", seg.RangeLength, written)
	}
	if err := atomicfile.Rename(partPath, dest); err != nil {
		// 数据已完整落盘并通过校验，若重命名仍因极端占用失败，保留 .part 供下次重试直接恢复或覆写，不主动自毁。
		return 0, gen, err
	}
	return written, gen, nil
}

func (f *Fetcher) readAll(ctx context.Context, seg Segment) ([]byte, uint64, error) {
	ctx, cancel := withRequestTimeout(ctx)
	defer cancel()
	reqCtx, watch := stallWatch(ctx)
	defer watch.Stop()
	resp, gen, err := f.doTracked(reqCtx, seg.URI, seg.RangeStart, seg.RangeLength)
	if err != nil {
		return nil, gen, watch.Err(ctx, err)
	}
	defer drainAndClose(resp.Body)
	watch.Touch()
	body := watch.Reader(resp.Body)
	f.mu.Lock()
	lim := f.limiter
	f.mu.Unlock()
	if lim != nil {
		body = lim.Reader(ctx, body)
	}
	data, readErr := io.ReadAll(body)
	if readErr != nil {
		return nil, gen, watch.Err(ctx, readErr)
	}
	return data, gen, nil
}

// fetchKey 取一个密钥并缓存：同一密钥地址在同一次下载里并发去重，只发起一次请求。
func (f *Fetcher) fetchKey(ctx context.Context, uri string) ([]byte, uint64, error) {
	f.mu.Lock()
	if cached, ok := f.keys[uri]; ok {
		gen := f.targetGen
		f.mu.Unlock()
		return cached, gen, nil
	}
	if inFlight, ok := f.keyInFlight[uri]; ok {
		f.mu.Unlock()
		select {
		case <-inFlight.done:
			return inFlight.key, inFlight.gen, inFlight.err
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
	call := &keyFetchCall{done: make(chan struct{})}
	f.keyInFlight[uri] = call
	f.mu.Unlock()

	key, gen, err := func() ([]byte, uint64, error) {
		ctx, cancel := withRequestTimeout(ctx)
		defer cancel()
		reqCtx, watch := stallWatch(ctx)
		defer watch.Stop()
		resp, gen, err := f.doTracked(reqCtx, uri, 0, 0)
		if err != nil {
			return nil, gen, fmt.Errorf("读取 AES-128 密钥失败: %w", watch.Err(ctx, err))
		}
		defer drainAndClose(resp.Body)
		watch.Touch()
		data, readErr := io.ReadAll(watch.Reader(resp.Body))
		if readErr != nil {
			return nil, gen, fmt.Errorf("读取 AES-128 密钥失败: %w", watch.Err(ctx, readErr))
		}
		return data, gen, nil
	}()
	if err == nil && len(key) != 16 {
		err = fmt.Errorf("AES-128 密钥必须是 16 字节，实际 %d 字节", len(key))
	}

	call.key = key
	call.gen = gen
	call.err = err

	f.mu.Lock()
	if err == nil {
		f.keys[uri] = key
	}
	delete(f.keyInFlight, uri)
	f.mu.Unlock()
	close(call.done)

	return key, gen, err
}

// do 发起一次带任务请求上下文的 GET；length 大于 0 时按范围取。
func (f *Fetcher) do(ctx context.Context, rawURL string, start, length int64) (*http.Response, error) {
	resp, _, err := f.doTracked(ctx, rawURL, start, length)
	return resp, err
}

// doTracked 与 do 相同，但把响应所属通道的代号一并带回，供响应体读取失败时决定回退。
func (f *Fetcher) doTracked(ctx context.Context, rawURL string, start, length int64) (*http.Response, uint64, error) {
	resp, gen, err := f.doWithFallbackTracked(ctx, func() (*http.Request, error) {
		req, rErr := f.newRequest(ctx, http.MethodGet, rawURL)
		if rErr != nil {
			return nil, rErr
		}
		if length > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, start+length-1))
		}
		return req, nil
	})
	if err != nil {
		// 请求错误里嵌着完整地址（含令牌类查询参数），脱敏后再往外传：它会进日志，也会写进任务错误信息。
		return nil, gen, logging.SafeError(err)
	}
	if resp.StatusCode >= 400 {
		drainAndClose(resp.Body)
		return nil, gen, &statusError{code: resp.StatusCode, status: resp.Status}
	}
	return resp, gen, nil
}

// newRequest 构造一个带任务请求上下文的请求：User-Agent、Accept 与 creds 是每次抓取
// 都要带的，集中在这里保证 HEAD 探测与分片下载用同一套头，不各写一份再漂移。
func (f *Fetcher) newRequest(ctx context.Context, method, rawURL string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", f.userAgt)
	req.Header.Set("Accept", "*/*")
	if f.creds != nil {
		f.creds.ApplyToHTTPRequest(req)
	}
	return req, nil
}
