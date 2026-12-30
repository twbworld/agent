package config

import "github.com/twbworld/agent/model/enum"

type Teams struct {
	// 售前团队ID (商品咨询)
	PreSalesID int `mapstructure:"pre_sales_id" json:"pre_sales_id" yaml:"pre_sales_id"`
	// 售后团队ID (订单咨询)
	AfterSalesID int `mapstructure:"after_sales_id" json:"after_sales_id" yaml:"after_sales_id"`
	// 默认兜底团队ID
	DefaultID int `mapstructure:"default_id" json:"default_id" yaml:"default_id"`
}

type modelConfig struct {
	// LLM的api地址, "v1"结尾
	Url string `mapstructure:"url" json:"url" yaml:"url"`
	// LLM模型名称
	Model string `mapstructure:"model" json:"model" yaml:"model"`
	// LLM模型秘钥
	Auth string `mapstructure:"auth" json:"auth" yaml:"auth"`
	// 超时时间(秒)
	Timeout int64 `mapstructure:"timeout" json:"timeout" yaml:"timeout"`
}

type Auth struct {
	// 验证从"Chatwoot的客服资料页"来的访问(如获取客户信息,需配置在"Chatwoot-集成方式-仪表板应用")
	DashboardToken string `mapstructure:"dashboard_token" json:"dashboard_token" yaml:"dashboard_token"`
	// "AI客服知识库页"请求的验证
	KeywordToken string `mapstructure:"keyword_token" json:"keyword_token" yaml:"keyword_token"`
}

type Telegram struct {
	// 用户id(userinfobot获取)
	Id int64 `mapstructure:"id" json:"id" yaml:"id"`
	// 聊天室token(BotFather创建)
	Token string `mapstructure:"token" json:"token" yaml:"token"`
}

type Redis struct {
	Addr     string `mapstructure:"addr" json:"addr" yaml:"addr"`
	Password string `mapstructure:"password" json:"password" yaml:"password"`
	DB       int64  `mapstructure:"db" json:"db" yaml:"db"`
	//分布式锁的过期时间(秒)(默认30)(Env: REDIS_LOCK_EXPIRY)
	// 过小会导致任务并发执行，过大会导致进程崩溃后死锁时间长。
	LockExpiry int64 `mapstructure:"lock_expiry" json:"lock_expiry" yaml:"lock_expiry"`
	// 会话历史记录的过期时间(秒)(默认3600)(Env: REDIS_CONVERSATION_HISTORY_TTL)
	// 控制LLM长期记忆占用的内存，过大可能导致Redis OOM。
	ConversationHistoryTTL *int64 `mapstructure:"conversation_history_ttl" json:"conversation_history_ttl" yaml:"conversation_history_ttl"`
	// 获取会话历史记录锁的过期时间(秒)(默认10)(Env: REDIS_HISTORY_LOCK_EXPIRY)
	// 防止历史记录查询缓存击穿，保护下游接口并发，建议保持在短时间内。
	HistoryLockExpiry int64 `mapstructure:"history_lock_expiry" json:"history_lock_expiry" yaml:"history_lock_expiry"`
}

type Database struct {
	//数据库类型(sqlite3|mysql); 小应用sqlite3, 大应用mysql
	Type enum.DBType `mapstructure:"type" json:"type" yaml:"type"`
	//sqlite文件路径
	SqlitePath string `mapstructure:"sqlite_path" json:"sqlite_path" yaml:"sqlite_path"`
	// mysql地址
	MysqlHost string `mapstructure:"mysql_host" json:"mysql_host" yaml:"mysql_host"`
	// mysql端口
	MysqlPort string `mapstructure:"mysql_port" json:"mysql_port" yaml:"mysql_port"`
	// mysql数据库名
	MysqlDBname string `mapstructure:"mysql_dbname" json:"mysql_dbname" yaml:"mysql_dbname"`
	// mysql用户名
	MysqlUsername string `mapstructure:"mysql_username" json:"mysql_username" yaml:"mysql_username"`
	// mysql密码
	MysqlPassword string `mapstructure:"mysql_password" json:"mysql_password" yaml:"mysql_password"`
}

