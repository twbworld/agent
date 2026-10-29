package common

import (
	"context"
	"time"

	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/redis"
)

type AlertService interface {
	SendAlert(ctx context.Context, key, message string, cooldown time.Duration)
}

type alertService struct{}

func NewAlertService() AlertService {
	return &alertService{}
}

// SendAlert 统一带Redis防抖冷却的告警发送机制
func (a *alertService) SendAlert(ctx context.Context, key, message string, cooldown time.Duration) {
	if global.Notifier == nil {
		return
	}

	if global.RedisClient != nil && !global.RedisClient.AcquireCooldown(ctx, redis.KeyPrefixAlertCooldown, key, cooldown) {
		return
	}

	go func() {
		if err := global.Notifier.Send(message); err != nil {
			global.Log.Warnf("发送告警失败: %v", err)
		}
	}()
}
