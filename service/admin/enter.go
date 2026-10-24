package admin

import (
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
	return ServiceGroup{
		KeywordService:   NewKeywordService(taskManager, async),
		UploadService:    NewUploadService(),
		DashboardService: NewDashboardService(),
		BotService:       NewBotService(async, notifier),
	}
}
