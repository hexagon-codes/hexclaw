package k12

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hexagon-codes/hexclaw/internal/elementarymath"
)

const RecognitionImageScopeVersionV1 = "image_scope_v1"
const RecognitionImageSourceReviewPolicyV1 = "clear_language_solve_v1"
const RecognitionImageSourceUprightReviewPolicyV1 = "upright_context_v1"
const RecognitionImageSourceUprightReviewPolicyV2 = "upright_context_v2"
const RecognitionImageSourceUprightReviewPolicyV3 = "upright_answer_context_v3"
const RecognitionImageSourceComparisonPolicyV1 = "chinese_blank_layout_v1"
const RecognitionImageSourceComparisonPolicyV2 = "scoped_transcription_v2"
const RecognitionImageSourceComparisonPolicyV3 = "scoped_transcription_v3"
const RecognitionSharedReviewByReference = "by_reference_v1"
const RecognitionSharedReviewWithBatch = "by_reference_v2"
const RecognitionSharedReviewSingleView = "by_reference_v3"
const RecognitionSharedReviewWholeGroup = "by_reference_v4"
const RecognitionCurrentSolveInstruction = "current_message_v1"
const RecognitionSourceAbsolutePixels = "absolute_pixels_v1"

// RecognitionChineseBlankLayoutEnabled 让新来源策略保留原中文题面排版比较。
func RecognitionChineseBlankLayoutEnabled(policy string) bool {
	return policy == RecognitionImageSourceComparisonPolicyV1 || RecognitionScopedTranscriptionEnabled(policy)
}

func RecognitionScopedTranscriptionEnabled(policy string) bool {
	return policy == RecognitionImageSourceComparisonPolicyV2 || policy == RecognitionImageSourceComparisonPolicyV3
}

// RecognitionImageSourceUprightReviewEnabled 让新几何策略沿用原直立视图与来源证明。
func RecognitionImageSourceUprightReviewEnabled(policy string) bool {
	return policy == RecognitionImageSourceUprightReviewPolicyV1 || policy == RecognitionImageSourceUprightReviewPolicyV2 || policy == RecognitionImageSourceUprightReviewPolicyV3
}

// 范围输入随任务冻结；缺少版本的历史任务继续使用原有整页合同。
type RecognitionImageScopeInputV1 struct {
	Version                     string `json:"version"`
	MessageIntent               string `json:"message_intent,omitempty"`
	SolveInstructionPolicy      string `json:"solve_instruction_policy,omitempty"`
	SourceCoordinatePolicy      string `json:"source_coordinate_policy,omitempty"`
	Action                      string `json:"action,omitempty"`
	SourceReviewPolicy          string `json:"source_review_policy,omitempty"`
	SourceComparisonPolicy      string `json:"source_comparison_policy,omitempty"`
	IncludeSharedReviewRegions  bool   `json:"include_shared_review_regions,omitempty"`
	SharedReviewPolicy          string `json:"shared_review_policy,omitempty"`
	ExcludeObservedNonQuestions bool   `json:"exclude_observed_non_questions,omitempty"`
}

type RecognitionImageScopeDependencyV1 struct {
	ForOrders []int             `json:"for_orders"`
	Region    SourcePixelRegion `json:"region"`
	Text      string            `json:"text"`
}

type RecognitionImageScopeExclusionV1 struct {
	Order  int    `json:"order"`
	Reason string `json:"reason"`
}

type RecognitionImageSourceGapV1 struct {
	Order  int    `json:"order"`
	Kind   string `json:"kind"`
	Before string `json:"before"`
	After  string `json:"after"`
}

type RecognitionImageSourceRecoveryV1 struct {
	TextbookBindingID  string                      `json:"textbook_binding_id,omitempty"`
	TextbookManifestID string                      `json:"textbook_manifest_id,omitempty"`
	Edition            string                      `json:"edition,omitempty"`
	Volume             string                      `json:"volume,omitempty"`
	VectorRevisionID   string                      `json:"vector_revision_id,omitempty"`
	QueryDigest        string                      `json:"query_digest,omitempty"`
	SourceOffsetStart  int64                       `json:"source_offset_start,omitempty"`
	SourceOffsetEnd    int64                       `json:"source_offset_end,omitempty"`
	Gap                RecognitionImageSourceGapV1 `json:"gap"`
	State              string                      `json:"state"`
	AdoptedText        string                      `json:"adopted_text,omitempty"`
	SourceKind         string                      `json:"source_kind,omitempty"`
	DocumentID         string                      `json:"document_id,omitempty"`
	DocumentGeneration int64                       `json:"document_generation,omitempty"`
	SourceDigest       string                      `json:"source_digest,omitempty"`
	CitationDigest     string                      `json:"citation_digest,omitempty"`
	LogicalPage        int                         `json:"logical_page,omitempty"`
	PDFPage            int                         `json:"pdf_page,omitempty"`
	URL                string                      `json:"url,omitempty"`
}

