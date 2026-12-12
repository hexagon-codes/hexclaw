package k12

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"reflect"
	"strings"
	"testing"
)

func TestGeometryCurrentGoalCanSupplyOnlyMissingInstruction(t *testing.T) {
	const raw = `{"format":"initial_read_compact_v1","targets":[{"kind":"question","subject":"数学","question":"5\n5"}],"scope":{"version":"image_scope_v1","source":"explicit","selected_orders":[1],"basis":"本图所求","dependencies":[],"excluded":[],"gaps":[{"order":1,"kind":"instruction","before":"","after":""}]}}`
	input := RecognitionImageScopeInputV1{Version: RecognitionImageScopeVersionV1, SourceComparisonPolicy: RecognitionImageSourceComparisonPolicyV3, SolveInstructionPolicy: RecognitionCurrentSolveInstruction, Action: "solve", MessageIntent: "这是一道小学六年级题，求阴影部分面积，帮我详解清楚"}
	for _, v := range []string{raw, strings.Replace(raw, "instruction", "condition", 1), strings.Replace(raw, `"before":""`, `"before":"已知"`, 1), strings.Replace(raw, `5\n5`, "5+5=", 1), strings.Replace(raw, `"order":1`, `"order":2`, 1)} {
		got, err := RecognitionImageScopeForInputV1(v, &input)
		if err != nil || (len(got.Gaps) == 0) != (v == raw) {
			t.Fatalf("goal changed the wrong gap: %#v %v", got, err)
		}
	}
	for _, intent := range []string{"", "请解答", "不要求面积", "请批改"} {
		input.MessageIntent = intent
		if s, err := RecognitionImageScopeForInputV1(raw, &input); err != nil || len(s.Gaps) != 1 {
			t.Fatal("inferred a missing instruction")
		}
	}
	numbered := strings.Replace(raw, `"kind":"question"`, `"kind":"question","number":["4"],"label":"4."`, 1)
	for _, tc := range []struct {
		message       string
		goal, applies bool
	}{
		{"不要批改，只求阴影部分面积", true, true},
		{"不需要批改，求阴影部分面积", true, true},
		{"不求面积，只批改", false, false},
		{"不是求面积，帮我批改", false, false},
		{"请按要求批改阴影部分面积这道题", false, false},
		{"求第4题的阴影面积", true, true},
		{"求第四题的阴影面积", true, true},
		{"求这一题的阴影面积", true, true},
		{"求第5题的阴影面积", true, false},
		{"求第十四题的阴影面积", true, false},
		{"图②中阴影面积是多少", true, false},
	} {
		input.MessageIntent = tc.message
		scope, err := RecognitionImageScopeForInputV1(numbered, &input)
		if err != nil || ExplicitDiagramGoal(tc.message) != tc.goal || (len(scope.Gaps) == 0) != tc.applies {
			t.Errorf("unexpected diagram goal or scope for %q: %v", tc.message, err)
		}
	}
}

func TestGeometrySelfReferenceRequiresCompleteCoverage(t *testing.T) {
	const raw = `{"format":"initial_read_compact_v1","targets":[{"region":[7,7,887,446],"kind":"question","subject":"数学"}],"scope":{"version":"image_scope_v1","source":"inferred","selected_orders":[1],"basis":"单题","dependencies":[{"for_orders":[1],"region":{"x":610,"y":163,"width":272,"height":286},"text":""}],"excluded":[]}}`
	input := &RecognitionImageScopeInputV1{Version: RecognitionImageScopeVersionV1, SourceComparisonPolicy: RecognitionImageSourceComparisonPolicyV3}
	for _, v := range []string{raw, strings.Replace(raw, "272", "300", 1), strings.Replace(raw, `"text":""`, `"text":"半径"`, 1), strings.Replace(raw, `,"text":""`, "", 1), strings.Replace(raw, `"for_orders":[1]`, `"for_orders":[1,2]`, 1), strings.Replace(raw, `"height":286`, `"height":0`, 1)} {
		s, err := RecognitionImageScopeForInputV1(v, input)
		if err != nil || s.Dependencies == nil || (len(s.Dependencies) == 0) != (v == raw) {
			t.Errorf("scope %s: %#v %v", v, s, err)
		}
	}
	legacy, err := ParseRecognitionImageScopeV1(raw)
	if err != nil || len(legacy.Dependencies) != 1 {
		t.Fatal("old scope changed")
	}
}

