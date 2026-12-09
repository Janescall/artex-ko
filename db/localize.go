package db

import (
	"fmt"
	"unicode"
)

// 한국어화 마이그레이션 공용 도구.
//
// 한국어화 이전 버전으로 설치된 DB 에는 내장 시드(규칙 이름·도구 설명·프롬프트 등)가
// 중국어 원문으로 들어가 있고, 대부분의 시드는 최초 1회만 실행돼 코드를 바꿔도 반영되지
// 않는다. 아래 갱신은 "현재 값에 한자가 남아 있고 새 기본값에는 한자가 없을 때"만 바꾸므로
// 사용자가 한국어·영어로 고친 값은 그대로 두고, 매 시작마다 실행해도 결과가 같다.

// HanSQLPattern 은 CJK 통합 한자를 찾는 PostgreSQL 정규식이다.
const HanSQLPattern = `[一-鿿]`

// ContainsHan 은 s 에 CJK 통합 한자(중국어 원문)가 있는지 알려 준다.
func ContainsHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// localizeBuiltinRules 는 중국어 이름·메시지로 시드된 내장 가로채기 규칙과 자산 차단 규칙을
// 현재 코드 기본값(한국어)으로 바꾼다. 행은 패턴으로 찾고, 사용 여부·우선순위·동작은 건드리지
// 않는다.
func (d *DB) localizeBuiltinRules() error {
	rename := func(name, target, typ, pattern, message string) error {
		if ContainsHan(name) || ContainsHan(message) {
			return nil
		}
		_, err := d.Exec(`
UPDATE intercept_rules SET name = $1, message = $2
WHERE match_target = $3 AND match_type = $4 AND pattern = $5 AND (name ~ $6 OR message ~ $6)`,
			name, message, target, typ, pattern, HanSQLPattern)
		if err != nil {
			return fmt.Errorf("rule %q: %w", name, err)
		}
		return nil
	}
	for _, r := range interceptRulesV1 {
		if err := rename(r.name, r.target, r.typ, r.pattern, r.message); err != nil {
			return err
		}
	}
	for _, r := range interceptRulesV2 {
		if err := rename(r.name, "tool_input", "regex", r.pattern, r.message); err != nil {
			return err
		}
	}
	if err := rename(deleteEndpointRuleName, "tool_input", "regex", deleteEndpointPathPattern, deleteEndpointRuleMessage); err != nil {
		return err
	}
	for _, r := range assetInterceptRulesV1 {
		if ContainsHan(r.note) {
			continue
		}
		if _, err := d.Exec(`
UPDATE asset_intercept_rules SET note = $1
WHERE builtin AND kind = $2 AND pattern = $3 AND note ~ $4`, r.note, r.kind, r.pattern, HanSQLPattern); err != nil {
			return fmt.Errorf("asset rule %q: %w", r.pattern, err)
		}
	}
	return nil
}
