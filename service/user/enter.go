package user

type ServiceGroup struct {
	ActionService  ActionService
	LLMService     LLMService
	VectorService  VectorService
	HistoryService HistoryService
	Validator      Validator
}

func NewServiceGroup() ServiceGroup {
	return ServiceGroup{
		ActionService:  NewActionService(),
		LLMService:     NewLLMService(),
		VectorService:  NewVectorService(),
		HistoryService: NewHistoryService(),
		Validator:      new(validator),
	}
}
