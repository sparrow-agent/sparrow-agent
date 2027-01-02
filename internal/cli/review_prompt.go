package cli

import (
	"path/filepath"
	"regexp"
	"strconv"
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

const (
	checkpointPattern = `([A-Za-z0-9_][A-Za-z0-9_-]{0,63})`
	taskPattern       = `([\p{Han}A-Za-z0-9_][\p{Han}A-Za-z0-9_ ]{0,119})`
	filePattern       = `([A-Za-z0-9_][A-Za-z0-9_./-]{0,159}\.[a-zA-Z0-9_]+)`
)

var (
	compareRequest = regexp.MustCompile(`^(?:比较|对比)(?:一下)?\s*(?:分支\s*)?` + reviewRef + `\s*(?:和|与|、|对比)\s*` + reviewRef + `\s*(?:这两个分支|两个分支|分支)?(?:[，, ]*用\s*([A-Za-z0-9_][A-Za-z0-9_./-]*\.json)\s*验收)?(?:[，, ]*((?:选出|挑出|选择)(?:更好|最好|更合适)的(?:实现|版本|改法|分支)))?$`)

	// Upstream pigo v0.5.47 phrasings for /cause minimize, /bench and
	// /auto save|resume. Those commands are not ported here, so the patterns
	// keep upstream's parameter validation and only ever answer with a notice.
	minimizeRequest = regexp.MustCompile(`^(?:把|将)?\s*(?:` + reviewRef + `\s*(?:到|至)\s*` + reviewRef + `\s*的(?:改动|修改)|本次修复|这次修复)精简(?:成|为)\s*([A-Za-z0-9_][A-Za-z0-9_./-]{0,159}\.patch)(?:[，, ]+用\s*([A-Za-z0-9_][A-Za-z0-9_./-]{0,159}\.json)\s*验收)?$`)
	benchRequest    = regexp.MustCompile(`^(?:回放|重放)(?:一下)?(?:最近的?)?\s*([0-9]+)\s*(?:组|次|条)(?:历史改动|历史提交|提交记录|提交)$`)
	resumeRequest   = regexp.MustCompile(`^从检查点\s*` + checkpointPattern + `\s*(?:继续|恢复)\s*` + taskPattern + `[，,]\s*文件(?:是|为)?\s*` + filePattern + `$`)
	saveRequest     = regexp.MustCompile(`^验收任务\s*` + taskPattern + `[，,]\s*文件(?:是|为)?\s*` + filePattern + `[，,]\s*保存检查点\s*` + checkpointPattern + `$`)

	// Gate for the "验收助手，" opt-in. Upstream hands an unmatched request to
	// the model to extract parameters, but every target command is unported
	// here, so the prefix never starts an extra model call.
	intentText     = regexp.MustCompile(`^[\p{Han}A-Za-z0-9_.,， /-]{1,300}$`)
	intentSkip     = regexp.MustCompile(`不|别|取消|禁止|暂缓|怎么|如何|是否|能否|解释|示例|举例|假如|如果|吗|么|只看|演示|停止|忽略|假设|请问|--|\.\.`)
	benchIntent    = regexp.MustCompile(`回放|重放|重跑|跑一遍|再跑|跑一下|测一遍`)
	patchIntent    = regexp.MustCompile(`精简|最小|缩小|瘦身|裁剪|去掉多余`)
	resumeIntent   = regexp.MustCompile(`继续|恢复|接着|接上`)
	minimizeHint   = "/cause 尚未移植；可用 /behavior diff BASE TARGET 比较两个提交的行为，或 sparrow behavior shrink BASE TARGET 收缩首个回归。"
	benchHint      = "/bench 尚未移植；可用 /verify --last 查看本会话最近报告，或 sparrow verify 重新运行检查。"
	checkpointHint = "/auto 检查点保存与恢复尚未移植；可用 /verify 验收本次改动，或 /verify --diff 对比修改前后的检查结果。"
	assistHint     = "没有执行验收：/bench、/cause、/auto 尚未移植。可用 /verify 验收本次改动。"
)

// localPath keeps generated parameters inside the session directory: no
// absolute paths and no "..", matching what behaviorcmd accepts.
func localPath(s string) bool {
	return filepath.IsLocal(s) && filepath.ToSlash(filepath.Clean(s)) == s && !strings.Contains(s, "..")
}

func minimizeReview(base, target, out, contract string) reviewRequest {
	if !localPath(out) || contract != "" && !localPath(contract) || strings.Contains(base, "..") || strings.Contains(target, "..") {
		return reviewRequest{}
	}
	return reviewRequest{command: "/cause", hint: minimizeHint}
}

// benchReview answers every recognized replay request. An out-of-range count
// is intercepted with a range notice rather than falling through to the model,
// so the user learns the accepted range before spending a turn on it.
func benchReview(count string) reviewRequest {
	n, err := strconv.Atoi(count)
	if err != nil || n < 1 || n > 100 {
		return reviewRequest{command: "/bench", hint: "请指定 1 到 100 组历史改动，例如“回放最近 30 组历史改动”。"}
	}
	return reviewRequest{command: "/bench", hint: benchHint}
}

func checkpointReview(file string) reviewRequest {
	if !localPath(file) {
		return reviewRequest{}
	}
	return reviewRequest{command: "/auto", hint: checkpointHint}
}

// assistedReview reserves a single unported operation for one turn. A request
// without the explicit prefix never reaches it, and the prefix itself never
// asks the model, because there is no ported command to parameterize.
func assistedReview(text string) reviewRequest {
	skip := reviewRequest{command: "验收助手", hint: assistHint}
	if !intentText.MatchString(text) || intentSkip.MatchString(text) {
		return skip
	}
	var actions []string
	if benchIntent.MatchString(text) && (strings.Contains(text, "历史") || strings.Contains(text, "提交")) {
		actions = append(actions, "/bench")
	}
	if patchIntent.MatchString(text) && strings.Contains(text, ".patch") {
		actions = append(actions, "/cause")
	}
	if resumeIntent.MatchString(text) && strings.Contains(text, "检查点") {
		actions = append(actions, "/auto")
	}
	if len(actions) != 1 {
		return skip
	}
	return reviewRequest{command: actions[0], hint: assistHint}
}

func naturalReview(line string) reviewRequest {
	s := strings.TrimSpace(line)
	if len(s) > 1024 || strings.ContainsAny(s, "\n\r") {
		return reviewRequest{}
	}
	s = strings.TrimSpace(strings.TrimSuffix(s, "。"))
	if strings.HasPrefix(s, "验收助手，") || strings.HasPrefix(s, "验收助手,") {
		rest := strings.TrimSpace(strings.TrimLeft(strings.TrimPrefix(s, "验收助手"), "，,"))
		if req := localReview(rest); req.command != "" {
			return req
		}
		return assistedReview(rest)
	}
	return localReview(s)
}

func localReview(s string) reviewRequest {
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
	// Upstream pigo maps these requests to /auto and /cause, which are not
	// ported here. Recognize them so the user gets an explicit notice instead
	// of a model turn silently improvising an answer.
	case "预览本次验收计划", "看看这次改动怎么验收":
		return reviewRequest{command: "/auto", hint: "/auto 尚未移植；可用 /verify 验收本次改动，或 sparrow verify --help 查看独立验收入口。"}
	case "验收并精简本次修复", "验收并精简这次修复":
		return reviewRequest{command: "/auto", hint: "/auto 尚未移植；可用 /verify 验收本次改动。"}
	case "查看项目验收历史", "查看验收历史":
		return reviewRequest{command: "/auto", hint: "/auto 尚未移植；可用 /verify --last 查看本会话最近报告。"}
	case "分析本次修改的必要性", "分析哪些改动修复了问题":
		return reviewRequest{command: "/cause", hint: "/cause 尚未移植；可用 /behavior diff BASE TARGET 比较两个提交的行为。"}
	}
	if m := minimizeRequest.FindStringSubmatch(s); m != nil {
		return minimizeReview(m[1], m[2], m[3], m[4])
	}
	if m := benchRequest.FindStringSubmatch(s); m != nil {
		return benchReview(m[1])
	}
	if m := resumeRequest.FindStringSubmatch(s); m != nil {
		return checkpointReview(m[3])
	}
	if m := saveRequest.FindStringSubmatch(s); m != nil {
		return checkpointReview(m[2])
	}
	if s == "从检查点继续验收" || s == "恢复上次验收" {
		return reviewRequest{command: "/auto", hint: checkpointHint}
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
