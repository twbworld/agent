package channel

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/gin-gonic/gin"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/chatwoot"
	"github.com/twbworld/agent/internal/redis"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/enum"
	"golang.org/x/sync/errgroup"
)

var ignoredHistoryMessages = map[string]struct{}{
	string(enum.ReplyMsgTransferSuccess):       {},
	string(enum.ReplyMsgTransferError):         {},
	string(enum.ReplyMsgUnsupportedAttachment): {},
	string(enum.ReplyMsgPromptTooLong):         {},
}

var DefaultChatwootAdapter Adapter = new(chatwootAdapter)

type chatwootAdapter struct{}

func (a *chatwootAdapter) Name() string {
	return "chatwoot"
}

// ParseRequest 解析 Chatwoot Webhook 原始事件并归一化为通用 InboundEvent
func (a *chatwootAdapter) ParseRequest(c *gin.Context) (*InboundEvent, error) {
	bodyBytes, err := io.ReadAll(c.Request.Body)
	if err != nil {
		return nil, errors.New("读取请求失败")
	}
	c.Request.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))

	// fmt.Printf("原始请求=====%s\n", string(bodyBytes))

	var eventFinder common.Event
	if err := json.Unmarshal(bodyBytes, &eventFinder); err != nil {
		return nil, errors.New("解析事件类型失败")
	}

	switch chatwoot.ChatwootEvent(eventFinder.Event) {
	case chatwoot.EventWebwidgetTriggered:
		// 用户点击/打开聊天小部件浮窗
		var req common.WebwidgetTriggeredRequest
		if err := json.Unmarshal(bodyBytes, &req); err != nil {
			return nil, err
		}

		// 拦截无效的匿名/异常游客，防止向底层渠道下发无效创建请求
		if req.Contact.ID == 0 {
			return nil, nil
		}

		sourceID := req.SourceID
		if sourceID == "" && req.Contact.Identifier != nil {
			sourceID = *req.Contact.Identifier
		}

		return &InboundEvent{
			Type:        EventWebwidgetTriggered,
			ContactID:   strconv.FormatUint(uint64(req.Contact.ID), 10),
			SourceID:    sourceID,
			CustomAttrs: req.Contact.CustomAttributes,
		}, nil

	case chatwoot.EventMessageCreated:
		// 收到新消息（包含用户发送、客服回复或机器人消息）
		var req common.ChatRequest
		if err := json.Unmarshal(bodyBytes, &req); err != nil || req.Conversation.ID == 0 {
			return nil, errors.New("解析消息失败或会话ID为空")
		}
		var createdAt time.Time
		if req.CreatedAt != "" {
			var err error
			// 优先解析含纳秒/毫秒的 RFC3339 格式
			createdAt, err = time.Parse(time.RFC3339Nano, req.CreatedAt)
			if err != nil {
				// 兜底解析无时区偏移行格式 "YYYY-MM-DD HH:MM:SS"
				createdAt, err = time.ParseInLocation(time.DateTime, req.CreatedAt, global.Tz)
			}
			if err != nil {
				// 兜底尝试解析秒级 Unix 时间戳字符串
				if ts, parseErr := strconv.ParseInt(req.CreatedAt, 10, 64); parseErr == nil {
					createdAt = time.Unix(ts, 0).In(global.Tz)
				}
			}
		}
		var currentTeamID *int
		if req.Conversation.Meta.Team != nil {
			currentTeamID = &req.Conversation.Meta.Team.ID
		}

		return &InboundEvent{
			Type:          EventMessageCreated,
			SessionID:     strconv.FormatUint(uint64(req.Conversation.ID), 10),
			CurrentTeamID: currentTeamID,
			Message: &InboundMessage{
				SessionID:      strconv.FormatUint(uint64(req.Conversation.ID), 10),
				Status:         string(req.Conversation.Status),
				MessageID:      strconv.FormatUint(uint64(req.ID), 10),
				SenderID:       strconv.FormatUint(uint64(req.Sender.ID), 10),
				Content:        req.Content,
				IsFromUser:     req.MessageType == chatwoot.MessageTypeIncoming && (req.Sender.Type == chatwoot.SenderContact || req.Sender.Type == ""),
				IsFromBot:      req.Sender.Type == chatwoot.SenderAgentBot,
				IsPrivate:      req.Private,
				HasAttachments: len(req.Attachments) > 0,
				Identifier:     req.Sender.Identifier,
				CreatedAt:      createdAt,
				CustomAttrs:    req.Conversation.Meta.Sender.CustomAttributes,
				CurrentTeamID:  currentTeamID,
			},
		}, nil

	case chatwoot.EventConversationResolved:
		// 客服手动或系统自动标记会话已解决
		var req common.ConversationResolvedRequest
		if err := json.Unmarshal(bodyBytes, &req); err != nil || req.ID == 0 {
			return nil, errors.New("解析会话结束事件失败")
		}
		return &InboundEvent{
			Type:      EventConversationResolved,
			SessionID: strconv.FormatUint(uint64(req.ID), 10),
		}, nil

	default:
		return nil, nil
	}
}

