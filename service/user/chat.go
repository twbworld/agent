package user

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/channel"
	"github.com/twbworld/agent/internal/chatwoot"
	"github.com/twbworld/agent/internal/embedding"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/internal/redis"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/enum"
	serviceCommon "github.com/twbworld/agent/service/common"
	"github.com/twbworld/agent/utils"
)

// ChatService 定义会话消息核心编排服务接口
type ChatService interface {
	// 支持配置热重载转人工关键词
	UpdateTransferKeywords(keywords []string)
	Dispatch(ctx context.Context, adapter channel.Adapter, event *channel.InboundEvent)
}

type chatService struct {
	async            serviceCommon.AsyncService
	vector           VectorService
	history          HistoryService
	llm              LLMService
	llmAvailable     func() bool
	workflowOnce     func() (compose.Runnable[WorkflowInput, WorkflowOutput], error)
	mu               sync.RWMutex
	transferKeywords map[string]struct{}
}

func NewChatService(async serviceCommon.AsyncService, _ serviceCommon.AlertService, vector VectorService, history HistoryService, llm LLMService) ChatService {
	s := &chatService{
		async:        async,
		vector:       vector,
		history:      history,
		llm:          llm,
		llmAvailable: func() bool { return global.LLMService != nil },
	}
	s.workflowOnce = sync.OnceValues(s.buildWorkflowGraph)
	s.UpdateTransferKeywords(global.Config().Ai.TransferKeywords)
	return s
}

// UpdateTransferKeywords 热更新转人工关键词
func (s *chatService) UpdateTransferKeywords(keywords []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	newSet := make(map[string]struct{}, len(keywords))
	for _, kw := range keywords {
		newSet[strings.ToLower(kw)] = struct{}{}
	}
	s.transferKeywords = newSet
}

// 同步匹配预设知识库与转人工关键词
func (s *chatService) matchCannedResponse(content string) (string, bool) {
	trimmed := strings.ToLower(strings.TrimSpace(content))
	if trimmed == "" {
		return "", false
	}

	// 判断是否是"转人工"等关键字 (加锁读取)
	s.mu.RLock()
	_, isTransfer := s.transferKeywords[trimmed]
	s.mu.RUnlock()
	if isTransfer {
		return "", true
	}

	// 匹配"预设回复"的关键字
	global.CannedResponses.RLock()
	answer, ok := global.CannedResponses.Data[trimmed]
	global.CannedResponses.RUnlock()
	if !ok {
		return "", false
	}
	return answer, false
}

// 人工模式宽限期：原生采用 sessionID string，抹平渠道差异
func (s *chatService) activateHumanModeGracePeriod(ctx context.Context, sessionID string) {
	gracePeriodPtr := global.Config().Ai.HumanModeGracePeriod
	if gracePeriodPtr == nil || *gracePeriodPtr <= 0 || global.RedisClient == nil {
		return
	}
	key := fmt.Sprintf("%s%s", redis.KeyPrefixHumanModeActive, sessionID)
	ttl := time.Duration(*gracePeriodPtr) * time.Second
	err := global.RedisClient.Set(ctx, key, "1", ttl).Err()
	if err != nil {
		global.Log.Warnf("为会话 %s 设置人工模式宽限期失败: %v", sessionID, err)
	}
}

func (s *chatService) refreshHumanModeGracePeriod(ctx context.Context, sessionID string) {
	gracePeriodPtr := global.Config().Ai.HumanModeGracePeriod
	if gracePeriodPtr == nil || *gracePeriodPtr <= 0 || global.RedisClient == nil {
		return
	}
	key := fmt.Sprintf("%s%s", redis.KeyPrefixHumanModeActive, sessionID)
	ttl := time.Duration(*gracePeriodPtr) * time.Second
	updated, err := global.RedisClient.Expire(ctx, key, ttl).Result()
	if err != nil {
		global.Log.Warnf("刷新会话 %s 人工模式宽限期失败: %v", sessionID, err)
	} else if updated {
		global.Log.Debugf("收到用户消息，已刷新会话 %s 的人工模式宽限期", sessionID)
	}
}

