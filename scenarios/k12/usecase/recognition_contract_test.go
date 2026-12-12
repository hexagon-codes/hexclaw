package usecase

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/hexagon-codes/hexclaw/scenarios/k12"
)

func float64Ptr(v float64) *float64 { return &v }

func TestSharedRemainderKeepsQuotientAndRemainderSeparate(t *testing.T) {
	const shared = "一台商品360元，每满300元减100元。"
	const local = "因为360÷300＝1……60（元），所以算式“360－100”求的是什么？"
	const reread = `因为\(360\div300=1\ldots\ldots60\)（元），所以算式“\(360-100\)”求的是什么？`
	q := RecognizedQuestion{Subject: "数学", SourceNumberPath: []string{"7", "1"}, AnswerState: AnswerStateBlank, ImageSourceContext: &k12.RecognitionImageSourceContextV1{Version: k12.RecognitionImageScopeVersionV1, SourceComparisonPolicy: k12.RecognitionImageSourceComparisonPolicyV3, ScopeDigest: "frozen", TargetIDs: []string{"first"}, Materials: []k12.RecognitionImageScopeDependencyV1{{ForOrders: []int{1, 2}, Text: shared}}}}
	for _, v := range []string{reread, strings.Replace(reread, `\ldots\ldots`, "", 1), strings.Replace(reread, "60\\)", "6\\)", 1), strings.Replace(reread, "=1", "=2", 1)} {
		q.RawTranscription, q.EvidenceTranscriptions = v, []string{shared + "\n" + local, v}
		if got := questionEvidenceTranscriptionsConflictForInitialReadMode(q, k12.RecognitionLayoutManifestWithContentV1); got == (v == reread) {
			t.Errorf("unexpected conflict=%v for %q", got, v)
		}
	}
}

func TestGeometrySourceCaptionPreservesQuantityAndUnit(t *testing.T) {
	const goal = "如右图，一个运动场两端是半圆形，中间是长方形。这个运动场的周长是多少米？面积是多少平方米？"
	q := RecognizedQuestion{Subject: "数学", SourceNumberPath: []string{"10"}, DisplayLabel: "⑩", RawTranscription: goal + "\n100 m\n32 m\nO", EvidenceTranscriptions: []string{goal + "\n图中标注：100 m，32 m，O。", goal + "\n100 m，O，32 m"}}
	scope := &k12.RecognitionImageSourceContextV1{Version: k12.RecognitionImageScopeVersionV1, Action: "solve", SourceComparisonPolicy: k12.RecognitionImageSourceComparisonPolicyV3}
	q.ImageSourceContext, q.AnswerState = scope, AnswerStateBlank
	if questionEvidenceTranscriptionsConflict(q) {
		t.Fatal("point O changed the order of the two measurements")
	}
	q.EvidenceTranscriptions[0] = goal + "\n32 m，O，100 m"
	if !questionEvidenceTranscriptionsConflict(q) {
		t.Fatal("reversed dimensions lost their identity")
	}
	for _, tc := range []struct{ number, label, first, second string }{
		{"10", "⑩", "⑩ 如右图，一个运动场两端是半圆形，中间是长方形。这个运动场的周长是多少米？面积是多少平方米？（图中：100 m，32 m，O）", "如右图，一个运动场两端是半圆形，中间是长方形。这个运动场的周长是多少米？面积是多少平方米？（图中标注：100 m，32 m，O）"},
		{"4", "4.", "求右图中涂色部分的面积。\n3 dm", "求右图中涂色部分的面积。\n图中标注：\\(3\\,\\mathrm{dm}\\)。"},
	} {
		q := RecognizedQuestion{Subject: "数学", AnswerState: AnswerStateBlank, SourceNumberPath: []string{tc.number}, DisplayLabel: tc.label, RawTranscription: tc.first}
		q.ImageSourceContext = scope
		for _, text := range []string{tc.second, strings.Replace(tc.second, "3", "6", 1), strings.Replace(tc.second, "m", "mm", 1), "⑨ " + tc.second} {
			other := q
			other.RawTranscription = text
			match, _ := RecognitionSourceReadingsMatchForInitialReadMode(q, other, k12.RecognitionLayoutManifestWithContentV1)
			if match != (text == tc.second) {
				t.Errorf("caption comparison %q match=%v", text, match)
			}
		}
	}
}

func TestSharedDiagramLabelEvidence(t *testing.T) {
	const firstText = `将这两个圆按如图①所示放置,涂色部分的面积是(    )cm\(^2\)。`
	const lead = "1. 如下图，有大小两个圆。\n"
	const review = lead + `（图中两个圆分别标注：左圆 \(r=3\text{ cm}\)，右圆 \(d=4\text{ cm}\)）
(1) 将这两个圆按如图①所示放置，涂色部分的面积是(        )\(\text{cm}^2\)。`
	target := k12.RecognitionLayoutTargetV2{TargetID: "t", ManifestOrder: 1, SourceNumberPath: []string{"1", "(1)"}}
	plan := k12.RecognitionLayoutPlanV2{AuthorizedPlanDigest: "plan", ScopeInput: &k12.RecognitionImageScopeInputV1{SharedReviewPolicy: k12.RecognitionSharedReviewWholeGroup}, Scope: &k12.RecognitionImageScopeV1{Dependencies: []k12.RecognitionImageScopeDependencyV1{{ForOrders: []int{1, 2}, Text: "1. 如下图,有大小两个圆。 左侧圆标注 r=3 cm，右侧圆标注 d=4 cm，箭头指向图①和图②。"}}}}
	first := RecognizedQuestion{Subject: "数学", AnswerState: AnswerStateBlank, RawTranscription: firstText, SourceNumberPath: target.SourceNumberPath, DisplayLabel: "(1)", RecognitionConfidence: float64Ptr(.98)}
	for _, text := range []string{review, strings.Replace(review, "r=3", "r=8", 1), strings.Replace(review, "d=4", "r=4", 1), strings.Replace(review, "右圆", "左圆", 1), strings.Replace(review, "^2", "^3", 1), strings.Replace(review, "①", "②", 1)} {
		second := first
		second.RawTranscription = text
		if got := FrozenSharedBlankPairAgrees(plan, target, first, second); got != (text == review) {
			t.Errorf("agreement=%v want=%v text=%s", got, text == review, text)
		}
	}
}

func TestSharedBlankPairUsesOnlyCurrentDiagramQuestion(t *testing.T) {
	const leaf = "将这两个圆按如图①所示放置,涂色部分的面积是( )cm²。"
	const review = "如下图,有大小两个圆。\n(1) " + `将这两个圆按如图①所示放置,涂色部分的面积是(    )\(\text{cm}^2\)。`
	target := k12.RecognitionLayoutTargetV2{TargetID: "a", ManifestOrder: 1, SourceNumberPath: []string{"1", "(1)"}}
	plan := k12.RecognitionLayoutPlanV2{AuthorizedPlanDigest: "plan", ScopeInput: &k12.RecognitionImageScopeInputV1{SharedReviewPolicy: k12.RecognitionSharedReviewWholeGroup}, Scope: &k12.RecognitionImageScopeV1{Dependencies: []k12.RecognitionImageScopeDependencyV1{{ForOrders: []int{1, 2}, Text: "1. 如下图,有大小两个圆。 [r=3 cm; d=4 cm; ① ②]"}}}}
	first := RecognizedQuestion{Subject: "数学", AnswerState: AnswerStateBlank, RawTranscription: leaf, SourceNumberPath: target.SourceNumberPath, DisplayLabel: "(1)", RecognitionConfidence: float64Ptr(.98)}
	for _, text := range []string{review, strings.Replace(review, "①", "②", 1), strings.Replace(review, "cm", "dm", 1), strings.Replace(review, "(1)", "(2)", 1), strings.Replace(review, "两个", "三个", 1), review + " (2) " + leaf} {
		second := first
		second.RawTranscription = text
		if got := FrozenSharedBlankPairAgrees(plan, target, first, second); got != (text == review) {
			t.Errorf("agreement=%v for %s", got, text)
		}
		second.OCRSignals = []string{"clipped"}
		if FrozenSharedBlankPairAgrees(plan, target, first, second) {
			t.Fatal("risk ignored")
		}
	}
}

func TestGeometrySharedDimensionRowIsBoundToBothQuestions(t *testing.T) {
	const shared = "如下图，有大小两个圆。\n" + `\(r=3\,\mathrm{cm}\)　\(d=4\,\mathrm{cm}\)　→　①　②`
	const leaf = "将这两个圆按如图①所示放置，涂色部分的面积是（　　）cm²。"
	const second = `如下图，有大小两个圆。图中：\(r=3\text{ cm}\)，\(d=4\text{ cm}\)。将这两个圆按如图①所示放置，涂色部分的面积是（　）\(\text{cm}^2\)。`
	target := k12.RecognitionLayoutTargetV2{TargetID: "t1", ManifestOrder: 1, SourceNumberPath: []string{"1", "1"}}
	plan := k12.RecognitionLayoutPlanV2{AuthorizedPlanDigest: "plan", Scope: &k12.RecognitionImageScopeV1{Dependencies: []k12.RecognitionImageScopeDependencyV1{{ForOrders: []int{1, 2}, Text: "1. " + shared}}}}
	base := RecognizedQuestion{Subject: "数学", AnswerState: AnswerStateBlank, SourceNumberPath: target.SourceNumberPath, DisplayLabel: "（1）", RecognitionConfidence: float64Ptr(.99)}
	for _, text := range []string{second, strings.Replace(second, "3", "4", 1), strings.Replace(second, "cm", "dm", 1), strings.Replace(second, "①", "②", 1), strings.Replace(second, "d=", "r=", 1)} {
		reads := [3]RecognizedQuestion{base, base, base}
		reads[0].RawTranscription = shared + "\n" + leaf
		reads[1].RawTranscription = text
		reads[2].RawTranscription = leaf
		if got := FrozenSharedBlankReadingsAgree(plan, target, reads); got != (text == second) {
			t.Errorf("shared dimensions %q match=%v", text, got)
		}
	}
}

func TestCircleDiagramLegendArrowPreservesDimensionsAndTarget(t *testing.T) {
	const intro = "如下图，有大小两个圆。\n"
	const dimensions = `\(r=3\ \mathrm{cm}\)　\(d=4\ \mathrm{cm}\)　`
	const question = "将这两个圆按如图①所示放置，涂色部分的面积是（　）。"
	prior := RecognizedQuestion{Subject: "数学", SourceNumberPath: []string{"1", "1"},
		DisplayLabel: "1.（1）", AnswerState: AnswerStateBlank,
		RawTranscription: intro + dimensions + "①　②\n" + question}
	for _, tc := range []struct {
		name, reading string
		want          bool
	}{
		{"arrow", intro + dimensions + "→　①　②\n" + question, true},
		{"double arrow", intro + dimensions + "⇒　①　②\n" + question, true},
		{"changed radius", intro + strings.Replace(dimensions, "r=3", "r=5", 1) + "→　①　②\n" + question, false},
		{"changed diagram", intro + dimensions + "→　①　②\n" + strings.Replace(question, "图①", "图②", 1), false},
		{"changed marker order", intro + dimensions + "→　②　①\n" + question, false},
		{"arrow in actual relation", prior.RawTranscription + "\nA→B", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			review := prior
			review.RawTranscription = tc.reading
			q, a := RecognitionSourceReadingsMatchForInitialReadMode(prior, review, k12.RecognitionLayoutManifestWithContentV1)
			if q != tc.want || !a {
				t.Fatalf("question=%v answer=%v want question=%v", q, a, tc.want)
			}
			review.EvidenceTranscriptions = []string{tc.reading, prior.RawTranscription}
			if conflict := questionEvidenceTranscriptionsConflict(review); conflict == tc.want {
				t.Fatalf("unexpected recognition conflict=%v", conflict)
			}
		})
	}
}