func (a *chatwootAdapter) SendText(ctx context.Context, sessionID string, text string) error {
	convID, err := strconv.ParseUint(sessionID, 10, 64)
	if err != nil || global.ChatwootService == nil {
		return err
	}
	return global.ChatwootService.CreateMessage(ctx, uint(convID), text)
}

// SendCard 发送商品/订单信息卡片（content 供客服视图预览，cardItems 供客户交互展示）
func (a *chatwootAdapter) SendCard(ctx context.Context, sessionID string, attrs common.CustomAttributes) error {
	convID, err := strconv.ParseUint(sessionID, 10, 64)
	if err != nil || global.ChatwootService == nil {
		return err
	}

	cardItem := chatwoot.CardItem{
		MediaURL:    attrs.GoodsImage,
		Title:       attrs.GoodsTitle,
		Description: "您正在咨询的商品",
		Actions: []chatwoot.CardAction{
			{Type: "link", Text: "查看详情", URI: attrs.GoodsUrl},
		},
	}
	// Markdown 格式文本备份，用于无卡片渲染能力的控制台展示
	content := fmt.Sprintf("商品名称：**%s**\n价格：%s\ngoods_id：%s\n[![%s](%s)](%s)", attrs.GoodsTitle, attrs.GoodsPrice, attrs.GoodsID, attrs.GoodsTitle, attrs.GoodsImage, attrs.GoodsUrl)
	return global.ChatwootService.CreateCardMessage(ctx, uint(convID), content, []chatwoot.CardItem{cardItem})
}

func (a *chatwootAdapter) SendTyping(ctx context.Context, sessionID string, typing bool) error {
	convID, err := strconv.ParseUint(sessionID, 10, 64)
	if err != nil || global.ChatwootService == nil {
		return err
	}
	status := "off"
	if typing {
		status = "on"
	}
	return global.ChatwootService.ToggleTypingStatus(ctx, uint(convID), status)
}

// TransferToHuman 执行转人工：先并发写私密备注和向用户发提示语，再将状态变更为 open
func (a *chatwootAdapter) TransferToHuman(ctx context.Context, sessionID string, reason enum.TransferToHuman, replyMsg ...string) error {
	convID, err := strconv.ParseUint(sessionID, 10, 64)
	if err != nil || global.ChatwootService == nil {
		return err
	}

	var userMsg string
	if len(replyMsg) > 0 {
		userMsg = replyMsg[0]
	}

	// 第一阶段：独立并发执行“发送消息”和“创建仅客服可见的私密备注”，互不因对方失败而取消
	var g errgroup.Group
	if reason != "" {
		g.Go(func() error {
			return global.ChatwootService.CreatePrivateNote(ctx, uint(convID), string(reason))
		})
	}
	if userMsg != "" {
		g.Go(func() error {
			return global.ChatwootService.CreateMessage(ctx, uint(convID), userMsg)
		})
	}
	_ = g.Wait()

	// 第二阶段：变更会话状态为 open，交由人工客服接待
	return global.ChatwootService.SetConversationStatus(ctx, uint(convID), chatwoot.ConversationStatusOpen)
}

func (a *chatwootAdapter) SetSessionPending(ctx context.Context, sessionID string) error {
	convID, err := strconv.ParseUint(sessionID, 10, 64)
	if err != nil || global.ChatwootService == nil {
		return err
	}
	// 切换为 pending 状态，代表由机器人接管
	return global.ChatwootService.SetConversationStatus(ctx, uint(convID), chatwoot.ConversationStatusPending)
}

// AssignSession 根据上下文属性路由分流：商品进售前团队、订单进售后团队，其余走默认兜底
func (a *chatwootAdapter) AssignSession(ctx context.Context, sessionID string, attrs common.CustomAttributes, currentTeamID *int) error {
	convID, err := strconv.ParseUint(sessionID, 10, 64)
	if err != nil || global.ChatwootService == nil {
		return err
	}
	cfg := global.Config()
	if cfg == nil {
		return nil
	}

	preSalesID := cfg.Chatwoot.Teams.PreSalesID
	afterSalesID := cfg.Chatwoot.Teams.AfterSalesID
	defaultID := cfg.Chatwoot.Teams.DefaultID

	var targetTeamID int
	if attrs.GoodsID != "" && preSalesID > 0 {
		targetTeamID = preSalesID
	} else if attrs.OrderID != "" && afterSalesID > 0 {
		targetTeamID = afterSalesID
	} else if defaultID > 0 {
		targetTeamID = defaultID
	}

	if targetTeamID == 0 {
		return nil
	}
	// 如果知道当前团队，并且与目标团队相同，则跳过以避免不必要的API调用
	if currentTeamID != nil && *currentTeamID == targetTeamID {
		global.Log.Debugf("会话 %s 已分配给目标团队 %d，跳过重复分配", sessionID, targetTeamID)
		return nil
	}

	return global.ChatwootService.AssignTeam(ctx, uint(convID), targetTeamID)
}