// Dispatch 统筹分发渠道标准化事件
func (s *chatService) Dispatch(ctx context.Context, adapter channel.Adapter, event *channel.InboundEvent) {
	switch event.Type {
	case channel.EventWebwidgetTriggered:
		// 用户打开浮窗或重返会话：复活旧会话或创建新会话，异步推送商品/订单卡片并执行团队路由规则
		s.async.GoSafe(func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			sessionID, err := adapter.EnsureActiveSession(bgCtx, event.ContactID, event.SourceID)
			if err != nil {
				global.Log.Warnf("处理WebWidget会话激活失败: %v", err)
				return
			}
			event.SessionID = sessionID

			s.checkAndSendCard(bgCtx, adapter, event)
			_ = adapter.AssignSession(bgCtx, event.SessionID, event.CustomAttrs, event.CurrentTeamID)
		})

	case channel.EventConversationResolved:
		// 会话解决事件：取消正在进行的AI处理协程
		s.cancelRunningTask(event.SessionID)

	case channel.EventMessageCreated:
		s.handleMessage(adapter, event.Message)
	}
}

// handleMessage 入站消息的前置校验与协程调度
func (s *chatService) handleMessage(adapter channel.Adapter, msg *channel.InboundMessage) {
	// 消息时效性检查 (防止处理超时堆积的消息，超过5分钟丢弃)
	if !msg.CreatedAt.IsZero() && time.Since(msg.CreatedAt) > 300*time.Second {
		global.Log.Debugf("忽略过期消息 ID: %s", msg.MessageID)
		return
	}

	// 幂等性检查: 避免各渠道 Webhook 重试导致的重复消费
	if global.RedisClient != nil && msg.MessageID != "" {
		if !global.RedisClient.AcquireCooldown(context.Background(), redis.KeyPrefixMessageHandled, msg.MessageID, 10*time.Minute) {
			global.Log.Debugf("忽略重复消息(幂等拦截) ID: %s", msg.MessageID)
			return
		}
	}

	//处理"人工客服"消息: 计入会话历史并刷新人工宽限期
	if !msg.IsFromUser && !msg.IsFromBot && !msg.IsPrivate && msg.Content != "" {
		s.activateHumanModeGracePeriod(context.Background(), msg.SessionID)

		// 严谨性修复：人工介入时，必须强制清除AI留存的转人工宽限期标志，防止用户秒回导致AI误判接管
		if global.RedisClient != nil {
			global.RedisClient.Del(context.Background(), fmt.Sprintf("%s%s", redis.KeyPrefixTransferGracePeriod, msg.SessionID))
		}

		s.appendHistoryIfExistsAsync(msg.SessionID, schema.AssistantMessage(msg.Content, nil))
		return
	}

	// 过滤非用户消息或私信备注
	if !msg.IsFromUser || msg.IsPrivate {
		return
	}

	// 消息内容为空且无附件时拦截，防止异常数据穿透
	if strings.TrimSpace(msg.Content) == "" && !msg.HasAttachments {
		return
	}

	// 在任务抢占与前置拦截之前，同步将用户消息持久化到已存在的 Redis 缓存中，
	// 防止连续发消息取消旧协程或命中附件/超长/转人工/人工接管分支时丢失该条用户提问
	var userMsgPersisted bool
	if s.history != nil && strings.TrimSpace(msg.Content) != "" {
		appendCtx, appendCancel := context.WithTimeout(context.Background(), 2*time.Second)
		userMsgPersisted, _ = s.history.AppendIfExists(appendCtx, msg.SessionID, schema.UserMessage(msg.Content))
		appendCancel()
	}

	// 异步更新卡片和团队路由 (应对用户直接发消息并未触发webwidget事件的场景补漏)
	s.async.GoSafe(func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		eventCopy := &channel.InboundEvent{
			SessionID:   msg.SessionID,
			CustomAttrs: msg.CustomAttrs,
		}
		s.checkAndSendCard(bgCtx, adapter, eventCopy)
		_ = adapter.AssignSession(bgCtx, msg.SessionID, msg.CustomAttrs, msg.CurrentTeamID)
	})

	// 收到用户消息时刷新人工模式宽限期
	s.refreshHumanModeGracePeriod(context.Background(), msg.SessionID)

	// 附件暂不支持AI处理，取消在途任务并异步转人工
	if msg.HasAttachments {
		s.cancelRunningTask(msg.SessionID)
		s.async.GoSafe(func() {
			s.transferToHuman(context.Background(), adapter, msg.SessionID, enum.TransferToHuman3, nil, string(enum.ReplyMsgUnsupportedAttachment))
		})
		return
	}

	cfg := global.Config()

	// 提示词过长保护，取消在途任务并异步转人工处理
	if cfg != nil && cfg.Ai.MaxPromptLength != nil && *cfg.Ai.MaxPromptLength > 0 && utf8.RuneCountInString(msg.Content) > int(*cfg.Ai.MaxPromptLength) {
		global.Log.Warnf("会话 %s 提问内容超长，转人工处理", msg.SessionID)
		s.cancelRunningTask(msg.SessionID)
		s.async.GoSafe(func() {
			s.transferToHuman(context.Background(), adapter, msg.SessionID, enum.TransferToHuman3, nil, string(enum.ReplyMsgPromptTooLong))
		})
		return
	}

	timeoutSec := int64(60)
	if cfg != nil && cfg.Ai.AsyncJobTimeout > 0 {
		timeoutSec = cfg.Ai.AsyncJobTimeout
	}
	asyncCtx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSec)*time.Second)
	// 在启动协程前同步登记凭证，确保按消息到达顺序严格抢占旧任务
	s.storeTask(msg.SessionID, msg.MessageID, cancel)

	// 开启异步任务管控与处理链路
	s.async.GoSafe(func() {
		var typingStarted bool
		defer func() {
			// 仅当当前任务未被新消息顶替且已开启输入指示时才关闭 Typing 状态
			if s.cleanupTask(msg.SessionID, msg.MessageID) && typingStarted {
				typingCtx, typingCancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = adapter.SendTyping(typingCtx, msg.SessionID, false)
				typingCancel()
			}
			cancel()
		}()

		s.processWorkflow(asyncCtx, adapter, msg, userMsgPersisted, &typingStarted)
	})
}

