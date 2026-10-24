package user

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"

	"github.com/sashabaranov/go-openai"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/enum"
)

type toolCtxKey string

const convIDKey toolCtxKey = "conversation_id"

// WithConversationID 将会话 ID 注入 context，解耦业务字段与通用工具执行签名
func WithConversationID(ctx context.Context, convID uint) context.Context {
	return context.WithValue(ctx, convIDKey, convID)
}

func getConversationID(ctx context.Context) (uint, bool) {
	id, ok := ctx.Value(convIDKey).(uint)
	return id, ok
}

func getToolDefinitions() []openai.Tool {
	return []openai.Tool{
		{
			Type: openai.ToolTypeFunction,
			Function: &openai.FunctionDefinition{
				Name:        string(enum.ToolTransferToHuman),
				Description: "当无法处理、用户要求、情绪激动或涉及高风险业务时，调用此工具转接人工客服。",
				Strict:      true,
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"reason": map[string]any{
							"type": "string",
							"enum": []string{
								string(enum.TransferToHuman1),
								string(enum.TransferToHuman4),
								string(enum.TransferToHuman5),
								string(enum.TransferToHuman6),
							},
							"description": "转接人工的具体原因",
						},
					},
					"required":             []string{"reason"},
					"additionalProperties": false,
				},
			},
		},
		{
			Type: openai.ToolTypeFunction,
			Function: &openai.FunctionDefinition{
				Name:        string(enum.ToolAddPrivateNote),
				Description: "添加一条仅客服可见的待处理事项或重要备注",
				Strict:      true,
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"note": map[string]any{
							"type":        "string",
							"description": "备注信息",
						},
					},
					"required":             []string{"note"},
					"additionalProperties": false,
				},
			},
		},
	}
}

func executeTool(ctx context.Context, toolName string, argsJSON string) (string, error) {
	switch toolName {
	case string(enum.ToolAddPrivateNote):
		return addPrivateNote(ctx, argsJSON)
	default:
		return "", fmt.Errorf("未知工具：%s", toolName)
	}
}

func addPrivateNote(ctx context.Context, argsJSON string) (string, error) {
	if global.ChatwootService == nil {
		return "", errors.New("chatwoot 服务未初始化")
	}

	convID, ok := getConversationID(ctx)
	if !ok || convID == 0 {
		return "", errors.New("会话上下文缺失，无法添加私密备注")
	}

	var p common.ToolArgsPrivateNote
	if err := json.Unmarshal([]byte(argsJSON), &p); err != nil {
		return "", fmt.Errorf("参数解析失败：%w", err)
	}
	if p.Note == "" {
		return "", errors.New("备注内容不能为空")
	}

	if err := global.ChatwootService.CreatePrivateNote(ctx, convID, p.Note); err != nil {
		return "", fmt.Errorf("创建备注失败: %w", err)
	}
	return "备注记录成功", nil
}
