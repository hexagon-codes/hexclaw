package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// ModelReasoningControlDigest 只摘要精确模型的已配置推理控制，不包含供应商凭据。
func ModelReasoningControlDigest(provider LLMProviderConfig, model string) string {
	support, control := ModelReasoningControl(provider, model)
	if support != LLMReasoningSupportSupported || control == nil {
		return ""
	}
	raw, err := json.Marshal(control)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}
