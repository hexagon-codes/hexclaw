package usecase

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/hexagon-codes/hexclaw/internal/elementarymath"
	"github.com/hexagon-codes/hexclaw/scenarios/k12"
)

// ProblemKind 描述识别题目的结构身份。compound_parent 只保存公共题干，不产生
// Attempt/Assessment；subproblem 保存增量题干并独立确认、定位和批改。
type ProblemKind string

const (
	ProblemKindStandalone     ProblemKind = "standalone"
	ProblemKindCompoundParent ProblemKind = "compound_parent"
	ProblemKindSubproblem     ProblemKind = "subproblem"
)

// OCRRiskReason 是跨 Desktop/API 可稳定判断的确认原因码，不把模型自然语言当协议。
type OCRRiskReason string

const (
	OCRRiskFraction            OCRRiskReason = "fraction"
	OCRRiskDecimalPoint        OCRRiskReason = "decimal_point"
	OCRRiskNegativeSign        OCRRiskReason = "negative_sign"
	OCRRiskUnit                OCRRiskReason = "unit"
	OCRRiskErasure             OCRRiskReason = "erasure"
	OCRRiskEvidenceConflict    OCRRiskReason = "evidence_conflict"
	OCRRiskLowConfidence       OCRRiskReason = "low_confidence"
	OCRRiskUnclearHandwriting  OCRRiskReason = "unclear_handwriting"
	OCRRiskSubjectUndetermined OCRRiskReason = "subject_undetermined"
	OCRRiskCanonicalInvalid    OCRRiskReason = "canonical_parse_failed"
)

const ocrConfidenceConfirmationThreshold = 0.90

var (
	evidenceNewline         = regexp.MustCompile(`\\n(?:\b|([0-9]))`)
	answerDisplayNewline    = regexp.MustCompile(`\\n(?:\b|([0-9]|[xX]\s*[=＝]))`)
	evidenceNumericFraction = regexp.MustCompile(`\b([0-9]+(?:\.[0-9]+)?)\s*/\s*([0-9]+(?:\.[0-9]+)?)\b`)
	completeRatioQuestion   = regexp.MustCompile(`^把\(([0-9]+)\)/\(([0-9]+)\)[:：∶]\(([0-9]+)\)/\(([0-9]+)\)化成(?:最简单的整数比|最簡單的整數比)。?$`)
	explicitAnswerLine      = regexp.MustCompile(`^(?:答\s*[:：]\s*(?:是|为)?|答案\s*(?:是|为|[:：]))\s*`)
)

var ocrReasonOrder = []OCRRiskReason{
	OCRRiskFraction,
	OCRRiskDecimalPoint,
	OCRRiskNegativeSign,
	OCRRiskUnit,
	OCRRiskErasure,
	OCRRiskEvidenceConflict,
	OCRRiskLowConfidence,
	OCRRiskUnclearHandwriting,
	OCRRiskSubjectUndetermined,
	OCRRiskCanonicalInvalid,
}

// EvaluateOCRConfirmationRisk 以确定性规则生成确认原因。分数、单位、负号和小数点
// 是识别到的内容形态，不等于识别不确定；清晰且高置信的格式事实自动冻结。只有证据
// 缺失/不足、涂改、字迹不清或多观察冲突才要求家长确认。
func EvaluateOCRConfirmationRisk(q RecognizedQuestion) RecognizedQuestion {
	return EvaluateOCRConfirmationRiskForInitialReadMode(q, "")
}

// EvaluateOCRConfirmationRiskForInitialReadMode 按任务冻结的首读模式重算风险。
func EvaluateOCRConfirmationRiskForInitialReadMode(q RecognizedQuestion, initialReadMode string) RecognizedQuestion {
	q = normalizeRecognizedQuestionFacts(q)
	reasons := make(map[OCRRiskReason]struct{}, len(q.ConfirmationReasons)+4)
	for _, reason := range q.ConfirmationReasons {
		// 旧检查点中的内容形态原因与 evidence_conflict 均按当前事实重算，
		// 避免已合并的多行互补证据永久停留在确认态。
		// 类型化恢复记录只保存风险结论时，缺少原始观察不能反证冲突已经消失。
		if reason == OCRRiskEvidenceConflict && len(q.EvidenceTranscriptions) == 0 &&
			len(q.AnswerEvidenceTranscriptions) == 0 {
			reasons[reason] = struct{}{}
		}
		if reason != OCRRiskEvidenceConflict && independentOCRUncertaintyReason(reason) {
			reasons[reason] = struct{}{}
		}
	}
	for _, signal := range q.OCRSignals {
		normalizedSignal := strings.ToLower(strings.TrimSpace(signal))
		if strings.HasPrefix(normalizedSignal, "source_gap_") && normalizedSignal != "source_gap_handwriting" {
			reasons[OCRRiskLowConfidence] = struct{}{}
		}
		switch normalizedSignal {
		case "erasure", "erasure_detected":
			reasons[OCRRiskErasure] = struct{}{}
		case "conflict", "evidence_conflict":
			reasons[OCRRiskEvidenceConflict] = struct{}{}
		case "unclear", "unclear_handwriting":
			reasons[OCRRiskUnclearHandwriting] = struct{}{}
		}
		// 视觉模型偶尔违反枚举协议，直接把“遮挡/重叠但看似清晰”等观察写入信号。
		// 这类原题证据不能被高分数覆盖；保留原始信号并降为低置信，阻止自动冻结。
		if recognitionSignalIndicatesSourceOcclusion(normalizedSignal) {
			// 完整的两次题干观察一致时，边缘裁切的可能性不等于已经缺失题干。
			potentialCut := strings.Contains(normalizedSignal, "轻微裁切风险") &&
				!recognitionSignalIndicatesSourceOcclusion(strings.ReplaceAll(normalizedSignal, "轻微裁切风险", ""))
			completeReadings := len(q.EvidenceTranscriptions) == 2 && strings.TrimSpace(q.RawTranscription) != ""
			for _, value := range q.EvidenceTranscriptions {
				completeReadings = completeReadings && strings.TrimSpace(value) != "" &&
					!evidenceTranscriptionsConflict(q.RawTranscription, []string{q.RawTranscription, value}, "")
			}
			if !potentialCut || !completeReadings {
				reasons[OCRRiskLowConfidence] = struct{}{}
			} else if q.RecognitionConfidence != nil && *q.RecognitionConfidence >= ocrConfidenceConfirmationThreshold {
				onlyPotentialCut := true
				for _, observation := range q.OCRSignals {
					onlyPotentialCut = onlyPotentialCut && !recognitionSignalIndicatesSourceOcclusion(
						strings.ReplaceAll(strings.ToLower(observation), "轻微裁切风险", ""))
				}
				if onlyPotentialCut {
					delete(reasons, OCRRiskLowConfidence)
				}
			}
		}
	}
	if source := q.ImageSourceContext; source != nil && source.Version == k12.RecognitionImageScopeVersionV1 {
		for _, recovery := range source.Recoveries {
			if recovery.State == "verified" {
				continue
			}
			if recovery.Gap.Kind == "handwriting" {
				if source.Action != "solve" {
					reasons[OCRRiskUnclearHandwriting] = struct{}{}
				}
			} else {
				reasons[OCRRiskLowConfidence] = struct{}{}
			}
		}
	}
	if questionEvidenceTranscriptionsConflictForInitialReadMode(q, initialReadMode) ||
		answerEvidenceTranscriptionsConflict(q.AnswerRawTranscription, q.AnswerEvidenceTranscriptions) {
		reasons[OCRRiskEvidenceConflict] = struct{}{}
	}
	if q.RecognitionConfidence != nil && *q.RecognitionConfidence < ocrConfidenceConfirmationThreshold {
		reasons[OCRRiskLowConfidence] = struct{}{}
	}
	if verifiedImageSourceIsOnlyRiskV1(q) {
		delete(reasons, OCRRiskLowConfidence)
	}
	if q.AnswerState == AnswerStateUnclear {
		reasons[OCRRiskUnclearHandwriting] = struct{}{}
	}
	if strings.TrimSpace(q.Subject) == "" {
		reasons[OCRRiskSubjectUndetermined] = struct{}{}
	}
	if !CanonicalMarkdownValid(q.CanonicalMarkdown) ||
		(q.AnswerState == AnswerStatePresent && !CanonicalMarkdownValid(q.AnswerCanonicalMarkdown)) {
		reasons[OCRRiskCanonicalInvalid] = struct{}{}
	}
	q.ConfirmationReasons = nil
	for _, reason := range ocrReasonOrder {
		if _, ok := reasons[reason]; ok {
			q.ConfirmationReasons = append(q.ConfirmationReasons, reason)
		}
	}
	q.ConfirmationRequired = len(q.ConfirmationReasons) > 0
	return q
}

func recognitionSignalIndicatesSourceOcclusion(signal string) bool {
	for _, marker := range []string{
		"重叠", "遮挡", "覆盖", "被挡", "看不清", "无法辨认", "模糊", "裁切",
		"overlap", "occlud", "obscur", "unreadable", "cropped", "cut off",
	} {
		if strings.Contains(signal, marker) {
			return true
		}
	}
	return false
}

func independentOCRUncertaintyReason(reason OCRRiskReason) bool {
	switch reason {
	case OCRRiskErasure,
		OCRRiskEvidenceConflict,
		OCRRiskLowConfidence,
		OCRRiskUnclearHandwriting,
		OCRRiskSubjectUndetermined,
		OCRRiskCanonicalInvalid:
		return true
	default:
		return false
	}
}

