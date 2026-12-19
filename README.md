# Toss

极简轻量的局域网文件与纯文本临时互传工具（Go 单二进制 + 原生单页，Docker 镜像 < 20MB）。

![Toss 界面预览](docs/screenshot.png)

## 特性

- **4 位数字房间**：任意设备打开网页输入相同 4 位数字（或直接访问 `/1234`）即可实时互通，内置二维码扫码直连。
- **50/50 极简分屏**：
  - **文件列表**：支持全页面任意位置拖拽上传、`Ctrl+V` 粘贴截图/文件、按后缀分类图标、流式大文件传输、多选批量打包下载（ZIP 零压缩直出）与批量删除。
  - **文本同步**：纯文本实时同步（自动去除富文本格式），支持实时字数统计、一键复制与清空。
- **阅后即毁**：房间内所有网页关闭 **5 秒**（可配置宽限期）后自动彻底销毁内存文本与磁盘临时文件；也支持点击“立即销毁”。
- **自带短网址**：内置轻量纯 Go mDNS 广播（默认 `toss.local`），也支持配合 OpenWrt `dnsmasq` 绑定自定义局域网域名。
- **安全与资源限制**：同源 WebSocket/CSRF 防护、CSP 与安全响应头、默认单次上传上限 500MB、单房间最多 50 个文件。
- **多架构支持**：通过 GitHub Actions 自动构建 `linux/amd64`、`linux/arm64`、`linux/arm/v7` 镜像发布至 `ghcr.io/covenoob/toss`。

## Docker 一键部署（OpenWrt / Linux）

### 方式一：使用 `docker run`

```bash
docker run -d \
  --name toss \
  --restart unless-stopped \
  --network host \
  -e PORT=8090 \
  -e ENABLE_MDNS=true \
  -e MDNS_NAME=toss \
  -e GRACE_SECONDS=5 \
  -v /mnt/sda1/toss:/data \
  ghcr.io/covenoob/toss:latest
```

> **OpenWrt 闪存保护提示**：请务必将 `/data` 挂载到外接 U 盘/移动硬盘（如 `/mnt/sda1/toss`）或内存盘（`/tmp/toss`），不要写进路由器内置 Flash/eMMC。

### 方式二：使用 `docker compose`

```bash
docker compose up -d
```

## 环境变量

| 变量 | 默认值 | 说明 |
| :--- | :--- | :--- |
| `PORT` | `8080` | 监听端口（OpenWrt 上建议避开 LuCI 的 80 端口，如 `8090`） |
| `DATA_DIR` | `/tmp/toss` | 临时文件存储目录（Docker 内默认为 `/data`） |
| `GRACE_SECONDS` | `5` | 全员断开后销毁宽限期（秒） |
| `IDLE_TTL_MINUTES` | `120` | 无操作兜底自动清理时间（分钟） |
| `ENABLE_MDNS` | `true` | 是否开启内置 mDNS 广播 |
| `MDNS_NAME` | `toss` | mDNS 广播域名（对应 `http://toss.local:<PORT>`） |
| `MAX_TEXT_BYTES` | `2097152` | 单房间最大纯文本字节数（默认 2MB） |
| `MAX_FILE_BYTES` | `524288000` | 单次上传大小限制（字节，默认 500MB，`0` 表示不限制） |
| `MAX_FILES_PER_ROOM` | `50` | 单房间最多同时保存的文件数量 |
| `MAX_ROOMS` | `100` | 服务端最大同时活跃房间数 |
