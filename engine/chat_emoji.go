package engine

import (
	_ "embed"
	"strings"
	"sync"

	"github.com/hexagon-codes/hexclaw/adapter"
)

//go:embed emoji_zwj_17.txt
var emojiJoinerData string

// Unicode 的完整组合优先于它的短前缀。只对扫描副本移除这些组合内部的连接符。
var chatEmojiScanCopy = sync.OnceValue(func() *strings.Replacer {
	_, sequences, _ := strings.Cut(emojiJoinerData, "\n\n")
	var pairs []string
	for _, seq := range strings.Fields(sequences) {
		pairs = append(pairs, seq, strings.ReplaceAll(seq, "\u200d", ""))
	}
	return strings.NewReplacer(pairs...)
})

func chatContentForScan(msg *adapter.Message) string {
	if !strings.ContainsRune(msg.Content, '\u200d') || isSystemDispatch(msg) {
		return msg.Content
	}
	return chatEmojiScanCopy().Replace(msg.Content)
}
