package usecase

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/hexagon-codes/hexclaw/internal/elementarymath"
	"github.com/hexagon-codes/hexclaw/internal/mathtext"

	"github.com/hexagon-codes/hexclaw/scenarios/k12"
	k12storage "github.com/hexagon-codes/hexclaw/scenarios/k12/storage"
)

func TestGeometrySolvedRequestDoesNotJudgeUnclearWriting(t *testing.T) {
	req := PhotoGradeRequest{TaskIntent: PhotoTaskBlankWorksheet}
	q := RecognizedQuestion{RawTranscription: "5\n5", AnswerState: AnswerStateUnclear, ImageSourceContext: &k12.RecognitionImageSourceContextV1{
		Action: "solve", SourceComparisonPolicy: k12.RecognitionImageSourceComparisonPolicyV3,
		Recoveries: []k12.RecognitionImageSourceRecoveryV1{{Gap: k12.RecognitionImageSourceGapV1{Kind: "handwriting"}}}}}
	for _, ref := range []printedReference{{}, {question: "5\n5"}, {diagram: true, question: "5\n5"}} {
		if !ref.completesSolveRequest(req, q) {
			t.Fatal("full solution marked as unreadable due to handwriting")
		}
	}
	if (printedReference{question: "5"}).completesSolveRequest(req, q) {
		t.Fatal("partial solution marked as complete")
	}
	req.TaskIntent = PhotoTaskCompletedHomework
	if (printedReference{diagram: true}).completesSolveRequest(req, q) {
		t.Fatal("independent answer changed a grade")
	}
}

func TestGeometryLiteralLabelsRequireImageEvidence(t *testing.T) {
	q := unclearHandwritingQuestion()
	q.ProblemKind, q.PageAssetID = ProblemKindStandalone, "asset://geometry/page.png"
	q.SourceNumberPath, q.DisplayLabel = []string{"4"}, "4."
	q.SourceRegion = &k12.SourcePixelRegion{Width: 440, Height: 330}
	q.SourceWidth, q.SourceHeight = 440, 330
	q.OCRSignals = []string{"答题区域有覆盖痕迹，仅见零星笔迹，无法辨认是否留有有效作答。"}
	q.ImageSourceContext = &k12.RecognitionImageSourceContextV1{
		Action: "solve", Version: k12.RecognitionImageScopeVersionV1, SourceComparisonPolicy: k12.RecognitionImageSourceComparisonPolicyV3,
		ScopeDigest: "frozen", TargetIDs: []string{"t1"},
	}
	req := PhotoGradeRequest{TaskIntent: PhotoTaskBlankWorksheet, InitialReadMode: k12.RecognitionLayoutManifestWithContentV1,
		ImageScope: &k12.RecognitionImageScopeInputV1{Action: "solve", Version: k12.RecognitionImageScopeVersionV1,
			SourceComparisonPolicy: k12.RecognitionImageSourceComparisonPolicyV3, SolveInstructionPolicy: k12.RecognitionCurrentSolveInstruction}}
	for _, tc := range []struct {
		text, material string
		complete       bool
	}{
		{"5\n5", "", false},
		{"5\n5", "5\n5", false},
		{"5 cm\n5 cm", "", false},
		{"如图，求阴影部分的面积。\n5\n5", "", true},
		{"5\n5", "如图，求阴影部分的面积。", true},
	} {
		q.RawTranscription, q.CanonicalMarkdown, q.Question = tc.text, tc.text, tc.text
		q.EvidenceTranscriptions = []string{tc.text, tc.text}
		q.ImageSourceContext.Materials = nil
		if tc.material != "" {
			q.ImageSourceContext.Materials = []k12.RecognitionImageScopeDependencyV1{{ForOrders: []int{1}, Text: tc.material}}
		}
		if independentReferenceAnswerEligible(req, q) != tc.complete {
			t.Errorf("unexpected text-only reference decision with question %q and material %q", tc.text, tc.material)
		}
	}
}

func TestGeometryReviewedLabelsPreserveDistinctMeasurements(t *testing.T) {
	const initial = `{"format":"initial_read_compact_v1","sections":[],"conditions":[],"targets":[{"number":["4"],"label":"4.","section":null,"shared":[],"region":[97,18,861,407],"kind":"question","question":"5\n5","subject":"数学","answer_state":"unclear","student_answer":"","confidence":0.86,"risks":["右侧作答区域有覆盖和淡痕，无法确认淡痕是否为本题的有效手写答案。"],"answer_bbox":null,"ownership":"第4题图内斜线旁和图下尺寸线上的两个5均为印刷标注；右侧未见可确认归属的可辨手写。"}],"page_orientation":{"clockwise_degrees":0,"confidence":0.99},"scope":{"version":"image_scope_v1","source":"explicit","selected_orders":[1],"basis":"当前指令为“求阴影部分面积”，图中唯一可见的题目是带阴影图形的第4题。","dependencies":[],"excluded":[]}}`
	const review = `{"items":[{"target_id":"t1","kind":"question","recognition":{"question":"图中对角线标注\\(5\\)，底部尺寸线标注\\(5\\)。","subject":"数学","answer_state":"unclear","student_answer":"","recognition_confidence":0.99,"ocr_signals":["作答区域被覆盖，可见残留笔迹，但无法可靠辨认作答内容或确认是否有最终答案。"],"answer_bbox":null}}]}`
	const adjudication = `{"verification":{"question_complete_and_legible":true,"target_ownership_confirmed":true,"active_answer_complete":false},"final_answer":null,"items":[{"target_id":"t1","kind":"question","recognition":{"question":"\\(5\\)\n\\(5\\)","subject":"数学","answer_state":"unclear","student_answer":"","recognition_confidence":0.99,"ocr_signals":["The answer area is obscured by tape; the visible marks cannot be reliably transcribed or classified as active or cancelled."],"answer_bbox":null}}]}`
	target := k12.RecognitionLayoutTargetV2{TargetID: "target", ManifestOrder: 1, DisplayLabel: "4.", SourceNumberPath: []string{"4"}}
	region := k12.SourcePixelRegion{X: 33, Width: 925, Height: 434}
	in := k12.RecognitionImageScopeInputV1{Version: k12.RecognitionImageScopeVersionV1, MessageIntent: "求阴影部分面积", Action: "solve",
		SolveInstructionPolicy: k12.RecognitionCurrentSolveInstruction, SourceComparisonPolicy: k12.RecognitionImageSourceComparisonPolicyV3}
	plan := k12.RecognitionLayoutPlanV2{ScopeInput: &in, Scope: &k12.RecognitionImageScopeV1{SelectedOrders: []int{1}},
		Targets: []k12.RecognitionLayoutTargetV2{target}, ObservedTargets: []k12.RecognitionLayoutTargetV2{target}}
	check := func(a, b, c string) bool {
		pair, ok := worksheetTargetObservations(a, b, target, "t1")
		if !ok {
			return false
		}
		obs, err := k12.ParseRecognitionFinalAnswerResponseV1(c, region)
		if err != nil {
			t.Fatal(err)
		}
		var result struct {
			Items []worksheetReading `json:"items"`
		}
		if json.Unmarshal(obs.LegacyEnvelope, &result) != nil || len(result.Items) != 1 {
			t.Fatal("missing adjudication")
		}
		q := RecognizedQuestion{Subject: "数学", RawTranscription: pair[1].Recognition.Question,
			ImageSourceContext: &k12.RecognitionImageSourceContextV1{Action: "solve"}, PageAssetID: "asset://geometry/page.png", SourceRegion: &region, SourceWidth: 958, SourceHeight: 434}
		if !obs.TargetOwnershipConfirmed || !obs.QuestionCompleteAndLegible {
			return false
		}
		labels, valid := verifiedDiagramReference(&plan, q, append(pair, result.Items[0]))
		return valid && k12.RecognitionSourcePlainTextV1(labels) == "5\n5"
	}
	if !check(initial, review, adjudication) {
		t.Fatal("same position labels never reached the image solver")
	}
	extended := strings.Replace(review, `图中对角线标注\\(5\\)，底部尺寸线标注\\(5\\)。`, `图中阴影位于扇形内、内接四边形外。四边形从扇形顶点到圆弧的对角线标为 \\(5\\)，扇形下方的半径标为 \\(5\\)。`, 1)
	if extended == review || !check(initial, extended, adjudication) {
		t.Fatal("an independent diagram description obscured matching labels")
	}
	for _, observation := range []string{
		"图中对角线标注5，底部尺寸线标注5，题干被遮挡。",
		"图中对角线标注5，底部尺寸线标注5，单位为厘米。",
		"图中对角线标注5，底部尺寸线标注5，圆心角为六十度。",
		"图中对角线标注5，底部尺寸线标注5，求周长。",
		"图②中对角线标注5，底部尺寸线标注5。",
		"图5中底边标注5。",
		"图中标注5：5。",
	} {
		if check(initial, strings.Replace(review, `图中对角线标注\\(5\\)，底部尺寸线标注\\(5\\)。`, observation, 1), adjudication) {
			t.Errorf("unverified diagram condition accepted: %s", observation)
		}
	}
	for _, risk := range []string{"图右侧作答区被覆盖，无法确认是否有被遮住的手写内容。", "图形右侧的作答区被遮盖，残留笔迹不足以辨认有效作答。", "图右侧答题区域有覆盖和模糊痕迹，无法辨认有效手写答案。"} {
		if !answerAreaRiskOnly(risk) {
			t.Fatalf("position mistaken for diagram damage: %s", risk)
		}
	}
	for _, risk := range []string{"作答区被覆盖，图中有一处看不清", "手写笔迹压住了边长", "作答区域有遮挡，角的度数无法识别"} {
		if check(initial, strings.Replace(review, "作答区域被覆盖", risk, 1), adjudication) {
			t.Errorf("printed risk mistaken for handwriting: %s", risk)
		}
	}
	plain := strings.Replace(review, `图中对角线标注\\(5\\)，底部尺寸线标注\\(5\\)。`, `\\(5\\)\n\\(5\\)`, 1)
	pair, ok := worksheetTargetObservations(initial, plain, target, "t1")
	dep := k12.RecognitionImageScopeDependencyV1{Text: "5\n5", ForOrders: []int{1}, Region: k12.SourcePixelRegion{X: 163, Y: 20, Width: 269, Height: 289}}
	plan.Scope.Dependencies = []k12.RecognitionImageScopeDependencyV1{dep}
	q := RecognizedQuestion{PageAssetID: "asset://geometry/page.png", SourceRegion: &region, SourceWidth: 958, SourceHeight: 434, ImageSourceContext: &k12.RecognitionImageSourceContextV1{Action: "solve", Materials: []k12.RecognitionImageScopeDependencyV1{dep}}}
	if _, verified := verifiedDiagramReference(&plan, q, pair); !ok || !verified {
		t.Fatal("a repeated diagram was treated as a new condition")
	}
	q.ImageSourceContext.Recoveries = []k12.RecognitionImageSourceRecoveryV1{{Gap: k12.RecognitionImageSourceGapV1{Kind: "handwriting", Order: 1}}}
	if _, verified := verifiedDiagramReference(&plan, q, pair); !verified {
		t.Fatal("handwriting gap blocked the printed target")
	}
	q.ImageSourceContext.Recoveries[0].Gap.Kind = "condition"
	if _, verified := verifiedDiagramReference(&plan, q, pair); verified {
		t.Fatal("printed condition gap ignored")
	}
	q.ImageSourceContext.Recoveries = nil
	plan.Scope.Dependencies[0].Text = "55"
	if _, verified := verifiedDiagramReference(&plan, q, pair); verified {
		t.Fatal("two measurements merged across a line break")
	}
	plan.Scope.Dependencies = nil
	for _, change := range []string{"55", "5\\n6", "5cm\\n5", "5+5", "5"} {
		if check(strings.Replace(initial, `5\n5`, change, 1), review, adjudication) {
			t.Errorf("changed labels accepted: %q", change)
		}
	}
	if check(initial, strings.Replace(review, "作答区域被覆盖", "作答区域被覆盖，图中标注不清", 1), adjudication) ||
		check(initial, strings.Replace(review, "t1", "t2", 1), adjudication) ||
		check(initial, review, strings.Replace(adjudication, "legible\":true", "legible\":false", 1)) ||
		check(initial, review, strings.Replace(adjudication, "confirmed\":true", "confirmed\":false", 1)) {
		t.Fatal("uncertain source or wrong ownership was accepted")
	}
	for _, intent := range []string{"", "请批改作业", "不要求面积", "帮我看一下", "求第5题阴影面积", "求图②阴影面积"} {
		in.MessageIntent = intent
		if check(initial, review, adjudication) {
			t.Errorf("inferred missing goal: %q", intent)
		}
	}
	in.MessageIntent = "求阴影部分面积"
	plan.ObservedTargets = append(plan.ObservedTargets, target)
	if check(initial, review, adjudication) {
		t.Fatal("page-level goal applied to a selection")
	}
}

