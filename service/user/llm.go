package user

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cloudwego/eino/components/prompt"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sashabaranov/go-openai"
	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/enum"
	serviceCommon "github.com/twbworld/agent/service/common"
)

const triageUserTemplate = `{{- if .contextPrompt}}## 上下文信息{{.contextPrompt}}

{{end -}}
{{- if .questions}}## 可能相关的问题{{range .questions}}
{{.Index}}. {{.Text}}{{end}}

{{end -}}
## 用户最新输入
{{.content}}`

type triageQuestion struct {
	Index int
	Text  string
}

type LLMService interface {
	Triage(ctx context.Context, content string, history []common.LLMMessage, retrievedQuestions []string, sender common.Sender) (*common.TriageResult, error)
	// RunReActLoop 控制着LLM进行"思考-调用-观察"的多轮循环，并处理最终响应
	RunReActLoop(ctx context.Context, req *common.ChatRequest, referenceDocs []dao.SearchResult, history []common.LLMMessage, sender common.Sender) (*common.LLMComplexResponse, []common.LLMMessage, error)
}

type llmService struct {
	alert        serviceCommon.AlertService
	localTools   []*schema.ToolInfo
	triageTpl    prompt.ChatTemplate
	triageParser schema.MessageParser[common.TriageResult]
}

func NewLLMService(alert serviceCommon.AlertService) LLMService {
	return &llmService{
		alert:      alert,
		localTools: getToolDefinitions(),
		// 保持 System -> History -> User 的前缀顺序，最大化 KV Cache 命中率
		triageTpl: prompt.FromMessages(
			schema.GoTemplate,
			schema.SystemMessage(string(enum.PromptTriage)),
			schema.MessagesPlaceholder("history", true),
			schema.UserMessage(triageUserTemplate),
		),
		triageParser: schema.NewMessageJSONParser[common.TriageResult](&schema.MessageJSONParseConfig{
			ParseFrom: schema.MessageParseFromContent,
		}),
	}
}

func (s *llmService) Triage(ctx context.Context, content string, history []common.LLMMessage, retrievedQuestions []string, sender common.Sender) (*common.TriageResult, error) {
	if global.LLMService == nil {
		return nil, fmt.Errorf("LLM客户端未初始化")
	}

	contextPrompt, err := s.buildContextPrompt(sender)
	if err != nil {
		global.Log.Warnf("[Triage] 构建上下文提示词失败: %v", err)
		contextPrompt = ""
	}

	questions := make([]triageQuestion, 0, len(retrievedQuestions))
	for i, q := range retrievedQuestions {
		questions = append(questions, triageQuestion{Index: i + 1, Text: q})
	}

	vars := map[string]any{
		"contextPrompt": contextPrompt,
		"questions":     questions,
		"content":       content,
	}
	if len(history) > 0 {
		vars["history"] = toSchemaMessages(history)
	}

	// 按 Context(键已排序) -> RAG问题 -> 用户输入 的确定性顺序格式化提示词
	messages, err := s.triageTpl.Format(ctx, vars)
	if err != nil {
		return nil, fmt.Errorf("格式化分诊台提示词失败: %w", err)
	}

	// 调用小模型,使用结构化输出
	respMsg, err := global.LLMService.Chat(ctx, &llm.ChatRequest{
		Role:            enum.LLMRoleTriage,
		Messages:        messages,
		SchemaName:      enum.SchemaNameTriage,
		Schema:          buildTriageSchema(len(retrievedQuestions)),
		Strict:          true,
		DisableThinking: true,
	})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("分诊台LLM调用失败: %w", err)
	}

	triageResult, err := llm.ParseStructuredOutput(ctx, s.triageParser, respMsg)
	if err != nil {
		return nil, fmt.Errorf("解析分诊台返回的JSON失败: %w, 原始返回: %s", err, respMsg.Content)
	}

	return &triageResult, nil
}

