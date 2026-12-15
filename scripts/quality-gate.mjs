import { readFileSync, readdirSync, existsSync, mkdirSync, rmSync } from 'node:fs';
import { resolve, join, relative } from 'node:path';
import { fileURLToPath } from 'node:url';
import { createHash } from 'node:crypto';
import { spawnSync } from 'node:child_process';
import tools from './quality-tools.json' with { type: 'json' };
import { run } from './process.mjs';
import { extractVersion, versionProblem } from './tool-versions.mjs';

const root = resolve(fileURLToPath(new URL('..', import.meta.url)));
process.chdir(root);
const exe = (name) => join(root, '.tools', name + (process.platform === 'win32' ? '.exe' : ''));
const node = (file, args = [], options = {}) =>
  run(process.execPath, ['--throw-deprecation', file, ...args], { quiet: true, ...options });
const commitlint = 'node_modules/@commitlint/cli/cli.js';
const args = process.argv.slice(2);
const git = (...values) => {
  const result = spawnSync('git', values, { encoding: 'utf8' });
  if (result.status !== 0) throw new Error(result.stderr || 'Git command failed');
  return result.stdout;
};

function files(dir, predicate) {
  return readdirSync(dir, { withFileTypes: true }).flatMap((entry) => {
    if (
      ['node_modules', '.git', '.tools', 'dist', 'wailsjs', 'bindings', 'bin'].includes(entry.name)
    )
      return [];
    const path = join(dir, entry.name);
    return entry.isDirectory() ? files(path, predicate) : predicate(path) ? [path] : [];
  });
}

function fingerprint() {
  const paths = git('ls-files', '--cached', '--others', '--exclude-standard', '-z')
    .split('\0')
    .filter(Boolean);
  return new Map(
    paths
      .filter(existsSync)
      .map((path) => [path, createHash('sha256').update(readFileSync(path)).digest('hex')]),
  );
}

/**
 * 每个工具的版本来源与比对方式。`exact` 要求完整版本一致：linter、bundler 与框架的补丁版可能
 * 新增诊断或改变构建产物，只有逐字相同才能让本地结论代表 CI。Go 用 `compatible`：它的补丁版
 * 只含关键修复且不新增 API，更新的补丁版严格更安全。
 */
const toolChecks = [
  {
    label: 'Node',
    expected: tools.node,
    match: 'exact',
    output: () => process.versions.node,
    pattern: /(\S+)/,
  },
  {
    label: 'Bun',
    expected: tools.bun,
    match: 'exact',
    output: () => run('bun', ['--version'], { quiet: true }),
    pattern: /(\S+)/,
  },
  {
    label: 'Go',
    expected: tools.go,
    match: 'compatible',
    output: () => run('go', ['version'], { quiet: true }),
    pattern: /go version go(\S+)/,
  },
  {
    label: 'golangci-lint',
    expected: tools.golangci,
    match: 'exact',
    output: () => run(exe('golangci-lint'), ['version'], { quiet: true }),
    pattern: /has version (\S+)/,
  },
  {
    label: 'Wails',
    expected: tools.wails3,
    match: 'exact',
    output: () => run(exe('wails3'), ['tool', 'buildinfo'], { quiet: true }),
    pattern: /Version:v?(\S+)/,
  },
  {
    label: 'actionlint',
    expected: tools.actionlint,
    match: 'exact',
    output: () => run(exe('actionlint'), ['-version'], { quiet: true }),
    pattern: /^v?(\d[^\s]*)/m,
  },
];

function toolVersions() {
  const problems = [];
  for (const { label, expected, match, output, pattern } of toolChecks) {
    const actual = extractVersion(output(), pattern, label);
    const problem = versionProblem({ label, actual, expected, match });
    if (problem) problems.push(problem);
  }
  if (problems.length) throw new Error(problems.join('\n  '));
}