func TestRecognitionMathWorkLineSourceComparisonPreservesMeaning(t *testing.T) {
	const stem = "根据总容量是已用空间的（　）。\n列式："
	for _, tc := range []struct {
		name, subject, prior, review string
		questionMatch, answerMatch   bool
		present                      bool
	}{
		{"empty printed line", "数学", stem, stem + "________________", true, true, false},
		{"different line lengths", "数学", stem + "________", stem + "________________", true, true, false},
		{"fullwidth printed line", "数学", stem + "＿　", stem, true, true, false},
		{"changed fraction", "数学", "占2/5\n列式：___", "占3/5\n列式：", false, true, false},
		{"changed unit", "数学", "已用4.8 TB\n列式：___", "已用4.8 GB\n列式：", false, true, false},
		{"changed operator", "数学", "2/5×2\n列式：___", "2/5÷2\n列式：", false, true, false},
		{"changed negation", "数学", "不是总量\n列式：___", "是总量\n列式：", false, true, false},
		{"real subscript", "数学", "x_1+x_2\n列式：___", "x1+x2\n列式：", false, true, false},
		{"nonempty expression", "数学", "列式：4.8÷(2/5)____", "列式：4.8÷(2/5)", false, true, false},
		{"shared condition remains", "数学", "已用4.8 TB\n" + stem + "___", stem, false, true, false},
		{"other subject unchanged", "语文", stem + "___", stem, false, true, false},
		{"different answer state", "数学", stem + "___", stem, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prior := RecognizedQuestion{Subject: tc.subject, Question: tc.prior, RawTranscription: tc.prior,
				SourceNumberPath: []string{"3", "3"}, DisplayLabel: "（3）", AnswerState: AnswerStateBlank}
			review := prior
			review.Question, review.RawTranscription = tc.review, tc.review
			if tc.present {
				review.AnswerState, review.StudentAnswer, review.AnswerRawTranscription = AnswerStatePresent, "1", "1"
			}
			before, _ := json.Marshal([]RecognizedQuestion{prior, review})
			question, answer := RecognitionSourceReadingsMatchForInitialReadMode(prior, review, k12.RecognitionLayoutManifestWithContentV1)
			if question != tc.questionMatch || answer != tc.answerMatch {
				t.Fatalf("question/answer match=%v/%v want=%v/%v", question, answer, tc.questionMatch, tc.answerMatch)
			}
			after, _ := json.Marshal([]RecognizedQuestion{prior, review})
			if !bytes.Equal(before, after) {
				t.Fatal("comparison changed an original observation")
			}
		})
	}
}

func TestRecognitionFrozenQuestionIdentityPreservesFractionGrouping(t *testing.T) {
	const original = "9. (7/8)/(7/12)-(1/2)"
	const changed = "9. (7/8)/(7)/(12)-(1/2)"
	prior := RecognizedQuestion{Subject: "数学", SourceNumberPath: []string{"9"}, DisplayLabel: "9.",
		Question: original, RawTranscription: original, AnswerState: AnswerStateBlank, RecognitionConfidence: float64Ptr(.99)}
	review := prior
	review.Question, review.RawTranscription = changed, changed
	review.EvidenceTranscriptions = []string{original, changed}
	before, _ := json.Marshal(review)
	match, _ := RecognitionSourceReadingsMatchForInitialReadMode(prior, review, k12.RecognitionLayoutManifestWithContentV1)
	if match || !questionEvidenceTranscriptionsConflictForInitialReadMode(review, k12.RecognitionLayoutManifestWithContentV1) {
		t.Fatal("different divisor grouping was treated as the same printed question")
	}
	after, _ := json.Marshal(review)
	if string(before) != string(after) {
		t.Fatal("comparison rewrote the mathematical source")
	}
}

func TestRecognitionFrozenQuestionIdentityFormatting(t *testing.T) {
	const initial = "x − (1/4)x = 18"
	for _, tc := range []struct {
		name, review, label string
		match               bool
	}{
		{"captured review", `12. \(x-(1/4)x=18\)`, "12.", true},
		{"captured adjudication", `\(12.\quad x-\frac{1}{4}x=18\)`, "12.", true},
		{"captured escaped layout", `\\(12.\\quad x-\\frac{1}{4}x=18\\)`, "12.", true},
		{"captured control space", `\(12.\ x-\frac{1}{4}x=18\)`, "12.", true},
		{"captured escaped control space", `\\(12.\\ x-\\frac{1}{4}x=18\\)`, "12.", true},
		{"changed denominator", `12. \(x-(1/5)x=18\)`, "12.", false},
		{"changed operator", `12. \(x+(1/4)x=18\)`, "12.", false},
		{"different printed number", `13. \(x-(1/4)x=18\)`, "12.", false},
		{"decimal remains content", `12.5x-(1/4)x=18`, "12.", false},
		{"missing frozen label", `12. \(x-(1/4)x=18\)`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prior := RecognizedQuestion{Subject: "数学", SourceNumberPath: []string{"12"}, DisplayLabel: tc.label,
				Question: initial, RawTranscription: initial, AnswerState: AnswerStateBlank, RecognitionConfidence: float64Ptr(.99)}
			review := prior
			review.Question, review.RawTranscription = tc.review, tc.review
			review.EvidenceTranscriptions = []string{initial, tc.review}
			before, _ := json.Marshal(review)
			question, _ := RecognitionSourceReadingsMatchForInitialReadMode(prior, review, k12.RecognitionLayoutManifestWithContentV1)
			if question != tc.match || questionEvidenceTranscriptionsConflictForInitialReadMode(review, k12.RecognitionLayoutManifestWithContentV1) == tc.match {
				t.Fatalf("source comparison differs from frozen identity: match=%v want=%v", question, tc.match)
			}
			after, _ := json.Marshal(review)
			if string(before) != string(after) {
				t.Fatal("comparison rewrote original observations")
			}
		})
	}
}

func TestFrozenDiagramDimensionsRepetitionPreservesTargetIdentity(t *testing.T) {
	const leaf = "将这两个圆按如图①所示放置，涂色部分的面积是（ ）cm²。"
	const intro = "如下图，有大小两个圆。"
	const observed = intro + "r=5 cm，d=6 cm。\n（1）" + leaf
	for _, tc := range []struct{ from, to string }{{"", ""}, {"r=5", "r=6"}, {"5 cm", "5 dm"}, {"图①", "图②"}, {"（1）", "（2）"}, {"涂色", "空白"}} {
		text := strings.Replace(observed, tc.from, tc.to, 1)
		q := RecognizedQuestion{Subject: "数学", SourceNumberPath: []string{"1", "（1）"}, DisplayLabel: "（1）", RawTranscription: text,
			EvidenceTranscriptions: []string{intro + leaf, strings.Replace(text, "按如图", "按照图", 1)},
			ImageSourceContext: &k12.RecognitionImageSourceContextV1{Version: k12.RecognitionImageScopeVersionV1, ScopeDigest: "frozen", TargetIDs: []string{"first"},
				Materials: []k12.RecognitionImageScopeDependencyV1{{ForOrders: []int{1, 2}, Text: "r=5 cm；d=6 cm；图示①、②"}}}}
		if conflict := questionEvidenceTranscriptionsConflict(q); conflict != (tc.from != "") {
			t.Errorf("conflict for %q → %q: %t", tc.from, tc.to, conflict)
		}
		if tc.from == "" {
			q.ImageSourceContext.Materials[0].Text += "；r=8 cm"
			if !questionEvidenceTranscriptionsConflict(q) {
				t.Fatal("two distinct radii in a shared diagram cannot prove a single local radius")
			}
		}
	}
}

func TestSharedDiagramLegendAndRestatedLabels(t *testing.T) {
	const intro = "如下图，有大小两个圆。"
	const leaf = "将这两个圆按如图①所示放置，涂色部分的面积是（ ）cm²。"
	for _, tc := range []struct {
		restatement string
		equivalent  bool
	}{
		{`大圆：r=3\,\mathrm{cm}；小圆：d=4 cm。`, true},
		{`大圆 r=3\ \mathrm{cm}；小圆 d=4\ \mathrm{cm}。`, true},
		{`小圆 r=3\ \mathrm{cm}；大圆 d=4\ \mathrm{cm}。`, false},
		{"小圆：r=3 cm；大圆：d=4 cm。", false},
		{"r=3 dm；d=4 cm。", false},
		{"r=3 cm；d=4 cm。②①", false},
	} {
		q := RecognizedQuestion{Subject: "数学", SourceNumberPath: []string{"1", "1"}, DisplayLabel: "（1）",
			RawTranscription:   intro + "r=3 cm，d=4 cm。① ②\n" + leaf,
			ImageSourceContext: &k12.RecognitionImageSourceContextV1{Version: k12.RecognitionImageScopeVersionV1, ScopeDigest: "scope", TargetIDs: []string{"first"}, Materials: []k12.RecognitionImageScopeDependencyV1{{ForOrders: []int{1, 2}, Text: "r=3 cm；d=4 cm"}}}}
		other := intro + tc.restatement + leaf
		if scopedMaterialReadingsEquivalent(q, q.RawTranscription, []string{q.RawTranscription, other}) != tc.equivalent {
			t.Fatalf("restatement %q", tc.restatement)
		}
	}
}

