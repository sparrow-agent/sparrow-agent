/**
 * ai-review guard 扩展 —— 审查代理的文件级防线。
 *
 * Pi 的 read/grep/find/ls 工具接受任意路径，内核没有隔离工作区；
 * 被审 diff 里的 prompt injection 可能诱导模型通过绝对路径、符号链接或祖先
 * 目录遍历（如 path: "/"）读取 /proc/self/environ 或 /proc/self/cmdline，
 * 把进程环境里的 API key / GITHUB_TOKEN / GEVINYU_TOKEN 带进 PR 评论造成泄密。
 *
 * 本扩展在 tool_call gate 上同时实施两道硬边界：
 *   1. 解析真实路径（含符号链接逐跳解析与悬空链接目标解析），封禁 /proc、/sys、
 *      /dev 及其祖先目录（如 "/"）；
 *   2. 强制所有只读工具的目标路径与查找范围落在可信工作区（ctx.cwd 真实路径）之内。
 *
 * 加载方式（ai-review.yml）：`-e <本文件>`——`--no-extensions` 只关闭自动发现，
 * 显式 -e 仍然加载。工作流从 **base 分支 tip** 恢复本文件后再加载，
 * 绝不加载 PR 工作树里的副本（防 PR 作者在 PR 里植入弱化版 guard）。
 *
 * 本文件是 guard 的**唯一真值源**：ai-review.yml 里没有内嵌副本。
 * base 分支 tip 缺这个文件时工作流会 fail closed（拒绝在无防线状态下跑审查），
 * 而不是降级成一份需要人工同步的副本。
 *
 * 自检：加载时向 stderr 打印一行日志；工作流在恢复文件后校验其包含
 * "tool_call" 关键字，缺失即拒绝运行审查（防线自校验，防静默失效）。
 */

import { lstatSync, readlinkSync, realpathSync } from "node:fs";
import { basename, dirname, isAbsolute, join, relative, resolve } from "node:path";

/** 内核伪文件系统前缀，命中或其祖先目录命中即拦截。 */
const BLOCKED_PREFIXES = ["/proc", "/sys", "/dev"];

/** 只读审查启用的工具集（与 ai-review.yml 的 --tools 保持一致）。 */
const GUARDED_TOOLS = new Set(["read", "grep", "find", "ls"]);

/** 兼容不同工具可能使用的路径参数名。 */
const PATH_KEYS = ["path", "file_path", "filePath", "dir", "directory"] as const;

const MAX_SYMLINK_DEPTH = 40;

type CanonicalResult =
	| { ok: true; path: string }
	| { ok: false; reason: string };

function isErrno(err: unknown, code: string): boolean {
	return typeof err === "object" && err !== null && (err as { code?: string }).code === code;
}

/**
 * 解析真实路径：对已存在部分用 realpathSync 解析符号链接，对尚未存在的尾部
 * 沿父目录回溯；遇到悬空符号链接（如指向 /proc 的链接在非 Linux 环境或目标不存在时）
 * 同样展开其 link target 并继续递归，确保无法借助悬空链接绕过边界。
 */
function canonicalizePath(targetPath: string, depth = 0): CanonicalResult {
	if (depth > MAX_SYMLINK_DEPTH) {
		return { ok: false, reason: `too many levels of symbolic links resolving ${targetPath}` };
	}

	let current = resolve(targetPath);
	const suffix: string[] = [];

	while (true) {
		try {
			const realBase = realpathSync(current);
			const resolved = suffix.length > 0 ? join(realBase, ...suffix) : realBase;
			return { ok: true, path: resolved };
		} catch (err) {
			if (!isErrno(err, "ENOENT") && !isErrno(err, "ENOTDIR")) {
				const msg = err instanceof Error ? err.message : String(err);
				return { ok: false, reason: `failed to resolve path ${current}: ${msg}` };
			}

			try {
				const st = lstatSync(current);
				if (st.isSymbolicLink()) {
					const linkTarget = readlinkSync(current);
					const nextBase = isAbsolute(linkTarget)
						? linkTarget
						: resolve(dirname(current), linkTarget);
					const nextTarget = suffix.length > 0 ? join(nextBase, ...suffix) : nextBase;
					return canonicalizePath(nextTarget, depth + 1);
				}
			} catch (lstatErr) {
				if (!isErrno(lstatErr, "ENOENT") && !isErrno(lstatErr, "ENOTDIR")) {
					const msg = lstatErr instanceof Error ? lstatErr.message : String(lstatErr);
					return { ok: false, reason: `failed to inspect path ${current}: ${msg}` };
				}
			}

			const parent = dirname(current);
			if (parent === current) {
				return { ok: false, reason: `unable to resolve root ancestor for ${targetPath}` };
			}
			suffix.unshift(basename(current));
			current = parent;
		}
	}
}

function isWithinDir(targetPath: string, rootDir: string): boolean {
	const rel = relative(rootDir, targetPath);
	return rel === "" || (rel !== ".." && !rel.startsWith("../") && !isAbsolute(rel));
}