// 来源上下文与 OCR 原文分离，随原任务运行文件及输入摘要冻结。
type RecognitionImageSourceContextV1 struct {
	PrintedQuestionReceipt *RecognitionPrintedQuestionReceiptV1 `json:"printed_question_receipt,omitempty"`
	SourceComparisonPolicy string                               `json:"source_comparison_policy,omitempty"`
	Version                string                               `json:"version,omitempty"`
	Action                 string                               `json:"action,omitempty"`
	ScopeDigest            string                               `json:"scope_digest"`
	TargetIDs              []string                             `json:"target_ids"`
	Materials              []RecognitionImageScopeDependencyV1  `json:"materials,omitempty"`
	Recoveries             []RecognitionImageSourceRecoveryV1   `json:"recoveries,omitempty"`
}

func RecognitionImageScopeInputIdentityV1(input *RecognitionImageScopeInputV1) string {
	if input == nil {
		return ""
	}
	raw, _ := json.Marshal(input)
	return recognitionLayoutSHA256(raw)
}

// 选择引用原始清单序号，持久目标标识仍由服务端生成。材料只读，不产生评估。
type RecognitionImageScopeV1 struct {
	Version        string                              `json:"version"`
	Source         string                              `json:"source"`
	SelectedOrders []int                               `json:"selected_orders"`
	Basis          string                              `json:"basis"`
	Dependencies   []RecognitionImageScopeDependencyV1 `json:"dependencies"`
	Excluded       []RecognitionImageScopeExclusionV1  `json:"excluded"`
	Gaps           []RecognitionImageSourceGapV1       `json:"gaps,omitempty"`
}

type recognitionImageScopeContextKey struct{}

func WithRecognitionImageScopeV1(ctx context.Context, input *RecognitionImageScopeInputV1) context.Context {
	if input == nil {
		return ctx
	}
	return context.WithValue(ctx, recognitionImageScopeContextKey{}, *input)
}

func RecognitionImageScopeInputFromContextV1(ctx context.Context) (RecognitionImageScopeInputV1, bool) {
	v, ok := ctx.Value(recognitionImageScopeContextKey{}).(RecognitionImageScopeInputV1)
	return v, ok && v.Version == RecognitionImageScopeVersionV1
}

func ParseRecognitionImageScopeV1(raw string) (*RecognitionImageScopeV1, error) {
	return RecognitionImageScopeForInputV1(raw, nil)
}

