package migrate

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestIncompleteQuantityV153PreservesHistoryAndRollback(t *testing.T) {
	db := openV123AssessmentDB(t)
	ctx := t.Context()
	if err := Run(ctx, db, []Migration{K12DeterministicProblemIssueV123, K12UnclearReferenceAnswerV131}); err != nil {
		t.Fatal(err)
	}
	before, schema := snapshotV123History(t, db), readV77AssessmentSchema(t, db)
	stop := errors.New("record version failed")
	if err := migrateK12IncompleteQuantityV153(ctx, db, func(context.Context, *sql.Tx) error { return stop }); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	var ddl string
	if err := db.QueryRow("SELECT sql FROM sqlite_master WHERE name='k12_grading_assessment_items'").Scan(&ddl); err != nil || strings.Contains(ddl, "incomplete_quantity") {
		t.Fatalf("partial migration after rollback: %v", err)
	}
	if err := Run(ctx, db, []Migration{K12IncompleteQuantityV153}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, snapshotV123History(t, db)) || !reflect.DeepEqual(schema, readV77AssessmentSchema(t, db)) {
		t.Fatal("historical facts or schema objects changed")
	}
	const result = `{"Solve":{"problem_issue":"incomplete_quantity","Evidence":{"Verdict":"unverifiable","EvidenceType":"none"}}}`
	for _, tc := range []struct {
		name, payload string
		ok            bool
	}{
		{"incomplete", result, true},
		{"verified", strings.Replace(result, "unverifiable", "agree", 1), false},
		{"unrelated", "{}", false},
		{"guide", strings.TrimSuffix(result, "}") + `,"ParentGuide":{}}`, false},
		{"solution", strings.Replace(result, `"Evidence"`, `"Solution":"17","Evidence"`, 1), false},
	} {
		suffix := "partial-" + tc.name
		seedV77AssessmentParents(t, db, suffix)
		_, err := db.ExecContext(ctx, `INSERT INTO k12_grading_assessment_items(agent_name,job_id,problem_id,attempt_id,confirmed_version,input_digest,status,result_json,result_digest,solve_invocation_id,answer_source_json,projection_status,created_at,updated_at)
			VALUES('agent','job',?,?,1,'input','untrusted',?,'digest',?,'{}','committed',21,22)`,
			"problem-"+suffix, "attempt-"+suffix, tc.payload, "solve-"+suffix)
		if (err == nil) != tc.ok {
			t.Fatalf("%s err=%v", tc.name, err)
		}
	}
	assertV77ForeignKeysClean(t, db)
}
