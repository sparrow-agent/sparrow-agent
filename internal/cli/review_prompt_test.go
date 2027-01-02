package cli

import (
	"strings"
	"testing"
)

func TestNaturalReview(t *testing.T) {
	for text, want := range map[string]string{
		"帮我验收刚才的改动":                             "/verify",
		"查看上次验收报告":                              "/verify --last",
		"请对比修改前后的测试结果。":                         "/verify --diff",
		"查看自动验收配置":                              "/verify --status",
		"比较 main 和 feature/shop 这两个分支":          "/behavior diff main feature/shop",
		"帮我比较 fix 和 free 这两个分支，用 cases.json 验收": "/behavior diff fix free --contract cases.json",
	} {
		r := naturalReview(text)
		if got := strings.Join(append([]string{r.command}, r.args...), " "); got != want {
			t.Errorf("%s: %s", text, got)
		}
	}
	for _, text := range []string{"帮我比较 Go 和 Python", "比较 fix 和 free 这两个分支好吗？", "怎么验收刚才的改动", "别验收刚才的改动", "解释一下‘查看上次验收报告’", "比较 --approve 和 fix，挑出更好的实现", "比较 a 和 b，挑出更好的实现 --out file", "验收刚才的改动\n再改代码", "/autopilot", "/verifyfoo"} {
		if ReviewCommand(text) != "" {
			t.Errorf("unexpected local action: %s", text)
		}
	}
	if naturalReview("帮我比较这两个分支").hint == "" {
		t.Fatal("missing refs")
	}
	for _, text := range []string{"预览本次验收计划", "查看验收历史", "分析哪些改动修复了问题", "验收并精简本次修复"} {
		r := naturalReview(text)
		if r.command == "" || r.hint == "" || len(r.args) != 0 {
			t.Fatalf("%s must report an unported command without running anything: %+v", text, r)
		}
	}
	if r := naturalReview("帮我比较 fix 和 free，挑出更好的实现"); r.command != "/behavior" || r.hint == "" {
		t.Fatalf("compete is not ported and must not run: %+v", r)
	}
}

func TestNaturalReviewUnportedPrompts(t *testing.T) {
	for line, command := range map[string]string{
		"把 base 到 fix 的改动精简成 small.patch，用 cases.json 验收": "/cause",
		"请把这次修复精简成 patches/fix.patch。":                    "/cause",
		"回放最近 30 组历史改动":                                   "/bench",
		"帮我重放最近的100次历史提交":                                 "/bench",
		"回放1组历史改动":                                        "/bench",
		"从检查点 price 继续修复负数价格，文件是 price.go":                "/auto",
		"验收任务 修复负数价格，文件是 price.go，保存检查点 price":            "/auto",
		"从检查点 a-2 恢复 fix price, 文件为 src/price.go":         "/auto",
		"从检查点继续验收":                                        "/auto",
		"恢复上次验收":                                          "/auto",
		"验收助手，回放最近 7 组历史改动":                               "/bench",
		"验收助手，把最近的 12 组历史改动再跑一遍":                          "/bench",
	} {
		r := naturalReview(line)
		if r.command != command || r.hint == "" || len(r.args) != 0 {
			t.Errorf("%s: %+v", line, r)
		}
	}
	for _, line := range []string{"回放最近 0 组历史改动", "回放最近 101 组历史改动"} {
		r := naturalReview(line)
		if r.command != "/bench" || r.hint == "" || len(r.args) != 0 {
			t.Errorf("expected a range notice: %s: %+v", line, r)
		}
	}
	// A request that a ported command cannot serve stays a plain model turn.
	for _, line := range []string{
		"如何回放最近 30 组历史改动", "不要回放最近 3 组历史改动", "回放最近 3 组历史改动？",
		"回放最近 3 组历史改动 --approve", "把这次修复精简成 /tmp/a.patch",
		"把这次修复精简成 a/../a.patch", "把这次修复精简成 a.patch，用 ../x.json 验收",
		"从检查点 price 继续--approve，文件是 price.go", "从检查点 price 继续修复，文件是 src/../price.go",
		"验收任务 修复，文件是 price.go，保存检查点 --clear", "从检查点 price 继续修复，文件是 price.go\n再修改",
	} {
		if ReviewCommand(line) != "" {
			t.Errorf("unexpected local action: %s", line)
		}
	}
	// The "验收助手，" opt-in never asks the model and refuses negations,
	// questions, extra flags and multi-action requests.
	for _, line := range []string{"验收助手，别重跑历史 12 组", "验收助手，重跑历史 12 组好吗", "验收助手，重跑历史 12 组并继续检查点 price", "验收助手，重跑历史 12 组 --approve", "验收助手，重跑历史 12 组;ls"} {
		r := naturalReview(line)
		if r.command != "验收助手" || r.hint == "" || len(r.args) != 0 {
			t.Errorf("unexpected assisted request: %s: %+v", line, r)
		}
	}
	// Unprefixed chat that would upstream reach the model stays a plain turn.
	for _, line := range []string{"把最近的 12 组历史改动再跑一遍", "用 cases.json 把 base 到 fix 的修改瘦身，存成 tiny.patch"} {
		if r := naturalReview(line); r.command != "" {
			t.Errorf("unprefixed chat intercepted: %s: %+v", line, r)
		}
	}
}
