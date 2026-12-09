package server

import (
	"log"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// localizeChineseDefaults 는 한국어화 이전 버전으로 설치된 DB 에 남은 중국어 기본값을 현재
// 코드 기본값(한국어)으로 바꾼다. 내장 시드는 대부분 최초 1회만 들어가 코드 변경이 기존 DB 에
// 닿지 않기 때문이다(도구 설명은 db.SeedTool, 규칙은 db.localizeBuiltinRules 가 처리).
//
// 현재 값에 한자가 남아 있고 새 기본값에는 한자가 없을 때만 바꾸므로, 사용자가 한국어·영어로
// 고친 내용은 유지되고 매 시작마다 실행해도 결과가 같다. 프롬프트는 새 버전으로 추가되어 이전
// 버전은 버전 이력에 남는다(ResetPromptToDefault — 「기본값 복원」 버튼과 같은 경로).
func (s *Server) localizeChineseDefaults() {
	pg := s.m.pg
	prompts := map[string]string{
		"reporter":               agent.ReporterDefaultPrompt,
		db.FindingRetestAgentKey: agent.RetesterDefaultPrompt,
	}
	for key, tmpl := range agent.BuiltinPromptSeeds() {
		prompts[key] = tmpl
	}
	for key, tmpl := range prompts {
		if tmpl == "" || db.ContainsHan(tmpl) {
			continue
		}
		a, err := pg.GetAgentByKey(key)
		if err != nil || a == nil {
			continue
		}
		cur, err := pg.CurrentPrompt(a.ID)
		if err != nil || !db.ContainsHan(cur) {
			continue
		}
		if _, err := pg.ResetPromptToDefault(a.ID, tmpl); err != nil {
			log.Printf("[prompts] %s 프롬프트를 한국어 기본값으로 갱신 실패: %v", key, err)
			continue
		}
		log.Printf("[prompts] %s 프롬프트를 한국어 기본값으로 갱신(이전 버전은 이력에 보존)", key)
	}
	// 재검증 에이전트는 최초 1회만 시드되므로 중국어 이름·설명이 남아 있으면 바꾼다.
	if _, err := pg.Exec(`UPDATE agents
SET name = CASE WHEN name ~ $4 THEN $1 ELSE name END,
    description = CASE WHEN COALESCE(description, '') ~ $4 THEN $2 ELSE description END
WHERE key = $3 AND (name ~ $4 OR COALESCE(description, '') ~ $4)`,
		retesterAgentName, retesterAgentDescription, db.FindingRetestAgentKey, db.HanSQLPattern); err != nil {
		log.Printf("[agents] 재검증 에이전트 이름 한국어화 실패: %v", err)
	}
}
