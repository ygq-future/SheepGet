package hls_test

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sheep-get/internal/credentials"
	"sheep-get/internal/hls"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func mustParse(t *testing.T, base, body string) *hls.ParseResult {
	t.Helper()
	parsed, err := hls.Parse(mustURL(t, base), []byte(body))
	if err != nil {
		t.Fatalf("Parse 失败: %v", err)
	}
	return parsed
}

func mustURL(t testing.TB, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("无效的基准地址: %v", err)
	}
	return parsed
}

const masterPlaylist = `#EXTM3U
#EXT-X-VERSION:6
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="中文",LANGUAGE="zh",DEFAULT=YES,URI="audio/zh.m3u8",CHANNELS="2"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="English",LANGUAGE="en",DEFAULT=NO,URI="audio/en.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720,FRAME-RATE=30,CODECS="avc1.64001f,mp4a.40.2",AUDIO="aud"
v720/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=5000000,RESOLUTION=1920x1080,FRAME-RATE=60,AUDIO="aud"
https://cdn.example.com/v1080/index.m3u8
`

func TestParseMasterPlaylist(t *testing.T) {
	parsed := mustParse(t, "https://cdn.example.com/hls/master.m3u8", masterPlaylist)
	if parsed.Kind != hls.KindMaster {
		t.Fatalf("期望主清单，实际 %q", parsed.Kind)
	}

	variants := parsed.Master.Variants
	if len(variants) != 2 {
		t.Fatalf("期望 2 个清晰度，实际 %d", len(variants))
	}
	low := variants[0]
	if low.Width != 1280 || low.Height != 720 || low.Bandwidth != 2000000 || low.FrameRate != 30 {
		t.Fatalf("720p 属性不对: %+v", low)
	}
	// 引号里的逗号是 CODECS 的一部分，不是属性分隔符。
	if low.Codecs != "avc1.64001f,mp4a.40.2" {
		t.Fatalf("CODECS 被截断了: %q", low.Codecs)
	}
	if low.URI != "https://cdn.example.com/hls/v720/index.m3u8" {
		t.Fatalf("相对地址没有解析成绝对地址: %q", low.URI)
	}
	if low.AudioGroupID != "aud" {
		t.Fatalf("没有关联到音轨分组: %q", low.AudioGroupID)
	}
	if variants[1].URI != "https://cdn.example.com/v1080/index.m3u8" {
		t.Fatalf("绝对地址不该被改写: %q", variants[1].URI)
	}

	if len(parsed.Master.Media) != 2 {
		t.Fatalf("期望 2 条 EXT-X-MEDIA，实际 %d", len(parsed.Master.Media))
	}
	// 同一分组里优先取标记为默认的那一条。
	if got := hls.PickAudioURI(parsed.Master.Media, "aud"); got != "https://cdn.example.com/hls/audio/zh.m3u8" {
		t.Fatalf("默认音轨选择不对: %q", got)
	}
	if got := hls.PickAudioURI(parsed.Master.Media, "missing"); got != "" {
		t.Fatalf("分组不存在时应返回空，实际 %q", got)
	}
}

const mediaPlaylist = `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:10
#EXT-X-MEDIA-SEQUENCE:5
#EXT-X-KEY:METHOD=AES-128,URI="key.bin",IV=0x00000000000000000000000000000005
#EXTINF:9.009,
seg0.ts
#EXTINF:9.009,
seg1.ts
#EXT-X-KEY:METHOD=NONE
#EXTINF:5.000,
seg2.ts
#EXT-X-ENDLIST
`

func TestParseMediaPlaylist(t *testing.T) {
	parsed := mustParse(t, "https://cdn.example.com/hls/v720/index.m3u8", mediaPlaylist)
	if parsed.Kind != hls.KindMedia {
		t.Fatalf("期望媒体清单，实际 %q", parsed.Kind)
	}

	pl := parsed.Media
	if pl.Version != 3 || pl.TargetDuration != 10 || pl.MediaSequence != 5 || !pl.EndList {
		t.Fatalf("清单头不对: %+v", pl)
	}
	if len(pl.Segments) != 3 {
		t.Fatalf("期望 3 个分片，实际 %d", len(pl.Segments))
	}
	if got := pl.Segments[0].URI; got != "https://cdn.example.com/hls/v720/seg0.ts" {
		t.Fatalf("分片地址没有解析成绝对地址: %q", got)
	}
	// 媒体序号是密钥推导的依据，必须逐个分片正确地累加。
	for i, want := range []int{5, 6, 7} {
		if pl.Segments[i].MediaSeq != want {
			t.Fatalf("第 %d 个分片的媒体序号应为 %d，实际 %d", i, want, pl.Segments[i].MediaSeq)
		}
	}
	if pl.Segments[0].Key == nil || pl.Segments[1].Key == nil {
		t.Fatal("加密标记没有落到分片上")
	}
	if got := pl.Segments[0].Key.URI; got != "https://cdn.example.com/hls/v720/key.bin" {
		t.Fatalf("密钥地址没有解析成绝对地址: %q", got)
	}
	if len(pl.Segments[0].Key.IV) != 16 || pl.Segments[0].Key.IV[15] != 0x05 {
		t.Fatalf("IV 解析不对: %x", pl.Segments[0].Key.IV)
	}
	if pl.Segments[2].Key != nil {
		t.Fatal("METHOD=NONE 之后的分片不应再带密钥")
	}
	if want := 23.018; pl.Duration < want-0.001 || pl.Duration > want+0.001 {
		t.Fatalf("总时长应为 %.3f，实际 %.3f", want, pl.Duration)
	}
}

func TestParseByteRangeAndInitSection(t *testing.T) {
	const body = `#EXTM3U
#EXT-X-MEDIA-SEQUENCE:0
#EXT-X-MAP:URI="init.mp4"
#EXTINF:6.0,
#EXT-X-BYTERANGE:1000@0
all.m4s
#EXTINF:6.0,
#EXT-X-BYTERANGE:1200
all.m4s
#EXT-X-ENDLIST
`
	parsed := mustParse(t, "https://cdn.example.com/v/index.m3u8", body)
	pl := parsed.Media
	if len(pl.Segments) != 2 {
		t.Fatalf("期望 2 个分片，实际 %d", len(pl.Segments))
	}
	if pl.Segments[0].Map == nil || pl.Segments[0].Map.URI != "https://cdn.example.com/v/init.mp4" {
		t.Fatalf("初始化片段没有解析出来: %+v", pl.Segments[0].Map)
	}
	if pl.Segments[0].RangeStart != 0 || pl.Segments[0].RangeLength != 1000 {
		t.Fatalf("第一段范围不对: %+v", pl.Segments[0])
	}
	// 省略 @起始 时按上一段的结束位置接着算（RFC 8216 §4.3.2.2）。
	if pl.Segments[1].RangeStart != 1000 || pl.Segments[1].RangeLength != 1200 {
		t.Fatalf("第二段范围没有接着算: %+v", pl.Segments[1])
	}
	if got := pl.KnownSize(); got != 2200 {
		t.Fatalf("清单给全了长度时应能报出总大小，实际 %d", got)
	}
}

