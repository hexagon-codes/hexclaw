package engine

import (
	"context"
	"strings"

	"github.com/hexagon-codes/ai-core/llm"
	"github.com/hexagon-codes/hexclaw/egress"
)

// 云模型仅获得当前出站信封允许消费的历史搜索，沿用原策略，不据工具调用开启记忆。
func chatHistoryToolsForEgress(ctx context.Context, tools []llm.ToolDefinition) []llm.ToolDefinition {
	if !providerIsCloud(ctx) || len(tools) == 0 {
		return tools
	}
	requests, _ := egress.RequestsFromContext(ctx)
	allowed := false
	if len(requests) > 0 {
		request := requests[0]
		request.DataClass = egress.ClassMemory
		allowed = (&egress.Policy{}).Evaluate(request).AllowCloud
	}
	if allowed {
		return tools
	}
	out := make([]llm.ToolDefinition, 0, len(tools))
	for _, tool := range tools {
		if !strings.EqualFold(strings.TrimSpace(tool.Function.Name), "session_search") {
			out = append(out, tool)
		}
	}
	return out
}

// memoryRuntimeEnabled 返回当前自动记忆行为的总开关。
// 文件对象保持挂接以保留手动管理和既有数据；启停共用 FileMemory 配置，不产生第二事实源。
func (e *ReActEngine) memoryRuntimeEnabled() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.fileMem != nil && (e.cfg == nil || e.cfg.FileMemory.Enabled)
}

// ingestEnabledMemoryFacts 在总开关的同一次运行快照下提交自动抽取结果。
// 关闭操作等待已开始的短写入完成，关闭回执返回后迟到的抽取结果不能继续落库。
func (e *ReActEngine) ingestEnabledMemoryFacts(ctx context.Context, facts []extractedFact, role string) int {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.fileMem == nil || (e.cfg != nil && !e.cfg.FileMemory.Enabled) {
		return 0
	}
	return e.ingestExtractedFacts(ctx, facts, role)
}