type VectorDB struct {
	// 向量数据库类型 (默认 qdrant，可扩展 milvus/redis/es)
	Type enum.VectorDBType `mapstructure:"type" json:"type" yaml:"type"`
	// 服务地址
	Url string `mapstructure:"url" json:"url" yaml:"url"`
	// 认证Token
	Auth string `mapstructure:"auth" json:"auth" yaml:"auth"`
}

type LLMs struct {
	Summary LLM `mapstructure:"summary" json:"summary" yaml:"summary"`
	Triage  LLM `mapstructure:"triage" json:"triage" yaml:"triage"`
	Agent   LLM `mapstructure:"agent" json:"agent" yaml:"agent"`
}

type LLM struct {
	modelConfig `mapstructure:",squash"`
	// LLM的温度,不设置则由LLM服务决定, qwen3默认0.6
	Temperature *float32 `mapstructure:"temperature" json:"temperature,omitempty" yaml:"temperature,omitempty"`
}

type LLMEmbedding struct {
	modelConfig `mapstructure:",squash"`
	// 向量维度 (可选；指定后用于建库维度及支持动态维度的模型如 text-embedding-3，留空则自动探测)
	Dimensions *int `mapstructure:"dimensions" json:"dimensions,omitempty" yaml:"dimensions,omitempty"`
	// (秒)后台批量处理场景的超时时间
	BatchTimeout int64 `mapstructure:"batch_timeout" json:"batch_timeout" yaml:"batch_timeout"`
}

type MCP struct {
	// // MCP服务Streamable地址
	Url string `mapstructure:"url" json:"url" yaml:"url"`
	// MCP服务的认证Token
	Auth string `mapstructure:"auth" json:"auth" yaml:"auth"`
}

