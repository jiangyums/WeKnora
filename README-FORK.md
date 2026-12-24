# Fork 开发与部署说明（README-FORK）

> 适用对象：在本仓库继续开发、或负责把改动部署到 `192.168.6.222` 的开发者 / agent。
> 本文只描述**这台机器的实际约定**。上游通用文档以仓库根的 `README.md` / `README_CN.md` 为准。
> 最后核对时间：2026-12-20。

---

## 0. 一句话总览

- **222 是运行机**：`/root/WeKnora` 只作为源码/构建树；真正运行的是 systemd 里的原生二进制 + 原生 nginx，依赖服务跑在 Docker。
- **构建也放在 222**：开发机（Windows）**没有 Go / WSL / Docker / C 编译器**，Go 已从开发机移除。
- **不要改 tracked 的 `docker-compose.yml`**：所有本机定制都放在 `docker-compose.override.yml`（未跟踪、已 ignore）。
- **数据库不需要手工迁移**：迁移嵌在二进制里，启动自动执行（当前 `version=147`）。

---

## 1. 拓扑与进程

服务器：`root@192.168.6.222`（WSL2 + systemd）。开发机连它用 SSH key：

```
$env:USERPROFILE\.ssh\wsl_ed25519
```

### 原生运行（不是 Docker）

| 组件 | 位置 / 单元 | 说明 |
|---|---|---|
| 后端 app | systemd `weknora-app.service` | 单元文件 `/etc/systemd/system/weknora-app.service`；`WorkingDirectory=/root/weknora-native/app`；`EnvironmentFile=/root/weknora-native/app.env`；`ExecStart=/root/weknora-native/app/WeKnora`；`Restart=always` |
| app 端口 | `*:8081` | 健康检查 `GET http://127.0.0.1:8081/health` → `{"status":"ok"}` |
| 前端 | 原生 `nginx.service`（:80） | root `/var/www/weknora-ui`；配置 `/etc/nginx/conf.d/weknora-ui.conf`；运行时配置 `/var/www/weknora-ui/config.js` |
| 本地大模型 | systemd `qwen4.service` | 宿主机 llama-server（:8080，带视觉 mmproj）。**非经允许不要重启/改动** |

### 依赖服务（Docker Compose，从 `/root/WeKnora` 启动）

已核对正在运行的容器：

| 容器 | 镜像 | 端口 |
|---|---|---|
| `WeKnora-postgres` | `paradedb/paradedb:v0.25.11-pg17` | `127.0.0.1:5432`（库 `WeKnora`，用户 `postgres`） |
| `WeKnora-redis` | `redis:7.0-alpine` | `127.0.0.1:6379` |
| `WeKnora-docreader` | `wechatopenai/weknora-docreader:latest` | `127.0.0.1:50051` |
| `WeKnora-neo4j` | `neo4j:2025.10.1` | `7474` / `7687`（compose profile `neo4j` / `full`） |
| `tei-bge` | `ghcr.io/huggingface/text-embeddings-inference:1.8.2` | `8180`（embedding，GPU） |
| `tei-rerank` | `ghcr.io/huggingface/text-embeddings-inference:1.8.2` | `8181`（rerank，GPU） |

说明：
- 没有在跑的 minio / milvus / qdrant / weaviate（当前只用 postgres + neo4j + TEI）。
- neo4j 在 compose profile 里，启动依赖要用 `docker compose --profile neo4j up -d`（不要指望不带 profile 的 `docker compose up` 起它）。
- `tei-rerank` 用 GPU 重建的脚本是 `/root/rerank_gpu.sh`；`/root/bge_*.sh` 是旧脚本，会把 rerank 拉回 CPU，**不要用**。

---

## 2. 仓库卫生（最容易踩的坑）

### 2.1 `docker-compose.yml` 必须保持上游原样

222 的原生部署定制**全部**收敛在 `docker-compose.override.yml`（Compose 会自动合并 base + override）：

