package user

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/redis"
	"github.com/twbworld/agent/utils"
)

// HistoryService 定义会话历史缓存服务接口（渠道无关）
type HistoryService interface {
	// GetOrFetch 封装“缓存优先+防击穿分布式锁”回源逻辑
	GetOrFetch(ctx context.Context, sessionID string, fetcher func(ctx context.Context) ([]*schema.Message, error), forceFetch ...bool) ([]*schema.Message, error)
	// Append 原子追加消息并刷新带抖动的 TTL
	Append(ctx context.Context, sessionID string, messages ...*schema.Message) error
	// AppendIfExists 仅当缓存已存在时原子追加消息，返回是否实际追加
	AppendIfExists(ctx context.Context, sessionID string, messages ...*schema.Message) (bool, error)
	// Set 直接覆盖写入 Redis 历史记录缓存
	Set(ctx context.Context, sessionID string, history []*schema.Message) error
}

type historyService struct{}

func NewHistoryService() HistoryService {
	return new(historyService)
}

func (s *historyService) GetOrFetch(ctx context.Context, sessionID string, fetcher func(ctx context.Context) ([]*schema.Message, error), forceFetch ...bool) ([]*schema.Message, error) {
	if global.RedisClient == nil {
		return fetcher(ctx)
	}

	isForce := len(forceFetch) > 0 && forceFetch[0]
	cID := utils.ParseUint(sessionID)

	// 1. 尝试从 Redis 缓存优先读取
	if !isForce {
		history, err := global.RedisClient.GetConversationHistory(ctx, cID)
		if err == nil && history != nil {
			return history, nil
		}
	}

	// 2. 缓存未命中，使用分布式锁防止缓存击穿
	lockKey := fmt.Sprintf("%s%s", redis.KeyPrefixHistoryLock, sessionID)
	lockExpiry := 10 * time.Second
	if cfg := global.Config(); cfg != nil && cfg.Redis.HistoryLockExpiry > 0 {
		lockExpiry = time.Duration(cfg.Redis.HistoryLockExpiry) * time.Second
	}
	agentID, _ := os.Hostname()

	locked, err := global.RedisClient.SetNX(ctx, lockKey, agentID, lockExpiry).Result()
	if err != nil {
		// Redis 异常时直接降级回源，不阻塞会话链路
		return fetcher(ctx)
	}
	if !locked {
		// 未获取到锁，等待并发回源的协程写入完成后重试读取
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		if history, readErr := global.RedisClient.GetConversationHistory(ctx, cID); readErr == nil && history != nil {
			return history, nil
		}
		return fetcher(ctx)
	}

	// 使用独立 Background 上下文，保证上游请求超时/取消时锁仍能被安全释放
	defer func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = global.RedisClient.Del(bgCtx, lockKey).Err()
	}()

	// 3. Double Check：获取锁后再次检查缓存，防止并发竞争重复回源
	if !isForce {
		if history, err := global.RedisClient.GetConversationHistory(ctx, cID); err == nil && history != nil {
			return history, nil
		}
	}

	// 4. 调用各渠道适配器传入的 fetcher 闭包回源拉取
	history, err := fetcher(ctx)
	if err != nil {
		return nil, err
	}

	// 5. 写入 Redis 缓存供后续复用（若任务已被新消息取消，则不写入可能缺失新消息的旧快照）
	if ctx.Err() == nil {
		_ = s.Set(ctx, sessionID, history)
	}
	return history, nil
}

func (s *historyService) historyTTL() int64 {
	if cfg := global.Config(); cfg != nil && cfg.Redis.ConversationHistoryTTL != nil && *cfg.Redis.ConversationHistoryTTL > 0 {
		return *cfg.Redis.ConversationHistoryTTL
	}
	return 3600
}

func (s *historyService) Append(ctx context.Context, sessionID string, messages ...*schema.Message) error {
	if global.RedisClient == nil || len(messages) == 0 {
		return nil
	}
	// 增加 TTL 随机抖动，防止大规模会话缓存同时过期雪崩
	ttl := utils.GetTTLWithJitter(s.historyTTL())
	return global.RedisClient.AppendToConversationHistory(ctx, utils.ParseUint(sessionID), ttl, messages...)
}

func (s *historyService) AppendIfExists(ctx context.Context, sessionID string, messages ...*schema.Message) (bool, error) {
	if global.RedisClient == nil || len(messages) == 0 {
		return false, nil
	}
	ttl := utils.GetTTLWithJitter(s.historyTTL())
	return global.RedisClient.AppendToConversationHistoryIfExists(ctx, utils.ParseUint(sessionID), ttl, messages...)
}

func (s *historyService) Set(ctx context.Context, sessionID string, history []*schema.Message) error {
	if global.RedisClient == nil {
		return nil
	}
	// 增加 TTL 随机抖动，防止大规模会话缓存同时过期雪崩
	ttl := utils.GetTTLWithJitter(s.historyTTL())
	return global.RedisClient.SetConversationHistory(ctx, utils.ParseUint(sessionID), history, ttl)
}