func distinctEvidenceCount(values []string) int {
	set := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.Join(strings.Fields(CanonicalPlainTextFallback(value)), " ")
		if value != "" {
			set[value] = struct{}{}
		}
	}
	return len(set)
}

// questionEvidenceTranscriptionsConflict 仅在比较视图去掉明确属于本题的题号。
// 作答及缺少可靠题号身份的文本保持原样，不能把小数或正文枚举当作编号删除。
func questionEvidenceTranscriptionsConflict(q RecognizedQuestion) bool {
	return questionEvidenceTranscriptionsConflictForInitialReadMode(q, "")
}

func questionEvidenceTranscriptionsConflictForInitialReadMode(q RecognizedQuestion, initialReadMode string) bool {
	conflicts := func(raw string, values []string) bool {
		if q.Subject == "数学" && len(q.SourceNumberPath) >= 2 {
			raw = ignoreCircleDiagramLegendArrow(q, raw)
			normalized := make([]string, len(values))
			for i, value := range values {
				normalized[i] = ignoreCircleDiagramLegendArrow(q, value)
			}
			values = normalized
		}
		if q.Subject == "数学" && scopedMaterialReadingsEquivalent(q, raw, values) {
			return false
		}
		if q.Subject == "数学" && sequentialWorkReadingsEquivalent(raw, values) {
			return false
		}
		if q.Subject == "数学" {
			for _, value := range values {
				// 去空白后的视图相同不能反证数字分词相同，避免 2 3 4 与 234 合并。
				if k12.RecognitionSourceComparisonV1(raw) == k12.RecognitionSourceComparisonV1(value) &&
					!k12.RecognitionSourceQuestionsEqualV1(raw, value) {
					return true
				}
			}
		}
		if q.Subject == "语文" && q.ImageSourceContext != nil && q.ImageSourceContext.Version == k12.RecognitionImageScopeVersionV1 {
			normalized := make([]string, len(values))
			for i, value := range values {
				normalized[i] = scopedChinesePrintedQuestionComparisonV1(q, value)
			}
			return evidenceTranscriptionsConflict(scopedChinesePrintedQuestionComparisonV1(q, raw), normalized, q.AnswerRawTranscription)
		}
		if sixNumberQuestionSourcesEquivalent(raw, values, initialReadMode) {
			return false
		}
		return evidenceTranscriptionsConflict(raw, values, q.AnswerRawTranscription)
	}
	if len(q.SourceNumberPath) != 1 {
		return conflicts(q.RawTranscription, q.EvidenceTranscriptions)
	}
	number := q.SourceNumberPath[0]
	if number == "" || strings.Trim(number, "0123456789") != "" {
		return conflicts(q.RawTranscription, q.EvidenceTranscriptions)
	}
	trimNumber := func(value string) string {
		return diagramComparisonText(q, k12.RecognitionQuestionSourceTextV1(value, q.SourceNumberPath, q.DisplayLabel))
	}
	values := make([]string, len(q.EvidenceTranscriptions))
	for i, value := range q.EvidenceTranscriptions {
		switch {
		case strings.HasPrefix(value, "手写："):
			values[i] = value
		case strings.HasPrefix(value, "印刷体："):
			values[i] = "印刷体：" + trimNumber(strings.TrimPrefix(value, "印刷体："))
		default:
			values[i] = trimNumber(value)
		}
	}
	return conflicts(trimNumber(q.RawTranscription), values)
}

var mathWorkLineSuffix = regexp.MustCompile(`((?:列式|算式)[：:])[ \t\x{3000}]*[_＿]+[ \t\x{3000}]*$`)
var mathEmptyPrintedSlot = regexp.MustCompile(`\((?:[ \t\x{3000}]|\\{1,2}(?:quad|qquad|,|;))*\)`)
var mathEmptyFractionSlot = regexp.MustCompile(`\\frac\s*\{[□▢_＿\s\p{Zs}\\]+\}\s*\{[□▢_＿\s\p{Zs}\\]+\}`)
var mathLiteralFraction = regexp.MustCompile(`\\frac\s*\{([0-9]+(?:\.[0-9]+)?)\}\s*\{([0-9]+(?:\.[0-9]+)?)\}`)
var mathPlainLiteralFraction = regexp.MustCompile(`\b([0-9]+(?:\.[0-9]+)?)/([0-9]+(?:\.[0-9]+)?)\b`)
var mathRepeatedFractionGroup = regexp.MustCompile(`\(\(([0-9]+(?:\.[0-9]+)?/[0-9]+(?:\.[0-9]+)?)\)\)`)
var mathDiagramReadingLabel = regexp.MustCompile(`(?m)^图(?:示|中标注)?[：:]`)
var printedRemainderDots = regexp.MustCompile(`([0-9])\s*\\ldots\s*\\ldots\s*([0-9])`)

var mathPrintedAreaUnitLayout = regexp.MustCompile(`\\+(?:mathrm|text)\s*\{([^{}]*)\}\s*\^\s*(?:2|\{2\})`)

// 只在比较副本中剥离同一已冻结范围的完整材料前缀，保留局部题面与数学空位。
func scopedMaterialReadingsEquivalent(q RecognizedQuestion, raw string, values []string) bool {
	source := q.ImageSourceContext
	if source == nil || source.Version != k12.RecognitionImageScopeVersionV1 || source.ScopeDigest == "" || len(source.TargetIDs) == 0 || len(values) < 2 {
		return false
	}
	plain := func(value string) string {
		value = diagramClauseComma.ReplaceAllString(value, "$1，$2")
		value = strings.NewReplacer(`\\(`, `\(`, `\\)`, `\)`, `\\[`, `\[`, `\\]`, `\]`).Replace(value)
		value = mathRepeatedTeXCommand.ReplaceAllString(value, `\$1`)
		if source.SourceComparisonPolicy == k12.RecognitionImageSourceComparisonPolicyV3 {
			value = printedRemainderDots.ReplaceAllString(value, "$1……$2")
		}
		value = strings.NewReplacer(`\square`, "□", `\Box`, "□").Replace(value)
		value = mathDiagramReadingLabel.ReplaceAllString(value, "图：")
		value = strings.ReplaceAll(value, "计算过程中“", "推算过程中“")
		// 已知面积单位的字形排版等价；未知符号、单位值与原始观察不改写。
		value = mathPrintedAreaUnitLayout.ReplaceAllStringFunc(value, func(layout string) string {
			parts := mathPrintedAreaUnitLayout.FindStringSubmatch(layout)
			unit := strings.TrimSpace(parts[1]) + "²"
			if elementarymath.NormalizeUnit(unit) == "" {
				return layout
			}
			return unit
		})
		// 空白分数框和横线都是未填写区域；数字分数按同一完整字面量比较。
		value = mathEmptyFractionSlot.ReplaceAllString(value, "____")
		value = mathLiteralFraction.ReplaceAllString(value, "($1/$2)")
		value = mathPlainLiteralFraction.ReplaceAllString(value, "($1/$2)")
		for mathRepeatedFractionGroup.MatchString(value) {
			value = mathRepeatedFractionGroup.ReplaceAllString(value, "($1)")
		}
		// 原题比较不能消费 Markdown 标记：星号等字符可能承载真实数学运算。
		return CanonicalPlainTextFallback(mathEmptyPrintedSlot.ReplaceAllString(value, "()"))
	}
	type scopedDiagramRows struct {
		pattern *regexp.Regexp
		text    string
	}
	var diagramRows []scopedDiagramRows
	var diagramTexts []string
	for _, material := range source.Materials {
		diagramTexts = append(diagramTexts, material.Text)
	}
	// 本题图示也可直接写在冻结转写中，不必另列为共享材料；只提取完整连续数量行。
	for _, reading := range values {
		var rows []string
		for _, line := range append(strings.Split(reading, "\n"), "") {
			row := strings.TrimSpace(plain(line))
			if row != "" {
				first := []rune(row)[0]
				if unicode.IsDigit(first) || first == '(' || first == '（' {
					rows = append(rows, row)
					continue
				}
			}
			if len(rows) >= 2 {
				diagramTexts = append(diagramTexts, strings.Join(rows, "\n"))
			}
			rows = nil
		}
	}
	for _, text := range diagramTexts {
		var rows []string
		for _, line := range strings.Split(text, "\n") {
			row := strings.Join(strings.Fields(plain(line)), "")
			if row != "" {
				rows = append(rows, row)
			}
		}
		if len(rows) < 2 {
			continue
		}
		parts, numeric := make([]string, 0, len(rows)), true
		for _, row := range rows {
			first := []rune(row)[0]
			if !unicode.IsDigit(first) && first != '(' && first != '（' {
				numeric = false
				break
			}
			var pattern strings.Builder
			characters := []rune(row)
			for i, char := range characters {
				pattern.WriteString(regexp.QuoteMeta(string(char)))
				// 数字及小数点内部不吸收空白，不能把独立数字合并成一个数。
				insideNumber := false
				if i+1 < len(characters) {
					next := characters[i+1]
					insideNumber = unicode.IsDigit(char) && unicode.IsDigit(next) ||
						unicode.IsDigit(char) && next == '.' && i+2 < len(characters) && unicode.IsDigit(characters[i+2]) ||
						char == '.' && i > 0 && unicode.IsDigit(characters[i-1]) && unicode.IsDigit(next)
				}
				if !insideNumber {
					pattern.WriteString(`[\s\p{Zs}]*`)
				}
			}
			parts = append(parts, pattern.String())
		}
		if numeric {
			pattern := `(?:图[:：][\s\p{Zs}]*)?` + strings.Join(parts, `[\s\p{Zs}；;。]*`) + `[\s\p{Zs}；;。]*`
			diagramRows = append(diagramRows, scopedDiagramRows{regexp.MustCompile(pattern), strings.Join(rows, "\n") + "\n"})
		}
	}
	var materials []string
	for _, material := range source.Materials {
		// 复读可省略独立的上级指导语，仍引用同一材料中完整的后续行；
		// 只接受冻结文本的整行后缀，不按任意短语或数值截取条件。
		lines := strings.Split(material.Text, "\n")
		for i := range lines {
			if text := plain(strings.Join(lines[i:], "\n")); text != "" {
				materials = append(materials, text)
			}
		}
	}
	trim := func(value string) string {
		// 只忽略没有数值或关系的容量图标签行；单位必须与同题冻结材料一致。
		// 原始观察不改写，任何额外条件、数值或异单位仍参与题干冲突比较。
		value = mathCapacityDiagramLabelLine.ReplaceAllStringFunc(value, func(line string) string {
			match := mathCapacityDiagramLabelLine.FindStringSubmatch(line)
			unit := elementarymath.NormalizeUnit(match[2])
			for _, material := range source.Materials {
				for _, observed := range mathPrintedUnit.FindAllString(material.Text, -1) {
					if unit != "" && elementarymath.NormalizeUnit(observed) == unit {
						return match[1]
					}
				}
			}
			return line
		})
		// 作答标签后的空白横线不承载题目条件；含数值或算式的行不匹配。
		value = mathWorkLineSuffix.ReplaceAllString(strings.TrimSpace(value), "$1")
		value = plain(value)
		// 同一冻结图的完整数量行可换行或用分号分隔，行内数字、单位与关系逐字匹配。
		for _, diagram := range diagramRows {
			value = diagram.pattern.ReplaceAllStringFunc(value, func(observed string) string {
				withoutLabel := strings.TrimPrefix(strings.TrimPrefix(observed, "图："), "图:")
				// 行间排版也不能合并数字；先比较原片段，再生成统一的图示视图。
				if !k12.RecognitionSourceQuestionsEqualV1(withoutLabel, diagram.text) {
					return observed
				}
				return diagram.text
			})
		}
		// 图示标题只修饰已冻结的完整材料，不承载另一组数量或条件。
		for _, material := range materials {
			value = strings.ReplaceAll(value, "图："+material, material)
		}
		for {
			longest := ""
			for _, material := range materials {
				if len(material) > len(longest) && len(value) > len(material) && strings.HasPrefix(value, material) {
					longest = material
				}
			}
			if longest == "" {
				break
			}
			value = strings.TrimSpace(strings.TrimPrefix(value, longest))
		}
		// 只在同一冻结引句后紧接本题明确的小问指令时分离引句。
		// 不在任意位置删词，其他题号、图号、数字与单位仍参与比较。
		if len(q.SourceNumberPath) > 1 && q.AnswerState == AnswerStateBlank {
			lead, tail, found := strings.Cut(stripReviewMaterialParentNumber(q, value), "。")
			tail = strings.TrimSpace(tail)
			if found && lead != "" && tail != "" {
				for _, material := range source.Materials {
					parent, labels, complete := strings.Cut(stripReviewMaterialParentNumber(q, strings.TrimSpace(material.Text)), "。")
					if complete && sharedReferenceMaterial(material) && k12.RecognitionSourceQuestionsEqualV1(plain(parent), lead) {
						if local := localDiagramInstruction(q, tail, labels); local != "" {
							value = local
							break
						}
					}
				}
			}
		}
		value = scopedDiagramQuestionText(q, value)
		// 首读把印刷编号放在元数据，复读可能再次写入正文；只去掉本题括号编号
		// 后紧接明确指令词的前缀，不把算式中的括号数或其他题号当作编号。
		value = stripPrintedInstructionNumber(q, value)
		// 无数值的列式标签不改变印刷等式；其后存在实际内容时仍完整保留。
		probe := strings.TrimRight(value, " :：\t\r\n_＿")
		for _, label := range []string{"列式", "算式"} {
			if strings.HasSuffix(probe, label) {
				return strings.TrimSpace(strings.TrimSuffix(probe, label))
			}
		}
		return value
	}
	current := trim(raw)
	if current == "" {
		return false
	}
	for _, value := range values {
		if !k12.RecognitionSourceQuestionsEqualV1(trim(value), current) {
			return false
		}
	}
	return true
}

