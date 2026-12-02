#!/bin/sh
# 在无 glibc 开发环境（群晖 NAS 等）上编译 hgsec（x86_64-unknown-linux-musl）
#
# 依赖：
#   1) rustup 的 musl 工具链：rustup toolchain install stable-x86_64-unknown-linux-musl
#   2) musl 交叉工具链：https://musl.cc/x86_64-linux-musl-cross.tgz
#      解压到 $TOOLS/musl/x86_64-linux-musl-cross
#   3) 代理（可选）：HTTPS_PROXY / HTTP_PROXY 指向可用代理，用于拉取 crates.io
#
# 用法：TOOLS=/path/to/tools ./build-musl.sh
set -eu
DIR=$(cd "$(dirname "$0")" && pwd)
TOOLS=${TOOLS:-"$DIR/../tools"}
CROSS="$TOOLS/musl/x86_64-linux-musl-cross"
RUSTUP_HOME=${RUSTUP_HOME:-"$TOOLS/rust/rustup"}
CARGO_HOME=${CARGO_HOME:-"$TOOLS/rust/cargo"}
export RUSTUP_HOME CARGO_HOME

if [ ! -x "$CROSS/bin/x86_64-linux-musl-gcc" ]; then
  echo "缺少 musl 交叉工具链：$CROSS（见脚本头部说明）" >&2
  exit 1
fi
LIBC="$CROSS/x86_64-linux-musl/lib/libc.so"
if [ ! -f "$LIBC" ]; then
  echo "缺少 musl 加载器：$LIBC" >&2
  exit 1
fi

WRAP="$TOOLS/muslwrap"
mkdir -p "$WRAP"
cat > "$WRAP/rustc" <<WRAPEOF
#!/bin/sh
exec "$LIBC" --library-path "$CROSS/x86_64-linux-musl/lib" "$RUSTUP_HOME/toolchains/stable-x86_64-unknown-linux-musl/bin/rustc" "\$@"
WRAPEOF
cat > "$WRAP/cargo" <<WRAPEOF
#!/bin/sh
exec "$LIBC" --library-path "$CROSS/x86_64-linux-musl/lib" "$RUSTUP_HOME/toolchains/stable-x86_64-unknown-linux-musl/bin/cargo" "\$@"
WRAPEOF
chmod +x "$WRAP/rustc" "$WRAP/cargo"
ln -sf "$CROSS/bin/x86_64-linux-musl-gcc" "$WRAP/cc"
ln -sf "$CROSS/bin/x86_64-linux-musl-ar" "$WRAP/ar"

cd "$DIR"
PATH="$WRAP:$PATH" RUSTC="$WRAP/rustc" CC="$WRAP/cc" AR="$WRAP/ar" \
  "$WRAP/cargo" build --release -p hgsec

OUT="$DIR/target/x86_64-unknown-linux-musl/release/hgsec"
[ -f "$OUT" ] || OUT="$DIR/target/release/hgsec"
mkdir -p "$TOOLS"
cp "$OUT" "$TOOLS/hgsec"
echo "已生成：$TOOLS/hgsec"
