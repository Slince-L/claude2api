<h1 align="center">Claude2API</h1>

<p align="center">Claude2API 是一个基于 Go 开发的 Claude.ai API 兼容网关、账号池与网页镜像服务。项目通过统一管理多个 Claude.ai 账号并自动轮询可用账号，将 Claude 模型能力以 OpenAI API 和 Anthropic API 兼容接口的形式提供给第三方客户端、自动化脚本与开发工具。Claude2API 支持 OpenAI Chat Completions、OpenAI Responses 和 Anthropic Messages 接口，兼容 Claude Code、Codex CLI 以及支持自定义 Base URL 的应用；同时提供流式输出、多轮对话、System Prompt、多模态图片输入、扩展思考（Thinking）、Function Calling / Tool Use、长上下文处理、会话清理、API Key 鉴权、调用日志和可视化后台管理。项目支持 Docker Compose 一键部署，适合个人学习、接口适配、客户端联调和 Claude API 集成测试。</p>

> [!WARNING]
> 免责声明：
>
> 本项目涉及对 Claude.ai 官网相关能力的逆向研究，仅供个人学习、技术研究与非商业性技术交流使用。
>
> - 严禁将本项目用于任何商业用途、盈利性使用、批量操作、自动化滥用或规模化调用。
> - 严禁将本项目用于破坏市场秩序、恶意竞争、套利倒卖、二次售卖相关服务，以及任何违反 Anthropic 服务条款或当地法律法规的行为。
> - 严禁将本项目用于生成、传播或协助生成违法、暴力、色情、未成年人相关内容，或用于诈骗、欺诈、骚扰等非法或不当用途。
> - 使用者应自行承担全部风险，包括但不限于账号受限、临时封禁、永久封禁以及因违规使用导致的法律责任。
> - 本项目依赖 Claude.ai 上游接口，上游接口、风控策略及页面结构的变化都可能导致部分功能失效。
> - 使用本项目即视为你已充分理解并同意本免责声明；请勿使用重要账号、常用账号或高价值账号进行测试。

## 快速开始

在当前项目目录执行以下命令即可用 SQLite 启动，数据写入 `data/app.db`。`docker-compose.local.yml` 也保留 SQLite 启动方式。

```bash
test -e config.yaml || cp config.example.yaml config.yaml
docker compose up -d --build
```

`config.example.yaml` 的 `admin_password` 为空。首次启动时程序会生成随机管理密码，写入 `config.yaml` 并在启动日志中打印一次；请从日志或配置文件取用，不要沿用任何示例口令。镜像站与 artifact 沙箱需要两个不同域名，`web_uc_host` 未配置时按 `uc.<主域名>` 处理。

### 从 SQLite 迁到 PostgreSQL（可选）

1. 停止旧网关，备份 `config.yaml` 和整个 `data` 目录。保留 `data/app.db`、同目录仍存在的 `-wal`/`-shm` 文件及 `data/attachments`，不要单独替换数据库文件。创建数据库密码文件，但先不要启动网关：

   ```bash
   mkdir -p secrets
   (umask 077; test -s secrets/postgres_password.txt || openssl rand -hex 32 > secrets/postgres_password.txt)
   ```
2. 启动新的、没有业务数据的 PostgreSQL，构建本分支镜像后执行导入。导入只读 SQLite、在一个事务内写入 PostgreSQL，并逐表核对行数、保留主键。失败会回滚；工具拒绝覆盖已有业务数据。

   ```bash
   docker compose -f docker-compose.yml -f docker-compose.postgres.yml up -d --wait postgres
   docker compose -f docker-compose.yml -f docker-compose.postgres.yml build claude2api
   docker compose -f docker-compose.yml -f docker-compose.postgres.yml run --rm --no-deps claude2api ./claude2api migrate-sqlite --source /app/data/app.db
   docker compose -f docker-compose.yml -f docker-compose.postgres.yml up -d claude2api
   ```

3. 检查账号、密钥、出口、会话和用量，再恢复对外流量。迁移不移动附件，新的网关仍挂载原 `data` 目录。切换后若回退，先停新网关，从同一份备份恢复 SQLite、附件和配置，再用默认 SQLite 配置启动；备份**不包含 PostgreSQL 上产生的新数据**。

