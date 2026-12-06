package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hexagon-codes/hexagon/rag/splitter"
	"github.com/hexagon-codes/hexclaw/engine"
	"github.com/hexagon-codes/hexclaw/internal/testutil/sqlitefixture"
	"github.com/hexagon-codes/hexclaw/knowledge"
	"github.com/hexagon-codes/hexclaw/scenario"
	"github.com/hexagon-codes/hexclaw/scenarios/k12"
	"github.com/hexagon-codes/hexclaw/scenarios/k12/engineadapter"
	k12storage "github.com/hexagon-codes/hexclaw/scenarios/k12/storage"
	"github.com/hexagon-codes/hexclaw/scenarios/k12/usecase"
	"github.com/hexagon-codes/hexclaw/skill"
	"github.com/hexagon-codes/hexclaw/storage/migrate"
)

type materialTestResolver struct{}

func (materialTestResolver) Resolve(context.Context, string, string, knowledge.EmbeddingSelection) (knowledge.EmbeddingProfileSnapshot, error) {
	return knowledge.EmbeddingProfileSnapshot{}, knowledge.ErrProfileUnavailable
}
func (materialTestResolver) Catalog(context.Context, string, string) (knowledge.EmbeddingProfileCatalog, error) {
	return knowledge.EmbeddingProfileCatalog{}, nil
}