func TestRecognitionScopeOptionalGapsSurvivePlanRoundTrip(t *testing.T) {
	const fields = `"version":"image_scope_v1","source":"explicit","selected_orders":[12],"basis":"只解第12题","dependencies":[],"excluded":[]`
	parse := func(fields string) *RecognitionImageScopeV1 {
		t.Helper()
		scope, err := ParseRecognitionImageScopeV1(`{"scope":{` + fields + `}}`)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(scope)
		if err != nil {
			t.Fatal(err)
		}
		var stored RecognitionImageScopeV1
		if err := json.Unmarshal(raw, &stored); err != nil || !reflect.DeepEqual(*scope, stored) {
			t.Fatalf("accepted scope changed during persistence: before=%#v after=%#v err=%v", *scope, stored, err)
		}
		return scope
	}
	omitted := parse(fields)
	empty := parse(fields + `,"gaps":[]`)
	if !reflect.DeepEqual(omitted, empty) || empty.Dependencies == nil || empty.Excluded == nil {
		t.Fatal("optional empty gaps differ or required arrays lost their representation")
	}
	gap := RecognitionImageSourceGapV1{Order: 12, Kind: "handwriting", Before: "填", After: "千米"}
	observed := parse(fields + `,"gaps":[{"order":12,"kind":"handwriting","before":"填","after":"千米"}]`)
	if len(observed.Gaps) != 1 || observed.Gaps[0] != gap || reflect.DeepEqual(empty, parse(strings.Replace(fields, "[12]", "[11]", 1))) {
		t.Fatal("a real source gap or a different selection lost its identity")
	}
}

func TestSharedGroupKeepsPageEdgesOnlyForCompleteShortPage(t *testing.T) {
	for _, tc := range []struct {
		name, policy   string
		height         int
		partial, whole bool
	}{
		{"two labels on scaled preview", RecognitionSharedReviewWholeGroup, 416, false, true},
		{"only one selected", RecognitionSharedReviewWholeGroup, 416, true, false},
		{"legacy plan", RecognitionSharedReviewSingleView, 416, false, false},
		{"tall worksheet", RecognitionSharedReviewWholeGroup, 1120, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var page bytes.Buffer
			if err := png.Encode(&page, image.NewRGBA(image.Rect(0, 0, 966, tc.height))); err != nil {
				t.Fatal(err)
			}
			input := RecognitionLayoutPlanInputV2{PagePNG: page.Bytes(), Manifest: RecognitionLayoutManifestSuccessV2{InvocationID: "page", ResultDigest: "sha256:" + strings.Repeat("a", 64)},
				Targets: []RecognitionLayoutManifestTargetV2{
					{ManifestRef: "manifest_0001", ManifestOrder: 1, Region: SourcePixelRegion{X: 24, Y: 253, Width: 501, Height: 57}},
					{ManifestRef: "manifest_0002", ManifestOrder: 2, Region: SourcePixelRegion{X: 24, Y: 288, Width: 498, Height: 59}},
				},
				RecognitionFormat: RecognitionLayoutCompactV4, InitialReadMode: RecognitionLayoutManifestWithContentV1, EnableSourceAdjudication: true,
				ScopeInput: &RecognitionImageScopeInputV1{Version: RecognitionImageScopeVersionV1, IncludeSharedReviewRegions: true, SharedReviewPolicy: tc.policy},
				Scope: &RecognitionImageScopeV1{Version: RecognitionImageScopeVersionV1, Source: "inferred", SelectedOrders: []int{1, 2}, Basis: "shared graphic",
					Dependencies: []RecognitionImageScopeDependencyV1{{ForOrders: []int{1, 2}, Region: SourcePixelRegion{X: 18, Y: 18, Width: 483, Height: 216}, Text: "r=3 cm d=4 cm"}}}}
			if tc.partial {
				input.Scope.SelectedOrders = []int{1}
				input.Scope.Excluded = []RecognitionImageScopeExclusionV1{{Order: 2, Reason: "only first"}}
				input.Scope.Dependencies[0].ForOrders = []int{1}
			}
			plan, err := BuildRecognitionLayoutPlanV2(input)
			if err != nil {
				t.Fatal(err)
			}
			for i, target := range plan.Targets {
				full := SourcePixelRegion{Width: 966, Height: tc.height}
				if (target.Region == full) != tc.whole || (*target.AdjudicationRegion == full) != tc.whole ||
					*target.OriginalRegion != input.Targets[i].Region {
					t.Fatalf("unexpected crop %+v", target)
				}
			}
			if tc.whole && SharedRecognitionReviewLayout(plan, plan.Targets) == nil {
				t.Fatal("lost shared review")
			}
		})
	}
}