// buildTriageSchema 通过结构体反射生成基础 Schema，并绑定 enum 枚举与动态候选索引
func buildTriageSchema(questionCount int) *jsonschema.Schema {
	r := jsonschema.Reflector{
		AllowAdditionalProperties: false,
		DoNotReference:            true,
	}
	s := r.Reflect(&common.TriageResult{})
	if s.Properties == nil {
		return s
	}

	if prop, ok := s.Properties.Get("intent"); ok {
		prop.Description = string(enum.TriageDescIntent)
		prop.Enum = []any{
			string(enum.TriageIntentBusiness),
			string(enum.TriageIntentRequestHuman),
			string(enum.TriageIntentOffTopic),
		}
	}
	if prop, ok := s.Properties.Get("emotion"); ok {
		prop.Description = string(enum.TriageDescEmotion)
		prop.Enum = []any{
			string(enum.TriageEmotionNegative),
			string(enum.TriageEmotionNeutral),
			string(enum.TriageEmotionPositive),
		}
	}
	if prop, ok := s.Properties.Get("urgency"); ok {
		prop.Description = string(enum.TriageDescUrgency)
		prop.Enum = []any{
			string(enum.TriageUrgencyHigh),
			string(enum.TriageUrgencyNormal),
		}
	}
	if prop, ok := s.Properties.Get("matched_question_index"); ok {
		allowedIndices := make([]any, 0, questionCount+1)
		for i := range questionCount + 1 {
			allowedIndices = append(allowedIndices, i)
		}
		prop.Description = string(enum.TriageDescAnswerID)
		prop.Enum = allowedIndices
	}
	return s
}

// 从 sender 对象构建上下文提示字符串
func (s *llmService) buildContextPrompt(sender common.Sender) (string, error) {
	attrMap, err := customAttributesToMap(sender.CustomAttributes)
	if err != nil {
		return "", fmt.Errorf("转换CustomAttributes为map失败: %w", err)
	}

	// 将 identifier(用户唯一id) 添加到提示词
	if sender.Identifier != nil && *sender.Identifier != "" {
		attrMap[common.MCPArgUserId] = *sender.Identifier
	}

	if len(attrMap) == 0 {
		return "", nil
	}

	// 提取并排序 Keys，确保 Prompt 的确定性，从而提高 KV Cache 命中率
	keys := make([]string, 0, len(attrMap))
	for k := range attrMap {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var attrBuilder strings.Builder
	hasContent := false
	for _, key := range keys {
		value := attrMap[key]
		if value == nil {
			continue
		}
		if vStr, ok := value.(string); ok && vStr != "" {
			fmt.Fprintf(&attrBuilder, "\n- %s: %s", key, vStr)
			hasContent = true
		} else if _, ok := value.(string); !ok {
			fmt.Fprintf(&attrBuilder, "\n- %s: %v", key, value)
			hasContent = true
		}
	}

	if !hasContent {
		return "", nil
	}

	return attrBuilder.String(), nil
}

func customAttributesToMap(attrs common.CustomAttributes) (map[string]any, error) {
	var attrMap map[string]any
	bytes, err := json.Marshal(attrs)
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(bytes, &attrMap)
	if err != nil {
		return nil, err
	}
	return attrMap, nil
}

type mappedTool struct {
	ClientName string
	ToolName   string
	Def        mcp.Tool
}

// buildAgentUserPrompt 按照 Context -> Docs -> Time -> Question 的确定性顺序组装用户提示词，最大化 KV Cache 命中率
func (s *llmService) buildAgentUserPrompt(content string, referenceDocs []dao.SearchResult, sender common.Sender) string {
	var sb strings.Builder
	contextPrompt, err := s.buildContextPrompt(sender)
	if err != nil {
		global.Log.Warnf("[RunReActLoop] 构建上下文提示词失败: %v", err)
	} else if contextPrompt != "" {
		sb.WriteString("## 上下文信息")
		sb.WriteString(contextPrompt)
	}

	if len(referenceDocs) > 0 {
		sb.WriteString("\n\n## 参考资料")
		for _, doc := range referenceDocs {
			question := cmp.Or(doc.Question, "相关信息")
			fmt.Fprintf(&sb, "\n[问题]: %s[回答]: %s", question, doc.Answer)
		}
	}

	sb.WriteString("\n\n## 当前系统时间\n")
	tz := cmp.Or(global.Tz, time.Local)
	now := time.Now().In(tz)
	fmt.Fprintf(&sb, "%s (星期%s) [%s]", now.Format(time.DateTime), [...]string{"日", "一", "二", "三", "四", "五", "六"}[now.Weekday()], tz.String())
	sb.WriteString("\n\n## 用户最新输入\n")
	sb.WriteString(content)

	return sb.String()
}

// buildMCPTools 获取并装配 MCP 工具定义为 Eino ToolInfo 格式，按字母排序以最大化 KV Cache 命中率
func (s *llmService) buildMCPTools() ([]*schema.ToolInfo, map[string]mappedTool) {
	if global.MCPService == nil {
		return nil, nil
	}

	toolMapByClient := global.MCPService.GetAvailableToolsWithClient()

	// 提取 Key 并排序，保证顺序绝对一致，最大化命中 KV Cache
	clientNames := make([]string, 0, len(toolMapByClient))
	for cName := range toolMapByClient {
		clientNames = append(clientNames, cName)
	}
	slices.Sort(clientNames)

	mcpToolsMap := make(map[string]mappedTool)
	var tools []*schema.ToolInfo

	for _, clientName := range clientNames {
		clientTools := toolMapByClient[clientName]
		// 对客户端内的工具名也进行排序
		slices.SortFunc(clientTools, func(a, b mcp.Tool) int {
			return cmp.Compare(a.Name, b.Name)
		})

		for _, tool := range clientTools {
			// 优先使用原生工具名，若存在冲突则追加客户端前缀(并过滤连字符)，最大化确保 LLM 的意图识别率
			safeName := tool.Name
			if _, exists := mcpToolsMap[safeName]; exists {
				safeName = fmt.Sprintf("%s_%s", strings.ReplaceAll(clientName, "-", "_"), tool.Name)
			}

			mcpToolsMap[safeName] = mappedTool{ClientName: clientName, ToolName: tool.Name, Def: tool}

			var params *schema.ParamsOneOf
			if tool.InputSchema != nil {
				if b, err := json.Marshal(tool.InputSchema, json.Deterministic(true)); err == nil {
					js := new(jsonschema.Schema)
					if err := json.Unmarshal(b, js); err == nil {
						params = schema.NewParamsOneOfByJSONSchema(js)
					} else {
						global.Log.Warnf("[buildMCPTools] 反序列化工具 %s 参数 Schema 失败: %v", safeName, err)
					}
				} else {
					global.Log.Warnf("[buildMCPTools] 序列化工具 %s 参数 Schema 失败: %v", safeName, err)
				}
			}
			if params == nil {
				params = schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{})
			}

			tools = append(tools, &schema.ToolInfo{
				Name:        safeName,
				Desc:        tool.Description,
				ParamsOneOf: params,
			})
		}
	}
	return tools, mcpToolsMap
}

