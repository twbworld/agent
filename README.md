# Mall Agent

[![Go Version](https://img.shields.io/badge/Go-1.27+-00ADD8?style=flat&logo=go)](https://golang.org)
[![License](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![MCP Spec](https://img.shields.io/badge/MCP-2026--07--28-purple)](https://modelcontextprotocol.io/specification/2026-07-28)

**Mall Agent** 借助 [Chatwoot](https://www.chatwoot.com/) 打造的高性能、无状态智能客服中间件。

采用 **“规则优先、分诊导流、大模型保底”** 的渐进式路由架构，原生支持 **MCP2.0 无状态 Streamable HTTP** 规范，深度融合企业级人机协同（Human-in-the-loop）工作流，在显著降低大模型 Token 成本的同时保证毫秒级响应。

---

## ⚡ 核心处理流程

消息进入后执行多级过滤与漏斗路由，避免无意义的 LLM 调用：

```text
[用户入站消息 (Webhook: /api/v1/chat/:webhook_token)]
  │
  ├── 1. 时效与幂等拦截 (丢弃 >300s 堆积消息；Redis SetNX 拦截重复推流)
  ├── 2. 人工介入拦截 (人工宽限期生效中则 AI 静默；富文本/超长文本自动转人工)
  │
  ├── 3. 关键词/预设回复 (Redis & 内存 Hash O(1) 匹配 -> 瞬时直接回复)
  │
  ├── 4. 向量知识库检索 (Qdrant 语义检索)
  │     └─ 相似度 >= 阈值 (默认 0.85) ──> 直接回复并沉淀上下文
  │
  ├── 5. 分诊台研判 (Small LLM + 结构化输出)
  │     ├─ 闲聊/非业务咨询 ──> 礼貌拒答
  │     ├─ 愤怒/焦虑情绪或明确要求 ──> 触发 TransferToHuman
  │     └─ 意图识别归类 ──> 进入深度推理
  │
  └── 6. ReAct 决策循环 (Large LLM + MCP 2.0)
        ├─ MCP 动态工具调用 (安全注入 user_id，防水平越权数据归属校验)
        ├─ 本地协同工具 (add_private_note 客服内部便签、transfer_to_human 转人工)
        └─ 生成最终自然回复并原子追加会话上下文历史 (Redis)
```

---

## ✨ 核心特性

- **分级低成本路由**：通过 `精确匹配 -> 向量近邻 -> 小模型分诊 -> 大模型 ReAct` 漏斗，大幅压降 Token 开销。
- **MCP 2026-07-28 无状态传输**：遵循 MCP 2026-07-28 规范的无状态核心，使用 `StreamableClientTransport` 执行按需 RPC（连接-调用-关闭），彻底免除常驻长连接与服务端 SSE 状态维护负担。
- **人机无缝协作 (Human-in-the-loop)**：
    - **动态宽限期 (Grace Period)**：客服发言后自动进入静默宽限期，超时无人工回复且用户再提问时平滑切回 AI 接管。
    - **单会话单任务管控**：新消息自动中断同会话正在推理中的旧异步任务，并同步更新客户端输入状态指示（Typing indicator）。
- **企业级稳定性**：全链路内置分布式锁（防击穿 Double-Check、卡片防重发、知识库同步互斥）、带随机抖动（Jitter）的 TTL 策略以及 Context 全局级联超时中断。

---

## 🛠️ 依赖组件

- **Go**: 1.27+
- **Chatwoot**: **v4.19.0+**
- **Redis**: 6.0+（用于分布式锁、历史消息缓存、宽限期控制）
- **Qdrant**: 向量数据库（用于知识库向量检索）
- 数据库（非必须，预留用）: SQLite3（默认）或 MySQL 8.0+

---

## 🚀 快速启动

> 最低配置:2核4GB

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
    - 同时需要在 `docker-compose.yaml` 的 `agent` 服务中填写 LLM 大模型配置：`LLM_SUMMARY_URL`、`LLM_SUMMARY_MODEL`、`LLM_SUMMARY_AUTH`(如需分诊/Agent 使用不同模型，再补充 `LLM_TRIAGE_*`、`LLM_AGENT_*`) , 向量模型配置 `LLM_EMBEDDING_URL` `LLM_EMBEDDING_MODEL` `LLM_EMBEDDING_AUTH`环境变量。。
    - 访问 `http://<宿主机IP>:8080/admin/keyword?token=xR45QPThJ3vi2k` 即可体验 `AI 客服知识库` 页。
    - 可观察与 `Chatwoot` 下 `设置-预设回复` 页联动。
3. **体验 `Chatwoot 客户端`**
    - 浏览器访问 `http://<宿主机IP>:3000`
    - 点击菜单 **设置-机器人** -> **添加机器人** 并设置 **Webhook 网址** 为项目回调地址 `http://172.1.1.10/api/v1/chat/YRvrQOMxLTe3nE`, 复制得到Token。
    - 填入 `docker-compose.yaml` 中 `agent` 服务的 `CHATWOOT_BOT_API_TOKEN` 环境变量。
    - 点击菜单 **设置-收件箱** -> 添加类型为 **网站** 的 **收件箱** 并从最终的HTML中提取 `websiteToken`, 复制。
    - 填入 `docker-compose.yaml` 中 `agent` 服务的 `CHATWOOT_WEBSITE_TOKEN` 环境变量; `CHATWOOT_FRONTEND_URL` 填 `http://<宿主机IP>:3000`。
    - 回到 **收件箱** 页, 编辑刚刚新建的`收件箱`, 点击`机器人配置`, 选择刚才创建的 **机器人**, 更新(保存)。
    - 点击`机器人配置`旁边的`配置`, 打开 `Require identity validation for all conversations` 开关, 并找到 `Identity Validation` 密钥, 复制。
    - 填入 `docker-compose.yaml` 中 `agent` 服务的 `CHATWOOT_HMAC_SECRET` 环境变量。
    - 执行 `docker compose up -d` 。
    - 访问 `http://<宿主机IP>:8080` 即可体验 `Chatwoot 客户端` 页, (右下角浮窗) 测试发送在 `AI 客服知识库` 页配置的相关语义, Agent 会自动回复你设置的内容。
    - 测试关键词 `转人工` 等相关语义内容, Agent即可放弃接管。
4. **体验 `Chatwoot` 客服后台**
    - 浏览器访问 `http://<宿主机IP>:3000`
    - 点击 **设置 → 集成 → 仪表板应用** -> **配置 / 添加新的仪表板应用** -> 在 URL 字段填入 `http://<宿主机IP>:8080/admin/dashboard?token=e1bGcftxPcLCWW`，保存。
    - 在 `会话` 菜单下找到并进入上一节测试的对话。对话顶部可找到上一步添加的 `dashboard` 页。
    - 后端Agent需要请求MCP获取商城用户信息, Agent没有配置MCP和二开, 就会显示 `MCP服务不可用` 。
5. （可选）在 `docker-compose.yaml` 中 `agent` 填写 `LLM_TRIAGE_MODEL` `LLM_AGENT_MODEL` 等环境变量以设置合适的大模型, 达到最优效果。 `LLM_SUMMARY_MODEL` 和 `LLM_TRIAGE_MODEL` 为小模型，`LLM_AGENT_MODEL` 为大模型。此外, 配置 `mcp_servers` `storage` `telegram` 等配置可获得完整服务（具体参考config.example.yaml）。

### 方式二：本地源码编译

```bash
# 1. 准备配置文件
cp config.example.yaml config.yaml

# 2. 编译并运行
go build -o agent main.go
./agent -c config.yaml
```

---

## 🔗 Chatwoot 平台集成配置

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

- [ ] 接入原生 AI 编排框架：引入Golang的高性能AI应用框架 `CloudWeGo/eino` 框架重构当前手写的 ReAct 控制循环，提升流式输出与复杂流程编排的可维护性。
- [ ] 引入语义级知识冲突检测：在知识条目入库前增加基于向量的跨条目相似度校验与拦截机制，避免语义重叠的冲突规则引发检索歧义。
- [ ] 构建闲时知识盲区挖掘：依托现有定时任务与小模型能力，在业务低峰期对未命中缓存或转人工的长尾对话进行聚类归纳，生成高频新问答草稿供人工审核入库，实现知识库的持续迭代。
- [ ] 向完全无状态集群演进：当前精确词库快照与在途任务取消句柄仍驻留于单机内存，未来拟引入 Redis Pub/Sub 机制实现跨实例缓存同步与任务中断广播，以支持多副本弹性水平扩容。
