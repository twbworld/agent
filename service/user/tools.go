package user

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/sirupsen/logrus"
	"github.com/twbworld/agent/internal/chatwoot"
	"github.com/twbworld/agent/internal/mcp"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/enum"
	serviceCommon "github.com/twbworld/agent/service/common"
)

type toolCtxKey uint8

const (
	convIDKey toolCtxKey = iota + 1
	transferSignalKey
)

// WithConversationID 将会话 ID 注入 context，解耦业务字段与通用工具执行签名
func WithConversationID(ctx context.Context, convID uint) context.Context {
	return context.WithValue(ctx, convIDKey, convID)
}

func getConversationID(ctx context.Context) (uint, bool) {
	id, ok := ctx.Value(convIDKey).(uint)
	return id, ok
}

// TransferSignal 承载单次 ReAct 循环内的转人工中断信号
type TransferSignal struct {
	triggered atomic.Bool
	mu        sync.Mutex
	reason    enum.TransferToHuman
}

func WithTransferSignal(ctx context.Context) (context.Context, *TransferSignal) {
	s := &TransferSignal{}
	return context.WithValue(ctx, transferSignalKey, s), s
}

func (s *TransferSignal) Set(reason enum.TransferToHuman) {
	s.mu.Lock()
	s.reason = reason
	s.mu.Unlock()
	s.triggered.Store(true)
}

func (s *TransferSignal) IsTriggered() bool {
	return s != nil && s.triggered.Load()
}

func (s *TransferSignal) Reason() enum.TransferToHuman {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reason
}

// ToolManagerConfig 定义本地与 MCP 工具管理器的外部依赖（支持热重载与单测 Mock）
type ToolManagerConfig struct {
	Alert            serviceCommon.AlertService
	ChatwootProvider func() chatwoot.Service
	MCPProvider      func() mcp.Service
	Log              *logrus.Logger
}

// ToolManager 统一管理本地工具及 MCP 工具的注册、安全校验与执行策略
type ToolManager interface {
	BuildAgentTools(ctx context.Context) ([]tool.BaseTool, error)
	BuildToolsNodeConfig(ctx context.Context, tools []tool.BaseTool, sender common.Sender) compose.ToolsNodeConfig
}

type toolManager struct {
	alert            serviceCommon.AlertService
	chatwootProvider func() chatwoot.Service
	mcpProvider      func() mcp.Service
	log              *logrus.Logger
	localTools       []tool.BaseTool
}

type toolMessageResult struct {
	Message string `json:"message"`
}

func NewToolManager(cfg ToolManagerConfig) ToolManager {
	m := &toolManager{
		alert:            cfg.Alert,
		chatwootProvider: cfg.ChatwootProvider,
		mcpProvider:      cfg.MCPProvider,
		log:              cfg.Log,
	}
	m.localTools = m.initLocalTools()
	return m
}

func (m *toolManager) initLocalTools() []tool.BaseTool {
	transferInfo := &schema.ToolInfo{
		Name: string(enum.ToolTransferToHuman),
		Desc: "当用户要求、无法处理、情绪激动或涉及高风险业务时，调用此工具转接人工客服。",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"reason": {
				Type: schema.String,
				Desc: "转接人工的具体原因",
				Enum: []string{
					string(enum.TransferToHuman1),
					string(enum.TransferToHuman4),
					string(enum.TransferToHuman5),
					string(enum.TransferToHuman6),
				},
				Required: true,
			},
		}),
	}
	transferTool := utils.NewTool(transferInfo, func(ctx context.Context, input common.ToolArgsTransfer) (toolMessageResult, error) {
		reason := cmp.Or(enum.TransferToHuman(input.Reason), enum.TransferToHuman5)
		if sig, ok := ctx.Value(transferSignalKey).(*TransferSignal); ok && sig != nil {
			sig.Set(reason)
		}
		return toolMessageResult{Message: "已触发转人工流程"}, nil
	})

	noteTool, err := utils.InferTool(
		string(enum.ToolAddPrivateNote),
		"添加仅客服可见的待处理事项或重要备注",
		func(ctx context.Context, input common.ToolArgsPrivateNote) (toolMessageResult, error) {
			if err := m.addPrivateNote(ctx, input); err != nil {
				return toolMessageResult{}, err
			}
			return toolMessageResult{Message: "备注记录成功"}, nil
		},
	)
	if err != nil && m.log != nil {
		m.log.Errorf("初始化本地工具 %s 失败: %v", enum.ToolAddPrivateNote, err)
	}

	tools := make([]tool.BaseTool, 0, 2)
	tools = append(tools, transferTool)
	if noteTool != nil {
		tools = append(tools, noteTool)
	}
	return tools
}

