# Mall Agent

[![Go Version](https://img.shields.io/badge/Go-1.27+-00ADD8?style=flat&logo=go)](https://golang.org)
[![Framework](https://img.shields.io/badge/CloudWeGo-Eino%20v0.9-FF6A00?style=flat)](https://www.cloudwego.io/zh/docs/eino/)
[![MCP](https://img.shields.io/badge/MCP-Streamable%20HTTP-purple)](https://modelcontextprotocol.io/)
[![License](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

**Mall Agent** 是基于 [**Eino**](https://github.com/cloudwego/eino/) 与 [**Chatwoot**](https://github.com/chatwoot/chatwoot/) 构建的高性能智能客服中间件。

项目采用 **“规则优先、并发召回、分诊导流、ReAct 保底”** 的渐进式路由架构，支持 **MCP2.0 无状态 Streamable HTTP** 规范（MCP 2026-07-28），通过 Eino `Graph` / `Chain` / `ADK` 编排多级推理与 RAG 管线，结合 `officialmcp` 挂载外部业务工具与企业级人机协同（Human-in-the-loop）机制，在严格控制 Token 成本与长对话膨胀的同时保障响应速度与业务安全。

---

## ⚡ 核心处理流程

消息进入后先经渠道前置守卫过滤，再由 Eino `compose.Graph` 驱动并发检索、分诊与 ReAct 决策：

```text
[用户入站消息 (Webhook: /api/v1/chat/:webhook_token)]
  │
  ├── 1. 时效与幂等拦截 (丢弃 >300s 堆积消息；Redis SetNX 拦截重复推流)
  ├── 2. 前置拦截与任务抢占
  │     ├─ 人工消息 ──> 激活/刷新人工宽限期并写入会话历史
  │     ├─ 附件/超长文本 ──> 取消在途旧任务，直接异步转人工
  │     └─ 新用户提问 ──> 抢占取消同会话旧 AI 任务，登记并发管控凭证
  ├── 3. 显式转人工与人工守卫
  │     ├─ 命中转人工关键词 (transfer_keywords) ──> 立即转接人工
  │     └─ 人工宽限期生效中则 AI 静默；超时后自动切换会话为 pending 接管
  ├── 4. 精确预设回复 (内存 Hash O(1) 匹配 -> 瞬时直接回复)
  │
  └── 5. Eino 主工作流 (compose.Graph)
        ├── [并发双路]
        │     ├─ 两阶段自适应向量检索 (一阶段直检分流；仅模糊区间 [0.45, 0.85) 触发 MultiQuery 改写与 RRF/余弦融合)
        │     └─ 会话历史获取 (Redis 缓存优先 + 分布式锁防击穿回源)
        ├── 高置信直出：向量相似度 >= 0.85 ──> 直接回复，跳过大模型
        ├── 智能分诊台 (StructuredRunner + json_schema 严格输出)
        │     ├─ 闲聊/非业务咨询 ──> 礼貌拒答
        │     ├─ 负向激动/高紧急/明确要求 ──> 触发转人工
        │     └─ 精准匹配候选问题 ──> 直接回复对应答案
        └── ReAct Agent (ADK ChatModelAgent + 中间件链 + Retry/Failover)
              ├─ 中间件链：PatchToolCalls -> Reduction(截断卸载/清理) -> Security(user_id防注入与越权拦截) -> Summarization(超长摘要)
              ├─ 业务与本地工具：MCP 工具 + read_file(按需回读截断结果) + add_private_note + transfer_to_human(直返)
              └─ 发送最终回复并原子追加上下文至 Redis
```

---

## ✨ 核心特性

- **分级低成本路由与并发编排**：基于 Eino `compose.Graph` 实现 `精确匹配 -> 两阶段自适应 RAG 检索 -> 结构化分诊 -> ReAct Agent` 漏斗路由；一阶段直检高分命中或极低分未命中均跳过 LLM 扩写，仅模糊区间条件触发 MultiQuery 改写与增量融合，并发执行向量检索与历史拉取，进一步压降 Token 开销与首响延迟。
- **高阶上下文治理与 KV Cache 友好**：
    - **前缀缓存优化**：Prompt 严格按 `System -> History -> Context(按键字典序) -> Docs -> Time -> Question` 排列，MCP/本地工具按名称确定性排序，最大化模型 KV Cache 命中率。
    - **ADK 长程对话治理**：集成 `Summarization`（超长历史自动摘要）、`Reduction`（超长工具结果卸载至单轮内存文件并通过 `read_file` 按需回读，清理历史工具噪音）与 `PatchToolCalls`（修补悬空工具调用）。
- **MCP 工具挂载与安全隔离**：基于 Eino `officialmcp`（Streamable HTTP）接入外部业务服务，支持自动类型强转（`string -> int/float/bool`）及 `/api/v1/mcp/reload` 实时热重载；`SecurityMiddleware` 在工具结果截断前强制覆写 `user_id` 并执行数据归属防水平越权校验。
- **模型容灾与全链路可观测性**：
    - 支持 `summary` / `triage` / `agent` 三角色按需独立配置，内置单模型重试与跨角色 `Failover` 自动切换，屏蔽推理模型 `<think>` 标签与 Markdown 代码块噪音。
    - 接入 Eino 全局 `callbacks` 切面，统一采集模型耗时、Token 消耗、Tool/Retriever/Embedding 成功率与异常防抖告警，提供 `/api/v1/admin/observability/stats` 指标快照接口。
- **人机协同与企业级稳定性**：
    - **动态宽限期**：人工发言激活静默宽限期，超时且用户再提问时由 AI 平滑接管；AI 自动转人工后亦支持短时宽限期自动回切。
    - **强一致性保障**：全链路内置分布式锁（防缓存击穿 Double-Check、卡片防重发、知识库同步互斥）、带随机抖动（Jitter）的 TTL 以及 `context` 级联抢占取消（精准区分主动取消与超时兜底）。

---

## 🛠️ 依赖组件

- **Go**: 1.27+
- **Chatwoot**: **v4.19.0+**
- **Redis**: 6.0+（分布式锁、历史消息缓存、幂等排重、宽限期控制）
- **Qdrant**: 向量数据库（知识库语义检索与增量同步）
- 数据库（预留用，可选，默认关闭）: SQLite3 或 MySQL 8.0+

---

## 🚀 快速启动

> 最低配置：2 核 4GB

### 方式一：Docker Compose（推荐）

根目录已预置容器化编排环境，准备配置文件后即可一键拉起：

```bash
docker compose up -d
```

#### 初次启动闭环步骤

1. **注册账号**：浏览器访问 `http://<宿主机IP>:3000` 创建首个管理员账号。
2. **体验 `AI 客服知识库`**
    - 点击左下角头像 -> **个人资料设置** -> 复制最底部的 **访问令牌**。
    - 填入 `docker-compose.yaml` 中 `agent` 服务的 `CHATWOOT_AGENT_API_TOKEN` 环境变量。
    - 同时需要在 `docker-compose.yaml` 的 `agent` 服务中填写 LLM 大模型配置：`LLM_SUMMARY_URL`、`LLM_SUMMARY_MODEL`、`LLM_SUMMARY_AUTH`(如需分诊/Agent 使用不同模型，再补充 `LLM_TRIAGE_*`、`LLM_AGENT_*`) , 向量模型配置 `LLM_EMBEDDING_URL` `LLM_EMBEDDING_MODEL` `LLM_EMBEDDING_AUTH`环境变量。
    - 访问 `http://<宿主机IP>:8080/admin/keyword?token=xR45QPThJ3vi2k` 即可体验 `AI 客服知识库`（支持 AI 自动扩写相似问法，并与 Chatwoot `设置 - 预设回复` 联动）。
3. **体验 `Chatwoot 客户端`**
    - 浏览器访问 `http://<宿主机IP>:3000`。
    - 点击菜单 **设置 - 机器人** -> **添加机器人**，设置 **Webhook 网址** 为回调地址 `http://172.1.1.10/api/v1/chat/YRvrQOMxLTe3nE`，复制生成的 Token 填入 `CHATWOOT_BOT_API_TOKEN`。
    - 点击菜单 **设置 - 收件箱** -> 添加类型为 **网站** 的收件箱，提取 `websiteToken` 填入 `CHATWOOT_WEBSITE_TOKEN`；`CHATWOOT_FRONTEND_URL` 填 `http://<宿主机IP>:3000`。
    - 编辑新建的收件箱，在 **机器人配置** 中绑定刚创建的机器人并保存；在 **配置** 中开启 `Require identity validation for all conversations`，复制 `Identity Validation` 密钥填入 `CHATWOOT_HMAC_SECRET`。
    - 执行 `docker compose up -d` 重启生效。
    - 访问 `http://<宿主机IP>:8080` 即可打开右下角聊天浮窗测试语义问答与 `转人工` 接管流程。
4. **体验 `Chatwoot` 客服后台**
    - 浏览器访问 `http://<宿主机IP>:3000`，进入 **设置 → 集成 → 仪表板应用** 添加应用，URL 填入 `http://<宿主机IP>:8080/admin/dashboard?token=e1bGcftxPcLCWW`。
    - 进入会话详情右侧即可查看集成面板（若未挂载业务 MCP 服务会提示 `MCP服务不可用`）。
5. **（可选）角色精细化与扩展能力**：可在 `config.yaml` 或环境变量中为 `summary`（摘要/扩写，小模型）、`triage`（分诊/改写，小模型）、`agent`（复杂决策，大模型）分别指定最合适模型，并配置 `mcp_servers`、`telegram` 等扩展能力（详见 `config.example.yaml`）。

### 方式二：本地源码编译

```bash
# 1. 准备配置文件
cp config.example.yaml config.yaml

# 2. 编译并运行
go build -o agent main.go
./agent -c config.yaml
```

---

## 🔗 平台集成与常用接口

### 1. Webhook 事件订阅

登录 Chatwoot 管理后台 -> **设置** -> **自动化/集成** -> **Webhooks**，新增端点：

- **Webhook URL**：`https://agent.yourdomain.com/api/v1/chat/<your_webhook_token>`
- **收件箱关联**：进入 **设置 → 收件箱 → 对应收件箱设置 → 机器人配置**，选中该机器人接管对话。
- **事件订阅**：
    - `message_created`（核心：接收新消息）
    - `webwidget_triggered`（会话激活：拉起浮窗并自动推送商品/订单卡片）
    - `conversation_resolved`（会话结束：终止关联异步任务）

### 2. 客服仪表板应用（Dashboard App）

可在客服接待界面右侧嵌入用户与订单上下文面板：

- **App URL**：`https://agent.yourdomain.com/admin/dashboard?token=your_dashboard_token`

### 3. 知识库管理与 Chatwoot 预设回复联动

系统提供了可视化的知识库管理后台（`static/keyword.html`），可访问以下地址进行维护：

- **知识库后台**：`https://agent.yourdomain.com/admin/keyword?token=your_admin_keyword_token`

#### 联动与匹配规则：

- **双向联动**：在页面上保存或更新知识条目时，系统会并发调用 Chatwoot API 自动同步创建/更新预设回复（Canned Responses）；
- **三种匹配模式（由短码前缀决定）**：
    - **普通短码**（如 `发货时效`）：精确匹配（EXACT）。用户输入完全一致时瞬时命中 Redis 返回，不耗费 Token。
    - **`ai@` 前缀**（如 `ai@如何申请退款`）：语义匹配（AI_SEMANTIC）。后台自动提取标准问题并向量化推入 Qdrant，仅走向量检索。
    - **`ai+@` 前缀**（如 `ai+@人工服务`）：混合模式（HYBRID）。同时注册至 Redis 精确匹配和 Qdrant 语义检索库。

---

## 🗺️ 发展规划 (Roadmap)

- [x] **接入原生 AI 编排框架**：全面基于 `CloudWeGo/eino` 重构对话工作流（`compose.Graph`）、分诊/扩写链（`StructuredRunner`）、ReAct 循环与上下文治理（`ADK` 中间件）、两阶段自适应 MultiQuery RAG 管线及 `callbacks` 可观测性切面。
- [ ] **引入语义级知识冲突检测**：在知识条目入库前增加基于向量的跨条目相似度校验与拦截机制，避免语义重叠的冲突规则引发检索歧义。
- [ ] **构建闲时知识盲区挖掘**：依托定时任务与轻量模型能力，在业务低峰期对未命中缓存或转人工的长尾对话进行聚类归纳，生成高频新问答草稿供人工审核入库。
- [ ] **向完全无状态集群演进**：引入 Redis Pub/Sub 机制实现多副本间的精确词库快照同步与跨实例在途任务取消广播，支持无状态弹性水平扩容。
