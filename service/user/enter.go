package user

import "github.com/twbworld/agent/service/common"

type ServiceGroup struct {
	ActionService  ActionService
	LLMService     LLMService
	VectorService  VectorService
	HistoryService HistoryService
	Validator      Validator
	ChatService    ChatService
}

func NewServiceGroup(async common.AsyncService) ServiceGroup {
	actionSvc := NewActionService()
	vectorSvc := NewVectorService()
	historySvc := NewHistoryService()
	llmSvc := NewLLMService()
	validatorSvc := new(validator)

	return ServiceGroup{
		ActionService:  actionSvc,
		LLMService:     llmSvc,
		VectorService:  vectorSvc,
		HistoryService: historySvc,
		Validator:      validatorSvc,
		ChatService:    NewChatService(async, actionSvc, vectorSvc, historySvc, llmSvc),
	}
}
