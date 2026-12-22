# 将 upstream/main 合并到 feat/pipeline-stages 的计划方案

- 任务：T-20261222-004
- 当前分支：`feat/pipeline-stages`
- 当前 HEAD：`2c1123120`（2026-12-22 19:14:12 +0800，`docs(analysis): add upstream async task and concurrency governance reference`）
- 上游：`upstream/main` = `291ca9f57`（2026-12-22 11:38:10 +0800，已 fetch 确认未前进）
- 共同祖先：`3b7f18c98`（2026-12-19 08:58:24 +0800）
- 提交关系：`HEAD` 领先 upstream 111 个提交，落后 6 个提交；`HEAD` 与 `origin/feat/pipeline-stages` 同步（同为 `2c1123120`）
- 计划性质：只读预检已完成；实际合并、构建、部署需按本文执行并逐步确认
- 最后复核时间：2026-12-22 21:0x（数字以本节为准；若上游继续前进，先重跑第 0 节预检）

## 0. 预检结论（事实）

1. **文件级无重叠**：自 merge-base 以来，fork 改了 105 个文件，upstream 改了 26 个文件，**交集为 0**。因此 `git merge upstream/main` 预计不会产生文本冲突（2026-12-22 复核仍为 0）。
2. **upstream 只改 26 个文件（含 1 个新增测试文件）**，没有删除文件。
3. **迁移不冲突**：`000146/000147` 已在 fork 的 base 中；fork 额外有 `000148/000149`，222 当前已应用到 `schema_migrations.version=149`、`dirty=false`；upstream 这 6 个提交没有新增迁移。
4. **docker-compose.yml / .env.example 自 merge-base 以来 upstream 未改动**，不会引入新的 compose 冲突。
5. upstream 这 6 个提交的主题：
   - MCP 动态 headers 编辑（前后端 + 多语言）
   - DuckDuckGo 空结果处理
   - E2B v2 模板回退与沙箱错误暴露
   - tenant sandbox 配置相关调整
   - Swagger 文档同步
6. fork 侧 111 个提交的主题：Wiki 阶段检查点/阶段交接/taxonomy 冻结树与并行、模型池、图抽取限流、EPUB/MinerU、本地部署与 upstream 分析文档等。
7. 当前工作区干净；此前的 Wiki stage handoff 与 taxonomy 并行 WIP 已提交（`4b4bb4b86`、`267085968`、`f50bb36bd`、`3bac26fac`、`5887e7148`、`681fa704a`、`68c4b9f0a`）并推送；`docs/analysis/*` 文档提交为 `2c1123120`。`.opencode/` 未跟踪且已 ignore，不会参与 merge。

## 1. 目标与成功标准

### 目标

- 把 `upstream/main` 的 6 个提交合入 `feat/pipeline-stages`
- 保持 fork 的 111 个提交和本地部署约定不变
- 合并后在 222 上可构建、可启动、核心链路可验证

### 成功标准

- [ ] 合并提交存在，`git log` 可见 upstream 的 6 个提交
- [ ] 无未解决冲突
- [ ] `go build ./...` 或 `make build-prod` 通过（222）
- [ ] 关键测试通过；`internal/application/service` **无新增失败**（基线 11 项预存失败见 8.4）
- [ ] 前端构建通过并部署（本次涉及 MCP UI 与 i18n，必需）
- [ ] 222 上 `weknora-app` 启动成功、`/health` 返回 ok
- [ ] 迁移版本符合预期（当前 149、dirty=false），无重复/跳号
- [ ] `docker-compose.yml` 未被本地修改；override 仍可正常合并
- [ ] 合并提交已推送到 `origin/feat/pipeline-stages`

## 2. 前置准备（开发机）

### 2.1 确认工作区与分支

```powershell
cd C:\work\WeKnora
git status --short
git rev-parse --abbrev-ref HEAD
git log -1 --oneline
```

期望：

- 分支为 `feat/pipeline-stages`
- 工作区干净（允许 `.opencode/` 等已 ignore 文件）
- HEAD 为 `2c1123120`

### 2.2 备份当前分支

```powershell
git branch backup/feat-pipeline-stages-20261222 HEAD
git push origin backup/feat-pipeline-stages-20261222
```

说明：本地备份 + 远程备份双保险；回滚时可直接 reset 到该分支。

### 2.3 同步远端引用