func TestScopedSharedMaterialPrefixDoesNotConflictWithLocalQuestion(t *testing.T) {
	const shared = "一个硬盘，已用空间是总容量的2/5，正好用了4.8 TB。"
	const child = "根据总容量是已用空间的（　）。列式：________"
	for _, tc := range []struct {
		name     string
		change   func(*RecognizedQuestion)
		conflict bool
	}{
		{name: "same frozen prefix"},
		{name: "empty work line layout", change: func(q *RecognizedQuestion) {
			q.RawTranscription = strings.TrimSuffix(child, "________")
			q.EvidenceTranscriptions[1] = q.RawTranscription
		}},
		{name: "work line contains missing math", conflict: true, change: func(q *RecognizedQuestion) {
			q.EvidenceTranscriptions[0] = strings.Replace(q.EvidenceTranscriptions[0], "列式：________", "列式：4.8÷________", 1)
		}},
		{name: "changed parent value", conflict: true, change: func(q *RecognizedQuestion) {
			q.EvidenceTranscriptions[0] = strings.Replace(q.EvidenceTranscriptions[0], "4.8", "4.9", 1)
		}},
		{name: "changed child meaning", conflict: true, change: func(q *RecognizedQuestion) {
			q.EvidenceTranscriptions[1] = strings.Replace(child, "总容量是已用空间", "已用空间是总容量", 1)
		}},
		{name: "literal multiplication is not emphasis", conflict: true, change: func(q *RecognizedQuestion) {
			q.RawTranscription = "计算234的值。"
			q.EvidenceTranscriptions = []string{"计算2*3*4的值。", q.RawTranscription}
		}},
		{name: "separate numeric tokens cannot merge", conflict: true, change: func(q *RecognizedQuestion) {
			q.RawTranscription = "从234中选数。"
			q.EvidenceTranscriptions = []string{"从2 3 4中选数。", q.RawTranscription}
		}},
		{name: "missing frozen identity", conflict: true, change: func(q *RecognizedQuestion) { q.ImageSourceContext.ScopeDigest = "" }},
		{name: "other material", conflict: true, change: func(q *RecognizedQuestion) { q.ImageSourceContext.Materials[0].Text = "另一个硬盘" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := RecognizedQuestion{Subject: "数学", RawTranscription: child, Question: child, CanonicalMarkdown: child,
				AnswerState: AnswerStateBlank, RecognitionConfidence: float64Ptr(.99),
				EvidenceTranscriptions: []string{shared + "\n" + child, child},
				ImageSourceContext:     &k12.RecognitionImageSourceContextV1{Version: k12.RecognitionImageScopeVersionV1, ScopeDigest: "same-page", TargetIDs: []string{"child"}, Materials: []k12.RecognitionImageScopeDependencyV1{{Text: shared}}}}
			if tc.change != nil {
				tc.change(&q)
			}
			before, _ := json.Marshal(q)
			if got := questionEvidenceTranscriptionsConflict(q); got != tc.conflict {
				t.Fatalf("conflict=%v want %v", got, tc.conflict)
			}
			after, _ := json.Marshal(q)
			if string(before) != string(after) {
				t.Fatal("comparison changed frozen source")
			}
		})
	}
}

const sixNumberInitialSource = "在下列六个数：5、6、12、14、23、29中划去一个数（ ），后，能使其中3个数的和为另外2个数和的2倍。"
const sixNumberReviewSource = "在下列六个数：5，6，12，14，23，29中划去数（ ）后，能使其中3个数的和为另外2个数和的2倍。"
const sixNumberStudentWork = "划去：29\n因为：5+23+14=42\n6+12=18\n42=18×2"

func TestEvaluateOCRConfirmationRisk_IndependentReadNumberIdentity(t *testing.T) {
	for _, tt := range []struct {
		name, mode string
		change     func(*RecognizedQuestion)
		want       []OCRRiskReason
	}{
		{name: "B complete six-number sources", mode: k12.RecognitionLayoutManifestWithContentV1},
		{name: "legacy keeps literal conflict", want: []OCRRiskReason{OCRRiskEvidenceConflict}},
		{name: "unknown mode keeps literal conflict", mode: "other", want: []OCRRiskReason{OCRRiskEvidenceConflict}},
		{name: "third source cannot be ignored", mode: k12.RecognitionLayoutManifestWithContentV1, change: func(q *RecognizedQuestion) {
			q.EvidenceTranscriptions = append(q.EvidenceTranscriptions, strings.Replace(sixNumberReviewSource, "23", "24", 1))
		}, want: []OCRRiskReason{OCRRiskEvidenceConflict}},
		{name: "role envelope is not complete question", mode: k12.RecognitionLayoutManifestWithContentV1, change: func(q *RecognizedQuestion) { q.EvidenceTranscriptions[0] = "印刷体：" + sixNumberInitialSource }, want: []OCRRiskReason{OCRRiskEvidenceConflict}},
		{name: "fragment cannot prove semantic identity", mode: k12.RecognitionLayoutManifestWithContentV1, change: func(q *RecognizedQuestion) { q.EvidenceTranscriptions[0] = "划去一个数（ ），后" }, want: []OCRRiskReason{OCRRiskEvidenceConflict}},
		{name: "handwritten observation cannot prove question", mode: k12.RecognitionLayoutManifestWithContentV1, change: func(q *RecognizedQuestion) { q.EvidenceTranscriptions[0] = "手写：" + sixNumberInitialSource }, want: []OCRRiskReason{OCRRiskEvidenceConflict}},
		{name: "different calculation remains conflict", mode: k12.RecognitionLayoutManifestWithContentV1, change: func(q *RecognizedQuestion) {
			q.AnswerEvidenceTranscriptions[0] = strings.Replace(sixNumberStudentWork, "42=18×2", "36=18×2", 1)
		}, want: []OCRRiskReason{OCRRiskEvidenceConflict}},
		{name: "low confidence still requires review", mode: k12.RecognitionLayoutManifestWithContentV1, change: func(q *RecognizedQuestion) { q.RecognitionConfidence = float64Ptr(.60) }, want: []OCRRiskReason{OCRRiskLowConfidence}},
		{name: "OCR conflict stays independent", mode: k12.RecognitionLayoutManifestWithContentV1, change: func(q *RecognizedQuestion) { q.OCRSignals = []string{"evidence_conflict"} }, want: []OCRRiskReason{OCRRiskEvidenceConflict}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			q := RecognizedQuestion{Question: sixNumberReviewSource, RawTranscription: sixNumberReviewSource, Subject: "数学", AnswerState: AnswerStatePresent, StudentAnswer: sixNumberStudentWork, AnswerRawTranscription: sixNumberStudentWork, RecognitionConfidence: float64Ptr(.99), EvidenceTranscriptions: []string{sixNumberInitialSource, sixNumberReviewSource}, AnswerEvidenceTranscriptions: []string{sixNumberStudentWork, sixNumberStudentWork}}
			if tt.change != nil {
				tt.change(&q)
			}
			before, _ := json.Marshal(q)
			got := NormalizeRecognizedQuestionForInitialReadMode(q, tt.mode)
			if !reflect.DeepEqual(got.ConfirmationReasons, tt.want) || got.ConfirmationRequired != (len(tt.want) != 0) {
				t.Fatalf("risk = %v, want %v", got.ConfirmationReasons, tt.want)
			}
			if got.RawTranscription != q.RawTranscription || got.AnswerRawTranscription != q.AnswerRawTranscription || !reflect.DeepEqual(got.EvidenceTranscriptions, q.EvidenceTranscriptions) || !reflect.DeepEqual(got.AnswerEvidenceTranscriptions, q.AnswerEvidenceTranscriptions) {
				t.Fatal("source bytes changed")
			}
			after, _ := json.Marshal(q)
			if string(before) != string(after) {
				t.Fatal("input was mutated")
			}
		})
	}
	const plain = `8的\(\frac{1}{4}\)的\(\frac{4}{5}\)是多少？`
	for _, tt := range []struct {
		name         string
		path         []string
		read         string
		wantConflict bool
	}{
		{"known number prefix", []string{"2"}, "2、" + plain, false},
		{"missing number identity", nil, "2、" + plain, true},
		{"different number identity", []string{"1"}, "2、" + plain, true},
		{"decimal is content", []string{"2"}, "2." + plain, true},
		{"different denominator", []string{"2"}, "2、" + strings.Replace(plain, "{5}", "{3}", 1), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			q := RecognizedQuestion{Question: tt.read, RawTranscription: tt.read,
				Subject: "数学", SourceNumberPath: tt.path, RecognitionConfidence: float64Ptr(.99),
				EvidenceTranscriptions: []string{plain, tt.read}}
			original := append([]string(nil), q.EvidenceTranscriptions...)
			got := EvaluateOCRConfirmationRisk(q)
			conflict := false
			for _, reason := range got.ConfirmationReasons {
				conflict = conflict || reason == OCRRiskEvidenceConflict
			}
			if conflict != tt.wantConflict {
				t.Fatalf("evidence conflict = %v, want %v; reasons=%v", conflict, tt.wantConflict, got.ConfirmationReasons)
			}
			if got.RawTranscription != q.RawTranscription || !reflect.DeepEqual(got.EvidenceTranscriptions, original) || !reflect.DeepEqual(q.EvidenceTranscriptions, original) {
				t.Fatal("comparison changed source evidence")
			}
		})
	}
}

func TestEvaluateOCRConfirmationRisk_IndependentReadUnitFormatting(t *testing.T) {
	const first = `\(300÷2÷2=50（m）\)` + "\n" + `\(50×2=100（m）\)` + "\n" + `\(50×100=5000（m^2）\)` + "\n" + `\(5000×2.25=11250（kg）\)` + "\n答：一共产鱼11250千克。"
	const second = `\(300\div2\div2=50\,(m)\)` + "\n" + `\(50\times2=100\,(m)\)` + "\n" + `\(50\times100=5000\,(m^2)\)` + "\n" + `\(5000\times2.25=11250\,(kg)\)` + "\n答：一共产鱼11250千克。"
	for _, tt := range []struct {
		name, read   string
		wantConflict bool
	}{
		{"same working with spacing and bracket width", second, false},
		{"same working with escaped spaces", strings.ReplaceAll(second, `\,`, `\ `), false},
		{"different divisor", strings.Replace(second, `\div2\div2`, `\div2\div3`, 1), true},
		{"different unit", strings.Replace(second, "(kg)", "(g)", 1), true},
		{"different exponent", strings.Replace(second, "m^2", "m^3", 1), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			q := RecognizedQuestion{Question: "求鱼塘产量", Subject: "数学", AnswerState: AnswerStatePresent,
				StudentAnswer: tt.read, AnswerRawTranscription: tt.read, RecognitionConfidence: float64Ptr(.99),
				AnswerEvidenceTranscriptions: []string{first, tt.read}}
			original := append([]string(nil), q.AnswerEvidenceTranscriptions...)
			got := EvaluateOCRConfirmationRisk(q)
			conflict := false
			for _, reason := range got.ConfirmationReasons {
				conflict = conflict || reason == OCRRiskEvidenceConflict
			}
			if conflict != tt.wantConflict {
				t.Fatalf("evidence conflict = %v, want %v; reasons=%v", conflict, tt.wantConflict, got.ConfirmationReasons)
			}
			if got.AnswerRawTranscription != q.AnswerRawTranscription || !reflect.DeepEqual(got.AnswerEvidenceTranscriptions, original) || !reflect.DeepEqual(q.AnswerEvidenceTranscriptions, original) {
				t.Fatal("comparison changed source evidence")
			}
		})
	}
}

