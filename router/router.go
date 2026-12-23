package router

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strings"
	"time"

	"github.com/twbworld/agent/controller"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/middleware"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/enum"

	"github.com/gin-gonic/gin"
)

func Start(ginServer *gin.Engine, obsProviders ...llm.ObservabilityProvider) {
	// 限制form内存(默认32MiB)
	ginServer.MaxMultipartMemory = 32 << 20

	ginServer.Use(middleware.CorsHandle(), middleware.OptionsMethod) //全局中间件

	ginServer.StaticFile("/favicon.ico", global.Config().StaticDir+"/favicon.ico")
	ginServer.StaticFile("/robots.txt", global.Config().StaticDir+"/robots.txt")
	ginServer.LoadHTMLGlob(global.Config().StaticDir + "/*.html")
	ginServer.Use(middleware.ValidatorStatic).StaticFS("/static", http.Dir(global.Config().StaticDir))

	// 错误处理路由
	errorRoutes := []string{"404.html", "40x.html", "50x.html"}
	for _, route := range errorRoutes {
		ginServer.GET(route, func(ctx *gin.Context) {
			ctx.HTML(http.StatusOK, "404.html", gin.H{"status": route[:3]})
		})
		ginServer.POST(route, func(ctx *gin.Context) {
			common.FailNotFound(ctx)
		})
	}

	// 首页
	ginServer.GET("/", func(ctx *gin.Context) {
		ctx.HTML(http.StatusOK, "index.html", gin.H{
			"FrontendUrl":  global.Config().Chatwoot.FrontendUrl,
			"WebsiteToken": global.Config().Chatwoot.WebsiteToken,
		})
	})

	ginServer.NoRoute(func(ctx *gin.Context) {
		if strings.Contains(ctx.Request.Header.Get("Accept"), "text/html") {
			ctx.HTML(http.StatusNotFound, "404.html", gin.H{"status": "404"})
		} else {
			common.FailNotFound(ctx)
		}
	})

	v1 := ginServer.Group("api/v1")
	{
		// 接收 Telegram 机器人的交互回调
		v1.POST("/tg/:token", middleware.ValidatorTGBot, controller.Admin.BotApi.Webhook)
		// 接收 Chatwoot 事件
		v1.POST("/chat/:token", middleware.ValidatorChatwoot, controller.User.ChatApi.HandleWebhook)
		// 动态生成 Chatwoot HMAC 签名 (用于前端身份验证防篡改)
		// ⚠️生产环境中，此接口必须实现: 从实际商城JWT提取出identifier(用户唯一id)进行签名,不能从不受信任的请求参数中取
		v1.GET("/chat/hash", controller.User.ChatApi.GenerateHash)
		// 接收MCP通知, 刷新外部 MCP 服务声明的工具列表
		v1.POST("/mcp/reload", middleware.ValidatorDashboard, controller.User.BaseApi.Reload)

		adminRoutes := v1.Group("/admin")
		{
			// 知识库管理
			keywordRoutes := adminRoutes.Group("/keywords").Use(middleware.ValidatorKeyword)
			{
				// 获取知识库条目列表（按答案聚合归类）
				keywordRoutes.GET("", controller.Admin.KeywordApi.ListItems)
				// 新增或更新知识条目（同步写入 Chatwoot、Redis 缓存与 Qdrant 向量库）
				keywordRoutes.POST("", controller.Admin.KeywordApi.UpsertItem)
				// 删除知识条目及其在 Chatwoot、Redis 与向量库中的全部关联数据
				keywordRoutes.DELETE("/:id", controller.Admin.KeywordApi.DeleteItem)
				// AI 智能扩写：基于内容或种子词自动推荐相关问题
				keywordRoutes.POST("/generate-questions", controller.Admin.KeywordApi.GenerateQuestions)
				// 强制触发全量知识库重同步与过期向量数据清理
				keywordRoutes.POST("/force-sync", controller.Admin.KeywordApi.ForceSync)
			}
			// 图片上传接口：上传至对象存储，返回图片外链
			adminRoutes.POST("/upload/image", middleware.ValidatorKeyword, controller.Admin.UploadApi.UploadImage)
			// Chatwoot客服对话仪表板的聚合查询接口：查询用户、商品、订单等信息
			adminRoutes.POST("/dashboard/details", middleware.ValidatorDashboard, controller.Admin.DashboardApi.GetDashboardDetails)

			// Eino 可观测性指标快照查询（复用知识库管理后台 Token 鉴权）
			if len(obsProviders) > 0 && obsProviders[0] != nil {
				obs := obsProviders[0]
				// encoding/json/v2 无默认 time.Duration 序列化规则且不支持 format tag，显式注入可读时长编码器
				durationMarshaler := json.MarshalToFunc(func(enc *jsontext.Encoder, d time.Duration) error {
					return enc.WriteToken(jsontext.String(d.String()))
				})
				adminRoutes.GET("/observability/stats", middleware.ValidatorKeyword, func(ctx *gin.Context) {
					payload, err := json.Marshal(struct {
						Code enum.ResCode           `json:"code"`
						Msg  enum.Msg               `json:"msg"`
						Data llm.ObservabilityStats `json:"data"`
					}{
						Code: enum.SuccessCode,
						Msg:  enum.DefaultSuccessMsg,
						Data: obs.Stats(),
					}, json.WithMarshalers(durationMarshaler))
					if err != nil {
						global.Log.Errorf("序列化可观测性指标失败: %v", err)
						ctx.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
							"code": enum.ErrorCode,
							"msg":  enum.DefaultFailMsg,
						})
						return
					}
					ctx.Data(http.StatusOK, "application/json; charset=utf-8", payload)
				})
			}
		}
	}

	// 知识库管理后台前端页面（带页面 Token 鉴权）
	ginServer.GET("/admin/keyword", middleware.ValidatorKeyword, func(ctx *gin.Context) {
		ctx.HTML(http.StatusOK, "keyword.html", nil)
	})

	// Chatwoot客服对话仪表板的 HTML 页面（查询用户、商品、订单等信息）
	// 在chatwoot下"集成方式-仪表板应用"配置的
	ginServer.GET("/admin/dashboard", middleware.ValidatorDashboard, func(ctx *gin.Context) {
		ctx.HTML(http.StatusOK, "dashboard.html", nil)
	})

}
