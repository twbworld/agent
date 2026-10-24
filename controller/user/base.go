package user

import (
	"context"
	"fmt"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/service"
	"github.com/twbworld/agent/task"
)

type BaseApi struct{}

// MCP能力刷新webhook
func (m *BaseApi) Reload(ctx *gin.Context) {
	var data common.ReloadRequest
	if ctx.ShouldBindJSON(&data) != nil {
		common.Fail(ctx, `参数错误`)
		return
	}

	if data.Name == "" {
		common.Fail(ctx, "非法请求")
		return
	}

	service.Common.AsyncService.GoSafe(func() {
		taskManager := task.NewManager()
		reloadCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := taskManager.MCPCapabilitiesReloader(reloadCtx, data.Name); err != nil {
			global.Log.Warnf("通过API触发MCP能力刷新任务执行时发生错误: %v", err)
		}
	})

	common.Success(ctx, fmt.Sprintf("MCP服务 '%s' 的能力刷新任务已启动", data.Name))
}
