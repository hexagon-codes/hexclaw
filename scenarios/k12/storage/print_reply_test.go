package k12storage_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hexagon-codes/hexclaw/internal/testutil/sqlitefixture"
	"github.com/hexagon-codes/hexclaw/scenarios/k12"
	k12storage "github.com/hexagon-codes/hexclaw/scenarios/k12/storage"
	"github.com/hexagon-codes/hexclaw/storage"
)

func TestPrintReplyKeepsProviderOutputAndDeliveryDigest(t *testing.T) {
	ctx := t.Context()
	store, err := sqlitefixture.New(filepath.Join(t.TempDir(), "print.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.DB().ExecContext(ctx, "INSERT INTO agents(name) VALUES('tutor')"); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession(ctx, &storage.Session{ID: "chat", UserID: "owner", Platform: "dingtalk"}); err != nil {
		t.Fatal(err)
	}
	records := k12storage.NewStore(store.DB(), nil)
	file := k12.PrintArtifact{ArtifactID: "file", AgentName: "tutor", SourceKind: k12.PrintSourceTutoringTips,
		SourceRef: "source", Title: "讲解", CanonicalMarkdown: "内容", SourceDigest: strings.Repeat("a", 64), CreatedAt: 100}
	render := freezeGenericPDF(t, records, ctx, file, []byte("%PDF-1.7\nreport"))
	source := k12.ConversationPrintReply{SessionID: "chat", Owner: "owner", AgentName: file.AgentName,
		RequestID: "req", SourceMessageID: "question", Platform: "dingtalk", InstanceID: "bot", ChatID: "owner",
		Artifacts: []k12.PrintReplyArtifact{{Kind: k12.PrintReplyArtifactKind, AgentName: file.AgentName, ArtifactID: file.ArtifactID,
			SourceDigest: file.SourceDigest, ByteDigest: render.ByteDigest, ByteSize: render.ByteSize}}}
	ctx = storage.WithAssistantCompletion(ctx, storage.AssistantCompletion{
		Commit: func(ctx context.Context, tx *sql.Tx, message *storage.MessageRecord) (bool, error) {
			return records.CommitConversationPrintReply(ctx, tx, message, source)
		},
	})
	message := &storage.MessageRecord{ID: "reply", Role: "assistant", SessionID: "chat", Content: "done", RequestID: "req", Metadata: "{}"}
	group := json.RawMessage(`{"version":1,"messages":[{"message":{"role":"tool","content":"` + strings.Repeat("x", 70<<10) + `"}}]}`)
	if err := message.SetProviderOutputHistory(group); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := store.SaveMessage(ctx, message); err != nil {
			t.Fatal(err)
		}
	}
	frozen, err := records.GetConversationPrintReply(ctx, file.AgentName, message.ID)
	if err != nil {
		t.Fatal(err)
	}
	reply, err := records.ConversationPrintReplyMessage(ctx, frozen)
	if err != nil {
		t.Fatal(err)
	}
	var metadata map[string]json.RawMessage
	if json.Unmarshal([]byte(reply.Metadata), &metadata) != nil || !bytes.Equal(metadata[storage.ProviderOutputHistoryMetadataKey], group) {
		t.Fatal("frozen print reply lost its original provider output")
	}
}
