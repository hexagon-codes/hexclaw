package usecase

import (
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hexagon-codes/hexclaw/internal/elementarymath"
	"github.com/hexagon-codes/hexclaw/scenarios/k12"
)

var diagramFigureReference = regexp.MustCompile(`(?:按如图|按照图|按图)([①-⑳0-9]+)所示`)
var diagramNamedDimension = regexp.MustCompile(`^([rRdD])\s*=\s*([0-9]+(?:\.[0-9]+)?)\s*(mm|cm|dm|km|m|毫米|厘米|分米|千米|米)$`)

var diagramClauseComma = regexp.MustCompile(`(\p{Han}),(\p{Han})`)
var dimensionAnnotation = regexp.MustCompile(`(?:左|右)(?:侧)?圆(?:标注)?\s*([rRdD]\s*=\s*` + diagramMeasure + `)`)
var restatedDiagramRow = regexp.MustCompile(`^[（(](?:图中)?(?:两|二)个圆分别标注[：:]\s*左圆\s*([rRdD]\s*=\s*` + diagramMeasure + `)[，,]\s*右圆\s*([rRdD]\s*=\s*` + diagramMeasure + `)[）)]$`)

// 引句与图示可能来自同一段冻结材料。只有左右位置、量名、数值和单位
// 逐项一致的完整标注行可从比较副本分离；没有位置证据时不猜测。
func localDiagramInstruction(q RecognizedQuestion, tail, frozen string) string {
	if stripPrintedInstructionNumber(q, tail) != tail {
		return tail
	}
	row, instruction, ok := strings.Cut(tail, "\n")
	if !ok {
		return ""
	}
	instruction = strings.TrimSpace(instruction)
	repeated := restatedDiagramRow.FindStringSubmatch(plainDiagramText(row))
	labels := dimensionAnnotation.FindAllStringSubmatch(plainDiagramText(frozen), -1)
	if len(repeated) != 3 || len(labels) != 2 || !strings.HasPrefix(labels[0][0], "左") || !strings.HasPrefix(labels[1][0], "右") ||
		stripPrintedInstructionNumber(q, instruction) == instruction {
		return ""
	}
	for i, label := range labels {
		if !diagramNamedDimension.MatchString(label[1]) || !k12.RecognitionSourceQuestionsEqualV1(label[1], repeated[i+1]) {
			return ""
		}
	}
	return instruction
}

var diagramUnitTypesetting = regexp.MustCompile(`\\(?:mathrm|text)\s*\{\s*(` + elementarymath.UnitPattern() + `)\s*\}`)

// 数量和单位按标注顺序核对，位置描述只用来发现矛盾。
const diagramMeasure = `[0-9]+(?:\.[0-9]+)?(?:[\t ]*(?:cm|mm|dm|km|m|厘米|毫米|分米|千米|米|°))?`

var diagramMeasureToken = regexp.MustCompile(diagramMeasure)
var literalDiagramMeasures = regexp.MustCompile(`^` + diagramMeasure + `(?:[\s\p{Zs}，、；;]+` + diagramMeasure + `)*[。]?$`)

// 除已逐项核对的读数外，只接受图形部件、相对位置与标注说明。
// 其余文字可能包含缺损、图号、另一个所求或独立条件，不能靠数字相同消去。
const diagramPart = `(?:图[中内上示形]|阴影|涂色|扇形|圆弧?|[三四五六七八九十]边形|[正长]方形|顶点|圆心|[内外]弧|[斜直弧]线|线段|对角线|半径|直径|边长|尺寸线?|标注|标记)`
const diagramPosition = `(?:[上下左右底顶中内外](?:方|部|侧|端|边)?|内接|位于|区域|部分|从|到|至|的|和|与|有|标为|为|是)`

var diagramDescription = regexp.MustCompile(`^(?:` + diagramPart + `[：:]?|` + diagramPosition + `|` + diagramMeasure + `|[\s\p{Zs}，、；;。,])+$`)
var diagramRelativePosition = regexp.MustCompile(`(?:图形?|图示)(?:左侧|右侧|上方|下方)的?(?:答题|作答)区|to the (?:right|left) of the diagram`)
var diagramPrintRisk = regexp.MustCompile(`(?i)` + diagramPart + `|图|数字|角度|度数|diagram|figure|dimension|label|number|radius|diameter|shad|line\b|digit`)

func answerAreaRiskOnly(signal string) bool {
	signal = strings.ToLower(strings.TrimSpace(signal))
	// 对图形的方位指代描述的是作答区，不能把图形自身的遮挡或读数分歧一同滤掉。
	signal = diagramRelativePosition.ReplaceAllString(signal, "作答区")
	if diagramPrintRisk.MatchString(signal) || hasPrintedReferenceRisk([]string{signal}) {
		return false
	}
	return worksheetWritingMention.MatchString(signal) || strings.Contains(signal, "答题区") ||
		strings.Contains(signal, "answer area") || signal == "source_gap_handwriting"
}