// executeSingleTool 执行单个工具调用（含参数安全注入、MCP 调用、数据归属校验及长度截断）
func (s *llmService) executeSingleTool(ctx context.Context, toolName, arguments string, mcpToolsMap map[string]mappedTool, sender common.Sender) string {
	var resultStr string
	if meta, ok := mcpToolsMap[toolName]; ok {
		if global.MCPService == nil {
			return "执行失败: MCP服务未启用或处于离线状态"
		}

		safeArgs, shouldExecute, rejectReason := s.ensureSafeArguments(arguments, meta.Def, sender)
		if !shouldExecute {
			resultStr = rejectReason
		} else {
			rawResult, mcpErr := global.MCPService.ExecuteTool(ctx, meta.ClientName, meta.ToolName, safeArgs)
			if mcpErr != nil {
				resultStr = fmt.Errorf("[%s]%w", toolName, mcpErr).Error()
			} else if !s.verifyToolResultOwnership(rawResult, sender) {
				currentUserID := ""
				if sender.Identifier != nil {
					currentUserID = *sender.Identifier
				}

				// 数据越权与伪造篡改拦截，单用户10分钟防抖
				alertMsg := fmt.Sprintf("🚨 安全拦截: 拒绝访问。检测到数据归属与当前用户(%s)不一致，工具: %s", currentUserID, toolName)
				s.alert.SendAlert(ctx, "mcp_tamper_"+currentUserID, alertMsg, 10*time.Minute)

				resultStr = fmt.Sprintf("安全拦截: 拒绝访问。数据归属与当前用户(%s)不一致。", currentUserID)
			} else {
				resultStr = rawResult
			}
		}
	} else if res, err := executeTool(ctx, toolName, arguments); err == nil {
		resultStr = res
	} else {
		resultStr = fmt.Sprintf("[%s]执行失败: %v", toolName, err)
	}

	const maxToolResultLength = 4096
	runes := []rune(resultStr)
	if len(runes) > maxToolResultLength {
		resultStr = string(runes[:maxToolResultLength]) + "...(内容过长已截断)"
	}

	return resultStr
}

