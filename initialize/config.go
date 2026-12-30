package initialize

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"
	"github.com/spf13/viper"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/model/config"
	"github.com/twbworld/agent/model/enum"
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
		flag.Parse()
	}

	configPath := cmp.Or(Conf, filepath.Join(DataDir, "config.yaml"))
	if DataDir != "" && !utils.FileExist(configPath) && utils.FileExist("config.example.yaml") {
		if err := utils.CopyFile("config.example.yaml", configPath); err != nil {
			fmt.Printf("自动复制示例配置到 %s 失败: %v\n", configPath, err)
		}
	}

	i := &Initializer{taskManager: taskManager}

	v := viper.New()
	v.SetConfigFile(configPath)
	v.SetConfigType("yaml")

	// 仅使用环境变量做“逐项覆盖”，不使用 AutomaticEnv，避免污染 map/slice 类型解析
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))

	if err := v.ReadInConfig(); err != nil {
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok && !os.IsNotExist(err) {
			panic("读取配置失败[u9ij]: " + configPath + err.Error())
		}
		fmt.Println("未找到配置文件，将使用环境变量或默认配置启动")
	}

	// 显式绑定关键环境变量，替代 AutomaticEnv
	bindEnvOverrides(v)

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
			if global.Log != nil {
				global.Log.Infof("配置文件变化: %s", e.Name)
			}

			oldConfig := global.Config() // 无锁获取配置的快照

			// 反序列化到临时对象，避免直接污染全局变量
			tmpConfig := new(config.Config)
			if err := v.Unmarshal(tmpConfig); err != nil {
				if global.Log != nil {
					global.Log.Warnf("热加载配置文件反序列化失败: %v", err)
				}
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

	var (
		restartNeeded []string
		reloaded      []string
		reloadedMu    sync.Mutex
	)
	// 辅助函数：并发安全记录成功热重载的模块
	addReloaded := func(name string) {
		reloadedMu.Lock()
		reloaded = append(reloaded, name)
		reloadedMu.Unlock()
	}

	if oldConfig.ProjectName != newConfig.ProjectName {
		restartNeeded = append(restartNeeded, "project_name")
	}
	if oldConfig.GinAddr != newConfig.GinAddr {
		restartNeeded = append(restartNeeded, "gin_addr")
	}
	if oldConfig.Domain != newConfig.Domain {
		restartNeeded = append(restartNeeded, "domain")
	}
	if oldConfig.StaticDir != newConfig.StaticDir {
		restartNeeded = append(restartNeeded, "static_dir")
	}
	if oldConfig.LogDir != newConfig.LogDir {
		restartNeeded = append(restartNeeded, "log_dir")
	}
	if oldConfig.Tz != newConfig.Tz {
		//涉及到cron定时任务,不能热更新
		restartNeeded = append(restartNeeded, "tz")
	}
	if !reflect.DeepEqual(oldConfig.Cors, newConfig.Cors) {
		restartNeeded = append(restartNeeded, "cors")
	}
	if !reflect.DeepEqual(oldConfig.Telegram, newConfig.Telegram) {
		restartNeeded = append(restartNeeded, "telegram")
	}
	if !reflect.DeepEqual(oldConfig.Database, newConfig.Database) {
		restartNeeded = append(restartNeeded, "database")
	}

	if oldConfig.LogRetentionDays != newConfig.LogRetentionDays {
		addReloaded("log_retention_days")
	}
	if !reflect.DeepEqual(oldConfig.Auth, newConfig.Auth) {
		addReloaded("auth")
	}

	if oldConfig.Debug != newConfig.Debug {
		if global.Log != nil {
			if newConfig.Debug {
				global.Log.SetLevel(logrus.DebugLevel)
			} else {
				global.Log.SetLevel(logrus.InfoLevel)
			}
		}
		addReloaded("debug")
	}

	eg, egCtx := errgroup.WithContext(ctx)

	// === 1. 必要服务 (失败将引发 errgroup 中断并返回 error 触发整体回滚) ===

	if !reflect.DeepEqual(oldConfig.Redis, newConfig.Redis) {
		eg.Go(func() error {
			_ = i.redisClose()
			if err := i.initRedis(egCtx); err != nil {
				return fmt.Errorf("Redis热重载失败: %w", err)
			}
			addReloaded("redis")
			return nil
		})
	}

	if !reflect.DeepEqual(oldConfig.Chatwoot, newConfig.Chatwoot) {
		eg.Go(func() error {
			if err := i.initChatwoot(egCtx); err != nil {
				return fmt.Errorf("Chatwoot热重载失败: %w", err)
			}
			addReloaded("chatwoot")
			return nil
		})
	}

	// === 2. 非必要附加服务 (失败仅记录 Warn 并在全局置空，强制返回 nil 以允许服务降级) ===

	if !reflect.DeepEqual(oldConfig.VectorDB, newConfig.VectorDB) {
		eg.Go(func() error {
			_ = i.vectorDBClose()
			if err := i.initVectorDB(egCtx); err != nil {
				global.Log.Warnf("向量数据库热重载失败，服务已降级: %v", err)
			}
			addReloaded("vector_db")
			return nil
		})
	}

	if !reflect.DeepEqual(oldConfig.LLM, newConfig.LLM) {
		eg.Go(func() error {
			if err := i.initLLM(egCtx); err != nil {
				global.Log.Warnf("LLM服务热重载失败，服务已降级: %v", err)
			}
			addReloaded("llm")
			return nil
		})
	}

	if !reflect.DeepEqual(oldConfig.LLMEmbedding, newConfig.LLMEmbedding) {
		eg.Go(func() error {
			if err := i.initLLMEmbedding(egCtx); err != nil {
				global.Log.Warnf("向量模型热重载失败，服务已降级: %v", err)
			}
			addReloaded("llm_embedding")
			return nil
		})
	}

	if !reflect.DeepEqual(oldConfig.MCPServers, newConfig.MCPServers) {
		eg.Go(func() error {
			// 若新配置清空了所有 MCP 服务，优雅关闭并注销全局实例
			if len(newConfig.MCPServers) == 0 {
				_ = i.mcpClose()
				global.MCPService = nil
				addReloaded("mcp_servers")
				return nil
			}

			// 若之前未启用，现在补充了配置，则执行全新初始化
			if global.MCPService == nil {
				if err := i.initMCP(egCtx); err != nil {
					global.Log.Warnf("MCP初始化失败，服务已降级: %v", err)
				} else {
					addReloaded("mcp_servers")
				}
				return nil
			}

			// 差异增量更新客户端
			oldMap, newMap := oldConfig.MCPServers, newConfig.MCPServers
			for name, oldCfg := range oldMap {
				if newCfg, ok := newMap[name]; !ok {
					if err := global.MCPService.RemoveClient(name); err != nil {
						global.Log.Warnf("移除MCP客户端 '%s' 失败: %v", name, err)
					}
				} else if !reflect.DeepEqual(oldCfg, newCfg) {
					if err := global.MCPService.AddOrUpdateClient(egCtx, name, newCfg); err != nil {
						global.Log.Warnf("热更新MCP客户端 '%s' 失败: %v", name, err)
					}
				}
			}
			for name, newCfg := range newMap {
				if _, ok := oldMap[name]; !ok {
					if err := global.MCPService.AddOrUpdateClient(egCtx, name, newCfg); err != nil {
						global.Log.Warnf("新增MCP客户端 '%s' 失败: %v", name, err)
					}
				}
			}
			addReloaded("mcp_servers")
			return nil
		})
	}

	if !reflect.DeepEqual(oldConfig.Ai, newConfig.Ai) {
		eg.Go(func() error {
			if service.User.ChatService != nil {
				service.User.ChatService.UpdateTransferKeywords(newConfig.Ai.TransferKeywords)
			}
			addReloaded("ai")
			return nil
		})
	}

	if !reflect.DeepEqual(oldConfig.Storage, newConfig.Storage) {
		eg.Go(func() error {
			_ = i.storageClose()
			if err := i.initStorage(egCtx); err != nil {
				global.Log.Warnf("OSS热重载失败，服务已降级: %v", err)
			}
			addReloaded("storage")
			return nil
		})
	}

	if err := eg.Wait(); err != nil {
		return err
	}

	if len(reloaded) > 0 {
		slices.Sort(reloaded)
		global.Log.Infof("配置热重载完成，已动态更新模块: [%s]", strings.Join(reloaded, ", "))
	}
	if len(restartNeeded) > 0 {
		global.Log.Warnf("检测到存在需要 重启服务 才能生效的配置变更: [%s]", strings.Join(restartNeeded, ", "))
	}

	return nil
}

