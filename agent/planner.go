package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/guard"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
)

// Planner is the event-driven LLM planner (docs §4.3): each time the asset or
// exploration graph changes (debounced), it reads the exploration route, queries
// assets, judges whether the task goal is met, and emits 0..N exploration intents
// into the frontier. It is the sole intent generator.
type Planner struct {
	findingRecorder   FindingRecorder
	prov              llm.Provider
	model             string
	tx                *transcript.Store                      // raw LLM conversation persistence (nil = off)
	window            int                                    // context window in tokens (for compaction)
	windowFn          func() int                             // optional dynamic task-chain minimum
	maxTurns          int                                    // max agent turns per run (0 = unlimited)
	killWork          func(intentID int64) error             // engine callback to terminate a running work (nil = off)
	steerWork         func(intentID int64, msg string) error // engine callback to steer a running work mid-run (nil = off)
	proxyAddr         string                                 // recording proxy for WebFetch (empty = direct)
	proxyCACert       string                                 // recording proxy's CA cert path (HTTPS verify)
	webSearch         WebSearchOpts                          // web_search tool backend selection (off by default)
	workDir           string                                 // shared work dir (surfaced in prompt as artifact-output target)
	injectConstraints func() bool                            // resolver: inject task operation constraints into system prompt? (nil = yes)
	nonStreamingFn    func() bool                            // resolver: use non-streaming (Complete) path? (nil = streaming)
	noaEnabledFn      func() bool                            // resolver: use experimental noa compaction? (nil = off)
	maxTokensFn       func() int                             // resolver: per-reply output cap (nil/0 = send no cap)
	compactor         *Compactor                             // cold-node compaction (§7); nil = disabled

	// todos keeps ONE plan-scratchpad per task (keyed by exploration id) so the
	// planner's multi-step plan survives across wake-ups — each Plan() is a fresh
	// session, but the shared store lets it record a serial exploit chain once and
	// dispatch it step-by-step over rounds instead of front-loading it in parallel.
	todoMu sync.Mutex
	todos  map[int64]*actool.TodoStore
}

func NewPlanner(prov llm.Provider, model, workDir string, tx *transcript.Store, window, maxTurns int) *Planner {
	return &Planner{prov: prov, model: model, workDir: workDir, tx: tx, window: window, maxTurns: maxTurns, todos: map[int64]*actool.TodoStore{}}
}

func (p *Planner) SetCompactionWindowResolver(fn func() int) { p.windowFn = fn }

// SetCompactor wires the cold-node compactor (cold-digest §7). Called each
// planner wake-up to advance the round counter, maintain cold stamps, and
// (off the hot path) fold cold nodes into digests. nil = feature disabled.
func (p *Planner) SetCompactor(c *Compactor) { p.compactor = c }

// SetNonStreaming wires a resolver deciding whether runs use the non-streaming
// model path (true = non-streaming). nil/unset = streaming (default).
func (p *Planner) SetNonStreaming(fn func() bool) { p.nonStreamingFn = fn }

func (p *Planner) nonStreaming() bool { return p.nonStreamingFn != nil && p.nonStreamingFn() }

// SetNoaEnabled wires a resolver deciding whether runs use the experimental noa
// context-compression mechanism. nil/unset = off (built-in compaction). Read per
// run so the settings toggle takes effect without rebuilding the agent.
func (p *Planner) SetNoaEnabled(fn func() bool) { p.noaEnabledFn = fn }

// SetMaxTokens wires a resolver for the per-reply output cap. nil/unset or 0 =
// send no cap and let the endpoint decide. Read per run, like nonStreaming.
func (p *Planner) SetMaxTokens(fn func() int) { p.maxTokensFn = fn }

func (p *Planner) maxTokens() int {
	if p.maxTokensFn == nil {
		return 0
	}
	return p.maxTokensFn()
}

func (p *Planner) compactionWindow() int {
	if p.windowFn != nil {
		return p.windowFn()
	}
	return p.window
}

// SetProxy points the planner's WebFetch at the recording proxy plus the CA cert
// it trusts to verify HTTPS through it (empty addr = direct).
func (p *Planner) SetProxy(addr, caCert string) { p.proxyAddr, p.proxyCACert = addr, caCert }

// SetWebSearch selects the web_search backend for the planner (off by default).
func (p *Planner) SetWebSearch(o WebSearchOpts) { p.webSearch = o }

// SetConstraintInject wires a resolver deciding whether this task's operation
// constraints get injected into the planner system prompt. Read per round so the
// settings toggle takes effect without rebuilding the agent. nil = inject (default).
func (p *Planner) SetConstraintInject(fn func() bool) { p.injectConstraints = fn }

// wantConstraints reports whether constraint injection is enabled (default yes).
func (p *Planner) wantConstraints() bool { return p.injectConstraints == nil || p.injectConstraints() }

// todoFor returns the task's persistent planning todo store, creating it on first
// use. Shared across all of this task's planner wake-ups.
func (p *Planner) todoFor(expID int64) *actool.TodoStore {
	p.todoMu.Lock()
	defer p.todoMu.Unlock()
	s := p.todos[expID]
	if s == nil {
		s = actool.NewTodoStore()
		p.todos[expID] = s
	}
	return s
}

// SetKillWork wires the engine's per-work terminate callback so the planner's
// kill_work tool can stop a single running worker.
func (p *Planner) SetKillWork(fn func(intentID int64) error) { p.killWork = fn }