- `app`：`profiles: [docker-app]`（防止 `docker compose up` 拉起容器 app，和原生 systemd 冲突）、`WEKNORA_MODEL_MAX_CONCURRENCY=1`、挂载 `./config/builtin_models.yaml`、`image: wechatopenai/weknora-app:staged`
- `frontend`：`profiles: [docker-frontend]`、`depends_on: !reset []`（不再依赖被 profile 关掉的 app）、`image: wechatopenai/weknora-ui:staged`
- `docreader-auth-init`：换成本地脚本 `./scripts/init_docreader_token.sh`（发布镜像里没有 `init_token.py`）
- `docreader`：发布 `127.0.0.1:50051`
- `postgres`：发布 `127.0.0.1:5432`
- `redis`：发布 `127.0.0.1:6379`、`restart: unless-stopped`
- `neo4j`：`restart: unless-stopped`

因此：
- **不要再直接编辑 `docker-compose.yml`**；要加本机定制就加到 override。
- 改完 override 后必须校验，确保没有破坏原生部署：
  ```bash
  cd /root/WeKnora
  docker compose --profile docker-app --profile docker-frontend --profile neo4j config > /tmp/compose_after.txt
  # 与改动前保存的基线做 diff，期望无差异（Compose v5 支持 !reset / !override）
  ```

### 2.2 本机（未跟踪、且不进 git）的文件

已写进 `/root/WeKnora/.git/info/exclude`（仓库本地忽略，不产生 tracked 改动）：

```
docker-compose.override.yml
config/builtin_models.yaml
scripts/init_docreader_token.sh
docker-compose.yml.bak-*
docker-compose.override.yml.bak-*
```

注意：
- **不要在 `/root/WeKnora` 执行 `git clean -fdx`**：`-x` 会删掉上面这些运行时文件。
- `config/builtin_models.yaml`（含本地模型 key 与 base_url）与 `app.env` **不要提交**。
- 这些 ignore 只在该仓库本地有效；如果仓库被重新 clone，需要重新添加（也可考虑放到运维文档里）。

---

## 3. 构建与部署（统一在 222 上做）

> 开发机（Windows）没有 Go/WSL/Docker/C 编译器，Go 已移除；**不要**在开发机做后端构建，尤其不要用 `CGO_ENABLED=0` 的交叉编译产物上生产。

### 3.1 Go 环境（222）

- 位置：`/usr/local/go/bin/go`（`go1.27.4 linux/amd64`；`go.mod` 要求 `go 1.26.0`）。
- 它**不在**非交互 SSH 的 PATH 里，必须先加：
  ```bash
  export PATH=/usr/local/go/bin:$PATH
  go version   # go version go1.27.4 linux/amd64
  ```
- 还有：`GOPATH=/root/go`、模块缓存 `/root/go/pkg/mod`、构建缓存 `/root/.cache/go-build`，以及 `golang:1.26-bookworm` 镜像可备用。
- **需要 `libsqlite3-dev`（CGO）**：`sqlite-vec` 的 cgo 绑定会 `#include "sqlite3.h"`，缺失时报
  `fatal error: sqlite3.h: No such file or directory`。`internal/database/sqlite_pool.go` 不带 build tag，
  所以 `go build ./...` 和 `make build-prod` 都会命中；上游 `docker/Dockerfile.app` 由 builder 阶段
  `apt-get install -y libsqlite3-dev` 提供。222 已安装（2026-12-20 补齐，提供 `/usr/include/sqlite3.h`）；
  全新环境或重装需自行补：
  ```bash
  apt-get install -y libsqlite3-dev
  ```
- `/usr/local/go` 同时被 RAGFlow 构建使用，**不要删除/降级**。

### 3.2 构建后端

```bash
cd /root/WeKnora
export PATH=/usr/local/go/bin:$PATH
COMMIT_ID=$(git rev-parse --short HEAD)
make build-prod                     # 产物：./WeKnora （BINARY_NAME=WeKnora, MAIN_PATH=./cmd/server）
# 需要内嵌 anydoc Office 解析时（Rust 静态库）：
#   make anydoc-lib
#   make build-prod GO_BUILD_TAGS=anydoc
```

