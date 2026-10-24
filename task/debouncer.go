package task

import (
	"context"
	"time"

	"github.com/twbworld/agent/global"
)

// DebounceKeywordReload 为 KeywordReloader 提供防抖调用功能。
// 每次调用都会重置定时器。
func (m *Manager) DebounceKeywordReload(delay time.Duration) {
	m.keywordReloadDebouncer.Do(delay, func() {
		global.Log.Info("触发经防抖处理的关键词重同步任务...")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if err := m.KeywordReloader(ctx); err != nil {
			global.Log.Errorf("执行经防抖处理的关键词重同步任务失败: %v", err)
		}
	})
	global.Log.Infof("关键词重同步任务已调度在 %v 后执行", delay)
}
