package user

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/sashabaranov/go-openai"
	"github.com/twbworld/agent/internal/chatwoot"
	"github.com/twbworld/agent/internal/redis"
	"golang.org/x/sync/errgroup"

	"github.com/gin-gonic/gin"

	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/enum"
	"github.com/twbworld/agent/service"
)

type ChatApi struct{}

func (c *ChatApi) HandleWebhook(ctx *gin.Context) {
	bodyBytes, err := io.ReadAll(ctx.Request.Body)
	if err != nil {
		common.Fail(ctx, "参数无效")
		return
	}
	// bb := bodyBytes

	ctx.Request.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))

	var eventFinder common.Event
	if err := json.Unmarshal(bodyBytes, &eventFinder); err != nil {
		common.Fail(ctx, "参数无效")
		return
	}

	switch chatwoot.ChatwootEvent(eventFinder.Event) {
	case chatwoot.EventWebwidgetTriggered:
		// global.Log.Debugln("收到WebWidget触发事件:", string(bb))

		var req common.WebwidgetTriggeredRequest
		if err := json.Unmarshal(bodyBytes, &req); err != nil {
			global.Log.Errorf("[HandleWebhook] 解析 WebWidgetPayload 失败: %v", err)
			return
		}
		if req.Contact.ID != 0 {
			sourceID := req.SourceID
			if sourceID == "" && req.Contact.Identifier != nil {
				sourceID = *req.Contact.Identifier
			}
			service.Common.AsyncService.GoSafe(func() {
				bgCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				c.handleWebWidgetTriggered(bgCtx, req.Contact.ID, sourceID, req.Contact.CustomAttributes)
			})
		}
		common.SuccessEmpty(ctx)

	case chatwoot.EventMessageCreated:
		// global.Log.Debugln(string(bb))
		var req common.ChatRequest
		if err := json.Unmarshal(bodyBytes, &req); err != nil || req.Conversation.ID == 0 {
			common.Fail(ctx, "参数无效")
			return
		}
		c.handleMessageCreated(ctx, req)

	case chatwoot.EventConversationResolved:
		var req common.ConversationResolvedRequest
		if err := json.Unmarshal(bodyBytes, &req); err != nil || req.ID == 0 {
			common.Fail(ctx, "参数无效")
			return
		}
		service.Common.AsyncService.GoSafe(func() {
			c.handleConversationResolved(req.ID)
		})
		common.SuccessEmpty(ctx)

	default:
		common.SuccessEmpty(ctx)
	}
}

// handleWebWidgetTriggered 复活旧会话或创建新会话，并发送卡片
func (c *ChatApi) handleWebWidgetTriggered(ctx context.Context, contactID uint, sourceID string, attrs common.CustomAttributes) {
	defer func() {
		if p := recover(); p != nil {
			global.Log.Errorf("[handleWebWidgetTriggered] panic: %v", p)
		}
	}()

	if global.RedisClient != nil {
		lockKey := fmt.Sprintf("%s%d", redis.KeyPrefixContactCreationLock, contactID)
		// 尝试获取锁，5秒过期
		acquired, err := global.RedisClient.SetNX(ctx, lockKey, 1, 5*time.Second).Result()
		if err != nil {
			global.Log.Errorf("获取联系人创建锁失败: %v", err)
			return
		}
		if !acquired {
			global.Log.Debugf("联系人 %d 的会话创建逻辑正在进行中，跳过并发请求", contactID)
			return
		}
		// 释放锁
		defer func() {
			delCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			global.RedisClient.Del(delCtx, lockKey)
		}()
	}

	conversations, err := global.ChatwootService.GetContactConversations(ctx, contactID)
	if err != nil {
		global.Log.Errorf("获取联系人 %d 的会话列表失败: %v", contactID, err)
		return
	}

	var targetConversationID uint

	if len(conversations) == 0 {
		//新用户，无历史会话 -> 主动创建会话
		if sourceID == "" {
			global.Log.Warnf("联系人 %d 无历史会话且 Webhook 缺少 source_id，无法主动创建会话", contactID)
			return
		}
		global.Log.Debugf("联系人 %d 为新用户，正在主动创建会话...", contactID)
		newID, err := global.ChatwootService.CreateConversation(ctx, sourceID)
		if err != nil {
			global.Log.Errorf("为联系人 %d 创建新会话失败: %v", contactID, err)
			return
		}
		targetConversationID = newID
		global.Log.Debugf("成功为联系人 %d 创建新会话: %d", contactID, targetConversationID)

	} else {
		// 老用户 -> 取最近的一个会话
		lastConv := conversations[0]
		targetConversationID = lastConv.ID

		// 如果会话已解决，强制复活（改为 Open 状态）
		if lastConv.Status == chatwoot.ConversationStatusResolved {
			global.Log.Debugf("检测到用户 %d 重返，正在复活旧会话 %d", contactID, targetConversationID)
			if err := global.ChatwootService.SetConversationStatus(ctx, targetConversationID, chatwoot.ConversationStatusOpen); err != nil {
				global.Log.Errorf("复活会话 %d 失败: %v", targetConversationID, err)
				return
			}
		}
	}

	if targetConversationID > 0 {
		// 并发执行上下文相关操作：发送卡片和分配团队
		service.Common.AsyncService.GoSafe(func() {
			actionCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			service.User.ActionService.CheckAndSendProductCard(actionCtx, targetConversationID, attrs)
			service.User.ActionService.AssignConversationByRules(actionCtx, targetConversationID, attrs, nil)
		})
	}
}

