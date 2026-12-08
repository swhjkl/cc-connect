# Claude 接入 CC-Connect 的开箱即用流程（Lark）

本期只做 Lark（与飞书共用 `platform/feishu` 实现）。Telegram 的 Bot 不能建群，另行考虑。

## 用户怎么用

1. **首次配置**运行 `cc-connect claude-channel setup --config <现有配置>`。向导沿用现有 Lark 应用和 Codex 项目，确认要拉进群的 Lark 账号，检查建群和收群消息的权限，并安装 `claude-connect` 启动命令。
2. **日常启动**在任意工作目录执行 `claude-connect`。它打开原生 Claude 终端并自动注册会话。在终端里发出第一条消息时，CC-Connect 为这个会话新建一个群（群名形如 `目录名 · 短 ID`），把你拉进去并完成绑定。可以同时开多个，每个会话一个群。自定义 Channel 若弹出开发确认，仍需在 Claude 里确认一次。
3. **从手机接着聊**时直接进对应的群发消息。普通文本进入该 Claude 会话，回复实时镜像回群里，终端发起的轮次也会镜像过来。群里可用 `/codex <消息>` 访问项目原有的 Agent。其它未绑定的群和私聊照常走 Codex，行为不变。 [Claude Channels 文档](https://code.claude.com/docs/en/channels)

## 实现要点

- **首次设置只做一次。**
  - 配置集中在新的 `[claude_channel]` 表：socket、项目、要邀请的账号 open_id。启动器和服务都从这里读取。socket 默认位于 CC-Connect 数据目录下的私有子目录，路径要在 macOS 的 104 字节限制内。
  - 写配置复用 `config` 包现有的逐行 patch，保留用户注释。
  - 邀请账号优先取 `allow_from` 里唯一的 ID；配置为 `*` 或有多个时要求明确选择，不猜。
  - 用一次真实调用预检建群权限（`im:chat` 类）：向导会建一个"CC-Connect setup check"测试群并把账号拉进去，失败时原样给出平台返回的错误。接收群内所有消息的权限（`im:message.group_msg`）无法用调用检查，向导只做提醒。`group_reply_all` 未开启时给出警告。权限名以开放平台文档为准。
  - `claude-connect` 装到 `~/.local/bin`，不在 PATH 时提示。内容只记录配置路径：`exec cc-connect claude-channel launch --config <配置> "$@"`。不写死可执行文件的绝对路径。已有同名命令时保留它，并给出明确提示。
  - 设置完成后提示或执行服务重启，让服务加载 socket。
- **继续使用一个共享 socket。**
  - 启动器生成新会话 ID，加载 MCP 和镜像 Hooks，然后用 `exec` 替换自身进程，保证 Ctrl+C 只到 Claude。
  - 注册时附带工作目录，用来给群命名。
  - 桥接尚未运行时 Claude 照常可用，桥接就绪后自动注册。
  - `claude-connect --resume <会话 ID>` 恢复原会话，并沿用原来的群。
- **自动建群并绑定。**
  - 在 core 加可选接口 `ChatCreator`，由飞书平台实现，broker 按能力调用，core 不出现平台名。
  - 会话发出第一条提示（`UserPromptSubmit`）且尚无绑定时建群，打开后没用就关掉的 Claude 不会留下群。绑定按 Claude 会话 ID 存盘，resume 时不再建群。
  - 绑定以群为单位：保存建群返回的群级会话键 `lark:{chatID}`，消息的会话键等于它或以它加 `:` 开头即命中，不受 `share_session_in_channel` 或话题隔离影响。
  - 群主是 Bot。建群时把"编辑群信息"设为所有成员可改，方便之后改成好认的群名。绑定只认群 ID，改名不影响路由。
  - 只有配置的账号在绑定群里发的消息才会转给 Claude，其他成员的普通消息被忽略并记日志。
  - 会话离线时，群里的普通消息收到离线提示，并附 `claude-connect --resume <ID>`，不会转给 Codex。不自动解散群，保留聊天记录。
  - 建群失败时只记日志，不影响 Claude 本身和 Codex。下一条提示会再试。
- **当前只做文本。**
  - 沿用已验证的 Channel 入站、`MessageDisplay` 增量和 `Stop` 收尾，先用现有的文本预览加原地编辑。
  - 附件在绑定群里提示"只支持文本"。
  - 审批、附件、切换到 `/track` 镜像卡片另行处理。
- **收敛旧入口。**
  - 删除 `claude-channel bind`/`unbind` 子命令，只保留 `list --config <配置>` 用于调试。
  - Claude Channel 启动失败时只禁用本功能，不再让整个服务退出。

## 验收与切换

- 用现有本机配置跑一遍首次设置，确认权限预检能指出缺失的权限。
- 在两个不同目录各执行一次 `claude-connect` 并各发一条消息，确认自动出现两个群，群名能分辨会话。
- 在第一个群追问终端里刚给出的暗号。确认同一终端收到输入，群里收到回复。再从终端发起一轮长回复，确认群里原地更新，最终文本只出现一次。
- 在第二个群发消息，确认不会串到第一个会话。
- 原有 Codex 群和私聊照常工作，`/codex` 在绑定群里可用。
- 重启 CC-Connect（包括强杀后重启）后，确认服务能起来，绑定和群都恢复。
- 关闭已绑定的 Claude 后再发消息，应收到离线提示。用 `--resume` 重开后回到原群。
- 先用测试应用验证，再切换本机现有 Lark 应用，始终只运行一个 CC-Connect 实例。若新版启动或建群失败，恢复原测试实例。

## 当前状态

- 代码已实现上面的流程，单元测试通过，并用本地假的 Lark 服务跑通过整条链路。
- **没有连过真实的 Lark**。以下几点要在有 cc-connect 部署的机器上验证：
  - 建群权限和 `im:message.group_msg` 的实际权限名。
  - 建群参数 `edit_permission = all_members` 是否生效，被邀请的账号能否改群名。
  - Bot 作为群主时，群里不 @ Bot 的普通消息能否收到。
  - 第一轮对话的回复在建群完成后是否完整出现在新群里。
- 部署机上的平台名是 `feishu`，会话键形如 `feishu:<chat_id>`。实现按平台名取前缀，不需要改。

## 与 task 流程的适配（未做）

task 流程指 `skills/task`（同一份也在 dotfiles 的 `agents/.agents/skills/task`）。它和这里的自动建群是两套独立的建群逻辑，目前互不知道对方。

### task 流程现在怎么做

- 由 `task-lifecycle-control init` 建群，用的是 `lark-cli` 的 Bot，不是 cc-connect 的 Bot。建群时把 cc-connect 的 Bot 和用户拉进私有群。
- 群描述写原生会话 ID，用它反查和去重。建群请求带幂等 uuid，本地有回执，上次结果不确定时拒绝再建。
- 群名是 `<repo>-<slug>` 或 `--name`。建群时上传随机头像，建完用用户身份设免打扰。
- 绑定走 cc-connect 的本地控制命令：`workspace route` 绑工作目录，`sessions attach` 绑 Codex 线程，会话键是 `feishu:<chat_id>`，之后用 `status` 校验。
- finish 会解绑并清理。
- 整个流程围绕 Codex 线程，没有 Claude 会话的概念。

### 两边的差别

| | task 流程 | Claude Channel |
|---|---|---|
| 谁建群 | 流程脚本，lark-cli Bot | cc-connect Bot，会话的第一条提示触发 |
| 群名 | `<repo>-<slug>` | `目录名 · 会话 ID 前 8 位` |
| 描述、头像、免打扰、幂等 | 有 | 无 |
| 绑定入口 | 显式命令，可查状态、可解绑 | 自动绑定，没有命令 |
| 绑定对象 | Codex 线程 | Claude 会话 |
| 收尾 | finish 解绑 | 无 |

### 已经兼容的部分

- 绑定按会话键前缀匹配，`feishu:<chat_id>` 可直接命中。
- 同一个群里普通文本给 Claude、`/codex` 给项目 Agent，和 task 群已绑定 Codex 线程不冲突。
- 只转发配置账号的消息，lark-cli Bot 在群里发的消息不会被当成用户输入。
- 绑定只认群 ID，群可以随时改名。

### 现在直接混用的后果

在 task 的工作目录里执行 `claude-connect` 并发消息，会多出一个 cc-connect 自建的群。它和 task 群是两个群，没有头像和描述，finish 不会清理它。task 群本身没法绑到 Claude 会话。

### 已定的方向

保留自动建群：每个 Claude 会话都有自己的群，靠之后改名来识别。

### 待决定

- task 群和 Claude 群是否要合并成一个。要合并的话需要其中一种：
  - Claude Channel 提供显式绑定命令（给定 `feishu:<chat_id>` 和 Claude 会话 ID 做绑定、解绑、查状态，风格对齐 `sessions attach`），由 task 脚本在建群后调用，同时对这个会话关闭自动建群。
  - 或者 task 流程不再自己建群，改为读取 Claude Channel 建的群（需要一个按会话 ID 查群的命令）。
- 是否让自动建的群也带上 task 流程的约定：描述写会话 ID、头像、免打扰。`core.ChatCreator` 目前只有群名和成员两个参数，加这些需要扩接口。
- 群名是否由 task 流程在 init 时改成 `<repo>-<slug>`。lark-cli Bot 不在这些群里，改名要用用户身份。
- finish 时怎么处理 Claude 群和绑定。现在没有解绑，绑定文件只增不减。
- task 流程是否需要支持以 Claude 会话为主会话。现在的 Plan 模式切换、排队提示、线程校验都依赖 Codex App Server。

### 建议的下一步

1. 在部署机上先完成"当前状态"里的真实 Lark 验证。
2. 决定两个群是否合并。不合并的话，只需在 task init 里加一步用用户身份给 Claude 群改名。
3. 要合并的话，先加回显式绑定命令和解绑，再改 task 脚本。
