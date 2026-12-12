package engine

import (
	"strings"
	"testing"

	"github.com/hexagon-codes/hexclaw/internal/elementarymath"
)

const orderedReciprocalProblem = "在括号里填上合适的数，使每组中的两个数互为倒数。\n- 4/11 和（　　）\n- 9 和（　　）\n- （　　）和 5/8\n- 1 和（　　）\n小明说：0的倒数也是0。他的说法对吗？请简要说明理由。"

func TestVerificationOrderedValuesAndJudgment(t *testing.T) {
	computed := "11/4，1/9，8/5，1；小明的说法不对，0没有倒数，因为0与任何数相乘都不等于1"
	for _, tc := range []struct {
		name, candidate   string
		equal, comparable bool
	}{
		{"complete", "**依次填：11/4、1/9、8/5、1。小明的说法不对，0没有倒数。**", true, true},
		{"equivalent fraction", "22/8，2/18，16/10，1；小明的说法错误，因为乘积不为1", true, true},
		{"swapped positions", "1/9，11/4，8/5，1；小明的说法不对", false, true},
		{"wrong value", "11/4，1/9，5/8，1；小明的说法不对", false, true},
		{"wrong judgment", "11/4，1/9，8/5，1；小明的说法正确", false, true},
		{"missing value", "11/4，1/9，8/5；小明的说法不对", false, false},
		{"missing judgment", "11/4，1/9，8/5，1", false, false},
		{"different subject", "11/4，1/9，8/5，1；小红的说法不对", false, false},
		{"extra judgment", "11/4，1/9，8/5，1；小明的说法不对，小红的说法正确", false, false},
		{"incomplete prefix", "解答中出现11/4，1/9，8/5，1；小明的说法不对", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			equal, comparable := verificationAnswersEqual(orderedReciprocalProblem, computed, tc.candidate)
			if equal != tc.equal || comparable != tc.comparable {
				t.Fatalf("equal=%v comparable=%v want %v/%v", equal, comparable, tc.equal, tc.comparable)
			}
		})
	}
}

func TestVerificationOrderedValuesStillRequireExecutionAndProcess(t *testing.T) {
	answer := "11/4，1/9，8/5，1；小明的说法不对"
	input := &verificationInput{Problem: orderedReciprocalProblem, Solution: "按倒数定义逐项检查。", Candidate: answer}
	valid, invalid := true, false
	program := verificationProgram{Scope: "IN_SCOPE", Checks: []verificationStep{{Step: "逐项代回", Valid: &valid, Reason: "各乘积均为1，零不可能乘出1"}}, Note: "已核对"}
	task := "ordered-values-verification"
	missing := verificationProgramJudgment(input, program, nil, task, "program response")
	if verdict, _ := parseVerdict(missing); verdict != verdictUnverifiable {
		t.Fatal("missing execution became verified")
	}
	receipt := standaloneVerifierTestReceipt(task, "COMPUTED: "+answer+"\n")
	program.Checks[0].Valid = &invalid
	judgment := verificationProgramJudgment(input, program, receipt, task, "program response")
	if verdict, _ := parseVerdict(judgment); verdict != verdictDisagree {
		t.Fatal("correct values overrode invalid reasoning")
	}
}

func TestVerificationOrderedBlankValues(t *testing.T) {
	problem := "在括号里填上合适的数：1/3和（　）；7和（　）；（　）和4/5。"
	if equal, comparable := verificationAnswersEqual(problem, "3，1/7，5/4", "依次填：3、1/7、5/4。"); !equal || !comparable {
		t.Fatal("complete ordered blanks rejected")
	}
	if equal, comparable := verificationAnswersEqual(problem, "3，1/7，5/4", "3，5/4，1/7"); equal || !comparable {
		t.Fatal("different blank positions lost")
	}
	if _, comparable := verificationAnswersEqual(problem, "3，1/7，5/4", "3，1/7"); comparable {
		t.Fatal("partial blanks accepted")
	}
}

