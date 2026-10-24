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

	"github.com/gin-gonic/gin"
	"github.com/sashabaranov/go-openai"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/chatwoot"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/enum"
	"golang.org/x/sync/errgroup"
)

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
		return &InboundEvent{
			Type:        EventSessionTriggered,
			ContactID:   strconv.FormatUint(uint64(req.Contact.ID), 10),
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
			createdAt, _ = time.Parse(time.RFC3339, req.CreatedAt)
		}
		return &InboundEvent{
			Type:      EventMessageCreated,
			SessionID: strconv.FormatUint(uint64(req.Conversation.ID), 10),
			Message: &InboundMessage{
				SessionID:      strconv.FormatUint(uint64(req.Conversation.ID), 10),
				MessageID:      strconv.FormatUint(uint64(req.ID), 10),
				SenderID:       strconv.FormatUint(uint64(req.Sender.ID), 10),
				Content:        req.Content,
				IsFromUser:     req.MessageType == chatwoot.MessageTypeIncoming && req.Sender.Type == chatwoot.SenderContact,
				IsPrivate:      req.Private,
				HasAttachments: len(req.Attachments) > 0,
				CreatedAt:      createdAt,
				CustomAttrs:    req.Conversation.Meta.Sender.CustomAttributes,
			},
		}, nil

	case chatwoot.EventConversationResolved:
		// 客服手动或系统自动标记会话已解决
		var req common.ConversationResolvedRequest
		if err := json.Unmarshal(bodyBytes, &req); err != nil || req.ID == 0 {
			return nil, errors.New("解析会话结束事件失败")
		}
		return &InboundEvent{
			Type:      EventSessionResolved,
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

	// 决定面向客户的通知文案（支持自定义传参覆盖，缺省走业务规则自动推导）
	userMsg := string(enum.ReplyMsgTransferSuccess)
	if len(replyMsg) > 0 && replyMsg[0] != "" {
		userMsg = replyMsg[0]
	} else if reason == enum.TransferToHuman2 || reason == enum.TransferToHuman5 {
		userMsg = string(enum.ReplyMsgAiRetrying)
	}

	// 第一阶段：并发执行“发送消息”和“创建仅客服可见的私密备注”
	g, gCtx := errgroup.WithContext(ctx)
	if reason != "" {
		g.Go(func() error {
			return global.ChatwootService.CreatePrivateNote(gCtx, uint(convID), string(reason))
		})
	}
	if userMsg != "" {
		g.Go(func() error {
			return global.ChatwootService.CreateMessage(gCtx, uint(convID), userMsg)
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
func (a *chatwootAdapter) AssignSession(ctx context.Context, sessionID string, attrs common.CustomAttributes) error {
	convID, err := strconv.ParseUint(sessionID, 10, 64)
	if err != nil || global.ChatwootService == nil {
		return err
	}

	preSalesID := global.Config().Chatwoot.Teams.PreSalesID
	afterSalesID := global.Config().Chatwoot.Teams.AfterSalesID
	defaultID := global.Config().Chatwoot.Teams.DefaultID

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
	return global.ChatwootService.AssignTeam(ctx, uint(convID), targetTeamID)
}

// FetchRemoteHistory 从 Chatwoot 拉取原生会话历史，做引用拼接与上下文清洗
func (a *chatwootAdapter) FetchRemoteHistory(ctx context.Context, sessionID string, currentMsg string) ([]common.LLMMessage, error) {
	convID, err := strconv.ParseUint(sessionID, 10, 64)
	if err != nil || global.ChatwootService == nil {
		return nil, err
	}

	rawMsgs, err := global.ChatwootService.GetConversationMessages(ctx, uint(global.Config().Chatwoot.AccountId), uint(convID))
	if err != nil {
		return nil, err
	}

	// 第一次遍历：构建消息ID到内容的映射，便于快速回溯引用消息内容
	contentMap := make(map[uint]string, len(rawMsgs))
	for _, m := range rawMsgs {
		if m.Content != "" {
			contentMap[m.ID] = m.Content
		}
	}

	history := make([]common.LLMMessage, 0, len(rawMsgs))
	for _, m := range rawMsgs {
		// 过滤客服私密备注、空文本消息及富文本卡片
		if m.Private || m.Content == "" || m.ContentType == chatwoot.ContentTypeCards {
			continue
		}
		// 过滤当前处理中的用户最新提问，避免提示词上下文重复
		if m.MessageType == chatwoot.MessageDirectionIncoming && m.Sender.Type == chatwoot.SenderContact && m.Content == currentMsg {
			continue
		}

		var role string
		switch {
		case m.MessageType == chatwoot.MessageDirectionIncoming && m.Sender.Type == chatwoot.SenderContact:
			role = openai.ChatMessageRoleUser
		case m.MessageType == chatwoot.MessageDirectionOutgoing:
			role = openai.ChatMessageRoleAssistant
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
		history = append(history, common.LLMMessage{Role: role, Content: content})
	}
	return history, nil
}