// RecognitionImageScopeForInputV1 使用接纳时冻结的策略生成同一物理回包的执行范围。
func RecognitionImageScopeForInputV1(raw string, input *RecognitionImageScopeInputV1) (*RecognitionImageScopeV1, error) {
	start, end := strings.Index(raw, "{"), strings.LastIndex(raw, "}")
	if start < 0 || end <= start {
		return nil, fmt.Errorf("image scope envelope is missing")
	}
	var envelope map[string]json.RawMessage
	payload := []byte(sanitizeInitialReadModelJSONV1(raw[start : end+1]))
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return nil, err
	}
	data, exists := envelope["scope"]
	if !exists {
		return nil, nil
	}
	// 特定模型把无缺口的空数组放在根节点。仅接纳没有歧义的空观察，
	// 不迁移非空缺口，不覆盖 scope 已声明的内容。
	var format string
	compact := json.Unmarshal(envelope["format"], &format) == nil && format == RecognitionLayoutInitialReadCompactFormatV1
	if gaps, ok := envelope["gaps"]; ok {
		var list []json.RawMessage
		var fields map[string]json.RawMessage
		if _, err := recognitionFinalAnswerObjectV1(payload, slices.Collect(maps.Keys(envelope))); err != nil ||
			!compact || json.Unmarshal(gaps, &list) != nil || list == nil || len(list) != 0 ||
			json.Unmarshal(data, &fields) != nil || fields["gaps"] != nil {
			return nil, fmt.Errorf("ambiguous image scope gaps")
		}
	}
	var scope RecognitionImageScopeV1
	// 仅首读协议允许共享材料沿用目标的 [x,y,width,height]。
	// 持久化与复核仍使用原有像素矩形和归属校验。
	wire := struct {
		*RecognitionImageScopeV1
		Dependencies []json.RawMessage `json:"dependencies"`
	}{RecognitionImageScopeV1: &scope}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return nil, err
	}
	if wire.Dependencies != nil {
		scope.Dependencies = make([]RecognitionImageScopeDependencyV1, len(wire.Dependencies))
	}
	for i, raw := range wire.Dependencies {
		dep := &scope.Dependencies[i]
		var fields struct {
			*RecognitionImageScopeDependencyV1
			Region json.RawMessage `json:"region"`
		}
		fields.RecognitionImageScopeDependencyV1 = dep
		item := json.NewDecoder(strings.NewReader(string(raw)))
		item.DisallowUnknownFields()
		if err := item.Decode(&fields); err != nil {
			return nil, err
		}
		if compact && len(fields.Region) > 0 && fields.Region[0] == '[' {
			box, err := initialReadCompactRegionV1(fields.Region)
			if _, keysErr := recognitionFinalAnswerObjectV1(raw, []string{"for_orders", "text", "region"}); keysErr != nil ||
				err != nil || box.X < 0 || box.Y < 0 || box.Width <= 0 || box.Height <= 0 {
				return nil, fmt.Errorf("invalid compact dependency region")
			}
			dep.Region = box
			continue
		}
		region := json.NewDecoder(strings.NewReader(string(fields.Region)))
		region.DisallowUnknownFields()
		if err := region.Decode(&dep.Region); err != nil || string(fields.Region) == "null" {
			return nil, fmt.Errorf("invalid image scope dependency region")
		}
	}
	if scope.Version != RecognitionImageScopeVersionV1 || (scope.Source != "explicit" && scope.Source != "inferred") || strings.TrimSpace(scope.Basis) == "" || len(scope.SelectedOrders) == 0 {
		return nil, fmt.Errorf("image scope identity is invalid")
	}
	// 本次消息可以独立给出纯图的设问。原图和原始观察不补字，实际尺寸仍须交叉复核。
	if singleCurrentDiagram(envelope, input, scope) {
		scope.Gaps = slices.DeleteFunc(scope.Gaps, func(gap RecognitionImageSourceGapV1) bool {
			return gap.Order == 1 && gap.Kind == "instruction" && gap.Before == "" && gap.After == ""
		})
	}
	// 可选缺口列表沿用冻结计划的 omitempty 表示，持久化前后的授权值必须一致。
	if len(scope.Gaps) == 0 {
		scope.Gaps = nil
	}
	// 纯图有时被重复标为本题自己的无文字材料。只消去完全落在同一原题内的
	// 空引用，不扩展视野，也不为缺图、跨题或缺字段的来源虚构材料。
	if input != nil && input.Version == RecognitionImageScopeVersionV1 && input.SourceComparisonPolicy == RecognitionImageSourceComparisonPolicyV3 &&
		len(scope.Dependencies) == 1 && len(scope.Excluded) == 0 && slices.Equal(scope.SelectedOrders, []int{1}) &&
		redundantDiagramRegion(envelope, scope.Dependencies[0]) {
		scope.Dependencies = scope.Dependencies[:0]
	}
	if input != nil && input.Version == RecognitionImageScopeVersionV1 && input.ExcludeObservedNonQuestions &&
		strings.TrimSpace(input.MessageIntent) == "" && scope.Source == "inferred" && len(scope.Excluded) == 0 {
		if excluded := inferredNonQuestionExclusions(payload, envelope, scope.SelectedOrders); len(excluded) > 0 {
			scope.Excluded = excluded
		}
	}
	return &scope, nil
}

const diagramQuantity = `(?:面积|周长|长度|体积|角度|度数)`