func TestVerificationSingleFractionFill(t *testing.T) {
	const question = "抽查60人，其中21人达标。达标人数占抽查总人数的(（ ）)/(（ ）)。"
	wire := elementarymath.WithPhotoAnswerRequirements(question+elementarymath.PhotoMaterialSeparator+"全年级有200人。", question)
	spec := verifierSpecWithSolution(wire, "21÷60=7/20。", "7/20", "")
	prompt := verificationProgramPrompt(spec.verification)
	if strings.Contains(prompt, "2 ordered blanks") || !strings.Contains(prompt, "numerator/denominator") || !strings.Contains(spec.Task, wire) {
		t.Fatal("fraction target or frozen source was lost")
	}
	for _, tc := range []struct {
		question, computed, candidate string
		equal, comparable             bool
	}{
		{wire, "21/60", "7/20", true, true},
		{"合格件数占总数的（ ）/（ ）。", "4/10", `\(\frac{2}{5}\)`, true, true},
		{wire, "7/20", "20/7", false, true},
		{wire, "7/20", "3500001/10000000", false, true},
		{wire, "7/20", "7/20或21/60，答案不唯一", false, false},
		{wire, "7/20；另外70人", "7/20", false, false},
		{wire, "7/0", "7/0", false, false},
		{wire, "7，20", "7，20", false, false},
		{wire, "35%", "35%", false, false},
		{wire, "70人", "70人", false, false},
		{"抽查（ ）人，达标人数占抽查总人数的（ ）/（ ）。", "7/20", "7/20", false, false},
		{question + "估计全年级达标人数。", "7/20", "7/20", false, false},
		{"先求达标人数，再填达标人数占总人数的（ ）/（ ）。", "7/20", "7/20", false, false},
		{"用最简分数表示达标人数占总人数的（ ）/（ ）。", "21/60", "7/20", false, false},
		{"达标人数和总人数分别是（ ）、（ ）。", "7/20", "7/20", false, false},
	} {
		equal, comparable := verificationAnswersEqual(tc.question, tc.computed, tc.candidate)
		if equal != tc.equal || comparable != tc.comparable {
			t.Errorf("question=%q computed=%q candidate=%q got %v/%v, want %v/%v", tc.question, tc.computed, tc.candidate, equal, comparable, tc.equal, tc.comparable)
		}
	}
}

func TestSingleFractionFillRequiresVerifiedAgreement(t *testing.T) {
	const question = "抽查60人，其中21人达标。达标人数占抽查总人数的(（ ）)/(（ ）)。"
	const stdout = "60×7/20=21人\nCOMPUTED: 7/20\n"
	const agree = "VERDICT: AGREE\nPROCESS: VALID\nCOMPUTED: 7/20"
	for _, tc := range []struct {
		name, output, stdout, answer string
		want                         verifyVerdict
		grounded                     bool
	}{
		{"equivalent", agree, stdout, "21/60", verdictAgree, true},
		{"missing receipt", agree, "", "7/20", verdictAgree, false},
		{"conflicting stdout", agree, "COMPUTED: 20/7\n", "7/20", verdictAgree, false},
		{"multiple answers", agree, stdout, "7/20或21/60，答案不唯一", verdictAgree, false},
		{"no process", "VERDICT: AGREE\nCOMPUTED: 7/20", stdout, "7/20", verdictAgree, false},
		{"invalid", "VERDICT: AGREE\nPROCESS: INVALID\nCOMPUTED: 7/20", stdout, "7/20", verdictDisagree, false},
		{"rejected", "VERDICT: DISAGREE\nPROCESS: VALID\nCOMPUTED: 7/20", stdout, "7/20", verdictDisagree, false},
		{"unknown", "VERDICT: UNVERIFIABLE\nPROCESS: VALID\nCOMPUTED: 7/20", stdout, "7/20", verdictUnverifiable, false},
		{"out of scope", "VERDICT: OUT_OF_SCOPE\nPROCESS: VALID\nCOMPUTED: 7/20", stdout, "7/20", verdictOutOfScope, false},
		{"not explicit", "AGREE\nPROCESS: VALID\nCOMPUTED: 7/20", stdout, "7/20", verdictAgree, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec := &solveExec{verifierOut: tc.output, verifierStdout: tc.stdout}
			verdict, _, grounded := NewSolveSkill(exec.fn, nil).verifySolution(t.Context(), question, "21÷60=7/20。\n答案："+tc.answer, tc.answer, "")
			if verdict != tc.want || grounded != tc.grounded {
				t.Fatalf("verdict=%s grounded=%v want %s/%v", verdictString(verdict), grounded, verdictString(tc.want), tc.grounded)
			}
		})
	}
}

func TestVerificationNumericalResultJudgment(t *testing.T) {
	problem := "图书角新添故事书和科技书共64本，科技书的本数是故事书的3/5。小华算出故事书有40本，科技书有24本。请根据题中的两个条件，判断他的结果是否正确，并简要说明理由。"
	computed := "故事书40本，科技书24本；小华的结果正确"
	for _, tc := range []struct {
		answer            string
		equal, comparable bool
	}{
		{"**小华的结果正确。**", true, true},
		{"故事书有40本，科技书有24本；小华的结果正确", true, true},
		{"小华的结果错误", false, true},
		{"小明的结果正确", false, false},
		{"正确", false, false},
		{"故事书41本，科技书23本；小华的结果正确", false, false},
		{"小华的结果正确；小明的结果错误", false, false},
	} {
		equal, comparable := verificationAnswersEqual(problem, computed, tc.answer)
		if comparable != tc.comparable || (comparable && equal != tc.equal) {
			t.Fatalf("%q: equal=%v comparable=%v want %v/%v", tc.answer, equal, comparable, tc.equal, tc.comparable)
		}
	}
	if _, _, scoped := resultJudgmentVerificationAnswersEqual("小华算出故事书有40本，科技书有24本。两种书各有多少本？", computed, "小华的结果正确"); scoped {
		t.Fatal("quantity question became judgment-only")
	}
}
