package admin

import (
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/internal/notify"
	"github.com/twbworld/agent/service/common"
	"github.com/twbworld/agent/task"
)

type ServiceGroup struct {
	KeywordService   KeywordService
	UploadService    UploadService
	DashboardService DashboardService
	BotService       BotService
}

func NewServiceGroup(taskManager *task.Manager, async common.AsyncService, notifier notify.Service) ServiceGroup {
	prompts := llm.NewPromptManager(global.Log)
	return ServiceGroup{
		KeywordService:   NewKeywordService(taskManager, async, prompts),
		UploadService:    NewUploadService(),
		DashboardService: NewDashboardService(),
		BotService:       NewBotService(async, notifier),
	}
}