function goFormat() {
  const paths = files(root, (path) => path.endsWith('.go'));
  if (!paths.length) throw new Error('No Go source discovered');
  for (let offset = 0; offset < paths.length; offset += 100) {
    if (run('gofmt', ['-l', ...paths.slice(offset, offset + 100)], { quiet: true }).trim()) {
      throw new Error('Go formatting failed');
    }
  }
}

function ownedPackages() {
  const entries = run('go', ['list', '-mod=readonly', '-f', '{{.ImportPath}}|{{.Dir}}', './...'], {
    quiet: true,
  })
    .trim()
    .split('\n');
  const packages = entries
    .filter((entry) => !/[\\/]node_modules[\\/]/.test(entry))
    .map((entry) => './' + relative(root, entry.trim().split('|')[1]).replaceAll('\\', '/'));
  if (!packages.length) throw new Error('No owned Go packages discovered');
  return packages;
}

function tests() {
  const goTests = files(root, (path) => path.endsWith('_test.go'));
  const webTests = files(join(root, 'frontend/src'), (path) =>
    /\.(test|spec)\.[jt]sx?$/.test(path),
  );
  const bootstrap = JSON.parse(readFileSync('scripts/test-scope.json', 'utf8'));
  if ((!goTests.length || !webTests.length) && !bootstrap.scaffoldOnly) {
    throw new Error('Both Go and frontend behavior tests are required');
  }
  run('go', ['test', '-mod=readonly', ...ownedPackages()], { quiet: true });
  if (webTests.length)
    node('node_modules/vitest/vitest.mjs', ['run'], { cwd: join(root, 'frontend') });
  else console.log('PARTIAL: frontend behavior tests pending (scaffold-only contract)');
  if (!goTests.length) console.log('PARTIAL: Go behavior tests pending (scaffold-only contract)');
  // 每个测试文件一份独立全局：Service Worker 入口的模块状态（如接管规则的就绪标记）
  // 不能从一个文件泄漏到另一个文件，否则用例结果会随文件执行顺序变化。
  run('bun', ['run', 'test'], { cwd: join(root, 'extension'), quiet: true });
}

const stages = {
  format() {
    goFormat();
    node('frontend/node_modules/prettier/bin/prettier.cjs', [
      '--check',
      'scripts',
      '*.json',
      '*.mjs',
      '.golangci.yml',
      '.github',
      'README.md',
      'AGENTS.md',
      'docs/agents/quality.md',
      'extension/**/*.{ts,tsx,json,html}',
    ]);
    node('node_modules/prettier/bin/prettier.cjs', ['--check', '.'], {
      cwd: join(root, 'frontend'),
    });
  },
  version() {
    const isRelease =
      process.env.GITHUB_REF?.startsWith('refs/tags/') || process.argv.includes('--release');
    node('scripts/version.mjs', ['--check', ...(isRelease ? ['--release'] : [])]);
  },
  protocol() {
    node('scripts/protocol.mjs', ['--check']);
  },
  dependencies() {
    run('go', ['mod', 'verify'], { quiet: true });
    run('go', ['mod', 'tidy', '-diff'], { quiet: true });
    run('bun', ['install', '--frozen-lockfile', '--dry-run', '--ignore-scripts'], { quiet: true });
    run('bun', ['install', '--frozen-lockfile', '--dry-run', '--ignore-scripts'], {
      cwd: join(root, 'frontend'),
      quiet: true,
    });
    run('bun', ['install', '--frozen-lockfile', '--dry-run', '--ignore-scripts'], {
      cwd: join(root, 'extension'),
      quiet: true,
    });
  },
  diagnostics() {
    run(exe('actionlint'), ['-shellcheck=', '-pyflakes='], { quiet: true });
    node('frontend/node_modules/eslint/bin/eslint.js', [
      'scripts',
      'eslint.config.mjs',
      '--max-warnings',
      '0',
    ]);
    node('node_modules/@typescript/native/bin/tsc', ['--noEmit', '-p', 'tsconfig.json'], {
      cwd: join(root, 'frontend'),
    });
    node('node_modules/eslint/bin/eslint.js', ['.', '--max-warnings', '0'], {
      cwd: join(root, 'frontend'),
    });
    run('bun', ['run', 'compile'], {
      cwd: join(root, 'extension'),
      quiet: true,
    });
  },
  frontendBuild() {
    node('node_modules/vite/bin/vite.js', ['build'], { cwd: join(root, 'frontend') });
  },
  extensionBuild() {
    run('bun', ['run', 'build'], { cwd: join(root, 'extension'), quiet: true });
    // chrome.cookies 不会在缺少 manifest 权限时绑定；构建产物才是扩展真正加载的那份清单，
    // 因此在这里核对，而不是在源码里维护第二份权限声明。
    const manifestPath = join(root, 'build', 'dist-extension', 'chrome-mv3', 'manifest.json');
    const manifest = JSON.parse(readFileSync(manifestPath, 'utf8'));
    const permissions = Array.isArray(manifest.permissions) ? manifest.permissions : [];
    if (!permissions.includes('cookies')) {
      throw new Error(
        'extension manifest must declare the "cookies" permission: chrome.cookies is unavailable without it',
      );
    }
  },
  goAnalysis() {
    run(exe('golangci-lint'), ['config', 'verify'], { quiet: true });
    run(exe('golangci-lint'), ['run', ...ownedPackages()], { quiet: true });
  },
  tests,
  build() {
    const target = 'build/bin/quality-app' + (process.platform === 'win32' ? '.exe' : '');
    mkdirSync('build/bin', { recursive: true });
    try {
      run('go', ['build', '-mod=readonly', '-o', target, '.'], { quiet: true });
    } finally {
      rmSync(target, { force: true });
    }
  },
  infrastructure() {
    node('--test', ['scripts/quality-gate.test.mjs']);
  },
};