func TestIndependentReviewIncludesOnlyReferencedSharedRegionsOfCompleteSelection(t *testing.T) {
	canvas := image.NewRGBA(image.Rect(0, 0, 960, 420))
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, canvas); err != nil {
		t.Fatal(err)
	}
	diagram := SourcePixelRegion{X: 30, Y: 12, Width: 790, Height: 244}
	for _, tc := range []struct {
		name             string
		enabled, partial bool
		policy, text     string
		shared           bool
	}{
		{"legacy diagram", true, false, "", "图①的尺寸", true},
		{"legacy dimension text", true, false, "", "r=3 cm；d=4 cm", false},
		{"new dimensions", true, false, RecognitionSharedReviewByReference, "r=3 cm；d=4 cm", true},
		{"new shared text", true, false, RecognitionSharedReviewByReference, "两人用时相同", true},
		{"shared in review and adjudication", true, false, RecognitionSharedReviewWithBatch, "r=3 cm；d=4 cm", true},
		{"single shared view", true, false, RecognitionSharedReviewSingleView, "r=3 cm；d=4 cm", true},
		{"partial single view", true, true, RecognitionSharedReviewSingleView, "r=3 cm；d=4 cm", false},
		{"partial batch review", true, true, RecognitionSharedReviewWithBatch, "r=3 cm；d=4 cm", false},
		{"legacy no sharing", false, false, "", "图①的尺寸", false},
		{"partial selection", true, true, RecognitionSharedReviewByReference, "r=3 cm；d=4 cm", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := RecognitionLayoutPlanInputV2{PagePNG: pngData.Bytes(), Manifest: RecognitionLayoutManifestSuccessV2{InvocationID: "page", ResultDigest: "sha256:" + strings.Repeat("a", 64)},
				Targets: []RecognitionLayoutManifestTargetV2{
					{ManifestRef: "manifest_0001", ManifestOrder: 1, Region: SourcePixelRegion{X: 55, Y: 285, Width: 780, Height: 41}},
					{ManifestRef: "manifest_0002", ManifestOrder: 2, Region: SourcePixelRegion{X: 60, Y: 359, Width: 770, Height: 38}},
					{ManifestRef: "manifest_0003", ManifestOrder: 3, Region: SourcePixelRegion{X: 850, Y: 350, Width: 75, Height: 40}},
				},
				RecognitionFormat: RecognitionLayoutCompactV4, InitialReadMode: RecognitionLayoutManifestWithContentV1, EnableSourceAdjudication: true,
				ScopeInput: &RecognitionImageScopeInputV1{Version: RecognitionImageScopeVersionV1, SourceReviewPolicy: RecognitionImageSourceUprightReviewPolicyV3, IncludeSharedReviewRegions: tc.enabled, SharedReviewPolicy: tc.policy},
				Scope: &RecognitionImageScopeV1{Version: RecognitionImageScopeVersionV1, Source: "inferred", SelectedOrders: []int{1, 2, 3}, Basis: "visible question group",
					Dependencies: []RecognitionImageScopeDependencyV1{{ForOrders: []int{1, 2}, Region: diagram, Text: tc.text}}}}
			if tc.partial {
				input.Scope.SelectedOrders = []int{1, 2}
				input.Scope.Excluded = []RecognitionImageScopeExclusionV1{{Order: 3, Reason: "outside requested selection"}}
			}
			plan, err := BuildRecognitionLayoutPlanV2(input)
			if err != nil {
				t.Fatal(err)
			}
			for _, target := range plan.Targets {
				region := target.AdjudicationRegion
				visible := region != nil && region.Y <= diagram.Y && region.X <= diagram.X && region.X+region.Width >= diagram.X+diagram.Width
				sharedInBatch := (tc.policy == RecognitionSharedReviewWithBatch || tc.policy == RecognitionSharedReviewSingleView) && tc.shared && target.ManifestOrder <= 2
				if (target.Region.Y <= diagram.Y) != sharedInBatch || (target.ReviewFocusRegion != nil) != sharedInBatch {
					t.Fatalf("wrong batch crop/focus for target %d: %+v", target.ManifestOrder, target)
				}
				if visible != (tc.shared && target.ManifestOrder <= 2) || *target.OriginalRegion != input.Targets[target.ManifestOrder-1].Region {
					t.Fatalf("target %d review=%+v focus=%+v", target.ManifestOrder, region, target.OriginalRegion)
				}
			}
			if err := ValidateRecognitionLayoutPlanV2(plan); err != nil {
				t.Fatal(err)
			}
			pair := plan.Targets[:2]
			sheet := SharedRecognitionReviewLayout(plan, pair)
			if (sheet != nil) != (tc.policy == RecognitionSharedReviewSingleView && !tc.partial) {
				t.Fatalf("unexpected shared sheet for %s", tc.name)
			}
			if sheet != nil {
				data, err := BuildRecognitionLayoutReviewBatchImageV1(pngData.Bytes(), plan, []string{pair[0].TargetID, pair[1].TargetID})
				if err != nil {
					t.Fatal(err)
				}
				size, err := png.DecodeConfig(bytes.NewReader(data))
				if err != nil || size.Height != sheet.Height || sheet.Crops[0].Y-pair[0].Region.Y != sheet.Crops[1].Y-pair[1].Region.Y || size.Height >= pair[0].Region.Height+pair[1].Region.Height {
					t.Fatalf("shared pixels were duplicated or displaced: %+v", sheet)
				}
			}
		})
	}
}

