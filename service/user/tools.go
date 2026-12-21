package user

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"

	"github.com/cloudwego/eino/schema"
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

func getToolDefinitions() []*schema.ToolInfo {
	return []*schema.ToolInfo{
		{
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
		},
		{
			Name: string(enum.ToolAddPrivateNote),
			Desc: "添加仅客服可见的待处理事项或重要备注",
			ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
				"note": {
					Type:     schema.String,
					Desc:     "备注信息",
					Required: true,
				},
			}),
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