var mathPrintedUnit = regexp.MustCompile(elementarymath.UnitPattern())
var completeSequentialWorkQuestion = regexp.MustCompile(`^一项工程甲单独[0-9]+(?:\.[0-9]+)?天完成乙单独[0-9]+(?:\.[0-9]+)?天完成这项工程先由甲做了若干天然后由乙单独完成(?:剩下|余下)工作从头至尾(?:只用|共用)[0-9]+(?:\.[0-9]+)?天完成(?:求|那么)甲乙各工作几天[？?]$`)

// 仅在完整的先甲后乙工程题中比较固定同义措辞，所有数值、角色与先后关系仍须相同。
func sequentialWorkReadingsEquivalent(raw string, values []string) bool {
	if len(values) < 2 {
		return false
	}
	view := func(value string) string {
		value = k12.RecognitionSourceComparisonV1(value)
		if !completeSequentialWorkQuestion.MatchString(value) {
			return ""
		}
		return strings.NewReplacer("完成余下工作", "完成剩下工作", "从头至尾只用", "从头至尾共用", "完成那么甲乙", "完成求甲乙").Replace(value)
	}
	current := view(raw)
	if current == "" {
		return false
	}
	for _, value := range values {
		if view(value) != current {
			return false
		}
	}
	return true
}

var mathRepeatedTeXCommand = regexp.MustCompile(`\\{2,}(frac|text|times|div|cdot|leq|geq|neq|square|Box)\b`)
var mathCapacityDiagramLabelLine = regexp.MustCompile(`(?m)(^|[。？?\n])[\t ]*图(?:[中上]?(?:示|标注|标签|标记|文字)|[中上])[：:][\t ]*已用空间[，,、][\t ]*剩余空间[，,、][\t ]*共[？?][\t ]*(` + elementarymath.UnitPattern() + `)(?:[。.]|[\t ]*$)`)

func stripPrintedInstructionNumber(q RecognizedQuestion, value string) string {
	if len(q.SourceNumberPath) == 0 {
		return value
	}
	parentheses := strings.NewReplacer("（", "(", "）", ")")
	own := parentheses.Replace(q.SourceNumberPath[len(q.SourceNumberPath)-1])
	candidate := parentheses.Replace(strings.TrimSpace(value))
	if strings.HasPrefix(own, "(") && strings.HasSuffix(own, ")") && strings.HasPrefix(candidate, own) {
		rest := strings.TrimSpace(strings.TrimPrefix(candidate, own))
		if len(q.SourceNumberPath) > 1 && strings.HasPrefix(rest, "将") && diagramFigureReference.MatchString(rest) {
			return rest
		}
		for _, instruction := range []string{"先求", "再求", "根据", "列式", "计算", "求"} {
			if strings.HasPrefix(rest, instruction) {
				return rest
			}
		}
	}
	return value
}

var chinesePrintedBlankRunV1 = regexp.MustCompile(`[_＿]{2,}`)

func verifiedImageSourceIsOnlyRiskV1(q RecognizedQuestion) bool {
	source := q.ImageSourceContext
	if source == nil || source.Version != k12.RecognitionImageScopeVersionV1 || len(source.Recoveries) == 0 || len(q.OCRSignals) == 0 {
		return false
	}
	covered := map[string]bool{}
	for _, recovery := range source.Recoveries {
		if recovery.State != "verified" || recovery.AdoptedText == "" || recovery.SourceDigest == "" || recovery.CitationDigest == "" || !strings.Contains(q.RawTranscription, recovery.Gap.Before) || !strings.Contains(q.RawTranscription, recovery.Gap.After) {
			return false
		}
		switch recovery.Gap.Kind {
		case "quotation":
			if recovery.DocumentID == "" || recovery.DocumentGeneration < 1 || recovery.TextbookBindingID == "" || recovery.TextbookManifestID == "" {
				return false
			}
		case "instruction", "condition":
			if recovery.SourceKind == "knowledge_same_exercise" {
				if recovery.DocumentID == "" || recovery.DocumentGeneration < 1 {
					return false
				}
			} else if recovery.SourceKind != "web_same_exercise" || recovery.URL == "" {
				return false
			}
		default:
			return false
		}
		covered["source_gap_"+recovery.Gap.Kind] = true
	}
	for _, signal := range q.OCRSignals {
		if !covered[strings.TrimSpace(signal)] {
			return false
		}
	}
	return true
}

// 填空线长度与跨行排版不是题干差异；只消除已证实的同一仿写连接排版，保留文字、数值和否定。
func chinesePrintedBlankComparisonV1(value string) string {
	value = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, value)
	value = chinesePrintedBlankRunV1.ReplaceAllString(value, "□")
	return strings.ReplaceAll(value, "□，我也", "□。我也")
}

// 新策略下仿写指令末尾的答题横线只是书写区，不省略题内空位或指令文字。
func scopedChinesePrintedQuestionComparisonV1(q RecognizedQuestion, value string) string {
	source := q.ImageSourceContext
	if source == nil || source.Version != k12.RecognitionImageScopeVersionV1 || source.Action != "solve" || !k12.RecognitionChineseBlankLayoutEnabled(source.SourceComparisonPolicy) {
		return chinesePrintedBlankComparisonV1(value)
	}
	return k12.RecognitionChineseSolvePrintedComparisonV1(value)
}

