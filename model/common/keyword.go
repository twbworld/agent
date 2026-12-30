package common

import (
	"fmt"
	"strings"
)

// Question 代表与知识库条目关联的单个关键字/问题
type Question struct {
	ID       int    `json:"id"`                          // 原始 Chatwoot 预设回复 ID
	Question string `json:"question" binding:"required"` // short_code 的内容
	Type     string `json:"type"`                        // '类型: 'AI_SEMANTIC', 'HYBRID', 'EXACT'
}

// KnowledgeItem 代表知识库UI中的单个条目，它将一个答案与多个问题分组。
type KnowledgeItem struct {
	ID        string      `json:"id"`                  // 分组的唯一标识符 (例如，答案的哈希值)
	Answer    string      `json:"answer"`              // 预设回复的内容
	Questions []*Question `json:"questions"`           // 关联的问题/关键字列表
	UpdatedAt int64       `json:"updatedAt,omitempty"` // 该知识条目下所有问题中最新的更新时间
}

// UpsertKnowledgeItemRequest 是创建或更新知识条目的请求体。
type UpsertKnowledgeItemRequest struct {
	// ID用于更新现有条目（内容哈希），新增时可为空。
	ID        string      `json:"id"`
	Answer    string      `json:"answer" binding:"required"`
	Questions []*Question `json:"questions" binding:"required,min=1,dive"`
}

const (
	// KnowledgeConflictSemantic 表示与已有知识条目的语义冲突。
	KnowledgeConflictSemantic = "semantic"
	// KnowledgeConflictDuplicate 表示本次提交中的重复语义问题。
	KnowledgeConflictDuplicate = "duplicate"
)

// KnowledgeConflict 描述一个可定位到具体问题和知识条目的冲突。
type KnowledgeConflict struct {
	Kind             string  `json:"kind"`
	Question         string  `json:"question"`
	ExistingQuestion string  `json:"existing_question"`
	ExistingItemID   string  `json:"existing_item_id,omitempty"`
	ExistingAnswer   string  `json:"existing_answer"`
	SourceID         int64   `json:"source_id,omitempty"`
	Similarity       float32 `json:"similarity"`
	Threshold        float32 `json:"threshold"`
}

// KnowledgeConflictError 聚合入库前发现的知识冲突。
type KnowledgeConflictError struct {
	Conflicts []KnowledgeConflict
}

func (e *KnowledgeConflictError) Error() string {
	if e == nil || len(e.Conflicts) == 0 {
		return "知识条目存在冲突，已阻止入库"
	}

	details := make([]string, 0, min(len(e.Conflicts), 3))
	for _, conflict := range e.Conflicts {
		if conflict.Kind == KnowledgeConflictDuplicate {
			details = append(details, fmt.Sprintf("问题“%s”在本次提交中重复", conflict.Question))
		} else {
			details = append(details, fmt.Sprintf("问题“%s”与条目 %s 的问题“%s”相似度为 %.4f（阈值 %.4f）",
				conflict.Question, conflict.ExistingItemID, conflict.ExistingQuestion, conflict.Similarity, conflict.Threshold))
		}
		if len(details) == 3 {
			break
		}
	}
	return fmt.Sprintf("检测到 %d 个知识冲突，已阻止入库：%s", len(e.Conflicts), strings.Join(details, "；"))
}

// GenerateQuestionRequest 是 AI 问题生成助手的请求体。
type GenerateQuestionRequest struct {
	Context string `json:"context" binding:"required"`
	Type    string `json:"type"` // 'content' 或 'keyword'
}

// GenerateQuestionResponse 是 AI 问题生成助手的响应体。
type GenerateQuestionResponse struct {
	Questions []string `json:"questions" jsonschema:"required,description=生成的相关问题列表"`
}
