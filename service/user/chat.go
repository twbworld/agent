package user

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/sashabaranov/go-openai"
	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/channel"
	"github.com/twbworld/agent/internal/redis"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/enum"
	serviceCommon "github.com/twbworld/agent/service/common"
	"golang.org/x/sync/errgroup"
)

// ChatService 定义会话消息核心编排服务接口
type ChatService interface {
	Dispatch(ctx context.Context, adapter channel.Adapter, event *channel.InboundEvent)
}

type chatService struct {
	async   serviceCommon.AsyncService
	action  ActionService
	vector  VectorService
	history HistoryService
	llm     LLMService
}

func NewChatService(
	async serviceCommon.AsyncService,
	action ActionService,
	vector VectorService,
	history HistoryService,
	llm LLMService,
) ChatService {
	return &chatService{
		async:   async,
		action:  action,
		vector:  vector,
		history: history,
		llm:     llm,
	}
}

// Dispatch 统筹分发渠道标准化事件
func (s *chatService) Dispatch(ctx context.Context, adapter channel.Adapter, event *channel.InboundEvent) {
	switch event.Type {
	case channel.EventSessionTriggered:
		// 用户打开浮窗或重返会话：异步推送商品/订单卡片并执行团队路由规则
		s.async.GoSafe(func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = adapter.SendCard(bgCtx, event.SessionID, event.CustomAttrs)
			_ = adapter.AssignSession(bgCtx, event.SessionID, event.CustomAttrs)
		})

	case channel.EventSessionResolved:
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
		key := fmt.Sprintf("%s%s", redis.KeyPrefixMessageHandled, msg.MessageID)
		if ok, err := global.RedisClient.SetNX(context.Background(), key, 1, 10*time.Minute).Result(); err == nil && !ok {
			global.Log.Debugf("忽略重复消息(幂等拦截) ID: %s", msg.MessageID)
			return
		}
	}

	// 处理"人工客服"消息: 计入会话历史并刷新人工宽限期
	if !msg.IsFromUser && !msg.IsPrivate && msg.Content != "" {
		s.action.ActivateHumanModeGracePeriod(context.Background(), s.toUint(msg.SessionID))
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

	// 收到用户消息时刷新人工模式宽限期
	s.action.RefreshHumanModeGracePeriod(context.Background(), s.toUint(msg.SessionID))

	// 附件暂不支持AI处理，直接转人工
	if msg.HasAttachments {
		_ = adapter.TransferToHuman(context.Background(), msg.SessionID, enum.TransferToHuman3, string(enum.ReplyMsgUnsupportedAttachment))
		return
	}

	// 提示词过长保护，转人工处理
	if utf8.RuneCountInString(msg.Content) > int(global.Config().Ai.MaxPromptLength) {
		global.Log.Warnf("会话 %s 提问内容超长，转人工处理", msg.SessionID)
		_ = adapter.TransferToHuman(context.Background(), msg.SessionID, enum.TransferToHuman3, string(enum.ReplyMsgPromptTooLong))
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
			_ = adapter.TransferToHuman(context.Background(), msg.SessionID, enum.TransferToHuman2, string(enum.ReplyMsgLLMError))
		}
	}()

	// 1. 快速路径：同步匹配预设知识库与转人工关键词
	answer, isTransfer, _ := s.action.MatchCannedResponse(&common.ChatRequest{Content: msg.Content})
	if isTransfer {
		_ = adapter.TransferToHuman(ctx, msg.SessionID, enum.TransferToHuman1)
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

	// 2. 人工宽限期拦截：人工客服活跃期间AI不介入
	humanModeKey := fmt.Sprintf("%s%s", redis.KeyPrefixHumanModeActive, msg.SessionID)
	if global.RedisClient != nil && global.RedisClient.Get(ctx, humanModeKey).Err() == nil {
		global.Log.Debugf("会话 %s 处于人工模式宽限期内，AI跳过介入", msg.SessionID)
		return
	}

	// 开启下游输入中状态指示
	_ = adapter.SendTyping(ctx, msg.SessionID, true)

	// 3. 并发双路 I/O：向量相似检索与会话上下文读取
	var vectorResults []dao.SearchResult
	var history []common.LLMMessage
	eg, egCtx := errgroup.WithContext(ctx)

	eg.Go(func() error {
		vectorResults, _ = s.vector.Search(egCtx, msg.Content)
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

	// 5. 分诊台预研判 (Triage)：意图分类、情绪识别与无关话题过滤
	var triageQuestions []string
	limit := min(len(vectorResults), int(global.Config().Ai.TriageContextQuestions))
	for _, v := range vectorResults[:limit] {
		triageQuestions = append(triageQuestions, v.Question)
	}

	triage, err := s.llm.Triage(ctx, msg.Content, history, triageQuestions, common.Sender{CustomAttributes: msg.CustomAttrs})
	if err == nil && triage != nil {
		// 用户明确转人工或检测到负向激动情绪
		if enum.TriageIntent(triage.Intent) == enum.TriageIntentRequestHuman ||
			slices.Contains([]string{string(enum.TriageEmotionAngry), string(enum.TriageEmotionFrustrated)}, triage.Emotion) {
			var reason enum.TransferToHuman
			switch {
			case enum.TriageIntent(triage.Intent) == enum.TriageIntentRequestHuman:
				reason = enum.TransferToHuman1
			case slices.Contains([]string{string(enum.TriageEmotionAngry), string(enum.TriageEmotionFrustrated)}, triage.Emotion):
				reason = enum.TransferToHuman4
			default:
				reason = enum.TransferToHuman6
			}
			_ = adapter.TransferToHuman(ctx, msg.SessionID, reason)
			return
		}
		// 拦截闲聊/与商城业务无关话题
		if enum.TriageIntent(triage.Intent) == enum.TriageIntentOffTopic {
			_ = adapter.SendText(ctx, msg.SessionID, string(enum.ReplyMsgOffTopic))
			return
		}
	}

	// 6. 构造 RAG 候选集并进入大型 LLM ReAct 循环
	var refDocs []dao.SearchResult
	for _, v := range vectorResults {
		if v.Similarity >= global.Config().Ai.VectorSearchMinSimilarity {
			refDocs = append(refDocs, v)
		}
	}

	llmResp, intermediates, err := s.llm.RunReActLoop(ctx, &common.ChatRequest{
		Content:      msg.Content,
		Conversation: common.Conversation{ID: s.toUint(msg.SessionID)},
	}, refDocs, history, common.Sender{CustomAttributes: msg.CustomAttrs})

	if err != nil || llmResp == nil {
		_ = adapter.TransferToHuman(context.Background(), msg.SessionID, enum.TransferToHuman5, string(enum.ReplyMsgLLMError))
		return
	}

	// ReAct主动触发转人工工具
	if llmResp.TransferToHuman {
		_ = adapter.TransferToHuman(ctx, msg.SessionID, cmp.Or(llmResp.TransferReason, enum.TransferToHuman5))
		return
	}

	// 7. 发送最终回复
	_ = adapter.SendText(ctx, msg.SessionID, llmResp.Reply)

	// 8. 异步原子追加完整上下文至 Redis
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