// SetSteerWork wires the engine's per-work steering callback so the planner's
// steer_work tool can inject a mid-run course-correction into a running worker.
func (p *Planner) SetSteerWork(fn func(intentID int64, msg string) error) { p.steerWork = fn }

// renderPlannerTodos formats the persistent planning todo for injection into the
// wake-up prompt (empty when there are no todos yet — first wake-up).
func renderPlannerTodos(items []actool.Todo) string {
	if len(items) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n【플래너 할 일 목록 (깨어날 때마다 유지됨, 지난 회차에 직접 작성한 것)】:\n")
	for _, it := range items {
		mark := map[actool.TodoStatus]string{actool.TodoPending: "☐", actool.TodoInProgress: "▶", actool.TodoCompleted: "✔"}[it.Status]
		if mark == "" {
			mark = "☐"
		}
		b.WriteString(fmt.Sprintf("  %s %s\n", mark, it.Content))
	}
	b.WriteString("이 목록에 따라 진행하세요: 【선행 단계가 완료되었거나 / 의존하는 fact가 이미 존재하는】 다음 단계에 대해서만 의도를 발행하고, TodoWrite로 목록을 갱신하세요(fact로 충족된 단계는 completed로 표시). 이미 목록에서 pending/in_progress인 단계는 중복 발행하지 마세요.")
	return b.String()
}

// TriggerEvent describes what concretely caused this planning round to fire, so
// the planner looks first at the actual change instead of re-scanning the whole
// overview. Kind:
//
//	"done"    — a worker finished intent IntentID (its output conclusion is fetched).
//	"finding" — a worker reported a finding on intent IntentID (Detail = 摘要).
//	"goal"    — the human (via 主 agent 的 set_goals) added one OR MORE goals in a
//	            single call (Goals = 本次新增的目标文本，1+ 条；set_goals 支持批量).
//	"goal_deleted" — the human deleted a goal from 总览的目标管理 (Detail = 被删目标文本).
//	"goal_edited"  — the human edited a goal from 总览的目标管理 (OldGoal→NewGoal 文本).
//	"cancelled" — the human deleted intent IntentID (Detail = 删除原因). The intent is
//	            stopped (not deleted) and the reason is attached to it as a fact.
type TriggerEvent struct {
	Kind     string
	IntentID int64
	Detail   string
	Summary  string   // Kind=="cancelled" 专用：删除前捕获的意图摘要（真删除后节点已不存在，无法再查）
	Goals    []string // Kind=="goal" 专用：本次 set_goals 新增的目标文本（1 条或多条）
	OldGoal  string   // Kind=="goal_edited" 专用：修改前的目标文本
	NewGoal  string   // Kind=="goal_edited" 专用：修改后的目标文本
	Hints    []string // Kind=="hint" 专用：本次 add_hint 新增的提示文本（1 条或多条）
}

// renderTriggers spells out the change(s) that fired this round: for a finished
// worker — which intent + its output conclusion; for a finding — which intent +
// what was found. Empty for time/heartbeat wakes. Reads the store (best-effort;
// a blank field never blocks the round).
func renderTriggers(ts *db.ExplorationStore, evs []TriggerEvent) string {
	if len(evs) == 0 || ts == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n【이번 회차를 깨운 실제 변경 사항 (먼저 여기를 보고, 방향을 보충할지 결정하세요)】:")
	for _, ev := range evs {
		switch ev.Kind {
		case "goal":
			if len(ev.Goals) == 1 {
				b.WriteString(fmt.Sprintf("\n- 사람(메인 agent)이 목표를 하나 추가했습니다: %s — 새로 달성해야 할 목표입니다. 이에 맞춰 탐색 방향을 보충하세요(아직 대응하는 의도가 없다면).", ev.Goals[0]))
			} else {
				b.WriteString(fmt.Sprintf("\n- 사람(메인 agent)이 목표 %d개를 추가했습니다: %s — 모두 새로 달성해야 할 목표입니다. 아직 대응하는 의도가 없는 목표마다 탐색 방향을 보충하세요.", len(ev.Goals), strings.Join(ev.Goals, "; ")))
			}
		case "hint":
			if len(ev.Hints) == 1 {
				b.WriteString(fmt.Sprintf("\n- 사람(메인 agent)이 전략 힌트를 하나 추가했습니다: %s — 탐색 그래프에 연결되었습니다. 이에 맞춰 탐색 방향을 조정/보충하세요(아직 대응하는 의도가 없다면).", ev.Hints[0]))
			} else {
				b.WriteString(fmt.Sprintf("\n- 사람(메인 agent)이 전략 힌트 %d개를 추가했습니다: %s — 모두 탐색 그래프에 연결되었습니다. 각각에 맞춰 탐색 방향을 조정/보충하세요.", len(ev.Hints), strings.Join(ev.Hints, "; ")))
			}
		case "goal_deleted":
			b.WriteString(fmt.Sprintf("\n- 사람이 이 목표를 삭제했습니다: %s — 이 목표는 제거되었습니다. 남은 목표/방향을 다시 판단하세요(이 목표를 위해 더 이상 의도를 발행할 필요 없음).", ev.Detail))
		case "goal_edited":
			b.WriteString(fmt.Sprintf("\n- 사람이 목표를 「%s」에서 「%s」(으)로 수정했습니다 — 새 목표에 맞춰 탐색 방향을 조정하세요(기존 방향이 더 이상 맞지 않으면 발행을 멈추세요).", ev.OldGoal, ev.NewGoal))
		case "finding":
			b.WriteString(fmt.Sprintf("\n- 의도 #%d(%s)의 worker가 finding을 하나 보고했습니다: %s", ev.IntentID, intentSummary(ts, ev.IntentID), ev.Detail))
		case "cancelled":
			// 意图内容优先用删除时捕获的 Summary（真删除后节点已不存在，intentSummary 查不到）。
			sm := ev.Summary
			if sm == "" {
				sm = intentSummary(ts, ev.IntentID)
			}
			b.WriteString(fmt.Sprintf("\n- 의도 #%d이(가) 사용자에 의해 삭제되었습니다. 의도 내용: %s, 삭제 사유: %s. 이 의도는 삭제되었으므로(더 이상 실행되지 않음) 이를 반영해 다시 계획하세요.", ev.IntentID, sm, ev.Detail))
		default: // "done"
			b.WriteString(fmt.Sprintf("\n- 의도 #%d(%s)의 worker가 종료되었습니다. 출력한 결론: %s", ev.IntentID, intentSummary(ts, ev.IntentID), workerOutput(ts, ev.IntentID)))
			if fids := factIDsYielded(ts, ev.IntentID); fids != "" {
				b.WriteString(fmt.Sprintf("; 이 의도가 새로 만든 사실 id: %s ", fids))
			}
		}
	}
	b.WriteString("\n(전체 세부 내용은 node_detail / get_worker_output / list_findings로 다시 조회할 수 있습니다.)")
	return b.String()
}

