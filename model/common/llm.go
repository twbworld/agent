package common

import (
	"context"
	"sync"

	"github.com/sashabaranov/go-openai"
	"github.com/twbworld/agent/model/enum"
)

// CannedResponsesMap 知识库本地缓存并发安全Map
type CannedResponsesMap struct {
	sync.RWMutex
	Data map[string]string
}

// TaskInfo 封装异步任务的控制信息
type TaskInfo struct {
	Cancel    context.CancelFunc
	MessageID uint
}

// ActiveTasksMap 用于存储正在进行的异步任务并发安全Map
type ActiveTasksMap struct {
	sync.RWMutex
	Data map[uint]TaskInfo
}

type ReloadRequest struct {
	Name string `json:"name"`
}

// LLMMessage 定义了发送给LLM的聊天消息格式以及存入 Redis 的历史记录格式
type LLMMessage struct {
	Role       string            `json:"role"`                   // 消息角色，例如 "user", "assistant", "system", "tool"
	Content    string            `json:"content"`                // 消息内容
	ToolCalls  []openai.ToolCall `json:"tool_calls,omitempty"`   // Assistant角色时，原生的工具调用列表
	ToolCallID string            `json:"tool_call_id,omitempty"` // Tool角色时，对应的调用ID
	Name       string            `json:"name,omitempty"`         // 对应的函数名称（Tool 角色使用）
}

// TriageResult 结构体定义了分诊台LLM返回的JSON格式
type TriageResult struct {
	Intent  string `json:"intent"`
	Emotion string `json:"emotion"`
	Urgency string `json:"urgency"`
	// 匹配到的参考问题编号 (0表示无匹配)
	AnswerID int `json:"answer_id"`
}

// LLMComplexResponse 定义了大型LLM复杂生成的最终结构化输出格式
type LLMComplexResponse struct {
	TransferToHuman bool                 `json:"transfer_to_human"`         // 是否需要转人工
	TransferReason  enum.TransferToHuman `json:"transfer_reason,omitempty"` // 具体的转人工原因枚举
	Reply           string               `json:"reply"`                     // 给用户的最终回复文本
}

// --- 下列为 Function Calling 专用的参数结构 ---

// ToolArgsTransfer 对应转人工工具参数
type ToolArgsTransfer struct {
	Reason string `json:"reason"`
}

// ToolArgsPrivateNote 添加私密备注工具参数
type ToolArgsPrivateNote struct {
	Note string `json:"note"`
}

// ToolArgsQuery 对应 Dashboard (MCP) 业务的通用查询参数
type ToolArgsQuery struct {
	GoodsID  string `json:"goods_id,omitempty"`
	OrderID  string `json:"order_id,omitempty"`
	UserID   string `json:"user_id,omitempty"`
	PageNo   int    `json:"page_no,omitempty"`
	PageSize int    `json:"page_size,omitempty"`
}
