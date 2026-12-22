package channel

import (
	"context"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/gin-gonic/gin"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/enum"
)

// EventType 抽象渠道统一事件类型
type EventType string

const (
	// 会话激活事件, 如用户点击挂件浮窗、打开聊天窗口、新进群等(机器人+集成 都会Webhooks)
	EventWebwidgetTriggered EventType = "webwidget_triggered"
	// 来自用户或客服新消息(机器人和集成 都会Webhooks)
	EventMessageCreated EventType = "message_created"
	// 消息已更新。
	EventMessageUpdated EventType = "message_updated"
	// 新对话创建。
	EventConversationCreated EventType = "conversation_created"
	// 对话状态更改。
	EventConversationStatusChanged EventType = "conversation_status_changed"
	// 对话已更新。
	EventConversationUpdated EventType = "conversation_updated"
	// 对话已解决。
	EventConversationResolved EventType = "conversation_resolved"
)

// InboundMessage 标准化入站消息模型，抹平各平台消息字段差异
type InboundMessage struct {
	SessionID      string                  // 渠道维度的会话唯一ID（如 Chatwoot conversation_id、飞书 chat_id）
	Status         string                  // 渠道会话当前状态（如 Chatwoot 的 open、pending、resolved）
	MessageID      string                  // 消息唯一标识，用于幂等排重
	SenderID       string                  // 发送者ID
	Content        string                  // 消息文本内容
	IsFromUser     bool                    // 是否为终端客户消息（false 则为人工客服或机器人自身消息）
	IsFromBot      bool                    // 是否为机器人（如 Agent自身）发送的消息
	IsPrivate      bool                    // 是否为私密备注消息
	HasAttachments bool                    // 是否携带富媒体/文件附件（目前用于拦截并转人工）
	Identifier     *string                 // 核心防篡改: Chatwoot中的用户唯一标识 (映射到业务系统user_id)
	CurrentTeamID  *int                    // 当前所属团队ID
	CreatedAt      time.Time               // 消息创建时间，用于过期消息丢弃
	CustomAttrs    common.CustomAttributes // 随路附带的业务上下文属性（如当前咨询的商品ID、订单ID）
}

// InboundEvent 标准化入站事件信封
type InboundEvent struct {
	Type          EventType               // 事件类型
	SessionID     string                  // 关联会话ID
	ContactID     string                  // 客户ID（新用户主动拉起会话时使用）
	SourceID      string                  // 客户端标识ID，用于无历史会话时主动创建新会话
	CurrentTeamID *int                    // 当前所属团队ID，用于防止重复分配
	Message       *InboundMessage         // 消息体（仅在 Type 为 EventMessageCreated 时有效）
	CustomAttrs   common.CustomAttributes // 客户或会话绑定的上下文属性
}

// Adapter 通用渠道适配器接口（Chatwoot、飞书、企微等平台均需实现此接口）
type Adapter interface {
	// Name 渠道标识名（如 "chatwoot", "feishu", "wecom"）
	Name() string

	// ParseRequest 解析原始 HTTP Webhook，转换为标准化的入站事件
	ParseRequest(ctx *gin.Context) (*InboundEvent, error)

	// SendText 发送普通文本回复
	SendText(ctx context.Context, sessionID string, text string) error

	// SendCard 发送商品或订单卡片（不同渠道抹平为各自平台的富文本/Interactive Card 实现）
	SendCard(ctx context.Context, sessionID string, attrs common.CustomAttributes) error

	// SendTyping 控制客户端的“对方正在输入中...”状态展示
	SendTyping(ctx context.Context, sessionID string, typing bool) error

	// TransferToHuman 执行转人工：包括设置会话为人工状态、添加内部私密备注及向用户发送转接提示语
	TransferToHuman(ctx context.Context, sessionID string, reason enum.TransferToHuman, replyMsg ...string) error

	// SetSessionPending 将会话重置为机器人接管/待处理状态（用于宽限期超时后 AI 自动抢回会话）
	SetSessionPending(ctx context.Context, sessionID string) error

	// AssignSession 根据商品/订单等上下文规则，将当前会话分流至指定的客服组或团队
	AssignSession(ctx context.Context, sessionID string, attrs common.CustomAttributes, currentTeamID *int) error

	// FetchRemoteHistory 从下游渠道平台拉取原始的历史聊天记录，用于缓存未命中时的回源构建
	FetchRemoteHistory(ctx context.Context, sessionID string, currentMsg string) ([]*schema.Message, error)

	// EnsureActiveSession 确保联系人存在有效会话：新用户创建，老用户复活。返回有效的 SessionID。
	EnsureActiveSession(ctx context.Context, contactID, sourceID string) (string, error)
}
