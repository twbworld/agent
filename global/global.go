package global

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/twbworld/agent/internal/chatwoot"
	"github.com/twbworld/agent/internal/database"
	"github.com/twbworld/agent/internal/embedding"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/internal/mcp"
	"github.com/twbworld/agent/internal/notify"
	"github.com/twbworld/agent/internal/redis"
	"github.com/twbworld/agent/internal/storage"
	"github.com/twbworld/agent/internal/vector"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/config"
)

// 全局变量
// 业务逻辑禁止修改
var (
	Version   string
	configPtr atomic.Pointer[config.Config] //无锁原子操作
	Log       *logrus.Logger
	Tz        *time.Location

	Notifier         notify.Service = notify.NewNoopClient(nil) // 默认绑定空操作通知实例
	RedisClient      redis.Service
	DBClient         database.Service
	VectorDB         vector.Service
	LLMService       llm.Service
	EmbeddingService embedding.Service
	MCPService       mcp.Service
	ChatwootService  chatwoot.Service
	StorageService   storage.Service

	CannedResponses *common.CannedResponsesMap = &common.CannedResponsesMap{Data: make(map[string]string)}
	ActiveLLMTasks  *common.ActiveTasksMap     = &common.ActiveTasksMap{Data: make(map[uint]common.TaskInfo)}
)

// InitConfig 初始化或安全替换配置
func InitConfig(c *config.Config) {
	configPtr.Store(c)
}

// Config 获取配置的只读快照 (并发安全)
func Config() *config.Config {
	return configPtr.Load()
}

type CannedResponsesMap struct {
	sync.RWMutex
	Data map[string]string
}

// TaskInfo 封装异步任务的控制信息
type TaskInfo struct {
	Cancel    context.CancelFunc
	MessageID uint
}

// ActiveTasksMap 用于存储正在进行的异步任务
type ActiveTasksMap struct {
	sync.RWMutex
	Data map[uint]TaskInfo
}
