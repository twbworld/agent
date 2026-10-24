package initialize

import (
	"context"

	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/task"
)

// loadData 加载业务所需数据
func (i *Initializer) loadData(ctx context.Context, taskManager *task.Manager) {
	if err := taskManager.LoadKeywords(ctx); err != nil {
		global.Log.Errorln("启动时加载Keywords失败, 快捷回复功能将不可用:", err)
	}

}
