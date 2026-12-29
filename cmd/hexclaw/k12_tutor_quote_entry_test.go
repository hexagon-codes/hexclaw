package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hexagon-codes/hexagon"
	"github.com/hexagon-codes/hexclaw/adapter"
	"github.com/hexagon-codes/hexclaw/config"
	"github.com/hexagon-codes/hexclaw/engine"
	"github.com/hexagon-codes/hexclaw/internal/testutil/sqlitefixture"
	"github.com/hexagon-codes/hexclaw/llmrouter"
	agentrouter "github.com/hexagon-codes/hexclaw/router"
	"github.com/hexagon-codes/hexclaw/scenario"
	"github.com/hexagon-codes/hexclaw/scenarios/k12"
	k12storage "github.com/hexagon-codes/hexclaw/scenarios/k12/storage"
	"github.com/hexagon-codes/hexclaw/scenarios/k12/usecase"
	"github.com/hexagon-codes/hexclaw/skill"
	"github.com/hexagon-codes/hexclaw/storage"
)

func tutorQuoteEntryFixture(t *testing.T, s *k12storage.Store) {
	t.Helper()
	ctx := context.Background()
	const agent = "child-tutor"
	if _, err := s.DB().Exec(`INSERT INTO agents(name) VALUES(?)`, agent); err != nil {
		t.Fatal(err)
	}
	attempt := k12.Attempt{AttemptID: "quote-attempt", AgentName: agent, SubmissionID: "quote-submission", ProblemID: "quote-question", AnswerState: "present", AnswerRaw: "4", AnswerMarkdown: "4", ConfirmedVersion: 1, InputDigest: "sha256:input", CreatedAt: 100, UpdatedAt: 100}
	if err := s.PutProblemAttemptSnapshot(ctx, k12.ProblemAttemptSnapshot{Problems: []k12.Problem{{ProblemID: attempt.ProblemID, AgentName: agent, SubmissionID: attempt.SubmissionID, PageAssetID: "quote-page", Ordinal: 1, ProblemKind: k12.ProblemKindStandalone, Subject: "数学", StemRaw: "2+2=?", StemMarkdown: "2+2=?", CanonicalVersion: 1, CreatedAt: 100, UpdatedAt: 100}}, Attempts: []k12.Attempt{attempt}}); err != nil {
		t.Fatal(err)
	}
	job, err := k12.NewGradingJobRecord(agent, "quote-session", k12.GradingJobFields{SubmissionID: attempt.SubmissionID, SourceKind: "test", IdempotencyKey: "quote-job", ConfirmationState: k12.GradingConfirmationPending, AnchorState: k12.GradingAnchorPending, ModelSnapshot: k12.GradingModelSnapshot{Provider: "fixture", Model: "fixture", Route: "fixture/fixture"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, job); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, 2)
	for _, operation := range []k12.GradingItemOperation{k12.GradingItemOperationSolve, k12.GradingItemOperationGrade} {
		id := "quote-" + string(operation)
		in := k12.GradingItemInvocation{InvocationID: id, AgentName: agent, JobID: job.RecordID, ProblemID: attempt.ProblemID, AttemptID: attempt.AttemptID, Operation: operation, OperationAttempt: 1, RequestDigest: "sha256:request-" + id, InputRevision: 1, InputDigest: attempt.InputDigest, RouteSnapshot: k12.GradingModelSnapshot{Provider: "fixture", Model: "fixture", Route: "fixture/fixture"}, CreatedAt: 100}
		if _, _, err := s.PrepareGradingItemInvocation(ctx, in); err != nil {
			t.Fatal(err)
		}
		if _, err := s.MarkGradingItemInvocationSent(ctx, agent, id); err != nil {
			t.Fatal(err)
		}
		if _, err := s.MarkGradingItemInvocationSucceeded(ctx, agent, id, "sha256:"+id, `{"ok":true}`); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	result, err := json.Marshal(usecase.PhotoGradeItem{Status: usecase.PhotoCorrect})
	if err != nil {
		t.Fatal(err)
	}
	item, _, err := s.CommitGradingAssessmentItem(ctx, k12.GradingAssessmentItem{AgentName: agent, JobID: job.RecordID, ProblemID: attempt.ProblemID, AttemptID: attempt.AttemptID, ConfirmedVersion: 1, InputDigest: attempt.InputDigest, Status: k12.GradingAssessmentCorrect, ResultJSON: string(result), ResultDigest: "sha256:quote-result", SolveInvocationID: ids[0], GradeInvocationID: ids[1], ProjectionStatus: k12.GradingProjectionCommitted, CreatedAt: 200}, k12storage.GradingAssessmentEffects{})
	if err != nil {
		t.Fatal(err)
	}
	question, err := json.Marshal(usecase.RecognizedQuestion{ProblemID: attempt.ProblemID, ConfirmedVersion: 1, SourceNumberPath: []string{"3"}, Question: "2+2=?", StudentAnswer: "4"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveTutorSourceRefs(ctx, []k12storage.TutorContextRef{{OwnerScope: usecase.DefaultLocalOwnerScope, AgentName: agent, ConversationKey: k12storage.TutorConversationKey("dingtalk", "bot-1", "family-group"), MessageID: "quote-photo", Kind: "source", JobID: job.RecordID, ProblemID: attempt.ProblemID, InputRevision: 1, ResultDigest: item.ResultDigest, PrintedNumber: "3", QuestionJSON: string(question)}}); err != nil {
		t.Fatal(err)
	}
	route := k12.ImageTaskRouteSnapshot{Provider: "fixture", Model: "fixture", Route: "fixture/fixture", Capability: "vision", SelectionSource: "explicit", PolicyVersion: "image-task-routing-v1", PromptVersion: "image-task-classifier-v1"}
	dispatch := k12.ImageTaskDispatch{DispatchID: "quote-task", AgentName: agent, LearnerID: "child", SourceKind: k12.ImageTaskSourceDesktop, SourceRef: "quote-photo", SourceSessionID: "quote-session", SourceAssetRefs: []string{"asset://child-tutor/" + strings.Repeat("a", 64) + ".png"}, SourceDigest: "sha256:source", TaskIntent: k12.ImageTaskIntentUnknown, Status: k12.ImageTaskStatusRouting, ClassificationRouteSnapshot: route, RoutePolicySnapshot: route, ClassificationInvocationID: "quote-classify", IdempotencyKey: "quote-dispatch", RequestDigest: "sha256:dispatch", AttemptGeneration: 1, CreatedAt: 100, UpdatedAt: 100}
	if _, _, err := s.PrepareImageTaskDispatch(ctx, dispatch, k12.ImageTaskInvocation{InvocationID: "quote-classify", AgentName: agent, DispatchID: dispatch.DispatchID, Operation: k12.ImageTaskOperationClassification, OperationKey: "quote-classification", RequestDigest: "sha256:classification", RouteSnapshot: route, Status: k12.ImageTaskInvocationPrepared, Attempt: 1, CreatedAt: 100, UpdatedAt: 100}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`INSERT INTO k12_homework_submissions (submission_id,dispatch_id,agent_name,learner_id,source_kind,source_ref,source_asset_refs_json,task_intent,status,grading_job_id,idempotency_key,created_at,updated_at) VALUES('quote-submission','quote-task',?,'child','desktop','quote-photo','[]','completed_homework','completed',?,'quote-homework',100,100)`, agent, job.RecordID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`UPDATE k12_image_task_invocations SET status='succeeded',result_digest='sha256:title',result_json=? WHERE invocation_id='quote-classify'`, `{"WorkTitleCandidate":{"value":"五升六数学《暑假作业》每日一练 Day5","source":"image_vision","confidence":0.99,"evidence_ref":"asset_index:0#试卷顶部标题区域"}}`); err != nil {
		t.Fatal(err)
	}
}

// 按已送达的状态通知关联原任务。仅使用查询列，避免构造模型输出或发出渠道消息。
func TestK12DingTalkUnconfirmedPhotoFollowup(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	run := func(stmt string) {
		t.Helper()
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	run(`CREATE TABLE im_photo_intakes(platform,instance_id,chat_id,sender_id,provider_message_id,route_json,page_count,received_at_ms);
	CREATE TABLE k12_image_task_dispatches(dispatch_id,agent_name,status,classification_invocation_id,target_object_id);
	CREATE TABLE k12_image_task_invocations(agent_name,dispatch_id,operation,attempt,created_at,status);
	CREATE TABLE k12_im_inbound_receipts(receipt_id,platform,instance_id,chat_id,provider_message_id,owner_scope,agent_name,binding_id,page_count);
	CREATE TABLE k12_im_inbound_pages(receipt_id,source_receipt_id);
	CREATE TABLE k12_im_inbound_dispatches(receipt_id,image_task_id,final_artifact_id);
	CREATE TABLE k12_delivery_receipts(agent_name,binding_id,platform,instance_id,chat_id,object_kind,object_id,status,part_kind,updated_at,external_message_id);
	CREATE TABLE k12_homework_submissions(dispatch_id,agent_name,grading_job_id);
	CREATE TABLE k12_grading_jobs(record_id,agent_name,status,failure_kind,failed_stage);
	CREATE TABLE sessions(id,user_id,platform,instance_id,chat_id);
	CREATE TABLE messages(session_id,role,created_at DATETIME);
	INSERT INTO im_photo_intakes VALUES('dingtalk','bot-1','parent','parent','photo','{"AgentName":"child-tutor","BindingID":"agent-rule:43"}',1,110000);
	INSERT INTO k12_im_inbound_receipts VALUES('source','dingtalk','bot-1','parent','photo','desktop-user','child-tutor','agent-rule:43',1);
	INSERT INTO k12_im_inbound_pages VALUES('page','source');
	INSERT INTO k12_im_inbound_dispatches VALUES('page','task','');
	INSERT INTO k12_homework_submissions VALUES('task','child-tutor','job');
	INSERT INTO k12_grading_jobs VALUES('job','child-tutor','outcome_unknown','provider_outcome_unknown','recognizing');
	INSERT INTO k12_delivery_receipts VALUES('child-tutor','agent-rule:43','dingtalk','bot-1','parent','dingtalk_photo_status_notice','page:outcome_unknown','delivered','markdown',120,'notice');
	INSERT INTO sessions VALUES('sid','parent','dingtalk','Family Tutor','parent');
	INSERT INTO messages VALUES('sid','assistant','1970-01-01 00:01:30+00:00');`)
	r := k12PhotoTestRouter(t, true, k12TutorScenario)
	cfg, _ := r.GetAgent("child-tutor")
	r.LoadAll([]agentrouter.AgentConfig{*cfg}, "child-tutor", []agentrouter.Rule{{ID: 43, Platform: "dingtalk", InstanceID: "Family Tutor", ChatID: "parent", AgentName: "child-tutor"}})
	p := newK12TutorIdentityPolicy(r, nil)
	p.followup = &usecase.Deps{Records: k12storage.NewStore(db, nil)}
	check := func(instance, sender, text, quote, want string) {
		t.Helper()
		ctx := adapter.WithPlatformInstanceIdentity(t.Context(), instance, "dingtalk")
		msg := &adapter.Message{ID: "q", Platform: adapter.PlatformDingtalk, InstanceID: "Family Tutor", ChatID: "parent", UserID: sender, Content: text, ReplyTo: quote}
		res, err := p.ProcessDingtalkFollowup(ctx, msg, func(context.Context, *adapter.Message) (*adapter.Reply, error) {
			return &adapter.Reply{Content: "ordinary"}, nil
		})
		if err != nil || res == nil || !strings.Contains(res.Content, want) {
			t.Fatalf("%s %s want %q result=%+v err=%v", text, quote, want, res, err)
		}
	}
	const unknown = "为什么未确认？"
	check("bot-1", "parent", unknown, "", "识题请求")
	check("bot-1", "parent", "这次图片处理结果为什么还没确认？", "", "识题请求")
	check("bot-1", "parent", "杭州的天气为什么还没确认？", "", "ordinary")
	check("bot-1", "other", unknown, "", "无法把")
	check("bot-2", "parent", unknown, "", "无法把")
	check("bot-1", "parent", unknown, "bad-reference", "无法把")
	run(`INSERT INTO messages VALUES('sid','user','1970-01-01 00:02:30+00:00')`)
	check("bot-1", "parent", unknown, "", "无法把")
	check("bot-1", "parent", unknown, "notice", "识题请求")
	run(`DELETE FROM messages;INSERT INTO im_photo_intakes SELECT platform,instance_id,chat_id,sender_id,'new',route_json,2,160000 FROM im_photo_intakes`)
	check("bot-1", "parent", unknown, "", "无法把")
	run(`UPDATE k12_grading_jobs SET failed_stage='assessing',failure_kind='item_invocation_outcome_unknown'`)
	check("bot-1", "parent", unknown, "photo", "图片已识别")
	run(`UPDATE k12_grading_jobs SET status='completed'`)
	check("bot-1", "parent", unknown, "notice", "无法把")
	run(`DELETE FROM k12_homework_submissions;
	INSERT INTO k12_image_task_dispatches VALUES('task','child-tutor','failed','initial','');
	INSERT INTO k12_image_task_invocations VALUES('child-tutor','task','classification',1,110,'outcome_unknown')`)
	check("bot-1", "parent", unknown, "notice", "分类")
	check("bot-1", "parent", unknown, "photo", "分类")
	run(`UPDATE k12_image_task_dispatches SET status='routing'`)
	check("bot-1", "parent", unknown, "photo", "分类")
	run(`UPDATE k12_image_task_dispatches SET status='cancelled'`)
	check("bot-1", "parent", unknown, "notice", "无法把")
	run(`UPDATE k12_image_task_dispatches SET status='failed'`)
	check("bot-1", "other", unknown, "photo", "无法把")
	check("bot-2", "parent", unknown, "notice", "无法把")
	check("bot-1", "parent", unknown, "", "无法把")
	run(`INSERT INTO k12_image_task_invocations VALUES('child-tutor','task','classification',2,140,'succeeded')`)
	check("bot-1", "parent", unknown, "notice", "无法把")
}

func TestK12TutorQuoteEntryStopsUnmatchedAndIdentityBeforeProvider(t *testing.T) {
	ctx := context.Background()
	store, err := sqlitefixture.New(filepath.Join(t.TempDir(), "quote.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Init(ctx); err != nil {
		t.Fatal(err)
	}
	registry := scenario.NewRegistry()
	if err := registry.Assemble(k12.Pack(k12.NewCurriculumStub())); err != nil {
		t.Fatal(err)
	}
	records := k12storage.NewStore(store.DB(), registry.Records)
	tutorQuoteEntryFixture(t, records)
	router := k12PhotoTestRouter(t, true, k12TutorScenario)
	agent, _ := router.GetAgent("child-tutor")
	agent.Metadata[k12.MetaKeyChildName] = "小明"
	agent.Metadata[k12.MetaKeyPromptContractVersion] = k12.TutorIdentityPromptContractVersion
	router.LoadAll([]agentrouter.AgentConfig{*agent}, "child-tutor", []agentrouter.Rule{
		{Platform: "dingtalk", InstanceID: "bot-1", ChatID: "family-group", AgentName: "child-tutor"},
		{Platform: "dingtalk", InstanceID: "bot-1", ChatID: "new-family", AgentName: "child-tutor"},
	})
	policy := newK12TutorIdentityPolicy(router, nil)
	policy.followup = &usecase.Deps{Records: records}
	policy.resolveInstanceID = func(platform, instanceRef string) (string, error) {
		if platform != "dingtalk" || instanceRef != "Family Tutor" {
			t.Fatalf("unexpected physical instance reference: %q / %q", platform, instanceRef)
		}
		return "bot-1", nil
	}
	provider := &k12VisionRequestCaptureProvider{}
	cfg := config.DefaultConfig()
	cfg.Compaction.Enabled = false
	cfg.FileMemory.Enabled = false
	cfg.Memory.LongTerm.Enabled = false
	cfg.LLM.Cache.Enabled = false
	cfg.LLM.Default = "capture"
	cfg.LLM.Providers = map[string]config.LLMProviderConfig{"capture": {Model: "fixture"}}
	selector := llmrouter.NewWithProviders(cfg.LLM, map[string]hexagon.Provider{"capture": provider})
	eng := engine.NewReActEngine(cfg, selector, store, skill.NewRegistry())
	eng.SetAgentRouter(router)
	eng.SetAgentSystemPromptPolicy(policy)
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Stop(ctx) })
	now := time.Now()
	if err := store.CreateSession(ctx, &storage.Session{ID: "quote-history", UserID: "parent-1", Platform: "dingtalk", InstanceID: "bot-1", ChatID: "family-group", Title: "旧卷 P-2638-01", Status: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMessage(ctx, &storage.MessageRecord{ID: "old-result", SessionID: "quote-history", Role: "assistant", Content: "这是旧卷 P-2638-01。", ContentType: "text", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	message := func(id, query string) *adapter.Message {
		return &adapter.Message{ID: id, Platform: adapter.PlatformDingtalk, InstanceID: "Family Tutor", ChatID: "family-group", UserID: "parent-1", SessionID: "quote-history", Content: query, ReplyTo: "native-result", Metadata: map[string]string{"user_locale": "zh-CN"}}
	}
	for _, tc := range []struct {
		name, query, quoted, locale, want string
		ambiguous                         bool
	}{
		{"missing", "这条批改对应哪次作业？", "", "zh-CN", "暂时无法将这条引用关联", false},
		{"identity", "这条批改对应哪次作业？", "quote-task", "zh-CN", "五升六数学《暑假作业》每日一练 Day5", false},
		{"summary", "这份作业批改怎么样？", "quote-task", "zh-CN", "1 正确", false},
		{"conflict", "HW-another 是哪份作业？", "quote-task", "zh-CN", "不同的作业编号", false},
		{"ambiguous", "这是哪份作业？", "", "zh-CN", "不同的作业编号", true},
		{"english", "Which homework is this?", "", "en", "I couldn't link this reference", false},
		{"uyghur", "HW-missing", "", "ug", "بۇ نەقىلنى", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := message(tc.name, tc.query)
			msg.Metadata["user_locale"] = tc.locale
			msg.Metadata["quoted_homework_id"] = tc.quoted
			if tc.ambiguous {
				msg.Metadata["quoted_homework_ambiguous"] = "true"
			}
			reply, err := policy.ProcessDingtalkFollowup(ctx, msg, eng.Process)
			if err != nil || reply == nil || !strings.Contains(reply.Content, tc.want) || strings.Contains(reply.Content, "P-2638-01") {
				t.Fatalf("reply=%+v err=%v", reply, err)
			}
			if provider.calls != 0 {
				t.Fatalf("deterministic query called provider %d times", provider.calls)
			}
		})
	}
	msg := message("question", "第三题再讲一下")
	msg.Metadata["quoted_homework_id"] = "quote-task"
	if reply, err := policy.ProcessDingtalkFollowup(ctx, msg, eng.Process); err != nil || reply == nil {
		t.Fatalf("question explanation: %+v %v", reply, err)
	}
	if provider.calls != 1 {
		t.Fatalf("question explanation provider calls=%d", provider.calls)
	}
	var sent strings.Builder
	for _, m := range provider.request.Messages {
		sent.WriteString(m.Content)
	}
	if !strings.Contains(sent.String(), "2+2=?") || !strings.Contains(sent.String(), "sha256:quote-result") || !strings.Contains(sent.String(), "Answer the parent's current question directly") {
		t.Fatalf("original question/current result missing: %s", sent.String())
	}
	msg = message("ordinary", "Explain why the sky is blue")
	msg.ReplyTo = ""
	if _, err := policy.ProcessDingtalkFollowup(ctx, msg, eng.Process); err != nil {
		t.Fatal(err)
	}
	if provider.calls != 2 {
		t.Fatalf("ordinary chat intercepted: provider calls=%d", provider.calls)
	}
	msg = message("new-question", "这题怎么做：1+1=？")
	msg.ReplyTo, msg.ChatID, msg.SessionID = "", "new-family", ""
	if _, err := policy.ProcessDingtalkFollowup(ctx, msg, eng.Process); err != nil {
		t.Fatal(err)
	}
	if provider.calls != 3 {
		t.Fatalf("new question without an old reference intercepted: provider calls=%d", provider.calls)
	}
	for _, m := range provider.request.Messages {
		if strings.Contains(m.Content, "Homework follow-up context") {
			t.Fatal("new question received an unrelated stored assessment")
		}
	}
	for i, query := range []string{
		"这题可以用课本中的方法讲解吗？",
		"两台机器加工同一批零件，单独加工分别需要10小时和15小时。第一台先加工2小时，之后一起加工，还需多久？这题可以用课本中的方法讲解吗？",
	} {
		msg = message(fmt.Sprintf("text-focus-%d", i), query)
		msg.ReplyTo = ""
		before := provider.calls
		if reply, err := policy.ProcessDingtalkFollowup(ctx, msg, eng.Process); err != nil || reply == nil || provider.calls != before+1 {
			t.Fatalf("current text did not reach the shared conversation engine: calls=%d before=%d err=%v", provider.calls, before, err)
		}
		var persisted int
		if err := store.DB().QueryRow(`SELECT count(*) FROM messages WHERE session_id='quote-history' AND role='user' AND content=?`, query).Scan(&persisted); err != nil || persisted != 1 {
			t.Fatalf("current text was not persisted by the real entry: count=%d err=%v", persisted, err)
		}
	}
	var assessments, invocations, followups int
	if err := store.DB().QueryRow(`SELECT (SELECT count(*) FROM k12_grading_assessment_items),(SELECT count(*) FROM k12_grading_item_invocations),(SELECT count(*) FROM k12_tutor_context_refs WHERE kind='followup')`).Scan(&assessments, &invocations, &followups); err != nil || assessments != 1 || invocations != 2 || followups != 1 {
		t.Fatalf("explanation created assessment or duplicate association: %d/%d/%d %v", assessments, invocations, followups, err)
	}
}
