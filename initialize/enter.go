package initialize

import (
	"context"
	"fmt"
	"io"
	"sync"

	"github.com/robfig/cron/v3"
	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/task"
	"golang.org/x/sync/errgroup"
)

// Initializer 统一管理项目的所有初始化工作
type Initializer struct {
	cron           *cron.Cron
	logFileClosers []io.Closer
	reloadLock     sync.Mutex // 用于热重载的锁
	taskManager    *task.Manager
}

func (i *Initializer) Action(ctx context.Context, action string, taskManager *task.Manager) error {
	global.Log.Infof("开始执行后台任务: %s", action)

	switch action {
	case "keyword":
		return taskManager.KeywordReloader(ctx)
	case "mcp":
		//测试mcp可用
		return taskManager.MCPCapabilitiesReloader(ctx)
	default:
		return fmt.Errorf("未知的任务参数: '%s', 可选值: keyword, mcp", action)
	}
}

// Run 并发执行所有核心服务的初始化
func (i *Initializer) Run(ctx context.Context) error {
	eg, egCtx := errgroup.WithContext(ctx)

	// 关键任务, 失败会终止程序
	eg.Go(func() error {
		return i.initRedis(egCtx)
	})
	eg.Go(func() error {
		return i.initChatwoot(egCtx)
	})

	// 非关键任务, 不影响启动, 仅做服务降级和记录日志
	eg.Go(func() error {
		if err := i.initNotify(egCtx); err != nil {
			global.Log.Warnf("通知服务初始化失败: %v", err)
		}
		return nil
	})
	eg.Go(func() error {
		if err := i.initDB(egCtx); err != nil {
			global.Log.Warnf("数据库服务初始化失败: %v", err)
		}
		return nil
	})
	eg.Go(func() error {
		if err := i.initVectorDB(egCtx); err != nil {
			global.Log.Warnf("向量数据库服务初始化失败，语义搜索将不可用: %v", err)
		}
		return nil
	})
	eg.Go(func() error {
		if err := i.initLLM(egCtx); err != nil {
			global.Log.Warnf("LLM服务初始化失败: %v", err)
		}
		return nil
	})
	eg.Go(func() error {
		if err := i.initLLMEmbedding(egCtx); err != nil {
			global.Log.Warnf("向量化模型服务初始化失败: %v", err)
		}
		return nil
	})
	eg.Go(func() error {
		if err := i.initMCP(egCtx); err != nil {
			global.Log.Warnf("MCP服务初始化失败，动态能力将受限: %v", err)
		}
		return nil
	})
	eg.Go(func() error {
		if err := i.initStorage(egCtx); err != nil {
			global.Log.Warnf("存储服务初始化失败，上传功能将不可用: %v", err)
		}
		return nil
	})

	if err := eg.Wait(); err != nil {
		return err
	}

	return eg.Wait()
}

// Close 优雅地关闭和释放所有资源
func (i *Initializer) Close() {
	if global.Notifier != nil {
		_ = i.notifyClose()
	}
	if global.MCPService != nil {
		_ = i.mcpClose()
	}
	if global.StorageService != nil {
		_ = i.storageClose()
	}
	if global.VectorDB != nil {
		_ = i.vectorDBClose()
	}
	if global.RedisClient != nil {
		_ = i.redisClose()
	}
	if dao.DB != nil {
		_ = i.dbClose()
	}
	i.timerStop()
	_ = i.logClose()
}

// logClose 关闭或刷新日志组件
func (i *Initializer) logClose() error {
	var lastErr error
	for _, closer := range i.logFileClosers {
		if err := closer.Close(); err != nil {
			// 记录最后一个错误, 但继续尝试关闭其他文件
			lastErr = err
		}
	}
	return lastErr
}