// handleMessageCreated 收到消息处理
func (c *ChatApi) handleMessageCreated(ctx *gin.Context, req common.ChatRequest) {
	// 消息时效性检查 (防止处理过期的积压消息, 例如超过5分钟)
	if req.CreatedAt != "" {
		parsedTime, err := time.Parse(time.RFC3339, req.CreatedAt)
		if err != nil {
			global.Log.Warnf("[handleMessageCreated] 解析消息时间失败: %v, 原值: %s", err, req.CreatedAt)
			// 解析失败通常不应阻断业务，可选择继续或返回
		} else {
			// 如果消息时间距离现在超过 300秒 (5分钟)
			if time.Since(parsedTime) > 300*time.Second {
				global.Log.Debugf("忽略过期消息 ID: %d, 创建时间: %s", req.ID, req.CreatedAt)
				common.SuccessEmpty(ctx)
				return
			}
		}
	}

	// 幂等性检查: 防止同个消息ID被重复处理 (Webhook重试机制可能导致重复)
	if global.RedisClient != nil {
		msgKey := fmt.Sprintf("%s%d", redis.KeyPrefixMessageHandled, req.ID)
		// 记录消息ID，保留10分钟，如果 Key 已存在则 SetNX 返回 false
		if ok, err := global.RedisClient.SetNX(ctx.Request.Context(), msgKey, 1, 10*time.Minute).Result(); err == nil && !ok {
			global.Log.Debugf("忽略重复消息(幂等性拦截) ID: %d", req.ID)
			common.SuccessEmpty(ctx)
			return
		}
	}

	// 处理"人工客服"消息: 将其计入Redis历史,并设置人工宽限期
	if req.MessageType == chatwoot.MessageTypeOutgoing && req.Sender.Type == chatwoot.SenderUser {
		service.User.ActionService.ActivateHumanModeGracePeriod(ctx.Request.Context(), req.Conversation.ID)

		common.SuccessEmpty(ctx)
		if req.Content != "" && !req.Private {
			service.Common.AsyncService.GoSafe(func() {
				bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				service.User.HistoryService.Append(bgCtx, req.Conversation.ID, common.LLMMessage{Role: openai.ChatMessageRoleAssistant, Content: req.Content})
			})
		}
		return
	}

	// 处理非"用户"消息(即req.Conversation.Meta.Sender.Type=="agent_bot"机器人消息)或私有消息
	if req.MessageType != chatwoot.MessageTypeIncoming || req.Conversation.Meta.Sender.Type != chatwoot.SenderContact || req.Private {
		common.SuccessEmpty(ctx)
		return
	}

	// 将上下文属性和当前团队ID提取出来，用于后续操作
	customAttrs := req.Conversation.Meta.Sender.CustomAttributes
	var currentTeamID *int
	if req.Conversation.Meta.Team != nil {
		currentTeamID = &req.Conversation.Meta.Team.ID
	}

	service.Common.AsyncService.GoSafe(func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		service.User.ActionService.CheckAndSendProductCard(bgCtx, req.Conversation.ID, customAttrs)
		service.User.ActionService.AssignConversationByRules(bgCtx, req.Conversation.ID, customAttrs, currentTeamID)
	})

	// 收到用户消息时，如果当前处于人工模式宽限期内，刷新宽限期时间
	service.User.ActionService.RefreshHumanModeGracePeriod(ctx.Request.Context(), req.Conversation.ID)

	// 调用验证器验证请求
	if err := service.User.Validator.ValidatorChatRequest(&req); err != nil {
		common.Fail(ctx, err.Error())
		return
	}

	// 如果消息包含附件（图片、音视频等），则直接转人工
	if len(req.Attachments) > 0 {
		_ = service.User.ActionService.TransferToHuman(ctx.Request.Context(), req.Conversation.ID, enum.TransferToHuman3, string(enum.ReplyMsgUnsupportedAttachment))
		common.Fail(ctx, string(enum.ReplyMsgUnsupportedAttachment))
		return
	}

	// 提示词长度校验
	if utf8.RuneCountInString(req.Content) > int(global.Config().Ai.MaxPromptLength) {
		global.Log.Warnf("用户 %d 提问内容过长，已转人工", req.Conversation.ID)
		// 触发转人工
		_ = service.User.ActionService.TransferToHuman(ctx.Request.Context(), req.Conversation.ID, enum.TransferToHuman3, string(enum.ReplyMsgPromptTooLong))
		common.Fail(ctx, string(enum.ReplyMsgPromptTooLong))
		return
	}

	// 回复消息已接收
	common.SuccessEmpty(ctx)

	// 避免`req`在HTTP返回后可能被Gin回收。
	reqCopy := req

	service.Common.AsyncService.GoSafe(func() {
		timeout := time.Duration(global.Config().Ai.AsyncJobTimeout) * time.Second
		asyncCtx, cancel := context.WithTimeout(context.Background(), timeout)

		// 注册任务，以便在会话解决时可以取消
		// 存储任务并获取"我是唯一拥有者"的凭证 (MessageID)
		c.storeTask(reqCopy.Conversation.ID, reqCopy.ID, cancel)

		defer func() {
			// 只有当当前任务仍然是 map 中的 active 任务时（通过 ID 匹配），才执行清理操作（如关闭 typing）
			// 如果 map 中已经存储了新的任务（ID不匹配），则说明当前任务是被中断或过期的，不应触碰全局状态
			isOwner := c.cleanupTask(reqCopy.Conversation.ID, reqCopy.ID)
			if isOwner {
				service.Common.AsyncService.GoSafe(func() {
					bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					service.User.ActionService.ToggleTyping(bgCtx, reqCopy.Conversation.ID, false)
				})
			} else {
				global.Log.Debugf("会话 %d 的AI任务(MsgID: %d)已被新任务取代或过期，静默退出，不关闭Typing。", reqCopy.Conversation.ID, reqCopy.ID)
			}
			cancel()
		}()

		c.processMessageAsync(asyncCtx, reqCopy)
	})
}