func TestEvaluateOCRConfirmationRisk_IndependentAnswerLinePlacement(t *testing.T) {
	const calculation = `\(8\times\frac{1}{4}\times\frac{4}{5}=\frac{8}{5}\)`
	const first = "答：是 \\(\\frac{8}{5}\\)。\n" + calculation
	const second = calculation + `\n答案是 \(\frac{8}{5}\)。`
	for _, tt := range []struct {
		name, first, read string
		wantConflict      bool
	}{
		{"same explicit answer before or after calculation", first, second, false},
		{"changed final numerator", first, calculation + `\n答案是 \(\frac{9}{5}\)。`, true},
		{"changed calculation", first, strings.Replace(second, `\frac{1}{4}`, `\frac{1}{3}`, 1), true},
		{"missing calculation", first, `答案是 \(\frac{8}{5}\)。`, true},
		{"calculation order changed", "答：8\n2+2=4\n4+4=8", "4+4=8\n2+2=4\n答案是8", true},
		{"two explicit answers remain ambiguous", "答：8\n2+2=4\n答：4", "2+2=4\n答案是4", true},
		{"serialized newlines before integer steps", "划去：29\n因为：5+23+14=42\n6+12=18\n42=18×2", `划去：29\n因为：5+23+14=42\n6+12=18\n42=18×2`, false},
		{"serialized integer steps preserve changed values", "划去：29\n因为：5+23+14=42\n6+12=18\n42=18×2", `划去：29\n因为：5+23+14=42\n6+12=18\n42=21×2`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			q := RecognizedQuestion{Question: "求算式结果", Subject: "数学", AnswerState: AnswerStatePresent,
				StudentAnswer: tt.read, AnswerRawTranscription: tt.read, RecognitionConfidence: float64Ptr(.99),
				AnswerEvidenceTranscriptions: []string{tt.first, tt.read}}
			original := append([]string(nil), q.AnswerEvidenceTranscriptions...)
			got := EvaluateOCRConfirmationRisk(q)
			conflict := false
			for _, reason := range got.ConfirmationReasons {
				conflict = conflict || reason == OCRRiskEvidenceConflict
			}
			if conflict != tt.wantConflict {
				t.Fatalf("evidence conflict = %v, want %v; reasons=%v", conflict, tt.wantConflict, got.ConfirmationReasons)
			}
			if got.AnswerRawTranscription != q.AnswerRawTranscription || !reflect.DeepEqual(got.AnswerEvidenceTranscriptions, original) {
				t.Fatal("comparison changed source evidence")
			}
		})
	}
}

func TestEvaluateOCRConfirmationRisk_Table(t *testing.T) {
	tests := []struct {
		name string
		q    RecognizedQuestion
		want []OCRRiskReason
	}{
		{
			name: "normal text does not require an item confirmation",
			q: RecognizedQuestion{
				Question: "计算一共有多少人", Subject: "数学",
				RecognitionConfidence: float64Ptr(0.99),
			},
		},
		{
			name: "clear high confidence fraction auto freezes",
			q: RecognizedQuestion{
				Question: "0.25＋11/15＋4/15＋3/4", Subject: "数学",
				RecognitionConfidence:  float64Ptr(0.99),
				OCRSignals:             []string{"fraction"},
				EvidenceTranscriptions: []string{"0.25", "11/15", "4/15", "3/4"},
				AnswerState:            AnswerStatePresent, StudentAnswer: "=0.25+1+0.75\n=2",
				AnswerEvidenceTranscriptions: []string{"=0.25+1+0.75", "=2"},
			},
		},
		{
			name: "clear high confidence decimal and unit auto freeze",
			q: RecognizedQuestion{
				Question: "长 12.5 cm", Subject: "数学",
				RecognitionConfidence: float64Ptr(0.99),
				OCRSignals:            []string{"decimal_point", "unit"},
			},
		},
		{
			name: "clear high confidence negative sign auto freezes",
			q: RecognizedQuestion{
				Question: "x=-3", Subject: "数学",
				RecognitionConfidence: float64Ptr(0.99),
				OCRSignals:            []string{"negative_sign"},
			},
		},
		{
			name: "stale format only reasons are discarded on reevaluation",
			q: RecognizedQuestion{
				Question: "15.02－6.8－1.02", Subject: "数学",
				RecognitionConfidence: float64Ptr(0.99),
				AnswerState:           AnswerStatePresent, StudentAnswer: "14－6.8＝7.2",
				AnswerEvidenceTranscriptions: []string{"＝14－6.8", "＝7.2"},
				ConfirmationReasons: []OCRRiskReason{
					OCRRiskFraction,
					OCRRiskDecimalPoint,
					OCRRiskNegativeSign,
					OCRRiskUnit,
				},
			},
		},
		{
			name: "stale format reason does not mask real uncertainty",
			q: RecognizedQuestion{
				Question: "4÷0.5=", Subject: "数学",
				RecognitionConfidence: float64Ptr(0.99),
				ConfirmationReasons: []OCRRiskReason{
					OCRRiskDecimalPoint,
					OCRRiskEvidenceConflict,
				},
			},
			want: []OCRRiskReason{OCRRiskEvidenceConflict},
		},
		{
			name: "explicit erasure signal is high risk",
			q: RecognizedQuestion{
				Question: "7+8=", Subject: "数学",
				RecognitionConfidence: float64Ptr(0.99), OCRSignals: []string{"erasure"},
			},
			want: []OCRRiskReason{OCRRiskErasure},
		},
		{
			name: "independent observations disagree",
			q: RecognizedQuestion{
				Question: "7+8=", Subject: "数学",
				RecognitionConfidence:  float64Ptr(0.99),
				EvidenceTranscriptions: []string{"15", "18", "15"},
			},
			want: []OCRRiskReason{OCRRiskEvidenceConflict},
		},
		{
			name: "low confidence remains a reason",
			q: RecognizedQuestion{
				Question: "7+8=", Subject: "数学",
				RecognitionConfidence: float64Ptr(0.64),
			},
			want: []OCRRiskReason{OCRRiskLowConfidence},
		},
		{
			name: "explicit occlusion signal lowers an overstated confidence",
			q: RecognizedQuestion{
				Question: "5−1/5=", Subject: "数学",
				RecognitionConfidence: float64Ptr(0.97),
				OCRSignals:            []string{"题目左侧有其他印刷文字及手写痕迹重叠，但算式清晰可辨"},
			},
			want: []OCRRiskReason{OCRRiskLowConfidence},
		},
		{
			name: "undetermined subject needs item confirmation",
			q: RecognizedQuestion{
				Question: "分析这道题", RecognitionConfidence: float64Ptr(0.99),
			},
			want: []OCRRiskReason{OCRRiskSubjectUndetermined},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := EvaluateOCRConfirmationRisk(tt.q)
			if !reflect.DeepEqual(got.ConfirmationReasons, tt.want) {
				t.Fatalf("reasons = %v, want %v", got.ConfirmationReasons, tt.want)
			}
			if got.ConfirmationRequired != (len(tt.want) > 0) {
				t.Fatalf("confirmation_required = %v, want %v", got.ConfirmationRequired, len(tt.want) > 0)
			}
			if tt.name == "independent observations disagree" {
				roles := RecognizedQuestion{
					RawTranscription:       "在下列六个数：5、6、12、14、23、29中，划去数（ ）后，能使其中3个数的和为另外2个数和的2倍。",
					AnswerRawTranscription: "划去：29\n因为：5+23+14=42\n6+12=18\n42=18×2",
					AnswerState:            AnswerStatePresent, Subject: "数学", RecognitionConfidence: float64Ptr(0.99),
					AnswerEvidenceTranscriptions: []string{"划去：29", "因为：5+23+14=42", "6+12=18", "42=18×2"},
				}
				roles.CanonicalMarkdown = roles.RawTranscription
				roles.AnswerCanonicalMarkdown = roles.AnswerRawTranscription
				roles.EvidenceTranscriptions = []string{"印刷体：" + roles.RawTranscription, "手写：划去：29；因为：5+23+14=42；6+12=18；42=18×2。"}
				matched := EvaluateOCRConfirmationRisk(roles)
				if matched.ConfirmationRequired {
					t.Errorf("full printed question and handwritten answer must match their normalized roles: %v", matched.ConfirmationReasons)
				}
				if matched.RawTranscription != roles.RawTranscription || matched.AnswerRawTranscription != roles.AnswerRawTranscription ||
					matched.CanonicalMarkdown != roles.CanonicalMarkdown || matched.AnswerCanonicalMarkdown != roles.AnswerCanonicalMarkdown ||
					!reflect.DeepEqual(matched.EvidenceTranscriptions, roles.EvidenceTranscriptions) ||
					!reflect.DeepEqual(matched.AnswerEvidenceTranscriptions, roles.AnswerEvidenceTranscriptions) {
					t.Error("role comparison must preserve all raw evidence bytes")
				}
				changed := roles
				changed.EvidenceTranscriptions = append(append([]string{}, roles.EvidenceTranscriptions...), roles.EvidenceTranscriptions[0])
				if !EvaluateOCRConfirmationRisk(changed).ConfirmationRequired {
					t.Error("a third evidence entry must not be accepted as the two-role envelope")
				}
				changed.EvidenceTranscriptions = []string{roles.EvidenceTranscriptions[0], roles.EvidenceTranscriptions[0]}
				if !EvaluateOCRConfirmationRisk(changed).ConfirmationRequired {
					t.Error("duplicate evidence roles must remain conflicting")
				}
				changed.EvidenceTranscriptions = []string{"不是：" + roles.RawTranscription, roles.EvidenceTranscriptions[1]}
				if !EvaluateOCRConfirmationRisk(changed).ConfirmationRequired {
					t.Error("an unapproved or negated prefix must remain conflicting")
				}
				changed.EvidenceTranscriptions = []string{roles.EvidenceTranscriptions[0] + "另有条件", roles.EvidenceTranscriptions[1]}
				if !EvaluateOCRConfirmationRisk(changed).ConfirmationRequired {
					t.Error("additional question content must remain conflicting")
				}
				changed.EvidenceTranscriptions = []string{roles.EvidenceTranscriptions[0], strings.Replace(roles.EvidenceTranscriptions[1], "42=18×2", "42=21×2", 1)}
				if !EvaluateOCRConfirmationRisk(changed).ConfirmationRequired {
					t.Error("a different handwritten value must remain conflicting")
				}
				changed.EvidenceTranscriptions = []string{roles.EvidenceTranscriptions[0], strings.Replace(roles.EvidenceTranscriptions[1], "42=18×2", "42=18+2", 1)}
				if !EvaluateOCRConfirmationRisk(changed).ConfirmationRequired {
					t.Error("a different handwritten operator must remain conflicting")
				}
				changed = roles
				changed.AnswerEvidenceTranscriptions = []string{"划去：29", "因为：5+23+14=42", "6+12=18", "42=21×2"}
				if !EvaluateOCRConfirmationRisk(changed).ConfirmationRequired {
					t.Error("matching roles must not bypass conflicting answer evidence")
				}
				changed = roles
				changed.OCRSignals = []string{"evidence_conflict"}
				if !EvaluateOCRConfirmationRisk(changed).ConfirmationRequired {
					t.Error("matching roles must not bypass an independent OCR conflict signal")
				}
			}
			if tt.name == "clear high confidence fraction auto freezes" {
				changed := tt.q
				changed.EvidenceTranscriptions = []string{"0.25", "11/15", "7/15", "3/4"}
				if !EvaluateOCRConfirmationRisk(changed).ConfirmationRequired {
					t.Fatal("changed numeric evidence must remain conflicting")
				}
				changed.EvidenceTranscriptions = []string{"0.25", "4/15", "11/15", "3/4"}
				if !EvaluateOCRConfirmationRisk(changed).ConfirmationRequired {
					t.Fatal("reordered evidence must remain conflicting")
				}
				changed.EvidenceTranscriptions = []string{tt.q.Question, "0.25－11/15＋4/15＋3/4"}
				if !EvaluateOCRConfirmationRisk(changed).ConfirmationRequired {
					t.Fatal("different full-expression operators must remain conflicting")
				}
				if evidenceTranscriptionsConflict(`= 8.7 × (17.4 − 7.4)\n= 8.7 × 10\n= 87`,
					[]string{"= 8.7 × (17.4 − 7.4)", "= 8.7 × 10", "= 87"}, "") {
					t.Error("literal newline serialization must not conflict with separate decimal steps")
				}
				if evidenceTranscriptionsConflict(`= 15.02 − 1.02 − 6.8\n= 14 − 6.8\n= 7.2`,
					[]string{"= 15.02 − 1.02 − 6.8", "= 14 − 6.8", "= 7.2"}, "") {
					t.Error("literal newline serialization must preserve the full subtraction chain")
				}
				if evidenceTranscriptionsConflict(`= 0.25 + (\frac{11}{15} + \frac{4}{15}) + \frac{3}{4}\n= 0.25 + \frac{15}{15} + \frac{3}{4}\n= 0.25 + 1 + 0.75\n= 2`,
					[]string{"= 0.25 + (11/15 + 4/15) + 3/4", "= 0.25 + 15/15 + 3/4", "= 0.25 + 1 + 0.75", "= 2"}, "") {
					t.Error("literal newlines and numeric fraction notation must compare equally")
				}
				if evidenceTranscriptionsConflict("24 ÷ \\(\\frac{3}{8}\\) = 24 × \\(\\frac{8}{3}\\) = 64\n答：这个数是64。",
					[]string{"24 ÷ 3/8 = 24 × 8/3 = 64", "答：这个数是64。"}, "") {
					t.Error("LaTeX wrappers must not conflict with the same visible fraction chain")
				}
				if evidenceTranscriptionsConflict("8 × \\(\\frac{1}{4}\\) × \\(\\frac{4}{5}\\) = 2 × \\(\\frac{4}{5}\\) = \\(\\frac{8}{5}\\) = 1\\(\\frac{3}{5}\\)\n答：是1\\(\\frac{3}{5}\\)。",
					[]string{"8 × 1/4 × 4/5 = 2 × 4/5 = 8/5 = 1 3/5", "答：是1 3/5。"}, "") {
					t.Error("mixed-number notation must retain the integer and fractional parts")
				}
				if !evidenceTranscriptionsConflict(`1\frac{3}{5}=\frac{8}{5}`, []string{"13/5", "=8/5"}, "") {
					t.Error("mixed number 1 3/5 must not become fraction 13/5")
				}
				if !evidenceTranscriptionsConflict("1/(2+3)=0.2", []string{"1/2+3", "=0.2"}, "") {
					t.Error("grouping parentheses must not be discarded")
				}
				if evidenceTranscriptionsConflict(`1\neq2`, []string{"1", "≠2"}, "") {
					t.Error("LaTeX inequality must not be decoded as a newline")
				}
			}
		})
	}
}

