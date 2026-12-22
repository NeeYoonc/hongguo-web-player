package main

// App 接口取流通道（2026-11-16 起红果收紧后的正式通路）
//
// 背景：红果 App 取流接口对旧签名（Gorgon/Argus/Ladon）返回 200 空体，网页端
// `_ROUTER_DATA` 也不再带播放地址。官方 App 仍能播，说明新通道是 MetaSec v5 签名
// + sinfonlinea 域。
//
// 本文件不重新实现 v5 签名，而是旁路复用 vendor 进仓库的 Rust 实现（nas/vendor）：
//   - 侧车 `hg-resolve`：匿名设备注册 → 详情注册 content_type → v5 取流 → 派生 CENC 密钥
//   - 输出一行 JSON：{ok,url,encrypted,codec,definition,qualities,key_hex,cenc_key_hex,content_type}
//   - 服务端把 CDN 地址包成 /appplay/<sid>/<vid>/<def> 反向代理，前端沿用既有 /dec 链路
//
// 性能要点（实测 NAS）：
//   - core 的旧通道失败重试要 2.5~4s，侧车只要 ~1.3s → 默认侧车优先
//   - 侧车每集都拉详情 +1s → 按剧缓存 content_type，后续用 --ct 跳过
//   - 前端预取走 action=preload（不是 resolve）→ 这里也接上，把下一集 URL 预热进缓存

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const appPlayUA = "Mozilla/5.0 (Linux; Android 12; SM-A556B) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/157.0.0.0 Mobile Safari/537.36"

type appPlayInfo struct {
	URL         string `json:"url"`
	Encrypted   bool   `json:"encrypted"`
	Codec       string `json:"codec"`
	Definition  int    `json:"definition"`
	KeyHex      string `json:"key_hex"`
	CENCKeyHex  string `json:"cenc_key_hex"`
	ContentType int    `json:"content_type"`
	Qualities   []int  `json:"qualities"`
	FetchedAt   time.Time
}

func sidecarBin() string {
	if v := strings.TrimSpace(os.Getenv("HONGGUO_RESOLVE_BIN")); v != "" {
		return v
	}
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), "hg-resolve")
		if _, statErr := os.Stat(candidate); statErr == nil {
			return candidate
		}
	}
	return "hg-resolve"
}

// sidecarReady：侧车存在且未被显式禁用（HONGGUO_RESOLVE_FIRST=0 可强制回旧顺序）。
func sidecarReady() bool {
	if strings.TrimSpace(os.Getenv("HONGGUO_RESOLVE_FIRST")) == "0" {
		return false
	}
	if _, err := exec.LookPath(sidecarBin()); err == nil {
		return true
	}
	_, err := os.Stat(sidecarBin())
	return err == nil
}

func sidecarDeviceFile() string {
	if v := strings.TrimSpace(os.Getenv("HONGGUO_DEVICE_JSON")); v != "" {
		return v
	}
	if dataRoot != "" {
		return filepath.Join(dataRoot, "hg-device.json")
	}
	return "hg-device.json"
}

var (
	seriesCTMu sync.Mutex
	seriesCT   = map[string]int{}
)

func cachedContentType(sid string) int {
	seriesCTMu.Lock()
	defer seriesCTMu.Unlock()
	return seriesCT[sid]
}

func rememberContentType(sid string, ct int) {
	if sid == "" || ct <= 0 {
		return
	}
	seriesCTMu.Lock()
	seriesCT[sid] = ct
	seriesCTMu.Unlock()
}

// resolveAppPlay 调侧车取一集播放地址（含派生后的 CENC 密钥）。
func resolveAppPlay(ctx context.Context, sid, vid string, def int) (*appPlayInfo, error) {
	if sid == "" || vid == "" {
		return nil, errors.New("缺少剧集 id")
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	args := []string{sid, vid}
	if def > 0 {
		args = append(args, strconv.Itoa(def))
	}
	if ct := cachedContentType(sid); ct > 0 {
		args = append(args, "--ct", strconv.Itoa(ct))
	}
	args = append(args, "--device", sidecarDeviceFile())

	cmd := exec.CommandContext(ctx, sidecarBin(), args...)
	cmd.Env = append(os.Environ(), "NO_COLOR=1")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	var last string
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "{") {
			last = lines[i]
			break
		}
	}
	if last == "" {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" && err != nil {
			msg = err.Error()
		}
		return nil, fmt.Errorf("取流侧车无输出: %s", truncate(msg, 300))
	}
	var info struct {
		OK          bool   `json:"ok"`
		Error       string `json:"error"`
		URL         string `json:"url"`
		Enc         bool   `json:"encrypted"`
		Codec       string `json:"codec"`
		Def         int    `json:"definition"`
		KeyHex      string `json:"key_hex"`
		CencKey     string `json:"cenc_key_hex"`
		ContentType int    `json:"content_type"`
		Qualities   []int  `json:"qualities"`
	}
	if err := json.Unmarshal([]byte(last), &info); err != nil {
		return nil, fmt.Errorf("取流侧车返回异常: %v", err)
	}
	if !info.OK || info.URL == "" {
		reason := info.Error
		if reason == "" {
			reason = "未知错误"
		}
		return nil, fmt.Errorf("App 取流失败：%s", truncate(reason, 300))
	}
	if info.CencKey == "" && info.KeyHex != "" {
		info.CencKey = info.KeyHex
	}
	rememberContentType(sid, info.ContentType)
	return &appPlayInfo{
		URL:         info.URL,
		Encrypted:   info.Enc,
		Codec:       info.Codec,
		Definition:  info.Def,
		KeyHex:      info.KeyHex,
		CENCKeyHex:  info.CencKey,
		ContentType: info.ContentType,
		Qualities:   info.Qualities,
		FetchedAt:   time.Now(),
	}, nil
}