// processWorkflow 核心 Agent 对话编排流程（渠道前置守卫 -> Eino Graph -> 渠道后置输出与状态流转）
func (s *chatService) processWorkflow(ctx context.Context, adapter channel.Adapter, msg *channel.InboundMessage, userMsgPersisted bool, typingStarted *bool) {
	defer func() {
		if p := recover(); p != nil {
			// 任务被主动取消时静默退出，避免脏日志
			if errors.Is(ctx.Err(), context.Canceled) {
				return
			}
			if global.Log != nil {
				global.Log.Errorf("[processWorkflow] panic: %v", p)
			}
			// 超时/崩溃时使用新 Context 保底兜底转人工
			s.transferToHuman(context.WithoutCancel(ctx), adapter, msg.SessionID, enum.TransferToHuman2, nil, string(enum.ReplyMsgTransferError))
		}
	}()

	// 1. 快速路径：优先拦截显式转人工关键词；普通预设回复需在人工守卫后执行，避免人工接待期抢答
	answer, isTransfer := s.matchCannedResponse(msg.Content)
	if isTransfer {
		s.transferToHuman(ctx, adapter, msg.SessionID, enum.TransferToHuman1, nil)
		return
	}

	// 2. 渠道前置守卫：转人工宽限期与人工模式接管
	isGracePeriodOverride, shouldProceed := s.checkAndClaimSession(ctx, adapter, msg)
	if !shouldProceed {
		return
	}

	if answer != "" {
		if err := adapter.SendText(ctx, msg.SessionID, answer); err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(ctx.Err(), context.Canceled) && global.Log != nil {
				global.Log.Warnf("会话 %s 发送预设回复失败: %v", msg.SessionID, err)
			}
			return
		}
		if isGracePeriodOverride {
			s.resetSessionPendingAsync(adapter, msg.SessionID)
		}
		if userMsgPersisted {
			s.appendHistoryIfExistsAsync(msg.SessionID, schema.AssistantMessage(answer, nil))
		} else {
			s.appendHistoryIfExistsAsync(msg.SessionID,
				schema.UserMessage(msg.Content),
				schema.AssistantMessage(answer, nil),
			)
		}
		return
	}

	// 开启下游输入中状态指示
	if err := adapter.SendTyping(ctx, msg.SessionID, true); err == nil && typingStarted != nil {
		*typingStarted = true
	}

	// 3. 执行纯 Eino Graph 编排图（并发向量检索/历史拉取 -> 准备与直出判断 -> 分诊 -> ReAct）
	out, err := s.executeWorkflow(ctx, WorkflowInput{
		SessionID: msg.SessionID,
		Content:   msg.Content,
		Sender:    common.Sender{CustomAttributes: msg.CustomAttrs, Identifier: msg.Identifier},
		FetchHistory: func(fetchCtx context.Context) ([]*schema.Message, error) {
			return adapter.FetchRemoteHistory(fetchCtx, msg.SessionID)
		},
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return
		}
		if errors.Is(err, errHistoryFetch) {
			if global.Log != nil {
				global.Log.Warnf("会话 %s 获取历史记录失败，中止本次AI响应: %v", msg.SessionID, err)
			}
			return
		}
		if !errors.Is(err, embedding.ErrEmbeddingDown) && !errors.Is(err, llm.ErrLLMDown) && global.Log != nil {
			global.Log.Errorf("会话 %s AI工作流执行异常: %v", msg.SessionID, err)
		}
		s.transferToHuman(context.WithoutCancel(ctx), adapter, msg.SessionID, enum.TransferToHuman2, nil, string(enum.ReplyMsgTransferError))
		return
	}

	// 4. 渠道后置处理：依据编排结果执行发送、宽限期状态改回或转人工
	switch out.Action {
	case workflowActionAbort:
		return
	case workflowActionTransfer:
		transferCtx := ctx
		if out.UseWithoutCancel {
			transferCtx = context.WithoutCancel(ctx)
		}
		if out.TransferReply != "" {
			s.transferToHuman(transferCtx, adapter, msg.SessionID, out.TransferReason, out.Triage, out.TransferReply)
		} else {
			s.transferToHuman(transferCtx, adapter, msg.SessionID, out.TransferReason, out.Triage)
		}
	case workflowActionReply:
		if err := adapter.SendText(ctx, msg.SessionID, out.Reply); err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(ctx.Err(), context.Canceled) && global.Log != nil {
				global.Log.Errorf("会话 %s 发送AI回复失败: %v", msg.SessionID, err)
			}
			return
		}

		// 如果在宽限期内 AI 成功处理并回复，则将会话状态安全地改回机器人(pending)
		if out.ResetPending && isGracePeriodOverride {
			s.resetSessionPendingAsync(adapter, msg.SessionID)
		}

		// 异步原子追加上下文至 Redis（若当前用户消息尚未入缓存，则一并补齐）
		toSave := make([]*schema.Message, 0, 2+len(out.Intermediates))
		if !userMsgPersisted && !out.UserMsgCached {
			toSave = append(toSave, schema.UserMessage(msg.Content))
		}
		toSave = append(toSave, out.Intermediates...)
		toSave = append(toSave, schema.AssistantMessage(out.Reply, nil))
		s.appendHistoryIfExistsAsync(msg.SessionID, toSave...)
	}
}