func worksheetTargetReadings(initial, reviewed string, target k12.RecognitionLayoutTargetV2, alias string, handwritingGap bool) ([]string, bool) {
	pair, ok := worksheetTargetObservations(initial, reviewed, target, alias)
	if !ok {
		return nil, false
	}
	return worksheetReferenceTexts(pair, handwritingGap)
}

func TestHandwritingGapCannotHideCorroboratedSurveyReference(t *testing.T) {
	q := unclearHandwritingQuestion()
	q.Question = "请根据抽样数据估计200人中每天阅读超过1小时的人数。"
	q.RawTranscription, q.CanonicalMarkdown = q.Question, q.Question
	q.EvidenceTranscriptions = []string{q.Question, q.Question}
	q.ImageSourceContext = &k12.RecognitionImageSourceContextV1{Version: k12.RecognitionImageScopeVersionV1, ScopeDigest: "frozen", SourceComparisonPolicy: k12.RecognitionImageSourceComparisonPolicyV3, Action: "grade", TargetIDs: []string{"t1"}, Recoveries: []k12.RecognitionImageSourceRecoveryV1{{Gap: k12.RecognitionImageSourceGapV1{Kind: "handwriting", Order: 1}}}}
	q.OCRSignals = []string{"答题区域有覆盖纸及淡痕，无法可靠辨认或确认其下是否存在本题的有效手写答案。"}
	req := PhotoGradeRequest{TaskIntent: PhotoTaskCompletedHomework, InitialReadMode: k12.RecognitionLayoutManifestWithContentV1}
	if !independentReferenceAnswerEligible(req, q) {
		t.Fatal("printed question lost with uncertain handwriting")
	}
	q.ImageSourceContext.Recoveries = nil
	q.AnswerState = AnswerStateUnclear
	q.OCRSignals = []string{"作答区有覆盖痕迹，隐约可见的笔迹无法可靠辨读，也无法确认是否仍为有效作答。"}
	if !independentReferenceAnswerEligible(req, q) {
		t.Fatal("optional handwriting gap changed two matching printed readings")
	}
	q.OCRSignals[0] += "印刷条件也被裁切。"
	if independentReferenceAnswerEligible(req, q) {
		t.Fatal("missing operand treated as handwriting")
	}
}

func TestWorksheetPrintedUnitsAndCroppedHandwrittenWork(t *testing.T) {
	const raw = "两人相距200 m。红红家到学校有多少米？"
	candidate := strings.Replace(raw, "200 m", `\(200\ \mathrm{m}\)`, 1)
	target := k12.RecognitionLayoutTargetV2{DisplayLabel: "（3）", SourceNumberPath: []string{"3"}}
	if !worksheetReadingAllowsReference(raw, []string{"题下手写算式被图像下缘截断，无法可靠转录。"}, true) ||
		worksheetReadingAllowsReference(raw, []string{"手写算式遮住了印刷条件"}, true) {
		t.Fatal("cropped handwriting confused with cropped printed condition")
	}
	for _, reading := range []string{candidate, strings.Replace(candidate, "{m}", "{km}", 1), strings.Replace(candidate, "200", "20", 1)} {
		if _, ok := corroboratedPrintedReference(candidate, target, []string{raw, reading, raw}, true); ok != (reading == candidate) {
			t.Errorf("wrong agreement for %s", reading)
		}
	}
}

