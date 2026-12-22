package initialize

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	einoemb "github.com/cloudwego/eino-ext/components/embedding/openai"
	einoopenai "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/chatwoot"
	"github.com/twbworld/agent/internal/database"
	"github.com/twbworld/agent/internal/embedding"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/internal/mcp"
	"github.com/twbworld/agent/internal/notify"
	"github.com/twbworld/agent/internal/redis"
	"github.com/twbworld/agent/internal/storage"
	"github.com/twbworld/agent/internal/vector"
	"github.com/twbworld/agent/model/config"
	"github.com/twbworld/agent/model/db"
	"github.com/twbworld/agent/model/enum"
	"golang.org/x/sync/errgroup"
)

func (i *Initializer) InitTz() error {
	Location, err := time.LoadLocation(global.Config().Tz)
	if err != nil {
		return fmt.Errorf("时区配置失败[siortuj]: %w", err)
	}
	global.Tz = Location
	db.Tz = Location
	return nil
}

// initNotify 根据配置初始化对应的通知系统 (如 Telegram / 企微 / 钉钉 / 邮箱 等)
func (i *Initializer) initNotify(ctx context.Context) error {
	client, err := notify.NewTelegramClient(notify.Config{
		Id:          global.Config().Telegram.Id,
		Token:       global.Config().Telegram.Token,
		Domain:      global.Config().Domain,
		ProjectName: global.Config().ProjectName,
		Debug:       global.Config().Debug,
	}, global.Log)
	if err != nil {
		global.Notifier = notify.NewNoopClient(global.Log)
		return err
	}

	global.Notifier = client
	return nil
}

// notifyClose 统一关闭和释放通知服务资源
func (i *Initializer) notifyClose() error {
	return global.Notifier.Clear()
}

// initRedis 初始化Redis客户端
func (i *Initializer) initRedis(ctx context.Context) error {
	client, err := redis.NewClient(
		ctx,
		global.Config().Redis.Addr,
		global.Config().Redis.Password,
		int(global.Config().Redis.DB),
		global.Log,
	)
	if err != nil {
		return err
	}
	global.RedisClient = client
	return nil
}

// redisClose 关闭Redis客户端连接
func (i *Initializer) redisClose() error {
	if global.RedisClient != nil {
		return global.RedisClient.Close()
	}
	return nil
}

// initDB 初始化数据库客户端
func (i *Initializer) initDB(ctx context.Context) error {
	dbType := global.Config().Database.Type
	if dbType == "" {
		global.Log.Info("数据库服务未配置，跳过初始化")
		global.DBClient = nil
		dao.DB = nil
		dao.CanLock = false
		return nil
	}

	var (
		driver  database.Service
		addrMsg string
		err     error
	)

	switch dbType {
	case enum.MYSQL:
		dbCfg := global.Config().Database
		if dbCfg.MysqlHost == "" || dbCfg.MysqlDBname == "" {
			global.Log.Info("MySQL配置不完整，跳过数据库初始化")
			return nil
		}
		hostPort := net.JoinHostPort(dbCfg.MysqlHost, dbCfg.MysqlPort)
		dsn := fmt.Sprintf("%s:%s@tcp(%s)/%s?charset=utf8mb4&parseTime=True&loc=Local",
			dbCfg.MysqlUsername,
			dbCfg.MysqlPassword,
			hostPort,
			dbCfg.MysqlDBname,
		)
		addrMsg = fmt.Sprintf("%s地址: @tcp(%s)/%s", dbType, hostPort, dbCfg.MysqlDBname)
		driver, err = database.NewMysqlClient(ctx, dsn, global.Log)

	case enum.SQLITE:
		sqlitePath := global.Config().Database.SqlitePath
		if sqlitePath == "" {
			global.Log.Info("SQLite路径未配置，跳过数据库初始化")
			return nil
		}
		addrMsg = sqlitePath
		driver, err = database.NewSqliteClient(ctx, sqlitePath, global.Log)

	default:
		global.Log.Warnf("未知的数据库类型 '%s'，跳过初始化", dbType)
		return nil
	}

	if err != nil {
		return err
	}

	global.DBClient = driver
	dao.DB = driver.DB()
	dao.CanLock = driver.CanLock()

	global.Log.Infof("%s版本: %s; 地址: %s", dbType, driver.Version(), addrMsg)

	// 统一初始化数据表
	if err = driver.CreateTable(ctx); err != nil {
		return fmt.Errorf("数据表创建失败: %w", err)
	}

	return nil
}

