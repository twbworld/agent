package user

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sashabaranov/go-openai"
	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/channel"
	"github.com/twbworld/agent/internal/chatwoot"
	"github.com/twbworld/agent/internal/embedding"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/internal/redis"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/enum"
	serviceCommon "github.com/twbworld/agent/service/common"
	"golang.org/x/sync/errgroup"
)

type ctxKeyTriage struct{}

// ChatService 定义会话消息核心编排服务接口
type ChatService interface {
	// 支持配置热重载转人工关键词
	UpdateTransferKeywords(keywords []string)
	Dispatch(ctx context.Context, adapter channel.Adapter, event *channel.InboundEvent)
}

type chatService struct {
	async            serviceCommon.AsyncService
	alert            serviceCommon.AlertService
	vector           VectorService
	history          HistoryService
	llm              LLMService
	mu               sync.RWMutex
	transferKeywords map[string]struct{}
}

func NewChatService(async serviceCommon.AsyncService, alert serviceCommon.AlertService, vector VectorService, history HistoryService, llm LLMService) ChatService {
	s := &chatService{
		async:   async,
		alert:   alert,
		vector:  vector,
		history: history,
		llm:     llm,
	}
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
	answer, _ := global.CannedResponses.Data[trimmed]
	global.CannedResponses.RUnlock()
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

	// 处理"人工客服"消息: 计入会话历史并刷新人工宽限期
	if !msg.IsFromUser && !msg.IsFromBot && !msg.IsPrivate && msg.Content != "" {
		s.activateHumanModeGracePeriod(context.Background(), msg.SessionID)

		// 严谨性修复：人工介入时，必须强制清除AI留存的转人工宽限期标志，防止用户秒回导致AI误判接管
		if global.RedisClient != nil {
			global.RedisClient.Del(context.Background(), fmt.Sprintf("%s%s", redis.KeyPrefixTransferGracePeriod, msg.SessionID))
		}

		s.async.GoSafe(func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = s.history.Append(bgCtx, msg.SessionID, common.LLMMessage{
				Role:    openai.ChatMessageRoleAssistant,
				Content: msg.Content,
			})
		})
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

	// 附件暂不支持AI处理，直接转人工
	if msg.HasAttachments {
		s.transferToHuman(context.Background(), adapter, msg.SessionID, enum.TransferToHuman3, string(enum.ReplyMsgUnsupportedAttachment))
		return
	}

	// 提示词过长保护，转人工处理
	if maxLen := *global.Config().Ai.MaxPromptLength; maxLen > 0 && utf8.RuneCountInString(msg.Content) > int(maxLen) {
		global.Log.Warnf("会话 %s 提问内容超长，转人工处理", msg.SessionID)
		s.transferToHuman(context.Background(), adapter, msg.SessionID, enum.TransferToHuman3, string(enum.ReplyMsgPromptTooLong))
		return
	}

	// 开启异步任务管控与处理链路
	s.async.GoSafe(func() {
		timeout := time.Duration(global.Config().Ai.AsyncJobTimeout) * time.Second
		asyncCtx, cancel := context.WithTimeout(context.Background(), timeout)

		// 登记当前任务持有凭证，自动中断同一会话未完成的历史旧任务
		s.storeTask(msg.SessionID, msg.MessageID, cancel)

		defer func() {
			// 仅当当前任务未被新消息顶替时才关闭 Typing 状态
			if s.cleanupTask(msg.SessionID, msg.MessageID) {
				_ = adapter.SendTyping(context.Background(), msg.SessionID, false)
			}
			cancel()
		}()

		s.processWorkflow(asyncCtx, adapter, msg)
	})
}