func TestRecognizedQuestion_RawCanonicalAreIndependentAndFallbackIsCopyable(t *testing.T) {
	raw := "  视觉原文 \\frac{1}{2}  "
	q := NormalizeRecognizedQuestion(RecognizedQuestion{
		Question:                "legacy projection",
		RawTranscription:        raw,
		CanonicalMarkdown:       `求 $\frac{1}{2}$`,
		StudentAnswer:           "0.5",
		AnswerRawTranscription:  "  0.5  ",
		AnswerCanonicalMarkdown: "$0.5$",
	})
	if q.RawTranscription != raw || q.AnswerRawTranscription != "  0.5  " {
		t.Fatalf("raw transcription bytes must be retained: %#v", q)
	}
	if q.CanonicalMarkdown != `求 $\frac{1}{2}$` || q.AnswerCanonicalMarkdown != "$0.5$" {
		t.Fatalf("canonical facts unexpectedly rewritten: %#v", q)
	}
	if got := CanonicalPlainTextFallback(`\frac{1}{2}`); got != "(1)/(2)" {
		t.Fatalf("fraction fallback = %q, want parenthesized numerator/denominator", got)
	}

	invalid := NormalizeRecognizedQuestion(RecognizedQuestion{
		RawTranscription:  "原始可复制题干",
		CanonicalMarkdown: `坏公式 $\frac{1}{2$`,
	})
	if CanonicalMarkdownValid(invalid.CanonicalMarkdown) {
		t.Fatal("unbalanced LaTeX must be invalid")
	}
	if got := RecognizedQuestionDisplayText(invalid); got != "原始可复制题干" {
		t.Fatalf("invalid canonical must fall back to raw text, got %q", got)
	}
	if strings.TrimSpace(RecognizedQuestionDisplayText(invalid)) == "" {
		t.Fatal("parse failure must never produce blank display")
	}
}

func TestCanonicalRecognizedQuestionsDigest_IgnoresRawButChangesWithCanonical(t *testing.T) {
	base, err := NormalizeRecognizedProblems("job-digest", []RecognizedQuestion{{
		RawTranscription: "OCR 版本 A", CanonicalMarkdown: `$\frac{1}{2}$`,
		AnswerState: AnswerStateBlank, Subject: "数学",
	}})
	if err != nil {
		t.Fatal(err)
	}
	sameCanonical := cloneRecognizedQuestions(base)
	sameCanonical[0].RawTranscription = "OCR 版本 B"
	if got, want := CanonicalRecognizedQuestionsDigest(sameCanonical), CanonicalRecognizedQuestionsDigest(base); got != want {
		t.Fatalf("raw observation must not alter canonical digest: got=%s want=%s", got, want)
	}
	changedCanonical := cloneRecognizedQuestions(base)
	changedCanonical[0].CanonicalMarkdown = `$\frac{2}{3}$`
	if CanonicalRecognizedQuestionsDigest(changedCanonical) == CanonicalRecognizedQuestionsDigest(base) {
		t.Fatal("canonical correction must alter digest")
	}
}

