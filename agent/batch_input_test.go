package agent

import (
	"encoding/json"
	"strings"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

func TestDecodeBatchInput(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		wantBatch bool
		wantTexts []string
		wantErr   bool
	}{
		{"array", `{"goals":[{"text":"a","vulnclass":"SQLi"},{"text":"b"}]}`, true, []string{"a", "b"}, false},
		{"array as string", `{"goals":"[{\"text\":\"a\"},{\"text\":\"b\"}]"}`, true, []string{"a", "b"}, false},
		// 실제로 관측된 잘린 입력: 배열이 문자열로, 그것도 중간에서 끊겨 들어온 경우.
		{"truncated string", `{"goals":"[{\"text\":\"www.ncits.co.kr 웹 애플리케이션에서 OWASP Top 10 기준 취약점을 식별하고 증거와 함께 보고\"},{\"text\":\"www.ncits.co.kr 에 대"}`, false, nil, true},
		{"single", `{"text":"a","vulnclass":"IDOR"}`, false, []string{"a"}, false},
		{"empty array falls back to single", `{"goals":[],"text":"a"}`, false, []string{"a"}, false},
		{"null falls back to single", `{"goals":null,"text":"a"}`, false, []string{"a"}, false},
		{"array of strings", `{"goals":["a","b"]}`, false, nil, true},
		{"not json", `{"goals":[{"text":"a"`, false, nil, true},
	}
	for _, c := range cases {
		items, batch, err := decodeBatchInput[goalItem](json.RawMessage(c.in), "goals")
		if (err != nil) != c.wantErr {
			t.Errorf("%s: err=%v wantErr=%v", c.name, err, c.wantErr)
			continue
		}
		if c.wantErr {
			continue
		}
		if batch != c.wantBatch || len(items) != len(c.wantTexts) {
			t.Errorf("%s: batch=%v items=%+v", c.name, batch, items)
			continue
		}
		for i, want := range c.wantTexts {
			if items[i].Text != want {
				t.Errorf("%s: items[%d].Text=%q want %q", c.name, i, items[i].Text, want)
			}
		}
	}
}

// set_goals / set_constraints parse their own input; the DB-override decorator must
// keep that opt-out, or the harness rejects a stringified array before the handler
// can accept it or explain the fix.
func TestBatchToolsAcceptRawInputThroughDecorator(t *testing.T) {
	ts := NewToolSet(nil, "")
	for field, core := range map[string]actool.CoreTool{"goals": ts.setGoals(), "constraints": ts.setConstraints()} {
		if !acceptsRawInput(DecorateTool(core, "", nil)) {
			t.Errorf("%s: decorated tool lost AcceptsRawInput", core.Name())
		}
		props := core.InputSchema()["properties"].(map[string]any)
		items := props[field].(map[string]any)["items"].(map[string]any)
		itemProps, _ := items["properties"].(map[string]any)
		if _, ok := itemProps["text"]; !ok {
			t.Errorf("%s: items schema has no text property: %v", core.Name(), items)
		}
		if req, _ := items["required"].([]string); len(req) != 1 || req[0] != "text" {
			t.Errorf("%s: items.required=%v want [text]", core.Name(), items["required"])
		}
	}
	if acceptsRawInput(DecorateTool(ts.addHint(), "", nil)) {
		t.Error("add_hint should still be schema-checked by the harness")
	}
}

// refreshBatchToolItemSchemas (server) pushes these seeds into existing DB rows.
func TestBatchToolSeedsCarryItemSchema(t *testing.T) {
	found := map[string]bool{}
	for _, s := range BuiltinToolSeeds() {
		if s.Key != "set_goals" && s.Key != "set_constraints" {
			continue
		}
		raw, _ := json.Marshal(s.Schema)
		if !json.Valid(raw) || !containsAll(string(raw), `"required":["text"]`, `"items":{`) {
			t.Errorf("%s seed schema lacks item definition: %s", s.Key, raw)
		}
		found[s.Key] = true
	}
	if !found["set_goals"] || !found["set_constraints"] {
		t.Fatalf("seeds missing: %v", found)
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}