try {
  if (args[0] === '--message' && args.length === 2) {
    node(commitlint, ['--edit', resolve(args[1])]);
  } else if (args[0] === '--range' && args.length === 3) {
    const commits = git('rev-list', args[1] === 'ROOT' ? args[2] : args[1] + '..' + args[2])
      .trim()
      .split('\n')
      .filter(Boolean);
    if (!commits.length) throw new Error('Empty commit range');
    for (const commit of commits)
      node(commitlint, [], { input: git('show', '-s', '--format=%B', commit) });
  } else {
    if (
      args.length &&
      !(args.length === 1 && ['--staged', '--ci'].includes(args[0])) &&
      !(args.length === 2 && args[0] === '--stage' && Object.hasOwn(stages, args[1]))
    ) {
      throw new Error(
        'Usage: quality [--staged | --ci | --stage NAME | --message FILE | --range BASE HEAD]',
      );
    }
    if (
      args[0] === '--staged' &&
      (git('diff', '--name-only').trim() ||
        git('ls-files', '--others', '--exclude-standard').trim())
    ) {
      throw new Error(
        'Pre-commit requires an index matching the working tree; review/stage all intended changes first. No auto-staging.',
      );
    }
    toolVersions();
    const before = fingerprint();
    let stageError;
    try {
      const selected =
        args[0] === '--stage' ? [[args[1], stages[args[1]]]] : Object.entries(stages);
      for (const [name, action] of selected) {
        console.log(`[Quality] ${name}`);
        action();
      }
      if (args[0] === '--ci') node('scripts/native-build.mjs');
    } catch (error) {
      stageError = error;
    }
    {
      const after = fingerprint();
      if (JSON.stringify([...before].sort()) !== JSON.stringify([...after].sort())) {
        throw new Error('Quality check changed maintained files; inspect the working tree');
      }
    }
    if (stageError) throw stageError;
    console.log(
      'Declared checks passed; cross-platform CI and real-device results are reported separately from local verification.',
    );
  }
} catch (error) {
  console.error(error.message);
  process.exitCode = 1;
}
