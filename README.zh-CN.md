# sub2api-quota-scheduler

[English](README.md)

**优先消耗快要过期的 Claude 7 天额度。** 这是一个面向
[sub2api](https://github.com/Wei-Shaw/sub2api) 的旁路调度器：按"距离重置还有多久、还剩多少没用"给分组内的账号动态排序，并可以给某个账号保留一部分私用额度。它只使用 sub2api 的管理 API，不改 sub2api 本身、不碰数据库、不重启服务。

- 单个静态 Go 二进制，仅标准库，约 6 MB，运行时约 3 MB 内存、30 ms。
- 由 systemd timer 在 sub2api 旁边定时运行，宿主机无需安装任何东西。
- 默认 shadow 模式：先只记录"本来会改什么"，确认无误后再切 apply。
- 排序永远不会打断已有的粘性会话；只有你显式开启的硬保留和临期抢流才会。
- 停掉 timer 就回到 sub2api 的原始行为。

## 现状

新项目：自 2026-09-04 起以 apply 模式跑在一个五账号 Claude 分组上，难免有毛边，欢迎反馈。已在 sub2api **v0.2.0** 上测试。这是独立的社区项目，与 sub2api 维护者无关。

## 痛点

Claude 订阅（Max、Team 等）按固定时间重置的 **7 天窗口**计量，重置时没用完的额度直接作废。把多个订阅放在 sub2api 的一个分组里之后，真正重要的问题不是"更偏好哪个账号"，而是"哪个账号的剩余额度马上要作废"。

sub2api v0.2.0 自己回答不了这个问题：

| sub2api 的行为 | 后果 |
| --- | --- |
| 新会话按**静态优先级**、负载、LRU 选账号 | 7 天重置时间从不参与选择 |
| `prefer_soonest_reset` 只比较 **5 小时**窗口 | 周额度照样过期作废 |
| 它记录了每个账号的 `7d` / `7d_oi` 响应头 | 数据有了，但没有任何调度逻辑用它 |
| 阈值功能可以在超过某个百分比时停调 | 所有窗口、所有账号共用一个数字，无法做单账号保留 |
| 粘性会话（1 小时、使用即续期）高于优先级 | 这是对的：正在跑的会话不该跳账号丢缓存 |

上游对应的功能请求 [#5583](https://github.com/Wei-Shaw/sub2api/issues/5583) 仍处于开放状态，相关的还有 [#979](https://github.com/Wei-Shaw/sub2api/issues/979) 和 [#5681](https://github.com/Wei-Shaw/sub2api/issues/5681)。fork sub2api 意味着每个上游版本都要重新打补丁，而 sub2api 一周发好几个版本。所以本项目走旁路：只用 sub2api 已经采集的数据和已经暴露的管理 API。

两个具体需求驱动了设计：

1. **别浪费快过期的额度。** 一个明天重置、还剩 70% 的账号，应该比下周才重置的账号先接新会话，哪怕平时更偏好后者。
2. **保留私用额度。** 某个订阅同时也是自己聊天用的，网关流量不能把它推过设定的水位；对有独立子窗口的模型（Fable 系列用的 `7d_oi` 窗口）可以另设一个更高的水位。

## 工作原理

每轮（默认每 5 分钟）：

1. **读取**分组账号和分组模型路由。任一配置账号缺失或不在分组内，本轮直接放弃、不写任何东西。
2. **归一化**每个订阅账号的 7 天窗口（来自 sub2api 存在 `extra` 里的被动采样字段）：`known` 有用量和未来的重置时间；`idle` 重置时间已过且此后没有任何采样——Anthropic 的 7 天窗口以第一条消息为起点，所以此时新窗口根本还没开始，账号额度是满的、没有截止时间，留在基础顺序里，调度器绝不自己外推重置时间；`estimated` 是调度器自己的探测开启的窗口（见第 7 步），在拿到真实采样前按"探测时间 + 7 天、向上取整到小时"当作重置时间；`unknown` 字段缺失（sub2api 在每个新的 5 小时窗口会清空它们直到下次采样），回落基础顺序且不会触发保留动作。
3. **最后 5 小时最高优先级**：状态正常、可调度、7d 仍有可用额度且将在 5 小时内重置的订阅，直接排在所有其它账号之前，不受 `lookahead_hours`、最小余量或滞回限制。同档先用更早重置的账号，再比较剩余额度，最后按基础顺序。未启用 `enforce_ceiling` 的账号按 100% 计算容量，启用了保留的账号仍遵守自身上限。Fable 子窗口已满不会排除仍可供 Opus 等模型消耗的 7d 额度。**其后紧急池排序**：距重置不超过 `lookahead_hours`、且剩余额度不少于 `min_urgent_headroom_percent` 的订阅进入紧急池，按 `压力 = 剩余额度 / 距重置小时数` 排序；两个紧急账号只有在压力差超过 `hysteresis_ratio` 时才互换位置，避免抖动。
4. **写入优先级**：最后 5 小时档、紧急池、其余账号依次排列，其余按配置的基础顺序，写成 1..N。设置了 `window_max_age_hours` 的账号先做一次时效检查：7d 采样比它更旧、或者根本没有采样时间，就打一条 warning 并当作没有窗口来排。sub2api 自己采样的窗口不要设这个值——它们不会过期，因为只有账号服务请求时窗口才会变，而那次请求本身就会重新采样。只有窗口由调度器之外的东西写入时才需要设：写入方一停，账号退回基础顺序，而不是继续按一组已经不再变化的数字排序。只写线上值不同的账号，请求体只有 `priority`。
5. **执行保留**（标记了 `enforce_ceiling` 的账号）：7 天用量达到 `ceiling_percent` 就设为不可调度直到窗口重置再恢复，且只恢复自己关掉的账号；Fable（`7d_oi`）用量达到 `fable_ceiling_percent` 就写一条分组路由把 `fable_model_pattern` 导向其它账号，重置后撤销。不是自己写的路由一律不动，只告警。
6. **临期抢流**（可选，`drain_hours`）：某个未被排除的订阅在这么多小时内就要重置时，写一条分组路由（`drain_model_pattern`，默认 `claude-*`）只指向该账号。sub2api 在粘性之前先看路由，所以**已有会话**也会转到它上面；它被限流时 sub2api 回落到正常的优先级选择，恢复后路由再把流量拉回来。每次切换丢一次提示缓存，抢流期间 relay 被绕过。标记了 `enforce_ceiling` 或 `drain_exempt` 的账号永远不会成为抢流目标。开启一次抢流要求剩余额度不低于 `min_urgent_headroom_percent`，避免为了几个百分点把所有活跃会话都搬走；已经由调度器开启的抢流不受此限制，会一直持续到该账号触及自身上限（未保留账号即 100%）。
7. **重启闲置窗口**（可选，`restart_idle_windows`）：处于 `idle`、状态正常、可调度且未标记 `probe_exempt` 的订阅账号，会通过 sub2api 的账号测试接口收到一条探测消息（一句 "hi"，模型由 `probe_model` 指定，默认 `claude-haiku-4-5-20251001`）。这一条消息足以让 Anthropic 开启下一个 7 天窗口，账号一周后就能再次进入紧急池，而不是永远闲置在 relay 后面。测试接口不会回写用量采样，所以调度器把探测（连同当时看到的那个已结束窗口）记进状态文件，把窗口当作 `estimated`，直到 sub2api 采到任何更新的数据：无论是活跃窗口还是更晚结束的窗口，都会让估算作废。完全没有 7 天采样的账号也按同样方式探测。条件：账号状态正常、可调度或正被本轮解除保留、未标记 `probe_exempt`。两次探测至少间隔 `probe_cooldown_hours`；失败也会记录并在冷却后重试；每轮最多发 3 次探测，每次独立 60 秒超时。探测总是最后执行，不影响本轮排序。

   **刷新在 sub2api 之外也在用的账号**（按账号配置 `refresh_key_env`，与 `restart_idle_windows` 无关）：账号主人自己也直接在用的 `setup-token` 订阅，真实窗口会在 sub2api 看不到的地方走完、重置。sub2api 只从网关响应里采样这类账号，测试接口不采样，所以记录的重置时间一过，账号就显示为 `idle`、排到最后、没有流量，也就永远等不到新采样。配置了 `refresh_key_env` 的账号，在读取之后、状态正常且可调度、窗口为 `idle` 或从未采样时，调度器用该环境变量里的 API key 向 `POST /v1/messages` 发一条 `max_tokens: 1` 的消息（模型为 `probe_model`），再重新读取账号，本轮就按新采样排序。两次尝试至少间隔 1 小时，每轮最多 3 次，每次独立 60 秒超时；失败只记 warning，1 小时后重试；`plan` 和 `shadow` 从不发送。决策日志把它们记在 `refreshes` 下，和 `actions` 分开。这类账号永远不会被探测，也不会得到估算窗口，因为估算假设没有别人在用这个账号。sub2api 侧需要一次性设置：建一个只绑定这个账号、且不限制为 Claude Code 客户端的分组，为该分组建一个 API key，把它按配置的变量名写进 `/etc/sub2api-quota-scheduler/env`（例如 `SUB2API_QUOTA_SCHEDULER_REFRESH_KEY_1=sk-...`）。分组必须专用：sub2api 在分组内按全局优先级选账号，共享分组的 key 会落到排在最前的那个账号上。
8. **记录**一行 JSON 决策到 stdout 和 `decisions.jsonl`，并保存一个很小的状态文件。

除保留和抢流之外都是"软"的：只影响**新**会话落在哪里。已有会话由 sub2api 的粘性机制留在原账号，sub2api 自己的限流和阈值逻辑照常生效。

调度器不另存一份优先级：排序结果直接写进每个配置账号的全局 `priority` 字段，也就是 sub2api 后台账号列表里"优先级"那一列，同时也是 sub2api 给新会话选账号时用的值。所以后台看到的配置账号优先级就是调度器最新一轮的排序，它会按周变化：重置前进入紧急池时被提前，重置后回到基础顺序。手动修改配置账号的优先级会在下一轮被改回；不在 `accounts[]` 里的账号永远不会被改动。每次修改都以 `set_priority` 动作连同 `reason` 记在 `decisions.jsonl` 里，旁边是完整的 `target_order`；`state.json` 的 `last_order` 保存上一轮的顺序。

### Opus 子 agent 与粘性

更换模型不等于更换粘性会话。sub2api 从 `metadata.user_id` 提取 session ID，按分组和 session 绑定账号，不按模型或子 agent ID 隔离。Opus 子 agent 如果与 Fable 主 agent 使用同一个 session ID，原账号仍可用时粘性优先于 priority；独立的新 session 才会按优先级等规则重新选择。

现有抢流可以配置 `drain_hours: 5`、`drain_model_pattern: "claude-opus-*"`，将 Opus 导向临期账号，已有 Opus 会话也会受影响。模型路由候选中若仍包含原粘性账号，它仍可能优先被选中，所以仅把目标排在路由列表第一位并不能强制迁移。路由目标不可用时 sub2api 会回落。

要继续利用剩余 7d，sub2api 必须将 `7d_oi` 用尽作为 Fable 模型级限制处理；整账号停调或共享 5h/7d 用尽仍会阻止 Opus。模型路由可能更新共享的粘性绑定，因此只加 Opus 路由并不能保证主 agent 的下一次 Fable 请求留在原账号。应避免重叠的通配符路由：已检查的 sub2api 匹配器不保证优先选择更具体的通配符。

## 快速开始

1. 从 [Releases](https://github.com/reed-yang/sub2api-quota-scheduler/releases) 下载 `sub2api-quota-scheduler-linux-amd64` 或 `-arm64`，或本地 `sh build.sh` 编译。
2. 在 sub2api 后台生成 admin API key。
3. 复制 `deploy/config.example.json` 为 `config.json`，填 `group_id`、按偏好顺序列出账号 ID，需要保留的账号加上 `ceiling_percent` / `fable_ceiling_percent` / `enforce_ceiling`。`mode` 先保持 `shadow`。
4. 把二进制（命名为 `sub2api-quota-scheduler`）、`config.json`、`deploy/` 下两个 unit 文件、`sub2api-quota-scheduler.logrotate` 和 `install.sh` 放到宿主机同一目录，然后：

   ```sh
   sudo sh install.sh
   sudo sh -c 'umask 077; echo "SUB2API_QUOTA_SCHEDULER_ADMIN_KEY=admin-..." > /etc/sub2api-quota-scheduler/env'
   sudo systemctl start sub2api-quota-scheduler.service
   journalctl -u sub2api-quota-scheduler -n 3 -o cat
   ```

   宿主机有 `/etc/logrotate.d` 时，安装脚本还会装上 `/etc/logrotate.d/sub2api-quota-scheduler`。宿主机定期运行 logrotate 并读取这个目录时（Debian 上是 `logrotate` 包每天运行的 `logrotate.timer`），`decisions.jsonl` 每周轮转、保留最近 12 份轮转文件（调度器持续运行时约三个月），除最新一份外都压缩；在 Debian 默认的 `logrotate.conf` 下，文件名依次为 `decisions.jsonl.1`、`decisions.jsonl.2.gz` 等。其他软件包也会创建 `/etc/logrotate.d` 而不安装 logrotate，所以有这个目录不代表这份文件会被读取。logrotate 第一次看到这个文件时只做记录，这要等到有一轮运行写出它之后，第一次轮转在那之后大约一周之内。要改保留期就编辑这个文件：安装脚本从不覆盖已有的这份文件，升级会保留你的修改。

5. 观察一段时间 shadow 判定：`sudo tail -n 1 /var/lib/sub2api-quota-scheduler/decisions.jsonl` 或 `journalctl -u sub2api-quota-scheduler -o cat`。
6. 把 `/etc/sub2api-quota-scheduler/config.json` 里的 `mode` 改为 `apply`。

回滚：`sudo systemctl disable --now sub2api-quota-scheduler.timer`。优先级、可调度开关、分组路由都是普通字段，随时可在后台手改。

## 配置项

见 [`deploy/config.example.json`](deploy/config.example.json)。各键含义与英文 README 的配置表一致：`base_url`、`admin_key_env`、`mode`、`group_id`、`lookahead_hours`、`min_urgent_headroom_percent`、`hysteresis_ratio`、`default_ceiling_percent`、`default_fable_ceiling_percent`、`fable_model_pattern`、`drain_hours`（默认 0 关闭）、`drain_model_pattern`、`restart_idle_windows`（默认关闭）、`probe_model`、`probe_cooldown_hours`（默认 6）、`accounts[]`（账号可加 `drain_exempt`、`probe_exempt`、`window_max_age_hours`，以及仅限订阅账号的 `refresh_key_env`：存放一个 API key 的环境变量名，该 key 所属分组只绑定这个账号，用来刷新它的 7 天采样，见第 7 步）、`export`（可选，T3 Code 用量导出，见下文）。`kind` 为 `relay` 的账号（看不到内部额度的 API key 中转）永远只按基础顺序排；由 relay-sync 喂窗口的中转账号是例外，它按 `subscription` 声明并设 `window_max_age_hours`。

## relay-sync

中转账号是指向另一个网关的 API key，sub2api 看不到它背后的订阅窗口，调度器只能按基础顺序排它。如果那个上游本身是一个你有管理权限的 sub2api，`relay-sync` 可以补上这份数据：

```sh
sub2api-quota-scheduler relay-sync --config /etc/sub2api-quota-scheduler/relay-sync.json
```

它登录上游 admin API，在能服务这把 key 的账号里挑 7 天剩余额度最多的那个，把窗口合并进本地中转账号的 `extra`，之后调度器就能用和直连订阅一样的压力口径排它。配置项见英文 README 与 [`deploy/relay-sync.example.json`](deploy/relay-sync.example.json)。

同步是单向且只增的：绝不写上游，任何一步失败就什么都不写，于是同步停了之后样本自然过期，调度器退回基础顺序。这正是 `window_max_age_hours` 的用途，也是 `relay-sync` 在目标账号没有按这套配置声明时直接拒绝运行的原因——写到一个调度器仍当作 `relay` 的账号上会被忽略，写到一个没有时效上限的账号上则会被永远信任。上游空闲、没有新样本可抄时会报一行并以 0 退出，定时器不会每刻钟失败一次。

账号的 `window_max_age_hours` 要大于 `max_sample_age_hours`，否则调度器会把同步刚写进去的窗口判为过期：跟着窗口一起写的是上游自己的采样时间，抄过来的时候可能已经好几小时了。按默认值取 `8`：同步正常时窗口一直参与排序，同步或上游安静下来后约两小时内退回基础顺序。

上游密码是别人网关的真实凭据：放在 `/etc/sub2api-quota-scheduler/relay-sync.env`（0600），它只用来换 token，token 以 0600 缓存在 state 目录里复用到过期。

## T3 Code 用量导出

[T3 Code](https://github.com/pingdotgg/t3code) 可以从 HTTP 用量源显示额度条：一个以 JSON 返回各账号额度窗口的 URL。配置了 `export` 块后，每次成功的 `run`（shadow 或 apply 都算，`plan` 从不写）还会为你列出的账号写出这份文档，Claude 和 OpenAI 账号都可以，于是 T3 Code 或脚本能读到每个订阅的周窗口。

```json
"export": {
  "path": "usage.json",
  "accounts": [
    { "id": 8, "label": "team-plan", "provider_instance_id": "claudeAgent" },
    { "id": 3, "label": "gpt-pro", "provider_instance_id": "codex" }
  ]
}
```

`path` 不是绝对路径时相对于 state 目录。systemd unit 只能写自己的 state 目录，所以保持相对路径，再从那里发布出去，例如用一条以 root 运行的 `ExecStartPost=` 把它复制成 Web 服务器提供的目录里的一个临时文件，再 rename 覆盖对外的文件，这样读取方不会读到复制了一半的文件。复制时保留文件的修改时间（例如 `cp --preserve=timestamps`）：导出失败的一轮仍然成功退出，`ExecStartPost=` 照样运行，普通复制会让上一轮的数据看起来是新的。文件还不存在时跳过复制：`ExecStartPost=` 失败会让本来成功的一轮被标记为失败。指向调度器自己的 `state.json`、`state.json.tmp` 或 `decisions.jsonl` 的路径，无论 state 目录怎么写，都会作为导出错误被拒绝。`accounts[]` 每项是 sub2api 账号 `id`、要显示的 `label`，以及可选的 T3 Code `provider_instance_id`；它们与策略用的 `accounts[]` 和 `group_id` 无关：导出会跨分组列出所有 sub2api 账号，再从中挑出这些。

每个账号写成 `sub2api-<id>`，带一个窗口 `{"id": "7d", "kind": "weekly", "label": "7-day", "usedPercent", "resetsAt"}`。Anthropic 账号取 `passive_usage_7d_utilization` × 100 和 `passive_usage_7d_reset`，OpenAI 账号取 `codex_7d_used_percent` 和 `codex_7d_reset_at`。`usedPercent` 限制在 0–100 之间但不取整，`resetsAt` 是 UTC 的 RFC 3339 时间，重置时间带小数秒时保留小数秒，这样读取方的阈值比较的就是 sub2api 存的原值。账号不是状态正常且可调度、缺任一个值、列出账号时重置时间已过、或在 sub2api 里不存在时，写成 `"windows": []`，读取方看到的是没有数据，而不是用了 0%。文件里不会出现 sub2api 的账号名（可能是邮箱），只有你配的 label；文件不含密钥，但会暴露你的用量，只在私有网络里提供。输出示例见英文 README。

文件在成功的一轮之后原子替换（同目录临时文件、0644、rename）。失败的一轮（例如某个策略账号在 sub2api 里不存在）保留上一份文件，从文件的时间就能看出数据已经停止更新。列出账号或写文件失败时，这一轮向 stderr 打印 `export: <error>` 并保留上一份文件，决策、写入和退出码都与没有配置导出时相同。某一页缺少条目或页数、或与页数矛盾时，整个列表失败而不是就此结束，所以这样的列表永远不会替换文件。各页是分开的请求，不是同一时刻的快照：读取期间在页之间移动的账号可能被漏掉，这一轮的文件就把它写成 `"windows": []`。列表失败只报页码、HTTP 状态码和 sub2api 的错误码，或超时之类的错误类别，从不带 sub2api 的错误信息，因为它可能包含账号名。

## 安全边界

- 读：`GET /api/v1/admin/accounts?group=<id>`、`GET /api/v1/admin/groups/<id>`。
- 配置了 `export` 时：不带分组过滤的 `GET /api/v1/admin/accounts?page=<n>&page_size=100`，逐页读完。只用到 id、platform、status、可调度标志和 `extra` 里的 7d 字段；响应里的 credentials 从不解码。
- `relay-sync` 另外读本地 `GET /api/v1/admin/accounts/<id>`，以及上游的 `POST /api/v1/auth/login` 和 `GET /api/v1/admin/accounts`；唯一的写是 `POST /api/v1/admin/accounts/bulk-update`，只带一个账号 id 和三个 `passive_usage_*` 键（合并而非替换 `extra`），写完回读确认，没落上就失败。它不写上游，不跟随 HTTP 重定向（否则登录请求体会被重放到别的主机），报错只带状态码、不带可能回显凭据的响应体。
- 写（仅 apply）：`PUT /api/v1/admin/accounts/<id>` 只带 `priority`；`POST /api/v1/admin/accounts/<id>/schedulable`；`PUT /api/v1/admin/groups/<id>` 只带 `model_routing` 与 `model_routing_enabled`。绝不发送 `extra`、`credentials`、`group_ids`、`status`。
- 开启 `restart_idle_windows` 后：`POST /api/v1/admin/accounts/<id>/test` 只带 `model_id`，每个账号每个冷却期最多一次、每轮最多三次，且只针对上次采样显示已经结束的窗口（或完全没有采样的账号）。这会通过该账号真实发送一条消息（几百 token）。sub2api 侧的副作用：测试成功会清掉该账号的限流记录；上游返回 403 时 sub2api 会把账号状态置为 `error`，从所有调度中移除，调度器之后既不会再探测也不会恢复它。
- 配置了 `refresh_key_env` 时（仅 apply）：`POST /v1/messages` 只带 `model`、`max_tokens: 1` 和一条 "hi" 消息，使用该账号自己的 API key，每个账号每小时最多一次、每轮最多三次，且只在 sub2api 上次采样显示窗口已经结束（或完全没有采样）时发送。这会通过该账号的专用分组真实发送一条消息。
- 一轮开始时读取分组或其账号失败、或账号缺失，都会在写入前中止。导出的账号列表在这一轮的写入之后才读取，导出失败不会撤销这些写入。
- admin key 和刷新用的 key 只从环境变量读取，不会出现在任何日志里。详见 [SECURITY.md](SECURITY.md)。

## 局限

- 每个账号只有一个优先级，排序只看账号级 7 天窗口；`7d_oi` 只用于保留。
- 粒度是 timer 间隔，这不是按请求级的调度器。
- 被动采样只在账号有请求时刷新；旧样本是安全的下界。sub2api 的"主动查询"只对 `oauth` 类型账号真正请求 Anthropic，对 `setup-token` 账号只返回本地估算，所以调度器不用它。
- 探测之后窗口是估算值（探测时间 + 7 天、向上取整到小时），直到该账号第一次真实响应；如果你的套餐窗口锚点不同，以采样到的重置时间为准。决策日志里没有截止时间的窗口 `hours_to_reset` 为 `null`，`headroom_percent` 为完整上限。
- 它只能引导存在的流量，没人发请求时额度照样过期。

## 参与

欢迎带决策日志的问题报告、其它 sub2api 版本的兼容性反馈，以及小而聚焦的 PR。见 [CONTRIBUTING.md](CONTRIBUTING.md)。

## 许可

[MIT](LICENSE)。本项目不包含也不链接任何 sub2api 代码，只通过 HTTP 管理 API 与之交互。