func TestParseRejectsNonPlaylist(t *testing.T) {
	for name, body := range map[string]string{
		"缺少 EXTM3U": "hello world\n",
		"空内容":       "",
		"只有头部":      "#EXTM3U\n#EXT-X-VERSION:3\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := hls.Parse(mustURL(t, "https://cdn.example.com/a.m3u8"), []byte(body)); err == nil {
				t.Fatal("期望报错，实际通过了")
			}
		})
	}
}

func TestMediaPlaylistWithoutSegmentsIsRejected(t *testing.T) {
	if _, err := hls.Parse(mustURL(t, "https://cdn.example.com/a.m3u8"),
		[]byte("#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXT-X-ENDLIST\n")); err == nil {
		t.Fatal("没有分片的媒体清单不应被接受")
	}
}

func TestKnownSizeIsUnknownWithoutByteRange(t *testing.T) {
	parsed := mustParse(t, "https://cdn.example.com/a.m3u8", mediaPlaylist)
	if got := parsed.Media.KnownSize(); got != -1 {
		t.Fatalf("没有 BYTERANGE 时应报未知（-1），实际 %d", got)
	}
}

func TestSequenceIVFollowsMediaSequence(t *testing.T) {
	if got := hls.SequenceIV(0); !bytes.Equal(got, make([]byte, 16)) {
		t.Fatalf("序号 0 的 IV 应当全零，实际 %x", got)
	}
	got := hls.SequenceIV(0x1f)
	if len(got) != 16 || got[15] != 0x1f {
		t.Fatalf("序号应当作为 128 位大端整数左对齐，实际 %x", got)
	}
	for _, b := range got[:15] {
		if b != 0 {
			t.Fatalf("序号的高位不该被写脏: %x", got)
		}
	}
}

func TestDecryptAES128RoundTrip(t *testing.T) {
	key := []byte("0123456789abcdef")
	iv := hls.SequenceIV(7)
	plain := []byte("一份足够长的分片内容，用来跨过多个分组。")

	encrypted := encryptAES128(t, plain, key, iv)
	got, err := hls.DecryptAES128(encrypted, key, iv)
	if err != nil {
		t.Fatalf("解密失败: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("解密结果不对: %q", got)
	}
}

// TestDecryptAES128KeepsExactLengthPayload 覆盖不带 PKCS7 填充的服务器：尾部字节不像填充时
// 必须原样保留，不能按「最后一个字节是几就裁几个」处理，那会把真实数据切掉。
func TestDecryptAES128KeepsExactLengthPayload(t *testing.T) {
	key := []byte("0123456789abcdef")
	iv := make([]byte, 16)
	plain := bytes.Repeat([]byte{0xAA}, 32)

	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("构造 cipher 失败: %v", err)
	}
	encrypted := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(encrypted, plain)

	got, err := hls.DecryptAES128(encrypted, key, iv)
	if err != nil {
		t.Fatalf("解密失败: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("无填充的分片被切短了: 期望 %d 字节，实际 %d 字节", len(plain), len(got))
	}
}

func TestDecryptAES128RejectsBadInput(t *testing.T) {
	key := []byte("0123456789abcdef")
	iv := make([]byte, 16)
	if _, err := hls.DecryptAES128(make([]byte, 16), []byte("short"), iv); err == nil {
		t.Fatal("不足 16 字节的密钥应当报错")
	}
	if _, err := hls.DecryptAES128(make([]byte, 16), key, []byte("short")); err == nil {
		t.Fatal("不足 16 字节的 IV 应当报错")
	}
	if _, err := hls.DecryptAES128(make([]byte, 15), key, iv); err == nil {
		t.Fatal("长度不是 16 整数倍的密文应当报错")
	}
}

func encryptAES128(t *testing.T, plain, key, iv []byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("构造 cipher 失败: %v", err)
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	padded := append(append([]byte(nil), plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, padded)
	return out
}

// fakeOrigin 是一台可控的 HLS 源站，用来验证下载行为本身而不是网络。
type fakeOrigin struct {
	server *httptest.Server
	// hits 记录每个路径被请求的次数（含被服务器拒绝的那些）。
	hits map[string]int
	mu   sync.Mutex
	// failTimes 是「前 n 次请求返回 500」的路径；用它验证重试确实发生过。
	failTimes map[string]int
}

func newFakeOrigin(t testing.TB) *fakeOrigin {
	t.Helper()
	o := &fakeOrigin{hits: map[string]int{}, failTimes: map[string]int{}}
	o.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.mu.Lock()
		o.hits[r.URL.Path]++
		count := o.hits[r.URL.Path]
		failFor := o.failTimes[r.URL.Path]
		o.mu.Unlock()

		if count <= failFor {
			http.Error(w, "temporary failure", http.StatusInternalServerError)
			return
		}
		o.serve(w, r)
	}))
	t.Cleanup(o.server.Close)
	return o
}

func (o *fakeOrigin) url(path string) string { return o.server.URL + path }

func (o *fakeOrigin) hitCount(path string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.hits[path]
}

func (o *fakeOrigin) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasSuffix(r.URL.Path, ".ts"):
		_, _ = fmt.Fprintf(w, "segment payload for %s\n", r.URL.Path)
	case r.URL.Path == "/key.bin":
		_, _ = w.Write([]byte("0123456789abcdef"))
	case r.URL.Path == "/init.mp4":
		_, _ = w.Write([]byte("init section bytes"))
	default:
		http.NotFound(w, r)
	}
}

func (o *fakeOrigin) mediaPlaylist(segments ...string) string {
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-VERSION:3\n")
	for _, name := range segments {
		_, _ = fmt.Fprintf(&sb, "#EXTINF:6.000,\n%s\n", name)
	}
	sb.WriteString("#EXT-X-ENDLIST\n")
	return sb.String()
}

func parseBody(t *testing.T, base, body string) *hls.MediaPlaylist {
	t.Helper()
	parsed := mustParse(t, base, body)
	if parsed.Kind != hls.KindMedia {
		t.Fatalf("期望媒体清单，实际 %q", parsed.Kind)
	}
	return parsed.Media
}

func newTestFetcher() *hls.Fetcher {
	return hls.NewFetcher(nil, credentials.New(map[string]string{"Referer": "https://site.example/watch"}))
}

