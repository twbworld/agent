package middleware

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/model/common"
)

// telegram鉴权
func ValidatorTGBot(ctx *gin.Context) {
	token := ctx.Param("token")
	// Debug 模式下允许任意非空测试 Token
	if (global.Config().Debug && token != "") || (global.Config().Telegram.Token != "" && global.Config().Telegram.Token == token) {
		//业务前执行
		ctx.Next()
		//业务后执行
		return
	}

	common.FailAuth(ctx, "认证失败: 无效的令牌")
	ctx.Abort()
}

// ValidatorAdminApi 简单的令牌鉴权中间件(API通用)
func ValidatorAdminApi(c *gin.Context) {
	if !validate(c) {
		common.FailAuth(c, "认证失败: 无效的令牌")
		c.Abort()
		return
	}
	c.Next()
}

// ValidatorPage 页面鉴权中间件(HTML专用)
func ValidatorPage(c *gin.Context) {
	if !validate(c) {
		c.HTML(http.StatusUnauthorized, "40x.html", gin.H{"status": "401"})
		c.Abort()
		return
	}
	c.Next()
}

// validate 统一验证逻辑
func validate(c *gin.Context) bool {
	token := c.GetHeader("Authorization")
	if token == "" {
		token = c.Query("token")
	}

	token = strings.TrimPrefix(token, "Bearer ")
	token = strings.TrimSpace(token)

	if token == "" {
		return false
	}

	// 验证 Chatwoot Dashboard Token
	if global.Config().Auth.Dashboard != "" && token == global.Config().Auth.Dashboard {
		return true
	}

	// 验证 Mall Admin Token
	if global.Config().Auth.Keyword != "" && token == global.Config().Auth.Keyword {
		return true
	}

	return false
}