func TestBUG20260726_D_SourceNumberPathSurvivesCanonicalDigestAndDurableRoundTrip(t *testing.T) {
	var input []RecognizedQuestion
	if err := json.Unmarshal([]byte(`[{
		"problem_kind":"standalone",
		"source_number_path":["三","1"],
		"display_label":"三、1",
		"question":"24÷8=",
		"canonical_markdown":"24\\div8=",
		"subject":"数学",
		"answer_state":"present",
		"student_answer":"3",
		"answer_canonical_markdown":"3"
	}]`), &input); err != nil {
		t.Fatal(err)
	}
	normalized, err := NormalizeRecognizedProblems("submission-numbering", input)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := RecognizedQuestionsProblemAttemptSnapshot(
		"mingming", "submission-numbering", normalized, 100,
	)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := RecognizedQuestionsFromProblemAttemptSnapshot(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(restored[0])
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(wire["source_number_path"], []any{"三", "1"}) ||
		wire["display_label"] != "三、1" {
		t.Fatalf("BUG-20260726-D durable round-trip dropped source numbering: %s", encoded)
	}

	var changedInput []RecognizedQuestion
	if err := json.Unmarshal([]byte(`[{
		"problem_kind":"standalone",
		"source_number_path":["三","2"],
		"display_label":"三、2",
		"question":"24÷8=",
		"canonical_markdown":"24\\div8=",
		"subject":"数学",
		"answer_state":"present",
		"student_answer":"3",
		"answer_canonical_markdown":"3"
	}]`), &changedInput); err != nil {
		t.Fatal(err)
	}
	changed, err := NormalizeRecognizedProblems("submission-numbering", changedInput)
	if err != nil {
		t.Fatal(err)
	}
	if CanonicalRecognizedQuestionsDigest(normalized) ==
		CanonicalRecognizedQuestionsDigest(changed) {
		t.Fatal("BUG-20260726-D original number path must participate in canonical digest")
	}
}

func TestDD041_UnnumberedSectionItemsReceiveOnlyServerDerivedSystemOrder(t *testing.T) {
	questions, err := NormalizeRecognizedProblems("submission-dd041", []RecognizedQuestion{
		{
			ProblemKind:        ProblemKindStandalone,
			SourceSectionPath:  []string{"一"},
			SourceSectionLabel: "一、直接写得数",
			Question:           "4÷0.5=",
			Subject:            "数学",
			AnswerState:        AnswerStatePresent,
			StudentAnswer:      "8",
		},
		{
			ProblemKind:        ProblemKindStandalone,
			SourceSectionPath:  []string{"一"},
			SourceSectionLabel: "一、直接写得数",
			Question:           "10×0.01=",
			Subject:            "数学",
			AnswerState:        AnswerStatePresent,
			StudentAnswer:      "0.1",
		},
		{
			ProblemKind:        ProblemKindStandalone,
			SourceNumberPath:   []string{"三", "1"},
			DisplayLabel:       "三、1",
			SourceSectionPath:  []string{"三"},
			SourceSectionLabel: "三、列式计算",
			Question:           "3/8 是 24",
			Subject:            "数学",
			AnswerState:        AnswerStateBlank,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for index, want := range []struct {
		sourcePath    []string
		sectionPath   []string
		sectionLabel  string
		systemOrdinal int
		systemLabel   string
	}{
		{nil, []string{"一"}, "一、直接写得数", 1, "第 1 题（系统序号）"},
		{nil, []string{"一"}, "一、直接写得数", 2, "第 2 题（系统序号）"},
		{[]string{"三", "1"}, []string{"三"}, "三、列式计算", 0, ""},
	} {
		got := questions[index]
		if !reflect.DeepEqual(got.SourceNumberPath, want.sourcePath) ||
			!reflect.DeepEqual(got.SourceSectionPath, want.sectionPath) ||
			got.SourceSectionLabel != want.sectionLabel ||
			got.SystemSectionOrdinal != want.systemOrdinal ||
			got.SystemDisplayLabel != want.systemLabel {
			t.Fatalf("DD-041 facts at %d = %#v, want source=%#v section=%#v/%q system=%d/%q", index, got, want.sourcePath, want.sectionPath, want.sectionLabel, want.systemOrdinal, want.systemLabel)
		}
	}

	snapshot, err := RecognizedQuestionsProblemAttemptSnapshot("mingming", "submission-dd041", questions, 100)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := RecognizedQuestionsFromProblemAttemptSnapshot(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(restored, questions) {
		t.Fatalf("DD-041 durable round-trip changed source/system facts:\n got=%#v\nwant=%#v", restored, questions)
	}
}

func TestNormalizeRecognizedProblems_CompoundParentAndStableChildren(t *testing.T) {
	input := []RecognizedQuestion{
		{ProblemID: "model-parent", ProblemKind: ProblemKindCompoundParent, Question: "阅读材料并回答", Subject: "语文"},
		{ProblemKind: ProblemKindSubproblem, ParentProblemID: "model-parent", SubproblemNo: "1", Question: "概括第一段", Subject: "语文", StudentAnswer: "写景"},
		{ProblemKind: ProblemKindSubproblem, ParentProblemID: "model-parent", SubproblemNo: "2", Question: "说明作用", Subject: "语文", StudentAnswer: "承上启下"},
	}
	first, err := NormalizeRecognizedProblems("job-stable", input)
	if err != nil {
		t.Fatalf("NormalizeRecognizedProblems: %v", err)
	}
	second, err := NormalizeRecognizedProblems("job-stable", input)
	if err != nil {
		t.Fatalf("second normalization: %v", err)
	}
	for i := range first {
		if first[i].ProblemID == "" || first[i].ProblemID != second[i].ProblemID {
			t.Fatalf("problem id must be stable: first=%q second=%q", first[i].ProblemID, second[i].ProblemID)
		}
	}
	if first[1].ParentProblemID != first[0].ProblemID || first[2].ParentProblemID != first[0].ProblemID {
		t.Fatalf("children must reference normalized parent id: %#v", first)
	}
	if first[1].ProblemID == first[2].ProblemID || first[1].SubproblemNo == first[2].SubproblemNo {
		t.Fatal("siblings need independent stable id and subproblem number")
	}
	if first[0].AttemptID != "" || first[1].AttemptID == "" || first[1].AttemptID == first[2].AttemptID {
		t.Fatalf("parent must not own Attempt; siblings need independent attempts: %#v", first)
	}
	if first[0].PageAssetID == "" || first[1].PageAssetID != first[0].PageAssetID || first[2].PageAssetID != first[0].PageAssetID {
		t.Fatalf("compound family must stay on one page asset: %#v", first)
	}
	frozen := FreezeRecognizedQuestionInputDigests(first)
	if frozen[0].InputDigest != "" || frozen[1].InputDigest == "" || frozen[1].InputDigest == frozen[2].InputDigest {
		t.Fatalf("only children get independent canonical input digests: %#v", frozen)
	}

	assessable := RecognizedQuestionsForAssessment(first)
	if len(assessable) != 2 {
		t.Fatalf("compound parent must not create Attempt/Assessment, got %d items", len(assessable))
	}
	for i, q := range assessable {
		if q.ProblemKind != ProblemKindSubproblem || !strings.Contains(q.Question, "阅读材料并回答") {
			t.Fatalf("child %d must be graded with common stem composed once in its input: %#v", i, q)
		}
		if normalizedAgain := NormalizeRecognizedQuestion(q); !strings.Contains(normalizedAgain.Question, "阅读材料并回答") {
			t.Fatalf("assessment projection must survive port normalization: %#v", normalizedAgain)
		}
	}
}

func TestNormalizeRecognizedProblems_ServerMintsIdentityFromUntrustedModelReferences(t *testing.T) {
	input := []RecognizedQuestion{
		{
			ProblemID: "../../model-duplicate", AttemptID: "model-attempt",
			ConfirmedVersion: 91, InputDigest: "model-digest",
			Question: "1+1=", Subject: "数学",
		},
		{
			ProblemID: "../../model-duplicate", AttemptID: "model-attempt",
			ConfirmedVersion: 92, InputDigest: "model-digest",
			Question: "2+2=", Subject: "数学",
		},
		{
			ProblemID: "\x00malformed", AttemptID: "\x00attempt",
			ConfirmedVersion: 93, InputDigest: "model-digest",
			Question: "3+3=", Subject: "数学",
		},
	}

	first, err := NormalizeRecognizedProblems("submission-server-owned", input)
	if err != nil {
		t.Fatalf("NormalizeRecognizedProblems: %v", err)
	}
	second, err := NormalizeRecognizedProblems("submission-server-owned", input)
	if err != nil {
		t.Fatalf("second normalization: %v", err)
	}

	problemIDs := map[string]struct{}{}
	attemptIDs := map[string]struct{}{}
	for i, question := range first {
		if !strings.HasPrefix(question.ProblemID, "problem-") || question.ProblemID == input[i].ProblemID {
			t.Fatalf("problem %d kept model-owned identity: got=%q model=%q", i, question.ProblemID, input[i].ProblemID)
		}
		if !strings.HasPrefix(question.AttemptID, "attempt-") || question.AttemptID == input[i].AttemptID {
			t.Fatalf("problem %d kept model-owned attempt: got=%q model=%q", i, question.AttemptID, input[i].AttemptID)
		}
		if question.ConfirmedVersion != 0 || question.InputDigest != "" {
			t.Fatalf("problem %d kept model-owned confirmation facts: version=%d digest=%q", i, question.ConfirmedVersion, question.InputDigest)
		}
		if question.ProblemID != second[i].ProblemID || question.AttemptID != second[i].AttemptID {
			t.Fatalf("server identity is not deterministic at %d: first=%#v second=%#v", i, question, second[i])
		}
		if _, duplicate := problemIDs[question.ProblemID]; duplicate {
			t.Fatalf("server minted duplicate problem_id %q", question.ProblemID)
		}
		problemIDs[question.ProblemID] = struct{}{}
		if _, duplicate := attemptIDs[question.AttemptID]; duplicate {
			t.Fatalf("server minted duplicate attempt_id %q", question.AttemptID)
		}
		attemptIDs[question.AttemptID] = struct{}{}
	}
}

func TestNormalizeRecognizedProblems_MapsOpaqueCompoundReferencesToServerIdentity(t *testing.T) {
	input := []RecognizedQuestion{
		{ProblemID: "../model parent/\x00", ProblemKind: ProblemKindCompoundParent, Question: "公共题干", Subject: "语文"},
		{ProblemID: "duplicate-child", ProblemKind: ProblemKindSubproblem, ParentProblemID: " ../model parent/\x00 ", SubproblemNo: " (1) ", Question: "第一问", StudentAnswer: "甲", Subject: "语文"},
		{ProblemID: "duplicate-child", ProblemKind: ProblemKindSubproblem, ParentProblemID: "../model parent/\x00", SubproblemNo: "(2)", Question: "第二问", StudentAnswer: "乙", Subject: "语文"},
	}

	got, err := NormalizeRecognizedProblems("submission-compound", input)
	if err != nil {
		t.Fatalf("NormalizeRecognizedProblems: %v", err)
	}
	if got[0].ProblemID == input[0].ProblemID || !strings.HasPrefix(got[0].ProblemID, "problem-") {
		t.Fatalf("compound parent identity must be server-owned: %#v", got[0])
	}
	for _, child := range got[1:] {
		if child.ParentProblemID != got[0].ProblemID {
			t.Fatalf("child did not map opaque model reference to server parent: child=%#v parent=%#v", child, got[0])
		}
		if child.ProblemID == "duplicate-child" || child.AttemptID == "" {
			t.Fatalf("child identity must be server-owned: %#v", child)
		}
	}
	if got[1].ProblemID == got[2].ProblemID || got[1].AttemptID == got[2].AttemptID {
		t.Fatalf("duplicate model child references must not merge siblings: %#v", got)
	}
}

func TestNormalizeRecognizedProblems_RejectsAmbiguousOrDanglingCompoundReferences(t *testing.T) {
	for name, questions := range map[string][]RecognizedQuestion{
		"ambiguous duplicate parent reference": {
			{ProblemID: "parent", ProblemKind: ProblemKindCompoundParent, Question: "材料一", Subject: "语文"},
			{ProblemID: "parent", ProblemKind: ProblemKindCompoundParent, Question: "材料二", Subject: "语文"},
			{ProblemKind: ProblemKindSubproblem, ParentProblemID: "parent", SubproblemNo: "1", Question: "问题", Subject: "语文"},
		},
		"dangling parent reference": {
			{ProblemID: "parent", ProblemKind: ProblemKindCompoundParent, Question: "材料", Subject: "语文"},
			{ProblemKind: ProblemKindSubproblem, ParentProblemID: "missing", SubproblemNo: "1", Question: "问题", Subject: "语文"},
		},
		"missing parent reference": {
			{ProblemID: "parent", ProblemKind: ProblemKindCompoundParent, Question: "材料", Subject: "语文"},
			{ProblemKind: ProblemKindSubproblem, SubproblemNo: "1", Question: "问题", Subject: "语文"},
		},
		"standalone contradicts parent reference": {
			{ProblemID: "parent", ProblemKind: ProblemKindCompoundParent, Question: "材料", Subject: "语文"},
			{ProblemKind: ProblemKindStandalone, ParentProblemID: "parent", Question: "问题", Subject: "语文"},
		},
		"compound parent contradicts child number": {
			{ProblemID: "parent", ProblemKind: ProblemKindCompoundParent, SubproblemNo: "1", Question: "材料", Subject: "语文"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := NormalizeRecognizedProblems("submission-invalid-compound", questions); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("err = %v, want ErrInvalidInput", err)
			}
		})
	}
}

func TestNormalizeRecognizedProblems_RejectsInvalidConfidenceAndGeometry(t *testing.T) {
	for name, question := range map[string]RecognizedQuestion{
		"confidence below zero":              {Question: "题目", Subject: "数学", RecognitionConfidence: float64Ptr(-0.01)},
		"confidence above one":               {Question: "题目", Subject: "数学", RecognitionConfidence: float64Ptr(1.01)},
		"geometry outside page":              {Question: "题目", StudentAnswer: "1", AnswerState: AnswerStatePresent, Subject: "数学", BBox: &BBox{X: .9, Y: .1, W: .2, H: .2}},
		"geometry with no area":              {Question: "题目", StudentAnswer: "1", AnswerState: AnswerStatePresent, Subject: "数学", BBox: &BBox{X: .1, Y: .1, W: 0, H: .2}},
		"blank cannot hide invalid geometry": {Question: "题目", AnswerState: AnswerStateBlank, Subject: "数学", BBox: &BBox{X: -.1, Y: .1, W: .2, H: .2}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := NormalizeRecognizedProblems("submission-invalid-evidence", []RecognizedQuestion{question}); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("err = %v, want ErrInvalidInput", err)
			}
		})
	}
}

func TestRecognizedQuestionsProblemAttemptSnapshot_ParentAndSiblingFacts(t *testing.T) {
	questions, err := NormalizeRecognizedProblems("submission-typed", []RecognizedQuestion{
		{ProblemID: "parent", ProblemKind: ProblemKindCompoundParent, Question: "公共题干", Subject: "数学"},
		{ProblemID: "child-1", ProblemKind: ProblemKindSubproblem, ParentProblemID: "parent", SubproblemNo: "1", Question: "第一问", StudentAnswer: "31", Subject: "数学"},
		{ProblemID: "child-2", ProblemKind: ProblemKindSubproblem, ParentProblemID: "parent", SubproblemNo: "2", Question: "第二问", StudentAnswer: "42", Subject: "数学"},
	})
	if err != nil {
		t.Fatal(err)
	}
	questions = FreezeRecognizedQuestionInputDigests(questions, "五年级下")
	questions[1].ConfirmedVersion = 1
	questions[2].ConfirmedVersion = 1
	questions[1].BBox = &BBox{X: .1, Y: .2, W: .3, H: .1}
	snapshot, err := RecognizedQuestionsProblemAttemptSnapshot("mingming", "submission-typed", questions, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Problems) != 3 || len(snapshot.Attempts) != 2 {
		t.Fatalf("compound parent must own no Attempt: %+v", snapshot)
	}
	if snapshot.Problems[0].ProblemKind != "compound_parent" || snapshot.Problems[1].ParentProblemID != questions[0].ProblemID {
		t.Fatalf("parent-child identity lost: %+v", snapshot.Problems)
	}
	if snapshot.Attempts[0].ProblemID != questions[1].ProblemID || snapshot.Attempts[0].AnswerRaw != "31" ||
		snapshot.Attempts[0].AnswerMarkdown != "31" || snapshot.Attempts[0].InputDigest == "" || snapshot.Attempts[0].BBox == nil {
		t.Fatalf("child-1 Attempt facts lost: %+v", snapshot.Attempts[0])
	}
	if snapshot.Attempts[1].ProblemID != questions[2].ProblemID || snapshot.Attempts[1].AttemptID == snapshot.Attempts[0].AttemptID {
		t.Fatalf("siblings must keep independent attempts: %+v", snapshot.Attempts)
	}
	restored, err := RecognizedQuestionsFromProblemAttemptSnapshot(snapshot)
	if err != nil {
		t.Fatalf("restore Problem/Attempt snapshot: %v", err)
	}
	for i := range questions {
		if restored[i].ProblemID != questions[i].ProblemID || restored[i].ParentProblemID != questions[i].ParentProblemID ||
			restored[i].AttemptID != questions[i].AttemptID || restored[i].ConfirmedVersion != questions[i].ConfirmedVersion ||
			restored[i].InputDigest != questions[i].InputDigest {
			t.Fatalf("server-owned facts changed across durable round-trip at %d:\n got=%#v\nwant=%#v", i, restored[i], questions[i])
		}
	}
}

func TestRecognizedQuestionsFromProblemAttemptSnapshot_DropsHistoricalFormatOnlyReasons(t *testing.T) {
	questions, err := NormalizeRecognizedProblems("submission-stale-format", []RecognizedQuestion{{
		Question: "4÷0.5=", Subject: "数学",
		StudentAnswer: "8", AnswerState: AnswerStatePresent,
		RecognitionConfidence: float64Ptr(0.99),
	}})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := RecognizedQuestionsProblemAttemptSnapshot(
		"mingming", "submission-stale-format", questions, 100,
	)
	if err != nil {
		t.Fatal(err)
	}
	// Persisted shape produced by the previous policy.
	snapshot.Problems[0].ConfirmationRequired = true
	snapshot.Problems[0].ConfirmationReasons = []string{string(OCRRiskDecimalPoint)}

	restored, err := RecognizedQuestionsFromProblemAttemptSnapshot(snapshot)
	if err != nil {
		t.Fatalf("restore historical Problem/Attempt snapshot: %v", err)
	}
	if restored[0].ConfirmationRequired || len(restored[0].ConfirmationReasons) != 0 {
		t.Fatalf("historical format-only reason survived re-evaluation: %#v", restored[0])
	}
}

func TestRecognizedQuestionsProblemAttemptSnapshot_UpgradesLegacyRunWithoutServerAttempt(t *testing.T) {
	snapshot, err := RecognizedQuestionsProblemAttemptSnapshot("mingming", "submission-legacy-run", []RecognizedQuestion{{
		ProblemID: "legacy-p1", AttemptID: "",
		Question: "1+1=", CanonicalMarkdown: "1+1=", Subject: "数学", AnswerState: AnswerStateBlank,
	}}, 100)
	if err != nil {
		t.Fatalf("legacy run upgrade: %v", err)
	}
	if len(snapshot.Problems) != 1 || len(snapshot.Attempts) != 1 {
		t.Fatalf("legacy run was not materialized: %+v", snapshot)
	}
	if snapshot.Problems[0].ProblemID != "legacy-p1" || snapshot.Attempts[0].ProblemID != "legacy-p1" ||
		snapshot.Attempts[0].AttemptID == "" || snapshot.Attempts[0].ConfirmedVersion != 0 || snapshot.Attempts[0].InputDigest != "" {
		t.Fatalf("legacy Problem identity must stay stable while its missing Attempt is minted: problems=%+v attempts=%+v", snapshot.Problems, snapshot.Attempts)
	}
}

func TestRecognizedQuestionsProblemAttemptSnapshot_RejectsPartiallyMintedLegacyIdentity(t *testing.T) {
	_, err := RecognizedQuestionsProblemAttemptSnapshot("mingming", "submission-partial-identity", []RecognizedQuestion{
		{
			ProblemID: "already-exposed-p1",
			Question:  "1+1=", CanonicalMarkdown: "1+1=", Subject: "数学", AnswerState: AnswerStateBlank,
		},
		{
			ProblemID: "",
			Question:  "2+2=", CanonicalMarkdown: "2+2=", Subject: "数学", AnswerState: AnswerStateBlank,
		},
	}, 100)
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("partially minted identity must fail closed instead of replacing an exposed problem_id: %v", err)
	}
}

func TestMergeAnchorGeometry_MatchesStableProblemIDNotSiblingOrder(t *testing.T) {
	canonical, err := NormalizeRecognizedProblems("job-anchor", []RecognizedQuestion{
		{Question: "第一题", StudentAnswer: "一"},
		{Question: "第二题", StudentAnswer: "二"},
	})
	if err != nil {
		t.Fatal(err)
	}
	firstBox := &BBox{X: .1, Y: .2, W: .3, H: .4}
	secondBox := &BBox{X: .5, Y: .6, W: .2, H: .1}
	anchored := []RecognizedQuestion{
		{ProblemID: canonical[1].ProblemID, BBox: secondBox},
		{ProblemID: canonical[0].ProblemID, BBox: firstBox},
	}
	got := mergeAnchorGeometry(canonical, anchored)
	if got[0].BBox == nil || *got[0].BBox != *firstBox || got[1].BBox == nil || *got[1].BBox != *secondBox {
		t.Fatalf("anchor geometry crossed sibling ids: %#v", got)
	}
}

func TestApplyGradingCorrections_RejectsUnknownOrDuplicateStableTarget(t *testing.T) {
	questions, err := NormalizeRecognizedProblems("job-correction", []RecognizedQuestion{{Question: "第一题"}})
	if err != nil {
		t.Fatal(err)
	}
	for name, corrections := range map[string][]GradingQuestionCorrection{
		"unknown id": {{ProblemID: "missing", Confirmed: true}},
		"duplicate target": {
			{ProblemID: questions[0].ProblemID, Confirmed: true},
			{ProblemID: questions[0].ProblemID, Confirmed: true},
		},
	} {
		t.Run(name, func(t *testing.T) {
			run := &gradingRun{questions: cloneRecognizedQuestions(questions)}
			err := applyAndValidateGradingConfirmation(run, ConfirmPhotoGradingInput{Corrections: corrections})
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("err = %v, want ErrInvalidInput", err)
			}
			if run.questions[0].ConfirmedVersion != 0 {
				t.Fatalf("rejected correction mutated confirmation: %#v", run.questions[0])
			}
		})
	}
}

