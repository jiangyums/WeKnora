# 将 upstream/main 合并到 feat/pipeline-stages 的计划方案

- 任务：T-20261222-004
- 当前分支：`feat/pipeline-stages`
- 当前 HEAD：`267085968`（2026-12-22 17:16:20 +0800，`test(wiki): assert stage handoff by page writes, not editor calls`）
- 上游：`upstream/main` = `291ca9f57`（2026-12-22 11:38:10 +0800）
- 共同祖先：`3b7f18c98`（2026-12-19 08:58:24 +0800）
- 提交关系：`HEAD` 领先 upstream 102 个提交，落后 6 个提交；`HEAD` 与 `origin/feat/pipeline-stages` 同步
- 计划性质：只读预检已完成；实际合并、构建、部署需按本文执行并逐步确认

## 0. 预检结论（事实）

1. **文件级无重叠**：自 merge-base 以来，fork 改了 99 个文件，upstream 改了 26 个文件，**交集为 0**。因此 `git merge upstream/main` 预计不会产生文本冲突。
2. **upstream 只改 25 个文件 + 新增 1 个测试文件**，没有删除文件。
3. **迁移不冲突**：`000146/000147` 已在 fork 的 base 中；fork 额外有 `000148/000149`；upstream 这 6 个提交没有新增迁移。
4. **docker-compose.yml / .env.example 自 merge-base 以来 upstream 未改动**，不会引入新的 compose 冲突。
5. upstream 这 6 个提交的主题：
   - MCP 动态 headers 编辑（前后端）
   - DuckDuckGo 空结果处理
   - E2B v2 模板回退与沙箱错误暴露
   - tenant sandbox 配置相关调整
   - Swagger 文档同步
6. fork 侧 102 个提交的主题（来自前次分析）：Wiki 阶段检查点/阶段交接、模型池、图抽取限流、EPUB/MinerU、本地部署文档等。
7. 当前工作区干净；此前的 Wiki stage handoff WIP 已提交为 `4b4bb4b86`、`267085968` 并推送到 `origin/feat/pipeline-stages`。`.opencode/` 未跟踪且已 ignore，不会参与 merge。

## 1. 目标与成功标准

### 目标

- 把 `upstream/main` 的 6 个提交合入 `feat/pipeline-stages`
- 保持 fork 的 102 个提交和本地部署约定不变
- 合并后在 222 上可构建、可启动、核心链路可验证

### 成功标准

- [ ] 合并提交存在，`git log` 可见 upstream 的 6 个提交
- [ ] 无未解决冲突
- [ ] `go build ./...` 或 `make build-prod` 通过（222）
- [ ] 关键测试通过（至少 `internal/...` 相关包）
- [ ] 前端构建通过（如本次变更涉及前端）
- [ ] 222 上 `weknora-app` 启动成功、`/health` 返回 ok
- [ ] 迁移版本符合预期，无重复/跳号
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
- HEAD 为 `267085968`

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
- 计数为 `102 6`

如果上游已继续前进，先记录新的 upstream SHA，再按本文重新做一次“文件交集”预检。

## 3. 合并策略选择

| 方案 | 适用性 | 结论 |
|---|---|---|
| `git merge upstream/main` | 分支已推送、多人/多机使用、保留历史 | **推荐** |
| `git rebase upstream/main` | 个人未推送分支、追求线性历史 | 不推荐：会重写 102 个提交的 SHA，已推送分支风险高 |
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

- merge commit 的两个父提交分别是 `267085968` 和 `291ca9f57`
- 变更文件集中在 upstream 的 26 个文件
- fork 的 102 个提交仍在历史中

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

- 如果 222 使用 `feat/pipeline-stages`：`git fetch origin && git pull --ff-only origin feat/pipeline-stages`
- 如果 222 使用其他部署分支：先确认部署流程，不要直接切换分支覆盖本地未跟踪文件
- 不要执行 `git clean -fdx`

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
go build ./...
```

如果 `go build ./...` 通过，再执行生产构建：

```bash
make build-prod
```

注意：

- 需要 `libsqlite3-dev`（CGO/sqlite-vec）
- 不要用 `CGO_ENABLED=0` 的产物部署
- 构建失败时保留完整日志，不要带病部署

### 8.4 测试

先跑受影响包：

```bash
export PATH=/usr/local/go/bin:$PATH
go test ./internal/application/service/... ./internal/handler/... ./internal/sandbox/... ./internal/router/...
```

再按时间预算跑全量：

```bash
go test ./internal/...
```

前端（如果 222 有 Node 环境）：

```bash
cd frontend
npm ci
npm run build
```

### 8.5 迁移检查

```bash
psql -h 127.0.0.1 -U postgres -d WeKnora -c "select version, dirty from schema_migrations;"
```

期望：

- 迁移版本包含 fork 已有的 `148/149`（如果已应用）
- 本次 upstream merge 不新增迁移，不应出现版本跳变
- `dirty=false`

部署前建议备份数据库：

```bash
pg_dump -h 127.0.0.1 -U postgres -d WeKnora > /root/WeKnora/backup_before_merge_20261222.sql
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
- [ ] MCP 设置页：动态 headers 编辑、保存、回显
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
| 迁移版本异常 | 低 | 高 | 部署前 `schema_migrations` 检查 + DB 备份 |
| 前端构建失败 | 低 | 中 | 222 上 `npm ci && npm run build` |
| 推送冲突 | 低 | 低 | `--force-with-lease` 前先 fetch；优先 revert |

## 13. 待确认项（执行前）

1. 222 的 `/root/WeKnora` 当前在哪个分支、HEAD 是什么？
2. 222 是否已有未提交的本地修改（override、builtin_models.yaml 等未跟踪文件不算）？
3. 222 的 Node 环境是否可用于前端构建？
4. 本次合并是否允许创建 merge commit（还是要求线性历史）？
5. 部署窗口和回滚负责人是谁？

## 14. 执行清单（Checklist）

- [ ] 工作区干净、分支正确
- [ ] 创建并推送 backup 分支
- [ ] fetch origin/upstream，确认 upstream SHA
- [ ] 临时分支 dry-run merge
- [ ] 正式 `git merge --no-ff upstream/main`
- [ ] 静态复核 26 个 upstream 变更文件
- [ ] 222 同步代码
- [ ] 222 `go build ./...`
- [ ] 222 受影响包测试
- [ ] 222 前端构建（如需要）
- [ ] 222 数据库备份 + 迁移检查
- [ ] compose config diff 为空
- [ ] 重启 `weknora-app` + `/health`
- [ ] 核心链路冒烟
- [ ] 推送 `origin/feat/pipeline-stages`
- [ ] 记录合并 commit、部署 SHA、验证结果