```powershell
git fetch origin
git fetch upstream
git log -1 --oneline upstream/main
git rev-list --left-right --count HEAD...upstream/main
```

期望：

- `upstream/main` 为 `291ca9f57`
- 计数为 `111 6`

如果上游已继续前进，先记录新的 upstream SHA，再按本文重新做一次“文件交集”预检。

## 3. 合并策略选择

| 方案 | 适用性 | 结论 |
|---|---|---|
| `git merge upstream/main` | 分支已推送、多人/多机使用、保留历史 | **推荐** |
| `git rebase upstream/main` | 个人未推送分支、追求线性历史 | 不推荐：会重写 111 个提交的 SHA，已推送分支风险高 |
| `git cherry-pick` 6 个提交 | 只想挑部分修复 | 备选：本次 6 个提交关联度高，整体 merge 更简单 |
| 手动 diff/patch | 冲突极多时 | 不必要：本次文件交集为 0 |

**决策：使用 `git merge --no-ff upstream/main`。** 保留完整分叉历史，避免 rebase 带来的 SHA 重写和强制推送。

## 4. 合并预演（Dry Run）

在临时分支上先跑一次，不污染当前分支：

```powershell
git switch -c tmp/merge-upstream-20261222 HEAD
git merge --no-commit --no-ff upstream/main
git status --short
```

检查：

- 是否有 `UU` / `AA` / `DU` 等冲突标记
- `git diff --cached --stat` 是否只包含 upstream 的 26 个文件
- 是否有意外的文件删除

如果一切正常：

```powershell
git merge --abort
git switch feat/pipeline-stages
git branch -D tmp/merge-upstream-20261222
```

如果预演出现冲突（与预检不符），停止，先分析冲突文件，不要直接在主分支合并。

## 5. 正式合并

```powershell
git switch feat/pipeline-stages
git merge --no-ff upstream/main -m "merge: upstream/main 291ca9f57 into feat/pipeline-stages"
```

预期结果：无冲突，生成一个 merge commit。

合并后立即检查：

```powershell
git log --oneline --graph -8
git show --stat --oneline HEAD
git status --short
```

确认：

- merge commit 的两个父提交分别是 `2c1123120` 和 `291ca9f57`
- 变更文件集中在 upstream 的 26 个文件
- fork 的 111 个提交仍在历史中

## 6. 冲突处理预案（本次预计不触发）

如果出现冲突，按以下优先级处理：

| 区域 | 文件 | 处理原则 |
|---|---|---|
| MCP | `internal/application/service/mcp_service.go`、`internal/handler/mcp_service.go`、`internal/types/interfaces/mcp_service.go`、`frontend/src/views/settings/*` | 保留 upstream 的动态 headers 能力；检查 fork 是否在 UI 层有自己的改动 |
| Sandbox | `internal/sandbox/e2b_remote_client.go`、`internal/handler/sandbox_config.go`、`internal/application/service/tenant_sandbox_config.go` | 保留 upstream 的 E2B v2 回退与错误暴露；fork 的 sandbox 本地配置走 override/数据库配置，不要写死 |
| Web Search | `internal/infrastructure/web_search/duckduckgo.go` | 采用 upstream 的空结果处理 |
| 文档 | `docs/swagger.*`、`website-docs/03-features/08-mcp.md` | 采用 upstream，随后如 fork 有额外 API 需重新生成 |
| 迁移 | `migrations/versioned/*` | 本次不冲突；若未来冲突，**不要重编号已应用的迁移**，新增后续编号 |

冲突解决后必须：

```powershell
git add <files>
git merge --continue
```

禁止：

- 用 `git checkout --ours/--theirs` 整文件覆盖而不读 diff
- 强制推送前不备份
- 在 222 上执行 `git clean -fdx`

## 7. 合并后的本地检查（开发机可做）

开发机没有 Go/Docker/WSL/C 工具链，只做静态检查：

```powershell
git diff HEAD^1..HEAD --stat
git diff HEAD^1..HEAD --name-status
git grep -n "TODO\|FIXME" -- <changed files>
```

重点人工复核：

- `internal/handler/mcp_service.go` 与 `internal/types/interfaces/mcp_service.go` 的接口签名是否一致
- `frontend/src/views/settings/components/McpServiceDialog.vue` 与 `frontend/src/api/mcp-service.ts` 的字段是否一致
- `internal/sandbox/e2b_remote_client.go` 的配置读取是否仍兼容本地 sandbox 配置
- `docs/swagger.json` / `docs/swagger.yaml` 是否与 handler 注解一致