func TestWorksheetReferenceRequiresTwoIndependentCompletePrintedReadings(t *testing.T) {
	const source = "小明2/3小时走了2千米，照这样的速度，他每小时行走多少千米？图示文字：1小时走了？km；1/3小时走了？km；2/3小时走了2km。" +
		"从上图看出：已知（ ）份是2千米，可以先求出这样的1份是多少，也就是2÷2=2×（ ）；再求这样的（ ）份是多少，也就是2×（ ）×3。" +
		"由此推算出：2÷(2/3)=2÷2×3=2×1/2×3=2×（1/2×3）=2×3/2=3（km）。推算过程中“2×1/2×3=2×（1/2×3）”的依据是（ ）。"
	reading := func(question, signal string) map[string]any {
		return map[string]any{"kind": "question", "recognition": map[string]any{"subject": "数学", "question": question, "ocr_signals": []string{signal}}}
	}
	initial, _ := json.Marshal(map[string]any{"targets": []any{map[string]any{"source_number_path": []string{"1"}, "initial_read": reading(source, "手写答案不清楚")}}})
	target := k12.RecognitionLayoutTargetV2{TargetID: "target", ManifestOrder: 1, DisplayLabel: "1.", SourceNumberPath: []string{"1"}}
	expected, ok := elementarymath.ParseTravelWorksheet(source)
	if !ok {
		t.Fatal("fixture did not identify every printed relationship")
	}
	// 只变更演算中的运算符，原始主问与用时、路程仍可独立核实。
	changedWork := reading(strings.Replace(source, "2÷2=2", "2×2=2", 1), "末尾笔迹不清")
	changedWork["target_id"] = "t1"
	work, _ := json.Marshal(map[string]any{"items": []any{changedWork}})
	check := func(review []byte, gap bool) (printedReference, bool) {
		readings, found := worksheetTargetReadings(string(initial), string(review), target, "t1", gap)
		if !found {
			return printedReference{}, false
		}
		return corroboratedPrintedReference(source, target, readings, true)
	}
	short, ok := check(work, true)
	main, _, _ := elementarymath.TravelQuestionPrefix(source)
	if !ok || short.question != main || short.worksheet != nil {
		t.Fatal("a disputed worked step changed the independently confirmed rate question")
	}
	prefix, _, _ := strings.Cut(source, "；再求")
	ref, ok := corroboratedPrintedReference(source, target, []string{source, prefix + "；再求"}, true)
	if !ok || ref.worksheet == nil || ref.worksheet.BlankCount != 2 || ref.question != prefix {
		t.Fatal("a matching unfinished next prompt hid the two complete blanks")
	}
	ref, ok = corroboratedPrintedReference(prefix+"；再求", target, []string{source, prefix + "；再求"}, false)
	if !ok || ref.worksheet == nil || ref.worksheet.BlankCount != 2 || ref.question != prefix {
		t.Fatal("selecting the truncated reread as the canonical source hid the complete blanks")
	}
	ref, ok = corroboratedPrintedReference(source, target, []string{source, prefix + "；另外增加6份"}, true)
	if !ok || ref.worksheet != nil || ref.question != main {
		t.Fatal("unexpected added conditions were trimmed as a matching prefix")
	}
	for _, note := range []string{"末尾“依据是”后的填空被图像下边缘截断，无法可靠辨认。", "目标下缘处的印刷内容及最后填空被图像裁切；该处可能还有主动手写内容。"} {
		before, safe := worksheetBeforeObscuredLastBlank(source, []string{note})
		if !safe || strings.Contains(before, "推算过程中") {
			t.Fatal("a cropped final prompt obscured the independent earlier blanks")
		}
		ref, ok = corroboratedPrintedReference(source, target, []string{source, before}, false)
		if !ok || ref.worksheet == nil || ref.worksheet.BlankCount != 4 || ref.worksheet.ReasonRequested {
			t.Fatal("incorrect extent for an obscured last prompt")
		}
		if _, safe = worksheetBeforeObscuredLastBlank(source, []string{note, "图上的路程也不清楚。"}); safe {
			t.Fatal("unreadable distance accepted because another risk concerned the last blank")
		}
	}
	before, safe := worksheetBeforeObscuredLastBlank(source, []string{"末尾依据处被遮挡，无法确定是否有填写内容。", "推算式末尾的数字及其是否为手写填入不清楚。"})
	if !safe || strings.Contains(before, "由此推算出") || !strings.Contains(before, "再求") {
		t.Fatal("a late annotation about the printed calculation should only restrict that calculation and its justification")
	}
	for _, tc := range []struct {
		name, question, signal, ref string
		ok                          bool
	}{
		{"printed dimensions affirmative", source, "题干、图示和单位均清晰可辨，最后一格的笔迹模糊", "t1", true},
		{"printed affirmative", source, "印刷题干清晰，只有最后一空的手写答案无法辨认。", "t1", true},
		{"mixed source", source, "题干清晰但主要条件看不清", "t1", false},
		{"handwriting only", "1. " + source, "未发现可辨认的填字", "t1", true},
		{"printed answer frame", source, "个别手写数字与印刷方框重叠", "t1", true},
		{"printed operand", source, "印刷数值受手写数字遮挡，无法确认", "t1", false},
		{"writing hides distance", source, "手写笔迹盖住了路程数字，无法确定是2千米还是7千米。", "t1", false},
		{"distance hidden by writing", source, "路程数字被手写笔迹遮住，无法确定是2千米还是7千米。", "t1", false},
		{"two unattributed values", source, "笔迹较乱，无法确定路程是2千米还是7千米。", "t1", false},
		{"Chinese quantity alternatives", source, "笔迹较乱，无法确定路程是两千米还是七千米。", "t1", false},
		{"different object after student observation", source, "手写答案模糊，无法确定路程是两千米还是7千米。", "t1", false},
		{"different object in one clause", source, "手写答案模糊且无法确定路程是两千米还是7千米。", "t1", false},
		{"distance as student's answer", source, "学生写的路程是两千米还是七千米，手写答案无法确认。", "t1", true},
		{"two handwritten Chinese values", source, "手写答案模糊，无法确定是两千米还是七千米。", "t1", true},
		{"quoted printed blank at crop edge", source, "底部“依据是（ ）。”处在裁切边缘，填空内容无法确认。", "t1", true},
		{"quoted blank and disputed distance", source, "底部“依据是（ ）。”处在裁切边缘，填空内容无法确认，无法确定路程是两或七千米。", "t1", false},
		{"quoted blank absent from the source", source, "底部“面积是（ ）。”处在裁切边缘，填空内容无法确认。", "t1", false},
		{"equivalent empty box", strings.Replace(source, "依据是（ ）", "依据是□", 1), "底部“依据是（ ）。”处在裁切边缘，填空内容无法确认。", "t1", true},
		{"two student values", source, "手写答案模糊，无法确定是2千米还是7千米。", "t1", true},
		{"printed risk", source, "题干和手写答案都缺损", "t1", false},
		{"different quantity", strings.Replace(source, "走了2千米", "走了4千米", 1), "手写答案模糊", "t1", false},
		{"other numbered question", "2. " + source, "笔迹不清", "t1", false},
		{"other target", source, "笔迹不清", "t2", false},
	} {
		read := reading(tc.question, tc.signal)
		read["target_id"] = tc.ref
		review, _ := json.Marshal(map[string]any{"items": []any{read}})
		actual, valid := check(review, true)
		if (valid && actual.worksheet != nil && *actual.worksheet == expected) != tc.ok {
			t.Errorf("%s: unexpected reference eligibility", tc.name)
		}
	}
	generic := reading(source, "最后一格边缘不够清楚")
	generic["target_id"] = "t1"
	uncertain, _ := json.Marshal(map[string]any{"items": []any{generic}})
	_, without := check(uncertain, false)
	_, with := check(uncertain, true)
	if without || !with {
		t.Fatal("generic observation lost its frozen handwriting scope")
	}
}

func TestPrintedReferenceTargetScope(t *testing.T) {
	const original = "一盒有24支铅笔，平均分给6人，每人几支？"
	target := k12.RecognitionLayoutTargetV2{TargetID: "second", ManifestOrder: 2, SourceNumberPath: []string{"3"}, DisplayLabel: "3."}
	entry := map[string]any{"kind": "question", "recognition": map[string]any{"subject": "数学", "question": original}}
	initial, _ := json.Marshal(map[string]any{"targets": []any{map[string]any{"source_number_path": []string{}}, map[string]any{"source_number_path": []string{"3"}, "initial_read": entry}}})
	entry["target_id"] = "t2"
	review, _ := json.Marshal(map[string]any{"items": []any{map[string]any{"kind": "non_question", "target_id": "t1"}, entry}})
	reads, ok := worksheetTargetReadings(string(initial), string(review), target, "t2", false)
	if !ok {
		t.Fatal("excluded title blocked target")
	}
	ref, ok := corroboratedPrintedReference(original, target, reads, true)
	if !ok || ref.question != original || ref.worksheet != nil {
		t.Fatal("source proof should admit a general math question")
	}
	if _, ok = corroboratedPrintedReference(original, target, append(reads, strings.Replace(original, "24", "25", 1)), true); ok {
		t.Fatal("disputed condition entered general solver")
	}
	const named = "王思远2/3小时走了2千米，照这样的速度，他每小时行走多少千米？"
	source := named + "图示文字：1小时走了？km。从上图看出：求这样的1份。"
	formatted := named + "\n1小时走了？km\n从上图看出：求这样的一1份。"
	ref, ok = corroboratedPrintedReference(source, target, []string{source, formatted}, true)
	if !ok || ref.question != source || ref.worksheet != nil {
		t.Fatal("named subject blocked a corroborated source from general solving")
	}
	if _, ok := corroboratedPrintedReference(source, target, []string{source, strings.ReplaceAll(formatted, "2千米", "3千米")}, true); ok {
		t.Fatal("conflicting printed values entered general solving")
	}
	for _, tc := range []struct {
		source string
		path   []string
		ok     bool
	}{
		{"2. 小明", []string{"1"}, false}, {"2、题目", []string{"2"}, true}, {"（2）将两圆放置", []string{"1", "（1）"}, false},
		{"（2）将两圆放置", []string{"1", "（2）"}, true}, {"1.（2）将两圆放置", []string{"1", "2"}, true},
		{"2.5千米", []string{"1"}, true}, {"(2)÷3", []string{"1"}, true},
	} {
		if printedNumberMatches(tc.source, tc.path) != tc.ok {
			t.Errorf("number: %q %v", tc.source, tc.path)
		}
	}
	for _, note := range []string{"末尾“依据是”后的填空区域受遮挡或不清晰，无法确认是否有可辨认的手写答案。", "末尾“依据是（ ）”处是否有可辨认的填字不确定；未将模糊痕迹转写。"} {
		if !worksheetSignalsAllowReference([]string{note}, false) {
			t.Errorf("answer-slot clauses lost their scope: %s", note)
		}
	}
	if worksheetSignalsAllowReference([]string{"笔迹不清，整页左侧缺损"}, true) {
		t.Fatal("page defect interpreted as handwriting")
	}
}

