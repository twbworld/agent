package user

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"strings"
	"testing"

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
)

// --- 测试替身 (Mocks) ---

type mockChatwootService struct {
	chatwoot.Service
	noteErr error
	convID  uint
	note    string
}

func (m *mockChatwootService) CreatePrivateNote(_ context.Context, conversationID uint, content string) error {
	if m.noteErr != nil {
		return m.noteErr
	}
	m.convID = conversationID
	m.note = content
	return nil
}

type mockMCPService struct {
	mcp.Service
	tools []tool.BaseTool
	err   error
}

func (m *mockMCPService) GetTools(_ context.Context) ([]tool.BaseTool, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.tools, nil
}

func newDiscardLogger() *logrus.Logger {
	l := logrus.New()
	l.SetOutput(io.Discard)
	return l
}

func makeStubTool(name string, withUserID bool, fn func(ctx context.Context, argsJSON string) (string, error)) tool.InvokableTool {
	params := map[string]*schema.ParameterInfo{
		"order_id": {Type: schema.String, Desc: "订单ID"},
	}
	if withUserID {
		params[common.MCPArgUserId] = &schema.ParameterInfo{Type: schema.String, Desc: "用户ID"}
	}
	info := &schema.ToolInfo{
		Name:        name,
		Desc:        "测试工具 " + name,
		ParamsOneOf: schema.NewParamsOneOfByParams(params),
	}
	return utils.NewTool(info, func(ctx context.Context, input map[string]any) (string, error) {
		raw, _ := json.Marshal(input)
		return fn(ctx, string(raw))
	})
}

// --- 单元测试用例 ---

func TestConversationIDContext(t *testing.T) {
	if id, ok := getConversationID(context.Background()); ok || id != 0 {
		t.Fatalf("未注入上下文时应返回 (0, false)，实际: (%d, %v)", id, ok)
	}

	ctx := WithConversationID(context.Background(), 42)
	id, ok := getConversationID(ctx)
	if !ok || id != 42 {
		t.Fatalf("期望读取会话ID 42，实际: (%d, %v)", id, ok)
	}
}

func TestToolManager_LocalTools(t *testing.T) {
	cw := &mockChatwootService{}
	mgr := NewToolManager(ToolManagerConfig{
		ChatwootProvider: func() chatwoot.Service { return cw },
		Log:              newDiscardLogger(),
	})

	tools, err := mgr.BuildAgentTools(context.Background())
	if err != nil {
		t.Fatalf("BuildAgentTools 失败: %v", err)
	}

	toolMap := make(map[string]tool.InvokableTool, len(tools))
	for _, bt := range tools {
		info, _ := bt.Info(context.Background())
		if inv, ok := bt.(tool.InvokableTool); ok {
			toolMap[info.Name] = inv
		}
	}

	t.Run("transfer_to_human正常枚举与兜底原因", func(t *testing.T) {
		transfer := toolMap[string(enum.ToolTransferToHuman)]
		if transfer == nil {
			t.Fatal("未找到 transfer_to_human 工具")
		}

		res, err := transfer.InvokableRun(context.Background(), `{"reason":""}`)
		if err != nil {
			t.Fatalf("执行失败: %v", err)
		}
		var parsed transferToolResult
		if err := json.Unmarshal([]byte(res), &parsed); err != nil {
			t.Fatalf("反序列化结果失败: %v", err)
		}
		if parsed.Reason != enum.TransferToHuman5 {
			t.Fatalf("空原因应兜底为 %q，实际: %q", enum.TransferToHuman5, parsed.Reason)
		}

		res, err = transfer.InvokableRun(context.Background(), `{"reason":"用户要求[转人工]"}`)
		if err != nil {
			t.Fatalf("执行失败: %v", err)
		}
		if err := json.Unmarshal([]byte(res), &parsed); err != nil {
			t.Fatalf("反序列化结果失败: %v", err)
		}
		if parsed.Reason != enum.TransferToHuman1 {
			t.Fatalf("期望原因 %q，实际: %q", enum.TransferToHuman1, parsed.Reason)
		}
	})

	t.Run("add_private_note成功与防御校验", func(t *testing.T) {
		noteTool := toolMap[string(enum.ToolAddPrivateNote)]
		if noteTool == nil {
			t.Fatal("未找到 add_private_note 工具")
		}

		// 缺少会话ID上下文
		if _, err := noteTool.InvokableRun(context.Background(), `{"note":"跟进退款"}`); err == nil {
			t.Fatal("缺少会话ID应返回错误")
		}

		// 备注为空
		ctxWithConv := WithConversationID(context.Background(), 88)
		if _, err := noteTool.InvokableRun(ctxWithConv, `{"note":""}`); err == nil {
			t.Fatal("空备注应返回错误")
		}

		// 正常记录备注
		res, err := noteTool.InvokableRun(ctxWithConv, `{"note":"客户要求加急发货"}`)
		if err != nil {
			t.Fatalf("期望记录成功，实际报错: %v", err)
		}
		if !strings.Contains(res, "备注记录成功") || cw.convID != 88 || cw.note != "客户要求加急发货" {
			t.Fatalf("备注创建结果不符: res=%s, convID=%d, note=%q", res, cw.convID, cw.note)
		}

		// Chatwoot 未初始化报错
		nilMgr := NewToolManager(ToolManagerConfig{Log: newDiscardLogger()}).(*toolManager)
		if err := nilMgr.addPrivateNote(ctxWithConv, common.ToolArgsPrivateNote{Note: "test"}); err == nil {
			t.Fatal("Chatwoot 服务为空时应返回错误")
		}
	})
}

