// 工具版本比对。`scripts/quality-tools.json` 里的 pin 让本地结果能预测 CI，但各工具对补丁版的
// 承诺不同，所以每个 pin 自己声明比对方式，按解析后的数字比较。

const PIN_SOURCE = 'scripts/quality-tools.json';
const VERSION = /(\d+)\.(\d+)\.(\d+)/;

/** 取出版本字符串里的 [major, minor, patch]；没有版本号时抛错而不是返回 0。 */
function parseVersion(text, label) {
  const match = VERSION.exec(text);
  if (!match) {
    throw new Error(`${label} did not report a version: ${JSON.stringify(text.trim())}`);
  }
  return [Number(match[1]), Number(match[2]), Number(match[3])];
}

/** 按 `left` 比 `right` 更旧、相同、更新分别返回负数、0、正数。入参是 `X.Y.Z` 形式。 */
export function compareVersions(left, right) {
  const a = left.split('.').map(Number);
  const b = right.split('.').map(Number);
  for (let index = 0; index < 3; index++) {
    if (a[index] !== b[index]) return a[index] < b[index] ? -1 : 1;
  }
  return 0;
}

/**
 * 用各工具自己的输出格式取出裸版本号。
 *
 * `wails3` 的 beta 后缀必须原样保留：`3.0.0-beta.20` 若被拆成三段数字，换成 `3.0.0-beta.30`
 * 也会判成相同。
 */
export function extractVersion(output, pattern, label) {
  const match = pattern.exec(output);
  if (!match) {
    throw new Error(`${label} did not report a version: ${JSON.stringify(output.trim())}`);
  }
  return match[1];
}

/**
 * 报告 `actual` 为何不满足 pin，满足时返回 null。
 *
 * `exact` 比较完整版本字符串：linter、bundler 与框架的补丁版可能新增诊断或改变构建产物，
 * 只有完全一致才能让本地门禁结论代表 CI。`compatible` 要求 pin 的主次版本相同且补丁版不更旧：
 * Go 的补丁版只含关键修复、不新增 API，因此 1.27.5 是严格更安全的 1.27.1。该结论以已安装的
 * linter 能读取该补丁版的 export data 为前提，见 docs/agents/quality.md。
 */
export function versionProblem({ label, actual, expected, match }) {
  if (match === 'exact') {
    if (actual === expected) return null;
    return `${label} ${actual} does not match the pinned ${expected} (${PIN_SOURCE})`;
  }
  const pinned = parseVersion(expected, label);
  const reported = parseVersion(actual, label);
  if (reported[0] !== pinned[0] || reported[1] !== pinned[1]) {
    return `${label} ${actual} is outside the pinned ${pinned[0]}.${pinned[1]}.x line (${PIN_SOURCE})`;
  }
  if (compareVersions(actual, expected) < 0) {
    return `${label} ${actual} is older than the pinned ${expected} (${PIN_SOURCE})`;
  }
  return null;
}
