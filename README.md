# 红果短剧 Web 客户端

一个跑在群晖 NAS 上的红果短剧网页版：搜索、分类、详情、选集、清晰度切换、上下集、自动连播、进度记忆。
取流复用「红果鉴」(guoapp) 的 Go 核心（设备注册 / 签名 / 播放地址 / CENC 解密），不需要手机 App。

## 访问地址

- 局域网：**http://192.168.2.22:8788**
- 建议用桌面 Chrome / Edge / Safari 打开；手机浏览器同样可用（竖屏体验一般）。

## 启动 / 停止

```sh
/volume1/AI/红果/client/start.sh   # 启动（已在运行会直接提示）
/volume1/AI/红果/client/stop.sh    # 停止
tail -f /volume1/AI/红果/client/server.log   # 看日志
```

开机自启：群晖「控制面板 → 任务计划 → 新增 → 触发的任务 → 开机」，用户选 root，
命令填 `/volume1/AI/红果/client/start.sh`。

## 播放原理（为什么需要本机 ffmpeg）

红果 App 的播放地址是 **HEVC 编码 + CENC 加密** 的 MP4，浏览器不能直接播放，所以服务端做了一层适配：

| 浏览器 | 路径 | 说明 |
| --- | --- | --- |
| Safari / iOS / 支持 HEVC 的 Edge/Chrome | `/dec` | ffmpeg 用解密密钥把流 remux 成普通 HEVC MP4 并缓存，原生播放、拖动秒响应、保留全部清晰度（最高 1080P） |
| Chrome / Firefox 等不支持 HEVC | `/tc` | ffmpeg 实时转码成 H.264 fMP4，前端用 MSE 播放，支持拖动（拖到未转码区域会重新起转，约 1~2 秒） |

- 首次播放有 1~3 秒「正在取流」准备时间（要等 ffmpeg 起转/解密缓存）。
- 转码路径输出 720P（NAS 的 CPU 软解 1080P HEVC 约 2.3 倍速，够实时播放）。
- 解密后的视频缓存在 `cache/dec/`，上限 4GB，超出自动删最旧的；重看同一集秒开。

## 高清晰度（1080P）通道

2026-12 起红果对旧版取流接口按设备/签名维度关停，网页端只公开 360P。客户端内置了竞品同款 MetaSec v5 取流器：

- `tools/hgsec`：Rust 交叉编译的取流 CLI（源码 workspace 在 `hgsec/`，不在 git 中），读 stdin JSON、输出播放地址与 spade 密钥；
- `data/sec-device.json`：v5 设备档案，首次播放自动注册，之后复用；连续注册过多会被红果限流（SDI -12），此时自动删档并冷却 20 分钟；
- 服务端每次播放先尝试 v5（1080P HEVC），失败自动回退网页 360P，不影响观看；
- 浏览器不支持 HEVC 时会自动切换到服务端转码（H.264 720P）。

`HG_SEC_DISABLE=1` 可关闭 v5 通道；`HG_SEC_BIN` 可指定取流器路径。

## 从源码构建

见 [docs/BUILD.md](docs/BUILD.md)（Go 服务端、Rust hgsec 取流器、musl 交叉编译）。

> `hgsec/` 基于上游非商业许可代码（PolyForm Noncommercial 1.0.0），本仓库仅供个人学习/自用，请勿商用。

## 目录

```
client/
├── server/           Go 服务（main.go + player.go），二进制 hongguoweb
├── web/              前端（index.html / app.js / style.css）
├── data/             红果鉴核心的数据目录（设备信息、目录缓存）
├── cache/            /dec 解密缓存
├── start.sh / stop.sh
└── server.log
```

## 注意

- 服务监听 `0.0.0.0:8788`，**没有登录鉴权**，只适合局域网使用，不要做端口映射暴露到公网。
- 同时观看多路时每路转码会占 1~2 个 CPU 核；NAS 是 2 核 4 线程，建议同时不超过 2 路。
- 依赖 NAS 自带的 ffmpeg（7.0.2，含 libx264 / HEVC 解码器）。若系统里没有，`-ffmpeg` 参数可指定路径。
- 上游接口/签名由 guoapp 核心维护；红果改版后需要同步更新 `/volume1/AI/guoapp/native/core` 并重新编译。

## 本机账号（收藏 / 点赞 / 历史）

- 侧栏底部「登录」可注册/登录**本机账号**（用户名 2-20 字符、密码至少 4 位），数据保存在 `data/users.json`，按账号隔离收藏、点赞与观看历史。
- 登录后：播放页右侧 ☆ 收藏、♡ 点赞；侧栏「收藏·点赞」「历史」查看对应列表；退出登录后回到游客态（游客的收藏/点赞暂存在浏览器本地）。
- 说明：这是**本机账号**，不是红果官方账号。红果官方登录需要手机号短信验证并走官方 passport 接口，当前核心未接入；本机账号仅用于本站内的数据归属，不涉及红果账号权益。
