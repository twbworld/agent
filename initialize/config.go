package initialize

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"
	"github.com/spf13/viper"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/model/config"
	"github.com/twbworld/agent/service"
	"github.com/twbworld/agent/task"
	"github.com/twbworld/agent/utils"
	"golang.org/x/sync/errgroup"
)

var (
	Conf    string
	Act     string
	DataDir string
)

func init() {
	flag.StringVar(&Conf, "c", "", "choose config file.")
	flag.StringVar(&Act, "a", "", `行为,默认为空,即启动服务; "clear": 清除过期数据;`)
	flag.StringVar(&DataDir, "d", "", "单一数据挂载点目录 (如 /data), 统一接管配置、数据库和日志路径")
}

// New 创建一个新的初始化器，并加载配置文件
func New(taskManager *task.Manager) *Initializer {
	if gin.Mode() != gin.TestMode {
		//避免 单元测试(go test)自动加参数, 导致flag报错
		flag.Parse() //解析cli命令参数
	}

	configPath := cmp.Or(Conf, filepath.Join(DataDir, "config.yaml"))
	// 将示例配置同步至挂载点以供用户修改(容器化部署)
	if DataDir != "" && !utils.FileExist(configPath) && utils.FileExist("config.example.yaml") {
		if err := utils.CopyFile("config.example.yaml", configPath); err != nil {
			fmt.Printf("自动复制示例配置到 %s 失败: %v\n", configPath, err)
		}
	}

	i := &Initializer{taskManager: taskManager}

	v := viper.New()
	v.SetConfigFile(configPath)
	v.SetConfigType("yaml")
	if err := v.ReadInConfig(); err != nil {
		panic("读取配置失败[u9ij]: " + configPath + err.Error())
	}

	// 初始化载入并绑定到原子指针
	initConfig := new(config.Config)
	if err := v.Unmarshal(initConfig); err != nil {
		panic("出错[dhfal]: " + err.Error())
	}
	handleConfig(initConfig)
	global.InitConfig(initConfig)

	// --- 为热重载引入Debounce(防抖)机制 ---
	debouncer := utils.NewDebouncer()
	const debounceDuration = 500 * time.Millisecond // 增加防抖时间，确保文件写入完成

	v.WatchConfig()
	v.OnConfigChange(func(e fsnotify.Event) {
		debouncer.Do(debounceDuration, func() {
			fmt.Println("配置文件变化[djiads]: ", e.Name)

			oldConfig := global.Config() // 无锁获取配置的快照

			// 反序列化到临时对象，避免直接污染全局变量
			tmpConfig := new(config.Config)
			if err := v.Unmarshal(tmpConfig); err != nil {
				fmt.Println("热加载配置文件反序列化失败:", err)
				return
			}

			handleConfig(tmpConfig)

			// 安全原子替换全局配置 (完全无锁操作)
			global.InitConfig(tmpConfig)

			// 热重载
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			// 尝试执行热重载，若引发必要服务瘫痪则触发安全回滚
			if err := i.HandleConfigChange(ctx, oldConfig, tmpConfig); err != nil {
				global.Log.Errorf("配置热重载失败，触发安全回滚: %v", err)

				// 回滚全局配置指针
				global.InitConfig(oldConfig)

				// 使用旧配置重新执行一次重载，恢复被破坏的连接
				_ = i.HandleConfigChange(context.Background(), tmpConfig, oldConfig)
				global.Log.Info("配置已成功回滚至上一可用版本")
			} else {
				global.Log.Info("配置热重载并应用成功")
			}
		})
	})

	return i
}