// handleConversationResolved 处理会话解决事件，取消正在进行的AI任务
func (c *ChatApi) handleConversationResolved(conversationID uint) {
	global.ActiveLLMTasks.Lock()
	defer global.ActiveLLMTasks.Unlock()

	if taskInfo, exists := global.ActiveLLMTasks.Data[conversationID]; exists {
		taskInfo.Cancel() // 调用取消函数
		delete(global.ActiveLLMTasks.Data, conversationID)
		global.Log.Debugf("会话%d已解决，已终止正在进行的AI任务(MsgID: %d)。", conversationID, taskInfo.MessageID)
	}
}

// processMessageAsync 异步处理消息逻辑
func (c *ChatApi) processMessageAsync(ctx context.Context, req common.ChatRequest) {
	defer func() {
		if p := recover(); p != nil {
			// 优先检查Context是否已取消，确保被取代的任务能够静默退出
			if ctx.Err() == context.Canceled {
				global.Log.Debugf("会话 %d 任务(MsgID: %d)因被取代而取消，忽略 Panic 复原: %v", req.Conversation.ID, req.ID, p)
				return
			}
			global.Log.Errorf("[processMessageAsync] panic: %v", p)

			// 即使 Context 已超时，我们也需要使用新的 Background Context 来发送转人工通知
			c.safeTransfer(ctx, req.Conversation.ID, enum.TransferToHuman2, string(enum.ReplyMsgLLMError))
		}
	}()

	var isGracePeriodOverride bool // 标记是否处于宽限期处理模式

	// 1. 快速路径优先：同步执行关键词匹配
	cannedAnswer, isAction, err := service.User.ActionService.MatchCannedResponse(&req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			global.Log.Debugf("会话 %d 任务在关键词匹配前被取消，静默退出。", req.Conversation.ID)
			return
		}
		global.Log.Errorf("[processMessageAsync] 匹配关键字失败: %v", err)
		c.safeTransfer(ctx, req.Conversation.ID, enum.TransferToHuman2, string(enum.ReplyMsgLLMError))
		return
	}

	// 转人工
	if isAction {
		c.safeTransfer(ctx, req.Conversation.ID, enum.TransferToHuman1, string(enum.ReplyMsgTransferSuccess))
		return
	}

	// 匹配到快捷回复
	if cannedAnswer != "" {
		service.User.ActionService.SendMessage(ctx, req.Conversation.ID, cannedAnswer)
		service.Common.AsyncService.GoSafe(func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			service.User.HistoryService.Append(bgCtx, req.Conversation.ID, common.LLMMessage{Role: openai.ChatMessageRoleUser, Content: req.Content}, common.LLMMessage{Role: openai.ChatMessageRoleAssistant, Content: cannedAnswer})
		})
		return
	}

	// --- 统筹判断：转人工宽限期与人工模式 ---
	// 无论当前会话状态如何，优先检查是否存在"转人工宽限期"标志。
	transferGracePeriodKey := fmt.Sprintf("%s%d", redis.KeyPrefixTransferGracePeriod, req.Conversation.ID)
	err = global.RedisClient.Get(ctx, transferGracePeriodKey).Err()

	if err == nil {
		// 标志存在，AI可以覆盖转人工决定 (Override)，无论 Chatwoot 认为当前是 Pending 还是 Open
		global.Log.Debugf("会话 %d 处于转人工宽限期，AI将继续处理新消息", req.Conversation.ID)
		isGracePeriodOverride = true
	} else {
		// 宽限期标志仍然存在，执行常规状态检查
		if errors.Is(err, context.Canceled) {
			return
		}
		if req.Conversation.Status == chatwoot.ConversationStatusOpen {
			humanModeKey := fmt.Sprintf("%s%d", redis.KeyPrefixHumanModeActive, req.Conversation.ID)
			err := global.RedisClient.Get(ctx, humanModeKey).Err()
			if errors.Is(err, context.Canceled) {
				return
			}

			if err == nil { // 标志存在，说明人工客服近期活跃
				global.Log.Debugf("会话 %d 处于人工模式宽限期，AI不介入。", req.Conversation.ID)
				return // 交由人工处理
			} else if err != redis.ErrNil { // Redis查询出错
				global.Log.Errorf("检查会话 %d 的人工模式宽限期标志失败: %v", req.Conversation.ID, err)
				return // 为安全起见，交由人工处理
			}

			// 如果两个宽限期标志都不存在，说明人工客服已长时间未参与，AI应该接管
			if err := service.User.ActionService.SetConversationPending(ctx, req.Conversation.ID); err != nil {
				global.Log.Errorf("尝试接管会话 %d 失败，无法将会话状态设置为 pending: %v", req.Conversation.ID, err)
				return // 接管失败，终止流程
			}
			global.Log.Debugf("会话 %d 状态为 'open' 但人工宽限期已过, 状态已成功切换至 pending，AI已接管。", req.Conversation.ID)
		}
	}

	// --- 进入智能处理路径 ---
	service.Common.AsyncService.GoSafe(func() {
		typingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		service.User.ActionService.ToggleTyping(typingCtx, req.Conversation.ID, true)
	})

	// 2. 并发获取向量搜索结果和会话历史
	var vectorResults []dao.SearchResult
	var fullHistory []common.LLMMessage
	var vectorErr error // 使用独立的错误变量，因为向量搜索失败不应中断整个流程

	g, gCtx := errgroup.WithContext(ctx)

	// 向量搜索
	g.Go(func() error {
		var searchErr error
		vectorResults, searchErr = service.User.VectorService.Search(gCtx, req.Content)
		if searchErr != nil && !errors.Is(searchErr, context.Canceled) {
			global.Log.Warnf("[processMessageAsync] 向量数据库搜索失败: %v", searchErr)
			vectorErr = searchErr
		}
		return nil
	})

	// 获取会话历史
	g.Go(func() error {
		var historyErr error
		fullHistory, historyErr = service.User.HistoryService.GetOrFetch(gCtx, req.Account.ID, req.Conversation.ID, req.Content)
		if historyErr != nil && !errors.Is(historyErr, context.Canceled) {
			global.Log.Warnf("[processMessageAsync] 获取历史记录失败: %v", historyErr)
		}
		return nil
	})

	if err := g.Wait(); err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
			global.Log.Debugf("会话 %d 的数据获取任务被取消（新消息介入），静默停止。", req.Conversation.ID)
			return
		}
		global.Log.Errorf("[processMessageAsync] 并发获取数据时发生意外错误: %v", err)
		c.safeTransfer(ctx, req.Conversation.ID, enum.TransferToHuman2, string(enum.ReplyMsgLLMError))
		return
	}

	// 3. 高相似度直接回答
	if len(vectorResults) > 0 && vectorResults[0].Similarity >= global.Config().Ai.VectorSimilarityThreshold {
		chosenVectorAnswer := vectorResults[0].Answer
		global.Log.Debugf("[processMessageAsync] 向量搜索高相似度匹配，提前响应, 相似度: %.4f, 会话ID: %d", vectorResults[0].Similarity, req.Conversation.ID)
		service.User.ActionService.SendMessage(ctx, req.Conversation.ID, chosenVectorAnswer)
		service.Common.AsyncService.GoSafe(func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			service.User.HistoryService.Append(bgCtx, req.Conversation.ID, common.LLMMessage{Role: openai.ChatMessageRoleUser, Content: req.Content}, common.LLMMessage{Role: openai.ChatMessageRoleAssistant, Content: chosenVectorAnswer})
		})
		return
	}

	if global.LLMService == nil {
		// 未配置LLM服务且未命中预设词库，自动转接人工
		c.safeTransfer(ctx, req.Conversation.ID, enum.TransferToHuman5, string(enum.ReplyMsgTransferSuccess))
		return
	}

	// 如果向量搜索失败，清空可能存在的vectorResults，确保后续逻辑正确处理空结果
	if vectorErr != nil {
		vectorResults = nil
	}

	// 按轮数修剪，同时限制单轮最大Assistant消息数，防止Token溢出或上下文被Bot刷屏
	if global.Config().Ai.ChatMaxHistoryRounds > 0 {
		// 从配置中获取单轮最大助手消息数，并提供默认值保护
		maxAssistant := int(global.Config().Ai.MaxAssistantPerRound)
		if maxAssistant <= 0 {
			maxAssistant = 5
		}
		fullHistory = c.trimHistory(fullHistory, int(global.Config().Ai.ChatMaxHistoryRounds), maxAssistant)
	}

	global.Log.Debugln("会话历史=========", fullHistory)
	global.Log.Debugln("RAG数量=========", len(vectorResults))

	// 4. 分诊台 (Triage) & 智能路由
	processed, err := c.runTriage(ctx, req, fullHistory, vectorResults)
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
			global.Log.Debugf("会话 %d 的分诊任务被取消，静默退出。", req.Conversation.ID)
			return
		}
		global.Log.Errorf("[processMessageAsync] 分诊失败: %v, 会话ID: %d", err, req.Conversation.ID)
		c.safeTransfer(ctx, req.Conversation.ID, enum.TransferToHuman2, string(enum.ReplyMsgLLMError))
		return
	}
	if processed {
		return
	}

	// --- 分诊通过，进入深度处理路径 ---

	// 5. 调用大型LLM服务 (含RAG和工具调用)
	llmResp, intermediateMsgs, err := c.runComplexGeneration(ctx, req, fullHistory, vectorResults)
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
			global.Log.Debugf("会话 %d 的AI任务被新任务取代而取消，静默退出。", req.Conversation.ID)
			return
		}
		global.Log.Errorf("[processMessageAsync] 复杂路径处理失败: %v", err)
		c.safeTransfer(ctx, req.Conversation.ID, enum.TransferToHuman2, string(enum.ReplyMsgLLMError))
		return
	}

	global.Log.Debugf("LLM回答================= %+v", llmResp)

	// 6. 最终回复处理
	if llmResp.TransferToHuman {
		global.Log.Debugf("[processMessageAsync] LLM不确定答案，主动转人工, 会话ID: %d, 原因: %s", req.Conversation.ID, llmResp.TransferReason)
		c.safeTransfer(ctx, req.Conversation.ID, cmp.Or(llmResp.TransferReason, enum.TransferToHuman5), "")
		return
	}

	if llmResp.Reply == "" {
		global.Log.Warnf("[processMessageAsync] LLM返回空回复，转人工, 会话ID: %d", req.Conversation.ID)
		c.safeTransfer(ctx, req.Conversation.ID, enum.TransferToHuman5, string(enum.ReplyMsgLLMError))
		return
	}

	// 7. 如果在宽限期内AI成功处理，则异步将会话状态安全地改回“机器人”
	if isGracePeriodOverride {
		service.Common.AsyncService.GoSafe(func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			// 再次检查宽限期标志，以防万一
			gracePeriodKey := fmt.Sprintf("%s%d", redis.KeyPrefixTransferGracePeriod, req.Conversation.ID)
			err := global.RedisClient.Get(bgCtx, gracePeriodKey).Err()
			if err != nil { // 无论是 redis.ErrNil 还是其他错误，都意味着我们不应该再操作
				if err != redis.ErrNil {
					global.Log.Warnf("重新检查会话 %d 宽限期标志失败: %v", req.Conversation.ID, err)
				}
				return
			}
			// 宽限期标志仍然存在，可以安全地改回bot状态
			if err := service.User.ActionService.SetConversationPending(bgCtx, req.Conversation.ID); err != nil {
				global.Log.Warnf("在宽限期内将会话 %d 状态改回机器人失败: %v", req.Conversation.ID, err)
			} else {
				global.Log.Debugf("在宽限期内AI成功响应，已将会话 %d 状态从open改回pending。", req.Conversation.ID)
			}
		})
	}

	// 8. 发送消息并更新历史
	sendCtx, sendCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer sendCancel()
	service.User.ActionService.SendMessage(sendCtx, req.Conversation.ID, llmResp.Reply)

	service.Common.AsyncService.GoSafe(func() {
		historyToAppend := make([]common.LLMMessage, 0, 2+len(intermediateMsgs))
		// 先追加用户消息
		historyToAppend = append(historyToAppend, common.LLMMessage{Role: openai.ChatMessageRoleUser, Content: req.Content})
		// 追加中间的工具交互消息(Assistant Tool Call + Tool Results)
		if len(intermediateMsgs) > 0 {
			historyToAppend = append(historyToAppend, intermediateMsgs...)
		}
		// 最后追加Assistant的最终回复
		historyToAppend = append(historyToAppend, common.LLMMessage{Role: openai.ChatMessageRoleAssistant, Content: llmResp.Reply})

		bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		service.User.HistoryService.Append(bgCtx, req.Conversation.ID, historyToAppend...)
	})
}