// 六数题只在首读合同内比较完整题干；角色封套、片段和任一异议观察不能被其余来源覆盖。
func sixNumberQuestionSourcesEquivalent(raw string, values []string, initialReadMode string) bool {
	if initialReadMode != k12.RecognitionLayoutManifestWithContentV1 || len(values) == 0 {
		return false
	}
	for _, value := range values {
		if !elementarymath.SixNumberBalanceSourcesEquivalentV1(raw, value) {
			return false
		}
	}
	return true
}

// 只在完整化简比题干的比较副本中容许固定繁简措辞，不改数字、比项顺序或原转写。
func completeRatioQuestionSourcesEquivalent(raw string, values []string) bool {
	operands := func(value string) []string {
		value = evidenceNumericFraction.ReplaceAllString(value, `\frac{$1}{$2}`)
		value = strings.ReplaceAll(value, `\ `, " ")
		value = strings.Join(strings.Fields(CanonicalPlainTextFallback(value)), "")
		match := completeRatioQuestion.FindStringSubmatch(value)
		if len(match) != 5 {
			return nil
		}
		return match[1:]
	}
	base := operands(raw)
	if len(base) == 0 || len(values) == 0 {
		return false
	}
	for _, value := range values {
		current := operands(value)
		if len(current) != len(base) || strings.Join(current, ":") != strings.Join(base, ":") {
			return false
		}
	}
	return true
}

// answerEvidenceTranscriptionsConflict 只在比较视图统一独立答案行的位置和引导词。
// 演算行仍逐字、按原顺序比较；不按最终数值一致吞掉缺失步骤或不同演算。
func answerEvidenceTranscriptionsConflict(transcription string, values []string) bool {
	if !evidenceTranscriptionsConflict(transcription, values, "") {
		return false
	}
	// 单行结果可带一个前导等号；仅比较完整读数，不据此删除中间演算。
	trimLeadingEquals := func(value string) string {
		value = strings.TrimSpace(CanonicalPlainTextFallback(value))
		if strings.HasPrefix(value, "＝") {
			return strings.TrimPrefix(value, "＝")
		}
		return strings.TrimPrefix(value, "=")
	}
	readings := make([]string, len(values))
	for index, value := range values {
		readings[index] = trimLeadingEquals(value)
	}
	if !evidenceTranscriptionsConflict(trimLeadingEquals(transcription), readings, "") {
		return false
	}
	canonical, ok := canonicalAnswerEvidenceLineOrder(transcription)
	if !ok {
		return true
	}
	for index, value := range values {
		readings[index], ok = canonicalAnswerEvidenceLineOrder(value)
		if !ok {
			return true
		}
	}
	return evidenceTranscriptionsConflict(canonical, readings, "")
}

func canonicalAnswerEvidenceLineOrder(value string) (string, bool) {
	value = evidenceNewline.ReplaceAllString(value, "\n$1")
	var lines []string
	for _, line := range strings.Split(value, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) < 2 {
		return "", false
	}
	answerIndex, answer := -1, ""
	for index, line := range lines {
		prefix := explicitAnswerLine.FindStringIndex(line)
		if prefix == nil {
			continue
		}
		if answerIndex >= 0 || (index != 0 && index != len(lines)-1) {
			return "", false
		}
		answerIndex, answer = index, strings.TrimSpace(line[prefix[1]:])
	}
	if answerIndex < 0 || answer == "" {
		return "", false
	}
	working := append([]string(nil), lines[:answerIndex]...)
	working = append(working, lines[answerIndex+1:]...)
	return strings.Join(working, "\n") + "\n答：" + answer, true
}

// evidenceTranscriptionsConflict 区分同一多行作答的互补片段与真正互斥的独立读数。
// 各片段按原顺序覆盖完整抄录时，它们共同构成一次证据；只允许首行前导等号
// 和原文中单个连接运算符的间隙，不改写数值、片段顺序或片段内运算符。
func evidenceTranscriptionsConflict(transcription string, values []string, answerTranscription string) bool {
	normalize := normalizedRecognitionSourceReading
	if answerTranscription != "" {
		// 两个固定角色分别全量匹配原题和原作答，不能互作题干备选。
		// 任何额外正文、重复角色或第三条证据都不属于该封套。
		printed, handwritten := 0, 0
		matches := len(values) == 2 && normalize(transcription) != "" && normalize(answerTranscription) != ""
		for _, value := range values {
			switch {
			case strings.HasPrefix(value, "印刷体："):
				printed++
				matches = matches && normalize(strings.TrimPrefix(value, "印刷体：")) == normalize(transcription)
			case strings.HasPrefix(value, "手写："):
				handwritten++
				matches = matches && normalize(strings.TrimPrefix(value, "手写：")) == normalize(answerTranscription)
			default:
				matches = false
			}
		}
		if printed+handwritten > 0 {
			return !matches || printed != 1 || handwritten != 1
		}
	}
	if distinctEvidenceCount(values) <= 1 {
		return false
	}
	parts := make([]string, 0, len(values))
	for _, value := range values {
		if value = normalize(value); value != "" {
			parts = append(parts, value)
		}
	}
	whole := normalize(transcription)
	if whole == "" || len(parts) == 0 {
		return true
	}
	// 两次完整读数仅排版、空白或标点不同，不构成来源冲突；不放宽数值或运算符。
	allMatch := true
	for _, part := range parts {
		if part != whole {
			allMatch = false
			break
		}
	}
	if allMatch {
		return false
	}
	trimLeadingEquals := func(value string) string {
		if strings.HasPrefix(value, "＝") {
			return strings.TrimPrefix(value, "＝")
		}
		return strings.TrimPrefix(value, "=")
	}
	whole = trimLeadingEquals(whole)
	parts[0] = trimLeadingEquals(parts[0])
	if strings.Join(parts, "") == whole {
		return false
	}
	for i, part := range parts {
		index := strings.Index(whole, part)
		if part == "" || index < 0 || (i == 0 && index != 0) {
			return true
		}
		if i > 0 {
			switch whole[:index] {
			case "+", "＋", "-", "－", "−", "×", "*", "÷", "/", "=", "＝":
			default:
				return true
			}
		}
		whole = whole[index+len(part):]
	}
	return whole != ""
}

// RecognitionSourceReadingsMatch 比较独立核验与已有来源；只容许补全遗漏的清晰行，
// 不修改任一原转写，不把运算正确性或模型置信分作为采纳依据。
func RecognitionSourceReadingsMatch(prior, review RecognizedQuestion) (question, answer bool) {
	return RecognitionSourceReadingsMatchForInitialReadMode(prior, review, "")
}

// RecognitionSourceReadingsMatchForInitialReadMode 仅对冻结模式内的完整题干应用来源等价规则。
func RecognitionSourceReadingsMatchForInitialReadMode(prior, review RecognizedQuestion, initialReadMode string) (question, answer bool) {
	prior, review = normalizeRecognizedQuestionFacts(prior), normalizeRecognizedQuestionFacts(review)
	prior.RawTranscription = k12.RecognitionQuestionSourceTextV1(prior.RawTranscription, prior.SourceNumberPath, prior.DisplayLabel)
	review.RawTranscription = k12.RecognitionQuestionSourceTextV1(review.RawTranscription, review.SourceNumberPath, review.DisplayLabel)
	if prior.Subject == "数学" && review.Subject == "数学" {
		prior.RawTranscription = diagramComparisonText(prior, prior.RawTranscription)
		review.RawTranscription = diagramComparisonText(review, review.RawTranscription)
		// 空列式线只表示未填写区域；比较副本保留真实算式、下标和原始观察。
		prior.RawTranscription = mathWorkLineSuffix.ReplaceAllString(strings.TrimSpace(prior.RawTranscription), "$1")
		review.RawTranscription = mathWorkLineSuffix.ReplaceAllString(strings.TrimSpace(review.RawTranscription), "$1")
		prior.RawTranscription = ignoreCircleDiagramLegendArrow(prior, prior.RawTranscription)
		review.RawTranscription = ignoreCircleDiagramLegendArrow(review, review.RawTranscription)
	}
	question = strings.TrimSpace(prior.RawTranscription) != "" && strings.TrimSpace(review.RawTranscription) != "" &&
		!evidenceTranscriptionsConflict(review.RawTranscription, []string{prior.RawTranscription, review.RawTranscription}, "")
	if !question && strings.TrimSpace(prior.RawTranscription) != "" && strings.TrimSpace(review.RawTranscription) != "" &&
		prior.Subject == "语文" && review.Subject == "语文" &&
		prior.ImageSourceContext != nil && review.ImageSourceContext != nil &&
		prior.ImageSourceContext.Version == k12.RecognitionImageScopeVersionV1 && review.ImageSourceContext.Version == k12.RecognitionImageScopeVersionV1 &&
		k12.RecognitionChineseBlankLayoutEnabled(prior.ImageSourceContext.SourceComparisonPolicy) && prior.ImageSourceContext.SourceComparisonPolicy == review.ImageSourceContext.SourceComparisonPolicy &&
		prior.ImageSourceContext.Action == "solve" && review.ImageSourceContext.Action == "solve" {
		// 仅比较填空线和排版，字词、数字、否定及学生作答仍逐项核验。
		question = scopedChinesePrintedQuestionComparisonV1(prior, prior.RawTranscription) == scopedChinesePrintedQuestionComparisonV1(review, review.RawTranscription)
	}
	if !question {
		readings := append([]string{prior.RawTranscription, review.RawTranscription}, prior.EvidenceTranscriptions...)
		readings = append(readings, review.EvidenceTranscriptions...)
		question = sixNumberQuestionSourcesEquivalent(review.RawTranscription, readings, initialReadMode) ||
			completeRatioQuestionSourcesEquivalent(review.RawTranscription, readings) ||
			sequentialWorkReadingsEquivalent(review.RawTranscription, readings)
	}
	if prior.AnswerState != review.AnswerState {
		return question, false
	}
	if review.AnswerState == AnswerStateBlank {
		return question, prior.StudentAnswer == "" && review.StudentAnswer == ""
	}
	if review.AnswerState != AnswerStatePresent {
		return question, false
	}
	if !answerEvidenceTranscriptionsConflict(review.AnswerRawTranscription, []string{prior.AnswerRawTranscription, review.AnswerRawTranscription}) {
		return question, true
	}
	lines := func(value string) []string {
		if canonical, ok := canonicalAnswerEvidenceLineOrder(value); ok {
			value = canonical
		}
		value = evidenceNewline.ReplaceAllString(value, "\n$1")
		var out []string
		for _, line := range strings.Split(value, "\n") {
			line = strings.TrimSpace(line)
			line = explicitAnswerLine.ReplaceAllString(line, "")
			if line != "" {
				out = append(out, line)
			}
		}
		return out
	}
	before, after := lines(prior.AnswerRawTranscription), lines(review.AnswerRawTranscription)
	if len(before) == 0 || len(after) < len(before) {
		return question, false
	}
	same := func(a, b string) bool { return !evidenceTranscriptionsConflict(b, []string{a, b}, "") }
	if !same(before[len(before)-1], after[len(after)-1]) {
		return question, false
	}
	next := 0
	for _, line := range after {
		if next < len(before) && same(before[next], line) {
			next++
		}
	}
	return question, next == len(before)
}

