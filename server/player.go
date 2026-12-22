// 播放适配层：红果 App 流是 HEVC + CENC 加密，浏览器不能直接播。
// 这里提供三个端点：
//   /probe  取时长/分辨率（ffprobe + decryption_key）
//   /dec    解密 remux 成普通 MP4，支持 Range 拖动；未命中缓存时先快速生成"可边下边播"的 faststart 版本
//   /tc     实时转码 H.264 fMP4 流（pipe 给前端 MSE）——给 Chrome/Firefox
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	cacheDir   string
	ffmpegBin  = "ffmpeg"
	ffprobeBin = "ffprobe"

	probeMu    sync.Mutex
	probeCache = map[string]*probeInfo{}

	decMu     sync.Mutex
	decJobs   = map[string]*decJob{}
	decJitter = map[string]string{}
	decSem  = make(chan struct{}, 1) // 同一时间只做一个 remux，避免抢 CPU

	// decProbe 记录每个缓存文件的编码信息（codec/时长/大小），避免重复探测。
	decProbeMu sync.Mutex
	decProbe   = map[string]*decProbeInfo{}
)

type probeInfo struct {
	Duration float64 `json:"duration"`
	Width    int     `json:"width"`
	Height   int     `json:"height"`
	Video    string  `json:"video"`
	Audio    string  `json:"audio"`
	Error    string  `json:"error,omitempty"`
}

type decProbeInfo struct {
	Codec  string
	Height int
}

type decJob struct {
	ready chan struct{}
	path  string
	err   error
}

// streamParams 从查询参数里取 core 本地流服务的端口/路径/解密密钥。
// decryptArgs 返回解密参数；非 CENC 流（key 为空）不传 -decryption_key。
func decryptArgs(key string) []string {
	if key == "" {
		return nil
	}
	return []string{"-decryption_key", key}
}

func streamParams(r *http.Request) (port int, assetPath, key, cacheID string, err error) {
	query := r.URL.Query()
	port, err = strconv.Atoi(query.Get("port"))
	if err != nil || port <= 0 || port > 65535 {
		return 0, "", "", "", fmt.Errorf("端口无效")
	}
	assetPath = query.Get("path")
	if !strings.HasPrefix(assetPath, "/") || strings.Contains(assetPath, "..") ||
		strings.ContainsAny(assetPath, "\x00\r\n") {
		return 0, "", "", "", fmt.Errorf("路径无效")
	}
	key = strings.ToLower(query.Get("key"))
	if key != "" {
		if len(key) != 32 {
			return 0, "", "", "", fmt.Errorf("密钥无效")
		}
		if _, err := hex.DecodeString(key); err != nil {
			return 0, "", "", "", fmt.Errorf("密钥无效")
		}
	}
	// cacheID 是稳定的剧集标识（剧集 id+清晰度），用于缓存命名，避免会话 token 变化导致重复缓存。
	cacheID = strings.TrimSpace(query.Get("id"))
	if len(cacheID) > 200 || strings.ContainsAny(cacheID, "/\\\x00\r\n") {
		cacheID = ""
	}
	return port, assetPath, key, cacheID, nil
}

func localStreamURL(port int, assetPath string) string {
	return fmt.Sprintf("http://127.0.0.1:%d%s", port, assetPath)
}

func cacheKeyOf(port int, assetPath, key, cacheID string) string {
	seed := fmt.Sprintf("%d|%s|%s", port, assetPath, key)
	if cacheID != "" {
		seed = cacheID
	}
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:16])
}

// handleProbe 返回时长和分辨率，供前端设置 MSE 时间轴。
func handleProbe(w http.ResponseWriter, r *http.Request) {
	port, assetPath, key, cacheID, err := streamParams(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	cacheKey := cacheKeyOf(port, assetPath, key, cacheID)
	// 优先探测本地已解密的 mp4（快、稳，不受上游限流影响）。
	if decPath := decCachedPath(cacheKey); decPath != "" {
		probeMu.Lock()
		info := probeCache[cacheKey]
		probeMu.Unlock()
		if info == nil {
			info = runProbeFile(decPath)
			if info.Error == "" {
				probeMu.Lock()
				probeCache[cacheKey] = info
				probeMu.Unlock()
			}
		}
		if info.Error == "" {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "duration": info.Duration, "width": info.Width, "height": info.Height, "video": info.Video, "audio": info.Audio})
			return
		}
	}
	probeMu.Lock()
	info := probeCache[cacheKey]
	probeMu.Unlock()
	if info == nil {
		info = runProbe(localStreamURL(port, assetPath), key)
		if info.Error == "" {
			probeMu.Lock()
			probeCache[cacheKey] = info
			probeMu.Unlock()
		}
	}
	if info.Error != "" {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": info.Error})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "duration": info.Duration, "width": info.Width, "height": info.Height, "video": info.Video, "audio": info.Audio})
}

