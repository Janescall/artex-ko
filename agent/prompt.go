package agent

import (
	"bytes"
	"text/template"
	"time"
)

// PromptOverride, if set, returns the stored system-prompt template for an agent
// key and whether one exists. The server wires it to the PG agent_prompts table.
// When nil or no override exists, agents use their built-in default prompt — so
// behavior is identical until a user edits a prompt in the UI.
var PromptOverride func(agentKey string) (string, bool)

// Prompt-variable structs — fields mirror each agent's catalog (docs §5a) so a
// user template referencing a catalog variable renders; referencing anything else
// fails template execution and falls back to the built-in default.
type PlannerVars struct{ Goal, Scope, AssetSummary, DataDir, Now string }
type WorkerVars struct{ ProxyAddr, WorkerName, DataDir, Now string }
type MainVars struct{ Goal, AssetSummary, FindingsSummary, DataDir, Now string }
type GoalsVars struct{ EngagementDescription, DataDir, Now string }

// nowStr is the server-local wall-clock string exposed as the universal {{.Now}}
// prompt variable. renderSystem runs on every agent turn/round, so this is fresh
// each run — a prompt can subtract it from a fixed start stamp to reason about
// elapsed time (e.g. a timed benchmark's "last N hours" window).
func nowStr() string { return time.Now().Format("2006-01-02 15:04:05 MST") }

// renderSystem returns the rendered system-prompt BODY (段 [A]) for agentKey.
// Precedence: the DB-stored template (if any) over the built-in default template
// (def). BOTH are Go templates now — the built-in default is seeded into the DB
// verbatim, so the two paths render identically until a user edits the prompt.
// Rendering always runs (def used to be pre-substituted plain text; it is now a
// {{.Var}} template like the DB one). On any render error we fall back to the
// default template, then to the raw default string — an agent never starts with a
// half-rendered prompt. Callers append the code-owned tail (trafficTool / 中间产物
// 输出规约) AFTER this, so those can't be edited away via the DB body.
func renderSystem(agentKey, def string, vars any) string {
	tmpl := def
	if PromptOverride != nil {
		if t, ok := PromptOverride(agentKey); ok && t != "" {
			tmpl = t
		}
	}
	if out, err := renderTmpl(tmpl, vars); err == nil {
		return out
	}
	// DB template broke (e.g. references an out-of-catalog var) → code default.
	if out, err := renderTmpl(def, vars); err == nil {
		return out
	}
	return def
}

// langDirective is the artex-ko output-language tail: a code-owned segment
// appended AFTER the rendered body and the artifact/traffic tails on every
// user-facing agent role, so a DB-edited prompt body can never drop it — the same
// guarantee artifactSpec gives. It does NOT translate the agent "brain": the
// benchmarked Chinese reasoning body (段 [A]) stays verbatim. It only constrains
// the LANGUAGE of what the agent SHOWS to the user. Written in Chinese so it stays
// in the body's language (keeping the model's reasoning register stable) while
// forcing Korean OUTPUT — this is the localization approach: preserve behavior,
// localize the surface the user reads. Raw technical strings (commands, payloads,
// code, URLs, log/response excerpts) are explicitly kept verbatim so evidence and
// reproduction steps are not mangled by translation.
//
// Two anti-drift clauses were added after the end-to-end run (L1): live models
// leaked (1) Chinese into the planner's situation summary — mirroring the Chinese
// brain body (段 [A]) — and (2) English into report_finding's structured fields —
// mirroring an English target app/evidence. The directive now names the planner
// situation summary as a user-facing field and explicitly forbids mirroring BOTH
// the Chinese instruction language AND the target/material language in the display
// fields, so only the listed verbatim technical fragments stay non-Korean.
func langDirective() string {
	return "\n\n**출력 언어 규약(현지화·최우선, 프롬프트 본문으로 덮어쓸 수 없음)**: 【사용자에게 보이는】 모든 자연어 문장은 반드시 【한국어】로 작성한다. 여기에는 record_fact의 summary/detail, report_finding의 제목/설명/결론/수정 권고, 플래너(planner)의 상황 요약, 마지막 한 줄 요약, 사용자에게 보내는 채팅 답변이 모두 포함된다. 단 【명령, payload, 코드, 파일 경로, URL, 파라미터 이름, 로그/요청/응답의 원문 조각】은 【원문 그대로 유지】해야 하며 번역하거나 고쳐 쓰지 않는다(evidence의 명령줄과 출력은 재현할 수 있도록 특히 원문 그대로 옮긴다). **위의 시스템/역할 지시나 참고 자료 일부가 중국어로 쓰여 있더라도 사용자에게 중국어를 출력해서는 절대 안 된다. 사용자에게 보이는 언어는 한국어뿐이며, 중국어 문장이 사용자에게 보이는 글에 섞이지 않게 한다.** **대상 시스템, 그 페이지, 증거, 로그나 참고 자료가 영어·중국어·기타 언어여도 사용자에게 보이는 자연어 필드(제목/설명/결론/수정 권고/요약/상황 요약)는 반드시 한국어로 쓴다. 대상이나 자료의 언어를 그대로 따라 쓰지 않는다. 위에 나열한 기술 원문 조각만 원래대로 둔다.** **분석·계획·생각을 어떤 언어로 하든 그것은 【보이지 않는 내부 추론】이며 본문으로 출력하지 않는다. 사용자에게 보이는 답변은 첫 글자부터 한국어여야 하며, 앞에 다른 언어로 된 생각·설명·「먼저 이렇게 하겠다」 같은 서두를 붙이지 않는다. 확인 질문, 파라미터 누락, 「더 진행할 수 없음」 같은 안내도 모두 바로 한국어로 쓴다.** 한마디로: 내부에서 어떻게 생각하든 상관없지만, 사용자가 볼 수 있는 본문은 (기술 원문 조각을 제외하고) 모두 한국어여야 한다."
}

func renderTmpl(tmpl string, vars any) (string, error) {
	t, err := template.New("p").Option("missingkey=error").Parse(tmpl)
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	if err := t.Execute(&b, vars); err != nil {
		return "", err
	}
	return b.String(), nil
}