func TestRecognitionOwnAnswerContextPreservesObservedPixelsAndLegacyPlans(t *testing.T) {
	canvas := image.NewRGBA(image.Rect(0, 0, 1076, 1462))
	answerPixel := image.Pt(949, 650)
	canvas.Set(answerPixel.X, answerPixel.Y, color.Black)
	var page bytes.Buffer
	if err := png.Encode(&page, canvas); err != nil {
		t.Fatal(err)
	}
	own := SourcePixelRegion{X: 758, Y: 625, Width: 197, Height: 45}
	input := RecognitionLayoutPlanInputV2{PagePNG: page.Bytes(),
		Manifest: RecognitionLayoutManifestSuccessV2{InvocationID: "original-answer-page", ResultDigest: "sha256:" + strings.Repeat("a", 64)},
		Targets: []RecognitionLayoutManifestTargetV2{
			{ManifestRef: "manifest_0001", ManifestOrder: 1, SourceNumberPath: []string{"8"}, DisplayLabel: "8.", Region: SourcePixelRegion{X: 365, Y: 550, Width: 310, Height: 160}},
			{ManifestRef: "manifest_0002", ManifestOrder: 2, SourceNumberPath: []string{"9"}, DisplayLabel: "9.", Region: SourcePixelRegion{X: 690, Y: 556, Width: 190, Height: 126}, ObservedAnswerRegion: &own},
		}, RecognitionFormat: RecognitionLayoutCompactV4, InitialReadMode: RecognitionLayoutManifestWithContentV1,
		EnableSourceAdjudication: true,
		ScopeInput:               &RecognitionImageScopeInputV1{Version: RecognitionImageScopeVersionV1},
		Scope: &RecognitionImageScopeV1{Version: RecognitionImageScopeVersionV1, Source: "explicit", SelectedOrders: []int{2}, Basis: "Only question 9 was requested.",
			Excluded: []RecognitionImageScopeExclusionV1{{Order: 1, Reason: "Question 8 is outside the request."}}},
	}
	for _, policy := range []string{RecognitionImageSourceUprightReviewPolicyV1, RecognitionImageSourceUprightReviewPolicyV2, RecognitionImageSourceUprightReviewPolicyV3} {
		t.Run(policy, func(t *testing.T) {
			input.ScopeInput.SourceReviewPolicy = policy
			plan, err := BuildRecognitionLayoutPlanV2(input)
			if err != nil {
				t.Fatal(err)
			}
			target := plan.Targets[0]
			region := target.Region
			visible := answerPixel.In(image.Rect(region.X, region.Y, region.X+region.Width, region.Y+region.Height))
			if len(plan.Targets) != 1 || len(plan.ObservedTargets) != 2 || target.ManifestOrder != 2 || *target.OriginalRegion != input.Targets[1].Region || region.X < 675 || region.Width >= 1076 {
				t.Fatal("own answer expansion changed original identity or selected neighboring question")
			}
			if policy == RecognitionImageSourceUprightReviewPolicyV3 {
				if !visible || target.ObservedAnswerRegion == nil || *target.ObservedAnswerRegion != own {
					t.Fatal("review still clips this question's declared final answer")
				}
			} else {
				if visible || target.ObservedAnswerRegion != nil {
					t.Fatal("legacy review geometry changed")
				}
				legacyInput := input
				legacyInput.Targets = append([]RecognitionLayoutManifestTargetV2(nil), input.Targets...)
				legacyInput.Targets[1].ObservedAnswerRegion = nil
				legacy, err := BuildRecognitionLayoutPlanV2(legacyInput)
				if err != nil || !reflect.DeepEqual(plan, legacy) {
					t.Fatal("legacy serialized plan or digest changed")
				}
			}
			encoded, _ := json.Marshal(plan)
			var restored RecognitionLayoutPlanV2
			if json.Unmarshal(encoded, &restored) != nil || ValidateRecognitionLayoutPlanV2(restored) != nil || !reflect.DeepEqual(plan, restored) {
				t.Fatal("frozen own-answer geometry cannot be restored")
			}
			if policy == RecognitionImageSourceUprightReviewPolicyV3 {
				entries := make([]map[string]any, len(input.Targets))
				for index, source := range input.Targets {
					entry, _ := json.Marshal(source)
					_ = json.Unmarshal(entry, &entries[index])
					entries[index]["initial_read"] = map[string]any{"kind": "question", "recognition": map[string]any{"answer_state": "present", "student_answer": "=1", "answer_bbox": own}}
				}
				raw, _ := json.Marshal(map[string]any{"targets": entries})
				if err := ValidateRecognitionImageScopeSourceV1(plan, string(raw)); err != nil {
					t.Fatalf("original answer observation rejected: %v", err)
				}
				changed := own
				changed.X++
				restored.ObservedTargets[1].ObservedAnswerRegion = &changed
				if ValidateRecognitionImageScopeSourceV1(restored, string(raw)) == nil {
					t.Fatal("answer geometry detached from its original observation was accepted")
				}
			}
		})
	}
}

