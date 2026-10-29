package common

import (
	"context"
	"runtime/debug"
	"time"

	"github.com/twbworld/agent/global"
)

type AsyncService interface {
	GoSafe(func())
}

type asyncService struct {
	alert AlertService
}

func NewAsyncService(alert AlertService) AsyncService {
	return &asyncService{
		alert: alert,
	}
}

// GoSafe 安全地开启异步协程，内置 panic 恢复与全局日志记录
func (a *asyncService) GoSafe(fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				global.Log.Errorf("异步协程执行发生崩溃[panic]: %v\n堆栈信息:\n%s", r, debug.Stack())
				a.alert.SendAlert(context.Background(), "panic_crash", "🔥 严重故障: 异步协程发生 Panic 崩溃，请立即排查日志！", 1*time.Minute)
			}
		}()
		fn()
	}()
}
