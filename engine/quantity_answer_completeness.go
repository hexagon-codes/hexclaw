package engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"math/big"
	"regexp"
	"strings"

	"github.com/hexagon-codes/hexclaw/adapter"
	"github.com/hexagon-codes/hexclaw/internal/elementarymath"
)

var quantitySlotUnitPrefix = regexp.MustCompile(`(?i)^(` + elementarymath.UnitPattern() + `)(?:[\s。.,，;；!?？]|$)`)
var quantityAnswerUnitSuffix = regexp.MustCompile(`(?i)(` + elementarymath.UnitPattern() + `)\s*$`)
var piLeftProduct = regexp.MustCompile(`([0-9)π])\s*π`)
var piRightProduct = regexp.MustCompile(`π\s*([0-9(])`)
var piParenthesizedProduct = regexp.MustCompile(`([0-9)])\s*\(`)

func printedQuantitySlotUnit(problem string) string {
	if _, current, _, ok := elementarymath.ParseMathSubproblem(problem); ok {
		problem = current
	}
	problem = normalizeArithmeticAnswerMarkup(adapter.NormalizeMathText(problem))
	slots := verificationBlankSlotRe.FindAllStringIndex(problem, -1)
	if len(slots) != 1 {
		return ""
	}
	unit := quantitySlotUnitPrefix.FindStringSubmatch(strings.TrimSpace(problem[slots[0][1]:]))
	if len(unit) != 2 || elementarymath.NormalizeUnit(unit[1]) == "" {
		return ""
	}
	return elementarymath.NormalizeUnit(unit[1])
}

// QuantityAnswerCompleteness 只检查当前题唯一的已知单位空位是否收到完整数量。
// 返回值不证明数值正确、过程正确或原图可读；没有明确数量目标时不改变原求解语义。
func QuantityAnswerCompleteness(problem, answer string) (required, complete bool) {
	unit := printedQuantitySlotUnit(problem)
	if unit == "" {
		return false, false
	}
	answer = normalizeAnswer(normalizeArithmeticAnswerMarkup(adapter.NormalizeMathText(answer)))
	for _, prefix := range []string{"最终答案：", "最终答案:", "答案：", "答案:", "答：", "答:"} {
		answer = strings.TrimSpace(strings.TrimPrefix(answer, prefix))
	}
	// 只解开完整的肯定命名答句；后续仍检查整个量，不从解释段落抽取数字。
	named := namedQuantityConclusionRe.FindStringSubmatch(strings.NewReplacer("：", "为", ":", "为").Replace(answer))
	if len(named) == 3 && affirmativeCountLabel(named[1]) {
		answer = named[2]
	}
	if _, ok := completeVerificationQuantity(answer); ok {
		return true, true
	}
	return true, completePiQuantity(answer) || completePairedPiQuantity(answer, unit)
}

// 只接受完整括注或显式说明精确量的分句，两个量都必须通过下方单位和数值核对。
const schoolPiValue = `(?:按|取)?\s*π\s*(?:取|约等于|≈|=|＝)\s*3\.14\s*(?:计算)?`
const schoolPiLabel = `(?:若)?(?:不用近似值|保留\s*π|用\s*π\s*表示(?:时)?|精确值)[，,]?(?:\s*(?:写作|写成|是|为|[：:]))?`

var schoolPiPair = regexp.MustCompile(`^([^()（）;；]+)[（(]\s*(?:` + schoolPiValue + `\s*(?:[；;,，]|时\s*(?:约为|是|为|约等于|≈|[：:])?)\s*)?(?:` + schoolPiLabel + `)?\s*([^（）()]+)[）)]$`)
var schoolPiClause = regexp.MustCompile(`^([^()（）;；]+)[；;]\s*` + schoolPiLabel + `\s*([^（）()]+)$`)

// 小学题常将按 π 取 3.14 的结果与保留 π 的结果并列。只认完整双写、
// 同题单位和精确有理数换算；这里不决定两式数学等价或学生作答对错。
func completePairedPiQuantity(answer, printedUnit string) bool {
	if len(answer) > 1024 {
		return false
	}
	answer = strings.ReplaceAll(answer, `\pi`, "π")
	parts := equivalentQuantityRe.FindStringSubmatch(answer)
	if len(parts) != 3 {
		parts = schoolPiPair.FindStringSubmatch(answer)
	}
	if len(parts) != 3 {
		parts = schoolPiClause.FindStringSubmatch(answer)
	}
	if len(parts) != 3 {
		symbolic, decimal, ok := strings.Cut(answer, "≈")
		if !ok {
			return false
		}
		parts = []string{"", symbolic, decimal}
	}
	left, right := strings.TrimSpace(parts[1]), strings.TrimSpace(parts[2])
	if strings.Contains(right, "π") {
		left, right = right, left
	}
	if !completePiQuantity(left) || !bareQuantityRe.MatchString(right) {
		return false
	}
	suffix := quantityAnswerUnitSuffix.FindStringIndex(left)
	if suffix == nil || normalizeAnswerUnit(left[suffix[0]:]) != normalizeAnswerUnit(printedUnit) {
		return false
	}
	dec, ok := parseAnswerQuantity(right)
	if !ok || dec.unit != normalizeAnswerUnit(printedUnit) {
		return false
	}
	coef, ok := strings.CutSuffix(strings.TrimSpace(left[:suffix[0]]), "π")
	if !ok {
		return false
	}
	coef = strings.TrimSpace(coef)
	if coef == "" {
		coef = "1"
	}
	factor, ok := new(big.Rat).SetString(coef)
	if !ok {
		return false
	}
	value, ok := new(big.Rat).SetString(dec.value)
	return ok && factor.Mul(factor, big.NewRat(314, 100)).Cmp(value) == 0
}

// π保留为符号，只用标准表达式语法检查完整性，不以近似值替换或推断正确答案。
func completePiQuantity(answer string) bool {
	answer = strings.ReplaceAll(answer, `\pi`, "π")
	if !strings.Contains(answer, "π") {
		return false
	}
	if unit := quantityAnswerUnitSuffix.FindStringIndex(answer); unit != nil {
		answer = strings.TrimSpace(answer[:unit[0]])
	}
	answer = strings.NewReplacer("×", "*", "÷", "/", "＋", "+", "－", "-", "−", "-", "（", "(", "）", ")").Replace(answer)
	answer = piLeftProduct.ReplaceAllString(answer, "$1*π")
	answer = piRightProduct.ReplaceAllString(answer, "π*$1")
	answer = piParenthesizedProduct.ReplaceAllString(answer, "$1*(")
	expression, err := parser.ParseExpr(answer)
	if err != nil {
		return false
	}
	valid, hasPi := true, false
	ast.Inspect(expression, func(node ast.Node) bool {
		if !valid {
			return false
		}
		switch n := node.(type) {
		case nil, *ast.ParenExpr:
		case *ast.Ident:
			valid = n.Name == "π"
			hasPi = hasPi || valid
		case *ast.BasicLit:
			_, valid = numericValue(n.Value)
			valid = valid && (n.Kind == token.INT || n.Kind == token.FLOAT)
		case *ast.UnaryExpr:
			valid = n.Op == token.ADD || n.Op == token.SUB
		case *ast.BinaryExpr:
			valid = n.Op == token.ADD || n.Op == token.SUB || n.Op == token.MUL || n.Op == token.QUO
			if n.Op == token.QUO {
				remaining := 64
				if value, known := evalArithmeticNode(n.Y, &remaining); known && value.Sign() == 0 {
					valid = false
				}
			}
		default:
			valid = false
		}
		return valid
	})
	return valid && hasPi
}