func materialImportFixture(t *testing.T, body string, configure ...func(*sql.DB, *knowledge.CreateDocumentInput)) (*sql.DB, *k12storage.Store, *usecase.MaterialPreparationWorker, string) {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "material.db")
	db, err := sqlitefixture.Open(path, path+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	if err = migrate.Run(ctx, db, migrate.All); err != nil {
		t.Fatal(err)
	}
	reg := scenario.NewRegistry()
	if err = reg.Assemble(k12.Pack(k12.NewCurriculumStub())); err != nil {
		t.Fatal(err)
	}
	records := k12storage.NewStore(db, reg.Records)
	repo := knowledge.NewSQLiteSemanticIndexRepository(db)
	if _, err = repo.BindLegacyDefaultCorpus(ctx, "desktop-user", "default"); err != nil {
		t.Fatal(err)
	}
	repo.SetDocumentIngestLifecycleObserver(engineadapter.NewTextbookManifestLifecycleAdapter(records))
	service := knowledge.NewSemanticIndexService(repo, materialTestResolver{})
	if err = service.ConfigureDocumentIngest(filepath.Join(t.TempDir(), "objects")); err != nil {
		t.Fatal(err)
	}
	input := knowledge.CreateDocumentInput{IdempotencyKey: "material-fixture", Filename: "exercises.md", MediaType: "text/markdown", SizeBytes: int64(len(body)), Body: strings.NewReader(body), Grade: "六年级上", Subject: "数学"}
	for _, config := range configure {
		config(db, &input)
	}
	accepted, err := service.CreateDocument(ctx, "desktop-user", "default", input)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	job, claimed, err := repo.ClaimNextJobForCorpus(ctx, "desktop-user", "default", "test", now, time.Minute)
	if err != nil || !claimed {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	source, err := repo.GetIngestDocument(ctx, "desktop-user", accepted.DocumentID)
	if err != nil {
		t.Fatal(err)
	}
	kb := knowledge.NewSQLiteStore(db)
	manager := knowledge.NewManager(kb, kb, nil, knowledge.WithSplitter(splitter.NewMarkdownSplitter()))
	prepared, err := NewKnowledgeDocumentIngestProcessor(manager, WithKnowledgeSourceAttachments(service)).Prepare(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.ReleaseAttachments != nil {
		defer prepared.ReleaseAttachments()
	}
	if err = repo.CompleteIngestDocument(ctx, job.Lease(), now, prepared); err != nil {
		t.Fatal(err)
	}
	solver := engineadapter.NewSolveAdapter(engine.NewSolveSkill(func(context.Context, engine.SubAgentSpec) (engine.SubAgentResult, error) {
		t.Fatal("material arithmetic must not call model")
		return engine.SubAgentResult{}, nil
	}, nil))
	return db, records, &usecase.MaterialPreparationWorker{Records: records, Solver: solver}, accepted.DocumentID
}

func TestMaterialPreparationMarkdownPublishesVerifiedAnswersWithoutLearning(t *testing.T) {
	db, records, worker, doc := materialImportFixture(t, "# 算式练习\n1. 4.5×2=999\n2. 12÷3=\n")
	ctx := t.Context()
	for i := 0; i < 2; i++ {
		did, err := worker.RunOnce(ctx)
		if err != nil || !did {
			t.Fatalf("run %d: %v %v", i, did, err)
		}
	}
	summary, err := records.GetMaterialPreparationSummary(ctx, "desktop-user", doc)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Counts["ready"] != 2 || !summary.ExtractionComplete {
		t.Fatalf("summary: %+v", summary)
	}
	for _, item := range summary.Items {
		if item.ReferenceAnswer == "999" && strings.Contains(item.Answer, "999") {
			t.Fatalf("reference answer was trusted: %+v", item)
		}
	}
	asset, err := records.FindExactProblemAsset(ctx, "desktop-user", k12.ProblemAssetFacts{Subject: "数学", Stem: "4.5×2=", AnswerContext: map[string]string{"grade_term": "六年级上"}})
	if err != nil || !strings.Contains(asset.Answer, "9") {
		t.Fatalf("independent answer: %+v %v", asset, err)
	}
	restarted := &usecase.MaterialPreparationWorker{Records: k12storage.NewStore(db, nil), Solver: worker.Solver}
	if did, err := restarted.RunOnce(ctx); err != nil || did {
		t.Fatalf("replayed work: %v %v", did, err)
	}
	for _, table := range []string{"k12_grading_jobs", "k12_grading_item_invocations", "k12_grading_assessment_items", "k12_mistakes"} {
		var n int
		if err = db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("unexpected student side effect %s: %d %v", table, n, err)
		}
	}
	var receipts int
	if err = db.QueryRow(`SELECT COUNT(*) FROM k12_material_invocations WHERE execution_kind='local_deterministic' AND status='succeeded'`).Scan(&receipts); err != nil || receipts != 2 {
		t.Fatalf("receipts %d %v", receipts, err)
	}
}

func TestMaterialPreparationIgnoresPageDecorationsAndKeepsRealQuestions(t *testing.T) {
	for _, tc := range []struct {
		name, subject, body string
		want                []string
	}{
		{"art-page-decorations", "美术", "---\n**5**\n---\n**8**\n**36**\n", nil},
		{"science-page-decorations", "科学", "---\n7\n* * *\n___\n", nil},
		{"numbered-question-boundaries", "数学", "1. 12÷3=\n---\n**5**\n2. 7×8=\n", []string{"12÷3=", "7×8="}},
		{"negative-and-fraction", "数学", "-3+2=\n1/2×4=\n", []string{"-3+2=", "1/2×4="}},
		{"formatted-expression", "数学", "**5×2=**\n", []string{"5×2="}},
		{"numbered-missing-operand", "数学", "1. 5×?=10\n", []string{"5×?="}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, records, _, doc := materialImportFixture(t, tc.body, func(_ *sql.DB, input *knowledge.CreateDocumentInput) {
				input.Subject = tc.subject
			})
			summary, err := records.GetMaterialPreparationSummary(t.Context(), "desktop-user", doc)
			if err != nil {
				t.Fatal(err)
			}
			if len(summary.Items) != len(tc.want) {
				t.Fatalf("candidate count=%d want=%d: %+v", len(summary.Items), len(tc.want), summary.Items)
			}
			for i, want := range tc.want {
				if summary.Items[i].Stem != want {
					t.Fatalf("candidate %d stem=%q want=%q", i, summary.Items[i].Stem, want)
				}
			}
		})
	}
}