// FetchRemoteHistory 从 Chatwoot 拉取原生会话历史，做引用拼接与上下文清洗
func (a *chatwootAdapter) FetchRemoteHistory(ctx context.Context, sessionID string) ([]*schema.Message, error) {
	convID, err := strconv.ParseUint(sessionID, 10, 64)
	if err != nil || global.ChatwootService == nil {
		return nil, err
	}
	cfg := global.Config()
	if cfg == nil {
		return nil, errors.New("全局配置未初始化")
	}

	rawMsgs, err := global.ChatwootService.GetConversationMessages(ctx, uint(cfg.Chatwoot.AccountId), uint(convID))
	if err != nil {
		return nil, err
	}

	// 计算历史消息的最大保留时间，过滤远古对话
	var historyMaxAgeCutoff int64
	if cfg.Ai.HistoryMaxAge != nil && *cfg.Ai.HistoryMaxAge > 0 {
		historyMaxAgeCutoff = time.Now().Unix() - *cfg.Ai.HistoryMaxAge
	}

	// 第一次遍历：构建消息ID到内容的映射，便于快速回溯引用消息内容
	contentMap := make(map[uint]string, len(rawMsgs))
	for _, m := range rawMsgs {
		if m.Content != "" {
			contentMap[m.ID] = m.Content
		}
	}

	history := make([]*schema.Message, 0, len(rawMsgs))
	for _, m := range rawMsgs {
		// 过滤掉超过历史最大保留时间的旧消息
		if historyMaxAgeCutoff > 0 && m.CreatedAt < historyMaxAgeCutoff {
			continue
		}
		// 过滤客服私密备注、空文本消息及富文本卡片
		if m.Private || m.Content == "" || m.ContentType == chatwoot.ContentTypeCards {
			continue
		}

		// 过滤掉转人工等系统提示消息，避免污染LLM上下文
		if m.MessageType == chatwoot.MessageDirectionOutgoing {
			if _, ok := ignoredHistoryMessages[m.Content]; ok {
				continue
			}
		}

		var role schema.RoleType
		switch {
		case m.MessageType == chatwoot.MessageDirectionIncoming && (m.Sender.Type == chatwoot.SenderContact || m.Sender.Type == ""):
			role = schema.User
		case m.MessageType == chatwoot.MessageDirectionOutgoing:
			role = schema.Assistant
		default:
			continue
		}

		content := m.Content
		// 还原引用消息上下文，例如: [回复:商品还有货吗] 亲，目前现货充足的
		if m.ContentAttributes.InReplyTo != nil {
			if replyTarget, ok := contentMap[*m.ContentAttributes.InReplyTo]; ok {
				content = fmt.Sprintf("[回复:%s] %s", replyTarget, content)
			}
		}
		history = append(history, &schema.Message{Role: role, Content: content})
	}
	return history, nil
}

// EnsureActiveSession 确保联系人有一个活跃的会话：新用户创建，老用户复活
func (a *chatwootAdapter) EnsureActiveSession(ctx context.Context, contactIDStr, sourceID string) (string, error) {
	if global.ChatwootService == nil {
		return "", errors.New("chatwoot服务未启用")
	}
	contactID, err := strconv.ParseUint(contactIDStr, 10, 64)
	if err != nil {
		return "", err
	}

	// 引入分布式锁防止并发创建会话（常见于前端重复触发或高并发刷新）
	if global.RedisClient != nil {
		lockKey := fmt.Sprintf("%s%d", redis.KeyPrefixContactCreationLock, contactID)
		acquired, err := global.RedisClient.SetNX(ctx, lockKey, 1, 5*time.Second).Result()
		if err != nil {
			return "", fmt.Errorf("获取联系人创建锁失败: %w", err)
		}
		if !acquired {
			return "", fmt.Errorf("联系人 %d 会话处理正在进行中，跳过并发", contactID)
		}
		defer func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = global.RedisClient.Del(bgCtx, lockKey)
		}()
	}

	conversations, err := global.ChatwootService.GetContactConversations(ctx, uint(contactID))
	if err != nil {
		return "", err
	}

	if len(conversations) == 0 {
		// 新用户，无历史会话 -> 主动创建会话
		if sourceID == "" {
			return "", errors.New("无历史会话且缺少 source_id，无法主动创建会话")
		}
		global.Log.Debugf("联系人 %d 为新用户，正在主动创建会话...", contactID)
		newID, err := global.ChatwootService.CreateConversation(ctx, sourceID)
		if err != nil {
			return "", err
		}
		return strconv.FormatUint(uint64(newID), 10), nil
	}

	// 老用户 -> 取最近的一个会话
	lastConv := conversations[0]
	targetSessionID := strconv.FormatUint(uint64(lastConv.ID), 10)

	// 如果会话已解决，强制复活（改为 Open 状态）
	if lastConv.Status == chatwoot.ConversationStatusResolved {
		global.Log.Debugf("检测到用户 %d 重返，正在复活旧会话 %d", contactID, lastConv.ID)
		if err := global.ChatwootService.SetConversationStatus(ctx, lastConv.ID, chatwoot.ConversationStatusOpen); err != nil {
			return "", fmt.Errorf("复活会话 %d 失败: %w", lastConv.ID, err)
		}
	}

	return targetSessionID, nil
}
