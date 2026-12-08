# Claude 接入 CC-Connect 的开箱即用流程（Lark）

本期只做 Lark（与飞书共用 `platform/feishu` 实现）。Telegram 的 Bot 不能建群，另行考虑。

> **cc-connect 只负责绑定（2026-12-08）。** 不为每个 Claude 会话自动建群：群只由 task 流程建，cc-connect 提供把已有的群绑到 Claude 会话的命令。最初由 cc-connect 自己建群的版本已删除，背景见文末"方向调整的记录"。

## 用户怎么用

1. **首次配置**运行 `cc-connect claude-channel setup --config <现有配置>`。向导沿用现有 Lark 应用和项目，确认唯一允许给 Claude 发消息的 Lark 账号，写入 `[claude_channel]` 并安装 `claude-connect` 启动命令。
2. **日常启动**在任意工作目录执行 `claude-connect`。它打开原生 Claude 终端并自动注册会话。会话照常可用，但在绑定群之前不镜像。用 `claude-channel attach` 把已有的群（例如 task 群）绑到这个会话。自定义 Channel 若弹出开发确认，仍需在 Claude 里确认一次。
3. **从手机接着聊**时直接进对应的群发消息。普通文本进入该 Claude 会话，回复实时镜像回群里，终端发起的轮次也会镜像过来。一个群只对应一个 Agent：绑到 Claude 的群，普通文本只进 Claude，不再有 `/codex` 这样的旁路。其它未绑定的群和私聊照常走项目配置的 Agent，行为不变。 [Claude Channels 文档](https://code.claude.com/docs/en/channels)

## 实现要点

- **首次设置只做一次。**
  - 配置集中在 `[claude_channel]` 表：`socket`、`project`、`allow_from`（允许的账号 open_id）。启动器和服务都从这里读取。socket 默认位于 CC-Connect 数据目录下的私有子目录，路径要在 macOS 的 104 字节限制内。
  - 写配置复用 `config` 包现有的逐行 patch，保留用户注释。
  - 账号优先取平台 `allow_from` 里唯一的 ID；配置为 `*` 或有多个时要求明确选择，不猜。
  - `group_reply_all` 未开启时给出警告。接收群内所有消息的权限（`im:message.group_msg`）无法用调用检查。
  - `claude-connect` 装到 `~/.local/bin`，不在 PATH 时提示。已有同名命令时保留它，并给出明确提示。
- **继续使用一个共享 socket。**
  - 启动器生成新会话 ID，加载 MCP 和镜像 Hooks，然后用 `exec` 替换自身进程，保证 Ctrl+C 只到 Claude。
  - 启动器把会话 ID 放进环境变量 `CC_CONNECT_CLAUDE_SESSION_ID`，会话里可以用它把一个群 attach 到自己。
  - 启动器设置 `CLAUDE_CODE_DISABLE_AGENT_VIEW=1`，会话不能转入后台（`/bg`、空输入框按 `←`、`--bg`）。转后台会分叉出新的会话 ID，而后台会话不加载开发版 Channel：镜像还在，群里的消息却进不去，`status` 仍报在线。要不间断运行，把终端放在常驻的终端复用器里。
  - 桥接尚未运行时 Claude 照常可用，桥接就绪后自动注册。
  - `claude-connect --resume <会话 ID>` 恢复原会话，并沿用原来的绑定。
- **绑定是显式命令。** 三个命令走同一个 socket，都输出一行 JSON（`schema_version`、`ok`、`data` 或 `error`），退出码与 `sessions attach` 一致：2 参数错误，4 状态冲突，5 服务不可用。
  - `claude-channel attach --session <platform:chat> --agent-session-id <ID>`：幂等。群已绑到别的会话、或会话已绑到别的群时拒绝，不覆盖。会话不必在线，上线后生效。
  - `claude-channel detach`：`--session` 和 `--agent-session-id` 至少给一个；两个都给时必须指向同一条绑定。没有绑定时也返回成功。
  - `claude-channel status`：选择方式同上，`data` 为 `session`、`agent_session_id`、`online`。只给会话 ID 时，未绑定的会话也会报告是否在线。
  - 绑定以群为单位：消息的会话键等于绑定的键或以它加 `:` 开头即命中，不受 `share_session_in_channel` 或话题隔离影响。绑定按 Claude 会话 ID 存盘。
  - 只有 `allow_from` 的账号在绑定群里发的消息才会转给 Claude，其他成员的普通消息被忽略并记日志。
  - 会话离线时，群里的普通消息收到离线提示，并附 `claude-connect --resume <ID>`，不会转给 Codex。
  - 未绑定的在线会话保持可用，不路由也不镜像。
  - cc-connect 的 `/` 命令、`!` 开头的消息、审批回复和卡片点击不截走，仍由引擎处理。
  - "一个群一个 Agent"目前只在路由上成立：attach 不检查这个群是否已用 `sessions attach` 绑了 Codex 线程。两者都绑时，Codex 线程在别处产生的轮次仍会镜像进这个群。由建群的一方（task）保证只绑一种。
- **当前只做文本。**
  - 沿用已验证的 Channel 入站、`MessageDisplay` 增量和 `Stop` 收尾，先用现有的文本预览加原地编辑。
  - 附件在绑定群里提示"只支持文本"。
  - 审批、附件、切换到 `/track` 镜像卡片另行处理。
- Claude Channel 启动失败时只禁用本功能，不让整个服务退出。

## 当前状态

- 单元测试通过，用假的平台跑通了 attach、路由、镜像、换绑和重启恢复。
- **没有连过真实的 Lark**。要在有 cc-connect 部署的机器上验证：
  - Bot 不是群主时，群里不 @ Bot 的普通消息能否收到（权限 `im:message.group_msg` 和 `group_reply_all`）。
  - 入站、回复镜像、离线提示。
  - 绑定落在一轮中间时，那一轮只有最终文本，没有增量预览。
- 部署机上的平台名是 `feishu`，会话键形如 `feishu:<chat_id>`。
- 已知限制：在 Claude 里执行 `/clear` 会换会话 ID，启动器注册的还是旧 ID，之后的轮次不再镜像，需要重新 `claude-connect`。

## 还没做的

- task 流程调用 `claude-channel attach`。现在 task 群要手工绑到 Claude 会话；由 task 的哪一步、按什么条件去绑还没定。Plan 模式切换、排队提示和线程校验都依赖 Codex App Server，task 以 Claude 会话为主会话另行决定。
- task finish 不会解绑 Claude 会话。群被解散或挪作他用前，手工 `claude-channel detach`。

## 方向调整的记录

下面两节是 2026-12-07 调整方向时的对照，保留作背景。其中"Claude Channel"一栏描述的是已删除的自建群版本。

### 与 task 流程的差别

task 流程指 `skills/task`（同一份也在 dotfiles 的 `agents/.agents/skills/task`）。它和这里的自动建群是两套独立的建群逻辑，目前互不知道对方。

#### task 流程现在怎么做

- 由 `task-lifecycle-control init` 建群，用的是 `lark-cli` 的 Bot，不是 cc-connect 的 Bot。建群时把 cc-connect 的 Bot 和用户拉进私有群。
- 群描述写原生会话 ID，用它反查和去重。建群请求带幂等 uuid，本地有回执，上次结果不确定时拒绝再建。
- 群名是 `<repo>-<slug>` 或 `--name`。建群时上传随机头像，建完用用户身份设免打扰。
- 绑定走 cc-connect 的本地控制命令：`workspace route` 绑工作目录，`sessions attach` 绑 Codex 线程，会话键是 `feishu:<chat_id>`，之后用 `status` 校验。
- finish 会解绑并清理。
- 整个流程围绕 Codex 线程，没有 Claude 会话的概念。

#### 两边的差别

| | task 流程 | Claude Channel |
|---|---|---|
| 谁建群 | 流程脚本，lark-cli Bot | cc-connect Bot，会话的第一条提示触发 |
| 群名 | `<repo>-<slug>` | `目录名 · 会话 ID 前 8 位` |
| 描述、头像、免打扰、幂等 | 有 | 无 |
| 绑定入口 | 显式命令，可查状态、可解绑 | 自动绑定，没有命令 |
| 绑定对象 | Codex 线程 | Claude 会话 |
| 收尾 | finish 解绑 | 无 |

#### 已经兼容的部分

- 绑定按会话键前缀匹配，`feishu:<chat_id>` 可直接命中。
- 同一个群里普通文本给 Claude、`/codex` 给项目 Agent，和 task 群已绑定 Codex 线程不冲突。
- 只转发配置账号的消息，lark-cli Bot 在群里发的消息不会被当成用户输入。
- 绑定只认群 ID，群可以随时改名。

#### 当时直接混用的后果

在 task 的工作目录里执行 `claude-connect` 并发消息，会多出一个 cc-connect 自建的群。它和 task 群是两个群，没有头像和描述，finish 不会清理它。task 群本身没法绑到 Claude 会话。

### Codex 会话的自动建群

dotfiles 里已经有"每个 Codex 主会话自动建群"的方案，见 dotfiles 的 `docs/codex-auto-lark-groups.md`。它和 task 流程共用同一套建群代码。

- **触发**：Codex 全局 hook（`SessionStart` 和 `UserPromptSubmit`，异步）调用 `codex-session-group --hook`。
- **建群**：`ensure_session_group` 用 lark-cli Bot 建私有群，拉入用户和 cc-connect Bot。群描述写原生会话 ID，带随机头像，建完设免打扰。按会话 ID 加文件锁并写回执，建群结果不确定时拒绝重复创建。
- **绑定**：调 cc-connect 本地命令 `workspace route` 和 `sessions attach`，再用 `status` 回读校验。
- **过滤**：只处理主会话，子代理、临时线程和 exec 不建群。
- **与 task 的关系**：task 查群也按会话 ID，所以自动建的群能被之后的显式 task 操作识别，不会出现第二个群。

| | Codex | Claude Channel（已实现的版本） |
|---|---|---|
| 谁建群 | dotfiles 脚本，lark-cli Bot | cc-connect 服务，cc-connect Bot |
| 何时建 | 会话启动时，提示词时补偿 | 第一条提示词 |
| cc-connect 的角色 | 只绑定 | 建群加绑定 |
| 描述、头像、免打扰、去重 | 有 | 无 |
| 子会话过滤 | 有 | 无（只有经 `claude-connect` 启动的会话会注册） |
| 消息镜像 | cc-connect 已有的 Codex 镜像 | 本分支新写的文本镜像 |
