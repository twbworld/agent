package user

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/redis"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/utils"
)

// HistoryService 定义会话历史缓存服务接口（渠道无关）
type HistoryService interface {
	// GetOrFetch 封装“缓存优先+防击穿分布式锁”回源逻辑
	GetOrFetch(ctx context.Context, sessionID string, currentMessage string, fetcher func(ctx context.Context) ([]common.LLMMessage, error), forceFetch ...bool) ([]common.LLMMessage, error)
	// Append 原子追加消息并刷新带抖动的 TTL
	Append(ctx context.Context, sessionID string, messages ...common.LLMMessage) error
	// Set 直接覆盖写入 Redis 历史记录缓存
	Set(ctx context.Context, sessionID string, history []common.LLMMessage) error
}

type historyService struct{}

func NewHistoryService() HistoryService {
	return new(historyService)
}

func (s *historyService) convID(sessionID string) uint {
	id, _ := strconv.ParseUint(sessionID, 10, 64)
	return uint(id)
}

func (s *historyService) GetOrFetch(ctx context.Context, sessionID string, currentMessage string, fetcher func(ctx context.Context) ([]common.LLMMessage, error), forceFetch ...bool) ([]common.LLMMessage, error) {
	isForce := len(forceFetch) > 0 && forceFetch[0]
	cID := s.convID(sessionID)

	if global.RedisClient == nil {
		return nil, errors.New("Redis客户端未初始化")
	}

	// 1. 尝试从 Redis 缓存优先读取
	if !isForce {
		history, err := global.RedisClient.GetConversationHistory(ctx, cID)
		if err == nil && history != nil {
			return history, nil
		}
	}

	// 2. 缓存未命中，使用分布式锁防止缓存击穿
	lockKey := fmt.Sprintf("%s%s", redis.KeyPrefixHistoryLock, sessionID)
	lockExpiry := time.Duration(global.Config().Redis.HistoryLockExpiry) * time.Second
	agentID, _ := os.Hostname()

	locked, err := global.RedisClient.SetNX(ctx, lockKey, agentID, lockExpiry).Result()
	if err != nil || !locked {
		// 未获取到锁，等待并发回源的协程写入完成后重试读取
		time.Sleep(200 * time.Millisecond)
		return global.RedisClient.GetConversationHistory(ctx, cID)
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

	// 5. 写入 Redis 缓存供后续复用
	_ = s.Set(ctx, sessionID, history)
	return history, nil
}

func (s *historyService) Append(ctx context.Context, sessionID string, messages ...common.LLMMessage) error {
	if global.RedisClient == nil || len(messages) == 0 {
		return nil
	}
	// 增加 TTL 随机抖动，防止大规模会话缓存同时过期雪崩
	ttl := utils.GetTTLWithJitter(global.Config().Redis.ConversationHistoryTTL)
	return global.RedisClient.AppendToConversationHistory(ctx, s.convID(sessionID), ttl, messages...)
}

func (s *historyService) Set(ctx context.Context, sessionID string, history []common.LLMMessage) error {
	if global.RedisClient == nil {
		return nil
	}
	// 增加 TTL 随机抖动，防止大规模会话缓存同时过期雪崩
	ttl := utils.GetTTLWithJitter(global.Config().Redis.ConversationHistoryTTL)
	return global.RedisClient.SetConversationHistory(ctx, s.convID(sessionID), history, ttl)
}