var diagramQuantityGoal = regexp.MustCompile(`(?:^|[^要])求.*` + diagramQuantity + `|(?:计算|算出|算一算).*` + diagramQuantity + `|` + diagramQuantity + `(?:是|为|等于)?多少`)
var diagramNegatedGoal = regexp.MustCompile(`(?:(?:不要|不用|无需|不需要|不必|别|勿).{0,8}|不(?:是)?\s*)(?:求|计算|算出|算一算|` + diagramQuantity + `)`)

// ExplicitDiagramGoal 识别本次明确给出的所求量；单独的“讲题”指令没有给出所求。
func ExplicitDiagramGoal(message string) bool {
	// “要求”中的“求”不能独立触发求解，否定也不能跨分句作用到另一动作。
	for _, clause := range strings.FieldsFunc(message, func(r rune) bool { return strings.ContainsRune("，,。；;！!？?\n", r) }) {
		if diagramQuantityGoal.MatchString(clause) && !diagramNegatedGoal.MatchString(clause) {
			return true
		}
	}
	return false
}

const diagramOrdinal = `[0-9一二三四五六七八九十百]+`

var diagramSelectedQuestion = regexp.MustCompile(`(第\s*)?(` + diagramOrdinal + `(?:\s*[、和及与,，]\s*` + diagramOrdinal + `)*)\s*[小道]?题`)
var diagramSelectedFigure = regexp.MustCompile(`[①-⑳]|图\s*[（(]?\s*(?:` + diagramOrdinal + `|[a-zA-Z])|第\s*` + diagramOrdinal + `\s*[幅张]?图`)

// 常用一、两位题号按规范中文写法比较，避免把“第四题”与印刷的“4.”分成两题。
func diagramQuestionNumber(value string) string {
	value = strings.Trim(strings.TrimSpace(value), "（）()、.．")
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 || n > 99 {
		return value
	}
	digits := [...]string{"", "一", "二", "三", "四", "五", "六", "七", "八", "九"}
	if n < 10 {
		return digits[n]
	}
	return strings.TrimPrefix(digits[n/10]+"十"+digits[n%10], "一")
}

// ExplicitDiagramGoalForTarget 仅用于单题纯标注图。题号依照冻结路径核对，
// 没有独立图号的标注不能证明用户指定了哪个子图。
func ExplicitDiagramGoalForTarget(message string, numberPath []string) bool {
	if !ExplicitDiagramGoal(message) || diagramSelectedFigure.MatchString(message) {
		return false
	}
	for _, match := range diagramSelectedQuestion.FindAllStringSubmatch(message, -1) {
		if match[1] == "" && match[2] == "一" {
			continue // “这一题”没有给出序号。
		}
		if len(numberPath) != 1 || diagramQuestionNumber(numberPath[0]) != diagramQuestionNumber(match[2]) {
			return false
		}
	}
	return true
}

func singleCurrentDiagram(envelope map[string]json.RawMessage, input *RecognitionImageScopeInputV1, scope RecognitionImageScopeV1) bool {
	if input == nil || input.Version != RecognitionImageScopeVersionV1 || input.Action != "solve" ||
		input.SourceComparisonPolicy != RecognitionImageSourceComparisonPolicyV3 || input.SolveInstructionPolicy != RecognitionCurrentSolveInstruction ||
		len(scope.Gaps) == 0 || !slices.Equal(scope.SelectedOrders, []int{1}) || len(scope.Excluded) != 0 {
		return false
	}
	var format string
	var targets []struct {
		Kind, Subject, Question string
		Number                  []string
	}
	return json.Unmarshal(envelope["format"], &format) == nil && format == RecognitionLayoutInitialReadCompactFormatV1 &&
		json.Unmarshal(envelope["targets"], &targets) == nil && len(targets) == 1 && targets[0].Subject == "数学" && targets[0].Kind == "question" &&
		ExplicitDiagramGoalForTarget(input.MessageIntent, targets[0].Number) &&
		elementarymath.IsNumericLabelSequence(RecognitionSourcePlainTextV1(targets[0].Question))
}