func (i *Initializer) dbClose() error {
	if dao.DB != nil {
		return dao.DB.Close()
	}
	return nil
}

// initLLM 初始化LLM服务
func (i *Initializer) initLLM(ctx context.Context) error {
	llms := global.Config().LLM

	// 如果核心槽位均未配置，则跳过初始化
	if llms.Agent.Url == "" && llms.Triage.Url == "" {
		global.Log.Info("LLM服务未配置，跳过初始化")
		global.LLMService = nil
		return nil
	}

	llmClients := make(map[enum.LLMRole]model.ToolCallingChatModel, 3)
	llmConfigs := make(map[enum.LLMRole]*config.LLM, 3)

	// 辅助方法：初始化指定角色的 Eino ChatModel 实例
	setupClient := func(role enum.LLMRole, cfg *config.LLM) error {
		if cfg.Url == "" {
			return nil
		}

		minSafeTimeout := global.Config().Ai.AsyncJobTimeout
		finalTimeout := max(cfg.Timeout, minSafeTimeout)

		var temp *float32
		if cfg.Temperature != nil && *cfg.Temperature > 0 {
			temp = cfg.Temperature
		}

		cm, err := einoopenai.NewChatModel(ctx, &einoopenai.ChatModelConfig{
			APIKey:      cfg.Auth,
			BaseURL:     cfg.Url,
			Model:       cfg.Model,
			Temperature: temp,
			Timeout:     time.Duration(finalTimeout) * time.Second,
		})
		if err != nil {
			return fmt.Errorf("初始化LLM实例失败 (role: %s, url: %s): %w", role, cfg.Url, err)
		}

		llmClients[role] = cm
		llmConfigs[role] = cfg
		return nil
	}

	for role, cfg := range map[enum.LLMRole]*config.LLM{
		enum.LLMRoleSummary: &llms.Summary,
		enum.LLMRoleTriage:  &llms.Triage,
		enum.LLMRoleAgent:   &llms.Agent,
	} {
		if err := setupClient(role, cfg); err != nil {
			return err
		}
	}

	g, gCtx := errgroup.WithContext(ctx)
	// 并发对所有配置的 LLM 服务进行连通性校验
	for role, cfg := range llmConfigs {
		g.Go(func() error {
			reqCtx, cancel := context.WithTimeout(gCtx, 10*time.Second)
			defer cancel()

			if err := checkLLMModels(reqCtx, cfg.Url, cfg.Auth); err != nil {
				return fmt.Errorf("LLM服务无法连接 (role: %s, url: %s): %w", role, cfg.Url, err)
			}
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return err
	}

	global.LLMService = llm.NewClient(llmClients)
	global.Log.Info("LLM服务初始化成功")
	return nil
}

// checkLLMModels 轻量校验 OpenAI 兼容端点的连通性
func checkLLMModels(ctx context.Context, baseURL, auth string) error {
	endpoint := strings.TrimRight(baseURL, "/") + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("HTTP状态码异常: %d", resp.StatusCode)
	}
	return nil
}

// initLLMEmbedding 初始化向量化服务
// initLLMEmbedding 初始化向量化服务
func (i *Initializer) initLLMEmbedding(ctx context.Context) error {
	cfg := global.Config().LLMEmbedding
	if cfg.Url == "" || cfg.Model == "" {
		global.Log.Info("向量化模型未配置，跳过初始化")
		global.EmbeddingService = nil
		return nil
	}

	finalTimeout := cmp.Or(max(cfg.Timeout, cfg.BatchTimeout), 60)

	embedder, err := einoemb.NewEmbedder(ctx, &einoemb.EmbeddingConfig{
		APIKey:     cfg.Auth,
		BaseURL:    cfg.Url,
		Model:      cfg.Model,
		Dimensions: cfg.Dimensions,
		Timeout:    time.Duration(finalTimeout) * time.Second,
	})
	if err != nil {
		return fmt.Errorf("初始化向量化服务失败 (url: %s): %w", cfg.Url, err)
	}

	ctxReq, cancel := context.WithTimeout(ctx, time.Duration(finalTimeout)*time.Second)
	defer cancel()
	// 与 initLLM 保持一致，轻量校验 OpenAI 兼容端点连通性
	if err := checkLLMModels(ctxReq, cfg.Url, cfg.Auth); err != nil {
		return fmt.Errorf("向量化服务无法连接 (url: %s): %w", cfg.Url, err)
	}

	global.EmbeddingService = embedding.NewClient(embedder)
	global.Log.Info("向量化服务初始化成功")
	return nil
}

func (i *Initializer) initVectorDB(ctx context.Context) error {
	cfg := global.Config().VectorDB
	if cfg.Url == "" {
		global.Log.Info("向量数据库未配置，跳过初始化")
		global.VectorDB = nil
		return nil
	}

	var (
		client vector.Service
		err    error
	)

	// 按驱动类型初始化，便于后续平滑扩展 Milvus / Redis / ES 等 Eino 后端
	switch cfg.Type {
	case enum.VectorDBQdrant, "":
		client, err = vector.NewQdrantClient(cfg.Url, cfg.Auth)
	default:
		global.VectorDB = nil
		return fmt.Errorf("不支持的向量数据库类型: %s", cfg.Type)
	}
	if err != nil {
		global.VectorDB = nil
		return fmt.Errorf("VectorDB客户端创建失败: %v", err)
	}

	hbCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// 通过心跳检测验证与VectorDB服务的连接
	if err = client.Heartbeat(hbCtx); err != nil {
		_ = client.Close()
		global.VectorDB = nil
		return fmt.Errorf("VectorDB服务无法连接 (url: %s): %w", cfg.Url, err)
	}

	global.VectorDB = client
	global.Log.Info("VectorDB服务初始化成功")
	return nil
}

// vectorDBClose 关闭VectorDB客户端连接
func (i *Initializer) vectorDBClose() error {
	if global.VectorDB != nil {
		err := global.VectorDB.Close()
		global.VectorDB = nil // 显式置空，防止残留悬垂指针
		return err
	}
	return nil
}

func (i *Initializer) initMCP(ctx context.Context) error {
	if len(global.Config().MCPServers) == 0 {
		global.MCPService = nil
		return nil
	}
	client, err := mcp.NewClient(ctx, global.Log, global.Config().MCPServers, global.Version, global.Config().ProjectName)
	if err != nil {
		return err
	}
	global.MCPService = client
	return nil
}

func (i *Initializer) mcpClose() error {
	if global.MCPService != nil {
		return global.MCPService.Close()
	}
	return nil
}

func (i *Initializer) initChatwoot(ctx context.Context) error {
	client := chatwoot.NewClient(
		global.Config().Chatwoot.Url,
		int(global.Config().Chatwoot.AccountId),
		global.Config().Chatwoot.AgentApiToken,
		global.Config().Chatwoot.BotApiToken,
		global.Log,
	)
	if client == nil {
		global.ChatwootService = nil
		global.Log.Info("Chatwoot参数未配置，跳过初始化")
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := client.GetAccountDetails(ctx); err != nil {
		return fmt.Errorf("Chatwoot服务无法连接 (url: %s, token: AgentApiToken): %w", global.Config().Chatwoot.Url, err)
	}

	global.ChatwootService = client
	global.Log.Info("Chatwoot服务初始化成功")
	return nil
}

func (i *Initializer) initStorage(ctx context.Context) error {
	cfg := global.Config().Storage
	if cfg.Endpoint == "" || cfg.Bucket == "" || cfg.AccessKeyId == "" || cfg.AccessKeySecret == "" {
		global.Log.Warn("Storage配置不完整，跳过初始化")
		global.StorageService = nil
		return nil
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	// 传递全局时区信息给Storage客户端
	client, err := storage.NewOSSClient(cfg, global.Tz)
	if err != nil {
		return fmt.Errorf("Storage服务初始化失败: %v", err)
	}

	global.StorageService = client
	global.Log.Info("Storage服务初始化成功")
	return nil
}

func (i *Initializer) storageClose() error {
	if global.StorageService != nil {
		return global.StorageService.Close()
	}
	return nil
}