// CanonicalMarkdownValid 做不猜测语义的结构校验：UTF-8、花括号、\(...\)/\[...\]
// 以及 \frac 的两个参数必须是闭合花括号或单个字母/数字 token。失败由 UI 回显 raw，
// 不把损坏公式送去批改。
func CanonicalMarkdownValid(markdown string) bool {
	if strings.TrimSpace(markdown) == "" || !utf8.ValidString(markdown) || strings.ContainsRune(markdown, '\x00') {
		return false
	}
	depth := 0
	for i := 0; i < len(markdown); i++ {
		switch markdown[i] {
		case '\\':
			i++ // escaped literal/control sequence 的下一字节不参与括号计数
		case '{':
			depth++
		case '}':
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	if depth != 0 || !balancedLatexDelimiter(markdown, `\(`, `\)`) || !balancedLatexDelimiter(markdown, `\[`, `\]`) {
		return false
	}
	for offset := 0; ; {
		idx := strings.Index(markdown[offset:], `\frac`)
		if idx < 0 {
			break
		}
		commandStart := offset + idx
		idx = commandStart + len(`\frac`)
		var ok bool
		idx, ok = consumeLatexGroup(markdown, idx)
		if !ok {
			return false
		}
		idx, ok = consumeLatexGroup(markdown, idx)
		if !ok {
			return false
		}
		// 从命令名之后继续搜，既能前进，又不会跳过外层参数里的嵌套 \frac。
		offset = commandStart + len(`\frac`)
	}
	return true
}

func balancedLatexDelimiter(s, open, close string) bool {
	depth := 0
	for i := 0; i < len(s); {
		switch {
		case strings.HasPrefix(s[i:], open):
			depth++
			i += len(open)
		case strings.HasPrefix(s[i:], close):
			depth--
			if depth < 0 {
				return false
			}
			i += len(close)
		default:
			i++
		}
	}
	return depth == 0
}

func consumeLatexGroup(s string, pos int) (int, bool) {
	for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t' || s[pos] == '\n') {
		pos++
	}
	if pos >= len(s) {
		return pos, false
	}
	if s[pos] != '{' {
		if (s[pos] >= '0' && s[pos] <= '9') ||
			(s[pos] >= 'a' && s[pos] <= 'z') ||
			(s[pos] >= 'A' && s[pos] <= 'Z') {
			return pos + 1, true
		}
		return pos, false
	}
	depth := 0
	for ; pos < len(s); pos++ {
		switch s[pos] {
		case '\\':
			pos++
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return pos + 1, true
			}
		}
	}
	return pos, false
}

// CanonicalPlainTextFallback 生成可选择、可复制的降级文本；分数显式加括号，避免
// 纯文本中的运算优先级歧义。
func CanonicalPlainTextFallback(markdown string) string {
	return k12.RecognitionSourcePlainTextV1(markdown)
}

func RecognizedQuestionDisplayText(q RecognizedQuestion) string {
	if CanonicalMarkdownValid(q.CanonicalMarkdown) {
		return q.CanonicalMarkdown
	}
	if fallback := CanonicalPlainTextFallback(q.RawTranscription); fallback != "" {
		return fallback
	}
	return "[识别内容无法解析，请核对原图]"
}

func recognizedAnswerDisplayText(q RecognizedQuestion) string {
	if CanonicalMarkdownValid(q.AnswerCanonicalMarkdown) {
		return answerDisplayNewline.ReplaceAllString(q.AnswerCanonicalMarkdown, "\n$1")
	}
	return answerDisplayNewline.ReplaceAllString(CanonicalPlainTextFallback(q.AnswerRawTranscription), "\n$1")
}

// NormalizeRecognizedProblems 冻结一次识别结果的结构身份并校验父子不变量。
func NormalizeRecognizedProblems(scope string, questions []RecognizedQuestion) ([]RecognizedQuestion, error) {
	return NormalizeRecognizedProblemsForInitialReadMode(scope, questions, "")
}

// NormalizeRecognizedProblemsForInitialReadMode 保留结构身份生成规则，并按冻结模式计算题干风险。
func NormalizeRecognizedProblemsForInitialReadMode(scope string, questions []RecognizedQuestion, initialReadMode string) ([]RecognizedQuestion, error) {
	out := make([]RecognizedQuestion, len(questions))
	pageAssetID := stableRecognitionID("page", scope)
	modelParentRefs := make(map[string]string, len(questions))
	parentRefs := make([]string, len(questions))
	for i, question := range questions {
		modelRef := strings.TrimSpace(question.ProblemID)
		parentRefs[i] = strings.TrimSpace(question.ParentProblemID)
		if err := validateRecognitionEvidence(i, question); err != nil {
			return nil, err
		}
		question = NormalizeRecognizedQuestionForInitialReadMode(question, initialReadMode)
		question.ProblemKind = normalizeProblemKind(question.ProblemKind, parentRefs[i])
		// Model identity fields are response-local hints, never durable facts. The
		// server mints all durable identity and confirmation fields below.
		question.ProblemID = ""
		question.AttemptID = ""
		question.ConfirmedVersion = 0
		question.InputDigest = ""
		// System ordering is a server-derived display fact. Never persist a
		// response-local/model-supplied ordinal as if it were worksheet evidence.
		question.SystemSectionOrdinal = 0
		question.SystemDisplayLabel = ""
		if question.PageAssetID == "" {
			question.PageAssetID = pageAssetID
		}
		switch question.ProblemKind {
		case ProblemKindStandalone:
			if parentRefs[i] != "" || strings.TrimSpace(question.SubproblemNo) != "" {
				return nil, fmt.Errorf("%w: standalone problem index %d cannot have parent/subproblem_no", ErrInvalidInput, i)
			}
			question.ParentProblemID = ""
			question.ProblemID = stableProblemID(scope, i, question)
			question.AttemptID = stableRecognitionID("attempt", scope+"\x00"+question.ProblemID)
		case ProblemKindCompoundParent:
			if parentRefs[i] != "" || strings.TrimSpace(question.SubproblemNo) != "" || question.AnswerState != AnswerStateBlank {
				return nil, fmt.Errorf("%w: compound parent index %d cannot own answer/parent/subproblem_no", ErrInvalidInput, i)
			}
			question.ParentProblemID = ""
			question.ProblemID = stableProblemID(scope, i, question)
			if modelRef != "" {
				if _, duplicate := modelParentRefs[modelRef]; duplicate {
					return nil, fmt.Errorf(
						"%w: compound parent problem index %d has ambiguous problem_id",
						ErrInvalidInput,
						i,
					)
				}
				modelParentRefs[modelRef] = question.ProblemID
			}
		case ProblemKindSubproblem:
			// Resolve after every compound parent has been assigned a server ID.
		default:
			return nil, fmt.Errorf(
				"%w: problem index %d has unsupported problem_kind",
				ErrInvalidInput,
				i,
			)
		}
		out[i] = question
	}
	for i := range out {
		if out[i].ProblemKind != ProblemKindSubproblem {
			continue
		}
		parentID, ok := modelParentRefs[parentRefs[i]]
		if parentRefs[i] == "" || !ok {
			return nil, fmt.Errorf(
				"%w: subproblem index %d has dangling parent_problem_id",
				ErrInvalidInput,
				i,
			)
		}
		out[i].ParentProblemID = parentID
		out[i].SubproblemNo = strings.TrimSpace(out[i].SubproblemNo)
		if out[i].SubproblemNo == "" {
			return nil, fmt.Errorf("%w: subproblem index %d needs subproblem_no", ErrInvalidInput, i)
		}
		out[i].ProblemID = stableProblemID(scope, i, out[i])
		out[i].AttemptID = stableRecognitionID("attempt", scope+"\x00"+out[i].ProblemID)
	}
	normalizePrintedPracticeSectionLabels(out)
	out = deriveSystemSectionOrder(out)
	if err := validateNormalizedRecognizedProblems(out); err != nil {
		return nil, err
	}
	return out, nil
}

