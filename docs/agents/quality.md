# SheepGet 质量契约

## 当前状态与入口

下载核心（HTTP 分块传输、任务队列与持久化）、配置中心、文件信息窗口、共享下载进度窗口、设置中心、浏览器扩展及 HLS 媒体处理层已全部实现并纳入业务测试与自动化门禁；跨平台安装包与便携版打包流程已完成全链路验证。质量基础设施与业务验收分别报告；无业务测试不是“所有测试通过”。

默认入口：`node scripts/quality-gate.mjs`，等价于 `bun run quality`。阶段定义以该脚本为唯一来源。

- `--stage NAME`：明确的局部检查，只用于定位，不能替代默认门禁。
- `--staged`：默认完整门禁之前要求索引与工作树一致；有未暂存改动或未跟踪文件则拒绝，不自动暂存或覆盖文件。
- `--message FILE`：校验实际提交信息文件。
- `--range BASE HEAD`：校验范围内所有提交；BASE 为 ROOT 时包含初始提交。遵循 commitlint conventional 默认 merge/revert 忽略语义。
- `--ci`：本地完整验证入口，默认门禁加 Wails 本机发布构建。GitHub Actions 将默认门禁与正式打包拆分为有依赖关系的 job；各系统分别执行，构建成功不等同于运行验收通过。

## 前置与安装

工具版本的唯一清单为 `scripts/quality-tools.json`；Node 24.21.0、Bun 1.4.2、Go 1.27.1。Go 模块锁定 Wails v3.0.0-beta.20；根目录和前端分别拥有 Bun 锁文件。

清单里的每个 pin 自己声明比对方式（`scripts/tool-versions.mjs`），门禁按该方式判定，而不是比较版本字符串：

- **Go 用 `compatible`**：主次版本必须相同且补丁版不更旧，因此 1.27.5 通过、1.27.0 与 1.28.x 阻断。依据是 Go 的补丁版只含关键修复、不新增 API、保持向后兼容；前提是已安装的 linter 能读取该补丁版的 export data，见下节；
- **其余工具用 `exact`**：Node、Bun、golangci-lint、Wails 与 actionlint 的补丁版可能新增诊断或改变构建产物，只有逐字相同才能让本地门禁结论代表 CI。

版本从各工具自己的输出格式提取，Wails 的 `-beta.20` 后缀原样保留——若拆成三段数字，`3.0.0-beta.30` 会被判成与 `3.0.0-beta.20` 相同。

首次克隆执行 `node scripts/bootstrap.mjs`：冻结安装两套 JS 依赖，将固定版本 golangci-lint、Wails CLI、actionlint 安装到项目 `.tools`，并仅设置本仓库 hooks 路径。CI 使用 `--ci` 不安装本地 hooks。bootstrap 是有副作用的准备操作，不属于 check-only 门禁。

本地 Go 分析使用 golangci-lint 2.16.0，负责 govet、Staticcheck、unused、errcheck、ineffassign。升级工具时必须重新验证规则与 Go 兼容性。不存在“最新工具永远不兼容”的假设。

linter 版本与 Go 版本不是独立的两项选择：golangci-lint 通过 `golang.org/x/tools` 读取标准库的 export data，而 Go 从 1.27.2 起把该格式从 version 4 升到 5。2.13.2 内置的读取器只认到 version 4，因此在 Go 1.27.2 及以上会以 `export data version 5 is greater than maximum supported version 4` 失败（exit 7），重新编译同一版本也无法绕过——瓶颈在读取器而非编译器。2.16.0 已支持该格式，1.27.1 与 1.27.5 均通过。升级 Go 前先确认 linter 能否读取该版本的 export data。

## 依赖升级与兼容策略

2026-09-14 核对依赖与官方发布资料后，使用 TypeScript 7.0.2、Vite 8.3.0、React 插件 6.1.1 和 Bun 1.4.2。Node 保持 24.21.0 LTS，Go 保持 1.27.1，Wails 升级至 v3.0.0-beta.20。