// decCachedPath 找到该 cacheKey 对应的已解密 mp4（含带版本后缀的命名）。
func decCachedPath(cacheKey string) string {
	dir := filepath.Join(cacheDir, "dec")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var best string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".mp4") {
			continue
		}
		if name == cacheKey+".mp4" || strings.HasPrefix(name, cacheKey+"-") {
			if info, err := e.Info(); err == nil && info.Size() > 0 && (best == "" || name > best) {
				best = name
			}
		}
	}
	if best == "" {
		return ""
	}
	return filepath.Join(dir, best)
}

func runProbeFile(path string) *probeInfo {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	args := []string{"-v", "error",
		"-show_entries", "format=duration",
		"-show_entries", "stream=codec_type,codec_name,width,height",
		"-of", "json", path}
	cmd := exec.CommandContext(ctx, ffprobeBin, args...)
	output, err := cmd.Output()
	if err != nil {
		return &probeInfo{Error: fmt.Sprintf("探测失败: %v", err)}
	}
	return parseProbe(output)
}

func runProbe(url, key string) *probeInfo {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	args := []string{"-v", "error"}
	args = append(args, decryptArgs(key)...)
	args = append(args,
		"-show_entries", "format=duration",
		"-show_entries", "stream=codec_type,codec_name,width,height",
		"-of", "json",
		url,
	)
	cmd := exec.CommandContext(ctx, ffprobeBin, args...)
	output, err := cmd.Output()
	if err != nil {
		detail := ""
		if exitErr, ok := err.(*exec.ExitError); ok {
			detail = strings.TrimSpace(string(exitErr.Stderr))
		}
		return &probeInfo{Error: fmt.Sprintf("探测失败: %v %s", err, detail)}
	}
	return parseProbe(output)
}