func TestReferenceObservationMustTraceToSameSuccessfulSource(t *testing.T) {
	source := k12.ModelPhysicalInvocation{
		AgentName: "tutor", JobID: "job", PhysicalInvocationID: "original", ParentInvocationID: "initial",
		Stage: k12.GradingStageRecognizing, Status: k12.ModelInvocationSucceeded,
		PhysicalUnit: "layout_adjudicate_0001", CandidateExactSetDigest: "sha256:" + strings.Repeat("b", 64),
		RequestDigest: "sha256:" + strings.Repeat("a", 64), ResultDigest: "sha256:" + strings.Repeat("f", 64),
	}
	copy := source
	copy.PhysicalInvocationID, copy.ParentInvocationID, copy.ReusedFromPhysicalInvocationID = "copy", "next", source.PhysicalInvocationID
	if !referenceObservationConfirmed(copy, []k12.ModelPhysicalInvocation{source, copy}) || referenceObservationConfirmed(copy, nil) {
		t.Fatal("a reused observation needs the original receipt")
	}
	for _, change := range []func(*k12.ModelPhysicalInvocation){
		func(r *k12.ModelPhysicalInvocation) { r.JobID = "other" },
		func(r *k12.ModelPhysicalInvocation) { r.AgentName = "another" },
		func(r *k12.ModelPhysicalInvocation) { r.Status = k12.ModelInvocationOutcomeUnknown },
		func(r *k12.ModelPhysicalInvocation) { r.PhysicalUnit = "layout_review_batch_0001" },
		func(r *k12.ModelPhysicalInvocation) { r.ResultDigest = "sha256:" + strings.Repeat("d", 64) },
		func(r *k12.ModelPhysicalInvocation) { r.CandidateExactSetDigest = "different" },
		func(r *k12.ModelPhysicalInvocation) { r.ReusedFromPhysicalInvocationID = copy.PhysicalInvocationID },
	} {
		invalid := source
		change(&invalid)
		if referenceObservationConfirmed(copy, []k12.ModelPhysicalInvocation{invalid, copy}) {
			t.Fatal("unverified evidence was treated as a successful source")
		}
	}
}

func TestWorksheetFollowingWorkNeverProvesExtraConditions(t *testing.T) {
	const main = "小星3/5小时走了3千米，照这样的速度，他每小时走多少千米？"
	const tail = "从上图看出：已知（ ）份是3千米。由此推算出：3÷3×5。"
	const note = "底部填空的笔迹不完整，后续作答被裁切。"
	reading := func(q, signal string) worksheetReading {
		var r worksheetReading
		r.Recognition.Question, r.Recognition.Confidence = q, .97
		if signal != "" {
			r.Recognition.Signals = []string{signal}
		}
		return r
	}
	for _, tc := range []struct {
		text, note string
		want       bool
	}{
		{main, note, true},
		{main, "The bottom fill-in is clipped.", true},
		{main, "Part of the fill-in blanks is cropped.", true},
		{main, "Fill-in overlaps the distance unit.", false},
		{main, "题目下方有带空格的印刷讲解，不能确定是否属于本题作答。", true},
		{main + "另一问如何计算？", note, false},
		{main, note + "距离的单位可能有误。", false},
		{main, "下方填空处另有条件。", false},
		{main, "手写模糊。", false},
		{strings.Replace(main, "3千米", "8千米", 1), note, false},
		{"已知如图，求线段长度？", note, false},
	} {
		got, ok := verifiedWorksheetMain(main, []worksheetReading{reading(main+tail, ""), reading(main, note)}, reading(tc.text, tc.note), false)
		if ok != tc.want || ok && got != main {
			t.Errorf("unexpected proof: %q %q, got %q %v", tc.text, tc.note, got, ok)
		}
	}
}

func TestWorksheetMainRequiresCleanConfirmationWhenReviewScopeIsUnclear(t *testing.T) {
	const main = "小青用2小时走了6千米，按相同的速度，她每小时走多少千米？"
	var reads [3]worksheetReading
	for i := range reads {
		reads[i].Recognition.Question = main
		reads[i].Recognition.Confidence = .98
	}
	reads[0].Recognition.Question += "从上图看出：已知（ ）份。由此推算出：6÷2。"
	for _, tc := range []struct {
		risk          string
		legible, want bool
	}{
		{"附加讲解可能被裁切", true, true},
		{"后续说明超出裁片范围", true, true},
		{"首句和后续说明均被裁切", true, false},
		{"附加讲解可能被裁切", false, false},
		{"第一句话的时间数字被遮住了", true, false},
		{"最上面一行的数字完全看不清", true, false},
		{"未能看清", true, false},
		{"距离单位被裁切", true, false},
	} {
		reads[1].Recognition.Signals = []string{tc.risk}
		if _, ok := verifiedWorksheetMain(main, reads[:2], reads[2], tc.legible); ok != tc.want {
			t.Errorf("unexpected confirmation for %q", tc.risk)
		}
	}
	reads[1].Recognition.Signals = nil
	if _, ok := verifiedWorksheetMain(main, reads[:2], reads[2], false); ok {
		t.Fatal("unexplained illegibility must not affirm the main question")
	}
}

func TestWorksheetMainNeedsTwoIndependentClearReads(t *testing.T) {
	const main = "小青用2小时走了6千米，按相同的速度，她每小时走多少千米？"
	var first, review, adjudication worksheetReading
	first.Recognition.Question = main + "从上图看出：已知（ ）份。由此推算出：6÷2。"
	first.Recognition.Signals = []string{"末尾填空手写模糊"}
	first.Recognition.Confidence = .81
	review.Recognition.Question = main
	review.Recognition.Signals = []string{"题干下方的手写填空有遮挡"}
	review.Recognition.Confidence = .97
	adjudication.Recognition.Question = main
	adjudication.Recognition.Confidence = .98
	for _, tc := range []struct {
		firstRisk        string
		reviewConfidence float64
		want             bool
	}{
		{"末尾填空手写模糊", .97, true},
		{"末尾填空手写模糊", .82, false},
		{"末尾填空遮挡题干", .97, false},
		{"主问下方还有路程条件", .97, false},
		{"", .97, false},
	} {
		first.Recognition.Signals = []string{tc.firstRisk}
		review.Recognition.Confidence = tc.reviewConfidence
		if _, ok := verifiedWorksheetMain(main, []worksheetReading{first, review}, adjudication, true); ok != tc.want {
			t.Fatalf("unexpected source proof for %q, review %g", tc.firstRisk, tc.reviewConfidence)
		}
	}
}

func TestPrintedSlotWritingRiskPreservesOnlyKnownSource(t *testing.T) {
	for _, tc := range []struct {
		note string
		want bool
	}{
		{"印刷填空处有手写内容；最后一个填空区域受遮挡，答案字迹不清。", true},
		{"印刷填空处有手写内容；题干单位被遮挡，答案字迹不清。", false},
		{"印刷填空处被笔迹遮挡，距离为5米或8米。", false},
	} {
		if worksheetSignalsAllowReference([]string{tc.note}, false) != tc.want {
			t.Errorf("unexpected risk attribution: %s", tc.note)
		}
	}
}

