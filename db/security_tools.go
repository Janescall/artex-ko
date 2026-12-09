package db

import "fmt"

// securityCLITools are the command-line scanners baked into the local image
// (Dockerfile.local, lab/offensive/install_security_tools.py). They are seeded as
// user-editable kind="shell" tool rows: not callable on their own, but listed on the
// tools page and appended to the Bash tool description of every bound agent, so the
// model knows they are installed and how to run them conservatively.
var securityCLITools = []struct {
	key  string
	desc string
}{
	{"nuclei", "템플릿 기반 취약점 스캐너(CVE·설정 오류·노출 파일). 예: nuclei -u https://대상 -severity medium,high,critical -rl 50 -c 10 -silent -jsonl. -tags dos 금지. 첫 실행 때 템플릿을 내려받습니다."},
	{"httpx", "HTTP 프로브: 살아 있는 호스트, 상태 코드, 제목, 기술 스택 확인. 예: httpx -l hosts.txt -sc -title -td -silent -rl 50"},
	{"katana", "웹 크롤러: URL·파라미터·JS 엔드포인트 수집. 예: katana -u https://대상 -d 3 -jc -rl 30 -silent. 범위 밖 도메인은 -fs fqdn 으로 제외"},
	{"subfinder", "공개 출처 기반 하위 도메인 수집(대상에 직접 요청하지 않음). 예: subfinder -d example.com -silent"},
	{"dnsx", "DNS 조회·검증: 하위 도메인 해석, A/CNAME 확인. 예: dnsx -l subs.txt -a -cname -resp -silent"},
	{"ffuf", "경로·파라미터 퍼저. 단어 목록은 /usr/share/wordlists(common.txt, raft-small-words.txt, burp-parameter-names.txt, api-endpoints.txt, subdomains-top1million-5000.txt). 예: ffuf -u https://대상/FUZZ -w /usr/share/wordlists/common.txt -rate 30 -mc all -fc 404 -s"},
	{"sqlmap", "SQL 인젝션 확인. 예: sqlmap -u 'https://대상/item?id=1' --batch --level 1 --risk 1 --banner. --risk 3, --dump 는 승인 필요, --os-shell 등 시스템 장악 옵션은 금지"},
	{"testssl", "TLS 설정 점검(프로토콜 버전, 암호화 방식, 인증서, 알려진 TLS 취약점). 예: testssl --quiet --color 0 --jsonfile /tmp/tls.json 대상:443"},
}

// securityCLIToolAgents are the agents that run commands themselves.
var securityCLIToolAgents = `["auto","pentest","worker"]`

// seedSecurityCLITools inserts the shell-hint rows once (flag-gated) so a user's
// later edit, unbinding or deletion is never undone on restart.
func (d *DB) seedSecurityCLITools() error {
	if v, _, _ := d.GetSetting("security_cli_tools_v1"); v == "done" {
		return nil
	}
	for _, t := range securityCLITools {
		if _, err := d.Exec(`
INSERT INTO tools(key, system, description, schema, agents, enabled, kind, exec, deferred)
VALUES ($1, false, $2, '{}', $3, true, 'shell', '{}', false)
ON CONFLICT (key) DO NOTHING`, t.key, t.desc, securityCLIToolAgents); err != nil {
			return fmt.Errorf("security tool %s: %w", t.key, err)
		}
	}
	return d.SetSetting("security_cli_tools_v1", "done")
}

// interceptRulesV4 guards the intrusive options of the bundled scanners.
// ask rules time out to deny so an unattended run never waits forever.
var interceptRulesV4 = []struct {
	name     string
	pattern  string
	action   string
	message  string
	priority int
}{
	{
		name:     "[내장] sqlmap 시스템 장악 옵션",
		pattern:  `(?i)\bsqlmap\b[^\n]*--(os-shell|os-pwn|os-cmd|os-smbrelay|os-bof|priv-esc|file-write|file-dest|reg-add|reg-del|reg-read|reg-key)\b`,
		action:   "deny",
		message:  "sqlmap 의 운영체제 명령 실행·파일 쓰기·레지스트리 조작 옵션은 금지됩니다. 취약점 존재 확인(--banner, --current-user 등)까지만 수행하세요",
		priority: 90,
	},
	{
		name:     "[내장] sqlmap 데이터 추출·고위험 단계",
		pattern:  `(?i)\bsqlmap\b[^\n]*(--dump\b|--dump-all\b|--sql-shell\b|--sql-query\b|--risk[= ]?3\b)`,
		action:   "ask",
		message:  "sqlmap 데이터 추출(--dump, --sql-query 등)이나 --risk 3 은 대상 데이터를 읽거나 바꿀 수 있어 승인이 필요합니다",
		priority: 85,
	},
	{
		name: "[내장] nuclei 서비스 거부 템플릿",
		// Only selecting dos templates matches; excluding them (-etags dos) does not.
		pattern:  `(?i)\bnuclei\b[^\n]*\s-(tags|itags|include-tags|t|templates|id)[ =]\S*\bdos\b`,
		action:   "deny",
		message:  "nuclei 서비스 거부(dos) 템플릿은 대상 서비스를 멈출 수 있어 금지됩니다",
		priority: 90,
	},
}

func (d *DB) seedDefaultInterceptRulesV4() error {
	if v, _, _ := d.GetSetting("intercept_default_rules_v4"); v == "done" {
		return nil
	}
	for _, r := range interceptRulesV4 {
		if _, err := d.Exec(`
INSERT INTO intercept_rules(name, enabled, priority, match_target, match_type, pattern, action, message, timeout_enabled, timeout_seconds, timeout_action)
SELECT $1, true, $2, 'tool_input', 'regex', $3, $4, $5, true, 300, 'deny'
WHERE NOT EXISTS (SELECT 1 FROM intercept_rules WHERE name = $1)`,
			r.name, r.priority, r.pattern, r.action, r.message); err != nil {
			return fmt.Errorf("rule %q: %w", r.name, err)
		}
	}
	return d.SetSetting("intercept_default_rules_v4", "done")
}