func (s *chatService) appendHistoryIfExistsAsync(sessionID string, messages ...*schema.Message) {
	if s.history == nil || len(messages) == 0 {
		return
	}
	s.async.GoSafe(func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = s.history.AppendIfExists(bgCtx, sessionID, messages...)
	})
}

// checkAndClaimSession 处理转人工宽限期与人工模式接管判定，返回 (是否命中转人工宽限期覆盖, 是否允许 AI 继续处理)
func (s *chatService) checkAndClaimSession(ctx context.Context, adapter channel.Adapter, msg *channel.InboundMessage) (bool, bool) {
	if global.RedisClient == nil {
		if msg.Status == string(chatwoot.ConversationStatusOpen) {
			// 无 Redis 的保底逻辑
			global.Log.Debugf("会话 %s 处于人工客服接待中(open)，AI跳过介入", msg.SessionID)
			return false, false
		}
		return false, true
	}

	transferGracePeriodKey := fmt.Sprintf("%s%s", redis.KeyPrefixTransferGracePeriod, msg.SessionID)
	if global.RedisClient.Get(ctx, transferGracePeriodKey).Err() == nil {
		global.Log.Debugf("会话 %s 处于转人工宽限期，AI将尝试处理新消息", msg.SessionID)
		return true, true
	}

	if msg.Status == string(chatwoot.ConversationStatusOpen) {
		humanModeKey := fmt.Sprintf("%s%s", redis.KeyPrefixHumanModeActive, msg.SessionID)
		if global.RedisClient.Get(ctx, humanModeKey).Err() == nil {
			global.Log.Debugf("会话 %s 处于人工模式宽限期内，AI跳过介入", msg.SessionID)
			return false, false
		}

		// 人工超时，AI自动接管
		if err := adapter.SetSessionPending(ctx, msg.SessionID); err != nil {
			global.Log.Errorf("尝试接管会话 %s 失败: %v", msg.SessionID, err)
			return false, false
		}
		global.Log.Debugf("会话 %s 人工宽限期已过，AI已成功接管", msg.SessionID)
	}
	return false, true
}