// 两次读数相同只能证明尺寸。合并本题已核实的材料后仍只有标注时，
// 必须继续核对原图与本次指令，不能沿普通文字题的参考解路径放行。
func diagramLabelsOnly(q RecognizedQuestion) bool {
	if q.Subject != "数学" || q.ProblemKind != ProblemKindStandalone || q.ParentProblemID != "" ||
		q.ImageSourceContext == nil || q.ImageSourceContext.SourceComparisonPolicy != k12.RecognitionImageSourceComparisonPolicyV3 {
		return false
	}
	labels := func(text string) bool {
		return literalDiagramMeasures.MatchString(plainDiagramText(k12.RecognitionQuestionSourceTextV1(text, q.SourceNumberPath, q.DisplayLabel)))
	}
	if !labels(q.RawTranscription) {
		return false
	}
	_, source := photoQuestionProblemTexts(q)
	return source == "" || labels(source)
}

// 同题至少两次逐项转写，另一次允许是带位置的图示说明。说明只用于否决矛盾，
// 不把它推断的几何关系带进求解。精确核对有序标注及单位，保留重复和分界。
func verifiedDiagramReference(plan *k12.RecognitionLayoutPlanV2, q RecognizedQuestion, reads []worksheetReading) (string, bool) {
	in, scope, source := plan.ScopeInput, plan.Scope, q.ImageSourceContext
	if in == nil || in.Action != "solve" || in.SolveInstructionPolicy != k12.RecognitionCurrentSolveInstruction ||
		in.SourceComparisonPolicy != k12.RecognitionImageSourceComparisonPolicyV3 ||
		scope == nil || len(scope.SelectedOrders) != 1 || len(scope.Excluded) != 0 ||
		len(plan.Targets) != 1 || len(plan.ObservedTargets) != 1 || source == nil || source.Action != "solve" ||
		q.PageAssetID == "" || q.SourceRegion == nil ||
		q.SourceWidth <= 0 || q.SourceHeight <= 0 || len(reads) < 2 || len(reads) > 3 {
		return "", false
	}
	if score := reads[len(reads)-1].Recognition.Confidence; score < ocrConfidenceConfirmationThreshold || score > 1 {
		return "", false
	}
	target := plan.Targets[0]
	if !k12.ExplicitDiagramGoalForTarget(in.MessageIntent, target.SourceNumberPath) {
		return "", false
	}
	for _, gap := range scope.Gaps {
		if gap.Order != target.ManifestOrder || gap.Kind != "handwriting" {
			return "", false
		}
	}
	// 只有已给出所求且两份读数均为标注的图，才能由本次消息补足无锚点设问。
	coveredInstruction := func(s string) bool { return s == "source_gap_instruction" || answerAreaRiskOnly(s) }
	// 笔迹缺口既可记录在原计划，也可出现在恢复快照中。两处都不能抵消印刷缺口。
	for _, recovery := range source.Recoveries {
		if recovery.Gap.Kind == "unlocalized" && slices.Contains(q.OCRSignals, "source_gap_instruction") &&
			!slices.ContainsFunc(q.OCRSignals, func(s string) bool { return !coveredInstruction(s) }) {
			continue
		}
		if recovery.Gap.Kind != "handwriting" || recovery.Gap.Order != target.ManifestOrder {
			return "", false
		}
	}
	var labels []string
	var literal string
	count := 0
	for _, read := range reads {
		r := read.Recognition
		if slices.ContainsFunc(r.Signals, func(s string) bool { return !coveredInstruction(s) }) {
			return "", false
		}
		text := plainDiagramText(k12.RecognitionQuestionSourceTextV1(r.Question, target.SourceNumberPath, target.DisplayLabel))
		measurements := diagramMeasureToken.FindAllString(text, -1)
		for i, m := range measurements {
			measurements[i] = strings.Join(strings.Fields(m), "")
		}
		if len(measurements) == 0 || labels != nil && !slices.Equal(measurements, labels) {
			return "", false
		}
		labels = measurements
		if literalDiagramMeasures.MatchString(text) {
			literal = r.Question
			count++
		} else if !diagramDescription.MatchString(text) {
			return "", false
		}
	}
	if count < 2 || len(scope.Dependencies) != len(source.Materials) {
		return "", false
	}
	// 本题内部图示可被单列为材料，只接受与已核验标注完全相同的材料。
	for _, material := range scope.Dependencies {
		if !slices.Equal(material.ForOrders, scope.SelectedOrders) || !containsSolveSourceRegion(*q.SourceRegion, material.Region) ||
			!k12.RecognitionSourceQuestionsEqualV1(plainDiagramText(literal), plainDiagramText(material.Text)) {
			return "", false
		}
	}
	return literal, true
}