func (m *toolManager) addPrivateNote(ctx context.Context, input common.ToolArgsPrivateNote) error {
	var cw chatwoot.Service
	if m.chatwootProvider != nil {
		cw = m.chatwootProvider()
	}
	if cw == nil {
		return errors.New("chatwoot 服务未初始化")
	}

	convID, ok := getConversationID(ctx)
	if !ok || convID == 0 {
		return errors.New("会话上下文缺失，无法添加私密备注")
	}
	if input.Note == "" {
		return errors.New("备注内容不能为空")
	}

	if err := cw.CreatePrivateNote(ctx, convID, input.Note); err != nil {
		return fmt.Errorf("创建备注失败: %w", err)
	}
	return nil
}

func (m *toolManager) BuildAgentTools(ctx context.Context) ([]tool.BaseTool, error) {
	var mcpTools []tool.BaseTool
	if m.mcpProvider != nil {
		if svc := m.mcpProvider(); svc != nil {
			var err error
			mcpTools, err = svc.GetTools(ctx)
			if err != nil && m.log != nil {
				m.log.Warnf("获取MCP工具列表失败: %v", err)
			}
		}
	}

	merged := make([]tool.BaseTool, 0, len(mcpTools)+len(m.localTools))
	seen := make(map[string]struct{}, len(mcpTools)+len(m.localTools))
	for _, t := range append(mcpTools, m.localTools...) {
		if t == nil {
			continue
		}
		info, err := t.Info(ctx)
		if err != nil || info == nil {
			continue
		}
		if _, exists := seen[info.Name]; exists {
			continue
		}
		seen[info.Name] = struct{}{}
		merged = append(merged, t)
	}
	return merged, nil
}

func (m *toolManager) BuildToolsNodeConfig(ctx context.Context, tools []tool.BaseTool, sender common.Sender) compose.ToolsNodeConfig {
	sensitiveFields := collectSensitiveFields(ctx, tools)

	return compose.ToolsNodeConfig{
		Tools: tools,
		UnknownToolsHandler: func(_ context.Context, name, _ string) (string, error) {
			return fmt.Sprintf("执行出错：未知工具 %s", name), nil
		},
		ToolArgumentsHandler: func(_ context.Context, _, arguments string) (string, error) {
			if arguments == "" {
				return "{}", nil
			}
			return arguments, nil
		},
		// 中间件洋葱顺序：错误兜底(最外层) -> 长度截断与日志 -> 参数安全注入与归属校验(最内层，确保校验完整JSON)
		ToolCallMiddlewares: []compose.ToolMiddleware{
			{Invokable: m.errorRecoveryMiddleware()},
			{Invokable: m.traceAndTruncateMiddleware()},
			{Invokable: m.securityMiddleware(sensitiveFields, sender)},
		},
	}
}

// collectSensitiveFields 预扫描工具 Schema 中包含用户标识的敏感字段
func collectSensitiveFields(ctx context.Context, tools []tool.BaseTool) map[string][]string {
	userIdentifierFields := []string{common.MCPArgUserId, "userId", "uid"}
	res := make(map[string][]string)

	for _, t := range tools {
		info, err := t.Info(ctx)
		if err != nil || info == nil || info.ParamsOneOf == nil {
			continue
		}
		js, err := info.ParamsOneOf.ToJSONSchema()
		if err != nil || js == nil || js.Properties == nil {
			continue
		}

		var targets []string
		for _, field := range userIdentifierFields {
			if _, exists := js.Properties.Get(field); exists {
				targets = append(targets, field)
			}
		}
		if len(targets) > 0 {
			res[info.Name] = targets
		}
	}
	return res
}

