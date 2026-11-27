package engine

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"sheep-get/internal/hls"
	"sheep-get/internal/task"
)

// speedProbeListener 记录传输期间广播出来的任务快照。
type speedProbeListener struct {
	mu      sync.Mutex
	updates []*task.Task
}

func (l *speedProbeListener) OnTaskUpdated(t *task.Task) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.updates = append(l.updates, t.Clone())
}

// TestRunHLSTransferMarksEverySegmentDone 固定 HLS 分片进度数组的来源：进度回调只带增量，
// 任务数组必须靠把每个增量并进去得到完整结果——界面正是按这份比例把进度条画成分段条。
func TestRunHLSTransferMarksEverySegmentDone(t *testing.T) {
	const segments = 5

	var playlist strings.Builder
	playlist.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-VERSION:3\n")
	for i := range segments {
		fmt.Fprintf(&playlist, "#EXTINF:6.000,\nseg%d.ts\n", i)
	}
	playlist.WriteString("#EXT-X-ENDLIST\n")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(playlist.String()))
			return
		}
		_, _ = w.Write([]byte("segment payload"))
	}))
	defer srv.Close()

	mgr, _ := newFinalizeTestManager(t)
	playlistURL := srv.URL + "/media.m3u8"
	tk := &task.Task{
		ID:             "hls-progress",
		Filename:       "clip.mp4",
		Directory:      t.TempDir(),
		MaxConcurrency: 3,
		Media:          &hls.Source{PlaylistURL: playlistURL, Variant: hls.Variant{URI: playlistURL}},
	}

	inputs, err := mgr.runHLSTransfer(context.Background(), tk, nil)
	if err != nil {
		t.Fatalf("runHLSTransfer: %v", err)
	}
	if len(inputs.Segments) != segments {
		t.Fatalf("expected %d segments, got %d", segments, len(inputs.Segments))
	}
	if tk.SegmentsTotal != segments || tk.SegmentsDone != segments {
		t.Fatalf("segment counts = %d/%d, want %d/%d", tk.SegmentsDone, tk.SegmentsTotal, segments, segments)
	}
	if len(tk.SegmentProgress) != segments {
		t.Fatalf("progress length = %d, want %d", len(tk.SegmentProgress), segments)
	}
	for i, ratio := range tk.SegmentProgress {
		if ratio != 1 {
			t.Fatalf("segment %d was never marked done: %v", i, tk.SegmentProgress)
		}
	}
}

// TestRunHLSTransferReportsLiveSpeedAndBytes 固定用户可见的那条路径：服务器慢慢吐出响应体时，
// 传输期间就必须发出带真实速度与中间字节数的快照。只按「整片落盘」发布会让速度整段停在 0，
// 最后几片一起完成时再跳成一个远高于真实带宽的数字。
func TestRunHLSTransferReportsLiveSpeedAndBytes(t *testing.T) {
	const payloadSize = 512 * 1024
	payload := bytes.Repeat([]byte("x"), payloadSize)
	playlist := "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-VERSION:3\n#EXTINF:6.000,\nseg0.ts\n#EXT-X-ENDLIST\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = fmt.Fprint(w, playlist)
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
			time.Sleep(200 * time.Millisecond)
		}
	}))
	defer srv.Close()

	mgr, _ := newFinalizeTestManager(t)
	listener := &speedProbeListener{}
	mgr.AddListener(listener)

	ctx := context.Background()
	playlistURL := srv.URL + "/media.m3u8"
	tk := &task.Task{
		ID:             "hls-live-progress",
		Filename:       "clip.mp4",
		Directory:      t.TempDir(),
		MaxConcurrency: 1,
		Media:          &hls.Source{PlaylistURL: playlistURL, Variant: hls.Variant{URI: playlistURL}},
	}
	sink := newProgressSink(ctx, mgr, tk.ID, 0, time.Now())
	if _, err := mgr.runHLSTransfer(ctx, tk, sink); err != nil {
		t.Fatalf("runHLSTransfer: %v", err)
	}

	listener.mu.Lock()
	defer listener.mu.Unlock()
	var sawPartial, sawLiveSpeed bool
	for _, update := range listener.updates {
		if update.Downloaded <= 0 || update.Downloaded >= payloadSize {
			continue
		}
		sawPartial = true
		if update.Speed > 0 {
			sawLiveSpeed = true
		}
	}
	if !sawPartial {
		t.Fatal("传输期间没有发出中间字节数的快照：进行中的分片字节没有被汇报")
	}
	if !sawLiveSpeed {
		t.Fatal("传输期间没有发出带速度的快照：单看完成事件折算速度会让整段下载显示 0")
	}
}