var (
	appPlayMu    sync.Mutex
	appPlayCache = map[string]*appPlayInfo{}
	appWarmed    = map[string]bool{}
)

// parseSession 解析 app-<sid>-<vid> 会话串。
func parseSession(session string) (sid, vid string, def int, ok bool) {
	rest := strings.TrimPrefix(session, "app-")
	parts := strings.Split(rest, "-")
	if len(parts) != 2 || !isDigits(parts[0]) || !isDigits(parts[1]) {
		return "", "", 0, false
	}
	return parts[0], parts[1], 0, true
}

const appPlayTTL = 45 * time.Minute

func appPlayKey(sid, vid string, def int) string {
	return sid + "|" + vid + "|" + strconv.Itoa(def)
}

func cachedAppPlay(sid, vid string, def int) *appPlayInfo {
	appPlayMu.Lock()
	defer appPlayMu.Unlock()
	if info, ok := appPlayCache[appPlayKey(sid, vid, def)]; ok && time.Since(info.FetchedAt) < appPlayTTL {
		return info
	}
	return nil
}

func storeAppPlay(sid, vid string, def int, info *appPlayInfo) {
	appPlayMu.Lock()
	appPlayCache[appPlayKey(sid, vid, def)] = info
	appPlayMu.Unlock()
	go warmFirstSegment(sid, vid, def)
}

// warmFirstSegment 预热 CDN 首段字节（异步，仅一次）：首个 Range 请求（0..WARM_BYTES-1）
// 会经过 /appplay 代理被 core 的本地流服务写入内存缓存，后续播放/解密直接命中。
const appWarmBytes = 2 << 20

func warmFirstSegment(sid, vid string, def int) {
	if sid == "" || vid == "" || listenPort == 0 {
		return
	}
	key := "warm:" + sid + "|" + vid + "|" + strconv.Itoa(def)
	appPlayMu.Lock()
	if _, ok := appWarmed[key]; ok {
		appPlayMu.Unlock()
		return
	}
	appWarmed[key] = true
	appPlayMu.Unlock()
	url := fmt.Sprintf("http://127.0.0.1:%d/appplay/%s/%s/%d", listenPort, sid, vid, def)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", appWarmBytes-1))
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		log.Printf("warm 首段失败 sid=%s vid=%s err=%v", sid, vid, err)
		return
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	log.Printf("warm 首段完成 sid=%s vid=%s status=%d", sid, vid, resp.StatusCode)
}