func TestTravelReferencePreservesAllCorroboratedWorksheetQuestions(t *testing.T) {
	const main = "小宁3/5小时走了6千米，按相同的速度，她每小时走多少千米？"
	const diagram = "1小时走了？km；1/5小时走了？km；3/5小时走了6km。"
	const blanks = "从上图看出：已知（ ）份是6千米，可以先求出这样的1份是多少，也就是6÷3；再求这样的（ ）份是多少。"
	const chain = "由此推算出：6÷3×5=6×1/3×5=6×(1/3×5)"
	const reason = "（km）。推算过程中把后两个因数先乘的依据是（ ）。"
	full := main + diagram + blanks + chain + "=10" + reason
	short := main + diagram + blanks + chain + reason
	confirmedDiagram := main + "\n" + diagram
	confirmedBlanks := confirmedDiagram + "\n" + blanks
	if contract := travelReportTargets(full); !strings.Contains(contract, "2 fill-in values") || !strings.Contains(contract, "justification") {
		t.Fatalf("missing printed worksheet targets: %q", contract)
	}
	withFraction := strings.Replace(full, "也就是6÷3；", `也就是6÷3=6×\frac{\square}{3}；`, 1)
	if contract := travelReportTargets(withFraction); !strings.Contains(contract, "3 fill-in values") {
		t.Fatalf("an empty numerator is one additional target: %q", contract)
	}
	if travelReportTargets(main+diagram) != "" || strings.Contains(travelReportTargets(confirmedBlanks), "justification") {
		t.Fatal("instructions included targets absent from the verified source")
	}
	const quote = "推算过程中“6×1/3×5＝6×(1/3×5)”的依据是（ ）。"
	quotedA := diagram + blanks + chain + "（km）。" + quote
	quotedB := strings.Replace(quotedA, "份是6千米", "份是8千米", 1)
	travel, _ := elementarymath.ParseUniformTravelProblem(main)
	preserved := corroboratedTravelSource(main, []string{main + quotedA, main + quotedB}, []string{quotedA, quotedB}, travel)
	if preserved != confirmedDiagram+"\n"+quote {
		t.Fatalf("independent printed equation lost or conflicting condition accepted: %s", preserved)
	}
	for _, tc := range []struct{ name, read, want string }{
		{"equivalent final calculation", full, full},
		{"wrapped heading", strings.Replace(short, "由此推算出", "由此推\n算出", 1), short},
		{"different operator", strings.Replace(full, "6÷3；", "6×3；", 1), confirmedDiagram},
		{"different condition", strings.Replace(full, "份是6千米", "份是8千米", 1), confirmedDiagram},
		{"different unit", strings.Replace(full, "（km）", "（m）", 1), confirmedBlanks},
		{"incorrect additional calculation", strings.Replace(full, "=10", "=12", 1), confirmedBlanks},
		{"missing reason", strings.Split(short, "推算过程中")[0], confirmedBlanks + "\n" + chain + "（km）。"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := RecognizedQuestion{RawTranscription: short, EvidenceTranscriptions: []string{short, tc.read}}
			got, ok := verifiedLeadingTravelQuestion(q)
			if !ok || got != tc.want {
				t.Fatalf("reference = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIndependentReferenceLatestAnswerOnlyObservation(t *testing.T) {
	raw, err := os.ReadFile("testdata/scoped-reference-adjudication.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Question        RecognizedQuestion `json:"question"`
		InitialReadMode string             `json:"initial_read_mode"`
		Physical        struct {
			Content string `json:"result_content"`
		} `json:"physical"`
	}
	if err = json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	var response struct {
		Items []struct {
			Recognition struct {
				Question   string   `json:"question"`
				OCRSignals []string `json:"ocr_signals"`
			} `json:"recognition"`
		} `json:"items"`
	}
	if err = json.Unmarshal([]byte(fixture.Physical.Content), &response); err != nil || len(response.Items) != 1 {
		t.Fatalf("invalid observed response: %v", err)
	}
	request := PhotoGradeRequest{InitialReadMode: fixture.InitialReadMode}
	if independentReferenceAnswerEligible(request, fixture.Question) {
		t.Fatal("older mixed printed risk unexpectedly passed")
	}
	current := cloneRecognizedQuestions([]RecognizedQuestion{fixture.Question})[0]
	current.OCRSignals = response.Items[0].Recognition.OCRSignals
	current.EvidenceTranscriptions = append(current.EvidenceTranscriptions, response.Items[0].Recognition.Question)
	if !independentReferenceAnswerEligible(request, current) {
		t.Fatalf("latest answer-only observation blocked reference: printed_conflict=%t signals=%q", questionEvidenceTranscriptionsConflictForInitialReadMode(current, request.InitialReadMode), current.OCRSignals)
	}
	for _, scenario := range []string{
		"latest clear question", "question denied", "ownership denied", "changed distance", "printed risk", "missing handwriting scope",
		"answer frame occluded", "typed handwriting gap", "frame belongs to another slot", "frame and printed damage", "frame and mixed handwriting note", "frame and changed unit",
	} {
		t.Run(scenario, func(t *testing.T) {
			q := cloneRecognizedQuestions([]RecognizedQuestion{fixture.Question})[0]
			before, _ := json.Marshal(q)
			var envelope map[string]any
			if decodeErr := json.Unmarshal([]byte(fixture.Physical.Content), &envelope); decodeErr != nil {
				t.Fatal(decodeErr)
			}
			verification := envelope["verification"].(map[string]any)
			observed := envelope["items"].([]any)[0].(map[string]any)["recognition"].(map[string]any)
			if strings.Contains(scenario, "frame") || scenario == "typed handwriting gap" {
				verification["question_complete_and_legible"] = false
				observed["ocr_signals"] = []string{"末尾“的依据是”后的印刷填空左边界部分被遮挡，空内手写笔画无法辨认。"}
			}
			switch scenario {
			case "question denied":
				verification["question_complete_and_legible"] = false
			case "ownership denied":
				verification["target_ownership_confirmed"] = false
			case "changed distance":
				prior := observed["question"].(string)
				observed["question"] = strings.Replace(prior, "走了2千米", "走了3千米", 1)
				if observed["question"] == prior {
					t.Fatal("distance fixture did not change")
				}
			case "printed risk":
				observed["ocr_signals"] = []string{"印刷题干条件被遮挡，不能核实距离。"}
			case "missing handwriting scope":
				q.ImageSourceContext.Recoveries = nil
				before, _ = json.Marshal(q)
			case "typed handwriting gap":
				observed["ocr_signals"] = []string{"source_gap_handwriting"}
			case "frame belongs to another slot":
				observed["ocr_signals"] = []string{"末尾“应写的单位”后的填空框被遮挡。"}
			case "frame and printed damage":
				observed["ocr_signals"] = append(observed["ocr_signals"].([]string), "起始数量条件缺失。")
			case "frame and mixed handwriting note":
				observed["ocr_signals"] = []string{"末尾“的依据是”后的印刷填空左边界部分被遮挡，空内手写笔画和题面原有乘号无法辨认。"}
			case "frame and changed unit":
				prior := observed["question"].(string)
				observed["question"] = strings.Replace(prior, "走了2千米", "走了2米", 1)
				if observed["question"] == prior {
					t.Fatal("unit fixture did not change")
				}
			}
			payload, encodeErr := json.Marshal(envelope)
			if encodeErr != nil {
				t.Fatal(encodeErr)
			}
			want := scenario == "latest clear question" || scenario == "answer frame occluded" || scenario == "typed handwriting gap"
			if question, got := independentReferenceFromAdjudication(request, q, string(payload)); got != want || question != "" {
				t.Fatalf("reference eligibility=%t", got)
			}
			after, _ := json.Marshal(q)
			if !bytes.Equal(before, after) {
				t.Fatal("frozen recognition observation changed")
			}
		})
	}
}

func TestParentGuidePreservesUnclearAnswerObservation(t *testing.T) {
	question := RecognizedQuestion{
		Question: "已用总容量的2/5，对应4.8 TB，求总容量。", Subject: "数学",
		AnswerState: AnswerStateUnclear, StudentAnswer: "?/5×2 1",
		AnswerRawTranscription: "[截断不清]/5×2\n1",
	}
	request := photoItemGradeRequest(PhotoGradeRequest{AgentName: "tutor", Grade: "五年级上"}, question)
	request.StudentAnswer = ""
	guide := (Deps{}).parentTeachingGuideRequest(t.Context(), request, SolveHomeworkResult{Solution: "答案：12 TB"}, GradeOutcome{})
	if guide.ObservedAnswerState != AnswerStateUnclear || guide.ObservedStudentAnswer != question.AnswerRawTranscription || guide.StudentAnswer != "" {
		t.Fatalf("independent solve lost original observation: %+v", guide)
	}
	// 新提示事实仍由冻结原题重建，不改变旧操作请求的序列化身份。
	before, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	request.ObservedAnswerState, request.ObservedStudentAnswer = "", ""
	after, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("observation projection changed durable request identity")
	}
}

func TestIndependentSharedReferenceUsesPrintedEvidence(t *testing.T) {
	const local = "先求一份是多少，再求总容量是多少。\n列式：________"
	const shared = "3. 用不同方法解题。\n已用空间是总容量的2/5，已知用了4.8 TB。\n示意图：已用空间、剩余空间"
	const sharedSuffix = "已用空间是总容量的2/5，已知用了4.8 TB。\n示意图：已用空间、剩余空间"
	const sharedUnits = "本题用 TB 表示容量。"
	const handwritten = "第二个括号内的笔迹无法可靠辨认，也无法确定是否已经擦除。"
	confidence := .99
	req := PhotoGradeRequest{InitialReadMode: k12.RecognitionLayoutManifestWithContentV1}
	for _, tc := range []struct {
		name, printed, risk  string
		answerComplete, deny bool
		mutate               func(*RecognizedQuestion)
	}{
		{name: "current target only", printed: local},
		{name: "complete shared repeat", printed: shared + "\n" + local},
		{name: "partial shared repeat and complete answer", printed: sharedSuffix + "\n" + local, answerComplete: true},
		{name: "multiple frozen materials", printed: sharedSuffix + "\n" + sharedUnits + "\n" + local, mutate: func(q *RecognizedQuestion) {
			q.ImageSourceContext.Materials = append(q.ImageSourceContext.Materials, k12.RecognitionImageScopeDependencyV1{Text: sharedUnits, ForOrders: []int{1, 3}})
		}},
		{name: "handwriting wording", printed: local, risk: handwritten},
		{name: "blank observation", printed: local, mutate: func(q *RecognizedQuestion) { q.AnswerState = AnswerStateBlank }},
		{name: "printed source not legible", printed: local, deny: true},
		{name: "target not owned", printed: local, deny: true},
		{name: "shared material without current question", printed: sharedSuffix, deny: true},
		{name: "extra unfrozen material", printed: sharedSuffix + "\n" + sharedUnits + "\n" + local, deny: true},
		{name: "changed shared number", printed: strings.Replace(sharedSuffix, "4.8", "5.8", 1) + "\n" + local, deny: true},
		{name: "changed shared unit", printed: strings.Replace(sharedSuffix, "TB", "GB", 1) + "\n" + local, deny: true},
		{name: "changed operation", printed: strings.Replace(sharedSuffix, "2/5", "2×5", 1) + "\n" + local, deny: true},
		{name: "different subquestion", printed: "（2）" + local, deny: true},
		{name: "different printed request", printed: strings.Replace(local, "总容量", "剩余容量", 1), deny: true},
		{name: "unresolved printed note", printed: local, risk: "印刷题干的条件被遮挡。", deny: true},
		{name: "unattributed unit alternatives", printed: local, risk: "可能是4.8 TB或5.8 TB。", deny: true},
		{name: "prior printed note", printed: local, deny: true, mutate: func(q *RecognizedQuestion) {
			q.OCRSignals = []string{"手写模糊，且题面的条件无法确认。"}
		}},
		{name: "prior reading disagrees", printed: local, deny: true, mutate: func(q *RecognizedQuestion) {
			q.EvidenceTranscriptions[0] = strings.Replace(q.EvidenceTranscriptions[0], "4.8", "5.8", 1)
		}},
		{name: "partial repeat in prior reading", printed: local, deny: true, mutate: func(q *RecognizedQuestion) {
			q.EvidenceTranscriptions[0] = sharedSuffix + "\n" + local
		}},
		{name: "frozen recognition confidence below threshold", printed: local, deny: true, mutate: func(q *RecognizedQuestion) {
			low := .80
			q.RecognitionConfidence = &low
		}},
		{name: "typed printed gap", printed: local, deny: true, mutate: func(q *RecognizedQuestion) {
			q.ImageSourceContext.Recoveries = []k12.RecognitionImageSourceRecoveryV1{{Gap: k12.RecognitionImageSourceGapV1{Kind: "printed"}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := RecognizedQuestion{
				Subject: "数学", ProblemKind: ProblemKindStandalone, SourceNumberPath: []string{"3", "1"},
				SourceRegion:     &k12.SourcePixelRegion{Width: 800, Height: 400},
				RawTranscription: local, CanonicalMarkdown: local, RecognitionConfidence: &confidence,
				EvidenceTranscriptions: []string{shared + "\n" + local, local},
				AnswerState:            AnswerStatePresent, StudentAnswer: "1/5", AnswerRawTranscription: "1/5",
				OCRSignals: []string{"末尾分数的分子附近有标记遮挡。"},
				ImageSourceContext: &k12.RecognitionImageSourceContextV1{
					Version: k12.RecognitionImageScopeVersionV1, ScopeDigest: "frozen-plan", TargetIDs: []string{"subquestion-1"},
					Materials: []k12.RecognitionImageScopeDependencyV1{{Text: shared, ForOrders: []int{1, 2}}},
				},
			}
			if tc.mutate != nil {
				tc.mutate(&q)
			}
			before, _ := json.Marshal(q)
			var signals []string
			if tc.risk != "" {
				signals = []string{tc.risk}
			}
			payload, err := json.Marshal(map[string]any{
				"verification": map[string]any{"target_ownership_confirmed": tc.name != "target not owned", "active_answer_complete": tc.answerComplete, "question_complete_and_legible": tc.name != "printed source not legible"},
				"items": []any{map[string]any{"target_id": "t1", "kind": "question", "recognition": map[string]any{
					"question": tc.printed, "subject": "数学", "answer_state": "present", "student_answer": "1/5", "recognition_confidence": .99, "ocr_signals": signals, "answer_bbox": nil,
				}}}, "final_answer": nil,
			})
			if err != nil {
				t.Fatal(err)
			}
			if source, eligible := independentReferenceFromAdjudication(req, q, string(payload)); eligible == tc.deny || source != "" {
				t.Fatalf("reference eligible=%t, projected source=%q", eligible, source)
			}
			after, _ := json.Marshal(q)
			if !bytes.Equal(before, after) {
				t.Fatal("reference decision changed the frozen assessment input")
			}
		})
	}
}

func TestVerifiedLeadingTravelQuestionKeepsIndependentConditions(t *testing.T) {
	const primary = "小宁3/4小时步行了6千米，按相同的速度，她每小时步行多少千米？"
	const tail = "图示：1小时步行多少千米？先求一份，再求整段。"
	for _, tc := range []struct {
		name, latest string
		want         bool
	}{
		{"different worked example", "4." + primary + "\n1小时……后半部裁切", true},
		{"changed printed quantity", strings.Replace(primary, "6千米", "5千米", 1) + tail, false},
		{"changed requested unit", strings.Replace(primary, "多少千米", "多少米", 1) + tail, false},
		{"changed instruction", strings.Replace(primary, "按相同的速度", "速度改变后", 1) + tail, false},
		{"no independent primary", "根据下图回答，步行多少千米？" + tail, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := RecognizedQuestion{RawTranscription: primary + tail, SourceNumberPath: []string{"4"}, DisplayLabel: "4.",
				EvidenceTranscriptions: []string{primary + tail, "4. " + primary + tail, tc.latest}}
			question, ok := verifiedLeadingTravelQuestion(q)
			if ok != tc.want || ok && question != primary {
				t.Fatalf("independent source=%q, eligible=%t", question, ok)
			}
		})
	}
}

func TestOwnDiagramLayoutKeepsIndependentReferenceEligible(t *testing.T) {
	data, err := os.ReadFile("testdata/scoped-reference-own-diagram.json")
	if err != nil {
		t.Fatal(err)
	}
	var original RecognizedQuestion
	if err := json.Unmarshal(data, &original); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"same quantities", "changed distance", "changed unit", "changed time", "changed operation", "split number", "split decimal", "missing scope"} {
		t.Run(scenario, func(t *testing.T) {
			q := cloneRecognizedQuestions([]RecognizedQuestion{original})[0]
			switch scenario {
			case "changed distance":
				q.EvidenceTranscriptions[0] = strings.Replace(q.EvidenceTranscriptions[0], "小时走了2 km", "小时走了3 km", 1)
			case "changed unit":
				q.EvidenceTranscriptions[0] = strings.Replace(q.EvidenceTranscriptions[0], "小时走了2 km", "小时走了2 m", 1)
			case "changed time":
				q.EvidenceTranscriptions[0] = strings.Replace(q.EvidenceTranscriptions[0], "1小时走了？km", "2小时走了？km", 1)
			case "changed operation":
				q.EvidenceTranscriptions[0] = strings.Replace(q.EvidenceTranscriptions[0], `2\div2`, `2\times2`, 1)
			case "split number":
				for _, view := range []*string{&q.Question, &q.RawTranscription, &q.CanonicalMarkdown, &q.EvidenceTranscriptions[1]} {
					*view = strings.Replace(*view, "1小时走了？km", "12小时走了？km", 1)
				}
				q.EvidenceTranscriptions[0] = strings.Replace(q.EvidenceTranscriptions[0], "1小时走了？km", "1 2小时走了？km", 1)
			case "split decimal":
				for _, view := range []*string{&q.Question, &q.RawTranscription, &q.CanonicalMarkdown, &q.EvidenceTranscriptions[1]} {
					*view = strings.Replace(*view, "1小时走了？km", "1.2小时走了？km", 1)
				}
				q.EvidenceTranscriptions[0] = strings.Replace(q.EvidenceTranscriptions[0], "1小时走了？km", "1 . 2小时走了？km", 1)
			case "missing scope":
				q.ImageSourceContext = nil
			}
			before, _ := json.Marshal(q)
			got := independentReferenceAnswerEligible(PhotoGradeRequest{InitialReadMode: k12.RecognitionLayoutManifestWithContentV1}, q)
			if want := scenario == "same quantities"; got != want {
				t.Fatalf("printed diagram reference eligibility = %t, want %t", got, want)
			}
			after, _ := json.Marshal(q)
			if string(before) != string(after) {
				t.Fatal("reference eligibility changed the frozen source observation")
			}
		})
	}
}

func TestOwnDiagramRowBoundaryPreservesDifferentNumbers(t *testing.T) {
	for _, tc := range []struct{ name, initial, review string }{
		{"integer boundary", "图示：\n1\n2米\n3米\n求总长。", "图示：\n12米\n3米\n求总长。"},
		{"decimal boundary", "图示：\n1.\n2米\n3米\n求总长。", "图示：\n1.2米\n3米\n求总长。"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := RecognizedQuestion{Subject: "数学", Question: tc.review, RawTranscription: tc.review,
				CanonicalMarkdown: tc.review, AnswerState: AnswerStateBlank, RecognitionConfidence: float64Ptr(.99),
				EvidenceTranscriptions: []string{tc.initial, tc.review},
				ImageSourceContext: &k12.RecognitionImageSourceContextV1{Version: k12.RecognitionImageScopeVersionV1,
					Action: "solve", ScopeDigest: "frozen-page", TargetIDs: []string{"target-1"}}}
			before, _ := json.Marshal(q)
			normalized := EvaluateOCRConfirmationRiskForInitialReadMode(q, k12.RecognitionLayoutManifestWithContentV1)
			if !normalized.ConfirmationRequired || !slices.Contains(normalized.ConfirmationReasons, OCRRiskEvidenceConflict) {
				t.Fatal("diagram projection erased a numeric token boundary")
			}
			if independentReferenceAnswerEligible(PhotoGradeRequest{InitialReadMode: k12.RecognitionLayoutManifestWithContentV1}, q) {
				t.Fatal("different printed numbers became eligible for an independent reference")
			}
			after, _ := json.Marshal(q)
			if !bytes.Equal(before, after) {
				t.Fatal("source comparison changed the frozen observation")
			}
		})
	}
}

func TestScopedPrintedNumberDifferenceKeepsIndependentReferenceEligible(t *testing.T) {
	observedJSON, err := os.ReadFile("testdata/scoped-reference-printed-q1.json")
	if err != nil {
		t.Fatal(err)
	}
	var observed RecognizedQuestion
	if err := json.Unmarshal(observedJSON, &observed); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"", k12.RecognitionLayoutManifestWithContentV1} {
		if !independentReferenceAnswerEligible(PhotoGradeRequest{InitialReadMode: mode}, observed) {
			t.Fatalf("actual printed source lost its reference answer: mode=%q canonical=%t confidence=%v conflict=%t normalized=%v", mode, CanonicalMarkdownValid(observed.CanonicalMarkdown), observed.RecognitionConfidence, questionEvidenceTranscriptionsConflictForInitialReadMode(observed, mode), NormalizeRecognizedQuestionForInitialReadMode(observed, mode).ConfirmationReasons)
		}
	}
	shared := "一个硬盘，已用空间是总容量的2/5，正好用了4.8 TB。"
	q := unclearHandwritingQuestion()
	q.Question, q.RawTranscription, q.CanonicalMarkdown = "（1）先求一份是多少，再求总容量是多少。", "（1）先求一份是多少，再求总容量是多少。", "（1）先求一份是多少，再求总容量是多少。"
	q.SourceNumberPath = []string{"3", "(1)"}
	q.EvidenceTranscriptions = []string{shared + "\n先求一份是多少，再求总容量是多少。", q.RawTranscription}
	q.AnswerEvidenceTranscriptions = []string{"1/5", "2/5"}
	q.ConfirmationReasons = []OCRRiskReason{OCRRiskEvidenceConflict}
	q.ImageSourceContext = &k12.RecognitionImageSourceContextV1{Version: k12.RecognitionImageScopeVersionV1, Action: "grade", ScopeDigest: "sha256:" + strings.Repeat("a", 64), TargetIDs: []string{"target-1"}, Materials: []k12.RecognitionImageScopeDependencyV1{{ForOrders: []int{1}, Region: k12.SourcePixelRegion{Width: 100, Height: 100}, Text: shared}}}
	before, _ := json.Marshal(q)
	if !independentReferenceAnswerEligible(PhotoGradeRequest{}, q) {
		t.Fatal("a paired printed label difference blocked a reference answer")
	}
	request := photoItemGradeRequest(PhotoGradeRequest{}, q)
	if !strings.Contains(request.Problem, shared) || !strings.Contains(request.Problem, "ALL required reference answers") || strings.Contains(request.SourceProblem, "Current question and answer requirements") || !strings.Contains(request.SourceProblem, shared) {
		t.Fatal("current answer requirements or plain source projection were lost")
	}
	after, _ := json.Marshal(q)
	if string(before) != string(after) {
		t.Fatal("source comparison changed observations")
	}
	other := q
	other.SourceNumberPath = []string{"3", "(2)"}
	if independentReferenceAnswerEligible(PhotoGradeRequest{}, other) {
		t.Fatal("another printed number borrowed the reference eligibility")
	}
	q.RawTranscription, q.CanonicalMarkdown = "(1)+2=", "(1)+2="
	q.EvidenceTranscriptions = []string{shared + "\n+2=", q.RawTranscription}
	if independentReferenceAnswerEligible(PhotoGradeRequest{}, q) {
		t.Fatal("a mathematical operand was removed as a printed number")
	}
	q.SourceNumberPath = []string{"3", "(2)"}
	q.Question = "根据数量关系：( )=( )×2/5。"
	q.RawTranscription = `根据数量关系：\\((\\quad)= (\\quad)\\times\\frac{2}{5}\\)。`
	q.CanonicalMarkdown = q.Question
	q.EvidenceTranscriptions = []string{shared + "\n根据数量关系：（ ）=（ ）×2/5。列式：", q.RawTranscription}
	if !independentReferenceAnswerEligible(PhotoGradeRequest{}, q) {
		t.Fatalf("equivalent empty slots and a printed calculation label blocked the reference: current=%q initial=%q", mathtext.PlainMarkdownText(mathEmptyPrintedSlot.ReplaceAllString(q.RawTranscription, "()")), mathtext.PlainMarkdownText(q.EvidenceTranscriptions[0]))
	}
	q.EvidenceTranscriptions[0] = shared + "\n根据数量关系：（ ）=（ ）×3/5。列式："
	if independentReferenceAnswerEligible(PhotoGradeRequest{}, q) {
		t.Fatal("a changed fraction was treated as an empty-slot formatting difference")
	}
	for _, annotation := range []string{"图示：已用空间，剩余空间，共？TB。", "图中：已用空间，剩余空间，共？TB。", "图示：已用空间，剩余空间，共？GB。", "图中：已用空间，剩余空间，共？GB。", "图示：剩余空间大于已用空间。", "图示：已用空间4.8 TB，剩余空间7.2 TB。"} {
		diagram := unclearHandwritingQuestion()
		diagram.ImageSourceContext = q.ImageSourceContext
		diagram.Question = shared + "\n先求一份是多少，再求总容量是多少。"
		diagram.RawTranscription = shared + "\n" + annotation + "\n先求一份是多少，再求总容量是多少。"
		diagram.CanonicalMarkdown = diagram.RawTranscription
		diagram.EvidenceTranscriptions = []string{diagram.Question, diagram.RawTranscription}
		diagram.ConfirmationReasons = []OCRRiskReason{OCRRiskEvidenceConflict}
		want := annotation == "图示：已用空间，剩余空间，共？TB。" || annotation == "图中：已用空间，剩余空间，共？TB。"
		if got := independentReferenceAnswerEligible(PhotoGradeRequest{}, diagram); got != want {
			t.Fatalf("diagram labels must retain unit and condition differences: annotation=%q eligible=%t want=%t", annotation, got, want)
		}
	}
	for _, separator := range []string{"\n", ""} {
		diagram := unclearHandwritingQuestion()
		contextCopy := *q.ImageSourceContext
		contextCopy.Materials = []k12.RecognitionImageScopeDependencyV1{{Text: "用不同的知识解决问题，想一想这些方法之间有什么联系。\n" + shared}}
		diagram.ImageSourceContext = &contextCopy
		diagram.Question = "先求一份是多少，再求总容量是多少。"
		diagram.RawTranscription = shared + separator + "图示：已用空间，剩余空间，共？TB。" + separator + diagram.Question
		diagram.CanonicalMarkdown = diagram.RawTranscription
		diagram.EvidenceTranscriptions = []string{contextCopy.Materials[0].Text + "\n" + diagram.Question, diagram.RawTranscription}
		diagram.ConfirmationReasons = []OCRRiskReason{OCRRiskEvidenceConflict}
		if !independentReferenceAnswerEligible(PhotoGradeRequest{}, diagram) {
			t.Fatalf("a complete frozen material suffix and its labels must remain equivalent: separator=%q", separator)
		}
		diagram.EvidenceTranscriptions[0] = strings.Replace(diagram.EvidenceTranscriptions[0], "4.8 TB", "4.9 TB", 1)
		if independentReferenceAnswerEligible(PhotoGradeRequest{}, diagram) {
			t.Fatal("a different shared quantity borrowed the frozen material")
		}
	}
}

func TestUnclearQuantitySourceRetainsReferenceEligibilityAfterRestore(t *testing.T) {
	for _, name := range []string{"unclear_quantity_source.json", "unclear_quantity_source_with_readings.json", "unclear_work_line_source.json"} {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile("testdata/" + name)
			if err != nil {
				t.Fatal(err)
			}
			var q RecognizedQuestion
			if err = json.Unmarshal(raw, &q); err != nil {
				t.Fatal(err)
			}
			before, _ := json.Marshal(q)
			if !independentReferenceAnswerEligible(PhotoGradeRequest{}, q) {
				t.Fatal("high-confidence printed quantity relation with handwriting-only damage must retain its independent reference answer")
			}
			after, _ := json.Marshal(q)
			if string(before) != string(after) {
				t.Fatal("reference eligibility changed recognized source facts")
			}
		})
	}
}

