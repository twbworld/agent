package admin

import (
	"context"
	"errors"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/service"
)

type KeywordApi struct{}

func (k *KeywordApi) ListItems(c *gin.Context) {
	items, err := service.Admin.KeywordService.ListItems(c.Request.Context())
	if err != nil {
		common.Fail(c, err.Error())
		return
	}
	common.Success(c, items)
}

func (k *KeywordApi) UpsertItem(c *gin.Context) {
	var req common.UpsertKnowledgeItemRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		common.Fail(c, err.Error())
		return
	}

	if err := service.Admin.KeywordService.UpsertItem(c.Request.Context(), &req); err != nil {
		var conflictErr *common.KnowledgeConflictError
		if errors.As(err, &conflictErr) {
			common.FailConflict(c, err.Error(), conflictErr.Conflicts)
			return
		}
		common.Fail(c, err.Error())
		return
	}
	common.SuccessEmpty(c)
}

func (k *KeywordApi) DeleteItem(c *gin.Context) {
	itemID := c.Param("id")
	if itemID == "" {
		common.Fail(c, "ID 不能为空")
		return
	}

	if err := service.Admin.KeywordService.DeleteItem(c.Request.Context(), itemID); err != nil {
		common.Fail(c, err.Error())
		return
	}
	common.SuccessEmpty(c)
}

func (k *KeywordApi) GenerateQuestions(c *gin.Context) {
	var req common.GenerateQuestionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		common.Fail(c, err.Error())
		return
	}

	resp, err := service.Admin.KeywordService.GenerateQuestions(c.Request.Context(), &req)
	if err != nil {
		common.Fail(c, err.Error())
		return
	}
	common.Success(c, resp)
}

func (k *KeywordApi) ForceSync(c *gin.Context) {
	service.Common.AsyncService.GoSafe(func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if err := service.Admin.KeywordService.ForceSync(bgCtx); err != nil {
			global.Log.Errorf("手动触发同步任务失败: %v", err)
		}
	})
	common.Success(c, "同步任务已在后台触发")
}