func parseProbe(output []byte) *probeInfo {
	var parsed struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
			CodecName string `json:"codec_name"`
			Width     int    `json:"width"`
			Height    int    `json:"height"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(output, &parsed); err != nil {
		return &probeInfo{Error: "探测结果解析失败"}
	}
	info := &probeInfo{}
	info.Duration, _ = strconv.ParseFloat(parsed.Format.Duration, 64)
	for _, stream := range parsed.Streams {
		switch stream.CodecType {
		case "video":
			info.Video = stream.CodecName
			info.Width, info.Height = stream.Width, stream.Height
		case "audio":
			info.Audio = stream.CodecName
		}
	}
	if info.Duration <= 0 {
		return &probeInfo{Error: "没有取到视频时长"}
	}
	return info
}

// handleDec 解密 remux 成普通 MP4 并缓存，之后用 http.ServeFile 提供 Range 拖动。
// 首次未命中缓存时，不等整片 remux 完成就先把已生成的 faststart 文件流式返回，
// 让浏览器立刻开始播放（moov 在文件头，边下边播）。
func handleDec(w http.ResponseWriter, r *http.Request) {
	port, assetPath, key, cacheID, err := streamParams(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	base := cacheKeyOf(port, assetPath, key, cacheID)
	// 优先用磁盘上已有的完整缓存（含上次运行留下的版本后缀文件，按名字取最新）。
	// 注意：文件可能被外部清理/删除（如用户手动清理缓存），所以每次都重新确认；
	// 缓存文件不见了就丢弃内存里的旧 job，重新走一次 buildDecFile。
	cached := decCachedPath(base)
	if cached == "" {
		decMu.Lock()
		if old, ok := decJobs[base]; ok {
			select {
			case <-old.ready:
			default:
			}
			delete(decJobs, base)
		}
		decMu.Unlock()
	}
	if cached != "" {
		if info, err := os.Stat(cached); err == nil && info.Size() > 0 {
			http.ServeFile(w, r, cached)
			return
		}
	}
	target := filepath.Join(cacheDir, "dec", base+".mp4")
	decMu.Lock()
	job, exists := decJobs[base]
	if !exists {
		job = &decJob{ready: make(chan struct{})}
		decJobs[base] = job
		url := localStreamURL(port, assetPath)
		log.Printf("dec start base=%s target=%s url=%s", base, target, url)
		go func() {
			job.path, job.err = buildDecFile(url, key, target)
			log.Printf("dec done base=%s path=%s err=%v", base, job.path, job.err)
			if job.err == nil && job.path != "" {
				decMu.Lock()
				decJitter[base] = strings.TrimPrefix(strings.TrimSuffix(filepath.Base(job.path), ".mp4"), base+"-")
				decMu.Unlock()
			}
			close(job.ready)
		}()
	}
	decMu.Unlock()

	// 已有缓存的 Range 请求：等整片完成再按 Range 服务（简单且正确）。
	if r.Header.Get("Range") != "" {
		select {
		case <-job.ready:
		case <-r.Context().Done():
			return
		}
		if job.err != nil {
			log.Printf("解密失败: %v", job.err)
			http.Error(w, "解密失败: "+job.err.Error(), http.StatusBadGateway)
			return
		}
		http.ServeFile(w, r, job.path)
		return
	}

	// 首次播放：边生成边下发 faststart 文件（moov 在头部，前端可立即起播）。
	// ffmpeg 的 +faststart 会在整片编码完成后再把 moov 搬到文件头，所以这里先等
	// 出现 moov（通常几百毫秒到 1 秒），之后就能边下边播。
	// 等 buildDecFile 先落盘出 .part（文件名带版本号），再等 moov 出现。
	// 同时监听 job.ready：若 job 已完成（常见于 ffmpeg 很快结束）就直接用最终文件，
	// 避免死等一个永远不会出现的 part/moov 超时（曾出现 20s 超时后 404 的问题）。
	part := target + ".part"
	waitStart := time.Now()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if found := latestDecPart(filepath.Dir(target), base); found != "" {
			part = found
			break
		}
		select {
		case <-job.ready:
			if job.err != nil {
				log.Printf("解密失败: %v", job.err)
				http.Error(w, "解密失败: "+job.err.Error(), http.StatusBadGateway)
				return
			}
			http.ServeFile(w, r, job.path)
			return
		default:
		}
		if time.Since(waitStart) >= 3*time.Second {
			break
		}
		time.Sleep(60 * time.Millisecond)
	}
	if part == target+".part" || !waitForMoov(part, 20*time.Second) {
		// 兜底：不再傻等，直接等整片完成（正常 1~3s）后 ServeFile。
		select {
		case <-job.ready:
		case <-r.Context().Done():
			return
		}
		if job.err != nil {
			log.Printf("解密失败: %v", job.err)
			http.Error(w, "解密失败: "+job.err.Error(), http.StatusBadGateway)
			return
		}
		http.ServeFile(w, r, job.path)
		return
	}
	f, ferr := os.Open(part)
	if ferr == nil {
		defer f.Close()
		if info, serr := f.Stat(); serr == nil && info.Size() > 0 {
			serveGrowingMP4(w, r, f, target, job)
			return
		}
	}
	// 没等到 part 文件就回退到"等整片完成"。
	select {
	case <-job.ready:
	case <-r.Context().Done():
		return
	}
	if job.err != nil {
		log.Printf("解密失败: %v", job.err)
		http.Error(w, "解密失败: "+job.err.Error(), http.StatusBadGateway)
		return
	}
	http.ServeFile(w, r, job.path)
}

// waitForMoov 等待 faststart 输出出现 moov 原子（即首帧可播），最多 timeout。
func waitForMoov(path string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	start := time.Now()
	lastLog := time.Time{}
	lastSize := int64(-1)
	for time.Now().Before(deadline) {
		info, err := os.Stat(path)
		if err == nil && info.Size() > 4096 {
			if hasMoov(path) {
				log.Printf("waitForMoov 就绪 %s %s size=%d", path, time.Since(start).Round(time.Millisecond), info.Size())
				return true
			}
			if info.Size() != lastSize && time.Since(lastLog) > 500*time.Millisecond {
				log.Printf("waitForMoov 等待中 size=%d moov=false", info.Size())
				lastLog = time.Now()
				lastSize = info.Size()
			}
		}
		time.Sleep(120 * time.Millisecond)
	}
	log.Printf("waitForMoov 超时 %s %s", path, time.Since(start).Round(time.Millisecond))
	return false
}

// hasMoov 检查文件前 8MB 内是否已出现 moov 原子（ffmpeg faststart 会把它放在最前）。
func hasMoov(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 8<<20)
	n, _ := f.ReadAt(buf, 0)
	// 不能用 strings.Contains：moov 是 4 字节二进制标记，按字节比对更稳。
	for i := 0; i+4 <= n; i++ {
		if buf[i] == 'm' && buf[i+1] == 'o' && buf[i+2] == 'o' && buf[i+3] == 'v' {
			return true
		}
	}
	return false
}

// serveGrowingMP4 把正在生成的 mp4 边生成边写给客户端；文件生成完后自动结束。
func serveGrowingMP4(w http.ResponseWriter, r *http.Request, f *os.File, target string, job *decJob) {
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Accept-Ranges", "none")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 256<<10)
	offset := int64(0)
	done := make(chan struct{})
	go func() { <-job.ready; close(done) }()
	for {
		// 先读完当前所有可读数据
		for {
			n, err := f.ReadAt(buf, offset)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return
				}
				offset += int64(n)
				if flusher != nil {
					flusher.Flush()
				}
			}
			if err != nil {
				break
			}
			if n == 0 {
				break
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-done:
			// 收尾：把剩余部分写完再退出
			for {
				n, err := f.ReadAt(buf, offset)
				if n > 0 {
					if _, werr := w.Write(buf[:n]); werr != nil {
						return
					}
					offset += int64(n)
				}
				if err != nil || n == 0 {
					return
				}
			}
		default:
			time.Sleep(80 * time.Millisecond)
		}
	}
}

func buildDecFile(url, key, target string) (string, error) {
	if !strings.Contains(strings.TrimSuffix(filepath.Base(target), ".mp4"), "-") {
		if info, err := os.Stat(target); err == nil && info.Size() > 0 {
			return target, nil
		}
	}
	decSem <- struct{}{}
	defer func() { <-decSem }()
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", err
	}
	ver := fmt.Sprintf("%x", uint64(time.Now().UnixNano()))
	baseNoExt := strings.TrimSuffix(target, ".mp4")
	tmp := baseNoExt + "." + ver + ".part"
	{
		// 上次异常退出可能留下半截 part，先清掉，避免 waitForMoov 读到旧文件。
		os.Remove(tmp)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
	args = append(args, decryptArgs(key)...)
	args = append(args,
		"-i", url,
		"-c", "copy",
		"-movflags", "frag_keyframe+empty_moov+default_base_moof",
		"-f", "mp4",
		tmp,
	)
	cmd := exec.CommandContext(ctx, ffmpegBin, args...)
	if output, err := cmd.CombinedOutput(); err != nil {
		// 某些源（如 hvc1 标签与 avc1 编码冲突）会报 tag 不兼容：去掉 -tag:v 再试一次。
		os.Remove(tmp)
		args2 := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
		args2 = append(args2, decryptArgs(key)...)
		args2 = append(args2,
			"-i", url,
			"-c", "copy",
			"-movflags", "frag_keyframe+empty_moov+default_base_moof",
			"-f", "mp4",
			tmp,
		)
		cmd2 := exec.CommandContext(ctx, ffmpegBin, args2...)
		if _, err2 := cmd2.CombinedOutput(); err2 != nil {
			os.Remove(tmp)
			return "", fmt.Errorf("%v %s", err, strings.TrimSpace(string(output)))
		}
	}
	final := strings.TrimSuffix(target, ".mp4") + "-" + ver + ".mp4"
	if decCachedPath(target[:len(target)-4]) != "" {
		// 并发/重复构建：已存在完整版本时直接复用，避免文件名叠加。
		os.Remove(tmp)
		return decCachedPath(target[:len(target)-4]), nil
	}
	if err := os.Rename(tmp, final); err != nil {
		os.Remove(tmp)
		return "", err
	}
	target = final
	pruneCache(filepath.Dir(target), 4<<30)
	return target, nil
}

// pruneCache 在缓存超过上限时按修改时间删旧文件。
func pruneCache(dir string, limit int64) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type item struct {
		path string
		size int64
		mod  time.Time
	}
	items := make([]item, 0, len(entries))
	var total int64
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".mp4") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		items = append(items, item{filepath.Join(dir, entry.Name()), info.Size(), info.ModTime()})
		total += info.Size()
	}
	if total <= limit {
		return
	}
	sort.Slice(items, func(i, j int) bool { return items[i].mod.Before(items[j].mod) })
	for _, it := range items {
		if total <= limit {
			break
		}
		if os.Remove(it.path) == nil {
			total -= it.size
		}
	}
}

// handleTranscode 把加密 HEVC 实时转成 H.264 fMP4 流，供前端 MSE 播放。
// start 为起点秒数（拖动/续播），h 为输出高度上限。
// latestDecPart 返回该 base 最近写入的 .part 文件（buildDecFile 用 base.<ver>.part）。
func latestDecPart(dir, base string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var best string
	var bestMod time.Time
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".part") {
			continue
		}
		if name != base+".part" && !strings.HasPrefix(name, base+".") {
			continue
		}
		if info, err := e.Info(); err == nil && info.ModTime().After(bestMod) {
			best = filepath.Join(dir, name)
			bestMod = info.ModTime()
		}
	}
	return best
}

func streamCacheID(r *http.Request) string {
	return strings.TrimSpace(r.URL.Query().Get("id"))
}

func handleTranscode(w http.ResponseWriter, r *http.Request) {
	port, assetPath, key, _, err := streamParams(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	start, _ := strconv.ParseFloat(r.URL.Query().Get("start"), 64)
	if start < 0 {
		start = 0
	}
	height, _ := strconv.Atoi(r.URL.Query().Get("h"))
	if raw := r.URL.Query().Get("h"); raw == "" {
		height = 720
	}
	switch height {
	case 360, 480, 540, 720, 1080:
	default:
		height = 720
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// 有本地已解密 mp4 时直接从磁盘读（免解密、免上游、可秒级 seek）。
	input := localStreamURL(port, assetPath)
	decKey := key
	if decPath := decCachedPath(cacheKeyOf(port, assetPath, key, streamCacheID(r))); decPath != "" {
		input = decPath
		decKey = ""
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin"}
	if decKey != "" {
		args = append(args, decryptArgs(decKey)...)
	}
	if start > 0 {
		args = append(args, "-ss", strconv.FormatFloat(start, 'f', 3, 64))
	}
	args = append(args,
		"-i", input,
		"-c:v", "libx264",
		"-preset", "ultrafast",
		"-tune", "zerolatency",
		"-profile:v", "baseline",
		"-level", "3.1",
		"-pix_fmt", "yuv420p",
		"-vf", fmt.Sprintf("scale=-2:%d", height),
		"-c:a", "copy",
		"-movflags", "frag_keyframe+empty_moov+default_base_moof",
		"-f", "mp4",
		"pipe:1",
	)
	cmd := exec.CommandContext(ctx, ffmpegBin, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		http.Error(w, "转码启动失败", http.StatusInternalServerError)
		return
	}
	var stderr strings.Builder
	cmd.Stderr = &limitedWriter{target: &stderr, limit: 8 << 10}
	if err := cmd.Start(); err != nil {
		http.Error(w, "转码启动失败", http.StatusInternalServerError)
		return
	}
	log.Printf("转码开始: start=%.1fs h=%d", start, height)

	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	buffer := make([]byte, 64<<10)
	for {
		n, readErr := stdout.Read(buffer)
		if n > 0 {
			if _, writeErr := w.Write(buffer[:n]); writeErr != nil {
				cancel()
				break
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			break
		}
	}
	waitErr := cmd.Wait()
	if waitErr != nil && ctx.Err() == nil {
		log.Printf("转码异常: %v (%s)", waitErr, strings.TrimSpace(stderr.String()))
	}
}

type limitedWriter struct {
	target  io.Writer
	limit   int
	written int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	total := len(p)
	if w.written >= w.limit {
		return total, nil
	}
	remain := w.limit - w.written
	chunk := p
	if len(chunk) > remain {
		chunk = chunk[:remain]
	}
	n, err := w.target.Write(chunk)
	w.written += n
	return total, err
}
