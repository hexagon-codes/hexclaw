package usecase

import (
	"regexp"
	"strings"
	"unicode"

	k12storage "github.com/hexagon-codes/hexclaw/scenarios/k12/storage"
)

// 题号只识别带定位语义的片段，避免把题目数据当编号。父级与小题一起匹配，绝不丢弃父级回退。
const tutorOrdinal = "[0-9一二三四五六七八九十百]+"

var (
	tutorQuestionNumber  = regexp.MustCompile("第(" + tutorOrdinal + ")(?:大题|题|部分)(?:(?:的)?(?:第[(（]?(" + tutorOrdinal + ")[)）]?(?:小题|小问|问)|[(（](" + tutorOrdinal + ")[)）]))?|第[(（]?(" + tutorOrdinal + ")[)）]?(?:小题|小问|问)")
	tutorUnitQuestion    = regexp.MustCompile("第(" + tutorOrdinal + ")单元(?:的)?第[(（]?(" + tutorOrdinal + ")[)）]?(?:小题|小问|题|问)")
	tutorFractionMention = regexp.MustCompile(`^(?:这道题|这题)?(?:里|中|里面|当中)?(?:的)?[0-9]+[/／][0-9]+(?:是|指|表示|代表|意味|怎么|为何|为什么|从哪)`)
	tutorNumberList      = regexp.MustCompile("第" + tutorOrdinal + "(?:[、,，和与至及到或-]第?" + tutorOrdinal + ")+(?:小题|题|问)")
	tutorExpression      = regexp.MustCompile("(?i)[0-9xyz)](?:[+×÷=*/＝−-])[0-9xyz(]")
	tutorValue           = regexp.MustCompile("[0-9]+(?:[.][0-9]+)?|[零一二三四五六七八九十百千万两]+(?:个|元|角|盒|支|本|天|小时|米|千克|排|辆|人)")
)

func tutorReference(query string) (number string, multiple, standalone bool) {
	text := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		if r >= '０' && r <= '９' {
			return r - '０' + '0'
		}
		return r
	}, query)
	if tutorNumberList.MatchString(text) {
		return "", true, false
	}
	// 单元只是层级，只有明确指向下级试题才构成定位。
	text = tutorUnitQuestion.ReplaceAllString(text, "第${1}大题第${2}小题")
	refs := tutorQuestionNumber.FindAllStringSubmatch(text, -1)
	for _, ref := range refs {
		var path []string
		for _, part := range ref[1:] {
			if part == "" {
				continue
			}
			n := k12storage.NormalizeTutorPrintedNumber(part)
			if n == "" {
				return "", true, false
			}
			path = append(path, n)
		}
		key := strings.Join(path, ".")
		if number != "" && number != key {
			return "", true, false
		}
		number = key
	}
	body := tutorQuestionNumber.ReplaceAllString(text, "")
	// 追问中被解释的一个分数不是自足的除法计算题。
	if (number != "" || tutorQueryContains(text, "这题", "这道题")) && tutorFractionMention.MatchString(body) &&
		len(tutorValue.FindAllString(body, 3)) == 2 && !strings.ContainsAny(body, "=＝") {
		return number, false, false
	}
	// 单纯提及计算步骤、改用另一种讲法或询问某个数值，仍可能是对原题的追问。
	// 确认本轮有独立条件与所求，或清晰的完整算式时，不关联历史图片。
	ask := tutorQueryContains(body, "多少", "几", "多久", "多长", "多远", "多大", "求出", "求解", "howmany", "howmuch")
	expression := tutorExpression.MatchString(body)
	if expression && !tutorQueryContains(body, "为什么", "为何", "怎么得到", "这一步", "哪一步", "从哪", "为什么是", "why") {
		standalone = ask || strings.ContainsAny(body, "=＝？?") || tutorQueryContains(body, "计算", "列式", "解方程", "怎么算", "怎么做")
	}
	if !standalone && ask && len(tutorValue.FindAllString(body, 2)) == 2 {
		standalone = true
	}
	if !standalone && tutorQueryContains(body, "题干：", "题干:", "题目：", "题目:", "已知", "阅读下面", "阅读下列", "仿写", "改成反问句", "造句", "填入合适") && strings.ContainsAny(body, "，。？?：:") {
		standalone = true
	}
	return
}