func redundantDiagramRegion(envelope map[string]json.RawMessage, dep RecognitionImageScopeDependencyV1) bool {
	if dep.Text != "" || !slices.Equal(dep.ForOrders, []int{1}) {
		return false
	}
	var format string
	var targets []struct {
		Kind, Subject string
		Region        json.RawMessage
	}
	var scope struct{ Dependencies []struct{ Text *string } }
	if json.Unmarshal(envelope["format"], &format) != nil || format != RecognitionLayoutInitialReadCompactFormatV1 ||
		json.Unmarshal(envelope["targets"], &targets) != nil || len(targets) != 1 || targets[0].Kind != "question" || targets[0].Subject != "数学" ||
		json.Unmarshal(envelope["scope"], &scope) != nil || len(scope.Dependencies) != 1 || scope.Dependencies[0].Text == nil {
		return false
	}
	box, err := initialReadCompactRegionV1(targets[0].Region)
	r := dep.Region
	return err == nil && box.X >= 0 && box.Y >= 0 && r.Width > 0 && r.Height > 0 && r.X >= box.X && r.Y >= box.Y &&
		r.Width <= box.Width && r.Height <= box.Height && r.X-box.X <= box.Width-r.Width && r.Y-box.Y <= box.Height-r.Height
}

// 仅当每个选中目标都是题、每个遗漏目标都是无题号且无作答事实的装饰项时补全范围。
// 任一项归属不明即保留原范围，由正常的完整性校验返回错误。
func inferredNonQuestionExclusions(rawEnvelope json.RawMessage, envelope map[string]json.RawMessage, selected []int) []RecognitionImageScopeExclusionV1 {
	var format string
	var targets []json.RawMessage
	if json.Unmarshal(envelope["format"], &format) != nil || format != RecognitionLayoutInitialReadCompactFormatV1 ||
		json.Unmarshal(envelope["targets"], &targets) != nil || len(targets) <= len(selected) || len(targets) > recognitionLayoutTargetLimitV2 {
		return nil
	}
	var scopeFields map[string]json.RawMessage
	if _, err := recognitionFinalAnswerObjectV1(rawEnvelope, slices.Collect(maps.Keys(envelope))); err != nil ||
		json.Unmarshal(envelope["scope"], &scopeFields) != nil {
		return nil
	}
	var declared []RecognitionImageScopeExclusionV1
	if _, err := recognitionFinalAnswerObjectV1(envelope["scope"], slices.Collect(maps.Keys(scopeFields))); err != nil ||
		json.Unmarshal(scopeFields["excluded"], &declared) != nil || declared == nil || len(declared) != 0 {
		return nil
	}
	included := make([]bool, len(targets))
	for _, order := range selected {
		if order < 1 || order > len(targets) || included[order-1] {
			return nil
		}
		included[order-1] = true
	}
	var excluded []RecognitionImageScopeExclusionV1
	for index, raw := range targets {
		fields, err := recognitionFinalAnswerObjectV1(raw, initialReadCompactTargetFieldsV1)
		var target struct {
			Kind, Label   string
			Number, Risks []string
			Confidence    *float64
		}
		if err != nil || json.Unmarshal(raw, &target) != nil {
			return nil
		}
		if included[index] {
			if target.Kind != "question" {
				return nil
			}
			continue
		}
		if target.Kind != "non_question" || len(target.Number) != 0 || target.Label != "" || len(target.Risks) != 0 ||
			target.Confidence != nil && *target.Confidence < 0.90 {
			return nil
		}
		// 不提供 section 或 shared 可引用对象；既有解码器同时验证题干、作答和框均为 null。
		if _, err := expandRecognitionInitialReadCompactTargetV1(fields, index, nil, nil, nil); err != nil {
			return nil
		}
		excluded = append(excluded, RecognitionImageScopeExclusionV1{Order: index + 1, Reason: target.Kind})
	}
	return excluded
}

