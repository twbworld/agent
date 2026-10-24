package admin

import (
	"github.com/gin-gonic/gin"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/service"
)

type UploadApi struct{}

// UploadApi 处理管理面板的图片上传
func (u *UploadApi) UploadImage(c *gin.Context) {
	file, err := c.FormFile("file")
	if err != nil {
		common.Fail(c, "获取文件失败: "+err.Error())
		return
	}

	url, err := service.Admin.UploadService.UploadImage(file)
	if err != nil {
		common.Fail(c, "上传失败: "+err.Error())
		return
	}

	common.Success(c, gin.H{"url": url})
}