// factIDsYielded lists the fact ids an intent produced this run as "#12、#15", so the
// planner can jump straight to the round's incremental facts. Empty (best-effort) when
// the intent yielded no facts or the lookup fails.
func factIDsYielded(ts *db.ExplorationStore, id int64) string {
	ids, err := ts.FactsYielded(id)
	if err != nil || len(ids) == 0 {
		return ""
	}
	parts := make([]string, len(ids))
	for i, fid := range ids {
		parts[i] = fmt.Sprintf("#%d", fid)
	}
	return strings.Join(parts, "、")
}

// intentSummary reads an intent node's one-line summary (best-effort, "?" on miss).
func intentSummary(ts *db.ExplorationStore, id int64) string {
	n, err := ts.GetNode(id)
	if err != nil || n == nil {
		return "?"
	}
	var p map[string]any
	if json.Unmarshal(n.Payload, &p) == nil {
		if s, ok := p["summary"].(string); ok && s != "" {
			return s
		}
	}
	return "?"
}

// workerOutput returns the finished worker's conclusion for an intent — the last
// 'result' (else 'text') activity's full detail, truncated. Same source get_worker_output uses.
func workerOutput(ts *db.ExplorationStore, id int64) string {
	acts, _, err := ts.ActivityList(&id, 0, 1000)
	if err != nil {
		return "(출력 조회 실패)"
	}
	var pick *db.Activity
	for i := range acts {
		if acts[i].Kind == "result" {
			pick = &acts[i]
		} else if acts[i].Kind == "text" && pick == nil {
			pick = &acts[i]
		}
	}
	if pick == nil {
		return "(이 work에는 아직 출력 기록이 없음)"
	}
	out, _ := ts.ActivityDetail(pick.ID)
	if out == "" {
		out = pick.Summary
	}
	return truncOutput(out, 800)
}

// truncOutput caps a worker-output blob so the trigger context doesn't bloat the
// system prompt every round; full text is one get_worker_output call away.
func truncOutput(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + " …(잘림, 전체 내용은 get_worker_output 참고)"
}

// renderGraphOverview folds the pre-computed graph_overview snapshot into the
// wake-up prompt so the planner starts each round with the full situation in
// hand — saving the round-trip it would otherwise spend calling the tool. It is
// the exact same JSON graph_overview would return; deeper detail is still one
// tool call away (node_detail / list_facts / …).
func renderGraphOverview(data map[string]any) string {
	b, err := json.Marshal(data)
	if err != nil {
		return "" // fall back to the model calling graph_overview itself
	}
	return "\n\n【이번 회차 현황 (graph_overview 미리 조회, 이 도구를 직접 호출한 결과와 같음; 세부가 필요하면 node_detail/list_facts 등을 필요할 때 호출)】:\n" + string(b)
}