要点：
- `build-prod` 使用 `CGO_ENABLED=1`（pg_query SQL 防护、jieba 中文分词都依赖 cgo；`nocgo` 版本只是回退/编译检查，**不要用于正式运行**）。
- 版本信息由 `scripts/get_version.sh` 注入（VERSION/COMMIT_ID/BUILD_TIME/GO_VERSION）。手工构建时显式传 `COMMIT_ID`，否则 system-info 会显示 unknown。
- `docker-compose.yml` 里 `WITH_ANYDOC` 是镜像构建参数，和这里的本机构建无关。

### 3.3 部署后端（覆盖二进制 + 重启）

```bash
systemctl stop weknora-app
cp /root/weknora-native/app/WeKnora /root/weknora-native/app/WeKnora.bak-$(date +%s)
install -m 0755 /root/WeKnora/WeKnora /root/weknora-native/app/WeKnora
systemctl start weknora-app
sleep 2
curl -sf http://127.0.0.1:8081/health && echo " <= app OK"
journalctl -u weknora-app --since '1 min ago' -o cat | tail -20
```

保留旧二进制用于回滚；配置只改 `/root/weknora-native/app.env`（不进 git）。

### 3.4 构建并部署前端

222 有 node/npm，可直接构建；也可以用仓库脚本（会 `npm ci` + `vite build`）：

```bash
cd /root/WeKnora
scripts/build_frontend_dist.sh        # 产物 frontend/dist
# 等价于：cd frontend && npm ci && npm run build
```

部署（**务必保留部署侧改过的 runtime config**）：

```bash
cp /var/www/weknora-ui/config.js /tmp/weknora-config.js.keep
mv /var/www/weknora-ui /var/www/weknora-ui.bak-$(date +%s)
cp -r /root/WeKnora/frontend/dist /var/www/weknora-ui
cp /tmp/weknora-config.js.keep /var/www/weknora-ui/config.js
nginx -t && systemctl reload nginx
```

注意：部署侧 `/var/www/weknora-ui/config.js` 的值和仓库默认不同（`MAX_FILE_SIZE_MB=500`、`MAX_SKILL_BUNDLE_SIZE_MB=500`），历史里是手工调过的；直接整体覆盖 dist 会把它冲回默认值，所以要先备份再还原。

### 3.5 原生栈启停脚本（模型切换 + 全组件）

`scripts/ops/weknora-ctl.sh`（222 原生部署专用；模型路径按本机调整）：

```bash
weknora-ctl.sh up [core|chat|parse|all]   # 停大模型 → 起 IQ3(small,128k,--reasoning off) → 必需组件；场景附加
weknora-ctl.sh down                       # 停 weknora-app/nginx/全部容器 → 退 IQ3 → 恢复大模型(qwen4.service)
weknora-ctl.sh big                        # 手动恢复大模型（snapshot 快照参数优先）
weknora-ctl.sh llama                      # 只重启小模型（服务/容器不动）
weknora-ctl.sh graph on|off               # 切 app.env 的 NEO4J_ENABLE 并重启 app
weknora-ctl.sh status | snapshot
```

- **up**：`llama_stop_all`（停 qwen4 + pkill llama-server）→ 起 IQ3（`-c 131072`、`--alias small`、`--reasoning off` + cvec nht、spec-draft n-max 2）→ postgres/redis → neo4j（`NEO4J_ENABLE=true` 时，app 引导硬依赖）→ `systemctl start weknora-app`（等 `/health`）→ nginx；`chat` 加 TEI embedding/rerank，`parse` 加 docreader，`all` 两者都加。
- **down**：停 weknora-app → nginx → docreader/TEI/neo4j/postgres/redis → 退 llama → `systemctl start qwen4.service` 恢复大模型。
- 带实时进度（step/spin/✅）；模型就绪判定 = `:8080/v1/models` 出现 `small`（up）或大模型 health（down）。
- 旧 compose 栈版脚本在 222 上留档 `/root/weknora-ctl.sh.compose.bak`（原生栈上线前版本）。

