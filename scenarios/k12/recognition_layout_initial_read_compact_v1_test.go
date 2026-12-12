package k12

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestCompactDiagramScopeCoordinatesAndEmptyGaps(t *testing.T) {
	const page = `{"format":"initial_read_compact_v1","sections":[],"conditions":[],"targets":[{"number":["1","1"],"label":"(1)","section":null,"shared":[],"region":[0,0,966,416],"kind":"question","question":"如图①放置，涂色面积是（ ）cm²。","subject":"数学","answer_state":"blank","student_answer":"","confidence":0.99,"risks":[],"answer_bbox":null,"ownership":"无作答"}],"scope":{"version":"image_scope_v1","source":"inferred","selected_orders":[1],"basis":"整题","dependencies":[{"for_orders":[1],"region":[180,73,650,280],"text":"r=3 cm d=4 cm"}],"excluded":[]},"gaps":[]}`
	normal := strings.Replace(strings.Replace(page, `,"gaps":[]`, "", 1), "[180,73,650,280]", `{"x":180,"y":73,"width":650,"height":280}`, 1)
	want, err := ParseRecognitionImageScopeV1(normal)
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{page, normal, strings.Replace(page, `,"gaps":[]`, "", 1)} {
		scope, err := ParseRecognitionImageScopeV1(input)
		if err != nil || !reflect.DeepEqual(scope, want) {
			t.Fatalf("scope=%+v err=%v", scope, err)
		}
		if entries, err := CanonicalRecognitionLayoutInitialReadEntriesV1(input); err != nil || len(entries) != 1 {
			t.Fatalf("entries=%d err=%v", len(entries), err)
		}
	}
	// 声明了对应的依赖材料时，重复引用不能生成第二份印刷条件。
	var root map[string]any
	if err := json.Unmarshal([]byte(page), &root); err != nil {
		t.Fatal(err)
	}
	original := root["targets"].([]any)[0].(map[string]any)
	child := func(number string) map[string]any {
		target := make(map[string]any)
		for k, v := range original {
			target[k] = v
		}
		target["number"] = []string{"1", number}
		target["label"] = "(" + number + ")"
		target["shared"] = []int{0}
		return target
	}
	root["targets"] = []any{child("1"), child("2")}
	shared := root["scope"].(map[string]any)
	shared["selected_orders"] = []int{1, 2}
	dep := shared["dependencies"].([]any)[0].(map[string]any)
	for _, orders := range [][]int{{1, 2}, {2}, {1}} {
		dep["for_orders"] = orders
		data, _ := json.Marshal(root)
		entries, err := CanonicalRecognitionLayoutInitialReadEntriesV1(string(data))
		if (err == nil) != (len(orders) == 2) || err == nil && (len(entries) != 2 || bytes.Contains(entries[0], []byte("r=3"))) {
			t.Fatalf("dependency ownership=%v err=%v", orders, err)
		}
	}
	for _, bad := range []string{"null", "[1,2,null,4]", "[1,2,3]", "[-1,2,3,4]", "[1,2,0,4]", "[1,2,3,4,5]"} {
		if _, err := CanonicalRecognitionLayoutInitialReadEntriesV1(strings.Replace(page, "[180,73,650,280]", bad, 1)); err == nil {
			t.Errorf("accepted region %s", bad)
		}
	}
	for _, bad := range []string{`"gaps":null`, `"gaps":[{}]`, `"gaps":[{}],"gaps":[]`, `"gaps":[],"extra":[]`} {
		if _, err := CanonicalRecognitionLayoutInitialReadEntriesV1(strings.Replace(page, `"gaps":[]`, bad, 1)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestCompactInitialReadRecoversOnlyExplicitStandaloneNumber(t *testing.T) {
	raw, err := os.ReadFile("testdata/initial_read_compact_footer_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, label string
		number      []string
		section     any
		kind        string
		want        []string
	}{
		{name: "observed printed six", label: "6.", number: []string{}, kind: "question", want: []string{"6"}},
		{name: "Chinese separator", label: "12、", number: []string{}, kind: "question", want: []string{"12"}},
		{name: "existing number preserved", label: "6.", number: []string{"7"}, kind: "question", want: []string{"7"}},
		{name: "bare value not numbering", label: "6", number: []string{}, kind: "question", want: []string{}},
		{name: "hierarchy not inferred", label: "(6)", number: []string{}, kind: "question", want: []string{}},
		{name: "mixed label not inferred", label: "第6题", number: []string{}, kind: "question", want: []string{}},
		{name: "section not inferred", label: "6.", number: []string{}, section: 0, kind: "question", want: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var envelope map[string]any
			if err := json.Unmarshal(raw, &envelope); err != nil {
				t.Fatal(err)
			}
			envelope["sections"] = []any{map[string]any{"path": []string{"一"}, "label": "一、计算"}}
			target := envelope["targets"].([]any)[0].(map[string]any)
			target["number"], target["label"], target["section"], target["kind"] = tc.number, tc.label, tc.section, tc.kind
			changed, err := json.Marshal(envelope)
			if err != nil {
				t.Fatal(err)
			}
			entries, err := CanonicalRecognitionLayoutInitialReadEntriesV1(string(changed))
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Number []string `json:"source_number_path"`
				Label  string   `json:"display_label"`
			}
			if err := json.Unmarshal(entries[0], &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Number, tc.want) || got.Label != tc.label {
				t.Fatalf("number projection = %#v %q; want %#v %q", got.Number, got.Label, tc.want, tc.label)
			}
			if len(tc.want) == 0 && validateRecognitionLayoutSourceNumberV2(got.Number, got.Label) == nil {
				t.Fatal("ambiguous unpaired numbering passed validation")
			}
		})
	}
}

func TestRecognitionInitialReadCompactV1PreservesNonQuestionObservations(t *testing.T) {
	raw, err := os.ReadFile("testdata/initial_read_compact_footer_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := CanonicalRecognitionLayoutInitialReadEntriesV1(string(raw))
	if err != nil || len(entries) != 2 {
		t.Fatalf("valid equation and footer rejected: count=%d err=%v", len(entries), err)
	}
	var equation struct {
		SourceNumberPath []string `json:"source_number_path"`
		InitialRead      struct {
			Recognition struct {
				Question string `json:"question"`
			} `json:"recognition"`
		} `json:"initial_read"`
	}
	var footer struct {
		InitialRead struct {
			Kind        string          `json:"kind"`
			Recognition json.RawMessage `json:"recognition"`
		} `json:"initial_read"`
	}
	if json.Unmarshal(entries[0], &equation) != nil || json.Unmarshal(entries[1], &footer) != nil ||
		!reflect.DeepEqual(equation.SourceNumberPath, []string{"12"}) || equation.InitialRead.Recognition.Question != "x - (1/4)x = 18" ||
		footer.InitialRead.Kind != "non_question" || string(footer.InitialRead.Recognition) != "null" {
		t.Fatal("equation source or non-question projection changed")
	}
	for _, scenario := range []struct {
		name  string
		field string
		value any
	}{
		{"invalid confidence type", "confidence", "high"},
		{"invalid confidence range", "confidence", 1.1},
		{"invalid risks type", "risks", "none"},
		{"question in footer", "question", "x = 24"},
		{"answer in footer", "student_answer", "24"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var envelope map[string]any
			if err := json.Unmarshal(raw, &envelope); err != nil {
				t.Fatal(err)
			}
			envelope["targets"].([]any)[1].(map[string]any)[scenario.field] = scenario.value
			changed, err := json.Marshal(envelope)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := CanonicalRecognitionLayoutInitialReadEntriesV1(string(changed)); err == nil {
				t.Fatal("invalid non-question observation accepted")
			}
		})
	}
}

func TestInferredFullPageScopeRequiresUnambiguousNonQuestions(t *testing.T) {
	raw, err := os.ReadFile("testdata/initial_read_compact_footer_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	current := RecognitionImageScopeInputV1{Version: RecognitionImageScopeVersionV1, ExcludeObservedNonQuestions: true}
	for _, tc := range []struct {
		name       string
		change     func(map[string]any, map[string]any, *RecognitionImageScopeInputV1)
		wantFooter bool
	}{
		{name: "full page omits typed footer", wantFooter: true},
		{name: "no prose or confidence required", change: func(_ map[string]any, footer map[string]any, _ *RecognitionImageScopeInputV1) {
			footer["ownership"], footer["confidence"] = "", nil
		}, wantFooter: true},
		{name: "legacy snapshot", change: func(_ map[string]any, _ map[string]any, in *RecognitionImageScopeInputV1) {
			in.ExcludeObservedNonQuestions = false
		}},
		{name: "explicit model selection", change: func(e map[string]any, _ map[string]any, _ *RecognitionImageScopeInputV1) {
			e["scope"].(map[string]any)["source"] = "explicit"
		}},
		{name: "explicit user selection", change: func(_ map[string]any, _ map[string]any, in *RecognitionImageScopeInputV1) {
			in.MessageIntent = "只选第12题"
		}},
		{name: "another actual question left out", change: func(e map[string]any, _ map[string]any, _ *RecognitionImageScopeInputV1) {
			targets := e["targets"].([]any)
			e["targets"] = append(targets, targets[0])
		}},
		{name: "missing kind", change: func(_ map[string]any, footer map[string]any, _ *RecognitionImageScopeInputV1) { delete(footer, "kind") }},
		{name: "printed content in footer", change: func(_ map[string]any, footer map[string]any, _ *RecognitionImageScopeInputV1) {
			footer["question"] = "有多少本？"
		}},
		{name: "student answer in footer", change: func(_ map[string]any, footer map[string]any, _ *RecognitionImageScopeInputV1) {
			footer["student_answer"] = "24"
		}},
		{name: "uncertain ownership", change: func(_ map[string]any, footer map[string]any, _ *RecognitionImageScopeInputV1) {
			footer["risks"] = []string{"uncertain ownership"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := current
			var e map[string]any
			if err := json.Unmarshal(raw, &e); err != nil {
				t.Fatal(err)
			}
			e["scope"].(map[string]any)["excluded"] = []any{}
			if tc.change != nil {
				tc.change(e, e["targets"].([]any)[1].(map[string]any), &in)
			}
			input, err := json.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			scope, err := RecognitionImageScopeForInputV1(string(input), &in)
			if err != nil || !reflect.DeepEqual(scope.SelectedOrders, []int{1}) {
				t.Fatalf("existing scope projection changed: scope=%+v err=%v", scope, err)
			}
			want := []RecognitionImageScopeExclusionV1{}
			if tc.wantFooter {
				want = append(want, RecognitionImageScopeExclusionV1{Order: 2, Reason: "non_question"})
			}
			if !reflect.DeepEqual(want, scope.Excluded) {
				t.Fatalf("excluded = %+v, want %+v", scope.Excluded, want)
			}
		})
	}
}

func TestRecognitionInitialReadCompactV1PreservesSourceObservations(t *testing.T) {
	raw, err := os.ReadFile("testdata/initial_read_compact_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	original := append([]byte(nil), raw...)
	entries, err := CanonicalRecognitionLayoutInitialReadEntriesV1(string(raw))
	if err != nil || len(entries) != 2 {
		t.Fatalf("compact source rejected: count=%d err=%v", len(entries), err)
	}
	var first, second struct {
		ManifestRef        string            `json:"manifest_ref"`
		ManifestOrder      int               `json:"manifest_order"`
		SourceNumberPath   []string          `json:"source_number_path"`
		SourceSectionPath  []string          `json:"source_section_path"`
		SourceSectionLabel string            `json:"source_section_label"`
		Region             SourcePixelRegion `json:"region"`
		InitialRead        struct {
			SharedConditions string `json:"shared_conditions"`
			AnswerOwnership  string `json:"answer_ownership"`
			Recognition      struct {
				Question      string            `json:"question"`
				StudentAnswer string            `json:"student_answer"`
				OCRSignals    []string          `json:"ocr_signals"`
				AnswerBBox    SourcePixelRegion `json:"answer_bbox"`
			} `json:"recognition"`
		} `json:"initial_read"`
	}
	if json.Unmarshal(entries[0], &first) != nil || json.Unmarshal(entries[1], &second) != nil {
		t.Fatal("expanded source is not decodable")
	}
	if first.ManifestRef != "manifest_0001" || first.ManifestOrder != 1 || second.ManifestRef != "manifest_0002" || second.ManifestOrder != 2 ||
		!reflect.DeepEqual(first.SourceNumberPath, []string{"1"}) || !reflect.DeepEqual(second.SourceNumberPath, []string{"2"}) {
		t.Fatal("array position or printed numbering changed")
	}
	if first.SourceSectionLabel != "一、解决问题" || !reflect.DeepEqual(second.SourceSectionPath, []string{"一"}) ||
		first.InitialRead.SharedConditions != `每朵花用\(\frac{3}{8}\)张纸。` ||
		first.InitialRead.Recognition.Question != "每朵花用\\(\\frac{3}{8}\\)张纸。\n做2朵花，共用多少张纸？" ||
		second.InitialRead.Recognition.Question != "每朵花用\\(\\frac{3}{8}\\)张纸。\n做4朵花，共用多少张纸？" {
		t.Fatal("section, shared condition or complete question changed")
	}
	if first.InitialRead.Recognition.StudentAnswer != "3/8×2=3/4\n答：3/4张纸。" ||
		second.InitialRead.Recognition.StudentAnswer != "3/8×4=3\n答：3张纸。" ||
		!reflect.DeepEqual(second.InitialRead.Recognition.OCRSignals, []string{"分母有涂改痕迹"}) ||
		second.InitialRead.AnswerOwnership != "第二题下方的两行手写。" ||
		second.Region != (SourcePixelRegion{X: 0, Y: 20, Width: 20, Height: 10}) ||
		second.InitialRead.Recognition.AnswerBBox != (SourcePixelRegion{X: 10, Y: 22, Width: 8, Height: 5}) {
		t.Fatal("active working, wrong answer, risk, ownership or geometry was lost")
	}
	if !bytes.Equal(raw, original) {
		t.Fatal("source response was mutated")
	}
}

func TestRecognitionInitialReadCompactV1UnwrapsOnlyExactTextCondition(t *testing.T) {
	raw, err := os.ReadFile("testdata/initial_read_compact_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	want, err := CanonicalRecognitionLayoutInitialReadEntriesV1(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(raw, &envelope) != nil {
		t.Fatal("invalid fixture")
	}
	var conditions []string
	_ = json.Unmarshal(envelope["conditions"], &conditions)
	wrapped := make([]map[string]any, len(conditions))
	for i, text := range conditions {
		wrapped[i] = map[string]any{"text": text}
	}
	envelope["conditions"], _ = json.Marshal(wrapped)
	changed, _ := json.Marshal(envelope)
	got, err := CanonicalRecognitionLayoutInitialReadEntriesV1(string(changed))
	if err != nil || !reflect.DeepEqual(want, got) {
		t.Fatal("lossless source wrapper changed observations")
	}
	wrapped[0]["other"] = "ambiguous extra content"
	envelope["conditions"], _ = json.Marshal(wrapped)
	changed, _ = json.Marshal(envelope)
	if _, err = CanonicalRecognitionLayoutInitialReadEntriesV1(string(changed)); err == nil {
		t.Fatal("ambiguous condition object accepted")
	}
}

func TestRecognitionInitialReadCompactV1RejectsInvalidReferencesAndOverrides(t *testing.T) {
	raw, err := os.ReadFile("testdata/initial_read_compact_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"unknown format", "section outside", "condition outside", "condition duplicated", "condition null", "coordinate null", "missing observation", "manifest override", "recognition hidden in non-question"} {
		t.Run(scenario, func(t *testing.T) {
			var envelope map[string]any
			if json.Unmarshal(raw, &envelope) != nil {
				t.Fatal("invalid fixture")
			}
			target := envelope["targets"].([]any)[0].(map[string]any)
			switch scenario {
			case "unknown format":
				envelope["format"] = "initial_read_compact_unknown"
			case "section outside":
				target["section"] = 1
			case "condition outside":
				target["shared"] = []int{1}
			case "condition duplicated":
				target["shared"] = []int{0, 0}
			case "condition null":
				target["shared"] = []any{nil}
			case "coordinate null":
				target["region"] = []any{nil, 0, 20, 10}
			case "missing observation":
				delete(target, "ownership")
			case "manifest override":
				target["manifest_ref"] = "manifest_0099"
			case "recognition hidden in non-question":
				target["kind"] = "non_question"
			}
			mutated, err := json.Marshal(envelope)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = CanonicalRecognitionLayoutInitialReadEntriesV1(string(mutated)); !errors.Is(err, ErrRecognitionProtocolInvalid) {
				t.Fatalf("invalid compact source accepted: %v", err)
			}
		})
	}
}
