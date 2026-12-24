package user

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/filesystem"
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
	readFileToolName            = "read_file"
	convIDKey        toolCtxKey = 1
)

// WithConversationID 将会话 ID 写入 context。
// 这样本地工具（如 add_private_note）可以直接从后台读取会话 ID，不需要暴露给大模型作为入参，防止模型传错。
func WithConversationID(ctx context.Context, convID uint) context.Context {
	return context.WithValue(ctx, convIDKey, convID)
}

func getConversationID(ctx context.Context) (uint, bool) {
	id, ok := ctx.Value(convIDKey).(uint)
	return id, ok
}

// ToolManagerConfig 定义工具管理器所需的外部依赖。
// Chatwoot 和 MCP 使用函数动态获取，目的是支持配置热重载后能拿到最新客户端，也方便单元测试替换。
type ToolManagerConfig struct {
	Alert            serviceCommon.AlertService
	ChatwootProvider func() chatwoot.Service
	MCPProvider      func() mcp.Service
	Log              *logrus.Logger
}

// ToolManager 统一管理本地内置工具和外部 MCP 工具的装配、执行策略与安全校验
type ToolManager interface {
	// BuildAgentTools 合并外部 MCP 工具和本地内置工具，并按名称去重
	BuildAgentTools(ctx context.Context) ([]tool.BaseTool, error)
	// BuildToolsNodeConfig 生成 Eino 工具节点的运行配置（包含未知工具、空参数和错误兜底处理）
	BuildToolsNodeConfig(ctx context.Context, tools []tool.BaseTool) compose.ToolsNodeConfig
	// BuildSecurityMiddleware 生成工具安全校验中间件，用于防止用户 ID 伪造和跨用户数据越权
	BuildSecurityMiddleware(ctx context.Context, tools []tool.BaseTool, sender common.Sender) adk.ChatModelAgentMiddleware
	// NewReadFileTool 创建一个只读临时内存文件的工具，供大模型按行读取被截断的超长工具结果
	NewReadFileTool(backend filesystem.Backend, maxRunes int) tool.BaseTool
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

type transferToolResult struct {
	Message string               `json:"message"`
	Reason  enum.TransferToHuman `json:"reason"`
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

// initLocalTools 初始化程序内置的本地工具（不依赖外部 MCP 服务）
func (m *toolManager) initLocalTools() []tool.BaseTool {
	// 1. 转人工工具：这里手动定义参数 Schema，限制大模型只能从枚举的几种原因中选择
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
	// 注意：这个工具内部并不直接调 Chatwoot 转人工接口，只是把原因返回出去。
	// 因为在 llm.go 中已把它配置为 ReturnDirectly（直返工具），调用后会直接中止 ReAct 循环，
	// 再由外层 chat.go 根据返回结果统一执行设置宽限期、发提示语和改会话状态。
	transferTool := utils.NewTool(transferInfo, func(_ context.Context, input common.ToolArgsTransfer) (transferToolResult, error) {
		reason := cmp.Or(enum.TransferToHuman(input.Reason), enum.TransferToHuman5)
		return transferToolResult{
			Message: "已触发转人工流程",
			Reason:  reason,
		}, nil
	})

	// 2. 添加私密备注工具：通过 struct tag 自动推导参数 Schema，执行时从 ctx 读取当前会话 ID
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

// addPrivateNote 调用 Chatwoot 接口为当前会话写入一条仅客服可见的私密备注
func (m *toolManager) addPrivateNote(ctx context.Context, input common.ToolArgsPrivateNote) error {
	var cw chatwoot.Service
	if m.chatwootProvider != nil {
		cw = m.chatwootProvider()
	}
	if cw == nil {
		return errors.New("chatwoot 服务未初始化")
	}

	// 会话 ID 由上层 RunReActLoop 注入 ctx，避免让大模型自己传参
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

// BuildAgentTools 拉取所有可用工具，按 "MCP 工具优先、本地工具补充" 的顺序合并并按工具名去重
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

type readFileArgs struct {
	FilePath string `json:"file_path"`
	Offset   int    `json:"offset,omitempty"`
	Limit    int    `json:"limit,omitempty"`
}

// NewReadFileTool 构建面向单次请求内存后端的只读工具。
// 当业务工具返回数据太长时，ADK 的 reduction 中间件会把完整内容保存到临时内存文件并截断返回；
// 如果大模型需要看被截断的部分，可以通过这个 read_file 工具按行分段读取。
func (m *toolManager) NewReadFileTool(backend filesystem.Backend, maxRunes int) tool.BaseTool {
	info := &schema.ToolInfo{
		Name: readFileToolName,
		Desc: "按行读取被截断或清理卸载到临时内存文件中的完整工具返回内容（仅当前对话轮次有效）。",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"file_path": {
				Type:     schema.String,
				Desc:     "工具截断或清理提示中给出的临时文件路径（如 /trunc/... 或 /clear/...）",
				Required: true,
			},
			"offset": {
				Type: schema.Integer,
				Desc: "起始行号（从1开始，默认1）",
			},
			"limit": {
				Type: schema.Integer,
				Desc: "最多读取的行数（默认100，最大200）",
			},
		}),
	}

	return utils.NewTool(info, func(ctx context.Context, input readFileArgs) (string, error) {
		if backend == nil || input.FilePath == "" {
			return "未找到该临时文件或路径为空，请重新调用原业务工具获取数据。", nil
		}
		// 规范化读取行范围，防止一次拉取过多行再次撑爆上下文
		offset := max(input.Offset, 1)
		limit := input.Limit
		if limit <= 0 {
			limit = 100
		} else if limit > 200 {
			limit = 200
		}

		fc, err := backend.Read(ctx, &filesystem.ReadRequest{
			FilePath: input.FilePath,
			Offset:   offset,
			Limit:    limit,
		})
		if err != nil || fc == nil {
			// 内存文件只在当前一轮对话内有效，读不到时引导大模型重新查业务接口
			return "该临时摘要文件已过期或不存在（仅当前轮有效），如需详细信息请重新调用原业务工具查询。", nil
		}

		// 如果单次读取的字符数依然超过上限，截断并提示大模型调小 limit 分段读
		if maxRunes > 0 {
			if runes := []rune(fc.Content); len(runes) > maxRunes {
				return string(runes[:maxRunes]) + "...(单次读取超长已截断，请调小 limit 或调整 offset 分段读取)", nil
			}
		}
		return fc.Content, nil
	})
}

// BuildToolsNodeConfig 配置工具执行节点的兜底策略，避免大模型传错工具名、漏传参数或工具报错导致整个对话中断
func (m *toolManager) BuildToolsNodeConfig(_ context.Context, tools []tool.BaseTool) compose.ToolsNodeConfig {
	return compose.ToolsNodeConfig{
		Tools: tools,
		// 大模型幻觉出不存在的工具名时，返回文本提示而不是直接抛 error 中断
		UnknownToolsHandler: func(_ context.Context, name, _ string) (string, error) {
			return fmt.Sprintf("执行出错：未知工具 %s", name), nil
		},
		// 部分大模型对无参工具会传空字符串，补成 "{}" 防止 JSON 解析失败
		ToolArgumentsHandler: func(_ context.Context, _, arguments string) (string, error) {
			if arguments == "" {
				return "{}", nil
			}
			return arguments, nil
		},
		// 错误兜底置于最外层，统一捕获内部中间件（reduction/security）及工具执行返回的错误
		ToolCallMiddlewares: []compose.ToolMiddleware{
			{Invokable: m.errorRecoveryMiddleware()},
		},
	}
}

// BuildSecurityMiddleware 构建挂载于 ADK Handlers（位于 reduction 截断内层）的工具安全校验中间件。
// 之所以放在 ADK 层且处于 reduction 内层，是因为 reduction 会截断超长返回值；
// 如果安全校验放在截断之后，无法解析被截断的 JSON，就会漏掉越权检查。
func (m *toolManager) BuildSecurityMiddleware(ctx context.Context, tools []tool.BaseTool, sender common.Sender) adk.ChatModelAgentMiddleware {
	return &toolSecurityMiddleware{
		BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{},
		manager:                      m,
		sensitiveFields:              collectSensitiveFields(ctx, tools),
		sender:                       sender,
	}
}

type toolSecurityMiddleware struct {
	*adk.BaseChatModelAgentMiddleware
	manager         *toolManager
	sensitiveFields map[string][]string // 记录每个工具包含哪些用户身份字段（如 user_id/userId/uid）
	sender          common.Sender       // 当前聊天的实际发送者信息（其中的 Identifier 经过平台签名校验）
}

// WrapInvokableToolCall 拦截返回纯文本（string）的常规工具调用，执行前篡改参数保护与执行后归属检查
func (mw *toolSecurityMiddleware) WrapInvokableToolCall(_ context.Context, endpoint adk.InvokableToolCallEndpoint, tCtx *adk.ToolContext) (adk.InvokableToolCallEndpoint, error) {
	if tCtx == nil {
		return endpoint, nil
	}
	return func(ctx context.Context, argumentsInJSON string, opts ...tool.Option) (string, error) {
		// 1. 执行前：检查并强制覆写用户身份参数
		safeArgs, blocked := mw.sanitizeArguments(tCtx.Name, argumentsInJSON)
		if blocked != "" {
			return blocked, nil
		}

		res, err := endpoint(ctx, safeArgs, opts...)
		if err != nil {
			return res, err
		}

		// 2. 执行后：检查返回结果里的数据是否属于当前用户
		if denied := mw.checkOwnership(ctx, tCtx.Name, res); denied != "" {
			return denied, nil
		}
		return res, nil
	}, nil
}

// WrapEnhancedInvokableToolCall 拦截返回结构化多段内容（*schema.ToolResult）的增强工具调用。
// Eino 中普通工具和增强工具走不同的接口路径，因此需要同时包装，防止安全逻辑被绕过。
func (mw *toolSecurityMiddleware) WrapEnhancedInvokableToolCall(_ context.Context, endpoint adk.EnhancedInvokableToolCallEndpoint, tCtx *adk.ToolContext) (adk.EnhancedInvokableToolCallEndpoint, error) {
	if tCtx == nil {
		return endpoint, nil
	}
	return func(ctx context.Context, toolArgument *schema.ToolArgument, opts ...tool.Option) (*schema.ToolResult, error) {
		var rawArgs string
		if toolArgument != nil {
			rawArgs = toolArgument.Text
		}
		// 1. 执行前：检查并强制覆写用户身份参数
		safeArgs, blocked := mw.sanitizeArguments(tCtx.Name, rawArgs)
		if blocked != "" {
			return &schema.ToolResult{
				Parts: []schema.ToolOutputPart{{Type: schema.ToolPartTypeText, Text: blocked}},
			}, nil
		}

		// 复制一份参数结构体再替换文本，避免直接修改原指针
		var nextArg *schema.ToolArgument
		if toolArgument != nil {
			argCopy := *toolArgument
			argCopy.Text = safeArgs
			nextArg = &argCopy
		} else if safeArgs != rawArgs {
			nextArg = &schema.ToolArgument{Text: safeArgs}
		}

		res, err := endpoint(ctx, nextArg, opts...)
		if err != nil || res == nil {
			return res, err
		}

		// 2. 执行后：逐段校验文本返回内容的数据归属
		for _, part := range res.Parts {
			if part.Type == schema.ToolPartTypeText {
				if denied := mw.checkOwnership(ctx, tCtx.Name, part.Text); denied != "" {
					return &schema.ToolResult{
						Parts: []schema.ToolOutputPart{{Type: schema.ToolPartTypeText, Text: denied}},
					}, nil
				}
			}
		}
		return res, nil
	}, nil
}

// sanitizeArguments 在工具调用前做身份校验和防注入：
// 如果工具包含 user_id 等敏感参数，强制覆盖为当前真实登录用户的 Identifier（不信任大模型或用户输入的值）。
func (mw *toolSecurityMiddleware) sanitizeArguments(toolName, argumentsInJSON string) (string, string) {
	fields := mw.sensitiveFields[toolName]
	if len(fields) == 0 {
		return argumentsInJSON, ""
	}

	var safeUserID string
	if mw.sender.Identifier != nil {
		safeUserID = *mw.sender.Identifier
	}
	// 当前用户未登录（无身份标识）时，直接拒绝调用所有涉及用户数据的工具
	if safeUserID == "" {
		if mw.manager != nil && mw.manager.log != nil {
			mw.manager.log.Warnf("[securityMiddleware] 拦截匿名用户调用敏感工具: %s", toolName)
		}
		return "", "执行失败: 当前用户未登录(无身份标识)，无法执行涉及用户数据的操作。"
	}

	var argMap map[string]any
	if err := json.Unmarshal([]byte(argumentsInJSON), &argMap); err != nil || argMap == nil {
		argMap = make(map[string]any, len(fields))
	}
	for _, field := range fields {
		argMap[field] = safeUserID
	}
	if newArgs, err := json.Marshal(argMap); err == nil {
		return string(newArgs), ""
	}
	return argumentsInJSON, ""
}

// checkOwnership 在工具调用后做防越权校验：如果返回数据不属于当前用户，拦截返回值并发送告警
func (mw *toolSecurityMiddleware) checkOwnership(ctx context.Context, toolName, rawResult string) string {
	if verifyToolResultOwnership(rawResult, mw.sender) {
		return ""
	}

	var currentUserID string
	if mw.sender.Identifier != nil {
		currentUserID = *mw.sender.Identifier
	}
	if mw.manager != nil && mw.manager.alert != nil {
		alertMsg := fmt.Sprintf("🚨 安全拦截: 拒绝访问。检测到数据归属与当前用户(%s)不一致，工具: %s", currentUserID, toolName)
		mw.manager.alert.SendAlert(ctx, "mcp_tamper_"+currentUserID, alertMsg, 10*time.Minute)
	}
	return fmt.Sprintf("安全拦截: 拒绝访问。数据归属与当前用户(%s)不一致。", currentUserID)
}

// collectSensitiveFields 在初始化中间件时预扫描所有工具的参数定义，
// 找出每个工具里包含 user_id / userId / uid 的字段名，避免每次调用工具都重复解析 Schema。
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

// errorRecoveryMiddleware 将工具执行过程中产生的普通 error 转换为文本返回给大模型，
// 让大模型有机会换参数重试或转接人工，而不是直接让整个工作流报错终止；但如果是取消信号则直接透传退出。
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

// verifyToolResultOwnership 检查工具返回的顶层 JSON 数据是否属于当前用户。
// 若返回结果不是 JSON 对象，或不含用户 ID 字段（如商品详情），默认放行。
func verifyToolResultOwnership(rawResult string, sender common.Sender) bool {
	var resultData map[string]any
	if json.Unmarshal([]byte(rawResult), &resultData) != nil {
		return true
	}

	var dataUserID string
	for _, field := range [...]string{common.MCPArgUserId, "userId", "uid"} {
		if v, ok := resultData[field]; ok && v != nil {
			if formatted := formatIdentifierValue(v); formatted != "" {
				dataUserID = formatted
				break
			}
		}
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

// formatIdentifierValue 将工具返回的用户 ID 统一转为纯文本十进制字符串。
// Go 将 JSON 反序列化为 map[string]any 时，数字会被解析成 float64，
// 若直接用 %v 打印大整数会出现科学计数法（如 1.23e+06），导致与字符串型用户 ID 比对失败。
func formatIdentifierValue(v any) string {
	switch val := v.(type) {
	case string:
		return val
	case float64:
		if float64(int64(val)) == val {
			return strconv.FormatInt(int64(val), 10)
		}
		return strconv.FormatFloat(val, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(val, 10)
	case uint64:
		return strconv.FormatUint(val, 10)
	case int:
		return strconv.Itoa(val)
	default:
		return fmt.Sprintf("%v", val)
	}
}
