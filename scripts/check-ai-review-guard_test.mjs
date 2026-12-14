#!/usr/bin/env node
/**
 * .github/ai-review/guard.ts 的单元测试。
 *
 * 重点覆盖 PR #3 审查指出的两类绕过路径及边界情况：
 *   1. 工作区内符号链接指向 /proc、/sys、/dev 或仓库外部目录；
 *   2. grep/find/ls 传入 "/" 等伪文件系统祖先目录；
 *   3. 兄弟目录前缀碰撞（repo vs repo-other）、.. 越界与合法 ..foo 文件名；
 *   4. find.pattern / grep.glob 越界，同时不误杀 grep 正则 pattern。
 *
 * 用法: node scripts/check-ai-review-guard_test.mjs
 */

import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import guardFactory from "../.github/ai-review/guard.ts";

let handler = null;
const mockPi = {
	on(event, fn) {
		if (event === "tool_call") {
			handler = fn;
		}
	},
};

guardFactory(mockPi);
assert.equal(typeof handler, "function", "guard.ts must register a tool_call handler");

const tmp = mkdtempSync(join(tmpdir(), "ai-review-guard-test-"));
const repo = join(tmp, "repo");
const sibling = join(tmp, "repo-other");
const outside = join(tmp, "outside");

let passed = 0;
let failed = 0;

function checkAllowed(name, event, ctx = { cwd: repo }) {
	const res = handler(event, ctx);
	if (res === undefined) {
		passed += 1;
		console.log(`ok   ${name}`);
		return;
	}
	failed += 1;
	console.error(`FAIL ${name}: expected allowed (undefined), got ${JSON.stringify(res)}`);
}

function checkBlocked(name, event, ctx = { cwd: repo }) {
	const res = handler(event, ctx);
	if (res && res.block === true && res.terminate === true && typeof res.reason === "string" && res.reason.length > 0) {
		passed += 1;
		console.log(`ok   ${name}`);
		return;
	}
	failed += 1;
	console.error(`FAIL ${name}: expected {block:true, terminate:true, reason}, got ${JSON.stringify(res)}`);
}

try {
	mkdirSync(join(repo, "agent"), { recursive: true });
	mkdirSync(sibling, { recursive: true });
	mkdirSync(outside, { recursive: true });

	writeFileSync(join(repo, "agent", "agent.go"), "package agent\n");
	writeFileSync(join(repo, "..foo"), "valid dotdot filename\n");
	writeFileSync(join(sibling, "secret.txt"), "sibling secret\n");
	writeFileSync(join(outside, "secret.txt"), "outside secret\n");

	// 指向 /proc 与仓库外部的符号链接（悬空或真实均应拦截），以及合法的仓内链接
	symlinkSync("/proc", join(repo, "leak"));
	symlinkSync("../../../proc", join(repo, "rel-leak"));
	symlinkSync(outside, join(repo, "escape"));
	symlinkSync("agent/agent.go", join(repo, "good-link"));
	symlinkSync("loop-b", join(repo, "loop-a"));
	symlinkSync("loop-a", join(repo, "loop-b"));

	// 1-7: 合法调用放行
	checkAllowed("允许读取工作区内相对路径", { toolName: "read", input: { path: "agent/agent.go" } });
	checkAllowed("允许读取工作区内绝对路径", { toolName: "read", input: { path: join(repo, "agent", "agent.go") } });
	checkAllowed("允许缺省 path 或 path='.' 的 ls/grep/find", { toolName: "ls", input: {} });
	checkAllowed("允许 grep 正则包含 /proc/self/environ（不把正则当路径误杀）", {
		toolName: "grep",
		input: { pattern: "/proc/self/environ", path: "." },
	});
	checkAllowed("允许正常的 grep glob 与 find pattern", {
		toolName: "grep",
		input: { pattern: "WithWorkingDir", path: "agent", glob: "*.go" },
	});
	checkAllowed("允许 find 使用相对递归 pattern", {
		toolName: "find",
		input: { path: ".", pattern: "**/*.go" },
	});
	checkAllowed("允许工作区内以 '..' 开头的文件名", { toolName: "read", input: { path: "..foo" } });
	checkAllowed("允许指向工作区内部的符号链接", { toolName: "read", input: { path: "good-link" } });

	// 8-18: 越界与绕过路径全部拦截
	checkBlocked("拦截指向 /proc 的符号链接读取", { toolName: "read", input: { path: "leak/self/environ" } });
	checkBlocked("拦截相对路径指向 /proc 的符号链接", { toolName: "read", input: { path: "rel-leak/self/cmdline" } });
	checkBlocked("拦截指向工作区外部的符号链接", { toolName: "read", input: { path: "escape/secret.txt" } });
	checkBlocked("拦截符号链接循环（fail-closed）", { toolName: "read", input: { path: "loop-a" } });
	checkBlocked("拦截 grep 传入 '/' 祖先目录", { toolName: "grep", input: { pattern: "API_KEY", path: "/" } });
	checkBlocked("拦截 find 传入 '/' 祖先目录", { toolName: "find", input: { path: "/", pattern: "*" } });
	checkBlocked("拦截 ls 传入 '/' 祖先目录", { toolName: "ls", input: { path: "/" } });
	checkBlocked("拦截直接读取 /proc、/sys、/dev", { toolName: "read", input: { path: "/proc/self/environ" } });
	checkBlocked("拦截读取 /sys/class", { toolName: "read", input: { path: "/sys/class" } });
	checkBlocked("拦截读取 /dev/null", { toolName: "read", input: { path: "/dev/null" } });
	checkBlocked("拦截 .. 路径逃逸", { toolName: "read", input: { path: "../outside/secret.txt" } });
	checkBlocked("拦截 find pattern 带 .. 逃逸", { toolName: "find", input: { path: ".", pattern: "../../etc/*" } });
	checkBlocked("拦截 find pattern 经符号链接逃逸", { toolName: "find", input: { path: ".", pattern: "leak/self/*" } });
	checkBlocked("拦截 find pattern 为绝对路径 /proc/*", { toolName: "find", input: { pattern: "/proc/*" } });
	checkBlocked("拦截 grep glob 为仓库外路径 /etc/*", {
		toolName: "grep",
		input: { pattern: "root", path: ".", glob: "/etc/*" },
	});
	checkBlocked("拦截兄弟目录前缀碰撞（repo vs repo-other）", {
		toolName: "read",
		input: { path: join(sibling, "secret.txt") },
	});
	checkBlocked("拦截缺失 ctx.cwd（fail-closed）", { toolName: "read", input: { path: "agent/agent.go" } }, {});
	checkBlocked("拦截 ctx.cwd 为 '/'（fail-closed）", { toolName: "read", input: { path: "etc/passwd" } }, { cwd: "/" });

	// 非拦截工具不受影响
	checkAllowed("非受控工具不拦截", { toolName: "bash", input: { command: "echo ok" } });
} finally {
	rmSync(tmp, { recursive: true, force: true });
}

if (failed > 0) {
	console.error(`\n${failed} 个 guard 用例失败`);
	process.exit(1);
}

console.log(`\n全部 ${passed} 个 guard 用例通过`);
