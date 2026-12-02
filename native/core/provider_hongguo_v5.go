package core

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// hongguoV5Play 走竞品同款 MetaSec v5 签名（tools/hgsec，Rust 实现）取 App 高清流。
// 返回的 keyHex 是 spade 原文的十六进制，再交给 hongguoAppContentKey 解出 CENC 密钥。
var hongguoV5CooldownUntil time.Time

type hongguoV5MediaEntry struct {
	media   providerMedia
	expires time.Time
}

var (
	hongguoV5MediaMu    sync.Mutex
	hongguoV5MediaCache = map[string]hongguoV5MediaEntry{}
)

func (downloader *Downloader) hongguoV5Play(ctx context.Context, videoID string, contentType int64, scene string) (providerMedia, error) {
	if time.Now().Before(hongguoV5CooldownUntil) {
		return providerMedia{}, errors.New("v5 通道冷却中")
	}
	hongguoV5MediaMu.Lock()
	if entry, ok := hongguoV5MediaCache[videoID]; ok && time.Now().Before(entry.expires) {
		hongguoV5MediaMu.Unlock()
		return entry.media, nil
	}
	hongguoV5MediaMu.Unlock()
	if contentType > 0 {
		media, err := downloader.hongguoV5PlayOnce(ctx, videoID, contentType, scene)
		if err == nil {
			storeHongguoV5Media(videoID, media)
		}
		return media, err
	}
	var lastErr error
	for _, ct := range []int64{1, 1004, 1001, 2} {
		media, err := downloader.hongguoV5PlayOnce(ctx, videoID, ct, scene)
		if err == nil {
			storeHongguoV5Media(videoID, media)
			return media, nil
		}
		lastErr = err
		if !strings.Contains(err.Error(), "空响应") {
			return providerMedia{}, err
		}
	}
	return providerMedia{}, lastErr
}

func storeHongguoV5Media(videoID string, media providerMedia) {
	hongguoV5MediaMu.Lock()
	hongguoV5MediaCache[videoID] = hongguoV5MediaEntry{media: media, expires: time.Now().Add(20 * time.Minute)}
	if len(hongguoV5MediaCache) > 300 {
		now := time.Now()
		for id, entry := range hongguoV5MediaCache {
			if now.After(entry.expires) {
				delete(hongguoV5MediaCache, id)
			}
		}
	}
	hongguoV5MediaMu.Unlock()
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func (downloader *Downloader) hongguoV5PlayOnce(ctx context.Context, videoID string, contentType int64, scene string) (providerMedia, error) {
	bin := os.Getenv("HG_SEC_BIN")
	if bin == "" {
		bin = "/volume1/AI/红果/client/tools/hgsec"
	}
	if _, err := os.Stat(bin); err != nil {
		return providerMedia{}, fmt.Errorf("v5 取流器不可用: %w", err)
	}
	deviceFile := filepath.Join(downloader.cfg.dataDir, "sec-device.json")
	in := map[string]any{
		"vid":          videoID,
		"content_type": contentType,
		"scene":        scene,
		"device_file":  deviceFile,
		"register":     !fileExists(deviceFile),
		"anonymous":    true,
		"device": map[string]any{
			"fields": [][2]string{
				{"device_platform", "android"}, {"app_name", "novelread"}, {"aid", "8662"},
				{"channel", "xiaomi_8662_64"}, {"device_brand", "xiaomi"}, {"device_type", "23127PN0CC"},
				{"os", "android"}, {"os_api", "34"}, {"os_version", "14"}, {"resolution", "1200*2670"},
				{"dpi", "460"}, {"version_code", "73932"}, {"version_name", "7.3.9.32"},
				{"manifest_version_code", "73932"}, {"update_version_code", "73932"},
				{"language", "zh"}, {"ac", "wifi"}, {"host_abi", "arm64-v8a"},
				{"rom_version", "UKQ1.230804.001"}, {"ssmix", "a"}, {"pv_player", "1"},
				{"compliance_status", "0"}, {"need_personal_recommend", "1"}, {"player_so_load", "1"},
				{"is_android_pad_screen", "0"}, {"dragon_device_type", "23127PN0CC"}, {"klink_egdi", ""},
			},
			"user_agent": "com.phoenix.read/73932 (Linux; U; Android 14; zh_CN; Xiaomi 14; Build/UKQ1.230804.001; Cronet/TTNetVersion:8d40f833 QuicVersion:462f352c 2026-08-31)",
		},
	}
	payload, _ := json.Marshal(in)
	runCtx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin)
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := stderr.String()
		if strings.Contains(msg, "SDI refused") || strings.Contains(msg, "token exchange") {
			_ = os.Remove(deviceFile)
			hongguoV5CooldownUntil = time.Now().Add(20 * time.Minute)
		}
		return providerMedia{}, fmt.Errorf("v5 取流失败: %v %s", err, strings.TrimSpace(msg))
	}
	var out struct {
		OK   bool `json:"ok"`
		Play struct {
			URL        string `json:"url"`
			KeyHex     string `json:"keyHex"`
			Codec      string `json:"codec"`
			Definition int    `json:"definition"`
			Encrypted  bool   `json:"encrypted"`
		} `json:"play"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		return providerMedia{}, fmt.Errorf("v5 结果解析失败: %w", err)
	}
	if !out.OK || out.Play.URL == "" {
		if strings.Contains(out.Error, "SDI refused") {
			_ = os.Remove(deviceFile)
			hongguoV5CooldownUntil = time.Now().Add(20 * time.Minute)
		} else if fileExists(deviceFile) {
			_ = os.Remove(deviceFile)
			hongguoV5CooldownUntil = time.Now().Add(5 * time.Minute)
		}
		return providerMedia{}, errors.New("v5 取流空响应: " + out.Error)
	}
	media := providerMedia{URL: out.Play.URL, Referer: "https://novel.snssdk.com/", Quality: out.Play.Definition}
	if out.Play.KeyHex != "" {
		raw, err := hex.DecodeString(out.Play.KeyHex)
		if err == nil && len(raw) > 0 {
			if key, err := hongguoAppContentKey(string(raw)); err == nil {
				media.CENCKey = key
			}
		}
	}
	return media, nil
}
