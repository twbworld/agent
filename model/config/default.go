package config

type Config struct {
	// debug模式
	Debug bool `mapstructure:"debug" json:"debug" yaml:"debug"`
	// 本项目名称
	ProjectName string `mapstructure:"project_name" json:"project_name" yaml:"project_name"`
	// gin监听的地址
	GinAddr string `mapstructure:"gin_addr" json:"gin_addr" yaml:"gin_addr"`
	// 访问项目的域名,端口默认80(如webhook所用)
	Domain string `mapstructure:"domain" json:"domain" yaml:"domain"`
	// 放置静态文件的目录(默认static)(Env: STATIC_DIR)
	StaticDir string `mapstructure:"static_dir" json:"static_dir" yaml:"static_dir"`
	// 日志存储目录
	LogDir string `mapstructure:"log_dir" json:"log_dir" yaml:"log_dir"`
	// 日志保留天数 (默认7, 0表示不清理)
	LogRetentionDays *uint `mapstructure:"log_retention_days" json:"log_retention_days" yaml:"log_retention_days"`
	// 时区
	Tz string `mapstructure:"tz" json:"tz" yaml:"tz"`
	// 允许跨域的域名
	Cors []string `mapstructure:"cors" json:"cors" yaml:"cors"`
	// 认证配置
	Auth Auth `mapstructure:"auth" json:"auth" yaml:"auth"`
	// Telegram聊天室配置
	Telegram Telegram `mapstructure:"telegram" json:"telegram" yaml:"telegram"`
	// Redis配置
	Redis Redis `mapstructure:"redis" json:"redis" yaml:"redis"`
	// 数据库配置
	Database Database `mapstructure:"database" json:"database" yaml:"database"`
	// 向量数据库配置
	VectorDB VectorDB `mapstructure:"vector_db" json:"vector_db" yaml:"vector_db"`
	// LLM配置, 按照不同角色划分为 summary(摘要生成)、triage(分诊)、agent(大模型代理)
	LLM LLMs `mapstructure:"llm" json:"llm" yaml:"llm"`
	// 配置向量化模型;中途更换模型可能因dim不同而报错
	LLMEmbedding LLMEmbedding `mapstructure:"llm_embedding" json:"llm_embedding" yaml:"llm_embedding"`
	// 外部MCP业务服务挂载
	MCPServers map[string]MCP `mapstructure:"mcp_servers" json:"mcp_servers" yaml:"mcp_servers"`
	// AI客服相关配置
	Ai       Ai       `mapstructure:"ai" json:"ai" yaml:"ai"`
	Chatwoot Chatwoot `mapstructure:"chatwoot" json:"chatwoot" yaml:"chatwoot"`
	// 对象存储配置 (以阿里云为例)
	Storage Storage `mapstructure:"storage" json:"storage" yaml:"storage"`
}