func plainDiagramText(text string) string {
	text = k12.RecognitionSourcePlainTextV1(text)
	return diagramUnitTypesetting.ReplaceAllString(strings.NewReplacer(`\,`, " ", `\ `, " ").Replace(text), "$1")
}

var singleDiagramMeasure = regexp.MustCompile(`^` + diagramMeasure + `$`)

// 仅在有图的完整题面中比较尺寸行排版，保留数值边界、单位、点名和正文。
func diagramComparisonText(q RecognizedQuestion, text string) string {
	if q.Subject != "数学" || q.AnswerState != AnswerStateBlank || q.ImageSourceContext == nil ||
		q.ImageSourceContext.SourceComparisonPolicy != k12.RecognitionImageSourceComparisonPolicyV3 || !strings.Contains(text, "图") {
		return text
	}
	if len(q.SourceNumberPath) == 1 {
		if n, err := strconv.Atoi(q.SourceNumberPath[0]); err == nil && n >= 1 && n <= 20 && q.DisplayLabel == string(rune('①'+n-1)) {
			if body, ok := strings.CutPrefix(text, q.DisplayLabel+" "); ok {
				text = strings.TrimSpace(body)
			}
		}
	}
	head, line, found := strings.Cut(text, "\n")
	if !found && strings.HasSuffix(text, "）") {
		head, line, found = strings.Cut(strings.TrimSuffix(text, "）"), "（图中")
		if found {
			line = "图中" + line
		}
	}
	if !found || !strings.Contains(head, "图") {
		return text
	}
	line = strings.TrimSuffix(plainDiagramText(line), "。")
	for _, prefix := range []string{"图中标注：", "图中：", "图示："} {
		if tail, ok := strings.CutPrefix(line, prefix); ok {
			line = tail
			break
		}
	}
	var values []string
	center := false
	for _, part := range strings.FieldsFunc(line, func(c rune) bool { return strings.ContainsRune("，、；\n", c) }) {
		part = strings.TrimSpace(part)
		if part == "O" && !center {
			center = true
			continue
		}
		if !singleDiagramMeasure.MatchString(part) {
			return text
		}
		values = append(values, part)
	}
	if len(values) == 0 {
		return text
	}
	if center {
		values = append(values, "O")
	}
	return head + "\n" + strings.Join(values, "，")
}

// 同一份冻结图例中的 r、d 可能整行印刷；只拆完整有单位的尺寸对。
var pairedDimensions = regexp.MustCompile(`^(r\s*=\s*` + diagramMeasure + `)[\s\p{Zs}]+(d\s*=\s*` + diagramMeasure + `)(?:[\s\p{Zs}]*[→⇒]?[\s\p{Zs}]*([①-⑳][①-⑳\s\p{Zs}]*))?$`)

var circleDiagramLegend = regexp.MustCompile(`^[rR]\s*=\s*[0-9]+(?:\.[0-9]+)?\s*(?:mm|cm|dm|km|m|毫米|厘米|分米|千米|米)[\s\p{Zs}]+[dD]\s*=\s*[0-9]+(?:\.[0-9]+)?\s*(?:mm|cm|dm|km|m|毫米|厘米|分米|千米|米)[\s\p{Zs}]*([→⇒])[\s\p{Zs}]*([①-⑳](?:[\s\p{Zs}]+[①-⑳])+)$`)

// 尺寸行末指向整组图例的箭头属于排版。保留尺寸、标记顺序及子问引用。
func ignoreCircleDiagramLegendArrow(q RecognizedQuestion, value string) string {
	if q.Subject != "数学" || len(q.SourceNumberPath) < 2 {
		return value
	}
	lines := strings.Split(value, "\n")
	for i := 1; i+1 < len(lines); i++ {
		if !strings.HasSuffix(strings.TrimSpace(lines[i-1]), "有大小两个圆。") {
			continue
		}
		figure := diagramFigureReference.FindStringSubmatch(lines[i+1])
		if figure == nil {
			continue
		}
		plain := k12.RecognitionSourcePlainTextV1(lines[i])
		plain = diagramUnitTypesetting.ReplaceAllString(strings.NewReplacer(`\,`, " ", `\ `, " ").Replace(plain), "$1")
		legend := circleDiagramLegend.FindStringSubmatch(strings.TrimSpace(plain))
		if legend != nil && strings.Contains(legend[2], figure[1]) {
			lines[i] = strings.Replace(lines[i], legend[1], "", 1)
		}
	}
	return strings.Join(lines, "\n")
}

