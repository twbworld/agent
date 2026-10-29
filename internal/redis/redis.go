package redis

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/go-redis/redis/v8"
	"github.com/sirupsen/logrus"
	"github.com/twbworld/agent/model/common"
)

const (
	KeyCannedResponsesHash       = "canned_responses:hash"                 // Redis中存储快捷回复的Hash Key
	KeySyncCannedResponsesLock   = "agent:lock:sync_canned_responses"      // Redis分布式锁Key
	KeyLastSyncCannedResponses   = "agent:last_sync_time:canned_responses" // 上次同步快捷回复的时间戳
	KeyPrefixConversationHistory = "conversation:history:"                 // Redis中存储聊天记录的Key前缀
	KeyPrefixHistoryLock         = "agent:lock:history:"                   // 获取历史记录的锁,防止缓存击穿
	KeyPrefixTransferGracePeriod = "agent:transfer_grace_period:"          // AI自动转人工后的宽限期Key前缀
	KeyPrefixHumanModeActive     = "agent:human_mode_active:"              // 人工客服活跃宽限期Key前缀
	KeyPrefixLastProductSent     = "agent:last_product_sent:"              // 记录会话最后发送的商品ID
	KeyPrefixLastOrderSent       = "agent:last_order_sent:"                // 记录会话最后发送的订单ID
	KeyPrefixProductCardLock     = "agent:lock:product_card_sent:"         // 发送卡片的分布式锁
	KeyPrefixMessageHandled      = "agent:msg_handled:"                    // 消息已处理标志(幂等性)
	KeyPrefixContactCreationLock = "agent:lock:contact_creation:"          // 创建会话的分布式锁
	KeyPrefixTransferMsgSent     = "agent:transfer_msg_sent:"              // 转人工提示消息已发送的冷却Key
	KeyPrefixAlertCooldown       = "agent:alert_cooldown:"                 // 告警防抖冷却Key前缀
)

var ErrNil = redis.Nil

type Service interface {
	Close() error
	Get(ctx context.Context, key string) *redis.StringCmd
	Set(ctx context.Context, key string, value any, expiration time.Duration) *redis.StatusCmd
	Del(ctx context.Context, keys ...string) *redis.IntCmd
	HGetAll(ctx context.Context, key string) *redis.StringStringMapCmd
	HSet(ctx context.Context, key string, values ...any) *redis.IntCmd
	HDel(ctx context.Context, key string, fields ...string) *redis.IntCmd
	SetNX(ctx context.Context, key string, value any, expiration time.Duration) *redis.BoolCmd
	Expire(ctx context.Context, key string, expiration time.Duration) *redis.BoolCmd
	Ping(ctx context.Context) *redis.StatusCmd
	// AcquireCooldown 尝试获取防抖/冷却期通行证 (首次返回 true，TTL 内重复触发返回 false)
	AcquireCooldown(ctx context.Context, prefix, identifier string, ttl time.Duration) bool
	// 从Redis获取指定会话的聊天记录
	GetConversationHistory(ctx context.Context, conversationID uint) ([]common.LLMMessage, error)
	// 将聊天记录保存到Redis，并设置过期时间
	SetConversationHistory(ctx context.Context, conversationID uint, history []common.LLMMessage, ttl time.Duration) error
	// 向Redis中指定会话的聊天记录追加一条或多条新消息，并重置过期时间
	AppendToConversationHistory(ctx context.Context, conversationID uint, ttl time.Duration, newMessages ...common.LLMMessage) error
}

type client struct {
	rdb *redis.Client
}

// NewClient 创建一个新的Redis客户端实例
func NewClient(ctx context.Context, addr, password string, db int, log *logrus.Logger) (*client, error) {
	if addr == "" {
		return nil, fmt.Errorf("redis服务未启动: redis配置为空")
	}

	if _, _, err := net.SplitHostPort(addr); err != nil {
		return nil, fmt.Errorf("配置错误: %w", err)
	}

	rdb := redis.NewClient(&redis.Options{
		Addr:     addr,
		Password: password,
		DB:       db,
		PoolSize: 10, // 连接池大小
	})

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if _, err := rdb.Ping(pingCtx).Result(); err != nil {
		if netErr, ok := errors.AsType[*net.OpError](err); ok {
			return nil, fmt.Errorf("网络异常: %v", netErr.Error())
		}
		return nil, err
	}

	return &client{rdb: rdb}, nil
}

func (c *client) Close() error {
	return c.rdb.Close()
}