func (s *llmService) RunReActLoop(ctx context.Context, req *common.ChatRequest, referenceDocs []dao.SearchResult, history []common.LLMMessage, sender common.Sender) (*common.LLMComplexResponse, []common.LLMMessage, error) {
	if global.LLMService == nil {
		return nil, nil, fmt.Errorf("LLM客户端未初始化")
	}

	if req != nil && req.Conversation.ID != 0 {
		ctx = WithConversationID(ctx, req.Conversation.ID)
	}

	// 装配 MCP 工具与本地内置工具
	mcpTools, mcpToolsMap := s.buildMCPTools()
	tools := make([]*schema.ToolInfo, 0, len(mcpTools)+len(s.localTools))
	tools = append(tools, mcpTools...)
	tools = append(tools, s.localTools...)

	userPrompt := s.buildAgentUserPrompt(req.Content, referenceDocs, sender)
	maxRounds := int(*global.Config().Ai.MaxReActRounds)

	// 能够确保后续工具调用的 N 个回合之间始终保持绝对连贯且越来越长的 KV 前缀，实现 100% 缓存命中。
	messages := make([]*schema.Message, 0, len(history)+2+maxRounds*2)
	messages = append(messages, schema.SystemMessage(string(enum.PromptAgent)))
	messages = append(messages, toSchemaMessages(history)...)
	messages = append(messages, schema.UserMessage(userPrompt))

	chatReq := &llm.ChatRequest{
		Role:      enum.LLMRoleAgent,
		Messages:  messages,
		Tools:     tools,
		MaxRounds: maxRounds,
	}

	var isTransfer bool
	var transferReason enum.TransferToHuman

	global.Log.Debugf("ReAct==========提示词: %s 工具个数: %d", userPrompt, len(tools))

	// 利用底层的 ChatAuto 处理自动化 ReAct
	finalMsgs, err := global.LLMService.ChatAuto(ctx, chatReq, func(tCtx context.Context, toolName, arguments string) (string, error) {
		global.Log.Debugf("LLM调用[%s]工具==========参数: %s", toolName, arguments)

		// 拦截转人工操作，发送终止循环指令
		if toolName == string(enum.ToolTransferToHuman) {
			isTransfer = true
			var args common.ToolArgsTransfer
			transferReason = enum.TransferToHuman5
			if e := json.Unmarshal([]byte(arguments), &args); e == nil && args.Reason != "" {
				transferReason = enum.TransferToHuman(args.Reason)
			}
			return "", llm.ErrStopAuto
		}

		return s.executeSingleTool(tCtx, toolName, arguments, mcpToolsMap, sender), nil
	})

	originalLen := len(messages)

	// 处理兜底强制退出
	if errors.Is(err, llm.ErrMaxRoundsExceeded) {
		global.Log.Warnf("会话 %d 超出了 ReAct 循环最大次数，强制兜底转人工。", req.Conversation.ID)
		return &common.LLMComplexResponse{
			TransferToHuman: true,
			TransferReason:  enum.TransferToHuman5,
		}, toCommonMessages(finalMsgs[min(originalLen, len(finalMsgs)):]), nil
	} else if err != nil {
		return nil, toCommonMessages(finalMsgs[min(originalLen, len(finalMsgs)):]), fmt.Errorf("调用LLM失败: %w", err)
	}

	if isTransfer {
		return &common.LLMComplexResponse{
			TransferToHuman: true,
			TransferReason:  transferReason,
		}, toCommonMessages(finalMsgs[min(originalLen, len(finalMsgs)):]), nil
	}

	// 提取最终回复并剥离末尾助手消息，避免与 chat.go 追加逻辑重复写入历史
	var finalReply string
	end := len(finalMsgs)
	if end > originalLen {
		lastMsg := finalMsgs[end-1]
		if lastMsg != nil && lastMsg.Role == schema.Assistant && len(lastMsg.ToolCalls) == 0 {
			finalReply = lastMsg.Content
			end--
		}
	}

	var intermediateMsgs []common.LLMMessage
	if end > originalLen {
		intermediateMsgs = toCommonMessages(finalMsgs[originalLen:end])
	}

	return &common.LLMComplexResponse{
		TransferToHuman: false,
		Reply:           finalReply,
	}, intermediateMsgs, nil
}