// processWorkflow 核心 Agent 对话编排流程 (命中词库 -> 宽限期 -> RAG检索 -> Triage分诊 -> ReAct生成)
func (s *chatService) processWorkflow(ctx context.Context, adapter channel.Adapter, msg *channel.InboundMessage) {
	defer func() {
		if p := recover(); p != nil {
			// 任务被主动取消时静默退出，避免脏日志
			if errors.Is(ctx.Err(), context.Canceled) {
				return
			}
			global.Log.Errorf("[processWorkflow] panic: %v", p)
			// 超时/崩溃时使用新 Context 保底兜底转人工
			s.transferToHuman(context.WithoutCancel(ctx), adapter, msg.SessionID, enum.TransferToHuman2, string(enum.ReplyMsgTransferError))
		}
	}()

	// 1. 快速路径：同步匹配预设知识库与转人工关键词
	answer, isTransfer := s.matchCannedResponse(msg.Content)
	if isTransfer {
		s.transferToHuman(ctx, adapter, msg.SessionID, enum.TransferToHuman1)
		return
	}
	if answer != "" {
		_ = adapter.SendText(ctx, msg.SessionID, answer)
		s.async.GoSafe(func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = s.history.Append(bgCtx, msg.SessionID,
				common.LLMMessage{Role: openai.ChatMessageRoleUser, Content: msg.Content},
				common.LLMMessage{Role: openai.ChatMessageRoleAssistant, Content: answer},
			)
		})
		return
	}

	// --- 2. 统筹判断：转人工宽限期与人工模式接管 ---
	var isGracePeriodOverride bool
	if global.RedisClient != nil {
		transferGracePeriodKey := fmt.Sprintf("%s%s", redis.KeyPrefixTransferGracePeriod, msg.SessionID)
		if global.RedisClient.Get(ctx, transferGracePeriodKey).Err() == nil {
			global.Log.Debugf("会话 %s 处于转人工宽限期，AI将尝试处理新消息", msg.SessionID)
			isGracePeriodOverride = true
		} else if msg.Status == string(chatwoot.ConversationStatusOpen) {
			humanModeKey := fmt.Sprintf("%s%s", redis.KeyPrefixHumanModeActive, msg.SessionID)
			if global.RedisClient.Get(ctx, humanModeKey).Err() == nil {
				global.Log.Debugf("会话 %s 处于人工模式宽限期内，AI跳过介入", msg.SessionID)
				return
			}

			// 人工超时，AI自动接管
			if err := adapter.SetSessionPending(ctx, msg.SessionID); err != nil {
				global.Log.Errorf("尝试接管会话 %s 失败: %v", msg.SessionID, err)
				return
			}
			global.Log.Debugf("会话 %s 人工宽限期已过，AI已成功接管", msg.SessionID)
		}
	} else if msg.Status == string(chatwoot.ConversationStatusOpen) {
		// 无 Redis 的保底逻辑
		global.Log.Debugf("会话 %s 处于人工客服接待中(open)，AI跳过介入", msg.SessionID)
		return
	}

	// 开启下游输入中状态指示
	_ = adapter.SendTyping(ctx, msg.SessionID, true)

	// 3. 并发双路 I/O：向量相似检索与会话上下文读取
	var vectorResults []dao.SearchResult
	var vectorErr error
	var history []common.LLMMessage
	eg, egCtx := errgroup.WithContext(ctx)

	eg.Go(func() error {
		var err error
		vectorResults, err = s.vector.Search(egCtx, msg.Content)
		if err != nil {
			vectorErr = err
		}
		return nil
	})
	eg.Go(func() error {
		var err error
		history, err = s.history.GetOrFetch(egCtx, msg.SessionID, msg.Content, func(fetchCtx context.Context) ([]common.LLMMessage, error) {
			return adapter.FetchRemoteHistory(fetchCtx, msg.SessionID, msg.Content)
		})
		return err
	})

	if err := eg.Wait(); err != nil || errors.Is(ctx.Err(), context.Canceled) {
		return
	}

	if errors.Is(vectorErr, embedding.ErrEmbeddingDown) {
		s.alert.SendAlert(ctx, "embedding_down", fmt.Sprintf("🚨 Embedding向量化服务宕机/不可用: %v", vectorErr), 5*time.Minute)
		s.transferToHuman(context.WithoutCancel(ctx), adapter, msg.SessionID, enum.TransferToHuman2, string(enum.ReplyMsgTransferError))
		return
	}

	// 4. 向量高相似度置信度命中：跳过大型模型直接回复
	if len(vectorResults) > 0 && vectorResults[0].Similarity >= global.Config().Ai.VectorSimilarityThreshold {
		hitAnswer := vectorResults[0].Answer
		global.Log.Debugf("会话 %s 向量相似度命中直接回答: %.4f", msg.SessionID, vectorResults[0].Similarity)
		_ = adapter.SendText(ctx, msg.SessionID, hitAnswer)
		s.async.GoSafe(func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = s.history.Append(bgCtx, msg.SessionID,
				common.LLMMessage{Role: openai.ChatMessageRoleUser, Content: msg.Content},
				common.LLMMessage{Role: openai.ChatMessageRoleAssistant, Content: hitAnswer},
			)
		})
		return
	}

	// --- 历史消息轮数修剪 ---
	if *global.Config().Ai.ChatMaxHistoryRounds > 0 {
		history = s.trimHistory(history, int(*global.Config().Ai.ChatMaxHistoryRounds))
	}

	if global.LLMService == nil {
		global.Log.Debugf("会话 %s: LLM服务未启用，平滑转接人工客服", msg.SessionID)
		s.transferToHuman(ctx, adapter, msg.SessionID, enum.TransferToHuman2, string(enum.ReplyMsgTransferError))
		return
	}

	// 5. 统一过滤并构造 RAG 候选集 (同时供给分诊台参考与后续 ReAct 循环)
	var refDocs []dao.SearchResult
	for _, v := range vectorResults {
		if v.Similarity >= global.Config().Ai.VectorSearchMinSimilarity {
			refDocs = append(refDocs, v)
		}
	}

	global.Log.Debugf("向量高相关结果====%+v", refDocs)

	// 从高相关候选集中截取前 N 个问题提供给分诊台
	var triageQuestions []string
	limit := min(len(refDocs), int(*global.Config().Ai.TriageContextQuestions))
	for _, v := range refDocs[:limit] {
		triageQuestions = append(triageQuestions, v.Question)
	}

	// 6. 分诊台预研判 (Triage)
	var triageHistory []common.LLMMessage
	if len(history) > 0 {
		triageHistory = s.trimHistory(history, int(*global.Config().Ai.TriageMaxHistoryRounds))
	}

	//分诊台独立的超时控制，防止小模型阻塞主链路
	triageTimeout := time.Duration(global.Config().LLM.Triage.Timeout) * time.Second
	triageCtx, triageCancel := context.WithTimeout(ctx, triageTimeout)
	defer triageCancel()

	//传入 triageCtx 与 triageHistory
	triage, err := s.llm.Triage(triageCtx, msg.Content, triageHistory, triageQuestions, common.Sender{CustomAttributes: msg.CustomAttrs})

	global.Log.Debugf("分诊台结果====%+v", triage)

	if errors.Is(err, llm.ErrLLMDown) {
		s.alert.SendAlert(ctx, "llm_down", fmt.Sprintf("🚨 LLM分诊台服务宕机/不可用: %v", err), 5*time.Minute)
		s.transferToHuman(context.WithoutCancel(ctx), adapter, msg.SessionID, enum.TransferToHuman2, string(enum.ReplyMsgTransferError))
		return
	}

	if err == nil && triage != nil {
		ctx = context.WithValue(ctx, ctxKeyTriage{}, triage)

		// 用户明确转人工、检测到负向激动情绪 或 识别到极端紧急情况(Urgency)
		if enum.TriageIntent(triage.Intent) == enum.TriageIntentRequestHuman {
			s.transferToHuman(ctx, adapter, msg.SessionID, enum.TransferToHuman1)
			return
		} else if enum.TriageEmotion(triage.Emotion) == enum.TriageEmotionNegative {
			s.transferToHuman(ctx, adapter, msg.SessionID, enum.TransferToHuman4)
			return
		} else if enum.TriageUrgency(triage.Urgency) == enum.TriageUrgencyHigh {
			s.transferToHuman(ctx, adapter, msg.SessionID, enum.TransferToHuman6)
			return
		}

		// 拦截闲聊/与商城业务无关话题
		if enum.TriageIntent(triage.Intent) == enum.TriageIntentOffTopic {
			_ = adapter.SendText(ctx, msg.SessionID, string(enum.ReplyMsgOffTopic))
			s.async.GoSafe(func() {
				bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = s.history.Append(bgCtx, msg.SessionID,
					common.LLMMessage{Role: openai.ChatMessageRoleUser, Content: msg.Content},
					common.LLMMessage{Role: openai.ChatMessageRoleAssistant, Content: string(enum.ReplyMsgOffTopic)},
				)
			})
			return
		}
		// 分诊台精准匹配预设回复 (MatchedQuestionIndex 对应 refDocs[:limit] 1-based 索引)
		if triage.MatchedQuestionIndex > 0 && triage.MatchedQuestionIndex <= limit {
			hitAnswer := refDocs[triage.MatchedQuestionIndex-1].Answer
			global.Log.Debugf("[%s] 分诊台置信命中相关问题直接回答: [%s]", msg.Content, hitAnswer)
			_ = adapter.SendText(ctx, msg.SessionID, hitAnswer)

			// 命中分诊问题后，异步将用户提问及 AI 快速回答追加到历史上下文缓存中
			s.async.GoSafe(func() {
				bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = s.history.Append(bgCtx, msg.SessionID,
					common.LLMMessage{Role: openai.ChatMessageRoleUser, Content: msg.Content},
					common.LLMMessage{Role: openai.ChatMessageRoleAssistant, Content: hitAnswer},
				)
			})
			return
		}
	}

	llmResp, intermediates, err := s.llm.RunReActLoop(ctx, &common.ChatRequest{
		Content:      msg.Content,
		Conversation: common.Conversation{ID: s.toUint(msg.SessionID)},
	}, refDocs, history, common.Sender{CustomAttributes: msg.CustomAttrs, Identifier: msg.Identifier})

	// global.Log.Debugf("ReActLLM结果===%s===%s===%t", llmResp.Reply, string(llmResp.TransferReason), llmResp.TransferToHuman)

	if err != nil || llmResp == nil {
		// 如果任务被新消息取代（Canceled），静默退出，不要发错误兜底转人工
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			global.Log.Debugf("会话 %s 的AI任务被主动取消，静默退出", msg.SessionID)
			return
		}
		if errors.Is(err, llm.ErrLLMDown) {
			s.alert.SendAlert(ctx, "llm_down", fmt.Sprintf("🚨 LLM大模型服务宕机/不可用: %v", err), 5*time.Minute)
		}

		reason := enum.TransferToHuman2
		if err == nil {
			reason = enum.TransferToHuman5
		}
		s.transferToHuman(context.WithoutCancel(ctx), adapter, msg.SessionID, reason, string(enum.ReplyMsgTransferError))
		return
	}

	// ReAct主动触发转人工工具
	if llmResp.TransferToHuman {
		s.transferToHuman(ctx, adapter, msg.SessionID, cmp.Or(llmResp.TransferReason, enum.TransferToHuman5))
		return
	}

	// LLM幻觉/空回复兜底拦截
	if llmResp.Reply == "" {
		global.Log.Warnf("会话 %s LLM返回空回复，兜底转人工", msg.SessionID)
		// 使用 WithoutCancel 防止原 ctx 已超时导致转人工API调用失败
		s.transferToHuman(context.WithoutCancel(ctx), adapter, msg.SessionID, enum.TransferToHuman5, string(enum.ReplyMsgTransferError))
		return
	}

	// 6. 发送最终回复
	_ = adapter.SendText(ctx, msg.SessionID, llmResp.Reply)

	// 7. 如果在宽限期内AI成功处理并回复，则将会话状态安全地改回机器人(pending)
	if isGracePeriodOverride {
		s.async.GoSafe(func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if global.RedisClient != nil {
				key := fmt.Sprintf("%s%s", redis.KeyPrefixTransferGracePeriod, msg.SessionID)
				if global.RedisClient.Get(bgCtx, key).Err() == nil {
					_ = adapter.SetSessionPending(bgCtx, msg.SessionID)
					global.Log.Debugf("在宽限期内AI成功响应，已将会话 %s 状态改回 pending", msg.SessionID)
				}
			}
		})
	}

	// 7. 异步原子追加完整上下文至 Redis
	s.async.GoSafe(func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		toSave := make([]common.LLMMessage, 0, 2+len(intermediates))
		toSave = append(toSave, common.LLMMessage{Role: openai.ChatMessageRoleUser, Content: msg.Content})
		toSave = append(toSave, intermediates...)
		toSave = append(toSave, common.LLMMessage{Role: openai.ChatMessageRoleAssistant, Content: llmResp.Reply})
		_ = s.history.Append(bgCtx, msg.SessionID, toSave...)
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
func (s *chatService) transferToHuman(ctx context.Context, adapter channel.Adapter, sessionID string, reason enum.TransferToHuman, replyMsg ...string) {
	if errors.Is(ctx.Err(), context.Canceled) {
		global.Log.Debugf("会话 %s 任务被主动取消（非超时），跳过转人工操作", sessionID)
		return
	}
	// 1. 提前激活“人工模式宽限期”
	s.activateHumanModeGracePeriod(context.Background(), sessionID)

	// 2. 同步设置转人工专属宽限期标志
	gracePeriodPtr := global.Config().Ai.TransferGracePeriod
	if gracePeriodPtr != nil && *gracePeriodPtr > 0 && !slices.Contains(noGracePeriodReasons, reason) {
		if global.RedisClient != nil {
			key := fmt.Sprintf("%s%s", redis.KeyPrefixTransferGracePeriod, sessionID)
			_ = global.RedisClient.Set(ctx, key, "1", time.Duration(*gracePeriodPtr)*time.Second).Err()
		}
	}

	// 3. 确定面向客户的提示文案：解耦宽限期判断，精准区分业务场景
	userMsg := ""
	isExplicitRequest := false // [新增] 标识是否为用户主动诉求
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
		ttl := time.Duration(cmp.Or(global.Config().Ai.TransferMsgCooldown, 300)) * time.Second
		if isExplicitRequest || global.RedisClient == nil || global.RedisClient.AcquireCooldown(ctx, redis.KeyPrefixTransferMsgSent, sessionID, ttl) {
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
	if triage, ok := ctx.Value(ctxKeyTriage{}).(*common.TriageResult); ok && triage != nil {
		note = fmt.Sprintf("%s【%s】【%s】【%s】", reason, triage.Intent, triage.Urgency, triage.Emotion)
	}

	// 5. 调度渠道适配器执行最终操作 (使用独立的超时上下文，防止因上游超时导致转接API调用失败)
	transferCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = adapter.TransferToHuman(transferCtx, sessionID, enum.TransferToHuman(note), finalMsg)
}

// trimHistory 根据配置的轮数倒序修剪历史记录，防止长对话导致的 Token 溢出
func (s *chatService) trimHistory(history []common.LLMMessage, maxRounds int) []common.LLMMessage {
	if len(history) == 0 || maxRounds <= 0 {
		return []common.LLMMessage{}
	}

	result := make([]common.LLMMessage, 0, len(history))
	rounds := 0

	for _, msg := range slices.Backward(history) {
		if rounds >= maxRounds {
			break
		}
		if msg.Role == openai.ChatMessageRoleUser {
			rounds++
		}
		result = append(result, msg)
	}

	// 由于是倒序遍历，需要再次翻转恢复原有的时间线顺序
	for i, j := 0, len(result)-1; i < j; i, j = i+1, j-1 {
		result[i], result[j] = result[j], result[i]
	}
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

	ttl := time.Duration(*global.Config().Ai.ItemCardTTL) * time.Second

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
	id := s.toUint(sessionID)
	mID := s.toUint(messageID)
	if old, ok := global.ActiveLLMTasks.Data[id]; ok {
		old.Cancel()
	}
	global.ActiveLLMTasks.Data[id] = common.TaskInfo{Cancel: cancel, MessageID: mID}
}

// cleanupTask 释放任务并返回是否仍为当前拥有者
func (s *chatService) cleanupTask(sessionID, messageID string) bool {
	global.ActiveLLMTasks.Lock()
	defer global.ActiveLLMTasks.Unlock()
	id := s.toUint(sessionID)
	mID := s.toUint(messageID)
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
	id := s.toUint(sessionID)
	if task, ok := global.ActiveLLMTasks.Data[id]; ok {
		task.Cancel()
		delete(global.ActiveLLMTasks.Data, id)
	}
}

func (s *chatService) toUint(str string) uint {
	val, _ := strconv.ParseUint(str, 10, 64)
	return uint(val)
}