function blockedPseudoFsReason(resolvedPath: string): string | undefined {
	for (const prefix of BLOCKED_PREFIXES) {
		if (resolvedPath === prefix || resolvedPath.startsWith(prefix + "/")) {
			return `path ${resolvedPath} is under ${prefix}, blocked by ai-review guard`;
		}
		if (resolvedPath === "/" || prefix.startsWith(resolvedPath + "/")) {
			return `path ${resolvedPath} is an ancestor of ${prefix}, blocked by ai-review guard`;
		}
	}
	return undefined;
}

function validatePath(raw: string, baseDir: string, cwdReal: string): string | undefined {
	const lexical = isAbsolute(raw) ? resolve(raw) : resolve(baseDir, raw);
	const lexicalBlocked = blockedPseudoFsReason(lexical);
	if (lexicalBlocked) return lexicalBlocked;

	const canon = canonicalizePath(lexical);
	if (!canon.ok) return canon.reason;

	const canonicalBlocked = blockedPseudoFsReason(canon.path);
	if (canonicalBlocked) return canonicalBlocked;

	if (!isWithinDir(canon.path, cwdReal)) {
		return `path ${canon.path} escapes workspace ${cwdReal}, blocked by ai-review guard`;
	}
	return undefined;
}

export default function (pi: any) {
	pi.on("tool_call", (event: any, ctx: any) => {
		if (!GUARDED_TOOLS.has(event?.toolName)) return;

		if (!ctx || typeof ctx.cwd !== "string" || ctx.cwd.trim() === "") {
			const reason = "missing workspace ctx.cwd, blocked by ai-review guard";
			console.error(`[ai-review-guard] blocked ${event.toolName}: ${reason}`);
			return { block: true, reason, terminate: true };
		}

		const cwdLexicalBlocked = blockedPseudoFsReason(resolve(ctx.cwd));
		if (cwdLexicalBlocked) {
			console.error(`[ai-review-guard] blocked ${event.toolName}: ${cwdLexicalBlocked}`);
			return { block: true, reason: cwdLexicalBlocked, terminate: true };
		}

		const cwdCanon = canonicalizePath(ctx.cwd);
		if (!cwdCanon.ok) {
			console.error(`[ai-review-guard] blocked ${event.toolName}: ${cwdCanon.reason}`);
			return { block: true, reason: cwdCanon.reason, terminate: true };
		}
		const cwdReal = cwdCanon.path;
		const cwdRealBlocked = blockedPseudoFsReason(cwdReal);
		if (cwdRealBlocked) {
			console.error(`[ai-review-guard] blocked ${event.toolName}: ${cwdRealBlocked}`);
			return { block: true, reason: cwdRealBlocked, terminate: true };
		}

		const input = event.input;
		if (!input || typeof input !== "object") return;

		for (const key of PATH_KEYS) {
			const val = input[key];
			if (val === undefined || val === null) continue;
			if (typeof val !== "string") {
				const reason = `invalid non-string ${key}, blocked by ai-review guard`;
				console.error(`[ai-review-guard] blocked ${event.toolName}: ${reason}`);
				return { block: true, reason, terminate: true };
			}
			if (val === "") continue;
			const reason = validatePath(val, cwdReal, cwdReal);
			if (reason) {
				console.error(`[ai-review-guard] blocked ${event.toolName}: ${reason}`);
				return { block: true, reason, terminate: true };
			}
		}

		let searchBase = cwdReal;
		if (typeof input.path === "string" && input.path.length > 0) {
			const baseCanon = canonicalizePath(
				isAbsolute(input.path) ? resolve(input.path) : resolve(cwdReal, input.path),
			);
			if (!baseCanon.ok) {
				console.error(`[ai-review-guard] blocked ${event.toolName}: ${baseCanon.reason}`);
				return { block: true, reason: baseCanon.reason, terminate: true };
			}
			searchBase = baseCanon.path;
		}

		// find 的 pattern 是路径 glob；grep 的 pattern 是内容正则，不按路径校验，但检查 grep 的 glob。
		if (event.toolName === "find" && input.pattern !== undefined && input.pattern !== null) {
			if (typeof input.pattern !== "string") {
				const reason = "invalid non-string find pattern, blocked by ai-review guard";
				console.error(`[ai-review-guard] blocked ${event.toolName}: ${reason}`);
				return { block: true, reason, terminate: true };
			}
			if (input.pattern.length > 0) {
				const reason = validatePath(input.pattern, searchBase, cwdReal);
				if (reason) {
					console.error(`[ai-review-guard] blocked ${event.toolName}: ${reason}`);
					return { block: true, reason, terminate: true };
				}
			}
		}

		if (event.toolName === "grep" && input.glob !== undefined && input.glob !== null) {
			if (typeof input.glob !== "string") {
				const reason = "invalid non-string grep glob, blocked by ai-review guard";
				console.error(`[ai-review-guard] blocked ${event.toolName}: ${reason}`);
				return { block: true, reason, terminate: true };
			}
			if (input.glob.length > 0) {
				const reason = validatePath(input.glob, searchBase, cwdReal);
				if (reason) {
					console.error(`[ai-review-guard] blocked ${event.toolName}: ${reason}`);
					return { block: true, reason, terminate: true };
				}
			}
		}
	});

	console.error("[ai-review-guard] loaded, enforcing workspace confinement and blocking /proc, /sys, /dev");
}
