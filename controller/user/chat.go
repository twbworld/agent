package user

import (
	"github.com/gin-gonic/gin"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/channel"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/service"
	"github.com/twbworld/agent/utils"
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

// GenerateHash 生成 Chatwoot 身份验证的 HMAC 签名
func (c *ChatApi) GenerateHash(ctx *gin.Context) {
	// ⚠️生产环境中, 必须从实际商城JWT提取出identifier(用户唯一id)进行签名,不能从不受信任的请求参数中取
	userId := ctx.Query("identifier")
	if userId == "" {
		common.Fail(ctx, "identifier 不能为空")
		return
	}

	hmacToken := global.Config().Chatwoot.HmacSecret
	if hmacToken == "" {
		common.Fail(ctx, "暂不可用")
		return
	}

	hash := utils.HmacSHA256(hmacToken, userId)
	common.Success(ctx, hash)
}