func TestToolManager_BuildAgentTools_MergeAndFallback(t *testing.T) {
	dupLocal := makeStubTool(string(enum.ToolTransferToHuman), false, func(_ context.Context, _ string) (string, error) {
		return "from_mcp", nil
	})
	queryOrder := makeStubTool("query_order", true, func(_ context.Context, _ string) (string, error) {
		return "ok", nil
	})

	mgr := NewToolManager(ToolManagerConfig{
		MCPProvider: func() mcp.Service {
			return &mockMCPService{tools: []tool.BaseTool{nil, dupLocal, queryOrder}}
		},
		Log: newDiscardLogger(),
	})

	tools, err := mgr.BuildAgentTools(context.Background())
	if err != nil {
		t.Fatalf("BuildAgentTools 不应报错: %v", err)
	}
	// 应包含去重后的 transfer_to_human + query_order + add_private_note 共3个工具
	if len(tools) != 3 {
		t.Fatalf("期望合并去重后共3个工具，实际: %d", len(tools))
	}

	// MCP 异常时应优雅降级，保留本地工具
	mgrFallback := NewToolManager(ToolManagerConfig{
		MCPProvider: func() mcp.Service {
			return &mockMCPService{err: errors.New("mcp unreachable")}
		},
		Log: newDiscardLogger(),
	})
	fallbackTools, err := mgrFallback.BuildAgentTools(context.Background())
	if err != nil || len(fallbackTools) != 2 {
		t.Fatalf("MCP失败时应降级返回2个本地工具，实际: len=%d, err=%v", len(fallbackTools), err)
	}
}

func TestToolManager_NewReadFileTool(t *testing.T) {
	mgr := NewToolManager(ToolManagerConfig{Log: newDiscardLogger()})
	backend := filesystem.NewInMemoryBackend()
	ctx := context.Background()

	if err := backend.Write(ctx, &filesystem.WriteRequest{
		FilePath: "/trunc/order.json",
		Content:  "line1\nline2\nline3\nline4_long_content",
	}); err != nil {
		t.Fatalf("写入内存后端失败: %v", err)
	}

	rfTool := mgr.NewReadFileTool(backend, 12).(tool.InvokableTool)

	// 1. 正常按行读取并在超出 maxRunes 时触发截断提示
	out, err := rfTool.InvokableRun(ctx, `{"file_path":"/trunc/order.json","offset":2,"limit":3}`)
	if err != nil {
		t.Fatalf("read_file 执行失败: %v", err)
	}
	if !strings.Contains(out, "line2") || !strings.Contains(out, "单次读取超长已截断") {
		t.Fatalf("期望返回第2行并附带超长截断提示，实际: %q", out)
	}

	// 2. 不限制 maxRunes，读取全部内容
	rfFull := mgr.NewReadFileTool(backend, 0).(tool.InvokableTool)
	fullOut, err := rfFull.InvokableRun(ctx, `{"file_path":"/trunc/order.json","offset":1,"limit":10}`)
	if err != nil || !strings.Contains(fullOut, "line4_long_content") {
		t.Fatalf("期望完整读取内容，实际: %q, err=%v", fullOut, err)
	}

	// 3. 文件不存在或后端为空返回友好提示
	missOut, err := rfTool.InvokableRun(ctx, `{"file_path":"/trunc/not_found.json"}`)
	if err != nil || !strings.Contains(missOut, "已过期或不存在") {
		t.Fatalf("文件不存在时应返回友好提示，实际: %q, err=%v", missOut, err)
	}

	rfNil := mgr.NewReadFileTool(nil, 100).(tool.InvokableTool)
	nilOut, err := rfNil.InvokableRun(ctx, `{"file_path":""}`)
	if err != nil || !strings.Contains(nilOut, "路径为空") {
		t.Fatalf("空路径或空后端应返回友好提示，实际: %q, err=%v", nilOut, err)
	}
}