// normalizePrintedPracticeSectionLabels 只把已有同章标题后的未编号练习栏目归回章标题。
// 原始识题回执保持；真正不同的标题仍交给后续一致性校验拒绝。
func normalizePrintedPracticeSectionLabels(questions []RecognizedQuestion) {
	labels := make(map[string]map[string]struct{})
	for _, question := range questions {
		if len(question.SourceSectionPath) == 0 {
			continue
		}
		key := strings.Join(question.SourceSectionPath, "\x00")
		if labels[key] == nil {
			labels[key] = make(map[string]struct{})
		}
		labels[key][question.SourceSectionLabel] = struct{}{}
	}
	for i := range questions {
		parts := strings.Split(questions[i].SourceSectionLabel, "\n")
		if len(parts) != 2 || strings.TrimSpace(parts[1]) != "做一做" {
			continue
		}
		base := strings.TrimSpace(parts[0])
		key := strings.Join(questions[i].SourceSectionPath, "\x00")
		if _, exists := labels[key][base]; exists {
			questions[i].SourceSectionLabel = base
		}
	}
}

func validateRecognitionEvidence(index int, question RecognizedQuestion) error {
	if (len(question.SourceNumberPath) == 0) != (strings.TrimSpace(question.DisplayLabel) == "") {
		return fmt.Errorf("%w: problem index %d source_number_path/display_label 必须同时存在或同时为空", ErrInvalidInput, index)
	}
	for _, token := range question.SourceNumberPath {
		if strings.TrimSpace(token) == "" {
			return fmt.Errorf("%w: problem index %d source_number_path 含空 token", ErrInvalidInput, index)
		}
	}
	// 可见标题不一定带印刷编号；保留标题原文，不为其虚构编号。
	if len(question.SourceSectionPath) > 0 && strings.TrimSpace(question.SourceSectionLabel) == "" {
		return fmt.Errorf("%w: problem index %d source_section_path requires source_section_label", ErrInvalidInput, index)
	}
	for _, token := range question.SourceSectionPath {
		if strings.TrimSpace(token) == "" {
			return fmt.Errorf("%w: problem index %d source_section_path 含空 token", ErrInvalidInput, index)
		}
	}
	if question.RecognitionConfidence != nil &&
		(math.IsNaN(*question.RecognitionConfidence) || math.IsInf(*question.RecognitionConfidence, 0) ||
			*question.RecognitionConfidence < 0 || *question.RecognitionConfidence > 1) {
		return fmt.Errorf("%w: problem index %d recognition_confidence 超出 0..1", ErrInvalidInput, index)
	}
	if question.BBox != nil {
		box := *question.BBox
		values := []float64{box.X, box.Y, box.W, box.H}
		for _, value := range values {
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return fmt.Errorf("%w: problem index %d bbox 非法", ErrInvalidInput, index)
			}
		}
		if box.X < 0 || box.Y < 0 || box.W <= 0 || box.H <= 0 || box.X+box.W > 1.005 || box.Y+box.H > 1.005 {
			return fmt.Errorf("%w: problem index %d bbox 超出归一化页面", ErrInvalidInput, index)
		}
	}
	return nil
}

func normalizeAndValidateServerRecognizedProblems(questions []RecognizedQuestion, initialReadMode string) ([]RecognizedQuestion, error) {
	out := cloneRecognizedQuestions(questions)
	for i := range out {
		if err := validateRecognitionEvidence(i, out[i]); err != nil {
			return nil, err
		}
		out[i] = NormalizeRecognizedQuestionForInitialReadMode(out[i], initialReadMode)
	}
	if err := validateNormalizedRecognizedProblems(out); err != nil {
		return nil, err
	}
	return out, nil
}

func normalizeRecognizedProblemsForSnapshot(scope string, questions []RecognizedQuestion, initialReadMode string) ([]RecognizedQuestion, error) {
	missingProblemIDs := 0
	for i := range questions {
		if strings.TrimSpace(questions[i].ProblemID) == "" {
			missingProblemIDs++
		}
	}
	if missingProblemIDs == len(questions) {
		// A not-yet-promoted recognition batch has no durable identity at all.
		return NormalizeRecognizedProblemsForInitialReadMode(scope, questions, initialReadMode)
	}
	if missingProblemIDs > 0 {
		// Never replace an identity that a legacy checkpoint may already have
		// exposed to confirmation/correction callers.
		return nil, fmt.Errorf("%w: recognition snapshot contains partially minted problem identity", ErrInvalidInput)
	}

	out := cloneRecognizedQuestions(questions)
	for i := range out {
		if err := validateRecognitionEvidence(i, out[i]); err != nil {
			return nil, err
		}
		out[i] = NormalizeRecognizedQuestionForInitialReadMode(out[i], initialReadMode)
		if out[i].ProblemKind != ProblemKindCompoundParent && strings.TrimSpace(out[i].AttemptID) == "" {
			// Pre-V19 run.json can contain an identity already exposed by its
			// checkpoint but no Attempt. Preserve that historical ProblemID and
			// deterministically add the missing server-owned Attempt so recovery
			// never changes the job's visible/correction target mid-flight.
			out[i].AttemptID = stableRecognitionID("attempt", scope+"\x00"+out[i].ProblemID)
		}
	}
	if err := validateNormalizedRecognizedProblems(out); err != nil {
		return nil, err
	}
	return out, nil
}

func validateNormalizedRecognizedProblems(out []RecognizedQuestion) error {
	ids := make(map[string]struct{}, len(out))
	parents := make(map[string]struct{})
	parentPages := make(map[string]string)
	for index, question := range out {
		if strings.TrimSpace(question.ProblemID) == "" {
			return fmt.Errorf(
				"%w: normalized problem index %d requires problem_id",
				ErrInvalidInput,
				index,
			)
		}
		if _, duplicate := ids[question.ProblemID]; duplicate {
			return fmt.Errorf(
				"%w: normalized problem index %d has duplicate problem_id",
				ErrInvalidInput,
				index,
			)
		}
		ids[question.ProblemID] = struct{}{}
		if question.ProblemKind == ProblemKindCompoundParent {
			parents[question.ProblemID] = struct{}{}
			parentPages[question.ProblemID] = question.PageAssetID
		}
	}
	subproblemNos := make(map[string]map[string]struct{})
	attemptIDs := make(map[string]struct{}, len(out))
	for i := range out {
		q := &out[i]
		q.ParentProblemID = strings.TrimSpace(q.ParentProblemID)
		switch q.ProblemKind {
		case ProblemKindStandalone:
			if q.ParentProblemID != "" || q.SubproblemNo != "" {
				return fmt.Errorf(
					"%w: standalone problem index %d cannot have parent_problem_id/subproblem_no",
					ErrInvalidInput,
					i,
				)
			}
		case ProblemKindCompoundParent:
			if q.ParentProblemID != "" || q.SubproblemNo != "" || q.AnswerState != AnswerStateBlank || q.AttemptID != "" || q.InputDigest != "" {
				return fmt.Errorf(
					"%w: compound parent problem index %d cannot own answer/parent_problem_id/subproblem_no",
					ErrInvalidInput,
					i,
				)
			}
		case ProblemKindSubproblem:
			if _, ok := parents[q.ParentProblemID]; !ok || strings.TrimSpace(q.SubproblemNo) == "" {
				return fmt.Errorf(
					"%w: subproblem index %d needs an existing compound parent_problem_id and subproblem_no",
					ErrInvalidInput,
					i,
				)
			}
			q.SubproblemNo = strings.TrimSpace(q.SubproblemNo)
			if subproblemNos[q.ParentProblemID] == nil {
				subproblemNos[q.ParentProblemID] = map[string]struct{}{}
			}
			if _, duplicate := subproblemNos[q.ParentProblemID][q.SubproblemNo]; duplicate {
				return fmt.Errorf(
					"%w: subproblem index %d has duplicate subproblem_no under parent_problem_id",
					ErrInvalidInput,
					i,
				)
			}
			subproblemNos[q.ParentProblemID][q.SubproblemNo] = struct{}{}
		default:
			return fmt.Errorf(
				"%w: normalized problem index %d has unsupported problem_kind",
				ErrInvalidInput,
				i,
			)
		}
		if q.ProblemKind != ProblemKindCompoundParent {
			if q.AttemptID == "" {
				return fmt.Errorf(
					"%w: answerable problem index %d needs attempt_id",
					ErrInvalidInput,
					i,
				)
			}
			if _, duplicate := attemptIDs[q.AttemptID]; duplicate {
				return fmt.Errorf(
					"%w: answerable problem index %d has duplicate attempt_id",
					ErrInvalidInput,
					i,
				)
			}
			attemptIDs[q.AttemptID] = struct{}{}
		}
		if q.ProblemKind == ProblemKindSubproblem && q.PageAssetID != parentPages[q.ParentProblemID] {
			return fmt.Errorf(
				"%w: subproblem index %d and parent must share page_asset_id",
				ErrInvalidInput,
				i,
			)
		}
	}
	if err := validateSourceSectionAndSystemOrder(out); err != nil {
		return err
	}
	return nil
}

