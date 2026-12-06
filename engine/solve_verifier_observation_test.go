package engine

import "testing"

func TestVerificationProgramOptionalNotesDoNotReplaceProof(t *testing.T) {
	input := &verificationInput{Problem: "正方形边长3/4分米，求周长", Solution: "3/4×4=3分米", Candidate: "3分米"}
	for _, tc := range []struct {
		name, raw string
		want      bool
	}{
		{"nested-observation", `{"program":"print('COMPUTED: 3 分米')","scope":"IN_SCOPE","checks":[{"step":"周长是四条边之和","valid":true,"reason":"正方形四边等长"}],"parent_guide_audits":[{"source_digest":"source","scope":"IN_SCOPE","fields":[],"note":"实际响应附带的说明"}]}`, true},
		{"wrong-note-type", `{"program":"print(3)","scope":"IN_SCOPE","checks":[{"step":"乘4","valid":true,"reason":"四边等长"}],"parent_guide_audits":[{"note":{"verdict":"agree"}}]}`, false},
		{"missing-program", `{"scope":"IN_SCOPE","note":"所有答案都对"}`, false},
		{"missing-process", `{"program":"print(3)","scope":"IN_SCOPE","note":"正确"}`, false},
		{"unknown-field", `{"program":"print(3)","scope":"IN_SCOPE","checks":[{"step":"乘4","valid":true,"reason":"四边等长"}],"trusted_result":true}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseVerificationProgram(tc.raw, input)
			if (err == nil) != tc.want {
				t.Fatalf("accepted=%v want=%v err=%v", err == nil, tc.want, err)
			}
		})
	}
}
