# AGENTS.md

本仓库部署在 `192.168.6.222`，运行方式与上游默认（Docker 全家桶）不同。**动手前先读
[`README-FORK.md`](./README-FORK.md)**。

最关键的几条：

1. **构建在 222 上做，不在开发机**。开发机（Windows）没有 Go / WSL / Docker / C 工具链，Go 已移除。
   222 的 Go 在 `/usr/local/go/bin/go`（不在默认 PATH，需 `export PATH=/usr/local/go/bin:$PATH`）。
2. **不要改 tracked 的 `docker-compose.yml`**。222 的所有本机定制都在未跟踪的
   `docker-compose.override.yml` 里（已写入 `.git/info/exclude`）。改完必须用
   `docker compose --profile docker-app --profile docker-frontend --profile neo4j config` 自检。
3. **不要在 `/root/WeKnora` 跑 `git clean -fdx`**：会删掉 override、`config/builtin_models.yaml`、
   `scripts/init_docreader_token.sh` 等运行时文件。
4. 运行态 = systemd `weknora-app`（二进制 `/root/weknora-native/app/WeKnora`，:8081）+ 原生 nginx
   （`/var/www/weknora-ui`）；依赖服务才用 Docker（见 README-FORK 表格）。
5. 不要在开发机构建后端，也不要用 `CGO_ENABLED=0` 的产物部署（pg_query / jieba 会退化）。
6. 数据库迁移嵌在二进制里、启动自动跑；222 当前 `schema_migrations.version=147`，不需要手工 SQL。
7. 提交前别把 `config/builtin_models.yaml`、`app.env`、override、token 脚本等本地/密钥文件带进 git。

完整约定、构建/部署命令、诊断命令与红线清单见 [`README-FORK.md`](./README-FORK.md)。
