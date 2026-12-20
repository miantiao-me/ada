# Ada 开发说明

- Ada 是通过 CLI 和 ACP 使用的无界面编程助手，使用 Go 内核和 MoeJS 插件。官网与文档共用 `website/` 下的 TanStack Start 项目，Fumadocs 直接读取 `docs/*.md`。
- 先用 Ada 的实际入口或现有测试复现问题，再补能验证用户行为的回归。CLI 和 ACP 的跨层交互用项目自带的端到端测试验证。
- 测试使用隔离的配置、用户目录和模拟模型服务。构建及测试命令见 [开发文档](docs/development.md)。
- 官网与 npm 打包脚本使用 Node.js 24 和 npm。发布时复用同一批 Go 二进制，`ada` 通过精确版本的可选依赖选择 `@agili/ada-*` 平台包。
