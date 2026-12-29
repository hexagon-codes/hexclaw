package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// K12IncompleteQuantityV153 允许明确缺失计算结果的参考解在无评分时单题待核实。
var K12IncompleteQuantityV153 = Migration{
	Version:     153,
	Description: "K12 incomplete quantity reference assessment",
	AtomicFunc:  migrateK12IncompleteQuantityV153,
}

func migrateK12IncompleteQuantityV153(ctx context.Context, db *sql.DB, recordVersion func(context.Context, *sql.Tx) error) (retErr error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var foreignKeys int
	if err := conn.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		return err
	}
	defer func() {
		if foreignKeys != 0 {
			_, restoreErr := conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA foreign_keys=ON`)
			retErr = errors.Join(retErr, restoreErr)
		}
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var ddl string
	if err := tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name='k12_grading_assessment_items'`).Scan(&ddl); err != nil {
		return err
	}
	const needle = `OR (status = 'out_of_scope' AND grade_invocation_id IS NULL)`
	if strings.Count(ddl, needle) != 1 {
		return fmt.Errorf("V153 unexpected grading assessment schema")
	}
	// 只承认求解已返回、缺少数值且不产生学习记录的单题，其他状态及历史结果沿用原 CHECK。
	ddl = strings.Replace(ddl, needle, needle+`
        OR (status = 'untrusted' AND solve_invocation_id IS NOT NULL
            AND grade_invocation_id IS NULL AND parent_guide_invocation_id IS NULL
            AND answer_source_json='{}' AND projection_created=0 AND COALESCE(projection_record_id,'')=''
            AND CASE WHEN json_valid(result_json) THEN
                COALESCE(json_extract(result_json,'$.Solve.problem_issue'),'')='incomplete_quantity'
                AND COALESCE(json_extract(result_json,'$.Solve.Evidence.Verdict'),'')='unverifiable'
                AND COALESCE(json_extract(result_json,'$.Solve.Evidence.EvidenceType'),'') IN ('none','heuristic')
                AND COALESCE(json_extract(result_json,'$.Solve.Solution'),'')=''
                AND COALESCE(json_type(result_json,'$.ParentGuide'),'null')='null'
            ELSE 0 END)
`, 1)
	type schemaObject struct{ name, kind, ddl string }
	var objects []schemaObject
	rows, err := tx.QueryContext(ctx, `SELECT name,type,sql FROM sqlite_master WHERE sql IS NOT NULL AND (type='index' AND tbl_name='k12_grading_assessment_items' OR type='trigger') ORDER BY type,name`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var object schemaObject
		if err := rows.Scan(&object.name, &object.kind, &object.ddl); err != nil {
			rows.Close()
			return err
		}
		objects = append(objects, object)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	// 关联表触发器会引用原表；重建窗口内暂存，随后逐字恢复。
	for _, object := range objects {
		if object.kind == "trigger" {
			if _, err := tx.ExecContext(ctx, `DROP TRIGGER "`+strings.ReplaceAll(object.name, `"`, `""`)+`"`); err != nil {
				return err
			}
		}
	}
	ddl = "CREATE TABLE k12_grading_assessment_items_v153 " + ddl[strings.Index(ddl, "("):]
	for _, statement := range []string{
		ddl,
		`INSERT INTO k12_grading_assessment_items_v153 SELECT * FROM k12_grading_assessment_items`,
		`DROP TABLE k12_grading_assessment_items`,
		`ALTER TABLE k12_grading_assessment_items_v153 RENAME TO k12_grading_assessment_items`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	for _, object := range objects {
		if _, err := tx.ExecContext(ctx, object.ddl); err != nil {
			return err
		}
	}
	var violations int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_foreign_key_check`).Scan(&violations); err != nil {
		return err
	}
	if violations != 0 {
		return fmt.Errorf("V153 foreign-key check found %d conflicts", violations)
	}
	if err := recordVersion(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}