func (s *chatService) resetSessionPendingAsync(adapter channel.Adapter, sessionID string) {
	s.async.GoSafe(func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if global.RedisClient != nil {
			key := fmt.Sprintf("%s%s", redis.KeyPrefixTransferGracePeriod, sessionID)
			if global.RedisClient.Get(bgCtx, key).Err() == nil {
				_ = adapter.SetSessionPending(bgCtx, sessionID)
				global.Log.Debugf("在宽限期内AI成功响应，已将会话 %s 状态改回 pending", sessionID)
			}
		}
	})
}

func (s *chatService) appendHistoryAsync(sessionID string, messages ...*schema.Message) {
	if s.history == nil || len(messages) == 0 {
		return
	}
	s.async.GoSafe(func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.history.Append(bgCtx, sessionID, messages...)
	})
}

// noGracePeriodReasons 定义哪些转人工原因不需要设置宽限期
var noGracePeriodReasons = []enum.TransferToHuman{
	enum.TransferToHuman1,
	enum.TransferToHuman4,
	enum.TransferToHuman5,
	enum.TransferToHuman6,
}

// transferToHuman 统一封装转人工操作：判定文案、冷却控制、激活宽限期并变更渠道会话状态
func (s *chatService) transferToHuman(ctx context.Context, adapter channel.Adapter, sessionID string, reason enum.TransferToHuman, triage *common.TriageResult, replyMsg ...string) {
	if errors.Is(ctx.Err(), context.Canceled) {
		global.Log.Debugf("会话 %s 任务被主动取消（非超时），跳过转人工操作", sessionID)
		return
	}
	opCtx, opCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer opCancel()

	// 1. 提前激活“人工模式宽限期”
	s.activateHumanModeGracePeriod(opCtx, sessionID)

	cfg := global.Config()
	// 2. 同步设置转人工专属宽限期标志（独立于上游超时上下文，防止超时转人工写丢宽限期）
	if cfg != nil && cfg.Ai.TransferGracePeriod != nil && *cfg.Ai.TransferGracePeriod > 0 && !slices.Contains(noGracePeriodReasons, reason) {
		if global.RedisClient != nil {
			key := fmt.Sprintf("%s%s", redis.KeyPrefixTransferGracePeriod, sessionID)
			_ = global.RedisClient.Set(opCtx, key, "1", time.Duration(*cfg.Ai.TransferGracePeriod)*time.Second).Err()
		}
	}

	// 3. 确定面向客户的提示文案：解耦宽限期判断，精准区分业务场景
	userMsg := ""
	isExplicitRequest := false // 标识是否为用户主动诉求
	if len(replyMsg) > 0 && replyMsg[0] != "" {
		userMsg = replyMsg[0]
	} else if reason == enum.TransferToHuman1 || reason == enum.TransferToHuman4 {
		// "用户要求转接" 或 "用户情绪激动"
		userMsg = string(enum.ReplyMsgTransferSuccess)
		isExplicitRequest = true
	} else {
		// "系统错误" 或 "自动兜底"
		userMsg = string(enum.ReplyMsgTransferError)
	}

	// 4. Redis 防抖冷却，避免并发重发转接提示
	shouldSendMessage := false
	if userMsg != "" {
		var cooldownSec int64
		if cfg != nil {
			cooldownSec = cfg.Ai.TransferMsgCooldown
		}
		ttl := time.Duration(cmp.Or(cooldownSec, 300)) * time.Second
		if isExplicitRequest || global.RedisClient == nil || global.RedisClient.AcquireCooldown(opCtx, redis.KeyPrefixTransferMsgSent, sessionID, ttl) {
			shouldSendMessage = true
		} else {
			global.Log.Debugf("会话 %s 自动化转人工提示处于冷却中，跳过发送", sessionID)
		}
	}

	finalMsg := ""
	if shouldSendMessage {
		finalMsg = userMsg
	}

	note := string(reason)
	if triage != nil {
		note = fmt.Sprintf("%s【%s】【%s】【%s】", reason, triage.Intent, triage.Urgency, triage.Emotion)
	}

	// 5. 调度渠道适配器执行最终操作 (使用独立的超时上下文，防止因上游超时导致转接API调用失败)
	transferCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = adapter.TransferToHuman(transferCtx, sessionID, enum.TransferToHuman(note), finalMsg)
}