二进制部署通过环境变量 `CLAUDE2API_DATABASE_URL` 设置 PostgreSQL 连接 URL，可用 `CLAUDE2API_DATABASE_PASSWORD_FILE` 单独传入密码文件。迁移命令为 `claude2api migrate-sqlite --source <旧库路径>`。外部数据库建议使用校验服务器证书的连接配置。没有设置数据库环境变量的二进制，或 `docker-compose.local.yml`，继续使用原 SQLite，供开发和回退；已配置的 PostgreSQL 启动失败不会自动切到 SQLite。当前账号锁和会话锁仍在进程内，只允许一个网关使用同一数据库 schema。使用直连或保留同一数据库会话的连接方式，不要使用事务级连接池。持有独占锁的连接中断后，网关退出，由容器或服务管理器重新启动。

## 版本与更新提示

根目录 `VERSION` 保存当前版本，格式为 `v1.0.0`，编译时嵌入程序。发布版本时修改此文件，重新编译或构建镜像；管理页侧栏底部显示运行中的版本，并提供 GitHub 入口。

点击侧栏版本号打开「版本更新」，查看当前版本、最新版本和按版本排列的更新记录。记录来自随程序打包的根目录 `CHANGELOG.md`，不依赖 GitHub 访问；弹窗底部可前往 GitHub 项目仓库。

维护 `CHANGELOG.md` 时，新版本排在前面：二级标题使用 `## 未发布` 或 `## v1.0.0 · 2026-08-31`，三级标题使用 `### 新增`、`### 修复`、`### 调整`，各项改动使用纯文本无序列表。发布时把「未发布」内容移到对应版本标题下，并同步修改 `VERSION`。

程序每小时最多读取一次 GitHub `main` 分支的 `VERSION`，按语义化版本比较；远程版本更高时显示绿色圆点和新版本号。读取失败时仍显示当前版本，悬停版本号可查看检查状态，不会误报更新，也不会自动升级。只有将 `VERSION` 发布到主分支后，远程检查才能正常取得版本。

