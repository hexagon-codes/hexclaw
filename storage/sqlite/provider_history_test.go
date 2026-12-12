package sqlite

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hexagon-codes/hexclaw/internal/documentflow"
	"github.com/hexagon-codes/hexclaw/internal/mediaflow"
	"github.com/hexagon-codes/hexclaw/render"
	"github.com/hexagon-codes/hexclaw/storage"
)

func TestAssistantCompletionPreservesProviderOutput(t *testing.T) {
	// 超过普通元数据上限，且含不能用浮点数无损往返的协议字段。
	group := json.RawMessage(`{"version":1,"messages":[{"message":{"role":"tool","content":"` +
		strings.Repeat("x", 70<<10) + `"},"provider_continuation":{"output":[{"id":9007199254740993}]}}]}`)
	for _, name := range []string{"document", "media", "untrusted"} {
		t.Run(name, func(t *testing.T) {
			store := newTestStore(t)
			ctx, source := documentSourceFixture(t, store)
			message := &storage.MessageRecord{ID: "reply", Role: "assistant", Content: "done", SessionID: source.SessionID, RequestID: source.ID}
			if name == "untrusted" {
				message.Metadata = `{"` + storage.ProviderOutputHistoryMetadataKey + `":{"version":1,"messages":[{"message":{"role":"assistant","content":"done"}}]}}`
			} else if err := message.SetProviderOutputHistory(group); err != nil {
				t.Fatal(err)
			}
			field := "document_artifacts"
			if name == "media" {
				field = "media_completion_digest"
				repo := store.MediaRepository()
				op, err := repo.Create(ctx, &mediaflow.Operation{ID: "op", Owner: source.UserID, IdempotencyKey: "op", GenerationState: "succeeded", SaveState: "saving"})
				if err != nil {
					t.Fatal(err)
				}
				op.SaveState = "ready"
				op.Assets = []mediaflow.Asset{{ID: "asset", OperationID: op.ID, Kind: "image", Path: "image.png", MIME: "image/png"}}
				if err := repo.Update(ctx, op, op.Revision); err != nil {
					t.Fatal(err)
				}
				ctx = mediaflow.WithReplyCompletion(ctx, mediaflow.ReplyCompletion{Owner: source.UserID, SessionID: source.SessionID, RequestID: source.ID, Assets: op.Assets, Operations: []string{op.ID}})
			} else {
				flow := documentflow.NewService(&documentTextRenderer{dir: t.TempDir()}, store.DocumentRepository())
				file, err := flow.ExportDocument(ctx, "notes", render.FormatTXT, render.RenderOptions{}, "notes.txt")
				if err != nil {
					t.Fatal(err)
				}
				refs, err := json.Marshal([]documentflow.Reference{documentflow.ReferenceFor(file)})
				if err != nil {
					t.Fatal(err)
				}
				ctx, err = flow.ReplyResolver(ctx, source, map[string]string{"artifacts": string(refs)})
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := store.SaveMessage(ctx, message); err != nil {
				t.Fatal(err)
			}
			stored, err := store.GetMessage(ctx, message.ID)
			if err != nil {
				t.Fatal(err)
			}
			if name == "untrusted" {
				if message.HasInternalProviderOutputHistory() || len(stored.Metadata) > maxMessageMetadataBytes {
					t.Fatal("ordinary metadata acquired an internal history exemption")
				}
				return
			}
			var metadata map[string]json.RawMessage
			if json.Unmarshal([]byte(stored.Metadata), &metadata) != nil || len(metadata[field]) == 0 ||
				!bytes.Equal(metadata[storage.ProviderOutputHistoryMetadataKey], group) {
				t.Fatalf("completion lost its reference or changed provider output (%d bytes)", len(stored.Metadata))
			}
			if err := store.SaveMessage(ctx, message); err != nil {
				t.Fatalf("replay failed: %v", err)
			}
		})
	}
}
