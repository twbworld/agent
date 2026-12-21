package user

import (
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/llm"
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
	llmSvc := NewLLMService(alert, llm.NewPromptManager(global.Log))
	return ServiceGroup{
		LLMService:     llmSvc,
		VectorService:  vectorSvc,
		HistoryService: historySvc,
		ChatService:    NewChatService(async, alert, vectorSvc, historySvc, llmSvc),
	}
}