type Ai struct {
	// 提示词长度限制(默认1000)(Env: AI_MAX_PROMPT_LENGTH)
	// 防止恶意长文本导致Token耗尽，超长内容直接转接人工。
	MaxPromptLength *int64 `mapstructure:"max_prompt_length" json:"max_prompt_length" yaml:"max_prompt_length"`
	// 向量搜索返回的条数
	VectorSearchTopK int64 `mapstructure:"vector_search_top_k" json:"vector_search_top_k" yaml:"vector_search_top_k"`
	// 向量搜索结果的最低相似度阈值(0-1), 高于此阈值才直接回复（跳过大模型）
	VectorSimilarityThreshold float32 `mapstructure:"vector_similarity_threshold" json:"vector_similarity_threshold" yaml:"vector_similarity_threshold"`
	// 向量搜索结果的最低相似度阈值(0-1), 高于此阈值才作为LLM的参考
	VectorSearchMinSimilarity float32 `mapstructure:"vector_search_min_similarity" json:"vector_search_min_similarity" yaml:"vector_search_min_similarity"`
	// 触发多查询改写的一阶段相似度下限(0-1, 默认0.45)，低于此值视为无关或工具查询直接跳过扩写
	VectorRewriteMinSimilarity float32 `mapstructure:"vector_rewrite_min_similarity" json:"vector_rewrite_min_similarity" yaml:"vector_rewrite_min_similarity"`
	// 是否启用多查询改写以增强语义检索召回率(默认true，依赖轻量LLM角色)
	VectorMultiQueryEnabled *bool `mapstructure:"vector_multi_query_enabled" json:"vector_multi_query_enabled" yaml:"vector_multi_query_enabled"`
	// 多查询改写最大子查询数(含原始query，默认3)
	VectorMultiQueryMaxQueries *int `mapstructure:"vector_multi_query_max_queries" json:"vector_multi_query_max_queries" yaml:"vector_multi_query_max_queries"`
	// 多查询改写阶段独立超时时间(秒)(默认3，超时平滑降级为原始query检索)
	VectorRewriteTimeout *int64 `mapstructure:"vector_rewrite_timeout" json:"vector_rewrite_timeout" yaml:"vector_rewrite_timeout"`
	// 为分诊台提供向量搜索结果作为上下文时，取最相关的前N个问题(预设回复)
	TriageContextQuestions *uint `mapstructure:"triage_context_questions" json:"triage_context_questions" yaml:"triage_context_questions"`
	// 分诊台获取的最大历史消息数量(轮数)(默认2)(Env: AI_TRIAGE_MAX_HISTORY_ROUNDS)
	TriageMaxHistoryRounds *uint `mapstructure:"triage_max_history_rounds" json:"triage_max_history_rounds" yaml:"triage_max_history_rounds"`
	// AI 自动转人工后，AI 重新尝试接管前的宽限期（秒）
	TransferGracePeriod *int64 `mapstructure:"transfer_grace_period" json:"transfer_grace_period" yaml:"transfer_grace_period"`
	// 人工模式宽限期(秒); 当一个会话被人工客服处理后，在该宽限期内，AI不会主动介入。宽限期过后，AI会重新接管会话。
	HumanModeGracePeriod *int64 `mapstructure:"human_mode_grace_period" json:"human_mode_grace_period" yaml:"human_mode_grace_period"`
	// 发送的商品/订单等上下文卡片的去重有效期(秒)(0不启用,默认21600)(Env: AI_ITEM_CARD_TTL)
	ItemCardTTL *int64 `mapstructure:"item_card_ttl" json:"item_card_ttl" yaml:"item_card_ttl"`
	// AI处理(包括精确匹配、向量检索和LLM处理)的总超时时间(秒)(默认60)(Env: AI_ASYNC_JOB_TIMEOUT)
	AsyncJobTimeout int64 `mapstructure:"async_job_timeout" json:"async_job_timeout" yaml:"async_job_timeout"`
	// 传递给大型LLM的最大历史消息数量(轮数)(默认5)(Env: AI_CHAT_MAX_HISTORY_ROUNDS)
	ChatMaxHistoryRounds *uint `mapstructure:"chat_max_history_rounds" json:"chat_max_history_rounds" yaml:"chat_max_history_rounds"`
	// ReAct 最大思考循环次数(默认5)(Env: AI_MAX_REACT_ROUNDS)
	MaxReActRounds *uint `mapstructure:"max_react_rounds" json:"max_react_rounds" yaml:"max_react_rounds"`
	// 知识库定时同步的最小间隔(秒);避免任务短时间内重复执行(默认300)(Env: AI_KEYWORD_SYNC_INTERVAL)
	KeywordSyncInterval *uint `mapstructure:"keyword_sync_interval" json:"keyword_sync_interval" yaml:"keyword_sync_interval"`
	// 修改知识库后，触发自动重载的防抖延迟时间(秒)(Env: AI_KEYWORD_RELOAD_DEBOUNCE)
	KeywordReloadDebounce *uint `mapstructure:"keyword_reload_debounce" json:"keyword_reload_debounce" yaml:"keyword_reload_debounce"`
	// 跨条目语义冲突的最低相似度(0-1，默认0.92；0表示关闭校验)
	KeywordConflictThreshold *float32 `mapstructure:"keyword_conflict_threshold" json:"keyword_conflict_threshold" yaml:"keyword_conflict_threshold"`
	// 向量服务不可用时是否放行(默认true；false 表示校验不可用即阻止入库)
	KeywordConflictFailOpen *bool `mapstructure:"keyword_conflict_fail_open" json:"keyword_conflict_fail_open" yaml:"keyword_conflict_fail_open"`
	// 历史消息最大保留时间(秒), 超过此时间的消息将被过滤(默认86400)(Env: AI_HISTORY_MAX_AGE)
	HistoryMaxAge *int64 `mapstructure:"history_max_age" json:"history_max_age" yaml:"history_max_age"`
	// 转人工提示消息的冷却时间(秒), 避免频繁发送转人工提示(默认300)(Env: AI_TRANSFER_MSG_COOLDOWN)
	TransferMsgCooldown int64 `mapstructure:"transfer_msg_cooldown" json:"transfer_msg_cooldown" yaml:"transfer_msg_cooldown"`
	// 用于触发转人工的关键词列表
	TransferKeywords []string `mapstructure:"transfer_keywords" json:"transfer_keywords" yaml:"transfer_keywords"`
	// 是否启用对话历史自动摘要压缩(默认true)
	SummarizationEnabled *bool `mapstructure:"summarization_enabled" json:"summarization_enabled" yaml:"summarization_enabled"`
	// 触发对话历史摘要压缩的 Token 阈值(默认16000)
	SummarizationTriggerTokens *int `mapstructure:"summarization_trigger_tokens" json:"summarization_trigger_tokens" yaml:"summarization_trigger_tokens"`
	// 触发对话历史摘要压缩的消息条数阈值(默认20)
	SummarizationTriggerMessages *int `mapstructure:"summarization_trigger_messages" json:"summarization_trigger_messages" yaml:"summarization_trigger_messages"`
	// 工具单次返回触发截断卸载的字符阈值(默认4096, <=0 表示跳过单次截断)
	ReductionMaxToolResultLength *int `mapstructure:"reduction_max_tool_result_length" json:"reduction_max_tool_result_length" yaml:"reduction_max_tool_result_length"`
	// 触发历史工具调用与结果清理的总 Token 阈值(默认12000, <=0 表示跳过历史清理)
	ReductionClearTokens *int `mapstructure:"reduction_clear_tokens" json:"reduction_clear_tokens" yaml:"reduction_clear_tokens"`
}