// HandleConfigChange 配置热重载
func (i *Initializer) HandleConfigChange(ctx context.Context, oldConfig, newConfig *config.Config) error {
	i.reloadLock.Lock()
	defer i.reloadLock.Unlock()

	var restartNeeded []string
	if !reflect.DeepEqual(oldConfig.Database, newConfig.Database) {
		restartNeeded = append(restartNeeded, "database")
	}
	if oldConfig.GinAddr != newConfig.GinAddr {
		restartNeeded = append(restartNeeded, "gin_addr")
	}
	if oldConfig.LogDir != newConfig.LogDir {
		restartNeeded = append(restartNeeded, "log_dir")
	}
	if oldConfig.StaticDir != newConfig.StaticDir {
		restartNeeded = append(restartNeeded, "static_dir")
	}
	if !reflect.DeepEqual(oldConfig.Cors, newConfig.Cors) {
		restartNeeded = append(restartNeeded, "cors")
	}
	if oldConfig.Domain != newConfig.Domain {
		restartNeeded = append(restartNeeded, "domain")
	}
	if !reflect.DeepEqual(oldConfig.Telegram, newConfig.Telegram) {
		restartNeeded = append(restartNeeded, "telegram")
	}
	if oldConfig.ProjectName != newConfig.ProjectName {
		restartNeeded = append(restartNeeded, "project_name")
	}

	eg, egCtx := errgroup.WithContext(ctx)

	if oldConfig.Debug != newConfig.Debug {
		if newConfig.Debug {
			global.Log.SetLevel(logrus.DebugLevel)
		} else {
			global.Log.SetLevel(logrus.InfoLevel)
		}
	}

	if oldConfig.Tz != newConfig.Tz {
		eg.Go(func() error {
			if err := i.InitTz(); err != nil {
				return fmt.Errorf("时区重载失败: %w", err)
			}
			return nil
		})
	}

	// === 1. 必要服务 (失败将引发 errgroup 中断并返回 error 触发整体回滚) ===

	if !reflect.DeepEqual(oldConfig.Redis, newConfig.Redis) {
		eg.Go(func() error {
			_ = i.redisClose()
			if err := i.initRedis(egCtx); err != nil {
				return fmt.Errorf("Redis热重载失败: %w", err)
			}
			return nil
		})
	}

	if !reflect.DeepEqual(oldConfig.Chatwoot, newConfig.Chatwoot) {
		eg.Go(func() error {
			if err := i.initChatwoot(egCtx); err != nil {
				return fmt.Errorf("Chatwoot热重载失败: %w", err)
			}
			return nil
		})
	}

	if !reflect.DeepEqual(oldConfig.LLM, newConfig.LLM) {
		eg.Go(func() error {
			if err := i.initLLM(egCtx); err != nil {
				return fmt.Errorf("LLM热重载失败: %w", err)
			}
			return nil
		})
	}

	// === 2. 非必要附加服务 (失败仅记录 Warn 并在全局置空，强制返回 nil 以允许服务降级) ===

	if !reflect.DeepEqual(oldConfig.LLMEmbedding, newConfig.LLMEmbedding) {
		eg.Go(func() error {
			if err := i.initLLMEmbedding(egCtx); err != nil {
				global.Log.Warnf("向量模型热重载失败，服务已降级: %v", err)
			}
			return nil
		})
	}

	if !reflect.DeepEqual(oldConfig.VectorDB, newConfig.VectorDB) {
		eg.Go(func() error {
			_ = i.vectorDBClose()
			if err := i.initVectorDB(egCtx); err != nil {
				global.Log.Warnf("向量数据库热重载失败，服务已降级: %v", err)
			}
			return nil
		})
	}

	if !reflect.DeepEqual(oldConfig.Ai, newConfig.Ai) {
		eg.Go(func() error {
			if service.User.ActionService != nil {
				service.User.ActionService.UpdateTransferKeywords(newConfig.Ai.TransferKeywords)
			}
			return nil
		})
	}

	if !reflect.DeepEqual(oldConfig.MCPServers, newConfig.MCPServers) {
		eg.Go(func() error {
			if global.MCPService == nil {
				if err := i.initMCP(egCtx); err != nil {
					global.Log.Warnf("MCP初始化失败，服务已降级: %v", err)
				}
				return nil
			}
			oldMap, newMap := oldConfig.MCPServers, newConfig.MCPServers
			for name, oldCfg := range oldMap {
				if newCfg, ok := newMap[name]; !ok {
					_ = global.MCPService.RemoveClient(name)
				} else if !reflect.DeepEqual(oldCfg, newCfg) {
					_ = global.MCPService.AddOrUpdateClient(egCtx, name, newCfg)
				}
			}
			for name, newCfg := range newMap {
				if _, ok := oldMap[name]; !ok {
					_ = global.MCPService.AddOrUpdateClient(egCtx, name, newCfg)
				}
			}
			return nil
		})
	}

	if !reflect.DeepEqual(oldConfig.Storage, newConfig.Storage) {
		eg.Go(func() error {
			_ = i.storageClose()
			if err := i.initStorage(egCtx); err != nil {
				global.Log.Warnf("OSS热重载失败，服务已降级: %v", err)
			}
			return nil
		})
	}

	if err := eg.Wait(); err != nil {
		return err
	}

	if len(restartNeeded) > 0 {
		global.Log.Warnf("检测到存在需要 重启服务 才能生效的配置变更: [%s]", strings.Join(restartNeeded, ", "))
	}

	return nil
}