---

## 4. 数据库与迁移

- 后端用 **Postgres**（`DB_DRIVER=postgres`，见 `/root/weknora-native/app.env`；该环境文件不进 git）。
- 迁移文件：
  - `migrations/versioned/` → Postgres
  - `migrations/sqlite/` → SQLite / Lite 版
- 每个部署只跑自己后端那一套；222 只跑 `versioned/`，`sqlite/` 不会执行。
- 迁移**嵌在二进制里**，启动自动执行（`AUTO_MIGRATE=true`、`AUTO_RECOVER_DIRTY=true`）。当前：
  - `schema_migrations.version = 147`，`dirty = f`
  - 启动日志会打印 `Database is up to date (version: 147)`
- **部署新二进制不需要手工 SQL**。
- 迁移特性：编号 `000145`（模型治理 4 张新表）、`000146`（wiki 检查点表）、`000147`（把检查点改成文档键，`DROP+CREATE`，只影响那张缓存表，安全）。
- DB 会话时间是 **UTC**；日志/系统时间是 **CST(+8)**，排查时注意别做双重时区偏移。

---

## 5. 分支与“部署源”

- 要部署的分支：`feat/pipeline-stages`
- 分支所在远端：开发机的 `origin` = `https://github.com/jiangyums/WeKnora`（fork）。**222 的 origin 是 `Tencent/WeKnora`，上面没有这个分支**。
- 因此 222 要拿到分支对象，需要：
  - 给 222 的仓库加一个 fork remote（`git remote add fork https://github.com/jiangyums/WeKnora.git`）后 `git fetch fork feat/pipeline-stages`；或
  - 用 `git bundle` 通过 scp 传过去再 `git fetch <bundle>`。
- `/root/WeKnora` 的 HEAD 若还是上游 main（如 `e09481552`），那只是**源码落后**，不代表运行态落后——运行态由 `/root/weknora-native/app/WeKnora` 决定。
- 升级源码前先确认工作区干净：本地定制现在都在 override/ignore 里，`git status --porcelain` 应为空。

---

## 6. 常用诊断命令

```bash
# 后端日志
journalctl -u weknora-app -f
journalctl -u weknora-app --since '10 min ago' -o cat | grep -iE 'error|failed|migrat'

# 健康
curl -s http://127.0.0.1:8081/health

# Postgres
docker exec WeKnora-postgres psql -U postgres -d WeKnora -c '\dt' | head

# Redis（密码在 app.env / compose env 里，别把密码贴进文档或提交）
docker exec WeKnora-redis redis-cli -a "$REDIS_PASSWORD" ping

# 后台模型池（如需清某个槽位的冷却）
#   HDEL weknora:modelpool:10000:bk "<slot>"   /  :bks 同理

# 依赖容器
docker ps --format '{{.Names}}|{{.Image}}|{{.Ports}}'

# compose 合并结果自检
cd /root/WeKnora && docker compose --profile docker-app --profile docker-frontend --profile neo4j config | head
```

222 上的辅助脚本：
- 可用：`/root/rerank_gpu.sh`（重建 GPU rerank）、`/root/aggregate_mineru.sh`、`/root/aggregate_llm.sh`
- 旧/慎用：`/root/bge_*.sh`（会把 rerank 拉回 CPU）
- **不是 WeKnora 的**：`/root/full_build.sh`、`/root/rebuild_restart.sh`、`/root/weknora-ctl.sh` 实际是 RAGFlow / LLM 控制脚本（`cd /root/ragflow`、`systemctl ... qwen4`），不要误用。

---

## 7. 红线清单（请务必遵守）