func TestSharedWorksheetAnswerRiskDoesNotAuthorizePrintedChanges(t *testing.T) {
	const stem = "每组占全部的几分之几？\n列式：________"
	const note = "最后一个分数的分母附近有覆盖标记，部分笔画受遮挡。"
	const slot = "填表：()=()×3/8"
	for _, tc := range []struct {
		name, text, signal string
		deny               bool
	}{
		{"written fraction", stem, note, false},
		{"tentative handwritten value", slot, "第二个括号内的手写数字上部被标记遮挡，暂读为4。", false},
		{"source fraction", slot, note, true},
		{"printed risk", stem, note + "印刷条件也缺失。", true},
		{"no writing evidence", stem, note, true},
		{"conflicting print", stem, note, true},
		{"other target", stem, note, true},
		{"mixed gap", stem, note, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := unclearHandwritingQuestion()
			q.SourceNumberPath = []string{"6", "(1)"}
			q.RawTranscription, q.CanonicalMarkdown, q.Question = tc.text, tc.text, tc.text
			q.EvidenceTranscriptions = []string{tc.text, tc.text}
			q.AnswerState = AnswerStatePresent
			q.AnswerRawTranscription, q.StudentAnswer = "2÷8=1/4", "2÷8=1/4"
			q.AnswerEvidenceTranscriptions = []string{"2÷8=1/4", "2÷8=1/4"}
			q.OCRSignals = []string{tc.signal}
			q.ImageSourceContext = &k12.RecognitionImageSourceContextV1{
				Version: k12.RecognitionImageScopeVersionV1, ScopeDigest: "scope", TargetIDs: []string{"local"},
				SourceComparisonPolicy: k12.RecognitionImageSourceComparisonPolicyV3,
				Materials:              []k12.RecognitionImageScopeDependencyV1{{Text: "八名同学每两人一组。", ForOrders: []int{1, 2}}},
				Recoveries:             []k12.RecognitionImageSourceRecoveryV1{{Gap: k12.RecognitionImageSourceGapV1{Kind: "handwriting", Order: 1}}},
			}
			switch tc.name {
			case "no writing evidence":
				q.AnswerEvidenceTranscriptions = nil
			case "conflicting print":
				q.EvidenceTranscriptions[1] = "一共有几组？"
			case "other target":
				q.ImageSourceContext.Recoveries[0].Gap.Order = 3
			case "mixed gap":
				q.ImageSourceContext.Recoveries[0].Gap.Kind = "printed"
			}
			before, _ := json.Marshal(q)
			if independentReferenceAnswerEligible(PhotoGradeRequest{InitialReadMode: k12.RecognitionLayoutManifestWithContentV1}, q) == tc.deny {
				t.Fatalf("unexpected decision for %s", tc.name)
			}
			after, _ := json.Marshal(q)
			if string(before) != string(after) {
				t.Fatal("reference changed the observation")
			}
		})
	}
}