## 8. 在 222 上构建与验证

> 以下命令必须在 `192.168.6.222` 执行。开发机不做后端构建。

### 8.1 同步代码到 222

先确认 222 的仓库状态：

```bash
ssh root@192.168.6.222
cd /root/WeKnora
git status --short
git rev-parse --abbrev-ref HEAD
git log -1 --oneline
```

按 222 当前实际分支选择：

- 222 当前就在 `feat/pipeline-stages`（最近一次部署 HEAD 为 `68c4b9f0a`），工作区只有未跟踪的运行时文件（`docker-compose.override.yml`、`app.env`、`config/builtin_models.yaml`、token 脚本等）。按 README-FORK 的标准流程同步，而不是 `git pull`：
  ```bash
  git fetch fork feat/pipeline-stages
  git rev-parse HEAD > /tmp/weknora_before_merge.txt   # 记录回滚点
  git reset --hard <merge_commit_sha>
  ```
- 不要执行 `git clean -fdx`；不要切换分支覆盖本地未跟踪文件。
- 合并前先确认 222 上 `git status --short` 只有未跟踪文件；若有 tracked 文件被本地修改，先查明原因再 reset。

### 8.2 记录部署前基线

```bash
cd /root/WeKnora
git rev-parse HEAD > /tmp/weknora_before_merge.txt
docker compose --profile docker-app --profile docker-frontend --profile neo4j config > /tmp/compose_before_merge.txt
```

### 8.3 构建后端

```bash
export PATH=/usr/local/go/bin:$PATH
go version
cd /root/WeKnora
export GOFLAGS=-mod=mod
export CGO_ENABLED=1
go build ./...
```

如果 `go build ./...` 通过，再执行生产构建：

```bash
CGO_ENABLED=1 make build-prod
```

注意：

- 需要 `libsqlite3-dev`（CGO/sqlite-vec）
- 不要用 `CGO_ENABLED=0` 的产物部署
- 构建失败时保留完整日志，不要带病部署

### 8.4 测试

先跑受影响包（upstream 改的是 MCP / sandbox / web_search / handler / router，以及前端）：

```bash
export PATH=/usr/local/go/bin:$PATH
export GOFLAGS=-mod=mod
export CGO_ENABLED=1
go test ./internal/application/service/... ./internal/handler/... ./internal/sandbox/... \
  ./internal/infrastructure/web_search/... ./internal/router/...
```

再按时间预算跑全量：

```bash
go test ./internal/...
```

**基线说明（2026-12-22）**：`internal/application/service` 有 11 项与合并前完全一致的预存失败，合并验收以“无新增失败”为准：

- `TestFollowUpRecheckCanRearmItself`
- `TestKnowledgePostProcessOptionalSummary`
- `TestPostprocessJSONFallback`
- `TestProcessWikiIngestProgressRateLimitStopsAfterThreeCalls`
- `TestSentAttachmentRemainsReadableAfterExpiryAndFork`
- `TestUserMachineReclaimCommitsWithRealManagerAndRepository`
- `TestWikiIngestCostBounds`
- `TestWikiIngestTimeoutAndClaimRecovery`
- `TestWikiMapDeadlineIsolatesSiblingsAndResumesSegments`
- `TestWikiMissingModelCanBeRecovered`
- `TestWikiModelWindowSplitsCitations`

前端**不是可选**：upstream 改了 `frontend/src/views/settings/McpSettings.vue`、`McpServiceDialog.vue`、`api/mcp-service.ts` 和多语言文件；要让 MCP 动态 headers 在 222 生效，必须构建并部署前端产物：

```bash
cd /root/WeKnora/frontend
npm ci
npm run build
# 将产物同步到 nginx 根目录（/var/www/weknora-ui），沿用 README-FORK 的前端部署脚本
```

### 8.5 迁移检查

DB 跑在 Docker 里，用容器内 psql：

```bash
docker exec WeKnora-postgres psql -U postgres -d WeKnora \
  -c "select version, dirty from schema_migrations;"
```

期望：

- 当前版本为 `149`（fork 的 `148/149` 已应用）
- 本次 upstream merge 不新增迁移，不应出现版本跳变
- `dirty=false`

部署前建议备份数据库（容器内 pg_dump，写到宿主目录）：