// deriveSystemSectionOrder creates a display-only ordinal only for answerable
// items that have a printed section heading but no printed child number. It
// always discards any caller-provided system value.
func deriveSystemSectionOrder(questions []RecognizedQuestion) []RecognizedQuestion {
	out := cloneRecognizedQuestions(questions)
	counters := make(map[string]int)
	for i := range out {
		q := &out[i]
		q.SystemSectionOrdinal = 0
		q.SystemDisplayLabel = ""
		if q.ProblemKind == ProblemKindCompoundParent || len(q.SourceNumberPath) != 0 || len(q.SourceSectionPath) == 0 {
			continue
		}
		key := strings.Join(q.SourceSectionPath, "\x00")
		counters[key]++
		q.SystemSectionOrdinal = counters[key]
		q.SystemDisplayLabel = fmt.Sprintf("第 %d 题（系统序号）", q.SystemSectionOrdinal)
	}
	return out
}

func validateSourceSectionAndSystemOrder(questions []RecognizedQuestion) error {
	sectionLabels := make(map[string]string)
	for index, question := range questions {
		if len(question.SourceSectionPath) == 0 {
			continue
		}
		key := strings.Join(question.SourceSectionPath, "\x00")
		if prior, exists := sectionLabels[key]; exists && prior != question.SourceSectionLabel {
			return fmt.Errorf("%w: normalized problem index %d source_section_label conflicts with identical source_section_path", ErrInvalidInput, index)
		}
		sectionLabels[key] = question.SourceSectionLabel
	}
	expected := deriveSystemSectionOrder(questions)
	for index := range questions {
		if questions[index].SystemSectionOrdinal != expected[index].SystemSectionOrdinal ||
			questions[index].SystemDisplayLabel != expected[index].SystemDisplayLabel {
			return fmt.Errorf("%w: normalized problem index %d system section order must be server-derived", ErrInvalidInput, index)
		}
	}
	return nil
}

func normalizeProblemKind(kind ProblemKind, parentID string) ProblemKind {
	kind = ProblemKind(strings.TrimSpace(string(kind)))
	if kind == "" {
		if strings.TrimSpace(parentID) != "" {
			return ProblemKindSubproblem
		}
		return ProblemKindStandalone
	}
	return kind
}

func stableProblemID(scope string, index int, q RecognizedQuestion) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s\x00%s\x00%s", scope, index, q.ProblemKind, q.ParentProblemID, q.SubproblemNo)))
	return "problem-" + hex.EncodeToString(sum[:10])
}

func stableRecognitionID(prefix, seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return prefix + "-" + hex.EncodeToString(sum[:10])
}

// RecognizedQuestionsForAssessment 丢弃无 Attempt 的公共父题，并把父题公共题干与子题
// 增量题干组合成批改输入。子题自己的 ID、答案、锚点与 canonical 事实保持不变。
func RecognizedQuestionsForAssessment(questions []RecognizedQuestion) []RecognizedQuestion {
	return RecognizedQuestionsForAssessmentForInitialReadMode(questions, "")
}

// RecognizedQuestionsForAssessmentForInitialReadMode 让评估副本沿用任务冻结的风险合同。
func RecognizedQuestionsForAssessmentForInitialReadMode(questions []RecognizedQuestion, initialReadMode string) []RecognizedQuestion {
	parents := make(map[string]RecognizedQuestion)
	for _, question := range questions {
		if question.ProblemKind == ProblemKindCompoundParent {
			parents[question.ProblemID] = question
		}
	}
	out := make([]RecognizedQuestion, 0, len(questions))
	for _, question := range questions {
		if question.ProblemKind == ProblemKindCompoundParent {
			continue
		}
		question = NormalizeRecognizedQuestionForInitialReadMode(question, initialReadMode)
		if question.ProblemKind == ProblemKindSubproblem {
			if currentAssessmentCanonical(question) == "" {
				question.assessmentSource = &assessmentQuestionSource{
					problemID: question.ProblemID, inputDigest: question.InputDigest,
					raw: question.RawTranscription, canonical: question.CanonicalMarkdown,
					canonicalVersion: question.CanonicalVersion, confirmedVersion: question.ConfirmedVersion,
				}
			}
			if question.assessmentSource != nil {
				source := *question.assessmentSource
				source.parentComplete = false
				question.assessmentSource = &source
			}
			if parent, ok := parents[question.ParentProblemID]; ok {
				composed := strings.TrimSpace(RecognizedQuestionDisplayText(parent)) + "\n\n" + strings.TrimSpace(RecognizedQuestionDisplayText(question))
				// 这是仅供 Assessment port 消费的副本；覆盖副本 canonical 才能穿过
				// RecognizeHomework 的统一 Normalize。run.json 中的父/子 canonical 事实不变。
				question.CanonicalMarkdown = composed
				question.Question = composed
				// 子题解答依赖公共题干；只向其传递真实内容风险，不改变原始父/子事实。
				parent = NormalizeRecognizedQuestionForInitialReadMode(parent, initialReadMode)
				question.parentSourceUnclear = parent.ConfirmationRequired
				if question.assessmentSource != nil {
					question.assessmentSource.parentComplete = !parent.ConfirmationRequired && strings.TrimSpace(RecognizedQuestionDisplayText(parent)) != ""
				}
			}
		}
		out = append(out, question)
	}
	return out
}

func currentAssessmentCanonical(question RecognizedQuestion) string {
	source := question.assessmentSource
	if source == nil || source.problemID != question.ProblemID || source.inputDigest != question.InputDigest || source.raw != question.RawTranscription || source.canonicalVersion != question.CanonicalVersion || source.confirmedVersion != question.ConfirmedVersion || !CanonicalMarkdownValid(source.canonical) {
		return ""
	}
	return source.canonical
}

