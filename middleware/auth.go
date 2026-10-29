package middleware

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/service"
)

// 静态文件鉴权
func ValidatorStatic(c *gin.Context) {
	if strings.HasSuffix(c.Request.URL.Path, ".html") {
		c.HTML(http.StatusUnauthorized, "40x.html", gin.H{"status": "401"})
	}
}

// ValidatorTGBot Telegram Webhook鉴权
func ValidatorTGBot(c *gin.Context) {
	paramAuth(c, "token", global.Config().Telegram.Token)
}

// ValidatorChatwoot Chatwoot Webhook鉴权
func ValidatorChatwoot(c *gin.Context) {
	paramAuth(c, "token", global.Config().Chatwoot.WebhookToken)
}

// ValidatorKeyword Keyword页鉴权
func ValidatorKeyword(c *gin.Context) {
	tokenAuth(c, global.Config().Auth.KeywordToken)
}

// ValidatorDashboard Dashboard页鉴权
func ValidatorDashboard(c *gin.Context) {
	tokenAuth(c, global.Config().Auth.DashboardToken)
}

// paramAuth 统一处理基于 URL Path 参数的鉴权
func paramAuth(c *gin.Context, paramKey, expected string) {
	token := c.Param(paramKey)
	if expected != "" && token == expected {
		c.Next()
		return
	}
	abortUnauthorized(c, true)
}

// tokenAuth 统一处理基于 Query/Header 的令牌鉴权 (自动适配 API 与 HTML 响应)
func tokenAuth(c *gin.Context, expected string) {
	var isApi bool
	token := c.Query("token")
	if token == "" {
		isApi, token = true, c.GetHeader("Authorization")
	}
	token = strings.TrimPrefix(token, "Bearer ")
	token = strings.TrimSpace(token)
	if token == "" || expected == "" || token != expected {
		abortUnauthorized(c, isApi)
		return
	}
	c.Next()
}

// abortUnauthorized 统一中断并返回未授权响应
func abortUnauthorized(c *gin.Context, isApi bool) {
	service.Common.AlertService.SendAlert(c, "auth_fail_"+c.ClientIP(), "⚠️ 越权拦截: IP "+c.ClientIP()+" 尝试非法访问 "+c.Request.URL.Path, 5*time.Minute)
	if isApi {
		common.FailAuth(c, "认证失败: 无效的令牌")
	} else {
		c.HTML(http.StatusUnauthorized, "40x.html", gin.H{"status": "401"})
	}
	c.Abort()
}