func TestDownloadFetchesEverySegment(t *testing.T) {
	origin := newFakeOrigin(t)
	pl := parseBody(t, origin.url("/media.m3u8"), origin.mediaPlaylist("seg0.ts", "seg1.ts", "seg2.ts"))

	dir := t.TempDir()
	inputs, err := newTestFetcher().Download(context.Background(), pl, dir, 4, nil)
	if err != nil {
		t.Fatalf("下载失败: %v", err)
	}
	if len(inputs.Segments) != 3 || len(inputs.Init) != 0 {
		t.Fatalf("输入不对: %+v", inputs)
	}
	// 落点要记住的是文件名而不是绝对路径：它要随任务一起持久化。
	for _, name := range inputs.Segments {
		if strings.ContainsAny(name, `/\`) {
			t.Fatalf("分片落点应当是文件名，实际 %q", name)
		}
		if _, statErr := os.Stat(filepath.Join(dir, name)); statErr != nil {
			t.Fatalf("分片没有落盘: %v", statErr)
		}
	}
}
func TestDownloadWithPrefix_IsolatesSegmentNames(t *testing.T) {
	origin := newFakeOrigin(t)
	videoPL := parseBody(t, origin.url("/video.m3u8"), origin.mediaPlaylist("v0.ts", "v1.ts"))
	audioPL := parseBody(t, origin.url("/audio.m3u8"), origin.mediaPlaylist("a0.ts", "a1.ts"))

	dir := t.TempDir()
	fetcher := newTestFetcher()

	vInputs, err := fetcher.DownloadWithPrefix(context.Background(), videoPL, dir, "video", 2, nil)
	if err != nil {
		t.Fatalf("视频下载失败: %v", err)
	}
	aInputs, err := fetcher.DownloadWithPrefix(context.Background(), audioPL, dir, "audio", 2, nil)
	if err != nil {
		t.Fatalf("音频下载失败: %v", err)
	}

	if len(vInputs.Segments) != 2 || len(aInputs.Segments) != 2 {
		t.Fatalf("分片数量不符合预期: video=%+v, audio=%+v", vInputs, aInputs)
	}
	if vInputs.Segments[0] != "video_seg_00000.ts" || aInputs.Segments[0] != "audio_seg_00000.ts" {
		t.Fatalf("分片命名未隔离: video=%s, audio=%s", vInputs.Segments[0], aInputs.Segments[0])
	}

	for _, name := range append(vInputs.Segments, aInputs.Segments...) {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("分片文件 %s 缺失: %v", name, err)
		}
	}
}

func TestDownloadResumesAndRetries(t *testing.T) {
	origin := newFakeOrigin(t)
	origin.failTimes["/seg1.ts"] = 1
	pl := parseBody(t, origin.url("/media.m3u8"), origin.mediaPlaylist("seg0.ts", "seg1.ts", "seg2.ts"))

	dir := t.TempDir()
	// 预先放一个「上一轮已经下完」的分片：续传必须跳过它，不再发请求。
	if err := os.WriteFile(filepath.Join(dir, "seg_00000.ts"), []byte("already complete"), 0o644); err != nil {
		t.Fatalf("无法预置分片: %v", err)
	}

	inputs, err := newTestFetcher().Download(context.Background(), pl, dir, 4, nil)
	if err != nil {
		t.Fatalf("下载失败: %v", err)
	}
	if got := origin.hitCount("/seg0.ts"); got != 0 {
		t.Fatalf("已完整落盘的分片不该再取一次，实际请求了 %d 次", got)
	}
	if got := origin.hitCount("/seg1.ts"); got != 2 {
		t.Fatalf("失败一次后应当重试，实际请求了 %d 次", got)
	}
	// 预置的分片内容不该被覆盖。
	if content, readErr := os.ReadFile(filepath.Join(dir, inputs.Segments[0])); readErr != nil || string(content) != "already complete" {
		t.Fatalf("续传时改写了已有分片: %q %v", content, readErr)
	}
}

func TestDownloadReportsProgress(t *testing.T) {
	origin := newFakeOrigin(t)
	pl := parseBody(t, origin.url("/media.m3u8"), origin.mediaPlaylist("seg0.ts", "seg1.ts"))

	// 分片是并发下载的，进度回调会被多个 goroutine 同时调用。
	var mu sync.Mutex
	var lastDownloaded int64
	var lastCompleted, lastTotal int
	done := make([]bool, 2)
	maxDelta := 0
	_, err := newTestFetcher().Download(context.Background(), pl, t.TempDir(), 2,
		func(p hls.Progress) {
			mu.Lock()
			defer mu.Unlock()
			lastDownloaded, lastCompleted, lastTotal = p.Downloaded, p.Completed, p.TotalCount
			maxDelta = max(maxDelta, len(p.CompletedIndices))
			for _, idx := range p.CompletedIndices {
				done[idx] = true
			}
		})
	if err != nil {
		t.Fatalf("下载失败: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if lastCompleted != 2 || lastTotal != 2 {
		t.Fatalf("进度条数不对: %d/%d", lastCompleted, lastTotal)
	}
	if lastDownloaded <= 0 {
		t.Fatalf("进度字节数不对: %d", lastDownloaded)
	}
	if len(done) != 2 || !done[0] || !done[1] {
		t.Fatalf("增量并起来没有覆盖全部分片: %v", done)
	}
	// 每次回调只带自上次以来的增量：整张位图复制会让分片数上千时变成平方级分配。
	if maxDelta > 1 {
		t.Fatalf("单次回调带了 %d 个分片，期望每次只带一个增量", maxDelta)
	}
}

// TestDownloadReportsInFlightSegmentBytes 固定「进行中的分片也要有进度」这条口径：
// 服务器慢慢吐出响应体时，回调必须在中途就带上已落盘字节与 0~1 之间的分片比例，
// 而不是等整片落盘才第一次汇报——否则界面上速度与格子会整段停住，最后一起跳。
func TestDownloadReportsInFlightSegmentBytes(t *testing.T) {
	const payloadSize = 512 * 1024
	payload := bytes.Repeat([]byte("x"), payloadSize)
	playlist := "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-VERSION:3\n#EXTINF:6.000,\nseg0.ts\n#EXT-X-ENDLIST\n"

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, playlist)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", payloadSize))
		flusher, _ := w.(http.Flusher)
		piece := payloadSize / 8
		for i := range 8 {
			_, _ = w.Write(payload[i*piece : (i+1)*piece])
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(80 * time.Millisecond)
		}
	}))
	defer slow.Close()

	pl := parseBody(t, slow.URL+"/media.m3u8", playlist)
	var mu sync.Mutex
	var sawPartial bool
	var partialRatio float64
	_, err := newTestFetcher().Download(context.Background(), pl, t.TempDir(), 1,
		func(p hls.Progress) {
			if p.Completed != 0 || p.Downloaded <= 0 {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			sawPartial = true
			for _, ratio := range p.SegmentRatios {
				partialRatio = max(partialRatio, ratio)
			}
		})
	if err != nil {
		t.Fatalf("下载失败: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !sawPartial {
		t.Fatal("整片落盘之前没有任何进度回调：进行中的分片字节没有被汇报")
	}
	if partialRatio <= 0 || partialRatio >= 1 {
		t.Fatalf("进行中的分片比例应在 0~1 之间，实际 %v", partialRatio)
	}
}

// TestDownloadProgressDeltasCoverEverySegmentOnce 固定增量的完整性：续传时磁盘上已有的分片
// 在第一次回调里一次带出，之后每个分片恰好出现一次，不多也不少。
func TestDownloadProgressDeltasCoverEverySegmentOnce(t *testing.T) {
	origin := newFakeOrigin(t)
	names := make([]string, 8)
	for i := range names {
		names[i] = fmt.Sprintf("seg%d.ts", i)
	}
	pl := parseBody(t, origin.url("/media.m3u8"), origin.mediaPlaylist(names...))

	dir := t.TempDir()
	// 续传起点：第 0、4 个分片已经在磁盘上。
	for _, idx := range []int{0, 4} {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("seg_%05d.ts", idx)), []byte("done"), 0o644); err != nil {
			t.Fatalf("无法预置分片: %v", err)
		}
	}

	var mu sync.Mutex
	seen := make(map[int]int, len(names))
	var batches []int
	_, err := newTestFetcher().Download(context.Background(), pl, dir, 3,
		func(p hls.Progress) {
			mu.Lock()
			defer mu.Unlock()
			batches = append(batches, len(p.CompletedIndices))
			for _, idx := range p.CompletedIndices {
				seen[idx]++
			}
		})
	if err != nil {
		t.Fatalf("下载失败: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	for idx := range names {
		if seen[idx] != 1 {
			t.Errorf("分片 %d 出现在增量里 %d 次，期望恰好一次", idx, seen[idx])
		}
	}
	if len(batches) == 0 {
		t.Fatal("没有任何进度回调")
	}
	if batches[0] != 2 {
		t.Fatalf("第一次回调应一次带出 2 个续传分片，实际 %d", batches[0])
	}
	for i, n := range batches[1:] {
		if n != 1 {
			t.Errorf("第 %d 次回调带了 %d 个增量，期望每次一个", i+1, n)
		}
	}
}

func TestDownloadFailsAfterExhaustingRetries(t *testing.T) {
	origin := newFakeOrigin(t)
	origin.failTimes["/seg1.ts"] = 99
	pl := parseBody(t, origin.url("/media.m3u8"), origin.mediaPlaylist("seg0.ts", "seg1.ts"))

	_, err := newTestFetcher().Download(context.Background(), pl, t.TempDir(), 2, nil)
	if err == nil {
		t.Fatal("一直失败的分片应当让下载失败")
	}
	if got := origin.hitCount("/seg1.ts"); got != 3 {
		t.Fatalf("应当尝试 3 次，实际 %d 次", got)
	}
}

func TestDownloadStopsWhenCanceled(t *testing.T) {
	origin := newFakeOrigin(t)
	pl := parseBody(t, origin.url("/media.m3u8"), origin.mediaPlaylist("seg0.ts"))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := newTestFetcher().Download(ctx, pl, t.TempDir(), 1, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("期望 context.Canceled，实际 %v", err)
	}
}

func TestDownloadDecryptsAES128(t *testing.T) {
	key := []byte("0123456789abcdef")
	plain := []byte("第一段明文的实际内容，长度跨过多个分组。")
	// 带显式 IV 的分片用清单给的向量，不带 IV 的按媒体序号推导。
	withIV := encryptAES128(t, plain, key, hls.SequenceIV(3))
	derived := encryptAES128(t, plain, key, hls.SequenceIV(4))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/key.bin":
			_, _ = w.Write(key)
		case "/enc0.ts":
			_, _ = w.Write(withIV)
		case "/enc1.ts":
			_, _ = w.Write(derived)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	body := `#EXTM3U
#EXT-X-TARGETDURATION:6
#EXT-X-MEDIA-SEQUENCE:3
#EXT-X-KEY:METHOD=AES-128,URI="key.bin",IV=0x00000000000000000000000000000003
#EXTINF:6.000,
enc0.ts
#EXT-X-KEY:METHOD=AES-128,URI="key.bin"
#EXTINF:6.000,
enc1.ts
#EXT-X-ENDLIST
`
	pl := parseBody(t, server.URL+"/media.m3u8", body)
	dir := t.TempDir()
	inputs, err := newTestFetcher().Download(context.Background(), pl, dir, 1, nil)
	if err != nil {
		t.Fatalf("下载失败: %v", err)
	}

	for _, name := range inputs.Segments {
		content, readErr := os.ReadFile(filepath.Join(dir, name))
		if readErr != nil {
			t.Fatalf("分片没有落盘: %v", readErr)
		}
		if !bytes.Equal(content, plain) {
			t.Fatalf("%s 解密结果不对: %q", name, content)
		}
	}
}

func TestDownloadRejectsUnsupportedEncryption(t *testing.T) {
	origin := newFakeOrigin(t)
	body := `#EXTM3U
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="key.bin"
#EXTINF:6.000,
seg0.ts
#EXT-X-ENDLIST
`
	pl := parseBody(t, origin.url("/media.m3u8"), body)
	_, err := newTestFetcher().Download(context.Background(), pl, t.TempDir(), 1, nil)
	if err == nil || !strings.Contains(err.Error(), "AES-128") {
		t.Fatalf("不该支持的加密方法要明确报出来，实际 %v", err)
	}
}

func TestDownloadFetchesInitSection(t *testing.T) {
	origin := newFakeOrigin(t)
	body := `#EXTM3U
#EXT-X-MAP:URI="init.mp4"
#EXTINF:6.000,
seg0.ts
#EXT-X-ENDLIST
`
	pl := parseBody(t, origin.url("/media.m3u8"), body)
	inputs, err := newTestFetcher().Download(context.Background(), pl, t.TempDir(), 1, nil)
	if err != nil {
		t.Fatalf("下载失败: %v", err)
	}
	if len(inputs.Init) != 1 || inputs.Init[0] != "init.mp4" {
		t.Fatalf("初始化片段没有记进输入: %+v", inputs.Init)
	}
	if got := origin.hitCount("/init.mp4"); got != 1 {
		t.Fatalf("初始化片段应当只取一次，实际 %d 次", got)
	}
}

func TestDownloadRejectsChangingInitSection(t *testing.T) {
	origin := newFakeOrigin(t)
	body := `#EXTM3U
#EXT-X-MAP:URI="init-a.mp4"
#EXTINF:6.000,
seg0.ts
#EXT-X-MAP:URI="init-b.mp4"
#EXTINF:6.000,
seg1.ts
#EXT-X-ENDLIST
`
	pl := parseBody(t, origin.url("/media.m3u8"), body)
	_, err := newTestFetcher().Download(context.Background(), pl, t.TempDir(), 1, nil)
	if err == nil || !strings.Contains(err.Error(), "初始化片段") {
		t.Fatalf("中途换初始化片段应明确报不支持，实际 %v", err)
	}
}

func TestDownloadCarriesRequestContext(t *testing.T) {
	var mu sync.Mutex
	var seenReferer string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenReferer = r.Header.Get("Referer")
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, ".ts") {
			_, _ = w.Write([]byte("payload"))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	pl := parseBody(t, server.URL+"/media.m3u8", "#EXTM3U\n#EXTINF:6.000,\nseg0.ts\n#EXT-X-ENDLIST\n")
	if _, err := newTestFetcher().Download(context.Background(), pl, t.TempDir(), 1, nil); err != nil {
		t.Fatalf("下载失败: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if seenReferer != "https://site.example/watch" {
		t.Fatalf("请求上下文没有带上: %q", seenReferer)
	}
}

func TestProbeSizeSumsSegmentLengths(t *testing.T) {
	origin := newFakeOrigin(t)
	pl := parseBody(t, origin.url("/media.m3u8"), origin.mediaPlaylist("seg0.ts", "seg1.ts", "seg2.ts"))

	if total := newTestFetcher().ProbeSize(context.Background(), []*hls.MediaPlaylist{pl}, 0); total <= 0 {
		t.Fatalf("应当问出总大小，实际 %d", total)
	}

	// 服务器给不出长度时老实报未知，不做按码率推算。
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer broken.Close()
	missing := parseBody(t, broken.URL+"/media.m3u8", "#EXTM3U\n#EXTINF:6.000,\nseg0.ts\n#EXT-X-ENDLIST\n")
	if got := newTestFetcher().ProbeSize(context.Background(), []*hls.MediaPlaylist{missing}, 0); got != -1 {
		t.Fatalf("长度拿不全时应报未知（-1），实际 %d", got)
	}
}

func TestProbeSizeGivesUpAboveSegmentBudget(t *testing.T) {
	pl := &hls.MediaPlaylist{Segments: []hls.Segment{{URI: "a.ts"}, {URI: "b.ts"}, {URI: "c.ts"}}}
	if got := newTestFetcher().ProbeSize(context.Background(), []*hls.MediaPlaylist{pl}, 2); got != -1 {
		t.Fatalf("超过预算应当不再询问，实际 %d", got)
	}
}

// TestDownloadAbortsWhenServerStallsMidBody 锁住「服务器发出半截响应后停住」的形态：
// 没有单次请求超时时，io.Copy 会永远等下去，8 个分片 worker 一起挂在半截响应上，
// 任务既不前进也不报错。超时到点后下载应当以错误收场，而不是挂死。
func TestDownloadAbortsWhenServerStallsMidBody(t *testing.T) {
	restore := hls.SetRequestTimeoutForTest(150 * time.Millisecond)
	defer restore()

	block := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("partial"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-block // 响应发出一半后停住，永不结束
	}))
	defer func() {
		close(block) // 测试结束后放行 handler，让服务器能退出
		server.Close()
	}()

	pl := parseBody(t, server.URL+"/media.m3u8", "#EXTM3U\n#EXTINF:6.000,\nseg0.ts\n#EXT-X-ENDLIST\n")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := newTestFetcher().Download(ctx, pl, t.TempDir(), 1, nil); err == nil {
		t.Fatalf("停住的服务器应当让下载以失败收场，而不是一直挂住")
	}
}

// TestDownloadFailsFastWhenByteStreamStalls 锁住「慢滴流后彻底停住」的形态：
// 服务器先以小间隔逐字节发送（合法的慢速传输，不该被总超时误杀），随后字节完全停止。
// 空闲看门狗应当在远小于总超时的时间内把下载斩断，并给出 ErrStalled 而不是笼统超时。
func TestDownloadFailsFastWhenByteStreamStalls(t *testing.T) {
	restore := hls.SetRequestTimeoutForTest(5 * time.Second)
	defer restore()
	oldIdle := hls.IdleTimeout()
	hls.SetIdleTimeoutForTest(80 * time.Millisecond)
	defer func() { hls.SetIdleTimeoutForTest(oldIdle) }()

	block := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		flusher := w.(http.Flusher)
		for i := 0; i < 10; i++ {
			_, _ = w.Write([]byte("x"))
			flusher.Flush()
			time.Sleep(10 * time.Millisecond)
		}
		<-block // 字节流停住，永不结束
	}))
	defer func() {
		close(block)
		server.Close()
	}()

	pl := parseBody(t, server.URL+"/media.m3u8", "#EXTM3U\n#EXTINF:6.000,\nseg0.ts\n#EXT-X-ENDLIST\n")
	start := time.Now()
	_, err := newTestFetcher().Download(context.Background(), pl, t.TempDir(), 1, nil)
	if err == nil {
		t.Fatalf("字节流停住的下载应当以失败收场")
	}
	if !errors.Is(err, hls.ErrStalled) {
		t.Fatalf("应当报停摆错误，实际 %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("空闲斩断应当远快于总超时，实际耗时 %v", elapsed)
	}
}

// TestFetcher_SwitchesFallbackProxyOnSegmentBodyStall 锁住「响应头已到、响应体停摆」的分片回退：
// 主代理只发出一小段响应体就停住，空闲看门狗判定停摆后，Fetcher 必须像处理 502 一样沿回退链
// 切到下一个可用代理，而不是在坏代理上耗尽重试次数。两个分片同时停摆时回退链只能推进一次，
// 不能越过可用的 P2 直接掉到直连；落盘内容与 .part 清理也必须保持原有的完整性保证。
func TestFetcher_SwitchesFallbackProxyOnSegmentBodyStall(t *testing.T) {
	restoreTimeout := hls.SetRequestTimeoutForTest(5 * time.Second)
	defer restoreTimeout()
	oldIdle := hls.IdleTimeout()
	hls.SetIdleTimeoutForTest(80 * time.Millisecond)
	defer hls.SetIdleTimeoutForTest(oldIdle)
	restoreDelay := hls.SetRetryBaseDelayForTest(5 * time.Millisecond)
	defer restoreDelay()

	const segCount = 2
	payloads := make([]string, segCount)
	for i := range payloads {
		payloads[i] = fmt.Sprintf("segment-%d-payload", i)
	}

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := range payloads {
			if r.URL.Path == fmt.Sprintf("/seg%d.ts", i) {
				_, _ = io.WriteString(w, payloads[i])
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer origin.Close()

	var stalled atomic.Int32
	release := make(chan struct{})
	stallProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stalled.Add(1)
		w.Header().Set("Content-Length", "4096")
		_, _ = io.WriteString(w, "stalled-prefix")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(release)
		stallProxy.Close()
	}()

	forward := &http.Transport{}
	defer forward.CloseIdleConnections()
	var p2Hits atomic.Int32
	p2Proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p2Hits.Add(1)
		outReq, reqErr := http.NewRequestWithContext(r.Context(), r.Method, r.URL.String(), nil)
		if reqErr != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		resp, respErr := forward.RoundTrip(outReq)
		if respErr != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer p2Proxy.Close()

	stallURL, err := url.Parse(stallProxy.URL)
	if err != nil {
		t.Fatalf("无效的停摆代理地址: %v", err)
	}
	stallClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(stallURL)}}
	defer stallClient.CloseIdleConnections()
	p2URL, err := url.Parse(p2Proxy.URL)
	if err != nil {
		t.Fatalf("无效的 P2 代理地址: %v", err)
	}
	p2Client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(p2URL)}}
	defer p2Client.CloseIdleConnections()

	var switches atomic.Int32
	f := hls.NewFetcher(stallClient, credentials.New(nil)).WithFallbackChain([]hls.FallbackTarget{
		{Client: p2Client, ProxyAddr: p2Proxy.URL},
		{Client: origin.Client(), DirectTransfer: true},
	}, func(hls.FallbackTarget) { switches.Add(1) })

	segments := make([]hls.Segment, segCount)
	for i := range segments {
		segments[i] = hls.Segment{URI: fmt.Sprintf("%s/seg%d.ts", origin.URL, i)}
	}
	dir := t.TempDir()
	inputs, err := f.Download(context.Background(), &hls.MediaPlaylist{Segments: segments}, dir, segCount, nil)
	if err != nil {
		t.Fatalf("分片停在响应体中途后应切到备用代理并完成下载: %v", err)
	}
	if stalled.Load() == 0 {
		t.Fatal("主代理没有被分片请求命中，用例前提不成立")
	}
	if f.UsedFallback() {
		t.Fatal("回退应停在可用的 P2，不能越过它直接掉到直连")
	}
	if got := f.SwitchedProxyAddr(); got != p2Proxy.URL {
		t.Fatalf("停摆后应锁定到 P2 (%s)，实际 %q", p2Proxy.URL, got)
	}
	if switches.Load() != 1 {
		t.Fatalf("并发停摆只应推进一次回退链，实际推进 %d 次", switches.Load())
	}
	if p2Hits.Load() == 0 {
		t.Fatal("备用代理没有收到分片请求")
	}
	if len(inputs.Segments) != segCount {
		t.Fatalf("应完成 %d 个分片，实际 %d", segCount, len(inputs.Segments))
	}
	for i, name := range inputs.Segments {
		got, readErr := os.ReadFile(filepath.Join(dir, name))
		if readErr != nil {
			t.Fatalf("分片 %s 未落盘: %v", name, readErr)
		}
		if string(got) != payloads[i] {
			t.Fatalf("分片 %s 内容被停摆的首轮尝试污染: %q", name, string(got))
		}
		if _, statErr := os.Stat(filepath.Join(dir, name) + ".part"); !os.IsNotExist(statErr) {
			t.Fatalf("停摆重试后不应遗留 .part 文件: %s", name)
		}
	}
}

// TestFetcher_BodyStallCancelDoesNotSwitchFallback 固定「取消优先于停摆」：
// 用户暂停/退出导致的读取中断属于取消而不是网络故障，不能把任务白白切到备用代理。
func TestFetcher_BodyStallCancelDoesNotSwitchFallback(t *testing.T) {
	restoreTimeout := hls.SetRequestTimeoutForTest(10 * time.Second)
	defer restoreTimeout()
	oldIdle := hls.IdleTimeout()
	hls.SetIdleTimeoutForTest(time.Minute)
	defer hls.SetIdleTimeoutForTest(oldIdle)

	release := make(chan struct{})
	stallProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "4096")
		_, _ = io.WriteString(w, "stalled-prefix")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(release)
		stallProxy.Close()
	}()

	var fallbackHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		_, _ = io.WriteString(w, "segment-payload")
	}))
	defer origin.Close()

	stallURL, err := url.Parse(stallProxy.URL)
	if err != nil {
		t.Fatalf("无效的停摆代理地址: %v", err)
	}
	stallClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(stallURL)}}
	defer stallClient.CloseIdleConnections()

	f := hls.NewFetcher(stallClient, credentials.New(nil)).WithFallbackChain([]hls.FallbackTarget{
		{Client: origin.Client(), DirectTransfer: true},
	}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	pl := &hls.MediaPlaylist{Segments: []hls.Segment{{URI: origin.URL + "/seg0.ts"}}}
	_, err = f.Download(ctx, pl, t.TempDir(), 1, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("取消应当作为取消返回，实际 %v", err)
	}
	if fallbackHits.Load() != 0 {
		t.Fatalf("取消后不应尝试备用通道，实际命中 %d 次", fallbackHits.Load())
	}
	if f.UsedFallback() {
		t.Fatal("取消不应触发回退切换")
	}
}

func TestInspectAndResolveMasterWithSeparateAudio(t *testing.T) {
	const servedMaster = `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="中文",DEFAULT=YES,URI="audio/zh.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720,AUDIO="aud"
v720/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=5000000,RESOLUTION=1920x1080,AUDIO="aud"
v1080/index.m3u8
`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			_, _ = w.Write([]byte(servedMaster))
		case "/v720/index.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:6.000,\nseg0.ts\n#EXT-X-ENDLIST\n"))
		case "/audio/zh.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:12.500,\naudio0.ts\n#EXT-X-ENDLIST\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	f := newTestFetcher()
	masterURL := server.URL + "/master.m3u8"

	inspected, err := hls.Inspect(context.Background(), f, masterURL)
	if err != nil {
		t.Fatalf("Inspect 失败: %v", err)
	}
	if inspected.Kind != hls.KindMaster || len(inspected.Variants) != 2 {
		t.Fatalf("清单探测结果不对: %+v", inspected)
	}

	picked := inspected.Variants[0]
	sel, err := hls.Resolve(context.Background(), f, masterURL, picked,
		hls.PickAudioURI(inspected.Media, picked.AudioGroupID))
	if err != nil {
		t.Fatalf("Resolve 失败: %v", err)
	}
	if sel.Source.AudioURI != server.URL+"/audio/zh.m3u8" {
		t.Fatalf("独立音轨没有对上: %q", sel.Source.AudioURI)
	}
	if sel.Source.Segments != 2 {
		t.Fatalf("分片数应当把音轨算进去，实际 %d", sel.Source.Segments)
	}
	// 音轨更长时成品时长由它决定。
	if sel.Source.Duration != 12.5 {
		t.Fatalf("时长应当取较长的一条轨，实际 %v", sel.Source.Duration)
	}
	if sel.Source.TotalBytes != -1 {
		t.Fatalf("清单没给出分片长度时大小应当是未知，实际 %d", sel.Source.TotalBytes)
	}
	if sel.VideoPlaylist == nil || sel.AudioPlaylist == nil {
		t.Fatal("两条分片清单都要带回来")
	}
}

func TestInspectMediaPlaylistIsItsOwnOnlyVariant(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:6.000,\nseg0.ts\n#EXT-X-ENDLIST\n"))
	}))
	defer server.Close()

	inspected, err := hls.Inspect(context.Background(), newTestFetcher(), server.URL+"/media.m3u8")
	if err != nil {
		t.Fatalf("Inspect 失败: %v", err)
	}
	if inspected.Kind != hls.KindMedia {
		t.Fatalf("期望媒体清单，实际 %q", inspected.Kind)
	}
	if len(inspected.Variants) != 1 || inspected.Variants[0].URI != server.URL+"/media.m3u8" {
		t.Fatalf("直接给出媒体清单时它自己就是唯一版本: %+v", inspected.Variants)
	}
}

func TestInputsPaths(t *testing.T) {
	inputs := &hls.Inputs{Init: []string{"init.mp4"}, Segments: []string{"seg_00000.ts"}}
	initPaths, segmentPaths := inputs.Paths("/tmp/segments")
	if len(initPaths) != 1 || initPaths[0] != filepath.Join("/tmp/segments", "init.mp4") {
		t.Fatalf("初始化片段路径不对: %v", initPaths)
	}
	if len(segmentPaths) != 1 || segmentPaths[0] != filepath.Join("/tmp/segments", "seg_00000.ts") {
		t.Fatalf("分片路径不对: %v", segmentPaths)
	}

	var empty *hls.Inputs
	if a, b := empty.Paths("/tmp"); a != nil || b != nil {
		t.Fatal("空输入应当展开成空路径")
	}
}

// TestFetcher_WithFallbackSwitchesToDirectOnProxyFailure 验证 P0-1 HLS 侧：
// 当主客户端（代理）故障（连接失败或返回 502 Bad Gateway）时，Fetcher 自动切换至备用直连客户端完成清单与分片拉取。
func TestFetcher_WithFallbackSwitchesToDirectOnProxyFailure(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:5.0,\nseg0.ts\n#EXT-X-ENDLIST\n"))
		case "/seg0.ts":
			_, _ = w.Write([]byte("segment-payload-bytes"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer target.Close()

	brokenProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer brokenProxy.Close()

	proxyURL, _ := url.Parse(brokenProxy.URL)
	proxyClient := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
	}

	var fallbackTriggered bool
	f := hls.NewFetcher(proxyClient, credentials.New(nil)).WithFallback(target.Client(), func() {
		fallbackTriggered = true
	})

	inspected, err := hls.Inspect(context.Background(), f, target.URL+"/index.m3u8")
	if err != nil {
		t.Fatalf("expected Inspect to succeed via fallback client, got: %v", err)
	}
	if !fallbackTriggered {
		t.Fatalf("expected onFallback callback to be invoked")
	}
	sel, err := hls.Resolve(context.Background(), f, target.URL+"/index.m3u8", inspected.Variants[0], "")
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	dir := t.TempDir()
	inputs, err := f.Download(context.Background(), sel.VideoPlaylist, dir, 2, nil)
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if len(inputs.Segments) != 1 {
		t.Fatalf("expected 1 segment, got %d", len(inputs.Segments))
	}
	got, err := os.ReadFile(filepath.Join(dir, inputs.Segments[0]))
	if err != nil || string(got) != "segment-payload-bytes" {
		t.Fatalf("unexpected segment content: %q, err=%v", string(got), err)
	}
}

// TestFetcher_WithFallbackWhenBothFailReturnsError 验证主代理返回 502 且备用直连也失败或返回 404 时，
// 正确返回错误，绝不出现 (nil, nil) 空指针或读取已关闭 Body。
func TestFetcher_WithFallbackWhenBothFailReturnsError(t *testing.T) {
	brokenProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer brokenProxy.Close()

	notFoundTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer notFoundTarget.Close()

	proxyURL, _ := url.Parse(brokenProxy.URL)
	proxyClient := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
	}

	f := hls.NewFetcher(proxyClient, credentials.New(nil)).WithFallback(notFoundTarget.Client(), nil)
	if _, err := hls.Inspect(context.Background(), f, notFoundTarget.URL+"/missing.m3u8"); err == nil {
		t.Fatalf("expected error when both proxy (502) and fallback target (404) fail")
	}

	// Closed fallback server (connection error on fallback after 502 on proxy)
	notFoundTarget.Close()
	if _, err := hls.Inspect(context.Background(), f, notFoundTarget.URL+"/missing.m3u8"); err == nil {
		t.Fatalf("expected error when proxy returns 502 and fallback fails to connect")
	}
}

// TestFetcher_WithFallbackChainPollsProxiesBeforeDirect 验证 HLS 多代理轮询回退链：
// P1 (502) -> P2 (正常) -> Direct，当 P1 失败但 P2 正常时切换到 P2 而非直接走 Direct。
func TestFetcher_WithFallbackChainPollsProxiesBeforeDirect(t *testing.T) {
	var directHits, p2Hits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Via-Proxy") == "" {
			directHits++
		}
		switch r.URL.Path {
		case "/index.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:5.0,\nseg0.ts\n#EXT-X-ENDLIST\n"))
		case "/seg0.ts":
			_, _ = w.Write([]byte("hls-via-second-proxy"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer target.Close()

	brokenP1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer brokenP1.Close()

	workingP2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p2Hits++
		outReq, err := http.NewRequestWithContext(r.Context(), r.Method, r.RequestURI, r.Body)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		outReq.Header.Set("X-Via-Proxy", "P2")
		resp, err := http.DefaultTransport.RoundTrip(outReq)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer workingP2.Close()

	p1URL, _ := url.Parse(brokenP1.URL)
	p1Client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(p1URL)}}

	p2URL, _ := url.Parse(workingP2.URL)
	p2Client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(p2URL)}}

	var switchedTo hls.FallbackTarget
	f := hls.NewFetcher(p1Client, credentials.New(nil)).WithFallbackChain([]hls.FallbackTarget{
		{Client: p2Client, ProxyAddr: workingP2.URL},
		{Client: target.Client(), DirectTransfer: true},
	}, func(chosen hls.FallbackTarget) {
		switchedTo = chosen
	})

	inspected, err := hls.Inspect(context.Background(), f, target.URL+"/index.m3u8")
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if f.UsedFallback() {
		t.Fatalf("expected UsedFallback() (direct) to be false when P2 succeeded")
	}
	if f.SwitchedProxyAddr() != workingP2.URL || switchedTo.ProxyAddr != workingP2.URL {
		t.Fatalf("expected fetcher to switch to P2 (%s), got %q", workingP2.URL, f.SwitchedProxyAddr())
	}
	sel, err := hls.Resolve(context.Background(), f, target.URL+"/index.m3u8", inspected.Variants[0], "")
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	dir := t.TempDir()
	if _, err := f.Download(context.Background(), sel.VideoPlaylist, dir, 2, nil); err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if p2Hits == 0 {
		t.Fatalf("expected requests to go through P2")
	}
	if directHits != 0 {
		t.Fatalf("expected 0 direct hits when P2 is working, got %d", directHits)
	}
}

// TestDownload_SegmentExponentialBackoffAndFatalFastFail 验证 P1-2：
// 1. 瞬态故障（500/429/503）重试之间具备指数退避等待，消除 0 延迟紧循环；
// 2. 确定性客户端错误（如 404 Not Found）立即失败，不白白消耗退避重试次数。
func TestDownload_SegmentExponentialBackoffAndFatalFastFail(t *testing.T) {
	restore := hls.SetRetryBaseDelayForTest(25 * time.Millisecond)
	defer restore()

	var transientHits atomic.Int32
	var fatalHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/transient.ts":
			n := transientHits.Add(1)
			if n <= 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte("recovered-segment"))
		case "/missing.ts":
			fatalHits.Add(1)
			w.WriteHeader(http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	// 1. 瞬态 503 失败两次后第三次成功：总耗时应体现至少 25ms + 50ms = 75ms 的指数退避
	plTransient := parseBody(t, server.URL+"/media.m3u8", "#EXTM3U\n#EXTINF:6.000,\ntransient.ts\n#EXT-X-ENDLIST\n")
	start := time.Now()
	if _, err := newTestFetcher().Download(context.Background(), plTransient, t.TempDir(), 1, nil); err != nil {
		t.Fatalf("expected transient segment to succeed after backoff retries, got: %v", err)
	}
	elapsed := time.Since(start)
	if transientHits.Load() != 3 {
		t.Fatalf("expected 3 attempts for transient segment, got %d", transientHits.Load())
	}
	if elapsed < 65*time.Millisecond {
		t.Fatalf("expected exponential backoff delay (>= 65ms), got %v", elapsed)
	}

	// 2. 404 Not Found 属于确定性客户端错误，应 1 次请求立即失败，不重试
	plFatal := parseBody(t, server.URL+"/media.m3u8", "#EXTM3U\n#EXTINF:6.000,\nmissing.ts\n#EXT-X-ENDLIST\n")
	if _, err := newTestFetcher().Download(context.Background(), plFatal, t.TempDir(), 1, nil); err == nil {
		t.Fatal("expected 404 segment to fail")
	}
	if fatalHits.Load() != 1 {
		t.Fatalf("expected fast fail on 404 with 1 request, got %d", fatalHits.Load())
	}
}

// TestDownload_AdaptiveConcurrencyUnderRateLimit 验证 P1-2：
// 当源站限制并发连接数（例如活跃并发超过 2 时返回 429 Too Many Requests）时，
// HLS 下载器即使以高并发（如 6）启动，也能通过退避与自适应流控将并发降至源站允许水位并顺利完成全部分片。
func TestDownload_AdaptiveConcurrencyUnderRateLimit(t *testing.T) {
	restore := hls.SetRetryBaseDelayForTest(15 * time.Millisecond)
	defer restore()

	const maxAllowedActive = 2
	var activeReqs atomic.Int32
	var rateLimitedCount atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := activeReqs.Add(1)
		defer activeReqs.Add(-1)

		if cur > maxAllowedActive {
			rateLimitedCount.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		time.Sleep(15 * time.Millisecond)
		_, _ = fmt.Fprintf(w, "data-%s", r.URL.Path)
	}))
	defer server.Close()

	var sb strings.Builder
	sb.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-VERSION:3\n")
	for i := range 12 {
		_, _ = fmt.Fprintf(&sb, "#EXTINF:6.000,\nseg%d.ts\n", i)
	}
	sb.WriteString("#EXT-X-ENDLIST\n")

	pl := parseBody(t, server.URL+"/media.m3u8", sb.String())
	dir := t.TempDir()
	inputs, err := newTestFetcher().Download(context.Background(), pl, dir, 6, nil)
	if err != nil {
		t.Fatalf("expected adaptive concurrency to survive 429 rate limiting, got: %v", err)
	}
	if len(inputs.Segments) != 12 {
		t.Fatalf("expected 12 segments, got %d", len(inputs.Segments))
	}
	if rateLimitedCount.Load() == 0 {
		t.Fatalf("expected initial high concurrency (6 > %d) to trigger at least one 429", maxAllowedActive)
	}
	for _, name := range inputs.Segments {
		if _, statErr := os.Stat(filepath.Join(dir, name)); statErr != nil {
			t.Fatalf("missing segment %s: %v", name, statErr)
		}
	}
}

// TestDownloadRateLimitedRetriesYieldConcurrencySlots 固定限流重试的收敛语义：
// 源站只允许 1 个并发、每个成功请求占住 40ms，退避只有 10ms。占着名额重试的分片会在
// 名额释放前把 3 次尝试全部撞成 429（Windows CI 上失败的就是这条路径）；退避期间让出
// 名额后，重试按收缩后的上限排队，6 个分片全部完成。
func TestDownloadRateLimitedRetriesYieldConcurrencySlots(t *testing.T) {
	restore := hls.SetRetryBaseDelayForTest(10 * time.Millisecond)
	defer restore()

	var active atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if active.Add(1) > 1 {
			active.Add(-1)
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		defer active.Add(-1)
		time.Sleep(40 * time.Millisecond)
		_, _ = fmt.Fprintf(w, "data-%s", r.URL.Path)
	}))
	defer server.Close()

	var sb strings.Builder
	sb.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-VERSION:3\n")
	for i := range 6 {
		_, _ = fmt.Fprintf(&sb, "#EXTINF:6.000,\nseg%d.ts\n", i)
	}
	sb.WriteString("#EXT-X-ENDLIST\n")

	pl := parseBody(t, server.URL+"/media.m3u8", sb.String())
	dir := t.TempDir()
	inputs, err := newTestFetcher().Download(context.Background(), pl, dir, 3, nil)
	if err != nil {
		t.Fatalf("expected rate-limited retries to wait for a free slot, got: %v", err)
	}
	for _, name := range inputs.Segments {
		if _, statErr := os.Stat(filepath.Join(dir, name)); statErr != nil {
			t.Fatalf("missing segment %s: %v", name, statErr)
		}
	}
}

// TestDownload_KeepAliveConnectionReuseAndStaleSelfHealing 验证 P2-2：
//  1. 连续下载多个小分片时复用底层 TCP/TLS Keep-Alive 连接（新建连接数远小于分片请求数）；
//  2. 当服务端在某个分片响应后主动掐断空闲连接或中途重置连接时，Fetcher 自动驱逐陈旧连接并立即自愈重连，
//     不消耗分片常规退避重试配额，顺利完成全部分片下载。
func TestDownload_KeepAliveConnectionReuseAndStaleSelfHealing(t *testing.T) {
	restore := hls.SetRetryBaseDelayForTest(200 * time.Millisecond)
	defer restore()

	var totalReqs atomic.Int32
	var closeDroppedOnce atomic.Bool
	var uniqueRemoteAddrs sync.Map

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uniqueRemoteAddrs.Store(r.RemoteAddr, struct{}{})
		reqNum := totalReqs.Add(1)

		// 在第 5 个请求时模拟服务端突然断开连接（Stale Keep-Alive / EOF）
		if reqNum == 5 && !closeDroppedOnce.Swap(true) {
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
		}
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = fmt.Fprintf(w, "segment-data-%s", r.URL.Path)
	}))
	defer server.Close()

	const segCount = 16
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-VERSION:3\n")
	for i := range segCount {
		_, _ = fmt.Fprintf(&sb, "#EXTINF:4.000,\nseg%d.ts\n", i)
	}
	sb.WriteString("#EXT-X-ENDLIST\n")

	pl := parseBody(t, server.URL+"/media.m3u8", sb.String())
	dir := t.TempDir()

	f := hls.NewFetcher(server.Client(), credentials.New(nil))
	start := time.Now()
	inputs, err := f.Download(context.Background(), pl, dir, 2, nil)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("expected HLS download to self-heal from closed connection and succeed, got: %v", err)
	}
	if len(inputs.Segments) != segCount {
		t.Fatalf("expected %d segments, got %d", segCount, len(inputs.Segments))
	}
	if !closeDroppedOnce.Load() {
		t.Fatalf("expected simulated connection drop to be triggered")
	}
	// 验证自愈重试未触发 200ms 常规退避等待
	if elapsed >= 180*time.Millisecond {
		t.Fatalf("expected stale connection self-healing to retry immediately without 200ms backoff, took %v", elapsed)
	}

	connCount := 0
	uniqueRemoteAddrs.Range(func(_, _ any) bool {
		connCount++
		return true
	})
	// 2 并发下载 16 个分片（外加 1 次断开重连），Keep-Alive 复用下总 TCP 连接数应远小于分片数（<= 4）
	if connCount > 4 {
		t.Fatalf("expected Keep-Alive connection reuse across %d segments (<= 4 TCP connections), got %d", segCount, connCount)
	}
}
