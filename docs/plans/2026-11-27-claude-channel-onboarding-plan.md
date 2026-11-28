# Claude 接入 CC-Connect 的开箱即用流程

## 用户怎么用

1. **首次配置**运行 `cc-connect claude-channel setup --config <现有配置>`。设置向导沿用现有 Telegram Bot 和 Codex 项目，确认哪个 Telegram 账号可以使用测试私聊，并安装 `claude-connect` 启动命令。
2. **日常启动**在任意工作目录执行 `claude-connect`。它打开原生 Claude 终端并自动注册会话。你可以同时开多个，启动时无需决定绑定哪个聊天。自定义 Channel 若弹出开发确认，仍需在 Claude 里确认一次。
3. **需要从手机接着聊时**，在 Bot 私聊发送 `/attach`。列表显示在线会话的名称、工作目录和启动时间。选中并确认后，普通文本就进入该 Claude 会话，回复实时镜像回 Telegram。同一私聊可用 `/codex <消息>` 访问原有 Codex，使用 `/detach` 解除绑定。 [Claude Channels 文档](https://code.claude.com/docs/en/channels)

## 实现要点

- **首次设置只做一次。** 向导优先复用现有配置。只有一个 Telegram 项目和一个明确的允许账号时，直接展示并确认。存在多个候选时要求选择，拒绝用通配符猜测绑定账号。启动器和服务从同一份配置读取 socket，默认位于 CC-Connect 数据目录下的私有子目录。已有同名命令时保留它，并给出明确提示。
- **继续使用一个共享 socket。** 启动器自动生成新会话 ID、加载 MCP 和镜像 Hooks，并随注册发送可辨认的会话信息。`claude-connect --resume <会话 ID>` 可以恢复原会话及其绑定。桥接尚未运行时，Claude 可照常使用，桥接就绪后自动注册。
- **私聊里完成绑定。** 复用 Telegram 的按钮和回调。只有配置的账号在与 Bot 的私聊中才能查看或更换绑定。选择时展示当前绑定和目标，旧的选择按钮在切换后失效。绑定保存在桥接端。选中的会话离线时，普通消息显示离线提示，避免误发到 Codex。未绑定时，Bot 提示使用 `/attach`，Codex 仍可通过 `/codex` 显式访问。
- **当前只做一个 Telegram 私聊的文本试用。** 沿用已验证的 Channel 入站、`MessageDisplay` 增量和 `Stop` 收尾。绑定以平台会话键为单位，为以后每个 Claude 会话建独立群保留空间。群聊创建、审批和附件另行处理。

## 验收与切换

- 用现有本机配置跑一遍首次设置。之后在两个不同目录各执行一次 `claude-connect`，确认 Telegram 列表中能分辨两个会话。
- 绑定第一个会话，从 Telegram 追问终端里刚给出的暗号。确认同一终端收到输入，Telegram 收到回复。再从终端发起一轮长回复，确认 Telegram 原地更新，最终文本只出现一次。
- 切到第二个会话，验证消息和旧按钮都不会串到第一个。重启 CC-Connect 后，确认原绑定恢复。关闭已绑定的 Claude，再发消息，应收到离线提示。
- 先通过隔离测试，再切换本机现有 Telegram Bot，始终只运行一个轮询进程。若新版启动或绑定失败，恢复原测试实例。