func (c *client) Get(ctx context.Context, key string) *redis.StringCmd {
	return c.rdb.Get(ctx, key)
}

func (c *client) Set(ctx context.Context, key string, value any, expiration time.Duration) *redis.StatusCmd {
	return c.rdb.Set(ctx, key, value, expiration)
}

func (c *client) Del(ctx context.Context, keys ...string) *redis.IntCmd {
	return c.rdb.Del(ctx, keys...)
}

func (c *client) HGetAll(ctx context.Context, key string) *redis.StringStringMapCmd {
	return c.rdb.HGetAll(ctx, key)
}

func (c *client) HSet(ctx context.Context, key string, values ...any) *redis.IntCmd {
	return c.rdb.HSet(ctx, key, values...)
}

func (c *client) HDel(ctx context.Context, key string, fields ...string) *redis.IntCmd {
	return c.rdb.HDel(ctx, key, fields...)
}

func (c *client) SetNX(ctx context.Context, key string, value any, expiration time.Duration) *redis.BoolCmd {
	return c.rdb.SetNX(ctx, key, value, expiration)
}

func (c *client) Expire(ctx context.Context, key string, expiration time.Duration) *redis.BoolCmd {
	return c.rdb.Expire(ctx, key, expiration)
}

func (c *client) Ping(ctx context.Context) *redis.StatusCmd {
	return c.rdb.Ping(ctx)
}

func (c *client) AcquireCooldown(ctx context.Context, prefix, identifier string, ttl time.Duration) bool {
	if ttl <= 0 {
		return true
	}
	key := fmt.Sprintf("%s%s", prefix, identifier)
	acquired, err := c.rdb.SetNX(ctx, key, "1", ttl).Result()
	if err != nil {
		return true // Redis 异常时容错放行，避免吞噬告警
	}
	return acquired
}

func (c *client) GetConversationHistory(ctx context.Context, conversationID uint) ([]common.LLMMessage, error) {
	key := fmt.Sprintf("%s%d", KeyPrefixConversationHistory, conversationID)
	val, err := c.rdb.Get(ctx, key).Result()
	if err == redis.Nil {
		return nil, nil // 缓存未命中
	}
	if err != nil {
		return nil, fmt.Errorf("从Redis获取聊天记录失败: %w", err)
	}

	var history []common.LLMMessage
	if err := json.Unmarshal([]byte(val), &history); err != nil {
		return nil, fmt.Errorf("反序列化聊天记录失败: %w", err)
	}
	return history, nil
}

func (c *client) SetConversationHistory(ctx context.Context, conversationID uint, history []common.LLMMessage, ttl time.Duration) error {
	key := fmt.Sprintf("%s%d", KeyPrefixConversationHistory, conversationID)
	jsonBytes, err := json.Marshal(history)
	if err != nil {
		return fmt.Errorf("序列化聊天记录失败: %w", err)
	}
	return c.rdb.Set(ctx, key, jsonBytes, ttl).Err()
}

func (c *client) AppendToConversationHistory(ctx context.Context, conversationID uint, ttl time.Duration, newMessages ...common.LLMMessage) error {
	key := fmt.Sprintf("%s%d", KeyPrefixConversationHistory, conversationID)

	// Watch 事务在并发冲突时返回 TxFailedErr，重试最多 3 次
	const maxRetries = 3
	for range maxRetries {
		err := c.rdb.Watch(ctx, func(tx *redis.Tx) error {
			val, err := tx.Get(ctx, key).Result()
			var history []common.LLMMessage
			if err == redis.Nil {
				history = []common.LLMMessage{}
			} else if err != nil {
				return fmt.Errorf("从Redis获取聊天记录失败: %w", err)
			} else {
				if err := json.Unmarshal([]byte(val), &history); err != nil {
					return fmt.Errorf("反序列化聊天记录失败: %w", err)
				}
			}

			history = append(history, newMessages...)
			jsonBytes, err := json.Marshal(history)
			if err != nil {
				return fmt.Errorf("序列化聊天记录失败: %w", err)
			}

			_, err = tx.Set(ctx, key, jsonBytes, ttl).Result()
			return err
		}, key)

		if errors.Is(err, redis.TxFailedErr) {
			continue // 事务冲突，重试
		}
		if err != nil {
			return fmt.Errorf("追加聊天记录到Redis失败: %w", err)
		}
		return nil
	}
	return fmt.Errorf("追加聊天记录到Redis失败: 事务冲突重试%d次后仍失败", maxRetries)
}