func TestRecognitionSourceReadingsMatch_IndependentCompleteReview(t *testing.T) {
	makeRead := func(question, answer string) RecognizedQuestion {
		state := AnswerStatePresent
		if answer == "" {
			state = AnswerStateBlank
		}
		return RecognizedQuestion{Question: question, RawTranscription: question, StudentAnswer: answer, AnswerRawTranscription: answer, AnswerState: state, Subject: "数学"}
	}
	for _, tt := range []struct {
		name, read, answer, mode string
		wantQuestion, wantAnswer bool
	}{
		{"B actual full readings", sixNumberReviewSource, sixNumberStudentWork, k12.RecognitionLayoutManifestWithContentV1, true, true},
		{"old mode unchanged", sixNumberReviewSource, sixNumberStudentWork, "", false, true},
		{"changed digit", strings.Replace(sixNumberReviewSource, "23", "24", 1), sixNumberStudentWork, k12.RecognitionLayoutManifestWithContentV1, false, true},
		{"changed order", strings.Replace(sixNumberReviewSource, "5，6", "6，5", 1), sixNumberStudentWork, k12.RecognitionLayoutManifestWithContentV1, false, true},
		{"missing number", strings.Replace(sixNumberReviewSource, "14，", "", 1), sixNumberStudentWork, k12.RecognitionLayoutManifestWithContentV1, false, true},
		{"duplicate number", strings.Replace(sixNumberReviewSource, "14", "12", 1), sixNumberStudentWork, k12.RecognitionLayoutManifestWithContentV1, false, true},
		{"delete two", strings.Replace(sixNumberReviewSource, "划去数", "划去两个数", 1), sixNumberStudentWork, k12.RecognitionLayoutManifestWithContentV1, false, true},
		{"changed group count", strings.Replace(sixNumberReviewSource, "其中3个", "其中2个", 1), sixNumberStudentWork, k12.RecognitionLayoutManifestWithContentV1, false, true},
		{"changed multiplier", strings.Replace(sixNumberReviewSource, "2倍", "3倍", 1), sixNumberStudentWork, k12.RecognitionLayoutManifestWithContentV1, false, true},
		{"extra condition", sixNumberReviewSource + "剩下的数必须相邻。", sixNumberStudentWork, k12.RecognitionLayoutManifestWithContentV1, false, true},
		{"different answer process", sixNumberReviewSource, strings.Replace(sixNumberStudentWork, "42=18×2", "36=18×2", 1), k12.RecognitionLayoutManifestWithContentV1, true, false},
		{"changed ownership", sixNumberReviewSource, "", k12.RecognitionLayoutManifestWithContentV1, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			prior, review := makeRead(sixNumberInitialSource, sixNumberStudentWork), makeRead(tt.read, tt.answer)
			question, answer := RecognitionSourceReadingsMatchForInitialReadMode(prior, review, tt.mode)
			if question != tt.wantQuestion || answer != tt.wantAnswer {
				t.Fatalf("source match = (%t,%t), want (%t,%t)", question, answer, tt.wantQuestion, tt.wantAnswer)
			}
			if prior.RawTranscription != sixNumberInitialSource || review.RawTranscription != tt.read || prior.StudentAnswer != sixNumberStudentWork || review.StudentAnswer != tt.answer {
				t.Fatal("source bytes changed")
			}
		})
	}
	tests := []struct {
		name, oldQuestion, oldAnswer, newQuestion, newAnswer string
		question, answer                                     bool
	}{
		{"different numerator remains different", "5/7-1/5=", "14/35", "5/7-1/5=", "18/35", true, false},
		{"complete independent reading agrees with final fraction", "5/7-1/5=", `\(18/35\)`, "5/7-1/5=", `\(\frac{18}{35}\)`, true, true},
		{"omitted calculation completed while all prior facts remain", "鱼塘产量", "300÷6=50m\n50×2=100m\n答：225kg", "鱼塘产量", "300÷6=50m\n50×2=100m\n100×2.25=225kg\n答：225kg", true, true},
		{"same final answer cannot hide changed calculation", "鱼塘产量", "300÷6=60m\n答：225kg", "鱼塘产量", "300÷6=50m\n答：225kg", true, false},
		{"blank answer can match independently of missing printed glyph", "另外2个数的2倍", "", "另外2个数和的2倍", "", false, true},
		{"blank cannot replace visible answer", "题目", "225kg", "题目", "", true, false},
		{"no answer content match from empty prior", "题目", "", "题目", "1", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prior, reviewed := makeRead(tt.oldQuestion, tt.oldAnswer), makeRead(tt.newQuestion, tt.newAnswer)
			question, answer := RecognitionSourceReadingsMatch(prior, reviewed)
			if question != tt.question || answer != tt.answer {
				t.Fatalf("source match = (%t,%t), want (%t,%t)", question, answer, tt.question, tt.answer)
			}
			if prior.AnswerRawTranscription != tt.oldAnswer || reviewed.AnswerRawTranscription != tt.newAnswer {
				t.Fatal("original evidence changed")
			}
		})
	}
}

