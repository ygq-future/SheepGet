package media

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	mp4codecs "github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
)

type fmp4InitFile struct {
	path   string
	prefix string
	tracks map[int]*track
}

func (a *accumulator) registerInitTracks(initTracks []*fmp4.InitTrack, base, sourceLabel string) (map[int]*track, error) {
	if len(initTracks) == 0 {
		return nil, unsupportedf("%s 里没有声明任何媒体轨", base)
	}
	seen := map[trackKind]bool{}
	tracksMap := make(map[int]*track, len(initTracks))
	for _, it := range initTracks {
		kind, name, err := fmp4CodecKind(it.Codec)
		if err != nil {
			return nil, err
		}
		if seen[kind] {
			return nil, unsupportedf("%s里有多路%s轨，暂不支持拼成一份成品", sourceLabel, kind)
		}
		seen[kind] = true

		if it.TimeScale == 0 {
			return nil, unsupportedf("%s 缺少时间基", name)
		}
		t := a.trackFor(kind, name)
		if t.timeScale != 0 && t.timeScale != it.TimeScale {
			return nil, unsupportedf("%s 的时间基前后不一致（%d / %d）", name, t.timeScale, it.TimeScale)
		}
		t.timeScale = it.TimeScale
		t.mp4Codec = it.Codec
		t.durationsFromContainer = true
		tracksMap[it.ID] = t
	}
	return tracksMap, nil
}

func (a *accumulator) ingestFMP4Parts(parts fmp4.Parts, tracksMap map[int]*track, base, undeclaredLabel string) error {
	for _, part := range parts {
		for _, pt := range part.Tracks {
			t := tracksMap[pt.ID]
			if t == nil {
				return unsupportedf("%s 引用了%s %d", base, undeclaredLabel, pt.ID)
			}
			ts := int64(pt.BaseTime)
			for _, s := range pt.Samples {
				pts := ts + int64(s.PTSOffset)
				if err := a.appendSample(t, sample{
					pts:      pts,
					dts:      ts,
					nonSync:  s.IsNonSyncSample,
					duration: s.Duration,
				}, s.Payload); err != nil {
					return err
				}
				ts += int64(s.Duration)
			}
		}
	}
	return nil
}

// readFMP4Init 解析初始化片段，得到轨道的时间基与编解码参数。
// fMP4 的媒体分片里只有样本，没有这些声明，因此初始化片段是必需输入。
func (a *accumulator) readFMP4Init(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()

	base := filepath.Base(path)
	var init fmp4.Init
	if err := init.Unmarshal(file); err != nil {
		return unsupportedf("%s 不是可解析的 fMP4 初始化片段: %v", base, err)
	}
	tracksMap, err := a.registerInitTracks(init.Tracks, base, "初始化片段")
	if err != nil {
		return err
	}

	prefix := ""
	if idx := strings.Index(base, "init"); idx > 0 {
		prefix = base[:idx]
	}
	a.initFiles = append(a.initFiles, fmp4InitFile{
		path:   path,
		prefix: prefix,
		tracks: tracksMap,
	})
	return nil
}

func (a *accumulator) findInitForPart(partPath string) *fmp4InitFile {
	if len(a.initFiles) == 1 {
		return &a.initFiles[0]
	}
	base := filepath.Base(partPath)
	for i := range a.initFiles {
		if a.initFiles[i].prefix != "" && strings.HasPrefix(base, a.initFiles[i].prefix) {
			return &a.initFiles[i]
		}
	}
	if len(a.initFiles) > 0 {
		return &a.initFiles[0]
	}
	return nil
}

