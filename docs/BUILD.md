# 从源码构建

## 1. Go 服务端

需要 Go 1.24+（含 `server/go.mod` 的依赖；`native` 为本地目录依赖）：

```sh
cd server
go build -o hongguoweb .
```

运行时需要：

- `ffmpeg` / `ffprobe`（解密、转码、探测）
- 可写目录 `../data`、`../cache`
- 端口 8788

启动：`../start.sh`；停止：`../stop.sh`（supervise.sh 守护重启）。

## 2. 高清取流器 hgsec（可选，但 1080P 必需）

`hgsec/` 是 Rust 工作区（基于 it00021hot/hongguo-desktop 的 MIT/非商业许可代码，见 `hgsec/LICENSE`）。

依赖：

1. `rustup toolchain install stable-x86_64-unknown-linux-musl`
2. musl 交叉工具链 <https://musl.cc/x86_64-linux-musl-cross.tgz>
3. 可访问 crates.io（可配 HTTPS_PROXY）

```sh
cd hgsec
TOOLS=../tools ./build-musl.sh
```

脚本会生成 `tools/hgsec`（静态 musl 二进制），并创建 `tools/muslwrap` 包装器（用 musl 的 `libc.so` 当加载器，绕开 NAS 无 `/lib/ld-musl-x86_64.so.1` 的限制）。

服务端默认读取 `tools/hgsec`；`HG_SEC_BIN` 可覆盖路径，`HG_SEC_DISABLE=1` 可关闭高清通道（退回网页 360P）。

### 设备档案与风控

- 首次播放时 hgsec 注册一个设备档案，写入 `data/sec-device.json`，之后复用；
- 连续注册过多会触发红果限流（SDI `-12`）；此时服务端自动删除档案并冷却 20 分钟再重试；
- 单次取流约 0.7–2 秒，播放前会先尝试高清，失败自动回退。

## 3. 前端

无构建步骤：`web/` 为静态资源，由 Go 服务直接托管。表情资源在 `web/assets/emoji/`，ffmpeg.wasm 前端直连用的核心文件较大，未纳入仓库，可放到 `web/assets/ffmpeg/`：

- `ffmpeg-core.js` / `ffmpeg-core.wasm`（@ffmpeg/core 0.12.x）

## 4. 目录

```
server/    Go 服务（HTTP、播放、评论、转发）
native/    红果 core（取流、解密、接口、签名）
web/       前端（index.html/app.js/style.css/assets）
hgsec/     Rust 取流器源码与构建脚本
docs/      构建与设计说明
```