func TestRecognitionSourceReadingsMatch_FractionRatioGlyphRisk(t *testing.T) {
	question := RecognizedQuestion{
		Subject: "数学", AnswerState: AnswerStatePresent, RecognitionConfidence: float64Ptr(0.99),
		RawTranscription:             `把\(\frac{3}{4}:\frac{1}{2}\)化成最简单的整数比。`,
		AnswerRawTranscription:       `\(3:2\)`,
		EvidenceTranscriptions:       []string{`把\(\frac{3}{4}∶\frac{1}{2}\)化成最简单的整数比。`, `把\(\frac{3}{4}:\frac{1}{2}\)化成最简单的整数比。`},
		AnswerEvidenceTranscriptions: []string{"3∶2", `\(3:2\)`},
	}
	before, _ := json.Marshal(question)
	observed := NormalizeRecognizedQuestionForInitialReadMode(question, k12.RecognitionLayoutManifestWithContentV1)
	if observed.ConfirmationRequired {
		t.Fatalf("equivalent ratio glyphs became source risk: %v", observed.ConfirmationReasons)
	}
	after, _ := json.Marshal(question)
	if string(before) != string(after) {
		t.Fatal("source observation changed")
	}
}

func TestRecognitionSourceReadingsMatch_CompleteRatioWording(t *testing.T) {
	const source = `把 \(\frac{3}{4}:\frac{1}{2}\) 化成最简单的整数比。`
	const traditional = `把 \(\frac{3}{4}:\frac{1}{2}\) 化成最簡單的整數比。`
	makeRead := func(question, answer string) RecognizedQuestion {
		return RecognizedQuestion{Question: question, RawTranscription: question, Subject: "数学",
			AnswerState: AnswerStatePresent, StudentAnswer: answer, AnswerRawTranscription: answer}
	}
	for _, tt := range []struct {
		name, question, answer   string
		wantQuestion, wantAnswer bool
	}{
		{"complete simplified and traditional", traditional, `\(3:2\)`, true, true},
		{"plain numeric fractions and ratio glyph", "把 3/4∶1/2 化成最簡單的整數比。", "3:2", true, true},
		{"division remains a different operator", strings.Replace(traditional, ":", `\div`, 1), "3:2", false, true},
		{"changed fraction stays different", strings.Replace(traditional, "{3}", "{5}", 1), "3:2", false, true},
		{"reversed ratio stays different", `把 \(\frac{1}{2}:\frac{3}{4}\) 化成最簡單的整數比。`, "3:2", false, true},
		{"missing printed glyph is not completed", strings.TrimSuffix(traditional, "比。"), "3:2", false, true},
		{"additional source condition is not discarded", traditional + "必须先约分。", "3:2", false, true},
		{"incomplete fraction is not completed", strings.Replace(traditional, `\frac{1}{2}`, "1/?", 1), "3:2", false, true},
		{"nonratio source is outside fixed wording", strings.Replace(traditional, ":", "×", 1), "3:2", false, true},
		{"student answer difference remains", traditional, "2:3", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			prior, review := makeRead(source, "3:2"), makeRead(tt.question, tt.answer)
			beforePrior, _ := json.Marshal(prior)
			beforeReview, _ := json.Marshal(review)
			question, answer := RecognitionSourceReadingsMatchForInitialReadMode(prior, review, k12.RecognitionLayoutManifestWithContentV1)
			if question != tt.wantQuestion || answer != tt.wantAnswer {
				t.Fatalf("source match = (%t,%t), want (%t,%t)", question, answer, tt.wantQuestion, tt.wantAnswer)
			}
			afterPrior, _ := json.Marshal(prior)
			afterReview, _ := json.Marshal(review)
			if string(beforePrior) != string(afterPrior) || string(beforeReview) != string(afterReview) {
				t.Fatal("comparison changed original question or answer bytes")
			}
		})
	}
	// 两份题干均完整也不能用第三条冲突观察替代来源一致性。
	prior, review := makeRead(source, "3:2"), makeRead(traditional, "3:2")
	prior.EvidenceTranscriptions = []string{strings.Replace(source, ":", `\div`, 1)}
	if question, _ := RecognitionSourceReadingsMatchForInitialReadMode(prior, review, k12.RecognitionLayoutManifestWithContentV1); question {
		t.Fatal("fixed wording discarded a conflicting source observation")
	}
}

func TestRecognitionSourceReadingsMatch_CompleteAnswerFormatting(t *testing.T) {
	const q13Question = `一个数的\(\frac{3}{8}\)是24，求这个数？`
	const q13ReviewQuestion = `一个数的 \(\frac{3}{8}\) 是24，求这个数？`
	const q14Question = `8的\(\frac{1}{4}\)的\(\frac{4}{5}\)是多少？`
	const q14ReviewQuestion = `8的 \(\frac{1}{4}\) 的 \(\frac{4}{5}\) 是多少？`
	const q15Question = "一个周长是300米的长方形鱼塘，长是宽的2倍。如果每平方米产鱼2.25千克，一共产鱼多少千克？"
	const q13 = `24÷\(\frac{3}{8}\)＝24×\(\frac{8}{3}\)` + "\n＝64\n答：这个数是64。"
	const q13Review = `\(24\div\frac{3}{8}=24\times\frac{8}{3}\)` + "\n" + `\(=64\)` + "\n答：这个数是64。"
	const q14 = `8×\(\frac{1}{4}\)×\(\frac{4}{5}\)` + "\n" + `＝2×\(\frac{4}{5}\)` + "\n" +
		`＝\(\frac{8}{5}\)＝1\(\frac{3}{5}\)` + "\n" + `答：是1\(\frac{3}{5}\)。`
	const q14Review = `\(8\times\frac{1}{4}\times\frac{4}{5}\)` + "\n" + `\(=2\times\frac{4}{5}\)` + "\n" +
		`\(=\frac{8}{5}=1\frac{3}{5}\)` + "\n" + `答：是\(1\frac{3}{5}\)。`
	const q15 = `\(300\div2\div2=50\,(m)\)` + "\n" + `\(50\times2=100\,(m)\)` + "\n" +
		`\(50\times100=5000\,(m^2)\)` + "\n" + `\(5000\times2.25=11250\,(kg)\)` + "\n答：一共产鱼11250千克。"
	makeRead := func(question, answer string) RecognizedQuestion {
		return RecognizedQuestion{Question: question, RawTranscription: question, Subject: "数学",
			AnswerState: AnswerStatePresent, StudentAnswer: answer, AnswerRawTranscription: answer,
			RecognitionConfidence: float64Ptr(.99)}
	}
	for _, tt := range []struct {
		name, question, reviewQuestion, primary, review string
		wantAnswer                                      bool
	}{
		{"Q13 equal width and wrappers", q13Question, q13ReviewQuestion, q13, q13Review, true},
		{"Q14 equal width and wrappers", q14Question, q14ReviewQuestion, q14, q14Review, true},
		{"Q15 complete erroneous work formatting agrees", q15Question, q15Question, q15, strings.ReplaceAll(q15, "=", "＝"), true},
		{"Q16 complete erroneous work formatting agrees", sixNumberReviewSource, sixNumberReviewSource, sixNumberStudentWork, strings.ReplaceAll(sixNumberStudentWork, "=", "＝"), true},
		{"changed intermediate value", q14Question, q14ReviewQuestion, q14, strings.Replace(q14Review, "=2", "=3", 1), false},
		{"deleted calculation line", q14Question, q14ReviewQuestion, q14, strings.Replace(q14Review, `\(=2\times\frac{4}{5}\)`+"\n", "", 1), false},
		{"reordered calculation lines", q14Question, q14ReviewQuestion, q14, `\(=2\times\frac{4}{5}\)` + "\n" + `\(8\times\frac{1}{4}\times\frac{4}{5}\)` + "\n" + `\(=\frac{8}{5}=1\frac{3}{5}\)` + "\n" + `答：是\(1\frac{3}{5}\)。`, false},
		{"changed arithmetic operator", q13Question, q13ReviewQuestion, q13, strings.Replace(q13Review, `24\times`, `24\div`, 1), false},
		{"bare fraction differs from mixed number", q14Question, q14Question, `1\(\frac{3}{5}\)`, "13/5", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			prior, review := makeRead(tt.question, tt.primary), makeRead(tt.reviewQuestion, tt.review)
			beforePrior, _ := json.Marshal(prior)
			beforeReview, _ := json.Marshal(review)
			question, answer := RecognitionSourceReadingsMatch(prior, review)
			if !question || answer != tt.wantAnswer {
				t.Fatalf("source match = (%t,%t), want (true,%t)", question, answer, tt.wantAnswer)
			}
			combined := makeRead(tt.reviewQuestion, tt.review)
			combined.AnswerEvidenceTranscriptions = []string{tt.primary, tt.review}
			beforeCombined, _ := json.Marshal(combined)
			got := EvaluateOCRConfirmationRisk(combined)
			conflict := false
			for _, reason := range got.ConfirmationReasons {
				conflict = conflict || reason == OCRRiskEvidenceConflict
			}
			if conflict == tt.wantAnswer {
				t.Fatalf("evidence conflict = %t, want %t; reasons=%v", conflict, !tt.wantAnswer, got.ConfirmationReasons)
			}
			afterPrior, _ := json.Marshal(prior)
			afterReview, _ := json.Marshal(review)
			afterCombined, _ := json.Marshal(combined)
			if string(beforePrior) != string(afterPrior) || string(beforeReview) != string(afterReview) ||
				string(beforeCombined) != string(afterCombined) ||
				got.AnswerRawTranscription != tt.review || !reflect.DeepEqual(got.AnswerEvidenceTranscriptions, combined.AnswerEvidenceTranscriptions) {
				t.Fatal("comparison changed original source bytes")
			}
		})
	}
}
