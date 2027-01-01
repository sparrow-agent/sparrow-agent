package cli

import (
	"regexp"
	"strings"
)

// Only standalone requests with a fixed local operation are eligible. Never
// turn model responses, partial matches, quoted examples or arbitrary flags into commands.
type reviewRequest struct {
	command string
	args    []string
	hint    string
}

const reviewRef = "([A-Za-z0-9_][A-Za-z0-9_./-]{0,159})"

var compareRequest = regexp.MustCompile(`^(?:比较|对比)(?:一下)?\s*(?:分支\s*)?` + reviewRef + `\s*(?:和|与|、|对比)\s*` + reviewRef + `\s*(?:这两个分支|两个分支|分支)?(?:[，, ]*用\s*([A-Za-z0-9_][A-Za-z0-9_./-]*\.json)\s*验收)?(?:[，, ]*((?:选出|挑出|选择)(?:更好|最好|更合适)的(?:实现|版本|改法|分支)))?$`)

func naturalReview(line string) reviewRequest {
	s := strings.TrimSpace(line)
	if len(s) > 1024 || strings.ContainsAny(s, "\n\r") {
		return reviewRequest{}
	}
	s = strings.TrimSpace(strings.TrimSuffix(s, "。"))
	for _, prefix := range []string{"请帮我", "帮我", "请"} {
		if rest, ok := strings.CutPrefix(s, prefix); ok {
			s = strings.TrimSpace(rest)
			break
		}
	}
	switch s {
	case "验收刚才的改动", "验证刚才的修改", "验收这次改动", "跑一下验收":
		return reviewRequest{command: "/verify"}
	case "深度验收刚才的改动", "仔细检查刚才的改动":
		return reviewRequest{command: "/verify", args: []string{"--deep"}}
	case "比较修改前后的测试结果", "对比修改前后的测试结果", "对比修复前后的测试结果":
		return reviewRequest{command: "/verify", args: []string{"--diff"}}
	case "查看上次验收结果", "查看上次验收报告", "查看最近一次验收报告":
		return reviewRequest{command: "/verify", args: []string{"--last"}}
	case "查看自动验收配置", "查看验收状态":
		return reviewRequest{command: "/verify", args: []string{"--status"}}
	case "比较这两个分支，挑出更好的实现", "比较这两个分支", "对比这两个分支":
		return reviewRequest{command: "/behavior", hint: "请写明两个分支名，例如“比较 fix 和 free 这两个分支”。"}
	}
	m := compareRequest.FindStringSubmatch(s)
	if m == nil {
		return reviewRequest{}
	}
	left, right, contract, choose := m[1], m[2], m[3], m[4]
	if choose == "" && contract == "" && !strings.Contains(s, "分支") {
		return reviewRequest{}
	}
	if choose != "" {
		return reviewRequest{command: "/behavior", hint: "当前只支持 /behavior diff BASE TARGET 对比两个提交；多候选比较未移植。"}
	}
	req := reviewRequest{command: "/behavior", args: []string{"diff", left, right}}
	if contract != "" {
		req.args = append(req.args, "--contract", contract)
	}
	return req
}