GitHub 图标使用[官方品牌资源](https://brand.github.com/foundations/logo)，已保存为 `web/github.svg`，页面从本地加载。

## 核心功能

- **官网镜像**：提供 Claude.ai 官网镜像和账号池选择页面，可随机或指定可用账号进入镜像站，并自动维护访问所需的 Cookie、浏览器指纹与会话信息。
- **号池管理**：支持批量导入 Claude.ai 账号，自动获取邮箱和组织信息，并提供账号状态查看、手动刷新、失效清理与定期巡检。
- **账号轮询**：API 请求自动轮询可用账号，请求失败时可按配置换号重试，避免单个账号异常影响服务。
- **OpenAI 兼容**：支持 `POST /v1/chat/completions` 和 `POST /v1/responses` 接口，可接入 OpenAI SDK 及支持自定义 Base URL 的客户端。
- **Anthropic 兼容**：支持 `POST /v1/messages` 接口，可接入 Anthropic SDK、Claude Code 等兼容客户端。
- **开发工具接入**：支持配置 Codex CLI、Claude Code 使用本服务的兼容 API。
- **模型列表**：提供 `GET /v1/models` 接口，统一返回当前支持的基础模型及 Thinking 模型。
- **流式响应**：OpenAI 与 Anthropic 接口均支持流式和非流式输出。
- **多轮对话**：支持 System Prompt、user / assistant 历史消息以及多轮上下文拼接。
- **多模态输入**：支持 OpenAI 与 Anthropic 格式的 Base64 图片输入，并自动上传至 Claude.ai。
- **扩展思考**：模型名添加 `-thinking` 后缀即可启用扩展思考模式。
- **工具调用**：支持 OpenAI `tools / tool_calls`、Responses `function_call` 和 Anthropic `tools / tool_use`，兼容流式、非流式及工具结果回传。
- **长上下文处理**：提示词超过配置阈值时自动转换为文本附件，减少超长上下文直接提交造成的问题。
- **会话清理**：支持请求完成后自动删除 Claude.ai 上游会话。
- **密钥管理**：可在后台创建、查看和删除多个 API 密钥，用于号池、镜像和 API 接口鉴权。
- **在线测试**：后台内置多轮对话测试页面，支持选择模型、流式输出和图片上传。
- **调用日志**：记录调用时间、接口、模型、使用账号、响应状态、输入输出 Token、总耗时、首字延迟和 TPS。
- **日志详情**：可选保存完整请求与响应内容，支持查看详情、批量删除及仅保留最近指定数量的日志。
- **数据概览**：按日期查看估算 Token 趋势、请求成功率、首字时间、调用来源、模型及账号用量，以及近 180 天请求活跃度。
- **运行时配置**：可在后台调整出口代理、重试次数、长上下文阈值、会话清理、账号巡检和详细日志等设置。

## 会话续聊与账号出口

`/v1/messages` 默认启用持久会话。客户端可继续发送完整历史；网关在匹配到上一轮已交付的回答时，沿用同一个网页聊天，只转发新增轮次和本轮配置。不带会话 ID 时，仅在同一经过认证的调用方范围内按完整历史匹配，不会根据相同首句合并聊天。共享的可信网关密钥需要透传用户身份，才能在无会话 ID 时自动续接。已有配置若显式设置 `session_enabled: false`，请在「系统管理」开启。

生成槽位默认 4，可在「系统管理」调整为 1–32；同一账号仍串行。「出口管理」可添加和检测 HTTP、HTTPS 或 SOCKS5 代理，再到「账号管理」为每个账号选择出口。未绑定时沿用全局代理；已绑定出口不可用时，不会自动直连。

## 账号用量

账号列表、详情和号池卡片显示最近记录的 5 小时、7 天已用比例及重置时间，时间按浏览器所在时区展示。数据来自对话的 `message_limit` 事件，通过本服务的 API 或官网镜像发送对话时采集，不额外发送消息查询额度。刷新列表只能读取最近记录；从未收到用量事件时显示“暂无记录”，超过重置时间后保留原值并提示待更新。

## sessionKey 自动续期

`sessionKey` 是 Claude.ai 的登录凭据，上游会在会话活跃期间通过 `Set-Cookie` 轮换它。本服务在两个时机读取客户端 Cookie Jar 中的最新值并写回数据库：

- 每次对话成功完成后（`internal/service/dispatcher.go`）
- 定期账号巡检时（`internal/service/account.go`，间隔见 `status_check_seconds`）

只要账号保持使用（有对话流量或巡检能通过），换发的新 key 会即时落库，重启不丢失。账号长期不用、上游将旧 key 标记失效时，续期无能为力，需要重新登录获取新 sessionKey 并在账号管理中重新导入（同邮箱覆盖更新）。


字段依据 2026-10-29 用户从 `POST /api/organizations/{组织}/chat_conversations/{会话}/completion` 捕获的[真实响应](internal/service/testdata/message_limit.json)：读取 `message_limit.windows` 中的 `utilization`（0.16 表示已用 16%）和 `resets_at`（Unix 秒）。这份响应的顶层 `resetsAt` 为 `null`，不用于重置时间展示。

历史 SQLite 版本可在升级启动前执行一次迁移（不适用于 PostgreSQL）：

```bash
sqlite3 data/app.db < migrations/20261029_add_account_usage.sql
```

启动时的 AutoMigrate 也会补齐这两个字段；已由启动补齐的数据库不要重复执行 SQL。迁移脚本保留到确认线上升级完成。

## Token 用量记录

2026-10-29 实测普通对话、启用思考模式的对话及会话详情，均未返回输入、输出、缓存或思考 Token 计数。保留的[真实对话流](internal/service/testdata/completion.sse)包含模型、文本事件、额度窗口和结束事件，不能从额度百分比反推 Token 数。

新增 API 记录使用 `kiro_weighted_v1` 估算客户端逻辑输入，包含历史和工具定义，不等于这一轮实际发给网页的新增量。输出按内容块拼齐后估算回答、工具参数和可见思考，避免流式分片影响统计。估算不是官方用量，不用于对账或计费。

兼容接口的 `output_tokens` / `completion_tokens` 包含回答、工具参数和可见思考，不把本地添加的 Markdown 包装或提示计入模型输出。Chat 流式请求可用 `stream_options.include_usage: true` 接收最终用量；Messages 流式在 `message_delta.usage` 返回最终用量。

「系统管理 → Messages 模拟缓存」默认关闭。开启后，带 `cache_control` 的请求按前缀与有效期本地估算 `cache_creation_input_tokens` 和 `cache_read_input_tokens`，并以 `X-Claude2API-Cache-Usage: simulated` 标记来源。兼容响应的普通输入与两类缓存相加等于原来的总输入。普通输入不足 2 Token 时，优先从模拟缓存创建量划回，直到普通输入达到 2 或缓存项用尽。未提供缓存标记时，暂不自动建立断点。此功能只提供计量兼容，不代表上游缓存命中、折扣或推理量减少。

API 调用和镜像对话的统计独立保存在 `usage_records`，按账号、模型和调用来源关联；删除或清理调用日志不会删除用量记录。API 调用的记录范围是一轮公开请求，镜像的记录范围是一轮 completion 请求，不回填升级前未记录的历史。账号详情显示全时段累计用量。

管理页「数据概览」单列模拟缓存，仍按完整输入统计总量，不重复计入缓存；历史记录保留原估算值，不回填缓存用量。

管理查询：`GET /api/usage?days=30&timezone_offset=-480&group=model&offset=0&limit=10`，沿用管理鉴权。`days=0` 为全部，正数从当地当天零点回溯指定天数；`timezone_offset` 使用浏览器 `getTimezoneOffset()` 的分钟值；`group` 为 `account` 或 `model`，可传 `account` 精确筛选邮箱。返回汇总、每日趋势、分组分页、来源分布及近 180 天活跃度，明确标注 `token_source: estimated`，`current_token_method: kiro_weighted_v1` 仅说明新增记录的方法，汇总可能包含旧估算；`cache_tokens: null` 表示未提供官方缓存用量。

已有数据库执行 `migrations/20261029_add_token_statistics.sql`，或由启动 AutoMigrate 补齐，不能重复执行 SQL。本地已执行的迁移仍保留，供其他环境升级。详细日志保留文本和参数，Base64 媒体内容替换为类型及长度信息。

## 效果展示

<table width="100%">
  <tr>
    <td width="50%"><img src="https://i.ibb.co/3yMvBm0R/image.png" alt="image" border="0"></td>
    <td width="50%"><img src="https://i.ibb.co/zhpt12gG/image.png" alt="image" border="0"></td>
  </tr>
  <tr>
    <td width="50%"><img src="https://i.ibb.co/XZ4G85yp/image.png" alt="image" border="0"></td>
    <td width="50%"><img src="https://i.ibb.co/LhxVLkYN/image.png" alt="image" border="0"></td>
  </tr>
  <tr>
    <td width="50%"><img src="https://i.ibb.co/99v19T70/image.png" alt="image" border="0"></td>
    <td width="50%"><img src="https://i.ibb.co/ZpYzPkb9/image.png" alt="image" border="0"></td>
  </tr>
  <tr>
    <td width="50%"><img src="https://i.ibb.co/1Y0C0Nyq/image.png" alt="image" border="0"></td>
    <td width="50%"><img src="https://i.ibb.co/rK773GJR/image.png" alt="image" border="0"></td>
  </tr>
</table>

## 账号导入

进入管理后台的「账号管理」，点击「批量导入」，每行填写一个 `sessionKey`：

```text
sk-ant-sid01-xxxxxxxx
sk-ant-sid01-yyyyyyyy
```

导入任务会在后台执行，并自动查询账号信息。`sessionKey` 等同于账号登录凭据，请妥善保管。

导入、刷新和巡检按返回顺序遍历组织，选择第一个属于 Pro、Max、Ultra 档位且具有 `chat` 能力的组织，组织、套餐和模型取自同一项。没有符合条件的组织时明确提示，不将 API 专用组织的模型目录当作网页聊天权限。

真实上游429会暂停整个账号的分配，优先等待上游明确的额度恢复时间，并结合 `Retry-After`；未给有效时间时默认冷却10分钟。刷新、重导入和重启不会提前解除冷却，到期才恢复调度资格，再次429则重新冷却。

### 支持的模型

`GET /v1/models` 汇总可用账号所选付费网页组织支持的模型。Claude.ai `GET /api/account` 的 `memberships[].organization.claude_ai_bootstrap_models_config` 是通用目录，不能直接当成账号权限：必须先选中符合要求的订阅组织，再过滤 `inactive: true`。仅为 `paprika_modes` 包含 `extended` 的模型提供 `-thinking` 版本。当前组织选择只接受明确的 Pro、Max、Ultra 套餐名，并验证 `chat` 能力；Free、API 专用组织及未知档位不参与调度。

导入账号、手动刷新账号和定期巡检都会同步套餐和模型目录。升级后先刷新已有账号；没有套餐或模型记录时返回空列表，不使用旧名单兜底。账号页、在线测试、`/v1/models` 和账号调度共用套餐筛选规则；实际调用仍受账号当前额度及组织权限限制。

已有数据库的模型字段迁移为 `migrations/20261029_add_account_models.sql`，套餐字段迁移为 `migrations/20261029_add_account_plan.sql`；启动时 AutoMigrate 也会补齐字段，两种方式选择一种，不能重复执行 SQL。

<details>
<summary><code>GET /v1/models</code></summary>
<br>

获取当前服务暴露的模型列表：

```bash
curl http://localhost:8787/v1/models \
  -H "Authorization: Bearer <api-key>"
```

```json
{
  "object": "list",
  "data": [
    {
      "id": "claude-sonnet-4-6",
      "object": "model",
      "created": 1750000000,
      "owned_by": "anthropic"
    }
  ]
}
```

</details>

<details>
<summary><code>POST /v1/chat/completions</code></summary>
<br>

OpenAI Chat Completions 兼容接口，支持多轮对话、图片输入以及流式输出。图片使用 Data URI：

```bash
curl http://localhost:8787/v1/chat/completions \
  -H "Authorization: Bearer <api-key>" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "claude-sonnet-4-6",
    "messages": [
      {
        "role": "system",
        "content": "回答尽量简短"
      },
      {
        "role": "user",
        "content": [
          {"type": "text", "text": "描述这张图片"},
          {
            "type": "image_url",
            "image_url": {"url": "data:image/png;base64,iVBORw0KGgo..."}
          }
        ]
      }
    ],
    "stream": true
  }'
```

</details>

<details>
<summary><code>POST /v1/responses</code></summary>
<br>

OpenAI Responses API 兼容接口，`input` 支持字符串或消息数组：

```bash
curl http://localhost:8787/v1/responses \
  -H "Authorization: Bearer <api-key>" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "claude-sonnet-4-6",
    "instructions": "回答尽量简短",
    "input": [
      {
        "role": "user",
        "content": [
          {"type": "input_text", "text": "描述这张图片"},
          {
            "type": "input_image",
            "image_url": "data:image/png;base64,iVBORw0KGgo..."
          }
        ]
      }
    ],
    "stream": false
  }'
```

</details>

<details>
<summary><code>POST /v1/messages</code></summary>
<br>

Anthropic Messages 兼容接口，可用于接入支持自定义 Anthropic Base URL 的客户端：

```bash
curl http://localhost:8787/v1/messages \
  -H "x-api-key: <api-key>" \
  -H "anthropic-version: 2023-06-01" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "claude-sonnet-4-6",
    "max_tokens": 1024,
    "system": "回答尽量简短",
    "messages": [
      {
        "role": "user",
        "content": [
          {"type": "text", "text": "描述这张图片"},
          {
            "type": "image",
            "source": {
              "type": "base64",
              "media_type": "image/png",
              "data": "iVBORw0KGgo..."
            }
          }
        ]
      }
    ],
    "stream": true
  }'
```

</details>

### 客户端接入

Codex CLI 可通过自定义 OpenAI Base URL 使用 `/v1/responses`，Claude Code 可通过自定义 Anthropic Base URL 使用 `/v1/messages`；两者均填写本服务地址和后台创建的 API Key 即可。

## 本地开发与测试

```bash
go build ./...
go test ./...
```

`internal/adapter` 下有两个端到端用例需要真实运行的服务和可用账号，默认跳过。需要时显式开启：

```bash
CLAUDE2API_E2E_BASE_URL=http://127.0.0.1:8787 \
CLAUDE2API_E2E_API_KEY=<后台创建的密钥> \
CLAUDE2API_E2E_MODEL=claude-sonnet-4-6 \
go test ./internal/adapter -run SDK -v
```

前端依赖（Chart.js、TomSelect、marked）已本地化到 `web/vendor-*.js|css`，由 `go:embed` 打包进二进制，离线环境不再依赖 CDN。

## Star History

[![Star History Chart](https://api.star-history.com/svg?repos=JeffYu55/claude2api&type=Date)](https://www.star-history.com/#JeffYu55/claude2api&Date)

## 社区支持

学 AI，上 L 站：[Linux.do](https://linux.do)

交流群：点击链接加入群聊【开源无限画布(2群)】：https://qm.qq.com/q/Shgvco7XEu
