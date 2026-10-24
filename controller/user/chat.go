package user

import (
	"github.com/gin-gonic/gin"
	"github.com/twbworld/agent/internal/channel"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/service"
)

type ChatApi struct{}

// HandleWebhook 渠道统一 Webhook 入口
func (c *ChatApi) HandleWebhook(ctx *gin.Context) {
	// 使用 Chatwoot 适配器解析请求（后续可通过 Header/Query 扩展多渠道适配路由）
	adapter := channel.DefaultChatwootAdapter

	event, err := adapter.ParseRequest(ctx)
	if err != nil {
		common.Fail(ctx, err.Error())
		return
	}
	if event == nil {
		common.SuccessEmpty(ctx)
		return
	}

	// 交由业务层核心调度分发
	service.User.ChatService.Dispatch(ctx.Request.Context(), adapter, event)
	common.SuccessEmpty(ctx)
}