// trimHistory 根据配置的轮数倒序修剪历史记录，防止长对话导致的 Token 溢出
func (s *chatService) trimHistory(history []*schema.Message, maxRounds int) []*schema.Message {
	if len(history) == 0 || maxRounds <= 0 {
		return []*schema.Message{}
	}

	result := make([]*schema.Message, 0, len(history))
	rounds := 0

	for _, msg := range slices.Backward(history) {
		if msg == nil {
			continue
		}
		if rounds >= maxRounds {
			break
		}
		if msg.Role == schema.User {
			rounds++
		}
		result = append(result, msg)
	}

	// 恢复原有的时间线顺序
	slices.Reverse(result)
	return result
}

// checkAndSendCard 防抖去重，避免并发拉起或重复下发商品/订单卡片
func (s *chatService) checkAndSendCard(ctx context.Context, adapter channel.Adapter, event *channel.InboundEvent) {
	attrs := event.CustomAttrs
	if attrs.GoodsID == "" && attrs.OrderID == "" {
		return
	}

	if global.RedisClient == nil {
		_ = adapter.SendCard(ctx, event.SessionID, attrs)
		return
	}

	// 分布式锁拦截并发激增 (例如同时触发激活与消息事件)
	lockKey := fmt.Sprintf("%s%s", redis.KeyPrefixProductCardLock, event.SessionID)
	acquired, err := global.RedisClient.SetNX(ctx, lockKey, 1, 5*time.Second).Result()
	if err != nil || !acquired {
		global.Log.Debugf("会话 %s 正在处理发送卡片中，本次并发请求跳过", event.SessionID)
		return
	}
	defer func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = global.RedisClient.Del(bgCtx, lockKey)
	}()

	var ttl time.Duration
	if cfg := global.Config(); cfg != nil && cfg.Ai.ItemCardTTL != nil && *cfg.Ai.ItemCardTTL > 0 {
		ttl = time.Duration(*cfg.Ai.ItemCardTTL) * time.Second
	}

	// 商品卡片发送校验
	if attrs.GoodsID != "" {
		key := fmt.Sprintf("%s%s", redis.KeyPrefixLastProductSent, event.SessionID)
		if lastID, _ := global.RedisClient.Get(ctx, key).Result(); lastID != attrs.GoodsID {
			if err := adapter.SendCard(ctx, event.SessionID, attrs); err == nil && ttl > 0 {
				_ = global.RedisClient.Set(ctx, key, attrs.GoodsID, ttl).Err()
			}
		}
		return
	}

	// 订单卡片发送校验
	if attrs.OrderID != "" {
		key := fmt.Sprintf("%s%s", redis.KeyPrefixLastOrderSent, event.SessionID)
		if lastID, _ := global.RedisClient.Get(ctx, key).Result(); lastID != attrs.OrderID {
			if err := adapter.SendCard(ctx, event.SessionID, attrs); err == nil && ttl > 0 {
				_ = global.RedisClient.Set(ctx, key, attrs.OrderID, ttl).Err()
			}
		}
	}
}

// storeTask 注册活跃任务，自动取消同会话旧任务
func (s *chatService) storeTask(sessionID, messageID string, cancel context.CancelFunc) {
	global.ActiveLLMTasks.Lock()
	defer global.ActiveLLMTasks.Unlock()
	id := utils.ParseUint(sessionID)
	mID := utils.ParseUint(messageID)
	if old, ok := global.ActiveLLMTasks.Data[id]; ok {
		old.Cancel()
	}
	global.ActiveLLMTasks.Data[id] = common.TaskInfo{Cancel: cancel, MessageID: mID}
}

// cleanupTask 释放任务并返回是否仍为当前拥有者
func (s *chatService) cleanupTask(sessionID, messageID string) bool {
	global.ActiveLLMTasks.Lock()
	defer global.ActiveLLMTasks.Unlock()
	id := utils.ParseUint(sessionID)
	mID := utils.ParseUint(messageID)
	if task, ok := global.ActiveLLMTasks.Data[id]; ok && task.MessageID == mID {
		delete(global.ActiveLLMTasks.Data, id)
		return true
	}
	return false
}

// cancelRunningTask 取消正在运行的任务
func (s *chatService) cancelRunningTask(sessionID string) {
	global.ActiveLLMTasks.Lock()
	defer global.ActiveLLMTasks.Unlock()
	id := utils.ParseUint(sessionID)
	if task, ok := global.ActiveLLMTasks.Data[id]; ok {
		task.Cancel()
		delete(global.ActiveLLMTasks.Data, id)
	}
}
