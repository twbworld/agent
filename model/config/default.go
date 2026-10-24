package config

import "encoding/json/v2"

type Config struct {
	Debug            bool           `mapstructure:"debug" json:"debug" yaml:"debug"`
	ProjectName      string         `mapstructure:"project_name" json:"project_name" yaml:"project_name"`
	GinAddr          string         `mapstructure:"gin_addr" json:"gin_addr" yaml:"gin_addr"`
	Domain           string         `mapstructure:"domain" json:"domain" yaml:"domain"`
	StaticDir        string         `mapstructure:"static_dir" json:"static_dir" yaml:"static_dir"`
	LogDir           string         `mapstructure:"log_dir" json:"log_dir" yaml:"log_dir"`
	LogRetentionDays uint           `mapstructure:"log_retention_days" json:"log_retention_days" yaml:"log_retention_days"`
	Tz               string         `mapstructure:"tz" json:"tz" yaml:"tz"`
	Cors             []string       `mapstructure:"cors" json:"cors" yaml:"cors"`
	Auth             Auth           `mapstructure:"auth" json:"auth" yaml:"auth"`
	Telegram         Telegram       `mapstructure:"telegram" json:"telegram" yaml:"telegram"`
	Redis            Redis          `mapstructure:"redis" json:"redis" yaml:"redis"`
	Database         Database       `mapstructure:"database" json:"database" yaml:"database"`
	VectorDB         VectorDB       `mapstructure:"vector_db" json:"vector_db" yaml:"vector_db"`
	LLM              []LLM          `mapstructure:"llm" json:"llm" yaml:"llm"`
	LLMEmbedding     LLMEmbedding   `mapstructure:"llm_embedding" json:"llm_embedding" yaml:"llm_embedding"`
	MCPServers       map[string]MCP `mapstructure:"mcp_servers" json:"mcp_servers" yaml:"mcp_servers"`
	Ai               Ai             `mapstructure:"ai" json:"ai" yaml:"ai"`
	Chatwoot         Chatwoot       `mapstructure:"chatwoot" json:"chatwoot" yaml:"chatwoot"`
	Storage              Storage            `mapstructure:"storage" json:"storage" yaml:"storage"`
}

// DeepCopy 使用JSON序列化和反序列化实现Config对象的深度拷贝
func (c *Config) DeepCopy() *Config {
	newConfig := new(Config)
	data, _ := json.Marshal(c)
	_ = json.Unmarshal(data, newConfig)
	return newConfig
}