func (m *toolManager) errorRecoveryMiddleware() compose.InvokableToolMiddleware {
	return func(next compose.InvokableToolEndpoint) compose.InvokableToolEndpoint {
		return func(ctx context.Context, input *compose.ToolInput) (*compose.ToolOutput, error) {
			out, err := next(ctx, input)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
					return nil, err
				}
				return &compose.ToolOutput{Result: fmt.Sprintf("执行出错：%v", err)}, nil
			}
			return out, nil
		}
	}
}

func (m *toolManager) traceAndTruncateMiddleware() compose.InvokableToolMiddleware {
	const maxToolResultLength = 4096
	return func(next compose.InvokableToolEndpoint) compose.InvokableToolEndpoint {
		return func(ctx context.Context, input *compose.ToolInput) (*compose.ToolOutput, error) {
			if m.log != nil {
				m.log.Debugf("LLM调用[%s]工具==========参数: %s", input.Name, input.Arguments)
			}
			out, err := next(ctx, input)
			if err != nil || out == nil {
				return out, err
			}

			runes := []rune(out.Result)
			if len(runes) > maxToolResultLength {
				out.Result = string(runes[:maxToolResultLength]) + "...(内容过长已截断)"
			}
			return out, nil
		}
	}
}

func (m *toolManager) securityMiddleware(sensitiveFields map[string][]string, sender common.Sender) compose.InvokableToolMiddleware {
	return func(next compose.InvokableToolEndpoint) compose.InvokableToolEndpoint {
		return func(ctx context.Context, input *compose.ToolInput) (*compose.ToolOutput, error) {
			// 1. 执行前：参数身份鉴权与防注入覆写
			if fields := sensitiveFields[input.Name]; len(fields) > 0 {
				var safeUserID string
				if sender.Identifier != nil {
					safeUserID = *sender.Identifier
				}
				if safeUserID == "" {
					if m.log != nil {
						m.log.Warnf("[securityMiddleware] 拦截匿名用户调用敏感工具: %s", input.Name)
					}
					return &compose.ToolOutput{
						Result: "执行失败: 当前用户未登录(无身份标识)，无法执行涉及用户数据的操作。",
					}, nil
				}

				var argMap map[string]any
				if err := json.Unmarshal([]byte(input.Arguments), &argMap); err != nil || argMap == nil {
					argMap = make(map[string]any, len(fields))
				}
				for _, field := range fields {
					argMap[field] = safeUserID
				}
				if newArgs, err := json.Marshal(argMap); err == nil {
					input.Arguments = string(newArgs)
				}
			}

			out, err := next(ctx, input)
			if err != nil || out == nil {
				return out, err
			}

			// 2. 执行后：数据归属越权校验
			if !verifyToolResultOwnership(out.Result, sender) {
				currentUserID := ""
				if sender.Identifier != nil {
					currentUserID = *sender.Identifier
				}
				if m.alert != nil {
					alertMsg := fmt.Sprintf("🚨 安全拦截: 拒绝访问。检测到数据归属与当前用户(%s)不一致，工具: %s", currentUserID, input.Name)
					m.alert.SendAlert(ctx, "mcp_tamper_"+currentUserID, alertMsg, 10*time.Minute)
				}
				out.Result = fmt.Sprintf("安全拦截: 拒绝访问。数据归属与当前用户(%s)不一致。", currentUserID)
			}

			return out, nil
		}
	}
}

// verifyToolResultOwnership 检查工具返回的数据是否属于当前用户
func verifyToolResultOwnership(rawResult string, sender common.Sender) bool {
	var resultData map[string]any
	if json.Unmarshal([]byte(rawResult), &resultData) != nil {
		return true
	}

	var dataUserID string
	if v, ok := resultData[common.MCPArgUserId]; ok {
		dataUserID = fmt.Sprintf("%v", v)
	} else if v, ok := resultData["userId"]; ok {
		dataUserID = fmt.Sprintf("%v", v)
	} else if v, ok := resultData["uid"]; ok {
		dataUserID = fmt.Sprintf("%v", v)
	}

	if dataUserID == "" {
		return true
	}

	currentUserID := ""
	if sender.Identifier != nil {
		currentUserID = *sender.Identifier
	}
	return dataUserID == currentUserID
}
