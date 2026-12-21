package llm

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/prompt"
	ucb "github.com/cloudwego/eino/utils/callbacks"
	"github.com/sirupsen/logrus"
)

const defaultAlertCooldown = 5 * time.Minute

// AlertSender 定义异常告警发送接口，解耦底层组件与业务告警实现
type AlertSender interface {
	SendAlert(ctx context.Context, key, message string, cooldown time.Duration)
}

// ObservabilityStats 记录 Eino 组件累计可观测性指标快照
type ObservabilityStats struct {
	ModelCalls       int64
	ModelErrors      int64
	PromptCalls      int64
	PromptErrors     int64
	PromptTokens     int64
	CachedTokens     int64
	CompletionTokens int64
	TotalTokens      int64
}

type (
	modelStartTimeKey  struct{}
	promptStartTimeKey struct{}
)

type modelCallMeta struct {
	startTime time.Time
	model     string
}

// Observability 统一封装 Eino 全局回调切面与原子指标统计
type Observability struct {
	log              *logrus.Logger
	alert            AlertSender
	handler          callbacks.Handler
	modelCalls       atomic.Int64
	modelErrors      atomic.Int64
	promptCalls      atomic.Int64
	promptErrors     atomic.Int64
	promptTokens     atomic.Int64
	cachedTokens     atomic.Int64
	completionTokens atomic.Int64
	totalTokens      atomic.Int64
}

// NewObservability 初始化可观测性切面实例
func NewObservability(log *logrus.Logger, alert AlertSender) *Observability {
	o := &Observability{
		log:   log,
		alert: alert,
	}
	o.handler = o.buildHandler()
	return o
}

// NewObservabilityHandler 构建可直接注入 AppendGlobalHandlers 的全局 Handler
func NewObservabilityHandler(log *logrus.Logger, alert AlertSender) callbacks.Handler {
	return NewObservability(log, alert).Handler()
}

// Handler 返回 Eino callbacks.Handler
func (o *Observability) Handler() callbacks.Handler {
	return o.handler
}

// Stats 返回累计调用与 Token 消耗快照
func (o *Observability) Stats() ObservabilityStats {
	return ObservabilityStats{
		ModelCalls:       o.modelCalls.Load(),
		ModelErrors:      o.modelErrors.Load(),
		PromptCalls:      o.promptCalls.Load(),
		PromptErrors:     o.promptErrors.Load(),
		PromptTokens:     o.promptTokens.Load(),
		CachedTokens:     o.cachedTokens.Load(),
		CompletionTokens: o.completionTokens.Load(),
		TotalTokens:      o.totalTokens.Load(),
	}
}