func TestToolManager_BuildToolsNodeConfig(t *testing.T) {
	mgr := NewToolManager(ToolManagerConfig{Log: newDiscardLogger()})

	failTool := makeStubTool("fail_tool", false, func(ctx context.Context, argsJSON string) (string, error) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if argsJSON == "{}" {
			return "", errors.New("upstream timeout")
		}
		return "ok", nil
	})

	cfg := mgr.BuildToolsNodeConfig(context.Background(), []tool.BaseTool{failTool})
	tn, err := compose.NewToolNode(context.Background(), &cfg)
	if err != nil {
		t.Fatalf("构建 ToolsNode 失败: %v", err)
	}

	// 1. 未知工具与空参数补齐({}) + errorRecoveryMiddleware 错误兜底
	msgs, err := tn.Invoke(context.Background(), schema.AssistantMessage("", []schema.ToolCall{
		{ID: "c1", Function: schema.FunctionCall{Name: "unknown_tool", Arguments: ""}},
		{ID: "c2", Function: schema.FunctionCall{Name: "fail_tool", Arguments: ""}},
	}))
	if err != nil {
		t.Fatalf("ToolsNode 普通工具出错应由兜底中间件转为文本返回，实际报错: %v", err)
	}
	if len(msgs) != 2 ||
		!strings.Contains(msgs[0].Content, "未知工具 unknown_tool") ||
		!strings.Contains(msgs[1].Content, "执行出错：") ||
		!strings.Contains(msgs[1].Content, "upstream timeout") {
		t.Fatalf("兜底输出不符合预期: %+v", msgs)
	}

	// 2. context.Canceled 必须穿透透传，不被 errorRecoveryMiddleware 吞噬
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = tn.Invoke(canceledCtx, schema.AssistantMessage("", []schema.ToolCall{
		{ID: "c3", Function: schema.FunctionCall{Name: "fail_tool", Arguments: "{}"}},
	}))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("期望透传 context.Canceled，实际: %v", err)
	}
}

