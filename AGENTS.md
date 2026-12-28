# Ada 开发说明

- Ada 是通过 CLI 和 ACP 使用的通用无界面 Agent，使用 Go 内核和 MoeJS 插件。接口和存储格式由 Ada 独立维护。Node.js、Python 和 Go SDK 通过同一套 ACP stdio 接口使用 Ada，修改协议时要验证三个客户端。官网与文档共用 `website/` 下的 TanStack Start 项目，Fumadocs 直接读取 `docs/*.md`。
- `README.md` 和 `docs/` 面向 Ada 使用者，说明如何完成任务、配置权限和排查问题。架构、开发、测试与发布文档放在本地 `memos/`，不纳入 Git。公开页面不得链接到该目录。
- `kernel/` 只依赖 Go 标准库，负责任务回合和工具调度。`src/` 宿主管理会话、权限、凭证、传输和系统资源。工具在 `plugins/tools/` 注册，模型协议在 `plugins/providers/` 注册，统一通过 MoeJS 运行。插件只传递数据，涉及副作用的操作须经过宿主授权。
- 内置配置在 `plugins/profiles.json`。模型目录和路由默认值在 `plugins/providers/{catalog,defaults}.json`，协议在 `manifest.json`，订阅在 `subscriptions.json` 和同名 JS 中声明。新增订阅用本地服务验证登录、凭证刷新、模型发现、推理、用量和退出。原始令牌只由 Go 宿主管理。
- 先用 Ada 的实际入口或现有测试复现问题，再补能验证用户行为的回归。CLI 和 ACP 的跨层交互用项目自带的端到端测试验证。
- 测试使用隔离的配置、用户目录和模拟模型服务。
- CLI 使用 CGO。macOS 链接系统 SQLite，Linux 和 Windows 内嵌 SQLite。跨平台发布用 Makefile 的构建参数，核对 `scripts/release-size.ts` 中各平台的二进制和压缩包预算。
- 官网与 npm 打包脚本使用 Node.js 24 和 npm。发布时复用同一批 Go 二进制，`ada` 通过精确版本的可选依赖选择 `@agili/ada-*` 平台包。
- 本仓库兼作 Homebrew tap。正式版的 `homebrew` 任务在摘要中列出 `Formula/ada.rb` 的版本和三项 SHA256 变更，核对后随发布维护。可在本地用 `node scripts/homebrew.ts <版本号> <checksums.txt 路径>` 复核差异。预发布版不改配方，`--HEAD` 从 main 构建。
- mise 直接读取 GitHub Release。保持 `ada-<平台>-<架构>` 文件名和 `checksums.txt` 格式，Windows 保留 `.exe`。仓库的 `mise.toml` 只声明开发工具，避免构建 Ada 时先安装 Ada。