// handleConfig 处理和设置配置的默认值
func handleConfig(c *config.Config) {
	c.ProjectName = cmp.Or(c.ProjectName, "mall-Agent")
	c.GinAddr = cmp.Or(c.GinAddr, ":80")
	c.StaticDir = strings.TrimRight(cmp.Or(c.StaticDir, "static"), "/")
	c.LogDir = cmp.Or(strings.TrimRight(c.LogDir, "/"), "logs")
	c.Tz = cmp.Or(c.Tz, "Asia/Shanghai")
	c.Database.Type = cmp.Or(c.Database.Type, "sqlite")

	defaultLogDir, defaultSqlite := filepath.Join(DataDir, "logs"), filepath.Join(cmp.Or(DataDir, "data"), "agent.db")
	c.LogDir = cmp.Or(strings.TrimRight(c.LogDir, "/"), defaultLogDir)
	c.Database.SqlitePath = cmp.Or(c.Database.SqlitePath, defaultSqlite)

	if c.LogRetentionDays == 0 {
		c.LogRetentionDays = 7
	}
	if len(c.Cors) == 0 {
		c.Cors = []string{"*"}
	}
	if c.Redis.LockExpiry == 0 {
		c.Redis.LockExpiry = 30
	}
	if c.Redis.ConversationHistoryTTL == 0 {
		c.Redis.ConversationHistoryTTL = 3600
	}
	if c.Redis.HistoryLockExpiry == 0 {
		c.Redis.HistoryLockExpiry = 10
	}
	c.Chatwoot.Url = cmp.Or(c.Chatwoot.Url, "http://127.0.0.1:3000")
	if c.Chatwoot.AccountId == 0 {
		c.Chatwoot.AccountId = 1
	}
	for i := range c.LLM {
		if c.LLM[i].Timeout == 0 {
			c.LLM[i].Timeout = 60
		}
	}
	if c.LLMEmbedding.Timeout == 0 {
		c.LLMEmbedding.Timeout = 5
	}
	if c.LLMEmbedding.BatchTimeout == 0 {
		c.LLMEmbedding.BatchTimeout = 60
	}
	c.VectorDB.CollectionName = cmp.Or(c.VectorDB.CollectionName, "chatwoot_keywords")
	if c.Ai.MaxPromptLength == 0 {
		c.Ai.MaxPromptLength = 1000
	}
	if c.Ai.MaxShortCodeLength == 0 {
		c.Ai.MaxShortCodeLength = 255
	}
	c.Ai.SemanticPrefix = cmp.Or(c.Ai.SemanticPrefix, "ai@")
	c.Ai.HybridPrefix = cmp.Or(c.Ai.HybridPrefix, "ai+@")

	if len(c.Ai.TransferKeywords) == 0 {
		c.Ai.TransferKeywords = []string{"人工", "转人工", "人工客服"}
	}
	if c.Ai.VectorSimilarityThreshold == 0 {
		c.Ai.VectorSimilarityThreshold = 0.9
	}
	if c.Ai.VectorSearchMinSimilarity == 0 {
		c.Ai.VectorSearchMinSimilarity = 0.75
	}
	if c.Ai.AgentTemperature == 0 {
		c.Ai.AgentTemperature = 0.5
	}
	if c.Ai.TriageTemperature == 0 {
		c.Ai.TriageTemperature = 0.2
	}
	if c.Ai.TriageContextQuestions == 0 {
		c.Ai.TriageContextQuestions = 2
	}
	if c.Ai.TriageMaxHistoryRounds == 0 {
		c.Ai.TriageMaxHistoryRounds = 2
	}
	if c.Ai.TriageTimeout == 0 {
		c.Ai.TriageTimeout = 15
	}
	if c.Ai.TransferGracePeriod == 0 {
		c.Ai.TransferGracePeriod = 5
	}
	if c.Ai.HumanModeGracePeriod == 0 {
		c.Ai.HumanModeGracePeriod = 900
	}
	if c.Ai.ItemCardTTL == 0 {
		c.Ai.ItemCardTTL = 21600
	}
	if c.Ai.AsyncJobTimeout == 0 {
		c.Ai.AsyncJobTimeout = 60
	}
	if c.Ai.ChatMaxHistoryRounds == 0 {
		c.Ai.ChatMaxHistoryRounds = 5
	}
	if c.Ai.MaxReActRounds == 0 {
		c.Ai.MaxReActRounds = 5
	}
	if c.Ai.MaxAssistantPerRound == 0 {
		c.Ai.MaxAssistantPerRound = 5
	}
	if c.Ai.KeywordSyncInterval == 0 {
		c.Ai.KeywordSyncInterval = 300
	}
	if c.Ai.KeywordReloadDebounce == 0 {
		c.Ai.KeywordReloadDebounce = 600
	}
	if c.Ai.HistoryMaxAge == 0 {
		c.Ai.HistoryMaxAge = 86400
	}
	if c.Ai.TransferMsgCooldown == 0 {
		c.Ai.TransferMsgCooldown = 300
	}
	if c.Chatwoot.Teams.PreSalesID == 0 {
		c.Chatwoot.Teams.PreSalesID = 0
	}
	if c.Chatwoot.Teams.AfterSalesID == 0 {
		c.Chatwoot.Teams.AfterSalesID = 0
	}
	if c.Chatwoot.Teams.DefaultID == 0 {
		c.Chatwoot.Teams.DefaultID = 0
	}
	c.Storage.StoragePath = cmp.Or(c.Storage.StoragePath, "agent/")
}