func unclearHandwritingQuestion() RecognizedQuestion {
	return RecognizedQuestion{
		Question: "4.5×2=", RawTranscription: "4.5×2=", CanonicalMarkdown: "4.5×2=",
		Subject: "数学", AnswerState: AnswerStateUnclear,
		AnswerRawTranscription: "[不清]", RecognitionConfidence: float64Ptr(.99),
		EvidenceTranscriptions:       []string{"4.5×2=", "4.5×2="},
		AnswerEvidenceTranscriptions: []string{"[不清]", "[不清]"},
		OCRSignals:                   []string{"unclear_handwriting"},
	}
}

func TestUnclearHandwritingStillProvidesIndependentAnswerWithoutJudgment(t *testing.T) {
	for _, source := range []string{"independent readings", "restored handwriting-only risk"} {
		t.Run(source, func(t *testing.T) {
			ctx := context.Background()
			solver := &itemResumeSolver{calls: map[string]int{}, solutions: map[string]string{"4.5×2=": "4.5×2=9\n答案：9"}}
			grader := &itemResumeGrader{calls: map[string]int{}}
			q := unclearHandwritingQuestion()
			if source == "restored handwriting-only risk" {
				q.AnswerState = AnswerStatePresent
				q.StudentAnswer, q.AnswerRawTranscription, q.AnswerCanonicalMarkdown = "?/5×2\n1", "?/5×2\n1", "?/5×2\n1"
				q.EvidenceTranscriptions, q.AnswerEvidenceTranscriptions = nil, nil
				q.OCRSignals = []string{"第一个括号内手写分数的分子被裁切，无法可靠辨认，以 ? 保留；其余手写内容可辨。"}
				q.ConfirmationReasons = []OCRRiskReason{OCRRiskLowConfidence}
			}
			o := newItemResumeOrchestrator(t, t.TempDir(), []RecognizedQuestion{q}, solver, grader)
			jobID := runItemResumeJobToAssessing(t, o, "unclear-independent-answer")
			run := o.lookup(jobID)
			job, err := o.deps.GetGradingJob(ctx, run.agentName, jobID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = o.autoFreezeRecognition(ctx, run, job); err != nil {
				t.Fatal(err)
			}
			if _, err = o.RunGradingJob(ctx, jobID); err != nil {
				t.Fatal(err)
			}
			waitForStage(t, o.deps, run.agentName, jobID, k12.GradingStageCompleted)
			items, err := o.deps.Records.ListGradingAssessmentItems(ctx, run.agentName, jobID)
			if err != nil || len(items) != 1 {
				t.Fatalf("receipts=%+v err=%v", items, err)
			}
			r := items[0]
			var item PhotoGradeItem
			if err = json.Unmarshal([]byte(r.ResultJSON), &item); err != nil {
				t.Fatal(err)
			}
			if r.Status != k12.GradingAssessmentAnswerUnclear || item.Status != PhotoAnswerUnclear ||
				item.ParentGuide == nil || item.ParentGuide.Answer != "9" || len(item.ParentGuide.FullSolutionSteps) == 0 {
				t.Fatalf("清楚题干必须提供独立答案和完整讲法，同时保留未判: %+v", item)
			}
			if r.SolveInvocationID == "" || r.ParentGuideInvocationID == "" || r.GradeInvocationID != "" ||
				r.ProjectionCreated || r.ProjectionRecordID != "" || grader.callCount("4.5×2=") != 0 || solver.callCount("4.5×2=") != 1 {
				t.Fatalf("未判题只能求解一次，禁止学生判分和学习副作用: %+v", r)
			}
			if err = r.ValidateTerminalParentGuideReference(); err != nil {
				t.Fatal(err)
			}
			frozen, err := json.Marshal(item.Recognized)
			if err != nil {
				t.Fatal(err)
			}
			scope := k12storage.TutorConversationKey("desktop", "", "reference")
			ref := k12storage.TutorContextRef{OwnerScope: DefaultLocalOwnerScope, AgentName: run.agentName, ConversationKey: scope, MessageID: "original", Kind: "source", JobID: jobID, ProblemID: r.ProblemID, InputRevision: r.InputRevision, ResultDigest: r.ResultDigest, QuestionJSON: string(frozen)}
			if err := o.deps.Records.SaveTutorSourceRefs(ctx, []k12storage.TutorContextRef{ref}); err != nil {
				t.Fatal(err)
			}
			follow, err := o.deps.ResolveTutorFollowup(ctx, TutorFollowupInput{OwnerScope: ref.OwnerScope, AgentName: ref.AgentName, ConversationKey: scope, MessageID: "question", ReplyTo: ref.MessageID, Query: "这题换个讲法"})
			if err != nil || follow.Kind != TutorFollowupQuestion || !strings.Contains(follow.Directive, `"answer":"9"`) || strings.Contains(follow.Directive, "StudentAnswer") {
				t.Fatalf("reference-only explanation: %s, %v", follow.Kind, err)
			}
			bad := r
			bad.GradeInvocationID = "unexpected-grade"
			if err = bad.Validate(); err == nil {
				t.Fatal("未判题不得引用学生判分")
			}
			bad = r
			bad.ParentGuideInvocationID = ""
			if err = bad.ValidateTerminalParentGuideReference(); err == nil {
				t.Fatal("独立答案必须同时有讲题凭据")
			}
			// 历史未判回执没有新增求解/讲法，仍保持同题身份并可只读重放。
			old := r
			old.SolveInvocationID, old.ParentGuideInvocationID = "", ""
			item.ParentGuide, item.Solve = nil, SolveHomeworkResult{}
			raw, _ := json.Marshal(gradingAssessmentCanonicalResult(item))
			old.ResultJSON, old.ResultDigest = string(raw), modelInvocationDigest(raw)
			if _, err = replayGradingAssessmentItem(item.Recognized, old); err != nil {
				t.Fatalf("旧未判回执不应失效: %v", err)
			}
		})
	}
}

func TestUnclearReferenceAnswerDoesNotGuessPrintedFactsOrPracticeMatch(t *testing.T) {
	for _, scenario := range []string{"clear", "cropped handwriting", "restored handwriting-only risk", "mixed printed damage", "printed conflict", "low confidence", "missing confidence", "missing condition", "unmatched practice"} {
		t.Run(scenario, func(t *testing.T) {
			solver := &itemResumeSolver{calls: map[string]int{}, solutions: map[string]string{"4.5×2=": "4.5×2=9\n答案：9"}}
			grader := &itemResumeGrader{calls: map[string]int{}}
			o := newItemResumeOrchestrator(t, t.TempDir(), nil, solver, grader)
			q := unclearHandwritingQuestion()
			req := PhotoGradeRequest{AgentName: "mingming", Grade: "五年级上", SourceUncertaintyFinalized: true}
			switch scenario {
			case "cropped handwriting":
				q.OCRSignals = []string{"第一个括号内手写分数的分子被裁切，无法可靠辨认；分母5及其后的×2可读。", "evidence_conflict"}
				q.ConfirmationReasons = []OCRRiskReason{OCRRiskLowConfidence, OCRRiskEvidenceConflict, OCRRiskUnclearHandwriting}
			case "restored handwriting-only risk":
				q.AnswerState = AnswerStatePresent
				q.StudentAnswer, q.AnswerRawTranscription, q.AnswerCanonicalMarkdown = "?/5×2\n1", "?/5×2\n1", "?/5×2\n1"
				q.EvidenceTranscriptions, q.AnswerEvidenceTranscriptions = nil, nil
				q.OCRSignals = []string{"第一个括号内手写分数的分子被裁切，无法可靠辨认，以 ? 保留；其余手写内容可辨。"}
				q.ConfirmationReasons = []OCRRiskReason{OCRRiskLowConfidence}
			case "mixed printed damage":
				q.OCRSignals = []string{"手写笔迹和印刷题干的分子均被裁切。"}
			case "printed conflict":
				q.EvidenceTranscriptions[1] = "4.5÷2="
			case "low confidence":
				q.RecognitionConfidence = float64Ptr(.60)
			case "missing confidence":
				q.RecognitionConfidence = nil
			case "missing condition":
				q.parentSourceUnclear = true
			case "unmatched practice":
				req.PracticeReferences = []PracticeGradingReference{{ItemID: "another-item"}}
			}
			item, err := o.deps.assessPhotoItem(context.Background(), req, PhotoModeGrade, q)
			if err != nil {
				t.Fatal(err)
			}
			wantAnswer := scenario == "clear" || scenario == "cropped handwriting" || scenario == "restored handwriting-only risk" || scenario == "unmatched practice"
			if item.Status != PhotoAnswerUnclear || (item.ParentGuide != nil) != wantAnswer ||
				grader.callCount("4.5×2=") != 0 || (solver.callCount("4.5×2=") > 0) != wantAnswer {
				t.Fatalf("题干与学生作答风险必须分离，不能猜条件或判学生答案: %+v", item)
			}
		})
	}
}
