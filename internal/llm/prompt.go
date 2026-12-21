package llm

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components"
	"github.com/cloudwego/eino/components/prompt"
	"github.com/cloudwego/eino/schema"
	"github.com/sirupsen/logrus"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/enum"
)

const (
	triageUserTemplate = `{{- if .contextPrompt}}## 上下文信息{{.contextPrompt}}

{{end -}}
{{- if .questions}}## 可能相关的问题{{range .questions}}
{{.Index}}. {{.Text}}{{end}}

{{end -}}
## 用户最新输入
{{.content}}`

	// 按 Context -> Docs -> Time -> Question 顺序排列，最大化 KV Cache 命中率
	agentUserTemplate = `{{- if .contextPrompt}}## 上下文信息{{.contextPrompt}}

{{end -}}
{{- if .docs}}## 参考资料{{range .docs}}
[问题]: {{.Question}}[回答]: {{.Answer}}{{end}}

{{end -}}
## 当前系统时间
{{.currentTime}}

## 用户最新输入
{{.content}}`
)

type triageQuestion struct {
	Index int
	Text  string
}

// ReferenceDoc 为 Agent Prompt 提供的标准参考资料条目
type ReferenceDoc struct {
	Question string
	Answer   string
}

// TriagePromptInput 定义分诊台模板渲染参数
type TriagePromptInput struct {
	Content            string
	History            []*schema.Message
	RetrievedQuestions []string
	Sender             common.Sender
}

// AgentPromptInput 定义 ReAct Agent 模板渲染参数
type AgentPromptInput struct {
	Content       string
	History       []*schema.Message
	ReferenceDocs []ReferenceDoc
	Sender        common.Sender
	Location      *time.Location
}

// PromptManager 统一管理并格式化项目中的所有 Eino ChatTemplate
type PromptManager interface {
	FormatQuestion(ctx context.Context, questionType, contextText string) ([]*schema.Message, error)
	FormatTriage(ctx context.Context, in TriagePromptInput) ([]*schema.Message, error)
	FormatAgent(ctx context.Context, in AgentPromptInput) ([]*schema.Message, error)
}

type promptManager struct {
	log                    *logrus.Logger
	questionFromContentTpl prompt.ChatTemplate
	questionFromKeywordTpl prompt.ChatTemplate
	triageTpl              prompt.ChatTemplate
	agentTpl               prompt.ChatTemplate
}

// NewPromptManager 初始化统一 Prompt 模板管理器
func NewPromptManager(log *logrus.Logger) PromptManager {
	return &promptManager{
		log: log,
		questionFromContentTpl: prompt.FromMessages(
			schema.FString,
			schema.SystemMessage(string(enum.PromptQuestionFromContent)),
			schema.UserMessage("{context}"),
		),
		questionFromKeywordTpl: prompt.FromMessages(
			schema.FString,
			schema.SystemMessage(string(enum.PromptQuestionFromKeyword)),
			schema.UserMessage("{context}"),
		),
		// 保持 System -> History -> User 的前缀顺序，最大化 KV Cache 命中率
		triageTpl: prompt.FromMessages(
			schema.GoTemplate,
			schema.SystemMessage(string(enum.PromptTriage)),
			schema.MessagesPlaceholder("history", true),
			schema.UserMessage(triageUserTemplate),
		),
		agentTpl: prompt.FromMessages(
			schema.GoTemplate,
			schema.SystemMessage(string(enum.PromptAgent)),
			schema.MessagesPlaceholder("history", true),
			schema.UserMessage(agentUserTemplate),
		),
	}
}

func (p *promptManager) FormatQuestion(ctx context.Context, questionType, contextText string) ([]*schema.Message, error) {
	name := "question_content"
	tpl := p.questionFromContentTpl
	if questionType == "keyword" {
		name = "question_keyword"
		tpl = p.questionFromKeywordTpl
	}
	return p.format(ctx, name, tpl, map[string]any{
		"context": contextText,
	})
}

func (p *promptManager) FormatTriage(ctx context.Context, in TriagePromptInput) ([]*schema.Message, error) {
	questions := make([]triageQuestion, 0, len(in.RetrievedQuestions))
	for i, q := range in.RetrievedQuestions {
		questions = append(questions, triageQuestion{Index: i + 1, Text: q})
	}

	vars := map[string]any{
		"contextPrompt": p.buildContextPrompt("Triage", in.Sender),
		"questions":     questions,
		"content":       in.Content,
	}
	if len(in.History) > 0 {
		vars["history"] = in.History
	}

	return p.format(ctx, "triage", p.triageTpl, vars)
}

func (p *promptManager) FormatAgent(ctx context.Context, in AgentPromptInput) ([]*schema.Message, error) {
	docs := make([]ReferenceDoc, 0, len(in.ReferenceDocs))
	for _, doc := range in.ReferenceDocs {
		docs = append(docs, ReferenceDoc{
			Question: cmp.Or(doc.Question, "相关信息"),
			Answer:   doc.Answer,
		})
	}

	tz := cmp.Or(in.Location, time.Local)
	now := time.Now().In(tz)
	currentTime := fmt.Sprintf("%s (星期%s) [%s]", now.Format(time.DateTime), [...]string{"日", "一", "二", "三", "四", "五", "六"}[now.Weekday()], tz.String())

	vars := map[string]any{
		"contextPrompt": p.buildContextPrompt("RunReActLoop", in.Sender),
		"docs":          docs,
		"currentTime":   currentTime,
		"content":       in.Content,
	}
	if len(in.History) > 0 {
		vars["history"] = in.History
	}

	return p.format(ctx, "agent", p.agentTpl, vars)
}

func (p *promptManager) format(ctx context.Context, name string, tpl prompt.ChatTemplate, vars map[string]any) ([]*schema.Message, error) {
	tplType := "DefaultChatTemplate"
	if typer, ok := tpl.(components.Typer); ok {
		tplType = typer.GetType()
	}

	// DefaultChatTemplate.Format 内部已自带回调触发，此处仅注入业务 Name 并继承全局 Handlers
	cbCtx := callbacks.ReuseHandlers(ctx, &callbacks.RunInfo{
		Name:      name,
		Type:      tplType,
		Component: components.ComponentOfPrompt,
	})
	return tpl.Format(cbCtx, vars)
}

// buildContextPrompt 从 sender 对象构建确定性排序的上下文提示字符串
func (p *promptManager) buildContextPrompt(scene string, sender common.Sender) string {
	attrMap, err := customAttributesToMap(sender.CustomAttributes)
	if err != nil {
		if p.log != nil {
			p.log.Warnf("[%s] 构建上下文提示词失败: %v", scene, err)
		}
		return ""
	}

	// 将 identifier(用户唯一id) 添加到提示词
	if sender.Identifier != nil && *sender.Identifier != "" {
		attrMap[common.MCPArgUserId] = *sender.Identifier
	}

	if len(attrMap) == 0 {
		return ""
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
		return ""
	}
	return attrBuilder.String()
}

func customAttributesToMap(attrs common.CustomAttributes) (map[string]any, error) {
	var attrMap map[string]any
	bytes, err := json.Marshal(attrs)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(bytes, &attrMap); err != nil {
		return nil, err
	}
	if attrMap == nil {
		attrMap = make(map[string]any)
	}
	return attrMap, nil
}