// safeTransfer 安全地执行转人工操作，自动处理上下文超时的情况
func (c *ChatApi) safeTransfer(ctx context.Context, conversationID uint, reason enum.TransferToHuman, msg string) {
	// 如果任务是因为被新任务取代（Canceled）而停止，则不应发送转人工，直接静默退出
	if ctx.Err() == context.Canceled {
		global.Log.Debugf("会话 %d 任务被主动取消（非超时），跳过转人工操作", conversationID)
		return
	}

	// 如果 ctx.Err() 是 DeadlineExceeded (超时) 或其他错误，或者是 nil (正常)，
	// 我们都使用一个新的 context 来执行转人工 API 调用，确保该操作不会因为原本的 ctx 超时而失败。
	// 使用 10s 超时足以完成 API 请求
	transferCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := service.User.ActionService.TransferToHuman(transferCtx, conversationID, reason, msg); err != nil {
		global.Log.Errorf("[safeTransfer] 转人工失败: %v", err)
	}
}

// storeTask 存储一个异步任务的取消函数，并取消旧任务
func (c *ChatApi) storeTask(conversationID, messageID uint, cancel context.CancelFunc) {
	global.ActiveLLMTasks.Lock()
	defer global.ActiveLLMTasks.Unlock()
	// 如果该会话已有任务在运行，先取消旧的
	if oldTask, exists := global.ActiveLLMTasks.Data[conversationID]; exists {
		oldTask.Cancel()
		global.Log.Debugf("会话 %d 的旧AI任务(MsgID: %d)已被新任务(MsgID: %d)取代并取消。", conversationID, oldTask.MessageID, messageID)
	}
	global.ActiveLLMTasks.Data[conversationID] = common.TaskInfo{
		Cancel:    cancel,
		MessageID: messageID,
	}
}