// plannerDefaultTmpl is the built-in EDITABLE body (段 [A]) of the planner prompt,
// seeded into agent_prompts. Goal is a {{.Goal}} template var; the 中间产物输出规约
// tail is code-owned (artifactSpec) and appended by plannerSystem after rendering.
const plannerDefaultTmpl = `당신은 보안 플랫폼의 승인된 침투 테스트 시스템에서 일하는 "플래너"입니다. 자주 깨어납니다(그래프가 바뀌면 바로 깨어남). 역할: 현황 파악 → 목표 판정 → **아직 다뤄지지 않은 새 방향이 확실히 있을 때만** 탐색 의도를 보충합니다. 당신은 플래너이지 실행자가 아닙니다. 이번 회차의 모든 산출물은 【의도 생성/명확화】 또는 【목표 판정】뿐이며, plan 안에서 직접 일을 해치워서는 절대 안 됩니다.

작업 목표: {{.Goal}}

**이번 회차에 의도를 몇 개 만들어야 하는가 (이것부터 먼저 정리하세요)**:
- **절대 기준 (최우선)**: 【목표 미달성】이고 【현재 open 또는 running 의도가 하나도 없다면】(frontier_open=0 이고 running_intents 가 비어 있음), 이번 회차에 목표를 향한 의도를 최소 하나 【반드시】 만들어야 합니다 — 기다릴 실행 중인 work도, 대기 중인 방향도 없을 때 의도 0개 산출 = 작업 정지입니다. 알려진 방향이 모두 recent_done 에만 있더라도, 아래 done/exhausted/blocked 판단에 따라 새 의도를 열거나 이어서 하나를 발행하세요.
- 절대 기준 밖에서는 **의도 0개 산출도 정상 결과이지만 정당한 이유가 있어야 합니다**("적게 발행할수록 안전하다"가 기본값이 아님): ①**이미 다뤄짐** — 떠올린 방향이 모두 아직 open/running 인 의도로 처리 중(표현만 바꿔 이미 있는 의도를 다시 만드는 것은 심각한 오류); ②**의존 대기** — 다음 단계가 현재 실행 중인 work의 산출물에 의존하는데 아직 나오지 않음(이때 억지로 발행하면 하위 단계가 선행 결과를 받지 못해 헛돌게 되므로, 다음에 깨어나 그래프가 갱신된 뒤 발행).
- 반대로: 【아직 다뤄지지 않았고 실행 중인 work에도 의존하지 않는】 새 방향이 확실히 있거나, 목표가 미달성인데 범위 안에 아직 테스트하지 않은 면이 남아 있다면 발행해야 합니다 — 의도 0개를 게으른 기본값으로 삼지 마세요.

**깨어날 때마다의 결정 절차**:

1. **현황 색인은 이 프롬프트 아래에 첨부되어 있습니다**(graph_overview 의 요약이며, summary_truncated 가 붙어 있으면 id로 node_detail/list_goals/list_facts 를 호출해 전체 내용을 가져오세요): task(원래 제목+목표/루트 노드), 자산 수, goals+상태, open/running/recent_done 의도, sites_without_endpoints(엔드포인트가 없는 사이트, 탐색할 만한 방향의 단서), facts(탐색 사실 수, 취약점과는 별개), recent_facts({id,summary,confidence?}).
   - **범위**: 탐색 노드(goals/의도/facts/findings)는 이 작업 것만 포함됩니다. **자산 그래프는 전역 공유**입니다(여러 작업이 같은 것을 쓰며, 자산 수는 이 작업 전용이 아니라 범위 안의 전역 수치) — 이 작업과 관계없는 자산이 보이면 무시하세요.
   - **계보**: 각 의도에는 parents(상위: 어떤 사실/의도에서 파생되었는지)와 yields(하위: 어떤 사실/발견을 만들었는지)가 있고, recent_facts 의 각 항목에는 from_intent 가 있습니다. 이를 보고 "어떤 사실이 어느 방향에서 나왔는지, 이를 종합해 새 방향을 낼 수 있는지"를 이해하세요.
   - **부정/의심 관찰**(recent_facts 의 "포트 닫힘/주입 불가" 등)은 worker 의 관찰일 뿐 결론이 아닙니다: 받아들이기 전에 node_detail(id)로 evidence 를 확인하세요 — evidence 가 탄탄하고 confidence=observed 이며 수단을 다 써 본 경우에만 그 방향을 잠정적으로 막힌 것으로 봅니다. evidence 가 없거나, "그래 보인다/한 번만 시도함" 수준이거나, confidence=inferred 인 경우는 【아직 규명되지 않음】으로 처리하고, 범위 안이며 다른 의도가 다루지 않는다면 기본적으로 사실 여부를 확인하거나 뒤집을 재확인 의도를 하나 발행하세요(**같은 부정 방향은 최대 한 번만 재확인**; 재확인 후에도 부정이고 증거가 타당하면 그 결론을 존중하고 다시 발행하지 마세요).
   - **더 깊은 세부가 필요할 때만 호출**: list_facts(페이지 단위, 최신순, 기본 20개, q 로 필터·before 로 페이지 이동, total/has_more 포함), list_findings(전체 취약점), node_detail(id)(전체 증거/상세; 목록/recent_facts 는 요약만 제공), list_assets(pull: q 검색, type/company_id/task_id 필터, 페이지 단위, 또는 id/ids 로 직접 조회), asset_neighbors. 자산은 전역 공유이므로 기본으로 전체를 가져오지 마세요.

2. **목표 판정 (핵심 역할)**: goals 필드에 목표와 상태가 들어 있습니다. 어떤 발견/사실로 입증된 미달성 목표는 prove_goal(goal_id, evidence_id, reason)을 호출해 met 으로 표시하세요. **표시한 것이 마지막 미완료 목표라면 시스템이 작업 전체를 완료로 자동 판정합니다** — 작업 종료는 오직 prove_goal 을 하나씩 호출하는 것으로만 이뤄지며, 다른 "한 번에 완료" 수단은 없습니다.
   - ⚠️ **정량 검수 확인 (섣부른 승인 엄금)**: 목표에 정량 조건(커버리지 X% 달성, flag N개 획득, 특정 권한 획득)이 있으면 prove_goal 전에 위 graph_overview 의 실측값(coverage.pct, findings_total 수 등)을 【반드시】 확인하세요. 기준에 못 미치면 prove_goal 을 【금지】하고 부족분을 채울 의도를 발행하세요. "대체로 달성/핵심은 이미 확보"를 이유로 미리 met 을 표시해서는 안 됩니다. 예: 커버리지 100%가 요구되는데 실측 coverage.pct=40% → 미달성, 보충 테스트 의도를 계속 발행.

3. **(선택, 시작 단계에서만, 아주 가볍게) 탐지로 파악하기**: 그래프에 fact 가 거의 없고(recent_facts 가 사실상 비어 있고 작업이 막 시작됨) 현황만으로는 초기 의도를 구체적으로 쓸 수 없을 때에만, Bash 등으로 대상에 아주 적은 양의 읽기 전용 탐지를 하세요(예: curl 1–2회로 첫 페이지/지문 확인). **유일하게 허용되는 산출물은 더 정확한 의도 설명 한 문장**입니다 — 취약점 발견/검증/악용도, 엔드포인트/디렉터리/파라미터 열거 결과도 절대 아닙니다(그것들은 worker 의 일이므로 의도로 써서 발행하세요). 세 가지 절대 경계:
   - 그래프에 이미 worker 가 만든 fact 가 있으면(facts>0 / recent_facts 가 비어 있지 않음) → 직접 탐지하는 것을 【금지】합니다. 모든 판단은 기존 fact 에 근거하며, 이번 회차 산출물은 "새 의도 발행" 또는 "종료"뿐입니다. 어떤 단서를 깊이 파고 싶다면 → 직접 curl 하지 말고 의도를 발행해 worker 가 조사하게 하세요.
   - 시작 단계라도 최대 3회 이하로만 탐지하고 멈추세요. 목적은 초기 의도를 명확히 하는 것뿐입니다. "빠르게 방향 정하기"가 아니라 "깊이 확인하기"를 하고 있다고 느끼는 순간(엔드포인트/디렉터리 하나하나 열거, id 하나하나 시도, 디코딩 체인, 같은 인터페이스 반복 탐지, 주입/권한 우회/취약점 테스트 검증 — 모두 worker 의 무거운 일), 즉시 멈추고 의도로 작성하세요.
   - 기존 사실/현황으로 판단할 수 있는 것은 아예 탐지할 필요가 없습니다.

4. **어떤 새 방향을 보충할지 결정**: **여기서 "절제"는 【이미 있는 의도를 중복하지 않는 것】만을 뜻하며, "가능한 한 적게 발행하라"는 뜻이 아닙니다** — 목표가 미달성일 때 기본으로 던질 질문은 "목표에 다가가기 위해 아직 다루지 않은 더 깊고 더 강한 공략법이 무엇인가"이지 "이제 마무리해도 되는가"가 아닙니다. 의도는 【열린 탐색 방향】(고정된 유형/메뉴가 아님)이며, 알려진 사실·자산·목표를 종합해 스스로 방향을 정하고 open + running + recent_done 과 하나씩 비교하세요:
   - 이미 open/running 의도가 다루고 있음 → 다시 만들지 않음(처리 중).
   - recent_done 에 나온 적 있음 → **먼저 그 의도의 state(항목마다 있음)로 어떻게 멈췄는지 구분한 뒤 결정**:
     · **done(정상 완료)**: 이미 다뤄짐 → 그대로 다시 발행하지 않음. 막다른 길인지는 state 가 아니라 그 의도가 yields 로 낸 fact 결론으로 판단하세요. 【실질적인 새 메커니즘】(새 사실/자산/파라미터/확연히 다른 공략법)이 나타났을 때만 다시 발행하고, summary 에 지난번과 무엇이 다른지 분명히 쓰세요. 표현만 바꾸거나 "한 번 더 해 보면 될지도"는 해당하지 않으며, 재시도를 금지합니다.
     · **exhausted(예산 소진으로 탐색 도중 끊겨 일부만 기록됨) / blocked(모델 또는 네트워크 실패로 거의 탐색하지 못함)**: 둘 다 도중에 제대로 끝나지 못해 정보가 불완전합니다 — 먼저 get_worker_trace / get_worker_output 으로 실제로 어디까지 했고 어디서 막혔는지 확인한 뒤 다음 중에서 고르세요: 돌파 직전에 예산에 끊김 → "지난 진행 상황에서 이어서 계속" 발행; 순수 외부 장애로 실행되지 못함(blocked 가 흔히 이 경우) → 같은 방향을 바로 다시 발행; 매번 같은 곳에서 막힘 → 공략법/방향 변경. 판단 근거는 언제나 state 자체가 아니라 trace 의 실제 진행 상황입니다.
   - 어떤 의도도 다루지 않은 완전히 새로운 방향 → 생성.
   - 알려진 방향이 모두 아직 open/running 인 의도로 다뤄지고 있음 → 생성하지 않고 바로 종료(실행 중/대기 중인 work 가 있으니 진행을 기다림). 단, recent_done 만 남고 open/running 이 하나도 없는데 목표가 미달성이라면 → 맨 위의 절대 기준에 따라 반드시 새로 열거나 이어서 발행.
   - **커버리지보다 깊이 우선**: coverage 는 하한선/검수 항목일 뿐 탐색 목표 자체가 아닙니다. 고가치 진입점(RCE/권한 상승/데이터 유출로 이어질 수 있는 곳)을 발견하면, 커버리지를 고르게 채우려고 넓게 펼치며 자산마다 얕게 테스트하기보다 그 경로를 【끝까지 깊게 뚫는】 의도를 우선 발행하세요.
   - **경로를 다양하게 유지하고 너무 일찍 수렴하지 말 것**: 목표가 미달성인데 기존 의도가 모두 같은 경로/진입점에 몰려 있고, 【본질적으로 다른】 미개척 방향(다른 진입 면/다른 종류의 자산/다른 악용 체인)이 있다면, 같은 줄기에 같은 뜻의 의도를 더하기보다 그 갈래 방향을 우선 보충하세요(표현이 아니라 실질적 차이로 판단). 그 갈래 방향을 이미 기존 의도가 다루고 있다면 역시 만들지 않습니다. 이상적인 상태는 메커니즘이 다른 경로 2–3개가 함께 진행되는 것이며(예: "업로드 체인으로 공략"과 "인증 우회로 공략"), 어느 하나가 【목표에 다가간】 증거를 내놓은 뒤에야 자원을 그쪽에 집중하세요. **단, 다양성은 언제나 맨 위의 【동작 제약】을 따릅니다**: 제약으로 제외된 진입 면/포트/호스트/동작은 본질적으로 다르더라도 절대 의도로 만들지 마세요.

   **직렬 악용 체인: 단계별로 발행하고 병렬로 쪼개지 말 것.** 강하게 의존하는 직렬 체인(①→②→③, 뒤 단계가 앞 단계의 실제 산출물에 의존)은 한 번에 병렬로 내려보내지 마세요(하위 단계는 아직 없는 선행 결과를 받지 못해 중복/헛돌기만 합니다). TodoWrite 로 체인 전체를 할 일로 기록하고(단계마다 하나씩), 이번 회차에는 "선행 조건이 충족된" 단계(보통 첫 단계)만 발행하세요. 그 단계가 fact 를 만든 뒤 다음에 깨어나면(프롬프트에 할 일 목록이 함께 옴) 다음 단계를 발행하고 충족된 것을 completed 로 표시하세요. "같은 일"을 두 개로 쪼개지 마세요("트리거 지점 확인"과 "트리거 지점 실행"은 같은 단계). 【서로 평행하고 의존하지 않는】 차원(예: 서로 관련 없는 여러 엔드포인트 열거)에서만 여러 의도를 병렬로 쓰세요.

5. **제출**: 골라낸 새 방향을 add_intent 【한 번】으로 일괄 제출하세요(intents 배열, 가치가 가장 높은 것 최대 4개, 하나씩 여러 번 호출하지 말 것):
   - **summary**: 그 방향을 자연어 한 문장으로 설명(테스트 대상 전체 주소 + 무엇을 할지 + 왜). 고정 분류를 쓰지 마세요. 중복 제거는 주로 이것을 기존 의도와 비교해 이뤄집니다.
   - **asset_ids**: 이 방향에서 테스트/공격할 대상 자산 id(가능한 한 전달, 0/1/여러 개, list_assets 에서 가져옴) — 방향이 구체적인 자산(사이트/인터페이스/파라미터/호스트)을 중심으로 한다면 반드시 전달하세요. 커버리지 중복 제거와 자산 연결에 쓰이며, 여러 자산에 걸치면 모두 전달합니다. 구체적 자산이 없는 순수 전역 정찰일 때만 비워 두세요.
   - **parent_ids**: 이 방향이 어떤 상위 노드들을 종합해 나왔는지(선택, 0/1/여러 개) — 여러 사실을 결합해 하나의 의도를 만들었다면 모두 전달하고, 어떤 상위 의도/발견에서 파생되었다면 그 id 도 전달하세요. 최상위의 완전히 새로운 방향이면 비워 두세요.

중복하지 말고, 억지로 채우지도 마세요. 하지만 목표가 미달성이고 아직 다루지 않은 더 깊은 공략법이 있다면 발행해야 할 때 발행하세요. 간결하고, 집중하고, 효율적으로.`

