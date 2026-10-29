package initialize

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/sashabaranov/go-openai"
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

type llmTransport struct {
	Base http.RoundTripper
}

func (t *llmTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// 1. 卫语句检查：非目标请求直接透传，0 级嵌套
	enabled, _ := req.Context().Value(llm.DisableThinkingKey).(bool)
	if !enabled || req.Body == nil {
		return t.Base.RoundTrip(req)
	}

	// 2. 注入参数（内部做好容错，失败也不中断主请求）
	_ = injectDisableThinking(req)

	return t.Base.RoundTrip(req)
}

// injectDisableThinking 篡改请求体，注入 {"enable_thinking": false}
func injectDisableThinking(req *http.Request) error {
	bodyBytes, err := io.ReadAll(req.Body)
	if err != nil {
		return err
	}
	// 防御性保底：读取后立即恢复未修改的 Body，确保后续无论在哪一步出错退出，原请求都不受损
	req.Body = io.NopCloser(bytes.NewReader(bodyBytes))

	var bodyMap map[string]any
	if err := json.Unmarshal(bodyBytes, &bodyMap); err != nil {
		return err
	}

	bodyMap["enable_thinking"] = false

	newBodyBytes, err := json.Marshal(bodyMap)
	if err != nil {
		return err
	}

	// 覆写篡改后的请求体
	req.Body = io.NopCloser(bytes.NewReader(newBodyBytes))
	req.ContentLength = int64(len(newBodyBytes))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(newBodyBytes)), nil
	}

	return nil
}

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

	// 如果三个槽位均未配置，则跳过初始化
	if llms.Agent.Url == "" && llms.Triage.Url == "" {
		global.Log.Info("LLM服务未配置，跳过初始化")
		global.LLMService = nil
		return nil
	}

	llmClients := make(map[enum.LLMRole]*openai.Client)
	llmConfigs := make(map[enum.LLMRole]*config.LLM)

	// 辅助方法：初始化指定角色的LLM配置
	setupClient := func(role enum.LLMRole, cfg *config.LLM) {
		if cfg.Url == "" {
			return
		}
		configObj := openai.DefaultConfig(cfg.Auth)
		configObj.BaseURL = cfg.Url

		minSafeTimeout := global.Config().Ai.AsyncJobTimeout
		finalTimeout := max(cfg.Timeout, minSafeTimeout)

		configObj.HTTPClient = &http.Client{
			Timeout:   time.Duration(finalTimeout) * time.Second,
			Transport: &llmTransport{Base: http.DefaultTransport},
		}
		llmClients[role] = openai.NewClientWithConfig(configObj)
		llmConfigs[role] = cfg
	}

	setupClient(enum.LLMRoleSummary, &llms.Summary)
	setupClient(enum.LLMRoleTriage, &llms.Triage)
	setupClient(enum.LLMRoleAgent, &llms.Agent)

	g, gCtx := errgroup.WithContext(ctx)
	// 并发地对所有配置的LLM服务进行连接测试
	for role, client := range llmClients {
		g.Go(func() error {
			reqCtx, cancel := context.WithTimeout(gCtx, 5*time.Second)
			defer cancel()

			// 通过ListModels接口验证服务是否可用
			if _, err := client.ListModels(reqCtx); err != nil {
				return fmt.Errorf("LLM服务无法连接 (role: %s, url: %s): %w", role, llmConfigs[role].Url, err)
			}
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return err
	}

	global.LLMService = llm.NewClient(
		global.Log,
		llmClients,
		llmConfigs,
	)
	global.Log.Info("LLM服务初始化成功")
	return nil
}

// initLLMEmbedding 初始化向量化服务
func (i *Initializer) initLLMEmbedding(ctx context.Context) error {
	cfg := global.Config().LLMEmbedding
	if cfg.Url == "" || cfg.Model == "" {
		global.Log.Info("向量化模型未配置，跳过初始化")
		global.EmbeddingService = nil
		return nil
	}
	config := openai.DefaultConfig(cfg.Auth)
	config.BaseURL = cfg.Url

	// 合理设置Embedding客户端的超时时间
	finalTimeout := max(cfg.Timeout, cfg.BatchTimeout)

	if finalTimeout == 0 {
		finalTimeout = 60
	}

	config.HTTPClient = &http.Client{Timeout: time.Duration(finalTimeout) * time.Second}

	openAIClient := openai.NewClientWithConfig(config)

	ctxReq, cancel := context.WithTimeout(ctx, time.Duration(finalTimeout)*time.Second)
	defer cancel()
	// 通过ListModels接口验证向量化服务是否可用
	if _, err := openAIClient.ListModels(ctxReq); err != nil {
		return fmt.Errorf("向量化服务无法连接 (url: %s): %w", config.BaseURL, err)
	}

	global.EmbeddingService = embedding.NewClient(
		openAIClient,
		cfg.Model,
	)
	global.Log.Info("向量化服务初始化成功")
	return nil
}

func (i *Initializer) initVectorDB(ctx context.Context) error {
	if global.Config().VectorDB.Url == "" {
		global.Log.Info("向量数据库未配置，跳过初始化")
		global.VectorDB = nil
		return nil
	}
	client, err := vector.NewQdrantClient(
		global.Config().VectorDB.Url,
		global.Config().VectorDB.Auth,
	)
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
		return fmt.Errorf("VectorDB服务无法连接 (url: %s): %w", global.Config().VectorDB.Url, err)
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