```bash
docker exec WeKnora-postgres pg_dump -U postgres -d WeKnora \
  > /root/WeKnora/backup_before_merge_20261222.sql
```

### 8.6 compose 自检

```bash
cd /root/WeKnora
docker compose --profile docker-app --profile docker-frontend --profile neo4j config > /tmp/compose_after_merge.txt
diff -u /tmp/compose_before_merge.txt /tmp/compose_after_merge.txt
```

期望：无差异。若 upstream 带来新的环境变量，先加到 `docker-compose.override.yml` 或 `app.env`，不要改 tracked 的 `docker-compose.yml`。

### 8.7 启动与冒烟

```bash
systemctl restart weknora-app
systemctl status weknora-app --no-pager
curl -s http://127.0.0.1:8081/health
```

冒烟清单：

- [ ] 登录 / 租户切换
- [ ] 知识库列表、文档上传、解析完成
- [ ] 知识检索 / 聊天 SSE
- [ ] Wiki 页面读取（fork 的 stage checkpoint 不回归）
- [ ] MCP 设置页：动态 headers 编辑、保存、回显（需 8.4 的前端构建产物已部署）
- [ ] Sandbox 配置页：E2B / Docker 配置读取
- [ ] 前端构建产物加载正常（nginx `/var/www/weknora-ui`）

## 9. 推送与发布

构建和冒烟通过后：

```powershell
git push origin feat/pipeline-stages
```

如果 222 是独立部署分支，按现有部署流程更新，不要强推。

推送后确认：

```powershell
git log --oneline -3 origin/feat/pipeline-stages
git status -sb
```

## 10. 回滚方案

### 开发机回滚

```powershell
git switch feat/pipeline-stages
git reset --hard backup/feat-pipeline-stages-20261222
```

如果已经推送：

```powershell
git push --force-with-lease origin feat/pipeline-stages
```

> 强推前必须确认没有其他人的新提交；优先用 revert merge commit：
> `git revert -m 1 <merge_commit>`。

### 222 回滚

1. 切回部署前 SHA（见 `/tmp/weknora_before_merge.txt`）
2. 重新构建并部署上一版二进制
3. 如数据库已迁移且需要回退，使用备份恢复（本次 upstream merge 不新增迁移，风险较低）

### 回滚触发条件

- 构建失败且 30 分钟内无法修复
- 启动失败或 `/health` 不通
- 核心链路（上传/检索/聊天/Wiki/MCP）出现阻断性回归
- 迁移 dirty 或版本异常

## 11. 时间与分工建议

| 阶段 | 预计耗时 | 责任 |
|---|---|---|
| 备份 + 预演 | 10 分钟 | 开发 |
| 正式合并 | 5 分钟 | 开发 |
| 静态复核 | 20-30 分钟 | 开发 |
| 222 构建 | 10-20 分钟 | 运维/开发 |
| 222 测试 | 20-60 分钟 | 开发 |
| 迁移 + compose 检查 | 10 分钟 | 运维 |
| 启动 + 冒烟 | 20-30 分钟 | 开发/测试 |
| 推送与记录 | 5 分钟 | 开发 |

## 12. 风险登记

| 风险 | 概率 | 影响 | 缓解 |
|---|---|---|---|
| 文件级无冲突但编译失败 | 低 | 中 | 222 上 `go build ./...` 先于部署 |
| MCP 前后端字段不一致 | 低 | 中 | 对比 `mcp-service.ts` 与 handler DTO |
| Sandbox 配置行为变化 | 低 | 中 | 冒烟 E2B/Docker 配置页 |
| 222 本地未跟踪文件被误删 | 低 | 高 | 禁止 `git clean -fdx`；先备份 |
| 迁移版本异常 | 低 | 高 | 部署前 `schema_migrations` 检查（docker exec）+ DB 备份 |
| 前端未构建/未部署，MCP 动态 headers 在 UI 不可见 | 中 | 中 | 8.4 强制构建前端并部署到 `/var/www/weknora-ui` |
| 前端构建失败 | 低 | 中 | 222 上 `npm ci && npm run build` |
| 推送冲突 | 低 | 低 | `--force-with-lease` 前先 fetch；优先 revert |

## 13. 待确认项（执行前）