// handleConfig 处理和设置配置的默认值
func handleConfig(c *config.Config) {
	// === ⚠️暂禁用：数据库与对象存储（恢复时删除这两行）===
	c.Database = config.Database{}
	c.Storage = config.Storage{}

	c.ProjectName = cmp.Or(c.ProjectName, "mall-Agent")
	c.GinAddr = cmp.Or(c.GinAddr, ":80")
	c.StaticDir = strings.TrimRight(cmp.Or(c.StaticDir, "static"), "/")
	c.Tz = cmp.Or(c.Tz, "Asia/Shanghai")

	if c.LogDir == "" {
		if DataDir != "" {
			c.LogDir = filepath.Join(DataDir, "logs")
		} else {
			c.LogDir = "logs"
		}
	}
	c.LogDir = strings.TrimRight(c.LogDir, "/")

	if c.Database.Type == enum.SQLITE || c.Database.Type == "sqlite" {
		c.Database.Type = enum.SQLITE
		defaultSqlite := filepath.Join(cmp.Or(DataDir, "data"), "agent.db")
		c.Database.SqlitePath = cmp.Or(c.Database.SqlitePath, defaultSqlite)
	}

	if c.LogRetentionDays == nil {
		defaultRetention := uint(7)
		c.LogRetentionDays = &defaultRetention
	}
	if len(c.Cors) == 0 {
		c.Cors = []string{"*"}
	}
	if c.Redis.LockExpiry == 0 {
		c.Redis.LockExpiry = 30
	}
	c.Redis.ConversationHistoryTTL = cmp.Or(c.Redis.ConversationHistoryTTL, new(int64(3600)))
	if c.Redis.HistoryLockExpiry == 0 {
		c.Redis.HistoryLockExpiry = 10
	}
	c.VectorDB.Type = cmp.Or(c.VectorDB.Type, enum.VectorDBQdrant)
	c.Chatwoot.Url = cmp.Or(c.Chatwoot.Url, "http://127.0.0.1:3000")
	c.Chatwoot.FrontendUrl = cmp.Or(c.Chatwoot.FrontendUrl, c.Chatwoot.Url)
	if c.Chatwoot.AccountId == 0 {
		c.Chatwoot.AccountId = 1
	}
	if c.LLM.Summary.Timeout == 0 {
		c.LLM.Summary.Timeout = 30
	}
	if c.LLM.Triage.Timeout == 0 {
		c.LLM.Triage.Timeout = 30
	}
	if c.LLM.Agent.Timeout == 0 {
		c.LLM.Agent.Timeout = 60
	}
	c.LLM.Summary.Temperature = cmp.Or(c.LLM.Summary.Temperature, new(float32(0.4)))
	c.LLM.Triage.Temperature = cmp.Or(c.LLM.Triage.Temperature, new(float32(0.2)))
	if c.LLMEmbedding.Timeout == 0 {
		c.LLMEmbedding.Timeout = 5
	}
	if c.LLMEmbedding.BatchTimeout == 0 {
		c.LLMEmbedding.BatchTimeout = 60
	}
	c.Ai.MaxPromptLength = cmp.Or(c.Ai.MaxPromptLength, new(int64(1000)))
	if c.Ai.VectorSearchTopK == 0 {
		c.Ai.VectorSearchTopK = 5
	}
	if len(c.Ai.TransferKeywords) == 0 {
		c.Ai.TransferKeywords = []string{"人工", "转人工", "人工客服"}
	}
	if c.Ai.VectorSimilarityThreshold == 0 {
		c.Ai.VectorSimilarityThreshold = 0.85
	}
	if c.Ai.VectorSearchMinSimilarity == 0 {
		c.Ai.VectorSearchMinSimilarity = 0.6
	}
	if c.Ai.VectorRewriteMinSimilarity == 0 {
		c.Ai.VectorRewriteMinSimilarity = 0.45
	}
	c.Ai.VectorMultiQueryEnabled = cmp.Or(c.Ai.VectorMultiQueryEnabled, new(true))
	c.Ai.VectorMultiQueryMaxQueries = cmp.Or(c.Ai.VectorMultiQueryMaxQueries, new(3))
	c.Ai.VectorRewriteTimeout = cmp.Or(c.Ai.VectorRewriteTimeout, new(int64(3)))
	c.Ai.TriageContextQuestions = cmp.Or(c.Ai.TriageContextQuestions, new(uint(2)))
	c.Ai.TriageMaxHistoryRounds = cmp.Or(c.Ai.TriageMaxHistoryRounds, new(uint(2)))
	c.Ai.TransferGracePeriod = cmp.Or(c.Ai.TransferGracePeriod, new(int64(5)))
	c.Ai.HumanModeGracePeriod = cmp.Or(c.Ai.HumanModeGracePeriod, new(int64(900)))
	c.Ai.ItemCardTTL = cmp.Or(c.Ai.ItemCardTTL, new(int64(21600)))
	if c.Ai.AsyncJobTimeout == 0 {
		c.Ai.AsyncJobTimeout = 60
	}
	c.Ai.ChatMaxHistoryRounds = cmp.Or(c.Ai.ChatMaxHistoryRounds, new(uint(5)))
	c.Ai.MaxReActRounds = cmp.Or(c.Ai.MaxReActRounds, new(uint(5)))
	c.Ai.KeywordSyncInterval = cmp.Or(c.Ai.KeywordSyncInterval, new(uint(300)))
	c.Ai.KeywordReloadDebounce = cmp.Or(c.Ai.KeywordReloadDebounce, new(uint(600)))
	if c.Ai.KeywordConflictThreshold == nil {
		c.Ai.KeywordConflictThreshold = new(float32(0.92))
	} else if *c.Ai.KeywordConflictThreshold < 0 || *c.Ai.KeywordConflictThreshold > 1 {
		*c.Ai.KeywordConflictThreshold = 0.92
	}
	c.Ai.KeywordConflictFailOpen = cmp.Or(c.Ai.KeywordConflictFailOpen, new(true))
	c.Ai.HistoryMaxAge = cmp.Or(c.Ai.HistoryMaxAge, new(int64(86400)))
	if c.Ai.TransferMsgCooldown == 0 {
		c.Ai.TransferMsgCooldown = 300
	}
	c.Ai.SummarizationEnabled = cmp.Or(c.Ai.SummarizationEnabled, new(true))
	c.Ai.SummarizationTriggerTokens = cmp.Or(c.Ai.SummarizationTriggerTokens, new(16000))
	c.Ai.SummarizationTriggerMessages = cmp.Or(c.Ai.SummarizationTriggerMessages, new(20))
	c.Ai.ReductionMaxToolResultLength = cmp.Or(c.Ai.ReductionMaxToolResultLength, new(4096))
	c.Ai.ReductionClearTokens = cmp.Or(c.Ai.ReductionClearTokens, new(12000))
	c.Storage.StoragePath = cmp.Or(c.Storage.StoragePath, "agent/")
}