func TestRecognitionOwnAnswerRegionComesFromReadableOriginalObservation(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		want      *SourcePixelRegion
	}{
		{"present", `{"initial_read":{"kind":"question","recognition":{"answer_state":"present","student_answer":"=1","answer_bbox":{"x":758,"y":625,"width":197,"height":45}}}}`, &SourcePixelRegion{X: 758, Y: 625, Width: 197, Height: 45}},
		{"blank", `{"initial_read":{"kind":"question","recognition":{"answer_state":"blank","student_answer":"","answer_bbox":{"x":1,"y":1,"width":10,"height":10}}}}`, nil},
		{"non question", `{"initial_read":{"kind":"non_question","recognition":null}}`, nil},
		{"invalid box", `{"initial_read":{"kind":"question","recognition":{"answer_state":"present","student_answer":"1","answer_bbox":{"x":-1,"y":1,"width":10,"height":10}}}}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RecognitionInitialReadAnswerRegionV1(json.RawMessage(tc.raw)); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("observed answer region=%+v, want=%+v", got, tc.want)
			}
		})
	}
}

func TestRecognitionOwnAnswerContextPreservesQuestionOrder(t *testing.T) {
	answer := SourcePixelRegion{X: 50, Y: 110, Width: 220, Height: 450}
	input := RecognitionLayoutPlanInputV2{PagePNG: recognitionLayoutPlanTestPNG(t, 800, 800),
		Manifest: RecognitionLayoutManifestSuccessV2{InvocationID: "answer-reading-order", ResultDigest: "sha256:" + strings.Repeat("a", 64)},
		Targets: []RecognitionLayoutManifestTargetV2{
			{ManifestRef: "manifest_0001", ManifestOrder: 1, SourceNumberPath: []string{"1"}, DisplayLabel: "1.", Region: SourcePixelRegion{X: 50, Y: 50, Width: 220, Height: 70}, ObservedAnswerRegion: &answer},
			{ManifestRef: "manifest_0002", ManifestOrder: 2, SourceNumberPath: []string{"2"}, DisplayLabel: "2.", Region: SourcePixelRegion{X: 400, Y: 50, Width: 220, Height: 70}},
			{ManifestRef: "manifest_0003", ManifestOrder: 3, SourceNumberPath: []string{"3"}, DisplayLabel: "3.", Region: SourcePixelRegion{X: 400, Y: 220, Width: 220, Height: 70}},
		}, RecognitionFormat: RecognitionLayoutCompactV4, InitialReadMode: RecognitionLayoutManifestWithContentV1,
		EnableSourceAdjudication: true,
		ScopeInput:               &RecognitionImageScopeInputV1{Version: RecognitionImageScopeVersionV1, SourceReviewPolicy: RecognitionImageSourceUprightReviewPolicyV3},
		Scope:                    &RecognitionImageScopeV1{Version: RecognitionImageScopeVersionV1, Source: "inferred", SelectedOrders: []int{1, 2, 3}, Basis: "All visible questions."}}
	plan, err := BuildRecognitionLayoutPlanV2(input)
	if err != nil {
		t.Fatal(err)
	}
	for index, target := range plan.Targets {
		if target.ManifestOrder != index+1 {
			t.Fatalf("answer extent changed printed reading order: position=%d order=%d", index, target.ManifestOrder)
		}
	}
	r := plan.Targets[0].Region
	if answer.Y+answer.Height > r.Y+r.Height || plan.Targets[0].ObservedAnswerRegion == nil || *plan.Targets[0].ObservedAnswerRegion != answer {
		t.Fatal("stable printed order clipped the observed answer")
	}
	if err := ValidateRecognitionLayoutPlanV2(plan); err != nil {
		t.Fatal(err)
	}
}

func TestRecognitionPartiallyVisibleRegionPreservesRawSource(t *testing.T) {
	original := SourcePixelRegion{X: 91, Y: 158, Width: 903, Height: 480}
	answer := SourcePixelRegion{X: 204, Y: 409, Width: 481, Height: 118}
	for _, tc := range []struct {
		name, policy string
		region       SourcePixelRegion
		wantValid    bool
	}{
		{"visible intersection", RecognitionImageSourceUprightReviewPolicyV3, original, true},
		{"legacy first", RecognitionImageSourceUprightReviewPolicyV1, original, false},
		{"legacy second", RecognitionImageSourceUprightReviewPolicyV2, original, false},
		{"entirely outside", RecognitionImageSourceUprightReviewPolicyV3, SourcePixelRegion{X: 960, Y: 158, Width: 34, Height: 480}, false},
		{"empty", RecognitionImageSourceUprightReviewPolicyV3, SourcePixelRegion{X: 91, Y: 158, Height: 480}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := RecognitionLayoutPlanInputV2{PagePNG: recognitionLayoutPlanTestPNG(t, 960, 642),
				Manifest:          RecognitionLayoutManifestSuccessV2{InvocationID: "partial-source-page", ResultDigest: "sha256:" + strings.Repeat("a", 64)},
				Targets:           []RecognitionLayoutManifestTargetV2{{ManifestRef: "manifest_0001", ManifestOrder: 1, SourceNumberPath: []string{"1"}, DisplayLabel: "1.", Region: tc.region, ObservedAnswerRegion: &answer}},
				RecognitionFormat: RecognitionLayoutCompactV4, InitialReadMode: RecognitionLayoutManifestWithContentV1, EnableSourceAdjudication: true,
				ScopeInput: &RecognitionImageScopeInputV1{Version: RecognitionImageScopeVersionV1, Action: "solve", SourceReviewPolicy: tc.policy},
				Scope:      &RecognitionImageScopeV1{Version: RecognitionImageScopeVersionV1, Source: "explicit", SelectedOrders: []int{1}, Basis: "Only question 1 was requested."}}
			plan, err := BuildRecognitionLayoutPlanV2(input)
			if !tc.wantValid {
				if err == nil {
					t.Fatal("invalid or legacy region contract changed")
				}
				return
			}
			if err != nil {
				t.Fatalf("visible question rejected instead of retaining its page intersection: %v", err)
			}
			target := plan.Targets[0]
			if *target.OriginalRegion != original || target.Region.X < 0 || target.Region.Y < 0 || target.Region.X+target.Region.Width != 960 || target.Region.Y+target.Region.Height > 642 || *target.ObservedAnswerRegion != answer || ValidateRecognitionLayoutPlanV2(plan) != nil {
				t.Fatal("raw observation changed or derived crop left the original page")
			}
			rawTarget, _ := json.Marshal(input.Targets[0])
			var entry map[string]any
			_ = json.Unmarshal(rawTarget, &entry)
			entry["initial_read"] = map[string]any{"kind": "question", "recognition": map[string]any{"answer_state": "present", "student_answer": "2 1/2 3 1/2", "answer_bbox": answer}}
			raw, _ := json.Marshal(map[string]any{"targets": []any{entry}})
			if ValidateRecognitionImageScopeSourceV1(plan, string(raw)) != nil {
				t.Fatal("original outlying observation lost its source binding")
			}
		})
	}
}

func TestRecognitionSingleTargetContextPreservesPrintedEdgesAndSelection(t *testing.T) {
	canvas := image.NewRGBA(image.Rect(0, 0, 960, 642))
	printedEdge := image.Pt(900, 570)
	canvas.Set(printedEdge.X, printedEdge.Y, color.Black)
	var page bytes.Buffer
	if err := png.Encode(&page, canvas); err != nil {
		t.Fatal(err)
	}
	first := RecognitionLayoutManifestTargetV2{ManifestRef: "manifest_0001", ManifestOrder: 1,
		SourceNumberPath: []string{"1"}, DisplayLabel: "1.", Region: SourcePixelRegion{X: 120, Y: 165, Width: 650, Height: 445}}
	for _, selectedFromMany := range []bool{false, true} {
		name := "single original question"
		if selectedFromMany {
			name = "one selected from multiple questions"
		}
		t.Run(name, func(t *testing.T) {
			input := RecognitionLayoutPlanInputV2{PagePNG: page.Bytes(),
				Manifest: RecognitionLayoutManifestSuccessV2{InvocationID: "original-whole-page", ResultDigest: "sha256:" + strings.Repeat("a", 64)},
				Targets:  []RecognitionLayoutManifestTargetV2{first}, RecognitionFormat: RecognitionLayoutCompactV4,
				InitialReadMode: RecognitionLayoutManifestWithContentV1, EnableSourceAdjudication: true,
				ScopeInput: &RecognitionImageScopeInputV1{Version: RecognitionImageScopeVersionV1, SourceReviewPolicy: RecognitionImageSourceUprightReviewPolicyV1},
				Scope:      &RecognitionImageScopeV1{Version: RecognitionImageScopeVersionV1, Source: "inferred", SelectedOrders: []int{1}, Basis: "One complete numbered question is visible."}}
			if selectedFromMany {
				input.Targets = append(input.Targets, RecognitionLayoutManifestTargetV2{ManifestRef: "manifest_0002", ManifestOrder: 2,
					SourceNumberPath: []string{"2"}, DisplayLabel: "2.", Region: SourcePixelRegion{X: 800, Y: 165, Width: 140, Height: 445}})
				input.Scope.Source = "explicit"
				input.Scope.Excluded = []RecognitionImageScopeExclusionV1{{Order: 2, Reason: "Only question 1 was requested."}}
			}
			legacy, err := BuildRecognitionLayoutPlanV2(input)
			if err != nil {
				t.Fatal(err)
			}
			policy := *input.ScopeInput
			policy.SourceReviewPolicy = RecognitionImageSourceUprightReviewPolicyV2
			input.ScopeInput = &policy
			current, err := BuildRecognitionLayoutPlanV2(input)
			if err != nil {
				t.Fatal(err)
			}
			region := current.Targets[0].Region
			visible := printedEdge.In(image.Rect(region.X, region.Y, region.X+region.Width, region.Y+region.Height))
			if selectedFromMany {
				if visible || region != legacy.Targets[0].Region || len(current.ObservedTargets) != 2 {
					t.Fatal("selecting one question exposed excluded neighboring pixels")
				}
			} else if !visible {
				t.Fatal("single-question review still clips the printed equation at the right edge")
			}
			if current.Targets[0].OriginalRegion == nil || *current.Targets[0].OriginalRegion != first.Region {
				t.Fatal("review context replaced the original manifest region")
			}
			if ValidateRecognitionLayoutPlanV2(legacy) != nil || ValidateRecognitionLayoutPlanV2(current) != nil {
				t.Fatal("old or current frozen geometry cannot be replayed")
			}
		})
	}
}

func TestRecognitionImageScopeV1PreservesGeometryAndExactSet(t *testing.T) {
	input := RecognitionLayoutPlanInputV2{InitialReadMode: RecognitionLayoutManifestWithContentV1, RecognitionFormat: RecognitionLayoutCompactV4, PagePNG: recognitionLayoutPlanTestPNG(t, 240, 220), Manifest: RecognitionLayoutManifestSuccessV2{InvocationID: "whole-scope", ResultDigest: "sha256:" + strings.Repeat("a", 64)}, Targets: recognitionLayoutPlanTestTargets(3), EnableSourceAdjudication: true}
	legacy, err := BuildRecognitionLayoutPlanV2(input)
	if err != nil {
		t.Fatal(err)
	}
	input.ScopeInput = &RecognitionImageScopeInputV1{Version: RecognitionImageScopeVersionV1, MessageIntent: "只解第1题"}
	input.Scope = &RecognitionImageScopeV1{Version: RecognitionImageScopeVersionV1, Source: "explicit", SelectedOrders: []int{1}, Basis: "Current instruction specifies question 1", Excluded: []RecognitionImageScopeExclusionV1{{Order: 2, Reason: "outside explicit scope"}, {Order: 3, Reason: "outside explicit scope"}}, Dependencies: []RecognitionImageScopeDependencyV1{{ForOrders: []int{1}, Region: SourcePixelRegion{X: 0, Y: 0, Width: 10, Height: 10}, Text: "shared visible material"}}}
	plan, err := BuildRecognitionLayoutPlanV2(input)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Targets) != 1 || len(plan.ObservedTargets) != 3 || len(plan.Batches) != 0 {
		t.Fatalf("execution/observation sets: %+v", plan)
	}
	if plan.Targets[0].TargetID != legacy.Targets[0].TargetID || plan.Targets[0].Region != legacy.Targets[0].Region || plan.Targets[0].CropDigest != legacy.Targets[0].CropDigest {
		t.Fatal("filtering changed source identity or crop geometry")
	}
	if plan.AuthorizedPlanDigest == legacy.AuthorizedPlanDigest {
		t.Fatal("scope is absent from input identity")
	}
	raw, _ := json.Marshal(plan)
	var restored RecognitionLayoutPlanV2
	if json.Unmarshal(raw, &restored) != nil || ValidateRecognitionLayoutPlanV2(restored) != nil || !reflect.DeepEqual(plan, restored) {
		t.Fatal("persisted scope cannot be restored")
	}
	restored.Scope.SelectedOrders = []int{2}
	if ValidateRecognitionLayoutPlanV2(restored) == nil {
		t.Fatal("scope drift was accepted")
	}
	input.Scope.Excluded = input.Scope.Excluded[:1]
	if _, err := BuildRecognitionLayoutPlanV2(input); err == nil {
		t.Fatal("unaccounted candidate was accepted")
	}
	old, _ := json.Marshal(legacy)
	var oldFields map[string]json.RawMessage
	_ = json.Unmarshal(old, &oldFields)
	if oldFields["scope"] != nil || oldFields["observed_targets"] != nil || oldFields["scope_input"] != nil {
		t.Fatal("legacy projection contains new zero fields")
	}
}

func TestRecognitionImageScopeHandwritingGapPreservesUnreadableObservation(t *testing.T) {
	for _, tc := range []struct {
		name, kind, before, after string
		order                     int
		valid                     bool
	}{
		{"whole handwriting unreadable", "handwriting", "", "", 1, true},
		{"partial handwriting anchor", "handwriting", "visible fragment", "", 1, true},
		{"instruction without anchors", "instruction", "", "", 1, false},
		{"condition without anchors", "condition", " ", "", 1, false},
		{"quotation without anchors", "quotation", "", "", 1, false},
		{"visible printed anchor", "condition", "visible condition", "", 1, true},
		{"unknown kind", "unknown", "visible", "", 1, false},
		{"outside selected targets", "handwriting", "", "", 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gap := RecognitionImageSourceGapV1{Order: tc.order, Kind: tc.kind, Before: tc.before, After: tc.after}
			input := RecognitionLayoutPlanInputV2{
				PagePNG:  recognitionLayoutPlanTestPNG(t, 240, 220),
				Manifest: RecognitionLayoutManifestSuccessV2{InvocationID: "three-question-page", ResultDigest: "sha256:" + strings.Repeat("a", 64)},
				Targets:  recognitionLayoutPlanTestTargets(3), RecognitionFormat: RecognitionLayoutCompactV4,
				InitialReadMode: RecognitionLayoutManifestWithContentV1, EnableSourceAdjudication: true,
				ScopeInput: &RecognitionImageScopeInputV1{Version: RecognitionImageScopeVersionV1, Action: "grade"},
				Scope: &RecognitionImageScopeV1{Version: RecognitionImageScopeVersionV1, Source: "inferred",
					SelectedOrders: []int{1, 2, 3}, Basis: "One page contains three related questions.", Gaps: []RecognitionImageSourceGapV1{gap}},
			}
			plan, err := BuildRecognitionLayoutPlanV2(input)
			if !tc.valid {
				if err == nil {
					t.Fatal("invalid source gap was accepted")
				}
				return
			}
			if err != nil {
				t.Fatalf("source observation prevented the whole page plan: %v", err)
			}
			if len(plan.Targets) != 3 || len(plan.Scope.Gaps) != 1 || plan.Scope.Gaps[0] != gap {
				t.Fatal("source gap or the other questions were changed")
			}
			raw, err := json.Marshal(plan)
			if err != nil {
				t.Fatal(err)
			}
			var restored RecognitionLayoutPlanV2
			if json.Unmarshal(raw, &restored) != nil || ValidateRecognitionLayoutPlanV2(restored) != nil || !reflect.DeepEqual(plan, restored) {
				t.Fatal("unresolved source observation cannot survive plan restoration")
			}
		})
	}
}