// appWarmFirstSegment 从 resolve 响应里提取 sid/vid，后台预热首段。
func appWarmFirstSegment(response string) {
	var res struct {
		OK   bool `json:"ok"`
		Data struct {
			Session string `json:"session"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(response), &res) != nil || !res.OK {
		return
	}
	sid, vid, _, ok := parseSession(res.Data.Session)
	if ok {
		warmFirstSegment(sid, vid, 0)
	}
}

// handleAppPlay 反向代理红果 CDN 流：/appplay/<sid>/<vid>/<def>，透传 Range。
func handleAppPlay(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/appplay/")
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || !isDigits(parts[0]) || !isDigits(parts[1]) || !isDigits(parts[2]) {
		http.Error(w, "bad appplay path", http.StatusBadRequest)
		return
	}
	sid, vid := parts[0], parts[1]
	def, _ := strconv.Atoi(parts[2])
	info := cachedAppPlay(sid, vid, def)
	if info == nil {
		resolved, err := resolveAppPlay(r.Context(), sid, vid, def)
		if err != nil {
			log.Printf("appplay 取流失败 sid=%s vid=%s err=%v", sid, vid, err)
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		info = resolved
		storeAppPlay(sid, vid, def, info)
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, info.URL, nil)
	if err != nil {
		http.Error(w, "bad upstream request", http.StatusBadGateway)
		return
	}
	req.Header.Set("User-Agent", appPlayUA)
	if value := r.Header.Get("Range"); value != "" {
		req.Header.Set("Range", value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		http.Error(w, "上游请求失败: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, header := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified", "ETag"} {
		if value := resp.Header.Get(header); value != "" {
			w.Header().Set(header, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

func resolveTarget(payload map[string]any) (sid, vid string, def int) {
	drama, _ := payload["drama"].(map[string]any)
	chapter, _ := payload["chapter"].(map[string]any)
	sid = strings.TrimPrefix(asString(drama["id"]), "hongguo:")
	vid = strings.TrimPrefix(asString(chapter["videoUrl"]), "hongguo-cenc://")
	if q, ok := payload["quality"].(float64); ok {
		def = int(q)
	}
	return
}

func appPlanJSON(sid, vid string, requested int, info *appPlayInfo) ([]byte, error) {
	qualities := info.Qualities
	if len(qualities) == 0 {
		qualities = []int{info.Definition}
	}
	data := map[string]any{
		"url":           fmt.Sprintf("http://127.0.0.1:%d/appplay/%s/%s/%d", listenPort, sid, vid, requested),
		"quality":       info.Definition,
		"qualities":     qualities,
		"decryptionKey": info.CENCKeyHex,
		"codec":         info.Codec,
		"encrypted":     info.Encrypted,
		"source":        "app-v5",
		"session":       "app-" + sid + "-" + vid,
	}
	return json.Marshal(map[string]any{"ok": true, "data": data})
}

// appResolveFallback：core resolve 失败（或侧车优先）时构造与 core 同形的响应。
func appResolveFallback(ctx context.Context, payload map[string]any) ([]byte, error) {
	sid, vid, def := resolveTarget(payload)
	if info := cachedAppPlay(sid, vid, def); info != nil {
		return appPlanJSON(sid, vid, def, info)
	}
	info, err := resolveAppPlay(ctx, sid, vid, def)
	if err != nil {
		return nil, err
	}
	storeAppPlay(sid, vid, def, info)
	return appPlanJSON(sid, vid, def, info)
}

// appPreload 预热下一集：只解析地址并放进缓存，不下载字节（前端随后 resolve 命中缓存）。
func appPreload(ctx context.Context, payload map[string]any) ([]byte, bool) {
	sid, vid, def := resolveTarget(payload)
	if sid == "" || vid == "" {
		return nil, false
	}
	if info := cachedAppPlay(sid, vid, def); info != nil {
		go warmFirstSegment(sid, vid, def)
		return []byte(`{"ok":true,"data":{"prefetchedBytes":0,"session":"app-` + sid + "-" + vid + `"}}`), true
	}
	info, err := resolveAppPlay(ctx, sid, vid, def)
	if err != nil {
		log.Printf("preload 预热失败 sid=%s vid=%s err=%v", sid, vid, err)
		return nil, false
	}
	storeAppPlay(sid, vid, def, info)
	return []byte(`{"ok":true,"data":{"prefetchedBytes":0,"session":"app-` + sid + "-" + vid + `"}}`), true
}

func isDigits(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func truncate(text string, n int) string {
	if len(text) <= n {
		return text
	}
	return text[:n]
}

// fetchAppComments 走侧车 --comments（官方 App 评论接口），网页通道失效时兜底。
func fetchAppComments(ctx context.Context, sid, vid string) (*webComments, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sidecarBin(), sid, vid, "--comments", "--device", sidecarDeviceFile())
	cmd.Env = append(os.Environ(), "NO_COLOR=1")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	var last string
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "{") {
			last = lines[i]
			break
		}
	}
	if last == "" {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" && err != nil {
			msg = err.Error()
		}
		return nil, fmt.Errorf("评论侧车无输出: %s", truncate(msg, 300))
	}
	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
		Data  struct {
			Total int `json:"total"`
			Items []struct {
				User   string `json:"user"`
				Avatar string `json:"avatar"`
				Text   string `json:"text"`
				Time   int64  `json:"time"`
				Digg   int64  `json:"digg"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(last), &res); err != nil {
		return nil, fmt.Errorf("评论侧车返回异常: %v", err)
	}
	if !res.OK {
		return nil, fmt.Errorf("App 评论失败：%s", truncate(res.Error, 200))
	}
	items := make([]webComment, 0, len(res.Data.Items))
	for _, it := range res.Data.Items {
		items = append(items, webComment{
			User: it.User, Avatar: it.Avatar, Text: it.Text, Time: it.Time, Digg: it.Digg,
		})
	}
	return &webComments{Total: res.Data.Total, Items: items}, nil
}
