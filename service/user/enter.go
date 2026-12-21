package user

import (
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/chatwoot"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/internal/mcp"
	"github.com/twbworld/agent/service/common"
)

type ServiceGroup struct {
	LLMService     LLMService
	VectorService  VectorService
	HistoryService HistoryService
	ChatService    ChatService
}

func NewServiceGroup(async common.AsyncService, alert common.AlertService) ServiceGroup {
	vectorSvc := NewVectorService(alert)
	historySvc := NewHistoryService()
	toolMgr := NewToolManager(ToolManagerConfig{
		Alert:            alert,
		ChatwootProvider: func() chatwoot.Service { return global.ChatwootService },
		MCPProvider:      func() mcp.Service { return global.MCPService },
		Log:              global.Log,
	})
	llmSvc := NewLLMService(alert, llm.NewPromptManager(global.Log), toolMgr)
	return ServiceGroup{
		LLMService:     llmSvc,
		VectorService:  vectorSvc,
		HistoryService: historySvc,
		ChatService:    NewChatService(async, alert, vectorSvc, historySvc, llmSvc),
	}
}