// 全部观察与原响应逐项对照；选中精确集合不能代替原始候选完整性。
func ValidateRecognitionImageScopeSourceV1(plan RecognitionLayoutPlanV2, raw string) error {
	if plan.Scope == nil {
		return nil
	}
	entries, err := CanonicalRecognitionLayoutInitialReadEntriesV1(raw)
	if err != nil || len(entries) != len(plan.ObservedTargets) {
		return fmt.Errorf("image scope observation exact-set drifted")
	}
	for _, target := range plan.ObservedTargets {
		if target.ManifestOrder < 1 || target.ManifestOrder > len(entries) || target.OriginalRegion == nil {
			return fmt.Errorf("image scope observation order is invalid")
		}
		var entry RecognitionLayoutManifestTargetV2
		if json.Unmarshal(entries[target.ManifestOrder-1], &entry) != nil || entry.ManifestOrder != target.ManifestOrder || entry.Region != *target.OriginalRegion || !slices.Equal(entry.SourceNumberPath, target.SourceNumberPath) || entry.DisplayLabel != target.DisplayLabel || !slices.Equal(entry.SourceSectionPath, target.SourceSectionPath) || entry.SourceSectionLabel != target.SourceSectionLabel {
			return fmt.Errorf("image scope observation source drifted")
		}
		if target.ObservedAnswerRegion != nil {
			observed := RecognitionInitialReadAnswerRegionV1(entries[target.ManifestOrder-1])
			if observed == nil || *observed != *target.ObservedAnswerRegion {
				return fmt.Errorf("image scope answer observation source drifted")
			}
		}
	}
	return nil
}

func validateRecognitionImageScopeV1(plan RecognitionLayoutPlanV2) error {
	if plan.Scope == nil {
		if plan.ScopeInput != nil || len(plan.ObservedTargets) != 0 {
			return fmt.Errorf("legacy plan contains image scope fields")
		}
		return nil
	}
	if plan.InitialReadMode != RecognitionLayoutManifestWithContentV1 || plan.ScopeInput == nil || plan.ScopeInput.Version != RecognitionImageScopeVersionV1 || plan.Scope.Version != RecognitionImageScopeVersionV1 || len(plan.ObservedTargets) < len(plan.Targets) || len(plan.ObservedTargets) > recognitionLayoutTargetLimitV2 {
		return fmt.Errorf("image scope plan identity is invalid")
	}
	byOrder := make(map[int]RecognitionLayoutTargetV2, len(plan.ObservedTargets))
	for _, candidate := range plan.ObservedTargets {
		if candidate.ManifestOrder < 1 || candidate.ManifestOrder > len(plan.ObservedTargets) || byOrder[candidate.ManifestOrder].TargetID != "" {
			return fmt.Errorf("image scope candidate order is invalid")
		}
		byOrder[candidate.ManifestOrder] = candidate
	}
	selected := map[int]bool{}
	for _, order := range plan.Scope.SelectedOrders {
		if selected[order] || byOrder[order].TargetID == "" {
			return fmt.Errorf("image scope selection is invalid")
		}
		selected[order] = true
	}
	if len(selected) != len(plan.Targets) {
		return fmt.Errorf("image scope selected exact-set drifted")
	}
	for _, target := range plan.Targets {
		if !selected[target.ManifestOrder] || !reflect.DeepEqual(target, byOrder[target.ManifestOrder]) {
			return fmt.Errorf("image scope execution target drifted")
		}
	}
	accounted := map[int]bool{}
	for order := range selected {
		accounted[order] = true
	}
	for _, exclusion := range plan.Scope.Excluded {
		if accounted[exclusion.Order] || byOrder[exclusion.Order].TargetID == "" || strings.TrimSpace(exclusion.Reason) == "" {
			return fmt.Errorf("image scope exclusion is invalid")
		}
		accounted[exclusion.Order] = true
	}
	if len(accounted) != len(byOrder) {
		return fmt.Errorf("image scope does not account for all candidates")
	}
	for _, dependency := range plan.Scope.Dependencies {
		if strings.TrimSpace(dependency.Text) == "" || len(dependency.ForOrders) == 0 || dependency.Region.X < 0 || dependency.Region.Y < 0 || dependency.Region.Width <= 0 || dependency.Region.Height <= 0 {
			return fmt.Errorf("image scope dependency is invalid")
		}
		seen := map[int]bool{}
		for _, order := range dependency.ForOrders {
			if !selected[order] || seen[order] {
				return fmt.Errorf("image scope dependency target is invalid")
			}
			seen[order] = true
		}
	}
	for _, gap := range plan.Scope.Gaps {
		// 整段笔迹可能没有可辨锚点，仍保留为未决观察；印刷缺口继续要求可见来源。
		if !selected[gap.Order] || (gap.Kind != "quotation" && gap.Kind != "instruction" && gap.Kind != "condition" && gap.Kind != "handwriting") || (gap.Kind != "handwriting" && strings.TrimSpace(gap.Before+gap.After) == "") {
			return fmt.Errorf("image source gap is invalid")
		}
	}
	return nil
}
