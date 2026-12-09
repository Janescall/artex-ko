package db

import (
	"regexp"
	"testing"
)

// 규칙은 tool_input JSON 문자열 전체에 매칭되므로 사례도 JSON 형태로 둔다.
func TestInterceptRulesV4Patterns(t *testing.T) {
	cases := map[string]struct{ hit, miss []string }{
		"[내장] sqlmap 시스템 장악 옵션": {
			hit: []string{
				`{"command":"sqlmap -u 'http://t/a?id=1' --batch --os-shell"}`,
				`{"command":"sqlmap -u http://t/a?id=1 --file-write=/tmp/x --file-dest=/var/www/x"}`,
				`{"command":"sqlmap -r req.txt --os-cmd=id"}`,
			},
			miss: []string{
				`{"command":"sqlmap -u 'http://t/a?id=1' --batch --level 1 --risk 1 --banner"}`,
				`{"command":"sqlmap -u http://t/a?id=1 --current-user"}`,
			},
		},
		"[내장] sqlmap 데이터 추출·고위험 단계": {
			hit: []string{
				`{"command":"sqlmap -u http://t/a?id=1 --dump -T users"}`,
				`{"command":"sqlmap -u http://t/a?id=1 --dump-all"}`,
				`{"command":"sqlmap -u http://t/a?id=1 --risk=3"}`,
				`{"command":"sqlmap -u http://t/a?id=1 --risk 3 --batch"}`,
			},
			miss: []string{
				`{"command":"sqlmap -u http://t/a?id=1 --risk 1 --dbs"}`,
				`{"command":"sqlmap -u http://t/a?id=1 --risk=2"}`,
			},
		},
		"[내장] nuclei 서비스 거부 템플릿": {
			hit: []string{
				`{"command":"nuclei -u https://t -tags dos"}`,
				`{"command":"nuclei -u https://t -tags cve,dos -rl 50"}`,
				`{"command":"nuclei -u https://t -itags dos"}`,
				`{"command":"nuclei -u https://t -t http/dos/"}`,
			},
			miss: []string{
				`{"command":"nuclei -u https://t -severity high,critical -rl 50"}`,
				`{"command":"nuclei -u https://t -etags dos -rl 50"}`,
				`{"command":"nuclei -u https://dosomething.example -tags cve"}`,
			},
		},
	}
	seen := 0
	for _, r := range interceptRulesV4 {
		c, ok := cases[r.name]
		if !ok {
			t.Fatalf("테스트 사례가 없는 규칙: %s", r.name)
		}
		seen++
		re := regexp.MustCompile(r.pattern)
		for _, s := range c.hit {
			if !re.MatchString(s) {
				t.Errorf("%s: 걸려야 하는데 통과: %s", r.name, s)
			}
		}
		for _, s := range c.miss {
			if re.MatchString(s) {
				t.Errorf("%s: 통과해야 하는데 걸림: %s", r.name, s)
			}
		}
	}
	if seen != len(cases) {
		t.Fatalf("규칙 %d개, 사례 %d개", seen, len(cases))
	}
}

func TestSecurityCLIToolKeys(t *testing.T) {
	re := regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	for _, tool := range securityCLITools {
		if !re.MatchString(tool.key) || tool.desc == "" || ContainsHan(tool.desc) {
			t.Errorf("잘못된 도구 시드: %q", tool.key)
		}
	}
}