func TestMaterialPreparationUnknownAndSourceChangesDoNotResend(t *testing.T) {
	db, records, worker, doc := materialImportFixture(t, "1. 4.5×2=\n")
	p, err := records.NextMaterialPreparation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = records.ClaimMaterialPreparation(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if err = records.RecoverMaterialPreparations(t.Context()); err != nil {
		t.Fatal(err)
	}
	if did, err := worker.RunOnce(t.Context()); err != nil || did {
		t.Fatalf("unknown replay: %v %v", did, err)
	}
	summary, err := records.GetMaterialPreparationSummary(t.Context(), "desktop-user", doc)
	if err != nil || summary.Counts["outcome_unknown"] != 1 {
		t.Fatalf("unknown: %+v %v", summary, err)
	}
	if _, err = db.Exec(`UPDATE kb_semantic_document_bindings SET lifecycle_state='tombstoned',deleted_at=1 WHERE document_id=?`, doc); err != nil {
		t.Fatal(err)
	}
	if _, err = records.PublishPreparedMaterialAsset(t.Context(), p.TaskID); !errors.Is(err, k12storage.ErrMaterialPreparationFenced) {
		t.Fatalf("deleted source publication: %v", err)
	}
}

func TestMaterialPreparationArticleAndMissingFigureRemainIndependent(t *testing.T) {
	db, records, worker, doc := materialImportFixture(t, "# 练习\n这是第1篇文章，为什么天空很蓝？\n1. 如图求面积\n2. 4.5×2=\n")
	did, err := worker.RunOnce(t.Context())
	if err != nil || !did {
		t.Fatalf("run: %v %v", did, err)
	}
	summary, err := records.GetMaterialPreparationSummary(t.Context(), "desktop-user", doc)
	if err != nil {
		t.Fatal(err)
	}
	if summary.ExtractionComplete || summary.Counts["ready"] != 1 || len(summary.Items) != 1 || summary.State != "needs_review" {
		t.Fatalf("partial readiness: %+v", summary)
	}
	var textState string
	if err = db.QueryRow(`SELECT text_state FROM kb_semantic_document_bindings WHERE document_id=?`, doc).Scan(&textState); err != nil || textState != "ready" {
		t.Fatalf("knowledge blocked: %s %v", textState, err)
	}
}

func TestMaterialPreparationForegroundDefersUnsentWork(t *testing.T) {
	db, records, worker, _ := materialImportFixture(t, "1. 4.5×2=\n")
	if _, err := db.Exec(`INSERT INTO agents(name) VALUES('foreground')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO k12_grading_jobs(record_id,agent_name,status,dedupe_key,created_at,updated_at) VALUES('active-job','foreground','recognizing','active-job',1,1)`); err != nil {
		t.Fatal(err)
	}
	if did, err := worker.RunOnce(t.Context()); err != nil || did {
		t.Fatalf("foreground yielded: %v %v", did, err)
	}
	p, err := records.NextMaterialPreparation(t.Context())
	if err != nil || p.State != "queued" {
		t.Fatalf("unsent preserved: %+v %v", p, err)
	}
	if _, err = db.Exec(`UPDATE k12_grading_jobs SET status='completed' WHERE record_id='active-job'`); err != nil {
		t.Fatal(err)
	}
	if did, err := worker.RunOnce(t.Context()); err != nil || !did {
		t.Fatalf("foreground finished: %v %v", did, err)
	}
}

// materialControlledSolver 只替代模型及执行器边界，实际任务、冻结策略和调用回执使用 SQLite。
type materialControlledSolver struct {
	t             *testing.T
	calls         int
	verifyError   error
	invalidProof  bool
	missingDigest bool
	afterGenerate func()
	beforeCall    func(context.Context, k12.GradingItemOperation) error
}

func (s *materialControlledSolver) Solve(ctx context.Context, problem, grade, constraint string) (usecase.SolveResult, error) {
	const answer = "先计算单价，再乘数量。答案：42元"
	_, err := usecase.ExecuteGradingPhysicalCall(ctx, usecase.GradingPhysicalCallSpec{Operation: k12.GradingItemOperationSolveGenerate, RequestDigest: "material-generation"}, func(callCtx context.Context) (string, error) {
		s.calls++
		if s.beforeCall != nil {
			if err := s.beforeCall(callCtx, k12.GradingItemOperationSolveGenerate); err != nil {
				return "", err
			}
		}
		snapshot, ok := k12.GradingModelSnapshotFromContext(callCtx)
		if !ok || snapshot.Provider != "controlled" || snapshot.Model != "text-model" || grade != "六年级上" {
			s.t.Fatalf("unfrozen source scope: %+v %s", snapshot, grade)
		}
		if strings.Contains(problem, "999") {
			s.t.Fatal("reference answer leaked into independent generation")
		}
		if s.afterGenerate != nil {
			s.afterGenerate()
		}
		raw, _ := json.Marshal(map[string]any{"Output": answer})
		return string(raw), nil
	})
	if err != nil {
		return usecase.SolveResult{}, err
	}
	_, err = usecase.ExecuteGradingPhysicalCall(ctx, usecase.GradingPhysicalCallSpec{Operation: k12.GradingItemOperationSolveVerify, RequestDigest: "material-verification"}, func(callCtx context.Context) (string, error) {
		s.calls++
		identity := skill.CurrentInvocation(callCtx)
		if identity.AuthenticatedUserID != "desktop-user" || identity.RequestID == "" || identity.ToolCallID == "" {
			s.t.Fatalf("资料独立验算必须保留认证归属和物理调用身份: %+v", identity)
		}
		if s.beforeCall != nil {
			if err := s.beforeCall(callCtx, k12.GradingItemOperationSolveVerify); err != nil {
				return "", err
			}
		}
		if s.verifyError != nil {
			return "", s.verifyError
		}
		return `{"Output":"VERDICT: AGREE\nCOMPUTED: 42","execution_receipt":{"run_id":"material-code-run","input_digest":"independent-verification-task","status":"success","exit_code":0,"stdout":"42","stdout_bytes":2}}`, nil
	})
	if err != nil {
		if s.verifyError != nil {
			// 模拟同一求解过程切换提示摘要；旧请求未知时不得发送任何下一步。
			_, retryErr := usecase.ExecuteGradingPhysicalCall(ctx, usecase.GradingPhysicalCallSpec{Operation: k12.GradingItemOperationSolveVerify, RequestDigest: "different-verification-prompt"}, func(context.Context) (string, error) { s.calls++; return "unexpected retry", nil })
			if !errors.Is(retryErr, k12storage.ErrMaterialPreparationUnknown) {
				s.t.Fatalf("unknown digest bypass: %v", retryErr)
			}
		}
		return usecase.SolveResult{}, err
	}
	digest := sha256.Sum256([]byte(answer))
	digestText := hex.EncodeToString(digest[:])
	if s.missingDigest {
		digestText = ""
	}
	runID := "material-code-run"
	if s.invalidProof {
		runID = "unrelated-execution"
	}
	return usecase.SolveResult{Solution: answer, Evidence: usecase.SolveEvidence{Verdict: usecase.VerdictAgree, EvidenceType: usecase.EvidenceNumericExec, SolverOutputDigest: digestText, VerificationInputDigest: "independent-verification-task", VerificationRunID: runID}}, nil
}
func materialModelRoute(context.Context, k12.GradingModelSnapshot) (k12.GradingModelSnapshot, error) {
	return k12.GradingModelSnapshot{Provider: "controlled", Model: "text-model", TimeoutMS: 30000}, nil
}
func TestMaterialPreparationModelVerifiesProvidedAndMissingAnswers(t *testing.T) {
	for _, reference := range []string{"", " 答案：999元"} {
		t.Run(reference, func(t *testing.T) {
			db, records, worker, doc := materialImportFixture(t, "# 应用题\n1. 商店3本书售价18元，7本同样的书一共多少元？"+reference+"\n")
			boundary := &materialControlledSolver{t: t}
			worker.Solver = boundary
			worker.ResolveModel = materialModelRoute
			if did, err := worker.RunOnce(t.Context()); err != nil || !did {
				t.Fatalf("prepare: %v %v", did, err)
			}
			summary, err := records.GetMaterialPreparationSummary(t.Context(), "desktop-user", doc)
			if err != nil || summary.State != "ready" || len(summary.Items) != 1 || !strings.Contains(summary.Items[0].Answer, "42元") {
				t.Fatalf("published: %+v %v", summary, err)
			}
			if boundary.calls != 2 {
				t.Fatalf("physical calls: %d", boundary.calls)
			}
			if did, err := worker.RunOnce(t.Context()); err != nil || did || boundary.calls != 2 {
				t.Fatalf("duplicate preparation: %v %v %d", did, err, boundary.calls)
			}
			var receipts, student int
			if err = db.QueryRow(`SELECT COUNT(*) FROM k12_material_invocations WHERE status='succeeded' AND execution_kind='provider'`).Scan(&receipts); err != nil || receipts != 2 {
				t.Fatalf("receipts: %d %v", receipts, err)
			}
			if err = db.QueryRow(`SELECT COUNT(*) FROM k12_grading_jobs`).Scan(&student); err != nil || student != 0 {
				t.Fatalf("student jobs: %d %v", student, err)
			}
		})
	}
}
func TestMaterialPreparationModelUnknownAndInvalidProofDoNotPublish(t *testing.T) {
	for _, mode := range []string{"timeout", "invalid-proof", "missing-model-proof"} {
		t.Run(mode, func(t *testing.T) {
			db, records, worker, doc := materialImportFixture(t, "1. 商店3本书售价18元，7本同样的书一共多少元？\n")
			boundary := &materialControlledSolver{t: t}
			if mode == "timeout" {
				boundary.verifyError = context.DeadlineExceeded
			} else if mode == "missing-model-proof" {
				boundary.missingDigest = true
			} else {
				boundary.invalidProof = true
			}
			worker.Solver = boundary
			worker.ResolveModel = materialModelRoute
			_, _ = worker.RunOnce(t.Context())
			summary, err := records.GetMaterialPreparationSummary(t.Context(), "desktop-user", doc)
			if err != nil {
				t.Fatal(err)
			}
			want := "needs_review"
			if mode == "timeout" {
				want = "outcome_unknown"
			}
			if summary.State != want {
				t.Fatalf("expected %s, got %+v", want, summary)
			}
			if err = records.RecoverMaterialPreparations(t.Context()); err != nil {
				t.Fatal(err)
			}
			if did, err := worker.RunOnce(t.Context()); err != nil || did || boundary.calls != 2 {
				t.Fatalf("unexpected resend: %v %v calls=%d", did, err, boundary.calls)
			}
			var localReceipts int
			if err = db.QueryRow(`SELECT COUNT(*) FROM k12_material_invocations WHERE execution_kind='local_deterministic'`).Scan(&localReceipts); err != nil || localReceipts != 0 {
				t.Fatalf("model mislabeled as local: %d %v", localReceipts, err)
			}
			var assets int
			if err = db.QueryRow(`SELECT COUNT(*) FROM k12_problem_assets`).Scan(&assets); err != nil || assets != 0 {
				t.Fatalf("unverified asset: %d %v", assets, err)
			}
		})
	}
}
func TestMaterialPreparationFreezesOnlyExplicitSourceChildScope(t *testing.T) {
	_, records, worker, _ := materialImportFixture(t, "1. 4.5×2=\n", func(db *sql.DB, input *knowledge.CreateDocumentInput) {
		input.Grade = ""
		input.AgentID = "source-child"
		input.LearnerID = "source-child"
		if _, err := db.Exec(`INSERT INTO agents(name,metadata) VALUES('source-child','{"k12.grade_term":"六年级上"}')`); err != nil {
			t.Fatal(err)
		}
	})
	p, err := records.NextMaterialPreparation(t.Context())
	if err != nil || p.Candidate.Facts.AnswerContext["grade_term"] != "六年级上" {
		t.Fatalf("source scope: %+v %v", p, err)
	}
	if _, err = worker.RunOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err = records.FindExactProblemAsset(t.Context(), "desktop-user", k12.ProblemAssetFacts{Subject: "数学", Stem: "4.5×2=", AnswerContext: map[string]string{"grade_term": "六年级上"}}); err != nil {
		t.Fatal(err)
	}
}

func TestMaterialPreparationTitleScopeAndUnknownScopeRemainDistinct(t *testing.T) {
	for _, name := range []string{"数学六年级上册.md", "练习.md"} {
		t.Run(name, func(t *testing.T) {
			_, records, _, _ := materialImportFixture(t, "1. 4.5×2=\n", func(_ *sql.DB, input *knowledge.CreateDocumentInput) { input.Grade = ""; input.Filename = name })
			p, err := records.NextMaterialPreparation(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			want := ""
			if name == "数学六年级上册.md" {
				want = "六年级上"
			}
			if p.Candidate.Facts.AnswerContext["grade_term"] != want {
				t.Fatalf("scope: %+v", p.Candidate.Facts)
			}
		})
	}
}
func TestMaterialPreparationModelDefersOnlyUnsentVerification(t *testing.T) {
	db, records, worker, doc := materialImportFixture(t, "1. 商店3本书售价18元，7本同样的书一共多少元？\n")
	boundary := &materialControlledSolver{t: t, afterGenerate: func() {
		if _, err := db.Exec(`INSERT INTO agents(name) VALUES('foreground')`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO k12_grading_jobs(record_id,agent_name,status,dedupe_key,created_at,updated_at) VALUES('foreground-job','foreground','recognizing','foreground-job',1,1)`); err != nil {
			t.Fatal(err)
		}
	}}
	worker.Solver = boundary
	worker.ResolveModel = materialModelRoute
	if _, err := worker.RunOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if boundary.calls != 1 {
		t.Fatalf("verification should remain unsent: %d", boundary.calls)
	}
	if _, err := db.Exec(`UPDATE k12_grading_jobs SET status='completed'`); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.RunOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	summary, err := records.GetMaterialPreparationSummary(t.Context(), "desktop-user", doc)
	if err != nil || summary.State != "ready" || boundary.calls != 2 {
		t.Fatalf("reuse generation: %+v %v calls=%d", summary, err, boundary.calls)
	}
}
func TestMaterialPreparationSourceRevisionFencesInFlightModel(t *testing.T) {
	db, records, worker, _ := materialImportFixture(t, "1. 商店3本书售价18元，7本同样的书一共多少元？\n")
	boundary := &materialControlledSolver{t: t, afterGenerate: func() {
		if _, err := db.Exec(`UPDATE kb_semantic_document_bindings SET lifecycle_state='tombstoned',deleted_at=1`); err != nil {
			t.Fatal(err)
		}
	}}
	worker.Solver = boundary
	worker.ResolveModel = materialModelRoute
	if _, err := worker.RunOnce(t.Context()); !errors.Is(err, k12storage.ErrMaterialPreparationFenced) {
		t.Fatalf("source fence: %v", err)
	}
	var assets int
	var state string
	if err := db.QueryRow(`SELECT COUNT(*) FROM k12_problem_assets`).Scan(&assets); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT state FROM k12_material_preparations`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if assets != 0 || state != "stopped" || boundary.calls != 1 {
		t.Fatalf("stale source: assets=%d state=%s calls=%d", assets, state, boundary.calls)
	}
	_ = records
}

func TestMaterialPreparationUnavailableAndConflictingAssetsStopRetrying(t *testing.T) {
	for _, mode := range []string{"archived", "conflicting"} {
		t.Run(mode, func(t *testing.T) {
			_, records, worker, doc := materialImportFixture(t, "1. 4.5×2=\n2. 4.5×2=\n")
			if _, err := worker.RunOnce(t.Context()); err != nil {
				t.Fatal(err)
			}
			asset, err := records.FindExactProblemAsset(t.Context(), "desktop-user", k12.ProblemAssetFacts{Subject: "数学", Stem: "4.5×2=", AnswerContext: map[string]string{"grade_term": "六年级上"}})
			if err != nil {
				t.Fatal(err)
			}
			if mode == "archived" {
				err = records.ArchiveProblemAsset(t.Context(), "desktop-user", asset.AssetID, asset.Revision)
			} else {
				// 已完成独立求解后才出现发布竞争，不能由求解前复用绕开冲突提交边界。
				var pending k12storage.MaterialPreparation
				pending, err = records.NextMaterialPreparation(t.Context())
				if err == nil {
					err = records.ClaimMaterialPreparation(t.Context(), pending)
				}
				if err == nil {
					var result usecase.SolveResult
					result, err = (materialAnswerFormatSolver{base: worker.Solver}).Solve(t.Context(), pending.Candidate.Facts.Stem, "六年级上", "")
					if err == nil {
						raw, marshalErr := json.Marshal(usecase.SolveHomeworkResult{Solution: result.Solution, Evidence: result.Evidence})
						err = marshalErr
						if err == nil {
							err = records.SaveMaterialLocalVerification(t.Context(), pending, string(raw))
						}
					}
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if did, err := worker.RunOnce(t.Context()); err != nil || !did {
				t.Fatalf("resolve publication: %v %v", did, err)
			}
			if did, err := worker.RunOnce(t.Context()); err != nil || did {
				t.Fatalf("publication retried: %v %v", did, err)
			}
			summary, err := records.GetMaterialPreparationSummary(t.Context(), "desktop-user", doc)
			if err != nil || summary.Counts["preparing"] != 0 || summary.Counts["needs_review"] < 1 {
				t.Fatalf("unresolved shown running: %+v %v", summary, err)
			}
		})
	}
}

// 第二来源的真实确定性结果使用不同完整讲法，验证发布冲突不会改写既有不可变版本。
type materialAnswerFormatSolver struct{ base usecase.Solver }

func (s materialAnswerFormatSolver) Solve(ctx context.Context, problem, grade, constraint string) (usecase.SolveResult, error) {
	r, err := s.base.Solve(ctx, problem, grade, constraint)
	r.Solution = "独立计算结果：" + r.Solution
	return r, err
}
