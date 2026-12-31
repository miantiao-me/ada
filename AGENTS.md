# Ada 开发说明

## 边界

- CLI、ACP 共用 Go 宿主。`kernel/` 仅依赖标准库，负责回合和调度。`src/` 管理会话、权限、凭证、传输和系统资源。Ada 独立维护接口与存储格式。
- `plugins/tools/` 注册工具，`plugins/providers/` 注册模型协议。插件与 Codemode 直接使用 `go.mod` 锁定的原生 MoeJS，JS 内置行为和报错交给引擎，不维护兼容层或补丁。脚本传递数据，副作用须经宿主授权，原始令牌留在 Go 端。
- 内置配置见 `plugins/profiles.json`。模型目录、路由和协议见 `plugins/providers/` 的 `catalog.json`、`defaults.json` 和 `manifest.json`。订阅由 `subscriptions.json` 与同名 JS 声明。

## 验证

- 用实际入口或现有测试复现，补最贴近用户行为的回归。隔离配置和用户目录，使用本地模拟服务。新增订阅覆盖登录、刷新、模型发现、推理、用量和退出。
- 运行 `make test`，CLI 与 ACP 跨层变更运行 `make e2e`。协议变更用同一二进制验证 Node.js、Python、Go 三个 ACP stdio 客户端。
- 官网和 npm 打包用 Node.js 24 与 npm。`website/` 由 TanStack Start 和 Fumadocs 直接读取 `docs/*.md`。改动后运行 `npm run typecheck -w website` 和 `npm run build`。
- README、官网和 `docs/` 面向使用者，保留相对链接与章节锚点。架构、验证与发布细节放在本地 `memos/`，不提交、不从公开页面链接。生成物由 `.gitignore` 排除。

## 发布

- 发版前按版本对比核实用户可见的变化，在 `memos/release.md` 写英文说明。首行 `Ada vX.Y.Z — <主要变化>`，用一句简短的 sentence case 标题概括用户能做什么。预发布保留完整版本号。
- 按需依次使用 `## Before you upgrade`、`## Highlights`、`## Fixes`、`## Known issues`。标题、小节和列表之间空一行，每条 `- ` 用一行写清影响和操作。迁移给出替代命令，已知问题给出应对方法。省略空节、提交清单和通用安装步骤，文档链接固定到本次标签。
- 设 `tag` 为完整标签名，用 `node scripts/release-notes.ts "$tag" memos/release.md` 预览。核对后用 `git tag -a --cleanup=whitespace -F memos/release.md "$tag"` 保留 Markdown 标题。发布流程从附注读取说明，自动附上安装指南和版本对比。正式版对比上一正式版，预发布优先对比同版本的上一预发布。发布后读回核对标题、正文和链接。
- CLI 按 Makefile 启用 CGO。macOS 链接系统 SQLite，Linux 和 Windows 内嵌 SQLite。用 `scripts/release-size.ts` 检查各平台二进制及 gzip 预算。
- npm、Homebrew 和 mise 复用 GitHub Release 产物。保留 `ada-<平台>-<架构>`、Windows 的 `.exe` 和 `checksums.txt`。`ada` 精确匹配可选依赖 `@agili/ada-*`。`mise.toml` 只声明开发工具。
- 正式版核对 `homebrew` 任务摘要中的 `Formula/ada.rb` 版本与三项 SHA256 后维护配方。预发布版不改配方。