func (o *Observability) buildHandler() callbacks.Handler {
	return ucb.NewHandlerHelper().
		ChatModel(&ucb.ModelCallbackHandler{
			OnStart: func(ctx context.Context, info *callbacks.RunInfo, input *model.CallbackInput) context.Context {
				role, modelName := resolveModelMeta(info, "")
				var msgCount, toolCount int
				if input != nil {
					msgCount = len(input.Messages)
					toolCount = len(input.Tools)
					if input.Config != nil && input.Config.Model != "" {
						modelName = input.Config.Model
					}
				}
				if o.log != nil {
					o.log.Debugf("[Eino][ChatModel] 开始调用 role=%s model=%s messages=%d tools=%d", role, modelName, msgCount, toolCount)
				}
				return context.WithValue(ctx, modelStartTimeKey{}, modelCallMeta{
					startTime: time.Now(),
					model:     modelName,
				})
			},
			OnEnd: func(ctx context.Context, info *callbacks.RunInfo, output *model.CallbackOutput) context.Context {
				meta, _ := ctx.Value(modelStartTimeKey{}).(modelCallMeta)
				duration := durationFrom(meta.startTime)
				o.modelCalls.Add(1)

				role, modelName := resolveModelMeta(info, meta.model)
				var toolCount int
				if output != nil {
					if output.Config != nil && output.Config.Model != "" {
						modelName = output.Config.Model
					}
					if output.Message != nil {
						toolCount = len(output.Message.ToolCalls)
					}
				}

				if usage := extractTokenUsage(output); usage != nil {
					o.promptTokens.Add(int64(usage.PromptTokens))
					o.cachedTokens.Add(int64(usage.PromptTokenDetails.CachedTokens))
					o.completionTokens.Add(int64(usage.CompletionTokens))
					o.totalTokens.Add(int64(usage.TotalTokens))
					if o.log != nil {
						o.log.Infof("[Eino][ChatModel] 调用完成 role=%s model=%s 耗时=%s tools=%d tokens(prompt=%d, cached=%d, completion=%d, total=%d)",
							role, modelName, duration, toolCount,
							usage.PromptTokens, usage.PromptTokenDetails.CachedTokens, usage.CompletionTokens, usage.TotalTokens)
					}
				} else if o.log != nil {
					o.log.Infof("[Eino][ChatModel] 调用完成 role=%s model=%s 耗时=%s tools=%d tokens=unknown",
						role, modelName, duration, toolCount)
				}
				return ctx
			},
			OnError: func(ctx context.Context, info *callbacks.RunInfo, err error) context.Context {
				meta, _ := ctx.Value(modelStartTimeKey{}).(modelCallMeta)
				duration := durationFrom(meta.startTime)
				role, modelName := resolveModelMeta(info, meta.model)

				// 主动取消（如新消息顶替旧任务）属于正常业务流转，不计入异常也不触发告警
				if isCanceled(ctx, err) {
					if o.log != nil {
						o.log.Debugf("[Eino][ChatModel] 调用已取消 role=%s model=%s 耗时=%s", role, modelName, duration)
					}
					return ctx
				}

				o.modelErrors.Add(1)
				if o.log != nil {
					o.log.Errorf("[Eino][ChatModel] 调用异常 role=%s model=%s 耗时=%s err=%v", role, modelName, duration, err)
				}
				o.sendAlert(ctx, "llm_down", fmt.Sprintf("🚨 LLM服务异常 [role=%s, model=%s]: %v", role, modelName, err))
				return ctx
			},
		}).
		Prompt(&ucb.PromptCallbackHandler{
			OnStart: func(ctx context.Context, info *callbacks.RunInfo, input *prompt.CallbackInput) context.Context {
				varCount := 0
				if input != nil {
					varCount = len(input.Variables)
				}
				if o.log != nil {
					o.log.Debugf("[Eino][ChatTemplate] 开始渲染 name=%s vars=%d", resolvePromptName(info), varCount)
				}
				return context.WithValue(ctx, promptStartTimeKey{}, time.Now())
			},
			OnEnd: func(ctx context.Context, info *callbacks.RunInfo, output *prompt.CallbackOutput) context.Context {
				startTime, _ := ctx.Value(promptStartTimeKey{}).(time.Time)
				duration := durationFrom(startTime)
				o.promptCalls.Add(1)

				msgCount := 0
				if output != nil {
					msgCount = len(output.Result)
				}
				if o.log != nil {
					o.log.Debugf("[Eino][ChatTemplate] 渲染完成 name=%s 耗时=%s messages=%d", resolvePromptName(info), duration, msgCount)
				}
				return ctx
			},
			OnError: func(ctx context.Context, info *callbacks.RunInfo, err error) context.Context {
				startTime, _ := ctx.Value(promptStartTimeKey{}).(time.Time)
				duration := durationFrom(startTime)
				name := resolvePromptName(info)

				if isCanceled(ctx, err) {
					if o.log != nil {
						o.log.Debugf("[Eino][ChatTemplate] 渲染已取消 name=%s 耗时=%s", name, duration)
					}
					return ctx
				}

				o.promptErrors.Add(1)
				if o.log != nil {
					o.log.Errorf("[Eino][ChatTemplate] 渲染异常 name=%s 耗时=%s err=%v", name, duration, err)
				}
				o.sendAlert(ctx, "prompt_format_"+name, fmt.Sprintf("🚨 Prompt模板渲染异常 [%s]: %v", name, err))
				return ctx
			},
		}).
		Handler()
}

func (o *Observability) sendAlert(ctx context.Context, key, message string) {
	if o.alert == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// 脱离上游超时/取消状态，避免组件超时导致 Redis 防抖冷却写入失败
	alertCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	o.alert.SendAlert(alertCtx, key, message, defaultAlertCooldown)
}

func extractTokenUsage(output *model.CallbackOutput) *model.TokenUsage {
	if output == nil {
		return nil
	}
	if output.TokenUsage != nil {
		return output.TokenUsage
	}
	if output.Message != nil && output.Message.ResponseMeta != nil && output.Message.ResponseMeta.Usage != nil {
		u := output.Message.ResponseMeta.Usage
		return &model.TokenUsage{
			PromptTokens: u.PromptTokens,
			PromptTokenDetails: model.PromptTokenDetails{
				CachedTokens: u.PromptTokenDetails.CachedTokens,
			},
			CompletionTokens: u.CompletionTokens,
			TotalTokens:      u.TotalTokens,
		}
	}
	return nil
}

func resolveModelMeta(info *callbacks.RunInfo, fallbackModel string) (role, modelName string) {
	if info != nil {
		role = info.Name
		modelName = cmp.Or(fallbackModel, info.Type)
	} else {
		modelName = fallbackModel
	}
	return cmp.Or(role, "unknown"), cmp.Or(modelName, "unknown")
}

func resolvePromptName(info *callbacks.RunInfo) string {
	if info == nil {
		return "unknown"
	}
	return cmp.Or(info.Name, info.Type, "unknown")
}

func durationFrom(start time.Time) time.Duration {
	if start.IsZero() {
		return 0
	}
	return time.Since(start)
}

func isCanceled(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled))
}
