package router

import (
	"net/http"
	"strings"

	"github.com/twbworld/agent/controller"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/middleware"
	"github.com/twbworld/agent/model/common"

	"github.com/gin-gonic/gin"
)

func Start(ginServer *gin.Engine) {
	// 限制form内存(默认32MiB)
	ginServer.MaxMultipartMemory = 32 << 20

	ginServer.Use(middleware.CorsHandle(), middleware.OptionsMethod) //全局中间件

	ginServer.StaticFile("/favicon.ico", global.Config().StaticDir+"/favicon.ico")
	ginServer.StaticFile("/robots.txt", global.Config().StaticDir+"/robots.txt")
	ginServer.LoadHTMLGlob(global.Config().StaticDir + "/*.html")
	ginServer.StaticFS("/static", http.Dir(global.Config().StaticDir))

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

	ginServer.GET("/", func(ctx *gin.Context) {
		ctx.HTML(http.StatusOK, "index.html", nil)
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
		v1.POST("/chat", controller.User.ChatApi.HandleWebhook)
		v1.POST("/mcp/reload", controller.User.BaseApi.Reload)
		v1.POST("/tg/:token", middleware.ValidatorTGBot, controller.Admin.BotApi.Webhook)

		// 知识库管理页面的 API 路由
		adminRoutes := v1.Group("/admin")
		// 为所有 admin 接口添加鉴权中间件
		adminRoutes.Use(middleware.ValidatorAdminApi)
		{
			keywordRoutes := adminRoutes.Group("/keywords")
			{
				keywordRoutes.GET("", controller.Admin.KeywordApi.ListItems)
				keywordRoutes.POST("", controller.Admin.KeywordApi.UpsertItem)
				keywordRoutes.DELETE("/:id", controller.Admin.KeywordApi.DeleteItem)
				keywordRoutes.POST("/generate-questions", controller.Admin.KeywordApi.GenerateQuestions)
				keywordRoutes.POST("/force-sync", controller.Admin.KeywordApi.ForceSync)
			}
			adminRoutes.POST("/upload/image", controller.Admin.UploadApi.UploadImage)

			adminRoutes.POST("/dashboard/details", controller.Admin.DashboardApi.GetDashboardDetails)
		}
	}

	// 知识库管理 HTML 页面路由, 增加页面鉴权
	ginServer.GET("/keyword", middleware.ValidatorPage, func(ctx *gin.Context) {
		ctx.HTML(http.StatusOK, "keyword.html", nil)
	})

	// Chatwoot仪表板应用 HTML 页面路由; 在chatwoot下"集成方式-仪表板应用"配置的, 用于在客服会话界面展示的页面, 增加页面鉴权
	ginServer.GET("/admin/dashboard", middleware.ValidatorPage, func(ctx *gin.Context) {
		ctx.HTML(http.StatusOK, "dashboard.html", nil)
	})

}
