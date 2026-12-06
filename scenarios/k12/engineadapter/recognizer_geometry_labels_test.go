package engineadapter

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"strings"
	"testing"

	"github.com/hexagon-codes/hexclaw/scenarios/k12"
)

func TestInitialReadGeometryUsesActualSourcePixelsOnlyForFrozenPolicy(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 1076, 1462))); err != nil {
		t.Fatal(err)
	}
	prompt, err := recognitionInitialReadGeometryPromptV1(&k12.RecognitionImageScopeInputV1{SourceCoordinatePolicy: k12.RecognitionSourceAbsolutePixels}, encoded.Bytes())
	if err != nil || !strings.Contains(prompt, "width=1076 pixels, height=1462 pixels") || !strings.Contains(prompt, "x+width<=1076 and y+height<=1462") {
		t.Fatalf("source pixel contract missing: %q %v", prompt, err)
	}
	for _, scope := range []*k12.RecognitionImageScopeInputV1{nil, {Version: k12.RecognitionImageScopeVersionV1}} {
		if old, err := recognitionInitialReadGeometryPromptV1(scope, encoded.Bytes()); err != nil || old != "" {
			t.Fatal("historical request acquired a new geometry prompt")
		}
	}
	if _, err := recognitionInitialReadGeometryPromptV1(&k12.RecognitionImageScopeInputV1{SourceCoordinatePolicy: k12.RecognitionSourceAbsolutePixels}, []byte("not PNG")); err == nil {
		t.Fatal("geometry was invented for an invalid source")
	}
}

func TestGeometryPrintedLabelsAreValidRecognitionContent(t *testing.T) {
	for _, question := range []string{"5\n5", `\(5\)
\(5\)`, `\\(5\\)
\\(5\\)`} {
		raw, err := json.Marshal(map[string]any{
			"question": question, "subject": "数学", "answer_state": "blank", "student_answer": "",
			"recognition_confidence": .99, "ocr_signals": []string{}, "answer_bbox": nil,
		})
		if err != nil {
			t.Fatal(err)
		}
		target := k12.RecognitionLayoutTargetV2{TargetID: "target-4", SourceNumberPath: []string{"4"}, DisplayLabel: "4.", Region: k12.SourcePixelRegion{Width: 341, Height: 293}}
		parsed, err := parseRecognitionLayoutQuestionV2(raw, target, k12.RecognitionLayoutCompactV4)
		if err != nil {
			t.Fatalf("printed geometry labels %q rejected: %v", question, err)
		}
		if parsed.RawTranscription != question {
			t.Fatal("printed geometry labels were rewritten")
		}
	}
}

func TestFrozenLayoutKeepsRepeatedShortTargetsAndLegacyCropFilter(t *testing.T) {
	const recognition = `{"question":"5\n5","subject":"数学","answer_state":"blank","student_answer":"","recognition_confidence":0.99,"ocr_signals":[],"answer_bbox":null}`
	targets := []k12.RecognitionLayoutTargetV2{
		{TargetID: "diagram-4", SourceNumberPath: []string{"4"}, DisplayLabel: "4.", Region: k12.SourcePixelRegion{Width: 341, Height: 293}},
		{TargetID: "diagram-5", SourceNumberPath: []string{"5"}, DisplayLabel: "5.", Region: k12.SourcePixelRegion{Width: 341, Height: 293}},
	}
	raw := `{"items":[{"target_id":"t1","kind":"question","recognition":` + recognition + `},{"target_id":"t2","kind":"question","recognition":` + recognition + `}]}`
	result := classifyRecognitionLayoutBatchV2(raw, targets, k12.RecognitionLayoutCompactV4)
	if len(result.candidates) != 2 || len(result.outcomes) != 2 || result.candidates[0].CandidateID == result.candidates[1].CandidateID {
		t.Fatal("separate frozen targets were merged")
	}
	legacy, err := parseRecognizedQuestions(`[{"question":"5\n5","subject":"数学","answer_state":"blank","student_answer":""}]`)
	if err != nil || len(legacy) != 0 {
		t.Fatal("unscoped legacy crop filtering changed")
	}
	if _, err := parseRecognitionLayoutQuestionV2(json.RawMessage(`{"question":"","subject":"数学"}`), targets[0], k12.RecognitionLayoutCompactV4); err == nil {
		t.Fatal("empty source passed frozen layout validation")
	}
}
