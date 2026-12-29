package k12storage_test

import (
	"encoding/json"
	"testing"
	"time"

	k12storage "github.com/hexagon-codes/hexclaw/scenarios/k12/storage"
	"github.com/hexagon-codes/hexclaw/scenarios/k12/usecase"
	"github.com/hexagon-codes/hexclaw/storage"
)

func TestTutorCurrentProblemAndNumberPath(t *testing.T) {
	s, _ := problemAssetStore(t)
	ref, _, _ := tutorRefFixture(t, s, "reference", "photo")
	var q usecase.RecognizedQuestion
	if err := json.Unmarshal([]byte(ref.QuestionJSON), &q); err != nil {
		t.Fatal(err)
	}
	q.SourceNumberPath = []string{"二", "（3）"}
	data, _ := json.Marshal(q)
	ref.QuestionJSON = string(data)
	if err := s.SaveTutorSourceRefs(t.Context(), []k12storage.TutorContextRef{ref}); err != nil {
		t.Fatal(err)
	}
	deps := &usecase.Deps{Records: s}
	for _, tc := range []struct {
		query string
		want  usecase.TutorFollowupKind
	}{
		{"这道题怎么做？每盒有6支笔，8盒共有多少支？", usecase.TutorFollowupUnhandled},
		{"第3题：果园有72棵树，平均种成9排，每排几棵？", usecase.TutorFollowupUnhandled},
		{"这题 27÷3+8 等于多少？", usecase.TutorFollowupUnhandled},
		{"第三题第1小题请讲一下", usecase.TutorFollowupUnmatched},
		{"第3题和第7题都解释一下", usecase.TutorFollowupUnmatched},
		{"第3、7题的解法", usecase.TutorFollowupUnmatched},
		{"第2题第3小题", usecase.TutorFollowupQuestion},
		{"第二大题的第（3）小题", usecase.TutorFollowupQuestion},
		{"第2题（3）为什么这样算", usecase.TutorFollowupQuestion},
		{"第三题请再讲讲", usecase.TutorFollowupQuestion},
		{"这题为什么要除以四分之三？", usecase.TutorFollowupQuestion},
		{"请总结第三单元的课文主题", usecase.TutorFollowupUnhandled},
		{"第3题里的2/7代表什么？", usecase.TutorFollowupQuestion},
		{"第3题中的七分之二表示什么？", usecase.TutorFollowupQuestion},
		{"这题中的2/7是多少？", usecase.TutorFollowupQuestion},
		{"第3题：计算2/7+5/7等于多少？", usecase.TutorFollowupUnhandled},
	} {
		input := usecase.TutorFollowupInput{OwnerScope: ref.OwnerScope, AgentName: ref.AgentName, ConversationKey: ref.ConversationKey, MessageID: "m-" + tc.query, Query: tc.query}
		got, err := deps.ResolveTutorFollowup(t.Context(), input)
		if err != nil || got.Kind != tc.want {
			t.Errorf("%q: kind=%s want %s err=%v", tc.query, got.Kind, tc.want, err)
		}
		var count int
		if err := s.DB().QueryRow("select count(*) from k12_tutor_context_refs where message_id=?", input.MessageID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if (count == 1) != (tc.want == usecase.TutorFollowupQuestion) {
			t.Errorf("unexpected persistent association for %q", tc.query)
		}
	}
}

func TestTutorFollowupSkipsOnlyItsPersistedChannelMessage(t *testing.T) {
	s, _ := problemAssetStore(t)
	ctx := t.Context()
	r, _, _ := tutorRefFixture(t, s, "channel", "source")
	r.ConversationKey = k12storage.TutorConversationKey("dingtalk", "bot", "chat")
	if err := s.SaveTutorSourceRefs(ctx, []k12storage.TutorContextRef{r}); err != nil {
		t.Fatal(err)
	}
	d := &usecase.Deps{Records: s}
	input := usecase.TutorFollowupInput{OwnerScope: r.OwnerScope, AgentName: r.AgentName, ConversationKey: r.ConversationKey, MessageID: "first", Query: "第三题再解释一下", ReplyTo: "source"}
	if got, err := d.ResolveTutorFollowup(ctx, input); err != nil || got.Kind != usecase.TutorFollowupQuestion {
		t.Fatal(got, err)
	}
	now := time.Now()
	if _, err := s.DB().Exec("insert into sessions(id,user_id,platform,instance_id,chat_id,created_at,updated_at) values('private','guardian','dingtalk','bot','chat',?,?)", now, now); err != nil {
		t.Fatal(err)
	}
	save := func(id string) {
		if _, err := s.DB().Exec("insert into messages(id,session_id,role,content,created_at) values(?,'private','user','text',?)", storage.IMRequestIDForEvent("dingtalk", "bot", id), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	save("first")
	input.MessageID = "next"
	input.Query = "这题再简单点"
	input.ReplyTo = ""
	if got, err := d.ResolveTutorFollowup(ctx, input); err != nil || got.Kind != usecase.TutorFollowupQuestion {
		t.Fatal(got.Kind, err)
	}
	save("unrelated")
	input.MessageID = "last"
	if got, err := d.ResolveTutorFollowup(ctx, input); err != nil || got.Kind != usecase.TutorFollowupUnhandled {
		t.Fatal(got.Kind, err)
	}
}