TypeScript 采用[官方并存方案](https://devblogs.microsoft.com/typescript/announcing-typescript-7-0/)：@typescript/native 是 typescript 7.0.2 的 npm 别名，负责 tsc 类型检查；typescript 是 @typescript/typescript6 6.0.2 的别名，为 typescript-eslint 提供编译器 API。两者职责分别为类型检查与类型感知 lint；质量自测通过实际 TS 7 进程验证合法/非法输入，不以 TS 6 API 的结果替代 TS 7 检查。[typescript-eslint 的兼容范围](https://typescript-eslint.io/users/dependency-versions/)当前仍为 >=4.8.4 <6.1.0。

Vite 与 React 插件配套升级，依据[Vite 迁移指南](https://vite.dev/guide/migration)检查构建配置。Go 更新范围为应用依赖图内可解析的兼容更新，经 go mod tidy 收敛；本次 go.mod 更新 12 项间接依赖，包括 Echo、WebView2、DBus、系统终端辅助库与 golang.org/x 系列。模块图中未被应用使用的框架工具依赖不以全量追新为目标。

## 能力矩阵

| 能力                   | 提供者及任务                                                                      | 范围                                               | 阶段 / 严重性   | 状态与证据                                                                                         |
| ---------------------- | --------------------------------------------------------------------------------- | -------------------------------------------------- | --------------- | -------------------------------------------------------------------------------------------------- |
| 格式                   | gofmt；Prettier 3 与 Tailwind 插件                                                | 维护的 Go、前端、根脚本/配置、工作流和质量相关文档 | 默认 / 失败阻断 | 已配置；非空 gofmt 输出即失败，Tailwind 类排序有正反例                                             |
| 语法与类型             | TypeScript 严格检查；Go build/分析                                                | 前端 src、Vite 配置、全部维护的 Go 包              | 默认 / error    | 已配置；不只检查根包                                                                               |
| Lint                   | ESLint recommended、typed recommended、React Hooks                                | 前端 TS/TSX、JS 配置；根脚本 JS 基础规则           | 默认 / 零警告   | 已配置；Hooks、any、Promise 反例已验证                                                             |
| 弃用 API               | TS no-deprecated；Staticcheck SA1019                                              | 有类型和弃用标记的 TS、Go                          | 默认 / error    | 正反例验证；不是检测工具配置的弃用来代替 API 检测                                                  |
| 静态分析               | golangci-lint 明确规则集；类型感知 ESLint                                         | 维护的源码                                         | 默认 / error    | 已配置并验证新版本在本机工作                                                                       |
| 未使用/不可达/可疑代码 | unused、ineffassign、Staticcheck、ESLint、TS unreachable                          | 同上                                               | 默认 / error    | 明确责任；不宣称覆盖所有 IDE 提示                                                                  |
| 测试                   | Go test；Vitest；Node test                                                        | Go 包、前端 src 测试、质量设施测试                 | 默认 / failure  | 基础设施与业务测试均已存在；下载引擎、配置中心、任务存储、窗口队列、剪贴板与前端工具函数有行为测试 |
| 构建                   | Vite、Go build；Wails build                                                       | 本机开发构建；三平台本机构建矩阵                   | 默认 / CI       | 默认不修改维护文件；跨平台结果独立记录                                                             |
| 依赖与配置             | go mod verify、tidy -diff；Bun frozen dry-run；golangci config verify、actionlint | 两套锁文件、Go 模块、分析配置、CI 工作流           | 默认 / error    | 冻结锁冲突已验证会失败；verify 仅证明缓存完整性                                                    |
| 版本一致性             | `scripts/version.mjs --check`（stage `version`）                                  | `build/config.yml` 的 SSOT 与 8 处镜像             | 默认 / error    | 镜像表在模块内声明；改错一处即失败，`--set X.Y.Z` 一次性改写并复核                                 |
| 环回契约镜像           | `scripts/protocol.mjs --check`（stage `protocol`）                                | `internal/protocol` 与两处生成的 TS 镜像           | 默认 / error    | 端点、头、端口与事件名改一处未同步即失败；扩展 ID 由扩展公钥重新推导并比对                         |
| 提交信息               | 根依赖中固定的 commitlint                                                         | 实际消息或整个提交范围                             | commit-msg / CI | 合法和非法输入已验证；不经 bun x 动态取包                                                          |
| Git hooks              | 入库的 .githooks + bootstrap                                                      | 当前仓库                                           | 本地            | 已配置；克隆后必须执行 bootstrap                                                                   |
| CI                     | GitHub Actions 三平台矩阵与 required 汇总                                         | Windows、macOS、Ubuntu                             | 合并/发布前     | 远端已在 `main` 推送与 `v1.0.11`、`ext-v1.0.7` 打 tag 后实际执行并全绿；分支保护规则仍未验证       |

## 检查范围与生成输入

- Go 包由实际模块枚举，排除 node_modules 中属于第三方依赖的 Go 示例；这些源码由锁文件归属依赖方，不是本项目维护源码。
- 前端生成的 Wails bindings 不交给格式/lint 修改，其声明由消费者 TypeScript 检查；构建使用已有绑定。变更绑定方法时应单独生成、审阅后再执行门禁。
- 前端生产构建先于 Go 分析/构建，保证 embed 的 frontend/dist 存在。Wails 发布构建在 .tools 下隔离副本运行，允许框架在副本内更新 runtime，再将成品复制到 build/bin；不会改动工作区 bindings。声明产物仅写入 frontend/dist、build/bin 与工具缓存。
- 根目录 Prettier 配置是公共格式选项来源，前端附加 Tailwind v4 stylesheet 和实际使用的 cn helper。
- 产品版本以 `build/config.yml` 的 `info.version` 为 SSOT，镜像位置在 `scripts/version.mjs` 的 `MIRRORS` 表中声明；门禁执行 `--check`，任一镜像漂移或声明被改名即失败，新增版本出现位置必须在该表登记。
- 环回通道与界面事件的线上事实只在 `internal/protocol/protocol.go` 定义一次：端点路径、鉴权头、查询参数、默认端口与顺延步长、两个事件通道的事件名，以及由扩展公钥推导的扩展 ID。TypeScript 镜像（`extension/lib/protocol.generated.ts`、`frontend/src/lib/protocol.generated.ts`）由 `scripts/protocol.mjs` 生成，门禁 stage `protocol` 校验；扩展 ID 用扩展公钥重新推导后比对，换了公钥却忘了改常量同样失败。
- 引擎/框架构建配置经实际构建验证，工作流经 actionlint 验证；actionlint 的可选 shellcheck/pyflakes 检查未启用，不宣称覆盖嵌入脚本的所有诊断。
  当前维护一个 Go 模块、前端 SPA 模块及配套浏览器扩展模块（extension/）；扩展工程的依赖、类型检查、构建及单元测试已全面纳入门禁体系。增加新模块、源码或生成入口时必须同步纳入门禁，不能依赖空 glob 或忽略缺失任务获得成功。

## 失败契约与诊断限制

门禁通过直接进程调用传播失败，Node 子工具启用弃用异常，ESLint 零警告。门禁不自动修复、改锁文件、安装 hooks 或升级依赖；执行前后检查维护文件内容变化，发现变化则失败。依赖验证可能使用工具缓存或网络，前置依赖必须已安装。

React Hooks 和 TypeScript 语义规则已覆盖；JS 配置只做基础 ESLint，第三方缺失弃用标记、IDE 特有建议和完整无障碍规则仍有边界。当前 eslint-plugin-jsx-a11y 的 peer 范围止于 ESLint 9，与本项目 ESLint 10 不匹配，因此未强装；无障碍交互仍须通过组件/实际验收检查，后续选择兼容的检查能力。

只接受有证据的历史问题归因。当前没有允许忽略历史诊断的基线；真实误报或兼容例外须有精确诊断、范围、理由、负责人及复核条件，并经用户确认。不得关闭规则、删除有效测试或使用 --no-verify 绕过失败。

## 测试范围与豁免

`scripts/test-scope.json` 中 scaffoldOnly 为 false，Go 与前端真实行为测试均已落地并实际执行，任一侧缺测试直接失败。无测试时打印 PARTIAL，而非伪造成功。该豁免仅在业务实现之前、两侧都还没有测试的空脚手架阶段有效，不延伸至已有业务代码。

质量设施测试验证格式类排序、类型错误、Hooks、Promise、弃用引用、缺失工具、失败退出传播、提交信息校验、版本镜像一致性与环回契约镜像一致性（含 `--set` 全量改写、非法版本拒绝、契约漂移与扩展 ID 公钥不符）；Go 反例仅在临时隔离目录运行，清理后再次验证通过。

## 本地与 CI 责任

本地提交前必须通过默认全部阶段；只有用户明确允许才可提交。pre-commit 要求全部拟提交内容与工作树一致，避免部分暂存导致校验与提交不一致。commit-msg 校验真实消息，两者均调用统一接口。

CI 使用固定 action 提交、固定工具版本和冻结安装，按以下依赖关系执行：

1. quality 三平台矩阵执行默认门禁（包含 Vite/Go 验证性构建）和整个提交范围校验。
2. build 三平台矩阵通过 needs: quality 等待全部质量检查成功，随后重新安装冻结依赖、构建前端并执行 Wails 正式打包。任一平台质量检查失败、取消或跳过，所有正式打包均跳过。
3. 每个平台仅在本平台打包成功后归档 build/bin 并上传至该次 Actions 运行的 Artifacts。归档使用 tar.gz 保留可执行权限与应用包结构，名称包含系统和架构，保留 14 天；缺少上传文件直接失败。产物是应用构建结果，不包含签名、公证或 GitHub Release 发布。
4. required 汇总 quality 与 build；只有两组矩阵全部成功（包括上传）才成功。它必须被仓库分支保护设为必需检查才能阻止合并。

Ubuntu 24.04 依赖 GTK4 与 WebKitGTK 6.0（libgtk-4-dev、libwebkitgtk-6.0-dev）。远端 workflow 已在 2026-10-29 的推送与 tag 上实际执行（见下方验证记录）；分支保护规则仍需在仓库设置中确认。

## 验证记录

本次在 Windows amd64、Node 24.21.0、Bun 1.4.2、Go 1.27.1 下验证：

- `node scripts/bootstrap.mjs` 成功，项目本地工具就绪，core.hooksPath 指向 .githooks。
- `node scripts/quality-gate.mjs --ci` 成功，包含全部默认阶段、7 项质量设施测试及 Windows Wails 发布构建；维护文件内容检查通过。
- `git hook run commit-msg` 对合法消息返回 0，对非法消息返回 1；未创建提交。
- `git hook run pre-commit` 在当前含未暂存变更时返回 1，符合索引一致性约束；没有为测试而暂存用户文件。
- actionlint 验证工作流语法和表达式通过；冻结锁文件与清单不一致的反例返回非零。
- Go 与前端业务测试实际执行并通过；质量设施自测不是业务测试替代品。
- `GOOS=darwin GOARCH=arm64 go build ./internal/...` 与 `GOOS=linux GOARCH=amd64 go build ./internal/...` 通过，业务包已不含平台专属编译依赖（平台能力按构建约束分文件）。完整应用的三平台构建仍须各平台原生 runner：Wails v3 依赖 cgo 与平台工具链，自 Windows 交叉编译不具备该条件。

远端执行结果（2026-10-29，GitHub Actions）：

- `Release` run `40894446269`（tag `v1.0.11`，覆盖同日两次重发 `40867720058`、`40888489924`）：Quality Gate 与 Build & Package 的 Windows x64、macOS Apple Silicon、Linux x86_64 六个 job 全部 success，发布页上传 11 个分发包，`SHA256SUMS.txt` 汇总全部 11 个产物的校验和；该版本包含常驻运行期间每 24 小时检查更新与限流分片重试让出并发名额。
- `Release Extension` run `40867719146`（tag `ext-v1.0.7`）：协议镜像校验、扩展类型检查与 126 项测试通过后产出 `SheepGet_1.0.7_extension-chrome-mv3.zip`。
- `Quality` run `40869822708`（`main` 推送 `254e406`）：三平台质量门禁 success。首次推送（`61248c7`）在 Windows 上失败，原因是 zip 聚合测试夹具每次请求都用 `time.Now()` 作 `Last-Modified`，探测与下载跨秒即被判“文件已变”；固定 modtime 后复跑通过。

macOS/Linux 的实机运行结果仍未观察，不能标为已通过；云端门禁与发布成功只证明构建、打包与自动化验收通过。未建立历史问题忽略基线。
