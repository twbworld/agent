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

// initNotify 根据配置初始化对应的通知系统 (如 Telegram / Email / 钉钉 等)
func (i *Initializer) initNotify(ctx context.Context) error {
	client, err := notify.NewTelegramClient(notify.Config{
		Token:       global.Config().Telegram.Token,
		Domain:      global.Config().Domain,
		ProjectName: global.Config().ProjectName,
		TelegramId:  global.Config().Telegram.Id,
		Debug:       global.Config().Debug,
	}, global.Log)
	if err != nil {
		global.Notifier = notify.NewNoopClient(global.Log)
		return fmt.Errorf("通知服务降级为空操作模式: %w", err)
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
	var (
		driver  database.Service
		addrMsg string
		err     error
	)

	switch global.Config().Database.Type {
	case string(enum.MYSQL):
		hostPort := net.JoinHostPort(global.Config().Database.MysqlHost, global.Config().Database.MysqlPort)
		dsn := fmt.Sprintf("%s:%s@tcp(%s)/%s?charset=utf8mb4&parseTime=True&loc=Local",
			global.Config().Database.MysqlUsername,
			global.Config().Database.MysqlPassword,
			hostPort,
			global.Config().Database.MysqlDBname,
		)
		addrMsg = fmt.Sprintf("%s地址: @tcp(%s)/%s", global.Config().Database.Type, hostPort, global.Config().Database.MysqlDBname)
		driver, err = database.NewMysqlClient(ctx, dsn, global.Log)

	case string(enum.SQLITE):
		fallthrough
	default:
		addrMsg = global.Config().Database.SqlitePath
		driver, err = database.NewSqliteClient(ctx, global.Config().Database.SqlitePath, global.Log)
	}

	if err != nil {
		return err
	}

	// 统一绑定全局DAO与预留的 DBClient 实例
	global.DBClient = driver
	dao.DB = driver.DB()
	dao.CanLock = driver.CanLock()

	global.Log.Infof("%s版本: %s; 地址: %s", global.Config().Database.Type, driver.Version(), addrMsg)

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
	if len(global.Config().LLM) == 0 {
		return fmt.Errorf("LLM服务未配置")
	}

	llms := global.Config().LLM

	llmClients := make(map[enum.LLMSize]*openai.Client, len(llms))
	for _, cfg := range llms {
		config := openai.DefaultConfig(cfg.Auth)
		config.BaseURL = cfg.Url

		// 动态获取业务层配置的超时时间作为基准
		// HTTP客户端的超时时间必须 >= 业务Context的超时时间，否则Context控制将失效
		minSafeTimeout := global.Config().Ai.AsyncJobTimeout

		finalTimeout := max(cfg.Timeout, minSafeTimeout)

		config.HTTPClient = &http.Client{
			Timeout:   time.Duration(finalTimeout) * time.Second,
			Transport: &llmTransport{Base: http.DefaultTransport},
		}
		llmClients[enum.LLMSize(cfg.Size)] = openai.NewClientWithConfig(config)
	}

	g, gCtx := errgroup.WithContext(ctx)
	// 并发地对所有配置的LLM服务进行连接测试
	for _, cfg := range llms {
		g.Go(func() error {
			size := enum.LLMSize(cfg.Size)
			client := llmClients[size]

			// 使用 errgroup 的 context，以便在任何一个 goroutine 失败时可以取消其他的
			reqCtx, cancel := context.WithTimeout(gCtx, 5*time.Second)
			defer cancel()

			// 通过ListModels接口验证服务是否可用
			if _, err := client.ListModels(reqCtx); err != nil {
				return fmt.Errorf("LLM服务无法连接 (size: %s, url: %s): %w", size, cfg.Url, err)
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
		llms,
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

	client, err := vector.NewChromaClient(
		global.Config().VectorDB.Url,
		global.Config().VectorDB.Auth,
	)
	if err != nil {
		global.Log.Warnf("VectorDB客户端创建失败: %v", err)
		return err
	}

	// 通过心跳检测验证与VectorDB服务的连接
	if err = client.Heartbeat(ctx); err != nil {
		return fmt.Errorf("VectorDB服务无法连接 (url: %s): %w", global.Config().VectorDB.Url, err)
	}

	global.VectorDB = client
	dao.App.VectorDB.CollectionName = global.Config().VectorDB.CollectionName
	global.Log.Info("VectorDB服务初始化成功")
	return nil
}

// vectorDBClose 关闭VectorDB客户端连接
func (i *Initializer) vectorDBClose() error {
	if global.VectorDB != nil {
		return global.VectorDB.Close()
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
		global.Config().Chatwoot.Auth,
		global.Config().Chatwoot.BotAuth,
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
		global.Log.Info("Storage配置不完整，跳过初始化")
		global.StorageService = nil
		return nil
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	// 传递全局时区信息给Storage客户端
	client, err := storage.NewOSSClient(cfg, global.Tz)
	if err != nil {
		global.Log.Warnf("Storage服务初始化失败: %v", err)
		return err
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