func TestToolManager_SecurityMiddleware(t *testing.T) {
	mgr := NewToolManager(ToolManagerConfig{Log: newDiscardLogger()})
	ctx := context.Background()

	var capturedArgs string
	orderTool := makeStubTool("query_order", true, func(_ context.Context, argsJSON string) (string, error) {
		capturedArgs = argsJSON
		return `{"user_id":"u_100","order_id":"o_1"}`, nil
	})
	goodsTool := makeStubTool("query_goods", false, func(_ context.Context, _ string) (string, error) {
		return `{"goods_id":"g_1","title":"商品"}`, nil
	})
	tools := []tool.BaseTool{orderTool, goodsTool}

	t.Run("匿名用户调用含敏感字段工具被拦截且非敏感工具放行", func(t *testing.T) {
		mw := mgr.BuildSecurityMiddleware(ctx, tools, common.Sender{})

		wrappedOrder, err := mw.WrapInvokableToolCall(ctx, func(c context.Context, args string, opts ...tool.Option) (string, error) {
			return orderTool.InvokableRun(c, args, opts...)
		}, &adk.ToolContext{Name: "query_order"})
		if err != nil {
			t.Fatalf("WrapInvokableToolCall 失败: %v", err)
		}

		res, err := wrappedOrder(ctx, `{"user_id":"attacker"}`)
		if err != nil || !strings.Contains(res, "当前用户未登录") {
			t.Fatalf("匿名用户调用敏感工具应被拦截，实际: res=%q, err=%v", res, err)
		}

		wrappedGoods, err := mw.WrapInvokableToolCall(ctx, func(c context.Context, args string, opts ...tool.Option) (string, error) {
			return goodsTool.InvokableRun(c, args, opts...)
		}, &adk.ToolContext{Name: "query_goods"})
		if err != nil {
			t.Fatalf("WrapInvokableToolCall 失败: %v", err)
		}
		res, err = wrappedGoods(ctx, `{}`)
		if err != nil || !strings.Contains(res, `"goods_id":"g_1"`) {
			t.Fatalf("非敏感工具应允许匿名调用，实际: res=%q, err=%v", res, err)
		}
	})

	t.Run("强制覆写user_id防注入与数据归属越权校验", func(t *testing.T) {
		uid := "u_100"
		mw := mgr.BuildSecurityMiddleware(ctx, tools, common.Sender{Identifier: &uid})

		// 1. 参数防注入覆写 & 归属一致放行
		capturedArgs = ""
		wrapped, _ := mw.WrapInvokableToolCall(ctx, func(c context.Context, args string, opts ...tool.Option) (string, error) {
			return orderTool.InvokableRun(c, args, opts...)
		}, &adk.ToolContext{Name: "query_order"})

		res, err := wrapped(ctx, `{"user_id":"attacker_999","order_id":"o_1"}`)
		if err != nil || !strings.Contains(res, `"order_id":"o_1"`) {
			t.Fatalf("合法用户数据应放行，实际: res=%q, err=%v", res, err)
		}
		var argMap map[string]any
		if err := json.Unmarshal([]byte(capturedArgs), &argMap); err != nil || argMap[common.MCPArgUserId] != "u_100" {
			t.Fatalf("期望敏感参数被覆写为 u_100，实际入参: %s", capturedArgs)
		}

		// 2. 数据归属不一致拦截
		wrappedTamper, _ := mw.WrapInvokableToolCall(ctx, func(_ context.Context, _ string, _ ...tool.Option) (string, error) {
			return `{"user_id":"other_user","order_id":"o_2"}`, nil
		}, &adk.ToolContext{Name: "query_order"})
		res, err = wrappedTamper(ctx, `{"order_id":"o_2"}`)
		if err != nil || !strings.Contains(res, "安全拦截: 拒绝访问") {
			t.Fatalf("跨用户数据应触发越权拦截，实际: res=%q, err=%v", res, err)
		}

		// 3. EnhancedInvokableToolCall 同样生效参数覆写与越权拦截
		wrappedEnhanced, _ := mw.WrapEnhancedInvokableToolCall(ctx, func(_ context.Context, arg *schema.ToolArgument, _ ...tool.Option) (*schema.ToolResult, error) {
			if arg == nil || !strings.Contains(arg.Text, `"u_100"`) {
				t.Fatalf("Enhanced 参数未覆写为真实 user_id: %+v", arg)
			}
			return &schema.ToolResult{
				Parts: []schema.ToolOutputPart{{Type: schema.ToolPartTypeText, Text: `{"uid":9999999}`}},
			}, nil
		}, &adk.ToolContext{Name: "query_order"})
		eRes, err := wrappedEnhanced(ctx, &schema.ToolArgument{Text: `{"user_id":"evil"}`})
		if err != nil || len(eRes.Parts) == 0 || !strings.Contains(eRes.Parts[0].Text, "安全拦截: 拒绝访问") {
			t.Fatalf("Enhanced 跨用户数据应被拦截，实际: %+v, err=%v", eRes, err)
		}
	})

	t.Run("verifyToolResultOwnership兼容null与大整数", func(t *testing.T) {
		numUID := "1234567"
		sender := common.Sender{Identifier: &numUID}

		cases := []struct {
			name string
			raw  string
			want bool
		}{
			{name: "JSON整数防科学计数法匹配", raw: `{"user_id": 1234567}`, want: true},
			{name: "userId别名匹配", raw: `{"userId": "1234567"}`, want: true},
			{name: "null字段不误报", raw: `{"user_id": null}`, want: true},
			{name: "空字符串不误报", raw: `{"uid": ""}`, want: true},
			{name: "非JSON纯文本放行", raw: `查询成功，无记录`, want: true},
			{name: "跨用户整数ID拦截", raw: `{"uid": 7654321}`, want: false},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := verifyToolResultOwnership(tc.raw, sender); got != tc.want {
					t.Fatalf("verifyToolResultOwnership(%s) = %v, want %v", tc.raw, got, tc.want)
				}
			})
		}
	})
}
