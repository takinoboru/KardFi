#!/usr/bin/env bash
set -euo pipefail

# Usage: ./scripts/package_macos_app.sh <binary_path> <output_dir> <version>
BIN_PATH="$1"
OUT_DIR="$2"
VERSION="${3:-0.1.1}"

APP_DIR="$OUT_DIR/KardFi.app"
rm -rf "$APP_DIR"
mkdir -p "$APP_DIR/Contents/MacOS" "$APP_DIR/Contents/Resources"

cp "$BIN_PATH" "$APP_DIR/Contents/MacOS/KardFi"
chmod +x "$APP_DIR/Contents/MacOS/KardFi"

cat > "$APP_DIR/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleDevelopmentRegion</key>
  <string>zh_CN</string>
  <key>CFBundleExecutable</key>
  <string>KardFi</string>
  <key>CFBundleIdentifier</key>
  <string>com.takinoboru.kardfi</string>
  <key>CFBundleInfoDictionaryVersion</key>
  <string>6.0</string>
  <key>CFBundleName</key>
  <string>KardFi</string>
  <key>CFBundleDisplayName</key>
  <string>KardFi</string>
  <key>CFBundlePackageType</key>
  <string>APPL</string>
  <key>CFBundleShortVersionString</key>
  <string>${VERSION}</string>
  <key>CFBundleVersion</key>
  <string>${VERSION}</string>
  <key>LSMinimumSystemVersion</key>
  <string>12.0</string>
  <key>LSUIElement</key>
  <true/>
  <key>NSHighResolutionCapable</key>
  <true/>
</dict>
</plist>
EOF

# Ad-hoc sign so macOS Apple Silicon allows execution once quarantine is cleared
if command -v codesign >/dev/null 2>&1; then
  codesign --force --deep --sign - "$APP_DIR"
fi

cat > "$OUT_DIR/使用说明-macOS.txt" <<'EOF'
KardFi macOS 使用说明
=====================

1. 解压后把 KardFi.app 拖入“应用程序”或任意文件夹。
2. 首次打开若 macOS 提示“无法验证开发者 / 已损坏”（因开源免费版未购买 Apple 开发者年费签名）：
   方法 A（最简单，在终端执行一行即可）：
     xattr -cr /你解压的路径/KardFi.app
   方法 B（系统设置放行）：
     先双击一次 KardFi.app → 打开“系统设置” → “隐私与安全性” → 底部点“仍要打开”。

3. 双击 KardFi.app 后会自动在后台启动并打开浏览器页面 http://127.0.0.1:8765 。
4. 不用时，在网页右上角点“退出”即可停止后台服务并释放 USB 读卡器。
5. 数据（卡片配置与短信记录）默认保存在：
   ~/Library/Application Support/KardFi
EOF