1. 不改 tracked 的 `docker-compose.yml`；本机定制只进 `docker-compose.override.yml`。
2. 不在 `/root/WeKnora` 执行 `git clean -fdx`。
3. 不在开发机做后端构建（无 Go/WSL/Docker/C 工具链）；后端构建统一在 222。
4. 不用 `CGO_ENABLED=0` 的产物正式部署（`pg_query` 的 SQL 防护会运行时报错、jieba 分词退化）。
5. 不提交 `config/builtin_models.yaml`、`.env` / `app.env`、override、token 脚本等本地/密钥文件。
6. 不碰 `qwen4.service`（本地 llama-server）和 CPU/GPU 的 TEI 重建方式，除非明确要求。
7. 前端覆盖 `/var/www/weknora-ui` 前先保留其 `config.js`（部署侧数值被手工调过）。
8. 部署后端要留旧二进制备份，并跑 `/health` 验证。

## 8. 同步 upstream/main 时的注意事项

- **迁移版本号必须领先 upstream 最新**：合并 upstream 前先看它的最新迁移号（`ls migrations/versioned migrations/sqlite | sort | tail`），
  fork 自己的新迁移一律排在其后。曾撞过号：我们的 `sqlite/000060_wiki_stage_checkpoints` 与 upstream 的
  `sqlite/000060_wiki_ingest_map_steps` 同号不同内容，golang-migrate 嵌入式驱动直接报
  `duplicate migration file`（编译期发现不了，只有跑迁移相关测试才暴露）。撞号就把 fork 的迁移 `git mv` 改号。
- 合并冲突集中在 wiki 流水线（`internal/application/service/wiki_ingest*.go`、`knowledge_post_process.go` 等），
  解冲突原则：行为类文件以 fork 为底 + `git apply --reject` 重放 upstream 其余改动；测试夹具取 upstream 文件
  + 补 fork 新增的表；超时常量（`wikiIngestTaskTimeout` 等）保留 fork 版本。
- 合并后必须跑：`CGO_ENABLED=1 go build ./...`、`go vet ./...`、以及 wiki/graph 相关
  `go test`（夹具与迁移编号问题只有测试能暴露）。

### 迁移撞号实战手册（222 已踩过 3 次，务必先读）

**症状（按发现顺序）**：
1. 启动即挂：`failed to create embedded migration source: duplicate migration file: 000146_wiki_stage_checkpoints.down.sql`（golang-migrate 按版本号去重，同号不同内容直接拒）；
2. 启动正常但运行时报错：`relation "wiki_ingest_map_steps" does not exist`（更阴险——DB 停在旧编号 147，合并后的二进制把上游的 146/147 当成"已应用"跳过，表根本没建）。

**根因**：fork 与 upstream 各自独立新增迁移，编号撞车；DB 版本号只认数字不认内容。

**规则**：
1. 合 upstream 前先 `ls migrations/versioned migrations/sqlite | sort | tail` 对表，fork 新迁移一律排在 upstream 最新之后；
2. **fork 的迁移如果在"DB 已应用过旧编号"的库上要生效，必须幂等**（`CREATE TABLE IF NOT EXISTS`），
   不能只改号——改号后 golang-migrate 认为"还没应用"，会重跑 CREATE TABLE 撞"already exists"。
   222 实际案例：上游 146（map_steps）/147（contributions）撞 fork 旧 146/147 → 合并为幂等 `000148`（checkpoint 表）；
   之后又发现 146/147 的表在旧库上缺失 → 再加幂等 `000149`（map_steps + contributions 双表 + 级联触发器）；
3. 生产库已手工补表时，新迁移也要加（幂等 no-op），保证全新库也能建对；
4. 撞号/缺表都是**编译期发现不了**的：只跑 `go build`/`go vet` 过没用，必须跑迁移相关测试
   （`go test ./internal/application/repository`）+ 启动后实际触发一次相关功能。

- 撞号后不要只改号重跑：若 fork 的迁移**已在生产库应用过**（DB 版本号 >= 该迁移），改号重跑会撞“表已存在”。
  正确做法是把 fork 的相关迁移**合并成一个幂等迁移**（如 `CREATE TABLE IF NOT EXISTS`），
  既让已应用的库直接跳过、又对新库一步建成。222 实际踩过：versioned 146/147 与 upstream 撞号
  → 合并为幂等 148，生产库 147→148 无感升级。