// bindEnvOverrides 显式绑定支持环境变量覆盖的标量/字符串配置项。
// 说明：map、slice、嵌套 struct 类型不通过环境变量覆盖，保持 YAML 文件为准，
// 从根本上避免 "expected a map, got slice" 类解码错误。
func bindEnvOverrides(v *viper.Viper) {
	keys := []string{
		"debug",
		"project_name",
		"gin_addr",
		"domain",
		"static_dir",
		"log_dir",
		"tz",
		"redis.addr",
		"redis.password",
		"redis.db",
		"database.type",
		"database.sqlite_path",
		"database.mysql_host",
		"database.mysql_port",
		"database.mysql_dbname",
		"database.mysql_username",
		"database.mysql_password",
		"chatwoot.url",
		"chatwoot.frontend_url",
		"chatwoot.account_id",
		"chatwoot.agent_api_token",
		"chatwoot.bot_api_token",
		"chatwoot.website_token",
		"chatwoot.webhook_token",
		"chatwoot.hmac_secret",
		"auth.dashboard_token",
		"auth.keyword_token",
		"telegram.id",
		"telegram.token",
		"vector_db.type",
		"vector_db.url",
		"vector_db.auth",
		"llm.summary.url",
		"llm.summary.model",
		"llm.summary.auth",
		"llm.triage.url",
		"llm.triage.model",
		"llm.triage.auth",
		"llm.agent.url",
		"llm.agent.model",
		"llm.agent.auth",
		"llm_embedding.url",
		"llm_embedding.model",
		"llm_embedding.auth",
		"llm_embedding.dimensions",
		"storage.endpoint",
		"storage.access_key_id",
		"storage.access_key_secret",
		"storage.bucket",
		"storage.storage_path",
		"storage.cdn_domain",
	}
	for _, key := range keys {
		_ = v.BindEnv(key) // 等价于读取 key 对应的 UPPER_SNAKE_CASE 环境变量
	}
}