// readFMP4Part 解析一个 fMP4 媒体分片。样本负载原样取出：fMP4 里的样本本来就是
// 长度前缀格式，与成品需要的完全一致，因此这里没有任何转码或重排。
func (a *accumulator) readFMP4Part(path string) error {
	base := filepath.Base(path)
	if len(a.initFiles) == 0 {
		return unsupportedf("%s 是 fMP4 分片，但缺少初始化片段（EXT-X-MAP）", base)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	var parts fmp4.Parts
	if err := parts.Unmarshal(data); err != nil {
		return unsupportedf("%s 不是可解析的 fMP4 分片: %v", base, err)
	}
	if len(parts) == 0 {
		return unsupportedf("%s 里没有媒体数据", base)
	}

	initFile := a.findInitForPart(path)
	if initFile == nil {
		return unsupportedf("%s 没有找到对应的初始化片段", base)
	}
	return a.ingestFMP4Parts(parts, initFile.tracks, base, "初始化片段里没有声明的轨道")
}

func (a *accumulator) addStream(path string) error {
	if a.kind == containerTS {
		return unsupportedf("MPEG-TS 下载不应走完整 fMP4 流合并")
	}
	a.kind = containerFMP4
	return a.readFMP4Stream(path)
}

// readTopLevelBoxHeader 从 file 当前偏移读取一个 ISO BMFF 顶层盒头，返回盒类型与完整字节大小。
func readTopLevelBoxHeader(file *os.File, offset, fileSize int64) (boxType string, boxSize int64, err error) {
	if offset >= fileSize {
		return "", 0, io.EOF
	}
	var hdr [8]byte
	if _, err := file.ReadAt(hdr[:], offset); err != nil {
		return "", 0, err
	}
	size32 := binary.BigEndian.Uint32(hdr[0:4])
	boxType = string(hdr[4:8])
	hdrSize := int64(8)

	switch size32 {
	case 0:
		boxSize = fileSize - offset
	case 1:
		var ext [8]byte
		if _, err := file.ReadAt(ext[:], offset+8); err != nil {
			return "", 0, err
		}
		boxSize = int64(binary.BigEndian.Uint64(ext[:]))
		hdrSize = 16
	default:
		boxSize = int64(size32)
	}
	if boxSize < hdrSize || offset+boxSize > fileSize {
		return "", 0, fmt.Errorf("非法 ISO BMFF 盒 %q（偏移 %d，大小 %d）", boxType, offset, boxSize)
	}
	return boxType, boxSize, nil
}

// readFMP4Stream 流式解析单文件完整 fMP4 流（如 DASH .m4s：ftyp+moov 后紧跟 sidx/moof+mdat），
// 每次仅把单个 moof+mdat 片段读入内存，避免大体积视频一次性整文件常驻内存。
func (a *accumulator) readFMP4Stream(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return err
	}
	fileSize := info.Size()
	base := filepath.Base(path)

	var init fmp4.Init
	if err := init.Unmarshal(file); err != nil {
		return unsupportedf("%s 不是可解析的 fMP4 流: %v", base, err)
	}
	tracksMap, err := a.registerInitTracks(init.Tracks, base, "fMP4 流")
	if err != nil {
		return err
	}

	var fragBuf []byte
	totalParts := 0
	var offset int64
	for offset < fileSize {
		boxType, boxSize, err := readTopLevelBoxHeader(file, offset, fileSize)
		if err == io.EOF {
			break
		}
		if err != nil {
			return unsupportedf("%s 的媒体分片不可解析: %v", base, err)
		}
		if boxType != "moof" {
			offset += boxSize
			continue
		}

		fragStart := offset
		cursor := offset + boxSize
		fragEnd := int64(0)
		for cursor < fileSize {
			nextType, nextSize, err := readTopLevelBoxHeader(file, cursor, fileSize)
			if err != nil {
				return unsupportedf("%s 的媒体分片不可解析: %v", base, err)
			}
			if nextType == "mdat" {
				fragEnd = cursor + nextSize
				break
			}
			if nextType == "moof" {
				break
			}
			cursor += nextSize
		}
		if fragEnd == 0 {
			return unsupportedf("%s 的媒体分片缺少与 moof 对应的 mdat", base)
		}

		fragLen := fragEnd - fragStart
		if int64(cap(fragBuf)) < fragLen {
			fragBuf = make([]byte, fragLen)
		} else {
			fragBuf = fragBuf[:fragLen]
		}
		if _, err := file.ReadAt(fragBuf, fragStart); err != nil {
			return err
		}

		var parts fmp4.Parts
		if err := parts.Unmarshal(fragBuf); err != nil {
			return unsupportedf("%s 的媒体分片不可解析: %v", base, err)
		}
		if err := a.ingestFMP4Parts(parts, tracksMap, base, "未声明的轨道"); err != nil {
			return err
		}
		totalParts += len(parts)
		offset = fragEnd
	}
	if totalParts == 0 {
		return unsupportedf("%s 里没有媒体数据", base)
	}
	return nil
}

func fmp4CodecKind(codec mp4codecs.Codec) (trackKind, string, error) {
	switch codec.(type) {
	case *mp4codecs.H264:
		return kindVideo, "H.264 视频轨", nil
	case *mp4codecs.H265:
		return kindVideo, "H.265 视频轨", nil
	case *mp4codecs.AV1:
		return kindVideo, "AV1 视频轨", nil
	case *mp4codecs.VP9:
		return kindVideo, "VP9 视频轨", nil
	case *mp4codecs.MPEG4Audio:
		return kindAudio, "AAC 音频轨", nil
	case *mp4codecs.Opus:
		return kindAudio, "Opus 音频轨", nil
	case *mp4codecs.FLAC:
		return kindAudio, "FLAC 音频轨", nil
	case *mp4codecs.AC3:
		return kindAudio, "AC-3 音频轨", nil
	case *mp4codecs.EAC3:
		return kindAudio, "E-AC-3 音频轨", nil
	}
	return kindVideo, "", unsupportedf("fMP4 初始化片段里的编码 %s 暂不支持", describeCodec(codec))
}

func describeCodec(codec mp4codecs.Codec) string {
	switch codec.(type) {
	case *mp4codecs.MPEG4Video:
		return "MPEG-4 视频"
	case *mp4codecs.MPEG1Video:
		return "MPEG-1/2 视频"
	case *mp4codecs.MJPEG:
		return "M-JPEG"
	case *mp4codecs.MPEG1Audio:
		return "MPEG-1/2 音频"
	case *mp4codecs.LPCM:
		return "LPCM 音频"
	}
	return fmt.Sprintf("%T", codec)
}