// ensureSafeArguments 检查并注入必要的安全参数，拦截敏感操作，并执行防注入参数覆盖
func (s *llmService) ensureSafeArguments(args string, toolDef mcp.Tool, sender common.Sender) (jsontext.Value, bool, string) {
	var argMap map[string]any
	if err := json.Unmarshal([]byte(args), &argMap); err != nil {
		if argMap == nil {
			argMap = make(map[string]any)
		}
	}

	var schemaMap map[string]any
	if b, err := json.Marshal(toolDef.InputSchema); err == nil {
		_ = json.Unmarshal(b, &schemaMap)
	}

	props, ok := schemaMap["properties"].(map[string]any)
	if !ok {
		return jsontext.Value(args), true, ""
	}

	// 定义可能存在的用户标识敏感字段，抹平不同 MCP 工具的命名差异
	userIdentifierFields := []string{"user_id", "userId", "uid"}
	var targetFields []string

	for _, field := range userIdentifierFields {
		if _, exists := props[field]; exists {
			targetFields = append(targetFields, field)
		}
	}

	// 如果工具定义中包含敏感字段，必须执行强管控
	if len(targetFields) > 0 {
		var safeUserID string
		if sender.Identifier != nil {
			safeUserID = *sender.Identifier
		}

		// 1. 无合法身份标识，直接拒绝执行
		if safeUserID == "" {
			global.Log.Warnf("[ensureSafeArguments] 拦截匿名用户调用敏感工具: %s", toolDef.Name)
			return nil, false, "执行失败: 当前用户未登录(无身份标识)，无法执行涉及用户数据的操作。"
		}

		// 2. 防注入重构：无条件清除 LLM 生成的伪造字段，强制回填 HMAC 验签后的受信任身份
		for _, field := range targetFields {
			argMap[field] = safeUserID
		}

		if newArgs, err := json.Marshal(argMap); err == nil {
			return newArgs, true, ""
		}
	}

	return jsontext.Value(args), true, ""
}

// verifyToolResultOwnership 检查工具返回的数据是否属于当前用户
func (s *llmService) verifyToolResultOwnership(rawResult string, sender common.Sender) bool {
	// 尝试解析JSON结果
	var resultData map[string]any
	if json.Unmarshal([]byte(rawResult), &resultData) != nil {
		// 非JSON结果，默认安全(或无法判断归属)，放行
		return true
	}

	// 提取数据中的用户ID
	var dataUserID string
	if v, ok := resultData[common.MCPArgUserId]; ok {
		dataUserID = fmt.Sprintf("%v", v)
	} else if v, ok := resultData["userId"]; ok {
		dataUserID = fmt.Sprintf("%v", v)
	} else if v, ok := resultData["uid"]; ok {
		dataUserID = fmt.Sprintf("%v", v)
	}

	// 如果数据中没有包含用户ID，则认为不涉及敏感归属，放行
	if dataUserID == "" {
		return true
	}

	// 比较当前用户ID
	currentUserID := ""
	if sender.Identifier != nil {
		currentUserID = *sender.Identifier
	}

	return dataUserID == currentUserID
}

func toSchemaMessages(msgs []common.LLMMessage) []*schema.Message {
	if len(msgs) == 0 {
		return nil
	}
	res := make([]*schema.Message, len(msgs))
	for i, msg := range msgs {
		sm := &schema.Message{
			Role:       schema.RoleType(msg.Role),
			Content:    msg.Content,
			Name:       msg.Name,
			ToolCallID: msg.ToolCallID,
			ToolCalls:  toSchemaToolCalls(msg.ToolCalls),
		}
		if sm.Role == schema.Tool {
			sm.ToolName = msg.Name
		}
		res[i] = sm
	}
	return res
}

func toCommonMessages(msgs []*schema.Message) []common.LLMMessage {
	if len(msgs) == 0 {
		return nil
	}
	res := make([]common.LLMMessage, 0, len(msgs))
	for _, msg := range msgs {
		if msg == nil {
			continue
		}
		name := msg.Name
		if msg.Role == schema.Tool {
			name = cmp.Or(msg.ToolName, msg.Name)
		}
		res = append(res, common.LLMMessage{
			Role:       string(msg.Role),
			Content:    msg.Content,
			ToolCalls:  toOpenAIToolCalls(msg.ToolCalls),
			ToolCallID: msg.ToolCallID,
			Name:       name,
		})
	}
	return res
}

func toSchemaToolCalls(calls []openai.ToolCall) []schema.ToolCall {
	if len(calls) == 0 {
		return nil
	}
	res := make([]schema.ToolCall, len(calls))
	for i, tc := range calls {
		res[i] = schema.ToolCall{
			Index: tc.Index,
			ID:    tc.ID,
			Type:  string(tc.Type),
			Function: schema.FunctionCall{
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			},
		}
	}
	return res
}

func toOpenAIToolCalls(calls []schema.ToolCall) []openai.ToolCall {
	if len(calls) == 0 {
		return nil
	}
	res := make([]openai.ToolCall, len(calls))
	for i, tc := range calls {
		res[i] = openai.ToolCall{
			Index: tc.Index,
			ID:    tc.ID,
			Type:  openai.ToolType(tc.Type),
			Function: openai.FunctionCall{
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			},
		}
	}
	return res
}