1. ~~222 的 `/root/WeKnora` 当前在哪个分支、HEAD 是什么？~~ 已确认：`feat/pipeline-stages`，最近部署 HEAD `68c4b9f0a`，工作区只有未跟踪运行时文件。
2. ~~222 是否已有未提交的本地修改？~~ 已确认：无 tracked 修改；override、`app.env`、`builtin_models.yaml`、token 脚本均为未跟踪文件。
3. 222 的 Node 环境是否可用于前端构建？（本次 MCP UI 必须构建前端；若不可用，需先在别处构建产物再同步）
4. 本次合并是否允许创建 merge commit（默认按本文使用 `--no-ff`）？
5. 部署窗口和回滚负责人是谁？

## 14. 执行清单（Checklist）

- [x] 工作区干净、分支正确（仅一个未跟踪的 docs 分析文件）
- [x] 创建并推送 backup 分支（`backup/feat-pipeline-stages-20261222` → `56daaecba`）
- [x] fetch origin/upstream，确认 upstream SHA（`291ca9f57`）
- [x] 临时分支 dry-run merge（26 文件、无冲突、无删除）
- [x] 正式 `git merge --no-ff upstream/main`（merge commit `4eca70c83`）
- [x] 静态复核 26 个 upstream 变更文件
- [x] 222 同步代码（`fetch fork` + `reset --hard`，回滚点 `/tmp/weknora_before_merge.txt` = `68c4b9f0a`）
- [x] 222 `go build ./...`（rc=0）+ `go vet`受影响包（rc=0）
- [x] 222 受影响包测试；`internal/application/service` 无新增失败（仅 11 项基线）
- [x] 222 前端 `npm ci && npm run build`（经 `deploy-frontend.sh` docker 构建）并部署到 `/var/www/weknora-ui`
- [x] 222 数据库备份（`backup_before_merge_20261222.sql`，601M）+ 迁移检查（149 / dirty=false）
- [x] compose config diff 为空（merge 未改 `docker-compose.yml`/`.env.example`）
- [x] 重启 `weknora-app` + `/health` 200
- [x] 核心链路冒烟（MCP services API 200、wiki/documents 200、knowledge-bases 200、前端 index/config.js 200、bundle 含 dynamic_headers）
- [x] 推送 `origin/feat/pipeline-stages`（`56daaecba..4eca70c83`）
- [x] 记录合并 commit、部署 SHA、验证结果（见第 15 节）

## 15. 执行记录（2026-12-22）

- 合并：`git merge --no-ff upstream/main` → merge commit `4eca70c8341b901539a1dcc0cfab7f3a696e93fb`，父提交 `56daaecba` + `291ca9f57`；26 文件、`1927 insertions(+), 55 deletions(-)`、无删除冲突；已推送 `origin/feat/pipeline-stages`。
- 备份分支：`backup/feat-pipeline-stages-20261222`（`56daaecba`）已推送。
- 222：`fetch fork` + `reset --hard 4eca70c83`（回滚点 `68c4b9f0a` 记录于 `/tmp/weknora_before_merge.txt`）。
  - `go build ./...` rc=0；`go vet` handler/sandbox/web_search/router rc=0。
  - 受影响包测试全部 ok；`internal/application/service` 仅 11 项基线失败（与合并前一致，无新增）。
  - DB：491M，备份 `backup_before_merge_20261222.sql`（601M）；迁移仍为 149 / dirty=false。
  - 后端：`make build-prod` → 备份旧二进制 → install（mtime 22:14）→ restart；`/health` 200；进程内 wiki 环境变量（stage handoff / 阶段预算 / taxonomy 并行）仍在。
  - 前端：`deploy-frontend.sh` docker 构建 + 换包 + nginx 重载；index/config.js 200，新 assets mtime 22:21，bundle 含 `dynamic_headers`。
- 冒烟：`/api/v1/mcp-services` 200（空列表 `success:true`）、`/api/v1/knowledgebase/{kb}/wiki/documents` 200、`/api/v1/knowledge-bases` 200。
- 附带结果：之前“排队中”的“王震与新疆 (陈伍国).pdf”已收尾为 `completed｜242/242 页｜wiki_status=completed`。
- 注意：222 的 `go.mod` 在 `GOFLAGS=-mod=mod` 构建后会出现本地归一化改动（goldmark 排序、go-sqlite3 变 direct），每次 `reset --hard` 会还原、构建后再次出现；这是 222 本地构建产物，不是 merge 内容。另有未跟踪的 `backup_before_merge_20261222.sql`、`config/builtin_models.yaml.bak-thinkingon`。
