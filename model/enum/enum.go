package enum

type DBType string

const (
	MYSQL  DBType = `mysql`
	SQLITE DBType = `sqlite3`
)

type VectorDBType string

const (
	VectorDBQdrant VectorDBType = `qdrant`
	VectorDBMilvus VectorDBType = `milvus`
	VectorDBRedis  VectorDBType = `redis`
	VectorDBES     VectorDBType = `es`
)

type Msg string

const (
	DefaultSuccessMsg Msg = `ok`
	DefaultFailMsg    Msg = `错误`
)

type ResCode int8

const (
	SuccessCode       ResCode = 0
	ErrorCode         ResCode = 1
	AuthErrorCode     ResCode = 2
	ConflictErrorCode ResCode = 3
)

const (
	VectorCollectionName = "chatwoot_keywords"
	SemanticPrefix       = "ai@"
	HybridPrefix         = "ai+@"
)

type LLMRole string

const (
	LLMRoleSummary LLMRole = "summary"
	LLMRoleTriage  LLMRole = "triage"
	LLMRoleAgent   LLMRole = "agent"
)

// KeywordType 定义了知识库中问题的匹配类型
type KeywordType string

const (
	// KeywordTypeSemantic 仅用于AI语义匹配
	KeywordTypeSemantic KeywordType = "AI_SEMANTIC"
	// KeywordTypeHybrid 用于精确匹配和AI语义匹配
	KeywordTypeHybrid KeywordType = "HYBRID"
	// KeywordTypeExact 仅用于精确匹配
	KeywordTypeExact KeywordType = "EXACT"
)

// TriageIntent 定义了分诊台模型可能识别出的用户意图
type TriageIntent string

const (
	TriageIntentBusiness     TriageIntent = "业务咨询"
	TriageIntentRequestHuman TriageIntent = "转人工"
	TriageIntentOffTopic     TriageIntent = "无关话题"
)

// TriageEmotion 定义了分诊台模型可能识别出的用户情绪
type TriageEmotion string

const (
	TriageEmotionNegative TriageEmotion = "负向激动"
	TriageEmotionNeutral  TriageEmotion = "平稳中性"
	TriageEmotionPositive TriageEmotion = "积极满意"
)

// TriageUrgency 定义了用户请求的紧急程度
type TriageUrgency string

const (
	TriageUrgencyHigh   TriageUrgency = "紧急"
	TriageUrgencyNormal TriageUrgency = "正常"
)

type TriageDesc string

const (
	TriageDescIntent   TriageDesc = "用户意图分类。业务咨询:咨询商品/订单/售后等;转人工:明确要求转人工客服;无关话题:闲聊/与商城无关的内容。"
	TriageDescEmotion  TriageDesc = "用户情绪状态。"
	TriageDescUrgency  TriageDesc = "请求紧急程度。紧急:系统中断/资金安全/资损/投诉等;正常:业务咨询/一般咨询等非紧急内容"
	TriageDescAnswerID TriageDesc = "只有当“用户最新输入”与“可能相关的问题”列表中的某一项意图【完全匹配】时，填写对应的序号；若列表为空、没有完全匹配项、或用户表达其他需求时，必须填写0。"
)

type Prompt string

const (
	PromptQuestionFromContent Prompt = `分析输入的“答案”文本，提炼核心意图，生成3个真实用户最常问的典型问题。
要求：
1. 自然、口语化，符合真实提问习惯。
2. 直击核心意图，便于向量语义检索。`

	PromptQuestionFromKeyword Prompt = `分析输入的“关键词”或“种子问题”文本，提炼核心意图，生成3个真实用户最常问的典型问题。
要求：
1. 自然、口语化，符合真实提问习惯。
2. 直击核心意图，便于向量语义检索。`

	PromptQueryRewrite Prompt = `分析输入的“关键词”或“种子问题”文本，提炼核心意图，去除口语化冗余，生成2个标准化问法。
要求：
1. 忠实原意，严禁臆造商品、订单或政策信息。
2. 语言与输入一致，直击核心意图，便于向量语义检索。`

	PromptTriage Prompt = `你是商城AI客服的智能分诊台。请分析用户最新输入，结合“上下文信息”与“可能相关的问题”（如果有），判断真实意图、情绪及紧急程度。`

	PromptAgent Prompt = `你是面向商城用户的AI客服，只回答业务相关问题。
1. 严禁闲聊或回答无关话题（如编程、政治等），遇此必须礼貌拒绝并引导回业务。
2. 若提供了“参考资料”，请依据资料回答；若资料相关，用自然语气回答；若无关，忽略资料直接回答。
3. 回答需简洁清晰，直接面向用户，**严禁提及“参考资料”等字眼、调用参数等信息**。
4. 语言必须与提问一致，禁止出现解释标签。
5. 若无法回答或不确定，请调用transfer_to_human工具。`
)

type TransferToHuman string

const (
	TransferToHuman1 TransferToHuman = "用户要求[转人工]"
	TransferToHuman2 TransferToHuman = "Agent系统错误导致[转人工]"
	TransferToHuman3 TransferToHuman = "自动[转人工]"
	TransferToHuman4 TransferToHuman = "用户情绪激动[转人工]"
	TransferToHuman5 TransferToHuman = "智能客服无法处理[转人工]"
	TransferToHuman6 TransferToHuman = "高风险业务/金额过大[转人工]"
)

type ReplyMessage string

const (
	//用户要求转人工
	ReplyMsgTransferSuccess ReplyMessage = "已为您转接人工客服，请稍候。（无需重复发送消息）"
	//agent决定转人工
	ReplyMsgTransferError         ReplyMessage = "智能客服暂时无法处理您的问题，已为您转接人工客服。"
	ReplyMsgUnsupportedAttachment ReplyMessage = "抱歉，目前智能客服无法查看附件（图片、视频、文件等），已为您转接人工客服。"
	ReplyMsgPromptTooLong         ReplyMessage = "您的提问内容太长啦，智能客服处理不过来，已为您转接人工客服。"
	ReplyMsgOffTopic              ReplyMessage = "抱歉，作为商城专属客服，我只能回答与我们商城业务（如商品、订单、售后等）相关的问题哦。"
)

type SchemaName string

const (
	SchemaNameTriage           SchemaName = "TriageResult"
	SchemaNameGenerateQuestion SchemaName = "GenerateQuestionResponse"
	SchemaNameRewriteQueries   SchemaName = "RewriteQueriesResponse"
)

// 虚拟调度工具名称
type Tool string

const (
	ToolTransferToHuman Tool = "transfer_to_human"
	ToolAddPrivateNote  Tool = "add_private_note"
)