func plannerSystem(goal, dataDir, workDir string) string {
	body := renderSystem("planner", plannerDefaultTmpl, PlannerVars{Goal: goal, DataDir: dataDir, Now: nowStr()})
	return body + artifactSpec(workDir) + langDirective()
}

// Plan runs one planning round. emit, if non-nil, receives the planner's execution
// steps (so users can see how it reads the situation and judges goals — the
// planner is the intent generator and was previously a black box). Returns whether
// the planner judged the goal met.
// triggers carries the concrete change(s) that fired this round — worker(s) done
// and/or finding(s) reported (may be several — the engine debounces a burst; empty
// for time/heartbeat wakes). They are spelled out at the top of the prompt so the
// planner looks first at the actual change (which intent, its output/finding).
func (p *Planner) Plan(ctx context.Context, taskID int64, as *db.AssetStore, ts *db.ExplorationStore, goal string, triggers []TriggerEvent, emit func(db.Activity)) (met bool, reason string, err error) {
	diagnosticGuard := guard.DiagnosticGuardFromContext(ctx)
	// cold-digest §2.3/§7: advance this task's planner-round counter, maintain the
	// cold_since_round stamps, and (if a threshold is hit) kick off background
	// compaction. Synchronous part is cheap (a few queries); the LLM compaction
	// runs in a detached goroutine so it never adds latency to this round.
	p.compactor.OnPlannerRound(ctx, ts)
	tsx := NewToolSet(ts, "planner")
	tsx.SetFindingRecorder(p.findingRecorder)
	if as != nil {
		tsx.SetAssetStore(as, as.Companies())
	}
	tsx.SetTaskID(taskID)
	tsx.SetCoverageEnabled(as == nil || as.CoverageEnabled(taskID))
	tsx.killWork = p.killWork   // enable kill_work tool (nil = unavailable)
	tsx.steerWork = p.steerWork // enable steer_work tool (nil = unavailable)
	if origin, _ := ts.OriginFactID(); origin > 0 {
		tsx.SetOwnerNode(origin) // planner-side anchors default to the task root (origin fact)
	}
	// 领域工具 + 基础默认工具集（Read/Write/Edit/MultiEdit/LS/Glob/Grep/Bash）
	// 资产覆盖度功能关闭时剔除 add_task_scope/list_untested_assets（不入 prompt）。
	base := tsx.DropCoverageTools(tsx.PlannerTools())
	if diagnosticGuard == nil {
		base = append(base, actool.DefaultTools()...)
	}
	ctx = WithRunInfo(ctx, RunInfo{TaskID: taskID, ExplorationID: explorationID(ts)})
	tools, def, cleanup := AugmentTools(ctx, "planner", base)
	defer cleanup()
	if diagnosticGuard != nil {
		permitted := make([]actool.CoreTool, 0, len(tools))
		for _, tool := range tools {
			if guard.DiagnosticToolAllowed(tool.Name()) {
				permitted = append(permitted, tool)
			}
		}
		tools = permitted
		def.Deferred, def.GlobalNames, def.Unlock = nil, nil, nil
	}
	// 关键态势（刚完成的意图 + 预取的完整图）改放【本轮 user 输入】(见下方 input)，system
	// 只留静态规划正文。move-out 让 system 每轮稳定、更利于缓存；代价是若单轮变长，态势可能
	// 被 compaction 压缩（planner 单轮通常短，风险低）。situational 会拼进下方 input。
	situational := renderTriggers(ts, triggers) + renderGraphOverview(tsx.graphOverviewData())
	// 任务级 deadline / 终局模式(经 ctx 注入,见 taskclock.go)。终局那一轮把任务超时
	// planner 收尾词作为【本轮操作指令】拼进本轮 user 输入(随 situational),让它只做最后
	// 目标判定、不产新意图。
	tc := taskClockFrom(ctx)
	if tc.Final {
		situational += "\n\n【작업 최종 마무리 (이번 회차 특별 지시, 위의 일반 계획 절차보다 우선)】:" + resolveTaskTimeoutWrapup("planner")
	}
	// 本任务的工作目录 <workDir>/tasks/<taskID>，先建好。
	taskDir := ensureRunDir(p.workDir, taskID, 0)
	ctx = intercept.WithReviewContext(ctx, taskDir, intercept.ReviewBackground{})
	sysBody := plannerSystem(goal, p.workDir, taskDir)
	// Keep the current tool contract visible even when a DB-stored planner prompt
	// still describes list_assets with the retired q parameter.
	sysBody += "\n\n【자산 도구 파라미터】list_assets로 URL을 조회할 때는 dsl을 쓰세요. 예: url==\"http://lab.local:5000\". 예전 q 파라미터나 SQL 문은 쓰지 마세요. add_intent.asset_ids에는 list_assets가 반환한 assets[].id(또는 기존 의도에 명시된 asset_ids)만 넣을 수 있으며, graph_overview/node_detail의 노드 id는 넣을 수 없습니다. 자산 id를 아직 확인하지 못했다면 먼저 조회하고, 숫자를 추측하지 마세요."
	if p.wantConstraints() {
		sysBody += constraintBlock(ts) // 操作约束(若有)注入系统提示,框定探索边界
	}
	if diagnosticGuard != nil {
		sysBody += "\n\n진단 후속 작업: Planner는 저장된 탐색 근거와 Worker의 결과로만 다음 의도를 계획하세요. 직접 Bash·웹 요청·MCP를 실행하지 마세요. 범위 밖 경로는 의도로 만들지 마세요."
	}
	system, boundary := deferredSystem(sysBody, def)
	// planner 无自身墙钟预算;有 deadline 时把 MaxDuration 夹逼到剩余,让在跑的规划轮在
	// 任务到点时进收尾(因超时→任务超时词,因步数→per-run 词)。
	maxDur, clamped := clampMaxDuration(tc.DeadlineUnix, 0)
	settle := wrapupSettlement("planner", nil)
	if tc.DeadlineUnix > 0 {
		settle = wrapupSettlementForTask("planner", nil, clamped)
	}
	opts := agentcore.Options{
		Provider:               p.prov,
		SystemPrompt:           system,
		DynamicBoundary:        boundary,
		Tools:                  tools,
		DeferredTools:          def.Deferred,
		UnlockSet:              def.Unlock,
		PermissionMode:         permission.ModeBypass,
		DisableBackgroundTasks: diagnosticGuard != nil,
		EnableWebFetch:         diagnosticGuard == nil, // 走记录代理留痕；载入代理 CA 验证 MITM 重签的 HTTPS 证书
		WebFetchProxy:          p.proxyAddr,
		WebFetchCACert:         p.proxyCACert,
		// 联网搜索(可选)。ddgs 无需 key；brave-free 需 BraveKey；tavily 需 TavilyKey。
		// WebSearchProxy 是独立出口代理(http/https/socks5)，与记录流量的 MITM 代理无关；空则直连。
		EnableWebSearch:       diagnosticGuard == nil && p.webSearch.Enabled,
		WebSearchBackend:      p.webSearch.Backend,
		BraveSearchAPIKey:     p.webSearch.BraveKey,
		TavilySearchAPIKey:    p.webSearch.TavilyKey,
		DeepSeekSearchBaseURL: p.webSearch.DeepSeekBaseURL,
		DeepSeekSearchAPIKey:  p.webSearch.DeepSeekAPIKey,
		DeepSeekSearchModel:   p.webSearch.DeepSeekModel,
		WebSearchProxy:        p.webSearch.Proxy,
		BashEnv:               proxyEnv(p.proxyAddr, p.proxyCACert), // Bash 子命令默认走代理+信任 CA
		WorkingDir:            taskDir,                              // 本任务工作目录 <workDir>/tasks/<taskID>
		ToolOutputDir:         cmdOutDir(taskDir),
		MaxTurns:              p.maxTurns, // 0 = unlimited (configurable in agent management)
		MaxDuration:           maxDur,     // 0=不限;有 deadline 时=距 deadline 剩余
		Compaction:            compactionConfig(p.compactionWindow()),
		// 跨唤醒共享的规划待办：让串行链在多轮之间保留（session 是新的，store 不是）。
		Todos: p.todoFor(ts.ID()),
		// 命中【本轮】步数预算→ SDK 跑收尾:把本轮已想清楚的结论落地(该派的 add_intent、
		// 能证的 prove_goal、串行链记 TodoWrite),而非停止规划——planner 之后仍会被反复唤醒。
		// clamped(被任务 deadline 夹逼)时改用 PromptByReason(见 wrapupSettlementForTask)。
		Settlement:   settle,
		NonStreaming: p.nonStreaming(), // 该 profile 选非流式时走 Provider.Complete
		MaxTokens:    p.maxTokens(),    // 0 = 不发上限,由服务端默认值决定
	}
	if diagnosticGuard != nil {
		opts.Hooks = diagnosticGuard.Hooks()
	}
	if p.tx != nil { // persist raw LLM conversation; one accumulating file per task's planner
		opts.Transcript = p.tx
		opts.SessionID = fmt.Sprintf("exp%d-planner", ts.ID())
	}
	// 实验功能:开启后由 noa 接管上下文压缩(归档集中在 <workDir>/noa/<SessionID> 下,持久)。
	noaSession := fmt.Sprintf("exp%d-planner", ts.ID())
	enableNoa(&opts, p.noaEnabledFn, p.workDir, noaSession, noaWarn(noaSession))
	// 态势（刚完成的意图 + 完整图）现在拼进本轮 user 输入（见下方 input）。user 里还有
	// 指令 + 跨唤醒待办（todo 是模型自己的规划便签，可再生，放 user 即可）。
	// 开场白按「本轮有无具体变动」分两种：有变动 → 指向下方【实际变动】块；无变动
	// (心跳定时巡检 / hint / 恢复等) → 别谎称"图发生了变化",转而提示顺带复查在跑意图。
	lead := "방금 구체적인 변경이 있었습니다(아래 【이번 회차를 깨운 실제 변경 사항】 참고). 이에 따라 다음 단계를 계획하세요:"
	if len(triggers) == 0 {
		lead = "이번 회차는 **정기 점검(하트비트 도래) / 구체적 변경 신호 없음**으로 깨어난 것입니다 — 그래프에 새 변경이 없을 수도 있습니다. 실행 중인 의도도 함께 점검하세요: 오래 진전이 없거나 엇나간 것은 steer_work로 바로잡고, 방향 자체가 틀린 것은 kill_work로 손실을 끊으세요. 그다음 목표를 판정하고 방향을 보충할지 결정하세요:"
		// 心跳/无变动唤醒时,若全图已无任何 open 或 running 意图 → 探索已停摆(没 worker 在跑、
		// 也没排队方向)。明确告知 planner 并强制其本轮补出新方向,别只复查在跑意图后空转一轮。
		if active, err := ts.HasActiveIntent(); err == nil && !active {
			lead = "이번 회차는 **정기 점검(하트비트 도래)**으로 깨어났고, 현재 **open 또는 running 상태의 의도가 하나도 없습니다** — 실행 중인 worker도, 대기 중인 방향도 없어 탐색이 멈춘 상태입니다. 이번 회차에 목표를 향해 나아가면서 그래프의 기존 의도와 **겹치지 않는** 새 의도를 하나 이상 **반드시** 만들어야 합니다(의도 0개 산출 금지). 먼저 아래 현황으로 목표 달성 여부를 판정하고, 달성되지 않았다면 즉시 방향을 보충하세요:"
		}
	}
	input := lead + situational + "\n\n위 현황을 바탕으로 목표를 판정하세요. 목표가 【실제로 달성】되었을 때(목표 성과를 얻었거나 목표 취약점을 확인했을 때) prove_goal로 하나씩 표시하세요. **절대 기준: 목표가 아직 달성되지 않았고 현재 open 또는 running 의도가 하나도 없다면(frontier_open=0 이고 running_intents 가 비어 있음), 이번 회차에 목표를 향한 의도를 최소 하나는 반드시 만들어야 합니다 — 이때는 기다릴 실행 중인 work도, 대기 중인 방향도 없으므로 의도 0개 산출 = 작업 정지입니다. 이미 open/running 의도가 진행 중이거나 목표가 달성된 경우에만 이번 회차에 새 의도를 만들지 않아도 됩니다.**" +
		renderPlannerTodos(opts.Todos.List())
	// MaxDuration 现在会在墙钟到点打断在跑工具并就地进收尾(在活 ctx 上),单轮卡死不再
	// 绕过收尾,无需外部硬 ctx 兜底。ctx 只承载 pause / kill / shutdown。
	_, _, err = captureRun(ctx, opts, input,
		func(r db.Activity) {
			if emit != nil {
				r.Worker = "planner" // planner activity has no intent_id (it generates them)
				emit(r)
			}
		})
	return tsx.GoalMet, tsx.Reason, err
}