type Chatwoot struct {
	// Agent请求Chatwoot后端API的地址
	Url string `mapstructure:"url" json:"url" yaml:"url"`
	// 用户端浏览器请求Chatwoot的地址 (用于正常对话)
	FrontendUrl string `mapstructure:"frontend_url" json:"frontend_url" yaml:"frontend_url"`
	// 店铺ID(Chatwoot登录后从url中获取)
	AccountId int64 `mapstructure:"account_id" json:"account_id" yaml:"account_id"`
	// 客服资料页获取的 (如API拉取预设回复数据等, 被url使用)
	AgentApiToken string `mapstructure:"agent_api_token" json:"agent_api_token" yaml:"agent_api_token"`
	// 新建机器人后获取的 (用于机器人回复消息等, 被chatwoot.url使用)
	BotApiToken string `mapstructure:"bot_api_token" json:"bot_api_token" yaml:"bot_api_token"`
	// 新建网站收件箱后获取的 (用于用户端浏览器挂载聊天室SDK插件, 被frontend_url使用)
	WebsiteToken string `mapstructure:"website_token" json:"website_token" yaml:"website_token"`
	// 验证从"Chatwoot"来的webhook请求(如用户的聊天信息,需配置在"Chatwoot-设置-机器人-Webhook网址")
	WebhookToken string `mapstructure:"webhook_token" json:"webhook_token" yaml:"webhook_token"`
	// 新建网站收件箱后从"配置"下获取的(用于前端数据防篡改,被domain和frontend_url所用)
	HmacSecret string `mapstructure:"hmac_secret" json:"hmac_secret" yaml:"hmac_secret"`
	// 客服团队ID配置(Chatwoot:设置-团队)
	Teams Teams `mapstructure:"teams" json:"teams" yaml:"teams"`
}

type Storage struct {
	// Storage Endpoint, 无需协议头
	Endpoint string `mapstructure:"endpoint" json:"endpoint" yaml:"endpoint"`
	// Storage Access Key ID
	AccessKeyId string `mapstructure:"access_key_id" json:"access_key_id" yaml:"access_key_id"`
	// Storage Access Key Secret
	AccessKeySecret string `mapstructure:"access_key_secret" json:"access_key_secret" yaml:"access_key_secret"`
	// Storage Bucket 名称
	Bucket string `mapstructure:"bucket" json:"bucket" yaml:"bucket"`
	// 文件在Bucket中的存储基础路径 (需要以 / 结尾)
	StoragePath string `mapstructure:"storage_path" json:"storage_path" yaml:"storage_path"`
	// 用于访问的 CDN 域名 (可选, 为空则使用原始Storage域名), 需要包含协议头
	CdnDomain string `mapstructure:"cdn_domain" json:"cdn_domain" yaml:"cdn_domain"`
}
