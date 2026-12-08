# Claude 接入 CC-Connect 的开箱即用流程（Lark）

本期只做 Lark（与飞书共用 `platform/feishu` 实现）。Telegram 的 Bot 不能建群，另行考虑。

> **方向已调整（2026-12-07）。** 下面"用户怎么用"到"当前状态"描述的是已经实现的版本：由 cc-connect 自己建群。之后决定改为和 Codex 一致的流程：建群交给 dotfiles 的会话群脚本，cc-connect 只负责绑定。目标设计和待办见文末"下一步：改为与 Codex 一致的流程"。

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

## Codex 会话的自动建群（已有）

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

## 下一步：改为与 Codex 一致的流程

**决定：** Claude 会话走和 Codex 相同的路。建群、头像、描述、免打扰和去重全部复用 dotfiles 的会话群脚本，cc-connect 只提供"把已有的群绑到 Claude 会话"。代价是不再开箱即用，需要 dotfiles 的脚本和 `lark-cli`。

### cc-connect 这边要改的

1. 加回显式绑定命令，风格对齐 `sessions attach`，输出 JSON 供脚本校验：
   - `claude-channel attach`：给定会话键（`feishu:<chat_id>`）和 Claude 会话 ID 做绑定。同一个群已绑到别的会话、或同一个会话已绑到别的群时拒绝，不覆盖。
   - `claude-channel detach`：解绑。
   - `claude-channel status`：按会话键或会话 ID 查绑定和在线状态。
2. 删掉 cc-connect 自己建群的代码：broker 里的 `ensureChat` 和它的触发点、`core.ChatCreator` 接口、飞书的 `CreateChat`，以及 setup 里的建群预检和测试群。
3. setup 简化为：写 `[claude_channel]`（socket、项目、允许的账号）并安装 `claude-connect`。
4. 未绑定的在线会话保持可用但不镜像。绑定是否要求会话在线需要定：Codex 的 `sessions attach` 会等镜像观察器就绪，这里建议允许先绑定、会话上线后生效，方便 hook 在启动早期调用。
5. 保留不变的部分：共享 socket、启动器、按会话键前缀匹配、只转发配置账号的消息、离线和纯文本提示、文本镜像。

### dotfiles 这边要改的

1. 会话群脚本支持 Claude 会话：Claude Code 的 `SessionStart` 和 `UserPromptSubmit` hook 输入同样带 `session_id` 和 `cwd`，可以复用同一个入口，绑定一步改调 `claude-channel attach`。
2. hook 的挂载方式二选一：
   - 由 `claude-connect` 启动器在它注入的 `--settings` 里加上这个 hook，只有经启动器打开的会话才建群；
   - 或者挂成 Claude Code 的全局 hook，脚本自己判断会话是否已在 Claude Channel 注册。
   建议第一种，范围和现在一致，也不需要额外的子会话过滤。
3. 主会话校验：Codex 用 `thread/read` 确认主会话，Claude 没有对应接口。走启动器注入 hook 时可以用"会话 ID 等于启动器生成的 ID"代替。
4. 回执目录：现在是 `${CODEX_HOME}/session-groups/`，需要决定 Claude 会话是共用还是另放。
5. task 流程是否支持以 Claude 会话为主会话另行决定。Plan 模式切换、排队提示和线程校验目前都依赖 Codex App Server。

### 在部署机上的顺序

1. 先用当前分支验证镜像本身：真实 Lark 上的入站、回复镜像、离线提示。这部分改方向后仍然保留，"当前状态"里和建群无关的几点照样要验证。
2. 确认 `codex-session-group` 的 hook 已信任并能真实建群（它的文档里这一步也还没验收）。
3. 改 cc-connect：加绑定命令，删自建群。
4. 改 dotfiles 脚本，接上 Claude 的 hook。
5. 端到端验收：新 Claude 会话得到一个带头像和描述的群，`--resume` 复用原群，同目录两个会话各有一个群，task 操作能按会话 ID 找到它。
