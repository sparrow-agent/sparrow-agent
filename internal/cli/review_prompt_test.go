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
