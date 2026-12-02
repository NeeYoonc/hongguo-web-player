# 本地修改说明（相对上游 it00021hot/hongguo-desktop）

为在无 glibc 开发环境的群晖 NAS 上编译，做了以下最小改动：

1. `crates/hongguo-common/Cargo.toml`
   - 新增直接依赖 `rustls 0.23`（`ring` 后端，`std,ring,logging,tls12`）与 `webpki-roots 1`；
   - Android 目标下同样把 rustls 切到 `ring`，避免特性合并拉入 aws-lc（需要 cmake/nasm）。
2. `crates/hongguo-common/src/utils/mod.rs`
   - `pub mod tls;` 去掉 `#[cfg(target_os = "android")]` 门控。
3. `crates/hongguo-api/Cargo.toml`
   - reqwest 的 `"rustls"` 特性改为 `"rustls-no-provider"`。
4. `crates/hongguo-api/src/client.rs`
   - `build_client_uncached` 在 `build()` 前无条件调用
     `builder.use_preconfigured_tls(hongguo_common::utils::tls::webpki_tls_config()?)`，
     删除原 Android 条件分支。
5. 新增 `hgsec/`（bin crate）与应用层 TLS 初始化（见源码）。

以上改动仅为可移植构建，不改变签名/取流算法。