// 复核可能在当前子问前重述公共图上的尺寸。只消去同一范围内完整匹配的尺寸声明。
func scopedDiagramQuestionText(q RecognizedQuestion, value string) string {
	if len(q.SourceNumberPath) < 2 || q.ImageSourceContext == nil || len(q.ImageSourceContext.Materials) == 0 {
		return value
	}
	value = ignoreCircleDiagramLegendArrow(q, value)
	value = diagramUnitTypesetting.ReplaceAllString(strings.NewReplacer(`\,`, " ", `\ `, " ").Replace(value), "$1")
	before, rest, ok := strings.Cut(value, "将")
	figure := diagramFigureReference.FindStringSubmatch(rest)
	if !ok || figure == nil {
		return value
	}
	clauses := func(s string) []string {
		var parts []string
		for _, part := range strings.FieldsFunc(s, func(r rune) bool { return strings.ContainsRune("，,；;。\n", r) }) {
			part = strings.TrimSpace(part)
			if m := pairedDimensions.FindStringSubmatch(part); m != nil && diagramNamedDimension.MatchString(m[1]) && diagramNamedDimension.MatchString(m[2]) {
				parts = append(parts, m[1], m[2])
				if m[3] != "" {
					parts = append(parts, m[3])
				}
			} else {
				parts = append(parts, part)
			}
		}
		return parts
	}
	dimensions := map[string]string{}
	var figureLegends []string
	var headings []string
	for _, material := range q.ImageSourceContext.Materials {
		if n := len(material.ForOrders); n >= 2 && n <= 20 {
			var markers []rune
			for i := 0; i < n; i++ {
				markers = append(markers, '①'+rune(i))
			}
			figureLegends = append(figureLegends, string(markers))
		}
		frozen := stripReviewMaterialParentNumber(q, plainDiagramText(material.Text))
		if line, _, ok := strings.Cut(frozen, "\n"); ok && strings.HasSuffix(line, "。") {
			headings = append(headings, line)
		}
		for _, part := range clauses(frozen) {
			if part = strings.TrimSpace(part); diagramNamedDimension.MatchString(part) {
				name, _, _ := strings.Cut(part, "=")
				name = strings.TrimSpace(name)
				observed := k12.RecognitionSourceComparisonV1(part)
				if prior, exists := dimensions[name]; exists && prior != observed {
					// 同一符号可能属于不同图形，不能按数值碰巧命中来删除局部条件。
					return value
				}
				dimensions[name] = observed
			}
		}
	}
	if len(dimensions) == 0 {
		return value
	}
	for _, heading := range headings {
		if tail, found := strings.CutPrefix(before, heading); found {
			before = strings.TrimSpace(tail)
			break
		}
	}
	// 编号必须与本题的冻结末级标签一致；图号始终留在问题中。
	label := q.SourceNumberPath[len(q.SourceNumberPath)-1]
	if label != "" && label == q.DisplayLabel && strings.HasPrefix(label, "（") && strings.HasSuffix(label, "）") {
		before = strings.TrimSuffix(strings.TrimSpace(before), label)
	}
	// 两个尺寸只在能从同单位半径严格判大小时才接受额外的“大圆/小圆”说明。
	circleLabels := map[string]string{}
	r, d := diagramNamedDimension.FindStringSubmatch(dimensions["r"]), diagramNamedDimension.FindStringSubmatch(dimensions["d"])
	if strings.Contains(before, "大小两个圆") && r != nil && d != nil && r[3] == d[3] && len(dimensions) == 2 {
		radius, _ := new(big.Rat).SetString(r[2])
		diameter, _ := new(big.Rat).SetString(d[2])
		cmp := radius.Mul(radius, big.NewRat(2, 1)).Cmp(diameter)
		if cmp > 0 {
			circleLabels["大圆"] = "r"
			circleLabels["小圆"] = "d"
		}
		if cmp < 0 {
			circleLabels["大圆"] = "d"
			circleLabels["小圆"] = "r"
		}
	}
	var retained []string
	for _, part := range clauses(before) {
		part = strings.TrimSpace(part)
		if tail, ok := strings.CutPrefix(part, "图中："); ok && diagramNamedDimension.MatchString(tail) {
			part = tail
		}
		legend := strings.Join(strings.Fields(part), "")
		if slices.Contains(figureLegends, legend) && strings.Contains(legend, figure[1]) {
			continue
		}
		for label, expected := range circleLabels {
			condition, found := strings.CutPrefix(part, label)
			if !found {
				continue
			}
			condition = strings.TrimLeft(condition, "：: \t")
			if name, _, ok := strings.Cut(condition, "="); ok && expected == strings.TrimSpace(name) {
				part = condition
				break
			}
		}
		name, _, _ := strings.Cut(part, "=")
		if !diagramNamedDimension.MatchString(part) || dimensions[strings.TrimSpace(name)] != k12.RecognitionSourceComparisonV1(part) {
			retained = append(retained, part)
		}
	}
	return strings.Join(retained, "。") + "将" + diagramFigureReference.ReplaceAllString(rest, "按图${1}所示")
}