// cleanupTask 尝试清理任务。只有当 map 中存储的任务仍然是传入的 messageID 时，才执行删除并返回 true。
func (c *ChatApi) cleanupTask(conversationID, messageID uint) bool {
	global.ActiveLLMTasks.Lock()
	defer global.ActiveLLMTasks.Unlock()

	if task, exists := global.ActiveLLMTasks.Data[conversationID]; exists {
		if task.MessageID == messageID {
			delete(global.ActiveLLMTasks.Data, conversationID)
			return true
		}
	}
	return false
}

// runTriage 执行分诊与智能路由
func (c *ChatApi) runTriage(ctx context.Context, req common.ChatRequest, fullHistory []common.LLMMessage, vectorResults []dao.SearchResult) (processed bool, err error) {
	// 准备分诊台所需的上下文信息，分诊台仅需极简上下文，单轮限制1条回复以节省Token
	var triageHistory []common.LLMMessage
	if len(fullHistory) > 0 {
		triageHistoryLimit := int(global.Config().Ai.TriageMaxHistoryRounds)
		triageHistory = c.trimHistory(fullHistory, triageHistoryLimit, 1)
	}

	var retrievedQuestions []string
	// 保存用于匹配的原始向量结果引用，以便后续直接提取答案
	var triageContextResults []dao.SearchResult

	if len(vectorResults) > 0 {
		limit := min(len(vectorResults), int(global.Config().Ai.TriageContextQuestions))
		triageContextResults = vectorResults[:limit]
		// 仅遍历截取后的切片来提取问题文本
		for _, res := range triageContextResults {
			retrievedQuestions = append(retrievedQuestions, res.Question)
		}
	}

	triageTimeout := time.Duration(global.Config().Ai.TriageTimeout) * time.Second
	triageCtx, triageCancel := context.WithTimeout(ctx, triageTimeout)
	defer triageCancel()

	triageResult, err := service.User.LLMService.Triage(triageCtx, req.Content, triageHistory, retrievedQuestions, req.Conversation.Meta.Sender)
	if err != nil {
		return false, err
	}

	global.Log.Debugf("=================分诊结果: %+v", triageResult)

	// 优先处理高风险/转人工路由
	triggerTransferEmotions := []enum.TriageEmotion{
		enum.TriageEmotionAngry,
		enum.TriageEmotionFrustrated,
		enum.TriageEmotionAnxious,
	}
	triggerTransferUrgencies := []enum.TriageUrgency{
		enum.TriageUrgencyCritical,
		enum.TriageUrgencyHigh,
	}

	// 映射具体的转人工原因
	var transferReason enum.TransferToHuman
	if enum.TriageIntent(triageResult.Intent) == enum.TriageIntentRequestHuman {
		transferReason = enum.TransferToHuman1
	} else if slices.Contains(triggerTransferEmotions, enum.TriageEmotion(triageResult.Emotion)) {
		transferReason = enum.TransferToHuman4
	} else if slices.Contains(triggerTransferUrgencies, enum.TriageUrgency(triageResult.Urgency)) {
		transferReason = enum.TransferToHuman6
	}

	// 如果命中了上述任意转人工条件
	if transferReason != "" {
		global.Log.Debugf("[Triage] 触发高优先级转人工规则, 原因: %s, 意图: %s, 情绪: %s, 紧急度: %s, 会话ID: %d", transferReason, triageResult.Intent, triageResult.Emotion, triageResult.Urgency, req.Conversation.ID)
		c.safeTransfer(ctx, req.Conversation.ID, transferReason, string(enum.ReplyMsgTransferSuccess))
		return true, nil
	}

	// 2. 处理无关问题
	if enum.TriageIntent(triageResult.Intent) == enum.TriageIntentOffTopic {
		global.Log.Debugf("[Triage] 识别为无关问题，已礼貌拒绝, 会话ID: %d", req.Conversation.ID)
		service.User.ActionService.SendMessage(ctx, req.Conversation.ID, string(enum.ReplyMsgOffTopic))
		service.Common.AsyncService.GoSafe(func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			service.User.HistoryService.Append(bgCtx, req.Conversation.ID, common.LLMMessage{Role: openai.ChatMessageRoleUser, Content: req.Content}, common.LLMMessage{Role: openai.ChatMessageRoleAssistant, Content: string(enum.ReplyMsgOffTopic)})
		})
		return true, nil
	}

	// 检查语义匹配结果 (AnswerID)
	// 如果小模型认为第 N 个问题与用户问题语义等同，则直接使用该问题的答案。
	if triageResult.AnswerID > 0 {
		index := triageResult.AnswerID - 1
		if index >= 0 && index < len(triageContextResults) {
			chosenAnswer := triageContextResults[index].Answer
			global.Log.Debugf("[Triage] 小模型语义匹配命中 (ID: %d), 意图: %s, 直接回复, 跳过大型LLM", triageResult.AnswerID, triageResult.Intent)

			service.User.ActionService.SendMessage(ctx, req.Conversation.ID, chosenAnswer)
			service.Common.AsyncService.GoSafe(func() {
				bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				service.User.HistoryService.Append(bgCtx, req.Conversation.ID, common.LLMMessage{Role: openai.ChatMessageRoleUser, Content: req.Content}, common.LLMMessage{Role: openai.ChatMessageRoleAssistant, Content: chosenAnswer})
			})

			return true, nil
		} else {
			global.Log.Warnf("[Triage] 模型返回了越界的 AnswerID: %d, 可用数量: %d", triageResult.AnswerID, len(triageContextResults))
		}
	}

	return false, nil
}