// CanonicalRecognizedQuestionsDigest 是确认检查点唯一使用的输入摘要；raw OCR、展示投影和
// 修正命令的字段排列均不参与，避免同一 canonical 因表面载荷不同产生不同结论身份。
func CanonicalRecognizedQuestionsDigest(questions []RecognizedQuestion) string {
	type digestItem struct {
		ProblemID            string      `json:"problem_id"`
		ProblemKind          ProblemKind `json:"problem_kind"`
		ParentProblemID      string      `json:"parent_problem_id,omitempty"`
		SubproblemNo         string      `json:"subproblem_no,omitempty"`
		SourceNumberPath     []string    `json:"source_number_path,omitempty"`
		DisplayLabel         string      `json:"display_label,omitempty"`
		SourceSectionPath    []string    `json:"source_section_path,omitempty"`
		SourceSectionLabel   string      `json:"source_section_label,omitempty"`
		SystemSectionOrdinal int         `json:"system_section_ordinal,omitempty"`
		SystemDisplayLabel   string      `json:"system_display_label,omitempty"`
		Question             string      `json:"canonical_markdown"`
		Answer               string      `json:"answer_canonical_markdown,omitempty"`
		AnswerState          AnswerState `json:"answer_state"`
		Subject              string      `json:"subject"`
		CanonicalVersion     int         `json:"canonical_version"`
		ConfirmedVersion     int         `json:"confirmed_version"`
	}
	items := make([]digestItem, 0, len(questions))
	for _, q := range questions {
		q = normalizeRecognizedQuestionFacts(q)
		items = append(items, digestItem{
			ProblemID: q.ProblemID, ProblemKind: q.ProblemKind, ParentProblemID: q.ParentProblemID,
			SubproblemNo: q.SubproblemNo, SourceNumberPath: append([]string(nil), q.SourceNumberPath...),
			DisplayLabel: q.DisplayLabel, SourceSectionPath: append([]string(nil), q.SourceSectionPath...),
			SourceSectionLabel: q.SourceSectionLabel, SystemSectionOrdinal: q.SystemSectionOrdinal,
			SystemDisplayLabel: q.SystemDisplayLabel, Question: q.CanonicalMarkdown,
			Answer: q.AnswerCanonicalMarkdown, AnswerState: q.AnswerState, Subject: q.Subject,
			CanonicalVersion: q.CanonicalVersion, ConfirmedVersion: q.ConfirmedVersion,
		})
	}
	raw, _ := json.Marshal(items)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// FreezeRecognizedQuestionInputDigests 只在确认门通过后调用，为每个可作答题冻结批改输入。
// 子题摘要包含父题公共 canonical stem，但父题本身不产生 Attempt/input_digest。
func FreezeRecognizedQuestionInputDigests(questions []RecognizedQuestion, gradingContext ...string) []RecognizedQuestion {
	out := cloneRecognizedQuestions(questions)
	contextValue := ""
	if len(gradingContext) > 0 {
		contextValue = gradingContext[0]
	}
	parents := make(map[string]string)
	for _, q := range out {
		if q.ProblemKind == ProblemKindCompoundParent {
			parents[q.ProblemID] = q.CanonicalMarkdown
		}
	}
	for i := range out {
		q := &out[i]
		if q.ProblemKind == ProblemKindCompoundParent {
			q.InputDigest = ""
			continue
		}
		stem := q.CanonicalMarkdown
		if q.ProblemKind == ProblemKindSubproblem {
			stem = strings.TrimSpace(parents[q.ParentProblemID]) + "\n\n" + strings.TrimSpace(stem)
		}
		payload := struct {
			ProblemKind          ProblemKind                          `json:"problem_kind"`
			Stem                 string                               `json:"stem_markdown"`
			Answer               string                               `json:"answer_markdown"`
			AnswerState          AnswerState                          `json:"answer_state"`
			Subject              string                               `json:"subject"`
			Subproblem           string                               `json:"subproblem_no,omitempty"`
			SourceNumberPath     []string                             `json:"source_number_path,omitempty"`
			DisplayLabel         string                               `json:"display_label,omitempty"`
			SourceSectionPath    []string                             `json:"source_section_path,omitempty"`
			SourceSectionLabel   string                               `json:"source_section_label,omitempty"`
			SystemSectionOrdinal int                                  `json:"system_section_ordinal,omitempty"`
			SystemDisplayLabel   string                               `json:"system_display_label,omitempty"`
			Context              string                               `json:"context,omitempty"`
			ImageSourceContext   *k12.RecognitionImageSourceContextV1 `json:"image_source_context,omitempty"`
		}{
			q.ProblemKind, stem, q.AnswerCanonicalMarkdown, q.AnswerState, q.Subject,
			q.SubproblemNo, append([]string(nil), q.SourceNumberPath...), q.DisplayLabel,
			append([]string(nil), q.SourceSectionPath...), q.SourceSectionLabel,
			q.SystemSectionOrdinal, q.SystemDisplayLabel,
			contextValue,
			q.ImageSourceContext,
		}
		raw, _ := json.Marshal(payload)
		sum := sha256.Sum256(raw)
		q.InputDigest = hex.EncodeToString(sum[:])
	}
	return out
}

// RecognizedQuestionsProblemAttemptSnapshot projects the runtime recognition value
// objects into the typed durable Problem/Attempt contract. Raw OCR facts are copied
// verbatim; a compound parent owns no Attempt; every answerable child keeps its own
// canonical answer, confirmation version, digest and geometry.
func RecognizedQuestionsProblemAttemptSnapshot(agentName, submissionID string, questions []RecognizedQuestion, at int64) (k12.ProblemAttemptSnapshot, error) {
	return RecognizedQuestionsProblemAttemptSnapshotForInitialReadMode(agentName, submissionID, questions, at, "")
}

// RecognizedQuestionsProblemAttemptSnapshotForInitialReadMode 在类型化投影前沿用冻结的首读风险规则。
func RecognizedQuestionsProblemAttemptSnapshotForInitialReadMode(agentName, submissionID string, questions []RecognizedQuestion, at int64, initialReadMode string) (k12.ProblemAttemptSnapshot, error) {
	agentName = strings.TrimSpace(agentName)
	submissionID = strings.TrimSpace(submissionID)
	if agentName == "" || submissionID == "" || at <= 0 {
		return k12.ProblemAttemptSnapshot{}, fmt.Errorf("%w: Problem/Attempt snapshot 缺少 owner/submission/time", ErrInvalidInput)
	}
	normalized, err := normalizeRecognizedProblemsForSnapshot(submissionID, questions, initialReadMode)
	if err != nil {
		return k12.ProblemAttemptSnapshot{}, err
	}
	snapshot := k12.ProblemAttemptSnapshot{
		Problems: make([]k12.Problem, 0, len(normalized)),
		Attempts: make([]k12.Attempt, 0, len(normalized)),
	}
	for index, question := range normalized {
		reasons := make([]string, len(question.ConfirmationReasons))
		for i, reason := range question.ConfirmationReasons {
			reasons[i] = string(reason)
		}
		snapshot.Problems = append(snapshot.Problems, k12.Problem{
			ProblemID: question.ProblemID, AgentName: agentName, SubmissionID: submissionID,
			PageAssetID: question.PageAssetID, Ordinal: index, ProblemKind: string(question.ProblemKind),
			ParentProblemID: question.ParentProblemID, SubproblemNo: question.SubproblemNo,
			SourceNumberPath:     append([]string(nil), question.SourceNumberPath...),
			DisplayLabel:         question.DisplayLabel,
			SourceSectionPath:    append([]string(nil), question.SourceSectionPath...),
			SourceSectionLabel:   question.SourceSectionLabel,
			SystemSectionOrdinal: question.SystemSectionOrdinal,
			SystemDisplayLabel:   question.SystemDisplayLabel,
			Subject:              question.Subject, StemRaw: question.RawTranscription,
			StemMarkdown: question.CanonicalMarkdown, ConceptIDs: append([]string(nil), question.KnowledgePoints...),
			TranscriptionConfidence: question.RecognitionConfidence,
			ConfirmationRequired:    question.ConfirmationRequired, ConfirmationReasons: reasons,
			CanonicalVersion: question.CanonicalVersion, CreatedAt: at, UpdatedAt: at,
		})
		if question.ProblemKind == ProblemKindCompoundParent {
			continue
		}
		var box *k12.AttemptBBox
		if question.BBox != nil {
			box = &k12.AttemptBBox{X: question.BBox.X, Y: question.BBox.Y, W: question.BBox.W, H: question.BBox.H}
		}
		snapshot.Attempts = append(snapshot.Attempts, k12.Attempt{
			AttemptID: question.AttemptID, AgentName: agentName, SubmissionID: submissionID,
			ProblemID: question.ProblemID, AnswerState: string(question.AnswerState),
			AnswerRaw: question.AnswerRawTranscription, AnswerMarkdown: question.AnswerCanonicalMarkdown,
			ConfirmedVersion: question.ConfirmedVersion, InputDigest: question.InputDigest,
			BBox: box, CreatedAt: at, UpdatedAt: at,
		})
	}
	return snapshot, nil
}

// RecognizedQuestionsFromProblemAttemptSnapshot rebuilds the API/usecase value
// objects from typed durable facts. Ordinal, not SQL row order, restores the original
// page sequence; Attempt lookup is by ProblemID so sibling results cannot cross.
func RecognizedQuestionsFromProblemAttemptSnapshot(snapshot k12.ProblemAttemptSnapshot) ([]RecognizedQuestion, error) {
	return RecognizedQuestionsFromProblemAttemptSnapshotForInitialReadMode(snapshot, "")
}

// RecognizedQuestionsFromProblemAttemptSnapshotForInitialReadMode 从冻结任务恢复类型化事实，不推断新模式。
func RecognizedQuestionsFromProblemAttemptSnapshotForInitialReadMode(snapshot k12.ProblemAttemptSnapshot, initialReadMode string) ([]RecognizedQuestion, error) {
	if len(snapshot.Problems) == 0 {
		return nil, fmt.Errorf("%w: Problem/Attempt snapshot 为空", ErrInvalidInput)
	}
	problems := append([]k12.Problem(nil), snapshot.Problems...)
	sort.SliceStable(problems, func(i, j int) bool {
		if problems[i].Ordinal == problems[j].Ordinal {
			return problems[i].ProblemID < problems[j].ProblemID
		}
		return problems[i].Ordinal < problems[j].Ordinal
	})
	attempts := make(map[string]k12.Attempt, len(snapshot.Attempts))
	for _, attempt := range snapshot.Attempts {
		if _, exists := attempts[attempt.ProblemID]; exists {
			return nil, fmt.Errorf("%w: Problem %s 拥有多个 Attempt", ErrInvalidInput, attempt.ProblemID)
		}
		attempts[attempt.ProblemID] = attempt
	}
	questions := make([]RecognizedQuestion, 0, len(problems))
	for _, problem := range problems {
		reasons := make([]OCRRiskReason, len(problem.ConfirmationReasons))
		for i, reason := range problem.ConfirmationReasons {
			reasons[i] = OCRRiskReason(reason)
		}
		question := RecognizedQuestion{
			ProblemID: problem.ProblemID, ProblemKind: ProblemKind(problem.ProblemKind),
			ParentProblemID: problem.ParentProblemID, SubproblemNo: problem.SubproblemNo,
			SourceNumberPath:     append([]string(nil), problem.SourceNumberPath...),
			DisplayLabel:         problem.DisplayLabel,
			SourceSectionPath:    append([]string(nil), problem.SourceSectionPath...),
			SourceSectionLabel:   problem.SourceSectionLabel,
			SystemSectionOrdinal: problem.SystemSectionOrdinal,
			SystemDisplayLabel:   problem.SystemDisplayLabel,
			PageAssetID:          problem.PageAssetID, RawTranscription: problem.StemRaw,
			CanonicalMarkdown: problem.StemMarkdown, CanonicalVersion: problem.CanonicalVersion,
			KnowledgePoints: append([]string(nil), problem.ConceptIDs...), Subject: problem.Subject,
			RecognitionConfidence: problem.TranscriptionConfidence,
			ConfirmationRequired:  problem.ConfirmationRequired, ConfirmationReasons: reasons,
			AnswerState: AnswerStateBlank,
		}
		if question.ProblemKind != ProblemKindCompoundParent {
			attempt, ok := attempts[problem.ProblemID]
			if !ok {
				return nil, fmt.Errorf("%w: 可作答 Problem %s 缺少 Attempt", ErrInvalidInput, problem.ProblemID)
			}
			question.AttemptID = attempt.AttemptID
			question.AnswerState = AnswerState(attempt.AnswerState)
			question.AnswerRawTranscription = attempt.AnswerRaw
			question.AnswerCanonicalMarkdown = attempt.AnswerMarkdown
			question.ConfirmedVersion = attempt.ConfirmedVersion
			question.InputDigest = attempt.InputDigest
			if attempt.BBox != nil {
				question.BBox = &BBox{X: attempt.BBox.X, Y: attempt.BBox.Y, W: attempt.BBox.W, H: attempt.BBox.H}
			}
			delete(attempts, problem.ProblemID)
		}
		questions = append(questions, NormalizeRecognizedQuestionForInitialReadMode(question, initialReadMode))
	}
	if len(attempts) != 0 {
		return nil, fmt.Errorf("%w: snapshot 含不属于 Problem 的 Attempt", ErrInvalidInput)
	}
	return normalizeAndValidateServerRecognizedProblems(questions, initialReadMode)
}