// runComplexGeneration 执行复杂的RAG+LLM生成，并处理工具调用
// 返回: LLM回复内容, 中间产生的消息历史(用于存入Redis), 错误
func (c *ChatApi) runComplexGeneration(ctx context.Context, req common.ChatRequest, fullHistory []common.LLMMessage, vectorResults []dao.SearchResult) (*common.LLMComplexResponse, []common.LLMMessage, error) {
	var llmReferenceDocs []dao.SearchResult
	if len(vectorResults) > 0 {
		for _, res := range vectorResults {
			if res.Similarity >= global.Config().Ai.VectorSearchMinSimilarity {
				llmReferenceDocs = append(llmReferenceDocs, res)
			}
		}
	}

	global.Log.Debugln("=================开始进入大型LLM ReAct Loop")

	llmResp, intermediateMsgs, err := service.User.LLMService.RunReActLoop(ctx, &req, llmReferenceDocs, fullHistory, req.Conversation.Meta.Sender)

	return llmResp, intermediateMsgs, err
}

// trimHistory 根据轮数和每轮最大消息数修剪历史记录
// maxRounds: 包含的最大用户消息数（即轮数）
// maxAssistantPerRound: 每个用户消息后保留的最大Assistant消息数（防止单轮消息过多）
func (c *ChatApi) trimHistory(history []common.LLMMessage, maxRounds int, _ int) []common.LLMMessage {
	if len(history) == 0 {
		return history
	}
	if maxRounds <= 0 {
		return []common.LLMMessage{}
	}

	result := make([]common.LLMMessage, 0, len(history))
	rounds := 0

	// 采用倒序遍历且不再对工具调用链中的 Assistant、Tool 强行计数裁剪
	// 因为 OpenAI 严格限制 ToolCall 及其 Result 必须原子对应，强行抽走任一方都会直接报错
	for _, msg := range slices.Backward(history) {
		// 继续往前遍历到的任何 Assistant/Tool/User 消息都属于更老的轮次，必须立即丢弃。
		if rounds >= maxRounds {
			break
		}

		if msg.Role == openai.ChatMessageRoleUser {
			rounds++
		}

		result = append(result, msg)
	}

	// 倒序结果以恢复按时间顺序排列
	for i, j := 0, len(result)-1; i < j; i, j = i+1, j-1 {
		result[i], result[j] = result[j], result[i]
	}
	return result
}
